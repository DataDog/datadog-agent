// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package inuse

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
	"unsafe"

	"github.com/moby/sys/mountinfo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/DataDog/datadog-agent/pkg/sbom/usage"
	"github.com/DataDog/datadog-agent/pkg/security/metrics"
	"github.com/DataDog/datadog-agent/pkg/security/probe/procfs/procmaps"
	cgroupModel "github.com/DataDog/datadog-agent/pkg/security/resolvers/cgroup/model"
	"github.com/DataDog/datadog-agent/pkg/security/secl/containerutils"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/security/tests/statsdclient"
	"github.com/DataDog/datadog-agent/pkg/util/defaultpaths"
	"github.com/DataDog/datadog-agent/pkg/util/kernel"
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
	var err error
	r.hostUserNS, err = namespace("user", uint32(os.Getpid()), 0)
	require.NoError(t, err)
	r.hostMntNS = testMntNS()
	r.mounts = testMountResolver{testMount(): {NamespaceInode: testMntNS(), FSType: "ext4"}}
	return r, &sent, &now
}

// testMountResolver resolves the mounts it holds, by mount ID.
type testMountResolver map[uint32]model.Mount

func (m testMountResolver) ResolveMount(mountID, _ uint32) (*model.Mount, model.MountSource, model.MountOrigin, error) {
	mnt, ok := m[mountID]
	if !ok {
		return nil, model.MountSourceUnknown, model.MountOriginUnknown, fmt.Errorf("mount %d unknown", mountID)
	}
	return &mnt, model.MountSourceMountID, mnt.Origin, nil
}

// pidMountResolver resolves the mounts it holds for the process pid alone, as
// the resolver of the probe reads the mounts of a namespace it has yet to see
// through the process of the event.
type pidMountResolver struct {
	testMountResolver
	pid uint32
}

func (m pidMountResolver) ResolveMount(mountID, pid uint32) (*model.Mount, model.MountSource, model.MountOrigin, error) {
	if pid != m.pid {
		return nil, model.MountSourceUnknown, model.MountOriginUnknown, fmt.Errorf("mount %d unknown to pid %d", mountID, pid)
	}
	return m.testMountResolver.ResolveMount(mountID, pid)
}

// testMount returns a mount of the mount namespace of the tests, testMntNS the
// inode of that namespace, and testDevice the device of the temporary
// directories that hold the roots of the hosts of the tests, as the kernel
// encodes it in the fields of an event.
var (
	testMount = sync.OnceValue(func() uint32 {
		mounts, err := mountinfo.GetMounts(nil)
		if err != nil || len(mounts) == 0 {
			return 0
		}
		return uint32(mounts[0].ID)
	})
	testMntNS = sync.OnceValue(func() uint32 {
		var stat syscall.Stat_t
		if err := syscall.Stat("/proc/self/ns/mnt", &stat); err != nil {
			return 0
		}
		return uint32(stat.Ino)
	})
	testDevice = sync.OnceValue(func() uint32 {
		var stat syscall.Stat_t
		if err := syscall.Stat(cmp.Or(os.Getenv("GOTMPDIR"), os.TempDir()), &stat); err != nil {
			return 0
		}
		return unix.Major(uint64(stat.Dev))<<20 | unix.Minor(uint64(stat.Dev))
	})
)

// rootOwned has the stats of the recorder give root as the owner of the files
// at paths, as the tests run as a user, whose files they write.
func rootOwned(t *testing.T, paths ...string) {
	statx = func(dirfd int, path string, flags int, mask int, stx *unix.Statx_t) error {
		err := unix.Statx(dirfd, path, flags, mask, stx)
		if err == nil && slices.Contains(paths, path) {
			stx.Uid = 0
		}
		return err
	}
	t.Cleanup(func() { statx = unix.Statx })
}

// ownFile gives the file at p to the user 1000 when the tests run as root, so
// that its owner differs from the zero value, and returns its owner. In a user
// namespace that maps root alone, the file stays root's.
func ownFile(t *testing.T, p string) uint32 {
	t.Helper()
	if os.Geteuid() == 0 {
		if err := os.Chown(p, 1000, 1000); !errors.Is(err, syscall.EINVAL) {
			require.NoError(t, err)
		}
	}
	var stat syscall.Stat_t
	require.NoError(t, syscall.Lstat(p, &stat))
	return stat.Uid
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
	reader, indexed := containerRun("/usr/lib/x86_64-linux-gnu/libm.so.6")
	reader.Comm = "ldconfig"
	r.RecordOpen(reader, indexed)
	r.RecordOpen(pc, lib)

	r.Forward(*now)
	require.Len(t, *sent, 1)
	assert.Equal(t, keysOf("/usr/lib/x86_64-linux-gnu/libc.so.6"), (*sent)[0].Keys)
}

// TestRecordAgentOpens checks that the recorder skips executables, libraries of
// mode 0755 and archives that the core agent of a host install opens, and keeps
// its other opens, its runs, and the same opens by a child or in a container.
func TestRecordAgentOpens(t *testing.T) {
	coreAgent := filepath.Join(defaultpaths.GetInstallPath(), "bin/agent/agent")
	parent := &model.ProcessCacheEntry{}
	parent.Comm = "agent"
	parent.FileEvent.SetPathnameStr(coreAgent)
	files := []struct {
		path    string
		perm    uint16
		scanned bool
	}{
		{"/usr/bin/bash", 0755, true},
		{"/opt/app/owner", 0744, true},
		{"/opt/app/others", 0645, true},
		{"/usr/lib64/libssl.so.3", 0755, true},
		{"/opt/datadog-agent/embedded/bin/openssl", 0755, true},
		{"/opt/datadog-agent/embedded/lib/python3.13/site-packages/google/protobuf/message.py", 0755, true},
		{"/opt/datadog-agent/embedded/lib/python3.13/site-packages/ibm_db.cpython-313-x86_64-linux-gnu.so", 0755, true},
		{"/opt/datadog-agent/bin/agent/dist/jmx/jmxfetch.jar", 0644, true},
		{"/opt/app/app.jar", 0644, true},
		{"/opt/app/app.war", 0644, true},
		{"/opt/app/app.ear", 0644, true},
		{"/opt/app/app-1.0-py3.13.egg", 0644, true},
		{"/opt/app/app-2.0-py3.13.egg/app/api.py", 0644, false},
		{"/opt/datadog-agent/embedded/lib/python3.13/site-packages/requests/api.py", 0644, false},
		{"/opt/datadog-agent/embedded/lib/python3.13/site-packages/yaml/__pycache__/loader.cpython-313.pyc", 0644, false},
		{"/opt/datadog-agent/embedded/lib/python3.13/lib-dynload/_ssl.cpython-313-x86_64-linux-gnu.so", 0644, false},
		{"/usr/lib/x86_64-linux-gnu/libsystemd.so.0", 0644, false},
	}
	for _, tc := range []struct {
		exe  string
		core bool
		bare bool // run by root, with its cgroup and its parent unknown
	}{
		{coreAgent, true, false},
		{coreAgent, true, true},
		{coreAgent + procmaps.DeletedSuffix, true, false},
		{"/opt/other/bin/agent/agent", false, false},
		{filepath.Join(defaultpaths.GetInstallPath(), "embedded/bin/python3"), false, false},
	} {
		r, sent, now := testRecorder(t, knownImage)
		run := func(pc *model.ProcessContext) {
			pc.Comm = "agent"
			pc.FileEvent.SetPathnameStr(tc.exe)
			pc.UID, pc.EUID = 0, 0
			if !tc.bare {
				pc.UID, pc.EUID = 1000, 1000
				pc.CGroup = model.CGroupContext{CGroupID: "/system.slice/datadog-agent.service", CGroupPathKey: model.PathKey{Inode: 1}}
				pc.Ancestor, pc.Parent = parent, &parent.Process
			}
		}
		var want, inContainer []string
		for i, f := range files {
			pc, file := containerRun(f.path)
			hostPC, hostFile := hostRun(f.path, uint64(i+1), now.Add(-time.Hour))
			for _, open := range []struct {
				pc   *model.ProcessContext
				file *model.FileEvent
			}{{pc, file}, {hostPC, hostFile}} {
				run(open.pc)
				open.file.Mode = syscall.S_IFREG | f.perm
				r.RecordOpen(open.pc, open.file)
			}
			inContainer = append(inContainer, f.path)
			if !tc.core || !f.scanned {
				want = append(want, f.path)
			}
		}
		var settling []string
		for _, open := range r.opened {
			settling = append(settling, open.file.PathnameStr)
		}
		assert.Equal(t, want, settling, "the opens of %s on the host", tc.exe)

		for _, p := range []string{tc.exe, "/usr/lib64/libcrypto.so.3"} {
			pc, file := containerRun(p)
			run(pc)
			r.RecordRun(pc, file)
			inContainer = append(inContainer, strings.TrimSuffix(p, procmaps.DeletedSuffix))
		}
		hostPC, hostFile := hostRun("/usr/lib64/libcrypto.so.3", uint64(len(files)+1), now.Add(-time.Hour))
		run(hostPC)
		r.RecordRun(hostPC, hostFile)

		r.Forward(*now)
		got := make(map[usage.KeyKind][]uint64)
		for _, report := range *sent {
			got[report.KeyKind] = report.Keys
		}
		assert.Equal(t, map[usage.KeyKind][]uint64{
			usage.KeyImage: keysOf(inContainer...),
			usage.KeyHost:  keysOf("/usr/lib64/libcrypto.so.3"),
		}, got, tc.exe)
	}
}

