// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && cgo

package collectorv2

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	rpmdb "github.com/knqyf263/go-rpmdb/pkg"
	_ "github.com/mattn/go-sqlite3" // the driver that writes the databases of the tests
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	sbomtypes "github.com/DataDog/datadog-agent/pkg/security/resolvers/sbom/types"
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
				_, _, err := copyRpmdb(t.Context(), root, "rpmdb.sqlite")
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
		{Path: "/usr/lib/tool/README", Mode: reg, Size: 5, Flags: rpmdb.FileFlags(rpmdb.RPMFILE_DOC)},
		{Path: "/usr/lib/gone", Mode: syscall.S_IFLNK | 0o777, Size: 5},
		{Path: "/usr/share/gone", Mode: syscall.S_IFDIR | 0o755, Size: 5},
		{Path: "/usr/share/gone/file", Mode: reg, Size: 5},
		{Path: "/opt/tool", Mode: reg, Size: 5},
	}

	want := []string{"/top", "/usr/bin/kept", "/usr/lib/big", "/usr/lib/tool/README", "/usr/lib/gone", "/usr/share/gone", "/opt/tool"}
	assert.Equal(t, want, indexed(t, root, rpmPackage(installed), true))
	assert.Len(t, indexed(t, root, rpmPackage(installed), false), len(installed))

	pkg := rpmPackage(installed)
	pkg.FileSizes = nil
	assert.Len(t, indexed(t, root, pkg, true), len(installed), "the sizes of files of 4 GiB or more")

	// A malformed header may hold fewer sizes, modes and flags than files. The
	// first file has the size its package gives.
	pkg = rpmPackage(installed)
	pkg.FileSizes = pkg.FileSizes[:1]
	assert.Len(t, indexed(t, root, pkg, true), len(installed), "one size")
	pkg = rpmPackage(installed)
	pkg.FileModes = pkg.FileModes[:1]
	assert.Len(t, indexed(t, root, pkg, true), len(installed), "one mode")
	pkg = rpmPackage(installed)
	pkg.FileFlags = pkg.FileFlags[:1]
	assert.Len(t, indexed(t, root, pkg, true), len(want)-1, "one flag")
}

// indexed returns the files of pkg that indexedRPMFiles keeps.
func indexed(t *testing.T, root *os.Root, pkg *rpmdb.PackageInfo, sized bool) []string {
	t.Helper()
	files, err := indexedRPMFiles(t.Context(), root, pkg, sized, newBudget())
	require.NoError(t, err)
	return files
}

// rpmPackage returns the package that lists files, each in a directory of its
// own.
func rpmPackage(files []rpmdb.FileInfo) *rpmdb.PackageInfo {
	var pkg rpmdb.PackageInfo
	for i, file := range files {
		dir, base := path.Split(file.Path)
		pkg.DirNames = append(pkg.DirNames, dir)
		pkg.DirIndexes = append(pkg.DirIndexes, int32(i))
		pkg.BaseNames = append(pkg.BaseNames, base)
		pkg.FileModes = append(pkg.FileModes, file.Mode)
		pkg.FileSizes = append(pkg.FileSizes, file.Size)
		pkg.FileFlags = append(pkg.FileFlags, int32(file.Flags))
	}
	return &pkg
}

