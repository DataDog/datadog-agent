// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

// Package process holds process related files
package process

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-go/v5/statsd"

	tracermetadatamodel "github.com/DataDog/datadog-agent/pkg/discovery/tracermetadata/model"
	"github.com/DataDog/datadog-agent/pkg/security/metrics"
	"github.com/DataDog/datadog-agent/pkg/security/probe/config"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/cgroup"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/mount"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/path"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/usergroup"
	"github.com/DataDog/datadog-agent/pkg/security/secl/containerutils"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/security/utils"
	"github.com/DataDog/datadog-agent/pkg/util/ktime"
)

type fakeEBPMap struct {
	data map[string]interface{}
}

func newFakeEBPMap() *fakeEBPMap {
	return &fakeEBPMap{
		data: make(map[string]interface{}),
	}
}

func (f *fakeEBPMap) marshal(i interface{}) ([]byte, error) {
	switch value := i.(type) {
	case []byte:
		return value, nil
	case uint32:
		return binary.NativeEndian.AppendUint32(make([]byte, 0, 4), value), nil
	case uint64:
		return binary.NativeEndian.AppendUint64(make([]byte, 0, 8), value), nil
	default:
		return nil, fmt.Errorf("unsupported type %T", value)
	}
}

func (f *fakeEBPMap) LookupBytes(key interface{}) ([]byte, error) {
	keyB, err := f.marshal(key)
	if err != nil {
		return nil, err
	}

	if value, ok := f.data[string(keyB)]; ok {
		if b, ok := value.([]byte); ok {
			return b, nil
		}
	}
	return nil, errors.New("not found")
}

func (f *fakeEBPMap) Put(key, value interface{}) error {
	keyB, err := f.marshal(key)
	if err != nil {
		return err
	}

	f.data[string(keyB)] = value
	return nil
}

func (f *fakeEBPMap) Delete(key interface{}) error {
	keyB, err := f.marshal(key)
	if err != nil {
		return err
	}

	delete(f.data, string(keyB))
	return nil
}

func newFakeForkEvent(ppid, pid int, inode uint64, resolver *EBPFResolver) *model.Event {
	e := model.NewFakeEvent()
	e.Type = uint32(model.ForkEventType)
	e.ProcessCacheEntry = resolver.NewProcessCacheEntry(model.PIDContext{Pid: uint32(pid), Tid: uint32(pid)})
	e.PIDContext = e.ProcessCacheEntry.PIDContext
	e.ProcessContext = &e.ProcessCacheEntry.ProcessContext
	e.ProcessCacheEntry.ForkTime = time.Now()
	e.ProcessCacheEntry.PPid = uint32(ppid)
	e.ProcessCacheEntry.Pid = uint32(pid)
	e.ProcessCacheEntry.FileEvent.Inode = inode
	e.ProcessCacheEntry.CGroup.CGroupID = "FakeCgroupID"
	e.ProcessCacheEntry.CGroup.CGroupPathKey.Inode = 4242
	return e
}

func newFakeExecEvent(ppid, pid int, inode uint64, resolver *EBPFResolver) *model.Event {
	e := model.NewFakeEvent()
	e.Type = uint32(model.ExecEventType)
	e.ProcessCacheEntry = resolver.NewProcessCacheEntry(model.PIDContext{Pid: uint32(pid), Tid: uint32(pid)})
	e.PIDContext = e.ProcessCacheEntry.PIDContext
	e.ProcessContext = &e.ProcessCacheEntry.ProcessContext
	e.ProcessCacheEntry.ExecTime = time.Now()
	e.ProcessCacheEntry.PPid = uint32(ppid)
	e.ProcessCacheEntry.Pid = uint32(pid)
	e.ProcessCacheEntry.FileEvent.Inode = inode
	e.ProcessCacheEntry.CGroup.CGroupID = "FakeCgroupID"
	e.ProcessCacheEntry.CGroup.CGroupPathKey.Inode = 4242
	return e
}

func exit(event *model.Event) {
	event.Type = uint32(model.ExitEventType)
}

func newResolver() (*EBPFResolver, error) {
	timeResolver, err := ktime.NewResolver()
	if err != nil {
		return nil, err
	}

	cgroupsResolver, err := cgroup.NewResolver(nil, nil, nil)
	if err != nil {
		return nil, err
	}

	userGroupResolver, err := usergroup.NewResolver(cgroupsResolver)
	if err != nil {
		return nil, err
	}

	resolver, err := NewEBPFResolver(nil, &config.Config{}, &statsd.NoOpClient{}, nil, nil, nil, userGroupResolver, timeResolver, &path.NoOpResolver{}, nil, nil, NewResolverOpts())
	if err != nil {
		return nil, err
	}

	return resolver, nil
}

// assertChildrenConsistency verifies that ancestor chains are well-formed.
// ProcessCacheEntry no longer keeps reverse Children references; lineage is
// represented solely through Ancestor/Parent pointers.
func assertChildrenConsistency(t *testing.T, resolver *EBPFResolver) {
	t.Helper()

	for _, entry := range resolver.entryCache {
		seen := make(map[*model.ProcessCacheEntry]struct{})
		for pc := entry; pc != nil; pc = pc.Ancestor {
			if _, exists := seen[pc]; exists {
				assert.Failf(t, "cycle in process lineage", "entry %d has a cycle at pid %d", entry.Pid, pc.Pid)
				break
			}
			seen[pc] = struct{}{}

			if pc.Ancestor == nil {
				assert.Nil(t, pc.Parent, "entry %d has no Ancestor but Parent is set", pc.Pid)
				continue
			}
			assert.Same(t, &pc.Ancestor.Process, pc.Parent,
				"entry %d Parent should point to Ancestor %d Process", pc.Pid, pc.Ancestor.Pid)
		}
	}
}

func TestFork1st(t *testing.T) {

	resolver, err := newResolver()
	if err != nil {
		t.Fatal()
	}

	parent := newFakeForkEvent(0, 3, 123, resolver)
	child := newFakeForkEvent(3, 4, 123, resolver)

	// X(pid:3)
	resolver.AddForkEntry(parent, model.CGroupContext{}, nil)
	assert.Equal(t, parent.ProcessCacheEntry, resolver.entryCache[parent.ProcessCacheEntry.Pid])
	assert.Equal(t, 1, len(resolver.entryCache))
	assertChildrenConsistency(t, resolver)

	// X(pid:3)
	//    |
	// X(pid:4)
	resolver.AddForkEntry(child, model.CGroupContext{}, nil)
	assert.Equal(t, child.ProcessCacheEntry, resolver.entryCache[child.ProcessCacheEntry.Pid])
	assert.Equal(t, 2, len(resolver.entryCache))
	assert.Equal(t, parent.ProcessCacheEntry, child.ProcessCacheEntry.Ancestor)
	assertChildrenConsistency(t, resolver)

	// X(pid:3)
	exit(child)
	resolver.ApplyExitEntry(child, nil)
	resolver.DeleteEntry(child.ProcessCacheEntry.Pid, child.ResolveEventTime())

	assert.Nil(t, resolver.entryCache[child.ProcessCacheEntry.Pid])
	assert.Equal(t, 1, len(resolver.entryCache))
	assertChildrenConsistency(t, resolver)

	// nothing in the entryCache
	exit(parent)
	resolver.ApplyExitEntry(parent, nil)
	resolver.DeleteEntry(parent.ProcessCacheEntry.Pid, parent.ResolveEventTime())
	assert.Nil(t, resolver.entryCache[parent.ProcessCacheEntry.Pid])
	assert.Equal(t, 0, len(resolver.entryCache))
	assertChildrenConsistency(t, resolver)
}

func TestFork2nd(t *testing.T) {

	resolver, err := newResolver()
	if err != nil {
		t.Fatal()
	}

	parent := newFakeForkEvent(0, 3, 123, resolver)
	child := newFakeForkEvent(3, 4, 123, resolver)

	// X(pid:3)
	resolver.AddForkEntry(parent, model.CGroupContext{}, nil)
	assert.Equal(t, parent.ProcessCacheEntry, resolver.entryCache[parent.ProcessCacheEntry.Pid])
	assert.Equal(t, 1, len(resolver.entryCache))
	assertChildrenConsistency(t, resolver)

	// X(pid:3)
	//    |
	// X(pid:4)
	resolver.AddForkEntry(child, model.CGroupContext{}, nil)
	assert.Equal(t, child.ProcessCacheEntry, resolver.entryCache[child.ProcessCacheEntry.Pid])
	assert.Equal(t, 2, len(resolver.entryCache))
	assert.Equal(t, parent.ProcessCacheEntry, child.ProcessCacheEntry.Ancestor)
	assertChildrenConsistency(t, resolver)

	// [X(pid:3)]
	//    |
	// X(pid:4)
	// Note: we use DeleteEntry directly (skipping ApplyExitEntry) because this
	// test uses fake PIDs that may collide with real kernel threads. ApplyExitEntry
	// calls reparentOrphanChildren which reads /proc and would corrupt the cache.
	// Subreaper reparenting is tested separately in TestSubreaperReparenting.
	exit(parent)
	resolver.DeleteEntry(parent.ProcessContext.Pid, parent.ResolveEventTime())
	assert.Nil(t, resolver.entryCache[parent.ProcessCacheEntry.Pid])
	assert.Equal(t, 1, len(resolver.entryCache))
	assert.Equal(t, parent.ProcessCacheEntry, child.ProcessCacheEntry.Ancestor)
	assertChildrenConsistency(t, resolver)

	// nothing in the entryCache
	exit(child)
	resolver.ApplyExitEntry(child, nil)
	resolver.DeleteEntry(child.ProcessContext.Pid, child.ResolveEventTime())
	assert.Nil(t, resolver.entryCache[child.ProcessCacheEntry.Pid])
	assert.Equal(t, 0, len(resolver.entryCache))
	assertChildrenConsistency(t, resolver)
}

func TestForkExec(t *testing.T) {
	resolver, err := newResolver()
	if err != nil {
		t.Fatal()
	}

	parent := newFakeForkEvent(0, 3, 123, resolver)
	child := newFakeForkEvent(3, 4, 123, resolver)
	exec := newFakeExecEvent(3, 4, 456, resolver)

	// X(pid:3)
	resolver.AddForkEntry(parent, model.CGroupContext{}, nil)
	assert.Equal(t, parent.ProcessCacheEntry, resolver.entryCache[parent.ProcessCacheEntry.Pid])
	assert.Equal(t, 1, len(resolver.entryCache))
	assertChildrenConsistency(t, resolver)

	// X(pid:3)
	//    |
	// X(pid:4)
	resolver.AddForkEntry(child, model.CGroupContext{}, nil)
	assert.Equal(t, child.ProcessCacheEntry, resolver.entryCache[child.ProcessCacheEntry.Pid])
	assert.Equal(t, 2, len(resolver.entryCache))
	assert.Equal(t, parent.ProcessCacheEntry, child.ProcessCacheEntry.Ancestor)
	assertChildrenConsistency(t, resolver)

	// X(pid:3)
	//    |
	// X(pid:4) -- Y(pid:4)
	resolver.AddExecEntry(exec, model.CGroupContext{})
	assert.Equal(t, exec.ProcessCacheEntry, resolver.entryCache[exec.ProcessCacheEntry.Pid])
	assert.Equal(t, 2, len(resolver.entryCache))
	assert.Equal(t, child.ProcessCacheEntry, exec.ProcessCacheEntry.Ancestor)
	assert.Equal(t, parent.ProcessCacheEntry, exec.ProcessCacheEntry.Ancestor.Ancestor)
	assertChildrenConsistency(t, resolver)

	// [X(pid:3)]
	//    |
	// X(pid:4) -- Y(pid:4)
	exit(parent)
	resolver.DeleteEntry(parent.ProcessContext.Pid, parent.ResolveEventTime())
	assert.Nil(t, resolver.entryCache[parent.ProcessCacheEntry.Pid])
	assert.Equal(t, 1, len(resolver.entryCache))
	assert.Equal(t, child.ProcessCacheEntry, exec.ProcessCacheEntry.Ancestor)
	assert.Equal(t, parent.ProcessCacheEntry, exec.ProcessCacheEntry.Ancestor.Ancestor)
	assertChildrenConsistency(t, resolver)

	// nothing in the entryCache
	exit(child)
	resolver.ApplyExitEntry(child, nil)
	resolver.DeleteEntry(child.ProcessContext.Pid, child.ResolveEventTime())
	assert.Zero(t, len(resolver.entryCache))
	assertChildrenConsistency(t, resolver)
}

func TestPid1Reexec(t *testing.T) {
	resolver, err := newResolver()
	if err != nil {
		t.Fatal()
	}

	pid1 := newFakeForkEvent(0, 1, 123, resolver)
	before := newFakeForkEvent(1, 3, 123, resolver)
	reexec := newFakeExecEvent(0, 1, 456, resolver)
	after := newFakeForkEvent(1, 4, 456, resolver)

	// X(pid:1)
	//    |
	// X(pid:3)
	resolver.AddForkEntry(pid1, model.CGroupContext{}, nil)
	resolver.AddForkEntry(before, model.CGroupContext{}, nil)

	// X(pid:1) -- Y(pid:1)
	//    |           |
	// X(pid:3)    Y(pid:4)
	resolver.AddExecEntry(reexec, model.CGroupContext{})
	resolver.AddForkEntry(after, model.CGroupContext{}, nil)
	assert.Equal(t, pid1.ProcessCacheEntry, before.ProcessCacheEntry.Ancestor)
	assert.Equal(t, reexec.ProcessCacheEntry, after.ProcessCacheEntry.Ancestor)
	assertChildrenConsistency(t, resolver)

	for _, entry := range []*model.ProcessCacheEntry{before.ProcessCacheEntry, after.ProcessCacheEntry} {
		isValid, err := entry.HasValidLineage()
		assert.True(t, isValid, "pid %d", entry.Pid)
		assert.NoError(t, err, "pid %d", entry.Pid)
	}
}

func TestResolveFromProcfs(t *testing.T) {
	resolver, err := newResolver()
	if err != nil {
		t.Fatal()
	}
	resolver.procCacheMap = newFakeEBPMap()
	resolver.pidCacheMap = newFakeEBPMap()
	resolver.inodeFileMap = newFakeEBPMap()

	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	pid := cmd.Process.Pid

	t.Run("sanitize-inode", func(t *testing.T) {
		entry := resolver.resolveFromProcfs(uint32(pid), 222, 1, func(pce *model.ProcessCacheEntry, _ error) {
			assert.Equal(t, uint64(222), pce.FileEvent.Inode)
			assert.True(t, pce.IsParentMissing)
		})
		assert.NotNil(t, entry)
	})

	t.Run("mismatch-same-cached-binary-does-not-fabricate-exec", func(t *testing.T) {
		r, err := newResolver()
		require.NoError(t, err)
		r.procCacheMap = newFakeEBPMap()
		r.pidCacheMap = newFakeEBPMap()
		r.inodeFileMap = newFakeEBPMap()

		stat, err := utils.UnixStat(utils.ProcExePath(uint32(pid)))
		require.NoError(t, err)

		parentPID := uint32(os.Getpid())
		parent := r.NewProcessCacheEntry(model.PIDContext{Pid: parentPID, Tid: parentPID})
		parent.FileEvent.PathnameStr = "/usr/bin/parent"
		parent.FileEvent.Inode = stat.Ino + 100
		parent.SetAsExec()
		r.entryCache[parentPID] = parent

		// Populate entryCache[pid] with the running process's actual executable image.
		cached := r.resolveFromProcfs(uint32(pid), stat.Ino, 1, nil)
		require.NotNil(t, cached)
		cached.Source = model.ProcessCacheEntryFromEvent
		cached.CGroup.CGroupID = "test-cgroup"
		cached.ContainerContext.ContainerID = containerutils.ContainerID("test-container")
		cached.IsExec = true
		cached.IsExecExec = false
		require.Same(t, parent, cached.Ancestor)

		cbCalled := false
		mismatchedInode := stat.Ino + 1
		got := r.resolveFromProcfs(uint32(pid), mismatchedInode, 1, func(*model.ProcessCacheEntry, error) {
			cbCalled = true
		})
		require.NotNil(t, got)

		// Must not emit a synthetic related exec event or overwrite the valid cached entry.
		assert.False(t, cbCalled)
		assert.Same(t, cached, r.entryCache[uint32(pid)])
		assert.Equal(t, stat.Ino, cached.FileEvent.Inode)
		assert.False(t, cached.IsParentMissing)
		assert.False(t, cached.IsProcfsInodeMismatched)

		// Returned transient entry is sanitized and attached to cached's ancestor (not cached itself).
		assert.Equal(t, mismatchedInode, got.FileEvent.Inode)
		assert.True(t, got.IsParentMissing)
		assert.True(t, got.IsProcfsInodeMismatched)
		assert.False(t, got.ProcfsReadTime.IsZero())
		assert.Equal(t, uint64(model.ProcessCacheEntryFromProcFS), got.Source)
		assert.Same(t, parent, got.Ancestor)
		require.NotNil(t, got.Parent)
		assert.Equal(t, parentPID, got.Parent.Pid)
		assert.True(t, got.IsExec)
		assert.False(t, got.IsExecExec)
		assert.Equal(t, cached.CGroup, got.CGroup)
		assert.Equal(t, cached.ContainerContext, got.ContainerContext)
		assert.Equal(t, int64(1), r.inodeErrStats[inodeErrTagProcfsMismatch].Load())
		assertChildrenConsistency(t, r)
	})

	t.Run("mismatch-different-cached-binary-still-updates-cache", func(t *testing.T) {
		r, err := newResolver()
		require.NoError(t, err)
		r.procCacheMap = newFakeEBPMap()
		r.pidCacheMap = newFakeEBPMap()
		r.inodeFileMap = newFakeEBPMap()

		stat, err := utils.UnixStat(utils.ProcExePath(uint32(pid)))
		require.NoError(t, err)

		parentPID := uint32(os.Getpid())
		parent := r.NewProcessCacheEntry(model.PIDContext{Pid: parentPID, Tid: parentPID})
		parent.FileEvent.PathnameStr = "/usr/bin/parent"
		parent.FileEvent.Inode = stat.Ino + 100
		r.entryCache[parentPID] = parent

		// Cached entry represents an earlier, different binary for the same PID.
		prev := r.NewProcessCacheEntry(model.PIDContext{Pid: uint32(pid), Tid: uint32(pid)})
		prev.PPid = parentPID
		prev.FileEvent.PathnameStr = "/bin/sh"
		prev.FileEvent.Inode = stat.Ino + 200
		prev.SetExecParent(parent)
		r.entryCache[uint32(pid)] = prev

		cbCalled := false
		mismatchedInode := stat.Ino + 1
		got := r.resolveFromProcfs(uint32(pid), mismatchedInode, 1, func(pce *model.ProcessCacheEntry, _ error) {
			cbCalled = true
			assert.Equal(t, mismatchedInode, pce.FileEvent.Inode)
			assert.True(t, pce.IsParentMissing)
			assert.True(t, pce.IsProcfsInodeMismatched)
		})
		require.NotNil(t, got)
		assert.True(t, cbCalled)
		assert.Same(t, got, r.entryCache[uint32(pid)])
		assert.Same(t, prev, got.Ancestor)
		assertChildrenConsistency(t, r)
	})

	t.Run("mismatch-same-cached-binary-reconciles-ppid-with-ancestor", func(t *testing.T) {
		r, err := newResolver()
		require.NoError(t, err)
		r.procCacheMap = newFakeEBPMap()
		r.pidCacheMap = newFakeEBPMap()
		r.inodeFileMap = newFakeEBPMap()

		stat, err := utils.UnixStat(utils.ProcExePath(uint32(pid)))
		require.NoError(t, err)

		liveParentPID := uint32(os.Getpid())
		liveParent := r.NewProcessCacheEntry(model.PIDContext{Pid: liveParentPID, Tid: liveParentPID})
		liveParent.FileEvent.PathnameStr = "/usr/bin/live-parent"
		liveParent.FileEvent.Inode = stat.Ino + 100
		liveParent.SetAsExec()
		r.entryCache[liveParentPID] = liveParent

		staleParentPID := liveParentPID + 1000
		staleParent := r.NewProcessCacheEntry(model.PIDContext{Pid: staleParentPID, Tid: staleParentPID})
		staleParent.FileEvent.PathnameStr = "/usr/bin/stale-parent"
		staleParent.FileEvent.Inode = stat.Ino + 200
		staleParent.SetAsExec()
		r.entryCache[staleParentPID] = staleParent

		// Cached entry still points to staleParent while /proc already reports liveParentPID.
		cached := r.resolveFromProcfs(uint32(pid), stat.Ino, 1, nil)
		require.NotNil(t, cached)
		cached.Source = model.ProcessCacheEntryFromEvent
		cached.PPid = staleParentPID
		cached.SetExecParent(staleParent)
		cached.IsExecExec = false

		got := r.resolveFromProcfs(uint32(pid), stat.Ino+1, 1, nil)
		require.NotNil(t, got)
		assert.Same(t, staleParent, got.Ancestor)
		assert.Equal(t, staleParentPID, got.PPid)

		// Because got.PPid matches staleParentPID, TryReparentFromKernelPPid with liveParentPID triggers.
		r.TryReparentFromKernelPPid(got, liveParentPID, nil)
		assert.Same(t, liveParent, got.Ancestor)
		assert.Equal(t, liveParentPID, got.PPid)
		assertChildrenConsistency(t, r)
	})

	t.Run("mismatch-same-cached-binary-reparent-syncs-cached-exec-chain-head", func(t *testing.T) {
		r, err := newResolver()
		require.NoError(t, err)
		r.procCacheMap = newFakeEBPMap()
		r.pidCacheMap = newFakeEBPMap()
		r.inodeFileMap = newFakeEBPMap()

		stat, err := utils.UnixStat(utils.ProcExePath(uint32(pid)))
		require.NoError(t, err)

		liveParentPID := uint32(os.Getpid())
		liveParent := r.NewProcessCacheEntry(model.PIDContext{Pid: liveParentPID, Tid: liveParentPID})
		liveParent.FileEvent.PathnameStr = "/usr/bin/live-parent"
		liveParent.FileEvent.Inode = stat.Ino + 100
		liveParent.SetAsExec()
		r.entryCache[liveParentPID] = liveParent

		staleParentPID := liveParentPID + 1000
		staleParent := r.NewProcessCacheEntry(model.PIDContext{Pid: staleParentPID, Tid: staleParentPID})
		staleParent.FileEvent.PathnameStr = "/usr/bin/stale-parent"
		staleParent.FileEvent.Inode = stat.Ino + 200
		staleParent.SetAsExec()
		r.entryCache[staleParentPID] = staleParent

		// Build a same-PID exec-exec chain: staleParent -> sh (pid) -> cached (pid, entryCache[pid]).
		shEntry := r.NewProcessCacheEntry(model.PIDContext{Pid: uint32(pid), Tid: uint32(pid)})
		shEntry.PPid = staleParentPID
		shEntry.FileEvent.PathnameStr = "/bin/sh"
		shEntry.FileEvent.Inode = stat.Ino + 300
		shEntry.SetExecParent(staleParent)
		shEntry.IsExecExec = false

		cached := r.resolveFromProcfs(uint32(pid), stat.Ino, 1, nil)
		require.NotNil(t, cached)
		cached.Source = model.ProcessCacheEntryFromEvent
		cached.PPid = staleParentPID
		shEntry.Exec(cached)
		require.Same(t, shEntry, cached.Ancestor)
		require.Same(t, cached, r.entryCache[uint32(pid)])

		// Stale-inode lookup returns a transient entry sharing shEntry as its Ancestor.
		got := r.resolveFromProcfs(uint32(pid), stat.Ino+1, 1, nil)
		require.NotNil(t, got)
		require.Same(t, shEntry, got.Ancestor)
		require.Same(t, cached, r.entryCache[uint32(pid)])
		assert.Equal(t, staleParentPID, got.PPid)

		var preReparentSeen []*model.ProcessCacheEntry
		r.SetPreReparentCb(func(e *model.ProcessCacheEntry) {
			// Must fire before shEntry is detached from staleParent.
			assert.Same(t, staleParent, shEntry.Ancestor)
			preReparentSeen = append(preReparentSeen, e)
		})

		r.TryReparentFromKernelPPid(got, liveParentPID, nil)

		assert.Same(t, liveParent, shEntry.Ancestor)
		assert.Equal(t, liveParentPID, shEntry.PPid)
		assert.Equal(t, liveParentPID, got.PPid)
		assert.Equal(t, liveParentPID, cached.PPid)
		assert.Contains(t, preReparentSeen, got)
		assert.Contains(t, preReparentSeen, cached)
		assertChildrenConsistency(t, r)
	})
}

