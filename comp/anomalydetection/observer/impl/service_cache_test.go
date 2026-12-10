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
	observerdef "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/def"
	"github.com/DataDog/datadog-agent/pkg/tagset"
)

type countingTagsMetricView struct {
	observerdef.MetricView
	tags      tagset.CompositeTags
	tagReads  int
	panicTags bool
}

func (v *countingTagsMetricView) GetTags() tagset.CompositeTags {
	if v.panicTags {
		panic("GetTags must not be called")
	}
	v.tagReads++
	return v.tags
}

func TestServiceDecisionCacheDisabledAllowsAllZeroAllocs(t *testing.T) {
	var cache serviceDecisionCache
	sample := &metricObs{tags: tagset.CompositeTagsFromSlice([]string{"service:other"})}
	assert.True(t, cache.isAllowedView(sample, 12345))
	assert.Equal(t, float64(0), testing.AllocsPerRun(100, func() {
		_ = cache.isAllowedView(sample, 12345)
	}))
}

func TestServiceDecisionCacheHitAndZeroKeyBypass(t *testing.T) {
	var cache serviceDecisionCache
	cache.setFilter(servicefilter.NewFilter(servicefilter.PolicyBlock, servicefilter.UntaggedInherit, []string{"api"}))

	allowedSample := &metricObs{tags: tagset.CompositeTagsFromSlice([]string{"service:api"})}
	rejectedSample := &metricObs{tags: tagset.CompositeTagsFromSlice([]string{"service:other"})}

	const key uint64 = 424242
	assert.True(t, cache.isAllowedView(allowedSample, key))
	// A hit on the same contextKey returns the cached decision without re-scanning tags.
	assert.True(t, cache.isAllowedView(rejectedSample, key))

	const rejectedKey uint64 = 999999
	assert.False(t, cache.isAllowedView(rejectedSample, rejectedKey))
	assert.False(t, cache.isAllowedView(allowedSample, rejectedKey))

	// contextKey == 0 bypasses the cache and always evaluates tags.
	assert.True(t, cache.isAllowedView(allowedSample, 0))
	assert.False(t, cache.isAllowedView(rejectedSample, 0))

	// Steady-state hit allocates nothing.
	assert.Equal(t, float64(0), testing.AllocsPerRun(100, func() {
		_ = cache.isAllowedView(rejectedSample, key)
	}))
}

func TestServiceDecisionCacheLazyGetTags(t *testing.T) {
	var cache serviceDecisionCache
	panicView := &countingTagsMetricView{panicTags: true}

	// Disabled filter must never call GetTags.
	assert.True(t, cache.isAllowedView(panicView, 0))
	assert.True(t, cache.isAllowedView(panicView, 123))

	cache.setFilter(servicefilter.NewFilter(servicefilter.PolicyBlock, servicefilter.UntaggedInherit, []string{"api"}))

	allowedMiss := &countingTagsMetricView{tags: tagset.CompositeTagsFromSlice([]string{"service:api"})}
	assert.True(t, cache.isAllowedView(allowedMiss, 1001))
	assert.Equal(t, 1, allowedMiss.tagReads)

	rejectedMiss := &countingTagsMetricView{tags: tagset.CompositeTagsFromSlice([]string{"service:other"})}
	assert.False(t, cache.isAllowedView(rejectedMiss, 1002))
	assert.Equal(t, 1, rejectedMiss.tagReads)

	// Cache hits (both allowed and rejected) must not call GetTags.
	assert.True(t, cache.isAllowedView(panicView, 1001))
	assert.False(t, cache.isAllowedView(panicView, 1002))

	// contextKey == 0 must call GetTags every time.
	assert.True(t, cache.isAllowedView(allowedMiss, 0))
	assert.Equal(t, 2, allowedMiss.tagReads)
}

