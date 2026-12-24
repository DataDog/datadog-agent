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
	"runtime"
	"slices"
	"strconv"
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
	"github.com/DataDog/datadog-agent/pkg/security/probe/procfs"
	"github.com/DataDog/datadog-agent/pkg/security/probe/procfs/procmaps"
	cgroupModel "github.com/DataDog/datadog-agent/pkg/security/resolvers/cgroup/model"
	"github.com/DataDog/datadog-agent/pkg/security/secl/containerutils"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/security/tests/statsdclient"
	"github.com/DataDog/datadog-agent/pkg/security/utils"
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

// containerRun returns a process of the container and a file of its image that
// it runs.
func containerRun(p string) (*model.ProcessContext, *model.FileEvent) {
	pc := &model.ProcessContext{}
	pc.Pid = uint32(os.Getpid())
	pc.ContainerContext.ContainerID = containerutils.ContainerID(containerID)
	pc.Source = model.ProcessCacheEntryFromEvent
	pc.UID, pc.EUID = 1000, 1000
	file := &model.FileEvent{}
	file.SetPathnameStr(p)
	file.Mode = syscall.S_IFREG | 0755
	file.MountID, file.Flags = rootMount, model.LowerLayer
	return pc, file
}

// replayedRun returns a process of the container and a file it runs, of
// unknown layer, as a replay gives it.
func replayedRun(p string) (*model.ProcessContext, *model.FileEvent) {
	pc, file := containerRun(p)
	file.Flags = 0
	return pc, file
}

// endOf returns the last cgroup of the container id.
func endOf(id string) *cgroupModel.CacheEntry {
	return cgroupModel.NewCacheEntry(model.ContainerContext{ContainerID: containerutils.ContainerID(id)}, model.CGroupContext{}, 0)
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
		for _, open := range r.opened.files {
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

		r.statWaiting()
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

// TestRecordAgentOpenOfWaitingFile checks that a scan of the core agent leaves
// the waiting open of a file by another process as it was.
func TestRecordAgentOpenOfWaitingFile(t *testing.T) {
	r, _, now := testRecorder(t, knownImage)
	opened := *now
	pc, file := hostRun("/usr/bin/bash", 1, now.Add(-time.Hour))
	pc.UID, pc.EUID = 1000, 1000
	r.RecordOpen(pc, file)
	*now = now.Add(time.Second)
	pc.UID, pc.EUID = 0, 0
	pc.FileEvent.SetPathnameStr(agentPath)
	r.RecordOpen(pc, file)
	require.Len(t, r.opened.files, 1)
	assert.Equal(t, opened, r.opened.files[0].last, "a scan of the core agent counted as an open by another process")
	assert.Zero(t, r.opened.files[0].flags, "a scan of the core agent gave its flags to the open of another process")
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
	pc.EUID = 0
	_, replayed := replayedRun("/usr/bin/ls")
	for range 2 {
		*now = now.Add(time.Second)
		r.RecordRun(pc, file)
		r.RecordRun(pc, replayed)
	}
	r.Forward(*now)
	require.Len(t, *sent, 0, "a container of unknown image reports nothing")
	assert.Equal(t, 2, r.Stats().PendingRecords)

	ran := now.Unix()
	*now = now.Add(time.Minute)
	image, known = imageID, true
	r.settle(*now)
	r.Forward(*now)
	require.Len(t, *sent, 1)
	assert.Equal(t, keysOf("/usr/bin/bash", "/usr/bin/ls"), (*sent)[0].Keys)
	assert.Equal(t, []uint8{usage.FlagRoot, usage.FlagRoot}, (*sent)[0].Flags)
	assert.Equal(t, []int64{ran, ran}, (*sent)[0].LastSeen)
	assert.Equal(t, 0, r.Stats().PendingRecords)
}

// TestRecordPendingOfKnownLayer checks that the records of files of known layer
// leave as the image of their container comes.
func TestRecordPendingOfKnownLayer(t *testing.T) {
	known := false
	r, sent, now := testRecorder(t, func(string) (string, bool) { return imageID, known })
	r.RecordRun(containerRun("/usr/bin/bash"))
	known = true
	r.retryPending()
	r.Forward(*now)
	assert.Equal(t, keysOf("/usr/bin/bash"), lastReport(t, sent).Keys)
	assert.Zero(t, r.Stats().PendingRecords)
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
	assert.Equal(t, []string{containerID}, (*sent)[0].ContainerIDs)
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
	r.statWaiting()
	assert.Zero(t, r.Stats().Drifted)
	inLayer = true
	*now = now.Add(driftCheckInterval)
	run("/usr/bin/installed", model.UpperLayer)
	run("/usr/bin/bash", model.LowerLayer)
	run("/usr/lib/python3/dist-packages/six/__pycache__/six.cpython-312.pyc", model.UpperLayer)
	r.statWaiting()
	*now = now.Add(driftCheckInterval)
	run("/usr/bin/later", model.UpperLayer)
	assert.Zero(t, r.Stats().PendingRecords, "a run in a container that drifted waited")
	r.Forward(*now)

	require.Len(t, *sent, 1)
	assert.Equal(t, keysOf("/usr/bin/copied-up", "/usr/bin/bash", "/usr/lib/python3/dist-packages/six/six.py"), (*sent)[0].Keys)
	assert.Equal(t, 1, r.Stats().Drifted)
}

// TestDatabasesInLayer checks that a package database tells of the layer that
// holds it, and that one of the host at the same path tells of none.
func TestDatabasesInLayer(t *testing.T) {
	const upper, db = "/layers/c1/fs", "/var/lib/dpkg/status"
	r, _, _ := testRecorder(t, knownImage)
	for _, layer := range []string{"", upper} {
		assert.False(t, r.databasesInLayer(upper))
		f := filepath.Join(r.hostRoot, layer, db)
		require.NoError(t, os.MkdirAll(filepath.Dir(f), 0o755))
		require.NoError(t, os.WriteFile(f, nil, 0o644))
	}
	assert.True(t, r.databasesInLayer(upper))
}

// TestRecordDriftOfReplay checks that a run of a file of unknown layer, as a
// replay gives, counts as of the upper layer when the file lies there, those that
// wait for the image of the container included, that bytecode there counts for
// its source, and that the container stays drifted from then on.
func TestRecordDriftOfReplay(t *testing.T) {
	image, known := "", false
	r, sent, now := testRecorder(t, func(string) (string, bool) { return image, known })
	inLayer := true
	r.upperDatabases = func(string) bool { return inLayer }
	const module = "/usr/lib/python3/dist-packages/six/"
	for _, p := range []string{"/usr/lib/libssl.so.3", module + "__pycache__/six.cpython-312.pyc"} {
		f := filepath.Join(r.hostRoot, "/layers/c1/fs", p)
		require.NoError(t, os.MkdirAll(filepath.Dir(f), 0o755))
		require.NoError(t, os.WriteFile(f, nil, 0o644))
	}

	require.NoError(t, os.MkdirAll(filepath.Join(r.hostRoot, "/layers/c1/fs/usr/bin"), 0o755))
	require.NoError(t, os.Symlink("/usr/bin/gone", filepath.Join(r.hostRoot, "/layers/c1/fs/usr/bin/link")))
	for _, p := range []string{"/usr/lib/libssl.so.3", "/usr/lib/libssl.so.3" + procmaps.DeletedSuffix, "/usr/bin/link", "/usr/bin/bash", module + "__pycache__/six.cpython-312.pyc"} {
		r.RecordRun(replayedRun(p))
	}
	image, known = imageID, true
	r.retryPending()
	r.statWaiting()
	inLayer = false
	*now = now.Add(driftCheckInterval)
	r.RecordRun(replayedRun("/usr/lib/libssl.so.3"))
	r.statWaiting()
	r.Forward(*now)

	require.Len(t, *sent, 1)
	assert.Equal(t, keysOf("/usr/bin/bash", module+"six.py"), (*sent)[0].Keys)
}

// TestRecordInstallDuringStats checks that the drift of a container is read
// after its paths, so that a file that an install writes during the stats
// drifts from the image, and one found ahead of it counts.
func TestRecordInstallDuringStats(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	installed := filepath.Join(r.hostRoot, "/layers/c1/fs/usr/bin/bash")
	require.NoError(t, os.MkdirAll(filepath.Dir(installed), 0o755))
	r.upperDatabases = func(string) bool {
		require.NoError(t, os.WriteFile(installed, nil, 0o755))
		return true
	}
	r.RecordRun(replayedRun("/usr/bin/bash"))
	r.statWaiting()
	r.RecordRun(replayedRun("/usr/bin/bash"))
	*now = now.Add(time.Minute)
	r.RecordRun(replayedRun("/usr/bin/bash"))
	r.statWaiting()
	r.Forward(*now)
	report := lastReport(t, sent)
	assert.Equal(t, keysOf("/usr/bin/bash"), report.Keys)
	assert.Equal(t, []int64{now.Add(-time.Minute).Unix()}, report.LastSeen, "the installed file counted for the image")
}

// TestRecordInstallDuringPass checks that a file that an install writes and that
// runs while the settle loop takes other stats, or reads the package databases,
// drifts from the image, as the databases are read again after its run, and that
// it leaves the usage truncated only if it waited for more than stallDelay itself,
// however long the run ahead of it waited and the stats that it came during took.
func TestRecordInstallDuringPass(t *testing.T) {
	const late = stallDelay + time.Second
	for _, during := range []string{"script", "path", "databases"} {
		for _, held := range []time.Duration{0, late} { // from the run of the installed file on
			t.Run(fmt.Sprintf("%s held %s", during, held), func(t *testing.T) {
				r, sent, now := testRecorder(t, knownImage)
				run := func(p string) {
					pc, file := containerRun(p)
					file.Flags = model.UpperLayer
					r.RecordRun(pc, file)
				}
				installed := false
				install := func() {
					*now = now.Add(late)
					installed = true
					run("/usr/bin/installed")
					*now = now.Add(held)
				}
				r.upperDatabases = func(string) bool {
					found := installed
					if during == "databases" && !installed {
						install()
					}
					return found
				}
				r.statScript = func(uint32, string) model.FileEvent {
					install()
					return model.FileEvent{}
				}
				run("/usr/bin/copied-up")
				*now = now.Add(late)
				r.statWaiting()
				counts := []string{"/usr/bin/copied-up"}
				switch during {
				case "script":
					pc, _ := containerRun("")
					r.RecordScript(pc, "/app/main.py")
				case "path":
					statx = func(dirfd int, path string, flags int, mask int, stx *unix.Statx_t) error {
						if !installed {
							install()
						}
						return unix.Statx(dirfd, path, flags, mask, stx)
					}
					t.Cleanup(func() { statx = unix.Statx })
					r.RecordRun(replayedRun("/usr/bin/bash"))
					counts = append(counts, "/usr/bin/bash")
				}
				r.statWaiting()
				r.statWaiting()
				require.True(t, installed)
				r.Forward(*now)
				report := lastReport(t, sent)
				assert.Equal(t, keysOf(counts...), report.Keys)
				assert.Equal(t, held > 0, report.Truncated)
				assert.Zero(t, r.Stats().PendingRecords)
				assert.Empty(t, r.settling)
			})
		}
	}
}

// TestRecordRunAgainDuringPass checks that a file that runs again while the settle
// loop takes the stats of its first run waits for the next pass, as an install can
// have replaced it since, that the first run counts as those stats tell, and that
// the usage stays complete, as the second run is past the install.
func TestRecordRunAgainDuringPass(t *testing.T) {
	const tool = "/usr/bin/tool"
	for _, tc := range []struct {
		name  string
		layer int32
		path  bool // the file runs again during the stat of its path
	}{
		{name: "stat of the path", path: true},
		{name: "read of the databases"},
		{name: "read of the databases, upper layer", layer: model.UpperLayer},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, sent, now := testRecorder(t, knownImage)
			r.cfg.ContainerKeys = 1
			run := func(euid uint32) {
				pc, file := containerRun(tool)
				pc.EUID, file.Flags = euid, tc.layer
				r.RecordRun(pc, file)
			}
			f := filepath.Join(r.hostRoot, "/layers/c1/fs", tool)
			installed := false
			var written time.Time
			install := func() {
				installed = true
				require.NoError(t, os.MkdirAll(filepath.Dir(f), 0o755))
				require.NoError(t, os.WriteFile(f, nil, 0o755))
				written = now.Add(driftCheckInterval / 4)
				*now = now.Add(driftCheckInterval * 3 / 4)
				run(0)
				assert.Equal(t, 2, r.Stats().PendingRecords)
				assert.Equal(t, 2, r.nodePending)
			}
			statx = func(dirfd int, path string, flags int, mask int, stx *unix.Statx_t) error {
				err := unix.Statx(dirfd, path, flags, mask, stx)
				if path == f && installed {
					stx.Ctime = unix.StatxTimestamp{Sec: written.Unix(), Nsec: uint32(written.Nanosecond())}
				}
				if tc.path && path == f && !installed {
					install()
				}
				return err
			}
			t.Cleanup(func() { statx = unix.Statx })
			r.upperDatabases = func(string) bool {
				found := installed
				if !installed {
					install()
				}
				return found
			}
			*now = now.Truncate(time.Second).Add(time.Second / 2) // so that the runs lie in two seconds
			first := now.Unix()
			run(1000)
			r.statWaiting()
			assert.Equal(t, 1, r.Stats().PendingRecords, "the run that came during the stats went with them")
			r.statWaiting()
			assert.Zero(t, r.Stats().PendingRecords)
			assert.Zero(t, r.nodePending)
			assert.Empty(t, r.settling)
			r.Forward(*now)
			report := lastReport(t, sent)
			assert.Equal(t, keysOf(tool), report.Keys)
			assert.Equal(t, []int64{first}, report.LastSeen, "the installed file counted for the image")
			assert.Equal(t, []uint8{0}, report.Flags)
			assert.False(t, report.Truncated)
		})
	}
}

// TestRecordWallClockStep checks that a step of the wall clock during the wait of
// a run leaves the wait as long as it was.
func TestRecordWallClockStep(t *testing.T) {
	for _, tc := range []struct {
		name       string
		wait, step time.Duration
		truncated  bool
	}{
		{name: "forward, in time", wait: time.Second, step: time.Hour},
		{name: "back, late", wait: stallDelay + time.Second, step: -time.Hour, truncated: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, sent, now := testRecorder(t, knownImage)
			r.upperDatabases = func(string) bool { return true }
			start := time.Now()
			*now = start
			pc, file := containerRun("/usr/bin/installed")
			file.Flags = model.UpperLayer
			r.RecordRun(pc, file)
			*now = start.Add(tc.wait)
			// The first word of a Time holds its wall clock in seconds from bit 30 on.
			*(*uint64)(unsafe.Pointer(now)) += uint64(tc.step/time.Second) << 30
			require.Equal(t, tc.wait, now.Sub(start))
			require.Equal(t, tc.wait+tc.step, now.Round(0).Sub(start.Round(0)))
			r.statWaiting()
			r.Forward(*now)
			assert.Equal(t, tc.truncated, lastReport(t, sent).Truncated)
		})
	}
}

// TestRecordDriftFoundLate checks that a run of a file of the upper layer that
// goes as the settle loop finds that its container drifted leaves the usage
// truncated once it waited for more than stallDelay itself, as it can be ahead of
// the install, whatever runs during the read, and that a run that counts leaves it
// complete whatever its wait.
func TestRecordDriftFoundLate(t *testing.T) {
	const (
		late    = stallDelay + 1
		written = "/usr/bin/written" // in the upper layer
	)
	type run struct {
		wait   time.Duration
		path   string
		layer  int32
		script bool
	}
	for _, tc := range []struct {
		name      string
		runs      []run         // the first one first
		image     bool          // comes during the stat of a script
		stat      time.Duration // of the path of a file of unknown layer
		read      time.Duration // of the package databases
		drifted   bool
		keys      []uint64
		truncated bool
	}{
		{name: "in time", runs: []run{{stallDelay, written, model.UpperLayer, false}}, drifted: true},
		{name: "late", runs: []run{{late, written, model.UpperLayer, false}}, drifted: true, truncated: true},
		{name: "late, then in time", runs: []run{{late, written, model.UpperLayer, false}, {0, written, model.UpperLayer, false}}, drifted: true, truncated: true},
		{name: "script late, after a run in time", runs: []run{{late, written, 0, true}, {0, written, model.UpperLayer, false}}, drifted: true, truncated: true},
		{name: "script late, of an image that comes during its stat", runs: []run{{late, written, 0, true}}, image: true, drifted: true, truncated: true},
		{name: "script late, of a file replayed in time", runs: []run{{late, written, 0, true}, {0, written, 0, false}}, drifted: true, truncated: true},
		{name: "late by its own stat", runs: []run{{0, written, 0, false}}, stat: late, drifted: true, truncated: true},
		{name: "in time after a slow read", runs: []run{{0, written, model.UpperLayer, false}}, read: stallDelay, drifted: true},
		{name: "late by the read of the databases", runs: []run{{0, written, model.UpperLayer, false}}, read: late, drifted: true, truncated: true},
		{name: "late, a file of the image", runs: []run{{late, "/usr/bin/bash", 0, false}}, drifted: true, keys: keysOf("/usr/bin/bash")},
		{name: "late, a file of the image, then in time", runs: []run{{late, "/usr/bin/bash", 0, false}, {time.Second, written, model.UpperLayer, false}}, drifted: true, keys: keysOf("/usr/bin/bash")},
		{name: "late, without an install", runs: []run{{late, written, model.UpperLayer, false}}, keys: keysOf(written)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			known := !tc.image
			r, sent, now := testRecorder(t, func(string) (string, bool) { return imageID, known })
			r.statScript = func(_ uint32, path string) model.FileEvent {
				known = true
				_, file := replayedRun(path)
				return *file
			}
			f := filepath.Join(r.hostRoot, "/layers/c1/fs", written)
			require.NoError(t, os.MkdirAll(filepath.Dir(f), 0o755))
			require.NoError(t, os.WriteFile(f, nil, 0o755))
			*now = time.Now()
			statx = func(dirfd int, path string, flags int, mask int, stx *unix.Statx_t) error {
				if path == f {
					*now = now.Add(tc.stat)
				}
				return unix.Statx(dirfd, path, flags, mask, stx)
			}
			t.Cleanup(func() { statx = unix.Statx })
			found := now.Add(time.Hour)
			for _, run := range tc.runs {
				*now = found.Add(-run.wait)
				pc, file := containerRun(run.path)
				if file.Flags = run.layer; run.script {
					r.RecordScript(pc, run.path)
				} else {
					r.RecordRun(pc, file)
				}
			}
			*now = found
			r.upperDatabases = func(string) bool {
				*now = now.Add(tc.read)
				pc, file := containerRun(written)
				file.Flags = model.UpperLayer
				r.RecordRun(pc, file)
				return tc.drifted
			}
			r.statWaiting()
			r.Forward(*now)
			report := lastReport(t, sent)
			assert.ElementsMatch(t, tc.keys, report.Keys)
			assert.Equal(t, tc.truncated, report.Truncated)
		})
	}
}