func TestResolveFromKernelMapsUsesEventPPid(t *testing.T) {
	resolver, err := newResolver()
	require.NoError(t, err)

	resolver.procCacheMap = newFakeEBPMap()
	resolver.pidCacheMap = newFakeEBPMap()

	const (
		parentPID = uint32(5_000_000)
		childPID  = uint32(5_000_001)
		inode     = uint64(123)
	)

	parent := resolver.NewProcessCacheEntry(model.PIDContext{Pid: parentPID, Tid: parentPID})
	parent.FileEvent.Inode = inode
	resolver.entryCache[parentPID] = parent

	kernelEntry := resolver.NewProcessCacheEntry(model.PIDContext{Pid: childPID, Tid: childPID})
	kernelEntry.FileEvent.Inode = inode
	bootTime := resolver.timeResolver.GetBootTime()
	kernelEntry.ForkTime = bootTime
	kernelEntry.ExecTime = bootTime
	kernelEntry.ExitTime = bootTime

	procCache := make([]byte, model.ProcCacheEntrySize)
	_, err = kernelEntry.Process.MarshalProcCache(procCache, bootTime)
	require.NoError(t, err)

	pidCache := make([]byte, model.PidCacheEntrySize)
	_, err = kernelEntry.Process.MarshalPidCache(pidCache, bootTime)
	require.NoError(t, err)
	require.NoError(t, resolver.procCacheMap.Put(kernelEntry.Cookie, procCache))
	require.NoError(t, resolver.pidCacheMap.Put(childPID, pidCache))

	entry := resolver.ResolveFromKernelMaps(childPID, childPID, parentPID, inode, nil)
	require.NotNil(t, entry)
	assert.Equal(t, parentPID, entry.PPid)
	assert.Same(t, parent, entry.Ancestor)
	assert.False(t, entry.IsParentMissing)
}

type testMountResolver struct {
	mount.NoOpResolver
	pidMntNs map[uint32]uint32
}

func (m *testMountResolver) SetPidMntNs(pid uint32, ns uint32) {
	if m.pidMntNs != nil {
		m.pidMntNs[pid] = ns
	}
}

type testPathResolver struct {
	path.NoOpResolver
	resolveFullFilePath func(e *model.FileFields, pidCtx *model.PIDContext) (string, string, model.MountSource, model.MountOrigin, error)
	resolveBasename     func(e *model.FileFields) string
}

func (r *testPathResolver) ResolveFullFilePath(e *model.FileFields, pidCtx *model.PIDContext) (string, string, model.MountSource, model.MountOrigin, error) {
	if r.resolveFullFilePath != nil {
		return r.resolveFullFilePath(e, pidCtx)
	}
	return r.NoOpResolver.ResolveFullFilePath(e, pidCtx)
}

func (r *testPathResolver) ResolveBasename(e *model.FileFields) string {
	if r.resolveBasename != nil {
		return r.resolveBasename(e)
	}
	return r.NoOpResolver.ResolveBasename(e)
}

func TestOrphanExec(t *testing.T) {
	resolver, err := newResolver()
	if err != nil {
		t.Fatal()
	}
	mountRes := &testMountResolver{pidMntNs: make(map[uint32]uint32)}
	resolver.mountResolver = mountRes
	var mntNsObservedDuringResolve uint32
	resolver.pathResolver = &testPathResolver{
		resolveFullFilePath: func(e *model.FileFields, pidCtx *model.PIDContext) (string, string, model.MountSource, model.MountOrigin, error) {
			mntNsObservedDuringResolve = mountRes.pidMntNs[pidCtx.Pid]
			if e.Inode == 456 {
				return "/usr/bin/execed", "", model.MountSourceMountID, model.MountOriginEvent, nil
			}
			return "/usr/bin/orphan", "", model.MountSourceMountID, model.MountOriginEvent, nil
		},
	}

	parent := newFakeForkEvent(0, 3, 123, resolver)
	parent.ProcessCacheEntry.FileEvent.MountID = 1
	parent.ProcessCacheEntry.MntNS = 4026531840
	child := newFakeForkEvent(3, 4, 123, resolver)
	child.ProcessCacheEntry.FileEvent.MountID = 1
	exec := newFakeExecEvent(3, 4, 456, resolver)
	exec.ProcessCacheEntry.FileEvent.MountID = 1

	// X(pid:3)
	resolver.AddForkEntry(parent, model.CGroupContext{}, nil)
	assert.Equal(t, uint32(4026531840), mntNsObservedDuringResolve)
	assert.Equal(t, parent.ProcessCacheEntry, resolver.entryCache[parent.ProcessCacheEntry.Pid])
	assert.True(t, parent.ProcessCacheEntry.FileEvent.IsPathnameStrResolved)
	assert.True(t, parent.ProcessCacheEntry.FileEvent.IsBasenameStrResolved)
	assert.Equal(t, "/usr/bin/orphan", parent.ProcessCacheEntry.FileEvent.PathnameStr)
	assert.Equal(t, "orphan", parent.ProcessCacheEntry.FileEvent.BasenameStr)
	assert.Equal(t, 1, len(resolver.entryCache))
	assertChildrenConsistency(t, resolver)

	// X(pid:3)
	//    |
	// X(pid:4)
	resolver.AddForkEntry(child, model.CGroupContext{}, nil)
	assert.Equal(t, child.ProcessCacheEntry, resolver.entryCache[child.ProcessCacheEntry.Pid])
	assert.Equal(t, "/usr/bin/orphan", child.ProcessCacheEntry.FileEvent.PathnameStr)
	assert.Equal(t, "orphan", child.ProcessCacheEntry.FileEvent.BasenameStr)
	assert.Equal(t, 2, len(resolver.entryCache))
	assert.Equal(t, parent.ProcessCacheEntry, child.ProcessCacheEntry.Ancestor)
	assertChildrenConsistency(t, resolver)

	// [X(pid:3)]
	//    |
	//  X(pid:4)
	exit(parent)
	resolver.DeleteEntry(parent.ProcessContext.Pid, parent.ResolveEventTime())
	assert.Nil(t, resolver.entryCache[parent.ProcessCacheEntry.Pid])
	assert.Equal(t, 1, len(resolver.entryCache))
	assert.Equal(t, parent.ProcessCacheEntry, child.ProcessCacheEntry.Ancestor)
	assertChildrenConsistency(t, resolver)

	// [X(pid:3)]
	//    |
	//  X(pid:4) --> Y(pid:4)
	resolver.AddExecEntry(exec, model.CGroupContext{})
	assert.Equal(t, exec.ProcessCacheEntry, resolver.entryCache[exec.ProcessCacheEntry.Pid])
	assert.Equal(t, "/usr/bin/execed", exec.ProcessCacheEntry.FileEvent.PathnameStr)
	assert.Equal(t, "execed", exec.ProcessCacheEntry.FileEvent.BasenameStr)
	assert.Equal(t, 1, len(resolver.entryCache))
	assert.Equal(t, child.ProcessCacheEntry, exec.ProcessCacheEntry.Ancestor)
	assert.Equal(t, parent.ProcessCacheEntry, exec.ProcessCacheEntry.Ancestor.Ancestor)
	assertChildrenConsistency(t, resolver)

	// nothing in the entryCache
	exit(exec)
	resolver.ApplyExitEntry(exec, nil)
	resolver.DeleteEntry(exec.ProcessCacheEntry.Pid, time.Now())
	assert.Zero(t, len(resolver.entryCache))
	assertChildrenConsistency(t, resolver)

	t.Run("failure-preserves-retry-and-basename", func(t *testing.T) {
		failFullPath := true
		resolver.pathResolver = &testPathResolver{
			resolveFullFilePath: func(_ *model.FileFields, _ *model.PIDContext) (string, string, model.MountSource, model.MountOrigin, error) {
				if failFullPath {
					return "", "", model.MountSourceUnknown, model.MountOriginUnknown, errors.New("parent dentry missing")
				}
				return "/usr/bin/orphan-leaf", "", model.MountSourceMountID, model.MountOriginEvent, nil
			},
			resolveBasename: func(_ *model.FileFields) string {
				return "orphan-leaf"
			},
		}

		orphan := newFakeForkEvent(99, 10, 789, resolver)
		orphan.ProcessCacheEntry.FileEvent.MountID = 1
		resolver.AddForkEntry(orphan, model.CGroupContext{}, nil)
		fe := &orphan.ProcessCacheEntry.FileEvent
		assert.False(t, fe.IsPathnameStrResolved)
		assert.False(t, fe.IsBasenameStrResolved)
		assert.Empty(t, fe.PathnameStr)
		assert.Empty(t, fe.BasenameStr)
		assert.Nil(t, fe.PathResolutionError)

		// Exercise the same !IsBasenameStrResolved && len(BasenameStr) == 0 guard used by EBPFFieldHandlers.ResolveFileBasename
		if !fe.IsBasenameStrResolved && len(fe.BasenameStr) == 0 {
			fe.SetBasenameStr(resolver.pathResolver.ResolveBasename(&fe.FileFields))
		}
		assert.True(t, fe.IsBasenameStrResolved)
		assert.Equal(t, "orphan-leaf", fe.BasenameStr)
		assert.False(t, fe.IsPathnameStrResolved)

		// Exercise the same !IsPathnameStrResolved && len(PathnameStr) == 0 guard used by EBPFFieldHandlers.ResolveFilePath
		failFullPath = false
		if !fe.IsPathnameStrResolved && len(fe.PathnameStr) == 0 {
			resolvedPath, err := resolver.setProcessPath(fe, orphan.ProcessCacheEntry)
			require.NoError(t, err)
			assert.Equal(t, "/usr/bin/orphan-leaf", resolvedPath)
		}
		assert.True(t, fe.IsPathnameStrResolved)
		assert.Equal(t, "/usr/bin/orphan-leaf", fe.PathnameStr)
		assert.Equal(t, "orphan-leaf", fe.BasenameStr)
	})
}

func TestForkExecExec(t *testing.T) {
	resolver, err := newResolver()
	if err != nil {
		t.Fatal()
	}

	parent := newFakeForkEvent(0, 3, 123, resolver)
	child := newFakeForkEvent(3, 4, 123, resolver)
	exec1 := newFakeExecEvent(3, 4, 456, resolver)
	exec2 := newFakeExecEvent(3, 4, 789, resolver)

	// X(pid:3)
	resolver.AddForkEntry(parent, model.CGroupContext{}, nil)
	assert.Equal(t, parent.ProcessCacheEntry, resolver.entryCache[parent.ProcessCacheEntry.Pid])
	assert.Equal(t, 1, len(resolver.entryCache))
	assertChildrenConsistency(t, resolver)

	// X(pid:3)
	//    |
	// X(pid:4)
	resolver.AddForkEntry(child, model.CGroupContext{}, nil)
	assert.Equal(t, child.ProcessCacheEntry, resolver.entryCache[child.ProcessCacheEntry.Pid])
	assert.Equal(t, 2, len(resolver.entryCache))
	assert.Equal(t, parent.ProcessCacheEntry, child.ProcessCacheEntry.Ancestor)
	assertChildrenConsistency(t, resolver)

	// [X(pid:3)]
	//    |
	//  X(pid:4)
	exit(parent)
	resolver.DeleteEntry(parent.ProcessContext.Pid, parent.ResolveEventTime())
	assert.Nil(t, resolver.entryCache[parent.ProcessCacheEntry.Pid])
	assert.Equal(t, 1, len(resolver.entryCache))
	assert.Equal(t, parent.ProcessCacheEntry, child.ProcessCacheEntry.Ancestor)
	assertChildrenConsistency(t, resolver)

	// [X(pid:3)]
	//    |
	// X(pid:4) -- Y(pid:4)
	resolver.AddExecEntry(exec1, model.CGroupContext{})
	assert.Equal(t, exec1.ProcessCacheEntry, resolver.entryCache[exec1.ProcessCacheEntry.Pid])
	assert.Equal(t, 1, len(resolver.entryCache))
	assert.Equal(t, child.ProcessCacheEntry, exec1.ProcessCacheEntry.Ancestor)
	assert.Equal(t, parent.ProcessCacheEntry, exec1.ProcessCacheEntry.Ancestor.Ancestor)
	assertChildrenConsistency(t, resolver)

	// [X(pid:3)]
	//    |
	//  X(pid:4) -- Y(pid:4) -- Z(pid:4)
	resolver.AddExecEntry(exec2, model.CGroupContext{})
	assert.Equal(t, exec2.ProcessCacheEntry, resolver.entryCache[exec2.ProcessCacheEntry.Pid])
	assert.Equal(t, 1, len(resolver.entryCache))
	assert.Equal(t, exec1.ProcessCacheEntry, exec2.ProcessCacheEntry.Ancestor)
	assert.Equal(t, child.ProcessCacheEntry, exec2.ProcessCacheEntry.Ancestor.Ancestor)
	assert.Equal(t, parent.ProcessCacheEntry, exec2.ProcessCacheEntry.Ancestor.Ancestor.Ancestor)
	assertChildrenConsistency(t, resolver)

	// nothing in the entryCache in the entryCache
	exit(exec2)
	resolver.ApplyExitEntry(exec2, nil)
	resolver.DeleteEntry(exec1.ProcessCacheEntry.Pid, time.Now())
	assert.Zero(t, len(resolver.entryCache))
	assertChildrenConsistency(t, resolver)
}

func TestForkReuse(t *testing.T) {
	resolver, err := newResolver()
	if err != nil {
		t.Fatal()
	}

	parent1 := newFakeForkEvent(0, 3, 123, resolver)
	child1 := newFakeForkEvent(3, 4, 123, resolver)
	exec1 := newFakeExecEvent(3, 4, 456, resolver)
	parent2 := newFakeForkEvent(0, 3, 123, resolver)
	child2 := newFakeForkEvent(3, 5, 123, resolver)

	// X(pid:3)
	resolver.AddForkEntry(parent1, model.CGroupContext{}, nil)
	assert.Equal(t, parent1.ProcessCacheEntry, resolver.entryCache[parent1.ProcessCacheEntry.Pid])
	assert.Equal(t, 1, len(resolver.entryCache))
	assertChildrenConsistency(t, resolver)

	// X(pid:3)
	//    |
	// X(pid:4)
	resolver.AddForkEntry(child1, model.CGroupContext{}, nil)
	assert.Equal(t, child1.ProcessCacheEntry, resolver.entryCache[child1.ProcessCacheEntry.Pid])
	assert.Equal(t, 2, len(resolver.entryCache))
	assert.Equal(t, parent1.ProcessCacheEntry, child1.ProcessCacheEntry.Ancestor)
	assertChildrenConsistency(t, resolver)

	// [X(pid:3)]
	//    |
	//  X(pid:4)
	exit(parent1)
	resolver.DeleteEntry(parent1.ProcessContext.Pid, parent1.ResolveEventTime())
	assert.Nil(t, resolver.entryCache[parent1.ProcessCacheEntry.Pid])
	assert.Equal(t, 1, len(resolver.entryCache))
	assert.Equal(t, parent1.ProcessCacheEntry, child1.ProcessCacheEntry.Ancestor)
	assertChildrenConsistency(t, resolver)

	// [X(pid:3)]
	//    |
	// X(pid:4) -- Y(pid:4)
	resolver.AddExecEntry(exec1, model.CGroupContext{})
	assert.Equal(t, exec1.ProcessCacheEntry, resolver.entryCache[exec1.ProcessCacheEntry.Pid])
	assert.Equal(t, 1, len(resolver.entryCache))
	assert.Equal(t, child1.ProcessCacheEntry, exec1.ProcessCacheEntry.Ancestor)
	assert.Equal(t, parent1.ProcessCacheEntry, exec1.ProcessCacheEntry.Ancestor.Ancestor)
	assertChildrenConsistency(t, resolver)

	// [X(pid:3)]
	//    |
	//  X(pid:4) -- Y(pid:4)
	//
	// Z(pid:3)
	resolver.AddForkEntry(parent2, model.CGroupContext{}, nil)
	assert.Equal(t, parent2.ProcessCacheEntry, resolver.entryCache[parent2.ProcessCacheEntry.Pid])
	assert.Equal(t, 2, len(resolver.entryCache))
	assertChildrenConsistency(t, resolver)

	// [X(pid:3)]
	//    |
	//  X(pid:4) -- Y(pid:4)
	//
	// Z(pid:3)
	//    |
	// T(pid:5)
	resolver.AddForkEntry(child2, model.CGroupContext{}, nil)
	assert.Equal(t, child2.ProcessCacheEntry, resolver.entryCache[child2.ProcessCacheEntry.Pid])
	assert.Equal(t, 3, len(resolver.entryCache))
	assert.Equal(t, parent2.ProcessCacheEntry, child2.ProcessCacheEntry.Ancestor)
	assertChildrenConsistency(t, resolver)

	// Z(pid:3)
	//    |
	// T(pid:5)
	exit(exec1)
	resolver.ApplyExitEntry(exec1, nil)
	resolver.DeleteEntry(exec1.ProcessContext.Pid, exec1.ResolveEventTime())
	assert.Nil(t, resolver.entryCache[exec1.ProcessCacheEntry.Pid])
	assert.Equal(t, 2, len(resolver.entryCache))
	assertChildrenConsistency(t, resolver)

	// [Z(pid:3)]
	//    |
	// T(pid:5)
	exit(parent2)
	resolver.DeleteEntry(parent2.ProcessContext.Pid, parent2.ResolveEventTime())
	assert.Nil(t, resolver.entryCache[parent2.ProcessCacheEntry.Pid])
	assert.Equal(t, 1, len(resolver.entryCache))
	assert.Equal(t, parent2.ProcessCacheEntry, child2.ProcessCacheEntry.Ancestor)
	assertChildrenConsistency(t, resolver)

	// nothing in the entryCache
	exit(child2)
	resolver.ApplyExitEntry(child2, nil)
	resolver.DeleteEntry(child2.ProcessCacheEntry.Pid, child2.ResolveEventTime())
	assert.Zero(t, len(resolver.entryCache))
	assertChildrenConsistency(t, resolver)
}

