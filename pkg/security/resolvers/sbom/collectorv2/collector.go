// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

// Package collectorv2 holds sbom related files
package collectorv2

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"io/fs"
	"os"
	"path"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	sbomtypes "github.com/DataDog/datadog-agent/pkg/security/resolvers/sbom/types"
	"github.com/DataDog/datadog-agent/pkg/security/seclog"
)

// errNotRegular reports a package database path that names a FIFO, a device,
// a socket or a directory.
var errNotRegular = errors.New("not a regular file")

// errPseudoFS reports a package database path that names a file of procfs,
// sysfs or another pseudo file system.
var errPseudoFS = errors.New("file of a pseudo file system")

// errFileSize reports a package database file over the limit of its kind.
var errFileSize = errors.New("file too large")

// maxTextSize bounds the size of a dpkg or apk database file, in bytes. Real
// ones run to a few MiB.
const maxTextSize = 64 << 20

// maxListed bounds what a scanner lists in a root, in bytes: fileCost plus its
// path for each installed file other than a doc, the new name of a diverted one,
// pkgCost plus its name and versions for each package, and pkgCost plus its name
// for each dpkg md5sums file. A workstation with 2,247 packages and 233,747 files
// takes 33 MB.
const (
	maxListed = 128 << 20
	pkgCost   = 512
	fileCost  = 64
)

// maxWarnings bounds the warnings of a scanner about the packages of a root, each
// of which may have a malformed version.
const maxWarnings = 10

// scanTimeout bounds the scan of a root, as the resolver scans one workload at
// a time. Past it, dpkg and rpm stop at the package they read.
const scanTimeout = 5 * time.Minute

// A budget is what is left of maxListed for a scanner. It counts its warnings.
type budget struct {
	left     int
	refused  int
	warnings int
}

func newBudget() *budget {
	return &budget{left: maxListed}
}

// take takes n bytes for a package or a file, and reports whether they fit.
func (b *budget) take(n int) bool {
	if n > b.left {
		b.refused++
		return false
	}
	b.left -= n
	return true
}

// warnf logs one of the first maxWarnings warnings, and counts the others.
func (b *budget) warnf(format string, args ...any) {
	b.warnings++
	if b.warnings <= maxWarnings {
		seclog.Warnf(format, args...)
	}
}

// logRest logs the numbers of packages and files that take refused, and of
// warnings past maxWarnings.
func (b *budget) logRest(scanner string) {
	if b.refused > 0 {
		seclog.Warnf("%s: left out %d packages and files, since the others take %d MiB", scanner, b.refused, maxListed>>20)
	}
	if n := b.warnings - maxWarnings; n > 0 {
		seclog.Warnf("%s: left out %d more warnings", scanner, n)
	}
}

// errLinkEscapes reports a symbolic link with an absolute target, which os.Root
// refuses as well.
var errLinkEscapes = errors.New("path escapes from parent")

// maxLinks bounds the symbolic links that openRegular follows, as os.Root does.
const maxLinks = 8

// configfsMagic is the magic number of configfs, from linux/magic.h.
const configfsMagic = 0x62656570

// pseudoFS lists the file systems whose files read kernel state or hardware.
var pseudoFS = []int64{
	unix.PROC_SUPER_MAGIC, unix.SYSFS_MAGIC, unix.DEBUGFS_MAGIC, unix.TRACEFS_MAGIC,
	unix.SECURITYFS_MAGIC, unix.CGROUP_SUPER_MAGIC, unix.CGROUP2_SUPER_MAGIC,
	unix.BPF_FS_MAGIC, unix.EFIVARFS_MAGIC, unix.PSTOREFS_MAGIC, unix.SELINUX_MAGIC,
	unix.SMACK_MAGIC, unix.NSFS_MAGIC, unix.BINFMTFS_MAGIC, configfsMagic,
}

// A dbFile is a package database open for reading. It reads at most the size
// of the file at its open.
type dbFile struct {
	io.LimitedReader
	f *os.File
}

// Close closes the file.
func (d *dbFile) Close() error {
	return d.f.Close()
}

// openRegular opens the regular file at name in root, of limit bytes at most and
// outside pseudo file systems. Its O_PATH open leaves FIFOs and drivers alone.
func openRegular(root *os.Root, name string, limit int64) (*dbFile, error) {
	for range maxLinks + 1 {
		p, err := root.OpenFile(name, unix.O_PATH, 0)
		if err != nil {
			return nil, err
		}
		info, err := p.Stat()
		if err != nil {
			p.Close()
			return nil, err
		}
		switch mode := info.Mode(); {
		case mode.IsRegular() && info.Size() > limit:
			p.Close()
			return nil, &fs.PathError{Op: "open", Path: name, Err: errFileSize}
		case mode.IsRegular():
			f, err := reopen(p, name)
			p.Close()
			if err != nil {
				return nil, err
			}
			return &dbFile{LimitedReader: io.LimitedReader{R: f, N: info.Size()}, f: f}, nil
		case mode&fs.ModeSymlink != 0:
			// os.Root opens the last element with O_NOFOLLOW, so O_PATH
			// opens a link itself.
			target, err := readLink(p)
			p.Close()
			if err != nil {
				return nil, &fs.PathError{Op: "readlink", Path: name, Err: err}
			}
			if path.IsAbs(target) {
				return nil, &fs.PathError{Op: "open", Path: name, Err: errLinkEscapes}
			}
			// os.Root resolves the ".." of the target after the links
			// before it, as the kernel does.
			name = name[:strings.LastIndexByte(name, '/')+1] + target
		default:
			p.Close()
			return nil, &fs.PathError{Op: "open", Path: name, Err: errNotRegular}
		}
	}
	return nil, &fs.PathError{Op: "open", Path: name, Err: unix.ELOOP}
}

