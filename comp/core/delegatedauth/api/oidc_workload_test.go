// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package api

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cloudauthconfig "github.com/DataDog/datadog-agent/comp/core/delegatedauth/api/cloudauth/config"
	"github.com/DataDog/datadog-agent/comp/core/delegatedauth/api/cloudauth/oidc"
	"github.com/DataDog/datadog-agent/comp/core/delegatedauth/common"
	"github.com/DataDog/datadog-agent/pkg/config/mock"
)

const oidcWorkloadOrgUUID = "11111111-2222-3333-4444-555555555555"

func makeOIDCWorkloadJWT(t *testing.T, aud, jti string) string {
	t.Helper()
	encode := func(v any) string {
		b, err := json.Marshal(v)
		require.NoError(t, err)
		return base64.RawURLEncoding.EncodeToString(b)
	}
	claims := map[string]any{
		"iss": "https://issuer.example",
		"sub": "system:serviceaccount:datadog:datadog-agent",
		"aud": aud,
		"exp": time.Now().Add(time.Hour).Unix(),
		"jti": jti,
	}
	return encode(map[string]string{"alg": "RS256", "typ": "JWT"}) + "." + encode(claims) + ".c2lnbmF0dXJl"
}

func writeOIDCWorkloadToken(t *testing.T, path, token string) {
	t.Helper()
	tmp := path + ".tmp"
	require.NoError(t, os.WriteFile(tmp, []byte(token), 0o600))
	require.NoError(t, os.Rename(tmp, path))
}

func TestOIDCGetWorkloadTokenPAREnrollmentAndRotation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "token")
	provider, err := oidc.NewOIDCAuth(&cloudauthconfig.OIDCProviderConfig{TokenFile: path})
	require.NoError(t, err)

	sum := sha256.Sum256([]byte("par-runner-public-key-1"))
	thumbprint := base64.RawURLEncoding.EncodeToString(sum[:])
	request := common.WorkloadTokenRequest{
		Grants:        []string{"par_enrollment"},
		JWKThumbprint: thumbprint,
	}
	authConfig := &common.AuthConfig{OrgUUID: oidcWorkloadOrgUUID}

	first := makeOIDCWorkloadJWT(t, "datadog/"+oidcWorkloadOrgUUID, "first")
	second := makeOIDCWorkloadJWT(t, "datadog/"+oidcWorkloadOrgUUID, "second")
	current := first
	var calls atomic.Int32

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/v2/delegated-token?token_type=workload", r.URL.RequestURI())
		assert.Equal(t, "Delegated oidc-"+current, r.Header.Get("Authorization"))
		assert.Empty(t, r.Header.Get("DD-API-KEY"))
		assert.Equal(t, "application/vnd.api+json", r.Header.Get("Content-Type"))

		var body struct {
			Data struct {
				Type       string                      `json:"type"`
				Attributes common.WorkloadTokenRequest `json:"attributes"`
			} `json:"data"`
		}
		if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&body)) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		assert.Equal(t, "delegated_token_request", body.Data.Type)
		assert.Equal(t, request, body.Data.Attributes)
		fmt.Fprintf(w, `{"data":{"type":"token","attributes":{"access_token":"par-token-%d"}}}`, calls.Load())
	}))
	defer server.Close()
	TrustOIDCExchangeCertificate(t, server.Certificate())

	cfg := mock.New(t)
	cfg.SetInTest("dd_url", server.URL)
	cfg.SetInTest("api_key", "existing-intake-key")

	for i, tok := range []string{first, second} {
		current = tok
		writeOIDCWorkloadToken(t, path, tok)

		got, err := GetWorkloadToken(context.Background(), cfg, provider, authConfig, request, "")
		require.NoError(t, err)
		assert.Equal(t, fmt.Sprintf("par-token-%d", i+1), got)
	}
	assert.EqualValues(t, 2, calls.Load())
	assert.Equal(t, "existing-intake-key", cfg.GetString("api_key"))
}

