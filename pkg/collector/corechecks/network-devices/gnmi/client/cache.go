// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package client

import (
	"maps"
	"slices"
	"sync"
)

type cache struct {
	mu       sync.RWMutex
	entries  map[string]storedEntry
	byLookup map[string]string
}

type storedEntry struct {
	path  normalizedPath
	key   CacheKey
	entry CacheEntry
}

func newCache() *cache {
	return &cache{
		entries:  make(map[string]storedEntry),
		byLookup: make(map[string]string),
	}
}

// cacheWrite is one path/entry pair applied by applyBatch.
type cacheWrite struct {
	path  normalizedPath
	entry CacheEntry
}

func (c *cache) deletePrefix(prefix normalizedPath) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.deletePrefixLocked(prefix)
}

// applyBatch applies deletes before writes under one lock, so readers never
// observe a partially applied notification.
func (c *cache) applyBatch(deletes []normalizedPath, writes []cacheWrite) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, prefix := range deletes {
		c.deletePrefixLocked(prefix)
	}
	for _, write := range writes {
		c.setLocked(write.path, write.entry)
	}
}

func (c *cache) setLocked(path normalizedPath, entry CacheEntry) {
	key := path.cacheKey()
	id := path.id()
	if previous, exists := c.entries[id]; exists {
		delete(c.byLookup, previous.key.Identity())
	}
	c.entries[id] = storedEntry{path: path, key: key, entry: entry}
	c.byLookup[key.Identity()] = id
}

func (c *cache) deletePrefixLocked(prefix normalizedPath) {
	// A linear scan keeps the initial implementation simple. If cache sizes make
	// similar-path lookups expensive, add a secondary path index or trie while
	// retaining normalizedPath as the canonical representation.
	for id, stored := range c.entries {
		if stored.path.matchesPrefix(prefix) {
			delete(c.entries, id)
			lookupKey := stored.key.Identity()
			if c.byLookup[lookupKey] == id {
				delete(c.byLookup, lookupKey)
			}
		}
	}
}

func (c *cache) get(key CacheKey, caller map[string]string) (CacheEntry, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	id, ok := c.byLookup[key.Identity()]
	if ok && !c.entries[id].key.MatchesLookupKeys(key, caller) {
		ok = false
	}
	if !ok {
		// Compatibility lookups are bounded by PathAliases, never by stripping
		// arbitrary origins or native module names. Prefer exact matches above.
		aliases := PathAliases(key.Path)
		for candidateID, candidate := range c.entries {
			if !candidate.key.MatchesLookupKeys(key, caller) {
				continue
			}
			for _, alias := range PathAliases(candidate.key.Path) {
				if !slices.Contains(aliases, alias) {
					continue
				}
				exact := candidate.key.Path == key.Path
				previousExact := ok && c.entries[id].key.Path == key.Path
				if !ok || (exact && !previousExact) || (exact == previousExact && candidateID < id) {
					id, ok = candidateID, true
				}
			}
		}
		if !ok {
			return CacheEntry{}, false
		}
	}
	stored, ok := c.entries[id]
	if !ok {
		return CacheEntry{}, false
	}
	return cloneCacheEntry(stored.entry), true
}

func (c *cache) count() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return len(c.entries)
}

func (c *cache) snapshot() []CachedValue {
	c.mu.RLock()
	defer c.mu.RUnlock()

	out := make([]CachedValue, 0, len(c.entries))
	for _, stored := range c.entries {
		out = append(out, CachedValue{
			Key:   cloneCacheKey(stored.key),
			Entry: cloneCacheEntry(stored.entry),
		})
	}
	return out
}

func (c *cache) replace(other *cache) {
	other.mu.RLock()
	entries := make(map[string]storedEntry, len(other.entries))
	for id, stored := range other.entries {
		entries[id] = stored
	}
	byLookup := maps.Clone(other.byLookup)
	other.mu.RUnlock()

	c.mu.Lock()
	c.entries = entries
	c.byLookup = byLookup
	c.mu.Unlock()
}

func cloneCacheEntry(entry CacheEntry) CacheEntry {
	cloned := entry
	cloned.Keys = maps.Clone(entry.Keys)
	return cloned
}

func cloneCacheKey(key CacheKey) CacheKey {
	key.Keys = maps.Clone(key.Keys)
	if key.ElementKeys != nil {
		cloned := make([]map[string]string, len(key.ElementKeys))
		for i, keys := range key.ElementKeys {
			cloned[i] = maps.Clone(keys)
		}
		key.ElementKeys = cloned
	}
	return key
}

func cloneKeys(keys map[string]string) map[string]string {
	return maps.Clone(keys)
}
