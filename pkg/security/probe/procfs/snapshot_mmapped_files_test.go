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
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/DataDog/datadog-agent/pkg/util/kernel"
)

func TestGetMmapedFilesTimes(t *testing.T) {
	exe, err := os.Executable()
	require.NoError(t, err)
	fi, err := os.Stat(exe)
	require.NoError(t, err)
	st := fi.Sys().(*syscall.Stat_t)

	files, err := GetMmapedFiles(uint32(os.Getpid()))
	require.NoError(t, err)
	i := slices.IndexFunc(files, func(f MmapedFile) bool { return f.Path == exe })
	require.NotEqual(t, -1, i, "%s is missing from %v", exe, files)
	assert.Equal(t, uint64(st.Ctim.Nano()), files[i].CTime)
	assert.Equal(t, uint64(st.Mtim.Nano()), files[i].MTime)
}

// TestGetMmapedFilesDeleted checks that a mapping that procfs names deleted
// takes the metadata of its file through its link in map_files, for a removed
// file and for a file named " (deleted)" alike, and zero metadata for a
// mapping whose link leads to another inode than that of the line, as a
// mapping made since gives, or for one whose link is missing.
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
	decoy := filepath.Join(t.TempDir(), "decoy (deleted)")
	require.NoError(t, os.WriteFile(decoy, nil, 0o644))
	var decoySt syscall.Stat_t
	require.NoError(t, syscall.Stat(decoy, &decoySt))
	dir := filepath.Join(proc, "42", "map_files")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.Symlink(fmt.Sprintf("/proc/self/fd/%d", f.Fd()), filepath.Join(dir, "400000-420000")))
	require.NoError(t, os.Symlink(decoy, filepath.Join(dir, "7f0000000000-7f0000001000")))
	require.NoError(t, os.Symlink(decoy, filepath.Join(dir, "7f0000002000-7f0000003000")))
	maps := fmt.Sprintf("00400000-00420000 r-xp 00000000 fd:01 %d /opt/app/lib.so (deleted)\n", st.Ino) +
		fmt.Sprintf("7f0000000000-7f0000001000 r-xp 00000000 fd:01 %d %s\n", decoySt.Ino, decoy) +
		fmt.Sprintf("7f0000002000-7f0000003000 r-xp 00000000 fd:01 %d /opt/app/raced.so (deleted)\n", decoySt.Ino+1) +
		"7f0000004000-7f0000005000 r-xp 00000000 fd:01 77 /opt/app/unlinked.so (deleted)\n"
	require.NoError(t, os.WriteFile(filepath.Join(proc, "42", "maps"), []byte(maps), 0o644))

	files, err := GetMmapedFiles(42)
	require.NoError(t, err)
	require.Len(t, files, 4)
	assert.Equal(t, st.Ino, files[0].Inode)
	assert.Equal(t, st.Uid, files[0].UID)
	assert.Equal(t, uint16(st.Mode), files[0].Mode)
	assert.Zero(t, files[0].NLink, "the removed file kept a link")
	assert.Equal(t, unix.Major(uint64(st.Dev))<<20|unix.Minor(uint64(st.Dev)), files[0].Device, "the device in the encoding of the kernel")
	assert.Equal(t, uint32(stx.Mnt_id), files[0].MountID)
	assert.Equal(t, decoySt.Ino, files[1].Inode)
	assert.Equal(t, uint32(1), files[1].NLink, "the file named deleted lost its link")
	assert.Zero(t, files[2].FileFields, "a link to another inode than that of the line")
	assert.Zero(t, files[3].FileFields, "a mapping whose link is missing")
}

// TestKernelDevice checks the encoding of a device in the fields of an event,
// for majors and minors past 255 too.
func TestKernelDevice(t *testing.T) {
	for _, dev := range []uint64{unix.Mkdev(0, 45), unix.Mkdev(8, 1), unix.Mkdev(259, 300000), unix.Mkdev(4095, 1<<20-1)} {
		got := kernelDevice(unix.Major(dev), unix.Minor(dev))
		assert.Equal(t, dev, unix.Mkdev(got>>20, got&(1<<20-1)), "%d:%d", unix.Major(dev), unix.Minor(dev))
	}
}
