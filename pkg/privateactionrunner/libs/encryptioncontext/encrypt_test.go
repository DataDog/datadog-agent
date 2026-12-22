// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package encryptioncontext

import (
	"crypto/ecdh"
	"crypto/hpke"
	"encoding/base64"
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
