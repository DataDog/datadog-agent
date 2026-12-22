// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

// Package collectorv2 holds sbom related files
package collectorv2

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"

	rpmdb "github.com/knqyf263/go-rpmdb/pkg"
	"golang.org/x/sys/unix"

	sbomtypes "github.com/DataDog/datadog-agent/pkg/security/resolvers/sbom/types"
	"github.com/DataDog/datadog-agent/pkg/security/seclog"
)

var rpmdbPaths = []string{
	// Berkeley DB
	"usr/lib/sysimage/rpm/Packages",
	"var/lib/rpm/Packages",

	// NDB
	"usr/lib/sysimage/rpm/Packages.db",
	"var/lib/rpm/Packages.db",

	// SQLite3
	"usr/lib/sysimage/rpm/rpmdb.sqlite",
	"var/lib/rpm/rpmdb.sqlite",
}

// rpmdbWALs lists the write-ahead logs of the SQLite rpm databases, which hold
// the transactions rpm commits until a checkpoint folds them in.
var rpmdbWALs = []string{
	"usr/lib/sysimage/rpm/rpmdb.sqlite-wal",
	"var/lib/rpm/rpmdb.sqlite-wal",
}

// maxRpmdbCopies bounds the copies of an rpm database that changes while it is
// copied.
const maxRpmdbCopies = 3

// maxRpmdbSize bounds the size of an rpm database, and of its log, in bytes.
const maxRpmdbSize = 1 << 30

// maxRpmHeader bounds the header of a package in an rpm database, in bytes, as
// reading one takes about four times its size. The longest one of 17 real databases
// takes 9 MB.
const maxRpmHeader = 32 << 20

// testHookRpmdbCopied runs after each copy of an rpm database, for tests.
var testHookRpmdbCopied = func() {}

var errUnexpectedNameFormat = errors.New("unexpected name format")

type rpmScanner struct {
}

func (s *rpmScanner) Name() string {
	return "rpm"
}

func (s *rpmScanner) ListPackages(ctx context.Context, root *os.Root) ([]sbomtypes.PackageWithInstalledFiles, error) {
	for _, rpmdbPath := range rpmdbPaths {
		if _, err := root.Stat(rpmdbPath); err != nil {
			continue
		}

		// rpmdb.Open requires a file path, so it reads a copy
		tempDir, tempFilePath, err := copyRpmdb(ctx, root, rpmdbPath)
		if err != nil {
			return nil, fmt.Errorf("failed to copy rpmdb: %w", err)
		}
		defer removeRpmdbCopy(tempDir)

		db, err := rpmdb.Open(tempFilePath)
		if err != nil {
			return nil, fmt.Errorf("failed to open rpmdb at path %s: %w", rpmdbPath, err)
		}
		defer db.Close()

		b := newBudget()
		defer b.logRest(s.Name())

		sized := !prelinked(root)
		var packages []sbomtypes.PackageWithInstalledFiles
		for pkg, err := range db.Packages(maxRpmHeader) {
			if err != nil {
				return nil, fmt.Errorf("failed to list packages in rpmdb at path %s: %w", rpmdbPath, err)
			}
			if err := ctx.Err(); err != nil {
				b.warnf("stopped reading %s past %d packages: %v", rpmdbPath, len(packages), err)
				break
			}
			if !b.take(pkgCost + len(pkg.Name) + len(pkg.Version) + len(pkg.Release) + len(pkg.SourceRpm)) {
				continue
			}
			files, err := indexedRPMFiles(ctx, root, pkg, sized, b)
			if err != nil {
				return nil, fmt.Errorf("unable to get installed files: %w", err)
			}

			var srcVer, srcRel string
			if pkg.SourceRpm != "(none)" && pkg.SourceRpm != "" {
				// source epoch is not included in SOURCERPM
				_, srcVer, srcRel, err = splitFileName(pkg.SourceRpm)
				if err != nil {
					b.warnf("failed to parse source rpm %.80s: %v", pkg.SourceRpm, err)
				}
			}

			epoch := pkg.EpochNum()

			packages = append(packages, sbomtypes.PackageWithInstalledFiles{
				Package: sbomtypes.Package{
					Name:       pkg.Name,
					Version:    pkg.Version,
					Epoch:      epoch,
					Release:    pkg.Release,
					SrcVersion: srcVer,
					SrcEpoch:   epoch,
					SrcRelease: srcRel,
				},
				InstalledFiles: files,
			})
		}
		return packages, nil
	}

	return nil, fmt.Errorf("no rpmdb found in any of the known paths: %w", os.ErrNotExist)
}

