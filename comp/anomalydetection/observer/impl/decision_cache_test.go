// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package observerimpl

import (
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHandleDecisionCacheDisabledAndZeroAllocs(t *testing.T) {
	var cache handleDecisionCache
	noCacheSnap := &metricFilterSnapshot{useCache: false}

	cache.syncSnapshot(nil)
	assert.Nil(t, cache.buckets)
	allowed, hit := cache.lookup(12345)
	assert.False(t, hit)
	assert.False(t, allowed)

	cache.syncSnapshot(noCacheSnap)
	assert.Nil(t, cache.buckets)
	assert.Equal(t, float64(0), testing.AllocsPerRun(100, func() {
		cache.syncSnapshot(noCacheSnap)
		_, _ = cache.lookup(12345)
	}))
}

func TestHandleDecisionCacheHitMissAndSnapshotResetReusesBuckets(t *testing.T) {
	var cache handleDecisionCache
	snap1 := &metricFilterSnapshot{useCache: true}
	snap2 := &metricFilterSnapshot{useCache: true}

	cache.syncSnapshot(snap1)
	require.Equal(t, decisionCacheMinSize, cache.totalSlots())
	firstBucketPtr := &cache.buckets[0]

	const allowedKey uint64 = 424242
	const rejectedKey uint64 = 999999
	cache.store(allowedKey, true)
	cache.store(rejectedKey, false)

	allowed, hit := cache.lookup(allowedKey)
	assert.True(t, hit)
	assert.True(t, allowed)

	allowed, hit = cache.lookup(rejectedKey)
	assert.True(t, hit)
	assert.False(t, allowed)

	assert.Equal(t, float64(0), testing.AllocsPerRun(100, func() {
		cache.syncSnapshot(snap1)
		_, _ = cache.lookup(allowedKey)
	}))

	// Swapping snapshot clears entries while reusing the existing bucket slice.
	assert.Equal(t, float64(0), testing.AllocsPerRun(1, func() {
		cache.syncSnapshot(snap2)
	}))
	assert.Same(t, firstBucketPtr, &cache.buckets[0])

	_, hit = cache.lookup(allowedKey)
	assert.False(t, hit)
	_, hit = cache.lookup(rejectedKey)
	assert.False(t, hit)

	// Switching to a non-caching snapshot releases bucket memory.
	cache.syncSnapshot(&metricFilterSnapshot{useCache: false})
	assert.Nil(t, cache.buckets)
	assert.Equal(t, 0, cache.totalSlots())
}

func TestHandleDecisionCacheSlotCollisionHasNoFalseHits(t *testing.T) {
	var cache handleDecisionCache
	cache.syncSnapshot(&metricFilterSnapshot{useCache: true})
	numBuckets := uint64(len(cache.buckets))

	const base uint64 = 7
	k0 := base
	k1 := base + numBuckets
	k2 := base + 2*numBuckets
	k3 := base + 3*numBuckets
	k4 := base + 4*numBuckets

	cache.store(k0, true)
	cache.store(k1, false)
	cache.store(k2, true)
	cache.store(k3, false)
	assert.Equal(t, uint64(0), cache.conflicts)

	for _, tc := range []struct {
		key     uint64
		allowed bool
	}{
		{k0, true},
		{k1, false},
		{k2, true},
		{k3, false},
	} {
		got, hit := cache.lookup(tc.key)
		assert.True(t, hit)
		assert.Equal(t, tc.allowed, got)
	}

	// A 5th colliding key evicts one slot and records a conflict.
	cache.store(k4, false)
	assert.Equal(t, uint64(1), cache.conflicts)
	got, hit := cache.lookup(k4)
	assert.True(t, hit)
	assert.False(t, got)
}

func TestHandleDecisionCacheDuplicateStoreDoesNotCountConflict(t *testing.T) {
	var cache handleDecisionCache
	cache.syncSnapshot(&metricFilterSnapshot{useCache: true})

	cache.store(100, false)
	assert.Equal(t, uint64(0), cache.conflicts)

	cache.store(100, false)
	assert.Equal(t, uint64(0), cache.conflicts)
}

func TestHandleDecisionCacheRapidConflictsDoubleSizeAndWindowResets(t *testing.T) {
	var fakeNow atomic.Int64
	fakeNow.Store(1000)

	cache := handleDecisionCache{nowUnix: fakeNow.Load}
	cache.syncSnapshot(&metricFilterSnapshot{useCache: true})
	require.Equal(t, decisionCacheMinSize, cache.totalSlots())

	for idx := uint64(1); idx <= 3000; idx++ {
		cache.store(idx, false)
	}
	assert.GreaterOrEqual(t, cache.totalSlots(), decisionCacheMinSize*2)

	sizeBefore := cache.totalSlots()
	fakeNow.Add(decisionCacheWindowSec)
	threshold := uint64(sizeBefore / 4)
	cache.conflicts = threshold
	cache.maybeResize(threshold)

	assert.Equal(t, sizeBefore, cache.totalSlots())
	assert.Equal(t, uint64(0), cache.conflicts)
	assert.Equal(t, fakeNow.Load(), cache.windowStart)
}

func TestHandleDecisionCacheGrowthRehashesWithoutInvalidationAndRespectsMax(t *testing.T) {
	var fakeNow atomic.Int64
	fakeNow.Store(1000)

	cache := handleDecisionCache{nowUnix: fakeNow.Load}
	cache.syncSnapshot(&metricFilterSnapshot{useCache: true})

	const allowedKey uint64 = 0x123456789ABCDEF0
	const rejectedKey uint64 = 0x0FEDCBA987654321
	cache.store(allowedKey, true)
	cache.store(rejectedKey, false)

	// Drive conflicts on bucket 0 so allowedKey and rejectedKey stay cached across growth.
	for idx := uint64(1); idx <= 300; idx++ {
		cache.store(idx<<8, false)
	}
	require.Equal(t, decisionCacheMinSize*2, cache.totalSlots())

	got, hit := cache.lookup(allowedKey)
	assert.True(t, hit)
	assert.True(t, got)

	got, hit = cache.lookup(rejectedKey)
	assert.True(t, hit)
	assert.False(t, got)

	// At max size, conflicts do not grow further.
	cache.initBuckets(decisionCacheMaxSize, fakeNow.Load())
	for idx := uint64(1); idx <= 10; idx++ {
		cache.store(idx*uint64(len(cache.buckets))+1, false)
	}
	assert.Equal(t, decisionCacheMaxSize, cache.totalSlots())
}

func TestHandleDecisionCacheLazyShrinkViaOpsAndPreconditions(t *testing.T) {
	var fakeNow atomic.Int64
	fakeNow.Store(1000)

	cache := handleDecisionCache{nowUnix: fakeNow.Load}
	cache.snapshot = &metricFilterSnapshot{useCache: true}
	cache.initBuckets(decisionCacheMinShrinkSize, fakeNow.Load())

	const key uint64 = 777
	cache.store(key, true)

	// Trigger first sweep via ops interval after shrink window elapses.
	fakeNow.Add(decisionCacheShrinkWindowSec)
	cache.ops = decisionCacheShrinkCheckInterval - 1
	got, hit := cache.lookup(key)
	assert.True(t, hit)
	assert.True(t, got)
	assert.Equal(t, decisionCacheMinShrinkSize, cache.totalSlots())
	assert.Equal(t, uint32(1), cache.lowUsageWindows)

	// Before next shrink window elapses, another check interval does not shrink.
	fakeNow.Add(decisionCacheShrinkWindowSec - 1)
	cache.ops = decisionCacheShrinkCheckInterval - 1
	_, _ = cache.lookup(key)
	assert.Equal(t, decisionCacheMinShrinkSize, cache.totalSlots())

	// Second consecutive low-usage window shrinks the table and retains used entries.
	fakeNow.Add(1)
	cache.ops = decisionCacheShrinkCheckInterval - 1
	_, _ = cache.lookup(key)
	assert.Equal(t, decisionCacheMinShrinkSize/decisionCacheShrinkDivisor, cache.totalSlots())

	got, hit = cache.lookup(key)
	assert.True(t, hit)
	assert.True(t, got)
}