func TestServiceDecisionCacheSlotCollisionHasNoFalseHits(t *testing.T) {
	var cache serviceDecisionCache
	cache.setFilter(servicefilter.NewFilter(servicefilter.PolicyBlock, servicefilter.UntaggedInherit, []string{"api"}))
	table := cache.table.Load()
	require.NotNil(t, table)
	numBuckets := uint64(len(table.buckets))

	allowedTags := tagset.CompositeTagsFromSlice([]string{"service:api"})
	rejectedTags := tagset.CompositeTagsFromSlice([]string{"service:other"})
	allowedViews := []*countingTagsMetricView{
		{tags: allowedTags},
		{tags: allowedTags},
	}
	rejectedViews := []*countingTagsMetricView{
		{tags: rejectedTags},
		{tags: rejectedTags},
		{tags: rejectedTags},
	}
	panicView := &countingTagsMetricView{panicTags: true}

	// Four distinct keys mapping to the same bucket must stay cached with 0 conflicts.
	const base uint64 = 7
	k0 := base
	k1 := base + numBuckets
	k2 := base + 2*numBuckets
	k3 := base + 3*numBuckets
	k4 := base + 4*numBuckets

	assert.True(t, cache.isAllowedView(allowedViews[0], k0))
	assert.False(t, cache.isAllowedView(rejectedViews[0], k1))
	assert.True(t, cache.isAllowedView(allowedViews[1], k2))
	assert.False(t, cache.isAllowedView(rejectedViews[1], k3))
	assert.Equal(t, uint64(0), table.conflicts.Load())

	// All 4 colliding keys hit without calling GetTags.
	assert.True(t, cache.isAllowedView(panicView, k0))
	assert.False(t, cache.isAllowedView(panicView, k1))
	assert.True(t, cache.isAllowedView(panicView, k2))
	assert.False(t, cache.isAllowedView(panicView, k3))

	// A 5th colliding key evicts one way and increments conflicts; evicted key re-evaluates cleanly.
	assert.False(t, cache.isAllowedView(rejectedViews[2], k4))
	assert.Equal(t, uint64(1), table.conflicts.Load())
	assert.True(t, cache.isAllowedView(allowedViews[0], k0))
	assert.False(t, cache.isAllowedView(rejectedViews[0], k1))
}

func TestServiceDecisionCacheColdFillAndDuplicateMissDoNotCountConflicts(t *testing.T) {
	var cache serviceDecisionCache
	cache.setFilter(servicefilter.NewFilter(servicefilter.PolicyBlock, servicefilter.UntaggedInherit, []string{"api"}))
	table := cache.table.Load()
	require.NotNil(t, table)

	rejectedSample := &metricObs{tags: tagset.CompositeTagsFromSlice([]string{"service:other"})}
	assert.False(t, cache.isAllowedView(rejectedSample, 100))
	assert.Equal(t, uint64(0), table.conflicts.Load())

	// Duplicate storeDecision on the same key and decision must not increment conflicts.
	cache.storeDecision(table, 100, false)
	assert.Equal(t, uint64(0), table.conflicts.Load())

	// Concurrent cold misses on the same key must not duplicate the entry across multiple ways.
	const raceKey uint64 = 555
	var wg sync.WaitGroup
	for worker := 0; worker < 8; worker++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = cache.isAllowedView(rejectedSample, raceKey)
		}()
	}
	wg.Wait()

	bucket := &table.buckets[raceKey&table.mask]
	keyTag := raceKey &^ table.mask
	matches := 0
	for way := range bucket.slots {
		if bucket.slots[way].Load()&^serviceCacheUsed == keyTag|serviceCacheRejected {
			matches++
		}
	}
	assert.Equal(t, 1, matches)
}

