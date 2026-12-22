// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package types

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewTaskVerificationKeyRejectsMissingKeys(t *testing.T) {
	var nilRSA *X509RSAKey
	var nilED25519 *ED25519Key

	for _, tc := range []struct {
		name    string
		key     DecodedKey
		wantErr string
	}{
		{name: "typed nil RSA pointer", key: nilRSA, wantErr: "verification public key is nil"},
		{name: "RSA pointer with nil key", key: &X509RSAKey{KeyType: KeyTypeX509RSA}, wantErr: "verification public key is nil"},
		{name: "RSA value with nil key", key: X509RSAKey{KeyType: KeyTypeX509RSA}, wantErr: "verification public key is nil"},
		{name: "typed nil ED25519 pointer", key: nilED25519, wantErr: "verification public key is nil or malformed"},
		{name: "ED25519 pointer with empty key", key: &ED25519Key{KeyType: KeyTypeED25519}, wantErr: "verification public key is nil or malformed"},
		{name: "ED25519 value with empty key", key: ED25519Key{KeyType: KeyTypeED25519}, wantErr: "verification public key is nil or malformed"},
		{name: "ED25519 value with short key", key: ED25519Key{KeyType: KeyTypeED25519, Key: ed25519.PublicKey{1, 2, 3}}, wantErr: "verification public key is nil or malformed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := NewTaskVerificationKey("key-1", tc.key, nil)
			require.EqualError(t, err, tc.wantErr)
			assert.Nil(t, got)
		})
	}
}

func TestNewTaskVerificationKeyAcceptsValidKeys(t *testing.T) {
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	edPub, _, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)

	for _, tc := range []struct {
		name string
		key  DecodedKey
	}{
		{name: "RSA pointer", key: &X509RSAKey{KeyType: KeyTypeX509RSA, Key: &rsaKey.PublicKey}},
		{name: "RSA value", key: X509RSAKey{KeyType: KeyTypeX509RSA, Key: &rsaKey.PublicKey}},
		{name: "ED25519 pointer", key: &ED25519Key{KeyType: KeyTypeED25519, Key: edPub}},
		{name: "ED25519 value", key: ED25519Key{KeyType: KeyTypeED25519, Key: edPub}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := NewTaskVerificationKey("key-1", tc.key, nil)
			require.NoError(t, err)
			assert.Contains(t, got.PEM, "BEGIN PUBLIC KEY")
		})
	}
}

// Verify must not panic on a key that was never validated at decode time.
func TestVerifyRejectsMissingKeysWithoutPanic(t *testing.T) {
	for _, tc := range []struct {
		name string
		key  DecodedKey
	}{
		{name: "RSA with nil key", key: X509RSAKey{KeyType: KeyTypeX509RSA}},
		{name: "ED25519 with empty key", key: ED25519Key{KeyType: KeyTypeED25519}},
		{name: "ED25519 with short key", key: ED25519Key{KeyType: KeyTypeED25519, Key: ed25519.PublicKey{1, 2, 3}}},
		{name: "ECDSA P-256 with nil key", key: ECDSAP256Key{KeyType: KeyTypeECDSA_P256}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NotPanics(t, func() {
				assert.EqualError(t, tc.key.Verify([]byte("data"), []byte("signature")), "invalid signature")
			})
		})
	}
}