// TestIndexedRPMFilesMalformed checks that the directory indexes of a malformed
// header give an error.
func TestIndexedRPMFilesMalformed(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	require.NoError(t, err)
	defer root.Close()

	names := []string{"a", "b"}
	for _, tc := range []struct {
		name string
		pkg  rpmdb.PackageInfo
		want string
	}{
		{name: "negative", pkg: rpmdb.PackageInfo{BaseNames: names, DirNames: []string{"/"}, DirIndexes: []int32{0, -1}}, want: "directory index -1"},
		{name: "past the directories", pkg: rpmdb.PackageInfo{BaseNames: names, DirNames: []string{"/"}, DirIndexes: []int32{0, 1}}, want: "directory index 1"},
		{name: "one index", pkg: rpmdb.PackageInfo{BaseNames: names, DirNames: []string{"/"}, DirIndexes: []int32{0}}, want: "1 directory indexes"},
		{name: "three indexes", pkg: rpmdb.PackageInfo{BaseNames: names, DirNames: []string{"/"}, DirIndexes: []int32{0, 0, 0}}, want: "3 directory indexes"},
		{name: "three directories", pkg: rpmdb.PackageInfo{BaseNames: names, DirNames: []string{"/", "/a/", "/b/"}, DirIndexes: []int32{0, 1}}, want: "3 directories"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := indexedRPMFiles(t.Context(), root, &tc.pkg, false, newBudget())
			assert.ErrorContains(t, err, tc.want)
		})
	}

	for _, pkg := range []rpmdb.PackageInfo{
		{},
		{BaseNames: names},
		{BaseNames: names, DirNames: []string{"/"}},
		{BaseNames: names, DirIndexes: []int32{0, 0}},
		{DirNames: []string{"/"}, DirIndexes: []int32{0}},
	} {
		assert.Empty(t, indexed(t, root, &pkg, false))
	}
}

// rpmHeader returns the header of pkg as an rpm database stores it.
func rpmHeader(t *testing.T, pkg *rpmdb.PackageInfo) []byte {
	t.Helper()
	var index, data, h bytes.Buffer
	write := func(b *bytes.Buffer, v any) { require.NoError(t, binary.Write(b, binary.BigEndian, v)) }
	add := func(tag, typ int32, count int, v any) {
		write(&index, []int32{tag, typ, int32(data.Len()), int32(count)})
		write(&data, v)
	}
	list := func(s ...string) []byte { return []byte(strings.Join(s, "\x00") + "\x00") }
	files := len(pkg.BaseNames)
	add(rpmdb.RPMTAG_FILESIZES, rpmdb.RPM_INT32_TYPE, files, pkg.FileSizes)
	add(rpmdb.RPMTAG_DIRINDEXES, rpmdb.RPM_INT32_TYPE, files, pkg.DirIndexes)
	add(rpmdb.RPMTAG_FILEMODES, rpmdb.RPM_INT16_TYPE, files, pkg.FileModes)
	add(rpmdb.RPMTAG_NAME, rpmdb.RPM_STRING_TYPE, 1, list(pkg.Name))
	add(rpmdb.RPMTAG_VERSION, rpmdb.RPM_STRING_TYPE, 1, list(pkg.Version))
	add(rpmdb.RPMTAG_RELEASE, rpmdb.RPM_STRING_TYPE, 1, list(pkg.Release))
	add(rpmdb.RPMTAG_SOURCERPM, rpmdb.RPM_STRING_TYPE, 1, list(pkg.SourceRpm))
	add(rpmdb.RPMTAG_BASENAMES, rpmdb.RPM_STRING_ARRAY_TYPE, files, list(pkg.BaseNames...))
	add(rpmdb.RPMTAG_DIRNAMES, rpmdb.RPM_STRING_ARRAY_TYPE, len(pkg.DirNames), list(pkg.DirNames...))
	write(&h, []int32{int32(index.Len() / 16), int32(data.Len())})
	h.Write(index.Bytes())
	h.Write(data.Bytes())
	return h.Bytes()
}

// writeRpmdb writes the rpm database of pkgs in the root dir.
func writeRpmdb(t *testing.T, dir string, pkgs ...*rpmdb.PackageInfo) {
	t.Helper()
	path := filepath.Join(dir, "var/lib/rpm/rpmdb.sqlite")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	db, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	defer db.Close()
	_, err = db.Exec("CREATE TABLE Packages (hnum INTEGER PRIMARY KEY, blob BLOB)")
	require.NoError(t, err)
	for _, pkg := range pkgs {
		_, err = db.Exec("INSERT INTO Packages (blob) VALUES (?)", rpmHeader(t, pkg))
		require.NoError(t, err)
	}
}

