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

	"github.com/go-jose/go-jose/v4"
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

	require.NoError(t, newTestClient(t, srv).registerEncryptionKey(context.Background(), key))

	assert.Equal(t, registerEncryptionKeyPath, gotPath)
	assert.Equal(t, "encryption_key", gotBody.Data.Type)
	assert.Equal(t, key.ID(), gotBody.Data.ID)
	assert.Equal(t, runnerkey.KeyType, gotBody.Data.Attributes.KeyType)
	var publicKey jose.JSONWebKey
	require.NoError(t, json.Unmarshal([]byte(gotBody.Data.Attributes.PublicKey), &publicKey))
	assert.True(t, publicKey.IsPublic())
	assert.Equal(t, key.ID(), publicKey.KeyID)
	assert.Equal(t, key.ID(), gotKeyIDClaim)
}

func TestRegisterEncryptionKeyReturnsHTTPError(t *testing.T) {
	key, err := runnerkey.Generate()
	require.NoError(t, err)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	err = newTestClient(t, srv).registerEncryptionKey(context.Background(), key)
	var httpErr *HTTPError
	require.ErrorAs(t, err, &httpErr)
	assert.Equal(t, http.StatusNotFound, httpErr.StatusCode)
}
