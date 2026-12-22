// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package collectorv2

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	sbomtypes "github.com/DataDog/datadog-agent/pkg/security/resolvers/sbom/types"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

func TestFingerprint(t *testing.T) {
	dir := t.TempDir()
	status := filepath.Join(dir, "var/lib/dpkg/status")
	require.NoError(t, os.MkdirAll(filepath.Dir(status), 0o755))
	require.NoError(t, os.WriteFile(status, []byte("Package: bash\n"), 0o644))
	scanner := NewOSScanner()

	base := scanner.Fingerprint(dir)
	assert.NotEmpty(t, base)
	assert.Equal(t, base, scanner.Fingerprint(dir), "the fingerprint of an unchanged root changed")

	require.NoError(t, os.WriteFile(status, []byte("Package: bash\n\nPackage: curl\n"), 0o644))
	installed := scanner.Fingerprint(dir)
	assert.NotEqual(t, base, installed, "an install kept the fingerprint")

	require.NoError(t, os.Chtimes(status, time.Time{}, time.Now().Add(time.Hour)))
	assert.NotEqual(t, installed, scanner.Fingerprint(dir), "a rewrite of the same size kept the fingerprint")

	assert.Empty(t, scanner.Fingerprint(filepath.Join(dir, "missing")))
}

// TestListPackagesSkipsFIFOs checks that a scanner returns at once from a
// package database that a container made a FIFO, with a writer or alone.
func TestListPackagesSkipsFIFOs(t *testing.T) {
	const bashStatus = "Package: bash\nStatus: install ok installed\nVersion: 5.2.15-2\n"
	bash := map[string]string{
		"var/lib/dpkg/status":            bashStatus,
		"var/lib/dpkg/info/bash.md5sums": "d41d8cd98f00b204e9800998ecf8427e  usr/bin/bash\n",
	}
	for _, tt := range []struct {
		name    string
		scanner actualScanner
		files   map[string]string
		fifo    string
		want    []string
	}{
		{"dpkg status", &dpkgScanner{}, nil, "var/lib/dpkg/status", nil},
		{"dpkg status.d", &dpkgScanner{}, bash, "var/lib/dpkg/status.d", nil},
		{"dpkg status.d entry", &dpkgScanner{}, bash, "var/lib/dpkg/status.d/base", []string{"bash"}},
		{"dpkg info", &dpkgScanner{}, map[string]string{"var/lib/dpkg/status": bashStatus}, "var/lib/dpkg/info", nil},
		{"dpkg md5sums", &dpkgScanner{}, map[string]string{"var/lib/dpkg/status": bashStatus}, "var/lib/dpkg/info/bash.md5sums", []string{"bash"}},
		{"dpkg list", &dpkgScanner{}, bash, "var/lib/dpkg/info/bash.list", []string{"bash"}},
		{"dpkg diversions", &dpkgScanner{}, bash, "var/lib/dpkg/diversions", []string{"bash"}},
		{"apk", &apkScanner{}, nil, "lib/apk/db/installed", nil},
		{"rpm", &rpmScanner{}, nil, "var/lib/rpm/rpmdb.sqlite", nil},
		{"rpm wal", &rpmScanner{}, map[string]string{"var/lib/rpm/rpmdb.sqlite": ""}, "var/lib/rpm/rpmdb.sqlite-wal", nil},
	} {
		for _, writer := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/writer=%t", tt.name, writer), func(t *testing.T) {
				dir := writeRoot(t, tt.files)
				fifo := filepath.Join(dir, tt.fifo)
				require.NoError(t, os.MkdirAll(filepath.Dir(fifo), 0o755))
				require.NoError(t, syscall.Mkfifo(fifo, 0o644))
				if writer {
					w, err := os.OpenFile(fifo, os.O_RDWR, 0)
					require.NoError(t, err)
					t.Cleanup(func() { w.Close() })
				} else {
					// A writer that comes and goes wakes an open that waits for
					// one, and its reads end at once.
					t.Cleanup(func() {
						if w, err := os.OpenFile(fifo, os.O_RDWR, 0); err == nil {
							w.Close()
						}
					})
				}
				root, err := os.OpenRoot(dir)
				require.NoError(t, err)
				t.Cleanup(func() { root.Close() })

				ctx := t.Context()
				listed := make(chan []string, 1)
				go func() {
					pkgs, _ := tt.scanner.ListPackages(ctx, root)
					var names []string
					for _, pkg := range pkgs {
						names = append(names, pkg.Name)
					}
					listed <- names
				}()
				select {
				case names := <-listed:
					assert.Equal(t, tt.want, names)
				case <-time.After(5 * time.Second):
					t.Fatalf("the %s scanner waits on the FIFO at %s", tt.scanner.Name(), tt.fifo)
				}
			})
		}
	}
}

