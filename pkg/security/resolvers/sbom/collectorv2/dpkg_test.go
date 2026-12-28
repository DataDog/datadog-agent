// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package collectorv2

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDpkgListPackagesSkipsBadRecords(t *testing.T) {
	dir := t.TempDir()
	write := func(path, content string) {
		path = filepath.Join(dir, path)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	}

	write("var/lib/dpkg/status", "Package: a\nStatus: install ok installed\nVersion: 1.0-1\n\n"+
		"Package: wide\nStatus: install ok installed\nVersion: 1.0\nDescription: "+strings.Repeat("x", 300*1024)+"\n\n"+
		"Package: big\nDescription: "+strings.Repeat("x", 2<<20)+"\n")
	write("var/lib/dpkg/info/a.md5sums", "\nnospace\n0123456789abcdef \n0123456789abcdef  usr/bin/a\n")
	write("var/lib/dpkg/status.d/c", "Package: c\nStatus: install ok installed\nVersion: 2.0\n")
	require.NoError(t, os.Mkdir(filepath.Join(dir, "var/lib/dpkg/status.d/dir"), 0o755))
	require.NoError(t, os.Symlink("../../../../../outside", filepath.Join(dir, "var/lib/dpkg/status.d/escape")))

	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer root.Close()

	pkgs, err := (&dpkgScanner{}).ListPackages(context.Background(), root)
	require.NoError(t, err)

	files := make(map[string][]string)
	for _, pkg := range pkgs {
		files[pkg.Name] = pkg.InstalledFiles
	}
	assert.Equal(t, map[string][]string{"a": {"/usr/bin/a"}, "wide": nil, "c": nil}, files)
}