// TestRecordRunAfterDrift checks that the run of a file that a drifted container
// wrote ahead of it goes as one of the install however long it waits for the stat
// of its path, and leaves the usage complete.
func TestRecordRunAfterDrift(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	f := filepath.Join(r.hostRoot, "/layers/c1/fs/usr/bin/installed")
	require.NoError(t, os.MkdirAll(filepath.Dir(f), 0o755))
	require.NoError(t, os.WriteFile(f, nil, 0o755))
	var stat syscall.Stat_t
	require.NoError(t, syscall.Lstat(f, &stat))
	*now = time.Unix(stat.Ctim.Unix())
	r.upperDatabases = func(string) bool { return true }
	for range 2 {
		r.RecordRun(replayedRun("/usr/bin/installed"))
		*now = now.Add(stallDelay)
		r.statWaiting()
		*now = now.Add(time.Second)
	}
	r.RecordRun(replayedRun("/usr/bin/installed"))
	*now = now.Add(time.Hour)
	r.statWaiting()
	r.Forward(*now)
	assert.Empty(t, lastReport(t, sent).Keys)
	assert.False(t, lastReport(t, sent).Truncated)
}

// TestRecordWrittenInWait checks that the run of a file of unknown layer that its
// container writes while the run waits, for the settle loop or for the image of
// the container, leaves the usage truncated as it goes, as the run can be that of
// the file of the image, in a container that drifted before too and when a reload
// replays it again since, and that it counts in a container yet to drift.
func TestRecordWrittenInWait(t *testing.T) {
	const lib = "/usr/lib/libssl.so.3"
	for _, tc := range []struct {
		name      string
		before    bool // drifted ahead of the run
		lateImage bool
		script    bool
		again     bool
		drifted   bool // as the stats run
	}{
		{name: "drifted before", before: true, drifted: true},
		{name: "drifted before, replayed again", before: true, again: true, drifted: true},
		{name: "drifted before, script, mapped since", before: true, script: true, again: true, drifted: true},
		{name: "drifted in the wait", drifted: true},
		{name: "drifted in the wait for the image", lateImage: true, again: true, drifted: true},
		{name: "yet to drift"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			known := !tc.lateImage
			r, sent, now := testRecorder(t, func(string) (string, bool) { return imageID, known })
			r.statScript = func(_ uint32, path string) model.FileEvent {
				_, file := replayedRun(path)
				return *file
			}
			start := time.Now()
			drifted := tc.before
			r.upperDatabases = func(string) bool { return drifted }
			if tc.before {
				*now = start.Add(-time.Hour)
				pc, file := containerRun("/usr/bin/installed")
				file.Flags = model.UpperLayer
				r.RecordRun(pc, file)
				r.statWaiting()
				r.Forward(*now)
				assert.False(t, lastReport(t, sent).Truncated)
			}

			*now = start.Add(-10 * time.Second)
			if pc, file := replayedRun(lib); tc.script {
				r.RecordScript(pc, lib)
			} else {
				r.RecordRun(pc, file)
			}
			f := filepath.Join(r.hostRoot, "/layers/c1/fs", lib)
			require.NoError(t, os.MkdirAll(filepath.Dir(f), 0o755))
			require.NoError(t, os.WriteFile(f, nil, 0o755))
			known, drifted = true, tc.drifted
			*now = start.Add(10 * time.Second)
			if tc.again {
				r.RecordRun(replayedRun(lib + procmaps.DeletedSuffix))
			}
			r.settle(*now)
			r.Forward(*now)
			report := lastReport(t, sent)
			assert.Equal(t, tc.drifted, report.Truncated)
			assert.Equal(t, !tc.drifted, slices.Contains(report.Keys, usage.Key(lib)))
		})
	}
}

// TestRecordWrittenInSecond checks that the run of a file of unknown layer that a
// drifted container writes in the same second leaves the usage truncated when it
// is ahead of the write, and goes as one of the install from the write on.
func TestRecordWrittenInSecond(t *testing.T) {
	for _, after := range []time.Duration{-1, 0, 1} { // from the write to the run
		t.Run(after.String(), func(t *testing.T) {
			r, sent, now := testRecorder(t, knownImage)
			r.upperDatabases = func(string) bool { return true }
			f := filepath.Join(r.hostRoot, "/layers/c1/fs/usr/bin/tool")
			require.NoError(t, os.MkdirAll(filepath.Dir(f), 0o755))
			require.NoError(t, os.WriteFile(f, nil, 0o755))
			var stat syscall.Stat_t
			require.NoError(t, syscall.Lstat(f, &stat))
			*now = time.Unix(stat.Ctim.Unix()).Add(after)
			r.RecordRun(replayedRun("/usr/bin/tool"))
			r.statWaiting()
			r.Forward(*now)
			report := lastReport(t, sent)
			assert.Empty(t, report.Keys)
			assert.Equal(t, after < 0, report.Truncated)
			assert.Equal(t, []string{containerID}, report.ContainerIDs)
		})
	}
}

// TestRecordDriftFoundSlowly checks that a run of a file of the upper layer that
// comes during the read of the package databases that finds the drift goes with
// the next pass, and leaves the usage truncated once that read held it for more
// than stallDelay.
func TestRecordDriftFoundSlowly(t *testing.T) {
	for _, held := range []time.Duration{stallDelay, stallDelay + time.Second} {
		t.Run(held.String(), func(t *testing.T) {
			r, sent, now := testRecorder(t, knownImage)
			reads := 0
			r.upperDatabases = func(string) bool {
				reads++
				pc, file := containerRun("/usr/bin/copied-up")
				file.Flags = model.UpperLayer
				r.RecordRun(pc, file)
				*now = now.Add(held)
				return true
			}
			r.RecordRun(replayedRun("/usr/bin/bash"))
			r.statWaiting()
			r.statWaiting()
			r.Forward(*now)
			report := lastReport(t, sent)
			assert.Equal(t, keysOf("/usr/bin/bash"), report.Keys)
			assert.Equal(t, held > stallDelay, report.Truncated)
			assert.Equal(t, 1, reads)
		})
	}
}

// TestRecordDriftAtFirstSight checks that a container whose upper layer
// already holds package databases, as one that installed packages before
// system-probe started, drifts from its first record, those that wait for its
// image included, which leave the usage complete however long they waited for it,
// even next to a script that waited for its stat all along, and truncated once
// they waited for more than stallDelay since.
func TestRecordDriftAtFirstSight(t *testing.T) {
	for _, during := range []bool{false, true} { // the image comes during the stat of the script
		for _, held := range []time.Duration{stallDelay, stallDelay + 1} { // from the image on
			t.Run(fmt.Sprintf("during %t held %s", during, held), func(t *testing.T) {
				known := false
				r, sent, now := testRecorder(t, func(string) (string, bool) { return imageID, known })
				resolve := func() {
					*now = now.Add(time.Hour)
					known = true
				}
				r.statScript = func(_ uint32, path string) model.FileEvent {
					if during {
						resolve()
					}
					_, file := replayedRun(path)
					return *file
				}
				r.upperDatabases = func(string) bool {
					*now = now.Add(held)
					return true
				}
				for p, layer := range map[string]int32{
					"/usr/bin/installed": model.UpperLayer,
					"/usr/bin/bash":      model.LowerLayer,
					"/usr/lib/python3/dist-packages/six/__pycache__/six.cpython-312.pyc": model.UpperLayer,
				} {
					pc, file := containerRun(p)
					file.Flags = layer
					r.RecordRun(pc, file)
				}
				pc, _ := containerRun("")
				r.RecordScript(pc, "/app/main.py")
				if !during {
					resolve()
					r.retryPending()
				}
				r.statWaiting()
				r.Forward(*now)

				require.Len(t, *sent, 1)
				assert.Equal(t, keysOf("/app/main.py", "/usr/bin/bash", "/usr/lib/python3/dist-packages/six/six.py"), (*sent)[0].Keys)
				assert.Equal(t, held > stallDelay, (*sent)[0].Truncated)
			})
		}
	}
}

// TestRecordImageAfterStat checks that a run whose image comes while a stat holds
// the settle loop waits for the loop from then on alone, so that the usage of a
// container that drifted stays complete.
func TestRecordImageAfterStat(t *testing.T) {
	const lib = "/usr/lib/libheld.so"
	known := false
	r, sent, now := testRecorder(t, func(string) (string, bool) { return imageID, known })
	r.upperDatabases = func(string) bool { return true }
	ino, changed := testLib(t, r, lib)
	r.RecordOpen(hostRun(lib, ino, changed))
	pc, file := containerRun("/usr/bin/installed")
	file.Flags = model.UpperLayer
	r.RecordRun(pc, file)
	stat := statx
	statx = func(dirfd int, path string, flags int, mask int, stx *unix.Statx_t) error {
		if path == filepath.Join(r.hostRoot, lib) && !known {
			*now = now.Add(stallDelay + time.Second)
			known = true
		}
		return stat(dirfd, path, flags, mask, stx)
	}
	*now = now.Add(settleDelay)
	r.settle(*now)
	require.True(t, known, "the settle tick left the open of the host waiting")
	assert.Zero(t, r.Stats().PendingRecords)
	r.Forward(*now)
	i := slices.IndexFunc(*sent, func(report *usage.Report) bool { return report.ImageID == imageID })
	require.NotEqual(t, -1, i, "the image has no report")
	assert.False(t, (*sent)[i].Truncated, "the wait for the image counted as one for the settle loop")
}

// TestRecordUpperLayerWaits checks that each run of a file of the upper layer of
// a container waits for the settle loop, which reads the package databases with
// r.mu released, so that a run past an install drifts from the image however soon
// it follows another read, and that the runs of the driftCheckInterval from the
// start of a read on leave the next one to the settle tick.
func TestRecordUpperLayerWaits(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	checks, installed := 0, false
	r.upperDatabases = func(upper string) bool {
		checks++
		assert.Equal(t, "/layers/c1/fs", upper)
		if assert.True(t, r.mu.TryLock(), "a stat of an upper layer ran under r.mu") {
			r.mu.Unlock()
		}
		*now = now.Add(driftCheckInterval / 2)
		return installed
	}
	run := func(p string, wakes int) {
		pc, file := containerRun(p)
		file.Flags = model.UpperLayer
		before := checks
		r.RecordRun(pc, file)
		require.Len(t, r.wake, wakes, p)
		assert.Equal(t, before, checks, "the run of %s took the stats as it came", p)
		assert.Equal(t, 1, r.Stats().PendingRecords)
		if wakes > 0 {
			<-r.wake
		}
		r.statWaiting()
		assert.Equal(t, before+1, checks, "the run of %s counted by an earlier read", p)
		assert.Zero(t, r.Stats().PendingRecords)
		assert.Empty(t, r.settling, "a container whose records counted kept waiting")
	}
	run("/usr/bin/a", 1)
	*now = now.Add(driftCheckInterval/2 - time.Nanosecond)
	run("/usr/bin/b", 0)
	*now = now.Add(driftCheckInterval / 2)
	run("/usr/bin/c", 1)
	installed = true
	run("/usr/bin/installed", 0)
	r.Forward(*now)
	assert.Equal(t, keysOf("/usr/bin/a", "/usr/bin/b", "/usr/bin/c"), lastReport(t, sent).Keys)
	assert.False(t, lastReport(t, sent).Truncated)
}

// TestRecordStatsOffLock checks that the stats of a script and of the files of
// unknown layer in the upper layer, one for each path, run on the settle loop
// alone, with r.mu released.
func TestRecordStatsOffLock(t *testing.T) {
	r, _, _ := testRecorder(t, knownImage)
	r.upperDatabases = func(string) bool { return true }
	var paths []string
	stat := func(p string) {
		paths = append(paths, p)
		if assert.True(t, r.mu.TryLock(), "the stat of %s ran under r.mu", p) {
			r.mu.Unlock()
		}
	}
	statx = func(dirfd int, path string, flags int, mask int, stx *unix.Statx_t) error {
		if p, ok := strings.CutPrefix(path, r.hostRoot); ok {
			stat(p)
		}
		return unix.Statx(dirfd, path, flags, mask, stx)
	}
	t.Cleanup(func() { statx = unix.Statx })
	r.statScript = func(pid uint32, path string) model.FileEvent {
		stat(path)
		return procfs.StatScript(pid, path)
	}
	const bytecode = "/app/__pycache__/main.cpython-312.pyc"
	pc, file := replayedRun("/usr/bin/bash")
	r.RecordRun(pc, file)
	r.RecordScript(pc, "/app/main.py")
	r.RecordRun(pc, file)
	r.RecordRun(replayedRun(bytecode))
	pc, file = containerRun("/usr/bin/written")
	file.Flags = model.UpperLayer
	r.RecordRun(pc, file)
	assert.Empty(t, paths, "a run took a stat as it came")
	r.statWaiting()
	assert.ElementsMatch(t, []string{"/app/main.py", "/layers/c1/fs/app/main.py", "/layers/c1/fs/usr/bin/bash", "/layers/c1/fs" + bytecode}, paths)
}

// TestRecordEventsWalkNoPath checks that an event leaves the walk of the paths that
// its process chose to the settle loop, whichever call would take it. A walk
// through a symbolic link moves the access time of the link.
func TestRecordEventsWalkNoPath(t *testing.T) {
	r, _, now := testRecorder(t, knownImage)
	*now = time.Now().Add(time.Hour)
	scripts := t.TempDir()
	links := map[string]string{
		"host":   filepath.Join(r.hostRoot, "usr"),
		"layer":  filepath.Join(r.hostRoot, "layers/c1/fs/usr"),
		"script": filepath.Join(scripts, "app"),
	}
	for _, link := range links {
		target := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(target, "bin"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(target, "bin/tool"), []byte("\x7fELF"), 0o755))
		require.NoError(t, os.MkdirAll(filepath.Dir(link), 0o755))
		require.NoError(t, os.Symlink(target, link))
	}
	rest := func() {
		for _, link := range links {
			times := []unix.Timespec{{Sec: 1}, {Nsec: unix.UTIME_OMIT}}
			require.NoError(t, unix.UtimesNanoAt(unix.AT_FDCWD, link, times, unix.AT_SYMLINK_NOFOLLOW))
		}
	}
	walked := func() []string {
		var names []string
		for name, link := range links {
			var st syscall.Stat_t
			require.NoError(t, syscall.Lstat(link, &st))
			if st.Atim.Sec != 1 {
				names = append(names, name)
			}
		}
		return names
	}
	rest()
	for _, link := range links {
		_, err := os.Lstat(filepath.Join(link, "bin/tool"))
		require.NoError(t, err)
	}
	if len(walked()) != len(links) {
		t.Skip("the file system of the temporary directory leaves out access times")
	}

	rest()
	script := filepath.Join(links["script"], "bin/tool")
	pc, file := hostRun("/usr/bin/tool", 1, time.Unix(1, 0))
	r.RecordRun(pc, file)
	r.RecordOpen(pc, file)
	r.RecordScript(pc, script)
	r.RecordRun(replayedRun("/usr/bin/tool"))
	pc, file = containerRun("/usr/bin/tool")
	file.Flags = model.UpperLayer
	r.RecordRun(pc, file)
	r.RecordScript(pc, script)
	assert.Empty(t, walked(), "an event walked a path")

	r.statWaiting()
	assert.ElementsMatch(t, []string{"host", "layer", "script"}, walked(), "the settle loop left a path out")
}

// TestRecordReplayedLayerWaits checks that the run of a file of unknown layer
// waits for the settle loop to stat it in the upper layer, that one on another
// mount than the root, or in a container whose root is off overlayfs, counts or
// goes as it comes, and that the flags and the last time of the runs that wait
// together count.
func TestRecordReplayedLayerWaits(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	r.upperDatabases = func(string) bool { return true }
	pc, file := replayedRun("/usr/bin/bash")
	for _, uid := range []uint32{1000, 0, 1000} {
		*now = now.Add(2 * time.Second)
		pc.EUID = uid
		r.RecordRun(pc, file)
	}
	ran := now.Unix()
	pc, file = replayedRun("/usr/bin/mounted")
	file.MountID = otherMount
	r.RecordRun(pc, file)
	assert.Equal(t, 1, r.Stats().PendingRecords)
	*now = now.Add(time.Minute)
	r.statWaiting()
	r.Forward(*now)
	report := lastReport(t, sent)
	assert.Equal(t, keysOf("/usr/bin/bash"), report.Keys)
	assert.Equal(t, []uint8{usage.FlagRoot}, report.Flags)
	assert.Equal(t, []int64{ran}, report.LastSeen, "the time of the stats took the place of that of the last run")

	r.readRoot = func(string, uint32, uint32) containerRoot { return containerRoot{mountID: rootMount} }
	pc, file = replayedRun("/usr/bin/ls")
	pc.ContainerContext.ContainerID = "nolayer"
	r.RecordRun(pc, file)
	assert.Zero(t, r.Stats().PendingRecords, "a run in a container without an upper layer waited")
	r.Forward(*now)
	assert.Equal(t, keysOf("/usr/bin/bash", "/usr/bin/ls"), lastReport(t, sent).Keys)
}

// TestRecordReplayedMountsOfRoot checks that a file of unknown layer waits for
// the stat of the upper layer on mount 0, which statx leaves on kernels before
// 5.8, and on a mount outside the namespace of the container too, and that the
// wait ends once the stats of a file of the upper layer are taken.
func TestRecordReplayedMountsOfRoot(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	r.upperDatabases = func(string) bool { return true }
	for p, mount := range map[string]uint32{"/usr/bin/bash": rootMount, "/usr/lib/libc.so.6": 0, "/usr/bin/nginx": 77} {
		f := filepath.Join(r.hostRoot, "/layers/c1/fs", p)
		require.NoError(t, os.MkdirAll(filepath.Dir(f), 0o755))
		require.NoError(t, os.WriteFile(f, nil, 0o644))
		pc, file := replayedRun(p)
		file.MountID = mount
		r.RecordRun(pc, file)
	}
	r.statWaiting()
	assert.Zero(t, r.Stats().PendingRecords)
	assert.Empty(t, r.settling)
	r.Forward(*now)
	assert.Empty(t, lastReport(t, sent).Keys, "a file of the upper layer of a container that drifted counted")
}

// TestRecordWaitsForRoot checks that the runs of a container of known image, and
// the stat of its upper layer, wait until its root mount is known.
func TestRecordWaitsForRoot(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	readRoot := r.readRoot
	reads := 0
	r.readRoot = func(string, uint32, uint32) containerRoot { reads++; return containerRoot{} }
	stats := 0
	r.upperDatabases = func(string) bool { stats++; return false }
	r.RecordRun(replayedRun("/usr/bin/bash"))
	pc, file := containerRun("/usr/bin/mounted")
	file.MountID = otherMount
	r.RecordRun(pc, file)
	r.settle(*now)
	r.Forward(*now)
	assert.Empty(t, *sent, "a run counted ahead of the root mount of its container")
	assert.Equal(t, 2, r.Stats().PendingRecords)
	assert.Empty(t, r.settling)
	assert.Zero(t, stats, "the settle loop took the stats of an unknown upper layer")
	assert.Equal(t, 1, reads, "the root mount was read again within rootReadInterval")

	*now = now.Add(rootReadInterval)
	pc, file = containerRun("/usr/bin/ls")
	pc.Tid = pc.Pid + 1
	r.readRoot = func(id string, pid, tid uint32) containerRoot {
		assert.Equal(t, []uint32{pc.Pid, pc.Tid}, []uint32{pid, tid}, "the process and the thread that give the root")
		reads++
		return readRoot(id, pid, tid)
	}
	r.RecordRun(pc, file)
	*now = now.Add(rootReadInterval)
	r.RecordRun(pc, file)
	assert.Equal(t, 2, reads, "a known root mount was read again")
	r.statWaiting()
	r.Forward(*now)
	assert.Equal(t, keysOf("/usr/bin/bash", "/usr/bin/ls"), lastReport(t, sent).Keys)
}

