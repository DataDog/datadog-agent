// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build clusterchecks

package clusterchecks

import "sync"

// shardTracker records, for an original config's digest, the digests of the
// shard configs a sharding strategy (KSM resource-group sharding, generic
// instance sharding) produced for it. This lets Schedule no-op instead of
// re-sharding on a replay of an already-sharded config, and lets Unschedule
// remove every shard a given original config produced.
type shardTracker struct {
	mu      sync.Mutex
	digests map[string][]string // original config digest -> shard digests
	parent  map[string]string   // shard digest -> original config digest
}

func newShardTracker() *shardTracker {
	return &shardTracker{digests: make(map[string][]string), parent: make(map[string]string)}
}

// isTracked returns whether configDigest already has shards recorded.
func (t *shardTracker) isTracked(configDigest string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()

	_, exists := t.digests[configDigest]
	return exists
}

// mark records the shard digests produced for configDigest.
func (t *shardTracker) mark(configDigest string, shardDigests []string) {
	t.mu.Lock()
	defer t.mu.Unlock()

	for _, old := range t.digests[configDigest] {
		delete(t.parent, old)
	}
	t.digests[configDigest] = shardDigests
	for _, shard := range shardDigests {
		t.parent[shard] = configDigest
	}
}

// siblings returns the digests of every shard produced from the same original
// config as shardDigest, shardDigest included, or nil if it isn't a shard.
func (t *shardTracker) siblings(shardDigest string) []string {
	t.mu.Lock()
	defer t.mu.Unlock()

	parent, ok := t.parent[shardDigest]
	if !ok {
		return nil
	}
	return append([]string(nil), t.digests[parent]...)
}

// shardGroups returns a copy of the shard digest -> original config digest map.
func (t *shardTracker) shardGroups() map[string]string {
	t.mu.Lock()
	defer t.mu.Unlock()

	groups := make(map[string]string, len(t.parent))
	for shard, parent := range t.parent {
		groups[shard] = parent
	}
	return groups
}

// pop atomically returns and clears the shard digests recorded for
// configDigest, if any. The read-then-delete happens under a single lock to
// avoid a TOCTOU race against a concurrent mark/pop.
func (t *shardTracker) pop(configDigest string) ([]string, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()

	shardDigests, exists := t.digests[configDigest]
	if !exists {
		return nil, false
	}

	digestsCopy := make([]string, len(shardDigests))
	copy(digestsCopy, shardDigests)
	delete(t.digests, configDigest)
	for _, shard := range shardDigests {
		delete(t.parent, shard)
	}
	return digestsCopy, true
}

// reset clears all tracked shards.
func (t *shardTracker) reset() {
	t.mu.Lock()
	defer t.mu.Unlock()

	t.digests = make(map[string][]string)
	t.parent = make(map[string]string)
}
