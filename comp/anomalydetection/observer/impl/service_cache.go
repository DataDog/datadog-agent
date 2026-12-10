// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package observerimpl

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/DataDog/datadog-agent/comp/anomalydetection/internal/servicefilter"
	observerdef "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/def"
)

const (
	serviceCacheMinSize                  = 1 << 10
	serviceCacheMaxSize                  = 1 << 20
	serviceCacheWindowSec                = int64(60)
	serviceCacheBucketWays               = 4
	serviceCacheMinShrinkSize            = 1 << 14
	serviceCacheShrinkWindowSec          = int64(300)
	serviceCacheShrinkDivisor            = 4
	serviceCacheShrinkUsageDivisor       = 16
	serviceCacheShrinkConsecutiveWindows = 2

	serviceCacheEmpty     = uint64(0)
	serviceCacheRejected  = uint64(1)
	serviceCacheAllowed   = uint64(2)
	serviceCacheStateMask = uint64(3)
	// Bit 2 is free because numBuckets >= 256 keeps table.mask >= 0xFF.
	serviceCacheUsed = uint64(4)
)

var serviceCacheEpoch = time.Now()

type serviceDecisionBucket struct {
	slots [serviceCacheBucketWays]atomic.Uint64
}

type serviceDecisionTable struct {
	filter   *servicefilter.Filter
	blockAll bool
	mask     uint64
	buckets  []serviceDecisionBucket
	// Pad to a separate 64-byte cache line to avoid false sharing with writable conflict fields.
	_ [64]byte

	conflicts       atomic.Uint64
	windowStart     atomic.Int64
	lastSweepSec    atomic.Int64
	lowUsageWindows atomic.Uint32
}

func (table *serviceDecisionTable) totalSlots() int {
	if table == nil {
		return 0
	}
	return len(table.buckets) * serviceCacheBucketWays
}

type serviceDecisionCache struct {
	table atomic.Pointer[serviceDecisionTable]
	// Pad to a separate 64-byte cache line to avoid false sharing with resizeMu.
	_ [64]byte

	resizeMu sync.Mutex
	nowUnix  func() int64
}

func newServiceDecisionTable(filter *servicefilter.Filter, totalSlots int, nowSec int64) *serviceDecisionTable {
	numBuckets := totalSlots / serviceCacheBucketWays
	table := &serviceDecisionTable{
		filter:  filter,
		mask:    uint64(numBuckets - 1),
		buckets: make([]serviceDecisionBucket, numBuckets),
	}
	table.windowStart.Store(nowSec)
	table.lastSweepSec.Store(nowSec)
	return table
}

func (cache *serviceDecisionCache) currentNowUnix() int64 {
	if cache.nowUnix != nil {
		return cache.nowUnix()
	}
	return int64(time.Since(serviceCacheEpoch).Seconds())
}

// setFilter atomically swaps the active service filter and resets cached entries.
func (cache *serviceDecisionCache) setFilter(filter *servicefilter.Filter) {
	cache.resizeMu.Lock()
	defer cache.resizeMu.Unlock()
	if filter == nil || filter.AllowsAll() {
		cache.table.Store(nil)
		return
	}
	if filter.BlocksAll() {
		cache.table.Store(&serviceDecisionTable{filter: filter, blockAll: true})
		return
	}
	size := serviceCacheMinSize
	if current := cache.table.Load(); current != nil && current.totalSlots() > 0 {
		size = current.totalSlots()
	}
	cache.table.Store(newServiceDecisionTable(filter, size, cache.currentNowUnix()))
}

// isAllowedView checks whether sample's tags pass the active service filter without calling GetTags on hits or fast paths.
func (cache *serviceDecisionCache) isAllowedView(sample observerdef.MetricView, contextKey uint64) bool {
	table := cache.table.Load()
	if table == nil {
		return true
	}
	if table.blockAll {
		return false
	}
	if contextKey == 0 {
		return table.filter.AllowsCompositeTags(sample.GetTags())
	}
	if allowed, hit := lookupServiceDecision(table, contextKey); hit {
		return allowed
	}
	allowed := table.filter.AllowsCompositeTags(sample.GetTags())
	cache.storeDecision(table, contextKey, allowed)
	return allowed
}

func lookupServiceDecision(table *serviceDecisionTable, contextKey uint64) (bool, bool) {
	bucket := &table.buckets[contextKey&table.mask]
	keyTag := contextKey &^ table.mask
	for way := range bucket.slots {
		entry := bucket.slots[way].Load()
		if entry == serviceCacheEmpty {
			return false, false
		}
		base := entry &^ serviceCacheUsed
		if base == keyTag|serviceCacheRejected || base == keyTag|serviceCacheAllowed {
			if entry&serviceCacheUsed == 0 {
				bucket.slots[way].CompareAndSwap(entry, entry|serviceCacheUsed)
			}
			return base == keyTag|serviceCacheAllowed, true
		}
	}
	return false, false
}

