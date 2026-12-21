// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package inuse

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/sbom/usage"
	"github.com/DataDog/datadog-agent/pkg/security/metrics"
	cgroupModel "github.com/DataDog/datadog-agent/pkg/security/resolvers/cgroup/model"
	"github.com/DataDog/datadog-agent/pkg/security/secl/containerutils"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/security/tests/statsdclient"
)

const (
	containerID = "c1"
	imageID     = "sha256:abc"
	rootMount   = 42
	otherMount  = 43 // another mount of the namespace of the container
)

// testRecorder returns a recorder of the host and of the containers, whose
// image image names and whose root mount is rootMount, the reports it sends,
// and the clock it reads.
func testRecorder(t *testing.T, image func(string) (string, bool)) (*Recorder, *[]*usage.Report, *time.Time) {
	t.Helper()
	var sent []*usage.Report
	cfg := DefaultConfig()
	cfg.Host = true
	var root syscall.Stat_t
	require.NoError(t, syscall.Stat(fmt.Sprintf("/proc/%d/root", os.Getpid()), &root))
	r := newRecorder(cfg, image, func(report *usage.Report) bool { sent = append(sent, report); return true }, t.TempDir(), root.Dev, root.Ino, false)
	now := time.Unix(1700000000, 0)
	r.now = func() time.Time { return now }
	r.readRoot = func(string, uint32, uint32) containerRoot {
		return containerRoot{mountID: rootMount, mounts: []uint32{rootMount, otherMount}, upper: "/layers/c1/fs"}
	}
	r.upperDatabases = func(string) bool { return false }
	return r, &sent, &now
}

func knownImage(string) (string, bool) { return imageID, true }

// containerRun returns a process of the container and a file it runs.
func containerRun(p string) (*model.ProcessContext, *model.FileEvent) {
	pc := &model.ProcessContext{}
	pc.Pid = uint32(os.Getpid())
	pc.ContainerContext.ContainerID = containerutils.ContainerID(containerID)
	pc.Source = model.ProcessCacheEntryFromEvent
	pc.UID, pc.EUID = 1000, 1000
	file := &model.FileEvent{}
	file.SetPathnameStr(p)
	file.Mode = syscall.S_IFREG | 0755
	file.MountID = rootMount
	return pc, file
}

// keysOf returns the keys of the files at paths, sorted.
func keysOf(paths ...string) []uint64 {
	var keys []uint64
	for _, p := range paths {
		keys = append(keys, usage.AppendKeys(nil, p)...)
	}
	slices.Sort(keys)
	return keys
}

func TestRecordContainer(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	pc, file := containerRun("/usr/bin/bash")
	pc.EUID = 0
	r.RecordRun(pc, file)
	r.Forward(*now)

	require.Len(t, *sent, 1)
	report := (*sent)[0]
	require.NoError(t, report.Validate())
	assert.Equal(t, usage.KeyImage, report.KeyKind)
	assert.Equal(t, imageID, report.ImageID)
	assert.Equal(t, []string{containerID}, report.ContainerIDs)
	assert.Equal(t, keysOf("/usr/bin/bash"), report.Keys)
	assert.Equal(t, []int64{now.Unix()}, report.LastSeen)
	assert.Equal(t, []uint8{usage.FlagRoot}, report.Flags)
	assert.Equal(t, now.Unix(), report.ObservedSince)

	// An unchanged run reports nothing more.
	r.RecordRun(pc, file)
	r.Forward(*now)
	assert.Len(t, *sent, 1)
}

func TestRecordOpenGates(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)

	pc, data := containerRun("/usr/share/zoneinfo/UTC")
	data.Mode = syscall.S_IFREG | 0644
	r.RecordOpen(pc, data)

	_, lib := containerRun("/usr/lib/x86_64-linux-gnu/libc.so.6")
	lib.Mode = syscall.S_IFREG | 0644
	reader, _ := containerRun("")
	reader.Comm = "ldconfig"
	r.RecordOpen(reader, lib)
	r.RecordOpen(pc, lib)

	r.Forward(*now)
	require.Len(t, *sent, 1)
	assert.Equal(t, keysOf("/usr/lib/x86_64-linux-gnu/libc.so.6"), (*sent)[0].Keys)
}