func TestServiceDecisionCacheRapidConflictsDoubleSizeAndWindowResets(t *testing.T) {
	var fakeNow atomic.Int64
	fakeNow.Store(1000)

	cache := serviceDecisionCache{nowUnix: fakeNow.Load}
	cache.setFilter(servicefilter.NewFilter(servicefilter.PolicyBlock, servicefilter.UntaggedInherit, []string{"api"}))

	rejectedSample := &metricObs{tags: tagset.CompositeTagsFromSlice([]string{"service:other"})}
	require.Equal(t, serviceCacheMinSize, cache.table.Load().totalSlots())

	// Drive conflicts within < 60s to trigger 1024 -> 2048 -> 4096.
	for idx := uint64(1); idx <= 3000; idx++ {
		_ = cache.isAllowedView(rejectedSample, idx)
	}
	assert.GreaterOrEqual(t, cache.table.Load().totalSlots(), serviceCacheMinSize*2)

	// Advance clock >= 60s and confirm conflicts reset without growing.
	sizeBefore := cache.table.Load().totalSlots()
	fakeNow.Add(serviceCacheWindowSec)
	tableBefore := cache.table.Load()
	threshold := uint64(sizeBefore / 4)
	tableBefore.conflicts.Store(threshold)
	cache.maybeResize(tableBefore, threshold)

	assert.Equal(t, tableBefore, cache.table.Load())
	assert.Equal(t, sizeBefore, cache.table.Load().totalSlots())
	assert.Equal(t, uint64(0), tableBefore.conflicts.Load())
	assert.Equal(t, fakeNow.Load(), tableBefore.windowStart.Load())
}

func TestServiceDecisionCacheGrowthRehashesWithoutInvalidation(t *testing.T) {
	var fakeNow atomic.Int64
	fakeNow.Store(1000)

	cache := serviceDecisionCache{nowUnix: fakeNow.Load}
	cache.setFilter(servicefilter.NewFilter(servicefilter.PolicyBlock, servicefilter.UntaggedInherit, []string{"api"}))
	require.Equal(t, serviceCacheMinSize, cache.table.Load().totalSlots())

	allowedSample := &countingTagsMetricView{tags: tagset.CompositeTagsFromSlice([]string{"service:api"})}
	rejectedSample := &countingTagsMetricView{tags: tagset.CompositeTagsFromSlice([]string{"service:other"})}

	// Seed keys before growth, then trigger doubling via rapid conflicts.
	const allowedKey uint64 = 0x123456789ABCDEF0
	const rejectedKey uint64 = 0x0FEDCBA987654321
	assert.True(t, cache.isAllowedView(allowedSample, allowedKey))
	assert.False(t, cache.isAllowedView(rejectedSample, rejectedKey))

	// Drive conflicts on bucket 0 so allowedKey and rejectedKey are not evicted before growth.
	for idx := uint64(1); idx <= 300; idx++ {
		_ = cache.isAllowedView(rejectedSample, idx<<8)
	}
	require.Equal(t, serviceCacheMinSize*2, cache.table.Load().totalSlots())

	// Keys cached before growth must still hit without reading tags.
	allowedNoRead := &countingTagsMetricView{panicTags: true}
	rejectedNoRead := &countingTagsMetricView{panicTags: true}
	assert.True(t, cache.isAllowedView(allowedNoRead, allowedKey))
	assert.False(t, cache.isAllowedView(rejectedNoRead, rejectedKey))
}

