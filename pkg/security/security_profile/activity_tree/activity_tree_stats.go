// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

// Package activitytree holds activitytree related files
package activitytree

import (
	"fmt"
	"unsafe"

	"github.com/DataDog/datadog-go/v5/statsd"
	"go.uber.org/atomic"

	"github.com/DataDog/datadog-agent/pkg/security/metrics"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
)

// Stats represents the node counts in an activity dump
type Stats struct {
	ProcessNodes    int64
	FileNodes       int64
	DNSNodes        int64
	SocketNodes     int64
	IMDSNodes       int64
	SyscallNodes    int64
	FlowNodes       int64
	ConnectNodes    int64
	CapabilityNodes int64
	SizeBytes       int64

	// path-pattern merging counters
	FileNodesMerged       int64
	FilePatternLookupHits int64

	// patternCfg is per-tree, set via SetPathPatternConfig. Unexported
	// so it is not serialized.
	patternCfg PathPatternConfig
	// movedNodes maps the NodeBase of every node folded by a merge to the
	// NodeBase that absorbed it, until drained by TakeMovedNodes.
	movedNodes map[*NodeBase]*NodeBase
	// editedImageTagIDs are the image tags whose nodes a merge or an eviction changed, see TakeEditedImageTagIDs
	editedImageTagIDs map[uint64]struct{}
	// taggedNodes holds the nodes that got an image tag they didn't have, while recordTaggedNodes is set: an
	// insertion turns it on to tell whether its activity is new for its image tag.
	taggedNodes       []*NodeBase
	recordTaggedNodes bool
	// tagAdded is set during Insert when an existing node records a new imageTagID.
	// Since a profile is conceptually (image_name x image_tag), adding a tag to an
	// existing implementation node counts as adding a node in addedCount.
	tagAdded bool

	counts map[model.EventType]*statsPerEventType
}

// recordImageTagAdded notes that node got an image tag it didn't have, when an AppendImageTagID returned a positive
// delta, while an insertion records the tagged nodes.
func (stats *Stats) recordImageTagAdded(node *NodeBase, delta int64) {
	if stats == nil || !stats.recordTaggedNodes || delta <= 0 {
		return
	}
	stats.taggedNodes = append(stats.taggedNodes, node)
}

// recordEditedImageTag records that a merge or an eviction changed the nodes of an image tag: its dump changes.
func (stats *Stats) recordEditedImageTag(imageTagID uint64) {
	if stats == nil || imageTagID == 0 {
		return
	}
	if stats.editedImageTagIDs == nil {
		stats.editedImageTagIDs = make(map[uint64]struct{})
	}
	stats.editedImageTagIDs[imageTagID] = struct{}{}
}

// recordEditedSubtree records the image tags of a file node and of its whole subtree as edited: a path-pattern merge
// renames or moves these nodes. The subtree is walked because its parents don't hold the image tags of their
// children until the tree is synced.
func (stats *Stats) recordEditedSubtree(fn *FileNode) {
	if stats == nil || fn == nil {
		return
	}
	fn.eachNodeBase(func(b *NodeBase) {
		b.EachSeen(func(imageTagID uint64, _, _ int64) {
			stats.recordEditedImageTag(imageTagID)
		})
	})
}

// recordEditedNode records the image tags of a node as edited: a path-pattern merge changes the node that absorbs
// another one.
func (stats *Stats) recordEditedNode(b *NodeBase) {
	if stats == nil || b == nil {
		return
	}
	b.EachSeen(func(imageTagID uint64, _, _ int64) {
		stats.recordEditedImageTag(imageTagID)
	})
}

// TakeEditedImageTagIDs returns the image tags whose nodes a merge or an eviction changed since the last call, and
// clears the record.
func (stats *Stats) TakeEditedImageTagIDs() map[uint64]struct{} {
	if stats == nil {
		return nil
	}
	edited := stats.editedImageTagIDs
	stats.editedImageTagIDs = nil
	return edited
}

func (stats *Stats) markTagAdded() {
	if stats != nil {
		stats.tagAdded = true
	}
}

func (stats *Stats) recordMovedNode(from, to *NodeBase) {
	if stats == nil {
		return
	}
	if stats.movedNodes == nil {
		stats.movedNodes = make(map[*NodeBase]*NodeBase)
	}
	stats.movedNodes[from] = to
}

// TakeMovedNodes returns, for every node folded by a merge since the last
// call, the node that now holds its observations, and clears the record.
func (stats *Stats) TakeMovedNodes() map[*NodeBase]*NodeBase {
	if stats == nil {
		return nil
	}
	moved := stats.movedNodes
	stats.movedNodes = nil
	for from, to := range moved {
		for next, ok := moved[to]; ok; next, ok = moved[to] {
			to = next
		}
		moved[from] = to
	}
	return moved
}

// SetPathPatternConfig enables (or disables) path-pattern merging on the
// tree owning these stats.
func (stats *Stats) SetPathPatternConfig(cfg PathPatternConfig) {
	if stats == nil {
		return
	}
	stats.patternCfg = cfg
}