// TestOpenRegular checks that openRegular opens regular files, through relative
// links too, closes each file it refuses, and reads the size at the open.
func TestOpenRegular(t *testing.T) {
	// A finalizer would close a descriptor that openRegular left open.
	defer debug.SetGCPercent(debug.SetGCPercent(-1))
	fds := func() int {
		entries, err := os.ReadDir("/proc/self/fd")
		require.NoError(t, err)
		return len(entries)
	}

	dir := writeRoot(t, map[string]string{
		"var/lib/dpkg/status": "Package: bash\n",
		"real/x/status":       "Package: bash\n",
		"x/status":            "Package: other\n",
		"grow":                "abc",
	})
	// The first file open or timer starts the runtime poller, which holds two
	// descriptors.
	before := fds()
	require.NoError(t, syscall.Mkfifo(filepath.Join(dir, "fifo"), 0o644))
	t.Cleanup(func() {
		if w, err := os.OpenFile(filepath.Join(dir, "fifo"), os.O_RDWR, 0); err == nil {
			w.Close()
		}
	})
	require.NoError(t, syscall.Mknod(filepath.Join(dir, "socket"), syscall.S_IFSOCK|0o644, 0))
	// l1 to l8 chain to the status file in as many links as openRegular
	// follows, and l9 in one more.
	links := map[string]string{"l1": "var/lib/dpkg/status"}
	for i := 2; i <= maxLinks+1; i++ {
		links[fmt.Sprintf("l%d", i)] = fmt.Sprintf("l%d", i-1)
	}
	for name, target := range links {
		require.NoError(t, os.Symlink(target, filepath.Join(dir, name)))
	}
	long := filepath.Join(dir, "long")
	err := os.Symlink(strings.Repeat("./", 2000)+"var/lib/dpkg/status", long)
	if errors.Is(err, syscall.ENAMETOOLONG) {
		// XFS refuses a link target of 1 KiB or more.
		t.Logf("long takes a target of 1019 bytes: %v", errors.Unwrap(err))
		err = os.Symlink(strings.Repeat("./", 500)+"var/lib/dpkg/status", long)
	}
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "real/sub"), 0o755))
	for name, target := range map[string]string{
		"status":            "var/lib/dpkg/status",
		"var/lib/dpkg/link": "../dpkg/./status",
		"chain":             "status",
		"d":                 "real/sub",
		"up":                "d/../l2",
		"real/l2":           "x/status",
		"fifo-link":         "fifo",
		"absolute":          "/var/lib/dpkg/status",
		"loop-a":            "loop-b",
		"loop-b":            "loop-a",
	} {
		require.NoError(t, os.Symlink(target, filepath.Join(dir, name)))
	}
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	t.Cleanup(func() { root.Close() })
	dev, err := os.OpenRoot("/dev")
	require.NoError(t, err)
	t.Cleanup(func() { dev.Close() })
	proc, err := os.OpenRoot("/proc/self")
	require.NoError(t, err)
	t.Cleanup(func() { proc.Close() })
	sys, err := os.OpenRoot("/sys")
	require.NoError(t, err)
	t.Cleanup(func() { sys.Close() })

	for _, name := range []string{"var/lib/dpkg/status", "status", "var/lib/dpkg/link", "chain", "up", fmt.Sprintf("l%d", maxLinks), "long"} {
		f, err := openRegular(root, name, maxTextSize)
		require.NoError(t, err, name)
		data, err := io.ReadAll(f)
		f.Close()
		require.NoError(t, err, name)
		assert.Equal(t, "Package: bash\n", string(data), name)
	}

	f, err := openRegular(root, "grow", maxTextSize)
	require.NoError(t, err)
	g, err := os.OpenFile(filepath.Join(dir, "grow"), os.O_WRONLY|os.O_APPEND, 0)
	require.NoError(t, err)
	_, err = g.WriteString("def")
	g.Close()
	require.NoError(t, err)
	data, err := io.ReadAll(f)
	f.Close()
	require.NoError(t, err)
	assert.Equal(t, "abc", string(data), "the reader read past the size at the open")
	f, err = openRegular(root, "grow", 6)
	require.NoError(t, err, "a file of the limit")
	f.Close()
	_, err = openRegular(root, "grow", 5)
	assert.ErrorIs(t, err, errFileSize, "grow")

	sysMagic := map[string]int64{
		"devices/system/cpu/online":    unix.SYSFS_MAGIC,
		"fs/cgroup/cgroup.controllers": unix.CGROUP2_SUPER_MAGIC,
	}
	for _, tc := range []struct {
		root *os.Root
		name string
		want error
	}{
		{root, "fifo", errNotRegular},
		{root, "fifo-link", errNotRegular},
		{root, "socket", errNotRegular},
		{root, "var/lib", errNotRegular},
		{root, "absolute", errLinkEscapes},
		{root, "loop-a", syscall.ELOOP},
		{root, fmt.Sprintf("l%d", maxLinks+1), syscall.ELOOP},
		{root, "missing", fs.ErrNotExist},
		{dev, "null", errNotRegular},
		{dev, "zero", errNotRegular},
		{proc, "status", errPseudoFS},
		{sys, "devices/system/cpu/online", errPseudoFS},
		{sys, "fs/cgroup/cgroup.controllers", errPseudoFS},
	} {
		if tc.root == sys {
			// A /sys case runs only on the file system sysMagic gives it:
			// LXCFS serves devices/system/cpu/online from FUSE, which
			// openRegular opens.
			magic, ok := sysMagic[tc.name]
			require.True(t, ok, "sysMagic lacks %s", tc.name)
			var st unix.Statfs_t
			if err := unix.Statfs(filepath.Join("/sys", tc.name), &st); err != nil {
				t.Logf("skipping /sys/%s: %v", tc.name, err)
				continue
			}
			if int64(st.Type) != magic {
				t.Logf("skipping /sys/%s on file system %#x", tc.name, st.Type)
				continue
			}
		}
		done := make(chan error, 1)
		go func() {
			f, err := openRegular(tc.root, tc.name, maxTextSize)
			if f != nil {
				f.Close()
			}
			done <- err
		}()
		select {
		case err := <-done:
			assert.ErrorIs(t, err, tc.want, tc.name)
		case <-time.After(5 * time.Second):
			t.Fatalf("openRegular(%s) waits", tc.name)
		}
	}
	root.Close()
	dev.Close()
	proc.Close()
	sys.Close()
	assert.Equal(t, before, fds(), "openRegular left descriptors open")
}

