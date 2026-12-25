// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && cgo

package collectorv2

import (
	"database/sql"
	"encoding/binary"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	rpmdb "github.com/knqyf263/go-rpmdb/pkg"
	_ "github.com/mattn/go-sqlite3" // the driver that writes the databases of the tests
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCopyRpmdbRefuses checks that copyRpmdb refuses at once a database that is
// a FIFO or larger than maxRpmdbSize, removing its temporary directory.
func TestCopyRpmdbRefuses(t *testing.T) {
	for _, tc := range []struct {
		name  string
		plant func(path string) error
		want  error
	}{
		{"fifo", func(path string) error { return syscall.Mkfifo(path, 0o644) }, errNotRegular},
		{"sparse", func(path string) error {
			if err := os.WriteFile(path, nil, 0o644); err != nil {
				return err
			}
			return os.Truncate(path, maxRpmdbSize+1)
		}, errFileSize},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tmp := t.TempDir()
			t.Setenv("TMPDIR", tmp)
			dir := t.TempDir()
			path := filepath.Join(dir, "rpmdb.sqlite")
			require.NoError(t, tc.plant(path))
			t.Cleanup(func() {
				if w, err := os.OpenFile(path, os.O_RDWR, 0); err == nil {
					w.Close()
				}
			})
			root, err := os.OpenRoot(dir)
			require.NoError(t, err)
			t.Cleanup(func() { root.Close() })

			done := make(chan error, 1)
			go func() {
				_, _, err := copyRpmdb(root, "rpmdb.sqlite")
				done <- err
			}()
			select {
			case err := <-done:
				assert.ErrorIs(t, err, tc.want)
			case <-time.After(5 * time.Second):
				t.Fatalf("copyRpmdb waits on the %s", tc.name)
			}
			left, err := os.ReadDir(tmp)
			require.NoError(t, err)
			assert.Empty(t, left, "copyRpmdb left its temporary directory")
		})
	}
}

// TestCopyToReadsSize checks that copyTo copies the size of the file at its
// open, whatever a writer appends after.
func TestCopyToReadsSize(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "rpmdb.sqlite")
	require.NoError(t, os.WriteFile(path, []byte("abc"), 0o644))
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer root.Close()
	f, err := openRegular(root, "rpmdb.sqlite", maxRpmdbSize)
	require.NoError(t, err)
	defer f.Close()
	w, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	require.NoError(t, err)
	_, err = w.WriteString("def")
	w.Close()
	require.NoError(t, err)

	dst := filepath.Join(t.TempDir(), "copy")
	require.NoError(t, copyTo(f, "rpmdb.sqlite", dst))
	data, err := os.ReadFile(dst)
	require.NoError(t, err)
	assert.Equal(t, "abc", string(data))
}

// TestRPMListPackagesRemovesCopy checks that a scan removes its copy of the rpm
// database.
func TestRPMListPackagesRemovesCopy(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	dir := t.TempDir()
	path := filepath.Join(dir, "var/lib/rpm/rpmdb.sqlite")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	db, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	_, err = db.Exec("CREATE TABLE Packages (hnum INTEGER PRIMARY KEY, blob BLOB)")
	require.NoError(t, err)
	require.NoError(t, db.Close())
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer root.Close()

	_, err = (&rpmScanner{}).ListPackages(t.Context(), root)
	require.NoError(t, err)
	left, err := os.ReadDir(tmp)
	require.NoError(t, err)
	assert.Empty(t, left, "the scan left its copy of the rpm database")
}

// TestRPMListPackagesMalformed checks that a malformed rpm database fails the
// scan.
func TestRPMListPackagesMalformed(t *testing.T) {
	// A Berkeley DB of one hash page, whose entries end past the page.
	data := make([]byte, 1024)
	binary.LittleEndian.PutUint32(data[12:], 0x061561) // magic number
	binary.LittleEndian.PutUint32(data[20:], 512)      // page size
	data[25] = 8                                       // metadata page
	binary.LittleEndian.PutUint32(data[32:], 1)        // last page
	binary.LittleEndian.PutUint16(data[512+20:], 244)  // entries
	data[512+25] = 13                                  // hash page
	dir := t.TempDir()
	path := filepath.Join(dir, "var/lib/rpm/Packages")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, data, 0o644))
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer root.Close()

	pkgs, err := (&rpmScanner{}).ListPackages(t.Context(), root)
	assert.ErrorContains(t, err, "failed to list packages")
	assert.Empty(t, pkgs)
}

