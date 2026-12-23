// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

// Package mount holds mount related files
package mount

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/DataDog/datadog-agent/pkg/security/resolvers/dentry"
	"github.com/DataDog/datadog-agent/pkg/security/seclog"

	"go.uber.org/atomic"
	"golang.org/x/sys/unix"

	"github.com/DataDog/datadog-go/v5/statsd"

	"github.com/DataDog/datadog-agent/pkg/security/metrics"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/security/utils/lru/simplelru"
	"github.com/DataDog/datadog-agent/pkg/util/kernel"
)

const (
	// mounts LRU limit: 100000 mounts
	mountsLimit                = 100000
	danglingListLimit          = 2000
	pidNsLimit                 = 100000
	staleNsSyncAttemptLimit    = 4096
	staleMountSyncAttemptLimit = 4096
	staleMountSyncCooldown     = 5 * time.Second
	deadPidSyncCooldown        = 30 * time.Second
	// maxMountPathDepth is the maximum depth of a mount path resolution chain
	maxMountPathDepth = 128

	// StaleMountReasonRootMismatch indicates a cached mount's root disagreed with the resolved dentry path
	StaleMountReasonRootMismatch = "root_mismatch"
	// StaleMountReasonUpperLayerMismatch indicates a file in overlay upper layer resolved to a non-overlay mount
	StaleMountReasonUpperLayerMismatch = "upper_layer_fs_mismatch"
	// StaleMountReasonDeviceMismatch indicates a file's superblock dev disagreed with the cached mount's dev
	StaleMountReasonDeviceMismatch = "device_mismatch"
)

type staleMountSyncKey struct {
	nsInode uint32
	mountID uint32
	deadPid uint32
	reason  string
}

type staleMountFingerprint struct {
	mountIDUnique  uint64
	namespaceInode uint32
	device         uint32
	fsType         string
	rootStr        string
}

type staleMountSyncEntry struct {
	fingerprint staleMountFingerprint
	expiresAt   time.Time
	confirmed   bool
}

func isProcessGoneErr(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ESRCH)
}

// IsTransientError reports whether err comes from a process that already exited or a mount already unmounted before resolution.
func IsTransientError(err error) bool {
	if isProcessGoneErr(err) {
		return true
	}
	_, ok := errors.AsType[*ErrMountNotFound](err)
	return ok
}

func makeStaleMountFingerprint(m *model.Mount) staleMountFingerprint {
	return staleMountFingerprint{
		mountIDUnique:  m.MountIDUnique,
		namespaceInode: m.NamespaceInode,
		device:         m.Device,
		fsType:         baseFSType(m.FSType),
		rootStr:        CleanMountRoot(m.RootStr),
	}
}

// ResolverOpts defines mount resolver options
type ResolverOpts struct {
	UseProcFS              bool
	SnapshotUsingListMount bool
}

// Resolver represents a cache for mountpoints and the corresponding file systems
type Resolver struct {
	opts                    ResolverOpts
	dentryResolver          *dentry.Resolver
	statsdClient            statsd.ClientInterface
	lock                    sync.RWMutex
	mounts                  *simplelru.LRU[uint32, *model.Mount]
	minMountID              uint32 // used to find the first userspace visible mount ID
	dangling                *simplelru.LRU[uint32, *model.Mount]
	pidNs                   *simplelru.LRU[uint32, uint32]
	nsPreExistingCount      map[uint32]int
	staleNsSyncAttempted    *simplelru.LRU[uint64, uint32]
	staleMountSyncAttempted *simplelru.LRU[staleMountSyncKey, staleMountSyncEntry]

	// stats
	cacheHitsStats                   atomic.Int64
	cacheMissStats                   atomic.Int64
	procHitsStats                    atomic.Int64
	procMissStats                    atomic.Int64
	staleRootMismatchEvictions       atomic.Int64
	staleUpperLayerMismatchEvictions atomic.Int64
	staleDeviceMismatchEvictions     atomic.Int64
}

// IsMountIDValid returns whether the mountID is valid
func (mr *Resolver) IsMountIDValid(mountID uint32) (bool, error) {
	if mountID == 0 {
		return false, ErrMountUndefined
	}

	if mountID < mr.minMountID {
		return false, fmt.Errorf("%w (mount_id=%d < min_mount_id=%d)", ErrMountKernelID, mountID, mr.minMountID)
	}

	return true, nil
}

// syncCacheFromListMount Snapshots the current mountpoints using the listmount api
func (mr *Resolver) syncCacheFromListMount() error {
	nrMounts := 0
	err := GetAll(kernel.ProcFSRoot(), func(sm *model.Mount) {
		mr.insert(sm)
		nrMounts++
	})

	if err != nil {
		return fmt.Errorf("error synchronizing cache from listmount: %v", err)
	}
	seclog.Debugf("listmount sync cache found %d entries", nrMounts)
	return nil
}

// syncCacheFromProcfs Snapshots the current mountpoints using procfs
func (mr *Resolver) syncCacheFromProcfs() error {
	nrMounts := 0
	err := GetAllProcfs(kernel.ProcFSRoot(), func(sm *model.Mount) {
		mr.insert(sm)
		nrMounts++
	})

	if err != nil {
		return fmt.Errorf("error synchronizing from procfs: %v", err)
	}
	seclog.Debugf("procfs sync cache found %d entries", nrMounts)
	return nil
}

// SyncCache Snapshots the current mount points of the system by reading through /proc/[pid]/mountinfo.
func (mr *Resolver) syncCache() error {
	var err error
	if mr.opts.SnapshotUsingListMount {
		err = mr.syncCacheFromListMount()
		// TODO: Decide if it makes sense to fully regress to procfs when it fails only once
		if err != nil {
			mr.opts.SnapshotUsingListMount = false
		}
	}

	if !mr.opts.SnapshotUsingListMount {
		err = mr.syncCacheFromProcfs()
	}

	for mountID := range mr.mounts.KeysIter() {
		if mr.minMountID == 0 || mr.minMountID > mountID {
			mr.minMountID = mountID
		}
	}

	return err
}

// syncPidProcfs Snapshots the mounts of the pid namespace using procfs
func (mr *Resolver) syncPidProcfs(pid uint32) error {
	_, _, err := mr.syncPidProcfsWithSeen(pid)
	return err
}

