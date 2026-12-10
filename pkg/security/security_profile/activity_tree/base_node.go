// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

// Package activitytree holds activitytree related files
package activitytree

import (
	"time"
)

type seenEntry struct {
	id        uint64
	firstSeen int64
	lastSeen  int64
	// lastAnomalySent is the last time an anomaly was sent for this activity and this image tag, 0 if none was sent
	lastAnomalySent int64
}

func timeToNanos(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixNano()
}

// NodeBase provides the base functionality for all nodes in the activity tree.
type NodeBase struct {
	seen []seenEntry
	// lastAnomalySent is the last time an anomaly was sent for this activity for every image tag, set by
	// RecordAnomalySent. The workload profiles track it per image tag, in the seen elements.
	lastAnomalySent int64
	// mergedInto is the node that absorbed this one when a merge folded it out of the tree.
	mergedInto *NodeBase
}

// NewNodeBase creates a new NodeBase instance
func NewNodeBase() NodeBase {
	return NodeBase{}
}

// refreshImageTag records that the node was seen for the image tag at timestamp, and charges stats with the
// size of the seen element it may add. A nil stats skips the accounting. It returns true when the node did not
// hold the image tag yet.
func (b *NodeBase) refreshImageTag(imageTagID uint64, timestamp time.Time, stats *Stats) bool {
	delta, added := b.AppendImageTagID(imageTagID, timestamp)
	if stats != nil {
		stats.SizeBytes += delta
		stats.recordImageTagAdded(b, added)
	}
	return added
}

// ensureImageTag gives the image tag to the node when it doesn't have it yet, seen at timestamp. Unlike
// refreshImageTag, it leaves the last seen of a tag the node already has: the nodes above an activity only get its
// tag on insertion, their last seen catches up with their children's at the next ActivityTree.SyncLastSeen.
// It returns whether the tag was added.
func (b *NodeBase) ensureImageTag(imageTagID uint64, timestamp time.Time, stats *Stats) bool {
	return !b.HasImageTag(imageTagID) && b.refreshImageTag(imageTagID, timestamp, stats)
}

// clearSeen removes every seen element of the node, as when the node is removed from the tree: a reference that
// outlives the node, such as a sample cookie, then sees it as orphaned.
func (b *NodeBase) clearSeen() {
	b.seen = nil
}

// syncSeenFrom makes the node carry every image tag of child, with a last seen at least as recent as the child's,
// and returns the change in seenBytes(b). A tag the node misses is added with the first and last seen of the child.
func (b *NodeBase) syncSeenFrom(child *NodeBase) int64 {
	before := seenBytes(*b)
	for _, entry := range child.seen {
		found := false
		for i := range b.seen {
			if b.seen[i].id == entry.id {
				b.seen[i].lastSeen = max(b.seen[i].lastSeen, entry.lastSeen)
				found = true
				break
			}
		}
		if !found {
			b.seen = append(b.seen[:len(b.seen):len(b.seen)], seenEntry{id: entry.id, firstSeen: entry.firstSeen, lastSeen: entry.lastSeen})
		}
	}
	return seenBytes(*b) - before
}

// AppendImageTagID adds a new entry in the slice or updates the LastSeen for the given imageTagID. It returns the
// change in seenBytes(b), and whether the node didn't hold the image tag yet: the size doesn't tell it, as an
// eviction shortens the slice without releasing its capacity. ID 0 is the null sentinel and is a no-op.
func (b *NodeBase) AppendImageTagID(imageTagID uint64, timestamp time.Time) (int64, bool) {
	if imageTagID == 0 {
		return 0, false
	}
	ns := timeToNanos(timestamp)
	for i, entry := range b.seen {
		if entry.id == imageTagID {
			// Events can be delivered out of order: last seen only moves forward.
			b.seen[i].lastSeen = max(entry.lastSeen, ns)
			return 0, false
		}
	}
	before := seenBytes(*b)
	// Three-index slice sets cap == len before append so Go allocates exactly one new slot,
	// avoiding the default doubling strategy for a structure that stays small (typically ≤5 entries).
	b.seen = append(b.seen[:len(b.seen):len(b.seen)], seenEntry{id: imageTagID, firstSeen: ns, lastSeen: ns})
	return seenBytes(*b) - before, true
}