// TestRPMListPackages checks that the rpm scanner lists the files with the size
// their package gives. Past its deadline, it lists every file of the package it
// reads and leaves out the packages after it.
func TestRPMListPackages(t *testing.T) {
	const reg = syscall.S_IFREG | 0o755
	dir := writeRoot(t, map[string]string{"usr/bin/kept": "12345"})
	pkg := rpmPackage([]rpmdb.FileInfo{{Path: "/usr/bin/gone", Mode: reg, Size: 5}, {Path: "/usr/bin/kept", Mode: reg, Size: 5}})
	pkg.Name, pkg.Version, pkg.Release = "tool", "1.2", "3.el9"
	writeRpmdb(t, dir, pkg, pkg)
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer root.Close()

	with := func(files ...string) sbomtypes.PackageWithInstalledFiles {
		return sbomtypes.PackageWithInstalledFiles{
			Package:        sbomtypes.Package{Name: "tool", Version: "1.2", Release: "3.el9"},
			InstalledFiles: files,
		}
	}
	checked, unchecked := with("/usr/bin/kept"), with("/usr/bin/gone", "/usr/bin/kept")
	const perPackage = 1 + 2 // of the context, before the package and before each file
	for _, tt := range []struct {
		reads int
		want  []sbomtypes.PackageWithInstalledFiles
		log   string
	}{
		{2 * perPackage, []sbomtypes.PackageWithInstalledFiles{checked, checked}, ""},
		{perPackage + 1, []sbomtypes.PackageWithInstalledFiles{checked, unchecked}, ""},
		{perPackage, []sbomtypes.PackageWithInstalledFiles{checked}, "past 1 packages: context deadline exceeded"},
		{0, nil, "past 0 packages: context deadline exceeded"},
	} {
		logs := captureLogs(t)
		pkgs, err := (&rpmScanner{}).ListPackages(&countdown{t.Context(), tt.reads}, root)
		require.NoError(t, err)
		assert.Equal(t, tt.want, pkgs)
		assert.Contains(t, logs.String(), tt.log)
		assert.Equal(t, tt.log == "", logs.Len() == 0, logs.String())
		assert.LessOrEqual(t, strings.Count(logs.String(), "stopped reading"), 1)
	}
}

// TestRPMListPackagesHeaderLimit checks that a database with a header over
// maxRpmHeader fails.
func TestRPMListPackagesHeaderLimit(t *testing.T) {
	dir := t.TempDir()
	writeRpmdb(t, dir)
	db, err := sql.Open("sqlite3", filepath.Join(dir, "var/lib/rpm/rpmdb.sqlite"))
	require.NoError(t, err)
	defer db.Close()
	_, err = db.Exec("INSERT INTO Packages (blob) VALUES (zeroblob(?))", maxRpmHeader+1)
	require.NoError(t, err)
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer root.Close()

	_, err = (&rpmScanner{}).ListPackages(t.Context(), root)
	assert.ErrorContains(t, err, ": header of more than 33554432 bytes")
}

// TestRPMListPackagesBudget checks that the packages and their files take from
// one budget of maxListed bytes, here a 2048th each.
func TestRPMListPackagesBudget(t *testing.T) {
	const cost, files = maxListed / 2048, 500
	quarter := strings.Repeat("a", (cost-pkgCost)/4)
	pkg := &rpmdb.PackageInfo{
		Name:       quarter,
		Version:    quarter,
		Release:    quarter,
		SourceRpm:  quarter,
		DirNames:   []string{"/" + strings.Repeat("d", cost-fileCost-len("//f")) + "/"},
		BaseNames:  slices.Repeat([]string{"f"}, files),
		DirIndexes: make([]int32, files),
		FileSizes:  make([]int32, files),
		FileModes:  make([]uint16, files),
	}
	dir := t.TempDir()
	writeRpmdb(t, dir, slices.Repeat([]*rpmdb.PackageInfo{pkg}, 7)...)
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer root.Close()

	logs := captureLogs(t)
	pkgs, err := (&rpmScanner{}).ListPackages(t.Context(), root)
	require.NoError(t, err)
	require.Len(t, pkgs, 5)
	for _, pkg := range pkgs[:4] {
		assert.Len(t, pkg.InstalledFiles, files)
	}
	assert.Len(t, pkgs[4].InstalledFiles, 2048-5-4*files)
	assert.Contains(t, logs.String(), "rpm: left out 459 packages and files")
}