func (mr *Resolver) syncPidProcfsWithSeen(pid uint32) (map[uint32]struct{}, uint32, error) {
	mounts := []*model.Mount{}
	seen := make(map[uint32]struct{})

	err := GetPidProcfs(kernel.ProcFSRoot(), pid, func(sm *model.Mount) {
		mr.prepareSyncMount(sm)
		mounts = append(mounts, sm)
		seen[sm.MountID] = struct{}{}
	})

	var nsInode uint32
	for _, m := range mounts {
		mr.insert(m)
		if nsInode == 0 && m.NamespaceInode != 0 {
			nsInode = m.NamespaceInode
		}
	}
	if pid != 0 && nsInode != 0 {
		mr.pidNs.Add(pid, nsInode)
	}

	if err != nil {
		return nil, 0, fmt.Errorf("error synchronizing the pid procfs: %w", err)
	}
	return seen, nsInode, nil
}

func (mr *Resolver) syncPidListmountWithSeen(pid uint32) (map[uint32]struct{}, uint32, error) {
	mounts := []*model.Mount{}
	seen := make(map[uint32]struct{})

	err := GetPidListmount(kernel.ProcFSRoot(), pid, func(sm *model.Mount) {
		mr.prepareSyncMount(sm)
		mounts = append(mounts, sm)
		seen[sm.MountID] = struct{}{}
	})

	var nsInode uint32
	for _, m := range mounts {
		mr.insert(m)
		if nsInode == 0 && m.NamespaceInode != 0 {
			nsInode = m.NamespaceInode
		}
	}
	if pid != 0 && nsInode != 0 {
		mr.pidNs.Add(pid, nsInode)
	}

	if err != nil {
		return nil, 0, fmt.Errorf("error synchronizing from listmount: %w", err)
	}
	return seen, nsInode, nil
}

// prepareSyncMount preserves unique mount IDs when procfs re-snapshots the same mount instance,
// or detaches existing children before replacing a recycled mount ID.
func (mr *Resolver) prepareSyncMount(sm *model.Mount) {
	existing, ok := mr.mounts.Get(sm.MountID)
	if !ok || existing == nil {
		return
	}
	preserveBtrfsBindRoot(existing, sm)
	if sameMountInstance(existing, sm) {
		if sm.MountIDUnique == 0 {
			sm.MountIDUnique = existing.MountIDUnique
		}
		if sm.ParentMountIDUnique == 0 && existing.ParentPathKey.MountID == sm.ParentPathKey.MountID {
			sm.ParentMountIDUnique = existing.ParentMountIDUnique
		}
	} else {
		mr.detachChildren(existing)
	}
	mr.delete(existing)
}

// syncPidNamespace snapshots the namespace of the pid
func (mr *Resolver) syncPidNamespace(pid uint32) error {
	_, _, err := mr.syncPidNamespaceWithSeen(pid)
	return err
}

func (mr *Resolver) findFallbackPidsLocked(excludePid, targetNs uint32) []uint32 {
	if targetNs == 0 {
		return nil
	}
	type movedPid struct {
		pid uint32
		ns  uint32
	}
	var candidates []uint32
	var deadPids []uint32
	var movedPids []movedPid

	procRoot := kernel.ProcFSRoot()
	for k := range mr.pidNs.KeysIter() {
		if k == excludePid {
			continue
		}
		v, _ := mr.pidNs.Peek(k)
		if v != targetNs {
			continue
		}
		liveNs, err := readPidMountNsInode(procRoot, k)
		if err != nil {
			if isProcessGoneErr(err) {
				deadPids = append(deadPids, k)
			}
			continue
		}
		if liveNs != 0 && liveNs != targetNs {
			movedPids = append(movedPids, movedPid{pid: k, ns: liveNs})
			continue
		}
		candidates = append(candidates, k)
		if len(candidates) >= maxFallbackSyncPids {
			break
		}
	}

	for _, pid := range deadPids {
		mr.pidNs.Remove(pid)
	}
	for _, m := range movedPids {
		mr.pidNs.Add(m.pid, m.ns)
	}
	return candidates
}

func (mr *Resolver) syncPidNamespaceWithSeen(pid uint32) (map[uint32]struct{}, uint32, error) {
	syncPid := mr.syncPidWithSeenFunc()

	seen, syncedNs, err := syncPid(pid)
	if err == nil {
		return seen, syncedNs, nil
	}

	// If it failed to sync the pid, try to sync from other live pids in the pid's namespace.
	ns, ok := mr.pidNs.Peek(pid)
	if isProcessGoneErr(err) {
		mr.pidNs.Remove(pid)
	}
	if ok && ns != 0 {
		for _, k := range mr.findFallbackPidsLocked(pid, ns) {
			seen, syncedNs, err = syncPid(k)
			if err == nil {
				return seen, syncedNs, nil
			}
		}
	}

	return nil, 0, fmt.Errorf("failed to sync PID namespace for pid %d / namespace %d: %w", pid, ns, err)
}

func (mr *Resolver) syncPidWithSeenFunc() func(uint32) (map[uint32]struct{}, uint32, error) {
	if mr.opts.SnapshotUsingListMount {
		return func(p uint32) (map[uint32]struct{}, uint32, error) {
			seen, syncedNs, err := mr.syncPidListmountWithSeen(p)

			// TODO: Decide if it makes sense to fully regress to procfs when it fails only once
			if err != nil {
				if isProcessGoneErr(err) {
					return nil, 0, err
				}
				mr.opts.SnapshotUsingListMount = false
				seen, syncedNs, err = mr.syncPidProcfsWithSeen(p)
			}

			return seen, syncedNs, err
		}
	}
	return mr.syncPidProcfsWithSeen
}

func (mr *Resolver) syncPidFunc() func(uint32) error {
	syncWithSeen := mr.syncPidWithSeenFunc()
	return func(p uint32) error {
		_, _, err := syncWithSeen(p)
		return err
	}
}

func isPreExistingMount(mnt *model.Mount) bool {
	switch mnt.Origin {
	case model.MountOriginEvent, model.MountOriginMoveMount, model.MountOriginFsmount, model.MountOriginOpenTree:
		return false
	case model.MountOriginPivotRoot:
		return !mnt.Detached && (mnt.MountPointStr == "/" || mnt.Path == "/")
	default:
		return true
	}
}

