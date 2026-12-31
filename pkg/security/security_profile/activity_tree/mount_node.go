// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux

package activitytree

import (
	"slices"
	"time"
	"unsafe"

	"github.com/DataDog/datadog-agent/pkg/security/resolvers"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
)

type mountNodeKey struct {
	mountPoint      string
	filesystem      string
	mountFlags      uint32
	inBaseNamespace bool
	written         bool
}

type MountNode struct {
	NodeBase
	GenerationType NodeGenerationType

	MountPoint string
	MountRoot  string
	Filesystem string
	MountFlags uint32

	InBaseNamespace  bool
	Written          bool
	baseNamespaceIDs []uint32
}

func (mn *MountNode) addBaseNamespaceID(nsID uint32) {
	if slices.Contains(mn.baseNamespaceIDs, nsID) {
		return
	}
	mn.baseNamespaceIDs = append(slices.Clip(mn.baseNamespaceIDs), nsID)
}

func (mn *MountNode) removeBaseNamespaceID(nsID uint32) bool {
	for i, id := range mn.baseNamespaceIDs {
		if id == nsID {
			mn.baseNamespaceIDs[i] = mn.baseNamespaceIDs[len(mn.baseNamespaceIDs)-1]
			mn.baseNamespaceIDs = mn.baseNamespaceIDs[:len(mn.baseNamespaceIDs)-1]
			return true
		}
	}
	return false
}

func (mn *MountNode) size() int64 {
	s := int64(unsafe.Sizeof(*mn))
	s += seenBytes(mn.NodeBase)
	s += int64(cap(mn.baseNamespaceIDs)) * int64(unsafe.Sizeof(uint32(0)))
	s += int64(len(mn.MountPoint) + len(mn.MountRoot) + len(mn.Filesystem))
	return s
}

func NewMountNode(mountPoint, mountRoot, filesystem string, mountFlags uint32, generationType NodeGenerationType, imageTagID uint64, timestamp time.Time) *MountNode {
	node := &MountNode{
		GenerationType: generationType,
		MountPoint:     mountPoint,
		MountRoot:      mountRoot,
		Filesystem:     filesystem,
		MountFlags:     mountFlags,
	}
	node.NodeBase = NewNodeBase()
	node.AppendImageTagID(imageTagID, timestamp)
	return node
}

func (at *ActivityTree) indexMount(key mountNodeKey, node *MountNode) {
	if at.mountIndex == nil {
		at.mountIndex = make(map[mountNodeKey]*MountNode)
	}
	at.Mounts = append(at.Mounts, node)
	at.mountIndex[key] = node
}

func (at *ActivityTree) SetBaseMountNamespace(cgroupInode uint64, nsID uint32) {
	if cgroupInode == 0 || nsID == 0 {
		return
	}
	if at.baseMountNSByCgroup == nil {
		at.baseMountNSByCgroup = make(map[uint64]uint32)
	}
	oldNsID := at.baseMountNSByCgroup[cgroupInode]
	at.baseMountNSByCgroup[cgroupInode] = nsID
	if oldNsID != 0 && oldNsID != nsID && !at.hasBaseMountNamespace(oldNsID) {
		at.demoteBaseMountNamespace(oldNsID)
	}
}

func (at *ActivityTree) hasBaseMountNamespace(nsID uint32) bool {
	for _, pinnedNsID := range at.baseMountNSByCgroup {
		if pinnedNsID == nsID {
			return true
		}
	}
	return false
}