// RecordWithTimestamps sets both FirstSeen and LastSeen for the given imageTagID with the provided timestamps.
// ID 0 is the null sentinel and is a no-op.
func (b *NodeBase) RecordWithTimestamps(imageTagID uint64, firstSeen, lastSeen time.Time) {
	if imageTagID == 0 {
		return
	}
	fs, ls := timeToNanos(firstSeen), timeToNanos(lastSeen)
	for i, entry := range b.seen {
		if entry.id == imageTagID {
			b.seen[i].firstSeen = fs
			b.seen[i].lastSeen = ls
			return
		}
	}
	b.seen = append(b.seen[:len(b.seen):len(b.seen)], seenEntry{id: imageTagID, firstSeen: fs, lastSeen: ls})
}

// EvictImageTag removes the entry for imageTagID and returns true if the slice is now empty.
// Returns false if imageTagID was not present.
func (b *NodeBase) EvictImageTag(imageTagID uint64) bool {
	for i, entry := range b.seen {
		if entry.id == imageTagID {
			// swap-and-truncate — order doesn't matter for this structure
			b.seen[i] = b.seen[len(b.seen)-1]
			b.seen = b.seen[:len(b.seen)-1]
			return len(b.seen) == 0
		}
	}
	return false
}

// EvictBeforeTimestamp removes all entries whose LastSeen is before the given timestamp.
// Returns the number of entries removed.
func (b *NodeBase) EvictBeforeTimestamp(before time.Time) int {
	beforeNs := timeToNanos(before)
	removed := 0
	i := 0
	for i < len(b.seen) {
		if b.seen[i].lastSeen < beforeNs {
			b.seen[i] = b.seen[len(b.seen)-1]
			b.seen = b.seen[:len(b.seen)-1]
			removed++
		} else {
			i++
		}
	}
	return removed
}

// HasImageTag returns true if imageTagID has an entry in the slice.
func (b *NodeBase) HasImageTag(imageTagID uint64) bool {
	for _, entry := range b.seen {
		if entry.id == imageTagID {
			return true
		}
	}
	return false
}

// expiredImageTags returns the image tags whose last seen is before the given timestamp
func (b *NodeBase) expiredImageTags(before time.Time) []uint64 {
	beforeNs := timeToNanos(before)
	var expired []uint64
	for _, entry := range b.seen {
		if entry.lastSeen < beforeNs {
			expired = append(expired, entry.id)
		}
	}
	return expired
}

// evictLeafBefore runs the eviction tick on a node without children. Returns whether it has no image tag left.
func (b *NodeBase) evictLeafBefore(before time.Time) bool {
	b.EvictBeforeTimestamp(before)
	return b.SeenIsEmpty()
}

// SeenIsEmpty returns true if no image tags are recorded.
func (b *NodeBase) SeenIsEmpty() bool {
	return len(b.seen) == 0
}

// SeenLen returns the number of recorded image tags.
func (b *NodeBase) SeenLen() int {
	return len(b.seen)
}

// GetSeenTimes returns the first and last seen timestamps (unix nanoseconds, 0 = unset) for the
// given imageTagID, or (0, 0, false) if not found.
func (b *NodeBase) GetSeenTimes(imageTagID uint64) (firstSeen, lastSeen int64, found bool) {
	for _, entry := range b.seen {
		if entry.id == imageTagID {
			return entry.firstSeen, entry.lastSeen, true
		}
	}
	return 0, 0, false
}

// GetLastAnomalySent returns the time an anomaly was last sent for this node, for any image tag.
// The boolean is false when no anomaly has been sent yet.
// This timestamp is independent of the per-tag LastSeen, which advances on every occurrence.
func (b *NodeBase) GetLastAnomalySent() (time.Time, bool) {
	if b == nil {
		return time.Time{}, false
	}
	last := b.lastAnomalySent
	for _, entry := range b.seen {
		last = max(last, entry.lastAnomalySent)
	}
	return nanosToTime(last)
}