func (mr *Resolver) incNamespacePreExistingCountLocked(m *model.Mount) {
	if m == nil || m.NamespaceInode == 0 || !isPreExistingMount(m) {
		return
	}
	mr.nsPreExistingCount[m.NamespaceInode]++
}

func (mr *Resolver) decNamespacePreExistingCountLocked(m *model.Mount) {
	if m == nil || m.NamespaceInode == 0 || !isPreExistingMount(m) {
		return
	}
	if count := mr.nsPreExistingCount[m.NamespaceInode] - 1; count > 0 {
		mr.nsPreExistingCount[m.NamespaceInode] = count
	} else {
		delete(mr.nsPreExistingCount, m.NamespaceInode)
	}
}

func (mr *Resolver) hasPreExistingNamespaceMountsLocked(nsInode uint32) bool {
	return mr.nsPreExistingCount[nsInode] > 0
}

const maxFallbackSyncPids = 4

func (mr *Resolver) syncNamespaceLocked(nsInode uint32, pid uint32) bool {
	if !mr.opts.UseProcFS && !mr.opts.SnapshotUsingListMount {
		return false
	}

	syncPid := mr.syncPidFunc()
	if pid != 0 {
		err := syncPid(pid)
		if err == nil && mr.hasPreExistingNamespaceMountsLocked(nsInode) {
			mr.pidNs.Add(pid, nsInode)
			return true
		}
		if isProcessGoneErr(err) {
			mr.pidNs.Remove(pid)
		}
	}

	for _, k := range mr.findFallbackPidsLocked(pid, nsInode) {
		if err := syncPid(k); err == nil && mr.hasPreExistingNamespaceMountsLocked(nsInode) {
			return true
		}
	}

	return false
}

// SyncCache Snapshots the current mount points of the system by reading through /proc/[pid]/mountinfo.
func (mr *Resolver) SyncCache() error {
	mr.lock.Lock()
	defer mr.lock.Unlock()

	return mr.syncCache()
}

func (mr *Resolver) insertMoved(mount *model.Mount) error {
	if mr.dentryResolver != nil {
		var err error
		mount.MountPointStr, err = mr.dentryResolver.Resolve(mount.ParentPathKey, false, dentry.CallerMountPoint)
		if err != nil || len(mount.MountPointStr) == 0 {
			if prev, ok := mr.mounts.Get(mount.MountID); ok && prev != nil {
				mr.detachChildren(prev)
				mr.delete(prev)
			}
			return nil
		}
	}

	mr.insert(mount)
	_, _, _, _ = mr.getMountPath(mount.MountID, 0)

	// Find all the mounts that I'm the parent of
	for mnt := range mr.mounts.ValuesIter() {
		if mnt.ParentPathKey.MountID == mount.MountID && sameParentMountInstance(mount, mnt) && mnt.MountID != mount.ParentPathKey.MountID {
			if slices.Contains(mount.Children, mnt.MountID) {
				continue
			}

			mount.Children = append(mount.Children, mnt.MountID)
		}
	}

	// Update the mount path for all the children
	mr.walkMountSubtree(mount, func(child *model.Mount) {
		child.Path = ""
		_, _, _, _ = mr.getMountPath(child.MountID, 0)
	})

	return nil
}

func (mr *Resolver) walkMountSubtree(mount *model.Mount, cb func(*model.Mount)) {
	stack := []*model.Mount{mount}
	visited := make(map[uint32]struct{})

	for len(stack) > 0 {
		n := len(stack) - 1
		curr := stack[n]
		stack = stack[:n]

		if _, ok := visited[curr.MountID]; ok {
			continue
		}
		visited[curr.MountID] = struct{}{}

		for _, childID := range curr.Children {
			if child, _ := mr.mounts.Get(childID); child != nil {
				if _, seen := visited[childID]; !seen {
					stack = append(stack, child)
				}
			}
		}

		cb(curr)
	}
}

// detachChildren zeroes ParentPathKey.MountID on children belonging to mount before mount is deleted
// or replaced, preventing a future mount that recycles mount.MountID from adopting or parenting them.
func (mr *Resolver) detachChildren(mount *model.Mount) {
	if mr.dentryResolver != nil {
		mr.dentryResolver.DelCacheEntriesForMountID(mount.MountID)
	}
	mr.clearStaleMountSyncLocked(mount)
	for _, childID := range mount.Children {
		if child, ok := mr.mounts.Get(childID); ok && child != nil {
			if child.ParentPathKey.MountID == mount.MountID && sameParentMountInstance(mount, child) {
				child.ParentPathKey.MountID = 0
			}
		}
		mr.dangling.Remove(childID)
	}
	mount.Children = nil

	var staleDangling []uint32
	for danglingElem := range mr.dangling.ValuesIter() {
		if danglingElem.ParentPathKey.MountID == mount.MountID && sameParentMountInstance(mount, danglingElem) {
			danglingElem.ParentPathKey.MountID = 0
			staleDangling = append(staleDangling, danglingElem.MountID)
		}
	}
	for _, id := range staleDangling {
		mr.dangling.Remove(id)
	}
}

func (mr *Resolver) delete(mount *model.Mount) {
	// Remove it from the parents' list of children
	// Parent MountID == 0 means that it was a detached mount, no need to update its parent
	if mount.ParentPathKey.MountID != 0 {
		parent, exists := mr.mounts.Get(mount.ParentPathKey.MountID)
		if exists {
			for i := 0; i != len(parent.Children); i++ {
				if parent.Children[i] == mount.MountID {
					parent.Children = append(parent.Children[:i], parent.Children[i+1:]...)
					break
				}
			}
		}
	}

	// Add any children to the dangling list
	for _, childID := range mount.Children {
		child, ok := mr.mounts.Get(childID)
		if ok {
			mr.dangling.Add(childID, child)
		}
	}

	// Remove it from the dangling list too
	if _, exists := mr.dangling.Get(mount.MountID); exists {
		mr.dangling.Remove(mount.MountID)
	}

	mr.mounts.Remove(mount.MountID)
}

func (mr *Resolver) clearStaleMountSyncLocked(mount *model.Mount) {
	for _, reason := range []string{"", StaleMountReasonRootMismatch, StaleMountReasonDeviceMismatch, StaleMountReasonUpperLayerMismatch} {
		mr.staleMountSyncAttempted.Remove(staleMountSyncKey{nsInode: mount.NamespaceInode, mountID: mount.MountID, reason: reason})
		mr.staleMountSyncAttempted.Remove(staleMountSyncKey{nsInode: 0, mountID: mount.MountID, reason: reason})
	}
}

