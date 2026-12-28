// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

// Package collectorv2 holds sbom related files
package collectorv2

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/textproto"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	debVersion "github.com/knqyf263/go-deb-version"

	sbomtypes "github.com/DataDog/datadog-agent/pkg/security/resolvers/sbom/types"
)

type dpkgScanner struct {
}

func (s *dpkgScanner) Name() string {
	return "dpkg"
}

func (s *dpkgScanner) ListPackages(ctx context.Context, root *os.Root) ([]sbomtypes.PackageWithInstalledFiles, error) {
	b := newBudget()
	defer b.logRest(s.Name())

	pkgs, err := s.listInstalledPkgs(ctx, root, b)
	if err != nil {
		return nil, err
	}

	installedFiles, err := s.listInstalledFiles(ctx, root, b)
	if err != nil {
		return nil, err
	}

	pkgsWithFiles := make([]sbomtypes.PackageWithInstalledFiles, 0, len(pkgs))
	for _, pkg := range pkgs {
		pkgsWithFiles = append(pkgsWithFiles, sbomtypes.PackageWithInstalledFiles{
			Package:        pkg,
			InstalledFiles: installedFiles[pkg.Name],
		})
		// The entries of the architectures of a package share its files, and
		// the index gives a file to the first package that lists it.
		delete(installedFiles, pkg.Name)
	}

	return pkgsWithFiles, nil
}

const statusPath = "var/lib/dpkg/status"
const statusDPath = "var/lib/dpkg/status.d/"
const infoPath = "var/lib/dpkg/info/"
const diversionsPath = "var/lib/dpkg/diversions"
const readDirBatchSize = 32
const md5sumsSuffix = ".md5sums"
const listSuffix = ".list"

func (s *dpkgScanner) listInstalledPkgs(ctx context.Context, root *os.Root, b *budget) ([]sbomtypes.Package, error) {
	pkgs, err := s.parseStatusFile(ctx, root, statusPath, b)
	if err != nil {
		return nil, fmt.Errorf("failed to parse dpkg status file (%s): %w", statusPath, err)
	}

	statusDDir, err := openDir(root, statusDPath)
	if err != nil {
		if os.IsNotExist(err) {
			return pkgs, nil
		}
		return nil, fmt.Errorf("failed to open dpkg status.d directory (%s): %w", statusDPath, err)
	}
	defer statusDDir.Close()

	// Docker Hardened Images record each package in both status and status.d.
	// The index credits a file to one record, so skip the copies in status.d.
	inStatus := make(map[sbomtypes.Package]bool, len(pkgs))
	for _, pkg := range pkgs {
		inStatus[nameVersion(pkg)] = true
	}

	for {
		statusFiles, err := statusDDir.ReadDir(readDirBatchSize)
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, fmt.Errorf("failed to read dpkg status.d directory (%s): %w", statusDPath, err)
		}

		for _, statusFile := range statusFiles {
			if err := ctx.Err(); err != nil {
				b.warnf("stopped reading %s: %v", statusDPath, err)
				return pkgs, nil
			}
			// on distroless images, there are some md5sums files in the status.d directory
			// ignore them
			if strings.HasSuffix(statusFile.Name(), md5sumsSuffix) {
				continue
			}

			fullPath := filepath.Join(statusDPath, statusFile.Name())
			records, err := s.parseStatusFile(ctx, root, fullPath, b)
			if err != nil {
				b.warnf("failed to parse dpkg status file (%s): %v", fullPath, err)
				continue
			}
			for _, pkg := range records {
				if !inStatus[nameVersion(pkg)] {
					pkgs = append(pkgs, pkg)
				}
			}
		}
	}

	return pkgs, nil
}

// nameVersion returns pkg reduced to its name and version.
func nameVersion(pkg sbomtypes.Package) sbomtypes.Package {
	return sbomtypes.Package{Name: pkg.Name, Epoch: pkg.Epoch, Version: pkg.Version, Release: pkg.Release}
}

func (s *dpkgScanner) listInstalledFiles(ctx context.Context, root *os.Root, b *budget) (map[string][]string, error) {
	// first with the main info dir
	installedFilesInfo, err := s.listInstalledFilesFromDir(ctx, root, infoPath, b)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	// then with the status.d dir for distroless
	installedFilesStatus, err := s.listInstalledFilesFromDir(ctx, root, statusDPath, b)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}

	// merge both maps, info dir has priority
	res := make(map[string][]string, len(installedFilesInfo)+len(installedFilesStatus))
	maps.Copy(res, installedFilesStatus)
	maps.Copy(res, installedFilesInfo)

	diversions := s.readDiversions(root, b)
	for pkg, files := range res {
		kept := files[:0]
		for _, file := range files {
			if d, ok := diversions[file]; ok && d.pkg != pkg {
				if !b.take(len(d.to)) {
					continue // the file of pkg is at d.to
				}
				file = d.to
			}
			kept = append(kept, file)
		}
		res[pkg] = kept
	}
	return res, nil
}

