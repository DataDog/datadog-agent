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
	"github.com/DataDog/datadog-agent/pkg/tagset"
)

const (
	serviceCacheMinSize   = 1 << 10
	serviceCacheMaxSize   = 1 << 20
	serviceCacheWindowSec = int64(60)

	serviceCacheEmpty    = uint64(0)
	serviceCacheRejected = uint64(1)
	serviceCacheAllowed  = uint64(2)
)

type serviceDecisionTable struct {
	allowlist *servicefilter.Allowlist
	mask      uint64
	slots     []atomic.Uint64
	// Pad to a separate 64-byte cache line to avoid false sharing with writable conflict fields.
	_ [64]byte

	conflicts   atomic.Uint64
	windowStart atomic.Int64
}

type serviceDecisionCache struct {
	table atomic.Pointer[serviceDecisionTable]
	// Pad to a separate 64-byte cache line to avoid false sharing with resizeMu.
	_ [64]byte

	resizeMu sync.Mutex
	nowUnix  func() int64
}

func clampServiceCacheSize(size int) int {
	if size <= serviceCacheMinSize {
		return serviceCacheMinSize
	}
	if size >= serviceCacheMaxSize {
		return serviceCacheMaxSize
	}
	power := serviceCacheMinSize
	for power < size && power < serviceCacheMaxSize {
		power <<= 1
	}
	return power
}

func newServiceDecisionTable(allowlist *servicefilter.Allowlist, size int, nowSec int64) *serviceDecisionTable {
	clamped := clampServiceCacheSize(size)
	table := &serviceDecisionTable{
		allowlist: allowlist,
		mask:      uint64(clamped - 1),
		slots:     make([]atomic.Uint64, clamped),
	}
	table.windowStart.Store(nowSec)
	return table
}

func (cache *serviceDecisionCache) currentNowUnix() int64 {
	if cache.nowUnix != nil {
		return cache.nowUnix()
	}
	return time.Now().Unix()
}

// setAllowlist atomically swaps the active allowlist and resets cached entries.
func (cache *serviceDecisionCache) setAllowlist(allowlist *servicefilter.Allowlist) {
	cache.resizeMu.Lock()
	defer cache.resizeMu.Unlock()
	if allowlist == nil {
		cache.table.Store(nil)
		return
	}
	size := serviceCacheMinSize
	if current := cache.table.Load(); current != nil {
		size = len(current.slots)
	}
	cache.table.Store(newServiceDecisionTable(allowlist, size, cache.currentNowUnix()))
}

// isAllowed checks whether tags match the active allowlist, using contextKey to cache decisions.
func (cache *serviceDecisionCache) isAllowed(tags tagset.CompositeTags, contextKey uint64) bool {
	table := cache.table.Load()
	if table == nil {
		return true
	}
	if contextKey == 0 {
		return table.allowlist.AllowsCompositeTags(tags)
	}
	if allowed, hit := lookupServiceDecision(table, contextKey); hit {
		return allowed
	}
	allowed := table.allowlist.AllowsCompositeTags(tags)
	cache.storeDecision(table, contextKey, allowed)
	return allowed
}

// isAllowedView checks whether sample's tags match the active allowlist without calling GetTags on hits or when disabled.
func (cache *serviceDecisionCache) isAllowedView(sample observerdef.MetricView, contextKey uint64) bool {
	table := cache.table.Load()
	if table == nil {
		return true
	}
	if contextKey == 0 {
		return table.allowlist.AllowsCompositeTags(sample.GetTags())
	}
	if allowed, hit := lookupServiceDecision(table, contextKey); hit {
		return allowed
	}
	allowed := table.allowlist.AllowsCompositeTags(sample.GetTags())
	cache.storeDecision(table, contextKey, allowed)
	return allowed
}

func lookupServiceDecision(table *serviceDecisionTable, contextKey uint64) (bool, bool) {
	slotIndex := contextKey & table.mask
	keyTag := contextKey &^ table.mask
	entry := table.slots[slotIndex].Load()
	if entry == keyTag|serviceCacheRejected {
		return false, true
	}
	if entry == keyTag|serviceCacheAllowed {
		return true, true
	}
	return false, false
}

func (cache *serviceDecisionCache) storeDecision(table *serviceDecisionTable, contextKey uint64, allowed bool) {
	slotIndex := contextKey & table.mask
	keyTag := contextKey &^ table.mask
	state := serviceCacheRejected
	if allowed {
		state = serviceCacheAllowed
	}
	newEntry := keyTag | state

	if len(table.slots) >= serviceCacheMaxSize {
		table.slots[slotIndex].Store(newEntry)
		return
	}

	prev := table.slots[slotIndex].Swap(newEntry)
	if prev != serviceCacheEmpty && prev != newEntry {
		threshold := uint64(len(table.slots) / 4)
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
	nextSize := min(len(table.slots)*2, serviceCacheMaxSize)
	cache.table.Store(newServiceDecisionTable(table.allowlist, nextSize, nowSec))
}
