// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package path

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/DataDog/datadog-agent/pkg/security/resolvers/mount"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/util/kernel"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTrimMountRoot(t *testing.T) {
	assert.Equal(t, "/foo/bar", trimMountRoot("/foo/bar", "/"))
	assert.Equal(t, "/foo/bar", trimMountRoot("/foo/bar", ""))
	assert.Equal(t, "/bar", trimMountRoot("/foo/bar", "/foo"))
	assert.Equal(t, "/", trimMountRoot("/foo", "/foo"))
	assert.Equal(t, "/foobar", trimMountRoot("/foobar", "/foo"))
	assert.Equal(t, "/bar", trimMountRoot("/foo/bar", "/foo//deleted"))
	assert.Equal(t, "/", trimMountRoot("/foo", "/foo//deleted"))
}

func TestIsStaleMount(t *testing.T) {
	mr, err := mount.NewResolver(nil, nil, mount.ResolverOpts{})
	require.NoError(t, err)

	require.NoError(t, mr.Insert(model.Mount{
		MountID:       76,
		MountPointStr: "/etc/passwd",
		Path:          "/etc/passwd",
		RootStr:       "/etc/passwd",
		Device:        (259 << 20) | 1,
		FSType:        "ext4",
		Origin:        model.MountOriginProcfs,
	}))
	require.NoError(t, mr.Insert(model.Mount{
		MountID:       77,
		MountPointStr: "/mnt/data",
		Path:          "/mnt/data",
		RootStr:       "/",
		Device:        (259 << 20) | 1,
		FSType:        "ext4",
		Origin:        model.MountOriginProcfs,
	}))
	require.NoError(t, mr.Insert(model.Mount{
		MountID:       78,
		MountPointStr: "/",
		Path:          "/",
		RootStr:       "/subpath",
		Device:        45,
		FSType:        "overlay",
		Origin:        model.MountOriginProcfs,
	}))
	require.NoError(t, mr.Insert(model.Mount{
		MountID:       79,
		MountPointStr: "/sys/fs/cgroup",
		Path:          "/sys/fs/cgroup",
		RootStr:       "/..",
		FSType:        "cgroup2",
		Origin:        model.MountOriginListmount,
	}))
	require.NoError(t, mr.Insert(model.Mount{
		MountID:       80,
		MountPointStr: "/var/lib/kubelet",
		Path:          "/var/lib/kubelet",
		RootStr:       "/@/var/lib/kubelet",
		Device:        53,
		FSType:        "btrfs",
		Origin:        model.MountOriginListmount,
	}))
	require.NoError(t, mr.Insert(model.Mount{
		MountID:       81,
		MountPointStr: "/run/netns/cni-1",
		Path:          "/run/netns/cni-1",
		RootStr:       "net:[4026532200]",
		FSType:        "nsfs",
		Origin:        model.MountOriginListmount,
	}))
	require.NoError(t, mr.Insert(model.Mount{
		MountID:       82,
		MountPointStr: "/mnt/unlinked",
		Path:          "/mnt/unlinked",
		RootStr:       "/dir//deleted",
		FSType:        "ext4",
		Origin:        model.MountOriginProcfs,
	}))

	r := NewResolver(nil, mr)

	assert.Equal(t, mount.StaleMountReasonRootMismatch, r.staleMountReason(&model.FileFields{PathKey: model.PathKey{MountID: 76}}, 0, "/opt/datadog-agent/run/registry.json.tmp1436701283", "/etc/passwd"))
	assert.True(t, r.isStaleMount(&model.FileFields{PathKey: model.PathKey{MountID: 76}}, 0, "/opt/datadog-agent/run/registry.json.tmp1436701283", "/etc/passwd"))
	assert.False(t, r.isStaleMount(&model.FileFields{PathKey: model.PathKey{MountID: 76}}, 0, "/etc/passwd", "/etc/passwd"))

	assert.Equal(t, mount.StaleMountReasonDeviceMismatch, r.staleMountReason(&model.FileFields{PathKey: model.PathKey{MountID: 77}, Device: 99}, 0, "/app/config.yaml", "/"))
	assert.False(t, r.isStaleMount(&model.FileFields{PathKey: model.PathKey{MountID: 77}, Device: (259 << 20) | 1}, 0, "/app/config.yaml", "/"))

	assert.Equal(t, mount.StaleMountReasonUpperLayerMismatch, r.staleMountReason(&model.FileFields{PathKey: model.PathKey{MountID: 77}, Flags: model.UpperLayer}, 0, "/app/config.yaml", "/"))
	assert.False(t, r.isStaleMount(&model.FileFields{PathKey: model.PathKey{MountID: 78}, Flags: model.UpperLayer, Device: 999}, 0, "/subpath/app/config.yaml", "/subpath"))
	assert.Equal(t, mount.StaleMountReasonRootMismatch, r.staleMountReason(&model.FileFields{PathKey: model.PathKey{MountID: 78}, Flags: model.UpperLayer, Device: 999}, 0, "/other/config.yaml", "/subpath"))

	assert.Empty(t, r.staleMountReason(&model.FileFields{PathKey: model.PathKey{MountID: 79}}, 0, "/kubepods.slice/pod/cgroup.procs", "/.."))
	assert.Empty(t, r.staleMountReason(&model.FileFields{PathKey: model.PathKey{MountID: 80}, Device: 30}, 0, "/var/lib/kubelet/pods/foo", "/@/var/lib/kubelet"))
	assert.Empty(t, r.staleMountReason(&model.FileFields{PathKey: model.PathKey{MountID: 81}}, 0, "/", "net:[4026532200]"))
	assert.Empty(t, r.staleMountReason(&model.FileFields{PathKey: model.PathKey{MountID: 82}}, 0, "/dir/file.txt", "/dir//deleted"))

	assert.Equal(t, int64(0), mr.StaleEvictions(mount.StaleMountReasonRootMismatch))
	assert.Equal(t, int64(0), mr.StaleEvictions(mount.StaleMountReasonUpperLayerMismatch))
	assert.Equal(t, int64(0), mr.StaleEvictions(mount.StaleMountReasonDeviceMismatch))
	mr.RecordStaleEviction(mount.StaleMountReasonRootMismatch)
	mr.RecordStaleEviction(mount.StaleMountReasonUpperLayerMismatch)
	mr.RecordStaleEviction(mount.StaleMountReasonDeviceMismatch)
	assert.Equal(t, int64(1), mr.StaleEvictions(mount.StaleMountReasonRootMismatch))
	assert.Equal(t, int64(1), mr.StaleEvictions(mount.StaleMountReasonUpperLayerMismatch))
	assert.Equal(t, int64(1), mr.StaleEvictions(mount.StaleMountReasonDeviceMismatch))
}