// TestRecordRootReadTwice checks that the first root mount that a process of a
// container gives stays, when a second process gives another one by the time its
// slower read ends.
func TestRecordRootReadTwice(t *testing.T) {
	r, _, _ := testRecorder(t, knownImage)
	first := containerRoot{mountID: rootMount, mounts: []uint32{rootMount}, upper: "/layers/c1/fs"}
	pc, file := replayedRun("/usr/bin/bash")
	c := r.track(pc)
	r.readRoot = func(string, uint32, uint32) containerRoot {
		c.root = first
		return containerRoot{mountID: otherMount, mounts: []uint32{otherMount}}
	}
	r.RecordRun(pc, file)
	assert.Equal(t, first, c.root)
}

// TestRecordPendingBound checks that the records of a container that wait go, and
// mark its workload truncated, past maxPendingRecords while its image is unknown,
// and else past the keys of a workload or of the node, but for those of a file
// that waits already.
func TestRecordPendingBound(t *testing.T) {
	const more = maxPendingRecords + 2
	for _, tc := range []struct {
		name                    string
		known                   bool
		containerKeys, nodeKeys int
		bound                   int
	}{
		{"unknown image", false, 2 * more, 2 * more, maxPendingRecords},
		{"keys of a workload", true, more, 2 * more, more},
		{"keys of the node", true, 2 * more, more, more - 1},
	} {
		for past := range 2 {
			t.Run(fmt.Sprintf("%s, %d past", tc.name, past), func(t *testing.T) {
				known := tc.known
				r, _, now := testRecorder(t, func(id string) (string, bool) { return id, known })
				r.cfg.ContainerKeys, r.cfg.NodeKeys = tc.containerKeys, tc.nodeKeys
				reports := make(map[string]*usage.Report)
				r.send = func(report *usage.Report) bool { reports[report.ImageID] = report; return true }
				other, file := replayedRun("/usr/bin/bash")
				other.ContainerContext.ContainerID = "other"
				r.RecordRun(other, file)
				for i := range tc.bound + past {
					r.RecordRun(replayedRun(fmt.Sprintf("/usr/bin/tool%d", i)))
				}
				pc, file := replayedRun("/usr/bin/tool0")
				pc.EUID = 0
				r.RecordRun(pc, file)
				assert.Equal(t, tc.bound+1, r.Stats().PendingRecords)
				known = true
				r.settle(*now)
				r.Forward(*now)
				require.Contains(t, reports, containerID)
				assert.Len(t, reports[containerID].Keys, tc.bound)
				assert.Contains(t, reports[containerID].Flags, usage.FlagRoot, "the run of a file that waits went at the bound")
				assert.Equal(t, past > 0, reports[containerID].Truncated)
				assert.False(t, reports["other"].Truncated)
			})
		}
	}
}

// TestRecordPendingBoundOfUnknownRoot checks that a run past maxPendingRecords of a
// container of known image marks its workload truncated only once its root mount is
// known, as that of a container whose processes all run on the root of the host stays
// unknown.
func TestRecordPendingBoundOfUnknownRoot(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	readRoot := r.readRoot
	r.readRoot = func(string, uint32, uint32) containerRoot { return containerRoot{} }
	for i := range maxPendingRecords + 1 {
		r.RecordRun(replayedRun(fmt.Sprintf("/usr/bin/tool%d", i)))
	}
	assert.Equal(t, maxPendingRecords, r.Stats().PendingRecords)
	assert.Zero(t, r.Stats().Truncated, "runs on the root of the host truncated the usage of an image")

	r.readRoot = readRoot
	*now = now.Add(rootReadInterval)
	r.RecordRun(replayedRun("/usr/bin/tool0"))
	r.settle(*now)
	r.Forward(*now)
	assert.Len(t, lastReport(t, sent).Keys, maxPendingRecords)
	assert.True(t, lastReport(t, sent).Truncated)

	*sent = nil
	r.RecordRun(replayedRun("/usr/bin/tool0"))
	r.settle(*now)
	r.Forward(*now)
	assert.Empty(t, *sent, "a run marked the workload again")
}

// TestRecordNodePendingBound checks that the records that wait for the settle
// loop stay within the keys of the node in all, however few each container holds,
// those that waited for the image of their container first included, that a
// container whose records all went leaves the settle loop alone, and that the
// records that count, or go with their container, make room.
func TestRecordNodePendingBound(t *testing.T) {
	known := false
	r, _, _ := testRecorder(t, func(id string) (string, bool) { return id, known })
	r.cfg.NodeKeys = 8
	run := func(id string, files int) {
		for i := range files {
			pc, file := replayedRun(fmt.Sprintf("/usr/bin/tool%d", i))
			pc.ContainerContext.ContainerID = containerutils.ContainerID(id)
			r.RecordRun(pc, file)
			r.RecordRun(pc, file)
		}
	}
	truncated := func(id string) bool {
		w := r.workloads[workloadID{kind: usage.KeyImage, id: id}]
		return w != nil && w.truncated
	}

	run("late", 3)
	assert.Zero(t, r.nodePending, "a record that waits for an image")
	known = true
	r.retryPending()
	run("full", 4)
	run("past", 2)
	assert.Equal(t, 8, r.nodePending)
	assert.Equal(t, 8, r.Stats().PendingRecords)
	assert.False(t, truncated("full"))
	assert.True(t, truncated("past"))
	known = false
	run("later", 2)
	pc, file := containerRun("/usr/bin/bash")
	pc.ContainerContext.ContainerID = "later"
	r.RecordRun(pc, file)
	known = true
	r.retryPending()
	assert.Contains(t, r.workloads[workloadID{kind: usage.KeyImage, id: "later"}].keys, usage.Key("/usr/bin/bash"), "a run that needs no stat went at the bound")
	assert.Equal(t, 8, r.nodePending, "the records of an image that came late went past the bound")
	assert.Equal(t, 8, r.Stats().PendingRecords)
	assert.True(t, truncated("later"))
	run("gone", 1)
	assert.True(t, truncated("gone"))
	assert.Len(t, r.settling, 3, "a container whose records all went waits for the settle loop")

	for range maxSettling {
		r.settling[&container{}] = struct{}{}
	}
	r.OnCGroupDeleted(endOf("full"), nil)
	assert.Equal(t, 4, r.nodePending, "the records of a container that went kept their room")
	known = false
	run("unknown", 2)
	pc, _ = replayedRun("")
	pc.ContainerContext.ContainerID = "unknown"
	r.RecordScript(pc, "/app/main.py")
	r.OnCGroupDeleted(endOf("unknown"), nil)
	assert.NotContains(t, r.settling, r.scripts[0].c)
	assert.Equal(t, 4, r.nodePending, "records that waited for an image left the count")
	known = true
	run("next", 4)
	assert.False(t, truncated("next"))
	assert.Equal(t, 8, r.nodePending)
	r.statWaiting()
	assert.Zero(t, r.nodePending)
	assert.Zero(t, r.Stats().PendingRecords)
}

// TestRecordNodePendingDuringPass checks that a record that comes during a pass of
// its container stays in the count of the node until the pass that records it, and
// that those of the pass count in its bound.
func TestRecordNodePendingDuringPass(t *testing.T) {
	r, _, _ := testRecorder(t, knownImage)
	r.cfg.NodeKeys = 2
	var late sync.Once
	r.upperDatabases = func(string) bool {
		late.Do(func() {
			r.RecordRun(replayedRun("/usr/bin/late"))
			r.RecordRun(replayedRun("/usr/bin/past"))
		})
		return false
	}
	r.RecordRun(replayedRun("/usr/bin/bash"))
	r.statWaiting()
	assert.Equal(t, 1, r.nodePending)
	r.statWaiting()
	assert.Zero(t, r.nodePending)
	assert.Equal(t, 2, r.Stats().Keys)
	assert.Equal(t, 1, r.Stats().Truncated)
}

// TestRecordContainerBoundDuringPass checks that the runs of a container that come
// during a pass stay within ContainerKeys beside those of the pass, whose files can
// run again.
func TestRecordContainerBoundDuringPass(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	r.cfg.ContainerKeys = 2
	run := func(paths ...string) {
		for _, p := range paths {
			r.RecordRun(replayedRun(p))
		}
	}
	var during sync.Once
	r.upperDatabases = func(string) bool {
		during.Do(func() {
			run("/usr/bin/bash", "/usr/bin/cat", "/usr/bin/past")
			assert.Equal(t, 4, r.Stats().PendingRecords)
		})
		return false
	}
	run("/usr/bin/bash", "/usr/bin/cat")
	r.statWaiting()
	r.statWaiting()
	r.Forward(*now)
	assert.Equal(t, keysOf("/usr/bin/bash", "/usr/bin/cat"), lastReport(t, sent).Keys)
	assert.True(t, lastReport(t, sent).Truncated)
}

// TestRecordNodePendingOfDropped checks that the records of a container that goes
// ahead of its pass, while the settle loop reads the layer of another one, leave
// the count of the node once, and that the settle loop reads the layer of that
// other container alone.
func TestRecordNodePendingOfDropped(t *testing.T) {
	r, sent, now := testRecorder(t, func(id string) (string, bool) { return id, true })
	r.readRoot = func(id string, _, _ uint32) containerRoot {
		return containerRoot{mountID: rootMount, upper: "/layers/" + id}
	}
	var read []string
	r.upperDatabases = func(upper string) bool {
		if read = append(read, upper); len(read) == 1 {
			for range maxSettling {
				r.settling[&container{}] = struct{}{}
			}
			for _, id := range []string{"a", "b"} {
				if upper != "/layers/"+id {
					r.OnCGroupDeleted(endOf(id), nil)
				}
			}
		}
		return false
	}
	var containers []*container
	for _, id := range []string{"a", "b"} {
		for _, p := range []string{"/usr/bin/bash", "/usr/bin/cat"} {
			pc, file := replayedRun(p)
			pc.ContainerContext.ContainerID = containerutils.ContainerID(id)
			r.RecordRun(pc, file)
		}
		c, _ := r.containers.Peek(id)
		containers = append(containers, c)
	}
	require.Equal(t, 4, r.nodePending)
	r.statWaiting()
	assert.Zero(t, r.nodePending)
	for _, c := range containers {
		assert.Empty(t, c.pending, "a container kept the records that went")
	}
	assert.Len(t, read, 1, "the settle loop read the layer of a container that went")
	r.Forward(*now)
	truncated := 0
	for _, report := range *sent {
		if report.Truncated {
			truncated++
			assert.Empty(t, report.Keys)
		} else {
			assert.Equal(t, keysOf("/usr/bin/bash", "/usr/bin/cat"), report.Keys)
		}
	}
	assert.Len(t, *sent, 2)
	assert.Equal(t, 1, truncated)
}

// TestRecordLayerAtEnd checks that what waits for the upper layer of a
// container that ends counts once the settle loop took its stats, in the last
// report of a workload of its own, and that a container of the same ID that
// runs by then keeps that workload. The records of a container that ends ahead of
// its image or its root mount go with it.
func TestRecordLayerAtEnd(t *testing.T) {
	unknownImage := func(string) (string, bool) { return "", true }
	t.Run("image", func(t *testing.T) {
		r, sent, now := testRecorder(t, knownImage)
		r.RecordRun(replayedRun("/usr/bin/bash"))
		r.OnCGroupDeleted(endOf(containerID), nil)
		r.statWaiting()
		r.Forward(*now)
		assert.Equal(t, keysOf("/usr/bin/bash"), lastReport(t, sent).Keys)
		assert.Empty(t, lastReport(t, sent).ContainerIDs, "the image kept the container that ended")
	})
	t.Run("workload of its own", func(t *testing.T) {
		r, sent, _ := testRecorder(t, unknownImage)
		r.RecordRun(containerRun("/usr/bin/ls"))
		r.RecordRun(replayedRun("/usr/bin/bash"))
		r.RecordRun(replayedRun("/usr/bin/cat"))
		r.OnCGroupDeleted(endOf(containerID), nil)
		assert.Empty(t, *sent, "the last report left ahead of what waits")
		assert.Equal(t, 2, r.Stats().PendingRecords)
		r.statWaiting()
		assert.Equal(t, keysOf("/usr/bin/bash", "/usr/bin/cat", "/usr/bin/ls"), lastReport(t, sent).Keys)
		assert.Zero(t, r.Stats().Workloads)
		assert.Zero(t, r.Stats().Keys)
		r.statWaiting()
		assert.Len(t, *sent, 1, "the container that ended reported twice")
	})
	t.Run("past the bound of records", func(t *testing.T) {
		r, sent, _ := testRecorder(t, unknownImage)
		r.cfg.ContainerKeys = maxPendingRecords
		r.upperDatabases = func(string) bool { return true }
		for i := range maxPendingRecords + 1 {
			r.RecordRun(replayedRun(fmt.Sprintf("/usr/bin/tool%d", i)))
		}
		r.OnCGroupDeleted(endOf(containerID), nil)
		r.statWaiting()
		assert.True(t, lastReport(t, sent).Truncated, "the last report left out a run past the bound, and told it complete")
		assert.Zero(t, r.Stats().Workloads)
	})
	t.Run("same ID again", func(t *testing.T) {
		r, _, _ := testRecorder(t, unknownImage)
		r.RecordRun(replayedRun("/usr/bin/bash"))
		r.OnCGroupDeleted(endOf(containerID), nil)
		r.RecordRun(containerRun("/usr/bin/ls"))
		r.statWaiting()
		assert.Equal(t, 1, r.Stats().Workloads, "the workload of the running container went with the one that ended")
		assert.Equal(t, 2, r.Stats().Keys)
	})
	for _, image := range []string{"", imageID} {
		t.Run(fmt.Sprintf("same ID again of image %q known late", image), func(t *testing.T) {
			known, name := true, ""
			r, sent, now := testRecorder(t, func(string) (string, bool) { return name, known })
			r.RecordRun(replayedRun("/usr/bin/bash"))
			r.OnCGroupDeleted(endOf(containerID), nil)
			known, name = image != "", image
			r.RecordRun(containerRun("/usr/bin/ls"))
			r.settle(*now)
			require.Len(t, *sent, 1)
			assert.Equal(t, []string{containerID}, (*sent)[0].ContainerIDs)
			assert.Equal(t, keysOf("/usr/bin/bash"), (*sent)[0].Keys, "the last report of the container that ended")
			r.OnCGroupDeleted(endOf(containerID), nil)
			for id, w := range r.workloads {
				assert.Equal(t, usage.KeyImage, id.kind, "the workload of the container that ended stayed")
				assert.Empty(t, w.containers)
			}
		})
	}
	for _, tc := range []struct {
		name  string
		image bool
		root  uint32
	}{{"unknown image", false, rootMount}, {"unknown root mount", true, 0}} {
		t.Run(tc.name, func(t *testing.T) {
			r, sent, now := testRecorder(t, func(string) (string, bool) { return imageID, tc.image })
			r.readRoot = func(string, uint32, uint32) containerRoot { return containerRoot{mountID: tc.root} }
			r.RecordRun(replayedRun("/usr/bin/bash"))
			r.OnCGroupDeleted(endOf(containerID), nil)
			assert.Empty(t, r.settling, "a container that ended waits for good")
			r.settle(*now)
			r.Forward(*now)
			assert.Empty(t, *sent)
			assert.Zero(t, r.Stats().Workloads)
		})
	}
	t.Run("during the stats", func(t *testing.T) {
		r, sent, _ := testRecorder(t, unknownImage)
		r.upperDatabases = func(string) bool {
			if len(*sent) == 0 && r.containers.Contains(containerID) {
				r.OnCGroupDeleted(endOf(containerID), nil)
				assert.Equal(t, 1, r.Stats().PendingRecords)
			}
			return false
		}
		r.RecordRun(replayedRun("/usr/bin/bash"))
		r.statWaiting()
		assert.Equal(t, keysOf("/usr/bin/bash"), lastReport(t, sent).Keys)
		assert.Zero(t, r.Stats().Workloads, "the workload of the container that ended stayed")
	})
	t.Run("during the stats after another run", func(t *testing.T) {
		r, sent, _ := testRecorder(t, unknownImage)
		r.upperDatabases = func(string) bool {
			if r.containers.Contains(containerID) {
				r.RecordRun(replayedRun("/usr/bin/late"))
				r.OnCGroupDeleted(endOf(containerID), nil)
			}
			return false
		}
		r.RecordRun(replayedRun("/usr/bin/bash"))
		r.statWaiting()
		assert.Empty(t, *sent, "the last report left ahead of the run that came during the stats")
		r.statWaiting()
		assert.Equal(t, keysOf("/usr/bin/bash", "/usr/bin/late"), lastReport(t, sent).Keys)
		assert.Zero(t, r.Stats().Workloads)
	})
	for _, again := range []bool{false, true} {
		t.Run(fmt.Sprintf("during the stats past the bound, another run since %t", again), func(t *testing.T) {
			r, sent, _ := testRecorder(t, unknownImage)
			r.upperDatabases = func(string) bool {
				for range maxSettling {
					r.settling[&container{}] = struct{}{}
				}
				if again {
					r.RecordRun(replayedRun("/usr/bin/late"))
				}
				r.OnCGroupDeleted(endOf(containerID), nil)
				return false
			}
			r.RecordRun(containerRun("/usr/bin/ls"))
			r.RecordRun(replayedRun("/usr/bin/bash"))
			r.statWaiting()
			require.Len(t, *sent, 1)
			assert.Equal(t, keysOf("/usr/bin/ls"), lastReport(t, sent).Keys)
			assert.True(t, lastReport(t, sent).Truncated, "the last report left out what the stats held, and told it complete")
			assert.Zero(t, r.Stats().Workloads, "the workload of the container that ended came back")
			assert.Zero(t, r.nodePending, "the records of a container that went kept their room")
		})
	}
}

