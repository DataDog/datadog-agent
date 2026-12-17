// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package encryptioncontext

import (
	"crypto/ecdh"
	"crypto/hpke"
	"encoding/base64"
	"encoding/json"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSealResponse(t *testing.T) {
	privateKey, err := hpke.DHKEM(ecdh.P256()).GenerateKey()
	require.NoError(t, err)
	publicKey, err := ParseResponseKey(ResponseKey{
		KeyType:   KeyTypeHPKE,
		PublicKey: base64.StdEncoding.EncodeToString(privateKey.PublicKey().Bytes()),
	})
	require.NoError(t, err)

	sealed, err := SealResponse(publicKey, []byte(`{"access_token":"secret"}`))
	require.NoError(t, err)
	ciphertext, err := base64.StdEncoding.DecodeString(sealed)
	require.NoError(t, err)
	plaintext, err := hpke.Open(privateKey, hpke.HKDFSHA256(), hpke.AES256GCM(), responseHPKEInfo, ciphertext)
	require.NoError(t, err)
	require.Equal(t, `{"access_token":"secret"}`, string(plaintext))

	// A response can't be opened as a task input, and the other way around.
	_, err = hpke.Open(privateKey, hpke.HKDFSHA256(), hpke.AES256GCM(), hpkeInfo, ciphertext)
	require.Error(t, err)
}

func TestParseResponseKeyRejectsInvalidKeys(t *testing.T) {
	for name, key := range map[string]ResponseKey{
		"key type":   {KeyType: "rsa", PublicKey: "AA=="},
		"base64":     {KeyType: KeyTypeHPKE, PublicKey: "%%%"},
		"key length": {KeyType: KeyTypeHPKE, PublicKey: "AA=="},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ParseResponseKey(key)
			require.Error(t, err)
		})
	}
}

func TestSealOAuth2TokenResponse(t *testing.T) {
	privateKey, err := hpke.DHKEM(ecdh.P256()).GenerateKey()
	require.NoError(t, err)
	publicKey, err := ParseResponseKey(ResponseKey{
		KeyType:   KeyTypeHPKE,
		PublicKey: base64.StdEncoding.EncodeToString(privateKey.PublicKey().Bytes()),
	})
	require.NoError(t, err)
	plaintext, err := json.Marshal(OAuth2TokenResponse{Version: OAuth2TokenResponseVersion, TaskID: "task-1", Status: 200, Body: `{"access_token":"at"}`})
	require.NoError(t, err)
	require.JSONEq(t, `{"v":1,"task_id":"task-1","status":200,"body":"{\"access_token\":\"at\"}"}`, string(plaintext))

	sealed, err := SealOAuth2TokenResponse(publicKey, plaintext)
	require.NoError(t, err)
	ciphertext, err := base64.StdEncoding.DecodeString(sealed)
	require.NoError(t, err)
	opened, err := hpke.Open(privateKey, hpke.HKDFSHA256(), hpke.AES256GCM(), []byte("dd-par-oauth2-token-response"), ciphertext)
	require.NoError(t, err)
	require.Equal(t, plaintext, opened)

	for _, info := range [][]byte{responseHPKEInfo, hpkeInfo} {
		_, err = hpke.Open(privateKey, hpke.HKDFSHA256(), hpke.AES256GCM(), info, ciphertext)
		require.Error(t, err)
	}
}

// The same vector is checked by the opening side in wf-actions-server.
func TestOAuth2TokenResponseGoldenVector(t *testing.T) {
	raw, err := os.ReadFile("testdata/oauth2_token_response_vector.json")
	require.NoError(t, err)
	var vector struct {
		PrivateKey string `json:"private_key_b64"`
		PublicKey  string `json:"public_key_b64"`
		TaskID     string `json:"task_id"`
		Sealed     string `json:"sealed_b64"`
		Plaintext  string `json:"plaintext_json"`
	}
	require.NoError(t, json.Unmarshal(raw, &vector))

	keyBytes, err := base64.StdEncoding.DecodeString(vector.PrivateKey)
	require.NoError(t, err)
	privateKey, err := hpke.DHKEM(ecdh.P256()).NewPrivateKey(keyBytes)
	require.NoError(t, err)
	require.Equal(t, vector.PublicKey, base64.StdEncoding.EncodeToString(privateKey.PublicKey().Bytes()))
	ciphertext, err := base64.StdEncoding.DecodeString(vector.Sealed)
	require.NoError(t, err)
	opened, err := hpke.Open(privateKey, hpke.HKDFSHA256(), hpke.AES256GCM(), oauth2TokenResponseHPKEInfo, ciphertext)
	require.NoError(t, err)
	require.Equal(t, vector.Plaintext, string(opened))

	var response OAuth2TokenResponse
	require.NoError(t, json.Unmarshal(opened, &response))
	require.Equal(t, OAuth2TokenResponse{
		Version: 1, TaskID: vector.TaskID, Status: 200,
		Body: `{"access_token":"at-test","refresh_token":"rt-test","expires_in":300}`,
	}, response)

	// A fresh seal to the vector's public key opens the same way.
	publicKey, err := ParseResponseKey(ResponseKey{KeyType: KeyTypeHPKE, PublicKey: vector.PublicKey})
	require.NoError(t, err)
	resealed, err := SealOAuth2TokenResponse(publicKey, opened)
	require.NoError(t, err)
	ciphertext, err = base64.StdEncoding.DecodeString(resealed)
	require.NoError(t, err)
	reopened, err := hpke.Open(privateKey, hpke.HKDFSHA256(), hpke.AES256GCM(), oauth2TokenResponseHPKEInfo, ciphertext)
	require.NoError(t, err)
	require.Equal(t, opened, reopened)
}