func TestRecordWaitsForWorkloadAndRoot(t *testing.T) {
	image, known := "", false
	r, sent, now := testRecorder(t, func(string) (string, bool) { return image, known })
	pc, file := containerRun("/usr/bin/bash")

	r.RecordRun(pc, file)
	r.Forward(*now)
	require.Len(t, *sent, 0, "a container of unknown image reports nothing")
	assert.Equal(t, 1, r.Stats().PendingRecords)

	image, known = imageID, true
	r.retryPending(*now)
	r.Forward(*now)
	require.Len(t, *sent, 1)
	assert.Equal(t, keysOf("/usr/bin/bash"), (*sent)[0].Keys)
	assert.Equal(t, 0, r.Stats().PendingRecords)
}

func TestRecordContainerOfUnknownImage(t *testing.T) {
	r, sent, now := testRecorder(t, func(string) (string, bool) { return "", true })
	pc, file := containerRun("/usr/bin/bash")
	r.RecordRun(pc, file)
	r.Forward(*now)
	require.Len(t, *sent, 1)
	assert.Equal(t, usage.KeyContainer, (*sent)[0].KeyKind)
	assert.Equal(t, []string{containerID}, (*sent)[0].ContainerIDs)
	require.NoError(t, (*sent)[0].Validate())
}

func TestRecordSkipsOtherMounts(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	pc, file := containerRun("/usr/bin/bash")
	file.MountID = otherMount
	r.RecordRun(pc, file)
	r.Forward(*now)
	require.Len(t, *sent, 1, "a new workload reports its start")
	assert.Empty(t, (*sent)[0].Keys)
}

// TestRecordMountsOfRoot checks that a file counts on the root mount, on mount
// 0, which statx leaves on kernels before 5.8, and on a mount outside the
// namespace of the container, as a nested namespace copies the root.
func TestRecordMountsOfRoot(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	for p, mount := range map[string]uint32{"/usr/bin/bash": rootMount, "/usr/lib/libc.so.6": 0, "/usr/bin/nginx": 77} {
		pc, file := containerRun(p)
		file.MountID = mount
		r.RecordRun(pc, file)
	}
	r.Forward(*now)
	require.Len(t, *sent, 1)
	assert.Equal(t, keysOf("/usr/bin/bash", "/usr/lib/libc.so.6", "/usr/bin/nginx"), (*sent)[0].Keys)
}

// TestRecordDrift checks that the files of the upper layer of a container
// count for its image until its package databases change, while the files of
// the image count all along, and bytecode counts for its source.
func TestRecordDrift(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	inLayer := false
	r.upperDatabases = func(string) bool { return inLayer }
	run := func(p string, layer int32) {
		pc, file := containerRun(p)
		file.Flags = layer
		r.RecordRun(pc, file)
	}

	run("/usr/bin/copied-up", model.UpperLayer)
	inLayer = true
	*now = now.Add(driftCheckInterval)
	run("/usr/bin/installed", model.UpperLayer)
	run("/usr/bin/bash", model.LowerLayer)
	run("/usr/lib/python3/dist-packages/six/__pycache__/six.cpython-312.pyc", model.UpperLayer)
	r.Forward(*now)

	require.Len(t, *sent, 1)
	assert.Equal(t, keysOf("/usr/bin/copied-up", "/usr/bin/bash", "/usr/lib/python3/dist-packages/six/six.py"), (*sent)[0].Keys)
	assert.Equal(t, 1, r.Stats().Drifted)
}