func (cache *serviceDecisionCache) storeDecision(table *serviceDecisionTable, contextKey uint64, allowed bool) {
	bucket := &table.buckets[contextKey&table.mask]
	keyTag := contextKey &^ table.mask
	state := serviceCacheRejected
	if allowed {
		state = serviceCacheAllowed
	}
	baseEntry := keyTag | state
	newEntry := baseEntry | serviceCacheUsed

	for way := range bucket.slots {
		entry := bucket.slots[way].Load()
		if entry == newEntry {
			return
		}
		if entry&^serviceCacheUsed == baseEntry {
			bucket.slots[way].CompareAndSwap(entry, newEntry)
			return
		}
		if entry == serviceCacheEmpty {
			if bucket.slots[way].CompareAndSwap(serviceCacheEmpty, newEntry) {
				return
			}
			if bucket.slots[way].Load()&^serviceCacheUsed == baseEntry {
				return
			}
		}
	}

	victimWay := (contextKey >> 20) & (serviceCacheBucketWays - 1)
	if table.totalSlots() >= serviceCacheMaxSize {
		bucket.slots[victimWay].Store(newEntry)
		return
	}

	prev := bucket.slots[victimWay].Swap(newEntry)
	if prev != serviceCacheEmpty && prev&^serviceCacheUsed != baseEntry {
		threshold := uint64(table.totalSlots() / 4)
		if table.conflicts.Add(1) >= threshold {
			cache.maybeResize(table, threshold)
		}
	}
}

func (cache *serviceDecisionCache) maybeResize(table *serviceDecisionTable, threshold uint64) {
	if !cache.resizeMu.TryLock() {
		return
	}
	defer cache.resizeMu.Unlock()

	if cache.table.Load() != table || table.conflicts.Load() < threshold {
		return
	}
	nowSec := cache.currentNowUnix()
	if nowSec-table.windowStart.Load() >= serviceCacheWindowSec {
		table.conflicts.Store(0)
		table.windowStart.Store(nowSec)
		return
	}
	cache.table.Store(rehashServiceDecisionTable(table, table.totalSlots()*2, nowSec, false))
}

func (cache *serviceDecisionCache) maybeShrink() {
	table := cache.table.Load()
	if table == nil || table.blockAll || table.totalSlots() < serviceCacheMinShrinkSize {
		return
	}
	nowSec := cache.currentNowUnix()
	if nowSec-table.lastSweepSec.Load() < serviceCacheShrinkWindowSec {
		return
	}
	if !cache.resizeMu.TryLock() {
		return
	}
	defer cache.resizeMu.Unlock()

	table = cache.table.Load()
	if table == nil || table.blockAll || table.totalSlots() < serviceCacheMinShrinkSize {
		return
	}
	nowSec = cache.currentNowUnix()
	if nowSec-table.lastSweepSec.Load() < serviceCacheShrinkWindowSec {
		return
	}

	totalSlots := table.totalSlots()
	if table.lowUsageWindows.Load()+1 >= serviceCacheShrinkConsecutiveWindows {
		usedSlots := countUsedServiceSlots(table)
		if usedSlots*serviceCacheShrinkUsageDivisor < totalSlots {
			nextSize := max(totalSlots/serviceCacheShrinkDivisor, serviceCacheMinSize)
			cache.table.Store(rehashServiceDecisionTable(table, nextSize, nowSec, true))
			return
		}
		clearUsedServiceSlots(table)
		table.lowUsageWindows.Store(0)
		table.lastSweepSec.Store(nowSec)
		return
	}

	usedSlots := sweepAndClearUsedServiceSlots(table)
	table.lastSweepSec.Store(nowSec)
	if usedSlots*serviceCacheShrinkUsageDivisor < totalSlots {
		table.lowUsageWindows.Add(1)
	} else {
		table.lowUsageWindows.Store(0)
	}
}

func countUsedServiceSlots(table *serviceDecisionTable) int {
	usedSlots := 0
	for bucketIdx := range table.buckets {
		bucket := &table.buckets[bucketIdx]
		for way := range bucket.slots {
			if bucket.slots[way].Load()&serviceCacheUsed != 0 {
				usedSlots++
			}
		}
	}
	return usedSlots
}

func clearUsedServiceSlots(table *serviceDecisionTable) {
	for bucketIdx := range table.buckets {
		bucket := &table.buckets[bucketIdx]
		for way := range bucket.slots {
			entry := bucket.slots[way].Load()
			if entry&serviceCacheUsed != 0 {
				bucket.slots[way].CompareAndSwap(entry, entry&^serviceCacheUsed)
			}
		}
	}
}

func sweepAndClearUsedServiceSlots(table *serviceDecisionTable) int {
	usedSlots := 0
	for bucketIdx := range table.buckets {
		bucket := &table.buckets[bucketIdx]
		for way := range bucket.slots {
			entry := bucket.slots[way].Load()
			if entry&serviceCacheUsed != 0 {
				usedSlots++
				bucket.slots[way].CompareAndSwap(entry, entry&^serviceCacheUsed)
			}
		}
	}
	return usedSlots
}

func rehashServiceDecisionTable(oldTable *serviceDecisionTable, newTotalSlots int, nowSec int64, onlyUsed bool) *serviceDecisionTable {
	newTable := newServiceDecisionTable(oldTable.filter, newTotalSlots, nowSec)
	for oldBucketIdx := range oldTable.buckets {
		oldBucket := &oldTable.buckets[oldBucketIdx]
		for way := range oldBucket.slots {
			entry := oldBucket.slots[way].Load()
			state := entry & serviceCacheStateMask
			if state == serviceCacheEmpty {
				continue
			}
			if onlyUsed && entry&serviceCacheUsed == 0 {
				continue
			}
			contextKey := (entry &^ oldTable.mask) | uint64(oldBucketIdx)
			newBucket := &newTable.buckets[contextKey&newTable.mask]
			newEntry := (contextKey &^ newTable.mask) | state
			for newWay := range newBucket.slots {
				existing := newBucket.slots[newWay].Load()
				if existing == newEntry {
					break
				}
				if existing == serviceCacheEmpty {
					newBucket.slots[newWay].Store(newEntry)
					break
				}
			}
		}
	}
	return newTable
}