// reopen opens for reading the regular file at name that the O_PATH file p
// opens. statfs reads its file system before an open runs the file's handler,
// and O_NONBLOCK fails the open at once on a lease that another process holds.
func reopen(p *os.File, name string) (*os.File, error) {
	link := "/proc/self/fd/" + strconv.FormatUint(uint64(p.Fd()), 10)
	var st unix.Statfs_t
	err := unix.Statfs(link, &st)
	if err == nil && slices.Contains(pseudoFS, int64(uint32(st.Type))) {
		err = errPseudoFS
	}
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: name, Err: err}
	}
	f, err := os.OpenFile(link, os.O_RDONLY|unix.O_NONBLOCK, 0)
	if err != nil {
		var pe *fs.PathError
		if errors.As(err, &pe) {
			err = pe.Err
		}
		return nil, &fs.PathError{Op: "open", Path: name, Err: err}
	}
	return f, nil
}

// readLink returns the target of the symbolic link that the O_PATH file f
// opens.
func readLink(f *os.File) (string, error) {
	buf := make([]byte, unix.PathMax)
	n, err := unix.Readlinkat(int(f.Fd()), "", buf)
	if err != nil {
		return "", err
	}
	return string(buf[:n]), nil
}

// openDir opens the directory at name in root. O_DIRECTORY returns ENOTDIR for
// any other kind of file, before the open of a FIFO can wait.
func openDir(root *os.Root, name string) (*os.File, error) {
	return root.OpenFile(name, os.O_RDONLY|unix.O_DIRECTORY, 0)
}

// OSScanner is responsible for scanning the host OS for packages
type OSScanner struct {
	scanners []actualScanner
}

type actualScanner interface {
	Name() string
	ListPackages(ctx context.Context, root *os.Root) ([]sbomtypes.PackageWithInstalledFiles, error)
}

// NewOSScanner returns a new OSScanner
func NewOSScanner() *OSScanner {
	return &OSScanner{
		scanners: []actualScanner{
			&dpkgScanner{},
			&rpmScanner{},
			&apkScanner{},
		},
	}
}

// ScanInstalledPackages returns the packages installed in root. A scan cut by its
// deadline returns those it listed, with the error of its context.
func (s *OSScanner) ScanInstalledPackages(ctx context.Context, root string) ([]sbomtypes.PackageWithInstalledFiles, error) {
	rootFS, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	defer rootFS.Close()

	ctx, cancel := context.WithTimeout(ctx, scanTimeout)
	defer cancel()

	var pkgs []sbomtypes.PackageWithInstalledFiles
	for _, scanner := range s.scanners {
		result, err := listPackages(ctx, scanner, rootFS)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				seclog.Errorf("failed to list packages with %s scanner: %v", scanner.Name(), err)
			}
			continue
		}
		pkgs = append(pkgs, result...)
	}

	for i := range pkgs {
		pkgs[i].InstalledFiles = slices.DeleteFunc(pkgs[i].InstalledFiles, isDoc)
	}
	return pkgs, ctx.Err()
}

// listPackages returns the packages that scanner lists in root. A panic of the
// scanner is an error.
func listPackages(ctx context.Context, scanner actualScanner, root *os.Root) (pkgs []sbomtypes.PackageWithInstalledFiles, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v\n%s", r, debug.Stack())
		}
	}()
	return scanner.ListPackages(ctx, root)
}

// docDirs hold the documentation and translations of packages, which processes
// read as data.
var docDirs = []string{"/usr/share/doc/", "/usr/share/info/", "/usr/share/licenses/", "/usr/share/locale/", "/usr/share/man/"}

func isDoc(path string) bool {
	return slices.ContainsFunc(docDirs, func(dir string) bool {
		return strings.HasPrefix(path, dir)
	})
}

// databases lists the files the scanners read packages from.
var databases = append(append([]string{statusPath, statusDPath, apkInstalledPath}, rpmdbPaths...), rpmdbWALs...)

// Databases returns the paths, under a root, of the files the scanners read
// packages from. Callers must not modify the result.
func Databases() []string {
	return databases
}

// Fingerprint digests the size and modification time of the package databases in
// root, which every package change updates. It returns "" for a root it cannot open.
func (s *OSScanner) Fingerprint(root string) string {
	rootFS, err := os.OpenRoot(root)
	if err != nil {
		return ""
	}
	defer rootFS.Close()

	h := fnv.New64a()
	for _, db := range databases {
		if info, err := rootFS.Stat(strings.TrimSuffix(db, "/")); err == nil {
			fmt.Fprintf(h, "%s %d %d\n", db, info.Size(), info.ModTime().UnixNano())
		}
	}
	return strconv.FormatUint(h.Sum64(), 16)
}