// TestRecordDriftOfReplay checks that a run of a file of no layer, as a replay
// gives, counts as of the upper layer when the file lies there, those that
// wait for the image of the container included.
func TestRecordDriftOfReplay(t *testing.T) {
	image, known := "", false
	r, sent, now := testRecorder(t, func(string) (string, bool) { return image, known })
	r.upperDatabases = func(string) bool { return true }
	upgraded := filepath.Join(r.hostRoot, "/layers/c1/fs/usr/lib/libssl.so.3")
	require.NoError(t, os.MkdirAll(filepath.Dir(upgraded), 0o755))
	require.NoError(t, os.WriteFile(upgraded, nil, 0o644))

	for _, p := range []string{"/usr/lib/libssl.so.3", "/usr/bin/bash"} {
		r.RecordRun(containerRun(p))
	}
	image, known = imageID, true
	r.retryPending(*now)
	r.RecordRun(containerRun("/usr/lib/libssl.so.3"))
	r.Forward(*now)

	require.Len(t, *sent, 1)
	assert.Equal(t, keysOf("/usr/bin/bash"), (*sent)[0].Keys)
}

// TestRecordDriftAtFirstSight checks that a container whose upper layer
// already holds package databases, as one that installed packages before
// system-probe started, drifts from its first record, those that wait for its
// image included.
func TestRecordDriftAtFirstSight(t *testing.T) {
	image, known := "", false
	r, sent, now := testRecorder(t, func(string) (string, bool) { return image, known })
	r.upperDatabases = func(string) bool { return true }
	for p, layer := range map[string]int32{
		"/usr/bin/installed": model.UpperLayer,
		"/usr/bin/bash":      model.LowerLayer,
		"/usr/lib/python3/dist-packages/six/__pycache__/six.cpython-312.pyc": model.UpperLayer,
	} {
		pc, file := containerRun(p)
		file.Flags = layer
		r.RecordRun(pc, file)
	}
	image, known = imageID, true
	r.retryPending(*now)
	r.Forward(*now)

	require.Len(t, *sent, 1)
	assert.Equal(t, keysOf("/usr/bin/bash", "/usr/lib/python3/dist-packages/six/six.py"), (*sent)[0].Keys)
}

// TestRecordNodeBound checks that at the bound of the node, the workload whose
// containers are gone goes for the keys of another, after its last report.
func TestRecordNodeBound(t *testing.T) {
	r, sent, now := testRecorder(t, func(id string) (string, bool) { return "sha256:" + id, true })
	r.cfg.NodeKeys = 2
	run := func(container, p string) {
		pc, file := containerRun(p)
		pc.ContainerContext.ContainerID = containerutils.ContainerID(container)
		r.RecordRun(pc, file)
	}
	run("gone", "/usr/bin/a")
	run("gone", "/usr/bin/b")
	cg := cgroupModel.NewCacheEntry(model.ContainerContext{ContainerID: "gone"}, model.CGroupContext{}, 0)
	r.OnCGroupDeleted(cg, nil)

	run("new", "/usr/bin/c")
	r.Forward(*now)
	require.Len(t, *sent, 2)
	assert.Equal(t, "sha256:gone", (*sent)[0].ImageID, "the image let go reports first")
	assert.Equal(t, keysOf("/usr/bin/a", "/usr/bin/b"), (*sent)[0].Keys)
	assert.Equal(t, keysOf("/usr/bin/c"), (*sent)[1].Keys)
	assert.False(t, (*sent)[1].Truncated)
	assert.Equal(t, 1, r.Stats().Keys)
}

// TestRecordPendingAtEnd checks that the records of a container that ends
// before the next retry count, and that a container whose records went for the
// bound reports itself truncated.
func TestRecordPendingAtEnd(t *testing.T) {
	image, known := "", false
	r, sent, now := testRecorder(t, func(string) (string, bool) { return image, known })
	for _, p := range []string{"/usr/bin/a", "/usr/bin/b"} {
		pc, file := containerRun(p)
		r.RecordRun(pc, file)
	}
	r.containers.Values()[0].truncated = true

	image, known = imageID, true
	cg := cgroupModel.NewCacheEntry(model.ContainerContext{ContainerID: containerID}, model.CGroupContext{}, 0)
	r.OnCGroupDeleted(cg, nil)
	r.Forward(*now)
	require.Len(t, *sent, 1)
	assert.Equal(t, keysOf("/usr/bin/a", "/usr/bin/b"), (*sent)[0].Keys)
	assert.True(t, (*sent)[0].Truncated)
}

