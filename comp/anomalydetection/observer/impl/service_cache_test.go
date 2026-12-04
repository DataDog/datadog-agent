// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package observerimpl

import (
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/comp/anomalydetection/internal/servicefilter"
	"github.com/DataDog/datadog-agent/pkg/tagset"
)

func TestServiceDecisionCacheDisabledAllowsAllZeroAllocs(t *testing.T) {
	var cache serviceDecisionCache
	tags := tagset.CompositeTagsFromSlice([]string{"service:other"})
	assert.True(t, cache.isAllowed(tags, 12345))
	assert.Equal(t, float64(0), testing.AllocsPerRun(100, func() {
		_ = cache.isAllowed(tags, 12345)
	}))
}

func TestServiceDecisionCacheHitAndZeroKeyBypass(t *testing.T) {
	var cache serviceDecisionCache
	cache.setAllowlist(servicefilter.NewAllowlist([]string{"api"}))

	allowedTags := tagset.CompositeTagsFromSlice([]string{"service:api"})
	rejectedTags := tagset.CompositeTagsFromSlice([]string{"service:other"})

	const key uint64 = 424242
	assert.True(t, cache.isAllowed(allowedTags, key))
	// A hit on the same contextKey returns the cached decision without re-scanning tags.
	assert.True(t, cache.isAllowed(rejectedTags, key))

	const rejectedKey uint64 = 999999
	assert.False(t, cache.isAllowed(rejectedTags, rejectedKey))
	assert.False(t, cache.isAllowed(allowedTags, rejectedKey))

	// contextKey == 0 bypasses the cache and always evaluates tags.
	assert.True(t, cache.isAllowed(allowedTags, 0))
	assert.False(t, cache.isAllowed(rejectedTags, 0))

	// Steady-state hit allocates nothing.
	assert.Equal(t, float64(0), testing.AllocsPerRun(100, func() {
		_ = cache.isAllowed(rejectedTags, key)
	}))
}

func TestServiceDecisionCacheSlotCollisionHasNoFalseHits(t *testing.T) {
	var cache serviceDecisionCache
	cache.setAllowlist(servicefilter.NewAllowlist([]string{"api"}))

	allowedTags := tagset.CompositeTagsFromSlice([]string{"service:api"})
	rejectedTags := tagset.CompositeTagsFromSlice([]string{"service:other"})

	const key1 uint64 = 7
	const key2 uint64 = 7 + serviceCacheMinSize

	assert.True(t, cache.isAllowed(allowedTags, key1))
	assert.False(t, cache.isAllowed(rejectedTags, key2))
	assert.Equal(t, uint64(1), cache.table.Load().conflicts.Load())

	// key1 was evicted by key2 and must re-evaluate cleanly without a false hit.
	assert.True(t, cache.isAllowed(allowedTags, key1))
	assert.Equal(t, uint64(2), cache.table.Load().conflicts.Load())
}

func TestServiceDecisionCacheColdFillAndDuplicateMissDoNotCountConflicts(t *testing.T) {
	var cache serviceDecisionCache
	cache.setAllowlist(servicefilter.NewAllowlist([]string{"api"}))
	table := cache.table.Load()
	require.NotNil(t, table)

	rejectedTags := tagset.CompositeTagsFromSlice([]string{"service:other"})
	assert.False(t, cache.isAllowed(rejectedTags, 100))
	assert.Equal(t, uint64(0), table.conflicts.Load())

	// Simulating a duplicate write of the same entry does not increment conflicts.
	slotIdx := uint64(100) & table.mask
	entry := table.slots[slotIdx].Load()
	prev := table.slots[slotIdx].Swap(entry)
	assert.Equal(t, entry, prev)
	assert.Equal(t, uint64(0), table.conflicts.Load())
}