// TestAgentPath checks that agentPath names the core agent of the install that
// holds the running binary, whatever DD_COMMON_ROOT names. The package reads
// both as it starts, so the test runs its own binary again.
func TestAgentPath(t *testing.T) {
	const wantPath = "TEST_AGENT_PATH"
	if want, ok := os.LookupEnv(wantPath); ok {
		assert.Equal(t, want, agentPath)
		return
	}

	exe, err := os.Executable()
	require.NoError(t, err)
	binary, err := os.ReadFile(exe)
	require.NoError(t, err)
	install, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	installed := filepath.Join(install, "embedded/bin/system-probe")
	require.NoError(t, os.MkdirAll(filepath.Dir(installed), 0755))
	require.NoError(t, os.WriteFile(installed, binary, 0755))
	require.NoError(t, os.WriteFile(filepath.Join(install, ".install_root"), nil, 0644))

	for _, tc := range []struct{ exe, commonRoot, want string }{
		{installed, "", filepath.Join(install, "bin/agent/agent")},
		{exe, "/srv/datadog", filepath.Join(defaultpaths.GetInstallPath(), "bin/agent/agent")},
	} {
		cmd := exec.Command(tc.exe, "-test.run=^"+t.Name()+"$")
		cmd.Env = append(os.Environ(), wantPath+"="+tc.want)
		if tc.commonRoot != "" {
			cmd.Env = append(cmd.Env, "DD_COMMON_ROOT="+tc.commonRoot)
		}
		out, err := cmd.CombinedOutput()
		assert.NoErrorf(t, err, "%s with DD_COMMON_ROOT=%q:\n%s", tc.exe, tc.commonRoot, out)
	}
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
		open.Inode, open.UID = st.Ino, st.Uid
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
	pc, file := containerRun("/usr/bin/bash" + procmaps.DeletedSuffix)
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
	open.Inode, open.UID = st.Ino, st.Uid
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
// flags of the first. TestQueueOpenFullMerges checks the flags of the others.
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

// TestQueueOpenFull checks that an open past the bound of the opens that wait
// to settle goes before the recorder reads the view of its process.
func TestQueueOpenFull(t *testing.T) {
	r, _, now := testRecorder(t, knownImage)
	hostNS, reads := r.userNS, 0
	r.userNS = func(pid, tid uint32) (fileID, error) { reads++; return hostNS(pid, tid) }
	for i := range maxOpened + 1 {
		pc, file := hostRun(fmt.Sprintf("/usr/lib/lib%d.so", i), uint64(i+1), now.Add(-time.Hour))
		file.Mode = syscall.S_IFREG | 0o644
		r.RecordOpen(pc, file)
	}
	assert.Equal(t, maxOpened, reads, "the open past the bound read the view of its process")
	assert.Equal(t, int64(1), r.droppedOpens.Load())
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

// hostRun returns a root process of the host and its run of the build of the
// host file at p with the inode ino, changed at ctime.
func hostRun(p string, ino uint64, ctime time.Time) (*model.ProcessContext, *model.FileEvent) {
	pc := &model.ProcessContext{}
	pc.Pid = uint32(os.Getpid())
	pc.MntNS = testMntNS()
	pc.Source = model.ProcessCacheEntryFromEvent
	file := &model.FileEvent{}
	file.SetPathnameStr(p)
	file.Mode = syscall.S_IFREG | 0755
	file.Inode, file.CTime = ino, uint64(ctime.UnixNano())
	file.MountID, file.Device = testMount(), testDevice()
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
	mappingOwned(r, 0, inodes...)
}

// mappingOwned makes every process of r map the files of inodes, of owner uid.
func mappingOwned(r *Recorder, uid uint32, inodes ...uint64) {
	r.mappedFiles = func(_ uint32, wanted fileSet) map[fileID]mappedFile {
		files := mapsFiles(wanted, inodes...)
		for id := range files {
			files[id] = mappedFile{uid: uid}
		}
		return files
	}
}

// mapsFiles returns the files of wanted with one of inodes, as files of root
// of unknown birth time.
func mapsFiles(wanted fileSet, inodes ...uint64) map[fileID]mappedFile {
	files := make(map[fileID]mappedFile)
	for id := range wanted.files {
		if slices.Contains(inodes, id.ino) {
			files[id] = mappedFile{}
		}
	}
	return files
}

// TestRecordHoldEndsAfterReplacedCheck checks that the settle tick that ends
// the hold reads whether processes run the replaced builds before it ends the
// hold, so that the first report tells which still run, that a call of Forward
// during that read finds the hold in place, and that a later tick reads no
// mappings without a new replaced build.
func TestRecordHoldEndsAfterReplacedCheck(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	r.held.Store(true)
	r.RecordRun(hostRun("/usr/sbin/sshd"+procmaps.DeletedSuffix, 1, now.Add(-time.Hour)))
	r.Release()
	*now = now.Add(releaseDelay)
	r.mappedFiles = func(_ uint32, wanted fileSet) map[fileID]mappedFile {
		r.Forward(*now)
		assert.Empty(t, *sent, "a report went out during the check")
		return mapsFiles(wanted, 1)
	}
	r.settle(*now)
	r.Forward(*now)
	require.Len(t, *sent, 1, "the settle tick left the hold in place")
	require.Len(t, (*sent)[0].Replaced, 1)
	assert.True(t, (*sent)[0].Replaced[0].StillRunning, "the first report went out ahead of the check of its replaced build")

	r.mappedFiles = func(uint32, fileSet) map[fileID]mappedFile {
		t.Error("a settle tick read the mappings with no new replaced build")
		return nil
	}
	r.settle(now.Add(settleInterval))
}

// TestRecordHoldEndsAfterOneCheck checks that the tick that ends the hold
// records the removed files of the replay, which waited to settle, reads at
// once the replaced builds then pending, and ends the hold after that one
// check, so that a removed file that comes during it, as a user can make one,
// waits to settle and for the next check.
func TestRecordHoldEndsAfterOneCheck(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	r.held.Store(true)
	r.RecordRun(hostRun("/usr/sbin/sshd"+procmaps.DeletedSuffix, 1, now.Add(-time.Hour)))
	r.Release()
	*now = now.Add(releaseDelay)
	came := false
	r.mappedFiles = func(_ uint32, wanted fileSet) map[fileID]mappedFile {
		if !came {
			came = true
			r.RecordRun(hostRun("/usr/sbin/nginx"+procmaps.DeletedSuffix, 2, now.Add(-time.Hour)))
		}
		return mapsFiles(wanted, 1, 2)
	}
	running := func() map[uint64]bool {
		r.Forward(*now)
		running := make(map[uint64]bool)
		for _, rb := range lastReport(t, sent).Replaced {
			running[rb.Key] = rb.StillRunning
		}
		return running
	}
	r.settle(*now)
	assert.False(t, r.held.Load(), "the hold outlasted its one check")
	assert.Equal(t, map[uint64]bool{usage.Key("/usr/sbin/sshd"): true}, running())
	*now = now.Add(settleDelay)
	r.settle(*now)
	assert.Equal(t, map[uint64]bool{usage.Key("/usr/sbin/sshd"): true, usage.Key("/usr/sbin/nginx"): true}, running())
}

// TestRecordHoldEndsAfterSettledReplacement checks that the settle tick that
// ends the hold records the settled opens before it reads whether processes
// run the replaced builds, so that the first report tells that a process runs
// the build the opened file replaced.
func TestRecordHoldEndsAfterSettledReplacement(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	r.held.Store(true)
	mapping(r, 1)
	r.RecordRun(hostRun("/usr/sbin/sshd", 1, now.Add(-time.Hour)))

	installed := filepath.Join(r.hostRoot, "usr/sbin/sshd")
	require.NoError(t, os.MkdirAll(filepath.Dir(installed), 0o755))
	require.NoError(t, os.WriteFile(installed, []byte("\x7fELF"), 0o755))
	var stat syscall.Stat_t
	require.NoError(t, syscall.Stat(installed, &stat))
	opener, opened := hostRun("/usr/sbin/sshd", stat.Ino, time.Unix(stat.Ctim.Sec, 0))
	opened.UID = stat.Uid
	r.RecordOpen(opener, opened)

	r.Release()
	*now = now.Add(releaseDelay)
	r.settle(*now)
	r.Forward(*now)
	first := lastReport(t, sent)
	require.Len(t, first.Replaced, 1)
	assert.True(t, first.Replaced[0].StillRunning, "the first report went out ahead of the check of the build the opened file replaced")
}

// TestRecordReplacedKeptUntilReported checks that a replaced build that no
// process runs, replaced longer than replacedTTL ago, goes once a report
// carried it, as for a process that the replay gives and that exits during the
// hold.
func TestRecordReplacedKeptUntilReported(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	r.held.Store(true)
	installed := filepath.Join(r.hostRoot, "usr/lib/libssl.so.3")
	require.NoError(t, os.MkdirAll(filepath.Dir(installed), 0o755))
	require.NoError(t, os.WriteFile(installed, []byte("\x7fELF"), 0o644))
	var stat syscall.Stat_t
	require.NoError(t, syscall.Stat(installed, &stat))
	*now = time.Unix(stat.Ctim.Sec, 0).Add(replacedTTL + time.Hour)
	mapping(r)

	pc, file := hostRun("/usr/lib/libssl.so.3"+procmaps.DeletedSuffix, stat.Ino+1, now.Add(-time.Hour))
	file.UID = stat.Uid
	r.RecordRun(pc, file)
	r.checkNewReplaced(*now)
	r.Release()
	*now = now.Add(releaseDelay)
	r.settle(*now)
	r.Forward(*now)
	require.Len(t, lastReport(t, sent).Replaced, 1, "the replaced build went before a report carried it")

	r.checkRunning(*now)
	r.Forward(*now)
	assert.Empty(t, lastReport(t, sent).Replaced, "the replaced build outlived the report that carried it as stopped")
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
	assert.Equal(t, len(report.Keys), r.Stats().Keys, "the keys that a split moved stayed in the count of the node")
	assert.Equal(t, []int64{now.Unix()}, report.LastSeen)
	replaced := usage.Replaced{Key: usage.Key("/usr/sbin/sshd"), ReplacedAt: upgraded.Unix(), LastSeen: ranAt, Flags: usage.FlagRoot}
	assert.Equal(t, []usage.Replaced{replaced}, report.Replaced, "a report read the build running ahead of any check")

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
	r.addReplaced(w, key, replacedBuild{replacedAt: now.Unix(), lastSeen: now.Unix(), inos: []replacedInode{{ino: 7, replacedAt: now.Unix(), path: "/usr/sbin/daemon"}}, pids: []uint32{1, 2, 3, 4}})
	r.mu.Unlock()

	r.mappedFiles = func(pid uint32, wanted fileSet) map[fileID]mappedFile {
		if pid == 1 {
			r.mu.Lock()
			r.addReplaced(w, key, replacedBuild{replacedAt: now.Unix(), lastSeen: now.Unix(), pids: []uint32{5}})
			r.mu.Unlock()
		}
		if pid == 2 {
			return mapsFiles(wanted, 7)
		}
		return nil
	}
	r.checkRunning(*now)
	r.mu.Lock()
	defer r.mu.Unlock()
	assert.True(t, w.replaced[key].running, "process 2 maps the replaced build")
}

// TestDeletedFiles checks that a process maps a wanted file when a mapping of
// a removed file carries its device and its inode, whatever the path, through
// the unpadded name that map_files gives a low address too, a removed file
// with a link left included, and that a mapping of a file in place, of a file
// of another device, or one that the stat finds replaced by another file,
// leaves it out.
func TestDeletedFiles(t *testing.T) {
	const maps = `00400000-00420000 r-xp 00000000 fd:01 1310                       /usr/bin/python3.12 (deleted)
55d0c0a00000-55d0c0a2a000 r-xp 00000000 fd:01 1311                       /usr/sbin/daemon (deleted)
7f1c2a000000-7f1c2a022000 r-xp 00000000 fd:01 1312                       /usr/lib/x86_64-linux-gnu/libc.so.6
7f1c29d00000-7f1c29d01000 r-xp 00000000 00:01 1316                       /memfd:x/../../usr/sbin/daemon (deleted)
7f1c29c00000-7f1c29c01000 r-xp 00000000 fd:01 1314                       /opt/app/my  lib.so (deleted)
7f1c29a00000-7f1c29a01000 r-xp 00000000 fd:01 1317                       /usr/lib/python3/dist-packages/~umpy/core/_umath.so (deleted)
7f1c29900000-7f1c29901000 r-xp 00000000 fd:01 1319                       /opt/app/.libfoo.so.1.old (deleted)
7f1c29800000-7f1c29801000 r-xp 00000000 fd:01 1320                       /opt/app/libbar.so (deleted)
7f1c29700000-7f1c29701000 r-xp 00000000 fd:01 1321                       /opt/app/raced.so (deleted)
7f1c29600000-7f1c29601000 r-xp 00000000 fd:01 1323                       /usr/lib/x86_64-linux-gnu/libz.so.1 (deleted)
7f1c2a200000-7f1c2a201000 rw-p 00000000 00:00 0
7ffd1a000000-7ffd1a021000 rw-p 00000000 00:00 0                          [stack]
`
	stats := map[string]fileStat{
		"400000-420000":             {id: fileID{1, 1310}, btime: 50},
		"55d0c0a00000-55d0c0a2a000": {id: fileID{1, 1311}, uid: 1000},
		"7f1c2a000000-7f1c2a022000": {id: fileID{1, 1312}, btime: 50},
		"7f1c29d00000-7f1c29d01000": {id: fileID{9, 1316}, btime: 50},
		"7f1c29c00000-7f1c29c01000": {id: fileID{1, 1314}, btime: 100},
		"7f1c29a00000-7f1c29a01000": {id: fileID{1, 1317}, btime: 50},
		"7f1c29900000-7f1c29901000": {id: fileID{1, 1319}, btime: 50},
		"7f1c29700000-7f1c29701000": {id: fileID{1, 1322}, btime: 50},
		"7f1c29600000-7f1c29601000": {id: fileID{1, 1323}, btime: 50, uid: 1000},
	}
	stat := func(start, end uint64) (fileStat, error) {
		if st, ok := stats[fmt.Sprintf("%x-%x", start, end)]; ok {
			return st, nil
		}
		return fileStat{}, os.ErrNotExist
	}
	wanted := newFileSet()
	for _, id := range []fileID{{1, 1310}, {1, 1311}, {1, 1312}, {1, 1316}, {1, 1314}, {1, 1317}, {1, 1319}, {1, 1320}, {1, 1321}, {1, 1322}, {1, 1323}} {
		wanted.add(id)
	}
	assert.Equal(t, map[fileID]mappedFile{
		{1, 1310}: {btime: 50},
		{1, 1311}: {uid: 1000},
		{1, 1314}: {btime: 100},
		{1, 1317}: {btime: 50},
		{1, 1319}: {btime: 50},
		{1, 1323}: {btime: 50, uid: 1000},
	}, deletedFiles(strings.NewReader(maps), wanted, stat))
}

// TestMatches checks that a mapped file stands for a replaced build when its
// owner is that of the build and it was born by the replacement at the
// latest, or at an unknown time.
func TestMatches(t *testing.T) {
	ri := replacedInode{replacedAt: 100, uid: 1000}
	assert.True(t, ri.matches(mappedFile{btime: 100, uid: 1000}))
	assert.True(t, ri.matches(mappedFile{uid: 1000}), "a file of unknown birth time")
	assert.False(t, ri.matches(mappedFile{btime: 101, uid: 1000}), "a file born after the replacement")
	assert.False(t, ri.matches(mappedFile{btime: 50}), "a file of another owner")
}

// TestCheckRunningOwner checks that a process that maps the inode of a
// replaced build of root, in a file a user owns, leaves the build stopped,
// whether the build tracks the process or a pass over every process finds it.
func TestCheckRunningOwner(t *testing.T) {
	r, _, now := testRecorder(t, knownImage)
	r.processes = func() []uint32 { return []uint32{1, 2} }
	mappingOwned(r, 1000, 7)
	key := usage.Key("/usr/sbin/daemon")
	r.mu.Lock()
	w := r.workload(workloadID{kind: usage.KeyHost})
	r.addReplaced(w, key, replacedBuild{replacedAt: now.Unix(), lastSeen: now.Unix(), inos: []replacedInode{{ino: 7, replacedAt: now.Unix(), path: "/usr/sbin/daemon", dev: 1}}, pids: []uint32{1}})
	r.mu.Unlock()
	r.checkRunning(*now)
	r.mu.Lock()
	defer r.mu.Unlock()
	assert.False(t, w.replaced[key].running, "a file of another owner ran the build")
	assert.Equal(t, []uint32{1}, w.replaced[key].pids)
}

// TestRecordHostSkipsMemfd checks that the recorder records no host build of
// a fileless exec or of a memfd, whose name its creator chose, and records a
// removed file that procfs names.
func TestRecordHostSkipsMemfd(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	for _, p := range []string{"", "/memfd:x/../../usr/sbin/sshd" + procmaps.DeletedSuffix, "/memfd:x/usr/sbin/sshd" + procmaps.DeletedSuffix, "/dmabuf:x/../../usr/sbin/sshd" + procmaps.DeletedSuffix} {
		r.RecordRun(hostRun(p, 1, now.Add(-time.Hour)))
	}
	r.RecordRun(hostRun("/usr/sbin/daemon"+procmaps.DeletedSuffix, 2, now.Add(-time.Hour)))
	r.recordSettled(now.Add(settleDelay))
	r.Forward(*now)
	report := lastReport(t, sent)
	assert.Empty(t, report.Keys)
	require.Len(t, report.Replaced, 1)
	assert.Equal(t, usage.Key("/usr/sbin/daemon"), report.Replaced[0].Key)
}

// TestRecordHostRunningSharedInode checks that a process that maps one removed
// file runs the replaced build of that file alone, as the build of another
// file may carry the same inode on another device.
func TestRecordHostRunningSharedInode(t *testing.T) {
	r, _, now := testRecorder(t, knownImage)
	daemon, lib := usage.Key("/usr/sbin/daemon"), usage.Key("/opt/app/lib.so")
	r.mu.Lock()
	w := r.workload(workloadID{kind: usage.KeyHost})
	r.addReplaced(w, daemon, replacedBuild{replacedAt: now.Unix(), lastSeen: now.Unix(), inos: []replacedInode{{ino: 7, replacedAt: now.Unix(), path: "/usr/sbin/daemon", dev: 1}}, pids: []uint32{1}})
	r.addReplaced(w, lib, replacedBuild{replacedAt: now.Unix(), lastSeen: now.Unix(), inos: []replacedInode{{ino: 7, replacedAt: now.Unix(), path: "/opt/app/lib.so", dev: 2}}, pids: []uint32{1}})
	r.mu.Unlock()
	const maps = "55d0c0a00000-55d0c0a2a000 r-xp 00000000 fd:01 7                          /usr/sbin/daemon (deleted)\n"
	r.mappedFiles = func(_ uint32, wanted fileSet) map[fileID]mappedFile {
		return deletedFiles(strings.NewReader(maps), wanted, func(uint64, uint64) (fileStat, error) { return fileStat{id: fileID{1, 7}}, nil })
	}
	r.checkRunning(*now)
	r.mu.Lock()
	defer r.mu.Unlock()
	assert.True(t, w.replaced[daemon].running, "the process maps the daemon")
	assert.False(t, w.replaced[lib].running, "the process maps a file of another device with the inode of the library")
}

// TestRecordReplacedBoundKeepsSystemBuilds checks that at the bound a build
// whose file a user owns goes before one of root, stopped or not, so that a
// user who replaces and runs files of their own leaves the builds of the
// system in place, and that among the others a stopped build goes before one
// that awaits its first check.
func TestRecordReplacedBoundKeepsSystemBuilds(t *testing.T) {
	r, _, now := testRecorder(t, knownImage)
	r.mu.Lock()
	defer r.mu.Unlock()
	w := r.workload(workloadID{kind: usage.KeyHost})
	stopped, unchecked := usage.Key("/usr/lib/libssl.so.3"), usage.Key("/usr/sbin/postgres")
	r.addReplaced(w, stopped, replacedBuild{replacedAt: 1, lastSeen: 1})
	w.replaced[stopped].checked = true
	r.addReplaced(w, unchecked, replacedBuild{replacedAt: 2, lastSeen: 2})
	for i := range maxReplaced - 2 {
		key := usage.Key(fmt.Sprintf("/home/user/lib%d.so", i))
		r.addReplaced(w, key, replacedBuild{replacedAt: now.Unix(), lastSeen: now.Unix(), userOwned: true})
		w.replaced[key].running, w.replaced[key].checked = true, true
	}
	r.addReplaced(w, usage.Key("/home/user/libnew.so"), replacedBuild{replacedAt: now.Unix(), lastSeen: now.Unix(), userOwned: true})
	assert.Len(t, w.replaced, maxReplaced)
	_, ok := w.replaced[stopped]
	assert.True(t, ok, "the builds of a user evicted a stopped build of root")
	_, ok = w.replaced[unchecked]
	assert.True(t, ok, "the builds of a user evicted a build of root that awaits its first check")

	a, b := &replacedBuild{checked: true}, &replacedBuild{}
	assert.True(t, a.goesBefore(b), "a build that awaits its first check went before a stopped one")
}

// TestAddInodeKeepsFirst checks that at maxBuildInodes the first inode of a
// replaced record stays, as the one a daemon most likely runs.
func TestAddInodeKeepsFirst(t *testing.T) {
	var inos []replacedInode
	for ino := uint64(1); ino <= 2*maxBuildInodes; ino++ {
		inos = addInode(inos, replacedInode{ino: ino, path: "/usr/lib/libssl.so.3"})
	}
	var got []uint64
	for _, ri := range inos {
		got = append(got, ri.ino)
	}
	assert.Equal(t, []uint64{1, 6, 7, 8}, got)
}

// TestRecordHostForeignBuild checks that the run of a file other than the one
// at its path on the host, as a process of a mount namespace of its own runs,
// leaves the build at the path and the report as they were.
func TestRecordHostForeignBuild(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	host := filepath.Join(r.hostRoot, "usr/sbin/sshd")
	require.NoError(t, os.MkdirAll(filepath.Dir(host), 0o755))
	require.NoError(t, os.WriteFile(host, []byte("\x7fELF"), 0o755))
	var stat syscall.Stat_t
	require.NoError(t, syscall.Stat(host, &stat))

	r.RecordRun(hostRun("/usr/sbin/sshd", stat.Ino+1, now.Add(time.Minute)))
	r.Forward(*now)
	assert.Empty(t, *sent, "a foreign file at first sight recorded a build")

	pc, file := hostRun("/usr/sbin/sshd", stat.Ino, now.Add(-time.Hour))
	file.UID = stat.Uid
	r.RecordRun(pc, file)
	r.RecordRun(hostRun("/usr/sbin/sshd", stat.Ino+1, now.Add(time.Minute)))
	r.recordSettled(now.Add(settleDelay))
	r.Forward(*now)
	report := lastReport(t, sent)
	assert.Empty(t, report.Replaced, "a foreign file split the build at its path")
	r.mu.Lock()
	defer r.mu.Unlock()
	assert.Equal(t, stat.Ino, r.workloads[workloadID{kind: usage.KeyHost}].builds[usage.Key("/usr/sbin/sshd")].ino)
}

// TestRecordHostDevicesOfBuilds checks that a check reads the device of the
// file of a replaced build from its path and keeps it, the file that replaced
// it lying on the same file system.
func TestRecordHostDevicesOfBuilds(t *testing.T) {
	r, _, now := testRecorder(t, knownImage)
	lib := filepath.Join(r.hostRoot, "usr/lib/libssl.so.3")
	require.NoError(t, os.MkdirAll(filepath.Dir(lib), 0o755))
	require.NoError(t, os.WriteFile(lib, []byte("\x7fELF"), 0o644))
	var stat syscall.Stat_t
	require.NoError(t, syscall.Stat(lib, &stat))
	key := usage.Key("/usr/lib/libssl.so.3")
	r.mu.Lock()
	w := r.workload(workloadID{kind: usage.KeyHost})
	r.addReplaced(w, key, replacedBuild{replacedAt: now.Unix(), lastSeen: now.Unix(), inos: []replacedInode{{ino: stat.Ino + 1, replacedAt: now.Unix(), path: "/usr/lib/libssl.so.3"}}, pids: []uint32{1}})
	r.mu.Unlock()
	var looked fileSet
	r.mappedFiles = func(_ uint32, wanted fileSet) map[fileID]mappedFile {
		looked = wanted
		return nil
	}
	r.checkRunning(*now)
	assert.Equal(t, map[fileID]bool{{uint64(stat.Dev), stat.Ino + 1}: true}, looked.files)
	r.mu.Lock()
	defer r.mu.Unlock()
	assert.Equal(t, uint64(stat.Dev), w.replaced[key].inos[0].dev)
}

// TestPathDevice checks that the device of a path is that of its file, or of
// the nearest directory above it once the file is gone.
func TestPathDevice(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "usr/lib"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "usr/lib/libssl.so.3"), nil, 0o644))
	var stat syscall.Stat_t
	require.NoError(t, syscall.Stat(root, &stat))
	for _, p := range []string{"/usr/lib/libssl.so.3", "/usr/lib/gone.so", "/opt/gone/lib.so"} {
		assert.Equal(t, uint64(stat.Dev), pathDevice(root, p), p)
	}
	assert.Zero(t, pathDevice(filepath.Join(root, "missing"), "/usr/lib/libssl.so.3"))
}

// TestPathDeviceAcrossDevices checks that the device of a path is that of the
// path itself, a link included, and of the nearest directory above it on its
// own file system, apart from the root.
func TestPathDeviceAcrossDevices(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "usr/lib"), 0o755))
	require.NoError(t, os.Symlink("/proc/version", filepath.Join(root, "usr/lib/libssl.so.3")))
	var tmp, proc syscall.Stat_t
	require.NoError(t, syscall.Stat(root, &tmp))
	require.NoError(t, syscall.Stat("/proc", &proc))
	require.NotEqual(t, tmp.Dev, proc.Dev)
	assert.Equal(t, uint64(tmp.Dev), pathDevice(root, "/usr/lib/libssl.so.3"), "the device of the link, not of its target")
	assert.Equal(t, uint64(proc.Dev), pathDevice("", "/proc/self/gone.so"), "the device of the path, not of the root")
}

// TestStatDevice checks that statDevice turns the device of an event, as the
// kernel encodes it, into the device that stat gives, for majors and minors
// past 255 too.
func TestStatDevice(t *testing.T) {
	for _, dev := range []uint64{unix.Mkdev(0, 45), unix.Mkdev(8, 1), unix.Mkdev(259, 300000), unix.Mkdev(4095, 1<<20-1)} {
		assert.Equal(t, dev, statDevice(unix.Major(dev)<<20|unix.Minor(dev)), "%d:%d", unix.Major(dev), unix.Minor(dev))
	}
}