// unsizedRPMFlags marks the files of a package the index keeps without checking
// their size: the docs and licenses, which processes read as data.
const unsizedRPMFlags = rpmdb.RPMFILE_DOC | rpmdb.RPMFILE_LICENSE

// prelinked reports whether prelink, which rewrites the binaries and libraries
// it prelinks and changes their sizes, keeps its cache in root.
func prelinked(root *os.Root) bool {
	_, err := root.Stat("etc/prelink.cache")
	return err == nil
}

// indexedRPMFiles returns the installed files of pkg that the index holds. With
// sized, it drops the regular files missing from root or of another size, until
// ctx is done.
func indexedRPMFiles(ctx context.Context, root *os.Root, pkg *rpmdb.PackageInfo, sized bool, b *budget) ([]string, error) {
	if len(pkg.BaseNames) == 0 || len(pkg.DirNames) == 0 || len(pkg.DirIndexes) == 0 {
		return nil, nil
	}
	if len(pkg.DirIndexes) != len(pkg.BaseNames) || len(pkg.DirNames) > len(pkg.BaseNames) {
		return nil, fmt.Errorf("%.80s has %d files, %d directories and %d directory indexes",
			pkg.Name, len(pkg.BaseNames), len(pkg.DirNames), len(pkg.DirIndexes))
	}

	var files []string
	var dir rpmFileDir
	defer dir.close()
	for i, name := range pkg.BaseNames {
		idx := int(pkg.DirIndexes[i])
		if idx < 0 || idx >= len(pkg.DirNames) {
			return nil, fmt.Errorf("%.80s has directory index %d, and %d directories", pkg.Name, idx, len(pkg.DirNames))
		}
		dirName := pkg.DirNames[idx]
		if isDoc(dirName) || !b.take(fileCost+len(dirName)+len(name)) {
			continue
		}
		p := path.Join(dirName, name)
		if sized && path.IsAbs(p) && sizedRPMFile(pkg, i) && ctx.Err() == nil && dir.replaced(root, p, int64(uint32(pkg.FileSizes[i]))) {
			continue
		}
		files = append(files, p)
	}
	return files, nil
}

// sizedRPMFile reports whether the index checks the size of file i of pkg: a
// regular file other than a doc or a license. go-rpmdb leaves FileSizes nil for
// packages with files of 4 GiB or more.
func sizedRPMFile(pkg *rpmdb.PackageInfo, i int) bool {
	return i < len(pkg.FileSizes) &&
		i < len(pkg.FileModes) && pkg.FileModes[i]&syscall.S_IFMT == syscall.S_IFREG &&
		(i >= len(pkg.FileFlags) || pkg.FileFlags[i]&unsizedRPMFlags == 0)
}

// rpmFileDir keeps open the directory of the last file it checked, as a package
// lists its files sorted by path.
type rpmFileDir struct {
	path string
	dir  *os.File
	err  error
}

// replaced reports whether the file at p, a regular file of size bytes in its
// package, is missing or another file.
func (d *rpmFileDir) replaced(root *os.Root, p string, size int64) bool {
	dir, name := path.Split(p)
	if dir != d.path {
		d.close()
		d.path = dir
		d.dir, d.err = openDir(root, "."+dir)
	}
	var st unix.Stat_t
	err := d.err
	if err == nil {
		err = unix.Fstatat(int(d.dir.Fd()), name, &st, unix.AT_SYMLINK_NOFOLLOW)
	}
	if err != nil {
		return errors.Is(err, fs.ErrNotExist)
	}
	return st.Mode&unix.S_IFMT != unix.S_IFREG || st.Size != size
}

func (d *rpmFileDir) close() {
	if d.dir != nil {
		d.dir.Close()
		d.dir = nil
	}
}

// splitFileName returns a name, version, release, epoch, arch:
//
//	e.g.
//		foo-1.0-1.i386.rpm => foo, 1.0, 1, i386
//		1:bar-9-123a.ia64.rpm => bar, 9, 123a, 1, ia64
//
// https://github.com/rpm-software-management/yum/blob/043e869b08126c1b24e392f809c9f6871344c60d/rpmUtils/miscutils.py#L301
func splitFileName(filename string) (name, ver, rel string, err error) {
	filename = strings.TrimSuffix(filename, ".rpm")

	archIndex := strings.LastIndex(filename, ".")
	if archIndex == -1 {
		return "", "", "", errUnexpectedNameFormat
	}

	relIndex := strings.LastIndex(filename[:archIndex], "-")
	if relIndex == -1 {
		return "", "", "", errUnexpectedNameFormat
	}
	rel = filename[relIndex+1 : archIndex]

	verIndex := strings.LastIndex(filename[:relIndex], "-")
	if verIndex == -1 {
		return "", "", "", errUnexpectedNameFormat
	}
	ver = filename[verIndex+1 : relIndex]

	name = filename[:verIndex]
	return name, ver, rel, nil
}