func TestOIDCGetWorkloadTokenHardeningRefusalAndDeniedMapping(t *testing.T) {
	sum := sha256.Sum256([]byte("par-runner-public-key-2"))
	thumbprint := base64.RawURLEncoding.EncodeToString(sum[:])
	request := common.WorkloadTokenRequest{
		Grants:        []string{"par_enrollment"},
		JWKThumbprint: thumbprint,
	}
	authConfig := &common.AuthConfig{OrgUUID: oidcWorkloadOrgUUID}

	t.Run("refuses plaintext HTTP endpoint before contacting server", func(t *testing.T) {
		var calls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			calls.Add(1)
		}))
		defer server.Close()

		path := filepath.Join(t.TempDir(), "token")
		writeOIDCWorkloadToken(t, path, makeOIDCWorkloadJWT(t, "datadog/"+oidcWorkloadOrgUUID, "http"))
		provider, err := oidc.NewOIDCAuth(&cloudauthconfig.OIDCProviderConfig{TokenFile: path})
		require.NoError(t, err)

		cfg := mock.New(t)
		cfg.SetInTest("dd_url", server.URL)

		_, err = GetWorkloadToken(context.Background(), cfg, provider, authConfig, request, "")
		require.ErrorContains(t, err, "HTTPS")
		assert.Zero(t, calls.Load())
	})

	t.Run("refuses unverified TLS despite skip_ssl_validation", func(t *testing.T) {
		var calls atomic.Int32
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
		}))
		defer server.Close()

		path := filepath.Join(t.TempDir(), "token")
		writeOIDCWorkloadToken(t, path, makeOIDCWorkloadJWT(t, "datadog/"+oidcWorkloadOrgUUID, "tls"))
		provider, err := oidc.NewOIDCAuth(&cloudauthconfig.OIDCProviderConfig{TokenFile: path})
		require.NoError(t, err)

		cfg := mock.New(t)
		cfg.SetInTest("dd_url", server.URL)
		cfg.SetInTest("skip_ssl_validation", true)

		_, err = GetWorkloadToken(context.Background(), cfg, provider, authConfig, request, "")
		require.ErrorContains(t, err, "certificate")
		assert.Zero(t, calls.Load(), "the workload token must not reach an unverified server")
	})

	t.Run("does not follow redirects with OIDC proof", func(t *testing.T) {
		var redirected atomic.Int32
		target := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			redirected.Add(1)
		}))
		defer target.Close()
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL+r.URL.RequestURI(), http.StatusTemporaryRedirect)
		}))
		defer server.Close()
		TrustOIDCExchangeCertificate(t, server.Certificate())

		path := filepath.Join(t.TempDir(), "token")
		writeOIDCWorkloadToken(t, path, makeOIDCWorkloadJWT(t, "datadog/"+oidcWorkloadOrgUUID, "redir"))
		provider, err := oidc.NewOIDCAuth(&cloudauthconfig.OIDCProviderConfig{TokenFile: path})
		require.NoError(t, err)

		cfg := mock.New(t)
		cfg.SetInTest("dd_url", server.URL)

		_, err = GetWorkloadToken(context.Background(), cfg, provider, authConfig, request, "")
		require.ErrorContains(t, err, "HTTP 307")
		assert.Zero(t, redirected.Load())
	})

	t.Run("refused token stops before contacting ETS", func(t *testing.T) {
		var calls atomic.Int32
		server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			calls.Add(1)
		}))
		defer server.Close()
		TrustOIDCExchangeCertificate(t, server.Certificate())

		path := filepath.Join(t.TempDir(), "token")
		unscoped := makeOIDCWorkloadJWT(t, "https://other.example", "unscoped")
		writeOIDCWorkloadToken(t, path, unscoped)
		provider, err := oidc.NewOIDCAuth(&cloudauthconfig.OIDCProviderConfig{TokenFile: path})
		require.NoError(t, err)

		cfg := mock.New(t)
		cfg.SetInTest("dd_url", server.URL)

		_, err = GetWorkloadToken(context.Background(), cfg, provider, authConfig, request, "")
		require.ErrorContains(t, err, "not scoped to Datadog")
		assert.NotContains(t, err.Error(), unscoped)
		assert.Zero(t, calls.Load())
	})

	t.Run("denied mapping returns clear error without leaking proof or mutating api_key", func(t *testing.T) {
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `{"errors":[{"title":"Forbidden","detail":"PAR enrollment is not enabled on a matching intake mapping"}]}`)
		}))
		defer server.Close()
		TrustOIDCExchangeCertificate(t, server.Certificate())

		path := filepath.Join(t.TempDir(), "token")
		tok := makeOIDCWorkloadJWT(t, "datadog/"+oidcWorkloadOrgUUID, "denied")
		writeOIDCWorkloadToken(t, path, tok)
		provider, err := oidc.NewOIDCAuth(&cloudauthconfig.OIDCProviderConfig{TokenFile: path})
		require.NoError(t, err)

		cfg := mock.New(t)
		cfg.SetInTest("dd_url", server.URL)
		cfg.SetInTest("api_key", "existing-intake-key")

		got, err := GetWorkloadToken(context.Background(), cfg, provider, authConfig, request, "")
		assert.Empty(t, got)
		require.EqualError(t, err, "workload token request failed (HTTP 403): PAR enrollment is not enabled on a matching intake mapping")
		assert.NotContains(t, err.Error(), tok)
		assert.Equal(t, "existing-intake-key", cfg.GetString("api_key"))
	})
}