// TestRecordLayeredBound checks that while a stat holds the settle loop, the runs
// of the containers that end, or that go at maxContainers, wait for it still, up to
// maxSettling containers, and count once the stat returns. Past that, one that goes
// drops its runs, and its report tells that it leaves them out. The workload of a
// container that went at maxContainers stays, as it runs.
func TestRecordLayeredBound(t *testing.T) {
	r, sent, now := testRecorder(t, func(string) (string, bool) { return "", true })
	r.cfg.Workloads = 4 * maxSettling
	run := func(id string) {
		pc, file := replayedRun("/usr/bin/bash")
		pc.ContainerContext.ContainerID = containerutils.ContainerID(id)
		r.RecordRun(pc, file)
	}
	reported := func() (keys map[string]int, truncated []string) {
		keys = make(map[string]int)
		r.Forward(*now)
		for _, report := range *sent {
			keys[report.ContainerIDs[0]] = len(report.Keys)
			if report.Truncated {
				truncated = append(truncated, report.ContainerIDs...)
			}
		}
		*sent = nil
		return keys, truncated
	}
	pc, _ := replayedRun("")
	pc.ContainerContext.ContainerID = "script"
	r.RecordScript(pc, "/app/main.py")
	for i := range maxContainers + 1 {
		run(fmt.Sprintf("live%d", i))
	}
	assert.False(t, r.containers.Contains("script"))
	assert.False(t, r.containers.Contains("live0"))
	r.statWaiting()
	keys, truncated := reported()
	assert.Empty(t, truncated, "the runs of a container that went at the bound of the containers went")
	assert.Equal(t, 1, keys["script"])
	assert.Equal(t, 1, keys["live0"])
	assert.Len(t, keys, maxContainers+2)
	assert.Zero(t, r.Stats().PendingRecords, "the settle loop left containers waiting")
	assert.Contains(t, r.workloads[workloadID{kind: usage.KeyContainer, id: "live0"}].containers, "live0", "a container that runs left its workload")

	for i := range maxSettling + 2 {
		run(fmt.Sprintf("more%d", i))
	}
	r.statWaiting()
	keys, truncated = reported()
	assert.Len(t, truncated, 1, "the containers whose runs went, as their reports tell")
	assert.Len(t, keys, maxSettling+2)
	assert.Zero(t, r.Stats().PendingRecords)

	for i := range maxSettling {
		run(fmt.Sprintf("ended%d", i))
		r.OnCGroupDeleted(endOf(fmt.Sprintf("ended%d", i)), nil)
	}
	assert.Equal(t, maxSettling, r.Stats().PendingRecords, "the records of the containers that ended went uncounted")
	*sent = nil
	pc, file := containerRun("/usr/bin/ls")
	pc.ContainerContext.ContainerID = "last"
	r.RecordRun(pc, file)
	run("last")
	r.OnCGroupDeleted(endOf("last"), nil)
	assert.Equal(t, maxSettling, r.Stats().PendingRecords, "a container that ended past the bound waited")
	assert.Equal(t, []string{"last"}, lastReport(t, sent).ContainerIDs)
	assert.Equal(t, keysOf("/usr/bin/ls"), lastReport(t, sent).Keys)
	assert.True(t, lastReport(t, sent).Truncated, "the last report left out what waited, and told it complete")
}

// TestRecordContainerEviction checks that at the bound of the containers the one
// that ran least recently goes.
func TestRecordContainerEviction(t *testing.T) {
	r, _, _ := testRecorder(t, knownImage)
	run := func(id string) {
		pc, file := containerRun("/usr/bin/bash")
		pc.ContainerContext.ContainerID = containerutils.ContainerID(id)
		r.RecordRun(pc, file)
	}
	for i := range maxContainers {
		run(fmt.Sprintf("c%d", i))
	}
	run("c0")
	run("new")
	assert.True(t, r.containers.Contains("c0"))
	assert.False(t, r.containers.Contains("c1"))
}

// TestRecordScript checks that the run of a script waits for the settle loop
// to stat its path in the root of its process, and counts then with the flags
// of the process, on the host and in a container, up to maxWaiting.
func TestRecordScript(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	script := filepath.Join(r.hostRoot, "daemon")
	pc, _ := hostRun("", 0, *now)
	r.RecordScript(pc, script)
	process := pc.PIDContext
	*pc = model.ProcessContext{} // the probe reuses the entry of a process gone
	assert.Equal(t, process, r.scripts[0].pc.PIDContext)
	r.Forward(*now)
	assert.Empty(t, *sent)

	// The stats see the script as the settle loop finds it.
	require.NoError(t, os.WriteFile(script, []byte("import time\n"), 0o644))
	var st syscall.Stat_t
	require.NoError(t, syscall.Stat(script, &st))
	require.NoError(t, os.MkdirAll(filepath.Join(r.hostRoot, filepath.Dir(script)), 0o755))
	require.NoError(t, os.Link(script, filepath.Join(r.hostRoot, script)))
	ran := now.Unix()
	*now = now.Add(time.Hour)
	r.statWaiting()
	r.recordSettled(*now)
	r.Forward(*now)
	report := lastReport(t, sent)
	assert.Equal(t, usage.KeyHost, report.KeyKind)
	assert.Equal(t, keysOf(script), report.Keys)
	assert.Equal(t, []int64{ran}, report.LastSeen, "the script counted at the time of its stat")
	assert.Equal(t, []uint8{usage.FlagRoot}, report.Flags)
	assert.False(t, report.Truncated, "a script that counted past stallDelay truncated the host")
	r.mu.Lock()
	b := r.workloads[workloadID{kind: usage.KeyHost}].builds[usage.Key(script)]
	r.mu.Unlock()
	require.NotNil(t, b, "the script counted for no build")
	assert.Equal(t, st.Ino, b.ino)

	pc, _ = hostRun("", 0, *now)
	r.hostRootInode++
	r.RecordScript(pc, script)
	*now = now.Add(stallDelay + time.Second)
	r.statWaiting()
	r.hostRootInode--
	assert.Zero(t, r.Stats().Truncated, "the script of a process in a root of its own truncated the host")

	pc, _ = containerRun("")
	r.RecordScript(pc, "/app/main.py")
	r.RecordScript(pc, "/app/job.py")
	r.statWaiting()
	r.Forward(*now)
	report = lastReport(t, sent)
	assert.Equal(t, usage.KeyImage, report.KeyKind)
	assert.Equal(t, keysOf("/app/job.py", "/app/main.py"), report.Keys)
	assert.Equal(t, []uint8{0, 0}, report.Flags)

	pc.Source = model.ProcessCacheEntryFromPlaceholder
	r.RecordScript(pc, "/app/unresolved.py")
	r.statWaiting()
	assert.Equal(t, 3, r.Stats().Keys, "the script of a placeholder counted")

	// A stat can hold the settle loop for long.
	pc, _ = containerRun("")
	ranAt := now.Add(r.cfg.RunGap + time.Minute)
	*now = ranAt
	r.RecordScript(pc, "/app/main.py")
	pc.Pid = 1<<31 - 1
	r.RecordScript(pc, "/app/gone.py")
	*now = now.Add(time.Hour)
	r.statWaiting()
	r.Forward(*now)
	report = lastReport(t, sent)
	assert.Equal(t, keysOf("/app/gone.py", "/app/job.py", "/app/main.py"), report.Keys)
	assert.Equal(t, ranAt.Unix(), slices.Max(report.LastSeen), "the script counted at the time of its stat")

	r.cfg.Host = false
	pc, _ = hostRun("", 0, *now)
	r.RecordScript(pc, script)
	assert.Empty(t, r.scripts, "the script of a host process waits for a stat, and the host is left out")
	pc, _ = containerRun("")
	r.RecordScript(pc, "/app/main.py")
	assert.Len(t, r.scripts, 1, "the script of a container went with the host")
}

// TestRecordScriptRoot checks that the path of a script leads through the root
// of the process that runs it.
func TestRecordScriptRoot(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	proc, root := t.TempDir(), t.TempDir()
	kernel.WithFakeProcFS(t, proc)
	require.NoError(t, os.WriteFile(filepath.Join(root, "daemon.py"), nil, 0o644))
	require.NoError(t, os.Symlink("daemon.py", filepath.Join(root, "daemon")))
	require.NoError(t, os.Mkdir(filepath.Join(proc, "42"), 0o755))
	require.NoError(t, os.Symlink(root, filepath.Join(proc, "42", "root")))
	pc, _ := containerRun("")
	pc.Pid = 42
	r.RecordScript(pc, "/daemon")
	r.statWaiting()
	r.Forward(*now)
	assert.Equal(t, keysOf("/daemon.py"), lastReport(t, sent).Keys)
}

// TestRecordScriptBound checks that a script past maxWaiting goes, and leaves
// the usage of its workload truncated, and that one that waits already stays.
func TestRecordScriptBound(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	r.statScript = func(_ uint32, path string) model.FileEvent {
		_, file := replayedRun(path)
		return *file
	}
	pc, _ := containerRun("")
	for _, past := range []int{0, 1} {
		for i := range maxWaiting + past {
			r.RecordScript(pc, fmt.Sprintf("/app/main%d.py", i))
		}
		r.RecordScript(pc, "/app/main0.py")
		assert.Len(t, r.scripts, maxWaiting)
		assert.Equal(t, int64(past), r.droppedOpens.Load())
		r.statWaiting()
		assert.Empty(t, r.scripts)
		r.Forward(*now)
		require.Len(t, *sent, past+1)
		assert.Equal(t, imageID, lastReport(t, sent).ImageID)
		assert.Equal(t, past == 1, lastReport(t, sent).Truncated)
	}
}

// TestRecordScriptAgain checks that a script that a reload replays again waits
// once, since its first replay, while its stat is under way too, next to those of
// other paths, processes and containers, and that one that counted waits again.
func TestRecordScriptAgain(t *testing.T) {
	r, _, now := testRecorder(t, knownImage)
	replay := func() {
		for _, run := range []struct {
			id   string
			pid  uint32
			path string
		}{{"c1", 1, "/app/main.py"}, {"c1", 1, "/app/job.py"}, {"c1", 2, "/app/main.py"}, {"c2", 1, "/app/main.py"}} {
			pc, _ := containerRun("")
			pc.ContainerContext.ContainerID, pc.Pid = containerutils.ContainerID(run.id), run.pid
			r.RecordScript(pc, run.path)
		}
	}
	stats := 0
	r.statScript = func(_ uint32, path string) model.FileEvent {
		if stats++; stats <= 4 {
			replay()
			assert.Len(t, r.scripts, 4)
		}
		_, file := replayedRun(path)
		return *file
	}
	first := *now
	for range 3 {
		replay()
		*now = now.Add(time.Hour)
	}
	require.Len(t, r.scripts, 4)
	for _, run := range r.scripts {
		assert.Equal(t, first, run.at)
	}
	r.statWaiting()
	assert.Equal(t, 4, stats)
	assert.Len(t, r.scripts, 3, "the scripts that counted before the last stat")
	r.statWaiting()
	assert.Equal(t, 7, stats)
	assert.Empty(t, r.scripts)
	assert.Empty(t, r.settling)
}

// TestRecordScriptOfUnknownImage checks that a pass leaves the records of a
// container of unknown image waiting, also when a script of the container comes
// during the pass, and that they count once the image is known.
func TestRecordScriptOfUnknownImage(t *testing.T) {
	image, known := "", false
	r, sent, now := testRecorder(t, func(string) (string, bool) { return image, known })
	pc, _ := containerRun("")
	var late sync.Once
	r.statScript = func(_ uint32, path string) model.FileEvent {
		late.Do(func() { r.RecordScript(pc, "/app/job.py") })
		_, file := containerRun(path)
		return *file
	}
	r.RecordRun(containerRun("/usr/bin/python3"))
	r.RecordScript(pc, "/app/main.py")
	r.statWaiting()
	r.statWaiting()
	assert.Equal(t, 3, r.Stats().PendingRecords)
	image, known = imageID, true
	r.settle(*now)
	r.Forward(*now)
	report := lastReport(t, sent)
	assert.Equal(t, usage.KeyImage, report.KeyKind)
	assert.Equal(t, keysOf("/app/job.py", "/app/main.py", "/usr/bin/python3"), report.Keys)
}

// TestRecordScriptReadsRoot checks that a script that waited has the root mount of
// its container read once rootReadInterval passed since a read that came after the
// script and failed.
func TestRecordScriptReadsRoot(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	readRoot := r.readRoot
	r.readRoot = func(string, uint32, uint32) containerRoot { return containerRoot{} }
	r.statScript = func(_ uint32, path string) model.FileEvent {
		*now = now.Add(rootReadInterval)
		r.readRoot = readRoot
		_, file := containerRun(path)
		return *file
	}
	pc, _ := containerRun("")
	r.RecordScript(pc, "/app/main.py")
	*now = now.Add(time.Second)
	r.RecordRun(containerRun("/usr/bin/python3"))
	r.statWaiting()
	r.Forward(*now)
	assert.Equal(t, keysOf("/app/main.py", "/usr/bin/python3"), lastReport(t, sent).Keys)
}

// TestRecordScriptOfProcessGone checks that the script of a process that exited
// counts at its path as given in a container, and goes on the host, which leaves
// the usage of the host truncated once the script waited for more than
// stallDelay, as while another stat holds the settle loop, and complete before,
// as the replay catches processes that live for a moment. A script whose stat is
// ahead of the exit counts on the host too.
func TestRecordScriptOfProcessGone(t *testing.T) {
	const stalled = stallDelay + time.Second
	for _, tc := range []struct {
		name      string
		host      bool
		waits     time.Duration
		removed   bool // the process runs, and the script is gone from its path
		read      bool // the process exits after the stat of the script
		counts    bool
		truncated bool
	}{
		{name: "container", counts: true},
		{name: "container after a stall", waits: stalled, counts: true},
		{name: "host", host: true, waits: stallDelay},
		{name: "host after a stall", host: true, waits: stalled, truncated: true},
		{name: "removed script of a process that runs", host: true, waits: stalled, removed: true, counts: true},
		{name: "host, read ahead of the exit", host: true, waits: stalled, read: true, counts: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, sent, now := testRecorder(t, knownImage)
			pc, file := containerRun("/usr/bin/python3")
			if tc.host {
				pc, file = hostRun("/usr/bin/python3", 1, *now)
			}
			r.run(pc, file)
			if !tc.removed {
				pc.Pid = 1<<31 - 1
			}
			if tc.read {
				_, script := hostRun("/app/gone.py", 0, *now)
				script.Inode, _ = testLib(t, r, "/app/gone.py")
				r.statScript = func(uint32, string) model.FileEvent { return *script }
			}
			r.RecordScript(pc, "/app/gone.py")
			*now = now.Add(tc.waits)
			r.statWaiting()
			r.Forward(*now)
			want := keysOf("/usr/bin/python3")
			if tc.counts {
				want = keysOf("/app/gone.py", "/usr/bin/python3")
			}
			assert.Equal(t, want, lastReport(t, sent).Keys)
			assert.Equal(t, tc.truncated, lastReport(t, sent).Truncated)
		})
	}
}

// TestRecordScriptTime checks that a script counts at the time of its call, and
// leaves a later run of its file in place, in a container whose upper layer the
// file waits for the stat of, in one whose root is off overlayfs, and on the host.
func TestRecordScriptTime(t *testing.T) {
	const job, main = "/app/job.py", "/app/main.py"
	for _, tc := range []struct {
		name  string
		host  bool
		upper string
	}{
		{name: "container", upper: "/layers/c1/fs"},
		{name: "container off overlayfs"},
		{name: "host", host: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, sent, now := testRecorder(t, knownImage)
			r.readRoot = func(string, uint32, uint32) containerRoot { return containerRoot{mountID: rootMount, upper: tc.upper} }
			run := replayedRun
			if tc.host {
				inodes := make(map[string]uint64)
				for _, p := range []string{job, main} {
					inodes[p], _ = testLib(t, r, p)
				}
				rootOwned(t, filepath.Join(r.hostRoot, job), filepath.Join(r.hostRoot, main))
				run = func(p string) (*model.ProcessContext, *model.FileEvent) {
					return hostRun(p, inodes[p], time.Unix(1, 0))
				}
			}
			r.statScript = func(_ uint32, path string) model.FileEvent {
				_, file := run(path)
				return *file
			}
			pc, _ := run(job)
			want := map[uint64]int64{usage.Key(job): now.Unix(), usage.Key(main): now.Unix() + 60}
			r.RecordScript(pc, job)
			r.RecordScript(pc, main)
			*now = now.Add(time.Minute)
			r.RecordRun(run(main))
			*now = now.Add(time.Hour)
			r.statWaiting()
			r.Forward(*now)
			report := lastReport(t, sent)
			got := make(map[uint64]int64)
			for i, key := range report.Keys {
				got[key] = report.LastSeen[i]
			}
			assert.Equal(t, want, got)
		})
	}
}

// TestRecordScriptOfContainerThatEnds checks that the scripts of a container that
// ends while they wait for the settle loop, or while the loop reads the root of
// the container, count in the last report of the container, which stays gone,
// and that those of one of unknown image go with it.
func TestRecordScriptOfContainerThatEnds(t *testing.T) {
	for _, tc := range []struct {
		name   string
		image  string
		known  bool
		during bool // the container ends as the loop reads its root
	}{
		{name: "image", image: imageID, known: true},
		{name: "image, during the read of the root", image: imageID, known: true, during: true},
		{name: "workload of its own", known: true},
		{name: "workload of its own, during the read of the root", known: true, during: true},
		{name: "unknown image"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, sent, now := testRecorder(t, func(string) (string, bool) { return tc.image, tc.known })
			end := sync.OnceFunc(func() { r.OnCGroupDeleted(endOf(containerID), nil) })
			pc, _ := containerRun("")
			r.RecordScript(pc, "/proc") // a directory, which record skips
			r.RecordScript(pc, "/app/main.py")
			r.RecordScript(pc, "/app/job.py")
			if tc.during {
				readRoot := r.readRoot
				r.readRoot = func(id string, pid, tid uint32) containerRoot {
					end()
					return readRoot(id, pid, tid)
				}
			} else {
				end()
			}
			assert.Empty(t, *sent, "the last report left ahead of the scripts")
			r.settle(*now)
			r.Forward(*now)
			if tc.known {
				require.Len(t, *sent, 1)
				assert.Equal(t, keysOf("/app/job.py", "/app/main.py"), (*sent)[0].Keys)
				assert.Equal(t, tc.image, (*sent)[0].ImageID)
				assert.False(t, (*sent)[0].Truncated)
			} else {
				assert.Empty(t, *sent)
			}
			assert.Empty(t, r.settling, "the container that ended waits for good")
			assert.False(t, r.containers.Contains(containerID), "the container that ended came back")
			for id, w := range r.workloads {
				assert.Equal(t, usage.KeyImage, id.kind, "the workload of the container that ended stayed")
				assert.Empty(t, w.containers, "the image kept the container that ended")
			}
		})
	}
}