// copyRpmdb copies the rpm database at path in root into a new directory, and
// returns the directory and the copy. go-rpmdb reads a SQLite database without
// its write-ahead log, so the copy has the log folded in.
func copyRpmdb(ctx context.Context, root *os.Root, path string) (dir, db string, err error) {
	tmp, err := os.MkdirTemp("", "rpmdb-")
	if err != nil {
		return "", "", fmt.Errorf("failed to create temp dir: %w", err)
	}
	defer func() {
		if err != nil {
			os.RemoveAll(tmp)
		}
	}()

	db = filepath.Join(tmp, filepath.Base(path))
	wal := path + "-wal"
	for range maxRpmdbCopies {
		before := [2]fileState{statFile(root, path), statFile(root, wal)}
		if err := os.Remove(db + "-wal"); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return "", "", err
		}
		logged := true
		if err := copyFile(root, wal, db+"-wal"); errors.Is(err, fs.ErrNotExist) {
			logged = false
		} else if err != nil {
			return "", "", err
		}
		if err := copyFile(root, path, db); err != nil {
			return "", "", err
		}
		testHookRpmdbCopied()

		// A checkpoint between the two copies would mix their states.
		if [2]fileState{statFile(root, path), statFile(root, wal)} != before {
			continue
		}
		if logged {
			if err := foldWAL(ctx, db, db+"-wal"); err != nil {
				return "", "", fmt.Errorf("failed to fold the write-ahead log of %s: %w", path, err)
			}
		}
		return tmp, db, nil
	}
	return "", "", fmt.Errorf("rpm database %s kept changing while copied", path)
}

// removeRpmdbCopy removes dir, where copyRpmdb copied an rpm database, and
// truncates its files first, as a file still open keeps its blocks.
func removeRpmdbCopy(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		seclog.Debugf("failed to list the rpm database copy %s: %v", dir, err)
	}
	for _, entry := range entries {
		// The seccomp profile the Operator gives system-probe denies
		// truncate, so the file truncates through openat with O_TRUNC.
		f, err := os.OpenFile(filepath.Join(dir, entry.Name()), os.O_WRONLY|os.O_TRUNC, 0)
		if err != nil {
			seclog.Debugf("failed to truncate the rpm database copy %s: %v", entry.Name(), err)
			continue
		}
		f.Close()
	}
	os.RemoveAll(dir)
}

// fileState is the size and modification time of a file, which a write to the
// file changes, zero for a missing file.
type fileState struct {
	size  int64
	mtime int64
}

func statFile(root *os.Root, path string) fileState {
	info, err := root.Stat(path)
	if err != nil {
		return fileState{}
	}
	return fileState{info.Size(), info.ModTime().UnixNano()}
}

// The SQLite write-ahead log format, https://www.sqlite.org/fileformat2.html#walformat.
const (
	walMagic           = 0x377f0682 // the low bit gives the byte order of the checksums
	walVersion         = 3007000
	walHeaderSize      = 32
	walFrameHeaderSize = 24
)

// walIndex locates the pages of the transactions committed to a SQLite
// write-ahead log.
type walIndex struct {
	pageSize int64
	npage    uint32           // database size in pages after the last commit
	frames   map[uint32]int64 // offset in the log of the last version of each page of the database
}

// A walPage is the version of a page that a frame of the log holds.
type walPage struct {
	pgno uint32
	off  int64
}

