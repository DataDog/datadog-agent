// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package observerimpl

import "time"

const (
	decisionCacheMinSize                  = 1 << 10
	decisionCacheMaxSize                  = 1 << 20
	decisionCacheWindowSec                = int64(60)
	decisionCacheBucketWays               = 4
	decisionCacheMinShrinkSize            = 1 << 14
	decisionCacheShrinkWindowSec          = int64(300)
	decisionCacheShrinkDivisor            = 4
	decisionCacheShrinkUsageDivisor       = 16
	decisionCacheShrinkConsecutiveWindows = 2
	decisionCacheShrinkCheckInterval      = 1 << 14

	decisionCacheEmpty     = uint64(0)
	decisionCacheRejected  = uint64(1)
	decisionCacheAllowed   = uint64(2)
	decisionCacheStateMask = uint64(3)
	// Bit 2 is free because numBuckets >= 256 keeps mask >= 0xFF.
	decisionCacheUsed = uint64(4)
)

var decisionCacheEpoch = time.Now()

type decisionBucket struct {
	slots [decisionCacheBucketWays]uint64
}

// handleDecisionCache is a single-goroutine, non-atomic 4-way set-associative cache keyed by contextKey.
type handleDecisionCache struct {
	snapshot        *metricFilterSnapshot
	mask            uint64
	buckets         []decisionBucket
	conflicts       uint64
	ops             uint64
	windowStart     int64
	lastSweepSec    int64
	lowUsageWindows uint32
	nowUnix         func() int64
}

func (c *handleDecisionCache) totalSlots() int {
	return len(c.buckets) * decisionCacheBucketWays
}

func (c *handleDecisionCache) currentNowUnix() int64 {
	if c.nowUnix != nil {
		return c.nowUnix()
	}
	return int64(time.Since(decisionCacheEpoch).Seconds())
}

func (c *handleDecisionCache) initBuckets(totalSlots int, nowSec int64) {
	numBuckets := totalSlots / decisionCacheBucketWays
	c.mask = uint64(numBuckets - 1)
	c.buckets = make([]decisionBucket, numBuckets)
	c.conflicts = 0
	c.lowUsageWindows = 0
	c.windowStart = nowSec
	c.lastSweepSec = nowSec
}

// syncSnapshot lazily resets or releases the handle's buckets when the filter snapshot changes.
func (c *handleDecisionCache) syncSnapshot(snap *metricFilterSnapshot) {
	if c.snapshot == snap {
		return
	}
	c.snapshot = snap
	if snap == nil || !snap.useCache {
		c.buckets = nil
		c.mask = 0
		c.conflicts = 0
		c.lowUsageWindows = 0
		c.windowStart = 0
		c.lastSweepSec = 0
		return
	}
	nowSec := c.currentNowUnix()
	if len(c.buckets) == 0 {
		c.initBuckets(decisionCacheMinSize, nowSec)
		return
	}
	clear(c.buckets)
	c.conflicts = 0
	c.lowUsageWindows = 0
	c.windowStart = nowSec
	c.lastSweepSec = nowSec
}

func (c *handleDecisionCache) lookup(contextKey uint64) (bool, bool) {
	if len(c.buckets) == 0 {
		return false, false
	}
	c.ops++
	if c.totalSlots() >= decisionCacheMinShrinkSize && c.ops&(decisionCacheShrinkCheckInterval-1) == 0 {
		c.maybeShrink()
	}
	bucket := &c.buckets[contextKey&c.mask]
	keyTag := contextKey &^ c.mask
	for way := range bucket.slots {
		entry := bucket.slots[way]
		if entry == decisionCacheEmpty {
			return false, false
		}
		base := entry &^ decisionCacheUsed
		if base == keyTag|decisionCacheRejected || base == keyTag|decisionCacheAllowed {
			if entry&decisionCacheUsed == 0 {
				bucket.slots[way] = entry | decisionCacheUsed
			}
			return base == keyTag|decisionCacheAllowed, true
		}
	}
	return false, false
}