// PathPatternConfig returns the current path-pattern merging configuration.
func (stats *Stats) PathPatternConfig() PathPatternConfig {
	if stats == nil {
		return PathPatternConfig{}
	}
	return stats.patternCfg
}

type statsPerEventType struct {
	processedCount *atomic.Uint64
	addedCount     map[NodeGenerationType]*atomic.Uint64
	droppedCount   map[NodeDroppedReason]*atomic.Uint64
}

// NewActivityTreeNodeStats returns a new activity tree stats
func NewActivityTreeNodeStats() *Stats {
	ats := &Stats{
		counts: make(map[model.EventType]*statsPerEventType),
	}

	// generate counters
	for i := model.EventType(0); i < model.MaxKernelEventType; i++ {
		spet := &statsPerEventType{
			processedCount: atomic.NewUint64(0),
			addedCount: map[NodeGenerationType]*atomic.Uint64{
				Unknown:        atomic.NewUint64(0),
				Runtime:        atomic.NewUint64(0),
				Snapshot:       atomic.NewUint64(0),
				ProfileDrift:   atomic.NewUint64(0),
				WorkloadWarmup: atomic.NewUint64(0),
			},
			droppedCount: make(map[NodeDroppedReason]*atomic.Uint64),
		}

		for reason := minNodeDroppedReason; reason <= maxNodeDroppedReason; reason++ {
			spet.droppedCount[reason] = atomic.NewUint64(0)
		}
		ats.counts[i] = spet
	}
	return ats
}

// ApproximateSize returns an approximation of the size of the tree
func (stats *Stats) ApproximateSize() int64 {
	var total int64
	total += stats.ProcessNodes * int64(unsafe.Sizeof(ProcessNode{})) // 1024
	total += stats.FileNodes * int64(unsafe.Sizeof(FileNode{}))       // 80
	total += stats.DNSNodes * int64(unsafe.Sizeof(DNSNode{}))         // 24
	total += stats.SocketNodes * int64(unsafe.Sizeof(SocketNode{}))   // 40
	total += stats.IMDSNodes * int64(unsafe.Sizeof(IMDSNode{}))
	total += stats.SyscallNodes * int64(unsafe.Sizeof(SyscallNode{}))
	total += stats.FlowNodes * int64(unsafe.Sizeof(FlowNode{}))
	total += stats.ConnectNodes * int64(unsafe.Sizeof(ConnectNode{}))
	total += stats.CapabilityNodes * int64(unsafe.Sizeof(CapabilityNode{}))
	return total
}

// HeapSize returns the tree's tracked estimated heap footprint in bytes (strings, slice
// backings, map buckets, struct headers). Used by V2 callers for max-size checks and
// the profile_size RAM metric.
func (stats *Stats) HeapSize() int64 {
	return max(0, stats.SizeBytes)
}

// SendStats sends metrics to Datadog. extraTags are added to the per-profile v2 metrics.
func (stats *Stats) SendStats(client statsd.ClientInterface, treeType string, extraTags ...string) error {
	treeTypeTag := "tree_type:" + treeType

	tags := []string{treeTypeTag, "", ""}
	for evtType, count := range stats.counts {
		evtTypeTag := "event_type:" + evtType.String()

		tags[1] = evtTypeTag
		if value := count.processedCount.Swap(0); value > 0 {
			if err := client.Count(metrics.MetricActivityDumpEventProcessed, int64(value), tags[:2], 1.0); err != nil {
				return fmt.Errorf("couldn't send %s metric: %w", metrics.MetricActivityDumpEventProcessed, err)
			}
		}

		for generationType, count := range count.addedCount {
			tags[2] = generationType.Tag()
			if value := count.Swap(0); value > 0 {
				if err := client.Count(metrics.MetricActivityDumpEventAdded, int64(value), tags, 1.0); err != nil {
					return fmt.Errorf("couldn't send %s metric: %w", metrics.MetricActivityDumpEventAdded, err)
				}
			}
		}

		for reason, count := range count.droppedCount {
			tags[2] = reason.Tag()
			if value := count.Swap(0); value > 0 {
				if err := client.Count(metrics.MetricActivityDumpEventDropped, int64(value), tags, 1.0); err != nil {
					return fmt.Errorf("couldn't send %s metric: %w", metrics.MetricActivityDumpEventDropped, err)
				}
			}
		}
	}

	treeTag := append([]string{treeTypeTag}, extraTags...)
	if value := stats.FileNodesMerged; value > 0 {
		stats.FileNodesMerged = 0
		if err := client.Count(metrics.MetricSecurityProfileV2PathPatternsFileNodesMerged, value, treeTag, 1.0); err != nil {
			return fmt.Errorf("couldn't send %s metric: %w", metrics.MetricSecurityProfileV2PathPatternsFileNodesMerged, err)
		}
	}
	if value := stats.FilePatternLookupHits; value > 0 {
		stats.FilePatternLookupHits = 0
		if err := client.Count(metrics.MetricSecurityProfileV2PathPatternsLookupHits, value, treeTag, 1.0); err != nil {
			return fmt.Errorf("couldn't send %s metric: %w", metrics.MetricSecurityProfileV2PathPatternsLookupHits, err)
		}
	}

	return nil
}