// readWALIndex reads the SQLite write-ahead log r up to its first invalid frame,
// as SQLite recovers a log. A log without a valid commit gives npage 0.
func readWALIndex(ctx context.Context, r io.ReaderAt) (walIndex, error) {
	be := binary.BigEndian
	hdr := make([]byte, walHeaderSize)
	if n, err := r.ReadAt(hdr, 0); n < len(hdr) {
		if errors.Is(err, io.EOF) {
			return walIndex{}, nil
		}
		return walIndex{}, err
	}
	magic, pageSize := be.Uint32(hdr), be.Uint32(hdr[8:])
	if magic&^1 != walMagic || be.Uint32(hdr[4:]) != walVersion ||
		pageSize < 512 || pageSize > 65536 || pageSize&(pageSize-1) != 0 {
		return walIndex{}, nil
	}
	order := binary.ByteOrder(binary.LittleEndian)
	if magic&1 != 0 {
		order = be
	}
	s0, s1 := walChecksum(order, 0, 0, hdr[:24])
	if s0 != be.Uint32(hdr[24:]) || s1 != be.Uint32(hdr[28:]) {
		return walIndex{}, nil
	}

	idx := walIndex{pageSize: int64(pageSize), frames: make(map[uint32]int64)}
	var pending []walPage
	frame := make([]byte, walFrameHeaderSize+pageSize)
	for off := int64(walHeaderSize); ; off += int64(len(frame)) {
		if err := ctx.Err(); err != nil {
			return walIndex{}, err
		}
		if n, err := r.ReadAt(frame, off); n < len(frame) {
			if errors.Is(err, io.EOF) {
				break
			}
			return walIndex{}, err
		}
		pgno := be.Uint32(frame)
		if pgno == 0 || !bytes.Equal(frame[8:16], hdr[16:24]) {
			break
		}
		s0, s1 = walChecksum(order, s0, s1, frame[:8])
		s0, s1 = walChecksum(order, s0, s1, frame[walFrameHeaderSize:])
		if s0 != be.Uint32(frame[16:]) || s1 != be.Uint32(frame[20:]) {
			break
		}
		pending = append(pending, walPage{pgno, off + walFrameHeaderSize})
		if npage := be.Uint32(frame[4:]); npage != 0 {
			for _, p := range pending {
				idx.frames[p.pgno] = p.off
			}
			pending = pending[:0]
			idx.npage = npage
		}
	}
	maps.DeleteFunc(idx.frames, func(pgno uint32, _ int64) bool { return pgno > idx.npage })
	return idx, nil
}

// walChecksum continues the checksum s0, s1 of a SQLite write-ahead log over b,
// read as 32-bit words in order.
func walChecksum(order binary.ByteOrder, s0, s1 uint32, b []byte) (uint32, uint32) {
	for ; len(b) >= 8; b = b[8:] {
		s0 += order.Uint32(b) + s1
		s1 += order.Uint32(b[4:]) + s0
	}
	return s0, s1
}

// foldWAL writes into the SQLite database file at dbPath the pages of the
// transactions committed to its write-ahead log at walPath, as a checkpoint does.
func foldWAL(ctx context.Context, dbPath, walPath string) error {
	wal, err := os.Open(walPath)
	if err != nil {
		return err
	}
	defer wal.Close()
	idx, err := readWALIndex(ctx, wal)
	if err != nil || idx.npage == 0 {
		return err
	}
	size := int64(idx.npage) * idx.pageSize
	if size > maxRpmdbSize {
		return errFileSize
	}

	db, err := os.OpenFile(dbPath, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer db.Close()

	// The seccomp profile the Helm chart gives system-probe denies pwrite64,
	// which WriteAt calls, so the pages go out with Seek and Write.
	page := make([]byte, idx.pageSize)
	for pgno, off := range idx.frames {
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, err := wal.ReadAt(page, off); err != nil {
			return err
		}
		if _, err := db.Seek(int64(pgno-1)*idx.pageSize, io.SeekStart); err != nil {
			return err
		}
		if _, err := db.Write(page); err != nil {
			return err
		}
	}
	if err := db.Truncate(size); err != nil {
		return err
	}
	return db.Close()
}

// copyFile copies the regular file at src in root, of at most maxRpmdbSize
// bytes, to dst.
func copyFile(root *os.Root, src, dst string) error {
	srcFile, err := openRegular(root, src, maxRpmdbSize)
	if err != nil {
		return fmt.Errorf("failed to open source file %s: %w", src, err)
	}
	defer srcFile.Close()
	return copyTo(srcFile, src, dst)
}

// copyTo copies srcFile, the database file at src, to the new file dst.
func copyTo(srcFile *dbFile, src, dst string) (err error) {
	dstFile, err := os.Create(dst)
	if err != nil {
		return fmt.Errorf("failed to create %s: %w", dst, err)
	}
	defer dstFile.Close()

	if _, err = io.Copy(dstFile, &srcFile.LimitedReader); err != nil {
		return fmt.Errorf("failed to copy source file %s to %s: %w", src, dst, err)
	}

	// important to handle close errors when writing to a file
	if err = dstFile.Sync(); err != nil {
		return fmt.Errorf("failed to sync %s: %w", dst, err)
	}
	if err = dstFile.Close(); err != nil {
		return fmt.Errorf("failed to close %s: %w", dst, err)
	}
	return nil
}