// Delete a mount from the cache. Set mountIDUnique to 0 if you don't have a unique mount id.
func (mr *Resolver) Delete(mountID uint32, mountIDUnique uint64) error {
	if mountID == 0 {
		return errors.New("tried to delete mountid=0")
	}
	mr.lock.Lock()
	defer mr.lock.Unlock()

	m, exists := mr.mounts.Get(mountID)
	if exists && (m.MountIDUnique == 0 || mountIDUnique == 0 || m.MountIDUnique == mountIDUnique) {
		mr.detachChildren(m)
		mr.delete(m)
		return nil
	}

	var staleDangling []uint32
	for danglingElem := range mr.dangling.ValuesIter() {
		if danglingElem.ParentPathKey.MountID == mountID &&
			(mountIDUnique == 0 || danglingElem.ParentMountIDUnique == 0 || danglingElem.ParentMountIDUnique == mountIDUnique) {
			danglingElem.ParentPathKey.MountID = 0
			staleDangling = append(staleDangling, danglingElem.MountID)
		}
	}
	for _, id := range staleDangling {
		mr.dangling.Remove(id)
	}

	return &ErrMountNotFound{MountID: mountID}
}

// ResolveFilesystem returns the name of the filesystem
func (mr *Resolver) ResolveFilesystem(mountID uint32, pid uint32) (string, error) {
	mr.lock.Lock()
	defer mr.lock.Unlock()

	mount, _, _, err := mr.resolveMount(mountID, pid)
	if err != nil {
		return model.UnknownFS, err
	}

	return mount.GetFSType(), nil
}

// Insert a new mount point in the cache
func (mr *Resolver) Insert(m model.Mount) error {
	if m.MountID == 0 {
		return ErrMountUndefined
	}

	mr.lock.Lock()
	defer mr.lock.Unlock()

	mr.insert(&m)

	return nil
}

// InsertMoved inserts a mount point from move_mount
func (mr *Resolver) InsertMoved(m model.Mount) error {
	if m.MountID == 0 {
		return ErrMountUndefined
	}

	mr.lock.Lock()
	defer mr.lock.Unlock()

	return mr.insertMoved(&m)
}

func baseFSType(fsType string) string {
	base, _, _ := strings.Cut(fsType, ".")
	return base
}

func isSnapshotOrigin(origin model.MountOrigin) bool {
	return origin == model.MountOriginProcfs || origin == model.MountOriginListmount
}

// Preserve an eBPF-resolved non-root btrfs RootStr when procfs (e.g. Linux 5.3 subvol= bug)
// or pre-6.11 listmount (no STATMOUNT_MNT_OPTS) re-snapshots the same mount instance.
func preserveBtrfsBindRoot(existing, sm *model.Mount) {
	if !isSnapshotOrigin(sm.Origin) || baseFSType(sm.FSType) != "btrfs" {
		return
	}
	if existing.MountIDUnique != 0 && sm.MountIDUnique != 0 && existing.MountIDUnique != sm.MountIDUnique {
		return
	}
	if baseFSType(existing.FSType) != "btrfs" || existing.RootStr == "" || existing.RootStr == "/" {
		return
	}
	if sm.Origin == model.MountOriginProcfs && sm.RootStr != "/" {
		return
	}
	if sm.Origin == model.MountOriginListmount &&
		(len(sm.RootStr) <= len(existing.RootStr) || existing.RootStr[0] != '/' || !strings.HasSuffix(sm.RootStr, existing.RootStr)) {
		return
	}
	if existing.NamespaceInode != 0 && sm.NamespaceInode != 0 && existing.NamespaceInode != sm.NamespaceInode {
		return
	}
	if existing.ParentPathKey.MountID != 0 && sm.ParentPathKey.MountID != 0 && existing.ParentPathKey.MountID != sm.ParentPathKey.MountID {
		return
	}
	if existing.Path != "" && sm.Path != "" && existing.Path != sm.Path {
		if sm.Path == "/" || !strings.HasSuffix(existing.Path, sm.Path) {
			return
		}
	}
	sm.RootStr = existing.RootStr
}

// SameMountInstance reports whether a and b describe the same kernel mount,
// treating zero or empty fields (e.g. MountIDUnique == 0 on procfs or pre-6.8 kernels) as unknown.
func SameMountInstance(a, b *model.Mount) bool {
	if a == nil || b == nil {
		return a == b
	}
	return sameMountInstance(a, b)
}

func sameMountInstance(a, b *model.Mount) bool {
	if a.MountIDUnique != 0 && b.MountIDUnique != 0 {
		return a.MountIDUnique == b.MountIDUnique
	}
	if a.NamespaceInode != 0 && b.NamespaceInode != 0 && a.NamespaceInode != b.NamespaceInode {
		return false
	}
	aFS := baseFSType(a.FSType)
	bFS := baseFSType(b.FSType)
	if aFS != "" && bFS != "" && aFS != bFS {
		return false
	}
	// On btrfs, eBPF reads sb->s_dev while procfs/listmount report the subvolume's anonymous dev.
	btrfsMixedOrigin := aFS == "btrfs" && bFS == "btrfs" && isSnapshotOrigin(a.Origin) != isSnapshotOrigin(b.Origin)
	if !btrfsMixedOrigin && a.Device != 0 && b.Device != 0 && a.Device != b.Device {
		return false
	}
	aRoot := CleanMountRoot(a.RootStr)
	bRoot := CleanMountRoot(b.RootStr)
	btrfsBothEvents := aFS == "btrfs" && bFS == "btrfs" && !isSnapshotOrigin(a.Origin) && !isSnapshotOrigin(b.Origin)
	if (((aFS == "" || IsReliableRootFSType(aFS)) && (bFS == "" || IsReliableRootFSType(bFS))) || btrfsBothEvents) &&
		aRoot != "" && bRoot != "" && aRoot != bRoot {
		return false
	}
	return true
}