// TestReadMappedFilesProcTree checks readMappedFiles on a procfs tree whose
// map_files links lead to the mapped files, as the kernel's do: a removed file
// counts, with a link left too, as the backup that dpkg links during an
// upgrade keeps, while a link to another inode than that of the line, as a
// mapping made since gives, leaves it out.
func TestReadMappedFilesProcTree(t *testing.T) {
	proc := t.TempDir()
	kernel.WithFakeProcFS(t, proc)

	create := func(name string) (*os.File, syscall.Stat_t) {
		f, err := os.Create(filepath.Join(t.TempDir(), name))
		require.NoError(t, err)
		t.Cleanup(func() { f.Close() })
		ownFile(t, f.Name())
		var stat syscall.Stat_t
		require.NoError(t, syscall.Fstat(int(f.Fd()), &stat))
		return f, stat
	}
	lib, libStat := create("lib.so")
	require.NoError(t, os.Remove(lib.Name()))
	kept, keptStat := create("libz.so.1")
	require.NoError(t, os.Link(kept.Name(), kept.Name()+".dpkg-tmp"))
	require.NoError(t, os.Remove(kept.Name()))
	other, otherStat := create("other.so")
	dir := filepath.Join(proc, "42", "map_files")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.Symlink(fmt.Sprintf("/proc/self/fd/%d", lib.Fd()), filepath.Join(dir, "400000-420000")))
	require.NoError(t, os.Symlink(fmt.Sprintf("/proc/self/fd/%d", kept.Fd()), filepath.Join(dir, "7f0000000000-7f0000001000")))
	require.NoError(t, os.Symlink(other.Name(), filepath.Join(dir, "7f0000002000-7f0000003000")))
	raced := otherStat.Ino + 1000
	maps := fmt.Sprintf("00400000-00420000 r-xp 00000000 fd:01 %d                       /opt/app/lib.so (deleted)\n", libStat.Ino) +
		fmt.Sprintf("7f0000000000-7f0000001000 r-xp 00000000 fd:01 %d                       /usr/lib/libz.so.1 (deleted)\n", keptStat.Ino) +
		fmt.Sprintf("7f0000002000-7f0000003000 r-xp 00000000 fd:01 %d                       /opt/app/raced.so (deleted)\n", raced)
	require.NoError(t, os.WriteFile(filepath.Join(proc, "42", "maps"), []byte(maps), 0o644))
	id := fileID{dev: uint64(libStat.Dev), ino: libStat.Ino}
	keptID := fileID{dev: uint64(keptStat.Dev), ino: keptStat.Ino}
	wanted := newFileSet()
	for _, w := range []fileID{id, keptID, {dev: uint64(otherStat.Dev), ino: otherStat.Ino}, {dev: uint64(otherStat.Dev), ino: raced}} {
		wanted.add(w)
	}
	got := readMappedFiles(42, wanted)
	assert.Equal(t, map[fileID]mappedFile{id: {btime: got[id].btime, uid: libStat.Uid}, keptID: {btime: got[keptID].btime, uid: keptStat.Uid}}, got)
}

// TestReadMappedFiles checks that the process maps a file it mapped before a
// package manager moved its directory aside and removed it, by the device and
// the inode that /proc/self/map_files gives, which takes CAP_SYS_ADMIN.
func TestReadMappedFiles(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "pkg", "lib.so")
	require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
	page := os.Getpagesize()
	require.NoError(t, os.WriteFile(p, make([]byte, page), 0o644))
	f, err := os.Open(p)
	require.NoError(t, err)
	defer f.Close()
	var stat syscall.Stat_t
	require.NoError(t, syscall.Fstat(int(f.Fd()), &stat))
	m, err := syscall.Mmap(int(f.Fd()), 0, page, syscall.PROT_READ, syscall.MAP_PRIVATE)
	require.NoError(t, err)
	defer syscall.Munmap(m)
	addr := uint64(uintptr(unsafe.Pointer(&m[0])))
	if _, err := statFile(fmt.Sprintf("/proc/self/map_files/%x-%x", addr, addr+uint64(page)), 0); errors.Is(err, os.ErrPermission) {
		t.Skip("following /proc/self/map_files takes CAP_SYS_ADMIN")
	}
	moved := filepath.Join(dir, "~kg")
	require.NoError(t, os.Rename(filepath.Dir(p), moved))
	require.NoError(t, os.Remove(filepath.Join(moved, "lib.so")))

	id := fileID{dev: uint64(stat.Dev), ino: stat.Ino}
	wanted := newFileSet()
	wanted.add(id)
	got := readMappedFiles(uint32(os.Getpid()), wanted)
	require.Contains(t, got, id)
	assert.Equal(t, stat.Uid, got[id].uid)
	other := newFileSet()
	other.add(fileID{dev: id.dev + 1, ino: id.ino})
	assert.Empty(t, readMappedFiles(uint32(os.Getpid()), other), "a file of another device with the inode")
}

// TestRecordHostOwnerOfBuilds checks that a replaced build keeps the owner of
// its file through a split and through a check of the package databases.
func TestRecordHostOwnerOfBuilds(t *testing.T) {
	r, _, now := testRecorder(t, knownImage)
	run := func(ino uint64, ctime time.Time, uid uint32) {
		pc, file := hostRun("/home/user/bin/tool", ino, ctime)
		file.UID = uid
		r.RecordRun(pc, file)
		r.recordSettled(now.Add(settleDelay))
	}
	run(1, now.Add(-time.Hour), 1000)
	run(2, now.Add(-time.Minute), 1000)
	r.mu.Lock()
	rb := r.workloads[workloadID{kind: usage.KeyHost}].replaced[usage.Key("/home/user/bin/tool")]
	require.NotNil(t, rb)
	assert.True(t, rb.userOwned)
	assert.Equal(t, uint32(1000), rb.inos[0].uid)
	assert.Equal(t, uint32(1000), r.workloads[workloadID{kind: usage.KeyHost}].builds[usage.Key("/home/user/bin/tool")].uid, "the newer build lost the owner of its file")
	r.mu.Unlock()

	tool := filepath.Join(r.hostRoot, "home/user/bin/tool")
	require.NoError(t, os.MkdirAll(filepath.Dir(tool), 0o755))
	require.NoError(t, os.WriteFile(tool, []byte("\x7fELF"), 0o755))
	ownFile(t, tool)
	var stat syscall.Stat_t
	require.NoError(t, syscall.Stat(tool, &stat))
	r.fingerprint = func(string) string { return "changed" }
	r.checkDatabases(*now)
	r.mu.Lock()
	defer r.mu.Unlock()
	b := r.workloads[workloadID{kind: usage.KeyHost}].builds[usage.Key("/home/user/bin/tool")]
	require.NotNil(t, b)
	assert.Equal(t, stat.Ino, b.ino)
	assert.Equal(t, stat.Uid, b.uid, "the check of the databases lost the owner of the file")
}

// TestRecordHostOlderForeignBuild checks the run of a file other than the one
// at its path on the host: an older build of the same owner counts as
// replaced, while one of another owner, or one changed in the same second as
// the build at the path, is skipped, and the build at the path counts once a
// newer file replaced it.
func TestRecordHostOlderForeignBuild(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	mapping(r)
	host := filepath.Join(r.hostRoot, "usr/sbin/daemon")
	require.NoError(t, os.MkdirAll(filepath.Dir(host), 0o755))
	require.NoError(t, os.WriteFile(host, []byte("\x7fELF"), 0o755))
	var stat syscall.Stat_t
	require.NoError(t, syscall.Stat(host, &stat))
	ctime := time.Unix(stat.Ctim.Sec, 0)
	*now = ctime.Add(time.Minute)
	key := usage.Key("/usr/sbin/daemon")
	run := func(ino uint64, ctime time.Time, uid uint32) {
		pc, file := hostRun("/usr/sbin/daemon", ino, ctime)
		file.UID = uid
		r.RecordRun(pc, file)
		r.recordSettled(now.Add(settleDelay))
	}
	replaced := func() *replacedBuild {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.workloads[workloadID{kind: usage.KeyHost}].replaced[key]
	}
	run(stat.Ino, ctime, stat.Uid)

	run(stat.Ino+1, ctime.Add(-time.Hour), stat.Uid+1)
	assert.Nil(t, replaced(), "an older build of another owner counted")
	run(stat.Ino+2, ctime, stat.Uid)
	assert.Nil(t, replaced(), "a file changed in the same second split the build")
	run(stat.Ino+3, ctime.Add(-time.Hour), stat.Uid)
	require.NotNil(t, replaced(), "an older build of the same owner went unrecorded")

	require.NoError(t, os.Rename(host, host+".old"))
	require.NoError(t, os.WriteFile(host, []byte("\x7fELF new"), 0o755))
	*now = now.Add(time.Minute)
	run(stat.Ino, ctime, stat.Uid)
	r.Forward(*now)
	report := lastReport(t, sent)
	assert.Equal(t, keysOf("/usr/sbin/daemon"), report.Keys)
	assert.Equal(t, []int64{now.Unix()}, report.LastSeen, "the build at the path went unrecorded once replaced")
}

// TestRecordHostUnidentifiedAtPath checks that the run of a file of unknown
// inode at a path that holds a file counts for that path.
func TestRecordHostUnidentifiedAtPath(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	host := filepath.Join(r.hostRoot, "usr/bin/tool")
	require.NoError(t, os.MkdirAll(filepath.Dir(host), 0o755))
	require.NoError(t, os.WriteFile(host, []byte("\x7fELF"), 0o755))
	r.RecordRun(hostRun("/usr/bin/tool", 0, now.Add(-time.Hour)))
	r.Forward(*now)
	assert.Equal(t, keysOf("/usr/bin/tool"), lastReport(t, sent).Keys)
}

// TestRecordHostReplayedDeleted checks that a replayed mapping that procfs
// names deleted counts for a regular file of the device of its path, owned by
// the owner of the file at its path, a link left included, as the backup that
// dpkg links during an upgrade keeps. One of another owner, one with the zero
// metadata of an error of the map_files stat, a file other than a regular one,
// a file of another device, as a mapping of shared memory named /dev/zero
// gives, or one at a path whose stat ends in an error other than ENOENT is
// skipped.
func TestRecordHostReplayedDeleted(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	host := filepath.Join(r.hostRoot, "usr/lib/libssl.so.3")
	require.NoError(t, os.MkdirAll(filepath.Dir(host), 0o755))
	require.NoError(t, os.WriteFile(host, []byte("\x7fELF"), 0o644))
	owner := ownFile(t, host)
	var stat syscall.Stat_t
	require.NoError(t, syscall.Stat(host, &stat))
	require.NoError(t, os.WriteFile(filepath.Join(r.hostRoot, "usr/lib/libz.so.1"), nil, 0o644))
	replay := func(p string, uid uint32, mode uint16, dev uint32) {
		pc, file := hostRun(p+procmaps.DeletedSuffix, stat.Ino+1, now.Add(-time.Hour))
		file.UID, file.Mode, file.NLink, file.Device = uid, mode, 1, dev
		r.RecordRun(pc, file)
		r.recordSettled(now.Add(settleDelay))
	}
	regular := uint16(syscall.S_IFREG | 0o644)
	replay("/usr/lib/libssl.so.3", owner+1, regular, testDevice())
	replay("/usr/lib/gone.so", 0, 0, testDevice())
	replay("/usr/lib/libssl.so.3", owner, syscall.S_IFCHR|0o644, testDevice())
	replay("/usr/lib/libssl.so.3", owner, regular, testDevice()+1)
	replay("/usr/lib/libz.so.1/libssl.so.3", 0, regular, testDevice())
	replay("/usr/lib/libz.so.1/libssl.so.3", 0, regular, 0)
	r.Forward(*now)
	assert.Empty(t, *sent, "a decoy recorded a replaced build")
	replay("/usr/lib/libssl.so.3", owner, regular, testDevice())
	r.Forward(*now)
	require.Len(t, lastReport(t, sent).Replaced, 1)
}

// TestRecordHostOtherUserNamespace checks that of the runs of a process of
// another user namespace than the host's, which can mount files of its own
// over host paths, those of the files whose inodes show them at their paths
// count, while a removed file that procfs names deleted, an older file of the
// owner of the file at its path, a file at a path gone from the host, a file
// of an overlayfs or one of unknown inode is skipped.
func TestRecordHostOtherUserNamespace(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	host := filepath.Join(r.hostRoot, "usr/sbin/sshd")
	require.NoError(t, os.MkdirAll(filepath.Dir(host), 0o755))
	require.NoError(t, os.WriteFile(host, []byte("\x7fELF"), 0o755))
	var stat syscall.Stat_t
	require.NoError(t, syscall.Stat(host, &stat))
	ctime := time.Unix(stat.Ctim.Sec, 0)
	*now = ctime.Add(time.Hour)
	run := func(p string, ino uint64, ctime time.Time) {
		pc, file := hostRun(p, ino, ctime)
		file.UID = stat.Uid
		r.RecordRun(pc, file)
		r.recordSettled(now.Add(settleDelay))
	}
	run("/usr/sbin/sshd", stat.Ino, ctime)
	r.Forward(*now)
	require.Len(t, *sent, 1)

	r.userNS = func(uint32, uint32) (fileID, error) { return fileID{dev: 1, ino: 2}, nil }
	*now = now.Add(time.Minute)
	run("/usr/sbin/sshd"+procmaps.DeletedSuffix, stat.Ino+1, ctime.Add(-time.Hour))
	run("/usr/sbin/sshd", stat.Ino+2, ctime.Add(-time.Hour))
	run("/usr/lib/node_modules/foo/x.js", stat.Ino+3, ctime.Add(-time.Hour))
	run("/usr/bin/unknown", 0, ctime.Add(-time.Hour))
	pc, file := hostRun("/usr/lib/node_modules/foo/x.js", stat.Ino+4, ctime.Add(-time.Hour))
	file.Flags |= model.UpperLayer
	r.RecordRun(pc, file)
	r.recordSettled(now.Add(settleDelay))
	r.Forward(*now)
	assert.Len(t, *sent, 1, "a process of another user namespace recorded a file other than the one at its path")

	tool := filepath.Join(r.hostRoot, "usr/bin/tool")
	require.NoError(t, os.MkdirAll(filepath.Dir(tool), 0o755))
	require.NoError(t, os.WriteFile(tool, []byte("\x7fELF"), 0o755))
	var toolStat syscall.Stat_t
	require.NoError(t, syscall.Stat(tool, &toolStat))
	run("/usr/sbin/sshd", stat.Ino, ctime)
	run("/usr/bin/tool", toolStat.Ino, time.Unix(toolStat.Ctim.Sec, 0))
	r.recordSettled(now.Add(settleDelay))
	r.Forward(*now)
	report := lastReport(t, sent)
	assert.Equal(t, keysOf("/usr/bin/tool", "/usr/sbin/sshd"), report.Keys, "the run of a file at its path went unrecorded")
	assert.Equal(t, []int64{now.Unix(), now.Unix()}, report.LastSeen)
}

// TestNamespace checks that the namespace of a process is the file that procfs
// links for it, read through its thread when the leader is gone, and that a
// process gone, or one of a host whose namespace went unread, runs outside the
// user namespace of the host.
func TestNamespace(t *testing.T) {
	self := uint32(os.Getpid())
	for _, kind := range []string{"user", "mnt"} {
		var stat syscall.Stat_t
		require.NoError(t, syscall.Stat(fmt.Sprintf("/proc/%d/ns/%s", self, kind), &stat))
		ns, err := namespace(kind, self, 0)
		require.NoError(t, err)
		assert.Equal(t, fileID{dev: uint64(stat.Dev), ino: stat.Ino}, ns, kind)
	}
	host, err := namespace("user", self, 0)
	require.NoError(t, err)
	got, err := newRecorder(DefaultConfig(), nil, nil, t.TempDir(), 0, 0, false).userNS(self, 0)
	require.NoError(t, err)
	assert.Equal(t, host, got)

	proc := t.TempDir()
	kernel.WithFakeProcFS(t, proc)
	for _, kind := range []string{"user", "mnt"} {
		thread := filepath.Join(proc, "42", "task", "43", "ns", kind)
		require.NoError(t, os.MkdirAll(filepath.Dir(thread), 0o755))
		require.NoError(t, os.WriteFile(thread, nil, 0o644))
		var stat syscall.Stat_t
		require.NoError(t, syscall.Stat(thread, &stat))
		ns, err := namespace(kind, 42, 43)
		require.NoError(t, err)
		assert.Equal(t, fileID{dev: uint64(stat.Dev), ino: stat.Ino}, ns, "the %s namespace of a thread of a leader gone", kind)
	}
	_, err = namespace("user", 42, 0)
	assert.Error(t, err, "the namespace of a process gone")
}

// TestRecordHostOtherMountNamespace checks that the run of a file that a
// process reached through a mount of another mount namespace, as
// /proc/<pid>/root or a passed descriptor gives, or through a mount of unknown
// ID, is skipped when the file differs from the file at its host path: a
// removed file that procfs names deleted, an older file of the owner of the
// file at its path, a file at a path gone from the host, or a file of unknown
// inode. The build that the path last ran counts, as do a file at its path and
// a file of unknown inode through a mount of unknown ID.
func TestRecordHostOtherMountNamespace(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	host := filepath.Join(r.hostRoot, "usr/sbin/sshd")
	require.NoError(t, os.MkdirAll(filepath.Dir(host), 0o755))
	require.NoError(t, os.WriteFile(host, []byte("\x7fELF"), 0o755))
	var stat syscall.Stat_t
	require.NoError(t, syscall.Stat(host, &stat))
	ctime := time.Unix(stat.Ctim.Sec, 0)
	*now = ctime.Add(time.Hour)
	run := func(p string, ino uint64, ctime time.Time, mount uint32) {
		pc, file := hostRun(p, ino, ctime)
		file.UID, file.MountID = stat.Uid, mount
		r.RecordRun(pc, file)
		r.recordSettled(now.Add(settleDelay))
	}
	run("/usr/sbin/sshd", stat.Ino, ctime, testMount())
	r.Forward(*now)
	require.Len(t, *sent, 1)

	const other = 1<<31 - 1
	r.mounts.(testMountResolver)[other] = model.Mount{NamespaceInode: testMntNS() + 1, FSType: "ext4"}
	*now = now.Add(r.cfg.RunGap + time.Minute)
	run("/usr/sbin/sshd"+procmaps.DeletedSuffix, stat.Ino+1, ctime.Add(-time.Hour), other)
	run("/usr/sbin/sshd", stat.Ino+2, ctime.Add(-time.Hour), other)
	run("/usr/lib/node_modules/foo/x.js", stat.Ino+3, ctime.Add(-time.Hour), other)
	run("/usr/bin/layered", 0, ctime.Add(-time.Hour), other)
	run("/usr/sbin/sshd", stat.Ino+4, ctime.Add(-time.Hour), 0)
	r.recordSettled(now.Add(settleDelay))
	r.Forward(*now)
	assert.Len(t, *sent, 1, "a file reached through another mount namespace counted")

	tool := filepath.Join(r.hostRoot, "usr/bin/tool")
	require.NoError(t, os.MkdirAll(filepath.Dir(tool), 0o755))
	require.NoError(t, os.WriteFile(tool, []byte("\x7fELF"), 0o755))
	var toolStat syscall.Stat_t
	require.NoError(t, syscall.Stat(tool, &toolStat))
	run("/usr/sbin/sshd", stat.Ino, ctime, other)
	run("/usr/bin/tool", toolStat.Ino, time.Unix(toolStat.Ctim.Sec, 0), other)
	run("/usr/bin/script", 0, ctime, 0)
	r.recordSettled(now.Add(settleDelay))
	r.Forward(*now)
	report := lastReport(t, sent)
	assert.Equal(t, keysOf("/usr/bin/script", "/usr/bin/tool", "/usr/sbin/sshd"), report.Keys, "the run of a file at its path went unrecorded")
	assert.Equal(t, []int64{now.Unix(), now.Unix(), now.Unix()}, report.LastSeen)
}

