// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package artifactstore

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPruneEvictsLeastRecentlyUsedOverBudget(t *testing.T) {
	store, setClock := newClockedStore(t)
	payload := bytes.Repeat([]byte("y"), 100)
	keyA := Key{Namespace: "pkg-a", ID: "sha256-a", Variant: "v1"}
	keyB := Key{Namespace: "pkg-b", ID: "sha256-b", Variant: "v1"}
	keyC := Key{Namespace: "pkg-c", ID: "sha256-c", Variant: "v1"}

	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	setClock(base)
	acquireAndRelease(t, store, keyA, payload)
	setClock(base.Add(time.Minute))
	acquireAndRelease(t, store, keyB, payload)
	setClock(base.Add(2 * time.Minute))
	acquireAndRelease(t, store, keyC, payload)
	// A cache hit on keyA makes keyB the least recently used.
	setClock(base.Add(3 * time.Minute))
	acquireAndRelease(t, store, keyA, payload)

	result, err := store.Prune(context.Background(), 200)
	require.NoError(t, err)
	assert.Equal(t, 1, result.Evicted)
	assert.Equal(t, int64(200), result.RemainingBytes)
	assert.Empty(t, result.Errors)
	assertArtifactExists(t, store, keyA)
	assertArtifactEvicted(t, store, keyB)
	assertArtifactExists(t, store, keyC)

	// Under budget, nothing more is evicted.
	result, err = store.Prune(context.Background(), 200)
	require.NoError(t, err)
	assert.Equal(t, 0, result.Evicted)
}

func TestPruneSkipsLeasedArtifacts(t *testing.T) {
	store, setClock := newClockedStore(t)
	payload := bytes.Repeat([]byte("z"), 100)
	older := Key{Namespace: "pkg-old", ID: "sha256-old", Variant: "v1"}
	newer := Key{Namespace: "pkg-new", ID: "sha256-new", Variant: "v1"}

	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	setClock(base)
	lease, err := store.Acquire(context.Background(), older, populateWith(payload), validateTestArtifact(string(payload)))
	require.NoError(t, err)
	setClock(base.Add(time.Minute))
	acquireAndRelease(t, store, newer, payload)

	// older is least recently used but leased, so the newer artifact goes instead.
	result, err := store.Prune(context.Background(), 100)
	require.NoError(t, err)
	assert.Equal(t, 1, result.SkippedInUse)
	assert.Equal(t, 1, result.Evicted)
	assertArtifactExists(t, store, older)
	assertArtifactEvicted(t, store, newer)

	// Once released, it can be evicted.
	require.NoError(t, lease.Release())
	result, err = store.Prune(context.Background(), 1)
	require.NoError(t, err)
	assert.Equal(t, 1, result.Evicted)
	assertArtifactEvicted(t, store, older)
}

func TestPruneSkipsPinnedArtifacts(t *testing.T) {
	store, err := New(filepath.Join(t.TempDir(), "store"))
	require.NoError(t, err)
	acquireAndRelease(t, store, testKey, bytes.Repeat([]byte("p"), 100))

	// Acquire pins its key for its whole duration, covering the window between
	// publication and the caller's lease.
	store.pin(testKey)
	result, err := store.Prune(context.Background(), 1)
	require.NoError(t, err)
	assert.Equal(t, 0, result.Evicted)
	assert.Equal(t, 1, result.SkippedInUse)
	assertArtifactExists(t, store, testKey)

	store.unpin(testKey)
	result, err = store.Prune(context.Background(), 1)
	require.NoError(t, err)
	assert.Equal(t, 1, result.Evicted)
}

func TestPruneSkipsWhileAnotherPruneRuns(t *testing.T) {
	store, err := New(filepath.Join(t.TempDir(), "store"))
	require.NoError(t, err)
	acquireAndRelease(t, store, testKey, bytes.Repeat([]byte("r"), 100))

	// A Prune already in progress on this Store makes another one return at once.
	store.pruneMu.Lock()
	result, err := store.Prune(context.Background(), 1)
	store.pruneMu.Unlock()
	require.NoError(t, err)
	assert.Equal(t, PruneResult{}, result)
	assertArtifactExists(t, store, testKey)

	result, err = store.Prune(context.Background(), 1)
	require.NoError(t, err)
	assert.Equal(t, 1, result.Evicted)
}

func TestPruneUsesArtifactSizeRecords(t *testing.T) {
	store, err := New(filepath.Join(t.TempDir(), "store"))
	require.NoError(t, err)
	payload := bytes.Repeat([]byte("s"), 256)
	acquireAndRelease(t, store, testKey, payload)

	paths := store.paths(testKey)
	recordedSize, ok := paths.size.load()
	require.True(t, ok)
	assert.Equal(t, int64(len(payload)), recordedSize)

	// An artifact without a size record counts as zero bytes.
	require.NoError(t, os.Remove(paths.size.path))
	result, err := store.Prune(context.Background(), 1)
	require.NoError(t, err)
	assert.Equal(t, 0, result.Evicted)
	assert.Equal(t, int64(0), result.RemainingBytes)
}

func TestPruneDisabledOrEmpty(t *testing.T) {
	store, err := New(filepath.Join(t.TempDir(), "does-not-exist"))
	require.NoError(t, err)
	result, err := store.Prune(context.Background(), 100)
	require.NoError(t, err)
	assert.Equal(t, PruneResult{}, result)

	acquireAndRelease(t, store, testKey, bytes.Repeat([]byte("k"), 64))
	result, err = store.Prune(context.Background(), 0)
	require.NoError(t, err)
	assert.Equal(t, 0, result.Evicted)
	assertArtifactExists(t, store, testKey)
}

func TestReleaseNilLease(t *testing.T) {
	var nilLease *Lease
	require.NoError(t, nilLease.Release())
}

func TestAcquireAndPruneRespectCanceledContext(t *testing.T) {
	store, err := New(filepath.Join(t.TempDir(), "store"))
	require.NoError(t, err)
	acquireAndRelease(t, store, testKey, []byte("x"))

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = store.Acquire(canceledCtx, testKey, populateWith([]byte("x")), validateTestArtifact("x"))
	require.ErrorIs(t, err, context.Canceled)
	_, err = store.Prune(canceledCtx, 1)
	require.ErrorIs(t, err, context.Canceled)
}

func newClockedStore(t *testing.T) (*Store, func(time.Time)) {
	t.Helper()
	store, err := New(filepath.Join(t.TempDir(), "store"))
	require.NoError(t, err)
	current := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	store.now = func() time.Time { return current }
	return store, func(next time.Time) { current = next }
}

func acquireAndRelease(t *testing.T, store *Store, key Key, payload []byte) {
	t.Helper()
	lease, err := store.Acquire(context.Background(), key, populateWith(payload), validateTestArtifact(string(payload)))
	require.NoError(t, err)
	require.NoError(t, lease.Release())
}

func populateWith(payload []byte) PopulateFunc {
	return func(_ context.Context, directory string) error {
		return os.WriteFile(filepath.Join(directory, "artifact"), payload, 0o600)
	}
}

func assertArtifactExists(t *testing.T, store *Store, key Key) {
	t.Helper()
	_, err := os.Stat(store.paths(key).artifactDirectory)
	assert.NoError(t, err)
}

func assertArtifactEvicted(t *testing.T, store *Store, key Key) {
	t.Helper()
	_, err := os.Stat(store.paths(key).artifactDirectory)
	assert.ErrorIs(t, err, os.ErrNotExist)
}
