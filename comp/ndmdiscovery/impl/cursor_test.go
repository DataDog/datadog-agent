// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package ndmdiscoveryimpl

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/persistentcache"
)

var _ cursorStore = newMemCursorStore()

// memCursorStore is an in-memory cursorStore for the tests in this package.
type memCursorStore struct {
	mu       sync.Mutex
	states   map[string]cursorState
	modified map[string]time.Time
	saves    int
	now      func() time.Time
}

func newMemCursorStore() *memCursorStore {
	return &memCursorStore{states: map[string]cursorState{}, modified: map[string]time.Time{}, now: time.Now}
}

func (m *memCursorStore) Load(id string) (cursorState, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.states[id]
	return s, ok
}

func (m *memCursorStore) Save(id string, s cursorState) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.saves++
	m.states[id] = s
	m.modified[id] = m.now()
	return nil
}

func (m *memCursorStore) Touch(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.states[id]; ok {
		m.modified[id] = m.now()
	}
	return nil
}

func (m *memCursorStore) DeleteStale(keep map[string]struct{}, cutoff time.Time) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	deleted := 0
	for id := range m.states {
		if _, kept := keep[id]; kept || !m.modified[id].Before(cutoff) {
			continue
		}
		delete(m.states, id)
		delete(m.modified, id)
		deleted++
	}
	return deleted, nil
}

func (m *memCursorStore) remove(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.states, id)
	delete(m.modified, id)
}

func (m *memCursorStore) has(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.states[id]
	return ok
}

func TestPersistentCursorStoreRoundTrip(t *testing.T) {
	cfg := configmock.New(t)
	cfg.SetInTest("run_path", t.TempDir())
	store := newPersistentCursorStore()

	_, ok := store.Load("ad-1")
	assert.False(t, ok, "an unknown range has no cursor")

	want := cursorState{
		RunID:        "run-1",
		NextChunk:    12,
		Scanned:      3072,
		StartedAtMs:  1700000000000,
		ConfigDigest: "abc123",
	}
	require.NoError(t, store.Save("ad-1", want))

	got, ok := store.Load("ad-1")
	require.True(t, ok)
	assert.Equal(t, want, got)
}

func TestPersistentCursorStoreTouchIgnoresAMissingCursor(t *testing.T) {
	cfg := configmock.New(t)
	cfg.SetInTest("run_path", t.TempDir())
	store := newPersistentCursorStore()
	assert.NoError(t, store.Touch("never-written"))
}

func backdateCursor(t *testing.T, id string, age time.Duration) {
	t.Helper()
	path, err := persistentcache.GetFileForKey(cursorKey(id))
	require.NoError(t, err)
	old := time.Now().Add(-age)
	require.NoError(t, os.Chtimes(path, old, old))
}

func TestPersistentCursorStoreTouchRestartsTheRetentionClock(t *testing.T) {
	cfg := configmock.New(t)
	cfg.SetInTest("run_path", t.TempDir())
	store := newPersistentCursorStore()
	require.NoError(t, store.Save("ad-1", cursorState{RunID: "run-1", EndedAtMs: 1}))
	backdateCursor(t, "ad-1", 30*24*time.Hour)

	require.NoError(t, store.Touch("ad-1"))
	deleted, err := store.DeleteStale(nil, time.Now().Add(-cursorRetention))

	require.NoError(t, err)
	assert.Zero(t, deleted)
	_, ok := store.Load("ad-1")
	assert.True(t, ok)
}

func TestPersistentCursorStoreDeletesOnlyStaleCursorsOutsideTheKeepSet(t *testing.T) {
	cfg := configmock.New(t)
	cfg.SetInTest("run_path", t.TempDir())
	store := newPersistentCursorStore()
	month := 30 * 24 * time.Hour

	for _, id := range []string{"kept-old", "gone-old", "gone-fresh"} {
		require.NoError(t, store.Save(id, cursorState{RunID: id, EndedAtMs: 1}))
	}
	require.NoError(t, persistentcache.Write(cursorKey("cleared-old"), ""))
	backdateCursor(t, "kept-old", month)
	backdateCursor(t, "gone-old", month)
	backdateCursor(t, "cleared-old", month)

	deleted, err := store.DeleteStale(map[string]struct{}{"kept-old": {}}, time.Now().Add(-cursorRetention))

	require.NoError(t, err)
	assert.Equal(t, 2, deleted)
	for id, want := range map[string]bool{"kept-old": true, "gone-old": false, "gone-fresh": true, "cleared-old": false} {
		path, err := persistentcache.GetFileForKey(cursorKey(id))
		require.NoError(t, err)
		_, statErr := os.Stat(path)
		assert.Equal(t, want, statErr == nil, id)
	}
}

func TestPersistentCursorStoreDeleteStaleWithoutADirectory(t *testing.T) {
	cfg := configmock.New(t)
	cfg.SetInTest("run_path", filepath.Join(t.TempDir(), "missing"))
	deleted, err := newPersistentCursorStore().DeleteStale(nil, time.Now())
	require.NoError(t, err)
	assert.Zero(t, deleted)
}

func TestRangeDigestIsStable(t *testing.T) {
	cfg := rangeConfig{NetworkAddress: "10.0.0.0/24", IgnoredIPAddresses: []string{"10.0.0.2", "10.0.0.1"}}
	a := rangeDigest(cfg, []string{"snmp:b", "ping:a"})

	cfg2 := rangeConfig{NetworkAddress: "10.0.0.0/24", IgnoredIPAddresses: []string{"10.0.0.1", "10.0.0.2"}}
	assert.Equal(t, a, rangeDigest(cfg2, []string{"ping:a", "snmp:b"}))
	assert.NotEmpty(t, a)
}

func TestRangeDigestChangesWithTheRangeAndTheProbes(t *testing.T) {
	base := rangeConfig{NetworkAddress: "10.0.0.0/24", IgnoredIPAddresses: []string{"10.0.0.1"}}
	fingerprints := []string{"snmp:one"}
	a := rangeDigest(base, fingerprints)

	changedAddress := base
	changedAddress.NetworkAddress = "10.0.1.0/24"
	assert.NotEqual(t, a, rangeDigest(changedAddress, fingerprints))

	changedIgnored := base
	changedIgnored.IgnoredIPAddresses = []string{"10.0.0.9"}
	assert.NotEqual(t, a, rangeDigest(changedIgnored, fingerprints))

	assert.NotEqual(t, a, rangeDigest(base, []string{"snmp:two"}),
		"a probe option or credential change invalidates a partial cycle")
	assert.NotEqual(t, a, rangeDigest(base, []string{"snmp:one", "ping:one"}),
		"adding a probe invalidates a partial cycle")
}

func TestRangeDigestIgnoresInterval(t *testing.T) {
	a := rangeConfig{NetworkAddress: "10.0.0.0/24", IntervalSec: 3600}
	b := rangeConfig{NetworkAddress: "10.0.0.0/24", IntervalSec: 900}
	assert.Equal(t, rangeDigest(a, []string{"snmp:one"}), rangeDigest(b, []string{"snmp:one"}),
		"an interval-only change must not discard scan progress")
}