// TestRPMListPackagesLogPastDeadline checks that a scan past its deadline stops at
// the write-ahead log of the database.
func TestRPMListPackagesLogPastDeadline(t *testing.T) {
	dir := t.TempDir()
	writeRpmdb(t, dir)
	wal := make([]byte, walHeaderSize)
	_, err := (&walReader{pages: 1}).ReadAt(wal, 0)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "var/lib/rpm/rpmdb.sqlite-wal"), wal, 0o644))
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer root.Close()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err = (&rpmScanner{}).ListPackages(ctx, root)
	assert.ErrorIs(t, err, context.Canceled)
}

// TestRPMWarnings checks that a scan logs maxWarnings source rpms of an unknown
// format at most, and the number of the others.
func TestRPMWarnings(t *testing.T) {
	pkg := rpmPackage([]rpmdb.FileInfo{{Path: "/usr/bin/a"}})
	pkg.Name, pkg.Version, pkg.Release = "a", "1", "2"
	pkg.SourceRpm = strings.Repeat("x", 2000)
	dir := t.TempDir()
	writeRpmdb(t, dir, slices.Repeat([]*rpmdb.PackageInfo{pkg}, maxWarnings+2)...)
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer root.Close()

	logs := captureLogs(t)
	pkgs, err := (&rpmScanner{}).ListPackages(t.Context(), root)
	require.NoError(t, err)
	assert.Len(t, pkgs, maxWarnings+2)
	assert.Equal(t, maxWarnings, strings.Count(logs.String(), "failed to parse source rpm"))
	assert.Contains(t, logs.String(), "rpm: left out 2 more warnings")
	assert.Less(t, logs.Len(), 1000*(maxWarnings+1))
}

// TestIndexedRPMFilesBudget checks that each file costs the length of its
// directory, that a doc costs nothing, and that the files that fit are listed.
func TestIndexedRPMFilesBudget(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	require.NoError(t, err)
	defer root.Close()

	dir := "/" + strings.Repeat("d", 10*fileCost) + "/"
	pkg := &rpmdb.PackageInfo{BaseNames: []string{"doc", "a", "b", "c"}, DirNames: []string{docDirs[0], dir}, DirIndexes: []int32{0, 1, 1, 1}}
	b := &budget{left: 2 * (fileCost + len(dir) + 1)}
	files, err := indexedRPMFiles(t.Context(), root, pkg, false, b)
	require.NoError(t, err)
	assert.Equal(t, []string{dir + "a", dir + "b"}, files)
	assert.Equal(t, &budget{refused: 1}, b)

	docs := &rpmdb.PackageInfo{BaseNames: []string{"a", "b"}, DirNames: docDirs[:1], DirIndexes: []int32{0, 0}}
	files, err = indexedRPMFiles(t.Context(), root, docs, false, newBudget())
	require.NoError(t, err)
	assert.Zero(t, cap(files), "the list has room for docs")
	files, err = indexedRPMFiles(t.Context(), root, pkg, false, &budget{})
	require.NoError(t, err)
	assert.Zero(t, cap(files), "the list has room for files over the budget")
}

// TestIndexedRPMFilesPastDeadline checks that a scan past its deadline keeps the
// files it has yet to check.
func TestIndexedRPMFilesPastDeadline(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	require.NoError(t, err)
	defer root.Close()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	pkg := rpmPackage([]rpmdb.FileInfo{{Path: "/usr/bin/gone", Mode: syscall.S_IFREG | 0o755, Size: 5}})
	assert.Empty(t, indexed(t, root, pkg, true))
	files, err := indexedRPMFiles(ctx, root, pkg, true, newBudget())
	require.NoError(t, err)
	assert.Equal(t, []string{"/usr/bin/gone"}, files)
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
	assert.Equal(t, []string{"tool", "usr/bin/tool"}, indexed(t, root, rpmPackage(installed), true))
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