// sameParentMountInstance reports whether parent is the actual parent mount of child.
// Zero or empty fields mean "unknown" (preserving pre-6.8 fallback when MountIDUnique is 0).
func sameParentMountInstance(parent, child *model.Mount) bool {
	if parent == nil || child == nil || parent.MountID == child.MountID {
		return false
	}
	if parent.MountIDUnique != 0 && child.ParentMountIDUnique != 0 {
		return parent.MountIDUnique == child.ParentMountIDUnique
	}
	if parent.NamespaceInode != 0 && child.NamespaceInode != 0 && parent.NamespaceInode != child.NamespaceInode {
		return false
	}
	parentHasComparableRoot := parent.FSType == "" || IsReliableRootFSType(parent.FSType) ||
		(baseFSType(parent.FSType) == "btrfs" && !isSnapshotOrigin(parent.Origin))
	if !isSnapshotOrigin(child.Origin) && parentHasComparableRoot &&
		parent.RootStr != "" && parent.RootStr != "/" &&
		child.MountPointStr != "" && child.MountPointStr != "/" &&
		!IsPathConsistentWithMountRoot(child.MountPointStr, parent.RootStr) {
		return false
	}
	return true
}

func (mr *Resolver) insert(m *model.Mount) {
	if mr.minMountID > m.MountID {
		mr.minMountID = m.MountID
	}

	if m.Origin != model.MountOriginProcfs && m.Origin != model.MountOriginListmount {
		if m.MountPointStr == "/" {
			m.Path = "/"
		}
		// if we're inserting a mount from a kernel event (!= procfs) that isn't the root fs
		// then remove the leading slash from the mountpoint
		if len(m.Path) == 0 && m.MountPointStr != "/" {
			m.MountPointStr = strings.TrimPrefix(m.MountPointStr, "/")
		}
	}

	invalidateChildrenPath := false
	if prev, ok := mr.mounts.Get(m.MountID); prev != nil && ok {
		preserveBtrfsBindRoot(prev, m)
		if sameMountInstance(prev, m) {
			if m.MountIDUnique == 0 {
				m.MountIDUnique = prev.MountIDUnique
			}
			if m.ParentMountIDUnique == 0 && prev.ParentPathKey.MountID == m.ParentPathKey.MountID {
				m.ParentMountIDUnique = prev.ParentMountIDUnique
			}
			if m.Origin != model.MountOriginProcfs && m.Origin != model.MountOriginListmount &&
				(prev.ParentPathKey != m.ParentPathKey || prev.MountPointStr != m.MountPointStr) {
				invalidateChildrenPath = true
			}
			for _, childID := range prev.Children {
				if childID != m.MountID && childID != m.ParentPathKey.MountID {
					m.Children = append(m.Children, childID)
				}
			}
			prev.Children = []uint32{}
			mr.delete(prev)
		} else {
			mr.detachChildren(prev)
			mr.delete(prev)
		}
	}

	// Update the list of children of the parent
	parent, ok := mr.mounts.Get(m.ParentPathKey.MountID)
	if ok && parent != nil && sameParentMountInstance(parent, m) {
		if !slices.Contains(parent.Children, m.MountID) {
			parent.Children = append(parent.Children, m.MountID)
		}
	} else if m.ParentPathKey.MountID != 0 && m.ParentPathKey.MountID != m.MountID {
		// No parent found. Add to dangling list
		mr.dangling.Add(m.MountID, m)
	}

	// check if this mount has any dangling children
	var reattached []uint32
	for danglingElem := range mr.dangling.ValuesIter() {
		if danglingElem.ParentPathKey.MountID == m.MountID && sameParentMountInstance(m, danglingElem) {
			reattached = append(reattached, danglingElem.MountID)
			if !slices.Contains(m.Children, danglingElem.MountID) {
				m.Children = append(m.Children, danglingElem.MountID)
			}
		}
	}

	for _, childID := range reattached {
		mr.dangling.Remove(childID)
	}
	if len(reattached) > 0 {
		invalidateChildrenPath = true
	}

	mr.mounts.Add(m.MountID, m)
	mr.incNamespacePreExistingCountLocked(m)

	if len(m.Path) == 0 {
		_, _, _, _ = mr.getMountPath(m.MountID, 0)
	}

	if invalidateChildrenPath {
		mr.walkMountSubtree(m, func(child *model.Mount) {
			if child.MountID != m.MountID {
				child.Path = ""
				_, _, _, _ = mr.getMountPath(child.MountID, 0)
			}
		})
	}
}

func (mr *Resolver) lookupByMountID(mountID uint32) *model.Mount {
	if mount, ok := mr.mounts.Get(mountID); mount != nil && ok {
		return mount
	}

	return nil
}

func (mr *Resolver) lookupMount(mountID uint32) (*model.Mount, model.MountSource, model.MountOrigin) {
	mount := mr.lookupByMountID(mountID)

	if mount == nil {
		return nil, model.MountSourceUnknown, model.MountOriginUnknown
	}

	return mount, model.MountSourceMountID, mount.Origin
}

func (mr *Resolver) _getMountPath(mountID uint32, pid uint32, depth int) (string, model.MountSource, model.MountOrigin, error) {
	if _, err := mr.IsMountIDValid(mountID); err != nil {
		return "", model.MountSourceUnknown, model.MountOriginUnknown, err
	}

	mount, source, origin := mr.lookupMount(mountID)
	if mount == nil {
		return "", source, origin, &ErrMountNotFound{MountID: mountID}
	}

	if len(mount.Path) > 0 {
		return mount.Path, source, origin, nil
	}

	mountPointStr := mount.MountPointStr
	if mountPointStr == "/" {
		mount.Path = mountPointStr
		return mountPointStr, source, mount.Origin, nil
	}

	// avoid infinite loop
	if depth >= maxMountPathDepth {
		return "", source, mount.Origin, ErrMountLoop
	}

	if mount.Detached {
		mount.Path = "/"
		return "/", source, mount.Origin, nil
	}

	if len(mountPointStr) == 0 {
		return "", source, mount.Origin, ErrMountPathEmpty
	}

	if mount.ParentPathKey.MountID == 0 {
		return "", source, mount.Origin, ErrParentMountUndefined
	}

	if mount.ParentPathKey.MountID == mount.MountID {
		return "", source, mount.Origin, ErrMountLoop
	}

	if parent := mr.lookupByMountID(mount.ParentPathKey.MountID); parent != nil && !sameParentMountInstance(parent, mount) {
		return "", source, mount.Origin, fmt.Errorf("parent mount resolution failed for mount_id=%d (parent_mount_id=%d, depth=%d): %w", mountID, mount.ParentPathKey.MountID, depth+1, &ErrMountNotFound{MountID: mount.ParentPathKey.MountID})
	}

	parentMountPath, parentSource, parentOrigin, err := mr._getMountPath(mount.ParentPathKey.MountID, pid, depth+1)
	if err != nil {
		if errors.Is(err, ErrMountLoop) {
			return "", parentSource, parentOrigin, err
		}
		return "", parentSource, parentOrigin, fmt.Errorf("parent mount resolution failed for mount_id=%d (parent_mount_id=%d, depth=%d): %w", mountID, mount.ParentPathKey.MountID, depth+1, err)
	}

	// mount points from kernel events are resolved from the root of the parent file system, not from the root of
	// the parent mount, which differ when the parent is a bind mount of a sub directory
	if mount.Origin != model.MountOriginProcfs && mount.Origin != model.MountOriginListmount {
		if parent := mr.lookupByMountID(mount.ParentPathKey.MountID); parent != nil {
			mountPointStr = TrimMountRoot(mountPointStr, parent.RootStr)
		}
	}
	mountPointStr = path.Join(parentMountPath, mountPointStr)

	if parentSource != model.MountSourceMountID {
		source = parentSource
	}

	if parentOrigin != model.MountOriginEvent {
		origin = parentOrigin
	}

	if len(mountPointStr) == 0 {
		return "", source, origin, ErrMountPathEmpty
	}

	mount.Path = mountPointStr

	return mountPointStr, source, origin, nil
}