func TestServiceDecisionCacheShrinkPreconditions(t *testing.T) {
	var fakeNow atomic.Int64
	fakeNow.Store(1000)

	cache := serviceDecisionCache{nowUnix: fakeNow.Load}

	// Nil and blockAll tables must be no-ops.
	cache.maybeShrink()
	assert.Nil(t, cache.table.Load())

	cache.setFilter(servicefilter.NewFilter(servicefilter.PolicyBlock, servicefilter.UntaggedInherit, nil))
	blockTable := cache.table.Load()
	fakeNow.Add(serviceCacheShrinkWindowSec * 3)
	cache.maybeShrink()
	assert.Equal(t, blockTable, cache.table.Load())

	// Tables smaller than serviceCacheMinShrinkSize must not shrink.
	allowAPI := servicefilter.NewFilter(servicefilter.PolicyBlock, servicefilter.UntaggedInherit, []string{"api"})
	cache.table.Store(newServiceDecisionTable(allowAPI, serviceCacheMinShrinkSize/2, fakeNow.Load()))
	smallTable := cache.table.Load()
	fakeNow.Add(serviceCacheShrinkWindowSec * 3)
	cache.maybeShrink()
	assert.Equal(t, smallTable, cache.table.Load())

	// Tables >= serviceCacheMinShrinkSize must not shrink before serviceCacheShrinkWindowSec elapses.
	cache.table.Store(newServiceDecisionTable(allowAPI, serviceCacheMinShrinkSize, fakeNow.Load()))
	largeTable := cache.table.Load()
	fakeNow.Add(serviceCacheShrinkWindowSec - 1)
	cache.maybeShrink()
	assert.Equal(t, largeTable, cache.table.Load())
	assert.Equal(t, uint32(0), largeTable.lowUsageWindows.Load())
}

func TestServiceDecisionCacheSweepDoesNotInvalidateAndMarksUsedOnHit(t *testing.T) {
	var fakeNow atomic.Int64
	fakeNow.Store(1000)

	cache := serviceDecisionCache{nowUnix: fakeNow.Load}
	allowAPI := servicefilter.NewFilter(servicefilter.PolicyBlock, servicefilter.UntaggedInherit, []string{"api"})
	cache.table.Store(newServiceDecisionTable(allowAPI, serviceCacheMinShrinkSize, fakeNow.Load()))

	allowedSample := &countingTagsMetricView{tags: tagset.CompositeTagsFromSlice([]string{"service:api"})}
	const key uint64 = 0x1122334455667788
	assert.True(t, cache.isAllowedView(allowedSample, key))

	// First sweep clears serviceCacheUsed without invalidating the entry.
	fakeNow.Add(serviceCacheShrinkWindowSec)
	cache.maybeShrink()
	table := cache.table.Load()
	require.Equal(t, serviceCacheMinShrinkSize, table.totalSlots())
	assert.Equal(t, uint32(1), table.lowUsageWindows.Load())

	// Subsequent hit must succeed without GetTags and set serviceCacheUsed back to 1.
	noReadSample := &countingTagsMetricView{panicTags: true}
	assert.True(t, cache.isAllowedView(noReadSample, key))

	bucket := &table.buckets[key&table.mask]
	keyTag := key &^ table.mask
	foundUsed := false
	for way := range bucket.slots {
		if bucket.slots[way].Load() == keyTag|serviceCacheAllowed|serviceCacheUsed {
			foundUsed = true
			break
		}
	}
	assert.True(t, foundUsed)
}