// diversion holds the path where dpkg installs the files that packages other
// than pkg ship at a diverted path. pkg is ":" for a local diversion.
type diversion struct {
	to, pkg string
}

// readDiversions returns the dpkg diversions by path. The database holds three
// lines for each: the path, its new name and the diverting package.
func (s *dpkgScanner) readDiversions(root *os.Root, b *budget) map[string]diversion {
	f, err := openRegular(root, diversionsPath, maxTextSize)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			b.warnf("failed to open dpkg diversions (%s): %v", diversionsPath, err)
		}
		return nil
	}
	defer f.Close()

	lines, err := readLines(f)
	if err != nil {
		b.warnf("failed to scan %s: %v", diversionsPath, err)
	}

	diversions := make(map[string]diversion, len(lines)/3)
	for i := 0; i+2 < len(lines); i += 3 {
		diversions[lines[i]] = diversion{to: lines[i+1], pkg: lines[i+2]}
	}
	return diversions
}

var errTooManyLines = errors.New("too many lines")

// readLines returns the lines of r, up to an error.
func readLines(r io.Reader) ([]string, error) {
	var lines []string
	b := newBudget()
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		if !b.take(fileCost + len(scanner.Bytes())) {
			return lines, errTooManyLines
		}
		lines = append(lines, scanner.Text())
	}
	return lines, scanner.Err()
}

func (s *dpkgScanner) listInstalledFilesFromDir(ctx context.Context, root *os.Root, baseDir string, b *budget) (map[string][]string, error) {
	infoDir, err := openDir(root, baseDir)
	if err != nil {
		return nil, err
	}
	defer infoDir.Close()

	res := make(map[string][]string)

	for {
		infoFiles, err := infoDir.ReadDir(readDirBatchSize)
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, fmt.Errorf("failed to read dpkg info directory (%s): %w", baseDir, err)
		}

		for _, infoFile := range infoFiles {
			if err := ctx.Err(); err != nil {
				b.warnf("stopped reading %s: %v", baseDir, err)
				return res, nil
			}
			fileName := infoFile.Name()
			if !strings.HasSuffix(fileName, md5sumsSuffix) || !b.take(pkgCost+len(fileName)) {
				continue
			}
			infoName := strings.TrimSuffix(fileName, md5sumsSuffix)
			pkgName := infoName
			// dpkg info files for multiarch packages are named "pkg:arch.md5sums"
			// but the Package: field in the status file is unqualified ("pkg"), so strip the arch suffix.
			if i := strings.LastIndex(pkgName, ":"); i >= 0 {
				pkgName = pkgName[:i]
			}

			installedFiles, err := s.parseInfoFile(root, filepath.Join(baseDir, fileName), b)
			if err != nil {
				if !errors.Is(err, os.ErrNotExist) {
					b.warnf("failed to parse dpkg info file (%s): %v", fileName, err)
				}
				continue
			}

			// The list drops the files another package took over, which md5sums
			// keeps. An image minimizer may leave a list empty.
			listed, err := s.parseListFile(root, filepath.Join(baseDir, infoName+listSuffix))
			if err != nil {
				if !errors.Is(err, os.ErrNotExist) {
					b.warnf("failed to parse dpkg list file (%s): %v", infoName+listSuffix, err)
				}
			} else if len(listed) > 0 {
				installedFiles = slices.DeleteFunc(installedFiles, func(file string) bool {
					_, ok := listed[file]
					return !ok
				})
			}

			res[pkgName] = append(res[pkgName], installedFiles...)
		}
	}

	return res, nil
}

func (s *dpkgScanner) parseInfoFile(root *os.Root, path string, b *budget) ([]string, error) {
	f, err := openRegular(root, path, maxTextSize)
	if err != nil {

		return nil, fmt.Errorf("failed to open dpkg info file (%s): %w", path, err)
	}
	defer f.Close()

	var installedFiles []string

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		// according to the doc the md5sums file are formatted as:
		// <md5sum><2 spaces><path>
		// https: //man7.org/linux/man-pages/man5/deb-md5sums.5.html
		// but some files have a single space, especially mongodb-database-tools
		// so we cut on the first space and then trim the path
		_, installedPath, _ := strings.Cut(scanner.Text(), " ")
		installedPath = strings.TrimSpace(installedPath)
		if installedPath == "" {
			continue
		}
		// nfpm writes ./usr/bin/x where dpkg writes usr/bin/x
		installedPath = filepath.Clean("/" + installedPath)
		if !isDoc(installedPath) && b.take(fileCost+len(installedPath)) {
			installedFiles = append(installedFiles, installedPath)
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("failed to scan %s: %w", path, err)
	}

	return installedFiles, nil
}