// TestRecordHeldUntilRelease checks that the reports wait for the settle loop
// to pass releaseDelay after the release, and keep going once it did, through
// a clock that steps back.
func TestRecordHeldUntilRelease(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	r.held.Store(true)
	pc, file := containerRun("/usr/bin/bash")
	r.RecordRun(pc, file)
	r.Forward(*now)
	assert.Empty(t, *sent)

	r.Release()
	r.settle(now.Add(settleDelay))
	r.Forward(now.Add(settleDelay))
	assert.Empty(t, *sent, "sent before the opens queued at the release settled")
	r.settle(now.Add(releaseDelay - time.Nanosecond))
	*now = now.Add(releaseDelay)
	r.Forward(*now)
	assert.Empty(t, *sent, "sent before the settle loop passed the end of the hold")

	r.settle(*now)
	r.Forward(*now)
	require.Len(t, *sent, 1)
	assert.Equal(t, keysOf("/usr/bin/bash"), (*sent)[0].Keys)

	*now = now.Add(-time.Minute)
	_, ls := containerRun("/usr/bin/ls")
	r.RecordRun(pc, ls)
	r.Forward(*now)
	assert.Len(t, *sent, 2, "held again after the clock stepped back")
}

// TestRecordHoldLapses checks that a hold the settle loop leaves in place lapses
// a ForwardInterval after releaseAt.
func TestRecordHoldLapses(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	r.held.Store(true)
	pc, file := containerRun("/usr/bin/bash")
	r.RecordRun(pc, file)
	r.Release()
	end := now.Add(releaseDelay)
	r.Forward(end.Add(r.cfg.ForwardInterval - time.Nanosecond))
	assert.Empty(t, *sent)
	r.Forward(end.Add(r.cfg.ForwardInterval))
	assert.Len(t, *sent, 1)

	*now = end.Add(r.cfg.ForwardInterval)
	var replayed []*usage.Report
	r.Replay(func(report *usage.Report) { replayed = append(replayed, report) })
	assert.Len(t, replayed, 1, "the replay waited past the lapse")
}

// TestRecordHoldBypassedAtEnd checks that the last report of a workload that
// goes, at the end of its container or at its eviction, leaves during the
// hold.
func TestRecordHoldBypassedAtEnd(t *testing.T) {
	t.Run("container end", func(t *testing.T) {
		r, sent, _ := testRecorder(t, func(string) (string, bool) { return "", true })
		r.held.Store(true)
		r.RecordRun(containerRun("/usr/bin/bash"))
		r.OnCGroupDeleted(cgroupModel.NewCacheEntry(model.ContainerContext{ContainerID: containerID}, model.CGroupContext{}, 0), nil)
		require.Len(t, *sent, 1)
		assert.Equal(t, usage.KeyContainer, (*sent)[0].KeyKind)
		assert.Equal(t, keysOf("/usr/bin/bash"), (*sent)[0].Keys)
	})
	t.Run("eviction", func(t *testing.T) {
		r, sent, _ := testRecorder(t, func(id string) (string, bool) { return "sha256:" + id, true })
		r.held.Store(true)
		r.cfg.NodeKeys = 2
		run := func(container, p string) {
			pc, file := containerRun(p)
			pc.ContainerContext.ContainerID = containerutils.ContainerID(container)
			r.RecordRun(pc, file)
		}
		run("gone", "/usr/bin/a")
		run("gone", "/usr/bin/b")
		run("new", "/usr/bin/c")
		require.Len(t, *sent, 1)
		assert.Equal(t, "sha256:gone", (*sent)[0].ImageID)
		assert.Equal(t, keysOf("/usr/bin/a", "/usr/bin/b"), (*sent)[0].Keys)
	})
}