func TestServiceDecisionCacheShrinkHysteresisAndRehash(t *testing.T) {
	var fakeNow atomic.Int64
	fakeNow.Store(1000)

	cache := serviceDecisionCache{nowUnix: fakeNow.Load}
	allowAPI := servicefilter.NewFilter(servicefilter.PolicyBlock, servicefilter.UntaggedInherit, []string{"api"})
	cache.table.Store(newServiceDecisionTable(allowAPI, serviceCacheMinShrinkSize, fakeNow.Load()))

	allowedSample := &countingTagsMetricView{tags: tagset.CompositeTagsFromSlice([]string{"service:api"})}
	rejectedSample := &countingTagsMetricView{tags: tagset.CompositeTagsFromSlice([]string{"service:other"})}

	// Populate 1,100 keys (> 6.25% of 16,384 = 1,024) so window 1 resets if active, or test recovery on window 2.
	const activeKey uint64 = 100001
	const staleKey uint64 = 100002
	assert.True(t, cache.isAllowedView(allowedSample, activeKey))
	assert.False(t, cache.isAllowedView(rejectedSample, staleKey))

	// Window 1: only 2 keys used (< 6.25%) -> increments lowUsageWindows to 1, no shrink.
	fakeNow.Add(serviceCacheShrinkWindowSec)
	cache.maybeShrink()
	require.Equal(t, serviceCacheMinShrinkSize, cache.table.Load().totalSlots())
	assert.Equal(t, uint32(1), cache.table.Load().lowUsageWindows.Load())

	// Window 2 recovery: populate >= 1,024 keys -> resets lowUsageWindows to 0 without shrinking.
	for idx := uint64(1); idx <= 1100; idx++ {
		_ = cache.isAllowedView(rejectedSample, 200000+idx)
	}
	fakeNow.Add(serviceCacheShrinkWindowSec)
	cache.maybeShrink()
	require.Equal(t, serviceCacheMinShrinkSize, cache.table.Load().totalSlots())
	assert.Equal(t, uint32(0), cache.table.Load().lowUsageWindows.Load())

	// Window 3: 0 keys used (< 6.25%) -> lowUsageWindows = 1.
	fakeNow.Add(serviceCacheShrinkWindowSec)
	cache.maybeShrink()
	require.Equal(t, serviceCacheMinShrinkSize, cache.table.Load().totalSlots())
	assert.Equal(t, uint32(1), cache.table.Load().lowUsageWindows.Load())

	// Touch only activeKey in window 4; staleKey remains unused.
	noReadSample := &countingTagsMetricView{panicTags: true}
	assert.True(t, cache.isAllowedView(noReadSample, activeKey))

	// Window 4: 1 key used (< 6.25%) -> shrinks by / 4 and rehashes only activeKey.
	fakeNow.Add(serviceCacheShrinkWindowSec)
	cache.maybeShrink()
	shrunkTable := cache.table.Load()
	require.Equal(t, serviceCacheMinShrinkSize/serviceCacheShrinkDivisor, shrunkTable.totalSlots())
	assert.Equal(t, uint32(0), shrunkTable.lowUsageWindows.Load())

	// activeKey stays cached without GetTags; staleKey was dropped and must miss.
	assert.True(t, cache.isAllowedView(noReadSample, activeKey))
	staleRead := &countingTagsMetricView{tags: tagset.CompositeTagsFromSlice([]string{"service:other"})}
	assert.False(t, cache.isAllowedView(staleRead, staleKey))
	assert.Equal(t, 1, staleRead.tagReads)
}

func TestServiceDecisionCacheHardCapAndReset(t *testing.T) {
	var fakeNow atomic.Int64
	fakeNow.Store(2000)

	cache := serviceDecisionCache{nowUnix: fakeNow.Load}
	allowAPI := servicefilter.NewFilter(servicefilter.PolicyBlock, servicefilter.UntaggedInherit, []string{"api"})
	cache.setFilter(allowAPI)

	// Jump straight to max size and verify no further growth or conflict counting.
	cache.table.Store(newServiceDecisionTable(allowAPI, serviceCacheMaxSize, fakeNow.Load()))
	maxTable := cache.table.Load()
	require.Equal(t, serviceCacheMaxSize, maxTable.totalSlots())

	rejectedSample := &metricObs{tags: tagset.CompositeTagsFromSlice([]string{"service:other"})}
	assert.False(t, cache.isAllowedView(rejectedSample, 1))
	assert.False(t, cache.isAllowedView(rejectedSample, 1+serviceCacheMaxSize))
	assert.Equal(t, maxTable, cache.table.Load())
	assert.Equal(t, uint64(0), maxTable.conflicts.Load())

	// Swapping filter invalidates cached decisions while keeping table capacity.
	otherSample := &metricObs{tags: tagset.CompositeTagsFromSlice([]string{"service:other"})}
	cache.setFilter(servicefilter.NewFilter(servicefilter.PolicyBlock, servicefilter.UntaggedInherit, []string{"other"}))
	assert.Equal(t, serviceCacheMaxSize, cache.table.Load().totalSlots())
	assert.True(t, cache.isAllowedView(otherSample, 1))

	// Clearing filter frees the table and allows all.
	cache.setFilter(nil)
	assert.Nil(t, cache.table.Load())
	assert.True(t, cache.isAllowedView(rejectedSample, 1))
}