func (at *ActivityTree) demoteBaseMountNamespace(nsID uint32) {
	newMounts := at.Mounts[:0]
	for _, mn := range at.Mounts {
		if !mn.InBaseNamespace || !mn.removeBaseNamespaceID(nsID) {
			newMounts = append(newMounts, mn)
			continue
		}

		stillBase := false
		for _, otherNs := range mn.baseNamespaceIDs {
			if otherNs == 0 || at.hasBaseMountNamespace(otherNs) {
				stillBase = true
				break
			}
		}
		if stillBase {
			newMounts = append(newMounts, mn)
			continue
		}

		baseKey := mountNodeKey{mountPoint: mn.MountPoint, filesystem: mn.Filesystem, mountFlags: mn.MountFlags, inBaseNamespace: true, written: mn.Written}
		delete(at.mountIndex, baseKey)

		nonBaseKey := mountNodeKey{mountPoint: mn.MountPoint, filesystem: mn.Filesystem, mountFlags: mn.MountFlags, inBaseNamespace: false, written: mn.Written}
		if existing, ok := at.mountIndex[nonBaseKey]; ok {
			before := existing.size()
			existing.absorb(&mn.NodeBase)
			at.Stats.SizeBytes += (existing.size() - before) - mn.size()
			continue
		}

		mn.InBaseNamespace = false
		at.mountIndex[nonBaseKey] = mn
		newMounts = append(newMounts, mn)
	}
	at.Mounts = newMounts
	at.reconcileWrittenMounts()
}

func (at *ActivityTree) evictTagFromMountNode(key mountNodeKey, node *MountNode, imageTagID uint64) {
	if node == nil || imageTagID == 0 {
		return
	}
	before := node.size()
	if node.EvictImageTag(imageTagID) {
		delete(at.mountIndex, key)
		at.Mounts = slices.DeleteFunc(at.Mounts, func(mn *MountNode) bool {
			return mn == node
		})
		at.Stats.SizeBytes -= before
		return
	}
	at.Stats.SizeBytes += node.size() - before
}

func (at *ActivityTree) reconcileWrittenMounts() {
	var toEvict []struct {
		key  mountNodeKey
		node *MountNode
		tag  uint64
	}
	for _, writtenNode := range at.Mounts {
		if writtenNode.InBaseNamespace || !writtenNode.Written {
			continue
		}
		unwrittenKey := mountNodeKey{
			mountPoint:      writtenNode.MountPoint,
			filesystem:      writtenNode.Filesystem,
			mountFlags:      writtenNode.MountFlags,
			inBaseNamespace: false,
			written:         false,
		}
		unwrittenNode := at.mountIndex[unwrittenKey]
		if unwrittenNode == nil {
			continue
		}
		beforeWritten := writtenNode.size()
		writtenNode.EachSeen(func(imageTagID uint64, firstSeen, lastSeen int64) {
			uFirst, uLast, ok := unwrittenNode.GetSeenTimes(imageTagID)
			if !ok {
				return
			}
			mergedFirst := firstSeen
			if uFirst > 0 && (mergedFirst == 0 || uFirst < mergedFirst) {
				mergedFirst = uFirst
			}
			mergedLast := max(lastSeen, uLast)
			writtenNode.RecordWithTimestamps(imageTagID, time.Unix(0, mergedFirst), time.Unix(0, mergedLast))
			toEvict = append(toEvict, struct {
				key  mountNodeKey
				node *MountNode
				tag  uint64
			}{key: unwrittenKey, node: unwrittenNode, tag: imageTagID})
		})
		at.Stats.SizeBytes += writtenNode.size() - beforeWritten
	}
	for _, item := range toEvict {
		at.evictTagFromMountNode(item.key, item.node, item.tag)
	}
}

func (at *ActivityTree) RemoveBaseMountNamespace(cgroupInode uint64) {
	if cgroupInode == 0 || at.baseMountNSByCgroup == nil {
		return
	}
	delete(at.baseMountNSByCgroup, cgroupInode)
}

const (
	maxSeededMountNamespacesPerTag = 64
	maxSeedAttemptsPerNamespace    = 3
)

type mountNamespaceSeedState struct {
	seeded   bool
	failures uint8
}

func (at *ActivityTree) ClaimMountNamespaceSeed(imageTagID uint64, nsID uint32) bool {
	if nsID == 0 || imageTagID == 0 {
		return false
	}
	if at.seededMountNamespaceIDs == nil {
		at.seededMountNamespaceIDs = make(map[uint64]map[uint32]mountNamespaceSeedState)
	}
	ids := at.seededMountNamespaceIDs[imageTagID]
	if ids == nil {
		ids = make(map[uint32]mountNamespaceSeedState)
		at.seededMountNamespaceIDs[imageTagID] = ids
	}
	state, exists := ids[nsID]
	if state.seeded || state.failures >= maxSeedAttemptsPerNamespace {
		return false
	}
	if !exists && len(ids) >= maxSeededMountNamespacesPerTag {
		return false
	}
	state.seeded = true
	ids[nsID] = state
	return true
}