func TestForkForkExec(t *testing.T) {
	resolver, err := newResolver()
	if err != nil {
		t.Fatal()
	}

	parent := newFakeForkEvent(0, 3, 123, resolver)
	child := newFakeForkEvent(3, 4, 123, resolver)
	grandChild := newFakeForkEvent(4, 5, 123, resolver)
	childExec := newFakeExecEvent(3, 4, 456, resolver)

	// X(pid:3)
	resolver.AddForkEntry(parent, model.CGroupContext{}, nil)
	assert.Equal(t, parent.ProcessCacheEntry, resolver.entryCache[parent.ProcessCacheEntry.Pid])
	assert.Equal(t, 1, len(resolver.entryCache))
	assertChildrenConsistency(t, resolver)

	// X(pid:3)
	//    |
	// X(pid:4)
	resolver.AddForkEntry(child, model.CGroupContext{}, nil)
	assert.Equal(t, child.ProcessCacheEntry, resolver.entryCache[child.ProcessCacheEntry.Pid])
	assert.Equal(t, 2, len(resolver.entryCache))
	assert.Equal(t, parent.ProcessCacheEntry, child.ProcessCacheEntry.Ancestor)
	assertChildrenConsistency(t, resolver)

	// X(pid:3)
	//    |
	// X(pid:4)
	//    |
	// X(pid:5)
	resolver.AddForkEntry(grandChild, model.CGroupContext{}, nil)
	assert.Equal(t, grandChild.ProcessCacheEntry, resolver.entryCache[grandChild.ProcessCacheEntry.Pid])
	assert.Equal(t, 3, len(resolver.entryCache))
	assert.Equal(t, child.ProcessCacheEntry, grandChild.ProcessCacheEntry.Ancestor)
	assert.Equal(t, parent.ProcessCacheEntry, grandChild.ProcessCacheEntry.Ancestor.Ancestor)
	assertChildrenConsistency(t, resolver)

	// X(pid:3)
	//    |
	// X(pid:4) -- Y(pid:4)
	//    |
	// X(pid:5)
	resolver.AddExecEntry(childExec, model.CGroupContext{})
	assert.Equal(t, childExec.ProcessCacheEntry, resolver.entryCache[childExec.ProcessCacheEntry.Pid])
	assert.Equal(t, 3, len(resolver.entryCache))
	assert.Equal(t, child.ProcessCacheEntry, childExec.ProcessCacheEntry.Ancestor)
	assert.Equal(t, parent.ProcessCacheEntry, childExec.ProcessCacheEntry.Ancestor.Ancestor)
	assert.Equal(t, child.ProcessCacheEntry, grandChild.ProcessCacheEntry.Ancestor)
	assert.Equal(t, parent.ProcessCacheEntry, grandChild.ProcessCacheEntry.Ancestor.Ancestor)
	assertChildrenConsistency(t, resolver)

	// [parent]
	//     \ [child] -> childExec
	//          \ grandChild

	// [X(pid:3)]
	//    |
	// X(pid:4) -- Y(pid:4)
	//    |
	// X(pid:5)
	exit(parent)
	resolver.DeleteEntry(parent.ProcessContext.Pid, parent.ResolveEventTime())
	assert.Nil(t, resolver.entryCache[parent.ProcessCacheEntry.Pid])
	assert.Equal(t, 2, len(resolver.entryCache))
	assertChildrenConsistency(t, resolver)

	// [X(pid:3)]
	//    |
	// X(pid:4)
	//    |
	// X(pid:5)
	exit(childExec)
	resolver.DeleteEntry(childExec.ProcessContext.Pid, childExec.ResolveEventTime())
	assert.Nil(t, resolver.entryCache[childExec.ProcessCacheEntry.Pid])
	assert.Equal(t, 1, len(resolver.entryCache))
	assertChildrenConsistency(t, resolver)

	// nothing in the entryCache
	exit(grandChild)
	resolver.ApplyExitEntry(grandChild, nil)
	resolver.DeleteEntry(grandChild.ProcessContext.Pid, grandChild.ResolveEventTime())
	assert.Zero(t, len(resolver.entryCache))
	assertChildrenConsistency(t, resolver)
}

func TestExecBomb(t *testing.T) {

	resolver, err := newResolver()
	if err != nil {
		t.Fatal()
	}

	parent := newFakeForkEvent(0, 3, 123, resolver)
	child := newFakeForkEvent(3, 4, 123, resolver)
	exec1 := newFakeExecEvent(3, 4, 456, resolver)
	exec2 := newFakeExecEvent(3, 4, 456, resolver)

	// X(pid:3)
	resolver.AddForkEntry(parent, model.CGroupContext{}, nil)
	assert.Equal(t, parent.ProcessCacheEntry, resolver.entryCache[parent.ProcessCacheEntry.Pid])
	assert.Equal(t, 1, len(resolver.entryCache))
	assertChildrenConsistency(t, resolver)

	// X(pid:3)
	//    |
	// X(pid:4)
	resolver.AddForkEntry(child, model.CGroupContext{}, nil)
	assert.Equal(t, child.ProcessCacheEntry, resolver.entryCache[child.ProcessCacheEntry.Pid])
	assert.Equal(t, 2, len(resolver.entryCache))
	assert.Equal(t, parent.ProcessCacheEntry, child.ProcessCacheEntry.Ancestor)
	assertChildrenConsistency(t, resolver)

	// [X(pid:3)]
	//    |
	// X(pid:4)
	exit(parent)
	resolver.DeleteEntry(parent.ProcessContext.Pid, parent.ResolveEventTime())
	assert.Nil(t, resolver.entryCache[parent.ProcessCacheEntry.Pid])
	assert.Equal(t, 1, len(resolver.entryCache))
	assert.Equal(t, parent.ProcessCacheEntry, child.ProcessCacheEntry.Ancestor)
	assertChildrenConsistency(t, resolver)

	// [X(pid:3)]
	//    |
	// X(pid:4) -- Y(pid:4)
	resolver.AddExecEntry(exec1, model.CGroupContext{})
	assert.Equal(t, exec1.ProcessCacheEntry, resolver.entryCache[exec1.ProcessCacheEntry.Pid])
	assert.Equal(t, 1, len(resolver.entryCache))
	assert.Equal(t, child.ProcessCacheEntry, exec1.ProcessCacheEntry.Ancestor)
	assert.Equal(t, parent.ProcessCacheEntry, exec1.ProcessCacheEntry.Ancestor.Ancestor)
	assertChildrenConsistency(t, resolver)

	// [X(pid:3)]
	//    |
	// X(pid:4) -- Y(pid:4) -- Y(pid:4)
	exec2Pid := exec2.ProcessCacheEntry.Pid

	resolver.AddExecEntry(exec2, model.CGroupContext{})
	assert.Equal(t, exec1.ProcessCacheEntry, resolver.entryCache[exec2Pid])
	assert.Equal(t, 1, len(resolver.entryCache))
	assertChildrenConsistency(t, resolver)

	// nothing in the entryCache
	exit(exec1)
	resolver.ApplyExitEntry(exec1, nil)
	resolver.DeleteEntry(exec1.ProcessContext.Pid, exec1.ResolveEventTime())
	assert.Zero(t, len(resolver.entryCache))
	assertChildrenConsistency(t, resolver)
}

func TestExecLostFork(t *testing.T) {

	resolver, err := newResolver()
	if err != nil {
		t.Fatal()
	}

	parent := newFakeForkEvent(0, 3, 123, resolver)
	parent.ProcessCacheEntry.FileEvent.BasenameStr = "agent"
	child := newFakeForkEvent(3, 4, 123, resolver)
	child.PIDContext.ExecInode = 123 // ExecInode == Inode Parent
	child1 := newFakeForkEvent(4, 5, 123, resolver)
	child1.ProcessCacheEntry.FileEvent.BasenameStr = "sh"
	child1.PIDContext.ExecInode = 456 // ExecInode != Inode parent

	// X(pid:3)
	resolver.AddForkEntry(parent, model.CGroupContext{}, nil)
	assert.Equal(t, parent.ProcessCacheEntry, resolver.entryCache[parent.ProcessCacheEntry.Pid])
	assert.Equal(t, 1, len(resolver.entryCache))
	assertChildrenConsistency(t, resolver)

	// X(pid:3)
	//    |
	// X(pid:4)
	resolver.AddForkEntry(child, model.CGroupContext{}, nil)
	assert.Equal(t, child.ProcessCacheEntry, resolver.entryCache[child.ProcessCacheEntry.Pid])
	assert.Equal(t, 2, len(resolver.entryCache))
	assert.Equal(t, parent.ProcessCacheEntry, child.ProcessCacheEntry.Ancestor)
	assert.Equal(t, "agent", child.ProcessCacheEntry.FileEvent.BasenameStr)
	assert.False(t, child.ProcessCacheEntry.IsParentMissing)
	assertChildrenConsistency(t, resolver)

	// X(pid:3)
	//    |
	// X(pid:4)
	//   {|}
	// X(pid:5)
	resolver.AddForkEntry(child1, model.CGroupContext{}, nil)
	assert.Equal(t, "agent", child1.ProcessCacheEntry.FileEvent.BasenameStr)
	assert.True(t, child1.ProcessCacheEntry.IsParentMissing)
	assertChildrenConsistency(t, resolver)
}

func TestExecLostExec(t *testing.T) {

	resolver, err := newResolver()
	if err != nil {
		t.Fatal()
	}

	parent := newFakeForkEvent(0, 3, 123, resolver)
	parent.ProcessCacheEntry.FileEvent.BasenameStr = "agent"
	child1 := newFakeForkEvent(3, 4, 123, resolver)
	child1.PIDContext.ExecInode = 123 // ExecInode == Inode Parent
	child2 := newFakeExecEvent(3, 4, 456, resolver)
	child2.ProcessCacheEntry.FileEvent.BasenameStr = "sh"
	child2.PIDContext.ExecInode = 456 // ExecInode != Inode Ancestor

	// X(pid:3)
	resolver.AddForkEntry(parent, model.CGroupContext{}, nil)
	assert.Equal(t, parent.ProcessCacheEntry, resolver.entryCache[parent.ProcessCacheEntry.Pid])
	assert.Equal(t, 1, len(resolver.entryCache))
	assertChildrenConsistency(t, resolver)

	// X(pid:3)
	//    |
	// X(pid:4)
	resolver.AddForkEntry(child1, model.CGroupContext{}, nil)
	assert.Equal(t, child1.ProcessCacheEntry, resolver.entryCache[child1.ProcessCacheEntry.Pid])
	assert.Equal(t, 2, len(resolver.entryCache))
	assert.Equal(t, parent.ProcessCacheEntry, child1.ProcessCacheEntry.Ancestor)
	assert.Equal(t, "agent", child1.ProcessCacheEntry.FileEvent.BasenameStr)
	assert.False(t, child1.ProcessCacheEntry.IsParentMissing)
	assertChildrenConsistency(t, resolver)

	// X(pid:3)
	//    |
	// X(pid:4) -**- Y(pid:4)
	resolver.AddExecEntry(child2, model.CGroupContext{})
	assert.NotEqual(t, "agent", child2.ProcessCacheEntry.FileEvent.BasenameStr)
	assert.True(t, child2.ProcessCacheEntry.IsParentMissing)
	assertChildrenConsistency(t, resolver)
}

func TestIsExecExecRuntime(t *testing.T) {
	resolver, err := newResolver()
	if err != nil {
		t.Fatal()
	}

	parent := newFakeForkEvent(0, 3, 123, resolver)
	child := newFakeForkEvent(3, 4, 123, resolver)
	child2 := newFakeExecEvent(3, 4, 456, resolver)
	child3 := newFakeExecEvent(3, 4, 789, resolver)
	child4 := newFakeExecEvent(3, 4, 101112, resolver)

	// X(pid:3)
	resolver.AddForkEntry(parent, model.CGroupContext{}, nil)
	assert.Equal(t, parent.ProcessCacheEntry, resolver.entryCache[parent.ProcessCacheEntry.Pid])
	assert.Equal(t, 1, len(resolver.entryCache))
	assertChildrenConsistency(t, resolver)

	// X(pid:3)
	//    |
	// X(pid:4)
	resolver.AddForkEntry(child, model.CGroupContext{}, nil)
	assert.Equal(t, child.ProcessCacheEntry, resolver.entryCache[child.ProcessCacheEntry.Pid])
	assert.Equal(t, 2, len(resolver.entryCache))
	assert.Equal(t, parent.ProcessCacheEntry, child.ProcessCacheEntry.Ancestor)
	assertChildrenConsistency(t, resolver)

	// X(pid:3)
	//    |
	// X(pid:4) -- Y(pid:4)
	resolver.AddExecEntry(child2, model.CGroupContext{})
	assertChildrenConsistency(t, resolver)

	// X(pid:3)
	//    |
	// X(pid:4) -- Y(pid:4)  -- Z(pid:4)
	resolver.AddExecEntry(child3, model.CGroupContext{})
	assertChildrenConsistency(t, resolver)

	// X(pid:3)
	//    |
	// X(pid:4) -- Y(pid:4)  -- Z(pid:4) -- T(pid:4)
	resolver.AddExecEntry(child4, model.CGroupContext{})
	assertChildrenConsistency(t, resolver)

	assert.False(t, parent.ProcessCacheEntry.IsExecExec)
	assert.False(t, parent.ProcessCacheEntry.IsExec)

	assert.False(t, child.ProcessCacheEntry.IsExecExec)
	assert.False(t, child.ProcessCacheEntry.IsExec)

	assert.False(t, child2.ProcessCacheEntry.IsExecExec)
	assert.True(t, child2.ProcessCacheEntry.IsExec)

	assert.True(t, child3.ProcessCacheEntry.IsExecExec)
	assert.True(t, child3.ProcessCacheEntry.IsExec)

	assert.True(t, child4.ProcessCacheEntry.IsExecExec)
	assert.True(t, child4.ProcessCacheEntry.IsExec)

}

func TestIsExecExecSnapshot(t *testing.T) {

	resolver, err := newResolver()
	if err != nil {
		t.Fatal()
	}

	parent := newFakeForkEvent(0, 3, 123, resolver)
	child := newFakeForkEvent(3, 4, 123, resolver)
	child2 := newFakeExecEvent(3, 4, 456, resolver)
	child3 := newFakeExecEvent(3, 4, 769, resolver)

	// X(pid:3)
	resolver.insertEntry(parent.ProcessCacheEntry, model.CGroupContext{}, model.ProcessCacheEntryFromSnapshot)
	assert.Equal(t, parent.ProcessCacheEntry, resolver.entryCache[parent.ProcessCacheEntry.Pid])
	assert.Equal(t, 1, len(resolver.entryCache))
	assertChildrenConsistency(t, resolver)

	// X(pid:3)
	//    |
	// X(pid:4)
	child.ProcessCacheEntry.SetForkParent(parent.ProcessCacheEntry)
	resolver.insertEntry(child.ProcessCacheEntry, model.CGroupContext{}, model.ProcessCacheEntryFromSnapshot)
	assert.Equal(t, child.ProcessCacheEntry, resolver.entryCache[child.ProcessCacheEntry.Pid])
	assert.Equal(t, 2, len(resolver.entryCache))
	assert.Equal(t, parent.ProcessCacheEntry, child.ProcessCacheEntry.Ancestor)
	assertChildrenConsistency(t, resolver)

	assert.False(t, parent.ProcessCacheEntry.IsExecExec)
	assert.False(t, parent.ProcessCacheEntry.IsExec)

	assert.False(t, child.ProcessCacheEntry.IsExecExec)
	assert.False(t, child.ProcessCacheEntry.IsExec)

	// X(pid:3)
	//    |
	// X(pid:4) -- Y(pid:4)
	resolver.AddExecEntry(child2, model.CGroupContext{})
	assertChildrenConsistency(t, resolver)

	assert.False(t, child2.ProcessCacheEntry.IsExecExec)
	assert.True(t, child2.ProcessCacheEntry.IsExec)

	// X(pid:3)
	//    |
	// X(pid:4) -- Y(pid:4)  -- Z(pid:4)
	resolver.AddExecEntry(child3, model.CGroupContext{})
	assertChildrenConsistency(t, resolver)

	assert.True(t, child3.ProcessCacheEntry.IsExecExec)
	assert.True(t, child3.ProcessCacheEntry.IsExec)
}