// TestRecordReleaseThroughLoops checks the hold through the loops of Start: the
// settle ticks before Release and the minute tick before its end keep it, and
// the first reports go at the minute tick after it ends, with a host open made
// just before Release and a record that waited for its image.
func TestRecordReleaseThroughLoops(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var known atomic.Bool
		r, sent, _ := testRecorder(t, func(string) (string, bool) { return imageID, known.Load() })
		r.now = time.Now
		r.kernelRelease = nil
		r.held.Store(true)
		var mu sync.Mutex
		send := r.send
		r.send = func(report *usage.Report) bool { mu.Lock(); defer mu.Unlock(); return send(report) }
		reports := func() []*usage.Report { mu.Lock(); defer mu.Unlock(); return slices.Clone(*sent) }
		hasKey := func(kind usage.KeyKind, p string) bool {
			for _, report := range reports() {
				if report.KeyKind == kind && slices.Contains(report.Keys, usage.Key(usage.Clean(p))) {
					return true
				}
			}
			return false
		}
		lib := filepath.Join(r.hostRoot, "usr/lib/libfoo.so.1")
		require.NoError(t, os.MkdirAll(filepath.Dir(lib), 0o755))
		require.NoError(t, os.WriteFile(lib, []byte("\x7fELF"), 0o644))
		var st syscall.Stat_t
		require.NoError(t, syscall.Stat(lib, &st))

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		r.Start(ctx)

		time.Sleep(57 * time.Second)
		synctest.Wait()
		r.RecordRun(containerRun("/usr/bin/bash"))

		time.Sleep(400 * time.Millisecond)
		pc := &model.ProcessContext{}
		pc.Pid = uint32(os.Getpid())
		pc.Source = model.ProcessCacheEntryFromEvent
		open := &model.FileEvent{}
		open.SetPathnameStr("/usr/lib/libfoo.so.1")
		open.Mode = syscall.S_IFREG | 0o644
		open.Inode = st.Ino
		r.RecordOpen(pc, open)

		time.Sleep(100 * time.Millisecond)
		known.Store(true)
		r.Release()

		time.Sleep(3 * time.Second)
		synctest.Wait()
		assert.Empty(t, reports(), "sent at the minute tick during the hold")

		time.Sleep(2 * time.Second)
		synctest.Wait()
		assert.Empty(t, reports(), "sent ahead of the minute tick after the hold")

		time.Sleep(58 * time.Second)
		synctest.Wait()
		assert.True(t, hasKey(usage.KeyHost, "/usr/lib/libfoo.so.1"), "the open just before Release missed the first report")
		assert.True(t, hasKey(usage.KeyImage, "/usr/bin/bash"), "the record that waited for its image missed the first report")
		n := len(reports())

		r.RecordRun(containerRun("/usr/bin/ls"))
		time.Sleep(30 * time.Second)
		synctest.Wait()
		assert.Len(t, reports(), n, "forwarded ahead of the next minute tick")
		time.Sleep(30 * time.Second)
		synctest.Wait()
		assert.True(t, hasKey(usage.KeyImage, "/usr/bin/ls"), "the minute tick left the new run")
	})
}

func TestRecordSkipsPlaceholder(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	pc, file := containerRun("/usr/bin/bash")
	pc.Source = model.ProcessCacheEntryFromPlaceholder
	r.RecordRun(pc, file)
	r.Forward(*now)
	assert.Empty(t, *sent)
}

func TestRecordDeletedFile(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	pc, file := containerRun("/usr/bin/bash" + DeletedSuffix)
	r.RecordRun(pc, file)
	r.Forward(*now)
	require.Len(t, *sent, 1)
	assert.Equal(t, keysOf("/usr/bin/bash"), (*sent)[0].Keys)
}