// TestRecordRunOfContainerThatEnds checks that the run of a container that ends as
// the recorder reads its root goes with it, as does an earlier one that waits for
// the root, and leaves the container and a workload of its own gone.
func TestRecordRunOfContainerThatEnds(t *testing.T) {
	for _, image := range []string{"", imageID} {
		for _, replayed := range []bool{false, true} {
			for _, earlier := range []bool{false, true} {
				t.Run(fmt.Sprintf("image %q, replayed %t, earlier run %t", image, replayed, earlier), func(t *testing.T) {
					r, _, now := testRecorder(t, func(string) (string, bool) { return image, true })
					readRoot := r.readRoot
					if earlier {
						r.readRoot = func(string, uint32, uint32) containerRoot { return containerRoot{} }
						r.RecordRun(containerRun("/usr/bin/ls"))
						*now = now.Add(rootReadInterval)
					}
					r.readRoot = func(id string, pid, tid uint32) containerRoot {
						r.OnCGroupDeleted(endOf(id), nil)
						return readRoot(id, pid, tid)
					}
					pc, file := containerRun("/usr/bin/bash")
					if replayed {
						pc, file = replayedRun("/usr/bin/bash")
					}
					r.RecordRun(pc, file)
					r.settle(*now)
					assert.Zero(t, r.containers.Len(), "the container that ended came back")
					assert.Empty(t, r.settling)
					for id, w := range r.workloads {
						assert.Equal(t, usage.KeyImage, id.kind, "the workload of the container that ended came back")
						assert.Empty(t, w.containers, "the image got the container that ended")
					}
				})
			}
		}
	}
}

// TestRecordRunOfContainerThatRunsAgain checks that the run of a container that
// ended goes once a container of its ID runs again.
func TestRecordRunOfContainerThatRunsAgain(t *testing.T) {
	r, _, now := testRecorder(t, knownImage)
	pc, file := containerRun("/usr/bin/bash")
	ended := r.track(pc)
	r.OnCGroupDeleted(endOf(containerID), nil)
	require.NotSame(t, ended, r.track(pc))
	r.record(pc, ended, file, false, *now)
	assert.Zero(t, r.Stats().Keys)
	r.RecordRun(pc, file)
	assert.Equal(t, 1, r.Stats().Keys)
}

// TestRecordFirstReportOfReplay checks that a replayed run of a container whose
// image comes by a settle tick is in the first report of the image.
func TestRecordFirstReportOfReplay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var known atomic.Bool
		r, _, _ := testRecorder(t, func(string) (string, bool) { return imageID, known.Load() })
		r.now = time.Now
		r.kernelRelease = nil
		sent := make(chan *usage.Report, 16)
		r.send = func(report *usage.Report) bool { sent <- report; return true }
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		r.Start(ctx)
		r.RecordRun(replayedRun("/usr/bin/bash"))
		time.Sleep(58500 * time.Millisecond)
		known.Store(true)
		time.Sleep(2 * time.Second)
		synctest.Wait()
		for len(sent) > 0 {
			if report := <-sent; report.KeyKind == usage.KeyImage {
				assert.Equal(t, keysOf("/usr/bin/bash"), report.Keys)
				return
			}
		}
		t.Error("the image sent no report at the first minute tick")
	})
}

// TestRecordHoldEndsAfterStats checks that the settle tick that ends the hold
// first records the replayed runs that wait for the image and the upper layer
// of their container, so that the first report has them.
func TestRecordHoldEndsAfterStats(t *testing.T) {
	known := false
	r, sent, now := testRecorder(t, func(string) (string, bool) { return imageID, known })
	r.upperDatabases = func(string) bool {
		r.Forward(*now)
		assert.Empty(t, *sent, "a report left during the stats")
		return false
	}
	r.held.Store(true)
	r.RecordRun(replayedRun("/usr/bin/bash"))
	r.Release()
	known = true
	*now = now.Add(releaseDelay)
	r.settle(*now)
	r.Forward(*now)
	require.Len(t, *sent, 1)
	assert.Equal(t, keysOf("/usr/bin/bash"), (*sent)[0].Keys)
}

// hold blocks as a stat on a hung mount does until held closes, and fails t when
// it holds the goroutine of the test, which leaves held open.
func hold(t *testing.T, held <-chan struct{}) {
	select {
	case <-held:
	case <-time.After(time.Hour):
		t.Error("a stat held a run")
	}
}

// TestRecordStalled checks that once the stat of an upper layer or of a script
// holds the settle loop for more than stallDelay, the reports of the host and of
// the containers whose records or scripts wait tell once that they leave runs
// out, that the others go on as they are, and that complete ones follow once the
// stat returns, with the runs that waited.
func TestRecordStalled(t *testing.T) {
	for _, stat := range []string{"upper layer", "script"} {
		t.Run(stat, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				byScript := stat == "script"
				var known atomic.Bool
				r, _, _ := testRecorder(t, func(id string) (string, bool) {
					if strings.HasPrefix(id, "own") {
						return "", true
					}
					return strings.TrimSuffix(id, "-script"), id != "late" || known.Load()
				})
				r.now = time.Now
				r.kernelRelease = nil
				name := func(report *usage.Report) string {
					if report.KeyKind == usage.KeyHost {
						return "host"
					}
					return cmp.Or(report.ImageID, strings.Join(report.ContainerIDs, ""))
				}
				var mu sync.Mutex
				latest := make(map[string]*usage.Report)
				truncated := make(map[string]bool)
				r.send = func(report *usage.Report) bool {
					mu.Lock()
					defer mu.Unlock()
					assert.NotContains(t, truncated, name(report), "a workload reported twice")
					latest[name(report)], truncated[name(report)] = report, report.Truncated
					return true
				}
				// reported checks which workloads reported since its last
				// call, and whether each report was truncated.
				reported := func(want map[string]bool, msg string) {
					t.Helper()
					synctest.Wait()
					mu.Lock()
					defer mu.Unlock()
					assert.Equal(t, want, truncated, msg)
					clear(truncated)
				}
				held := make(chan struct{})
				release := sync.OnceFunc(func() { close(held) })
				defer release()
				if byScript {
					r.statScript = func(pid uint32, path string) model.FileEvent {
						hold(t, held)
						return procfs.StatScript(pid, path)
					}
				} else {
					r.upperDatabases = func(string) bool { hold(t, held); return false }
				}
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				r.Start(ctx)
				run := func(id string, run func(string) (*model.ProcessContext, *model.FileEvent), p string) *model.ProcessContext {
					pc, file := run(p)
					pc.ContainerContext.ContainerID = containerutils.ContainerID(id)
					r.RecordRun(pc, file)
					return pc
				}

				for _, id := range []string{"ended", "idle", "late", "own", "shared"} {
					run(id, containerRun, "/usr/bin/bash")
				}
				script := run("script", containerRun, "/usr/bin/python3")
				time.Sleep(r.cfg.ForwardInterval)
				reported(map[string]bool{"ended": false, "host": false, "idle": false, "own": false, "script": false, "shared": false}, "ahead of the stall")

				waits := []func(){
					func() { run("held", replayedRun, "/usr/bin/bash") },
					func() { r.RecordScript(script, "/app/main.py") },
				}
				if byScript {
					slices.Reverse(waits)
				}
				for _, wait := range waits {
					wait()
					synctest.Wait()
				}
				first, _ := containerRun("")
				first.ContainerContext.ContainerID = "shared-script"
				r.RecordScript(first, "/app/main.py")
				run("held", containerRun, "/usr/bin/ls")
				run("ended", replayedRun, "/usr/bin/bash")
				r.OnCGroupDeleted(endOf("ended"), nil)
				r.RecordRun(hostRun("/usr/bin/tool", 1, time.Now()))
				known.Store(true)
				time.Sleep(r.cfg.ForwardInterval)
				reported(map[string]bool{"late": false, "held": false}, "a minute into the stall, which holds no lookup of an image")
				time.Sleep(r.cfg.ForwardInterval)
				reported(map[string]bool{"ended": true, "host": true, "held": true, "script": true, "shared": true}, "past stallDelay")
				assert.Equal(t, keysOf("/usr/bin/ls"), latest["held"].Keys)
				assert.Equal(t, 5, r.Stats().Truncated)
				run("held", containerRun, "/usr/bin/cat")
				stream := make(map[string]bool)
				r.Replay(func(report *usage.Report) { stream[name(report)] = report.Truncated })
				assert.Equal(t, map[string]bool{"ended": true, "host": true, "script": true, "shared": true, "idle": false, "late": false, "own": false}, stream)
				reported(map[string]bool{"held": true}, "as a stream opens")
				time.Sleep(r.cfg.ForwardInterval)
				reported(map[string]bool{}, "at the next forward of the stall")

				run("own", containerRun, "/usr/bin/ps")
				r.OnCGroupDeleted(endOf("own"), nil)
				r.RecordScript(run("own-script", containerRun, "/usr/bin/python3"), "/app/main.py")
				r.OnCGroupDeleted(endOf("own-script"), nil)
				reported(map[string]bool{"own": false}, "as containers end, one with a script that waits")
				assert.Equal(t, keysOf("/usr/bin/bash", "/usr/bin/ps"), latest["own"].Keys)

				release()
				time.Sleep(2 * settleInterval)
				run("own-after", containerRun, "/usr/bin/ps")
				r.OnCGroupDeleted(endOf("own-after"), nil)
				reported(map[string]bool{"own-script": false, "own-after": false}, "ahead of the forward that follows the stall")
				assert.Equal(t, keysOf("/app/main.py", "/usr/bin/python3"), latest["own-script"].Keys)
				time.Sleep(r.cfg.ForwardInterval)
				reported(map[string]bool{"ended": false, "host": false, "held": false, "script": false, "shared": false}, "once the stat returned")
				assert.Equal(t, keysOf("/usr/bin/tool"), latest["host"].Keys)
				assert.Equal(t, keysOf("/usr/bin/bash", "/usr/bin/cat", "/usr/bin/ls"), latest["held"].Keys)
				assert.Equal(t, keysOf("/app/main.py", "/usr/bin/python3"), latest["script"].Keys)
				assert.Equal(t, keysOf("/app/main.py", "/usr/bin/bash"), latest["shared"].Keys)
				assert.Zero(t, r.Stats().Truncated)
			})
		})
	}
}

// TestRecordStalledScripts checks that while the stat of a script holds the
// settle loop, the reports of the containers whose scripts it recorded before
// stay complete.
func TestRecordStalledScripts(t *testing.T) {
	r, _, now := testRecorder(t, func(id string) (string, bool) { return id, true })
	r.readRoot = func(string, uint32, uint32) containerRoot { return containerRoot{mountID: rootMount} }
	settled := *now
	r.settledAt.Store(&settled)
	truncated := make(map[string]bool)
	r.send = func(report *usage.Report) bool { truncated[report.ImageID] = report.Truncated; return true }
	r.statScript = func(_ uint32, path string) model.FileEvent {
		if path == "/app/held.py" {
			*now = now.Add(stallDelay + time.Second)
			r.Forward(*now)
		}
		_, file := replayedRun(path)
		return *file
	}
	for _, id := range []string{"done", "held", "next"} {
		pc, file := containerRun("/usr/bin/python3")
		pc.ContainerContext.ContainerID = containerutils.ContainerID(id)
		r.RecordRun(pc, file)
		r.RecordScript(pc, "/app/"+id+".py")
	}
	r.statWaiting()
	assert.Equal(t, map[string]bool{"done": false, "held": true, "next": true}, truncated)
}

// TestRecordStalledEviction checks that the last report of a workload that
// another one evicts while a stat holds the settle loop tells that it leaves out
// the runs that wait.
func TestRecordStalledEviction(t *testing.T) {
	r, sent, now := testRecorder(t, func(id string) (string, bool) { return id, true })
	r.cfg.Workloads = 1
	settled := *now
	r.settledAt.Store(&settled)
	run := func(id string, run func(string) (*model.ProcessContext, *model.FileEvent), p string) {
		pc, file := run(p)
		pc.ContainerContext.ContainerID = containerutils.ContainerID(id)
		r.RecordRun(pc, file)
	}
	run("held", containerRun, "/usr/bin/ls")
	r.Forward(*now)
	run("held", replayedRun, "/usr/bin/bash")
	*now = now.Add(stallDelay + time.Second)
	run("new", containerRun, "/usr/bin/ls")
	require.Len(t, *sent, 2)
	assert.Equal(t, "held", (*sent)[1].ImageID)
	assert.True(t, (*sent)[1].Truncated)
}

// TestRecordStalledImage checks that the reports tell of an image that comes while
// a stat holds the settle loop, and that they leave out the runs of its container.
func TestRecordStalledImage(t *testing.T) {
	known := false
	r, sent, now := testRecorder(t, func(string) (string, bool) { return imageID, known })
	settled := *now
	r.settledAt.Store(&settled)
	r.RecordRun(replayedRun("/usr/bin/bash"))
	*now = now.Add(stallDelay + time.Second)
	known = true
	r.retryPending()
	r.Forward(*now)
	report := lastReport(t, sent)
	assert.Equal(t, imageID, report.ImageID)
	assert.Equal(t, []string{containerID}, report.ContainerIDs)
	assert.True(t, report.Truncated)
}

// TestRecordSlowLoop checks that reports stay complete next to a settle loop
// that is always at its stats, each pass of which takes less than half of
// stallDelay, and that each pass, ahead of its stats, counts the open of a host
// file that came during the one before.
func TestRecordSlowLoop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, sent, _ := testRecorder(t, knownImage)
		r.now = time.Now
		r.kernelRelease = nil
		const (
			passes = 40
			took   = stallDelay * 2 / 5
		)
		libs := make([]*model.FileEvent, passes)
		require.NoError(t, os.MkdirAll(filepath.Join(r.hostRoot, "usr/lib"), 0o755))
		for i := range libs {
			p := fmt.Sprintf("/usr/lib/lib%d.so", i)
			require.NoError(t, os.WriteFile(filepath.Join(r.hostRoot, p), nil, 0o644))
			var st syscall.Stat_t
			require.NoError(t, syscall.Stat(filepath.Join(r.hostRoot, p), &st))
			_, libs[i] = hostRun(p, st.Ino, time.Unix(st.Ctim.Sec, 0))
			libs[i].UID = st.Uid
		}
		pass := 0
		wait := func() {
			host, _ := hostRun("", 0, time.Now())
			r.RecordOpen(host, libs[pass])
			pass++
			pc, file := containerRun("/usr/bin/copied")
			pc.ContainerContext.ContainerID = containerutils.ContainerID(fmt.Sprintf("c%d", pass))
			file.Flags = model.UpperLayer
			r.RecordRun(pc, file)
		}
		r.upperDatabases = func(string) bool {
			if pass > 1 {
				r.mu.Lock()
				assert.Contains(t, r.workloads[workloadID{kind: usage.KeyHost}].keys, usage.Key(libs[pass-1].PathnameStr), "the open that came during the last pass waits")
				r.mu.Unlock()
			}
			if pass < passes {
				wait()
			}
			time.Sleep(took)
			return false
		}
		ctx, cancel := context.WithCancel(context.Background())
		r.Start(ctx)
		wait()
		time.Sleep(passes * took)
		cancel()
		time.Sleep(2 * stallDelay)
		synctest.Wait()
		assert.Equal(t, passes, pass, "the loop rested")
		require.NotEmpty(t, *sent)
		for _, report := range *sent {
			assert.False(t, report.Truncated)
		}
	})
}

// TestRecordSlowPasses checks that a report tells that it leaves out a run that
// waited for stallDelay between two passes of the settle loop too, as a run that
// comes during a slow pass waits for the next one.
func TestRecordSlowPasses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, _, _ := testRecorder(t, func(id string) (string, bool) { return id, true })
		r.now = time.Now
		r.kernelRelease = nil
		const passes = 20
		var mu sync.Mutex
		replayedAt := make(map[string]time.Time) // by image
		replay := func() {
			pc, file := containerRun("/usr/bin/python3")
			mu.Lock()
			id := strconv.Itoa(len(replayedAt))
			replayedAt[id] = time.Now()
			mu.Unlock()
			pc.ContainerContext.ContainerID = containerutils.ContainerID(id)
			r.RecordRun(pc, file)
			r.RecordScript(pc, "/app/main.py")
		}
		pass := 0
		r.statScript = func(_ uint32, path string) model.FileEvent {
			if pass++; pass < passes {
				replay()
			}
			time.Sleep(3 * stallDelay)
			_, file := replayedRun(path)
			return *file
		}
		complete := make(map[string]bool)
		r.send = func(report *usage.Report) bool {
			if report.KeyKind == usage.KeyHost || report.Truncated {
				return true
			}
			mu.Lock()
			defer mu.Unlock()
			if waited := time.Since(replayedAt[report.ImageID]); waited > stallDelay {
				assert.Equal(t, keysOf("/app/main.py", "/usr/bin/python3"), report.Keys, "%s after its replay", waited)
				complete[report.ImageID] = true
			}
			return true
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		r.Start(ctx)
		replay()
		time.Sleep((3*passes + 2) * stallDelay)
		synctest.Wait()
		assert.Len(t, complete, passes)
	})
}

// TestRecordStalledAtStart checks that a stat that holds the settle loop ahead
// of its first tick, as one of the startup replay can, truncates the reports of
// what waits, which leave once the hold of the startup lapses.
func TestRecordStalledAtStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, _, _ := testRecorder(t, knownImage)
		r.now = time.Now
		r.kernelRelease = nil
		var truncated, complete atomic.Int32
		r.send = func(report *usage.Report) bool {
			if report.Truncated {
				truncated.Add(1)
			} else {
				complete.Add(1)
			}
			return true
		}
		held := make(chan struct{})
		defer close(held)
		r.upperDatabases = func(string) bool { hold(t, held); return false }
		r.held.Store(true)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		r.Start(ctx)
		r.RecordRun(replayedRun("/usr/bin/bash"))
		r.RecordRun(containerRun("/usr/bin/ls"))
		r.Release()
		time.Sleep(r.cfg.ForwardInterval + stallDelay)
		synctest.Wait()
		assert.EqualValues(t, 2, truncated.Load(), "the reports of the host and of the image")
		assert.Zero(t, complete.Load(), "a report leaves out the runs that wait since the start, and told it complete")
	})
}

// TestRecordKernelAgain checks that the files of the running kernel count as run
// again every kernelInterval.
func TestRecordKernelAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, sent, _ := testRecorder(t, knownImage)
		r.now = time.Now
		r.kernelRelease = func() (string, error) { return "6.8.0-1-generic", nil }
		r.loadedModules = nil
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		started := time.Now()
		r.Start(ctx)
		time.Sleep(kernelInterval + 2*r.cfg.ForwardInterval)
		synctest.Wait()
		report := lastReport(t, sent)
		assert.Equal(t, usage.KeyHost, report.KeyKind)
		assert.Equal(t, started.Add(kernelInterval).Unix(), slices.Max(report.LastSeen))
	})
}