// TestOpenRegularLease checks that openRegular returns at once from a file under
// a lease, which a plain open waits out for the lease break time.
func TestOpenRegularLease(t *testing.T) {
	dir := writeRoot(t, map[string]string{"status": "Package: bash\n"})
	l, err := os.Open(filepath.Join(dir, "status"))
	require.NoError(t, err)
	if _, err := unix.FcntlInt(l.Fd(), unix.F_SETLEASE, unix.F_WRLCK); err != nil {
		l.Close()
		t.Skipf("lease: %v", err)
	}
	t.Cleanup(func() {
		if _, err := unix.FcntlInt(l.Fd(), unix.F_SETLEASE, unix.F_UNLCK); err != nil {
			t.Logf("unlease: %v", err)
		}
		l.Close()
	})
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	t.Cleanup(func() { root.Close() })

	done := make(chan error, 1)
	go func() {
		f, err := openRegular(root, "status", maxTextSize)
		if f != nil {
			f.Close()
		}
		done <- err
	}()
	select {
	case err := <-done:
		assert.ErrorIs(t, err, syscall.EWOULDBLOCK)
	case <-time.After(5 * time.Second):
		t.Fatalf("openRegular waits for the lease")
	}
}

// TestListPackagesRefusesLargeFiles checks that the dpkg and apk scanners
// refuse a database over maxTextSize, which a sparse file reaches at no cost.
func TestListPackagesRefusesLargeFiles(t *testing.T) {
	for _, tc := range []struct {
		scanner actualScanner
		path    string
	}{
		{&dpkgScanner{}, "var/lib/dpkg/status"},
		{&apkScanner{}, "lib/apk/db/installed"},
	} {
		t.Run(tc.scanner.Name(), func(t *testing.T) {
			dir := writeRoot(t, map[string]string{tc.path: ""})
			require.NoError(t, os.Truncate(filepath.Join(dir, tc.path), maxTextSize+1))
			root, err := os.OpenRoot(dir)
			require.NoError(t, err)
			defer root.Close()
			_, err = tc.scanner.ListPackages(t.Context(), root)
			assert.ErrorIs(t, err, errFileSize)
		})
	}
}