func TestTryResolveMissingAncestor(t *testing.T) {
	t.Run("ppid-known-parent-in-cache", func(t *testing.T) {
		resolver, err := newResolver()
		if err != nil {
			t.Fatal()
		}

		// Build: init(pid:1) -> parent(pid:3), child(pid:4, ppid:3)
		// Insert child directly into the cache without linking its Ancestor,
		// simulating a broken lineage (e.g. the parent wasn't in cache when
		// the child was first inserted).
		//
		// init(pid:1)
		//     |
		// parent(pid:3)    child(pid:4, ppid:3)  [Ancestor=nil]
		init1 := newFakeForkEvent(0, 1, 100, resolver)
		parent := newFakeForkEvent(1, 3, 100, resolver)
		child := newFakeForkEvent(3, 4, 100, resolver)

		resolver.AddForkEntry(init1, model.CGroupContext{}, nil)
		resolver.AddForkEntry(parent, model.CGroupContext{}, nil)

		resolver.Lock()
		resolver.entryCache[child.ProcessCacheEntry.Pid] = child.ProcessCacheEntry
		resolver.Unlock()

		assert.Nil(t, child.ProcessCacheEntry.Ancestor)
		assert.Equal(t, uint32(3), child.ProcessCacheEntry.PPid)

		resolver.TryReparentFromProcfs(child.ProcessCacheEntry, metrics.ReparentCallpathSetProcessContext, nil)

		// init(pid:1)
		//     |
		// parent(pid:3)
		//     |
		// child(pid:4)
		assert.Equal(t, parent.ProcessCacheEntry, child.ProcessCacheEntry.Ancestor)
		assert.Equal(t, int64(1), resolver.reparentSuccessStats[metrics.ReparentCallpathSetProcessContext].Load())
		assertChildrenConsistency(t, resolver)
	})

	t.Run("ppid-zero-resolved-from-procfs", func(t *testing.T) {
		resolver, err := newResolver()
		if err != nil {
			t.Fatal()
		}

		// Use real PIDs so that procfs can reveal the actual ppid.
		realPid := uint32(os.Getpid())
		realPPid := uint32(os.Getppid())

		// Build: init(pid:1) -> parent(pid:realPPid)
		// Insert child(pid:realPid, ppid:0) with no Ancestor.
		// TryReparentFromProcfs should read /proc/<realPid>/status to discover
		// realPPid, find parent in the cache, and link the Ancestor.
		//
		// init(pid:1)
		//     |
		// parent(pid:realPPid)    child(pid:realPid, ppid:0)  [Ancestor=nil]
		init1 := newFakeForkEvent(0, 1, 100, resolver)
		parent := newFakeForkEvent(1, int(realPPid), 100, resolver)
		child := newFakeForkEvent(0, int(realPid), 100, resolver)

		resolver.AddForkEntry(init1, model.CGroupContext{}, nil)
		resolver.AddForkEntry(parent, model.CGroupContext{}, nil)

		resolver.Lock()
		resolver.entryCache[child.ProcessCacheEntry.Pid] = child.ProcessCacheEntry
		resolver.Unlock()

		assert.Nil(t, child.ProcessCacheEntry.Ancestor)
		assert.Equal(t, uint32(0), child.ProcessCacheEntry.PPid)

		resolver.TryReparentFromProcfs(child.ProcessCacheEntry, metrics.ReparentCallpathSetProcessContext, nil)

		// init(pid:1)
		//     |
		// parent(pid:realPPid)
		//     |
		// child(pid:realPid)
		assert.Equal(t, parent.ProcessCacheEntry, child.ProcessCacheEntry.Ancestor)
		assert.Equal(t, int64(1), resolver.reparentSuccessStats[metrics.ReparentCallpathSetProcessContext].Load())
		assertChildrenConsistency(t, resolver)
	})

	t.Run("ppid-zero-procfs-fails", func(t *testing.T) {
		resolver, err := newResolver()
		if err != nil {
			t.Fatal()
		}

		// Use a PID above pid_max (4,194,304) so it can never exist in procfs
		// regardless of host state. With ppid=0 the resolver tries to read
		// /proc/<pid>/status which will fail, so the Ancestor should remain
		// nil and reparentFailed should be incremented.
		child := newFakeForkEvent(0, 5_000_099, 100, resolver)

		resolver.Lock()
		resolver.entryCache[child.ProcessCacheEntry.Pid] = child.ProcessCacheEntry
		resolver.Unlock()

		assert.Nil(t, child.ProcessCacheEntry.Ancestor)
		assert.Equal(t, uint32(0), child.ProcessCacheEntry.PPid)

		resolver.TryReparentFromProcfs(child.ProcessCacheEntry, metrics.ReparentCallpathSetProcessContext, nil)

		assert.Nil(t, child.ProcessCacheEntry.Ancestor)
		assert.Equal(t, int64(1), resolver.reparentFailedStats[metrics.ReparentCallpathSetProcessContext].Load())
	})
}

func TestTryReparentMaxForkDepth(t *testing.T) {
	resolver, err := newResolver()
	if err != nil {
		t.Fatal()
	}

	// Build a chain that exceeds tryReparentMaxForkDepth. The chain alternates
	// alive/exited entries so that each (alive child → exited parent) pair
	// walking up from the entry increments forkDepth by 1.
	//
	// entry(alive) → exited → alive → exited → ... → init(1)
	//
	// We create tryReparentMaxForkDepth+5 such pairs and break the Ancestor
	// link of an entry well beyond the limit. TryReparentFromProcfs should
	// stop before reaching it.
	numPairs := tryReparentMaxForkDepth + 5
	chainLen := 2*numPairs + 1

	// Use PIDs well above pid_max to avoid collisions with real processes.
	basePid := 5_000_000

	init1 := newFakeForkEvent(0, 1, 100, resolver)
	resolver.AddForkEntry(init1, model.CGroupContext{}, nil)

	first := newFakeForkEvent(1, basePid, 100, resolver)
	resolver.AddForkEntry(first, model.CGroupContext{}, nil)

	allEntries := []*model.ProcessCacheEntry{first.ProcessCacheEntry}
	prevPid := basePid
	for i := 1; i < chainLen; i++ {
		pid := basePid + i
		e := newFakeForkEvent(prevPid, pid, 100, resolver)
		resolver.AddForkEntry(e, model.CGroupContext{}, nil)
		allEntries = append(allEntries, e.ProcessCacheEntry)
		prevPid = pid
	}

	entryIdx := len(allEntries) - 1
	entry := allEntries[entryIdx]

	// Mark entries at odd distance from entry as exited so the walk from
	// entry encounters the pattern: alive, exited, alive, exited, ...
	for i := 0; i < len(allEntries); i++ {
		dist := entryIdx - i
		if dist > 0 && dist%2 == 1 {
			allEntries[i].ExitTime = time.Now()
		}
	}

	// Break the Ancestor link of an entry beyond the depth limit.
	// forkDepth reaches tryReparentMaxForkDepth+1 at distance 2*(tryReparentMaxForkDepth+1)-1
	// from entry, so an entry at distance 2*(tryReparentMaxForkDepth+3)+2 is
	// guaranteed to be unreachable.
	beyondDist := 2*(tryReparentMaxForkDepth+3) + 2
	beyondIdx := entryIdx - beyondDist
	assert.True(t, beyondIdx >= 0, "chain not long enough")

	allEntries[beyondIdx].Ancestor = nil

	resolver.TryReparentFromProcfs(entry, metrics.ReparentCallpathSetProcessContext, nil)

	// The broken ancestor link beyond the depth limit should NOT be resolved
	// because the walk stops before reaching it.
	assert.Nil(t, allEntries[beyondIdx].Ancestor,
		"ancestor link beyond tryReparentMaxForkDepth should not be resolved")
	assert.Equal(t, int64(0),
		resolver.reparentSuccessStats[metrics.ReparentCallpathSetProcessContext].Load(),
		"no missing-ancestor resolution should have occurred")
}

func TestSubreaperReparenting(t *testing.T) {
	resolver, err := newResolver()
	if err != nil {
		t.Fatal()
	}

	// Use real PIDs so that procfs lookups succeed during reparenting.
	// The test process has a real PID and a real PPID that exist in /proc.
	realPid := uint32(os.Getpid())
	realPPid := uint32(os.Getppid())
	fakeParentPid := uint32(99999)

	// Build tree: init(1) -> grandparent(realPPid) -> fakeParent(99999) -> child(realPid)
	//
	// init(pid:1)
	//        |
	// grandparent(pid:realPPid)
	//        |
	// fakeParent(pid:99999)
	//        |
	// child(pid:realPid)
	var init1 *model.Event
	if realPPid != 1 {
		init1 = newFakeForkEvent(0, 1, 100, resolver)
		resolver.AddForkEntry(init1, model.CGroupContext{}, nil)
	}
	grandparentPPid := 0
	if init1 != nil {
		grandparentPPid = 1
	}
	grandparent := newFakeForkEvent(grandparentPPid, int(realPPid), 100, resolver)
	fakeParent := newFakeForkEvent(int(realPPid), int(fakeParentPid), 100, resolver)
	child := newFakeForkEvent(int(fakeParentPid), int(realPid), 100, resolver)

	resolver.AddForkEntry(grandparent, model.CGroupContext{}, nil)
	resolver.AddForkEntry(fakeParent, model.CGroupContext{}, nil)
	resolver.AddForkEntry(child, model.CGroupContext{}, nil)

	// Verify initial tree structure
	expectedEntries := 3
	if init1 != nil {
		expectedEntries = 4
	}
	assert.Equal(t, expectedEntries, len(resolver.entryCache))
	assert.Equal(t, fakeParentPid, child.ProcessCacheEntry.PPid)
	assert.Equal(t, fakeParent.ProcessCacheEntry, child.ProcessCacheEntry.Ancestor)
	assert.Equal(t, grandparent.ProcessCacheEntry, fakeParent.ProcessCacheEntry.Ancestor)
	assertChildrenConsistency(t, resolver)

	// Simulate fakeParent exiting with subreaper reparenting.
	// The kernel has already reparented child(realPid) to grandparent(realPPid).
	// With no reverse Children references, reparenting is repaired lazily from
	// the child's next observation by reading /proc/realPid/status.
	resolver.DeleteEntry(fakeParentPid, time.Now())
	resolver.TryReparentFromProcfs(child.ProcessCacheEntry, metrics.ReparentCallpathDoExit, nil)

	// child should now be reparented to grandparent
	//
	// grandparent(pid:realPPid)
	//        |
	// child(pid:realPid)
	assert.Equal(t, expectedEntries-1, len(resolver.entryCache))
	assert.Equal(t, realPPid, child.ProcessCacheEntry.PPid)
	assert.Equal(t, grandparent.ProcessCacheEntry, child.ProcessCacheEntry.Ancestor)
	assertChildrenConsistency(t, resolver)

	// Clean up remaining entries
	resolver.DeleteEntry(realPid, time.Now())
	assertChildrenConsistency(t, resolver)

	resolver.DeleteEntry(realPPid, time.Now())
	if init1 != nil {
		resolver.DeleteEntry(1, time.Now())
	}
	assert.Zero(t, len(resolver.entryCache))
	assertChildrenConsistency(t, resolver)
}

func TestTryReparentFromProcfsIgnoresStoppedExecEntries(t *testing.T) {
	t.Run("old-exec-entry", func(t *testing.T) {
		resolver, err := newResolver()
		if err != nil {
			t.Fatal()
		}

		realPid := uint32(os.Getpid())
		realPPid := uint32(os.Getppid())
		fakeParentPid := uint32(5000300)

		if realPPid != 1 {
			resolver.AddForkEntry(newFakeForkEvent(0, 1, 100, resolver), model.CGroupContext{}, nil)
		}
		grandparentPPid := 0
		if realPPid != 1 {
			grandparentPPid = 1
		}
		grandparent := newFakeForkEvent(grandparentPPid, int(realPPid), 100, resolver)
		parentFork := newFakeForkEvent(int(realPPid), int(fakeParentPid), 100, resolver)
		oldExec := newFakeExecEvent(int(realPPid), int(fakeParentPid), 200, resolver)
		child := newFakeForkEvent(int(fakeParentPid), int(realPid), 100, resolver)
		currentExec := newFakeExecEvent(int(realPPid), int(fakeParentPid), 300, resolver)

		resolver.AddForkEntry(grandparent, model.CGroupContext{}, nil)
		resolver.AddForkEntry(parentFork, model.CGroupContext{}, nil)
		resolver.AddExecEntry(oldExec, model.CGroupContext{})
		resolver.AddForkEntry(child, model.CGroupContext{}, nil)
		resolver.AddExecEntry(currentExec, model.CGroupContext{})

		requireOldAncestor := child.ProcessCacheEntry.Ancestor
		assert.Equal(t, oldExec.ProcessCacheEntry, requireOldAncestor)
		assert.True(t, oldExec.ProcessCacheEntry.IsExec)
		assert.True(t, oldExec.ProcessCacheEntry.ExitTime.IsZero())
		assert.False(t, oldExec.ProcessCacheEntry.StopExecutionTime.IsZero())
		assert.Equal(t, currentExec.ProcessCacheEntry, resolver.entryCache[fakeParentPid])

		// /proc/<realPid> would report realPPid, but the child is below an older
		// exec generation of a still-live process. That entry only has
		// StopExecutionTime set by Exec(), not ExitTime from do_exit, so lazy
		// subreaper repair must not reparent the child.
		resolver.TryReparentFromProcfs(child.ProcessCacheEntry, metrics.ReparentCallpathSetProcessContext, nil)

		assert.Equal(t, fakeParentPid, child.ProcessCacheEntry.PPid)
		assert.Equal(t, oldExec.ProcessCacheEntry, child.ProcessCacheEntry.Ancestor)
		assert.Equal(t, int64(0), resolver.reparentSuccessStats[metrics.ReparentCallpathSetProcessContext].Load())
		assertChildrenConsistency(t, resolver)
	})

	t.Run("final-exit-marks-exec-chain", func(t *testing.T) {
		resolver, err := newResolver()
		if err != nil {
			t.Fatal()
		}

		realPid := uint32(os.Getpid())
		realPPid := uint32(os.Getppid())
		fakeParentPid := uint32(5000350)

		if realPPid != 1 {
			resolver.AddForkEntry(newFakeForkEvent(0, 1, 100, resolver), model.CGroupContext{}, nil)
		}
		grandparentPPid := 0
		if realPPid != 1 {
			grandparentPPid = 1
		}
		grandparent := newFakeForkEvent(grandparentPPid, int(realPPid), 100, resolver)
		parentFork := newFakeForkEvent(int(realPPid), int(fakeParentPid), 100, resolver)
		oldExec := newFakeExecEvent(int(realPPid), int(fakeParentPid), 200, resolver)
		child := newFakeForkEvent(int(fakeParentPid), int(realPid), 100, resolver)
		currentExec := newFakeExecEvent(int(realPPid), int(fakeParentPid), 300, resolver)

		resolver.AddForkEntry(grandparent, model.CGroupContext{}, nil)
		resolver.AddForkEntry(parentFork, model.CGroupContext{}, nil)
		resolver.AddExecEntry(oldExec, model.CGroupContext{})
		resolver.AddForkEntry(child, model.CGroupContext{}, nil)
		resolver.AddExecEntry(currentExec, model.CGroupContext{})

		assert.Equal(t, oldExec.ProcessCacheEntry, child.ProcessCacheEntry.Ancestor)
		assert.True(t, oldExec.ProcessCacheEntry.ExitTime.IsZero())
		assert.True(t, parentFork.ProcessCacheEntry.ExitTime.IsZero())

		exitTime := time.Now()
		resolver.DeleteEntry(fakeParentPid, exitTime)

		assert.Equal(t, exitTime, currentExec.ProcessCacheEntry.ExitTime)
		assert.Equal(t, exitTime, oldExec.ProcessCacheEntry.ExitTime)
		assert.Equal(t, exitTime, parentFork.ProcessCacheEntry.ExitTime)
		assert.NotEqual(t, exitTime, oldExec.ProcessCacheEntry.StopExecutionTime)

		resolver.TryReparentFromProcfs(child.ProcessCacheEntry, metrics.ReparentCallpathSetProcessContext, nil)

		assert.Equal(t, realPPid, child.ProcessCacheEntry.PPid)
		assert.Equal(t, grandparent.ProcessCacheEntry, child.ProcessCacheEntry.Ancestor)
		assert.Equal(t, int64(1), resolver.reparentSuccessStats[metrics.ReparentCallpathSetProcessContext].Load())
		assertChildrenConsistency(t, resolver)
	})

	t.Run("initial-fork-entry-before-first-exec", func(t *testing.T) {
		resolver, err := newResolver()
		if err != nil {
			t.Fatal()
		}

		realPid := uint32(os.Getpid())
		realPPid := uint32(os.Getppid())
		fakeParentPid := uint32(5000400)

		if realPPid != 1 {
			resolver.AddForkEntry(newFakeForkEvent(0, 1, 100, resolver), model.CGroupContext{}, nil)
		}
		grandparentPPid := 0
		if realPPid != 1 {
			grandparentPPid = 1
		}
		grandparent := newFakeForkEvent(grandparentPPid, int(realPPid), 100, resolver)
		parentFork := newFakeForkEvent(int(realPPid), int(fakeParentPid), 100, resolver)
		child := newFakeForkEvent(int(fakeParentPid), int(realPid), 100, resolver)
		currentExec := newFakeExecEvent(int(realPPid), int(fakeParentPid), 200, resolver)

		resolver.AddForkEntry(grandparent, model.CGroupContext{}, nil)
		resolver.AddForkEntry(parentFork, model.CGroupContext{}, nil)
		resolver.AddForkEntry(child, model.CGroupContext{}, nil)
		resolver.AddExecEntry(currentExec, model.CGroupContext{})

		assert.Equal(t, parentFork.ProcessCacheEntry, child.ProcessCacheEntry.Ancestor)
		assert.False(t, parentFork.ProcessCacheEntry.IsExec)
		assert.True(t, currentExec.ProcessCacheEntry.IsExec)
		assert.True(t, parentFork.ProcessCacheEntry.ExitTime.IsZero())
		assert.False(t, parentFork.ProcessCacheEntry.StopExecutionTime.IsZero())
		assert.Equal(t, currentExec.ProcessCacheEntry, resolver.entryCache[fakeParentPid])

		resolver.TryReparentFromProcfs(child.ProcessCacheEntry, metrics.ReparentCallpathSetProcessContext, nil)

		assert.Equal(t, fakeParentPid, child.ProcessCacheEntry.PPid)
		assert.Equal(t, parentFork.ProcessCacheEntry, child.ProcessCacheEntry.Ancestor)
		assert.Equal(t, int64(0), resolver.reparentSuccessStats[metrics.ReparentCallpathSetProcessContext].Load())
		assertChildrenConsistency(t, resolver)
	})
}

func TestReparentExecChainPreservesExecAncestors(t *testing.T) {
	resolver, err := newResolver()
	if err != nil {
		t.Fatal()
	}

	init1 := newFakeForkEvent(0, 1, 100, resolver)
	grandparent := newFakeForkEvent(1, 5000100, 100, resolver)
	parent := newFakeForkEvent(5000100, 5000101, 100, resolver)
	childFork := newFakeForkEvent(5000101, 5000102, 100, resolver)
	exec1 := newFakeExecEvent(5000101, 5000102, 200, resolver)
	exec2 := newFakeExecEvent(5000101, 5000102, 300, resolver)

	resolver.AddForkEntry(init1, model.CGroupContext{}, nil)
	resolver.AddForkEntry(grandparent, model.CGroupContext{}, nil)
	resolver.AddForkEntry(parent, model.CGroupContext{}, nil)
	resolver.AddForkEntry(childFork, model.CGroupContext{}, nil)
	resolver.AddExecEntry(exec1, model.CGroupContext{})
	resolver.AddExecEntry(exec2, model.CGroupContext{})

	assert.Equal(t, exec1.ProcessCacheEntry, exec2.ProcessCacheEntry.Ancestor)
	assert.Equal(t, childFork.ProcessCacheEntry, exec1.ProcessCacheEntry.Ancestor)
	assert.Equal(t, parent.ProcessCacheEntry, childFork.ProcessCacheEntry.Ancestor)
	assertChildrenConsistency(t, resolver)

	resolver.TryReparentFromKernelPPid(exec2.ProcessCacheEntry, grandparent.ProcessCacheEntry.Pid, nil)

	// Reparenting a process that has execed must move the fork-root edge and
	// preserve the same-PID exec chain.
	assert.Equal(t, exec1.ProcessCacheEntry, exec2.ProcessCacheEntry.Ancestor)
	assert.Equal(t, childFork.ProcessCacheEntry, exec1.ProcessCacheEntry.Ancestor)
	assert.Equal(t, grandparent.ProcessCacheEntry, childFork.ProcessCacheEntry.Ancestor)
	assert.Equal(t, grandparent.ProcessCacheEntry.Pid, exec2.ProcessCacheEntry.PPid)
	assert.Equal(t, grandparent.ProcessCacheEntry.Pid, exec1.ProcessCacheEntry.PPid)
	assert.Equal(t, grandparent.ProcessCacheEntry.Pid, childFork.ProcessCacheEntry.PPid)
	assertChildrenConsistency(t, resolver)
}

func TestDequeueExitedDeletesCurrentExecEntry(t *testing.T) {
	resolver, err := newResolver()
	if err != nil {
		t.Fatal()
	}

	parent := newFakeForkEvent(0, 5000200, 100, resolver)
	childFork := newFakeForkEvent(5000200, 5000201, 100, resolver)
	exec1 := newFakeExecEvent(5000200, 5000201, 200, resolver)
	exec2 := newFakeExecEvent(5000200, 5000201, 300, resolver)

	resolver.AddForkEntry(parent, model.CGroupContext{}, nil)
	resolver.AddForkEntry(childFork, model.CGroupContext{}, nil)
	resolver.AddExecEntry(exec1, model.CGroupContext{})
	resolver.AddExecEntry(exec2, model.CGroupContext{})

	exec2.ProcessCacheEntry.ExecTime = time.Now().Add(-2 * time.Minute)
	resolver.exitedQueue = append(resolver.exitedQueue, exec2.ProcessCacheEntry.Pid)
	resolver.DequeueExited()

	assert.Nil(t, resolver.entryCache[exec2.ProcessCacheEntry.Pid])
	assert.Equal(t, 1, len(resolver.entryCache))
	assert.Equal(t, parent.ProcessCacheEntry, resolver.entryCache[parent.ProcessCacheEntry.Pid])
	assertChildrenConsistency(t, resolver)
}

