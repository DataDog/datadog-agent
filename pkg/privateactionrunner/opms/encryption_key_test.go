// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package opms

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	par "github.com/DataDog/datadog-agent/pkg/privateactionrunner"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/adapters/config"
	parconfigmock "github.com/DataDog/datadog-agent/pkg/privateactionrunner/adapters/config/mock"
	app "github.com/DataDog/datadog-agent/pkg/privateactionrunner/adapters/constants"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/libs/runnerkey"
)

func TestRegisterEncryptionKey(t *testing.T) {
	key, err := runnerkey.Generate()
	require.NoError(t, err)

	var gotPath, gotAuthorization, gotRunnerJWT string
	var gotBody RegisterEncryptionKeyRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuthorization = r.Header.Get("Authorization")
		gotRunnerJWT = r.Header.Get(app.JwtHeaderName)
		require.NoError(t, json.NewDecoder(r.Body).Decode(&gotBody))
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	// Configured extra headers cannot replace the workload credential.
	client.config = config.New(parconfigmock.New(map[string]any{
		par.RunnerURL:        srv.URL,
		par.OPMSExtraHeaders: map[string]string{"Authorization": "Bearer other"},
	}))
	require.NoError(t, client.registerEncryptionKey(context.Background(), key, "workload-token"))

	assert.Equal(t, registerEncryptionKeyPath, gotPath)
	assert.Equal(t, "Bearer workload-token", gotAuthorization)
	assert.Empty(t, gotRunnerJWT, "the identity-signed runner JWT is not sent")
	assert.Equal(t, "encryption_key", gotBody.Data.Type)
	assert.Equal(t, key.ID(), gotBody.Data.ID)
	assert.Equal(t, "test-runner", gotBody.Data.Attributes.RunnerID)
	assert.Equal(t, runnerkey.KeyType, gotBody.Data.Attributes.KeyType)
	assert.Equal(t, key.EncodedPublicKey(), gotBody.Data.Attributes.PublicKey)

	// The proof is signed with the identity key and names the runner, the key and the token.
	claims := jwt.MapClaims{}
	parsed, err := jwt.ParseWithClaims(gotBody.Data.Attributes.Proof, claims, func(*jwt.Token) (any, error) {
		return &client.privateKey.PublicKey, nil
	}, jwt.WithValidMethods([]string{"ES256"}))
	require.NoError(t, err)
	assert.Equal(t, RegistrationProofType, parsed.Header["typ"])
	assert.Equal(t, "test-runner", claims["runner_id"])
	assert.Equal(t, key.ID(), claims["encryption_key_id"])
	digest := sha256.Sum256([]byte("workload-token"))
	assert.Equal(t, base64.RawURLEncoding.EncodeToString(digest[:]), claims["workload_token_hash"])
}

func TestRegistrationProofDoesNotVerifyWithAnotherKey(t *testing.T) {
	identityKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	otherKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	proof, err := RegistrationProof(identityKey, "runner", "key-id", "workload-token", time.Now())
	require.NoError(t, err)

	_, err = jwt.Parse(proof, func(*jwt.Token) (any, error) { return &otherKey.PublicKey, nil }, jwt.WithValidMethods([]string{"ES256"}))
	require.Error(t, err)
}

func TestRegisterEncryptionKeyRequiresWorkloadToken(t *testing.T) {
	key, err := runnerkey.Generate()
	require.NoError(t, err)
	called := false
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true }))
	defer srv.Close()

	require.Error(t, newTestClient(t, srv).registerEncryptionKey(context.Background(), key, ""))
	assert.False(t, called)
}

func TestRegisterEncryptionKeyDoesNotFollowRedirects(t *testing.T) {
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

	err = newTestClient(t, srv).registerEncryptionKey(context.Background(), key, "workload-token")
	var httpErr *HTTPError
	require.ErrorAs(t, err, &httpErr)
	assert.Equal(t, http.StatusNotFound, httpErr.StatusCode)
}
