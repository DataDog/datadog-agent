// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package inuse

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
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
	r.processes = func() []uint32 { return []uint32{uint32(os.Getpid())} }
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

// TestRecordHeldUntilReplayed checks that the reports wait for the replay of
// the processes that ran before the probe started.
func TestRecordHeldUntilReplayed(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	r.held.Store(true)
	pc, file := containerRun("/usr/bin/bash")
	r.RecordRun(pc, file)
	r.Forward(*now)
	assert.Empty(t, *sent)

	r.Replayed()
	r.Forward(*now)
	require.Len(t, *sent, 1)
	assert.Equal(t, keysOf("/usr/bin/bash"), (*sent)[0].Keys)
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
// workload, once the probe replayed the processes that ran before it started,
// and that a report changed since the last forward goes out once.
func TestRecordReplay(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	r.held.Store(true)
	pc, file := containerRun("/usr/bin/bash")
	r.RecordRun(pc, file)
	var replayed []*usage.Report
	push := func(report *usage.Report) { replayed = append(replayed, report) }
	r.Replay(push)
	assert.Empty(t, replayed, "a replay waits for the replay of the probe")

	r.Replayed()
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
}

// hostRun returns a root process of the host and its run of the build of the
// host file at p with the inode ino, changed at ctime.
func hostRun(p string, ino uint64, ctime time.Time) (*model.ProcessContext, *model.FileEvent) {
	pc := &model.ProcessContext{}
	pc.Pid = uint32(os.Getpid())
	pc.Source = model.ProcessCacheEntryFromEvent
	file := &model.FileEvent{}
	file.SetPathnameStr(p)
	file.Mode = syscall.S_IFREG | 0755
	file.Inode, file.CTime = ino, uint64(ctime.UnixNano())
	return pc, file
}

// lastReport returns the last report r sent.
func lastReport(t *testing.T, sent *[]*usage.Report) *usage.Report {
	t.Helper()
	require.NotEmpty(t, *sent)
	report := (*sent)[len(*sent)-1]
	require.NoError(t, report.Validate())
	return report
}

// mapping makes the processes of r map the files of inodes.
func mapping(r *Recorder, inodes ...uint64) {
	mapped := make(map[uint64]bool)
	for _, ino := range inodes {
		mapped[ino] = true
	}
	r.mappedInodes = func(uint32) map[uint64]bool { return mapped }
}

// TestRecordHostBuilds checks that the run of another build of a host file
// ends the usage of the build that ran before, which the report gives as
// replaced, and as still running while a process maps it.
func TestRecordHostBuilds(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	r.fingerprint = func(string) string { return "databases" }
	r.hostDatabases = "databases"
	mapping(r, 1)

	r.RecordRun(hostRun("/usr/sbin/sshd", 1, now.Add(-time.Hour)))
	ranAt := now.Unix()
	*now = now.Add(time.Minute)
	upgraded := now.Add(-time.Second)
	r.RecordRun(hostRun("/usr/sbin/sshd", 2, upgraded))
	r.Forward(*now)

	report := lastReport(t, sent)
	assert.Equal(t, keysOf("/usr/sbin/sshd"), report.Keys)
	assert.Equal(t, []int64{now.Unix()}, report.LastSeen)
	replaced := usage.Replaced{Key: usage.Key("/usr/sbin/sshd"), ReplacedAt: upgraded.Unix(), LastSeen: ranAt, Flags: usage.FlagRoot}
	assert.Equal(t, []usage.Replaced{replaced}, report.Replaced, "no check read the mappings yet")

	r.checkNewReplaced(*now)
	r.Forward(*now)
	replaced.StillRunning = true
	assert.Equal(t, []usage.Replaced{replaced}, lastReport(t, sent).Replaced)

	mapping(r)
	r.checkHost(*now)
	r.Forward(*now)
	assert.False(t, lastReport(t, sent).Replaced[0].StillRunning, "no process maps the replaced build")

	sends := len(*sent)
	r.checkHost(now.Add(replacedTTL + time.Minute))
	r.Forward(*now)
	require.Len(t, *sent, sends+1)
	assert.Empty(t, lastReport(t, sent).Replaced, "the replaced build outlived replacedTTL")
}

// TestRecordHostBuildIdentity checks that a host file keeps its build while
// its inode stays, as a change of mode changes its ctime alone.
func TestRecordHostBuildIdentity(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	r.RecordRun(hostRun("/usr/bin/tool", 1, now.Add(-time.Hour)))
	r.RecordRun(hostRun("/usr/bin/tool", 1, now.Add(-time.Minute)))
	r.Forward(*now)
	report := lastReport(t, sent)
	assert.Equal(t, keysOf("/usr/bin/tool"), report.Keys)
	assert.Empty(t, report.Replaced)
}

// TestRecordHostBuildSourceKeys checks that the replacement of the bytecode of
// a module ends the usage of the source the bytecode credits as well.
func TestRecordHostBuildSourceKeys(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	mapping(r)
	const pyc = "/usr/lib/python3/dist-packages/foo/__pycache__/bar.cpython-312.pyc"
	r.RecordRun(hostRun(pyc, 1, now.Add(-time.Hour)))
	*now = now.Add(time.Minute)
	r.RecordRun(hostRun(pyc, 2, now.Add(-time.Second)))
	r.checkNewReplaced(*now)
	r.Forward(*now)

	report := lastReport(t, sent)
	assert.Equal(t, keysOf(pyc), report.Keys)
	var keys []uint64
	for _, rb := range report.Replaced {
		keys = append(keys, rb.Key)
	}
	assert.Equal(t, keysOf(pyc), keys, "the bytecode and its source")
}

// TestRecordHostReplacedAgain checks that a file replaced again keeps the
// replaced build that a process still runs, and once none does, takes the
// latest replacement.
func TestRecordHostReplacedAgain(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	r.fingerprint = func(string) string { return "databases" }
	r.hostDatabases = "databases"
	mapping(r, 1)
	key := usage.Key("/usr/sbin/daemon")

	r.RecordRun(hostRun("/usr/sbin/daemon", 1, now.Add(-time.Hour)))
	first := now.Add(time.Minute)
	*now = first
	r.RecordRun(hostRun("/usr/sbin/daemon", 2, first))
	r.checkNewReplaced(*now)
	*now = now.Add(time.Minute)
	r.RecordRun(hostRun("/usr/sbin/daemon", 3, *now))
	r.checkNewReplaced(*now)
	r.Forward(*now)
	assert.Equal(t, []usage.Replaced{{Key: key, ReplacedAt: first.Unix(), LastSeen: first.Unix(), Flags: usage.FlagRoot, StillRunning: true}},
		lastReport(t, sent).Replaced, "the first build still runs")

	mapping(r)
	r.checkHost(*now)
	*now = now.Add(time.Minute)
	r.RecordRun(hostRun("/usr/sbin/daemon", 4, *now))
	r.checkNewReplaced(*now)
	r.Forward(*now)
	assert.Equal(t, []usage.Replaced{{Key: key, ReplacedAt: now.Unix(), LastSeen: now.Add(-time.Minute).Unix(), Flags: usage.FlagRoot}},
		lastReport(t, sent).Replaced)
}

// TestRecordHostReplacedTwiceRunning checks that a file replaced twice while
// processes ran both builds names the earliest build still running, once the
// first one stops.
func TestRecordHostReplacedTwiceRunning(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	r.fingerprint = func(string) string { return "databases" }
	r.hostDatabases = "databases"
	mapping(r, 1)
	key := usage.Key("/usr/sbin/daemon")

	r.RecordRun(hostRun("/usr/sbin/daemon", 1, now.Add(-time.Hour)))
	first := now.Add(time.Minute)
	*now = first
	r.RecordRun(hostRun("/usr/sbin/daemon", 2, first))
	r.checkNewReplaced(*now)
	second := now.Add(time.Minute)
	*now = second
	r.RecordRun(hostRun("/usr/sbin/daemon", 3, second))
	r.checkNewReplaced(*now)
	r.Forward(*now)
	assert.Equal(t, first.Unix(), lastReport(t, sent).Replaced[0].ReplacedAt, "the first build still runs")

	mapping(r, 2)
	r.checkHost(*now)
	r.Forward(*now)
	assert.Equal(t, []usage.Replaced{{Key: key, ReplacedAt: second.Unix(), LastSeen: first.Unix(), Flags: usage.FlagRoot, StillRunning: true}},
		lastReport(t, sent).Replaced, "the second build alone runs")
}

// TestRecordHostCheckRunningSnapshot checks that a check reads the processes
// of a replaced build as they were when it started, while a run merges another
// process into the record.
func TestRecordHostCheckRunningSnapshot(t *testing.T) {
	r, _, now := testRecorder(t, knownImage)
	key := usage.Key("/usr/sbin/daemon")
	r.mu.Lock()
	w := r.workload(workloadID{kind: usage.KeyHost})
	r.addReplaced(w, key, replacedBuild{replacedAt: now.Unix(), lastSeen: now.Unix(), inos: []replacedInode{{7, now.Unix()}}, pids: []uint32{1, 2, 3, 4}})
	r.mu.Unlock()

	r.mappedInodes = func(pid uint32) map[uint64]bool {
		if pid == 1 {
			r.mu.Lock()
			r.addReplaced(w, key, replacedBuild{replacedAt: now.Unix(), lastSeen: now.Unix(), pids: []uint32{5}})
			r.mu.Unlock()
		}
		return map[uint64]bool{7: pid == 2}
	}
	r.checkRunning(*now)
	r.mu.Lock()
	defer r.mu.Unlock()
	assert.True(t, w.replaced[key].running, "process 2 maps the replaced build")
}

// TestDeletedInodes checks that the inodes of a process that stand for
// replaced builds are those of the mappings of removed files.
func TestDeletedInodes(t *testing.T) {
	const maps = `55d0c0a00000-55d0c0a2a000 r-xp 00000000 fd:01 1311                       /usr/sbin/daemon (deleted)
7f1c2a000000-7f1c2a022000 r-xp 00000000 fd:01 1312                       /usr/lib/x86_64-linux-gnu/libc.so.6
7f1c2a200000-7f1c2a201000 rw-p 00000000 00:00 0
7ffd1a000000-7ffd1a021000 rw-p 00000000 00:00 0                          [stack]
`
	assert.Equal(t, map[uint64]bool{1311: true}, deletedInodes(strings.NewReader(maps)))
}

// TestRecordHostOlderBuild checks that the run of an older build than the one
// a path ran last, as a replay gives of a process that started before an
// upgrade, counts for a replaced build and leaves the usage of the current
// build as it was.
func TestRecordHostOlderBuild(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	mapping(r)
	key := usage.Key("/usr/sbin/daemon")
	upgraded := now.Add(-time.Minute)
	r.RecordRun(hostRun("/usr/sbin/daemon", 2, upgraded))
	ranAt := now.Unix()
	*now = now.Add(time.Minute)
	r.RecordRun(hostRun("/usr/sbin/daemon", 1, now.Add(-time.Hour)))
	r.checkNewReplaced(*now)
	r.Forward(*now)

	report := lastReport(t, sent)
	assert.Equal(t, []int64{ranAt}, report.LastSeen, "the older build credited the current one")
	assert.Equal(t, []usage.Replaced{{Key: key, ReplacedAt: upgraded.Unix(), LastSeen: now.Unix(), Flags: usage.FlagRoot}}, report.Replaced)
}

// TestRecordHostRunningBeyondTrackedProcesses checks that a replaced build that
// none of its tracked processes maps runs while another process maps it, and
// that the check tracks that process.
func TestRecordHostRunningBeyondTrackedProcesses(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	self, other := uint32(os.Getpid()), uint32(os.Getpid())+1
	r.processes = func() []uint32 { return []uint32{self, other} }
	r.mappedInodes = func(pid uint32) map[uint64]bool { return map[uint64]bool{1: pid == other} }
	key := usage.Key("/usr/lib/libssl.so.3")
	r.RecordRun(hostRun("/usr/lib/libssl.so.3", 1, now.Add(-time.Hour)))
	*now = now.Add(time.Minute)
	r.RecordRun(hostRun("/usr/lib/libssl.so.3", 2, now.Add(-time.Second)))
	r.checkNewReplaced(*now)
	r.Forward(*now)

	replaced := lastReport(t, sent).Replaced
	require.Len(t, replaced, 1)
	assert.True(t, replaced[0].StillRunning, "another process maps the replaced build")
	r.mu.Lock()
	defer r.mu.Unlock()
	assert.Contains(t, r.workloads[workloadID{kind: usage.KeyHost}].replaced[key].pids, other)
}

// TestRecordHostExpiredBuildStops checks that a replaced build that stops
// running past replacedTTL goes out once as stopped, then goes.
func TestRecordHostExpiredBuildStops(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	r.fingerprint = func(string) string { return "databases" }
	r.hostDatabases = "databases"
	mapping(r, 1)
	r.RecordRun(hostRun("/usr/sbin/nginx", 1, now.Add(-time.Hour)))
	*now = now.Add(time.Minute)
	r.RecordRun(hostRun("/usr/sbin/nginx", 2, now.Add(-time.Second)))
	r.checkNewReplaced(*now)
	r.Forward(*now)
	require.True(t, lastReport(t, sent).Replaced[0].StillRunning)

	mapping(r)
	*now = now.Add(replacedTTL + time.Hour)
	r.checkHost(*now)
	r.Forward(*now)
	replaced := lastReport(t, sent).Replaced
	require.Len(t, replaced, 1, "the replaced build went before a report told it stopped")
	assert.False(t, replaced[0].StillRunning)

	r.checkHost(*now)
	r.Forward(*now)
	assert.Empty(t, lastReport(t, sent).Replaced)
}

// TestReplacedBound checks that at the bound of the replaced builds, a build
// that no process runs goes before one that runs, however old.
func TestReplacedBound(t *testing.T) {
	r, _, now := testRecorder(t, knownImage)
	r.mu.Lock()
	defer r.mu.Unlock()
	w := r.workload(workloadID{kind: usage.KeyHost})
	at := now.Unix()
	r.addReplaced(w, 0, replacedBuild{replacedAt: 1, lastSeen: at})
	w.replaced[0].running, w.replaced[0].checked = true, true
	for key := uint64(1); key < maxReplaced; key++ {
		r.addReplaced(w, key, replacedBuild{replacedAt: int64(key) + 1, lastSeen: at})
	}
	r.addReplaced(w, maxReplaced, replacedBuild{replacedAt: at, lastSeen: at})
	assert.Len(t, w.replaced, maxReplaced)
	assert.Contains(t, w.replaced, uint64(0), "the running build stays")
	assert.NotContains(t, w.replaced, uint64(1), "the first build that no process runs goes")
}

// TestAddPID checks that the first process of a build stays at the bound.
func TestAddPID(t *testing.T) {
	var pids []uint32
	for pid := uint32(1); pid <= 2*maxBuildPIDs; pid++ {
		pids = addPID(pids, pid)
	}
	assert.Equal(t, []uint32{1, 6, 7, 8}, pids)
}

// TestCheckHostDatabases checks that a change of the package databases of the
// host ends the usage of the builds of the host files a package replaced or
// removed since they ran.
func TestCheckHostDatabases(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	*now = time.Now().Add(time.Hour)
	databases := "before"
	r.fingerprint = func(string) string { return databases }
	r.hostDatabases = databases

	paths := []string{"/usr/bin/upgraded", "/usr/bin/removed", "/usr/bin/kept"}
	inodes := make(map[string]uint64)
	for _, p := range paths {
		f := filepath.Join(r.hostRoot, p)
		require.NoError(t, os.MkdirAll(filepath.Dir(f), 0o755))
		require.NoError(t, os.WriteFile(f, []byte("\x7fELF"), 0o755))
		var stat syscall.Stat_t
		require.NoError(t, syscall.Stat(f, &stat))
		inodes[p] = stat.Ino
		r.RecordRun(hostRun(p, stat.Ino, time.Unix(stat.Ctim.Sec, stat.Ctim.Nsec)))
	}
	ranAt := now.Unix()
	mapping(r, inodes["/usr/bin/upgraded"])

	// A package renames its new build over the file, and removes another.
	upgraded := filepath.Join(r.hostRoot, "/usr/bin/upgraded")
	require.NoError(t, os.WriteFile(upgraded+".new", []byte("\x7fELF2"), 0o755))
	require.NoError(t, os.Rename(upgraded+".new", upgraded))
	var stat syscall.Stat_t
	require.NoError(t, syscall.Stat(upgraded, &stat))
	require.NoError(t, os.Remove(filepath.Join(r.hostRoot, "/usr/bin/removed")))

	r.checkHost(*now)
	r.Forward(*now)
	assert.Equal(t, keysOf(paths...), lastReport(t, sent).Keys, "the databases are as they were")

	databases = "after"
	*now = now.Add(time.Minute)
	r.checkHost(*now)
	r.Forward(*now)
	report := lastReport(t, sent)
	assert.Equal(t, keysOf("/usr/bin/removed", "/usr/bin/kept"), report.Keys, "the usage of a removed file stays at its path")
	assert.Equal(t, []usage.Replaced{{
		Key: usage.Key("/usr/bin/upgraded"), ReplacedAt: stat.Ctim.Sec, LastSeen: ranAt, Flags: usage.FlagRoot, StillRunning: true,
	}}, report.Replaced)
}

// TestRecordHostReplayedDeletedBuild checks that a mapping that procfs names
// as deleted counts for a replaced build that a process still runs, and leaves
// the build in place of it unused.
func TestRecordHostReplayedDeletedBuild(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)

	installed := filepath.Join(r.hostRoot, "usr/lib/libssl.so.3")
	require.NoError(t, os.MkdirAll(filepath.Dir(installed), 0o755))
	require.NoError(t, os.WriteFile(installed, []byte("\x7fELF"), 0o644))
	var stat syscall.Stat_t
	require.NoError(t, syscall.Stat(installed, &stat))
	*now = time.Unix(stat.Ctim.Sec, 0).Add(time.Hour)
	mapping(r, stat.Ino+1)

	r.RecordRun(hostRun("/usr/lib/libssl.so.3"+DeletedSuffix, stat.Ino+1, now.Add(-time.Hour)))
	r.checkNewReplaced(*now)
	r.Forward(*now)
	report := lastReport(t, sent)
	assert.Empty(t, report.Keys)
	assert.Equal(t, []usage.Replaced{{
		Key: usage.Key("/usr/lib/libssl.so.3"), ReplacedAt: stat.Ctim.Sec, LastSeen: now.Unix(), Flags: usage.FlagRoot, StillRunning: true,
	}}, report.Replaced)
}

// TestRecordHostDeletedBuildOfUnknownInode checks that a mapping of a
// replaced build whose inode is unknown leaves the build in place of it unused,
// and never reads running.
func TestRecordHostDeletedBuildOfUnknownInode(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	mapping(r, 0)
	r.RecordRun(hostRun("/usr/lib/libssl.so.3"+DeletedSuffix, 0, *now))
	r.checkNewReplaced(*now)
	r.Forward(*now)
	report := lastReport(t, sent)
	assert.Empty(t, report.Keys)
	assert.Equal(t, []usage.Replaced{{Key: usage.Key("/usr/lib/libssl.so.3"), ReplacedAt: now.Unix(), LastSeen: now.Unix(), Flags: usage.FlagRoot}}, report.Replaced)
}
