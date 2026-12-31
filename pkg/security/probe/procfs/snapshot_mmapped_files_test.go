// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package procfs

import (
	"errors"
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
	"golang.org/x/sys/unix"

	"github.com/DataDog/datadog-agent/pkg/util/kernel"
)

// statGID is the group that the stats give the files under statsDescriptors, so
// that it differs from the owner.
const statGID = 4242

// statsDescriptors fails t on a stat that walks a path rather than take a
// descriptor, or that asks the file system for the attributes of the file rather
// than take those it caches.
func statsDescriptors(t *testing.T) {
	statx = func(dirfd int, path string, flags int, mask int, stx *unix.Statx_t) error {
		assert.Empty(t, path, "a stat walks the path of a mapping")
		assert.NotZero(t, flags&unix.AT_STATX_DONT_SYNC, "a stat asks the file system")
		err := unix.Statx(dirfd, path, flags, mask, stx)
		stx.Gid = statGID
		return err
	}
	t.Cleanup(func() { statx = unix.Statx })
}

// TestGetMmapedFilesLive checks that the mapping of a file at its path takes
// the metadata of the file through its link in map_files, its times included,
// even where the inode differs from that of the line, and that a mapping of
// another file made since at the same addresses gives zero metadata, even one of
// the same inode number, which a process picks on a FUSE mount of its own. The
// files are sockets, which open for a path alone, as an open for reading asks the
// file system.
func TestGetMmapedFilesLive(t *testing.T) {
	proc := t.TempDir()
	kernel.WithFakeProcFS(t, proc)
	dir := filepath.Join(proc, "42", "map_files")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	files := t.TempDir()
	var maps strings.Builder
	mapped := make(map[string]syscall.Stat_t)
	for i, m := range []struct {
		name, line string
		inodes     uint64 // added to the inode of the line
	}{
		{"lib.so", "lib.so", 0},
		{"layered.so", "layered.so", 1},
		{"raced.so", "elsewhere/raced.so", 0},
	} {
		p := filepath.Join(files, m.name)
		require.NoError(t, unix.Mknod(p, unix.S_IFSOCK|0o640, 0))
		require.NoError(t, os.Chtimes(p, time.Time{}, time.Unix(1, 0)))
		var st syscall.Stat_t
		require.NoError(t, syscall.Stat(p, &st))
		mapped[p] = st
		start := 0x400000 + i*0x1000
		require.NoError(t, os.Symlink(p, filepath.Join(dir, fmt.Sprintf("%x-%x", start, start+0x1000))))
		fmt.Fprintf(&maps, "%08x-%08x r-xp 00000000 fd:01 %d %s\n", start, start+0x1000, st.Ino+m.inodes, filepath.Join(files, m.line))
	}
	require.NoError(t, os.WriteFile(filepath.Join(proc, "42", "maps"), []byte(maps.String()), 0o644))

	statsDescriptors(t)
	descriptors, err := os.ReadDir("/proc/self/fd")
	require.NoError(t, err)
	got, err := GetMmapedFiles(42)
	require.NoError(t, err)
	left, err := os.ReadDir("/proc/self/fd")
	require.NoError(t, err)
	assert.Len(t, left, len(descriptors), "the stat of a mapping left its descriptor open")
	require.Len(t, got, 3)
	for _, f := range got[:2] {
		st := mapped[f.Path]
		assert.NotZero(t, f.Inode, f.Path)
		assert.Equal(t, st.Ino, f.Inode, f.Path)
		assert.Equal(t, st.Uid, f.UID, f.Path)
		assert.Equal(t, uint32(statGID), f.GID, f.Path)
		assert.Equal(t, uint16(st.Mode), f.Mode, f.Path)
		assert.Equal(t, uint64(st.Ctim.Nano()), f.CTime, f.Path)
		assert.Equal(t, uint64(st.Mtim.Nano()), f.MTime, f.Path)
	}
	assert.Equal(t, filepath.Join(files, "elsewhere/raced.so"), got[2].Path)
	assert.Zero(t, got[2].FileFields, "a mapping made since gave its file")
}

