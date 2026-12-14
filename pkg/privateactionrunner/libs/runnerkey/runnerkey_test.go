// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package runnerkey

import (
	"context"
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

func TestIDIsPublicKeyDigest(t *testing.T) {
	// dd-source's runnerkey test checks the same vector, so both sides derive the same ID.
	hpkeKey, err := hpke.MLKEM768P256().DeriveKeyPair([]byte("runnerkey test vector input keying material"))
	require.NoError(t, err)
	assert.Equal(t, "Z8xg00E81YeARSaQI1qfrcSYRKS7acgGfvfKZ42tlyM", newKey(hpkeKey).ID())
}

func TestSealToEncodedPublicKeyOpensWithPrivateKey(t *testing.T) {
	key, err := Generate()
	require.NoError(t, err)

	raw, err := base64.RawURLEncoding.DecodeString(key.EncodedPublicKey())
	require.NoError(t, err)
	publicKey, err := hpke.MLKEM768P256().NewPublicKey(raw)
	require.NoError(t, err)

	sealed, err := hpke.Seal(publicKey, hpke.HKDFSHA256(), hpke.AES256GCM(), HPKEInfo, []byte("secret"))
	require.NoError(t, err)
	opened, err := hpke.Open(key.HPKEPrivateKey(), hpke.HKDFSHA256(), hpke.AES256GCM(), HPKEInfo, sealed)
	require.NoError(t, err)
	assert.Equal(t, "secret", string(opened))
}

func TestOpen(t *testing.T) {
	key, err := Generate()
	require.NoError(t, err)
	publicKey := key.HPKEPrivateKey().PublicKey()

	sealed, err := hpke.Seal(publicKey, hpke.HKDFSHA256(), hpke.AES256GCM(), HPKEInfo, []byte("secret"))
	require.NoError(t, err)
	opened, err := key.Open(sealed)
	require.NoError(t, err)
	assert.Equal(t, "secret", string(opened))

	tampered := append([]byte(nil), sealed...)
	tampered[len(tampered)-1] ^= 0xff
	_, err = key.Open(tampered)
	assert.Error(t, err)

	otherInfo, err := hpke.Seal(publicKey, hpke.HKDFSHA256(), hpke.AES256GCM(), []byte("other-info"), []byte("secret"))
	require.NoError(t, err)
	_, err = key.Open(otherInfo)
	assert.Error(t, err)

	otherKey, err := Generate()
	require.NoError(t, err)
	_, err = otherKey.Open(sealed)
	assert.Error(t, err)
}

func TestDecodeRejectsInvalidInput(t *testing.T) {
	_, err := Decode("not base64!")
	assert.Error(t, err)
	// A P-256 JWK, the format of earlier builds, is not a key of this suite.
	_, err = Decode(base64.RawURLEncoding.EncodeToString([]byte(`{"kty":"EC","crv":"P-256"}`)))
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

	t.Run("a slow reload does not block lookups of the held key", func(t *testing.T) {
		reloading := make(chan struct{})
		release := make(chan struct{})
		keyring := NewKeyring(held, func(context.Context) (*Key, error) {
			close(reloading)
			<-release
			return nil, nil
		})
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, _ = keyring.Lookup(context.Background(), other.ID())
		}()
		<-reloading

		got, err := keyring.Lookup(context.Background(), held.ID())
		require.NoError(t, err)
		assert.Same(t, held, got)
		close(release)
		<-done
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