// TestStatWaitingWakes checks that the settle loop takes the stats that a run
// waits for as the run comes, ahead of its next tick, and that it leaves the runs
// of a container that come during a read of its package databases, or within
// driftCheckInterval of it, to that tick, whatever else wakes the loop, or to the
// end of the container.
func TestStatWaitingWakes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, _, _ := testRecorder(t, knownImage)
		r.now = time.Now
		r.kernelRelease = nil
		var late sync.Once
		r.upperDatabases = func(string) bool {
			late.Do(func() { r.RecordRun(replayedRun("/usr/bin/late")) })
			return false
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		r.Start(ctx)
		time.Sleep(settleInterval / 2)
		r.RecordRun(replayedRun("/usr/bin/bash"))
		synctest.Wait()
		assert.GreaterOrEqual(t, r.Stats().Keys, 1, "the run waited for the next tick")
		assert.Equal(t, 1, r.Stats().PendingRecords, "a run that came during the read had another one follow at once")
		pc, _ := containerRun("")
		pc.ContainerContext.ContainerID = "other"
		r.RecordScript(pc, "/app/main.py")
		synctest.Wait()
		assert.GreaterOrEqual(t, r.Stats().Keys, 2, "the script waited for the next tick")
		assert.Equal(t, 1, r.Stats().PendingRecords, "the script of a container had the databases of another one read again")
		time.Sleep(settleInterval / 2)
		synctest.Wait()
		assert.Equal(t, 3, r.Stats().Keys)
		assert.Zero(t, r.Stats().PendingRecords, "the tick left a run waiting")
		r.RecordRun(replayedRun("/usr/bin/cat"))
		synctest.Wait()
		assert.Equal(t, 1, r.Stats().PendingRecords)
		r.OnCGroupDeleted(endOf(containerID), nil)
		r.RecordRun(containerRun("/usr/bin/ls")) // of the container that restarts
		synctest.Wait()
		assert.Zero(t, r.Stats().PendingRecords, "the last run of a container waited for the tick, past the removal of its upper layer")
	})
}

// TestRecordWhileSettling has the race detector check that the runs, the ends
// of containers and the reads of the stats that come while the settle loop
// records others share its state under a lock.
func TestRecordWhileSettling(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, sent, _ := testRecorder(t, knownImage)
		r.now = time.Now
		r.kernelRelease = nil
		script := filepath.Join(r.hostRoot, "daemon")
		require.NoError(t, os.WriteFile(script, nil, 0o644))
		r.upperDatabases = func(string) bool { time.Sleep(time.Millisecond); return false }
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		r.Start(ctx)
		var wg sync.WaitGroup
		for i := range 4 {
			wg.Go(func() {
				for j := range 50 {
					pc, file := replayedRun("/usr/bin/bash")
					r.RecordRun(pc, file)
					r.RecordScript(pc, script)
					id := fmt.Sprintf("ends%d-%d", i, j)
					pc.ContainerContext.ContainerID = containerutils.ContainerID(id)
					r.RecordRun(pc, file)
					r.OnCGroupDeleted(endOf(id), nil)
					pc, file = hostRun("/usr/lib/libfoo.so", 1, time.Now())
					file.MountID = 1<<31 + uint32(j)
					r.RecordRun(pc, file)
					r.RecordScript(pc, script)
					r.Stats()
					time.Sleep(time.Millisecond)
				}
			})
		}
		wg.Wait()
		time.Sleep(releaseDelay)
		synctest.Wait()
		assert.Zero(t, r.Stats().PendingRecords)
		r.Forward(time.Now())
		var keys []uint64
		for _, report := range *sent {
			if report.KeyKind == usage.KeyImage {
				keys = report.Keys
			}
		}
		assert.Equal(t, keysOf("/usr/bin/bash", script), keys)
	})
}

// TestRecordWhilePassing has the race detector check that the runs, the opens and
// the scripts of the host and of containers of their own share the queues and the
// containers with a settle loop that never rests.
func TestRecordWhilePassing(t *testing.T) {
	r, _, _ := testRecorder(t, knownImage)
	r.now = time.Now
	r.statScript = func(uint32, string) model.FileEvent { return model.FileEvent{} }
	readRoot := r.readRoot
	r.readRoot = func(id string, pid, tid uint32) containerRoot {
		runtime.Gosched() // other runs of the container come
		return readRoot(id, pid, tid)
	}
	pass := func() {
		r.recordSettled(r.now().Add(settleDelay))
		r.statWaiting()
	}
	done := make(chan struct{})
	var loop, events sync.WaitGroup
	loop.Go(func() {
		for {
			select {
			case <-done:
				return
			default:
				pass()
			}
		}
	})
	for i := range 4 {
		events.Go(func() {
			for j := range 200 {
				pc, file := hostRun(fmt.Sprintf("/usr/lib/lib%d.so", j), uint64(j+1), time.Now())
				r.RecordRun(pc, file)
				r.RecordOpen(pc, file)
				r.RecordScript(pc, fmt.Sprintf("/opt/%d-%d.py", i, j))
				pc, file = replayedRun("/usr/bin/bash")
				pc.ContainerContext.ContainerID = containerutils.ContainerID(fmt.Sprintf("c%d", j))
				r.RecordRun(pc, file)
				r.RecordScript(pc, "/app/main.py")
				r.Stats()
			}
		})
	}
	events.Wait()
	close(done)
	loop.Wait()
	pass() // the last one can have been under way as the last event came
	pass()
	assert.Zero(t, r.Stats().SettlingOpens)
	assert.Zero(t, r.Stats().PendingRecords)
	assert.Empty(t, r.scripts)
	assert.Empty(t, r.settling)
}

// TestRecordLostRuns has the race detector check that a run and an open past their
// bounds, and a script whose process exited, mark the usage of the host truncated
// under a lock.
func TestRecordLostRuns(t *testing.T) {
	r, _, now := testRecorder(t, knownImage)
	r.statScript = func(uint32, string) model.FileEvent { return model.FileEvent{} }
	r.ran.size, r.opened.size = 1, 1
	settled := *now
	r.settledAt.Store(&settled)
	pc, file := hostRun("/usr/lib/libfoo.so.1", 1, *now)
	r.RecordRun(pc, file)
	r.RecordOpen(pc, file)
	const events = 200
	gone, _ := hostRun("", 0, *now)
	gone.Pid = 1<<31 - 1
	for i := range events {
		r.RecordScript(gone, fmt.Sprintf("/opt/%d.py", i))
	}
	*now = now.Add(2 * stallDelay)

	pc, file = hostRun("/usr/lib/libbar.so.1", 2, *now)
	var wg sync.WaitGroup
	for _, event := range []func(int){
		func(int) { r.RecordRun(pc, file) },
		func(int) { r.RecordOpen(pc, file) },
		func(i int) { r.recordScript(&r.scripts[i]) },
	} {
		wg.Go(func() {
			for i := range events {
				event(i)
			}
		})
	}
	wg.Wait()
	assert.Equal(t, int64(2*events), r.droppedOpens.Load())
	assert.Equal(t, 1, r.Stats().Truncated)
}

// countingMountResolver counts the lookups of a testMountResolver.
type countingMountResolver struct {
	testMountResolver
	lookups *int
}

func (m countingMountResolver) ResolveMount(mountID, pid uint32) (*model.Mount, model.MountSource, model.MountOrigin, error) {
	*m.lookups++
	return m.testMountResolver.ResolveMount(mountID, pid)
}

// TestMountViewMissed checks that a mount that the resolver missed for a
// process, as a detached one, is looked up again missInterval later alone, for
// another process, or once maxMissed others came, and that one it knows is
// looked up each time.
func TestMountViewMissed(t *testing.T) {
	r, _, now := testRecorder(t, knownImage)
	lookups := 0
	r.mounts = countingMountResolver{r.mounts.(testMountResolver), &lookups}
	pc, file := hostRun("/usr/lib/libfoo.so", 1, *now)
	for range 2 {
		assert.NotEqual(t, fileView{}, r.mountView(pc, file))
	}
	assert.Equal(t, 2, lookups)

	file.MountID = 1<<31 - 1
	for range 3 {
		assert.Equal(t, fileView{}, r.mountView(pc, file))
	}
	assert.Equal(t, 3, lookups, "each mapping on a missed mount looked it up")
	for range 2 {
		*now = now.Add(missInterval / 2)
		r.mountView(pc, file)
	}
	assert.Equal(t, 4, lookups, "a missed mount stayed unknown past missInterval")
	pc.Pid++
	r.mountView(pc, file)
	assert.Equal(t, 5, lookups, "a mount missed for a process stayed unknown for another")

	lookups = 0
	for range 2 {
		for i := range uint32(maxMissed) {
			file.MountID = 1<<31 + i
			r.mountView(pc, file)
		}
	}
	assert.Equal(t, maxMissed, lookups, "the missed mounts within the bound were looked up again")
	assert.Equal(t, maxMissed, r.missed.Len())
}

// TestOnHostRootCachedAttributes checks that the root of a process is read from
// the attributes its file system caches, as a FUSE file system under an
// overlayfs of a user could hold a getattr.
func TestOnHostRootCachedAttributes(t *testing.T) {
	r, _, _ := testRecorder(t, knownImage)
	var paths []string
	statx = func(dirfd int, path string, flags int, mask int, stx *unix.Statx_t) error {
		paths = append(paths, path)
		assert.NotZero(t, flags&unix.AT_STATX_DONT_SYNC, "the stat of %s asks the file system", path)
		return unix.Statx(dirfd, path, flags, mask, stx)
	}
	t.Cleanup(func() { statx = unix.Statx })
	pid := uint32(os.Getpid())
	assert.True(t, r.onHostRoot(pid, 0))
	assert.Equal(t, []string{utils.ProcRootPath(pid)}, paths)
	r.hostRootInode++
	assert.False(t, r.onHostRoot(pid, 0), "a root of another inode")
	r.hostRootInode--
	r.hostRootDevice++
	assert.False(t, r.onHostRoot(pid, 0), "a root of another device")
}

// TestOnHostRootThread checks that the root of a process whose leader is gone
// is read through its thread, and that a process gone counts as one of the
// host.
func TestOnHostRootThread(t *testing.T) {
	r, _, _ := testRecorder(t, knownImage)
	proc := t.TempDir()
	kernel.WithFakeProcFS(t, proc)
	task := filepath.Join(proc, "42", "task", "43")
	require.NoError(t, os.MkdirAll(task, 0o755))
	require.NoError(t, os.Symlink(t.TempDir(), filepath.Join(task, "root")))
	assert.False(t, r.onHostRoot(42, 43), "the thread runs on a root of its own")
	st, err := statFile(filepath.Join(task, "root"), 0)
	require.NoError(t, err)
	r.hostRootDevice, r.hostRootInode = st.id.dev, st.id.ino
	assert.True(t, r.onHostRoot(42, 43), "the thread runs on the root of the host")
	assert.True(t, r.onHostRoot(42, 44), "a process gone")
}

// TestRecordOffHostRoot checks that the runs, the opens and the scripts of a
// process on a root of its own, read through its thread once its leader is gone,
// go, and so do those of the host once the recorder leaves the host out.
func TestRecordOffHostRoot(t *testing.T) {
	const lib = "/usr/lib/libssl.so.3"
	for _, tc := range []struct {
		name  string
		set   func(*testing.T, *Recorder, *model.ProcessContext)
		count int
	}{
		{"root of the host", func(*testing.T, *Recorder, *model.ProcessContext) {}, 1},
		{"root of its own", func(_ *testing.T, r *Recorder, _ *model.ProcessContext) { r.hostRootInode++ }, 0},
		{"root of its own, leader gone", func(t *testing.T, _ *Recorder, pc *model.ProcessContext) {
			proc := t.TempDir()
			kernel.WithFakeProcFS(t, proc)
			task := filepath.Join(proc, "42", "task", "43")
			require.NoError(t, os.MkdirAll(task, 0o755))
			require.NoError(t, os.Symlink(t.TempDir(), filepath.Join(task, "root")))
			pc.Pid, pc.Tid = 42, 43
		}, 0},
		{"host left out", func(_ *testing.T, r *Recorder, _ *model.ProcessContext) { r.cfg.Host = false }, 0},
	} {
		for _, event := range []string{"run", "open", "script"} {
			t.Run(tc.name+", "+event, func(t *testing.T) {
				r, _, now := testRecorder(t, knownImage)
				hostNS := r.hostUserNS
				r.userNS = func(uint32, uint32) (fileID, error) { return hostNS, nil }
				ino, changed := testLib(t, r, lib)
				*now = changed.Add(time.Hour)
				pc, file := hostRun(lib, ino, changed)
				tc.set(t, r, pc)
				switch event {
				case "run":
					r.RecordRun(pc, file)
				case "open":
					r.RecordOpen(pc, file)
				case "script":
					r.statScript = func(uint32, string) model.FileEvent { return *file }
					r.RecordScript(pc, lib)
				}
				*now = now.Add(settleDelay)
				r.settle(*now)
				assert.Equal(t, tc.count, r.Stats().Keys)
			})
		}
	}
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
	pc, file := containerRun("/usr/lib/libfoo.so.1")
	pc.Source = model.ProcessCacheEntryFromPlaceholder
	r.RecordRun(pc, file)
	r.RecordOpen(pc, file)
	r.Forward(*now)
	assert.Empty(t, *sent)
	assert.Zero(t, r.containers.Len(), "a placeholder added its container, which takes the place of another")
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

	settled := *now
	r.settledAt.Store(&settled)
	r.RecordRun(replayedRun("/usr/bin/ls"))
	*now = now.Add(stallDelay + time.Second)
	queued = false
	r.Forward(*now)
	queued = true
	r.Forward(*now)
	require.Len(t, *sent, 2, "the dropped report of a stall goes at the next forward")
	assert.True(t, (*sent)[1].Truncated)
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
	assert.Equal(t, usage.FlagRoot, r.opened.files[0].flags)
}

// TestQueueOpenFull checks that an open past the bound of the opens that wait
// to settle goes before the recorder reads the view of its process, and leaves
// the usage of the host truncated once a stat holds the settle loop.
func TestQueueOpenFull(t *testing.T) {
	r, _, now := testRecorder(t, knownImage)
	settled := now.Add(-stallDelay)
	r.settledAt.Store(&settled)
	hostNS, reads := r.userNS, 0
	r.userNS = func(pid, tid uint32) (fileID, error) { reads++; return hostNS(pid, tid) }
	for i := range maxWaiting + 1 {
		pc, file := hostRun(fmt.Sprintf("/usr/lib/lib%d.so", i), uint64(i+1), now.Add(-time.Hour))
		file.Mode = syscall.S_IFREG | 0o644
		r.RecordOpen(pc, file)
	}
	assert.Equal(t, maxWaiting, reads, "the open past the bound read the view of its process")
	assert.Equal(t, int64(1), r.droppedOpens.Load())
	assert.Zero(t, r.Stats().Truncated, "a burst of opens left the usage of the host truncated")

	settled = now.Add(-stallDelay - time.Second)
	r.settledAt.Store(&settled)
	pc, file := hostRun("/usr/lib/liblast.so", maxWaiting+2, now.Add(-time.Hour))
	file.Mode = syscall.S_IFREG | 0o644
	r.RecordOpen(pc, file)
	r.settledAt.Store(now)
	assert.Equal(t, int64(2), r.droppedOpens.Load())
	assert.Equal(t, 1, r.Stats().Truncated, "the usage of the host leaves out an open that the stall dropped, and tells it complete")
}