// TestGetMmapedFilesDeleted checks that a mapping that procfs names deleted
// takes the metadata of its file through its link in map_files, for a removed
// file and for a file named " (deleted)" alike, and zero metadata for a link
// that leads to another inode than that of the line, or to another path, as a
// mapping made since, and for a missing link.
func TestGetMmapedFilesDeleted(t *testing.T) {
	proc := t.TempDir()
	kernel.WithFakeProcFS(t, proc)
	f, err := os.Create(filepath.Join(t.TempDir(), "lib.so"))
	require.NoError(t, err)
	defer f.Close()
	if os.Geteuid() == 0 {
		if err := f.Chown(1000, 1000); !errors.Is(err, syscall.EINVAL) {
			require.NoError(t, err)
		}
	}
	var st syscall.Stat_t
	require.NoError(t, syscall.Fstat(int(f.Fd()), &st))
	var stx unix.Statx_t
	require.NoError(t, unix.Statx(int(f.Fd()), "", unix.AT_EMPTY_PATH, unix.STATX_MNT_ID, &stx))
	require.NoError(t, os.Remove(f.Name()))
	removed := fmt.Sprintf("/proc/self/fd/%d", f.Fd())
	named, layered := filepath.Join(t.TempDir(), "named (deleted)"), filepath.Join(t.TempDir(), "layered (deleted)")
	require.NoError(t, os.WriteFile(named, nil, 0o644))
	require.NoError(t, os.WriteFile(layered, nil, 0o644))
	var namedSt, layeredSt syscall.Stat_t
	require.NoError(t, syscall.Stat(named, &namedSt))
	require.NoError(t, syscall.Stat(layered, &layeredSt))

	dir := filepath.Join(proc, "42", "map_files")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	var maps strings.Builder
	for i, m := range []struct {
		link string
		ino  uint64
		line string
	}{
		{removed, st.Ino, f.Name() + " (deleted)"},
		{named, namedSt.Ino, named},
		{layered, layeredSt.Ino + 1, layered},
		{removed, st.Ino, "/opt/app/raced.so (deleted)"},
		{"", 77, "/opt/app/unlinked.so (deleted)"},
	} {
		start := 0x7f0000000000 + i*0x1000
		if m.link != "" {
			require.NoError(t, os.Symlink(m.link, filepath.Join(dir, fmt.Sprintf("%x-%x", start, start+0x1000))))
		}
		fmt.Fprintf(&maps, "%x-%x r-xp 00000000 fd:01 %d %s\n", start, start+0x1000, m.ino, m.line)
	}
	require.NoError(t, os.WriteFile(filepath.Join(proc, "42", "maps"), []byte(maps.String()), 0o644))

	statsDescriptors(t)
	files, err := GetMmapedFiles(42)
	require.NoError(t, err)
	require.Len(t, files, 5)
	assert.Equal(t, st.Ino, files[0].Inode)
	assert.Equal(t, st.Uid, files[0].UID)
	assert.Equal(t, uint16(st.Mode), files[0].Mode)
	assert.Zero(t, files[0].NLink, "the removed file kept a link")
	assert.Equal(t, unix.Major(uint64(st.Dev))<<20|unix.Minor(uint64(st.Dev)), files[0].Device, "the device in the encoding of the kernel")
	assert.Equal(t, uint32(stx.Mnt_id), files[0].MountID)
	assert.Equal(t, namedSt.Ino, files[1].Inode)
	assert.Equal(t, uint32(1), files[1].NLink, "the file named deleted lost its link")
	assert.Zero(t, files[2].FileFields, "a removed file whose inode differs from that of the line")
	assert.Zero(t, files[3].FileFields, "a removed file of another path than that of the line")
	assert.Zero(t, files[4].FileFields, "a mapping whose link is missing")
}

// TestGetMmapedFilesSelf checks the metadata of the executable of a live
// process through the links that the kernel gives in map_files, which take
// CAP_SYS_ADMIN to follow.
func TestGetMmapedFilesSelf(t *testing.T) {
	exe, err := os.Executable()
	require.NoError(t, err)
	var st syscall.Stat_t
	require.NoError(t, syscall.Stat(exe, &st))
	links, err := filepath.Glob("/proc/self/map_files/*")
	require.NoError(t, err)
	require.NotEmpty(t, links)
	if _, err := os.Stat(links[0]); errors.Is(err, os.ErrPermission) {
		t.Skip("following /proc/self/map_files takes CAP_SYS_ADMIN")
	}
	files, err := GetMmapedFiles(uint32(os.Getpid()))
	require.NoError(t, err)
	i := slices.IndexFunc(files, func(f MmapedFile) bool { return f.Path == exe })
	require.NotEqual(t, -1, i, "%s is missing from %v", exe, files)
	assert.Equal(t, st.Ino, files[i].Inode)
	assert.Equal(t, uint64(st.Ctim.Nano()), files[i].CTime)
	assert.Equal(t, uint64(st.Mtim.Nano()), files[i].MTime)
}

// TestKernelDevice checks the encoding of a device in the fields of an event,
// for majors and minors past 255 too.
func TestKernelDevice(t *testing.T) {
	for _, dev := range []uint64{unix.Mkdev(0, 45), unix.Mkdev(8, 1), unix.Mkdev(259, 300000), unix.Mkdev(4095, 1<<20-1)} {
		got := kernelDevice(unix.Major(dev), unix.Minor(dev))
		assert.Equal(t, dev, unix.Mkdev(got>>20, got&(1<<20-1)), "%d:%d", unix.Major(dev), unix.Minor(dev))
	}
}
