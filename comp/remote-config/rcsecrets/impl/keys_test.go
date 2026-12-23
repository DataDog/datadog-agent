// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package rcsecretsimpl

import (
	"crypto/hpke"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
)

const testProduct = "ndm"

func newTestKeyStore(t *testing.T, limit int) (*keyStore, *time.Time) {
	now := time.Unix(1_800_000_000, 0)
	store := newKeyStore(logmock.New(t))
	store.max = limit
	store.now = func() time.Time { return now }
	return store, &now
}

func sealTo(t *testing.T, publicKey, info, plaintext []byte) []byte {
	t.Helper()
	pk, err := kem.NewPublicKey(publicKey)
	require.NoError(t, err)
	ciphertext, err := hpke.Seal(pk, kdf, aead, info, plaintext)
	require.NoError(t, err)
	return ciphertext
}

func newKey(t *testing.T, store *keyStore, contextID string) []byte {
	t.Helper()
	key, err := store.NewEncryptionKey(testProduct, contextID)
	require.NoError(t, err)
	return key.PublicKey
}

func TestComponentIssuesKeys(t *testing.T) {
	key, err := NewComponent(Requires{Log: logmock.New(t)}).Comp.NewEncryptionKey(testProduct, "ctx-1")
	require.NoError(t, err)
	require.Equal(t, keyType, key.Type)
	require.Equal(t, keyValidity, key.Validity)
	_, err = kem.NewPublicKey(key.PublicKey)
	require.NoError(t, err)
}

func TestKeyGenerationIsLoggedWithoutSecrets(t *testing.T) {
	var logged []string
	store := newKeyStore(&capturingLogger{Component: logmock.New(t), lines: &logged})

	publicKey := newKey(t, store, "ctx-secret-id")
	require.Len(t, logged, 1)
	require.Contains(t, logged[0], "product="+testProduct)
	require.Contains(t, logged[0], fmt.Sprintf("public_key_size=%d", len(publicKey)))
	require.Contains(t, logged[0], "public_key_fingerprint="+publicKeyFingerprint(publicKey))
	require.Contains(t, logged[0], "live_keys=1")
	require.NotContains(t, logged[0], "ctx-secret-id")
	require.NotContains(t, logged[0], string(publicKey))
}

type capturingLogger struct {
	log.Component
	lines *[]string
}

func (l *capturingLogger) Infof(format string, args ...interface{}) {
	*l.lines = append(*l.lines, fmt.Sprintf(format, args...))
}

func TestKeyRoundTrip(t *testing.T) {
	store, _ := newTestKeyStore(t, maxLiveKeys)
	publicKey := newKey(t, store, "ctx-1")

	// Every secret of a delivery is sealed to the same key with its own info.
	first := sealTo(t, publicKey, []byte("secret-1"), []byte("community-string"))
	second := sealTo(t, publicKey, []byte("secret-2"), []byte("auth-key"))

	opener, err := store.take(testProduct, "ctx-1")
	require.NoError(t, err)
	plaintext, err := opener.open([]byte("secret-1"), first)
	require.NoError(t, err)
	require.Equal(t, []byte("community-string"), plaintext)
	plaintext, err = opener.open([]byte("secret-2"), second)
	require.NoError(t, err)
	require.Equal(t, []byte("auth-key"), plaintext)
}

func TestKeyRejectsWrongInfo(t *testing.T) {
	store, _ := newTestKeyStore(t, maxLiveKeys)
	ciphertext := sealTo(t, newKey(t, store, "ctx-1"), []byte("secret-1"), []byte("community-string"))

	opener, err := store.take(testProduct, "ctx-1")
	require.NoError(t, err)
	_, err = opener.open([]byte("secret-2"), ciphertext)
	require.Error(t, err)
}

func TestKeyIsSingleUse(t *testing.T) {
	store, _ := newTestKeyStore(t, maxLiveKeys)
	newKey(t, store, "ctx-1")

	_, err := store.take(testProduct, "ctx-1")
	require.NoError(t, err)
	_, err = store.take(testProduct, "ctx-1")
	require.ErrorIs(t, err, errKeyNotFound)
}