func TestResolveFullFilePathNoThrashingAndStaleHealing(t *testing.T) {
	const (
		hostNs  = uint32(4026531840)
		livePid = uint32(301)
		deadPid = uint32(99999)
	)

	fakeProc := t.TempDir()
	origProcFSRoot := kernel.ProcFSRoot
	kernel.ProcFSRoot = func() string { return fakeProc }
	t.Cleanup(func() {
		kernel.ProcFSRoot = origProcFSRoot
	})

	pidDir := filepath.Join(fakeProc, strconv.FormatUint(uint64(livePid), 10))
	require.NoError(t, os.MkdirAll(filepath.Join(pidDir, "ns"), 0o755))
	require.NoError(t, os.Symlink(fmt.Sprintf("mnt:[%d]", hostNs), filepath.Join(pidDir, "ns", "mnt")))
	miPath := filepath.Join(pidDir, "mountinfo")
	require.NoError(t, os.WriteFile(miPath, []byte(
		"1 0 259:1 / / rw,relatime - ext4 /dev/nvme0n1p1 rw\n"+
			"50 1 259:1 /bind /mnt/bind rw,relatime - ext4 /dev/nvme0n1p1 rw\n"+
			"76 1 0:60 / /tmp/recycled rw,relatime - tmpfs tmpfs rw\n",
	), 0o644))

	mr, err := mount.NewResolver(nil, nil, mount.ResolverOpts{UseProcFS: true})
	require.NoError(t, err)

	require.NoError(t, mr.Insert(model.Mount{
		MountID:        1,
		NamespaceInode: hostNs,
		Device:         (259 << 20) | 1,
		FSType:         "ext4",
		MountPointStr:  "/",
		Path:           "/",
		RootStr:        "/",
		Origin:         model.MountOriginProcfs,
	}))
	require.NoError(t, mr.Insert(model.Mount{
		MountID:        35,
		ParentPathKey:  model.PathKey{MountID: 1},
		NamespaceInode: hostNs,
		FSType:         "cgroup2",
		MountPointStr:  "/sys/fs/cgroup",
		Path:           "/sys/fs/cgroup",
		RootStr:        "/..",
		Origin:         model.MountOriginListmount,
	}))
	require.NoError(t, mr.Insert(model.Mount{
		MountID:        50,
		ParentPathKey:  model.PathKey{MountID: 1},
		NamespaceInode: hostNs,
		Device:         (259 << 20) | 1,
		FSType:         "ext4",
		MountPointStr:  "/mnt/bind",
		Path:           "/mnt/bind",
		RootStr:        "/bind",
		Origin:         model.MountOriginProcfs,
	}))
	require.NoError(t, mr.Insert(model.Mount{
		MountID:        76,
		ParentPathKey:  model.PathKey{MountID: 1},
		NamespaceInode: hostNs,
		Device:         (259 << 20) | 1,
		FSType:         "ext4",
		MountPointStr:  "/etc/passwd",
		Path:           "/etc/passwd",
		RootStr:        "/etc/passwd",
		Origin:         model.MountOriginProcfs,
	}))

	r := NewResolver(nil, mr)

	fullPath, mountPath, _, _, err := r.resolveFullFilePathWithDentry(
		"/kubepods.slice/pod/cgroup.procs",
		&model.FileFields{PathKey: model.PathKey{MountID: 35}},
		&model.PIDContext{Pid: deadPid},
	)
	require.NoError(t, err)
	assert.Equal(t, "/sys/fs/cgroup/kubepods.slice/pod/cgroup.procs", fullPath)
	assert.Equal(t, "/sys/fs/cgroup", mountPath)

	_, _, _, _, err = r.resolveFullFilePathWithDentry(
		"/opt/datadog-agent/run/registry.json",
		&model.FileFields{PathKey: model.PathKey{MountID: 76}},
		&model.PIDContext{Pid: deadPid},
	)
	require.Error(t, err)

	fullPath, mountPath, _, _, err = r.resolveFullFilePathWithDentry(
		"/opt/datadog-agent/run/registry.json",
		&model.FileFields{PathKey: model.PathKey{MountID: 76}, Device: 60},
		&model.PIDContext{Pid: livePid},
	)
	require.NoError(t, err)
	assert.Equal(t, "/tmp/recycled/opt/datadog-agent/run/registry.json", fullPath)
	assert.Equal(t, "/tmp/recycled", mountPath)

	_, _, _, _, err = r.resolveFullFilePathWithDentry(
		"/unexpected/file.txt",
		&model.FileFields{PathKey: model.PathKey{MountID: 50}, Device: (259 << 20) | 1},
		&model.PIDContext{Pid: livePid},
	)
	require.Error(t, err)
	assert.Equal(t, int64(0), mr.StaleEvictions(mount.StaleMountReasonRootMismatch))

	require.NoError(t, os.Remove(miPath))
	fullPath, mountPath, _, _, err = r.resolveFullFilePathWithDentry(
		"/bind/ok.txt",
		&model.FileFields{PathKey: model.PathKey{MountID: 50}, Device: (259 << 20) | 1},
		&model.PIDContext{Pid: livePid},
	)
	require.NoError(t, err)
	assert.Equal(t, "/mnt/bind/ok.txt", fullPath)
	assert.Equal(t, "/mnt/bind", mountPath)

	_, _, _, _, err = r.resolveFullFilePathWithDentry(
		"/unexpected/file.txt",
		&model.FileFields{PathKey: model.PathKey{MountID: 50}, Device: (259 << 20) | 1},
		&model.PIDContext{Pid: livePid},
	)
	require.Error(t, err)
	assert.Equal(t, int64(0), mr.StaleEvictions(mount.StaleMountReasonRootMismatch))

	require.NoError(t, mr.Insert(model.Mount{
		MountID:        52,
		MountIDUnique:  5200,
		ParentPathKey:  model.PathKey{MountID: 1},
		NamespaceInode: hostNs,
		Device:         (259 << 20) | 1,
		FSType:         "ext4",
		MountPointStr:  "/mnt/renamed",
		Path:           "/mnt/renamed",
		RootStr:        "/old_src",
		Origin:         model.MountOriginEvent,
	}))
	require.NoError(t, os.WriteFile(miPath, []byte(
		"1 0 259:1 / / rw,relatime - ext4 /dev/nvme0n1p1 rw\n"+
			"50 1 259:1 /bind /mnt/bind rw,relatime - ext4 /dev/nvme0n1p1 rw\n"+
			"52 1 259:1 /new_src /mnt/renamed rw,relatime - ext4 /dev/nvme0n1p1 rw\n",
	), 0o644))
	fullPath, mountPath, _, _, err = r.resolveFullFilePathWithDentry(
		"/new_src/file.txt",
		&model.FileFields{PathKey: model.PathKey{MountID: 52}, Device: (259 << 20) | 1},
		&model.PIDContext{Pid: livePid},
	)
	require.NoError(t, err)
	assert.Equal(t, "/mnt/renamed/file.txt", fullPath)
	assert.Equal(t, "/mnt/renamed", mountPath)
}
