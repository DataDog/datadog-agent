// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux

package utils

import (
	"io"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// TestReadProcessFileLimit_Socket checks that a file of another type than a
// regular one stays closed. The open of a socket would fail with ENXIO.
func TestReadProcessFileLimit_Socket(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer root.Close()
	require.NoError(t, syscall.Mknod(filepath.Join(dir, "socket"), syscall.S_IFSOCK|0644, 0))

	_, _, err = ReadProcessFileLimit(newMockProcess(1000, 1000), root, "socket", 1024)
	assert.ErrorContains(t, err, "is not a regular file")
}

// TestReadProcessFileLimit_Lease checks that a file whose lease another process
// may hold for long fails at once.
func TestReadProcessFileLimit_Lease(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer root.Close()
	holder, err := os.Create(filepath.Join(dir, "leased"))
	require.NoError(t, err)
	defer holder.Close()
	if _, err := unix.FcntlInt(holder.Fd(), unix.F_SETLEASE, unix.F_WRLCK); err != nil {
		t.Skipf("lease: %v", err)
	}

	_, _, err = ReadProcessFileLimit(newMockProcess(1000, 1000), root, "leased", 1024)
	assert.ErrorIs(t, err, unix.EAGAIN)
}

// TestReopen checks that a file that takes the path of a handle stays unread.
func TestReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(path, []byte("checked"), 0644))
	p, err := os.OpenFile(path, openHandle, 0)
	require.NoError(t, err)
	defer p.Close()
	require.NoError(t, os.WriteFile(path+".new", []byte("other"), 0644))
	require.NoError(t, os.Rename(path+".new", path))

	f, err := reopen(p)
	require.NoError(t, err)
	defer f.Close()
	content, err := io.ReadAll(f)
	require.NoError(t, err)
	assert.Equal(t, "checked", string(content))
}