func TestSendStats(t *testing.T) {
	r, _, _ := testRecorder(t, knownImage)
	client := statsdclient.NewStatsdClient()
	r.statsdClient = client
	pc, file := containerRun("/usr/bin/bash")
	r.RecordRun(pc, file)
	r.RecordRun(replayedRun("/usr/bin/ls"))
	r.CountForwarded()
	r.CountForwardDropped(2)

	require.NoError(t, r.SendStats())
	assert.EqualValues(t, 1, client.Get(metrics.MetricSBOMUsageWorkloads))
	assert.EqualValues(t, 1, client.Get(metrics.MetricSBOMUsageKeys))
	assert.EqualValues(t, 1, client.Get(metrics.MetricSBOMUsagePendingRecords))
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

// run records the run of file by the process of pc, with the stats it takes.
func (r *Recorder) run(pc *model.ProcessContext, file *model.FileEvent) {
	r.RecordRun(pc, file)
	r.statWaiting()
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
	r.run(hostRun("/usr/sbin/sshd"+procmaps.DeletedSuffix, 1, now.Add(-time.Hour)))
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
// waits for the next pass and the next check.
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
	r.run(hostRun("/usr/sbin/sshd", 1, now.Add(-time.Hour)))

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
	r.run(pc, file)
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

	r.run(hostRun("/usr/sbin/sshd", 1, now.Add(-time.Hour)))
	ranAt := now.Unix()
	*now = now.Add(time.Minute)
	upgraded := now.Add(-time.Second)
	r.run(hostRun("/usr/sbin/sshd", 2, upgraded))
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
	r.run(hostRun("/usr/bin/tool", 1, now.Add(-time.Hour)))
	r.run(hostRun("/usr/bin/tool", 1, now.Add(-time.Minute)))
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
	r.run(hostRun(pyc, 1, now.Add(-time.Hour)))
	*now = now.Add(time.Minute)
	r.run(hostRun(pyc, 2, now.Add(-time.Second)))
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

	r.run(hostRun("/usr/sbin/daemon", 1, now.Add(-time.Hour)))
	first := now.Add(time.Minute)
	*now = first
	r.run(hostRun("/usr/sbin/daemon", 2, first))
	r.checkNewReplaced(*now)
	*now = now.Add(time.Minute)
	r.run(hostRun("/usr/sbin/daemon", 3, *now))
	r.checkNewReplaced(*now)
	r.Forward(*now)
	assert.Equal(t, []usage.Replaced{{Key: key, ReplacedAt: first.Unix(), LastSeen: first.Unix(), Flags: usage.FlagRoot, StillRunning: true}},
		lastReport(t, sent).Replaced, "the first build still runs")

	mapping(r)
	r.checkHost(*now)
	*now = now.Add(time.Minute)
	r.run(hostRun("/usr/sbin/daemon", 4, *now))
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

	r.run(hostRun("/usr/sbin/daemon", 1, now.Add(-time.Hour)))
	first := now.Add(time.Minute)
	*now = first
	r.run(hostRun("/usr/sbin/daemon", 2, first))
	r.checkNewReplaced(*now)
	second := now.Add(time.Minute)
	*now = second
	r.run(hostRun("/usr/sbin/daemon", 3, second))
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
		r.run(hostRun(p, 1, now.Add(-time.Hour)))
	}
	r.run(hostRun("/usr/sbin/daemon"+procmaps.DeletedSuffix, 2, now.Add(-time.Hour)))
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
// leaves the build at the path and the report as they were, with the owner of the
// file at the path, which is older than the run, and with another one.
func TestRecordHostForeignBuild(t *testing.T) {
	for name, owner := range map[string]uint32{"same owner": 0, "other owner": 1} {
		t.Run(name, func(t *testing.T) {
			r, sent, now := testRecorder(t, knownImage)
			*now = time.Now().Add(time.Hour)
			host := filepath.Join(r.hostRoot, "usr/sbin/sshd")
			require.NoError(t, os.MkdirAll(filepath.Dir(host), 0o755))
			require.NoError(t, os.WriteFile(host, []byte("\x7fELF"), 0o755))
			var stat syscall.Stat_t
			require.NoError(t, syscall.Stat(host, &stat))
			foreign := func() {
				pc, file := hostRun("/usr/sbin/sshd", stat.Ino+1, now.Add(time.Minute))
				file.UID = stat.Uid + owner
				r.run(pc, file)
			}

			foreign()
			r.Forward(*now)
			assert.Empty(t, *sent, "a foreign file at first sight recorded a build")

			pc, file := hostRun("/usr/sbin/sshd", stat.Ino, now.Add(-time.Hour))
			file.UID = stat.Uid
			r.run(pc, file)
			foreign()
			r.Forward(*now)
			report := lastReport(t, sent)
			assert.Empty(t, report.Replaced, "a foreign file split the build at its path")
			r.mu.Lock()
			defer r.mu.Unlock()
			b := r.workloads[workloadID{kind: usage.KeyHost}].builds[usage.Key("/usr/sbin/sshd")]
			require.NotNil(t, b)
			assert.Equal(t, stat.Ino, b.ino)
		})
	}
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
		r.run(pc, file)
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
		r.run(pc, file)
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
	r.run(hostRun("/usr/bin/tool", 0, now.Add(-time.Hour)))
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
		r.run(pc, file)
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
		r.run(pc, file)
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
	r.run(pc, file)
	r.Forward(*now)
	assert.Len(t, *sent, 1, "a process of another user namespace recorded a file other than the one at its path")

	tool := filepath.Join(r.hostRoot, "usr/bin/tool")
	require.NoError(t, os.MkdirAll(filepath.Dir(tool), 0o755))
	require.NoError(t, os.WriteFile(tool, []byte("\x7fELF"), 0o755))
	var toolStat syscall.Stat_t
	require.NoError(t, syscall.Stat(tool, &toolStat))
	run("/usr/sbin/sshd", stat.Ino, ctime)
	run("/usr/bin/tool", toolStat.Ino, time.Unix(toolStat.Ctim.Sec, 0))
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
		r.run(pc, file)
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
	r.run(hostRun("/usr/lib/libz.so.1/x.so", 7, now.Add(-time.Hour)))
	pc, file := hostRun("/home/user/mnt/tool", 8, now.Add(-time.Hour))
	file.MountID = fuse
	r.run(pc, file)
	pc, file = hostRun("/home/user/mnt/lib.so"+procmaps.DeletedSuffix, 9, now.Add(-time.Hour))
	file.MountID = fuse
	r.run(pc, file)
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
		r.run(pc, file)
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

// TestRecordHostRunTakesNoStat checks that the walk of the path of a host file
// that runs waits for the settle loop, as a mount on the path can hold it: that
// of a file of root, of a user or of an unknown mount, of a removed file, or by a
// process of another user namespace or through a mount of another mount
// namespace. The settle loop is awake for each, and counts it, that of a program
// of an interpreter of binfmt_misc included.
func TestRecordHostRunTakesNoStat(t *testing.T) {
	const other, private = 1<<31 - 1, 1<<31 - 2
	otherNS := func(uint32, uint32) (fileID, error) { return fileID{dev: 1, ino: 2}, nil }
	for _, tc := range []struct {
		name    string
		start   string
		root    bool
		removed bool
		ns      func(uint32, uint32) (fileID, error)
		mntNS   uint32
		mount   uint32
	}{
		{name: "file of root", root: true, mntNS: testMntNS(), mount: testMount()},
		{name: "file of a user", mntNS: testMntNS(), mount: testMount()},
		{name: "unknown mount", root: true, mntNS: testMntNS()},
		{name: "removed file", removed: true, mntNS: testMntNS(), mount: testMount()},
		{name: "another user namespace", start: "MZ\x90\x00", ns: otherNS, mntNS: testMntNS(), mount: testMount()},
		{name: "mount of another namespace", root: true, mntNS: testMntNS(), mount: other},
		{name: "mount of a namespace of its own", root: true, mntNS: testMntNS() + 2, mount: private},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, sent, now := testRecorder(t, knownImage)
			r.mounts.(testMountResolver)[other] = model.Mount{NamespaceInode: testMntNS() + 1, FSType: "ext4"}
			r.mounts.(testMountResolver)[private] = model.Mount{NamespaceInode: testMntNS() + 2, FSType: "ext4"}
			if tc.ns != nil {
				r.userNS = tc.ns
			}
			tool := filepath.Join(r.hostRoot, "usr/bin/tool")
			require.NoError(t, os.MkdirAll(filepath.Dir(tool), 0o755))
			require.NoError(t, os.WriteFile(tool, []byte(cmp.Or(tc.start, "\x7fELF")), 0o755))
			var st syscall.Stat_t
			require.NoError(t, syscall.Stat(tool, &st))
			*now = time.Unix(st.Ctim.Sec, 0).Add(time.Hour)
			events := true
			statx = func(dirfd int, path string, flags int, mask int, stx *unix.Statx_t) error {
				if events {
					assert.Equal(t, utils.ProcRootPath(uint32(os.Getpid())), path, "a stat ran on the goroutine of the events")
				}
				if assert.True(t, r.mu.TryLock(), "the stat of %s ran under r.mu", path) {
					r.mu.Unlock()
				}
				err := unix.Statx(dirfd, path, flags, mask, stx)
				if tc.root {
					stx.Uid = 0
				}
				return err
			}
			t.Cleanup(func() { statx = unix.Statx })

			pc, file := hostRun("/usr/bin/tool", st.Ino, time.Unix(st.Ctim.Sec, 0))
			pc.MntNS, file.MountID = tc.mntNS, tc.mount
			if !tc.root {
				file.UID = st.Uid
			}
			if tc.removed {
				file.PathnameStr, file.Inode = file.PathnameStr+procmaps.DeletedSuffix, st.Ino+1
			}
			r.RecordRun(pc, file)
			assert.Equal(t, 1, r.Stats().SettlingOpens)
			assert.Len(t, r.wake, 1, "the run left the settle loop asleep")
			r.Forward(*now)
			assert.Empty(t, *sent)

			events = false
			r.statWaiting()
			r.Forward(*now)
			if report := lastReport(t, sent); tc.removed {
				assert.Len(t, report.Replaced, 1)
			} else {
				assert.Equal(t, keysOf("/usr/bin/tool"), report.Keys)
			}
		})
	}
}

// TestRecordHostRunOfUnknownMount checks that the run of a file in place by a
// process of the host user namespace counts through a mount of unknown ID, as
// the replay gives on Linux 4.11 to 5.7.
func TestRecordHostRunOfUnknownMount(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	tool := filepath.Join(r.hostRoot, "usr/bin/tool")
	require.NoError(t, os.MkdirAll(filepath.Dir(tool), 0o755))
	require.NoError(t, os.WriteFile(tool, []byte("\x7fELF"), 0o755))
	var st syscall.Stat_t
	require.NoError(t, syscall.Stat(tool, &st))
	pc, file := hostRun("/usr/bin/tool", st.Ino, time.Unix(st.Ctim.Sec, 0))
	file.UID, file.MountID = st.Uid, 0
	r.run(pc, file)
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
		r.run(pc, file)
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
		r.run(pc, file)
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
	r.run(hostRun("/usr/sbin/daemon", 2, upgraded))
	ranAt := now.Unix()
	*now = now.Add(time.Minute)
	r.run(hostRun("/usr/sbin/daemon", 1, now.Add(-time.Hour)))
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
	r.run(hostRun("/usr/lib/libssl.so.3", 1, now.Add(-time.Hour)))
	*now = now.Add(time.Minute)
	r.run(hostRun("/usr/lib/libssl.so.3", 2, now.Add(-time.Second)))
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
	r.run(hostRun("/usr/sbin/nginx", 1, now.Add(-time.Hour)))
	*now = now.Add(time.Minute)
	r.run(hostRun("/usr/sbin/nginx", 2, now.Add(-time.Second)))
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
	r.run(pc, file)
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
		r.run(pc, file)
	}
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
	r.run(pc, file)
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
	r.run(hostRun("/usr/lib/libssl.so.3"+procmaps.DeletedSuffix, 0, *now))
	r.checkNewReplaced(*now)
	r.Forward(*now)
	report := lastReport(t, sent)
	assert.Empty(t, report.Keys)
	assert.Equal(t, []usage.Replaced{{Key: usage.Key("/usr/lib/libssl.so.3"), ReplacedAt: now.Unix(), LastSeen: now.Unix(), Flags: usage.FlagRoot}}, report.Replaced)
}

// TestCheckHostAfterStall checks that a check of the host that a stat held takes
// the time at which it runs, so that the change time of a file that replaced
// another meanwhile stays past the runs of the one it replaced.
func TestCheckHostAfterStall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const lib = "/usr/lib/libssl.so.3"
		r, _, _ := testRecorder(t, knownImage)
		r.now = time.Now
		r.kernelRelease = nil
		var upgraded atomic.Bool
		r.fingerprint = func(string) string { return strconv.FormatBool(upgraded.Load()) }
		r.upperDatabases = func(string) bool { time.Sleep(3 * hostCheckInterval / 2); return false }
		ino, _ := testLib(t, r, lib)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		r.Start(ctx)
		r.RecordRun(hostRun(lib, ino, time.Now()))
		synctest.Wait()

		time.Sleep(hostCheckInterval - time.Second)
		r.RecordRun(replayedRun("/usr/bin/bash")) // whose stats hold the loop
		time.Sleep(hostCheckInterval)
		r.RecordRun(hostRun(lib, ino, time.Now()))
		ran := time.Now().Unix()
		f := filepath.Join(r.hostRoot, lib)
		require.NoError(t, os.WriteFile(f+".new", []byte("\x7fELF"), 0o755))
		require.NoError(t, os.Rename(f+".new", f))
		upgraded.Store(true)
		time.Sleep(hostCheckInterval)
		synctest.Wait()
		r.mu.Lock()
		defer r.mu.Unlock()
		rb := r.workloads[workloadID{kind: usage.KeyHost}].replaced[usage.Key(lib)]
		require.NotNil(t, rb, "the check of the host missed the upgrade")
		assert.Equal(t, ran, rb.lastSeen)
		assert.Greater(t, rb.replacedAt, ran)
	})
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

// TestRecordHostReplacedInWait checks that the run of a build that a file of the
// same owner replaces while the run waits for its stat counts as one of a
// replaced build, at the change time of that file, now at most, whatever runs of
// it follow, through a mount that the event leaves out too, as a replay does
// before Linux 5.8, and that the run of a file other than one at its path before
// it goes uncounted, as that of a sandbox.
func TestRecordHostReplacedInWait(t *testing.T) {
	const (
		lib     = "/usr/lib/libssl.so.3"
		foreign = 1<<31 - 1 // a mount of another mount namespace
	)
	mount := func(id uint32) *uint32 { return &id }
	for _, tc := range []struct {
		name       string
		runs       []time.Duration // from the change of the file at the path, as stat is
		stat       time.Duration
		uid        uint32
		mount      *uint32 // of the event, testMount when nil
		sandboxed  bool    // in a user namespace of its own
		replacedAt time.Duration
		want       bool
	}{
		{name: "replaced a minute after the run", runs: []time.Duration{-time.Minute}, stat: time.Minute, want: true},
		{name: "replaced in the second of the run", runs: []time.Duration{0}, stat: time.Minute, want: true},
		{name: "replaced between two runs", runs: []time.Duration{-time.Minute, time.Minute}, stat: time.Hour, want: true},
		{name: "replaced by a file of the future", runs: []time.Duration{-time.Hour}, stat: -time.Minute, replacedAt: -time.Minute, want: true},
		{name: "in place a second ahead of the run", runs: []time.Duration{time.Second, time.Minute}, stat: time.Hour},
		{name: "replaced by the file of another owner", runs: []time.Duration{-time.Minute}, stat: time.Minute, uid: 4242},
		{name: "unknown mount, replaced after the run", mount: mount(0), runs: []time.Duration{-time.Minute}, stat: time.Minute, want: true},
		{name: "unknown mount, in place ahead of the run", mount: mount(0), runs: []time.Duration{time.Minute}, stat: time.Hour},
		{name: "unknown mount, sandboxed, replaced after the run", mount: mount(0), sandboxed: true, runs: []time.Duration{-time.Minute}, stat: time.Minute},
		{name: "foreign mount, replaced after the run", mount: mount(foreign), runs: []time.Duration{-time.Minute}, stat: time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, sent, now := testRecorder(t, knownImage)
			r.mounts.(testMountResolver)[foreign] = model.Mount{NamespaceInode: testMntNS() + 1, FSType: "ext4"}
			if tc.sandboxed {
				r.userNS = func(uint32, uint32) (fileID, error) { return fileID{dev: 1, ino: 2}, nil }
			}
			ino, changed := testLib(t, r, lib)
			for _, ran := range tc.runs {
				*now = changed.Add(ran)
				pc, file := hostRun(lib, ino+1, changed.Add(-24*time.Hour))
				file.UID = tc.uid
				if tc.mount != nil {
					file.MountID = *tc.mount
				}
				r.RecordRun(pc, file)
			}
			last := now.Unix()
			*now = changed.Add(tc.stat)
			r.statWaiting()
			r.Forward(*now)
			if !tc.want {
				assert.Empty(t, *sent)
				return
			}
			report := lastReport(t, sent)
			assert.Empty(t, report.Keys, "the replaced build counted as the one at the path")
			assert.Equal(t, []usage.Replaced{{Key: usage.Key(lib), ReplacedAt: changed.Add(tc.replacedAt).Unix(), LastSeen: last, Flags: usage.FlagRoot}}, report.Replaced)
			assert.Equal(t, []uint32{uint32(os.Getpid())}, r.workloads[workloadID{kind: usage.KeyHost}].replaced[usage.Key(lib)].pids, "the process that the next check reads first")
		})
	}
}

// testLib writes a file of root at p on the host of r, and returns its inode and
// its change time.
func testLib(t *testing.T, r *Recorder, p string) (ino uint64, changed time.Time) {
	t.Helper()
	f := filepath.Join(r.hostRoot, p)
	require.NoError(t, os.MkdirAll(filepath.Dir(f), 0o755))
	require.NoError(t, os.WriteFile(f, []byte("\x7fELF"), 0o755))
	require.NoError(t, os.Chtimes(f, time.Time{}, time.Unix(1, 0)))
	rootOwned(t, f)
	var st syscall.Stat_t
	require.NoError(t, syscall.Stat(f, &st))
	return st.Ino, time.Unix(st.Ctim.Sec, 0)
}

// TestRecordHostReplacedInWaitTwice checks that a build replaced while its run
// waits ends the usage of an older build that its path ran before, each at its
// replacement time, and leaves the usage of a newer one in place, which gives its
// replacement time.
func TestRecordHostReplacedInWaitTwice(t *testing.T) {
	const lib = "/usr/lib/libssl.so.3"
	for _, newer := range []bool{false, true} {
		t.Run(fmt.Sprintf("newer %t", newer), func(t *testing.T) {
			r, sent, now := testRecorder(t, knownImage)
			ino, changed := testLib(t, r, lib)
			upgraded := changed.Add(-time.Hour)
			known, waits := upgraded.Add(-24*time.Hour), upgraded
			if newer {
				known, waits = waits, known
			}
			*now = upgraded.Add(time.Minute)
			_, file := hostRun(lib, ino+1, known)
			r.mu.Lock()
			w := r.workload(workloadID{kind: usage.KeyHost})
			r.runBuild(w, usage.Key(lib), lib, file, 1)
			r.recordKeys(w, keysOf(lib), now.Unix(), usage.FlagRoot)
			r.mu.Unlock()
			*now = now.Add(time.Minute)
			r.RecordRun(hostRun(lib, ino+2, waits))
			*now = changed.Add(time.Minute)
			r.statWaiting()

			inos, keys := []replacedInode{{ino: ino + 1, replacedAt: upgraded.Unix(), path: lib}, {ino: ino + 2, replacedAt: changed.Unix(), path: lib}}, []uint64{}
			if newer {
				inos, keys = []replacedInode{{ino: ino + 2, replacedAt: upgraded.Unix(), path: lib}}, keysOf(lib)
			}
			require.Contains(t, w.replaced, usage.Key(lib))
			assert.Equal(t, inos, w.replaced[usage.Key(lib)].inos)
			assert.Equal(t, newer, w.builds[usage.Key(lib)] != nil, "the build at the path")
			r.Forward(*now)
			report := lastReport(t, sent)
			assert.Equal(t, keys, report.Keys)
			require.Len(t, report.Replaced, 1)
			assert.Equal(t, upgraded.Unix(), report.Replaced[0].ReplacedAt)

			r.run(hostRun(lib, ino, changed))
			r.Forward(*now)
			assert.Equal(t, keysOf(lib), lastReport(t, sent).Keys)
		})
	}
}

// TestRecordHostRolledBackInWait checks that a build that the one it replaced
// replaces in turn while its run waits, as in a rollback, counts as a replaced
// build, and that the build back at the path keeps its usage, that of a run since
// included.
func TestRecordHostRolledBackInWait(t *testing.T) {
	const lib = "/usr/lib/libssl.so.3"
	r, sent, now := testRecorder(t, knownImage)
	ino, back := testLib(t, r, lib)
	installed := back.Add(-24 * time.Hour)
	*now = back.Add(-time.Hour)
	r.run(hostRun(lib, ino, installed))

	upgraded := back.Add(-time.Minute)
	*now = upgraded
	r.RecordRun(hostRun(lib, ino+1, upgraded))
	*now = back.Add(time.Second)
	r.RecordRun(hostRun(lib, ino, back))
	*now = back.Add(time.Minute)
	r.statWaiting()
	r.Forward(*now)
	report := lastReport(t, sent)
	assert.Equal(t, keysOf(lib), report.Keys, "the build at the path lost its usage")
	assert.Equal(t, []int64{back.Unix() + 1}, report.LastSeen)
	assert.Equal(t, []usage.Replaced{{Key: usage.Key(lib), ReplacedAt: back.Unix(), LastSeen: upgraded.Unix(), Flags: usage.FlagRoot}}, report.Replaced)
	b := r.workloads[workloadID{kind: usage.KeyHost}].builds[usage.Key(lib)]
	require.NotNil(t, b)
	assert.Equal(t, ino, b.ino)
}