func (mr *Resolver) getMountPath(mountID uint32, pid uint32) (string, model.MountSource, model.MountOrigin, error) {
	return mr._getMountPath(mountID, pid, 0)
}

// ResolveMountRoot returns the root of a mount identified by its mount ID.
func (mr *Resolver) ResolveMountRoot(mountID uint32, pid uint32) (string, model.MountSource, model.MountOrigin, error) {
	mr.lock.Lock()
	defer mr.lock.Unlock()

	return mr.resolveMountRoot(mountID, pid)
}

func (mr *Resolver) resolveMountRoot(mountID uint32, pid uint32) (string, model.MountSource, model.MountOrigin, error) {
	mount, source, origin, err := mr.resolveMount(mountID, pid)
	if err != nil {
		return "", source, origin, err
	}
	return mount.RootStr, source, origin, err
}

// ResolveMountPath returns the path of a mount identified by its mount ID.
func (mr *Resolver) ResolveMountPath(mountID uint32, pid uint32) (string, model.MountSource, model.MountOrigin, error) {
	mr.lock.Lock()
	defer mr.lock.Unlock()

	return mr.resolveMountPath(mountID, pid)
}

// syncIfStaleNamespaceLocked snapshots the pid's mount namespace at most once per (pidNs, mountID, mountNs)
// tuple when the cached mount belongs to a different namespace, returning true if a sync was attempted.
func (mr *Resolver) syncIfStaleNamespaceLocked(mount *model.Mount, pid uint32) bool {
	if pid == 0 || mount == nil || mount.NamespaceInode == 0 || (!mr.opts.UseProcFS && !mr.opts.SnapshotUsingListMount) {
		return false
	}
	pidNs, ok := mr.pidNs.Peek(pid)
	if !ok || pidNs == 0 || pidNs == mount.NamespaceInode {
		return false
	}
	attemptKey := (uint64(pidNs) << 32) | uint64(mount.MountID)
	if lastMountNs, seen := mr.staleNsSyncAttempted.Peek(attemptKey); seen && lastMountNs == mount.NamespaceInode {
		return false
	}
	mr.staleNsSyncAttempted.Add(attemptKey, mount.NamespaceInode)
	_ = mr.syncPidNamespace(pid)
	return true
}

func (mr *Resolver) resolveMountPath(mountID uint32, pid uint32) (string, model.MountSource, model.MountOrigin, error) {
	if _, err := mr.IsMountIDValid(mountID); err != nil {
		return "", model.MountSourceUnknown, model.MountOriginUnknown, err
	}

	synced := false
	if mount := mr.lookupByMountID(mountID); mount != nil {
		synced = mr.syncIfStaleNamespaceLocked(mount, pid)
	}

	path, source, origin, cacheErr := mr.getMountPath(mountID, pid)
	if cacheErr == nil {
		mr.cacheHitsStats.Inc()
		return path, source, origin, nil
	}
	mr.cacheMissStats.Inc()

	if !mr.opts.UseProcFS {
		return "", model.MountSourceUnknown, model.MountOriginUnknown, cacheErr
	}

	if !synced {
		if syncErr := mr.syncPidNamespace(pid); syncErr != nil {
			return "", model.MountSourceUnknown, model.MountOriginUnknown, fmt.Errorf("cache lookup failed (%w) and procfs sync failed: %w", cacheErr, syncErr)
		}
	}

	path, source, origin, err := mr.getMountPath(mountID, pid)
	if err == nil {
		mr.procHitsStats.Inc()
		return path, source, origin, nil
	}
	mr.procMissStats.Inc()

	return "", model.MountSourceUnknown, model.MountOriginUnknown, fmt.Errorf("after procfs sync (pid=%d, initial_cache_err=%v): %w", pid, cacheErr, err)
}

// ResolveMount returns the mount
func (mr *Resolver) ResolveMount(mountID uint32, pid uint32) (*model.Mount, model.MountSource, model.MountOrigin, error) {
	mr.lock.Lock()
	defer mr.lock.Unlock()

	return mr.resolveMount(mountID, pid)
}

func (mr *Resolver) resolveMount(mountID uint32, pid uint32) (*model.Mount, model.MountSource, model.MountOrigin, error) {
	if _, err := mr.IsMountIDValid(mountID); err != nil {
		return nil, model.MountSourceUnknown, model.MountOriginUnknown, err
	}

	synced := false
	mount, source, origin := mr.lookupMount(mountID)
	if mount != nil {
		if mr.syncIfStaleNamespaceLocked(mount, pid) {
			synced = true
			mount, source, origin = mr.lookupMount(mountID)
		}
	}
	if mount != nil {
		mr.cacheHitsStats.Inc()
		return mount, source, origin, nil
	}
	mr.cacheMissStats.Inc()

	if !synced {
		if err := mr.syncPidNamespace(pid); err != nil {
			return nil, model.MountSourceUnknown, model.MountOriginUnknown, fmt.Errorf("mount %d not in cache and procfs sync failed: %w", mountID, err)
		}
	}

	if mount, ok := mr.mounts.Get(mountID); mount != nil && ok {
		mr.procHitsStats.Inc()
		return mount, model.MountSourceMountID, mount.Origin, nil
	}
	mr.procMissStats.Inc()

	return nil, model.MountSourceUnknown, model.MountOriginUnknown, fmt.Errorf("after procfs sync (pid=%d): %w", pid, &ErrMountNotFound{MountID: mountID})
}

