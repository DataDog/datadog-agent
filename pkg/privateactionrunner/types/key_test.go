// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package types

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/pem"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	privateactionspb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/privateactionrunner/privateactions"
)

func TestKeyTypeToPbKeyType(t *testing.T) {
	tests := []struct {
		keyType KeyType
		want    privateactionspb.KeyType
	}{
		{keyType: KeyTypeX509RSA, want: privateactionspb.KeyType_X509_RSA},
		{keyType: KeyTypeED25519, want: privateactionspb.KeyType_ED25519},
		{keyType: KeyTypeECDSA_P256, want: privateactionspb.KeyType_ECDSA_P256},
		{keyType: KeyType("UNKNOWN"), want: privateactionspb.KeyType_KEY_TYPE_UNKNOWN},
	}

	for _, tt := range tests {
		t.Run(string(tt.keyType), func(t *testing.T) {
			assert.Equal(t, tt.want, tt.keyType.ToPbKeyType())
		})
	}
}

func TestECDSAP256KeyVerify(t *testing.T) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	// The verifier passes SHA256(envelope.Data); Remote Config signs SHA256 of that.
	prehashed := sha256.Sum256([]byte("envelope payload"))
	doubleHash := sha256.Sum256(prehashed[:])
	key := ECDSAP256Key{KeyType: KeyTypeECDSA_P256, Key: &priv.PublicKey}

	t.Run("double-SHA-256 signature verifies", func(t *testing.T) {
		sig, err := ecdsa.SignASN1(rand.Reader, priv, doubleHash[:])
		require.NoError(t, err)
		require.NoError(t, key.Verify(prehashed[:], sig))
	})

	t.Run("single-SHA-256 signature fails", func(t *testing.T) {
		sig, err := ecdsa.SignASN1(rand.Reader, priv, prehashed[:])
		require.NoError(t, err)
		require.EqualError(t, key.Verify(prehashed[:], sig), "invalid signature")
	})

	t.Run("nil public key fails without panic", func(t *testing.T) {
		nilKey := ECDSAP256Key{KeyType: KeyTypeECDSA_P256}
		require.EqualError(t, nilKey.Verify(prehashed[:], nil), "invalid signature")
	})
}

func TestNewTaskVerificationKeyECDSAP256(t *testing.T) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	for _, tc := range []struct {
		name string
		key  DecodedKey
	}{
		{name: "pointer", key: &ECDSAP256Key{KeyType: KeyTypeECDSA_P256, Key: &priv.PublicKey}},
		{name: "value", key: ECDSAP256Key{KeyType: KeyTypeECDSA_P256, Key: &priv.PublicKey}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := NewTaskVerificationKey("ecdsa-1", tc.key, nil)
			require.NoError(t, err)
			assert.Equal(t, KeyTypeECDSA_P256, got.KeyType)

			block, _ := pem.Decode([]byte(got.PEM))
			require.NotNil(t, block)
			assert.Equal(t, "PUBLIC KEY", block.Type)
			parsed, err := x509.ParsePKIXPublicKey(block.Bytes)
			require.NoError(t, err)
			assert.True(t, priv.PublicKey.Equal(parsed))
		})
	}

	var nilPtr *ECDSAP256Key
	for _, tc := range []struct {
		name string
		key  DecodedKey
	}{
		{name: "typed nil pointer", key: nilPtr},
		{name: "pointer with nil key", key: &ECDSAP256Key{KeyType: KeyTypeECDSA_P256}},
		{name: "value with nil key", key: ECDSAP256Key{KeyType: KeyTypeECDSA_P256}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NewTaskVerificationKey("ecdsa-1", tc.key, nil)
			require.EqualError(t, err, "verification public key is nil")
		})
	}
}
