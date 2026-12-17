// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package rcsecretsimpl

import (
	"crypto/hpke"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"sync"
	"time"

	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	rcsecrets "github.com/DataDog/datadog-agent/comp/remote-config/rcsecrets/def"
	rcsecretsv1 "github.com/DataDog/libdd-rc/ffi-hosts/go/rcproto/magic_tunnel/remote_config/rc_secrets"
)

const (
	keyValidity = time.Minute
	// Each delivery prepares one key, so this bounds concurrent deliveries.
	maxLiveKeys = 32

	// TODO(RC-3274): use the named value once libdd-rc defines a KeyType for
	// HPKE MLKEM768-P256 / HKDF-SHA256 / AES-256-GCM.
	keyType = rcsecretsv1.KeyType(3)
)

// Secrets are sealed with HPKE (RFC 9180) to a hybrid post-quantum KEM;
// classical-only KEMs are not allowed for new key encapsulation.
var (
	kem  = hpke.MLKEM768P256()
	kdf  = hpke.HKDFSHA256()
	aead = hpke.AES256GCM()
)

var (
	errKeyNotFound = errors.New("secret encryption key not found")
	errKeyExpired  = errors.New("secret encryption key expired")
	errTooManyKeys = errors.New("too many secret encryption keys in use")
)

type keyID struct {
	product   string
	contextID string
}

type keyEntry struct {
	key     hpke.PrivateKey
	expires time.Time
	timer   *time.Timer
}

// keyStore holds the private half of each delivery's key pair in memory only.
// Keys are single use and short-lived, so a sealed secret can be opened at most
// once and only shortly after the backend asked for the key.
type keyStore struct {
	mu       sync.Mutex
	keys     map[keyID]*keyEntry
	validity time.Duration
	max      int
	now      func() time.Time
	logger   log.Component
}

func newKeyStore(logger log.Component) *keyStore {
	return &keyStore{
		keys:     make(map[keyID]*keyEntry),
		validity: keyValidity,
		max:      maxLiveKeys,
		now:      time.Now,
		logger:   logger,
	}
}

// NewEncryptionKey generates a key pair for one delivery and returns its public
// key. A new key for the same delivery replaces the previous one.
func (s *keyStore) NewEncryptionKey(product, contextID string) (rcsecrets.EncryptionKey, error) {
	key, err := kem.GenerateKey()
	if err != nil {
		return rcsecrets.EncryptionKey{}, err
	}
	liveKeys, err := s.add(keyID{product: product, contextID: contextID}, key)
	if err != nil {
		return rcsecrets.EncryptionKey{}, err
	}
	publicKey := key.PublicKey().Bytes()
	// Never log the private key or the encryption context ID.
	s.logger.Infof("remote config secrets key pair generated (product=%s, key_type=%s, public_key_size=%d, public_key_fingerprint=%s, validity=%s, live_keys=%d)",
		product, keyType, len(publicKey), publicKeyFingerprint(publicKey), s.validity, liveKeys)
	return rcsecrets.EncryptionKey{
		PublicKey: publicKey,
		Type:      keyType,
		Validity:  s.validity,
	}, nil
}

// add stores the key for a delivery and returns how many keys are live.
func (s *keyStore) add(id keyID, key hpke.PrivateKey) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.removeLocked(id)
	s.removeExpiredLocked()
	if len(s.keys) >= s.max {
		return 0, errTooManyKeys
	}
	entry := &keyEntry{key: key, expires: s.now().Add(s.validity)}
	entry.timer = time.AfterFunc(s.validity, func() { s.expire(id, entry) })
	s.keys[id] = entry
	return len(s.keys), nil
}

// take removes and returns the key for a delivery. The key is gone even if
// opening the delivery's secrets with it then fails.
func (s *keyStore) take(product, contextID string) (*opener, error) {
	id := keyID{product: product, contextID: contextID}

	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.keys[id]
	if !ok {
		return nil, errKeyNotFound
	}
	s.removeLocked(id)
	if !s.now().Before(entry.expires) {
		return nil, errKeyExpired
	}
	return &opener{key: entry.key}, nil
}

func (s *keyStore) expire(id keyID, entry *keyEntry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.keys[id] == entry {
		delete(s.keys, id)
	}
}

func (s *keyStore) removeLocked(id keyID) {
	if entry, ok := s.keys[id]; ok {
		entry.timer.Stop()
		delete(s.keys, id)
	}
}

func (s *keyStore) removeExpiredLocked() {
	now := s.now()
	for id, entry := range s.keys {
		if !now.Before(entry.expires) {
			s.removeLocked(id)
		}
	}
}

// opener opens the secrets of one delivery. Each secret is sealed with its own
// info, which binds it to where and what it was delivered as.
type opener struct {
	key hpke.PrivateKey
}

func (o *opener) open(info, ciphertext []byte) ([]byte, error) {
	return hpke.Open(o.key, kdf, aead, info, ciphertext)
}

// publicKeyFingerprint identifies a public key in logs without printing it.
func publicKeyFingerprint(publicKey []byte) string {
	sum := sha256.Sum256(publicKey)
	return hex.EncodeToString(sum[:6])
}