func TestTryReparentFromKernelPPid(t *testing.T) {
	t.Run("same-ppid-noop", func(t *testing.T) {
		resolver, err := newResolver()
		if err != nil {
			t.Fatal()
		}

		init1 := newFakeForkEvent(0, 1, 100, resolver)
		parent := newFakeForkEvent(1, 5000001, 100, resolver)
		child := newFakeForkEvent(5000001, 5000002, 100, resolver)

		resolver.AddForkEntry(init1, model.CGroupContext{}, nil)
		resolver.AddForkEntry(parent, model.CGroupContext{}, nil)
		resolver.AddForkEntry(child, model.CGroupContext{}, nil)

		assert.Equal(t, uint32(5000001), child.ProcessCacheEntry.PPid)
		assert.Equal(t, parent.ProcessCacheEntry, child.ProcessCacheEntry.Ancestor)

		resolver.TryReparentFromKernelPPid(child.ProcessCacheEntry, 5000001, nil)

		assert.Equal(t, uint32(5000001), child.ProcessCacheEntry.PPid)
		assert.Equal(t, parent.ProcessCacheEntry, child.ProcessCacheEntry.Ancestor)
		assert.Equal(t, int64(0), resolver.reparentSuccessStats[metrics.ReparentCallpathKernelPPid].Load())
		assert.Equal(t, int64(0), resolver.reparentFailedStats[metrics.ReparentCallpathKernelPPid].Load())
		assertChildrenConsistency(t, resolver)
	})

	t.Run("different-ppid-parent-in-cache", func(t *testing.T) {
		resolver, err := newResolver()
		if err != nil {
			t.Fatal()
		}

		// Use high PIDs to avoid collisions with real system processes
		// init(1) -> grandparent(5000010) -> parent(5000011) -> child(5000012)
		init1 := newFakeForkEvent(0, 1, 100, resolver)
		grandparent := newFakeForkEvent(1, 5000010, 100, resolver)
		parent := newFakeForkEvent(5000010, 5000011, 100, resolver)
		child := newFakeForkEvent(5000011, 5000012, 100, resolver)

		resolver.AddForkEntry(init1, model.CGroupContext{}, nil)
		resolver.AddForkEntry(grandparent, model.CGroupContext{}, nil)
		resolver.AddForkEntry(parent, model.CGroupContext{}, nil)
		resolver.AddForkEntry(child, model.CGroupContext{}, nil)

		assert.Equal(t, uint32(5000011), child.ProcessCacheEntry.PPid)
		assert.Equal(t, parent.ProcessCacheEntry, child.ProcessCacheEntry.Ancestor)

		// Kernel reports ppid=5000010 (grandparent) — subreaper reparenting
		resolver.TryReparentFromKernelPPid(child.ProcessCacheEntry, 5000010, nil)

		assert.Equal(t, uint32(5000010), child.ProcessCacheEntry.PPid)
		assert.Equal(t, grandparent.ProcessCacheEntry, child.ProcessCacheEntry.Ancestor)
		assert.Equal(t, int64(1), resolver.reparentSuccessStats[metrics.ReparentCallpathKernelPPid].Load())
		assertChildrenConsistency(t, resolver)
	})

	t.Run("different-ppid-parent-not-in-cache", func(t *testing.T) {
		resolver, err := newResolver()
		if err != nil {
			t.Fatal()
		}

		init1 := newFakeForkEvent(0, 1, 100, resolver)
		parent := newFakeForkEvent(1, 5000020, 100, resolver)
		child := newFakeForkEvent(5000020, 5000021, 100, resolver)

		resolver.AddForkEntry(init1, model.CGroupContext{}, nil)
		resolver.AddForkEntry(parent, model.CGroupContext{}, nil)
		resolver.AddForkEntry(child, model.CGroupContext{}, nil)

		// Kernel reports a ppid above pid_max (4194304) so it can never exist in
		// procfs and is guaranteed to be unresolvable regardless of host state.
		resolver.TryReparentFromKernelPPid(child.ProcessCacheEntry, 5_000_099, nil)

		assert.Equal(t, uint32(5000020), child.ProcessCacheEntry.PPid)
		assert.Equal(t, parent.ProcessCacheEntry, child.ProcessCacheEntry.Ancestor)
		assert.Equal(t, int64(1), resolver.reparentFailedStats[metrics.ReparentCallpathKernelPPid].Load())
		assertChildrenConsistency(t, resolver)
	})

	t.Run("kernel-ppid-zero-skip", func(t *testing.T) {
		resolver, err := newResolver()
		if err != nil {
			t.Fatal()
		}

		init1 := newFakeForkEvent(0, 1, 100, resolver)
		parent := newFakeForkEvent(1, 5000030, 100, resolver)
		child := newFakeForkEvent(5000030, 5000031, 100, resolver)

		resolver.AddForkEntry(init1, model.CGroupContext{}, nil)
		resolver.AddForkEntry(parent, model.CGroupContext{}, nil)
		resolver.AddForkEntry(child, model.CGroupContext{}, nil)

		resolver.TryReparentFromKernelPPid(child.ProcessCacheEntry, 0, nil)

		assert.Equal(t, uint32(5000030), child.ProcessCacheEntry.PPid)
		assert.Equal(t, parent.ProcessCacheEntry, child.ProcessCacheEntry.Ancestor)
		assert.Equal(t, int64(0), resolver.reparentSuccessStats[metrics.ReparentCallpathKernelPPid].Load())
		assert.Equal(t, int64(0), resolver.reparentFailedStats[metrics.ReparentCallpathKernelPPid].Load())
	})

	t.Run("pid1-skip", func(t *testing.T) {
		resolver, err := newResolver()
		if err != nil {
			t.Fatal()
		}

		init1 := newFakeForkEvent(0, 1, 100, resolver)
		resolver.AddForkEntry(init1, model.CGroupContext{}, nil)

		resolver.TryReparentFromKernelPPid(init1.ProcessCacheEntry, 999, nil)

		assert.Equal(t, int64(0), resolver.reparentSuccessStats[metrics.ReparentCallpathKernelPPid].Load())
		assert.Equal(t, int64(0), resolver.reparentFailedStats[metrics.ReparentCallpathKernelPPid].Load())
	})
}

func TestReparentProcfsFallbackRateLimit(t *testing.T) {
	t.Run("throttles-repeated-unresolvable-parent", func(t *testing.T) {
		resolver, err := newResolver()
		require.NoError(t, err)

		// Use a PID above pid_max (4,194,304) so procfs resolution always fails.
		const missingParentPID = 5_000_099

		init1 := newFakeForkEvent(0, 1, 100, resolver)
		require.NoError(t, resolver.AddForkEntry(init1, model.CGroupContext{}, nil))

		child := newFakeForkEvent(missingParentPID, 5_000_050, 100, resolver)
		resolver.Lock()
		resolver.entryCache[child.ProcessCacheEntry.Pid] = child.ProcessCacheEntry
		resolver.Unlock()

		// First attempt is allowed and tries procfs resolution once.
		resolver.TryReparentFromProcfs(child.ProcessCacheEntry, metrics.ReparentCallpathSetProcessContext, nil)
		assert.Nil(t, child.ProcessCacheEntry.Ancestor)
		assert.Equal(t, int64(1), resolver.reparentProcfsResolutionFail.Load())
		assert.Equal(t, int64(0), resolver.procFallbackLimiterDrop.Load())
		assert.Equal(t, int64(1), resolver.reparentFailedStats[metrics.ReparentCallpathSetProcessContext].Load())

		// Subsequent attempts within the limiter window are dropped without retrying procfs.
		resolver.TryReparentFromProcfs(child.ProcessCacheEntry, metrics.ReparentCallpathSetProcessContext, nil)
		resolver.TryReparentFromProcfs(child.ProcessCacheEntry, metrics.ReparentCallpathSetProcessContext, nil)
		assert.Nil(t, child.ProcessCacheEntry.Ancestor)
		assert.Equal(t, int64(1), resolver.reparentProcfsResolutionFail.Load())
		assert.Equal(t, int64(2), resolver.procFallbackLimiterDrop.Load())
		assert.Equal(t, int64(3), resolver.reparentFailedStats[metrics.ReparentCallpathSetProcessContext].Load())

		// Kernel-PPid reparenting to the same unresolvable parent is also throttled.
		otherParent := newFakeForkEvent(1, 5_000_051, 100, resolver)
		otherChild := newFakeForkEvent(5_000_051, 5_000_052, 100, resolver)
		require.NoError(t, resolver.AddForkEntry(otherParent, model.CGroupContext{}, nil))
		require.NoError(t, resolver.AddForkEntry(otherChild, model.CGroupContext{}, nil))

		resolver.TryReparentFromKernelPPid(otherChild.ProcessCacheEntry, missingParentPID, nil)
		assert.Equal(t, int64(1), resolver.reparentProcfsResolutionFail.Load())
		assert.Equal(t, int64(3), resolver.procFallbackLimiterDrop.Load())
		assert.Equal(t, int64(1), resolver.reparentFailedStats[metrics.ReparentCallpathKernelPPid].Load())

		// Once the parent is present in the cache, reparenting succeeds immediately
		// without consulting the procfs fallback limiter.
		parent := newFakeForkEvent(1, missingParentPID, 100, resolver)
		require.NoError(t, resolver.AddForkEntry(parent, model.CGroupContext{}, nil))

		resolver.TryReparentFromProcfs(child.ProcessCacheEntry, metrics.ReparentCallpathSetProcessContext, nil)
		assert.Same(t, parent.ProcessCacheEntry, child.ProcessCacheEntry.Ancestor)
		assert.Equal(t, int64(3), resolver.procFallbackLimiterDrop.Load())
		assert.Equal(t, int64(1), resolver.reparentSuccessStats[metrics.ReparentCallpathSetProcessContext].Load())
		assertChildrenConsistency(t, resolver)
	})

	t.Run("nil-limiter-allows-fallback", func(t *testing.T) {
		resolver, err := newResolver()
		require.NoError(t, err)
		resolver.procFallbackLimiter = nil

		init1 := newFakeForkEvent(0, 1, 100, resolver)
		parent := newFakeForkEvent(1, 5_000_060, 100, resolver)
		child := newFakeForkEvent(5_000_060, 5_000_061, 100, resolver)
		require.NoError(t, resolver.AddForkEntry(init1, model.CGroupContext{}, nil))
		require.NoError(t, resolver.AddForkEntry(parent, model.CGroupContext{}, nil))
		require.NoError(t, resolver.AddForkEntry(child, model.CGroupContext{}, nil))

		resolver.TryReparentFromKernelPPid(child.ProcessCacheEntry, 5_000_099, nil)
		resolver.TryReparentFromKernelPPid(child.ProcessCacheEntry, 5_000_099, nil)
		assert.Equal(t, int64(2), resolver.reparentProcfsResolutionFail.Load())
		assert.Equal(t, int64(0), resolver.procFallbackLimiterDrop.Load())
	})

	t.Run("recursive-parent-lookup-throttled-in-resolveFromProcfs", func(t *testing.T) {
		resolver, err := newResolver()
		require.NoError(t, err)
		resolver.procCacheMap = newFakeEBPMap()
		resolver.pidCacheMap = newFakeEBPMap()
		resolver.inodeFileMap = newFakeEBPMap()

		cmd := exec.Command("sleep", "60")
		require.NoError(t, cmd.Start())
		t.Cleanup(func() {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		})
		childPID := uint32(cmd.Process.Pid)
		parentPID := uint32(os.Getpid())

		// Exhaust the fallback budget for our own PID (the child's parent).
		require.True(t, resolver.procFallbackLimiter.Allow(parentPID))

		// At maxDepth=1, recursion does not occur and must not consume or drop a parent token.
		entry := resolver.resolveFromProcfs(childPID, 0, 1, nil)
		require.NotNil(t, entry)
		assert.Nil(t, resolver.entryCache[parentPID])
		assert.Equal(t, int64(0), resolver.procFallbackLimiterDrop.Load())

		// At maxDepth>1, the missing parent lookup is throttled while the readable child still resolves.
		entry = resolver.resolveFromProcfs(childPID, 0, procResolveMaxDepth, nil)
		require.NotNil(t, entry)
		assert.Nil(t, resolver.entryCache[parentPID])
		assert.Equal(t, int64(1), resolver.procFallbackLimiterDrop.Load())
	})

	t.Run("exited-parent-reparenting-throttled-in-tryReparentEntryFromProcfs", func(t *testing.T) {
		resolver, err := newResolver()
		require.NoError(t, err)

		cmd := exec.Command("sleep", "60")
		require.NoError(t, cmd.Start())
		t.Cleanup(func() {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		})
		childPID := uint32(cmd.Process.Pid)
		realParentPID := uint32(os.Getpid())
		require.NotEqual(t, uint32(1), realParentPID)

		// Build: init(1) -> fakeParent(5_000_080) -> child(childPID), with realParentPID absent from cache.
		const fakeParentPID = 5_000_080
		init1 := newFakeForkEvent(0, 1, 100, resolver)
		fakeParent := newFakeForkEvent(1, fakeParentPID, 100, resolver)
		child := newFakeForkEvent(fakeParentPID, int(childPID), 100, resolver)
		require.NoError(t, resolver.AddForkEntry(init1, model.CGroupContext{}, nil))
		require.NoError(t, resolver.AddForkEntry(fakeParent, model.CGroupContext{}, nil))
		require.NoError(t, resolver.AddForkEntry(child, model.CGroupContext{}, nil))

		// Mark fakeParent as exited so TryReparentFromProcfs takes the tryReparentEntryFromProcfs path.
		resolver.DeleteEntry(fakeParentPID, time.Now())

		// Pre-exhaust the fallback budget for realParentPID (simulating an unreadable shim parent).
		require.True(t, resolver.procFallbackLimiter.Allow(realParentPID))

		resolver.TryReparentFromProcfs(child.ProcessCacheEntry, metrics.ReparentCallpathSetProcessContext, nil)
		assert.Same(t, fakeParent.ProcessCacheEntry, child.ProcessCacheEntry.Ancestor)
		assert.Nil(t, resolver.entryCache[realParentPID])
		assert.Equal(t, int64(0), resolver.reparentProcfsResolutionOk.Load())
		assert.Equal(t, int64(0), resolver.reparentProcfsResolutionFail.Load())
		assert.Equal(t, int64(1), resolver.procFallbackLimiterDrop.Load())
		assert.Equal(t, int64(1), resolver.reparentFailedStats[metrics.ReparentCallpathSetProcessContext].Load())
	})

	t.Run("reused-pid-not-throttled-after-success-or-delete", func(t *testing.T) {
		resolver, err := newResolver()
		require.NoError(t, err)
		resolver.procCacheMap = newFakeEBPMap()
		resolver.pidCacheMap = newFakeEBPMap()
		resolver.inodeFileMap = newFakeEBPMap()

		cmd := exec.Command("sleep", "60")
		require.NoError(t, cmd.Start())
		t.Cleanup(func() {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		})
		reusedPID := uint32(cmd.Process.Pid)
		selfPID := os.Getpid()
		require.NotEqual(t, 1, selfPID)

		// Pre-populate init(1) -> self so procfs resolution of reusedPID stops at self
		// and does not walk above the test process into host ancestors.
		init1 := newFakeForkEvent(0, 1, 100, resolver)
		self := newFakeForkEvent(1, selfPID, 100, resolver)
		require.NoError(t, resolver.AddForkEntry(init1, model.CGroupContext{}, nil))
		require.NoError(t, resolver.AddForkEntry(self, model.CGroupContext{}, nil))

		// First reparenting resolves reusedPID from procfs and must not leave it throttled.
		child1 := newFakeForkEvent(int(reusedPID), 5_000_070, 100, resolver)
		resolver.Lock()
		resolver.entryCache[child1.ProcessCacheEntry.Pid] = child1.ProcessCacheEntry
		resolver.Unlock()

		resolver.TryReparentFromProcfs(child1.ProcessCacheEntry, metrics.ReparentCallpathSetProcessContext, nil)
		require.NotNil(t, child1.ProcessCacheEntry.Ancestor)
		assert.Equal(t, reusedPID, child1.ProcessCacheEntry.Ancestor.Pid)
		assert.Equal(t, int64(1), resolver.reparentProcfsResolutionOk.Load())
		assert.Equal(t, int64(0), resolver.procFallbackLimiterDrop.Load())

		// Even if another fallback charged the limiter before exit, DeleteEntry clears it.
		require.True(t, resolver.procFallbackLimiter.Allow(reusedPID))
		resolver.DeleteEntry(reusedPID, time.Now())
		assert.Nil(t, resolver.entryCache[reusedPID])

		// A subsequent lookup for the reused PID succeeds without being throttled.
		child2 := newFakeForkEvent(int(reusedPID), 5_000_071, 100, resolver)
		resolver.Lock()
		resolver.entryCache[child2.ProcessCacheEntry.Pid] = child2.ProcessCacheEntry
		resolver.Unlock()

		resolver.TryReparentFromProcfs(child2.ProcessCacheEntry, metrics.ReparentCallpathSetProcessContext, nil)
		require.NotNil(t, child2.ProcessCacheEntry.Ancestor)
		assert.Equal(t, reusedPID, child2.ProcessCacheEntry.Ancestor.Pid)
		assert.Equal(t, int64(2), resolver.reparentProcfsResolutionOk.Load())
		assert.Equal(t, int64(0), resolver.procFallbackLimiterDrop.Load())

		// DeleteEntry on an uncached PID with a charged limiter (e.g. a prior failed
		// procfs lookup before exit) also clears the cooldown so PID reuse is not throttled.
		resolver.DeleteEntry(reusedPID, time.Now())
		assert.Nil(t, resolver.entryCache[reusedPID])
		require.True(t, resolver.procFallbackLimiter.Allow(reusedPID))
		resolver.DeleteEntry(reusedPID, time.Now())

		child3 := newFakeForkEvent(int(reusedPID), 5_000_072, 100, resolver)
		resolver.Lock()
		resolver.entryCache[child3.ProcessCacheEntry.Pid] = child3.ProcessCacheEntry
		resolver.Unlock()

		resolver.TryReparentFromProcfs(child3.ProcessCacheEntry, metrics.ReparentCallpathSetProcessContext, nil)
		require.NotNil(t, child3.ProcessCacheEntry.Ancestor)
		assert.Equal(t, reusedPID, child3.ProcessCacheEntry.Ancestor.Pid)
		assert.Equal(t, int64(3), resolver.reparentProcfsResolutionOk.Load())
		assert.Equal(t, int64(0), resolver.procFallbackLimiterDrop.Load())
	})
}

// TestAWSSecurityCredentialsScopedToProcess ensures AWS security credentials
// obtained from an IMDS request are attributed only to the process that made
// the request, and never leak onto its ancestors. This is a regression test
// for a serialization bug where FetchAWSSecurityCredentials ignored the
// process being serialized and always returned the triggering process's
// credentials, causing them to be reported for every ancestor.
func TestAWSSecurityCredentialsScopedToProcess(t *testing.T) {
	resolver, err := newResolver()
	if err != nil {
		t.Fatal(err)
	}

	// parent(pid:3) -> child(pid:4); the child performs the IMDS request
	parent := newFakeForkEvent(0, 3, 123, resolver)
	child := newFakeForkEvent(3, 4, 123, resolver)

	resolver.AddForkEntry(parent, model.CGroupContext{}, nil)
	resolver.AddForkEntry(child, model.CGroupContext{}, nil)
	assert.Equal(t, parent.ProcessCacheEntry, child.ProcessCacheEntry.Ancestor)

	// the child receives credentials from an IMDS v2 response
	child.IMDS.Type = model.IMDSResponseType
	child.NetworkContext.NetworkDirection = uint32(model.Ingress)
	child.IMDS.AWS.SecurityCredentials = model.AWSSecurityCredentials{
		Code:        "Success",
		Type:        "AWS-HMAC",
		AccessKeyID: "AKIAIOSFODNN7EXAMPLE",
		Expiration:  time.Now().Add(time.Hour),
	}
	resolver.UpdateAWSSecurityCredentials(child.ProcessCacheEntry.Pid, child)

	// the requesting process reports the credentials
	childCreds := resolver.FetchAWSSecurityCredentials(child, &child.ProcessCacheEntry.Process)
	assert.Len(t, childCreds, 1, "the requesting process should report its credentials")
	if len(childCreds) == 1 {
		assert.Equal(t, "AKIAIOSFODNN7EXAMPLE", childCreds[0].AccessKeyID)
	}

	// the ancestor must NOT report the child's credentials, even though the
	// event's process context still points to the child
	parentCreds := resolver.FetchAWSSecurityCredentials(child, &parent.ProcessCacheEntry.Process)
	assert.Empty(t, parentCreds, "ancestors must not report the requesting process's credentials")
}