// TestRecordReportDropped checks that a report the queue drops leaves its
// workload to report at the next forward, keys that ran once included.
func TestRecordReportDropped(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	queued := false
	r.SetSend(func(report *usage.Report) bool {
		if queued {
			*sent = append(*sent, report)
		}
		return queued
	})
	pc, file := containerRun("/usr/bin/bash")
	r.RecordRun(pc, file)
	r.Forward(*now)
	require.Empty(t, *sent)

	queued = true
	r.Forward(*now)
	require.Len(t, *sent, 1, "the dropped report goes at the next forward")
	assert.Equal(t, keysOf("/usr/bin/bash"), (*sent)[0].Keys)

	r.Forward(*now)
	assert.Len(t, *sent, 1, "a queued report leaves nothing to send")
}

func TestRecordBounds(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	r.cfg.ContainerKeys = 2
	for _, p := range []string{"/usr/bin/a", "/usr/bin/b", "/usr/bin/c"} {
		pc, file := containerRun(p)
		r.RecordRun(pc, file)
	}
	r.Forward(*now)
	require.Len(t, *sent, 1)
	assert.Len(t, (*sent)[0].Keys, 2)
	assert.True(t, (*sent)[0].Truncated)
	assert.Equal(t, 2, r.Stats().Keys)
}

func TestRecordLatches(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	pc, file := containerRun("/usr/bin/bash")
	r.RecordRun(pc, file)
	r.Forward(*now)
	require.Len(t, *sent, 1)

	*now = now.Add(r.cfg.RunGap / 2)
	r.RecordRun(pc, file)
	r.Forward(*now)
	assert.Len(t, *sent, 1, "a run within the gap waits")

	pc.UID = 0
	r.RecordRun(pc, file)
	r.Forward(*now)
	require.Len(t, *sent, 2, "a new flag goes out")
	assert.Equal(t, []uint8{usage.FlagRoot}, (*sent)[1].Flags)

	*now = now.Add(r.cfg.RunGap * 2)
	r.RecordRun(pc, file)
	r.Forward(*now)
	require.Len(t, *sent, 3, "a run past the gap goes out")
	assert.Equal(t, []int64{now.Unix()}, (*sent)[2].LastSeen)
}

// TestRecordReplay checks that a stream that opens gets the report of every
// workload at the end of the hold, and that a report changed since the last
// forward goes out once.
func TestRecordReplay(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	r.held.Store(true)
	pc, file := containerRun("/usr/bin/bash")
	r.RecordRun(pc, file)
	var replayed []*usage.Report
	push := func(report *usage.Report) { replayed = append(replayed, report) }
	r.Replay(push)
	assert.Empty(t, replayed, "a replay waits for the release")

	r.Release()
	r.settle(now.Add(releaseDelay - time.Nanosecond))
	r.Replay(push)
	assert.Empty(t, replayed, "a replay during the hold handed reports")
	assert.Empty(t, *sent, "a replay during the hold sent reports")
	*now = now.Add(releaseDelay)
	r.settle(*now)
	r.Forward(*now)
	require.Len(t, *sent, 1)
	r.Replay(push)
	require.Len(t, replayed, 1)
	assert.Equal(t, (*sent)[0], replayed[0])

	r.Forward(*now)
	assert.Len(t, *sent, 1, "a replay leaves nothing to forward")

	r.RecordRun(containerRun("/usr/bin/ls"))
	r.Replay(push)
	assert.Len(t, replayed, 1, "a changed report goes to every stream, the new one included")
	require.Len(t, *sent, 2)
	r.Forward(*now)
	assert.Len(t, *sent, 2, "a changed report goes out once")
}