// TestFileView checks that the view of the event of a host process takes the
// type of the file system of the mount of the file, and whether that mount
// belongs to the mount namespace of the process and to that of the host, from
// the mount resolver, and the user namespace of the process from its reads. A
// namespace inode of 0 counts as foreign to every namespace.
func TestFileView(t *testing.T) {
	r, _, _ := testRecorder(t, knownImage)
	const own, host, other = 1<<31 - 1, 1<<31 - 2, 1<<31 - 3
	r.hostMntNS = 7
	r.mounts = testMountResolver{
		own:   {NamespaceInode: 5, FSType: "fuse.sshfs"},
		host:  {NamespaceInode: 7, FSType: "ext4"},
		other: {NamespaceInode: 9, FSType: "tmpfs"},
	}
	pc, file := hostRun("/usr/bin/tool", 1, time.Unix(1700000000, 0))
	pc.MntNS = 5
	for mount, want := range map[uint32]fileView{
		own:   {fstype: "fuse.sshfs", own: true},
		host:  {fstype: "ext4", host: true},
		other: {fstype: "tmpfs"},
		0:     {},
		42:    {},
	} {
		file.MountID = mount
		assert.Equal(t, want, r.mountView(pc, file), "mount %d", mount)
	}
	file.MountID = own
	pc.MntNS = 0
	assert.Equal(t, fileView{fstype: "fuse.sshfs"}, r.mountView(pc, file), "a process of unknown mount namespace")
	const unknown = 1<<31 - 4
	r.mounts.(testMountResolver)[unknown] = model.Mount{FSType: "ext4"}
	r.hostMntNS = 0
	file.MountID = unknown
	assert.Equal(t, fileView{fstype: "ext4"}, r.mountView(pc, file), "a mount of unknown namespace for a process and a host of unknown mount namespaces")
	file.MountID = own
	r.mounts = pidMountResolver{testMountResolver{own: {NamespaceInode: 5, FSType: "fuse.sshfs"}}, pc.Pid}
	assert.Equal(t, "fuse.sshfs", r.mountView(pc, file).fstype, "the mount resolver took another process than the event's")
	r.mounts = nil
	assert.Equal(t, fileView{}, r.mountView(pc, file), "a recorder without a mount resolver")

	var v fileView
	r.readUser(pc, &v)
	assert.Equal(t, fileView{hostUser: true}, v)
	r.userNS = func(uint32, uint32) (fileID, error) { return fileID{dev: 1, ino: 2}, nil }
	v = fileView{}
	r.readUser(pc, &v)
	assert.Equal(t, fileView{}, v, "a process of another user namespace")
	r.userNS = func(uint32, uint32) (fileID, error) { return fileID{}, os.ErrNotExist }
	r.hostUserNS = fileID{}
	v = fileView{}
	r.readUser(pc, &v)
	assert.Equal(t, fileView{gone: true}, v, "a process gone, of a host whose user namespace went unread")
}