// TestOpenDir checks that openDir returns ENOTDIR at once for a FIFO, whose
// plain open would wait for a writer, and for a regular file.
func TestOpenDir(t *testing.T) {
	dir := writeRoot(t, map[string]string{"file": "", "dir/file": ""})
	require.NoError(t, syscall.Mkfifo(filepath.Join(dir, "fifo"), 0o644))
	t.Cleanup(func() {
		if w, err := os.OpenFile(filepath.Join(dir, "fifo"), os.O_RDWR, 0); err == nil {
			w.Close()
		}
	})
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	t.Cleanup(func() { root.Close() })

	d, err := openDir(root, "dir")
	require.NoError(t, err)
	d.Close()
	for _, name := range []string{"fifo", "file"} {
		done := make(chan error, 1)
		go func() {
			f, err := openDir(root, name)
			if f != nil {
				f.Close()
			}
			done <- err
		}()
		select {
		case err := <-done:
			assert.ErrorIs(t, err, syscall.ENOTDIR, name)
		case <-time.After(5 * time.Second):
			t.Fatalf("openDir(%s) waits", name)
		}
	}
}

// writeRoot writes the files of a root, by their path in the root.
func writeRoot(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		path := filepath.Join(dir, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	}
	return dir
}

// TestScanInstalledPackagesLeavesOutDocs checks that the documentation of a
// package stays out of its index, so that reading it leaves its usage as it is.
func TestScanInstalledPackagesLeavesOutDocs(t *testing.T) {
	dir := writeRoot(t, map[string]string{
		"var/lib/dpkg/status": "Package: bash\nStatus: install ok installed\nVersion: 5.2.15-2\n",
		"var/lib/dpkg/info/bash.md5sums": strings.Join([]string{
			"0  bin/bash",
			"0  usr/share/doc/bash/copyright",
			"0  usr/share/info/bash.info.gz",
			"0  usr/share/licenses/bash/COPYING",
			"0  usr/share/locale/fr/LC_MESSAGES/bash.mo",
			"0  usr/share/man/man1/bash.1.gz",
			"0  usr/share/bash-completion/completions/bash",
		}, "\n") + "\n",
	})

	pkgs, err := NewOSScanner().ScanInstalledPackages(context.Background(), dir)
	require.NoError(t, err)
	require.Len(t, pkgs, 1)
	assert.Equal(t, []string{"/bin/bash", "/usr/share/bash-completion/completions/bash"}, pkgs[0].InstalledFiles)
}

// TestScanInstalledPackagesLeavesOutDocsOfEachArchitecture checks that the first
// dpkg entry of a multiarch package holds the files of all its architectures.
func TestScanInstalledPackagesLeavesOutDocsOfEachArchitecture(t *testing.T) {
	dir := writeRoot(t, map[string]string{
		"var/lib/dpkg/status": "Package: libc6\nStatus: install ok installed\nArchitecture: amd64\nVersion: 2.36-9\n\n" +
			"Package: libc6\nStatus: install ok installed\nArchitecture: i386\nVersion: 2.36-9\n",
		"var/lib/dpkg/info/libc6:amd64.md5sums": "0  usr/lib/x86_64-linux-gnu/libc.so.6\n0  usr/share/doc/libc6/copyright\n",
		"var/lib/dpkg/info/libc6:i386.md5sums":  "0  usr/lib/i386-linux-gnu/libc.so.6\n0  usr/share/doc/libc6/changelog.gz\n",
	})

	pkgs, err := NewOSScanner().ScanInstalledPackages(context.Background(), dir)
	require.NoError(t, err)
	require.Len(t, pkgs, 2)
	assert.ElementsMatch(t, []string{"/usr/lib/x86_64-linux-gnu/libc.so.6", "/usr/lib/i386-linux-gnu/libc.so.6"}, pkgs[0].InstalledFiles)
	assert.Empty(t, pkgs[1].InstalledFiles)
}