func (at *ActivityTree) ReleaseMountNamespaceSeed(imageTagID uint64, nsID uint32) {
	if nsID == 0 || imageTagID == 0 || at.seededMountNamespaceIDs == nil {
		return
	}
	ids := at.seededMountNamespaceIDs[imageTagID]
	state, ok := ids[nsID]
	if !ok {
		return
	}
	state.seeded = false
	state.failures++
	ids[nsID] = state
}

func (at *ActivityTree) isBaseMountNamespace(cgroupInode uint64, nsID uint32) bool {
	if cgroupInode == 0 || nsID == 0 {
		return false
	}
	return at.baseMountNSByCgroup[cgroupInode] == nsID
}

func (at *ActivityTree) InsertMount(cgroupInode uint64, nsID uint32, mountPoint, mountRoot, filesystem string, mountFlags uint32, imageTagID uint64, generationType NodeGenerationType, timestamp time.Time, dryRun bool) bool {
	inserted, _ := at.insertMount(cgroupInode, nsID, mountPoint, mountRoot, filesystem, mountFlags, imageTagID, generationType, timestamp, dryRun)
	return inserted
}

// insertMount inserts or refreshes one mount and returns the node it found or created.
// A dry run that would insert a new mount returns a nil node.
func (at *ActivityTree) insertMount(cgroupInode uint64, nsID uint32, mountPoint, mountRoot, filesystem string, mountFlags uint32, imageTagID uint64, generationType NodeGenerationType, timestamp time.Time, dryRun bool) (bool, *MountNode) {
	isBase := at.isBaseMountNamespace(cgroupInode, nsID)

	writtenKey := mountNodeKey{mountPoint: mountPoint, filesystem: filesystem, mountFlags: mountFlags, inBaseNamespace: isBase, written: true}
	if writtenNode, ok := at.mountIndex[writtenKey]; ok && imageTagID != 0 && writtenNode.HasImageTag(imageTagID) {
		if !dryRun {
			before := writtenNode.size()
			if mountRoot != "" {
				writtenNode.MountRoot = mountRoot
			}
			if isBase && nsID != 0 {
				writtenNode.addBaseNamespaceID(nsID)
			}
			writtenNode.AppendImageTagID(imageTagID, timestamp)
			at.Stats.SizeBytes += writtenNode.size() - before
		}
		return false, writtenNode
	}

	key := mountNodeKey{mountPoint: mountPoint, filesystem: filesystem, mountFlags: mountFlags, inBaseNamespace: isBase, written: false}
	if mn, ok := at.mountIndex[key]; ok {
		if !dryRun {
			before := mn.size()
			mn.MountRoot = mountRoot
			if isBase && nsID != 0 {
				mn.addBaseNamespaceID(nsID)
			}
			if _, added := mn.AppendImageTagID(imageTagID, timestamp); added {
				at.Stats.markTagAdded()
				at.Stats.recordImageTagAdded(&mn.NodeBase, added)
			}
			at.Stats.SizeBytes += mn.size() - before
		}
		return false, mn
	}

	if dryRun {
		return true, nil
	}

	node := NewMountNode(mountPoint, mountRoot, filesystem, mountFlags, generationType, imageTagID, timestamp)
	node.InBaseNamespace = isBase
	if isBase && nsID != 0 {
		node.addBaseNamespaceID(nsID)
	}
	at.indexMount(key, node)
	at.Stats.SizeBytes += node.size()
	return true, node
}

// InsertMountWritten records a write against a mount for imageTagID, promoting an existing unwritten MountNode
// for that imageTagID (or splitting it when shared with other unwritten image tags) so each imageTagID holds at
// most one MountNode per (mountPoint, filesystem, mountFlags, inBaseNamespace).
func (at *ActivityTree) InsertMountWritten(cgroupInode uint64, nsID uint32, mountPoint, mountRoot, filesystem string, mountFlags uint32, imageTagID uint64, generationType NodeGenerationType, timestamp time.Time, dryRun bool) bool {
	inserted, _ := at.insertMountWritten(cgroupInode, nsID, mountPoint, mountRoot, filesystem, mountFlags, imageTagID, generationType, timestamp, dryRun)
	return inserted
}