// GetLastAnomalySentForImageTag returns the time an anomaly was last sent for this node and this image tag. The
// boolean is false when no anomaly has been sent yet for the image tag.
func (b *NodeBase) GetLastAnomalySentForImageTag(imageTagID uint64) (time.Time, bool) {
	if b == nil {
		return time.Time{}, false
	}
	last := b.lastAnomalySent
	for _, entry := range b.seen {
		if entry.id == imageTagID {
			// an image tag has at most one seen entry
			last = max(last, entry.lastAnomalySent)
			break
		}
	}
	return nanosToTime(last)
}

func nanosToTime(ns int64) (time.Time, bool) {
	if ns == 0 {
		return time.Time{}, false
	}
	return time.Unix(0, ns), true
}

// RecordAnomalySentForImageTag stores the time an anomaly detection event was sent for this node and this image
// tag. It does not touch the FirstSeen or LastSeen timestamps. A node that wasn't seen for the image tag is left
// untouched.
func (b *NodeBase) RecordAnomalySentForImageTag(imageTagID uint64, timestamp time.Time) {
	if b == nil || timestamp.IsZero() {
		return
	}
	for i, entry := range b.seen {
		if entry.id == imageTagID {
			// a merge or an event delivered out of order never moves it back
			b.seen[i].lastAnomalySent = max(entry.lastAnomalySent, timeToNanos(timestamp))
			return
		}
	}
}

// RecordAnomalySent stores the time an anomaly detection event was sent for this node, for every image tag.
// It does not touch the per-tag FirstSeen or LastSeen timestamps.
func (b *NodeBase) RecordAnomalySent(timestamp time.Time) {
	if b == nil || timestamp.IsZero() {
		return
	}
	b.lastAnomalySent = timeToNanos(timestamp)
}

// mergeLastAnomalySent keeps the most recent anomaly sent of b and other, so that a node that absorbs
// another one stays in the cooldown of the latest of their anomalies.
func (b *NodeBase) mergeLastAnomalySent(other *NodeBase) {
	if other.lastAnomalySent > b.lastAnomalySent {
		b.lastAnomalySent = other.lastAnomalySent
	}
}

// absorb records that b now holds the observations of other, which a merge folded out of the tree.
func (b *NodeBase) absorb(other *NodeBase) {
	b.mergeSeen(other)
	b.mergeLastAnomalySent(other)
	other.mergedInto = b
}

// Live returns the node of the tree that holds the observations of b: b itself, or the node that
// absorbed it when a merge folded b. Callers must hold the lock of the tree, which merges hold.
func (b *NodeBase) Live() *NodeBase {
	for b != nil && b.mergedInto != nil {
		b = b.mergedInto
	}
	return b
}

// EachSeen calls fn for every recorded image tag ID and its first/last seen timestamps
// (unix nanoseconds, 0 = unset).
func (b *NodeBase) EachSeen(fn func(id uint64, firstSeen, lastSeen int64)) {
	for _, entry := range b.seen {
		fn(entry.id, entry.firstSeen, entry.lastSeen)
	}
}

func (b *NodeBase) mergeSeen(other *NodeBase) {
	for _, entry := range other.seen {
		merged := false
		for i, cur := range b.seen {
			if cur.id == entry.id {
				if entry.firstSeen != 0 && (cur.firstSeen == 0 || entry.firstSeen < cur.firstSeen) {
					b.seen[i].firstSeen = entry.firstSeen
				}
				if entry.lastSeen > cur.lastSeen {
					b.seen[i].lastSeen = entry.lastSeen
				}
				b.seen[i].lastAnomalySent = max(cur.lastAnomalySent, entry.lastAnomalySent)
				merged = true
				break
			}
		}
		if !merged {
			b.seen = append(b.seen[:len(b.seen):len(b.seen)], entry)
		}
	}
}
