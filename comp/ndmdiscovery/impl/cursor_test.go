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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/persistentcache"
)

var _ cursorStore = newMemCursorStore()

// memCursorStore is an in-memory cursorStore for the tests in this package.
type memCursorStore struct {
	mu     sync.Mutex
	states map[string]cursorState
	saves  int
}

func newMemCursorStore() *memCursorStore {
	return &memCursorStore{states: map[string]cursorState{}}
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
	return nil
}

func (m *memCursorStore) Delete(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.states, id)
	return nil
}

func (m *memCursorStore) Outside(keep map[string]struct{}) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var ids []string
	for id := range m.states {
		if _, ok := keep[id]; !ok {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

func (m *memCursorStore) get(id string) cursorState {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.states[id]
}

func (m *memCursorStore) remove(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.states, id)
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

func TestPersistentCursorStoreKeepsTheUnscheduledMark(t *testing.T) {
	cfg := configmock.New(t)
	cfg.SetInTest("run_path", t.TempDir())
	store := newPersistentCursorStore()

	require.NoError(t, store.Save("ad-1", cursorState{RunID: "run-1", UnscheduledAtMs: 1700000000000}))
	got, ok := store.Load("ad-1")

	require.True(t, ok)
	assert.Equal(t, int64(1700000000000), got.UnscheduledAtMs)
}

func TestPersistentCursorStoreDeleteRemovesTheFile(t *testing.T) {
	cfg := configmock.New(t)
	cfg.SetInTest("run_path", t.TempDir())
	store := newPersistentCursorStore()
	require.NoError(t, store.Save("ad-1", cursorState{RunID: "run-1"}))

	require.NoError(t, store.Delete("ad-1"))
	require.NoError(t, store.Delete("ad-1"), "deleting a missing cursor is a no-op")

	path, err := persistentcache.GetFileForKey(cursorKey("ad-1"))
	require.NoError(t, err)
	_, err = os.Stat(path)
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestPersistentCursorStoreListsTheCursorsOutsideTheKeepSet(t *testing.T) {
	cfg := configmock.New(t)
	cfg.SetInTest("run_path", t.TempDir())
	store := newPersistentCursorStore()
	for _, id := range []string{"kept", "gone"} {
		require.NoError(t, store.Save(id, cursorState{RunID: id}))
	}
	require.NoError(t, persistentcache.Write(cursorKey("cleared"), ""))

	ids, err := store.Outside(map[string]struct{}{"kept": {}})

	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"gone", "cleared"}, ids)
}

func TestPersistentCursorStoreListsNothingWithoutADirectory(t *testing.T) {
	cfg := configmock.New(t)
	cfg.SetInTest("run_path", filepath.Join(t.TempDir(), "missing"))
	ids, err := newPersistentCursorStore().Outside(nil)
	require.NoError(t, err)
	assert.Empty(t, ids)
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