func TestKeyIsScopedToProductAndContext(t *testing.T) {
	store, _ := newTestKeyStore(t, maxLiveKeys)
	newKey(t, store, "ctx-1")

	_, err := store.take("other", "ctx-1")
	require.ErrorIs(t, err, errKeyNotFound)
	_, err = store.take(testProduct, "ctx-2")
	require.ErrorIs(t, err, errKeyNotFound)
	_, err = store.take(testProduct, "ctx-1")
	require.NoError(t, err)
}

func TestKeyExpires(t *testing.T) {
	store, now := newTestKeyStore(t, maxLiveKeys)
	newKey(t, store, "ctx-1")

	*now = now.Add(keyValidity)
	_, err := store.take(testProduct, "ctx-1")
	require.ErrorIs(t, err, errKeyExpired)
	_, err = store.take(testProduct, "ctx-1")
	require.ErrorIs(t, err, errKeyNotFound, "an expired key must be discarded")
}

func TestKeyIsDiscardedWhenItExpires(t *testing.T) {
	store := newKeyStore(logmock.New(t))
	store.max = 1
	store.validity = 10 * time.Millisecond
	newKey(t, store, "ctx-1")

	require.Eventually(t, func() bool {
		store.mu.Lock()
		defer store.mu.Unlock()
		return len(store.keys) == 0
	}, 5*time.Second, 5*time.Millisecond)
	_, err := store.NewEncryptionKey(testProduct, "ctx-2")
	require.NoError(t, err, "an expired key frees its slot")
}

func TestStaleTimerKeepsNewerKey(t *testing.T) {
	store, _ := newTestKeyStore(t, maxLiveKeys)
	id := keyID{product: testProduct, contextID: "ctx-1"}
	newKey(t, store, "ctx-1")
	store.mu.Lock()
	stale := store.keys[id]
	store.mu.Unlock()
	newerKey := newKey(t, store, "ctx-1")

	// The replaced key's timer can fire after replacement despite Stop.
	store.expire(id, stale)
	opener, err := store.take(testProduct, "ctx-1")
	require.NoError(t, err, "a stale timer must not remove the newer key")
	_, err = opener.open(nil, sealTo(t, newerKey, nil, []byte("secret")))
	require.NoError(t, err)

	store.expire(id, stale)
	require.Empty(t, store.keys)
}

func TestKeyReplacesPreviousKeyForSameDelivery(t *testing.T) {
	store, _ := newTestKeyStore(t, 1)
	oldKey := newKey(t, store, "ctx-1")
	newerKey, err := store.NewEncryptionKey(testProduct, "ctx-1")
	require.NoError(t, err, "replacing a key must not count against the limit")
	require.NotEqual(t, oldKey, newerKey.PublicKey)

	opener, err := store.take(testProduct, "ctx-1")
	require.NoError(t, err)
	_, err = opener.open(nil, sealTo(t, oldKey, nil, []byte("secret")))
	require.Error(t, err)
	_, err = opener.open(nil, sealTo(t, newerKey.PublicKey, nil, []byte("secret")))
	require.NoError(t, err)
}

func TestKeyLimit(t *testing.T) {
	store, _ := newTestKeyStore(t, 2)
	newKey(t, store, "ctx-1")
	newKey(t, store, "ctx-2")
	_, err := store.NewEncryptionKey(testProduct, "ctx-3")
	require.ErrorIs(t, err, errTooManyKeys)

	_, err = store.take(testProduct, "ctx-1")
	require.NoError(t, err)
	_, err = store.NewEncryptionKey(testProduct, "ctx-3")
	require.NoError(t, err, "a taken key frees its slot")
}

func TestKeyConcurrentTakeSucceedsOnce(t *testing.T) {
	store := newKeyStore(logmock.New(t))
	const deliveries, takers = 8, 4

	var wg sync.WaitGroup
	taken := make([]atomic.Int32, deliveries)
	for i := range deliveries {
		contextID := fmt.Sprintf("ctx-%d", i)
		newKey(t, store, contextID)
		for range takers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if _, err := store.take(testProduct, contextID); err == nil {
					taken[i].Add(1)
				}
			}()
		}
	}
	wg.Wait()
	for i := range taken {
		require.Equal(t, int32(1), taken[i].Load(), "delivery %d", i)
	}
}