func (at *ActivityTree) insertMountWritten(cgroupInode uint64, nsID uint32, mountPoint, mountRoot, filesystem string, mountFlags uint32, imageTagID uint64, generationType NodeGenerationType, timestamp time.Time, dryRun bool) (bool, *MountNode) {
	if mountPoint == "" {
		return false, nil
	}
	isBase := at.isBaseMountNamespace(cgroupInode, nsID)

	unwrittenKey := mountNodeKey{mountPoint: mountPoint, filesystem: filesystem, mountFlags: mountFlags, inBaseNamespace: isBase, written: false}
	writtenKey := mountNodeKey{mountPoint: mountPoint, filesystem: filesystem, mountFlags: mountFlags, inBaseNamespace: isBase, written: true}

	unwrittenNode := at.mountIndex[unwrittenKey]
	writtenNode := at.mountIndex[writtenKey]

	var prevFirstNs, prevLastNs int64
	var hadUnwritten bool
	if unwrittenNode != nil && imageTagID != 0 {
		prevFirstNs, prevLastNs, hadUnwritten = unwrittenNode.GetSeenTimes(imageTagID)
	}

	tsNs := timeToNanos(timestamp)
	mergedFirstNs := tsNs
	if hadUnwritten && prevFirstNs > 0 && (mergedFirstNs == 0 || prevFirstNs < mergedFirstNs) {
		mergedFirstNs = prevFirstNs
	}
	mergedLastNs := max(tsNs, prevLastNs)

	if writtenNode != nil {
		if !dryRun {
			before := writtenNode.size()
			if mountRoot != "" {
				writtenNode.MountRoot = mountRoot
			}
			if hadUnwritten {
				for _, id := range unwrittenNode.baseNamespaceIDs {
					writtenNode.addBaseNamespaceID(id)
				}
			}
			if isBase && nsID != 0 {
				writtenNode.addBaseNamespaceID(nsID)
			}
			_, added := writtenNode.AppendImageTagID(imageTagID, timestamp)
			if hadUnwritten && imageTagID != 0 {
				wFirstNs, wLastNs, _ := writtenNode.GetSeenTimes(imageTagID)
				if mergedFirstNs > 0 && (wFirstNs == 0 || mergedFirstNs < wFirstNs) {
					wFirstNs = mergedFirstNs
				}
				wLastNs = max(wLastNs, mergedLastNs)
				writtenNode.RecordWithTimestamps(imageTagID, time.Unix(0, wFirstNs), time.Unix(0, wLastNs))
			}
			if added {
				at.Stats.markTagAdded()
				at.Stats.recordImageTagAdded(&writtenNode.NodeBase, true)
			}
			at.Stats.SizeBytes += writtenNode.size() - before
			if hadUnwritten {
				at.evictTagFromMountNode(unwrittenKey, unwrittenNode, imageTagID)
				at.Stats.recordEditedImageTag(imageTagID)
			}
		}
		return false, writtenNode
	}

	if dryRun {
		return true, nil
	}

	if hadUnwritten && unwrittenNode.SeenLen() == 1 {
		before := unwrittenNode.size()
		delete(at.mountIndex, unwrittenKey)
		unwrittenNode.Written = true
		if mountRoot != "" {
			unwrittenNode.MountRoot = mountRoot
		}
		if isBase && nsID != 0 {
			unwrittenNode.addBaseNamespaceID(nsID)
		}
		unwrittenNode.AppendImageTagID(imageTagID, timestamp)
		at.mountIndex[writtenKey] = unwrittenNode
		at.Stats.SizeBytes += unwrittenNode.size() - before
		at.Stats.markTagAdded()
		at.Stats.recordImageTagAdded(&unwrittenNode.NodeBase, true)
		at.Stats.recordEditedImageTag(imageTagID)
		return true, unwrittenNode
	}

	genType := generationType
	if hadUnwritten {
		genType = unwrittenNode.GenerationType
		if mountRoot == "" {
			mountRoot = unwrittenNode.MountRoot
		}
	}
	node := NewMountNode(mountPoint, mountRoot, filesystem, mountFlags, genType, imageTagID, timestamp)
	node.Written = true
	node.InBaseNamespace = isBase
	if hadUnwritten {
		node.RecordWithTimestamps(imageTagID, time.Unix(0, mergedFirstNs), time.Unix(0, mergedLastNs))
		for _, id := range unwrittenNode.baseNamespaceIDs {
			node.addBaseNamespaceID(id)
		}
	}
	if isBase && nsID != 0 {
		node.addBaseNamespaceID(nsID)
	}
	at.indexMount(writtenKey, node)
	at.Stats.SizeBytes += node.size()
	at.Stats.markTagAdded()
	at.Stats.recordImageTagAdded(&node.NodeBase, imageTagID != 0)
	if hadUnwritten {
		at.evictTagFromMountNode(unwrittenKey, unwrittenNode, imageTagID)
		at.Stats.recordEditedImageTag(imageTagID)
	}
	return true, node
}