// TestRemoveRpmdbCopy checks that removeRpmdbCopy frees the blocks of a copy
// that another descriptor holds open.
func TestRemoveRpmdbCopy(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "rpmdb-copy")
	require.NoError(t, os.Mkdir(dir, 0o755))
	path := filepath.Join(dir, "rpmdb.sqlite")
	require.NoError(t, os.WriteFile(path, []byte("SQLite format 3"), 0o644))
	held, err := os.Open(path)
	require.NoError(t, err)
	defer held.Close()

	removeRpmdbCopy(dir)
	_, err = os.Stat(dir)
	assert.ErrorIs(t, err, fs.ErrNotExist)
	info, err := held.Stat()
	require.NoError(t, err)
	assert.Zero(t, info.Size(), "the held copy keeps its data")
}

func TestIndexedRPMFilesSizes(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) {
		name = filepath.Join(dir, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(name), 0o755))
		require.NoError(t, os.WriteFile(name, []byte(content), 0o755))
	}
	write("top", "12345")
	write("usr/bin/kept", "12345")
	write("usr/bin/12345", "12345")
	write("usr/bin/copied", "copied over at build time")
	require.NoError(t, os.Mkdir(filepath.Join(dir, "usr/bin/dir"), 0o755))
	require.NoError(t, os.Symlink("12345", filepath.Join(dir, "usr/bin/link")))
	require.NoError(t, os.Symlink("/usr", filepath.Join(dir, "opt")))
	write("usr/lib/big", "")
	require.NoError(t, os.Truncate(filepath.Join(dir, "usr/lib/big"), 3_000_000_000))

	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer root.Close()

	const reg = syscall.S_IFREG | 0o755
	installed := []rpmdb.FileInfo{
		{Path: "/top", Mode: reg, Size: 5},
		{Path: "/usr/bin/copied", Mode: reg, Size: 5},
		{Path: "/usr/bin/deleted", Mode: reg, Size: 5},
		{Path: "/usr/bin/dir", Mode: reg, Size: 5},
		{Path: "/usr/bin/kept", Mode: reg, Size: 5},
		{Path: "/usr/bin/link", Mode: reg, Size: 5},
		{Path: "/usr/lib/big", Mode: reg, Size: -1294967296}, // 3e9 in rpm's int32
		{Path: "/usr/share/doc/tool/README", Mode: reg, Size: 5, Flags: rpmdb.FileFlags(rpmdb.RPMFILE_DOC)},
		{Path: "/usr/share/gone/file", Mode: reg, Size: 5},
		{Path: "/opt/tool", Mode: reg, Size: 5},
	}

	assert.Equal(t, []string{"/top", "/usr/bin/kept", "/usr/lib/big", "/usr/share/doc/tool/README", "/opt/tool"}, indexedRPMFiles(root, installed, true))
	assert.Len(t, indexedRPMFiles(root, installed, false), len(installed))
}

// TestIndexedRPMFilesRelativePaths checks that the files a malformed header lists
// without a leading slash stay in the index unchecked.
func TestIndexedRPMFilesRelativePaths(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	require.NoError(t, err)
	defer root.Close()

	installed := []rpmdb.FileInfo{
		{Path: "tool", Mode: syscall.S_IFREG | 0o755, Size: 5},
		{Path: "usr/bin/tool", Mode: syscall.S_IFREG | 0o755, Size: 5},
	}
	assert.Equal(t, []string{"tool", "usr/bin/tool"}, indexedRPMFiles(root, installed, true))
}

func TestPrelinked(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer root.Close()

	assert.False(t, prelinked(root))
	require.NoError(t, os.Mkdir(filepath.Join(dir, "etc"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "etc/prelink.cache"), nil, 0o644))
	assert.True(t, prelinked(root))
}
