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

func TestResolveFullFilePathRecycledMountID(t *testing.T) {
	const (
		recycledID = uint32(2471)
		staleNs    = uint32(4026532500)
		livePid    = uint32(4242)
		deadPid    = uint32(4343)
	)
	dev := func(major, minor uint32) uint32 { return major<<20 | minor }

	newResolver := func(t *testing.T) (*Resolver, *mount.Resolver, string) {
		fakeProc := t.TempDir()
		origProcFSRoot := kernel.ProcFSRoot
		kernel.ProcFSRoot = func() string { return fakeProc }
		t.Cleanup(func() {
			kernel.ProcFSRoot = origProcFSRoot
		})

		mr, err := mount.NewResolver(nil, nil, mount.ResolverOpts{UseProcFS: true})
		require.NoError(t, err)
		require.NoError(t, mr.Insert(model.Mount{
			MountID:        2400,
			NamespaceInode: staleNs,
			Device:         dev(0, 400),
			FSType:         "overlay",
			MountPointStr:  "/",
			Path:           "/",
			RootStr:        "/",
			Origin:         model.MountOriginProcfs,
		}))
		// the cache missed the release of this tmpfs, whose ID the kernel then gave to a mount
		// of another namespace that the cache never saw being created
		require.NoError(t, mr.Insert(model.Mount{
			MountID:        recycledID,
			ParentPathKey:  model.PathKey{MountID: 2400},
			NamespaceInode: staleNs,
			Device:         dev(0, 412),
			FSType:         "tmpfs",
			MountPointStr:  "/data/credentials",
			Path:           "/data/credentials",
			RootStr:        "/",
			Origin:         model.MountOriginProcfs,
		}))
		return NewResolver(nil, mr), mr, fakeProc
	}

	for _, tc := range []struct {
		name       string
		ns         uint32
		mountinfo  string
		dentryPath string
		device     uint32
		wantPath   string
		wantMount  string
	}{
		{
			name: "sysfs",
			ns:   4026532600,
			mountinfo: "2460 2459 0:520 / / rw,relatime - overlay overlay rw,lowerdir=/l,upperdir=/u,workdir=/w\n" +
				"2471 2460 0:22 / /sys ro,nosuid,nodev,noexec,relatime - sysfs sysfs ro\n",
			dentryPath: "/devices/system/cpu/possible",
			device:     dev(0, 22),
			wantPath:   "/sys/devices/system/cpu/possible",
			wantMount:  "/sys",
		},
		{
			name: "kubelet file bind mount",
			ns:   4026532601,
			mountinfo: "2460 2459 0:521 / / rw,relatime - overlay overlay rw,lowerdir=/l,upperdir=/u,workdir=/w\n" +
				"2471 2460 259:1 /var-lib-kubelet/pods/0d6f/etc-hosts /etc/hosts rw,relatime - ext4 /dev/nvme1n1 rw\n",
			dentryPath: "/var-lib-kubelet/pods/0d6f/etc-hosts",
			device:     dev(259, 1),
			wantPath:   "/etc/hosts",
			wantMount:  "/etc/hosts",
		},
		{
			name: "procfs",
			ns:   4026532602,
			mountinfo: "2460 2459 0:522 / / rw,relatime - overlay overlay rw,lowerdir=/l,upperdir=/u,workdir=/w\n" +
				"2471 2460 0:610 / /proc rw,nosuid,nodev,noexec,relatime - proc proc rw\n",
			dentryPath: "/1/setgroups",
			device:     dev(0, 610),
			wantPath:   "/proc/1/setgroups",
			wantMount:  "/proc",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, mr, fakeProc := newResolver(t)
			pidDir := filepath.Join(fakeProc, strconv.FormatUint(uint64(livePid), 10))
			require.NoError(t, os.MkdirAll(filepath.Join(pidDir, "ns"), 0o755))
			require.NoError(t, os.Symlink(fmt.Sprintf("mnt:[%d]", tc.ns), filepath.Join(pidDir, "ns", "mnt")))
			require.NoError(t, os.WriteFile(filepath.Join(pidDir, "mountinfo"), []byte(tc.mountinfo), 0o644))

			fullPath, mountPath, _, _, err := r.resolveFullFilePathWithDentry(
				tc.dentryPath,
				&model.FileFields{PathKey: model.PathKey{MountID: recycledID}, Device: tc.device},
				&model.PIDContext{Pid: livePid},
			)
			require.NoError(t, err)
			assert.Equal(t, tc.wantPath, fullPath)
			assert.Equal(t, tc.wantMount, mountPath)
			assert.Equal(t, int64(1), mr.StaleEvictions(mount.StaleMountReasonDeviceMismatch))

			mnt, _, _, err := mr.ResolveMount(recycledID, livePid)
			require.NoError(t, err)
			assert.NotEqual(t, "tmpfs", mnt.FSType)
		})

		t.Run(tc.name+", process exited", func(t *testing.T) {
			r, _, _ := newResolver(t)

			fullPath, mountPath, _, _, err := r.resolveFullFilePathWithDentry(
				tc.dentryPath,
				&model.FileFields{PathKey: model.PathKey{MountID: recycledID}, Device: tc.device},
				&model.PIDContext{Pid: deadPid},
			)
			require.Error(t, err)
			assert.Equal(t, tc.dentryPath, fullPath)
			assert.Empty(t, mountPath)
		})
	}

	t.Run("file on the tmpfs", func(t *testing.T) {
		r, mr, _ := newResolver(t)

		fullPath, mountPath, _, _, err := r.resolveFullFilePathWithDentry(
			"/token",
			&model.FileFields{PathKey: model.PathKey{MountID: recycledID}, Device: dev(0, 412)},
			&model.PIDContext{Pid: livePid},
		)
		require.NoError(t, err)
		assert.Equal(t, "/data/credentials/token", fullPath)
		assert.Equal(t, "/data/credentials", mountPath)
		assert.Equal(t, int64(0), mr.StaleEvictions(mount.StaleMountReasonDeviceMismatch))
	})
}
