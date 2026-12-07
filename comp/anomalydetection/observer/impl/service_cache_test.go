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

	allowedSample := &metricObs{tags: tagset.CompositeTagsFromSlice([]string{"service:api"})}
	rejectedSample := &metricObs{tags: tagset.CompositeTagsFromSlice([]string{"service:other"})}

	const key1 uint64 = 7
	const key2 uint64 = 7 + serviceCacheMinSize

	assert.True(t, cache.isAllowedView(allowedSample, key1))
	assert.False(t, cache.isAllowedView(rejectedSample, key2))
	assert.Equal(t, uint64(1), cache.table.Load().conflicts.Load())

	// key1 was evicted by key2 and must re-evaluate cleanly without a false hit.
	assert.True(t, cache.isAllowedView(allowedSample, key1))
	assert.Equal(t, uint64(2), cache.table.Load().conflicts.Load())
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
}

func TestServiceDecisionCacheRapidConflictsDoubleSizeAndWindowResets(t *testing.T) {
	var fakeNow atomic.Int64
	fakeNow.Store(1000)

	cache := serviceDecisionCache{nowUnix: fakeNow.Load}
	cache.setFilter(servicefilter.NewFilter(servicefilter.PolicyBlock, servicefilter.UntaggedInherit, []string{"api"}))

	rejectedSample := &metricObs{tags: tagset.CompositeTagsFromSlice([]string{"service:other"})}
	require.Equal(t, serviceCacheMinSize, len(cache.table.Load().slots))

	// Drive conflicts within < 60s to trigger 1024 -> 2048 -> 4096.
	for idx := uint64(1); idx <= 3000; idx++ {
		_ = cache.isAllowedView(rejectedSample, idx)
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
	allowAPI := servicefilter.NewFilter(servicefilter.PolicyBlock, servicefilter.UntaggedInherit, []string{"api"})
	cache.setFilter(allowAPI)

	// Jump straight to max size and verify no further growth or conflict counting.
	cache.table.Store(newServiceDecisionTable(allowAPI, serviceCacheMaxSize, fakeNow.Load()))
	maxTable := cache.table.Load()
	require.Equal(t, serviceCacheMaxSize, len(maxTable.slots))

	rejectedSample := &metricObs{tags: tagset.CompositeTagsFromSlice([]string{"service:other"})}
	assert.False(t, cache.isAllowedView(rejectedSample, 1))
	assert.False(t, cache.isAllowedView(rejectedSample, 1+serviceCacheMaxSize))
	assert.Equal(t, maxTable, cache.table.Load())
	assert.Equal(t, uint64(0), maxTable.conflicts.Load())

	// Swapping filter invalidates cached decisions while keeping table capacity.
	otherSample := &metricObs{tags: tagset.CompositeTagsFromSlice([]string{"service:other"})}
	cache.setFilter(servicefilter.NewFilter(servicefilter.PolicyBlock, servicefilter.UntaggedInherit, []string{"other"}))
	assert.Equal(t, serviceCacheMaxSize, len(cache.table.Load().slots))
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
	assert.Empty(t, table.slots)

	panicSample := &countingTagsMetricView{panicTags: true}
	assert.False(t, cache.isAllowedView(panicSample, 0))
	assert.False(t, cache.isAllowedView(panicSample, 12345))
	assert.Equal(t, float64(0), testing.AllocsPerRun(100, func() {
		_ = cache.isAllowedView(panicSample, 12345)
	}))

	// Swapping from blockAll to a slotted filter initializes serviceCacheMinSize slots.
	cache.setFilter(servicefilter.NewFilter(servicefilter.PolicyAllow, servicefilter.UntaggedInherit, []string{"db"}))
	require.NotNil(t, cache.table.Load())
	assert.False(t, cache.table.Load().blockAll)
	assert.Equal(t, serviceCacheMinSize, len(cache.table.Load().slots))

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