// TestRecordHostReplacedTwiceBeforeCheck checks that a second replacement of
// a file before the first check keeps the record of the build that a process
// runs, with its replacement time.
func TestRecordHostReplacedTwiceBeforeCheck(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	mapping(r, 1)
	key := usage.Key("/usr/sbin/daemon")
	r.run(hostRun("/usr/sbin/daemon", 1, now.Add(-time.Hour)))
	first := now.Add(time.Minute)
	*now = first
	r.run(hostRun("/usr/sbin/daemon", 2, first))
	*now = now.Add(time.Second)
	r.run(hostRun("/usr/sbin/daemon", 3, *now))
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
	r.run(hostRun("/usr/bin/tool", 0, now.Add(-time.Hour)))
	r.Forward(*now)
	require.Len(t, *sent, 1)
	deleted := func() {
		r.run(hostRun("/usr/lib/libssl.so.3"+procmaps.DeletedSuffix, 7, now.Add(-time.Hour)))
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
		r.run(pc, file)
	}
	pc, file := hostRun("/usr/bin/foreign", 0, now.Add(-time.Hour))
	pc.Tid = 44
	r.run(pc, file)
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
	r.run(hostRun("/usr/sbin/daemon", 7, now.Add(-time.Hour)))
	*now = now.Add(time.Minute)
	r.run(hostRun("/usr/sbin/daemon"+procmaps.DeletedSuffix, 7, now.Add(-time.Hour)))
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
		r.run(pc, file)
		*now = now.Add(time.Minute)
		r.run(hostRun("/usr/sbin/sshd", 8, now.Add(-time.Second)))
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
	r.run(hostRun("/usr/bin/a", 1, now.Add(-time.Hour)))
	r.run(hostRun("/usr/bin/b", 2, now.Add(-time.Hour)))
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
	r.run(pc, file)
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
	r.run(hostRun("/usr/sbin/daemon", 1, now.Add(-time.Hour)))
	r.run(hostRun("/usr/sbin/daemon", 2, now.Add(-time.Hour)))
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
// a file of the future counts as replaced at its first run, though another run of
// it follows that file while both wait.
func TestRecordHostDeletedFutureCtime(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	host := filepath.Join(r.hostRoot, "usr/lib/libssl.so.3")
	require.NoError(t, os.MkdirAll(filepath.Dir(host), 0o755))
	require.NoError(t, os.WriteFile(host, []byte("\x7fELF"), 0o644))
	require.NoError(t, os.Chtimes(host, time.Time{}, time.Unix(1, 0)))
	var stat syscall.Stat_t
	require.NoError(t, syscall.Stat(host, &stat))
	first := *now
	require.Greater(t, stat.Ctim.Sec, first.Unix())
	for _, ran := range []time.Time{first, time.Unix(stat.Ctim.Sec, 0).Add(time.Hour)} {
		*now = ran
		pc, file := hostRun("/usr/lib/libssl.so.3"+procmaps.DeletedSuffix, stat.Ino+1, first.Add(-time.Hour))
		file.UID = stat.Uid
		r.RecordRun(pc, file)
	}
	r.statWaiting()
	r.Forward(*now)
	replaced := lastReport(t, sent).Replaced
	require.Len(t, replaced, 1)
	assert.Equal(t, first.Unix(), replaced[0].ReplacedAt)
}

// TestCheckDatabasesFutureCtime checks that a check of the databases caps a
// replacement of the future at now.
func TestCheckDatabasesFutureCtime(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	databases := "before"
	r.fingerprint = func(string) string { return databases }
	r.hostDatabases = databases
	mapping(r)
	r.run(hostRun("/usr/bin/tool", 7, now.Add(-time.Hour)))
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
	r.run(hostRun("/usr/sbin/daemon", 1, now.Add(-time.Hour)))
	*now = now.Add(time.Minute)
	r.run(hostRun("/usr/sbin/daemon", 2, now.Add(time.Hour)))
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
		r.run(pc, file)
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

// TestStatFileENOSYS checks that statFile reads the identity, the change time
// and the owner of a file through lstat on a kernel older than statx.
func TestStatFileENOSYS(t *testing.T) {
	statx = func(int, string, int, int, *unix.Statx_t) error { return unix.ENOSYS }
	t.Cleanup(func() { statx = unix.Statx })
	p := filepath.Join(t.TempDir(), "f")
	require.NoError(t, os.WriteFile(p, nil, 0o644))
	require.NoError(t, os.Chtimes(p, time.Time{}, time.Unix(1, 0)))
	owner := ownFile(t, p)
	var stat syscall.Stat_t
	require.NoError(t, syscall.Lstat(p, &stat))
	st, err := statFile(p, unix.AT_SYMLINK_NOFOLLOW)
	require.NoError(t, err)
	assert.Equal(t, fileStat{id: fileID{dev: uint64(stat.Dev), ino: stat.Ino}, ctime: stat.Ctim.Sec, ctimeNsec: stat.Ctim.Nsec, uid: owner}, st)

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
		r.run(pc, file)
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
		r.run(pc, file)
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

// TestRecordHostUserReads checks that the runs and the opens of a file read the
// user namespace of their process, a stat of procfs, for the first of those that
// wait together alone, and that the runs of the build that a path last ran skip
// it.
func TestRecordHostUserReads(t *testing.T) {
	r, _, now := testRecorder(t, knownImage)
	hostNS, reads := r.userNS, 0
	r.userNS = func(pid, tid uint32) (fileID, error) { reads++; return hostNS(pid, tid) }
	pc, file := hostRun("/usr/bin/tool", 7, now.Add(-time.Hour))
	for range 3 {
		r.RecordRun(pc, file)
	}
	assert.Equal(t, 1, reads, "a run of a file that waits read the user namespace")
	r.statWaiting()
	r.RecordRun(pc, file)
	assert.Equal(t, 1, reads, "a run of the build that the path last ran read the user namespace")
	assert.Zero(t, r.Stats().SettlingOpens)
	pc, open := hostRun("/usr/lib/libfoo.so.1", 7, now.Add(-time.Hour))
	open.Mode = syscall.S_IFREG | 0o644
	for range 3 {
		r.RecordOpen(pc, open)
	}
	assert.Equal(t, 2, reads, "an open of a file that waits read the user namespace")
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
	r.run(pc, file)
	r.Forward(*now)
	require.Len(t, *sent, 1)

	r.userNS = func(uint32, uint32) (fileID, error) { return fileID{dev: 1, ino: 2}, nil }
	*now = now.Add(r.cfg.RunGap + time.Minute)
	pc, file = hostRun("/usr/sbin/sshd", st.Ino, ctime)
	pc.MntNS = testMntNS() + 1
	file.UID, file.MountID, file.Device = st.Uid, fuse, testDevice()+1
	r.run(pc, file)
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
	for i := range maxWaiting {
		open(i, false)
	}
	open(0, true)
	open(0, false)
	assert.Zero(t, r.droppedOpens.Load(), "an open of a waiting file went at the bound")
	assert.Equal(t, usage.FlagRoot, r.opened.files[0].flags, "the opens of a waiting file lost their flags")
}

// TestQueueRunFull checks that the runs that wait for a stat have the bound of
// the keys of the host, apart from that of the opens, and that a run past it
// leaves the usage of the host truncated.
func TestQueueRunFull(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	require.Equal(t, r.cfg.HostKeys, r.ran.size)
	const opens, runs = 2, 3
	r.opened.size, r.ran.size = opens, runs
	for i := range opens {
		pc, file := hostRun(fmt.Sprintf("/usr/lib/lib%d.so", i), uint64(i+1), now.Add(-time.Hour))
		file.Mode = syscall.S_IFREG | 0o644
		r.RecordOpen(pc, file)
	}
	for i := range runs {
		r.RecordRun(hostRun(fmt.Sprintf("/usr/bin/tool%d", i), uint64(1<<20+i), now.Add(-time.Hour)))
	}
	assert.Zero(t, r.droppedOpens.Load(), "the opens at their bound left no room for runs")
	assert.Equal(t, opens+runs, r.Stats().SettlingOpens)
	r.statWaiting()
	r.Forward(*now)
	assert.Len(t, lastReport(t, sent).Keys, runs)
	assert.False(t, lastReport(t, sent).Truncated)

	for i := range runs + 1 {
		r.RecordRun(hostRun(fmt.Sprintf("/usr/sbin/tool%d", i), uint64(1<<21+i), now.Add(-time.Hour)))
	}
	assert.Equal(t, int64(1), r.droppedOpens.Load())
	r.statWaiting()
	r.Forward(*now)
	assert.Len(t, lastReport(t, sent).Keys, 2*runs)
	assert.True(t, lastReport(t, sent).Truncated, "the report left out a run, and told it complete")
}

// TestFileQueue checks that a queue keeps one file for each key with the flags
// of all its events and the times of the first and the last, apart for a view
// elsewhere than at a host path, and that taking the first files leaves the
// others merging.
func TestFileQueue(t *testing.T) {
	file := func(p string, ino uint64) *model.FileEvent {
		f := &model.FileEvent{}
		f.SetPathnameStr(p)
		f.Inode = ino
		return f
	}
	host := fileView{hostUser: true, own: true}
	q := newFileQueue(3)
	at := time.Unix(1700000000, 0)
	add := func(p string, ino uint64, view fileView, flags uint8) bool {
		at = at.Add(time.Second)
		return q.add(waitingFile{file: *file(p, ino), view: view, flags: flags, at: at})
	}
	merged, _ := q.merge(file("/a", 1), at, usage.FlagRoot)
	assert.False(t, merged)
	assert.True(t, add("/a", 1, host, 0))
	first := at
	assert.True(t, add("/a", 1, fileView{hostUser: true}, 0), "a file of another view")
	assert.True(t, add("/a", 2, host, 0), "another file at the path")
	assert.True(t, add("/a", 1, host, usage.FlagSetuid), "a file that waits")
	assert.Equal(t, at, q.files[0].last, "a file added again kept its last time")
	last := at.Add(time.Second)
	merged, _ = q.merge(file("/a", 1), last, usage.FlagRoot)
	assert.True(t, merged)
	require.Equal(t, 3, q.len())
	assert.Equal(t, usage.FlagRoot|usage.FlagSetuid, q.files[0].flags)
	assert.Equal(t, []time.Time{first, last}, []time.Time{q.files[0].at, q.files[0].last})
	assert.Zero(t, q.files[1].flags)
	assert.Equal(t, q.files[1].at, q.files[1].last)

	taken := q.take(func(f *waitingFile) bool { return f.at.Before(q.files[2].at) })
	require.Len(t, taken, 2)
	assert.Equal(t, usage.FlagRoot|usage.FlagSetuid, taken[0].flags)
	merged, _ = q.merge(file("/a", 2), at, usage.FlagRoot)
	assert.True(t, merged, "the file that stayed lost its key")
	assert.Equal(t, usage.FlagRoot, q.files[0].flags)
	assert.True(t, add("/a", 1, host, 0), "a file taken kept its key")
	assert.Equal(t, first, taken[0].at, "a file added took the place of one taken")
	assert.Len(t, q.take(func(*waitingFile) bool { return true }), 2)
	assert.Zero(t, q.len())
	assert.Empty(t, q.index)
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
	require.Equal(t, 1, r.opened.len())
	open("/usr/lib/libsecond.so.1", true)
	require.Equal(t, 1, r.opened.len(), "an open of a waiting file waited apart")
	assert.Equal(t, usage.FlagRoot, r.opened.files[0].flags)
}

// TestRecordHostSettledFlagsAndProcesses checks that what waits for the settle
// loop records the flags of its events and its process as one that runs the
// build: a run of a process of another user namespace of a file that a user
// opened, a run of its own, and an open at a host path.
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
	r.run(event("/usr/bin/tool", 0o4755, true))
	r.run(event("/usr/bin/other", 0o755, true))
	r.userNS = hostNS
	r.RecordOpen(event("/usr/lib/libfoo.so.1", 0o644, true))
	r.recordSettled(now.Add(settleDelay))
	r.Forward(*now)
	report := lastReport(t, sent)
	i := slices.Index(report.Keys, usage.Key("/usr/bin/tool"))
	require.GreaterOrEqual(t, i, 0, "the run of a file that a user opened went unrecorded")
	assert.Equal(t, usage.FlagRoot|usage.FlagSetuid, report.Flags[i], "the run of a file that a user opened lost its flags")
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

// TestRecordHostPrivateRunOfPathGone checks that the run of a file at a path
// gone from the host, by a process of the user namespace of the host through
// a mount of a mount namespace of its own, as a sandboxed service runs, counts
// once the settle loop took its stat, as the build of a path gone.
func TestRecordHostPrivateRunOfPathGone(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	const private = 1<<31 - 1
	r.mounts.(testMountResolver)[private] = model.Mount{NamespaceInode: testMntNS() + 1, FSType: "ext4"}
	pc, file := hostRun("/usr/bin/gone", 7, now.Add(-time.Hour))
	pc.MntNS, file.MountID = testMntNS()+1, private
	r.RecordRun(pc, file)
	assert.Equal(t, 1, r.Stats().SettlingOpens, "the run counted as it came")
	r.statWaiting()
	r.Forward(*now)
	assert.Equal(t, keysOf("/usr/bin/gone"), lastReport(t, sent).Keys)
}

// TestRecordHostDeletedAtPathGone checks that a removed file that procfs names
// deleted, at a path gone from the host, counts as a replaced build of root
// alone, the owner that a path gone gives, replaced by its first run.
func TestRecordHostDeletedAtPathGone(t *testing.T) {
	r, sent, now := testRecorder(t, knownImage)
	require.NoError(t, os.MkdirAll(filepath.Join(r.hostRoot, "usr/sbin"), 0o755))
	first := *now
	run := func(uid uint32) {
		for range 2 {
			pc, file := hostRun("/usr/sbin/gone"+procmaps.DeletedSuffix, 7, first.Add(-time.Hour))
			file.UID = uid
			r.RecordRun(pc, file)
			*now = now.Add(time.Minute)
		}
		r.statWaiting()
		r.Forward(*now)
	}
	run(1000)
	assert.Empty(t, *sent, "a removed file of a user at a path gone counted")
	first = *now
	run(0)
	replaced := lastReport(t, sent).Replaced
	require.Len(t, replaced, 1)
	assert.Equal(t, first.Unix(), replaced[0].ReplacedAt)
	assert.Equal(t, first.Add(time.Minute).Unix(), replaced[0].LastSeen)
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
	*now = time.Unix(st.Ctim.Sec, 0).Add(time.Hour)
	pc, file := hostRun("/usr/bin/tool", st.Ino, time.Unix(st.Ctim.Sec, 0))
	file.UID = st.Uid
	r.run(pc, file)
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
	r.run(pc, file)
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
		r.run(pc, file)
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
		r.run(pc, file)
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
	r.run(hostRun(addon+procmaps.DeletedSuffix, 7, now.Add(-time.Hour)))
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

// TestStatFileTimes checks that statFile asks for the birth time and the change
// time of a file, and tells them from its other times.
func TestStatFileTimes(t *testing.T) {
	statx = func(_ int, _ string, _ int, mask int, stx *unix.Statx_t) error {
		stx.Mask = uint32(mask)
		stx.Btime.Sec, stx.Mtime.Sec = 1, 2
		if mask&unix.STATX_CTIME != 0 {
			stx.Ctime.Sec, stx.Ctime.Nsec = 3, 4
		}
		return nil
	}
	t.Cleanup(func() { statx = unix.Statx })
	st, err := statFile("/f", 0)
	require.NoError(t, err)
	assert.Equal(t, fileStat{btime: 1, ctime: 3, ctimeNsec: 4}, st)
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

// TestRecordHostRepeated checks that a run of a file that waits for a stat adds
// its flags and its time to the waiting run, as when root runs the file of a
// user after the user did, and so does an open of a file that settles.
func TestRecordHostRepeated(t *testing.T) {
	for _, open := range []bool{false, true} {
		t.Run(fmt.Sprintf("open %t", open), func(t *testing.T) {
			r, sent, now := testRecorder(t, knownImage)
			p := filepath.Join(r.hostRoot, "/home/user/bin/tool.so")
			require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
			require.NoError(t, os.WriteFile(p, []byte("\x7fELF"), 0o755))
			var st syscall.Stat_t
			require.NoError(t, syscall.Stat(p, &st))
			*now = time.Unix(st.Ctim.Sec, 0).Add(time.Hour)
			for _, uid := range []uint32{1000, 0} {
				*now = now.Add(settleDelay / 3)
				pc, file := hostRun("/home/user/bin/tool.so", st.Ino, time.Unix(st.Ctim.Sec, 0))
				pc.UID, pc.EUID, file.UID = uid, uid, st.Uid
				if open {
					r.RecordOpen(pc, file)
				} else {
					r.RecordRun(pc, file)
				}
			}
			last := now.Unix()
			*now = now.Add(settleDelay - settleDelay/3)
			r.settle(*now)
			r.Forward(*now)
			report := lastReport(t, sent)
			require.Equal(t, keysOf("/home/user/bin/tool.so"), report.Keys)
			assert.Equal(t, []uint8{usage.FlagRoot}, report.Flags)
			assert.Equal(t, []int64{last}, report.LastSeen)
		})
	}
}

// TestRecordHostDeletedProcess checks that the replaced build of a removed
// file that procfs names deleted tracks the process that maps it, which the
// check of the build reads first.
func TestRecordHostDeletedProcess(t *testing.T) {
	r, _, now := testRecorder(t, knownImage)
	require.NoError(t, os.MkdirAll(filepath.Join(r.hostRoot, "usr/sbin"), 0o755))
	r.run(hostRun("/usr/sbin/gone"+procmaps.DeletedSuffix, 7, now.Add(-time.Hour)))
	r.mu.Lock()
	defer r.mu.Unlock()
	w := r.workloads[workloadID{kind: usage.KeyHost}]
	require.NotNil(t, w, "the removed file went unrecorded")
	rb := w.replaced[usage.Key("/usr/sbin/gone")]
	require.NotNil(t, rb)
	assert.Equal(t, []uint32{uint32(os.Getpid())}, rb.pids, "the replaced build of a removed file lost its process")
}

// TestFileQueueTimes checks that a file that waits keeps the first and the last
// times of its events, whatever their order, as a script joins at the time of its
// call.
func TestFileQueueTimes(t *testing.T) {
	start := time.Unix(1700000000, 0)
	_, file := hostRun("/usr/bin/tool", 1, start)
	for name, join := range map[string]func(q *fileQueue, f waitingFile){
		"merge": func(q *fileQueue, f waitingFile) { q.merge(&f.file, f.at, f.flags) },
		"add":   func(q *fileQueue, f waitingFile) { q.add(f) },
	} {
		q := newFileQueue(1)
		for _, after := range []time.Duration{time.Minute, 0, time.Hour, time.Second} {
			f := waitingFile{file: *file, view: fileView{hostUser: true, own: true}, at: start.Add(after)}
			if len(q.files) == 0 {
				q.add(f)
			} else {
				join(q, f)
			}
		}
		require.Len(t, q.files, 1, name)
		assert.Equal(t, start, q.files[0].at, name)
		assert.Equal(t, start.Add(time.Hour), q.files[0].last, name)
	}
}

// TestFileQueueBound checks that a queue takes files up to its size, tells that it
// is full from then on, and still adds the flags of an event to a file that waits.
func TestFileQueueBound(t *testing.T) {
	const size = 3
	q := newFileQueue(size)
	add := func(i int, flags uint8) (added, merged, full bool) {
		_, file := hostRun(fmt.Sprintf("/usr/lib/lib%d.so", i), uint64(i+1), time.Unix(1700000000, 0))
		merged, full = q.merge(file, time.Unix(1700000000, 0), 0)
		return q.add(waitingFile{file: *file, view: fileView{hostUser: true, own: true}, flags: flags}), merged, full
	}
	for i := range size + 1 {
		added, merged, full := add(i, 0)
		assert.Equal(t, i < size, added)
		assert.False(t, merged)
		assert.Equal(t, i == size, full)
	}
	added, merged, full := add(0, usage.FlagRoot)
	assert.True(t, added && merged && full)
	assert.Equal(t, usage.FlagRoot, q.files[0].flags)
	assert.Equal(t, size, q.len())
}