// captureLogs returns the buffer that the test logs to.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	logger, err := log.LoggerFromWriterWithMinLevelAndLvlMsgFormat(&buf, log.DebugLvl)
	require.NoError(t, err)
	previous := log.Default()
	t.Cleanup(func() { log.SetupLogger(previous, "debug") })
	log.SetupLogger(logger, "debug")
	return &buf
}

// TestScanInstalledPackagesBounds checks that a scanner lists maxListed bytes
// at most.
func TestScanInstalledPackagesBounds(t *testing.T) {
	const dirLen, files = 60_000, 3_000
	logs := captureLogs(t)
	dir := writeRoot(t, map[string]string{
		"lib/apk/db/installed": "P:a\nV:1\nF:" + strings.Repeat("d", dirLen) + "\n" + strings.Repeat("R:f\n", files) + "\nP:b\nV:1\nF:bin\nR:b\n",
	})

	pkgs, err := NewOSScanner().ScanInstalledPackages(t.Context(), dir)
	require.NoError(t, err)
	require.Len(t, pkgs, 2)
	const fit = maxListed / (fileCost + dirLen + 1)
	assert.Len(t, pkgs[0].InstalledFiles, fit)
	assert.Equal(t, []string{"/bin/b"}, pkgs[1].InstalledFiles)
	assert.Equal(t, fmt.Sprintf("[WARN] apk: left out %d packages and files, since the others take 128 MiB\n", files-fit), logs.String())
}

// TestBudgetLogRest checks when a budget logs what it left out.
func TestBudgetLogRest(t *testing.T) {
	for _, tt := range []struct {
		b    budget
		want string
	}{
		{budget{warnings: maxWarnings}, ""},
		{budget{refused: 1}, "[WARN] test: left out 1 packages and files, since the others take 128 MiB\n"},
		{budget{warnings: maxWarnings + 1}, "[WARN] test: left out 1 more warnings\n"},
	} {
		logs := captureLogs(t)
		tt.b.logRest("test")
		assert.Equal(t, tt.want, logs.String())
	}
}

// A scannerFunc is a scanner made of its ListPackages method.
type scannerFunc func(context.Context, *os.Root) ([]sbomtypes.PackageWithInstalledFiles, error)

func (scannerFunc) Name() string { return "test" }

func (f scannerFunc) ListPackages(ctx context.Context, root *os.Root) ([]sbomtypes.PackageWithInstalledFiles, error) {
	return f(ctx, root)
}

// TestScanInstalledPackagesAfterPanic checks that a scan keeps the packages of
// the other scanners when one panics, and that each scanner gets a deadline.
func TestScanInstalledPackagesAfterPanic(t *testing.T) {
	want := []sbomtypes.PackageWithInstalledFiles{{Package: sbomtypes.Package{Name: "a"}}}
	s := &OSScanner{scanners: []actualScanner{
		scannerFunc(func(context.Context, *os.Root) ([]sbomtypes.PackageWithInstalledFiles, error) {
			panic("malformed database")
		}),
		scannerFunc(func(ctx context.Context, _ *os.Root) ([]sbomtypes.PackageWithInstalledFiles, error) {
			_, ok := ctx.Deadline()
			assert.True(t, ok, "the scan has no deadline")
			return want, nil
		}),
	}}

	pkgs, err := s.ScanInstalledPackages(t.Context(), t.TempDir())
	require.NoError(t, err)
	assert.Equal(t, want, pkgs)

	_, err = listPackages(t.Context(), s.scanners[0], nil)
	assert.ErrorContains(t, err, "malformed database")
}

// TestScanInstalledPackagesPastDeadline checks that a scan past its deadline
// returns the packages it has with an error, and that dpkg stops reading.
func TestScanInstalledPackagesPastDeadline(t *testing.T) {
	want := []sbomtypes.PackageWithInstalledFiles{{Package: sbomtypes.Package{Name: "a"}}}
	s := &OSScanner{scanners: []actualScanner{
		scannerFunc(func(context.Context, *os.Root) ([]sbomtypes.PackageWithInstalledFiles, error) {
			return want, nil
		}),
		&dpkgScanner{},
	}}
	dir := writeRoot(t, map[string]string{"var/lib/dpkg/status": "Package: b\nVersion: 1\n"})
	ctx, cancel := context.WithTimeout(t.Context(), 0)
	defer cancel()

	pkgs, err := s.ScanInstalledPackages(ctx, dir)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Equal(t, want, pkgs)
}
