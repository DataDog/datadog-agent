// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package delegatedauthimpl

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/comp/core/delegatedauth/api"
	cloudauthconfig "github.com/DataDog/datadog-agent/comp/core/delegatedauth/api/cloudauth/config"
	"github.com/DataDog/datadog-agent/comp/core/delegatedauth/common"
	delegatedauth "github.com/DataDog/datadog-agent/comp/core/delegatedauth/def"
	"github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/util/scrubber"
)

const oidcTestOrgUUID = "11111111-2222-3333-4444-555555555555"

func oidcTestJWT(t *testing.T, aud, jti string) string {
	t.Helper()
	encode := func(v any) string {
		b, err := json.Marshal(v)
		require.NoError(t, err)
		return base64.RawURLEncoding.EncodeToString(b)
	}
	claims := map[string]any{"aud": aud, "exp": time.Now().Add(time.Hour).Unix(), "jti": jti}
	return encode(map[string]string{"alg": "RS256"}) + "." + encode(claims) + ".c2lnbmF0dXJl"
}

type fakeIntakeKeyServer struct {
	*httptest.Server
	mu     sync.Mutex
	proofs []string
	keys   map[string]string
}

func newFakeIntakeKeyServer(t *testing.T) *fakeIntakeKeyServer {
	f := &fakeIntakeKeyServer{keys: map[string]string{}}
	f.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v2/intake-key" {
			http.NotFound(w, r)
			return
		}
		proof := r.Header.Get("Authorization")
		f.mu.Lock()
		f.proofs = append(f.proofs, proof)
		key, ok := f.keys[proof]
		f.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		fmt.Fprintf(w, `{"data":{"attributes":{"api_key":%q}}}`, key)
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeIntakeKeyServer) accept(token, key string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.keys["Delegated oidc-"+token] = key
}

func (f *fakeIntakeKeyServer) received() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.proofs...)
}

func writeOIDCToken(t *testing.T, path, token string) {
	t.Helper()
	require.NoError(t, os.WriteFile(path+".tmp", []byte(token), 0o600))
	require.NoError(t, os.Rename(path+".tmp", path))
}

// Covers the real provider, the HTTPS intake-key exchange, and API key writeback.
func TestOIDCExchangeRotationAndRefusal(t *testing.T) {
	server := newFakeIntakeKeyServer(t)
	config := mock.New(t)
	config.SetInTest("dd_url", server.URL)
	api.TrustOIDCExchangeCertificate(t, server.Certificate())

	path := filepath.Join(t.TempDir(), "token")
	first := oidcTestJWT(t, "datadog/"+oidcTestOrgUUID, "first")
	server.accept(first, "first-key")
	writeOIDCToken(t, path, first)

	comp := NewComponent().Comp.(*delegatedAuthComponent)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second) //nolint:usetesting
		defer cancel()
		require.NoError(t, comp.replaceInstance(ctx, "api_key", nil))
	})
	require.NoError(t, comp.AddInstance(t.Context(), delegatedauth.InstanceParams{
		Config: config, OrgUUID: oidcTestOrgUUID, APIKeyConfigKey: "api_key", RefreshInterval: 60,
		ProviderConfig: &cloudauthconfig.OIDCProviderConfig{TokenFile: path},
	}))
	require.Equal(t, []string{"Delegated oidc-" + first}, server.received())
	require.Equal(t, "first-key", config.GetString("api_key"))
	instance := comp.instances["api_key"]
	require.Equal(t, "oidc", instance.providerName)

	second := oidcTestJWT(t, "datadog/"+oidcTestOrgUUID, "second")
	server.accept(second, "second-key")
	writeOIDCToken(t, path, second)
	_, _, err := comp.refreshAndWriteAPIKey(t.Context(), instance)
	require.NoError(t, err)
	require.Equal(t, "Delegated oidc-"+second, server.received()[1])
	require.Equal(t, "second-key", config.GetString("api_key"))

	// A token scoped elsewhere is refused locally and never reaches the exchange.
	writeOIDCToken(t, path, oidcTestJWT(t, "https://other.example", "unscoped"))
	_, _, err = comp.refreshAndWriteAPIKey(t.Context(), instance)
	require.ErrorContains(t, err, "not scoped to Datadog")
	require.Len(t, server.received(), 2)
	require.Equal(t, "second-key", config.GetString("api_key"))
	// A denied exchange (mapping removed) keeps the last fetched key.
	denied := oidcTestJWT(t, "datadog/"+oidcTestOrgUUID, "denied")
	writeOIDCToken(t, path, denied)
	_, _, err = comp.refreshAndWriteAPIKey(t.Context(), instance)
	require.Error(t, err)
	require.Equal(t, "Delegated oidc-"+denied, server.received()[2])
	require.Equal(t, "second-key", config.GetString("api_key"))
}

func TestOIDCInvalidConfigFailsAddInstance(t *testing.T) {
	config := mock.New(t)
	comp := NewComponent().Comp.(*delegatedAuthComponent)
	err := comp.AddInstance(t.Context(), delegatedauth.InstanceParams{
		Config: config, OrgUUID: oidcTestOrgUUID, APIKeyConfigKey: "api_key", RefreshInterval: 60,
		ProviderConfig: &cloudauthconfig.OIDCProviderConfig{TokenFile: "relative/token"},
	})
	require.ErrorContains(t, err, "absolute path")
}