// SyncMountIfStale refreshes a suspected stale mount from pid's mount namespace, throttling
// repeated syncs per (namespace, mountID, reason) within staleMountSyncCooldown while allowing
// fresh recycling signals (e.g. device_mismatch after root_mismatch) to trigger an immediate sync.
// It returns replaced=true when the cached mount entry was replaced or evicted; err is non-nil when
// the mount cannot be synced or is absent from pid's live mount table.
func (mr *Resolver) SyncMountIfStale(mountID uint32, pid uint32, reason string) (bool, error) {
	mr.lock.Lock()
	defer mr.lock.Unlock()

	prev, ok := mr.mounts.Get(mountID)
	if !ok || prev == nil {
		return false, &ErrMountNotFound{MountID: mountID}
	}

	if pid == 0 || (!mr.opts.UseProcFS && !mr.opts.SnapshotUsingListMount) {
		return false, &ErrMountNotFound{MountID: mountID}
	}

	now := time.Now()
	prevFP := makeStaleMountFingerprint(prev)
	if entry, seen := mr.staleMountSyncAttempted.Peek(staleMountSyncKey{mountID: mountID, deadPid: pid}); seen &&
		entry.fingerprint == prevFP && now.Before(entry.expiresAt) {
		return false, &ErrMountNotFound{MountID: mountID}
	}
	if entry, seen := mr.staleMountSyncAttempted.Peek(staleMountSyncKey{mountID: mountID, deadPid: pid, reason: reason}); seen &&
		entry.fingerprint == prevFP && now.Before(entry.expiresAt) {
		return false, &ErrMountNotFound{MountID: mountID}
	}

	pidNs, found := mr.pidNs.Peek(pid)
	if !found || pidNs == 0 {
		if resolvedNs, err := readPidMountNsInode(kernel.ProcFSRoot(), pid); err == nil && resolvedNs != 0 {
			pidNs = resolvedNs
			mr.pidNs.Add(pid, pidNs)
		}
	}

	if pidNs != 0 {
		if entry, seen := mr.staleMountSyncAttempted.Peek(staleMountSyncKey{nsInode: pidNs, mountID: mountID, reason: reason}); seen &&
			entry.fingerprint == prevFP && now.Before(entry.expiresAt) {
			if entry.confirmed && (prev.NamespaceInode == 0 || pidNs == prev.NamespaceInode) {
				return false, nil
			}
			return false, &ErrMountNotFound{MountID: mountID}
		}
	}

	seen, syncedNs, syncErr := mr.syncPidNamespaceWithSeen(pid)
	if syncErr != nil {
		if isProcessGoneErr(syncErr) {
			mr.staleMountSyncAttempted.Add(
				staleMountSyncKey{mountID: mountID, deadPid: pid},
				staleMountSyncEntry{fingerprint: prevFP, expiresAt: now.Add(deadPidSyncCooldown)},
			)
		} else {
			mr.staleMountSyncAttempted.Add(
				staleMountSyncKey{mountID: mountID, deadPid: pid, reason: reason},
				staleMountSyncEntry{fingerprint: prevFP, expiresAt: now.Add(staleMountSyncCooldown)},
			)
		}
		return false, syncErr
	}

	if _, inSnapshot := seen[mountID]; !inSnapshot {
		if syncedNs != 0 && (prev.NamespaceInode == 0 || prev.NamespaceInode == syncedNs) {
			mr.RecordStaleEviction(reason)
			mr.detachChildren(prev)
			mr.delete(prev)
			return true, &ErrMountNotFound{MountID: mountID}
		}
		if syncedNs != 0 {
			mr.staleMountSyncAttempted.Add(
				staleMountSyncKey{nsInode: syncedNs, mountID: mountID, reason: reason},
				staleMountSyncEntry{fingerprint: prevFP, expiresAt: now.Add(staleMountSyncCooldown)},
			)
		}
		return false, &ErrMountNotFound{MountID: mountID}
	}

	curr, ok := mr.mounts.Get(mountID)
	if !ok || curr == nil {
		return true, &ErrMountNotFound{MountID: mountID}
	}

	if !sameMountInstance(prev, curr) {
		mr.RecordStaleEviction(reason)
		return true, nil
	}

	currEntry := staleMountSyncEntry{
		fingerprint: makeStaleMountFingerprint(curr),
		expiresAt:   now.Add(staleMountSyncCooldown),
		confirmed:   true,
	}
	mr.staleMountSyncAttempted.Add(staleMountSyncKey{nsInode: curr.NamespaceInode, mountID: mountID, reason: reason}, currEntry)
	if syncedNs != 0 && syncedNs != curr.NamespaceInode {
		mr.staleMountSyncAttempted.Add(staleMountSyncKey{nsInode: syncedNs, mountID: mountID, reason: reason}, currEntry)
	}
	return false, nil
}

// RecordStaleEviction increments the stale-mount eviction counter for the given bounded reason.
func (mr *Resolver) RecordStaleEviction(reason string) {
	switch reason {
	case StaleMountReasonRootMismatch:
		mr.staleRootMismatchEvictions.Inc()
	case StaleMountReasonUpperLayerMismatch:
		mr.staleUpperLayerMismatchEvictions.Inc()
	case StaleMountReasonDeviceMismatch:
		mr.staleDeviceMismatchEvictions.Inc()
	}
}

// StaleEvictions returns the pending stale-mount eviction count for the given reason.
func (mr *Resolver) StaleEvictions(reason string) int64 {
	switch reason {
	case StaleMountReasonRootMismatch:
		return mr.staleRootMismatchEvictions.Load()
	case StaleMountReasonUpperLayerMismatch:
		return mr.staleUpperLayerMismatchEvictions.Load()
	case StaleMountReasonDeviceMismatch:
		return mr.staleDeviceMismatchEvictions.Load()
	default:
		return 0
	}
}

