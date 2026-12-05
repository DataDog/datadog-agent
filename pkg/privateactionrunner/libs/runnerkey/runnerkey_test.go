// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package runnerkey

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/hpke"
	"encoding/base64"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEncodeDecodeRoundTrip(t *testing.T) {
	key, err := Generate()
	require.NoError(t, err)

	encoded, err := key.Encode()
	require.NoError(t, err)
	decoded, err := Decode(encoded)
	require.NoError(t, err)

	assert.Equal(t, key.ID(), decoded.ID())
	original, err := key.HPKEPrivateKey().Bytes()
	require.NoError(t, err)
	roundTripped, err := decoded.HPKEPrivateKey().Bytes()
	require.NoError(t, err)
	assert.Equal(t, original, roundTripped)
}

func TestIDIsPublicKeyThumbprint(t *testing.T) {
	key, err := Generate()
	require.NoError(t, err)

	jwk := key.PublicJWK()
	assert.True(t, jwk.IsPublic())
	assert.Equal(t, "enc", jwk.Use)
	assert.Equal(t, key.ID(), jwk.KeyID)
	thumbprint, err := jwk.Thumbprint(crypto.SHA256)
	require.NoError(t, err)
	assert.Equal(t, base64.RawURLEncoding.EncodeToString(thumbprint), key.ID())
}

func TestSealToPublicJWKOpensWithPrivateKey(t *testing.T) {
	key, err := Generate()
	require.NoError(t, err)

	jwk := key.PublicJWK()
	ecdsaPub, ok := jwk.Key.(*ecdsa.PublicKey)
	require.True(t, ok)
	ecdhPub, err := ecdsaPub.ECDH()
	require.NoError(t, err)
	publicKey, err := hpke.NewDHKEMPublicKey(ecdhPub)
	require.NoError(t, err)

	sealed, err := hpke.Seal(publicKey, hpke.HKDFSHA256(), hpke.AES256GCM(), HPKEInfo, []byte("secret"))
	require.NoError(t, err)
	opened, err := hpke.Open(key.HPKEPrivateKey(), hpke.HKDFSHA256(), hpke.AES256GCM(), HPKEInfo, sealed)
	require.NoError(t, err)
	assert.Equal(t, "secret", string(opened))
}

func TestDecodeRejectsInvalidInput(t *testing.T) {
	_, err := Decode("not base64!")
	assert.Error(t, err)
	_, err = Decode(base64.RawURLEncoding.EncodeToString([]byte(`{"kty":"oct","k":"AAAA"}`)))
	assert.Error(t, err)
}

func TestKeyringLookup(t *testing.T) {
	held, err := Generate()
	require.NoError(t, err)
	other, err := Generate()
	require.NoError(t, err)

	t.Run("held key", func(t *testing.T) {
		got, err := NewKeyring(held, nil).Lookup(context.Background(), held.ID())
		require.NoError(t, err)
		assert.Same(t, held, got)
	})

	t.Run("unknown key without reload", func(t *testing.T) {
		_, err := NewKeyring(held, nil).Lookup(context.Background(), other.ID())
		assert.ErrorContains(t, err, other.ID())
		assert.ErrorContains(t, err, held.ID())
	})

	t.Run("no key yet, reload finds it", func(t *testing.T) {
		calls := 0
		keyring := NewKeyring(nil, func(context.Context) (*Key, error) {
			calls++
			return other, nil
		})
		got, err := keyring.Lookup(context.Background(), other.ID())
		require.NoError(t, err)
		assert.Same(t, other, got)
		assert.Same(t, other, keyring.Current())
		assert.Equal(t, 1, calls)
	})

	t.Run("reload is rate limited", func(t *testing.T) {
		calls := 0
		now := time.Unix(1000, 0)
		keyring := NewKeyring(nil, func(context.Context) (*Key, error) {
			calls++
			return nil, nil
		})
		keyring.now = func() time.Time { return now }

		_, err := keyring.Lookup(context.Background(), other.ID())
		assert.ErrorContains(t, err, "has no encryption key")
		_, err = keyring.Lookup(context.Background(), other.ID())
		assert.Error(t, err)
		assert.Equal(t, 1, calls)

		now = now.Add(minReloadInterval)
		_, err = keyring.Lookup(context.Background(), other.ID())
		assert.Error(t, err)
		assert.Equal(t, 2, calls)
	})

	t.Run("reload error", func(t *testing.T) {
		keyring := NewKeyring(nil, func(context.Context) (*Key, error) {
			return nil, errors.New("boom")
		})
		_, err := keyring.Lookup(context.Background(), other.ID())
		assert.ErrorContains(t, err, "boom")
	})
}

func TestKeyringSetIfEmpty(t *testing.T) {
	first, err := Generate()
	require.NoError(t, err)
	second, err := Generate()
	require.NoError(t, err)

	keyring := NewKeyring(nil, nil)
	assert.Same(t, first, keyring.SetIfEmpty(first))
	assert.Same(t, first, keyring.SetIfEmpty(second), "a held key is kept")
	assert.Same(t, first, keyring.Current())
}