func TestServiceDecisionCacheBlockAllAndPolicySwaps(t *testing.T) {
	var cache serviceDecisionCache
	cache.setFilter(servicefilter.NewFilter(servicefilter.PolicyBlock, servicefilter.UntaggedInherit, nil))
	table := cache.table.Load()
	require.NotNil(t, table)
	assert.True(t, table.blockAll)
	assert.Empty(t, table.buckets)

	panicSample := &countingTagsMetricView{panicTags: true}
	assert.False(t, cache.isAllowedView(panicSample, 0))
	assert.False(t, cache.isAllowedView(panicSample, 12345))
	assert.Equal(t, float64(0), testing.AllocsPerRun(100, func() {
		_ = cache.isAllowedView(panicSample, 12345)
	}))

	// Swapping from blockAll to a bucketed filter initializes serviceCacheMinSize total slots.
	cache.setFilter(servicefilter.NewFilter(servicefilter.PolicyAllow, servicefilter.UntaggedInherit, []string{"db"}))
	require.NotNil(t, cache.table.Load())
	assert.False(t, cache.table.Load().blockAll)
	assert.Equal(t, serviceCacheMinSize, cache.table.Load().totalSlots())

	dbSample := &metricObs{tags: tagset.CompositeTagsFromSlice([]string{"service:db"})}
	apiSample := &metricObs{tags: tagset.CompositeTagsFromSlice([]string{"service:api"})}
	untaggedSample := &metricObs{tags: tagset.CompositeTagsFromSlice([]string{"env:prod"})}
	assert.False(t, cache.isAllowedView(dbSample, 10))
	assert.True(t, cache.isAllowedView(apiSample, 11))
	assert.True(t, cache.isAllowedView(untaggedSample, 12))
	assert.False(t, cache.isAllowedView(untaggedSample, 10))

	// PolicyBlock with UntaggedAllow must not use the blockAll fast path.
	cache.setFilter(servicefilter.NewFilter(servicefilter.PolicyBlock, servicefilter.UntaggedAllow, nil))
	require.NotNil(t, cache.table.Load())
	assert.False(t, cache.table.Load().blockAll)
	assert.True(t, cache.isAllowedView(untaggedSample, 20))
	assert.False(t, cache.isAllowedView(apiSample, 21))
}

func TestServiceDecisionCacheConcurrentRace(t *testing.T) {
	var cache serviceDecisionCache
	cache.setFilter(servicefilter.NewFilter(servicefilter.PolicyBlock, servicefilter.UntaggedInherit, []string{"api"}))

	apiSample := &metricObs{tags: tagset.CompositeTagsFromSlice([]string{"service:api"})}
	webSample := &metricObs{tags: tagset.CompositeTagsFromSlice([]string{"service:web"})}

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
					_ = cache.isAllowedView(apiSample, key)
				} else {
					_ = cache.isAllowedView(webSample, key)
				}
			}
		}(worker)
	}

	for iter := 0; iter < 50; iter++ {
		if iter%2 == 0 {
			cache.setFilter(servicefilter.NewFilter(servicefilter.PolicyBlock, servicefilter.UntaggedInherit, []string{"web"}))
		} else {
			cache.setFilter(servicefilter.NewFilter(servicefilter.PolicyBlock, servicefilter.UntaggedInherit, []string{"api"}))
		}
	}
	stop.Store(true)
	wg.Wait()

	cache.setFilter(servicefilter.NewFilter(servicefilter.PolicyBlock, servicefilter.UntaggedInherit, []string{"web"}))
	assert.False(t, cache.isAllowedView(apiSample, 10000))
	assert.True(t, cache.isAllowedView(webSample, 10001))
}
