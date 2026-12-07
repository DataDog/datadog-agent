// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package opms

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	app "github.com/DataDog/datadog-agent/pkg/privateactionrunner/adapters/constants"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/libs/runnerkey"
)

func TestRegisterEncryptionKey(t *testing.T) {
	key, err := runnerkey.Generate()
	require.NoError(t, err)

	var gotPath, gotKeyIDClaim string
	var gotBody RegisterEncryptionKeyRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		require.NoError(t, json.NewDecoder(r.Body).Decode(&gotBody))
		claims := jwt.MapClaims{}
		_, _, err := jwt.NewParser().ParseUnverified(r.Header.Get(app.JwtHeaderName), claims)
		require.NoError(t, err)
		gotKeyIDClaim, _ = claims[EncryptionKeyIDClaim].(string)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	require.NoError(t, newTestClient(t, srv).registerEncryptionKey(context.Background(), key, ""))

	assert.Equal(t, registerEncryptionKeyPath, gotPath)
	assert.Equal(t, "encryption_key", gotBody.Data.Type)
	assert.Equal(t, key.ID(), gotBody.Data.ID)
	assert.Equal(t, runnerkey.KeyType, gotBody.Data.Attributes.KeyType)
	assert.Equal(t, key.EncodedPublicKey(), gotBody.Data.Attributes.PublicKey)
	assert.Equal(t, key.ID(), gotKeyIDClaim)
}

func TestRegisterEncryptionKeyWithWorkloadToken(t *testing.T) {
	key, err := runnerkey.Generate()
	require.NoError(t, err)

	var gotPath, gotAuthorization, gotKeyIDClaim string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuthorization = r.Header.Get("Authorization")
		claims := jwt.MapClaims{}
		_, _, err := jwt.NewParser().ParseUnverified(r.Header.Get(app.JwtHeaderName), claims)
		require.NoError(t, err)
		gotKeyIDClaim, _ = claims[EncryptionKeyIDClaim].(string)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	// Configured extra headers cannot replace the workload credential.
	client.config.OpmsExtraHeaders = map[string]string{"Authorization": "Bearer other"}
	require.NoError(t, client.registerEncryptionKey(context.Background(), key, "workload-token"))

	assert.Equal(t, registerEncryptionKeyWorkloadPath, gotPath)
	assert.Equal(t, "Bearer workload-token", gotAuthorization)
	assert.Equal(t, key.ID(), gotKeyIDClaim, "the runner JWT is still sent")
}

func TestRegisterEncryptionKeyWithWorkloadTokenDoesNotFollowRedirects(t *testing.T) {
	key, err := runnerkey.Generate()
	require.NoError(t, err)
	redirected := false
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { redirected = true }))
	defer target.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer srv.Close()

	err = newTestClient(t, srv).registerEncryptionKey(context.Background(), key, "workload-token")
	var httpErr *HTTPError
	require.ErrorAs(t, err, &httpErr)
	assert.Equal(t, http.StatusTemporaryRedirect, httpErr.StatusCode)
	assert.False(t, redirected)
}

func TestRegisterEncryptionKeyReturnsHTTPError(t *testing.T) {
	key, err := runnerkey.Generate()
	require.NoError(t, err)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	err = newTestClient(t, srv).registerEncryptionKey(context.Background(), key, "")
	var httpErr *HTTPError
	require.ErrorAs(t, err, &httpErr)
	assert.Equal(t, http.StatusNotFound, httpErr.StatusCode)
}