func TestRecordHost(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)

	pc := &model.ProcessContext{}
	pc.Pid = uint32(os.Getpid())
	pc.Source = model.ProcessCacheEntryFromEvent
	run := &model.FileEvent{}
	run.SetPathnameStr("/usr/bin/su")
	run.Mode = syscall.S_IFREG | 04755
	r.RecordRun(pc, run)

	// An open counts once settled, when the file is in place and holds code.
	lib := filepath.Join(r.hostRoot, "usr/lib/libfoo.so.1")
	require.NoError(t, os.MkdirAll(filepath.Dir(lib), 0o755))
	require.NoError(t, os.WriteFile(lib, []byte("\x7fELF"), 0o644))
	var st syscall.Stat_t
	require.NoError(t, syscall.Stat(lib, &st))
	open := &model.FileEvent{}
	open.SetPathnameStr("/usr/lib/libfoo.so.1")
	open.Mode = syscall.S_IFREG | 0644
	open.Inode = st.Ino
	r.RecordOpen(pc, open)
	gone := &model.FileEvent{}
	gone.SetPathnameStr("/usr/lib/libgone.so.1")
	gone.Mode = syscall.S_IFREG | 0644
	gone.Inode = 1
	r.RecordOpen(pc, gone)

	r.recordSettled(*now)
	r.Forward(*now)
	require.Len(t, *sent, 1)
	assert.Equal(t, keysOf("/usr/bin/su"), (*sent)[0].Keys, "the opens wait")

	r.recordSettled(now.Add(settleDelay))
	r.Forward(*now)
	require.Len(t, *sent, 2)
	report := (*sent)[1]
	assert.Equal(t, usage.KeyHost, report.KeyKind)
	assert.Equal(t, keysOf("/usr/bin/su", "/usr/lib/libfoo.so.1"), report.Keys)
	require.NoError(t, report.Validate())
}

// TestQueueOpenOnce checks that the opens of a host file wait as one, with the
// flags of all of them.
func TestQueueOpenOnce(t *testing.T) {
	r, _, _ := testRecorder(t, knownImage)
	pc := &model.ProcessContext{}
	pc.Pid = uint32(os.Getpid())
	pc.Source = model.ProcessCacheEntryFromEvent
	open := &model.FileEvent{}
	open.SetPathnameStr("/usr/lib/libfoo.so.1")
	open.Mode = syscall.S_IFREG | 0644
	open.Inode = 7
	r.RecordOpen(pc, open)
	pc.UID = 0
	r.RecordOpen(pc, open)
	pc.UID = 1000
	pc.EUID = 1000
	r.RecordOpen(pc, open)

	assert.Equal(t, 1, r.Stats().SettlingOpens)
	assert.Equal(t, usage.FlagRoot, r.opened[0].flags)
}

func TestSendStats(t *testing.T) {
	r, _, _ := testRecorder(t, knownImage)
	client := statsdclient.NewStatsdClient()
	r.statsdClient = client
	pc, file := containerRun("/usr/bin/bash")
	r.RecordRun(pc, file)
	r.CountForwarded()
	r.CountForwardDropped(2)

	require.NoError(t, r.SendStats())
	assert.EqualValues(t, 1, client.Get(metrics.MetricSBOMUsageWorkloads))
	assert.EqualValues(t, 1, client.Get(metrics.MetricSBOMUsageKeys))
	assert.EqualValues(t, 1, client.Get(metrics.MetricSBOMResolverEnrichedSBOMForwarded))
	assert.EqualValues(t, 2, client.Get(metrics.MetricSBOMResolverEnrichedSBOMForwardDropped))

	// The counts start again from zero.
	require.NoError(t, r.SendStats())
	assert.EqualValues(t, 1, client.Get(metrics.MetricSBOMResolverEnrichedSBOMForwarded))
}

func TestCGroupDeleted(t *testing.T) {
	for _, tc := range []struct {
		name      string
		image     func(string) (string, bool)
		remaining bool
		kept      bool
	}{
		{name: "image workload", image: knownImage, kept: true},
		{name: "container workload", image: func(string) (string, bool) { return "", true }},
		{name: "another cgroup of the container", image: func(string) (string, bool) { return "", true }, remaining: true, kept: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, _, _ := testRecorder(t, tc.image)
			pc, file := containerRun("/usr/bin/bash")
			r.RecordRun(pc, file)

			cg := cgroupModel.NewCacheEntry(model.ContainerContext{ContainerID: containerutils.ContainerID(containerID)}, model.CGroupContext{}, 0)
			r.OnCGroupDeleted(cg, func(containerutils.ContainerID) bool { return tc.remaining })
			assert.Equal(t, tc.kept, r.Stats().Workloads == 1, "workloads %d", r.Stats().Workloads)
		})
	}
}