// TestAWSSecurityCredentialsSkipsPodIdentityBroker ensures the EKS Pod Identity
// Agent's own process never gets attributed the credentials it sends.
func TestAWSSecurityCredentialsSkipsPodIdentityBroker(t *testing.T) {
	resolver, err := newResolver()
	if err != nil {
		t.Fatal(err)
	}

	agent := newFakeForkEvent(0, 3, 123, resolver)
	agent.ProcessCacheEntry.FileEvent.SetPathnameStr("/eks-pod-identity-agent")
	resolver.AddForkEntry(agent, model.CGroupContext{}, nil)

	agent.IMDS.CredentialSource = uint32(model.CredentialSourceEKSPodIdentity)
	agent.IMDS.Type = model.IMDSResponseType
	agent.NetworkContext.NetworkDirection = uint32(model.Egress)
	agent.IMDS.AWS.SecurityCredentials = model.AWSSecurityCredentials{
		AccessKeyID: "AKIAIOSFODNN7EXAMPLE",
		Expiration:  time.Now().Add(time.Hour),
	}
	resolver.UpdateAWSSecurityCredentials(agent.ProcessCacheEntry.Pid, agent)

	creds := resolver.FetchAWSSecurityCredentials(agent, &agent.ProcessCacheEntry.Process)
	assert.Empty(t, creds, "the agent's own process must not be attributed its own response")
}

// TestAWSSecurityCredentialsPodIdentityRequester ensures a regular process is
// still attributed its own Pod Identity credentials.
func TestAWSSecurityCredentialsPodIdentityRequester(t *testing.T) {
	resolver, err := newResolver()
	if err != nil {
		t.Fatal(err)
	}

	proc := newFakeForkEvent(0, 3, 123, resolver)
	proc.ProcessCacheEntry.FileEvent.SetPathnameStr("/usr/bin/my-app")
	resolver.AddForkEntry(proc, model.CGroupContext{}, nil)

	proc.IMDS.CredentialSource = uint32(model.CredentialSourceEKSPodIdentity)
	proc.IMDS.Type = model.IMDSResponseType
	proc.NetworkContext.NetworkDirection = uint32(model.Ingress)
	proc.IMDS.AWS.SecurityCredentials = model.AWSSecurityCredentials{
		AccessKeyID: "AKIAIOSFODNN7EXAMPLE",
		Expiration:  time.Now().Add(time.Hour),
	}
	resolver.UpdateAWSSecurityCredentials(proc.ProcessCacheEntry.Pid, proc)

	creds := resolver.FetchAWSSecurityCredentials(proc, &proc.ProcessCacheEntry.Process)
	assert.Len(t, creds, 1, "the requesting process should still report its credentials")
}

// TestAWSSecurityCredentialsExpiration ensures expired credentials are pruned
// from the owning process on fetch.
func TestAWSSecurityCredentialsExpiration(t *testing.T) {
	resolver, err := newResolver()
	if err != nil {
		t.Fatal(err)
	}

	proc := newFakeForkEvent(0, 3, 123, resolver)
	resolver.AddForkEntry(proc, model.CGroupContext{}, nil)

	proc.IMDS.Type = model.IMDSResponseType
	proc.NetworkContext.NetworkDirection = uint32(model.Ingress)
	proc.IMDS.AWS.SecurityCredentials = model.AWSSecurityCredentials{
		Code:        "Success",
		Type:        "AWS-HMAC",
		AccessKeyID: "AKIAIOSFODNN7EXAMPLE",
		Expiration:  proc.ResolveEventTime().Add(-time.Hour),
	}
	resolver.UpdateAWSSecurityCredentials(proc.ProcessCacheEntry.Pid, proc)

	creds := resolver.FetchAWSSecurityCredentials(proc, &proc.ProcessCacheEntry.Process)
	assert.Empty(t, creds, "expired credentials should be pruned on fetch")
}

func TestAWSSecurityCredentialsAttribution(t *testing.T) {
	sources := []struct {
		name   string
		source uint32
	}{
		{"imds", uint32(model.CredentialSourceIMDS)},
		{"eks", uint32(model.CredentialSourceEKSPodIdentity)},
		{"ecs", uint32(model.CredentialSourceECS)},
	}
	tests := []struct {
		name      string
		filename  string
		eventType string
		direction model.NetworkDirection
		pid       uint32
		emptyKey  bool
		want      bool
	}{
		{name: "requester", filename: "my-app", eventType: model.IMDSResponseType, direction: model.Ingress, pid: 3, want: true},
		{name: "requester named agent", filename: "agent", eventType: model.IMDSResponseType, direction: model.Ingress, pid: 3, want: true},
		{name: "requester named eks agent", filename: "eks-pod-identity-agent", eventType: model.IMDSResponseType, direction: model.Ingress, pid: 3, want: true},
		{name: "broker", filename: "agent", eventType: model.IMDSResponseType, direction: model.Egress, pid: 3},
		{name: "unknown direction", filename: "my-app", eventType: model.IMDSResponseType, pid: 3},
		{name: "request", filename: "my-app", eventType: model.IMDSRequestType, direction: model.Ingress, pid: 3},
		{name: "unknown recipient", filename: "my-app", eventType: model.IMDSResponseType, direction: model.Ingress},
		{name: "uncached recipient", filename: "my-app", eventType: model.IMDSResponseType, direction: model.Ingress, pid: 4},
		{name: "empty key", filename: "my-app", eventType: model.IMDSResponseType, direction: model.Ingress, pid: 3, emptyKey: true},
	}
	for _, source := range sources {
		for _, tc := range tests {
			t.Run(source.name+"/"+tc.name, func(t *testing.T) {
				resolver, err := newResolver()
				require.NoError(t, err)
				proc := newFakeForkEvent(0, 3, 123, resolver)
				proc.ProcessCacheEntry.FileEvent.SetPathnameStr("/usr/bin/" + tc.filename)
				require.NoError(t, resolver.AddForkEntry(proc, model.CGroupContext{}, nil))
				proc.IMDS.CredentialSource = source.source
				proc.IMDS.Type = tc.eventType
				proc.NetworkContext.NetworkDirection = uint32(tc.direction)
				if !tc.emptyKey {
					proc.IMDS.AWS.SecurityCredentials.AccessKeyID = "ASIAIOSFODNN7EXAMPLE"
				}
				// Repeated observations must not duplicate a received key.
				resolver.UpdateAWSSecurityCredentials(tc.pid, proc)
				resolver.UpdateAWSSecurityCredentials(tc.pid, proc)
				if tc.want {
					require.Len(t, proc.ProcessCacheEntry.AWSSecurityCredentials, 1)
					assert.Equal(t, proc.IMDS.AWS.SecurityCredentials.AccessKeyID, proc.ProcessCacheEntry.AWSSecurityCredentials[0].AccessKeyID)
				} else {
					assert.Empty(t, proc.ProcessCacheEntry.AWSSecurityCredentials)
				}
			})
		}
	}
}

func TestAWSSecurityCredentialsBrokerAndRequesters(t *testing.T) {
	resolver, err := newResolver()
	require.NoError(t, err)
	broker := newFakeForkEvent(0, 3, 123, resolver)
	first := newFakeForkEvent(0, 4, 124, resolver)
	second := newFakeForkEvent(0, 5, 125, resolver)
	for _, proc := range []*model.Event{broker, first, second} {
		require.NoError(t, resolver.AddForkEntry(proc, model.CGroupContext{}, nil))
		proc.IMDS.Type = model.IMDSResponseType
		proc.IMDS.CredentialSource = uint32(model.CredentialSourceECS)
	}
	broker.NetworkContext.NetworkDirection = uint32(model.Egress)
	for i, requester := range []*model.Event{first, second} {
		key := fmt.Sprintf("ASIAREQUESTER%07d", i)
		broker.IMDS.AWS.SecurityCredentials.AccessKeyID = key
		resolver.UpdateAWSSecurityCredentials(broker.PIDContext.Pid, broker)
		requester.IMDS.AWS.SecurityCredentials.AccessKeyID = key
		requester.NetworkContext.NetworkDirection = uint32(model.Ingress)
		resolver.UpdateAWSSecurityCredentials(requester.PIDContext.Pid, requester)
	}
	assert.Empty(t, broker.ProcessCacheEntry.AWSSecurityCredentials)
	require.Len(t, first.ProcessCacheEntry.AWSSecurityCredentials, 1)
	require.Len(t, second.ProcessCacheEntry.AWSSecurityCredentials, 1)
	assert.NotEqual(t, first.ProcessCacheEntry.AWSSecurityCredentials[0].AccessKeyID, second.ProcessCacheEntry.AWSSecurityCredentials[0].AccessKeyID)
}

func TestUpdateProcessContextsReplacesPair(t *testing.T) {
	resolver, err := newResolver()
	if err != nil {
		t.Fatal(err)
	}

	containerCGroup := model.CGroupContext{
		CGroupPathKey: model.PathKey{MountID: 1, Inode: 5678},
		CGroupID:      "/kubepods.slice/cri-containerd-abcdef.scope",
		CGroupSource:  model.CGroupSourceEvent,
	}
	hostCGroup := model.CGroupContext{
		CGroupPathKey: model.PathKey{MountID: 1, Inode: 1111},
		CGroupID:      "/runtime.slice/containerd.service",
		CGroupSource:  model.CGroupSourceProcFS,
	}
	containerContext := model.ContainerContext{ContainerID: "abcdef", ContainerSource: model.ContainerSourceEvent}

	t.Run("moving-out-of-container-clears-container-id", func(t *testing.T) {
		pce := model.NewProcessCacheEntry()
		resolver.UpdateProcessContexts(pce, containerCGroup, containerContext)
		require.Equal(t, containerutils.ContainerID("abcdef"), pce.Process.ContainerContext.ContainerID)

		resolver.UpdateProcessContexts(pce, hostCGroup, model.ContainerContext{})

		assert.Equal(t, containerutils.CGroupID("/runtime.slice/containerd.service"), pce.Process.CGroup.CGroupID)
		assert.True(t, pce.Process.ContainerContext.IsNull())
	})

	t.Run("moving-out-of-pod-clears-pod-uid", func(t *testing.T) {
		podCGroup := model.CGroupContext{
			CGroupPathKey: model.PathKey{MountID: 1, Inode: 4321},
			CGroupID:      "/kubepods.slice/kubepods-burstable.slice/kubepods-burstable-podcfac6d28_eab3_4742_9aac_4713c9a945b3.slice",
			CGroupSource:  model.CGroupSourceEvent,
		}
		pce := model.NewProcessCacheEntry()
		resolver.UpdateProcessContexts(pce, podCGroup, model.ContainerContext{PodUID: "cfac6d28-eab3-4742-9aac-4713c9a945b3"})
		require.Equal(t, "cfac6d28-eab3-4742-9aac-4713c9a945b3", pce.Process.ContainerContext.PodUID)

		resolver.UpdateProcessContexts(pce, hostCGroup, model.ContainerContext{})

		assert.Empty(t, pce.Process.ContainerContext.PodUID)
	})

	t.Run("moving-into-container-sets-both", func(t *testing.T) {
		pce := model.NewProcessCacheEntry()
		resolver.UpdateProcessContexts(pce, hostCGroup, model.ContainerContext{})

		resolver.UpdateProcessContexts(pce, containerCGroup, containerContext)

		assert.Equal(t, containerutils.CGroupID("/kubepods.slice/cri-containerd-abcdef.scope"), pce.Process.CGroup.CGroupID)
		assert.Equal(t, containerutils.ContainerID("abcdef"), pce.Process.ContainerContext.ContainerID)
	})

	t.Run("null-cgroup-is-a-no-op", func(t *testing.T) {
		pce := model.NewProcessCacheEntry()
		resolver.UpdateProcessContexts(pce, containerCGroup, containerContext)

		resolver.UpdateProcessContexts(pce, model.CGroupContext{}, model.ContainerContext{})

		assert.Equal(t, containerutils.CGroupID("/kubepods.slice/cri-containerd-abcdef.scope"), pce.Process.CGroup.CGroupID)
		assert.Equal(t, containerutils.ContainerID("abcdef"), pce.Process.ContainerContext.ContainerID)
	})
}

func TestApplyPendingOTelUpdates(t *testing.T) {
	t.Run("applies-metadata-and-attribute-keys-on-drain", func(t *testing.T) {
		resolver, err := newResolver()
		require.NoError(t, err)

		fork := newFakeForkEvent(1, 100, 123, resolver)
		require.NoError(t, resolver.AddForkEntry(fork, model.CGroupContext{}, nil))
		entry := resolver.getEntry(100)
		require.NotNil(t, entry)

		tmeta := tracermetadatamodel.TracerMetadata{
			ServiceName:    "svc",
			ServiceEnv:     "prod",
			ServiceVersion: "1.0.0",
			ProcessTags:    "foo:bar",
		}
		resolver.enqueueOTelUpdate(otelTracerUpdate{
			pid:         100,
			entry:       entry,
			tmeta:       tmeta,
			hasMetadata: true,
		})
		resolver.enqueueOTelAttributeKeys(100, entry, []string{"k1", "k2"})

		// Enqueuing must not mutate the entry until ApplyPendingOTelUpdates runs.
		assert.True(t, entry.Tracer.Metadata.IsZero())
		assert.Empty(t, entry.Tracer.ThreadlocalAttributeKeys)

		resolver.ApplyPendingOTelUpdates()

		assert.Equal(t, tmeta, entry.Tracer.Metadata)
		assert.Equal(t, model.TracerMetadataSourceOTelProcessContext, entry.Tracer.MetadataSource)
		assert.Equal(t, []string{"k1", "k2"}, entry.Tracer.ThreadlocalAttributeKeys)
	})

	t.Run("memfd-metadata-takes-precedence", func(t *testing.T) {
		resolver, err := newResolver()
		require.NoError(t, err)

		fork := newFakeForkEvent(1, 101, 124, resolver)
		require.NoError(t, resolver.AddForkEntry(fork, model.CGroupContext{}, nil))
		entry := resolver.getEntry(101)
		require.NotNil(t, entry)

		memfdMeta := tracermetadatamodel.TracerMetadata{ServiceName: "memfd-svc", ServiceEnv: "staging"}
		resolver.applyTracerMetadata(101, memfdMeta)

		resolver.enqueueOTelUpdate(otelTracerUpdate{
			pid:         101,
			entry:       entry,
			tmeta:       tracermetadatamodel.TracerMetadata{ServiceName: "otel-svc", ServiceEnv: "prod"},
			hasMetadata: true,
		})
		resolver.ApplyPendingOTelUpdates()

		assert.Equal(t, memfdMeta, entry.Tracer.Metadata)
		assert.Equal(t, model.TracerMetadataSourceMemfd, entry.Tracer.MetadataSource)
	})

	t.Run("preserves-update-on-exec-ancestor-without-polluting-new-entry", func(t *testing.T) {
		resolver, err := newResolver()
		require.NoError(t, err)

		fork := newFakeForkEvent(1, 102, 125, resolver)
		require.NoError(t, resolver.AddForkEntry(fork, model.CGroupContext{}, nil))
		oldEntry := resolver.getEntry(102)
		require.NotNil(t, oldEntry)

		// Queue an update captured against oldEntry before exec replaces entryCache[102].
		oldMeta := tracermetadatamodel.TracerMetadata{ServiceName: "old-svc", ServiceEnv: "prod"}
		resolver.enqueueOTelUpdate(otelTracerUpdate{
			pid:           102,
			entry:         oldEntry,
			tmeta:         oldMeta,
			hasMetadata:   true,
			attributeKeys: []string{"old-key"},
			hasAttrKeys:   true,
		})

		execEv := newFakeExecEvent(1, 102, 126, resolver)
		require.NoError(t, resolver.AddExecEntry(execEv, model.CGroupContext{}))
		newEntry := resolver.getEntry(102)
		require.NotNil(t, newEntry)
		require.NotSame(t, oldEntry, newEntry)
		require.Same(t, oldEntry, newEntry.Ancestor)

		resolver.ApplyPendingOTelUpdates()

		// The new exec entry must not inherit the pre-exec binary's metadata or keys directly,
		// while the original exec ancestor keeps them so otelAttributeKeyNames can walk ancestors.
		assert.True(t, newEntry.Tracer.Metadata.IsZero())
		assert.Equal(t, model.TracerMetadataSourceNone, newEntry.Tracer.MetadataSource)
		assert.Empty(t, newEntry.Tracer.ThreadlocalAttributeKeys)
		assert.Equal(t, oldMeta, oldEntry.Tracer.Metadata)
		assert.Equal(t, model.TracerMetadataSourceOTelProcessContext, oldEntry.Tracer.MetadataSource)
		assert.Equal(t, []string{"old-key"}, oldEntry.Tracer.ThreadlocalAttributeKeys)
	})

	t.Run("ignores-stale-update-after-pid-reuse", func(t *testing.T) {
		resolver, err := newResolver()
		require.NoError(t, err)

		fork := newFakeForkEvent(1, 104, 128, resolver)
		require.NoError(t, resolver.AddForkEntry(fork, model.CGroupContext{}, nil))
		oldEntry := resolver.getEntry(104)
		require.NotNil(t, oldEntry)

		resolver.enqueueOTelUpdate(otelTracerUpdate{
			pid:           104,
			entry:         oldEntry,
			tmeta:         tracermetadatamodel.TracerMetadata{ServiceName: "old-svc", ServiceEnv: "prod"},
			hasMetadata:   true,
			attributeKeys: []string{"old-key"},
			hasAttrKeys:   true,
		})

		// Simulate exit + PID reuse by a new unrelated process.
		resolver.DeleteEntry(104, time.Now())
		reusedFork := newFakeForkEvent(1, 104, 129, resolver)
		require.NoError(t, resolver.AddForkEntry(reusedFork, model.CGroupContext{}, nil))
		reusedEntry := resolver.getEntry(104)
		require.NotNil(t, reusedEntry)
		require.NotSame(t, oldEntry, reusedEntry)

		resolver.ApplyPendingOTelUpdates()

		assert.True(t, reusedEntry.Tracer.Metadata.IsZero())
		assert.Empty(t, reusedEntry.Tracer.ThreadlocalAttributeKeys)
		assert.True(t, oldEntry.Tracer.Metadata.IsZero())
		assert.Empty(t, oldEntry.Tracer.ThreadlocalAttributeKeys)
	})

	t.Run("no-data-race-between-background-enqueue-and-event-loop-reads", func(t *testing.T) {
		resolver, err := newResolver()
		require.NoError(t, err)

		fork := newFakeForkEvent(1, 103, 127, resolver)
		require.NoError(t, resolver.AddForkEntry(fork, model.CGroupContext{}, nil))
		entry := resolver.getEntry(103)
		require.NotNil(t, entry)

		const iterations = 2000
		var wg sync.WaitGroup
		wg.Go(func() {
			for i := range iterations {
				resolver.enqueueOTelUpdate(otelTracerUpdate{
					pid:   103,
					entry: entry,
					tmeta: tracermetadatamodel.TracerMetadata{
						ServiceName:    fmt.Sprintf("svc-%d", i),
						ServiceEnv:     fmt.Sprintf("env-%d", i),
						ServiceVersion: fmt.Sprintf("v%d", i),
						ProcessTags:    fmt.Sprintf("k%d:v%d", i, i),
					},
					hasMetadata:   true,
					attributeKeys: []string{fmt.Sprintf("attr-%d", i)},
					hasAttrKeys:   true,
				})
			}
		})

		for range iterations {
			resolver.ApplyPendingOTelUpdates()
			if tmeta := fork.GetProcessTracerMetadata(); !tmeta.IsZero() {
				for k, v := range tmeta.Tags() {
					_ = k + ":" + v
				}
			}
			_ = fork.DeepCopy()
		}

		wg.Wait()
		resolver.ApplyPendingOTelUpdates()
		assert.Equal(t, fmt.Sprintf("env-%d", iterations-1), entry.Tracer.Metadata.ServiceEnv)
	})
}