func TestServiceDecisionCacheRapidConflictsDoubleSizeAndWindowResets(t *testing.T) {
	var fakeNow atomic.Int64
	fakeNow.Store(1000)

	cache := serviceDecisionCache{nowUnix: fakeNow.Load}
	cache.setAllowlist(servicefilter.NewAllowlist([]string{"api"}))

	rejectedTags := tagset.CompositeTagsFromSlice([]string{"service:other"})
	require.Equal(t, serviceCacheMinSize, len(cache.table.Load().slots))

	// Drive conflicts within < 60s to trigger 1024 -> 2048 -> 4096.
	for idx := uint64(1); idx <= 3000; idx++ {
		_ = cache.isAllowed(rejectedTags, idx)
	}
	assert.GreaterOrEqual(t, len(cache.table.Load().slots), serviceCacheMinSize*2)

	// Advance clock >= 60s and confirm conflicts reset without growing.
	sizeBefore := len(cache.table.Load().slots)
	fakeNow.Add(serviceCacheWindowSec)
	tableBefore := cache.table.Load()
	threshold := uint64(sizeBefore / 4)
	tableBefore.conflicts.Store(threshold)
	cache.maybeResize(tableBefore, threshold)

	assert.Equal(t, tableBefore, cache.table.Load())
	assert.Equal(t, sizeBefore, len(cache.table.Load().slots))
	assert.Equal(t, uint64(0), tableBefore.conflicts.Load())
	assert.Equal(t, fakeNow.Load(), tableBefore.windowStart.Load())
}

func TestServiceDecisionCacheHardCapAndReset(t *testing.T) {
	var fakeNow atomic.Int64
	fakeNow.Store(2000)

	cache := serviceDecisionCache{nowUnix: fakeNow.Load}
	allowAPI := servicefilter.NewAllowlist([]string{"api"})
	cache.setAllowlist(allowAPI)

	// Jump straight to max size and verify no further growth or conflict counting.
	cache.table.Store(newServiceDecisionTable(allowAPI, serviceCacheMaxSize, fakeNow.Load()))
	maxTable := cache.table.Load()
	require.Equal(t, serviceCacheMaxSize, len(maxTable.slots))

	rejectedTags := tagset.CompositeTagsFromSlice([]string{"service:other"})
	assert.False(t, cache.isAllowed(rejectedTags, 1))
	assert.False(t, cache.isAllowed(rejectedTags, 1+serviceCacheMaxSize))
	assert.Equal(t, maxTable, cache.table.Load())
	assert.Equal(t, uint64(0), maxTable.conflicts.Load())

	// Swapping allowlist invalidates cached decisions while keeping table capacity.
	otherTags := tagset.CompositeTagsFromSlice([]string{"service:other"})
	cache.setAllowlist(servicefilter.NewAllowlist([]string{"other"}))
	assert.Equal(t, serviceCacheMaxSize, len(cache.table.Load().slots))
	assert.True(t, cache.isAllowed(otherTags, 1))

	// Clearing allowlist frees the table and allows all.
	cache.setAllowlist(nil)
	assert.Nil(t, cache.table.Load())
	assert.True(t, cache.isAllowed(rejectedTags, 1))
}

func TestServiceDecisionCacheConcurrentRace(t *testing.T) {
	var cache serviceDecisionCache
	cache.setAllowlist(servicefilter.NewAllowlist([]string{"api"}))

	apiTags := tagset.CompositeTagsFromSlice([]string{"service:api"})
	webTags := tagset.CompositeTagsFromSlice([]string{"service:web"})

	var stop atomic.Bool
	var wg sync.WaitGroup

	for worker := 0; worker < 8; worker++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			base := uint64(workerID+1) * 10000
			for idx := uint64(0); !stop.Load(); idx++ {
				key := base + (idx % 4096)
				if key%2 == 0 {
					_ = cache.isAllowed(apiTags, key)
				} else {
					_ = cache.isAllowed(webTags, key)
				}
			}
		}(worker)
	}

	for iter := 0; iter < 50; iter++ {
		if iter%2 == 0 {
			cache.setAllowlist(servicefilter.NewAllowlist([]string{"web"}))
		} else {
			cache.setAllowlist(servicefilter.NewAllowlist([]string{"api"}))
		}
	}
	stop.Store(true)
	wg.Wait()

	cache.setAllowlist(servicefilter.NewAllowlist([]string{"web"}))
	assert.False(t, cache.isAllowed(apiTags, 10000))
	assert.True(t, cache.isAllowed(webTags, 10001))
}