func TestOIDCWorkloadTokenPAREnrollment(t *testing.T) {
	var mu sync.Mutex
	var workloadProofs []string
	var workloadBodies []common.WorkloadTokenRequest
	allowedWorkloadTokens := map[string]string{}

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/intake-key":
			fmt.Fprint(w, `{"data":{"attributes":{"api_key":"intake-key-1"}}}`)
		case r.Method == http.MethodPost && r.URL.RequestURI() == "/api/v2/delegated-token?token_type=workload":
			proof := r.Header.Get("Authorization")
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

			mu.Lock()
			workloadProofs = append(workloadProofs, proof)
			workloadBodies = append(workloadBodies, body.Data.Attributes)
			tok, ok := allowedWorkloadTokens[proof]
			mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusForbidden)
				fmt.Fprint(w, `{"errors":[{"title":"Forbidden","detail":"PAR enrollment is not enabled on a matching intake mapping"}]}`)
				return
			}
			fmt.Fprintf(w, `{"data":{"type":"token","attributes":{"access_token":%q}}}`, tok)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	api.TrustOIDCExchangeCertificate(t, server.Certificate())

	config := mock.New(t)
	config.SetInTest("dd_url", server.URL)

	path := filepath.Join(t.TempDir(), "token")
	first := oidcTestJWT(t, "datadog/"+oidcTestOrgUUID, "first")
	second := oidcTestJWT(t, "datadog/"+oidcTestOrgUUID, "second")
	denied := oidcTestJWT(t, "datadog/"+oidcTestOrgUUID, "denied")
	allowedWorkloadTokens["Delegated oidc-"+first] = "par-workload-token-1"
	allowedWorkloadTokens["Delegated oidc-"+second] = "par-workload-token-2"
	writeOIDCToken(t, path, first)

	comp := NewComponent().Comp.(*delegatedAuthComponent)
	t.Cleanup(func() { require.NoError(t, comp.replaceInstance(context.Background(), "api_key", nil)) })
	require.NoError(t, comp.AddInstance(context.Background(), delegatedauth.InstanceParams{
		Config: config, OrgUUID: oidcTestOrgUUID, APIKeyConfigKey: "api_key", RefreshInterval: 60,
		ProviderConfig: &cloudauthconfig.OIDCProviderConfig{TokenFile: path},
	}))
	require.Equal(t, "intake-key-1", config.GetString("api_key"))

	req := common.WorkloadTokenRequest{
		Grants:        []string{"par_enrollment"},
		JWKThumbprint: strings.Repeat("A", 43),
	}

	// Positive PAR enrollment exchange with runner-key thumbprint.
	got, err := comp.GetWorkloadToken(context.Background(), "api_key", req)
	require.NoError(t, err)
	require.Equal(t, "par-workload-token-1", got)

	// Rotated token file is re-read on the next workload-token exchange.
	writeOIDCToken(t, path, second)
	got, err = comp.GetWorkloadToken(context.Background(), "api_key", req)
	require.NoError(t, err)
	require.Equal(t, "par-workload-token-2", got)

	// An unscoped token is refused locally before reaching ETS.
	writeOIDCToken(t, path, oidcTestJWT(t, "https://other.example", "unscoped"))
	_, err = comp.GetWorkloadToken(context.Background(), "api_key", req)
	require.ErrorContains(t, err, "not scoped to Datadog")

	// A denied/disabled mapping returns a clear 403 error without disturbing intake state.
	writeOIDCToken(t, path, denied)
	_, err = comp.GetWorkloadToken(context.Background(), "api_key", req)
	require.ErrorContains(t, err, "HTTP 403")
	require.ErrorContains(t, err, "PAR enrollment is not enabled")
	require.NotContains(t, err.Error(), denied)

	mu.Lock()
	require.Equal(t, []string{
		"Delegated oidc-" + first,
		"Delegated oidc-" + second,
		"Delegated oidc-" + denied,
	}, workloadProofs)
	require.Equal(t, []common.WorkloadTokenRequest{req, req, req}, workloadBodies)
	mu.Unlock()

	require.Equal(t, "intake-key-1", config.GetString("api_key"))
	require.Zero(t, comp.instances["api_key"].consecutiveFailures)

	// Scrubber redacts OIDC proofs if logged alongside the workload-token endpoint.
	logLine := "failed workload exchange at /api/v2/delegated-token?token_type=workload with oidc-" + first + ": 403"
	scrubbed, err := scrubber.ScrubBytes([]byte(logLine))
	require.NoError(t, err)
	require.Equal(t, "failed workload exchange at /api/v2/delegated-token?token_type=workload with oidc-********: 403", string(scrubbed))

	headerLine := "POST /api/v2/delegated-token?token_type=workload Authorization: Delegated oidc-" + first
	scrubbedHeader, err := scrubber.ScrubBytes([]byte(headerLine))
	require.NoError(t, err)
	require.NotContains(t, string(scrubbedHeader), first)
}