// SendStats sends metrics about the current state of the mount resolver
func (mr *Resolver) SendStats() error {
	mr.lock.RLock()
	defer mr.lock.RUnlock()

	if err := mr.statsdClient.Count(metrics.MetricMountResolverHits, mr.cacheHitsStats.Swap(0), []string{metrics.CacheTag}, 1.0); err != nil {
		return err
	}

	if err := mr.statsdClient.Count(metrics.MetricMountResolverMiss, mr.cacheMissStats.Swap(0), []string{metrics.CacheTag}, 1.0); err != nil {
		return err
	}

	if err := mr.statsdClient.Count(metrics.MetricMountResolverProcfsHits, mr.procHitsStats.Swap(0), []string{metrics.CacheTag}, 1.0); err != nil {
		return err
	}

	if err := mr.statsdClient.Count(metrics.MetricMountResolverProcfsMiss, mr.procMissStats.Swap(0), []string{metrics.CacheTag}, 1.0); err != nil {
		return err
	}

	if count := mr.staleRootMismatchEvictions.Swap(0); count > 0 {
		if err := mr.statsdClient.Count(metrics.MetricMountResolverStaleEvictions, count, []string{"reason:" + StaleMountReasonRootMismatch}, 1.0); err != nil {
			return err
		}
	}

	if count := mr.staleUpperLayerMismatchEvictions.Swap(0); count > 0 {
		if err := mr.statsdClient.Count(metrics.MetricMountResolverStaleEvictions, count, []string{"reason:" + StaleMountReasonUpperLayerMismatch}, 1.0); err != nil {
			return err
		}
	}

	if count := mr.staleDeviceMismatchEvictions.Swap(0); count > 0 {
		if err := mr.statsdClient.Count(metrics.MetricMountResolverStaleEvictions, count, []string{"reason:" + StaleMountReasonDeviceMismatch}, 1.0); err != nil {
			return err
		}
	}

	if err := mr.statsdClient.Gauge(metrics.MetricMountResolverCacheSize, float64(mr.mounts.Len()), []string{}, 1.0); err != nil {
		return err
	}

	if err := mr.statsdClient.Gauge(metrics.MetricMountResolverDanglingCacheSize, float64(mr.dangling.Len()), []string{}, 1.0); err != nil {
		return err
	}

	return mr.statsdClient.Gauge(metrics.MetricMountResolverPidNsCacheSize, float64(mr.pidNs.Len()), []string{}, 1.0)
}

// ToJSON return a json version of the cache
func (mr *Resolver) ToJSON() ([]byte, error) {
	dump := struct {
		Entries []json.RawMessage
	}{}

	mr.lock.RLock()
	defer mr.lock.RUnlock()

	for mount := range mr.mounts.ValuesIter() {
		d, err := json.Marshal(mount)
		if err == nil {
			dump.Entries = append(dump.Entries, d)
		}
	}

	return json.Marshal(dump)
}

// Iterate iterates over all the mounts in the cache and calls the callback function for each mount
func (mr *Resolver) Iterate(cb func(*model.Mount)) {
	mr.lock.RLock()
	defer mr.lock.RUnlock()

	for mount := range mr.mounts.ValuesIter() {
		cb(mount)
	}
}

// IterateNamespace calls cb for every cached mount in the given mount namespace,
// syncing from pid when no pre-existing mounts for that namespace are cached yet.
func (mr *Resolver) IterateNamespace(nsInode uint32, pid uint32, cb func(*model.Mount)) {
	mr.lock.RLock()
	if mr.hasPreExistingNamespaceMountsLocked(nsInode) {
		for mount := range mr.mounts.ValuesIter() {
			if mount.NamespaceInode == nsInode {
				cb(mount)
			}
		}
		mr.lock.RUnlock()
		return
	}
	mr.lock.RUnlock()
	if pid == 0 || (!mr.opts.UseProcFS && !mr.opts.SnapshotUsingListMount) {
		return
	}

	mr.lock.Lock()
	defer mr.lock.Unlock()

	if !mr.hasPreExistingNamespaceMountsLocked(nsInode) {
		if !mr.syncNamespaceLocked(nsInode, pid) {
			return
		}
	}

	for mount := range mr.mounts.ValuesIter() {
		if mount.NamespaceInode == nsInode {
			cb(mount)
		}
	}
}

// NewResolver instantiates a new mount resolver
func NewResolver(statsdClient statsd.ClientInterface, dentryResolver *dentry.Resolver, opts ResolverOpts) (*Resolver, error) {
	dangling, err := simplelru.NewLRU[uint32, *model.Mount](danglingListLimit, nil)
	if err != nil {
		return nil, err
	}

	pidNs, err := simplelru.NewLRU[uint32, uint32](pidNsLimit, nil)
	if err != nil {
		return nil, err
	}

	staleNsSyncAttempted, err := simplelru.NewLRU[uint64, uint32](staleNsSyncAttemptLimit, nil)
	if err != nil {
		return nil, err
	}

	staleMountSyncAttempted, err := simplelru.NewLRU[staleMountSyncKey, staleMountSyncEntry](staleMountSyncAttemptLimit, nil)
	if err != nil {
		return nil, err
	}

	mr := &Resolver{
		opts:                    opts,
		statsdClient:            statsdClient,
		lock:                    sync.RWMutex{},
		dentryResolver:          dentryResolver,
		dangling:                dangling,
		pidNs:                   pidNs,
		nsPreExistingCount:      make(map[uint32]int),
		staleNsSyncAttempted:    staleNsSyncAttempted,
		staleMountSyncAttempted: staleMountSyncAttempted,
	}

	mounts, err := simplelru.NewLRU[uint32, *model.Mount](mountsLimit, func(_ uint32, m *model.Mount) {
		mr.decNamespacePreExistingCountLocked(m)
	})
	if err != nil {
		return nil, err
	}
	mr.mounts = mounts

	if mr.opts.SnapshotUsingListMount && !HasListMount() {
		mr.opts.SnapshotUsingListMount = false
	}

	return mr, nil
}

// SetPidMntNs sets the pid mount namespace in the cache
func (mr *Resolver) SetPidMntNs(pid uint32, ns uint32) {
	mr.lock.Lock()
	defer mr.lock.Unlock()
	mr.pidNs.Add(pid, ns)
}