func TestDpkgInstalledFiles(t *testing.T) {
	tests := []struct {
		name  string
		files map[string]string
		want  map[string][]string
	}{
		{
			name: "md5sums alone",
			files: map[string]string{
				"var/lib/dpkg/status.d/a.md5sums": "0  usr/bin/a\n",
			},
			want: map[string][]string{"a": {"/usr/bin/a"}},
		},
		{
			name: "takeover",
			files: map[string]string{
				"var/lib/dpkg/info/old.md5sums": "0  usr/bin/shared\n0  usr/share/old/own\n",
				"var/lib/dpkg/info/old.list":    "/.\n/usr\n/usr/share\n/usr/share/old\n/usr/share/old/own\n",
				"var/lib/dpkg/info/new.md5sums": "0  usr/bin/shared\n",
				"var/lib/dpkg/info/new.list":    "/.\n/usr\n/usr/bin\n/usr/bin/shared\n",
			},
			want: map[string][]string{
				"old": {"/usr/share/old/own"},
				"new": {"/usr/bin/shared"},
			},
		},
		{
			name: "multiarch takeover",
			files: map[string]string{
				"var/lib/dpkg/info/lib:amd64.md5sums": "0  usr/lib/x86_64-linux-gnu/lib.so\n0  usr/share/lib/moved\n",
				"var/lib/dpkg/info/lib:amd64.list":    "/usr/lib/x86_64-linux-gnu/lib.so\n",
			},
			want: map[string][]string{"lib": {"/usr/lib/x86_64-linux-gnu/lib.so"}},
		},
		{
			name: "diversions",
			files: map[string]string{
				"var/lib/dpkg/info/man-db.md5sums":   "0  usr/bin/man\n0  usr/bin/tool\n",
				"var/lib/dpkg/info/diverter.md5sums": "0  usr/bin/tool\n",
				"var/lib/dpkg/diversions":            "/usr/bin/man\n/usr/bin/man.REAL\n:\n/usr/bin/tool\n/usr/bin/tool.distrib\ndiverter\n",
			},
			want: map[string][]string{
				"man-db":   {"/usr/bin/man.REAL", "/usr/bin/tool.distrib"},
				"diverter": {"/usr/bin/tool"},
			},
		},
		{
			name: "empty list",
			files: map[string]string{
				"var/lib/dpkg/info/a.md5sums": "0  usr/bin/a\n",
				"var/lib/dpkg/info/a.list":    "",
			},
			want: map[string][]string{"a": {"/usr/bin/a"}},
		},
		{
			name: "list of too many lines",
			files: map[string]string{
				"var/lib/dpkg/info/a.md5sums": "0  usr/bin/a\n",
				"var/lib/dpkg/info/a.list":    strings.Repeat(strings.Repeat("x", 32)+"\n", maxListed/(fileCost+32)+1),
			},
			want: map[string][]string{"a": {"/usr/bin/a"}},
		},
		{
			name: "list with a long line",
			files: map[string]string{
				"var/lib/dpkg/info/a.md5sums": "0  usr/bin/a\n",
				"var/lib/dpkg/info/a.list":    "/.\n" + strings.Repeat("x", bufio.MaxScanTokenSize) + "\n/usr/bin/a\n",
			},
			want: map[string][]string{"a": {"/usr/bin/a"}},
		},
		{
			name: "diversions of too many lines",
			files: map[string]string{
				"var/lib/dpkg/info/a.md5sums": "0  usr/bin/a\n",
				"var/lib/dpkg/diversions":     "/usr/bin/a\n/usr/bin/a.distrib\n:\n" + strings.Repeat("\n", maxListed/fileCost),
			},
			want: map[string][]string{"a": {"/usr/bin/a.distrib"}},
		},
		{
			name: "dot prefix",
			files: map[string]string{
				"var/lib/dpkg/info/gh.md5sums": "0  ./usr/bin/gh\n",
				"var/lib/dpkg/info/gh.list":    "/.\n/usr\n/usr/bin\n/usr/bin/gh\n",
			},
			want: map[string][]string{"gh": {"/usr/bin/gh"}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			for name, content := range tt.files {
				path := filepath.Join(dir, name)
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
				require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
			}
			root, err := os.OpenRoot(dir)
			require.NoError(t, err)
			defer root.Close()

			got, err := (&dpkgScanner{}).listInstalledFiles(t.Context(), root, newBudget())
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

// TestDpkgBudget checks what a package, the name of its md5sums file, a file and
// the new name of a diverted file cost, that a doc costs nothing, and that those
// that fit are listed. A diverted file whose new name does not fit is left out,
// since dpkg installed it under that name.
func TestDpkgBudget(t *testing.T) {
	to := "/" + strings.Repeat("d", 10*fileCost)
	dir := writeRoot(t, map[string]string{
		"var/lib/dpkg/status":         "Package: a\nVersion: 1\nSource: b (22)\n\nPackage: c\nVersion: 1\n",
		"var/lib/dpkg/info/a.md5sums": "0  usr/share/doc/a\n0  ./usr/share/doc/a\n0  x\n0  x\n0  y\n0  y\n",
		"var/lib/dpkg/diversions":     "/x\n" + to + "\n:\n/y\n" + to + "\nb\n",
	})
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer root.Close()

	b := &budget{left: pkgCost + len("a") + len("1") + len("b (22)")}
	pkgs, err := (&dpkgScanner{}).parseStatusFile(t.Context(), root, statusPath, b)
	require.NoError(t, err)
	require.Len(t, pkgs, 1)
	assert.Equal(t, "a", pkgs[0].Name)
	assert.Equal(t, &budget{refused: 1}, b)

	const md5sums = pkgCost + len("a.md5sums")
	const file = fileCost + len("/x")
	b = &budget{left: md5sums + 4*file + 2*len(to)}
	files, err := (&dpkgScanner{}).listInstalledFiles(t.Context(), root, b)
	require.NoError(t, err)
	assert.Equal(t, map[string][]string{"a": {to, to}}, files)
	assert.Equal(t, &budget{refused: 2}, b)

	b = &budget{left: md5sums + 3*file}
	files, err = (&dpkgScanner{}).listInstalledFiles(t.Context(), root, b)
	require.NoError(t, err)
	assert.Equal(t, map[string][]string{"a": {}}, files)
	assert.Equal(t, &budget{refused: 4}, b)

	b = &budget{left: md5sums - 1}
	files, err = (&dpkgScanner{}).listInstalledFiles(t.Context(), root, b)
	require.NoError(t, err)
	assert.Empty(t, files, "a package without room for its name")
	assert.Equal(t, &budget{left: md5sums - 1, refused: 1}, b)
}

// TestDpkgDirectoriesShareBudget checks that the packages of status and status.d,
// and the files of info and status.d, take from one budget.
func TestDpkgDirectoriesShareBudget(t *testing.T) {
	root, err := os.OpenRoot(writeRoot(t, map[string]string{
		"var/lib/dpkg/status":             "Package: a\nVersion: 1\n",
		"var/lib/dpkg/status.d/b":         "Package: b\nVersion: 1\n",
		"var/lib/dpkg/info/a.md5sums":     "0  x\n",
		"var/lib/dpkg/status.d/b.md5sums": "0  x\n",
	}))
	require.NoError(t, err)
	defer root.Close()

	b := &budget{left: pkgCost + len("a") + len("1")}
	pkgs, err := (&dpkgScanner{}).listInstalledPkgs(t.Context(), root, b)
	require.NoError(t, err)
	assert.Len(t, pkgs, 1)
	assert.Equal(t, &budget{refused: 1}, b)

	b = &budget{left: 2*(pkgCost+len("a.md5sums")) + fileCost + len("/x")}
	files, err := (&dpkgScanner{}).listInstalledFiles(t.Context(), root, b)
	require.NoError(t, err)
	assert.Equal(t, map[string][]string{"a": {"/x"}, "b": nil}, files)
	assert.Equal(t, &budget{refused: 1}, b)
}

// TestDpkgListPackagesBudget checks that the packages and their files take from
// one budget of maxListed bytes.
func TestDpkgListPackagesBudget(t *testing.T) {
	const pkg, file = pkgCost + len("a") + len("1") + pkgCost + len("a.md5sums"), fileCost + len("/f")
	const fit = (maxListed - pkg) / file
	logs := captureLogs(t)
	root, err := os.OpenRoot(writeRoot(t, map[string]string{
		"var/lib/dpkg/status":         "Package: a\nVersion: 1\n",
		"var/lib/dpkg/info/a.md5sums": strings.Repeat("0 f\n", fit+7),
	}))
	require.NoError(t, err)
	defer root.Close()

	pkgs, err := (&dpkgScanner{}).ListPackages(t.Context(), root)
	require.NoError(t, err)
	require.Len(t, pkgs, 1)
	assert.Len(t, pkgs[0].InstalledFiles, fit)
	assert.Contains(t, logs.String(), "dpkg: left out 7 packages and files")
}

// A countdown is a context that is done once its Err has run left times.
type countdown struct {
	context.Context
	left int
}

func (c *countdown) Err() error {
	if c.left == 0 {
		return context.DeadlineExceeded
	}
	c.left--
	return nil
}

// TestDpkgStatusPastDeadline checks that the packages read before the deadline
// stay, and that each reader stops there.
func TestDpkgStatusPastDeadline(t *testing.T) {
	files := map[string]string{"var/lib/dpkg/status": strings.Repeat("Package: a\nVersion: 1\n\n", 4)}
	for i := range readDirBatchSize + 1 {
		files[fmt.Sprintf("var/lib/dpkg/status.d/b%d", i)] = strings.Repeat("Package: b\nVersion: 1\n\n", 4)
	}
	root, err := os.OpenRoot(writeRoot(t, files))
	require.NoError(t, err)
	defer root.Close()

	logs := captureLogs(t)
	pkgs, err := (&dpkgScanner{}).listInstalledPkgs(&countdown{t.Context(), 2}, root, newBudget())
	require.NoError(t, err)
	require.Len(t, pkgs, 2)
	assert.Equal(t, "a", pkgs[1].Name)
	assert.Contains(t, logs.String(), "stopped reading var/lib/dpkg/status past 2 packages")
	assert.Contains(t, logs.String(), "stopped reading var/lib/dpkg/status.d/: ", "the files of status.d stay closed")
	assert.Equal(t, 2, strings.Count(logs.String(), "stopped reading"))

	logs.Reset()
	const reads = 4 + 1 + 1 // four records, a file of status.d and its first record
	pkgs, err = (&dpkgScanner{}).listInstalledPkgs(&countdown{t.Context(), reads}, root, newBudget())
	require.NoError(t, err)
	assert.Len(t, pkgs, 5)
	assert.Equal(t, 2, strings.Count(logs.String(), "stopped reading"))
}

// TestDpkgWarnings checks that a scan logs maxWarnings warnings at most, each of
// a bounded length, and the number of the others.
func TestDpkgWarnings(t *testing.T) {
	logs := captureLogs(t)
	long := strings.Repeat("x", 1000)
	root, err := os.OpenRoot(writeRoot(t, map[string]string{
		"var/lib/dpkg/status":     strings.Repeat("Package: "+long+"\nVersion: "+long+":1\n\n", maxWarnings),
		"var/lib/dpkg/status.d/a": "malformed\n",
	}))
	require.NoError(t, err)
	defer root.Close()

	pkgs, err := (&dpkgScanner{}).ListPackages(t.Context(), root)
	require.NoError(t, err)
	assert.Len(t, pkgs, maxWarnings)
	assert.Equal(t, maxWarnings, strings.Count(logs.String(), "failed to parse dpkg package"))
	assert.NotContains(t, logs.String(), "malformed")
	assert.Contains(t, logs.String(), "dpkg: left out 11 more warnings")
	for line := range strings.Lines(logs.String()) {
		assert.Less(t, len(line), 500)
	}
}

// TestDpkgWarningsOfFiles checks that the warnings of the files of packages count
// against maxWarnings.
func TestDpkgWarningsOfFiles(t *testing.T) {
	logs := captureLogs(t)
	long := strings.Repeat("x", 1<<20)
	files := make(map[string]string)
	for i := range maxWarnings {
		files[fmt.Sprintf("var/lib/dpkg/status.d/long%d", i)] = long
		files[fmt.Sprintf("var/lib/dpkg/status.d/dir%d/file", i)] = ""
		files[fmt.Sprintf("var/lib/dpkg/info/a%d.md5sums", i)] = long
		files[fmt.Sprintf("var/lib/dpkg/info/b%d.md5sums", i)] = "0  x\n"
		files[fmt.Sprintf("var/lib/dpkg/info/b%d.list", i)] = long
	}
	root, err := os.OpenRoot(writeRoot(t, files))
	require.NoError(t, err)
	defer root.Close()

	_, err = (&dpkgScanner{}).ListPackages(t.Context(), root)
	require.NoError(t, err)
	assert.Equal(t, maxWarnings+1, strings.Count(logs.String(), "[WARN]"))
	assert.Contains(t, logs.String(), "dpkg: left out 30 more warnings")
}

// TestDpkgFilesPastDeadline checks that the files read before the deadline stay,
// and that the reader of each directory stops there.
func TestDpkgFilesPastDeadline(t *testing.T) {
	databases := map[string]string{"var/lib/dpkg/status.d/d.md5sums": "0  x\n"}
	for i := range readDirBatchSize + 1 {
		databases[fmt.Sprintf("var/lib/dpkg/info/%d.md5sums", i)] = "0  x\n"
	}
	root, err := os.OpenRoot(writeRoot(t, databases))
	require.NoError(t, err)
	defer root.Close()

	logs := captureLogs(t)
	files, err := (&dpkgScanner{}).listInstalledFiles(&countdown{t.Context(), 1}, root, newBudget())
	require.NoError(t, err)
	assert.Len(t, files, 1)
	assert.NotContains(t, files, "d")
	assert.Equal(t, 2, strings.Count(logs.String(), "stopped reading"))
}

// TestDpkgListsPackagesByStatus checks which dpkg statuses list their package,
// at the version of the record.
func TestDpkgListsPackagesByStatus(t *testing.T) {
	for status, listed := range map[string]bool{
		"install ok installed":             true,
		"hold ok installed":                true,
		"install reinstreq half-installed": true,
		"install ok unpacked":              true,
		"install ok half-configured":       true,
		"install ok triggers-awaited":      true,
		"install ok triggers-pending":      true,
		"install ok config-files":          true,
		"install ok not-installed":         true,
		"deinstall ok installed":           false,
		"deinstall ok config-files":        false,
		"purge ok not-installed":           false,
	} {
		t.Run(status, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, statusPath)
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
			require.NoError(t, os.WriteFile(path, []byte("Package: gzip\nStatus: "+status+"\nVersion: 1.13-1\nConfig-Version: 1.12-1\n"), 0o644))
			root, err := os.OpenRoot(dir)
			require.NoError(t, err)
			defer root.Close()

			pkgs, err := (&dpkgScanner{}).parseStatusFile(t.Context(), root, statusPath, newBudget())
			require.NoError(t, err)
			if !listed {
				assert.Empty(t, pkgs)
				return
			}
			require.Len(t, pkgs, 1)
			assert.Equal(t, "gzip", pkgs[0].Name)
			assert.Equal(t, "1.13", pkgs[0].Version)
			assert.Equal(t, "1", pkgs[0].Release)
		})
	}
}

// TestDpkgSkipsStatusDCopies checks that the scan leaves out a status.d record
// of a package the status file lists at the same version.
func TestDpkgSkipsStatusDCopies(t *testing.T) {
	tests := []struct {
		name  string
		files map[string]string
		want  []string // name, version and installed files of each package listed
	}{
		{
			// Docker Hardened Images copy each record of the status file to
			// status.d, without its status.
			name: "copies",
			files: map[string]string{
				"var/lib/dpkg/status": "Package: libc6\nStatus: install ok installed\nArchitecture: amd64\nVersion: 2.41-12+dhi1\n\n" +
					"Package: bash\nStatus: install ok installed\nArchitecture: amd64\nVersion: 5.2.37-2+dhi1\n",
				"var/lib/dpkg/status.d/libc6":           "Package: libc6\nArchitecture: amd64\nVersion: 2.41-12+dhi1\n",
				"var/lib/dpkg/status.d/bash":            "Package: bash\nArchitecture: amd64\nVersion: 5.2.37-2+dhi1\n",
				"var/lib/dpkg/info/libc6:amd64.md5sums": "0  usr/lib/x86_64-linux-gnu/libc.so.6\n",
				"var/lib/dpkg/info/bash.md5sums":        "0  usr/bin/bash\n",
			},
			want: []string{
				"libc6 2.41-12+dhi1 [/usr/lib/x86_64-linux-gnu/libc.so.6]",
				"bash 5.2.37-2+dhi1 [/usr/bin/bash]",
			},
		},
		{
			name: "other version",
			files: map[string]string{
				"var/lib/dpkg/status":            "Package: bash\nStatus: install ok installed\nVersion: 5.2.37-2\n",
				"var/lib/dpkg/status.d/bash":     "Package: bash\nVersion: 5.2.37-1\n",
				"var/lib/dpkg/info/bash.md5sums": "0  usr/bin/bash\n",
			},
			want: []string{"bash 5.2.37-2 [/usr/bin/bash]", "bash 5.2.37-1 []"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root, err := os.OpenRoot(writeRoot(t, tt.files))
			require.NoError(t, err)
			defer root.Close()

			pkgs, err := (&dpkgScanner{}).ListPackages(context.Background(), root)
			require.NoError(t, err)

			var got []string
			for _, pkg := range pkgs {
				got = append(got, fmt.Sprintf("%s %s-%s %v", pkg.Name, pkg.Version, pkg.Release, pkg.InstalledFiles))
			}
			assert.Equal(t, tt.want, got)
		})
	}
}
