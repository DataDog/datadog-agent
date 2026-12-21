// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package runnerkey

import (
	"context"
	"fmt"
	"sync"
	"time"
)

// minReloadInterval bounds how often Lookup re-reads storage for an unknown key ID.
const minReloadInterval = 10 * time.Second

// ReloadFunc reads the runner key from storage. It returns nil when there is none yet.
type ReloadFunc func(ctx context.Context) (*Key, error)

// Keyring holds the runner key. On a Cluster Agent follower the key may be
// written by the leader after startup, so an unknown key ID triggers a reload.
type Keyring struct {
	mu         sync.Mutex
	key        *Key
	reload     ReloadFunc
	lastReload time.Time
	now        func() time.Time
}

// NewKeyring returns a keyring holding key, which may be nil. reload may be nil.
func NewKeyring(key *Key, reload ReloadFunc) *Keyring {
	return &Keyring{key: key, reload: reload, now: time.Now}
}

// Current returns the key, or nil if the runner has none yet.
func (r *Keyring) Current() *Key {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.key
}

// SetIfEmpty stores key unless the keyring already holds one, and returns the held key.
func (r *Keyring) SetIfEmpty(key *Key) *Key {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.key == nil {
		r.key = key
	}
	return r.key
}

// Lookup returns the key with the given ID, reloading from storage once if it is not held.
// The reload runs without the lock, so a slow storage read does not hold up lookups of
// the held key.
func (r *Keyring) Lookup(ctx context.Context, keyID string) (*Key, error) {
	r.mu.Lock()
	if r.key != nil && r.key.ID() == keyID {
		defer r.mu.Unlock()
		return r.key, nil
	}
	// Reserve the reload slot: lastReload rate limits reloads and keeps concurrent
	// lookups from reloading at the same time.
	shouldReload := r.reload != nil && r.now().Sub(r.lastReload) >= minReloadInterval
	if shouldReload {
		r.lastReload = r.now()
	}
	r.mu.Unlock()

	if shouldReload {
		key, err := r.reload(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to reload runner encryption key: %w", err)
		}
		if key != nil {
			r.mu.Lock()
			r.key = key
			r.mu.Unlock()
		}
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.key != nil && r.key.ID() == keyID {
		return r.key, nil
	}
	if r.key == nil {
		return nil, fmt.Errorf("task was sealed to runner encryption key %q, but this runner has no encryption key", keyID)
	}
	return nil, fmt.Errorf("task was sealed to runner encryption key %q, but this runner holds key %q", keyID, r.key.ID())
}