// parseListFile returns the set of paths in a dpkg .list file.
func (s *dpkgScanner) parseListFile(root *os.Root, path string) (map[string]struct{}, error) {
	f, err := openRegular(root, path, maxTextSize)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	lines, err := readLines(f)
	if err != nil {
		return nil, err
	}
	listed := make(map[string]struct{}, len(lines))
	for _, line := range lines {
		listed[line] = struct{}{}
	}
	return listed, nil
}

var dpkgSrcCaptureRegexp = regexp.MustCompile(`([^\s]*)(?: \((.*)\))?`)

func (s *dpkgScanner) parseStatusFile(ctx context.Context, root *os.Root, path string, b *budget) ([]sbomtypes.Package, error) {
	f, err := openRegular(root, path, maxTextSize)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()

	var pkgs []sbomtypes.Package

	var malformed int
	var first error
	scanner := newDPKGStatusScanner(f)
	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			b.warnf("stopped reading %s past %d packages: %v", path, len(pkgs), err)
			break
		}
		header, err := scanner.Header()
		if !errors.Is(err, io.EOF) && err != nil {
			if malformed == 0 {
				first = err
			}
			malformed++
			continue
		}

		if !isInstalledFromStatus(header.Get("Status")) {
			continue
		}

		pkg := sbomtypes.Package{
			Name:    header.Get("Package"),
			Version: header.Get("Version"),
		}
		if pkg.Name == "" || pkg.Version == "" {
			continue
		}
		src := header.Get("Source")
		if !b.take(pkgCost + len(pkg.Name) + len(pkg.Version) + len(src)) {
			continue
		}

		if src != "" {
			matches := dpkgSrcCaptureRegexp.FindStringSubmatch(src)
			if matches != nil {
				// name would be in matches[1], but we don't use it for now
				pkg.SrcVersion = strings.TrimSpace(matches[2])
			}
		}

		if pkg.SrcVersion == "" {
			pkg.SrcVersion = pkg.Version
		}

		if v, err := debVersion.NewVersion(pkg.Version); err != nil {
			b.warnf("failed to parse dpkg package version, filepath=%s, package=%.80s, version=%.80s: %.80v", path, pkg.Name, pkg.Version, err)
		} else {
			pkg.Version = v.Version()
			pkg.Epoch = v.Epoch()
			pkg.Release = v.Revision()
		}

		if v, err := debVersion.NewVersion(pkg.SrcVersion); err != nil {
			b.warnf("failed to parse dpkg package source version, filepath=%s, package=%.80s, version=%.80s: %.80v", path, pkg.Name, pkg.SrcVersion, err)
		} else {
			pkg.SrcVersion = v.Version()
			pkg.SrcEpoch = v.Epoch()
			pkg.SrcRelease = v.Revision()
		}

		pkgs = append(pkgs, pkg)
	}

	if malformed > 0 {
		b.warnf("skipped %d malformed records of %s, the first: %.80s", malformed, path, first)
	}
	if err := scanner.Err(); err != nil {
		b.warnf("failed to scan %s past %d packages: %v", path, len(pkgs), err)
	}

	return pkgs, nil
}

type dpkgStatusScanner struct {
	*bufio.Scanner
	record bytes.Reader
	lines  *bufio.Reader // reads record
}

// newDPKGStatusScanner returns a new scanner that splits on empty lines.
func newDPKGStatusScanner(r io.Reader) *dpkgStatusScanner {
	s := bufio.NewScanner(r)
	// A stanza lists every conffile of its package, and Trivy reads stanzas of
	// up to 256 KiB, so the index lists the packages the image SBOM lists.
	s.Buffer(make([]byte, 0, 64*1024), 1<<20)

	s.Split(emptyLineSplit)
	return &dpkgStatusScanner{Scanner: s, lines: bufio.NewReader(nil)}
}

// Scan advances the scanner to the next token.
func (s *dpkgStatusScanner) Scan() bool {
	return s.Scanner.Scan()
}

// Header returns the MIME header of the current scan.
func (s *dpkgStatusScanner) Header() (textproto.MIMEHeader, error) {
	s.record.Reset(s.Bytes())
	s.lines.Reset(&s.record)
	return textproto.NewReader(s.lines).ReadMIMEHeader()
}

// emptyLineSplit is a bufio.SplitFunc that splits on empty lines.
func emptyLineSplit(data []byte, atEOF bool) (advance int, token []byte, err error) {
	if atEOF && len(data) == 0 {
		return 0, nil, nil
	}

	if i := bytes.Index(data, []byte("\n\n")); i >= 0 {
		// We have a full empty line terminated block.
		return i + 2, data[0:i], nil
	}

	if atEOF {
		// Return the rest of the data if we're at EOF.
		return len(data), data, nil
	}

	return
}

func isInstalledFromStatus(status string) bool {
	for ss := range strings.FieldsSeq(status) {
		if ss == "deinstall" || ss == "purge" {
			return false
		}
	}
	return true
}