func (c *handleDecisionCache) store(contextKey uint64, allowed bool) {
	if len(c.buckets) == 0 {
		return
	}
	bucket := &c.buckets[contextKey&c.mask]
	keyTag := contextKey &^ c.mask
	state := decisionCacheRejected
	if allowed {
		state = decisionCacheAllowed
	}
	baseEntry := keyTag | state
	newEntry := baseEntry | decisionCacheUsed

	for way := range bucket.slots {
		entry := bucket.slots[way]
		if entry == newEntry {
			return
		}
		if entry&^decisionCacheUsed == baseEntry {
			bucket.slots[way] = newEntry
			return
		}
		if entry == decisionCacheEmpty {
			bucket.slots[way] = newEntry
			return
		}
	}

	victimWay := (contextKey >> 20) & (decisionCacheBucketWays - 1)
	if c.totalSlots() >= decisionCacheMaxSize {
		bucket.slots[victimWay] = newEntry
		return
	}

	prev := bucket.slots[victimWay]
	bucket.slots[victimWay] = newEntry
	if prev != decisionCacheEmpty && prev&^decisionCacheUsed != baseEntry {
		c.conflicts++
		threshold := uint64(c.totalSlots() / 4)
		if c.conflicts >= threshold {
			c.maybeResize(threshold)
		}
	}
}

func (c *handleDecisionCache) maybeResize(threshold uint64) {
	if c.conflicts < threshold {
		return
	}
	nowSec := c.currentNowUnix()
	if nowSec-c.windowStart >= decisionCacheWindowSec {
		c.conflicts = 0
		c.windowStart = nowSec
		return
	}
	c.rehash(c.totalSlots()*2, nowSec, false)
}

func (c *handleDecisionCache) maybeShrink() {
	totalSlots := c.totalSlots()
	if totalSlots < decisionCacheMinShrinkSize {
		return
	}
	nowSec := c.currentNowUnix()
	if nowSec-c.lastSweepSec < decisionCacheShrinkWindowSec {
		return
	}
	if c.lowUsageWindows+1 >= decisionCacheShrinkConsecutiveWindows {
		usedSlots := c.countUsedSlots()
		if usedSlots*decisionCacheShrinkUsageDivisor < totalSlots {
			nextSize := max(totalSlots/decisionCacheShrinkDivisor, decisionCacheMinSize)
			c.rehash(nextSize, nowSec, true)
			return
		}
		c.clearUsedSlots()
		c.lowUsageWindows = 0
		c.lastSweepSec = nowSec
		return
	}

	usedSlots := c.sweepAndClearUsedSlots()
	c.lastSweepSec = nowSec
	if usedSlots*decisionCacheShrinkUsageDivisor < totalSlots {
		c.lowUsageWindows++
	} else {
		c.lowUsageWindows = 0
	}
}

func (c *handleDecisionCache) countUsedSlots() int {
	usedSlots := 0
	for bucketIdx := range c.buckets {
		bucket := &c.buckets[bucketIdx]
		for way := range bucket.slots {
			if bucket.slots[way]&decisionCacheUsed != 0 {
				usedSlots++
			}
		}
	}
	return usedSlots
}

func (c *handleDecisionCache) clearUsedSlots() {
	for bucketIdx := range c.buckets {
		bucket := &c.buckets[bucketIdx]
		for way := range bucket.slots {
			entry := bucket.slots[way]
			if entry&decisionCacheUsed != 0 {
				bucket.slots[way] = entry &^ decisionCacheUsed
			}
		}
	}
}

func (c *handleDecisionCache) sweepAndClearUsedSlots() int {
	usedSlots := 0
	for bucketIdx := range c.buckets {
		bucket := &c.buckets[bucketIdx]
		for way := range bucket.slots {
			entry := bucket.slots[way]
			if entry&decisionCacheUsed != 0 {
				usedSlots++
				bucket.slots[way] = entry &^ decisionCacheUsed
			}
		}
	}
	return usedSlots
}

func (c *handleDecisionCache) rehash(newTotalSlots int, nowSec int64, onlyUsed bool) {
	oldBuckets := c.buckets
	oldMask := c.mask
	c.initBuckets(newTotalSlots, nowSec)
	for oldBucketIdx := range oldBuckets {
		oldBucket := &oldBuckets[oldBucketIdx]
		for way := range oldBucket.slots {
			entry := oldBucket.slots[way]
			state := entry & decisionCacheStateMask
			if state == decisionCacheEmpty {
				continue
			}
			if onlyUsed && entry&decisionCacheUsed == 0 {
				continue
			}
			contextKey := (entry &^ oldMask) | uint64(oldBucketIdx)
			newBucket := &c.buckets[contextKey&c.mask]
			newEntry := (contextKey &^ c.mask) | state
			for newWay := range newBucket.slots {
				existing := newBucket.slots[newWay]
				if existing == newEntry {
					break
				}
				if existing == decisionCacheEmpty {
					newBucket.slots[newWay] = newEntry
					break
				}
			}
		}
	}
}