func TestExecSkipsMismatchedProcfsFallback(t *testing.T) {
	t.Run("mismatched-procfs-fallback-parent-different-pid", func(t *testing.T) {
		resolver, err := newResolver()
		require.NoError(t, err)

		// init(pid:1) -> containerParent(pid:3, is_exec:true)
		initEv := newFakeForkEvent(0, 1, 100, resolver)
		initEv.ProcessCacheEntry.SetAsExec()
		require.NoError(t, resolver.AddForkEntry(initEv, model.CGroupContext{}, nil))

		parentFork := newFakeForkEvent(1, 3, 100, resolver)
		require.NoError(t, resolver.AddForkEntry(parentFork, model.CGroupContext{}, nil))
		parentExec := newFakeExecEvent(1, 3, 200, resolver)
		require.NoError(t, resolver.AddExecEntry(parentExec, model.CGroupContext{}))
		parentExec.ProcessCacheEntry.FileEvent.PathnameStr = "/usr/bin/containerd-shim"
		parentExec.ProcessCacheEntry.FileEvent.BasenameStr = "containerd-shim"

		// Simulate an out-of-order /proc fallback for pid 4 that read /usr/local/bin/node
		// after pid 4 had already transitioned, hitting an inode mismatch (IsProcfsInodeMismatched=true,
		// IsParentMissing=true) and overwriting FileEvent.Inode with the earlier event inode (300).
		procfsNode := resolver.NewProcessCacheEntry(model.PIDContext{Pid: 4, Tid: 4})
		procfsNode.PPid = 3
		procfsNode.FileEvent.PathnameStr = "/usr/local/bin/node"
		procfsNode.FileEvent.BasenameStr = "node"
		procfsNode.FileEvent.Inode = 300
		procfsNode.IsParentMissing = true
		procfsNode.IsProcfsInodeMismatched = true
		procfsNode.SetExecParent(parentExec.ProcessCacheEntry)
		resolver.insertEntry(procfsNode, model.CGroupContext{}, model.ProcessCacheEntryFromProcFS)

		// Now the earlier exec event for npx-cli.js arrives out of order.
		npxExec := newFakeExecEvent(3, 4, 400, resolver)
		npxExec.PIDContext.ExecInode = 300
		npxExec.ProcessCacheEntry.FileEvent.PathnameStr = "/usr/local/lib/node_modules/npm/bin/npx-cli.js"
		npxExec.ProcessCacheEntry.FileEvent.BasenameStr = "npx-cli.js"
		require.NoError(t, resolver.AddExecEntry(npxExec, model.CGroupContext{}))

		// npx-cli.js must NOT be attached under the mismatched procfs node entry.
		assert.Same(t, parentExec.ProcessCacheEntry, npxExec.ProcessCacheEntry.Ancestor)
		require.NotNil(t, npxExec.ProcessCacheEntry.Parent)
		assert.Equal(t, uint32(3), npxExec.ProcessCacheEntry.Parent.Pid)
		assert.Equal(t, "containerd-shim", npxExec.ProcessCacheEntry.Parent.FileEvent.BasenameStr)
		assert.True(t, npxExec.ProcessCacheEntry.IsExec)
		assert.False(t, npxExec.ProcessCacheEntry.IsExecExec)
		assert.True(t, npxExec.ProcessCacheEntry.IsParentMissing)
		assert.True(t, parentExec.ProcessCacheEntry.StopExecutionTime.IsZero())
		assert.False(t, procfsNode.StopExecutionTime.IsZero())
		assert.Equal(t, int64(1), resolver.inodeErrStats[inodeErrTagExecParentMissing].Load())

		valid, lineageErr := npxExec.ProcessCacheEntry.HasValidLineage()
		assert.True(t, valid)
		assert.NoError(t, lineageErr)

		// A subsequent real exec of /usr/local/bin/node on pid 4 attaches cleanly under npx-cli.js.
		nodeExec := newFakeExecEvent(3, 4, 500, resolver)
		nodeExec.PIDContext.ExecInode = 400
		nodeExec.ProcessCacheEntry.FileEvent.PathnameStr = "/usr/local/bin/node"
		nodeExec.ProcessCacheEntry.FileEvent.BasenameStr = "node"
		require.NoError(t, resolver.AddExecEntry(nodeExec, model.CGroupContext{}))

		assert.Same(t, npxExec.ProcessCacheEntry, nodeExec.ProcessCacheEntry.Ancestor)
		assert.True(t, nodeExec.ProcessCacheEntry.IsExec)
		assert.True(t, nodeExec.ProcessCacheEntry.IsExecExec)
		assert.False(t, nodeExec.ProcessCacheEntry.IsParentMissing)
		assertChildrenConsistency(t, resolver)
	})

	t.Run("procfs-fallback-inode-mismatch-on-exec", func(t *testing.T) {
		resolver, err := newResolver()
		require.NoError(t, err)

		initEv := newFakeForkEvent(0, 1, 100, resolver)
		initEv.ProcessCacheEntry.SetAsExec()
		require.NoError(t, resolver.AddForkEntry(initEv, model.CGroupContext{}, nil))

		parentFork := newFakeForkEvent(1, 3, 100, resolver)
		require.NoError(t, resolver.AddForkEntry(parentFork, model.CGroupContext{}, nil))

		// Simulate a /proc fallback created with inode=0 (so IsParentMissing=false),
		// whose inode (500, node) disagrees with the incoming exec's pre-exec inode (300).
		procfsNode := resolver.NewProcessCacheEntry(model.PIDContext{Pid: 4, Tid: 4})
		procfsNode.PPid = 3
		procfsNode.FileEvent.PathnameStr = "/usr/local/bin/node"
		procfsNode.FileEvent.BasenameStr = "node"
		procfsNode.FileEvent.Inode = 500
		procfsNode.SetExecParent(parentFork.ProcessCacheEntry)
		resolver.insertEntry(procfsNode, model.CGroupContext{}, model.ProcessCacheEntryFromProcFS)

		npxExec := newFakeExecEvent(3, 4, 400, resolver)
		npxExec.PIDContext.ExecInode = 300
		npxExec.ProcessCacheEntry.FileEvent.PathnameStr = "/usr/local/lib/node_modules/npm/bin/npx-cli.js"
		npxExec.ProcessCacheEntry.FileEvent.BasenameStr = "npx-cli.js"
		require.NoError(t, resolver.AddExecEntry(npxExec, model.CGroupContext{}))

		assert.Same(t, parentFork.ProcessCacheEntry, npxExec.ProcessCacheEntry.Ancestor)
		assert.True(t, npxExec.ProcessCacheEntry.IsExec)
		assert.False(t, npxExec.ProcessCacheEntry.IsExecExec)
		assert.True(t, npxExec.ProcessCacheEntry.IsParentMissing)
		assert.True(t, parentFork.ProcessCacheEntry.StopExecutionTime.IsZero())
		assert.False(t, procfsNode.StopExecutionTime.IsZero())
		assertChildrenConsistency(t, resolver)
	})

	t.Run("skips-mismatched-procfs-to-earlier-same-pid-entry", func(t *testing.T) {
		resolver, err := newResolver()
		require.NoError(t, err)

		initEv := newFakeForkEvent(0, 1, 100, resolver)
		initEv.ProcessCacheEntry.SetAsExec()
		require.NoError(t, resolver.AddForkEntry(initEv, model.CGroupContext{}, nil))

		parentFork := newFakeForkEvent(1, 3, 100, resolver)
		require.NoError(t, resolver.AddForkEntry(parentFork, model.CGroupContext{}, nil))

		// Real fork entry for pid 4 with inode 100.
		childFork := newFakeForkEvent(3, 4, 100, resolver)
		childFork.PIDContext.ExecInode = 100
		require.NoError(t, resolver.AddForkEntry(childFork, model.CGroupContext{}, nil))

		// Mismatched procfs_fallback entry stacked on top of childFork for pid 4.
		procfsNode := resolver.NewProcessCacheEntry(model.PIDContext{Pid: 4, Tid: 4})
		procfsNode.PPid = 3
		procfsNode.FileEvent.PathnameStr = "/usr/local/bin/node"
		procfsNode.FileEvent.BasenameStr = "node"
		procfsNode.FileEvent.Inode = 100
		procfsNode.IsParentMissing = true
		procfsNode.IsProcfsInodeMismatched = true
		procfsNode.SetExecParent(childFork.ProcessCacheEntry)
		resolver.insertEntry(procfsNode, model.CGroupContext{}, model.ProcessCacheEntryFromProcFS)

		// Exec event whose pre-exec inode matches childFork (100).
		npxExec := newFakeExecEvent(3, 4, 400, resolver)
		npxExec.PIDContext.ExecInode = 100
		npxExec.ProcessCacheEntry.FileEvent.PathnameStr = "/usr/local/lib/node_modules/npm/bin/npx-cli.js"
		npxExec.ProcessCacheEntry.FileEvent.BasenameStr = "npx-cli.js"
		require.NoError(t, resolver.AddExecEntry(npxExec, model.CGroupContext{}))

		// Should skip procfsNode and re-attach directly to childFork.
		assert.Same(t, childFork.ProcessCacheEntry, npxExec.ProcessCacheEntry.Ancestor)
		assert.True(t, npxExec.ProcessCacheEntry.IsExec)
		assert.False(t, npxExec.ProcessCacheEntry.IsExecExec)
		assert.False(t, npxExec.ProcessCacheEntry.IsParentMissing)
		assert.False(t, childFork.ProcessCacheEntry.StopExecutionTime.IsZero())
		assert.False(t, procfsNode.StopExecutionTime.IsZero())
		assertChildrenConsistency(t, resolver)
	})

	t.Run("clean-procfs-fallback-keeps-same-pid-parent", func(t *testing.T) {
		resolver, err := newResolver()
		require.NoError(t, err)

		initEv := newFakeForkEvent(0, 1, 100, resolver)
		initEv.ProcessCacheEntry.SetAsExec()
		require.NoError(t, resolver.AddForkEntry(initEv, model.CGroupContext{}, nil))

		parentFork := newFakeForkEvent(1, 3, 100, resolver)
		require.NoError(t, resolver.AddForkEntry(parentFork, model.CGroupContext{}, nil))

		// Clean procfs_fallback entry for a running node process (no mismatch).
		procfsNode := resolver.NewProcessCacheEntry(model.PIDContext{Pid: 4, Tid: 4})
		procfsNode.PPid = 3
		procfsNode.FileEvent.PathnameStr = "/usr/local/bin/node"
		procfsNode.FileEvent.BasenameStr = "node"
		procfsNode.FileEvent.Inode = 500
		procfsNode.SetExecParent(parentFork.ProcessCacheEntry)
		resolver.insertEntry(procfsNode, model.CGroupContext{}, model.ProcessCacheEntryFromProcFS)

		// Genuine in-place exec by node (ExecInode == 500) must still link under node.
		shellExec := newFakeExecEvent(3, 4, 600, resolver)
		shellExec.PIDContext.ExecInode = 500
		shellExec.ProcessCacheEntry.FileEvent.PathnameStr = "/bin/sh"
		shellExec.ProcessCacheEntry.FileEvent.BasenameStr = "sh"
		require.NoError(t, resolver.AddExecEntry(shellExec, model.CGroupContext{}))

		assert.Same(t, procfsNode, shellExec.ProcessCacheEntry.Ancestor)
		require.NotNil(t, shellExec.ProcessCacheEntry.Parent)
		assert.Equal(t, uint32(4), shellExec.ProcessCacheEntry.Parent.Pid)
		assert.Equal(t, "node", shellExec.ProcessCacheEntry.Parent.FileEvent.BasenameStr)
		assert.True(t, shellExec.ProcessCacheEntry.IsExec)
		assert.True(t, shellExec.ProcessCacheEntry.IsExecExec)
		assert.False(t, shellExec.ProcessCacheEntry.IsParentMissing)
		assertChildrenConsistency(t, resolver)
	})

	t.Run("mismatched-procfs-fallback-without-ancestor", func(t *testing.T) {
		t.Run("falls-back-to-cached-ppid", func(t *testing.T) {
			resolver, err := newResolver()
			require.NoError(t, err)

			parentFork := newFakeForkEvent(1, 3, 100, resolver)
			require.NoError(t, resolver.AddForkEntry(parentFork, model.CGroupContext{}, nil))

			procfsNode := resolver.NewProcessCacheEntry(model.PIDContext{Pid: 4, Tid: 4})
			procfsNode.PPid = 3
			procfsNode.FileEvent.PathnameStr = "/usr/local/bin/node"
			procfsNode.FileEvent.Inode = 300
			procfsNode.IsParentMissing = true
			procfsNode.IsProcfsInodeMismatched = true
			procfsNode.SetAsExec()
			resolver.insertEntry(procfsNode, model.CGroupContext{}, model.ProcessCacheEntryFromProcFS)

			npxExec := newFakeExecEvent(3, 4, 400, resolver)
			npxExec.PIDContext.ExecInode = 300
			require.NoError(t, resolver.AddExecEntry(npxExec, model.CGroupContext{}))

			assert.Same(t, parentFork.ProcessCacheEntry, npxExec.ProcessCacheEntry.Ancestor)
			assert.True(t, npxExec.ProcessCacheEntry.IsExec)
			assert.False(t, npxExec.ProcessCacheEntry.IsExecExec)
			assert.True(t, npxExec.ProcessCacheEntry.IsParentMissing)
			assertChildrenConsistency(t, resolver)
		})

		t.Run("orphan-when-ppid-not-in-cache", func(t *testing.T) {
			resolver, err := newResolver()
			require.NoError(t, err)

			procfsNode := resolver.NewProcessCacheEntry(model.PIDContext{Pid: 4, Tid: 4})
			procfsNode.PPid = 3
			procfsNode.FileEvent.PathnameStr = "/usr/local/bin/node"
			procfsNode.FileEvent.Inode = 300
			procfsNode.IsParentMissing = true
			procfsNode.IsProcfsInodeMismatched = true
			procfsNode.SetAsExec()
			resolver.insertEntry(procfsNode, model.CGroupContext{}, model.ProcessCacheEntryFromProcFS)

			npxExec := newFakeExecEvent(3, 4, 400, resolver)
			npxExec.PIDContext.ExecInode = 300
			require.NoError(t, resolver.AddExecEntry(npxExec, model.CGroupContext{}))

			assert.Nil(t, npxExec.ProcessCacheEntry.Ancestor)
			assert.Nil(t, npxExec.ProcessCacheEntry.Parent)
			assert.True(t, npxExec.ProcessCacheEntry.IsExec)
			assert.False(t, npxExec.ProcessCacheEntry.IsExecExec)
			assert.True(t, npxExec.ProcessCacheEntry.IsParentMissing)
			assertChildrenConsistency(t, resolver)
		})
	})

	t.Run("reparented-mismatched-procfs-fallback-still-skipped", func(t *testing.T) {
		resolver, err := newResolver()
		require.NoError(t, err)

		// init(pid:1) -> launcher(pid:3)
		initEv := newFakeForkEvent(0, 1, 100, resolver)
		initEv.ProcessCacheEntry.SetAsExec()
		require.NoError(t, resolver.AddForkEntry(initEv, model.CGroupContext{}, nil))

		launcherFork := newFakeForkEvent(1, 3, 100, resolver)
		require.NoError(t, resolver.AddForkEntry(launcherFork, model.CGroupContext{}, nil))

		// Mismatched procfs fallback for pid 4 (FileEvent.Inode overwritten with 300).
		procfsNode := resolver.NewProcessCacheEntry(model.PIDContext{Pid: 4, Tid: 4})
		procfsNode.PPid = 3
		procfsNode.FileEvent.PathnameStr = "/usr/local/bin/node"
		procfsNode.FileEvent.BasenameStr = "node"
		procfsNode.FileEvent.Inode = 300
		procfsNode.IsParentMissing = true
		procfsNode.IsProcfsInodeMismatched = true
		procfsNode.SetExecParent(launcherFork.ProcessCacheEntry)
		resolver.insertEntry(procfsNode, model.CGroupContext{}, model.ProcessCacheEntryFromProcFS)

		// Reparenting clears IsParentMissing, but must not erase the procfs inode mismatch.
		resolver.TryReparentFromKernelPPid(procfsNode, 1, nil)
		require.Same(t, initEv.ProcessCacheEntry, procfsNode.Ancestor)
		require.False(t, procfsNode.IsParentMissing)
		require.True(t, procfsNode.IsProcfsInodeMismatched)

		// Delayed exec event with ExecInode == 300 must still skip procfsNode.
		npxExec := newFakeExecEvent(1, 4, 400, resolver)
		npxExec.PIDContext.ExecInode = 300
		npxExec.ProcessCacheEntry.FileEvent.PathnameStr = "/usr/local/lib/node_modules/npm/bin/npx-cli.js"
		npxExec.ProcessCacheEntry.FileEvent.BasenameStr = "npx-cli.js"
		require.NoError(t, resolver.AddExecEntry(npxExec, model.CGroupContext{}))

		assert.Same(t, initEv.ProcessCacheEntry, npxExec.ProcessCacheEntry.Ancestor)
		require.NotNil(t, npxExec.ProcessCacheEntry.Parent)
		assert.Equal(t, uint32(1), npxExec.ProcessCacheEntry.Parent.Pid)
		assert.True(t, npxExec.ProcessCacheEntry.IsExec)
		assert.False(t, npxExec.ProcessCacheEntry.IsExecExec)
		assert.True(t, npxExec.ProcessCacheEntry.IsParentMissing)
		assert.True(t, initEv.ProcessCacheEntry.StopExecutionTime.IsZero())
		assert.False(t, procfsNode.StopExecutionTime.IsZero())
		assertChildrenConsistency(t, resolver)
	})

	t.Run("procfs-fallback-unresolved-inode-keeps-same-pid-parent", func(t *testing.T) {
		resolver, err := newResolver()
		require.NoError(t, err)

		initEv := newFakeForkEvent(0, 1, 100, resolver)
		initEv.ProcessCacheEntry.SetAsExec()
		require.NoError(t, resolver.AddForkEntry(initEv, model.CGroupContext{}, nil))

		parentFork := newFakeForkEvent(1, 3, 100, resolver)
		require.NoError(t, resolver.AddForkEntry(parentFork, model.CGroupContext{}, nil))

		// Simulate a /proc fallback created with inode=0 where RetrieveFileFieldsFromProcfs
		// failed, leaving FileEvent.Inode == 0 while PathnameStr/BasenameStr were resolved.
		procfsPython := resolver.NewProcessCacheEntry(model.PIDContext{Pid: 4, Tid: 4})
		procfsPython.PPid = 3
		procfsPython.FileEvent.PathnameStr = "/usr/bin/python3"
		procfsPython.FileEvent.BasenameStr = "python3"
		procfsPython.FileEvent.Inode = 0
		procfsPython.SetExecParent(parentFork.ProcessCacheEntry)
		resolver.insertEntry(procfsPython, model.CGroupContext{}, model.ProcessCacheEntryFromProcFS)

		// A normal exec by python3 must keep procfsPython as its parent instead of dropping it.
		shellExec := newFakeExecEvent(3, 4, 600, resolver)
		shellExec.PIDContext.ExecInode = 500
		shellExec.ProcessCacheEntry.FileEvent.PathnameStr = "/bin/sh"
		shellExec.ProcessCacheEntry.FileEvent.BasenameStr = "sh"
		require.NoError(t, resolver.AddExecEntry(shellExec, model.CGroupContext{}))

		assert.Same(t, procfsPython, shellExec.ProcessCacheEntry.Ancestor)
		require.NotNil(t, shellExec.ProcessCacheEntry.Parent)
		assert.Equal(t, uint32(4), shellExec.ProcessCacheEntry.Parent.Pid)
		assert.Equal(t, "python3", shellExec.ProcessCacheEntry.Parent.FileEvent.BasenameStr)
		assert.True(t, shellExec.ProcessCacheEntry.IsExec)
		assert.True(t, shellExec.ProcessCacheEntry.IsExecExec)
		assert.False(t, procfsPython.StopExecutionTime.IsZero())
		assertChildrenConsistency(t, resolver)
	})

	t.Run("reconciles-ppid-with-cross-pid-ancestor", func(t *testing.T) {
		t.Run("prefers-cached-event-ppid-over-stale-procfs-ancestor", func(t *testing.T) {
			resolver, err := newResolver()
			require.NoError(t, err)

			initEv := newFakeForkEvent(0, 1, 100, resolver)
			initEv.ProcessCacheEntry.SetAsExec()
			require.NoError(t, resolver.AddForkEntry(initEv, model.CGroupContext{}, nil))

			staleParent := newFakeForkEvent(1, 3, 100, resolver)
			require.NoError(t, resolver.AddForkEntry(staleParent, model.CGroupContext{}, nil))

			// Mismatched procfs fallback still attached to staleParent (pid 3).
			procfsNode := resolver.NewProcessCacheEntry(model.PIDContext{Pid: 4, Tid: 4})
			procfsNode.PPid = 3
			procfsNode.FileEvent.PathnameStr = "/usr/local/bin/node"
			procfsNode.FileEvent.Inode = 300
			procfsNode.IsParentMissing = true
			procfsNode.IsProcfsInodeMismatched = true
			procfsNode.SetExecParent(staleParent.ProcessCacheEntry)
			resolver.insertEntry(procfsNode, model.CGroupContext{}, model.ProcessCacheEntryFromProcFS)

			// Incoming exec reports kernel PPid == 1 (reparented to init).
			npxExec := newFakeExecEvent(1, 4, 400, resolver)
			npxExec.PIDContext.ExecInode = 300
			require.NoError(t, resolver.AddExecEntry(npxExec, model.CGroupContext{}))

			assert.Same(t, initEv.ProcessCacheEntry, npxExec.ProcessCacheEntry.Ancestor)
			require.NotNil(t, npxExec.ProcessCacheEntry.Parent)
			assert.Equal(t, uint32(1), npxExec.ProcessCacheEntry.Parent.Pid)
			assert.Equal(t, uint32(1), npxExec.ProcessCacheEntry.PPid)
			assertChildrenConsistency(t, resolver)
		})

		t.Run("aligns-ppid-to-fallback-ancestor-when-event-ppid-missing-from-cache", func(t *testing.T) {
			resolver, err := newResolver()
			require.NoError(t, err)

			initEv := newFakeForkEvent(0, 1, 100, resolver)
			initEv.ProcessCacheEntry.SetAsExec()
			require.NoError(t, resolver.AddForkEntry(initEv, model.CGroupContext{}, nil))

			// Mismatched procfs fallback attached to init (pid 1) after pid 3 exited and left cache.
			procfsNode := resolver.NewProcessCacheEntry(model.PIDContext{Pid: 4, Tid: 4})
			procfsNode.PPid = 1
			procfsNode.FileEvent.PathnameStr = "/usr/local/bin/node"
			procfsNode.FileEvent.Inode = 300
			procfsNode.IsParentMissing = true
			procfsNode.IsProcfsInodeMismatched = true
			procfsNode.SetExecParent(initEv.ProcessCacheEntry)
			resolver.insertEntry(procfsNode, model.CGroupContext{}, model.ProcessCacheEntryFromProcFS)

			// Delayed exec still carries old PPid == 3, which is no longer in entryCache.
			npxExec := newFakeExecEvent(3, 4, 400, resolver)
			npxExec.PIDContext.ExecInode = 300
			require.NoError(t, resolver.AddExecEntry(npxExec, model.CGroupContext{}))

			assert.Same(t, initEv.ProcessCacheEntry, npxExec.ProcessCacheEntry.Ancestor)
			require.NotNil(t, npxExec.ProcessCacheEntry.Parent)
			assert.Equal(t, uint32(1), npxExec.ProcessCacheEntry.Parent.Pid)
			assert.Equal(t, uint32(1), npxExec.ProcessCacheEntry.PPid)
			assertChildrenConsistency(t, resolver)
		})
	})

	t.Run("distinguishes-out-of-order-exec-from-lost-intermediate-exec", func(t *testing.T) {
		t.Run("lost-intermediate-exec-after-procfs-read-keeps-ancestor", func(t *testing.T) {
			resolver, err := newResolver()
			require.NoError(t, err)

			initEv := newFakeForkEvent(0, 1, 100, resolver)
			initEv.ProcessCacheEntry.SetAsExec()
			require.NoError(t, resolver.AddForkEntry(initEv, model.CGroupContext{}, nil))

			parentFork := newFakeForkEvent(1, 3, 100, resolver)
			require.NoError(t, resolver.AddForkEntry(parentFork, model.CGroupContext{}, nil))

			procfsReadTime := time.Now()

			// Clean procfs fallback for running /bin/bash (inode 100) observed at procfsReadTime.
			procfsBash := resolver.NewProcessCacheEntry(model.PIDContext{Pid: 4, Tid: 4})
			procfsBash.PPid = 3
			procfsBash.FileEvent.PathnameStr = "/bin/bash"
			procfsBash.FileEvent.BasenameStr = "bash"
			procfsBash.FileEvent.Inode = 100
			procfsBash.ProcfsReadTime = procfsReadTime
			procfsBash.SetExecParent(parentFork.ProcessCacheEntry)
			resolver.insertEntry(procfsBash, model.CGroupContext{}, model.ProcessCacheEntryFromProcFS)

			// Later exec of /usr/bin/curl after a dropped intermediate exec (/usr/bin/env, inode 200).
			curlExec := newFakeExecEvent(3, 4, 300, resolver)
			curlExec.PIDContext.ExecInode = 200
			curlExec.ProcessCacheEntry.ExecTime = time.Unix(0, resolver.timeResolver.ComputeMonotonicTimestamp(procfsReadTime.Add(5*time.Second)))
			curlExec.ProcessCacheEntry.FileEvent.PathnameStr = "/usr/bin/curl"
			curlExec.ProcessCacheEntry.FileEvent.BasenameStr = "curl"
			require.NoError(t, resolver.AddExecEntry(curlExec, model.CGroupContext{}))

			// bash must remain in curl's ancestry with IsParentMissing=true (like TestExecLostExec).
			assert.Same(t, procfsBash, curlExec.ProcessCacheEntry.Ancestor)
			require.NotNil(t, curlExec.ProcessCacheEntry.Parent)
			assert.Equal(t, uint32(4), curlExec.ProcessCacheEntry.Parent.Pid)
			assert.Equal(t, "bash", curlExec.ProcessCacheEntry.Parent.FileEvent.BasenameStr)
			assert.True(t, curlExec.ProcessCacheEntry.IsExec)
			assert.True(t, curlExec.ProcessCacheEntry.IsExecExec)
			assert.True(t, curlExec.ProcessCacheEntry.IsParentMissing)
			assert.False(t, procfsBash.StopExecutionTime.IsZero())
			assert.Equal(t, int64(1), resolver.inodeErrStats[inodeErrTagExecParentMissing].Load())
			assertChildrenConsistency(t, resolver)
		})

		t.Run("out-of-order-exec-before-procfs-read-skips-procfs-fallback", func(t *testing.T) {
			resolver, err := newResolver()
			require.NoError(t, err)

			initEv := newFakeForkEvent(0, 1, 100, resolver)
			initEv.ProcessCacheEntry.SetAsExec()
			require.NoError(t, resolver.AddForkEntry(initEv, model.CGroupContext{}, nil))

			parentFork := newFakeForkEvent(1, 3, 100, resolver)
			require.NoError(t, resolver.AddForkEntry(parentFork, model.CGroupContext{}, nil))

			procfsReadTime := time.Now()

			// /proc fallback created with inode=0 after pid 4 had already exec'd node (inode 500).
			procfsNode := resolver.NewProcessCacheEntry(model.PIDContext{Pid: 4, Tid: 4})
			procfsNode.PPid = 3
			procfsNode.FileEvent.PathnameStr = "/usr/local/bin/node"
			procfsNode.FileEvent.BasenameStr = "node"
			procfsNode.FileEvent.Inode = 500
			procfsNode.ProcfsReadTime = procfsReadTime
			procfsNode.SetExecParent(parentFork.ProcessCacheEntry)
			resolver.insertEntry(procfsNode, model.CGroupContext{}, model.ProcessCacheEntryFromProcFS)

			// Earlier exec event for npx-cli.js (before procfsReadTime) arrives out of order.
			npxExec := newFakeExecEvent(3, 4, 400, resolver)
			npxExec.PIDContext.ExecInode = 300
			npxExec.ProcessCacheEntry.ExecTime = time.Unix(0, resolver.timeResolver.ComputeMonotonicTimestamp(procfsReadTime.Add(-5*time.Second)))
			npxExec.ProcessCacheEntry.FileEvent.PathnameStr = "/usr/local/lib/node_modules/npm/bin/npx-cli.js"
			npxExec.ProcessCacheEntry.FileEvent.BasenameStr = "npx-cli.js"
			require.NoError(t, resolver.AddExecEntry(npxExec, model.CGroupContext{}))

			assert.Same(t, parentFork.ProcessCacheEntry, npxExec.ProcessCacheEntry.Ancestor)
			assert.True(t, npxExec.ProcessCacheEntry.IsExec)
			assert.False(t, npxExec.ProcessCacheEntry.IsExecExec)
			assert.True(t, npxExec.ProcessCacheEntry.IsParentMissing)
			assert.True(t, parentFork.ProcessCacheEntry.StopExecutionTime.IsZero())
			assert.False(t, procfsNode.StopExecutionTime.IsZero())
			assertChildrenConsistency(t, resolver)
		})

		t.Run("later-exec-after-mismatched-procfs-read-keeps-ancestor", func(t *testing.T) {
			resolver, err := newResolver()
			require.NoError(t, err)

			initEv := newFakeForkEvent(0, 1, 100, resolver)
			initEv.ProcessCacheEntry.SetAsExec()
			require.NoError(t, resolver.AddForkEntry(initEv, model.CGroupContext{}, nil))

			parentFork := newFakeForkEvent(1, 3, 100, resolver)
			require.NoError(t, resolver.AddForkEntry(parentFork, model.CGroupContext{}, nil))

			procfsReadTime := time.Now()

			// Mismatched /proc fallback that observed /usr/local/bin/node at procfsReadTime
			// (e.g. node's own exec event was dropped, so node stayed in entryCache[4]).
			procfsNode := resolver.NewProcessCacheEntry(model.PIDContext{Pid: 4, Tid: 4})
			procfsNode.PPid = 3
			procfsNode.FileEvent.PathnameStr = "/usr/local/bin/node"
			procfsNode.FileEvent.BasenameStr = "node"
			procfsNode.FileEvent.Inode = 300
			procfsNode.IsParentMissing = true
			procfsNode.IsProcfsInodeMismatched = true
			procfsNode.ProcfsReadTime = procfsReadTime
			procfsNode.SetExecParent(parentFork.ProcessCacheEntry)
			resolver.insertEntry(procfsNode, model.CGroupContext{}, model.ProcessCacheEntryFromProcFS)

			// Later in-place execve("/bin/sh") by node strictly after procfsReadTime.
			shellExec := newFakeExecEvent(3, 4, 600, resolver)
			shellExec.PIDContext.ExecInode = 500
			shellExec.ProcessCacheEntry.ExecTime = time.Unix(0, resolver.timeResolver.ComputeMonotonicTimestamp(procfsReadTime.Add(5*time.Second)))
			shellExec.ProcessCacheEntry.FileEvent.PathnameStr = "/bin/sh"
			shellExec.ProcessCacheEntry.FileEvent.BasenameStr = "sh"
			require.NoError(t, resolver.AddExecEntry(shellExec, model.CGroupContext{}))

			// node must be preserved as sh's parent so node -> sh detections still fire.
			assert.Same(t, procfsNode, shellExec.ProcessCacheEntry.Ancestor)
			require.NotNil(t, shellExec.ProcessCacheEntry.Parent)
			assert.Equal(t, uint32(4), shellExec.ProcessCacheEntry.Parent.Pid)
			assert.Equal(t, "node", shellExec.ProcessCacheEntry.Parent.FileEvent.BasenameStr)
			assert.True(t, shellExec.ProcessCacheEntry.IsExec)
			assert.True(t, shellExec.ProcessCacheEntry.IsExecExec)
			assert.True(t, shellExec.ProcessCacheEntry.IsParentMissing)
			assert.False(t, procfsNode.StopExecutionTime.IsZero())
			assertChildrenConsistency(t, resolver)
		})
	})

	t.Run("exec-bomb-guard-respects-pre-exec-inode-mismatch", func(t *testing.T) {
		t.Run("does-not-collapse-A-B-A-when-pre-exec-inode-mismatches", func(t *testing.T) {
			resolver, err := newResolver()
			require.NoError(t, err)

			initEv := newFakeForkEvent(0, 1, 100, resolver)
			initEv.ProcessCacheEntry.SetAsExec()
			require.NoError(t, resolver.AddForkEntry(initEv, model.CGroupContext{}, nil))

			parentFork := newFakeForkEvent(1, 3, 100, resolver)
			require.NoError(t, resolver.AddForkEntry(parentFork, model.CGroupContext{}, nil))

			childFork := newFakeForkEvent(3, 4, 100, resolver)
			childFork.PIDContext.ExecInode = 100
			require.NoError(t, resolver.AddForkEntry(childFork, model.CGroupContext{}, nil))

			// First exec of binary A (inode 200).
			execA1 := newFakeExecEvent(3, 4, 200, resolver)
			execA1.PIDContext.ExecInode = 100
			execA1.ProcessCacheEntry.FileEvent.PathnameStr = "/bin/sh"
			execA1.ProcessCacheEntry.FileEvent.BasenameStr = "sh"
			require.NoError(t, resolver.AddExecEntry(execA1, model.CGroupContext{}))

			// Mismatched procfs fallback stacked on top of execA1 (e.g. from missing intermediate B).
			procfsNode := resolver.NewProcessCacheEntry(model.PIDContext{Pid: 4, Tid: 4})
			procfsNode.PPid = 3
			procfsNode.FileEvent.PathnameStr = "/usr/bin/helper"
			procfsNode.FileEvent.BasenameStr = "helper"
			procfsNode.FileEvent.Inode = 300
			procfsNode.IsParentMissing = true
			procfsNode.IsProcfsInodeMismatched = true
			procfsNode.SetExecParent(execA1.ProcessCacheEntry)
			resolver.insertEntry(procfsNode, model.CGroupContext{}, model.ProcessCacheEntryFromProcFS)

			// Second exec of identical binary A (inode 200), but pre-exec inode identifies B (300).
			execA2 := newFakeExecEvent(3, 4, 200, resolver)
			execA2.PIDContext.ExecInode = 300
			execA2.ProcessCacheEntry.FileEvent.PathnameStr = "/bin/sh"
			execA2.ProcessCacheEntry.FileEvent.BasenameStr = "sh"
			require.True(t, execA1.ProcessCacheEntry.Equals(execA2.ProcessCacheEntry))
			require.NoError(t, resolver.AddExecEntry(execA2, model.CGroupContext{}))

			// Must not collapse into execA1; must preserve IsParentMissing and link execA2 under execA1.
			assert.Same(t, execA2.ProcessCacheEntry, resolver.entryCache[4])
			assert.Same(t, execA1.ProcessCacheEntry, execA2.ProcessCacheEntry.Ancestor)
			assert.True(t, execA2.ProcessCacheEntry.IsExec)
			assert.True(t, execA2.ProcessCacheEntry.IsExecExec)
			assert.True(t, execA2.ProcessCacheEntry.IsParentMissing)
			assert.False(t, execA1.ProcessCacheEntry.StopExecutionTime.IsZero())
			assert.False(t, procfsNode.StopExecutionTime.IsZero())
			assert.Equal(t, int64(1), resolver.inodeErrStats[inodeErrTagExecParentMissing].Load())
			assertChildrenConsistency(t, resolver)
		})

		t.Run("collapses-true-exec-bomb-when-pre-exec-inode-matches", func(t *testing.T) {
			resolver, err := newResolver()
			require.NoError(t, err)

			initEv := newFakeForkEvent(0, 1, 100, resolver)
			initEv.ProcessCacheEntry.SetAsExec()
			require.NoError(t, resolver.AddForkEntry(initEv, model.CGroupContext{}, nil))

			parentFork := newFakeForkEvent(1, 3, 100, resolver)
			require.NoError(t, resolver.AddForkEntry(parentFork, model.CGroupContext{}, nil))

			childFork := newFakeForkEvent(3, 4, 100, resolver)
			childFork.PIDContext.ExecInode = 100
			require.NoError(t, resolver.AddForkEntry(childFork, model.CGroupContext{}, nil))

			execA1 := newFakeExecEvent(3, 4, 200, resolver)
			execA1.PIDContext.ExecInode = 100
			execA1.ProcessCacheEntry.FileEvent.PathnameStr = "/bin/sh"
			execA1.ProcessCacheEntry.FileEvent.BasenameStr = "sh"
			require.NoError(t, resolver.AddExecEntry(execA1, model.CGroupContext{}))

			procfsNode := resolver.NewProcessCacheEntry(model.PIDContext{Pid: 4, Tid: 4})
			procfsNode.PPid = 3
			procfsNode.FileEvent.PathnameStr = "/usr/bin/other"
			procfsNode.FileEvent.Inode = 200
			procfsNode.IsParentMissing = true
			procfsNode.IsProcfsInodeMismatched = true
			procfsNode.SetExecParent(execA1.ProcessCacheEntry)
			resolver.insertEntry(procfsNode, model.CGroupContext{}, model.ProcessCacheEntryFromProcFS)

			// Identical binary A re-execing itself with matching pre-exec inode (200).
			execA2 := newFakeExecEvent(3, 4, 200, resolver)
			execA2.PIDContext.ExecInode = 200
			execA2.ProcessCacheEntry.FileEvent.PathnameStr = "/bin/sh"
			execA2.ProcessCacheEntry.FileEvent.BasenameStr = "sh"
			require.True(t, execA1.ProcessCacheEntry.Equals(execA2.ProcessCacheEntry))
			require.NoError(t, resolver.AddExecEntry(execA2, model.CGroupContext{}))

			// Collapses into execA1 and restores execA1 in entryCache[4].
			assert.Same(t, execA1.ProcessCacheEntry, resolver.entryCache[4])
			assert.Equal(t, execA2.ProcessCacheEntry.ExecTime, execA1.ProcessCacheEntry.ExecTime)
			assert.False(t, execA1.ProcessCacheEntry.IsParentMissing)
			assert.False(t, procfsNode.StopExecutionTime.IsZero())
			assert.Equal(t, int64(0), resolver.inodeErrStats[inodeErrTagExecParentMissing].Load())
			assertChildrenConsistency(t, resolver)
		})
	})
}