// insertMountEvent inserts a mount event and returns the mount node it found or created.
// The mount point is resolved once, here.
func (at *ActivityTree) insertMountEvent(event *model.Event, imageTagID uint64, generationType NodeGenerationType, res *resolvers.EBPFResolvers, dryRun bool) (bool, *NodeBase) {
	m := &event.Mount.Mount
	cgroupInode, mountPoint := mountLocation(m, event, res)
	inserted, mn := at.insertMount(cgroupInode, m.NamespaceInode, mountPoint, m.RootStr, m.FSType, m.MountFlags, imageTagID, generationType, event.ResolveEventTime(), dryRun)
	if mn == nil {
		return inserted, nil
	}
	return inserted, &mn.NodeBase
}

func (at *ActivityTree) insertMountWrittenEvent(event *model.Event, imageTagID uint64, generationType NodeGenerationType, res *resolvers.EBPFResolvers, dryRun bool) (bool, *NodeBase) {
	m := &event.MountWritten.Mount
	cgroupInode := mountWorkloadCgroupInode(event, res)
	mountPoint := m.Path
	if mountPoint == "" && res != nil && res.MountResolver != nil {
		var pid uint32
		if event.ProcessContext != nil {
			pid = event.ProcessContext.Process.Pid
		}
		if resolved, _, _, err := res.MountResolver.ResolveMountPath(m.MountID, pid); err == nil && resolved != "" {
			mountPoint = resolved
		}
	}
	inserted, mn := at.insertMountWritten(cgroupInode, m.NamespaceInode, mountPoint, m.RootStr, m.FSType, m.MountFlags, imageTagID, generationType, event.ResolveEventTime(), dryRun)
	if mn == nil {
		return inserted, nil
	}
	return inserted, &mn.NodeBase
}

func mountWorkloadCgroupInode(event *model.Event, res *resolvers.EBPFResolvers) uint64 {
	if event.ProcessContext == nil {
		return 0
	}
	cgroupInode := event.ProcessContext.Process.CGroup.CGroupPathKey.Inode
	if res != nil && res.CGroupResolver != nil && !event.ProcessContext.Process.ContainerContext.IsNull() {
		if cgce := res.CGroupResolver.GetCacheEntryContainerID(event.ProcessContext.Process.ContainerContext.ContainerID); cgce != nil && cgce.GetCGroupInode() != 0 {
			cgroupInode = cgce.GetCGroupInode()
		}
	}
	return cgroupInode
}

// mountLocation returns the cgroup inode of the workload of a mount event, and its resolved mount point
func mountLocation(m *model.Mount, event *model.Event, res *resolvers.EBPFResolvers) (uint64, string) {
	cgroupInode := mountWorkloadCgroupInode(event, res)
	var pid uint32
	if event.ProcessContext != nil {
		pid = event.ProcessContext.Process.Pid
	}

	mountPoint := m.Path
	if res != nil && res.MountResolver != nil {
		if resolved, _, _, err := res.MountResolver.ResolveMountPath(m.MountID, pid); err == nil && resolved != "" {
			mountPoint = resolved
		}
	}
	return cgroupInode, mountPoint
}