func TestReadsCode(t *testing.T) {
	for _, tc := range []struct {
		comm, parent string
		want         bool
	}{
		{comm: "bash"},
		{comm: "ldconfig", want: true},
		{comm: "pip3.11", want: true},
		{comm: "python3.11", parent: "pip", want: true},
		{comm: "python3", parent: "py3compile", want: true},
		{comm: "ld-linux-x86-64", want: true},
		{comm: "bundle"},
		{comm: "python3", parent: "bash"},
		{comm: "python3", parent: "uv"},
		{comm: "app", parent: "perf"},
		{comm: "rpm", want: true},
		{comm: "dpkg", want: true},
		{comm: "grep", want: true},
		{comm: "ruby", parent: "gem", want: true},
	} {
		pc := &model.ProcessContext{}
		pc.Comm = tc.comm
		if tc.parent != "" {
			pc.Parent = &model.Process{}
			pc.Parent.Comm = tc.parent
		}
		assert.Equal(t, tc.want, ReadsCode(pc), "%s under %s", tc.comm, tc.parent)
	}
}

func TestHoldsCode(t *testing.T) {
	for _, tc := range []struct {
		path string
		perm uint16
		want bool
	}{
		{"/usr/share/zoneinfo/Europe/Paris", 0644, false},
		{"/usr/bin/tcpdump", 0755, true},
		{"/usr/lib/x86_64-linux-gnu/libc.so.6", 0644, true},
		{"/usr/lib/python3/dist-packages/requests/api.py", 0644, true},
		{"/opt/tomcat/webapps/app.war", 0644, true},
		{"/usr/lib/python3/site-packages/foo-1.0-py3.12.egg", 0644, true},
		{"/etc/init.d/ssh", 0755, false},
	} {
		file := &model.FileEvent{}
		file.SetPathnameStr(tc.path)
		file.Mode = syscall.S_IFREG | tc.perm
		assert.Equal(t, tc.want, HoldsCode(file), "%s %o", tc.path, tc.perm)
	}

	// Only a regular file holds code, and a mode of unknown kind passes.
	for _, tc := range []struct {
		mode uint16
		want bool
	}{
		{syscall.S_IFIFO | 0755, false},
		{syscall.S_IFCHR | 0755, false},
		{syscall.S_IFSOCK | 0755, false},
		{syscall.S_IFDIR | 0755, false},
		{0755, true},
	} {
		file := &model.FileEvent{}
		file.SetPathnameStr("/usr/bin/tool")
		file.Mode = tc.mode
		assert.Equal(t, tc.want, HoldsCode(file), "%o", tc.mode)
	}
}

// TestHoldsHostCode checks which host files hold code, and that a FIFO that a
// writer holds open answers at once by its mode, while a read of it would wait
// for data.
func TestHoldsHostCode(t *testing.T) {
	root := t.TempDir()
	for name, content := range map[string]string{"tool": "\x7fELF\x02\x01", "script": "#!/bin/sh\n", "data": "plain text"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	fifo := filepath.Join(root, "pipe")
	if err := syscall.Mkfifo(fifo, 0o644); err != nil {
		t.Fatal(err)
	}
	writer, err := os.OpenFile(fifo, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { writer.Close() })

	r, _, _ := testRecorder(t, knownImage)
	r.hostRoot = root
	for _, tc := range []struct {
		name string
		want bool
	}{
		{"tool", true},
		{"script", true},
		{"data", false},
		{"pipe", true},
	} {
		file := &model.FileEvent{}
		file.SetPathnameStr("/" + tc.name)
		done := make(chan bool, 1)
		go func() { done <- r.holdsHostCode(file) }()
		select {
		case got := <-done:
			if got != tc.want {
				t.Errorf("holdsHostCode(%s) = %t, want %t", tc.name, got, tc.want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("holdsHostCode(%s) waited for data", tc.name)
		}
	}
}