// TestRecordHostUnverifiedFiles checks that the run of a file whose path a stat
// of root ends in an error other than ENOENT for, or of a file of a FUSE file
// system, whose daemon chooses the owners of its files, credits only the keys
// of its path, and that a removed file of a FUSE file system is skipped.
func TestRecordHostUnverifiedFiles(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	const fuse = 1<<31 - 1
	r.mounts.(testMountResolver)[fuse] = model.Mount{NamespaceInode: testMntNS(), FSType: "fuse.sshfs"}
	require.NoError(t, os.MkdirAll(filepath.Join(r.hostRoot, "usr/lib"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(r.hostRoot, "usr/lib/libz.so.1"), nil, 0o644))
	r.RecordRun(hostRun("/usr/lib/libz.so.1/x.so", 7, now.Add(-time.Hour)))
	pc, file := hostRun("/home/user/mnt/tool", 8, now.Add(-time.Hour))
	file.MountID = fuse
	r.RecordRun(pc, file)
	pc, file = hostRun("/home/user/mnt/lib.so"+procmaps.DeletedSuffix, 9, now.Add(-time.Hour))
	file.MountID = fuse
	r.RecordRun(pc, file)
	r.Forward(*now)
	report := lastReport(t, sent)
	assert.Equal(t, keysOf("/home/user/mnt/tool", "/usr/lib/libz.so.1/x.so"), report.Keys)
	assert.Empty(t, report.Replaced, "a removed file of a FUSE file system went in as a replaced build")
	r.mu.Lock()
	defer r.mu.Unlock()
	assert.Empty(t, r.workloads[workloadID{kind: usage.KeyHost}].builds, "a build went in for a file of unverified identity")
}

// TestRecordHostForeignUserFileSystem checks that the run of a file of a FUSE
// file system counts only at a host path: a process of another user
// namespace, as unshare -Urm gives, can mount FUSE over a host path, and a
// process can reach a FUSE mount of another mount namespace through
// /proc/<pid>/root.
func TestRecordHostForeignUserFileSystem(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	const fuse, foreign = 1<<31 - 1, 1<<31 - 2
	r.mounts.(testMountResolver)[fuse] = model.Mount{NamespaceInode: testMntNS(), FSType: "fuse.sshfs"}
	r.mounts.(testMountResolver)[foreign] = model.Mount{NamespaceInode: testMntNS() + 1, FSType: "fuse.sshfs"}
	hostNS := r.userNS
	run := func(p string, mount uint32) {
		pc, file := hostRun(p, 8, now.Add(-time.Hour))
		file.MountID = mount
		r.RecordRun(pc, file)
	}
	r.userNS = func(uint32, uint32) (fileID, error) { return fileID{dev: 1, ino: 2}, nil }
	run("/usr/sbin/sshd", fuse)
	r.userNS = hostNS
	run("/usr/sbin/nginx", foreign)
	r.Forward(*now)
	assert.Empty(t, *sent, "a file of FUSE counted elsewhere than at a host path")
	run("/usr/sbin/crond", fuse)
	r.Forward(*now)
	assert.Equal(t, keysOf("/usr/sbin/crond"), lastReport(t, sent).Keys)
}

// TestUserFileSystem checks that the file systems whose daemons choose the
// owners of their files are those of FUSE.
func TestUserFileSystem(t *testing.T) {
	for _, fstype := range []string{"fuse", "fuseblk", "fuse.sshfs", "fuse.portal"} {
		assert.True(t, userFileSystem(fstype), fstype)
	}
	for _, fstype := range []string{"ext4", "xfs", "btrfs", "overlay", "tmpfs", "nfs4", "fusectl", ""} {
		assert.False(t, userFileSystem(fstype), fstype)
	}
}

// TestRecordHostOpenView checks that an open of a host file keeps the view of
// its process from the open on, so that a file of FUSE that a process opened
// credits only the keys of its path once settled, after its mount and its
// process went.
func TestRecordHostOpenView(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	const fuse = 1<<31 - 1
	r.mounts.(testMountResolver)[fuse] = model.Mount{NamespaceInode: testMntNS(), FSType: "fuse.sshfs"}
	lib := filepath.Join(r.hostRoot, "home/user/mnt/libfoo.so.1")
	require.NoError(t, os.MkdirAll(filepath.Dir(lib), 0o755))
	require.NoError(t, os.WriteFile(lib, []byte("\x7fELF"), 0o644))
	var st syscall.Stat_t
	require.NoError(t, syscall.Stat(lib, &st))
	pc, open := hostRun("/home/user/mnt/libfoo.so.1", st.Ino, time.Unix(st.Ctim.Sec, 0))
	open.Mode, open.UID, open.MountID = syscall.S_IFREG|0o644, st.Uid, fuse
	r.RecordOpen(pc, open)
	delete(r.mounts.(testMountResolver), fuse)
	r.userNS = func(uint32, uint32) (fileID, error) { return fileID{}, os.ErrNotExist }
	r.recordSettled(now.Add(settleDelay))
	r.Forward(*now)
	assert.Equal(t, keysOf("/home/user/mnt/libfoo.so.1"), lastReport(t, sent).Keys)
	r.mu.Lock()
	defer r.mu.Unlock()
	assert.Empty(t, r.workloads[workloadID{kind: usage.KeyHost}].builds, "an open of a file of FUSE went in as a build")
}

// TestRecordHostForeignRunWaits checks that the run of a file of root other
// than the build its path last ran, by a process of another user namespace,
// through a mount of another mount namespace, or through a mount of a mount
// namespace of its own, as a setuid sandbox builds, waits to settle, as the
// process can choose the host path that the stat of the file at the path
// walks. It counts once settled when the file is in place, even when its start
// is that of a program of an interpreter of binfmt_misc, which an open of the
// file leaves out, and when it merges with such an open.
func TestRecordHostForeignRunWaits(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	stats := 0
	statx = func(dirfd int, path string, flags int, mask int, stx *unix.Statx_t) error {
		stats++
		err := unix.Statx(dirfd, path, flags, mask, stx)
		stx.Uid = 0
		return err
	}
	t.Cleanup(func() { statx = unix.Statx })
	const other = 1<<31 - 1
	r.mounts.(testMountResolver)[other] = model.Mount{NamespaceInode: testMntNS() + 1, FSType: "ext4"}
	hostNS := r.userNS
	otherNS := func(uint32, uint32) (fileID, error) { return fileID{dev: 1, ino: 2}, nil }
	const private = 1<<31 - 2
	r.mounts.(testMountResolver)[private] = model.Mount{NamespaceInode: testMntNS() + 2, FSType: "ext4"}
	for _, tc := range []struct {
		path, start string
		ns          func(uint32, uint32) (fileID, error)
		mntNS       uint32
		mount       uint32
	}{
		{"/usr/bin/tool", "\x7fELF", otherNS, testMntNS(), testMount()},
		{"/usr/bin/app", "MZ\x90\x00", otherNS, testMntNS(), testMount()},
		{"/usr/bin/cat", "\x7fELF", hostNS, testMntNS(), other},
		{"/usr/bin/ls", "\x7fELF", hostNS, testMntNS() + 2, private},
	} {
		f := filepath.Join(r.hostRoot, tc.path)
		require.NoError(t, os.MkdirAll(filepath.Dir(f), 0o755))
		require.NoError(t, os.WriteFile(f, []byte(tc.start), 0o755))
		var st syscall.Stat_t
		require.NoError(t, syscall.Stat(f, &st))
		r.userNS = tc.ns
		pc, file := hostRun(tc.path, st.Ino, time.Unix(st.Ctim.Sec, 0))
		pc.MntNS, file.UID, file.MountID = tc.mntNS, 0, tc.mount
		r.RecordOpen(pc, file)
		r.RecordRun(pc, file)
	}
	r.Forward(*now)
	assert.Zero(t, stats, "the run of a process elsewhere than at a host path walked its host path on the goroutine of the events")
	assert.Empty(t, *sent)
	r.recordSettled(now.Add(settleDelay))
	r.Forward(*now)
	assert.Equal(t, keysOf("/usr/bin/app", "/usr/bin/cat", "/usr/bin/ls", "/usr/bin/tool"), lastReport(t, sent).Keys)
}

// TestWalkedHostMounts checks that a run of a file of root stats the file at
// its host path as the event comes for a process of the user namespace of the
// host that reached its file through a mount of the mount namespace of the
// host, or of its own while that of the host is unknown, or through a mount of
// unknown ID.
func TestWalkedHostMounts(t *testing.T) {
	r, _, _ := testRecorder(t, knownImage)
	for _, tc := range []struct {
		name    string
		v       fileView
		mount   uint32
		hostMnt uint32
		want    bool
	}{
		{"a mount of the host", fileView{hostUser: true, own: true, host: true}, 7, 1, true},
		{"a mount of the host from a namespace of its own", fileView{hostUser: true, host: true}, 7, 1, true},
		{"a mount of a namespace of its own", fileView{hostUser: true, own: true}, 7, 1, false},
		{"a mount of its own while the namespace of the host is unknown", fileView{hostUser: true, own: true}, 7, 0, true},
		{"a mount of another namespace while that of the host is unknown", fileView{hostUser: true}, 7, 0, false},
		{"a mount of unknown ID", fileView{hostUser: true}, 0, 1, true},
		{"another user namespace", fileView{own: true, host: true}, 7, 1, false},
		{"another user namespace through a mount of unknown ID", fileView{}, 0, 1, false},
	} {
		r.hostMntNS = tc.hostMnt
		assert.Equal(t, tc.want, r.walkedHostMounts(tc.v, tc.mount), tc.name)
	}
}

// TestRecordHostRunOfUnknownMount checks that the run of a file of root by a
// process of the host user namespace through a mount of unknown ID, as the
// replay gives on Linux 4.11 to 5.7, takes the stat of the file at its path as
// it comes, and counts at once, apart from the opens that wait to settle.
func TestRecordHostRunOfUnknownMount(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	tool := filepath.Join(r.hostRoot, "usr/bin/tool")
	require.NoError(t, os.MkdirAll(filepath.Dir(tool), 0o755))
	require.NoError(t, os.WriteFile(tool, []byte("\x7fELF"), 0o755))
	var st syscall.Stat_t
	require.NoError(t, syscall.Stat(tool, &st))
	rootOwned(t, tool)
	pc, file := hostRun("/usr/bin/tool", st.Ino, time.Unix(st.Ctim.Sec, 0))
	file.UID, file.MountID = 0, 0
	r.RecordRun(pc, file)
	assert.Zero(t, r.Stats().SettlingOpens, "the run waited to settle")
	r.Forward(*now)
	assert.Equal(t, keysOf("/usr/bin/tool"), lastReport(t, sent).Keys)
}

// TestRecordHostInodeOfAnotherOwner checks that a file that carries the inode
// number of the file at its host path, or of the build that the path last
// ran, with another owner, as a file system of a user namespace of a user can
// give, differs from that file: from another user namespace it records
// nothing, and from the user namespace of the host it leaves that build as it
// was, before and after a package replaced the file.
func TestRecordHostInodeOfAnotherOwner(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	host := filepath.Join(r.hostRoot, "usr/bin/sudo")
	require.NoError(t, os.MkdirAll(filepath.Dir(host), 0o755))
	require.NoError(t, os.WriteFile(host, []byte("\x7fELF"), 0o755))
	owner := ownFile(t, host)
	var stat syscall.Stat_t
	require.NoError(t, syscall.Stat(host, &stat))
	ctime := time.Unix(stat.Ctim.Sec, 0)
	*now = ctime.Add(time.Hour)
	r.userNS = func(uint32, uint32) (fileID, error) { return fileID{dev: 1, ino: 2}, nil }
	key := usage.Key("/usr/bin/sudo")
	run := func(uid uint32) {
		pc, file := hostRun("/usr/bin/sudo", stat.Ino, ctime)
		file.UID = uid
		r.RecordRun(pc, file)
		r.recordSettled(now.Add(settleDelay))
	}
	run(owner + 1)
	r.Forward(*now)
	assert.Empty(t, *sent, "a file of another owner with the inode of the host file counted as in place")

	run(owner)
	r.Forward(*now)
	require.Len(t, *sent, 1)
	ranAt := now.Unix()
	lastSeen := func() int64 {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.workloads[workloadID{kind: usage.KeyHost}].keys[key].lastSeen
	}
	*now = now.Add(time.Minute)
	run(owner + 1)
	assert.Equal(t, ranAt, lastSeen(), "a file of another owner with the inode of the build that its path last ran counted as that build")

	r.userNS = func(pid, tid uint32) (fileID, error) { return namespace("user", pid, tid) }
	require.NoError(t, os.Rename(host, host+".old"))
	require.NoError(t, os.WriteFile(host, []byte("\x7fELF new"), 0o755))
	run(owner + 1)
	assert.Equal(t, ranAt, lastSeen(), "a file of another owner with the inode of the build that its path last ran counted as that build once a package replaced it")
	r.mu.Lock()
	defer r.mu.Unlock()
	assert.Equal(t, owner, r.workloads[workloadID{kind: usage.KeyHost}].builds[key].uid)
}

// TestRecordHostLayeredFileOfProcessGone checks that a file of unknown inode of
// a process gone before its event counts on an overlayfs host root, whose
// files all carry the inodes of their layers, through a mount of the mount
// namespace of the host, and is skipped on another root, through a mount of
// another namespace, or from a process of another user namespace.
func TestRecordHostLayeredFileOfProcessGone(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	const other = 1<<31 - 1
	r.mounts.(testMountResolver)[other] = model.Mount{NamespaceInode: testMntNS() + 1, FSType: "overlay"}
	r.userNS = func(uint32, uint32) (fileID, error) { return fileID{}, os.ErrNotExist }
	run := func(p string, mount uint32) {
		pc, file := hostRun(p, 0, now.Add(-time.Hour))
		file.MountID = mount
		r.RecordRun(pc, file)
	}
	run("/usr/bin/ls", testMount())
	r.Forward(*now)
	assert.Empty(t, *sent, "a file of unknown inode of a process gone counted on a host root other than an overlayfs")

	r.hostRootOverlay = true
	run("/usr/bin/cat", other)
	r.Forward(*now)
	assert.Empty(t, *sent, "a file of unknown inode of a process gone counted through a mount of another namespace")
	run("/usr/bin/ls", testMount())
	r.Forward(*now)
	assert.Equal(t, keysOf("/usr/bin/ls"), lastReport(t, sent).Keys, "a file of unknown inode of a process gone went unrecorded on an overlayfs host root")

	r.userNS = func(uint32, uint32) (fileID, error) { return fileID{dev: 1, ino: 2}, nil }
	run("/usr/bin/cp", testMount())
	r.Forward(*now)
	assert.Len(t, *sent, 1, "a file of unknown inode counted from another user namespace")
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
	r.mappedFiles = func(pid uint32, wanted fileSet) map[fileID]mappedFile {
		if pid == other {
			return mapsFiles(wanted, 1)
		}
		return nil
	}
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

// TestCheckRunningPassEarliest checks that the pass over every process names
// the earliest replaced build that a process runs.
func TestCheckRunningPassEarliest(t *testing.T) {
	r, _, now := testRecorder(t, knownImage)
	r.processes = func() []uint32 { return []uint32{2} }
	r.mappedFiles = func(pid uint32, wanted fileSet) map[fileID]mappedFile {
		if pid == 2 {
			return mapsFiles(wanted, 7, 8)
		}
		return nil
	}
	key := usage.Key("/usr/sbin/daemon")
	r.mu.Lock()
	w := r.workload(workloadID{kind: usage.KeyHost})
	r.addReplaced(w, key, replacedBuild{replacedAt: 100, lastSeen: 100, inos: []replacedInode{{ino: 8, replacedAt: 200, path: "/usr/sbin/daemon", dev: 1}, {ino: 7, replacedAt: 100, path: "/usr/sbin/daemon", dev: 1}}, pids: []uint32{1}})
	r.mu.Unlock()
	r.checkRunning(*now)
	r.mu.Lock()
	defer r.mu.Unlock()
	assert.True(t, w.replaced[key].running)
	assert.Equal(t, int64(100), w.replaced[key].replacedAt, "the pass named a later build than the earliest that runs")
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
		w.replaced[key].checked = true
	}
	r.addReplaced(w, maxReplaced, replacedBuild{replacedAt: at, lastSeen: at})
	assert.Len(t, w.replaced, maxReplaced)
	_, ok := w.replaced[0]
	assert.True(t, ok, "the running build stays")
	_, ok = w.replaced[1]
	assert.False(t, ok, "the first build that no process runs goes")
}

// TestReplacedBoundKeepsRunningBuilds checks that at a bound of builds that a
// check read running, a new build goes itself, as does a build of a user at a
// bound of builds of root, while a new build of root takes the place of an
// older one that awaits its first check.
func TestReplacedBoundKeepsRunningBuilds(t *testing.T) {
	r, _, now := testRecorder(t, knownImage)
	r.mu.Lock()
	defer r.mu.Unlock()
	w := r.workload(workloadID{kind: usage.KeyHost})
	at := now.Unix()
	for key := uint64(0); key < maxReplaced; key++ {
		r.addReplaced(w, key, replacedBuild{replacedAt: int64(key) + 1, lastSeen: at})
		w.replaced[key].running, w.replaced[key].checked = true, true
	}
	r.addReplaced(w, maxReplaced, replacedBuild{replacedAt: at, lastSeen: at})
	assert.Len(t, w.replaced, maxReplaced)
	_, ok := w.replaced[maxReplaced]
	assert.False(t, ok, "a new build took the place of a running one")

	w.replaced[0].running, w.replaced[0].checked = false, false
	r.addReplaced(w, maxReplaced+1, replacedBuild{replacedAt: at, lastSeen: at, userOwned: true})
	_, ok = w.replaced[maxReplaced+1]
	assert.False(t, ok, "a build of a user took the place of one of root")
	r.addReplaced(w, maxReplaced+2, replacedBuild{replacedAt: at, lastSeen: at})
	_, ok = w.replaced[0]
	assert.False(t, ok, "a new build of root left in place an older one that awaits its first check")
	_, ok = w.replaced[maxReplaced+2]
	assert.True(t, ok)
	assert.Len(t, w.replaced, maxReplaced)
}

// TestReplacedBoundDropReports checks that the report goes out when a check of
// the package databases at a bound of running builds splits a build that the
// bound then drops, as the usage of its path left the keys.
func TestReplacedBoundDropReports(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	r.fingerprint = func(string) string { return "databases" }
	r.hostDatabases = "databases"
	host := filepath.Join(r.hostRoot, "usr/sbin/sshd")
	require.NoError(t, os.MkdirAll(filepath.Dir(host), 0o755))
	require.NoError(t, os.WriteFile(host, []byte("\x7fELF"), 0o755))
	var stat syscall.Stat_t
	require.NoError(t, syscall.Stat(host, &stat))
	*now = time.Unix(stat.Ctim.Sec, 0).Add(time.Hour)
	pc, file := hostRun("/usr/sbin/sshd", stat.Ino, time.Unix(stat.Ctim.Sec, 0))
	file.UID = stat.Uid
	r.RecordRun(pc, file)
	r.recordSettled(now.Add(settleDelay))
	r.mu.Lock()
	w := r.workloads[workloadID{kind: usage.KeyHost}]
	for key := uint64(1); key <= maxReplaced; key++ {
		w.replaced[key] = &replacedBuild{replacedAt: 1, lastSeen: 1, running: true, checked: true}
	}
	r.mu.Unlock()
	r.Forward(*now)
	require.Equal(t, keysOf("/usr/sbin/sshd"), lastReport(t, sent).Keys)

	require.NoError(t, os.Rename(host, host+".old"))
	require.NoError(t, os.WriteFile(host, []byte("\x7fELF new"), 0o755))
	r.fingerprint = func(string) string { return "changed" }
	*now = now.Add(time.Minute)
	r.checkDatabases(*now)
	r.Forward(*now)
	report := lastReport(t, sent)
	assert.Empty(t, report.Keys, "the report kept the usage of a build that the bound dropped")
	assert.Len(t, report.Replaced, maxReplaced)
}

// TestCheckSpacing checks that a check of the replaced builds waits
// checkSpacing times as long as the last one took, that a new build awaits its
// check meanwhile, and that the tick that ends the hold checks at once, after
// which the spacing holds again.
func TestCheckSpacing(t *testing.T) {
	r, _, now := testRecorder(t, knownImage)
	checks := 0
	r.mappedFiles = func(pid uint32, _ fileSet) map[fileID]mappedFile {
		if pid == 1 {
			checks++
			*now = now.Add(time.Second)
		}
		return nil
	}
	add := func(p string) uint64 {
		r.mu.Lock()
		defer r.mu.Unlock()
		key := usage.Key(p)
		r.addReplaced(r.workload(workloadID{kind: usage.KeyHost}), key, replacedBuild{replacedAt: now.Unix(), lastSeen: now.Unix(), inos: []replacedInode{{ino: 7, replacedAt: now.Unix(), path: p, dev: 1}}, pids: []uint32{1}})
		return key
	}
	add("/usr/sbin/daemon")
	start := *now
	r.checkNewReplaced(start)
	require.Equal(t, 1, checks)

	other := add("/usr/sbin/other")
	r.settle(start.Add(checkSpacing*time.Second - time.Millisecond))
	assert.Equal(t, 1, checks, "a check ran before checkSpacing times as long as the last one took")
	r.mu.Lock()
	assert.False(t, r.workloads[workloadID{kind: usage.KeyHost}].replaced[other].checked)
	r.mu.Unlock()
	second := start.Add(checkSpacing * time.Second)
	r.settle(second)
	require.Equal(t, 2, checks)

	r.held.Store(true)
	releaseAt := second
	r.releaseAt.Store(&releaseAt)
	add("/usr/sbin/third")
	r.settle(second.Add(time.Second))
	assert.Equal(t, 3, checks, "the check of a new build waited for the spacing ahead of the end of the hold")
	assert.False(t, r.held.Load())

	add("/usr/sbin/fourth")
	r.settle(second.Add(2 * time.Second))
	assert.Equal(t, 3, checks, "a check ran ahead of the spacing past the end of the hold")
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
// host ends the usage of the builds of the host files a package replaced since
// they ran, and keeps the usage of a file a package removed at its path.
func TestCheckHostDatabases(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	*now = time.Now().Add(time.Hour)
	databases := "before"
	r.fingerprint = func(string) string { return databases }
	r.hostDatabases = databases

	paths := []string{"/usr/bin/upgraded", "/usr/bin/removed", "/usr/bin/kept"}
	inodes := make(map[string]uint64)
	var owner uint32
	for _, p := range paths {
		f := filepath.Join(r.hostRoot, p)
		require.NoError(t, os.MkdirAll(filepath.Dir(f), 0o755))
		require.NoError(t, os.WriteFile(f, []byte("\x7fELF"), 0o755))
		var stat syscall.Stat_t
		require.NoError(t, syscall.Stat(f, &stat))
		inodes[p] = stat.Ino
		pc, file := hostRun(p, stat.Ino, time.Unix(stat.Ctim.Sec, stat.Ctim.Nsec))
		file.UID, owner = stat.Uid, stat.Uid
		r.RecordRun(pc, file)
	}
	r.recordSettled(now.Add(settleDelay))
	ranAt := now.Unix()
	mappingOwned(r, owner, inodes["/usr/bin/upgraded"])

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
	ownFile(t, installed)
	var stat syscall.Stat_t
	require.NoError(t, syscall.Stat(installed, &stat))
	*now = time.Unix(stat.Ctim.Sec, 0).Add(time.Hour)
	mappingOwned(r, stat.Uid, stat.Ino+1)

	pc, file := hostRun("/usr/lib/libssl.so.3"+procmaps.DeletedSuffix, stat.Ino+1, now.Add(-time.Hour))
	file.UID = stat.Uid
	r.RecordRun(pc, file)
	r.recordSettled(now.Add(settleDelay))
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
	r.RecordRun(hostRun("/usr/lib/libssl.so.3"+procmaps.DeletedSuffix, 0, *now))
	r.recordSettled(now.Add(settleDelay))
	r.checkNewReplaced(*now)
	r.Forward(*now)
	report := lastReport(t, sent)
	assert.Empty(t, report.Keys)
	assert.Equal(t, []usage.Replaced{{Key: usage.Key("/usr/lib/libssl.so.3"), ReplacedAt: now.Unix(), LastSeen: now.Unix(), Flags: usage.FlagRoot}}, report.Replaced)
}

// TestCheckHostSpacing checks that the check of the host waits for the
// spacing of checks too, ten times as long as the last check took.
func TestCheckHostSpacing(t *testing.T) {
	r, _, now := testRecorder(t, knownImage)
	checks := 0
	r.mappedFiles = func(pid uint32, _ fileSet) map[fileID]mappedFile {
		if pid == 1 {
			checks++
			*now = now.Add(time.Second)
		}
		return nil
	}
	r.mu.Lock()
	r.addReplaced(r.workload(workloadID{kind: usage.KeyHost}), usage.Key("/usr/sbin/daemon"), replacedBuild{replacedAt: now.Unix(), lastSeen: now.Unix(), inos: []replacedInode{{ino: 7, replacedAt: now.Unix(), path: "/usr/sbin/daemon", dev: 1}}, pids: []uint32{1}})
	r.mu.Unlock()
	start := *now
	r.checkNewReplaced(start)
	require.Equal(t, 1, checks)
	r.checkHost(start.Add(5 * time.Second))
	assert.Equal(t, 1, checks, "the check of the host ran ahead of the spacing")
	r.settle(start.Add(9 * time.Second))
	assert.Equal(t, 1, checks, "a check ran 9 s after one that took 1 s")
	r.settle(start.Add(10 * time.Second))
	assert.Equal(t, 2, checks, "the check that the check of the host asked for went unread")
}

// TestRecordHostReplacedTwiceBeforeCheck checks that a second replacement of
// a file before the first check keeps the record of the build that a process
// runs, with its replacement time.
func TestRecordHostReplacedTwiceBeforeCheck(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	mapping(r, 1)
	key := usage.Key("/usr/sbin/daemon")
	r.RecordRun(hostRun("/usr/sbin/daemon", 1, now.Add(-time.Hour)))
	first := now.Add(time.Minute)
	*now = first
	r.RecordRun(hostRun("/usr/sbin/daemon", 2, first))
	*now = now.Add(time.Second)
	r.RecordRun(hostRun("/usr/sbin/daemon", 3, *now))
	r.checkNewReplaced(*now)
	r.Forward(*now)
	assert.Equal(t, []usage.Replaced{{Key: key, ReplacedAt: first.Unix(), LastSeen: first.Unix(), Flags: usage.FlagRoot, StillRunning: true}},
		lastReport(t, sent).Replaced, "a second replacement before the check dropped the build a process runs")
}

// TestRecordHostReplacedReports checks that a new replaced build, and a later
// run of one, send a report.
func TestRecordHostReplacedReports(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	mapping(r, 7)
	r.RecordRun(hostRun("/usr/bin/tool", 0, now.Add(-time.Hour)))
	r.Forward(*now)
	require.Len(t, *sent, 1)
	deleted := func() {
		r.RecordRun(hostRun("/usr/lib/libssl.so.3"+procmaps.DeletedSuffix, 7, now.Add(-time.Hour)))
		r.recordSettled(now.Add(settleDelay))
	}
	deleted()
	r.Forward(*now)
	require.Len(t, *sent, 2, "a new replaced build went unreported")
	r.checkNewReplaced(*now)
	r.Forward(*now)
	require.Len(t, *sent, 3)
	require.True(t, lastReport(t, sent).Replaced[0].StillRunning)
	*now = now.Add(time.Minute)
	deleted()
	r.Forward(*now)
	require.Len(t, *sent, 4, "a later run of a replaced build went unreported")
	assert.Equal(t, now.Unix(), lastReport(t, sent).Replaced[0].LastSeen)
}

// TestCheckRunningMergedDuringCheck checks that a process merged into a
// replaced build during a check gets read at the next settle tick.
func TestCheckRunningMergedDuringCheck(t *testing.T) {
	r, _, now := testRecorder(t, knownImage)
	key := usage.Key("/usr/sbin/daemon")
	r.mu.Lock()
	w := r.workload(workloadID{kind: usage.KeyHost})
	r.addReplaced(w, key, replacedBuild{replacedAt: now.Unix(), lastSeen: now.Unix(), inos: []replacedInode{{ino: 7, replacedAt: now.Unix(), path: "/usr/sbin/daemon", dev: 1}}, pids: []uint32{1}})
	r.mu.Unlock()
	merged := false
	r.mappedFiles = func(pid uint32, wanted fileSet) map[fileID]mappedFile {
		if pid == 1 && !merged {
			merged = true
			r.mu.Lock()
			r.addReplaced(w, key, replacedBuild{replacedAt: now.Unix(), lastSeen: now.Unix(), pids: []uint32{5}})
			r.mu.Unlock()
		}
		if pid == 5 {
			return mapsFiles(wanted, 7)
		}
		return nil
	}
	r.checkNewReplaced(*now)
	r.settle(now.Add(settleInterval))
	r.mu.Lock()
	defer r.mu.Unlock()
	assert.True(t, w.replaced[key].running, "a process merged during a check waited for the check of the host")
}

// TestReplacedBoundReplacesOwnRecord checks that at the bound a new build of a
// file whose record a check read stopped takes the place of that record, and
// evicts no other.
func TestReplacedBoundReplacesOwnRecord(t *testing.T) {
	r, _, now := testRecorder(t, knownImage)
	r.mu.Lock()
	defer r.mu.Unlock()
	w := r.workload(workloadID{kind: usage.KeyHost})
	at := now.Unix()
	for key := uint64(0); key < maxReplaced; key++ {
		r.addReplaced(w, key, replacedBuild{replacedAt: int64(key) + 1, lastSeen: at})
		w.replaced[key].checked = true
	}
	r.addReplaced(w, maxReplaced-1, replacedBuild{replacedAt: at, lastSeen: at})
	assert.Len(t, w.replaced, maxReplaced, "a new build of a file that holds a record evicted another")
	assert.Equal(t, at, w.replaced[maxReplaced-1].replacedAt)
}

// TestRecordHostThreadOfLeaderGone checks that the thread of an event reaches
// the read of the user namespace, as the leader of a process can be gone, for
// a removed file, a file of unknown inode and a file at a path gone from the
// host, and that a file of unknown inode of a thread of another user namespace
// is skipped.
func TestRecordHostThreadOfLeaderGone(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	r.userNS = func(_, tid uint32) (fileID, error) {
		switch tid {
		case 43:
			return r.hostUserNS, nil
		case 44:
			return fileID{dev: 1, ino: 2}, nil
		}
		return fileID{}, os.ErrNotExist
	}
	for p, ino := range map[string]uint64{"/usr/lib/libssl.so.3" + procmaps.DeletedSuffix: 7, "/usr/bin/tool": 0, "/usr/lib/node_modules/foo/x.js": 8} {
		pc, file := hostRun(p, ino, now.Add(-time.Hour))
		pc.Tid = 43
		r.RecordRun(pc, file)
	}
	pc, file := hostRun("/usr/bin/foreign", 0, now.Add(-time.Hour))
	pc.Tid = 44
	r.RecordRun(pc, file)
	r.recordSettled(now.Add(settleDelay))
	r.Forward(*now)
	require.NotEmpty(t, *sent, "the run of a thread whose leader is gone went unrecorded")
	report := lastReport(t, sent)
	assert.Len(t, report.Replaced, 1)
	assert.Equal(t, keysOf("/usr/bin/tool", "/usr/lib/node_modules/foo/x.js"), report.Keys)
}

// TestNewReadsHostNamespaces checks that New reads the user and the mount
// namespaces of the host from its first process, and keeps its mount resolver.
func TestNewReadsHostNamespaces(t *testing.T) {
	proc := t.TempDir()
	kernel.WithFakeProcFS(t, proc)
	require.NoError(t, os.MkdirAll(filepath.Join(proc, "1", "root"), 0o755))
	stats := make(map[string]syscall.Stat_t)
	for _, kind := range []string{"user", "mnt"} {
		ns := filepath.Join(proc, "1", "ns", kind)
		require.NoError(t, os.MkdirAll(filepath.Dir(ns), 0o755))
		require.NoError(t, os.WriteFile(ns, nil, 0o644))
		var stat syscall.Stat_t
		require.NoError(t, syscall.Stat(ns, &stat))
		stats[kind] = stat
	}
	mounts := testMountResolver{}
	r, err := New(DefaultConfig(), nil, nil, mounts)
	require.NoError(t, err)
	assert.Equal(t, fileID{dev: uint64(stats["user"].Dev), ino: stats["user"].Ino}, r.hostUserNS)
	assert.Equal(t, uint32(stats["mnt"].Ino), r.hostMntNS)
	assert.Equal(t, mounts, r.mounts)
}

// TestRecordHostDeletedKnownBuild checks that a mapping that procfs names
// deleted of the build that its path last ran ends the usage of that build at
// its path.
func TestRecordHostDeletedKnownBuild(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	mapping(r)
	r.RecordRun(hostRun("/usr/sbin/daemon", 7, now.Add(-time.Hour)))
	*now = now.Add(time.Minute)
	r.RecordRun(hostRun("/usr/sbin/daemon"+procmaps.DeletedSuffix, 7, now.Add(-time.Hour)))
	r.recordSettled(now.Add(settleDelay))
	r.Forward(*now)
	report := lastReport(t, sent)
	assert.Empty(t, report.Keys, "the build that a mapping names deleted kept crediting its path")
	assert.Len(t, report.Replaced, 1)
}

// TestCheckRunningReplacedDuringCheck checks that a build that replaces a
// record during a check awaits its own check.
func TestCheckRunningReplacedDuringCheck(t *testing.T) {
	r, _, now := testRecorder(t, knownImage)
	key := usage.Key("/usr/sbin/daemon")
	r.mu.Lock()
	w := r.workload(workloadID{kind: usage.KeyHost})
	r.addReplaced(w, key, replacedBuild{replacedAt: now.Unix() - 60, lastSeen: now.Unix(), inos: []replacedInode{{ino: 7, replacedAt: now.Unix() - 60, path: "/usr/sbin/daemon", dev: 1}}, pids: []uint32{1}})
	w.replaced[key].checked = true
	r.mu.Unlock()
	r.mappedFiles = func(pid uint32, _ fileSet) map[fileID]mappedFile {
		if pid == 1 {
			r.mu.Lock()
			r.addReplaced(w, key, replacedBuild{replacedAt: now.Unix(), lastSeen: now.Unix(), inos: []replacedInode{{ino: 8, replacedAt: now.Unix(), path: "/usr/sbin/daemon", dev: 1}}, pids: []uint32{2}})
			r.mu.Unlock()
		}
		return nil
	}
	r.checkRunning(*now)
	r.mu.Lock()
	defer r.mu.Unlock()
	assert.False(t, w.replaced[key].checked, "a check marked checked a build that came during it")
}

// TestRecordHostDeletedUserOwned checks that a removed file of a user makes a
// record of that user, which goes first at the bound.
func TestRecordHostDeletedUserOwned(t *testing.T) {
	r, _, now := testRecorder(t, knownImage)
	_, file := hostRun("/home/user/bin/tool"+procmaps.DeletedSuffix, 7, now.Add(-time.Hour))
	file.UID = 1000
	r.mu.Lock()
	defer r.mu.Unlock()
	w := r.workload(workloadID{kind: usage.KeyHost})
	r.runReplaced(w, "/home/user/bin/tool", file, now.Unix(), now.Unix(), 0, 1)
	rb := w.replaced[usage.Key("/home/user/bin/tool")]
	require.NotNil(t, rb)
	assert.True(t, rb.userOwned, "a removed file of a user counted as one of root at the bound")
}

// TestRecordHostLayeredFile checks that the runs of the files of the layers of
// an overlayfs, which carry the inodes of their layers, split no build.
func TestRecordHostLayeredFile(t *testing.T) {
	for _, layer := range []int32{model.LowerLayer, model.UpperLayer} {
		r, sent, now := testRecorder(t, knownImage)
		pc, file := hostRun("/usr/sbin/sshd", 7, now.Add(-time.Hour))
		file.Flags = layer
		r.RecordRun(pc, file)
		*now = now.Add(time.Minute)
		r.RecordRun(hostRun("/usr/sbin/sshd", 8, now.Add(-time.Second)))
		r.Forward(*now)
		report := lastReport(t, sent)
		assert.Equal(t, keysOf("/usr/sbin/sshd"), report.Keys)
		assert.Empty(t, report.Replaced, "the inode of a layer of an overlayfs made a build that a later run split")
	}
}

// TestAddReplacedMergeKeepsUsage checks that a merge of replaced builds keeps
// the latest run, every flag, and the owner of root.
func TestAddReplacedMergeKeepsUsage(t *testing.T) {
	r, _, _ := testRecorder(t, knownImage)
	r.mu.Lock()
	defer r.mu.Unlock()
	w := r.workload(workloadID{kind: usage.KeyHost})
	r.addReplaced(w, 1, replacedBuild{replacedAt: 10, lastSeen: 100, flags: usage.FlagRoot})
	r.addReplaced(w, 1, replacedBuild{replacedAt: 20, lastSeen: 50, flags: usage.FlagSetuid, userOwned: true})
	rb := w.replaced[1]
	assert.Equal(t, int64(100), rb.lastSeen, "a merge took an older last run")
	assert.Equal(t, usage.FlagRoot|usage.FlagSetuid, rb.flags, "a merge lost the flags of a build")
	assert.False(t, rb.userOwned, "a build of a user made a record of root go first at the bound")
	r.addReplaced(w, 2, replacedBuild{replacedAt: 10, lastSeen: 100, userOwned: true})
	r.addReplaced(w, 2, replacedBuild{replacedAt: 20, lastSeen: 50})
	assert.False(t, w.replaced[2].userOwned, "a record of a user kept going first at the bound once it held a build of root")
}

// TestRecordHostBuildsBound checks that the builds of the host stop at
// HostKeys.
func TestRecordHostBuildsBound(t *testing.T) {
	r, _, now := testRecorder(t, knownImage)
	r.cfg.HostKeys = 1
	r.RecordRun(hostRun("/usr/bin/a", 1, now.Add(-time.Hour)))
	r.RecordRun(hostRun("/usr/bin/b", 2, now.Add(-time.Hour)))
	r.mu.Lock()
	defer r.mu.Unlock()
	assert.Len(t, r.workloads[workloadID{kind: usage.KeyHost}].builds, 1)
}

// TestCheckDatabasesRemovedFile checks that a check of the databases forgets
// the build of a file that a package removed.
func TestCheckDatabasesRemovedFile(t *testing.T) {
	r, _, now := testRecorder(t, knownImage)
	databases := "before"
	r.fingerprint = func(string) string { return databases }
	r.hostDatabases = databases
	tool := filepath.Join(r.hostRoot, "usr/bin/tool")
	require.NoError(t, os.MkdirAll(filepath.Dir(tool), 0o755))
	require.NoError(t, os.WriteFile(tool, []byte("\x7fELF"), 0o755))
	var stat syscall.Stat_t
	require.NoError(t, syscall.Stat(tool, &stat))
	pc, file := hostRun("/usr/bin/tool", stat.Ino, time.Unix(stat.Ctim.Sec, 0))
	file.UID = stat.Uid
	r.RecordRun(pc, file)
	r.recordSettled(now.Add(settleDelay))
	require.NoError(t, os.Remove(tool))
	databases = "after"
	r.checkHost(*now)
	r.mu.Lock()
	defer r.mu.Unlock()
	assert.Nil(t, r.workloads[workloadID{kind: usage.KeyHost}].builds[usage.Key("/usr/bin/tool")], "the build of a removed file stayed")
}

// TestRecordHostSameSecondBuild checks that a build changed in the same second
// as the one before it takes its place.
func TestRecordHostSameSecondBuild(t *testing.T) {
	r, _, now := testRecorder(t, knownImage)
	r.RecordRun(hostRun("/usr/sbin/daemon", 1, now.Add(-time.Hour)))
	r.RecordRun(hostRun("/usr/sbin/daemon", 2, now.Add(-time.Hour)))
	r.mu.Lock()
	defer r.mu.Unlock()
	assert.Equal(t, uint64(2), r.workloads[workloadID{kind: usage.KeyHost}].builds[usage.Key("/usr/sbin/daemon")].ino)
}

// TestCheckRunningPassGating checks that a check reads every process for a
// build that is new or ran at the last check once its sample left it, and for
// no other.
func TestCheckRunningPassGating(t *testing.T) {
	r, _, now := testRecorder(t, knownImage)
	r.processes = func() []uint32 { return []uint32{1, 2} }
	scanned, mapsOne := false, false
	r.mappedFiles = func(pid uint32, wanted fileSet) map[fileID]mappedFile {
		if pid == 2 {
			scanned = true
		}
		if pid == 1 && mapsOne {
			return mapsFiles(wanted, 7)
		}
		return nil
	}
	key := usage.Key("/usr/sbin/daemon")
	r.mu.Lock()
	w := r.workload(workloadID{kind: usage.KeyHost})
	r.addReplaced(w, key, replacedBuild{replacedAt: now.Unix(), lastSeen: now.Unix(), inos: []replacedInode{{ino: 7, replacedAt: now.Unix(), path: "/usr/sbin/daemon", dev: 1}}, pids: []uint32{1}})
	w.replaced[key].checked = true
	r.mu.Unlock()
	r.checkRunning(*now)
	assert.False(t, scanned, "a check read every process for a build stopped at the last check")
	r.mu.Lock()
	w.replaced[key].running = true
	r.mu.Unlock()
	mapsOne = true
	r.checkRunning(*now)
	assert.False(t, scanned, "a check read every process for a build that its own process runs")
}

// TestRecordHostDeletedFutureCtime checks that a removed file whose path holds
// a file of the future counts as replaced at its run.
func TestRecordHostDeletedFutureCtime(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	host := filepath.Join(r.hostRoot, "usr/lib/libssl.so.3")
	require.NoError(t, os.MkdirAll(filepath.Dir(host), 0o755))
	require.NoError(t, os.WriteFile(host, []byte("\x7fELF"), 0o644))
	var stat syscall.Stat_t
	require.NoError(t, syscall.Stat(host, &stat))
	require.Greater(t, stat.Ctim.Sec, now.Unix())
	pc, file := hostRun("/usr/lib/libssl.so.3"+procmaps.DeletedSuffix, stat.Ino+1, now.Add(-time.Hour))
	file.UID = stat.Uid
	r.RecordRun(pc, file)
	r.recordSettled(now.Add(settleDelay))
	r.Forward(*now)
	replaced := lastReport(t, sent).Replaced
	require.Len(t, replaced, 1)
	assert.Equal(t, now.Unix(), replaced[0].ReplacedAt)
}

// TestCheckDatabasesFutureCtime checks that a check of the databases caps a
// replacement of the future at now.
func TestCheckDatabasesFutureCtime(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	databases := "before"
	r.fingerprint = func(string) string { return databases }
	r.hostDatabases = databases
	mapping(r)
	r.RecordRun(hostRun("/usr/bin/tool", 7, now.Add(-time.Hour)))
	tool := filepath.Join(r.hostRoot, "usr/bin/tool")
	require.NoError(t, os.MkdirAll(filepath.Dir(tool), 0o755))
	require.NoError(t, os.WriteFile(tool, []byte("\x7fELF"), 0o755))
	databases = "after"
	r.checkHost(*now)
	r.Forward(*now)
	replaced := lastReport(t, sent).Replaced
	require.Len(t, replaced, 1)
	assert.Equal(t, now.Unix(), replaced[0].ReplacedAt)
}

// TestRecordHostRunFutureCtime checks that the run of a build of the future
// replaces the one before it at now.
func TestRecordHostRunFutureCtime(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	mapping(r)
	r.RecordRun(hostRun("/usr/sbin/daemon", 1, now.Add(-time.Hour)))
	*now = now.Add(time.Minute)
	r.RecordRun(hostRun("/usr/sbin/daemon", 2, now.Add(time.Hour)))
	r.Forward(*now)
	replaced := lastReport(t, sent).Replaced
	require.Len(t, replaced, 1)
	assert.Equal(t, now.Unix(), replaced[0].ReplacedAt)
}

// TestRecordHostKnownBuildOtherUserNamespace checks that the build that a path
// last ran counts from another user namespace, once a newer file replaced it
// at its path.
func TestRecordHostKnownBuildOtherUserNamespace(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	host := filepath.Join(r.hostRoot, "usr/sbin/sshd")
	require.NoError(t, os.MkdirAll(filepath.Dir(host), 0o755))
	require.NoError(t, os.WriteFile(host, []byte("\x7fELF"), 0o755))
	var stat syscall.Stat_t
	require.NoError(t, syscall.Stat(host, &stat))
	ctime := time.Unix(stat.Ctim.Sec, 0)
	*now = ctime.Add(time.Hour)
	run := func() {
		pc, file := hostRun("/usr/sbin/sshd", stat.Ino, ctime)
		file.UID = stat.Uid
		r.RecordRun(pc, file)
		r.recordSettled(now.Add(settleDelay))
	}
	run()
	require.NoError(t, os.Rename(host, host+".old"))
	require.NoError(t, os.WriteFile(host, []byte("\x7fELF new"), 0o755))
	r.userNS = func(uint32, uint32) (fileID, error) { return fileID{dev: 1, ino: 2}, nil }
	*now = now.Add(time.Minute)
	run()
	r.Forward(*now)
	assert.Equal(t, []int64{now.Unix()}, lastReport(t, sent).LastSeen)
}

// TestStatFileENOSYS checks that statFile reads the identity and the owner of
// a file through lstat on a kernel older than statx.
func TestStatFileENOSYS(t *testing.T) {
	statx = func(int, string, int, int, *unix.Statx_t) error { return unix.ENOSYS }
	t.Cleanup(func() { statx = unix.Statx })
	p := filepath.Join(t.TempDir(), "f")
	require.NoError(t, os.WriteFile(p, nil, 0o644))
	owner := ownFile(t, p)
	var stat syscall.Stat_t
	require.NoError(t, syscall.Lstat(p, &stat))
	st, err := statFile(p, unix.AT_SYMLINK_NOFOLLOW)
	require.NoError(t, err)
	assert.Equal(t, fileStat{id: fileID{dev: uint64(stat.Dev), ino: stat.Ino}, uid: owner}, st)

	link := filepath.Join(t.TempDir(), "link")
	require.NoError(t, os.Symlink(p, link))
	var linkStat syscall.Stat_t
	require.NoError(t, syscall.Lstat(link, &linkStat))
	st, err = statFile(link, unix.AT_SYMLINK_NOFOLLOW)
	require.NoError(t, err)
	assert.Equal(t, linkStat.Ino, st.id.ino, "AT_SYMLINK_NOFOLLOW followed the link")
	st, err = statFile(link, 0)
	require.NoError(t, err)
	assert.Equal(t, stat.Ino, st.id.ino, "the stat stopped at the link")
}

// TestListProcesses checks that the processes of the host include the tests'.
func TestListProcesses(t *testing.T) {
	assert.Contains(t, listProcesses(), uint32(os.Getpid()))
}

// TestRecordHostPrivateMountNamespace checks that a process of a mount
// namespace other than the host's, as a sandboxed service runs in, reaches the
// host paths it sees through the mounts of its own namespace, and that a mount
// of the namespace of the host, as /proc/1/root gives it, is foreign to it.
func TestRecordHostPrivateMountNamespace(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	r.hostMntNS = testMntNS() + 1
	const hostMount = 1<<31 - 1
	r.mounts.(testMountResolver)[hostMount] = model.Mount{NamespaceInode: r.hostMntNS, FSType: "ext4"}
	host := filepath.Join(r.hostRoot, "usr/lib/libssl.so.3")
	require.NoError(t, os.MkdirAll(filepath.Dir(host), 0o755))
	require.NoError(t, os.WriteFile(host, []byte("\x7fELF"), 0o644))
	var stat syscall.Stat_t
	require.NoError(t, syscall.Stat(host, &stat))
	run := func(mount uint32) {
		pc, file := hostRun("/usr/lib/libssl.so.3"+procmaps.DeletedSuffix, stat.Ino+1, now.Add(-time.Hour))
		file.UID, file.MountID = stat.Uid, mount
		r.RecordRun(pc, file)
		r.recordSettled(now.Add(settleDelay))
	}
	run(hostMount)
	r.Forward(*now)
	assert.Empty(t, *sent, "a removed file reached through a mount of the namespace of the host counted")
	run(testMount())
	r.Forward(*now)
	assert.Len(t, lastReport(t, sent).Replaced, 1, "a removed file reached through a mount of the namespace of its process went unrecorded")
}

// TestRecordHostLayeredFileOfProcessGoneOwnNamespace checks that a file of
// unknown inode of a process gone, of a mount namespace of its own, counts on
// an overlayfs host root through a mount of the namespace of the host, and is
// skipped through a mount of its own namespace.
func TestRecordHostLayeredFileOfProcessGoneOwnNamespace(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	r.hostRootOverlay = true
	r.userNS = func(uint32, uint32) (fileID, error) { return fileID{}, os.ErrNotExist }
	const private = 1<<31 - 1
	r.mounts.(testMountResolver)[private] = model.Mount{NamespaceInode: testMntNS() + 1, FSType: "overlay"}
	run := func(p string, mount uint32) {
		pc, file := hostRun(p, 0, now.Add(-time.Hour))
		pc.MntNS, file.MountID = testMntNS()+1, mount
		r.RecordRun(pc, file)
	}
	run("/usr/bin/cat", private)
	r.Forward(*now)
	assert.Empty(t, *sent, "a file of unknown inode of a process gone counted through a mount of a namespace other than the host's")
	run("/usr/bin/ls", testMount())
	r.Forward(*now)
	assert.Equal(t, keysOf("/usr/bin/ls"), lastReport(t, sent).Keys, "a file of unknown inode of a process gone went unrecorded through a mount of the namespace of the host")
}

// TestRecordHostOpenKeepsUserNamespace checks that an open of a host file
// keeps the user namespace of its process as the open came, as the process
// can exit, and its pid go to another, before the open settles.
func TestRecordHostOpenKeepsUserNamespace(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	hostNS := r.userNS
	otherNS := func(uint32, uint32) (fileID, error) { return fileID{dev: 1, ino: 2}, nil }
	open := func(p string) {
		pc, file := hostRun(p, 0, now.Add(-time.Hour))
		file.Mode = syscall.S_IFREG | 0o644
		r.RecordOpen(pc, file)
	}
	r.userNS = otherNS
	open("/usr/lib/libother.so.1")
	r.userNS = hostNS
	open("/usr/lib/libhost.so.1")
	r.userNS = otherNS
	r.recordSettled(now.Add(settleDelay))
	r.Forward(*now)
	assert.Equal(t, keysOf("/usr/lib/libhost.so.1"), lastReport(t, sent).Keys)
}

// TestRecordHostOpenShadow checks that an open that a process of another user
// namespace makes first, of a file of unknown inode, or of a file of its own
// that carries the inode number of the host file at its path, leaves the open
// of the host file by a process of the host in the same window as it was.
func TestRecordHostOpenShadow(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	lib := filepath.Join(r.hostRoot, "usr/lib/libssl.so.3")
	require.NoError(t, os.MkdirAll(filepath.Dir(lib), 0o755))
	require.NoError(t, os.WriteFile(lib, []byte("\x7fELF"), 0o644))
	var st syscall.Stat_t
	require.NoError(t, syscall.Stat(lib, &st))
	hostNS := r.userNS
	otherNS := func(uint32, uint32) (fileID, error) { return fileID{dev: 1, ino: 2}, nil }
	open := func(p string, ino uint64, uid, dev uint32) {
		pc, file := hostRun(p, ino, time.Unix(st.Ctim.Sec, 0))
		file.Mode, file.UID, file.Device = syscall.S_IFREG|0o644, uid, dev
		r.RecordOpen(pc, file)
	}
	r.userNS = otherNS
	open("/usr/lib/libssl.so.3", st.Ino, st.Uid+1, testDevice()+1)
	open("/usr/lib/libcrypto.so.3", 0, st.Uid, testDevice())
	r.userNS = hostNS
	open("/usr/lib/libssl.so.3", st.Ino, st.Uid, testDevice())
	open("/usr/lib/libcrypto.so.3", 0, st.Uid, testDevice())
	r.recordSettled(now.Add(settleDelay))
	r.Forward(*now)
	assert.Equal(t, keysOf("/usr/lib/libcrypto.so.3", "/usr/lib/libssl.so.3"), lastReport(t, sent).Keys, "the open of another namespace shadowed the open of the host")
}

// TestRecordHostOpenOwner checks that the opens of a process of another user
// namespace of two files at one path, of one device and inode, stay apart
// when their owners differ, so that the open of a file of its own leaves its
// later open of the file at the path as it was.
func TestRecordHostOpenOwner(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	lib := filepath.Join(r.hostRoot, "usr/lib/libssl.so.3")
	require.NoError(t, os.MkdirAll(filepath.Dir(lib), 0o755))
	require.NoError(t, os.WriteFile(lib, []byte("\x7fELF"), 0o644))
	var st syscall.Stat_t
	require.NoError(t, syscall.Stat(lib, &st))
	r.userNS = func(uint32, uint32) (fileID, error) { return fileID{dev: 1, ino: 2}, nil }
	for _, uid := range []uint32{st.Uid + 1, st.Uid} {
		pc, file := hostRun("/usr/lib/libssl.so.3", st.Ino, time.Unix(st.Ctim.Sec, 0))
		file.Mode, file.UID = syscall.S_IFREG|0o644, uid
		r.RecordOpen(pc, file)
	}
	r.recordSettled(now.Add(settleDelay))
	r.Forward(*now)
	assert.Equal(t, keysOf("/usr/lib/libssl.so.3"), lastReport(t, sent).Keys, "the open of a file of its own shadowed the open of the file at its path")
}

// TestRecordHostOpenDevice checks that the opens at a host path of two files
// of one inode and owner stay apart when their devices differ, so that the
// open of a file of a FUSE file system mounted over the path leaves a later
// open of the file of the host, once the FUSE file system went, as it was.
func TestRecordHostOpenDevice(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	const fuse = 1<<31 - 1
	r.mounts.(testMountResolver)[fuse] = model.Mount{NamespaceInode: testMntNS(), FSType: "fuse.sshfs"}
	lib := filepath.Join(r.hostRoot, "usr/lib/libssl.so.3")
	require.NoError(t, os.MkdirAll(filepath.Dir(lib), 0o755))
	require.NoError(t, os.WriteFile(lib, []byte("\x7fELF"), 0o644))
	var st syscall.Stat_t
	require.NoError(t, syscall.Stat(lib, &st))
	for _, mount := range []uint32{fuse, testMount()} {
		pc, file := hostRun("/usr/lib/libssl.so.3", st.Ino, time.Unix(st.Ctim.Sec, 0))
		file.Mode, file.UID, file.MountID = syscall.S_IFREG|0o644, st.Uid, mount
		if mount == fuse {
			file.Device = testDevice() + 1
		}
		r.RecordOpen(pc, file)
	}
	r.recordSettled(now.Add(settleDelay))
	r.Forward(*now)
	assert.Equal(t, keysOf("/usr/lib/libssl.so.3"), lastReport(t, sent).Keys)
	r.mu.Lock()
	defer r.mu.Unlock()
	assert.Contains(t, r.workloads[workloadID{kind: usage.KeyHost}].builds, usage.Key("/usr/lib/libssl.so.3"), "the open of a file of FUSE shadowed the open of the file of the host")
}

// TestRecordHostOpenUnverified checks that an open of a file of an overlayfs
// on a host root of another file system, as a host process reads the files of
// a container through /proc/<pid>/root, is skipped, while an open of a file
// whose path a stat of root ends in an error other than ENOENT for credits the
// keys of its path.
func TestRecordHostOpenUnverified(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	require.NoError(t, os.MkdirAll(filepath.Join(r.hostRoot, "usr/lib"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(r.hostRoot, "usr/lib/libz.so.1"), nil, 0o644))
	open := func(p string, layer int32) {
		pc, file := hostRun(p, 7, now.Add(-time.Hour))
		file.Mode, file.Flags = syscall.S_IFREG|0o644, layer
		r.RecordOpen(pc, file)
	}
	open("/usr/lib/libc.so.6", model.LowerLayer)
	open("/usr/lib/libz.so.1/x.so", 0)
	r.recordSettled(now.Add(settleDelay))
	r.Forward(*now)
	assert.Equal(t, keysOf("/usr/lib/libz.so.1/x.so"), lastReport(t, sent).Keys)
}

// TestRecordHostOpenViews checks that an open that counts waits apart from an
// earlier open of the same file of another view, which settles without a
// record: one of another user namespace through a mount the mount resolver
// misses, one of the host through a mount of another mount namespace, and, on
// an overlayfs host root, one of another user namespace ahead of the open of a
// process gone through a mount of the namespace of the host.
func TestRecordHostOpenViews(t *testing.T) {
	const own, unknown = 1<<31 - 1, 1<<31 - 2
	otherNS := func(uint32, uint32) (fileID, error) { return fileID{dev: 1, ino: 2}, nil }
	goneNS := func(uint32, uint32) (fileID, error) { return fileID{}, os.ErrNotExist }
	for _, tc := range []struct {
		name       string
		overlay    bool
		decoyNS    func(uint32, uint32) (fileID, error)
		decoyMntNS uint32
		decoyMount uint32
		ns         func(uint32, uint32) (fileID, error)
	}{
		{"another user namespace through a mount the resolver misses", false, otherNS, testMntNS() + 1, unknown, nil},
		{"the host through a mount of another mount namespace", false, nil, testMntNS(), own, nil},
		{"another user namespace ahead of a process gone", true, otherNS, testMntNS() + 1, own, goneNS},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, sent, now := testRecorder(t, knownImage)
			r.hostRootOverlay = tc.overlay
			r.mounts.(testMountResolver)[own] = model.Mount{NamespaceInode: testMntNS() + 1, FSType: "ext4"}
			hostNS := r.userNS
			open := func(ns func(uint32, uint32) (fileID, error), mntNS, mount uint32) {
				r.userNS = hostNS
				if ns != nil {
					r.userNS = ns
				}
				pc, file := hostRun("/usr/lib/libcrypto.so.3", 0, now.Add(-time.Hour))
				pc.MntNS, file.MountID, file.Mode = mntNS, mount, syscall.S_IFREG|0o644
				r.RecordOpen(pc, file)
			}
			open(tc.decoyNS, tc.decoyMntNS, tc.decoyMount)
			open(tc.ns, testMntNS(), testMount())
			r.recordSettled(now.Add(settleDelay))
			r.Forward(*now)
			assert.Equal(t, keysOf("/usr/lib/libcrypto.so.3"), lastReport(t, sent).Keys, "an earlier open of another view shadowed the open")
		})
	}
}

// TestRecordHostUserReads checks that the runs of a file read the user
// namespace of their process, a stat of procfs, for the first run alone, both
// for the build that the path last ran, whose run stats the file as it comes,
// and for a file that waits to settle, and that the opens of a file that waits
// to settle read it for the first open alone.
func TestRecordHostUserReads(t *testing.T) {
	r, _, now := testRecorder(t, knownImage)
	tool := filepath.Join(r.hostRoot, "usr/bin/tool")
	require.NoError(t, os.MkdirAll(filepath.Dir(tool), 0o755))
	require.NoError(t, os.WriteFile(tool, []byte("\x7fELF"), 0o755))
	var st syscall.Stat_t
	require.NoError(t, syscall.Stat(tool, &st))
	rootOwned(t, tool)
	hostNS, reads := r.userNS, 0
	r.userNS = func(pid, tid uint32) (fileID, error) { reads++; return hostNS(pid, tid) }
	pc, file := hostRun("/usr/bin/tool", st.Ino, time.Unix(st.Ctim.Sec, 0))
	r.RecordRun(pc, file)
	r.RecordRun(pc, file)
	assert.Equal(t, 1, reads, "a run of the build that the path last ran read the user namespace")
	pc, user := hostRun("/home/user/bin/tool", 8, now.Add(-time.Hour))
	user.UID = 1000
	r.RecordRun(pc, user)
	r.RecordRun(pc, user)
	assert.Equal(t, 2, reads, "a run of a file that waits to settle read the user namespace")
	pc, open := hostRun("/usr/lib/libfoo.so.1", 7, now.Add(-time.Hour))
	open.Mode = syscall.S_IFREG | 0o644
	for range 3 {
		r.RecordOpen(pc, open)
	}
	assert.Equal(t, 3, reads, "an open of a file that waits to settle read the user namespace")
}

// TestRecordHostFuseCopyOfKnownBuild checks that a file of FUSE with the inode
// and the owner of the build that its host path last ran, as a process of
// another user namespace can mount over the path, credits nothing.
func TestRecordHostFuseCopyOfKnownBuild(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	const fuse = 1<<31 - 1
	r.mounts.(testMountResolver)[fuse] = model.Mount{NamespaceInode: testMntNS() + 1, FSType: "fuse.sshfs"}
	host := filepath.Join(r.hostRoot, "usr/sbin/sshd")
	require.NoError(t, os.MkdirAll(filepath.Dir(host), 0o755))
	require.NoError(t, os.WriteFile(host, []byte("\x7fELF"), 0o755))
	var st syscall.Stat_t
	require.NoError(t, syscall.Stat(host, &st))
	ctime := time.Unix(st.Ctim.Sec, 0)
	*now = ctime.Add(time.Hour)
	pc, file := hostRun("/usr/sbin/sshd", st.Ino, ctime)
	file.UID = st.Uid
	r.RecordRun(pc, file)
	r.recordSettled(now.Add(settleDelay))
	r.Forward(*now)
	require.Len(t, *sent, 1)

	r.userNS = func(uint32, uint32) (fileID, error) { return fileID{dev: 1, ino: 2}, nil }
	*now = now.Add(r.cfg.RunGap + time.Minute)
	pc, file = hostRun("/usr/sbin/sshd", st.Ino, ctime)
	pc.MntNS = testMntNS() + 1
	file.UID, file.MountID, file.Device = st.Uid, fuse, testDevice()+1
	r.RecordRun(pc, file)
	r.Forward(*now)
	assert.Len(t, *sent, 1, "a file of FUSE with the inode and the owner of the build its path last ran counted as that build")
}

// TestRecordHostOpenRenamedInWindow checks that the opens of two files at one
// path in one settle window, as a package renames a new file over the path,
// wait apart, so that the open of the file at the path counts.
func TestRecordHostOpenRenamedInWindow(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	lib := filepath.Join(r.hostRoot, "usr/lib/libssl.so.3")
	require.NoError(t, os.MkdirAll(filepath.Dir(lib), 0o755))
	require.NoError(t, os.WriteFile(lib, []byte("\x7fELF"), 0o644))
	var st syscall.Stat_t
	require.NoError(t, syscall.Stat(lib, &st))
	for _, ino := range []uint64{st.Ino + 1, st.Ino} {
		pc, file := hostRun("/usr/lib/libssl.so.3", ino, time.Unix(st.Ctim.Sec, 0))
		file.Mode, file.UID = syscall.S_IFREG|0o644, st.Uid
		r.RecordOpen(pc, file)
	}
	r.recordSettled(now.Add(settleDelay))
	r.Forward(*now)
	assert.Equal(t, keysOf("/usr/lib/libssl.so.3"), lastReport(t, sent).Keys, "the open of the file a package replaced shadowed the open of the file at its path")
}

// TestQueueOpenFullMerges checks that at the bound of the opens that wait to
// settle, the opens of a waiting file at a host path merge with it and add
// their flags.
func TestQueueOpenFullMerges(t *testing.T) {
	r, _, now := testRecorder(t, knownImage)
	open := func(i int, root bool) {
		pc, file := hostRun(fmt.Sprintf("/usr/lib/lib%d.so", i), uint64(i+1), now.Add(-time.Hour))
		file.Mode = syscall.S_IFREG | 0o644
		if !root {
			pc.UID, pc.EUID = 1000, 1000
		}
		r.RecordOpen(pc, file)
	}
	for i := range maxOpened {
		open(i, false)
	}
	open(0, true)
	open(0, false)
	assert.Zero(t, r.droppedOpens.Load(), "an open of a waiting file went at the bound")
	assert.Equal(t, usage.FlagRoot, r.opened[0].flags, "the opens of a waiting file lost their flags")
}

// TestRecordHostForeignRunThenOpen checks that an open that merges with a run
// waiting to settle leaves it a run, so that the run of a program of an
// interpreter of binfmt_misc counts once settled.
func TestRecordHostForeignRunThenOpen(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	app := filepath.Join(r.hostRoot, "usr/bin/app")
	require.NoError(t, os.MkdirAll(filepath.Dir(app), 0o755))
	require.NoError(t, os.WriteFile(app, []byte("MZ\x90\x00"), 0o755))
	var st syscall.Stat_t
	require.NoError(t, syscall.Stat(app, &st))
	r.userNS = func(uint32, uint32) (fileID, error) { return fileID{dev: 1, ino: 2}, nil }
	pc, file := hostRun("/usr/bin/app", st.Ino, time.Unix(st.Ctim.Sec, 0))
	file.UID = st.Uid
	r.RecordRun(pc, file)
	r.RecordOpen(pc, file)
	r.recordSettled(now.Add(settleDelay))
	r.Forward(*now)
	assert.Equal(t, keysOf("/usr/bin/app"), lastReport(t, sent).Keys)
}

// TestRecordHostDeletedWaits checks that the run of a removed file waits to
// settle, so that the stats of its path, which a process can change since it
// mapped the file, run on the settle goroutine.
func TestRecordHostDeletedWaits(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	host := filepath.Join(r.hostRoot, "usr/lib/libssl.so.3")
	require.NoError(t, os.MkdirAll(filepath.Dir(host), 0o755))
	require.NoError(t, os.WriteFile(host, []byte("\x7fELF"), 0o644))
	var stat syscall.Stat_t
	require.NoError(t, syscall.Stat(host, &stat))
	*now = time.Unix(stat.Ctim.Sec, 0).Add(time.Hour)
	stats := 0
	statx = func(dirfd int, path string, flags int, mask int, stx *unix.Statx_t) error {
		stats++
		return unix.Statx(dirfd, path, flags, mask, stx)
	}
	t.Cleanup(func() { statx = unix.Statx })
	pc, file := hostRun("/usr/lib/libssl.so.3"+procmaps.DeletedSuffix, stat.Ino+1, now.Add(-time.Hour))
	file.UID = stat.Uid
	r.RecordRun(pc, file)
	r.Forward(*now)
	assert.Zero(t, stats, "the run of a removed file stat'ed its path on the goroutine of the events")
	assert.Empty(t, *sent)
	r.recordSettled(now.Add(settleDelay))
	r.Forward(*now)
	assert.Len(t, lastReport(t, sent).Replaced, 1)
}

// TestRecordHostUserFileWaits checks that the run of a file of a user other
// than root waits to settle, even through the mounts of the host, as the user
// can change the directories of its path between the run and its event.
func TestRecordHostUserFileWaits(t *testing.T) {
	r, _, now := testRecorder(t, knownImage)
	stats := 0
	statx = func(dirfd int, path string, flags int, mask int, stx *unix.Statx_t) error {
		stats++
		return unix.Statx(dirfd, path, flags, mask, stx)
	}
	t.Cleanup(func() { statx = unix.Statx })
	pc, file := hostRun("/home/user/bin/tool", 7, now.Add(-time.Hour))
	file.UID = 1000
	r.RecordRun(pc, file)
	assert.Zero(t, stats, "the run of a file of a user walked its host path on the goroutine of the events")
	assert.Equal(t, 1, r.Stats().SettlingOpens)
}

// TestQueueOpenBesideRuns checks that the runs that wait at their bound leave
// the opens room of their own.
func TestQueueOpenBesideRuns(t *testing.T) {
	r, _, now := testRecorder(t, knownImage)
	hostNS := r.userNS
	r.userNS = func(uint32, uint32) (fileID, error) { return fileID{dev: 1, ino: 2}, nil }
	for i := range maxRuns {
		r.RecordRun(hostRun(fmt.Sprintf("/usr/bin/tool%d", i), uint64(1<<20+i), now.Add(-time.Hour)))
	}
	r.userNS = hostNS
	pc, file := hostRun("/usr/lib/libfoo.so.1", 7, now.Add(-time.Hour))
	file.Mode = syscall.S_IFREG | 0o644
	r.RecordOpen(pc, file)
	assert.Len(t, r.opened, maxRuns+1, "the runs at their bound left the opens no room")
	assert.Zero(t, r.droppedOpens.Load())
}

// TestQueueRunsCount checks that the count of the runs that wait follows an
// open that a run of its file joins, and the settle that records them.
func TestQueueRunsCount(t *testing.T) {
	r, _, now := testRecorder(t, knownImage)
	pc, file := hostRun("/usr/lib/libfoo.so.1", 7, now.Add(-time.Hour))
	file.Mode, file.UID = syscall.S_IFREG|0o755, 1000
	r.RecordOpen(pc, file)
	r.RecordRun(pc, file)
	r.openedMu.Lock()
	runs, waiting := r.runs, len(r.opened)
	r.openedMu.Unlock()
	assert.Equal(t, 1, runs, "a run that joined a waiting open went uncounted")
	assert.Equal(t, 1, waiting)
	r.recordSettled(now.Add(settleDelay))
	r.openedMu.Lock()
	defer r.openedMu.Unlock()
	assert.Zero(t, r.runs, "the settle left runs counted")
}

// TestQueueRunFull checks that the runs that wait to settle have a bound of
// their own, so that the opens at their bound leave room for them.
func TestQueueRunFull(t *testing.T) {
	r, _, now := testRecorder(t, knownImage)
	for i := range maxOpened {
		pc, file := hostRun(fmt.Sprintf("/usr/lib/lib%d.so", i), uint64(i+1), now.Add(-time.Hour))
		file.Mode = syscall.S_IFREG | 0o644
		r.RecordOpen(pc, file)
	}
	r.userNS = func(uint32, uint32) (fileID, error) { return fileID{dev: 1, ino: 2}, nil }
	for i := range maxRuns + 1 {
		r.RecordRun(hostRun(fmt.Sprintf("/usr/bin/tool%d", i), uint64(1<<20+i), now.Add(-time.Hour)))
	}
	assert.Len(t, r.opened, maxOpened+maxRuns, "the opens at their bound left no room for runs")
	assert.Equal(t, int64(1), r.droppedOpens.Load(), "the run past the bound of runs waited")
}

// TestRecordSettledPartly checks that an open of a file that still waits
// after a settle tick merges with its waiting open, whose index the tick moved.
func TestRecordSettledPartly(t *testing.T) {
	r, _, now := testRecorder(t, knownImage)
	open := func(p string, root bool) {
		pc, file := hostRun(p, 7, now.Add(-time.Hour))
		file.Mode = syscall.S_IFREG | 0o644
		if !root {
			pc.UID, pc.EUID = 1000, 1000
		}
		r.RecordOpen(pc, file)
	}
	open("/usr/lib/libfirst.so.1", false)
	*now = now.Add(time.Second)
	open("/usr/lib/libsecond.so.1", false)
	r.recordSettled(now.Add(settleDelay - time.Second))
	require.Len(t, r.opened, 1)
	open("/usr/lib/libsecond.so.1", true)
	require.Len(t, r.opened, 1, "an open of a waiting file waited apart")
	assert.Equal(t, usage.FlagRoot, r.opened[0].flags)
}

// TestRecordHostSettledFlagsAndProcesses checks that what waits to settle
// records the flags of all its events and its process as one that runs the
// build: a run of a process of another user namespace merged with an earlier
// open of the file by a user, a run of its own, and an open at a host path.
func TestRecordHostSettledFlagsAndProcesses(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	files := make(map[string]syscall.Stat_t)
	for _, p := range []string{"usr/bin/tool", "usr/bin/other", "usr/lib/libfoo.so.1"} {
		f := filepath.Join(r.hostRoot, p)
		require.NoError(t, os.MkdirAll(filepath.Dir(f), 0o755))
		require.NoError(t, os.WriteFile(f, []byte("\x7fELF"), 0o755))
		var st syscall.Stat_t
		require.NoError(t, syscall.Stat(f, &st))
		files["/"+p] = st
	}
	event := func(p string, mode uint16, root bool) (*model.ProcessContext, *model.FileEvent) {
		st := files[p]
		pc, file := hostRun(p, st.Ino, time.Unix(st.Ctim.Sec, 0))
		file.UID, file.Mode = st.Uid, syscall.S_IFREG|mode
		if !root {
			pc.UID, pc.EUID = 1000, 1000
		}
		return pc, file
	}
	hostNS := r.userNS
	r.userNS = func(uint32, uint32) (fileID, error) { return fileID{dev: 1, ino: 2}, nil }
	r.RecordOpen(event("/usr/bin/tool", 0o4755, false))
	r.RecordRun(event("/usr/bin/tool", 0o4755, true))
	r.RecordRun(event("/usr/bin/other", 0o755, true))
	r.userNS = hostNS
	r.RecordOpen(event("/usr/lib/libfoo.so.1", 0o644, true))
	r.recordSettled(now.Add(settleDelay))
	r.Forward(*now)
	report := lastReport(t, sent)
	i := slices.Index(report.Keys, usage.Key("/usr/bin/tool"))
	require.GreaterOrEqual(t, i, 0, "the run merged with an open went unrecorded")
	assert.Equal(t, usage.FlagRoot|usage.FlagSetuid, report.Flags[i], "the run merged with an open lost its flags")
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, p := range []string{"/usr/bin/tool", "/usr/bin/other", "/usr/lib/libfoo.so.1"} {
		b := r.workloads[workloadID{kind: usage.KeyHost}].builds[usage.Key(p)]
		if assert.NotNil(t, b, p) {
			assert.Equal(t, []uint32{uint32(os.Getpid())}, b.pids, p)
		}
	}
}

// TestDeletedFilesSkipsOtherInodes checks that deletedFiles reads the link of
// a mapping of a removed file only for the inode of a wanted file.
func TestDeletedFilesSkipsOtherInodes(t *testing.T) {
	const maps = "7f1c29800000-7f1c29801000 r-xp 00000000 fd:01 1320                       /opt/app/libbar.so (deleted)\n"
	wanted := newFileSet()
	wanted.add(fileID{1, 1310})
	stats := 0
	deletedFiles(strings.NewReader(maps), wanted, func(uint64, uint64) (fileStat, error) {
		stats++
		return fileStat{id: fileID{1, 1320}}, nil
	})
	assert.Zero(t, stats, "a mapping of an inode that no wanted file has took a stat")
}

// TestRecordHostUserReadOnce checks that the run of a file other than the one
// at its host path reads the user namespace of its process once.
func TestRecordHostUserReadOnce(t *testing.T) {
	r, _, now := testRecorder(t, knownImage)
	hostNS, reads := r.userNS, 0
	r.userNS = func(pid, tid uint32) (fileID, error) { reads++; return hostNS(pid, tid) }
	r.RecordRun(hostRun("/usr/bin/gone", 7, now.Add(-time.Hour)))
	assert.Equal(t, 1, reads)
}

// TestRecordHostPrivateRunOfPathGone checks that the run of a file at a path
// gone from the host, by a process of the user namespace of the host through
// a mount of a mount namespace of its own, as a sandboxed service runs, waits
// to settle and then counts as the build of a path gone.
func TestRecordHostPrivateRunOfPathGone(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	const private = 1<<31 - 1
	r.mounts.(testMountResolver)[private] = model.Mount{NamespaceInode: testMntNS() + 1, FSType: "ext4"}
	pc, file := hostRun("/usr/bin/gone", 7, now.Add(-time.Hour))
	pc.MntNS, file.MountID = testMntNS()+1, private
	r.RecordRun(pc, file)
	assert.Equal(t, 1, r.Stats().SettlingOpens, "the run counted as it came")
	r.recordSettled(now.Add(settleDelay))
	r.Forward(*now)
	assert.Equal(t, keysOf("/usr/bin/gone"), lastReport(t, sent).Keys)
}

// TestRecordHostDeletedAtPathGone checks that a removed file that procfs names
// deleted, at a path gone from the host, counts as a replaced build of root
// alone, the owner that a path gone gives.
func TestRecordHostDeletedAtPathGone(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	require.NoError(t, os.MkdirAll(filepath.Join(r.hostRoot, "usr/sbin"), 0o755))
	run := func(uid uint32) {
		pc, file := hostRun("/usr/sbin/gone"+procmaps.DeletedSuffix, 7, now.Add(-time.Hour))
		file.UID = uid
		r.RecordRun(pc, file)
		r.recordSettled(now.Add(settleDelay))
		r.Forward(*now)
	}
	run(1000)
	assert.Empty(t, *sent, "a removed file of a user at a path gone counted")
	run(0)
	assert.Len(t, lastReport(t, sent).Replaced, 1)
}

// TestRecordHostLinkAtPath checks that the run of a file whose host path now
// holds a symbolic link counts as a file other than the one at its path: the
// stat of the path stops at the link, as through /proc/1/root an absolute
// target resolves in the root of system-probe.
func TestRecordHostLinkAtPath(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	target := filepath.Join(r.hostRoot, "usr/bin/tool.real")
	require.NoError(t, os.MkdirAll(filepath.Dir(target), 0o755))
	require.NoError(t, os.WriteFile(target, []byte("\x7fELF"), 0o755))
	require.NoError(t, os.Symlink("/usr/bin/tool.real", filepath.Join(r.hostRoot, "usr/bin/tool")))
	var st syscall.Stat_t
	require.NoError(t, syscall.Stat(target, &st))
	pc, file := hostRun("/usr/bin/tool", st.Ino, time.Unix(st.Ctim.Sec, 0))
	file.UID = st.Uid
	r.RecordRun(pc, file)
	r.recordSettled(now.Add(settleDelay))
	r.Forward(*now)
	assert.Empty(t, *sent, "the run counted through the link at its path")
}

// TestRecordHostDeletedAtLink checks that a removed file that procfs names
// deleted, whose path a package turned into a symbolic link, takes the owner
// and the change time of the link, as the stat of the path stops at the link.
func TestRecordHostDeletedAtLink(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	link := filepath.Join(r.hostRoot, "usr/bin/java")
	require.NoError(t, os.MkdirAll(filepath.Dir(link), 0o755))
	require.NoError(t, os.Symlink("/etc/alternatives/java", link))
	var st syscall.Stat_t
	require.NoError(t, syscall.Lstat(link, &st))
	*now = time.Unix(st.Ctim.Sec, 0).Add(time.Hour)
	pc, file := hostRun("/usr/bin/java"+procmaps.DeletedSuffix, st.Ino+1, now.Add(-2*time.Hour))
	file.UID = st.Uid
	r.RecordRun(pc, file)
	r.recordSettled(now.Add(settleDelay))
	r.Forward(*now)
	replaced := lastReport(t, sent).Replaced
	require.Len(t, replaced, 1)
	assert.Equal(t, st.Ctim.Sec, replaced[0].ReplacedAt)
}

// TestRecordHostBuildProcesses checks that each process that runs the build
// that a path last ran joins the processes of the build, which a check reads
// first once a package replaced it.
func TestRecordHostBuildProcesses(t *testing.T) {
	r, _, _ := testRecorder(t, knownImage)
	tool := filepath.Join(r.hostRoot, "usr/bin/tool")
	require.NoError(t, os.MkdirAll(filepath.Dir(tool), 0o755))
	require.NoError(t, os.WriteFile(tool, []byte("\x7fELF"), 0o755))
	var st syscall.Stat_t
	require.NoError(t, syscall.Stat(tool, &st))
	rootOwned(t, tool)
	self := uint32(os.Getpid())
	for _, pid := range []uint32{self, 2} {
		pc, file := hostRun("/usr/bin/tool", st.Ino, time.Unix(st.Ctim.Sec, 0))
		pc.Pid = pid
		r.RecordRun(pc, file)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	assert.Equal(t, []uint32{self, 2}, r.workloads[workloadID{kind: usage.KeyHost}].builds[usage.Key("/usr/bin/tool")].pids)
}

// TestRecordHostDeletedBuildLeaves checks that once a mapping names deleted
// the build that its path last ran, a later run of that build at its path
// leaves the keys of the path as they were, as the file at the path is another
// build.
func TestRecordHostDeletedBuildLeaves(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	daemon := filepath.Join(r.hostRoot, "usr/sbin/daemon")
	require.NoError(t, os.MkdirAll(filepath.Dir(daemon), 0o755))
	require.NoError(t, os.WriteFile(daemon, []byte("\x7fELF"), 0o755))
	var old syscall.Stat_t
	require.NoError(t, syscall.Stat(daemon, &old))
	*now = time.Unix(old.Ctim.Sec, 0).Add(time.Hour)
	run := func(p string) {
		pc, file := hostRun(p, old.Ino, time.Unix(old.Ctim.Sec, 0))
		file.UID = old.Uid
		r.RecordRun(pc, file)
		r.recordSettled(now.Add(settleDelay))
		r.Forward(*now)
	}
	run("/usr/sbin/daemon")
	require.NoError(t, os.Rename(daemon, daemon+".old"))
	require.NoError(t, os.WriteFile(daemon, []byte("\x7fELF new"), 0o755))
	run("/usr/sbin/daemon" + procmaps.DeletedSuffix)
	require.Empty(t, lastReport(t, sent).Keys)
	reports := len(*sent)
	*now = now.Add(time.Minute)
	run("/usr/sbin/daemon")
	assert.Len(t, *sent, reports, "a run of the build that a mapping named deleted credited its path")
}

// TestRecordHostDeletedModuleKeys checks that a removed file that procfs names
// deleted, as the native addon of a Node.js package that an upgrade replaced
// under a running process, goes in as a replaced build of the key that its
// path credits, that of the package.json of its package.
func TestRecordHostDeletedModuleKeys(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	const addon = "/usr/lib/node_modules/foo/build/Release/addon.node"
	require.NoError(t, os.MkdirAll(filepath.Join(r.hostRoot, filepath.Dir(addon)), 0o755))
	r.RecordRun(hostRun(addon+procmaps.DeletedSuffix, 7, now.Add(-time.Hour)))
	r.recordSettled(now.Add(settleDelay))
	r.Forward(*now)
	replaced := lastReport(t, sent).Replaced
	require.Len(t, replaced, 1)
	assert.Equal(t, usage.Key("/usr/lib/node_modules/foo/package.json"), replaced[0].Key)
}

// lookupResolver counts the lookups of the mounts it holds.
type lookupResolver struct {
	testMountResolver
	lookups *int
}

func (m lookupResolver) ResolveMount(mountID, pid uint32) (*model.Mount, model.MountSource, model.MountOrigin, error) {
	*m.lookups++
	return m.testMountResolver.ResolveMount(mountID, pid)
}

// TestFileViewOfUnknownMount checks that the event of a file of mount 0, as
// the replay gives on Linux 4.11 to 5.7, takes the zero view and spares the
// mount resolver of the probe, whose miss reads the mounts of the process from
// procfs.
func TestFileViewOfUnknownMount(t *testing.T) {
	r, _, _ := testRecorder(t, knownImage)
	lookups := 0
	r.mounts = lookupResolver{r.mounts.(testMountResolver), &lookups}
	pc, file := hostRun("/usr/bin/tool", 1, time.Unix(1700000000, 0))
	file.MountID = 0
	assert.Equal(t, fileView{}, r.mountView(pc, file))
	assert.Zero(t, lookups)
}

// TestOpenViewSkipsMemfd checks that the open of a memfd, whose path
// hostFilePath rejects, takes the zero view and spares the procfs read of the
// user namespace of its process.
func TestOpenViewSkipsMemfd(t *testing.T) {
	r, _, now := testRecorder(t, knownImage)
	hostNS, reads := r.userNS, 0
	r.userNS = func(pid, tid uint32) (fileID, error) { reads++; return hostNS(pid, tid) }
	pc, file := hostRun("/memfd:jit/x.so", 7, now.Add(-time.Hour))
	file.Mode = syscall.S_IFREG | 0o644
	r.RecordOpen(pc, file)
	assert.Equal(t, 1, r.Stats().SettlingOpens)
	assert.Zero(t, reads)
}

// TestStatFileBirthTime checks that statFile reads the birth time of a file
// where its file system keeps one, which tells a removed build from a file
// that took its inode since.
func TestStatFileBirthTime(t *testing.T) {
	p := filepath.Join(t.TempDir(), "f")
	require.NoError(t, os.WriteFile(p, nil, 0o644))
	var stx unix.Statx_t
	require.NoError(t, unix.Statx(unix.AT_FDCWD, p, 0, unix.STATX_BTIME, &stx))
	if stx.Mask&unix.STATX_BTIME == 0 {
		t.Skip("the file system of the temporary directory leaves out birth times")
	}
	st, err := statFile(p, 0)
	require.NoError(t, err)
	assert.Equal(t, stx.Btime.Sec, st.btime)
}

// TestQueueRunsBoundOfMerges checks that runs that join waiting opens stay
// within the bound of runs, so that the opens and runs that wait stay within
// maxOpened and maxRuns together.
func TestQueueRunsBoundOfMerges(t *testing.T) {
	r, _, now := testRecorder(t, knownImage)
	for i := range maxOpened + maxRuns + 1 {
		pc, file := hostRun(fmt.Sprintf("/home/user/lib/lib%d.so", i), uint64(i+1), now.Add(-time.Hour))
		file.UID = 1000
		r.RecordOpen(pc, file)
		r.RecordRun(pc, file)
	}
	r.openedMu.Lock()
	defer r.openedMu.Unlock()
	assert.LessOrEqual(t, r.runs, maxRuns, "runs that joined waiting opens passed the bound of runs")
	assert.LessOrEqual(t, len(r.opened), maxOpened+maxRuns)
}

// TestQueueRunsCountOfRepeatedRun checks that a run that joins a waiting run
// of its file leaves the count of the runs that wait as it was.
func TestQueueRunsCountOfRepeatedRun(t *testing.T) {
	r, _, now := testRecorder(t, knownImage)
	for range 2 {
		pc, file := hostRun("/home/user/bin/tool", 7, now.Add(-time.Hour))
		file.UID = 1000
		r.RecordRun(pc, file)
	}
	r.openedMu.Lock()
	runs := r.runs
	r.openedMu.Unlock()
	assert.Equal(t, 1, runs, "a run that joined a waiting run counted again")
	r.recordSettled(now.Add(settleDelay))
	r.openedMu.Lock()
	defer r.openedMu.Unlock()
	assert.Zero(t, r.runs, "the settle left runs counted")
}

// TestQueueRunsCountAcrossSettles checks that a settle tick lowers the count
// of the runs that wait by the runs it records alone: the open it records and
// the run that still waits leave the count as it was.
func TestQueueRunsCountAcrossSettles(t *testing.T) {
	r, _, now := testRecorder(t, knownImage)
	pc, open := hostRun("/usr/lib/libfoo.so.1", 7, now.Add(-time.Hour))
	open.Mode = syscall.S_IFREG | 0o644
	r.RecordOpen(pc, open)
	*now = now.Add(time.Second)
	pc, run := hostRun("/home/user/bin/tool", 8, now.Add(-time.Hour))
	run.UID = 1000
	r.RecordRun(pc, run)
	r.recordSettled(now.Add(settleDelay - time.Second))
	r.openedMu.Lock()
	runs, waiting := r.runs, len(r.opened)
	r.openedMu.Unlock()
	require.Equal(t, 1, waiting)
	assert.Equal(t, 1, runs, "a settle tick changed the count of a run that still waits")
	r.recordSettled(now.Add(settleDelay))
	r.openedMu.Lock()
	defer r.openedMu.Unlock()
	assert.Zero(t, r.runs)
}

// TestQueueOpensStayOpens checks that the opens of a waiting file merge as an
// open, so that a file that holds no code stays uncounted once they settle.
func TestQueueOpensStayOpens(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	data := filepath.Join(r.hostRoot, "usr/share/app/data")
	require.NoError(t, os.MkdirAll(filepath.Dir(data), 0o755))
	require.NoError(t, os.WriteFile(data, []byte("plain text"), 0o755))
	var st syscall.Stat_t
	require.NoError(t, syscall.Stat(data, &st))
	for range 2 {
		pc, file := hostRun("/usr/share/app/data", st.Ino, time.Unix(st.Ctim.Sec, 0))
		file.UID = st.Uid
		r.RecordOpen(pc, file)
	}
	r.recordSettled(now.Add(settleDelay))
	r.Forward(*now)
	assert.Empty(t, *sent, "the opens of a file that holds no code counted")
}

// TestRecordHostRepeatedRunFlags checks that a run of a file that waits to
// settle adds its flags to the waiting run, as when root runs the file of a
// user after the user did.
func TestRecordHostRepeatedRunFlags(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	for _, euid := range []uint32{1000, 0} {
		pc, file := hostRun("/home/user/bin/tool", 7, now.Add(-time.Hour))
		pc.UID, pc.EUID, file.UID = euid, euid, 1000
		r.RecordRun(pc, file)
	}
	r.recordSettled(now.Add(settleDelay))
	r.Forward(*now)
	report := lastReport(t, sent)
	require.Equal(t, keysOf("/home/user/bin/tool"), report.Keys)
	assert.Equal(t, []uint8{usage.FlagRoot}, report.Flags, "a run of a waiting file lost its flags")
}

// TestRecordHostDeletedProcess checks that the replaced build of a removed
// file that procfs names deleted tracks the process that maps it, which the
// check of the build reads first.
func TestRecordHostDeletedProcess(t *testing.T) {
	r, _, now := testRecorder(t, knownImage)
	require.NoError(t, os.MkdirAll(filepath.Join(r.hostRoot, "usr/sbin"), 0o755))
	r.RecordRun(hostRun("/usr/sbin/gone"+procmaps.DeletedSuffix, 7, now.Add(-time.Hour)))
	r.recordSettled(now.Add(settleDelay))
	r.mu.Lock()
	defer r.mu.Unlock()
	w := r.workloads[workloadID{kind: usage.KeyHost}]
	require.NotNil(t, w, "the removed file went unrecorded")
	rb := w.replaced[usage.Key("/usr/sbin/gone")]
	require.NotNil(t, rb)
	assert.Equal(t, []uint32{uint32(os.Getpid())}, rb.pids, "the replaced build of a removed file lost its process")
}

// TestQueueOpenBound checks that queue holds the opens that wait at their
// bound itself, apart from the check that queueOpen makes before it reads the
// view of the process.
func TestQueueOpenBound(t *testing.T) {
	r, _, now := testRecorder(t, knownImage)
	for i := range maxOpened + 1 {
		_, file := hostRun(fmt.Sprintf("/usr/lib/lib%d.so", i), uint64(i+1), now.Add(-time.Hour))
		r.queue(openedFile{file: *file, at: *now})
	}
	assert.Len(t, r.opened, maxOpened)
	assert.Equal(t, int64(1), r.droppedOpens.Load())
}