func TestSameExecutableImage(t *testing.T) {
	makeEntry := func(inode uint64, pathname, basename string) *model.ProcessCacheEntry {
		e := model.NewProcessCacheEntry()
		e.FileEvent.Inode = inode
		e.FileEvent.PathnameStr = pathname
		e.FileEvent.BasenameStr = basename
		return e
	}

	tests := []struct {
		name         string
		prev         *model.ProcessCacheEntry
		current      *model.ProcessCacheEntry
		currentInode uint64
		want         bool
	}{
		{
			name:         "matching-regular-path",
			prev:         makeEntry(500, "/usr/bin/node", "node"),
			current:      makeEntry(300, "/usr/bin/node", "node"),
			currentInode: 500,
			want:         true,
		},
		{
			name:         "different-regular-path",
			prev:         makeEntry(500, "/usr/bin/node", "node"),
			current:      makeEntry(300, "/bin/sh", "sh"),
			currentInode: 500,
			want:         false,
		},
		{
			name:         "unlinked-on-disk-executable",
			prev:         makeEntry(500, "/tmp/app", "app"),
			current:      makeEntry(300, "/tmp/app (deleted)", "app (deleted)"),
			currentInode: 500,
			want:         true,
		},
		{
			name:         "fileless-memfd-deleted-suffix",
			prev:         makeEntry(500, "", "memfd:script"),
			current:      makeEntry(300, "", "memfd:script (deleted)"),
			currentInode: 500,
			want:         true,
		},
		{
			name:         "fileless-memfd-different-name",
			prev:         makeEntry(500, "", "memfd:script"),
			current:      makeEntry(300, "", "memfd:other (deleted)"),
			currentInode: 500,
			want:         false,
		},
		{
			name:         "zero-current-inode",
			prev:         makeEntry(0, "/usr/bin/node", "node"),
			current:      makeEntry(300, "/usr/bin/node", "node"),
			currentInode: 0,
			want:         false,
		},
		{
			name:         "inode-mismatch",
			prev:         makeEntry(500, "/usr/bin/node", "node"),
			current:      makeEntry(300, "/usr/bin/node", "node"),
			currentInode: 501,
			want:         false,
		},
		{
			name:         "deleted-suffix-only-basename-does-not-match-empty",
			prev:         makeEntry(500, "", ""),
			current:      makeEntry(300, "", " (deleted)"),
			currentInode: 500,
			want:         false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, sameExecutableImage(tc.prev, tc.current, tc.currentInode))
		})
	}
}
