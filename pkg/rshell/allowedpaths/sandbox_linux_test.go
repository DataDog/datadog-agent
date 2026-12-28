// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux

package allowedpaths

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOpenRegularRejectsProcPortalsOutsideAllowedPaths(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "descriptor-target")
	require.NoError(t, err)
	defer file.Close()

	sb, _, err := New([]string{"/proc"})
	require.NoError(t, err)
	defer sb.Close()

	paths := []string{
		fmt.Sprintf("/proc/self/fd/%d", file.Fd()),
		"/proc/self/root/etc/passwd",
	}
	for _, path := range paths {
		handle, err := sb.OpenRegular(path, "/")
		assert.Nil(t, handle, path)
		assert.Error(t, err, path)
	}
}

func TestSandboxRejectsProcMagicLinksEvenWhenRootAllowed(t *testing.T) {
	tmp := t.TempDir()
	file, err := os.CreateTemp(tmp, "fd-target")
	require.NoError(t, err)
	defer file.Close()

	indirect := filepath.Join(tmp, "indirect-proc-root")
	require.NoError(t, os.Symlink("/proc/self/root", indirect))

	sb, _, err := New([]string{"/"})
	require.NoError(t, err)
	defer sb.Close()

	pid := os.Getpid()
	magicPaths := []string{
		"/proc/self/root",
		fmt.Sprintf("/proc/%d/root", pid),
		"/proc/self/root/etc",
		"/proc/self/cwd",
		"/proc/self/exe",
		fmt.Sprintf("/proc/self/fd/%d", file.Fd()),
		indirect,
	}

	for _, p := range magicPaths {
		_, err := sb.Stat(p, "/")
		require.Error(t, err, "Stat(%s)", p)
		assert.Contains(t, err.Error(), "path escapes from parent", "Stat(%s)", p)

		f, err := sb.Open(p, "/", os.O_RDONLY, 0)
		if f != nil {
			f.Close()
		}
		assert.Error(t, err, "Open(%s)", p)

		d, err := sb.OpenDir(p, "/")
		if d != nil {
			d.Close()
		}
		assert.Error(t, err, "OpenDir(%s)", p)

		assert.Error(t, sb.Access(p, "/", modeRead), "Access(%s)", p)
		assert.Error(t, sb.CheckPath(p, "/", PathRead), "CheckPath(%s)", p)

		_, err = sb.StatFS(p, "/")
		assert.Error(t, err, "StatFS(%s)", p)
	}

	// Lstat through a procfs magic link as an intermediate component must fail.
	_, err = sb.Lstat("/proc/self/root/etc", "/")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "path escapes from parent")

	// Non-following operations on the symlink itself and ordinary relative
	// procfs symlinks remain permitted.
	info, err := sb.Lstat("/proc/self/root", "/")
	require.NoError(t, err)
	assert.NotZero(t, info.Mode()&os.ModeSymlink)

	target, err := sb.Readlink("/proc/self/root", "/")
	require.NoError(t, err)
	assert.Equal(t, "/", target)

	_, err = sb.Stat("/proc/self/stat", "/")
	require.NoError(t, err)

	_, err = sb.Stat("/proc/mounts", "/")
	require.NoError(t, err)

	// OpenRegular must also reject proc portals when "/" is allowed.
	for _, p := range []string{"/proc/self/root/etc/passwd", fmt.Sprintf("/proc/self/fd/%d", file.Fd())} {
		h, oerr := sb.OpenRegular(p, "/")
		if h != nil {
			h.Close()
		}
		assert.Error(t, oerr, "OpenRegular(%s)", p)
	}

	// Ordinary non-procfs absolute symlinks remain traversable.
	ordinaryTarget := filepath.Join(tmp, "ordinary.txt")
	require.NoError(t, os.WriteFile(ordinaryTarget, []byte("ok"), 0o644))
	ordinaryLink := filepath.Join(tmp, "ordinary-link")
	require.NoError(t, os.Symlink(ordinaryTarget, ordinaryLink))
	_, err = sb.Stat(ordinaryLink, "/")
	require.NoError(t, err)
}

func TestIsProcFSMagicLinkAndRootClassification(t *testing.T) {
	tmp := t.TempDir()
	file, err := os.CreateTemp(tmp, "fd-target")
	require.NoError(t, err)
	defer file.Close()

	ordinaryTarget := filepath.Join(tmp, "ordinary.txt")
	require.NoError(t, os.WriteFile(ordinaryTarget, []byte("ok"), 0o644))
	ordinaryLink := filepath.Join(tmp, "ordinary-link")
	require.NoError(t, os.Symlink(ordinaryTarget, ordinaryLink))

	procAlias := filepath.Join(tmp, "proc-alias")
	require.NoError(t, os.Symlink("/proc", procAlias))

	indirectMagic := filepath.Join(tmp, "indirect-magic")
	require.NoError(t, os.Symlink("/proc/self/root", indirectMagic))

	pid := os.Getpid()

	// Root "/" exercises the cross-mount fsstat.IsProcFS path for /proc.
	rootSB, _, err := New([]string{"/"})
	require.NoError(t, err)
	defer rootSB.Close()
	require.Len(t, rootSB.roots, 1)
	assert.Equal(t, procFSNo, rootSB.roots[0].procFS)

	assert.True(t, rootSB.IsProcFSMagicLink("/proc/self/root", "/"))
	assert.True(t, rootSB.IsProcFSMagicLink(fmt.Sprintf("/proc/%d/cwd", pid), "/"))
	assert.True(t, rootSB.IsProcFSMagicLink("/proc/self/exe", "/"))
	assert.True(t, rootSB.IsProcFSMagicLink(fmt.Sprintf("/proc/self/fd/%d", file.Fd()), "/"))
	assert.True(t, rootSB.IsProcFSMagicLink(filepath.Join(procAlias, "self", "root"), "/"))

	assert.False(t, rootSB.IsProcFSMagicLink("/proc/self", "/"))
	assert.False(t, rootSB.IsProcFSMagicLink("/proc/self/stat", "/"))
	assert.False(t, rootSB.IsProcFSMagicLink(ordinaryLink, "/"))
	assert.False(t, rootSB.IsProcFSMagicLink(indirectMagic, "/"))

	// Root "/proc" exercises the procFSYes same-device fast path.
	procSB, _, err := New([]string{"/proc"})
	require.NoError(t, err)
	defer procSB.Close()
	require.Len(t, procSB.roots, 1)
	assert.Equal(t, procFSYes, procSB.roots[0].procFS)
	assert.True(t, procSB.IsProcFSMagicLink("/proc/self/root", "/proc"))
	assert.False(t, procSB.IsProcFSMagicLink("/proc/self", "/proc"))

	// Root tmp exercises the procFSNo same-device fast path.
	tmpSB, _, err := New([]string{tmp})
	require.NoError(t, err)
	defer tmpSB.Close()
	require.Len(t, tmpSB.roots, 1)
	assert.Equal(t, procFSNo, tmpSB.roots[0].procFS)
	assert.False(t, tmpSB.IsProcFSMagicLink(ordinaryLink, tmp))
	_, err = tmpSB.Stat(ordinaryLink, tmp)
	require.NoError(t, err)
}
