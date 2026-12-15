// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build darwin

package software

import (
	"bytes"
	"context"
	"debug/macho"
	"encoding/binary"
	"errors"
	"io"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	gocache "github.com/patrickmn/go-cache"
)

// Mach-O header values that debug/macho does not export, and read limits. Only
// main executables (macho.TypeExec) are reported: dylibs, bundles and kexts share
// the magic but not the file type.
const (
	machoCPUArch64           = 0x01000000 // CPU_ARCH_ABI64
	machoMaxFatArches        = 8          // Java class files share the fat magic with a larger count
	machoFileHeaderSize      = 28         // binary size of macho.FileHeader
	machoFileHeader64Size    = 32         // a 64-bit header adds a reserved field
	fatArchHeaderSize        = 20         // binary size of macho.FatArchHeader
	machoMaxLoadCommandsSize = 1 << 20    // real executables use well under 100 KiB
	machoMaxInfoPlistSize    = 64 << 10   // embedded Info.plist files are a few KiB
)

func newPlatformPathScanner(existing []Entry, deadline time.Time) pathScanner {
	return newDarwinPathScanner(existing, "/var/db/receipts", deadline)
}

// darwinPathScanner applies the macOS rules: .app bundles are reported through the
// applications code, and loose files only when they are Mach-O main executables.
type darwinPathScanner struct {
	// appPaths holds the install paths of reported apps, as reported and resolved.
	appPaths map[string]struct{}
	// homebrewDirs holds the resolved Cellar and Caskroom directories of
	// reported Homebrew entries.
	homebrewDirs []string
	// macPorts holds the MacPorts installations that existing entries come from.
	macPorts []*macPortsFiles

	receiptsDir string
	// reportedPkgs holds the package IDs that existing entries report: receipts
	// the receipt collector kept, and packages linked to a reported app.
	reportedPkgs map[string]struct{}
	// receiptFiles maps absolute executable paths listed in the BOM of a reported
	// package to that package. Loaded on first use only.
	receiptFiles     map[string]string
	receiptFilesOnce sync.Once
	deadline         time.Time

	plistData map[*Entry]map[string]string
}

func newDarwinPathScanner(existing []Entry, receiptsDir string, deadline time.Time) *darwinPathScanner {
	s := &darwinPathScanner{
		appPaths:     make(map[string]struct{}),
		receiptsDir:  receiptsDir,
		reportedPkgs: make(map[string]struct{}),
		deadline:     deadline,
		plistData:    make(map[*Entry]map[string]string),
	}
	macPortsPrefixes := make(map[string]struct{})
	for _, e := range existing {
		if e.Source == softwareTypePkg && e.ProductCode != "" {
			s.reportedPkgs[e.ProductCode] = struct{}{}
		}
		if e.PkgID != "" {
			s.reportedPkgs[e.PkgID] = struct{}{}
		}
		if e.InstallPath == "" {
			continue
		}
		switch e.Source {
		case softwareTypeApp, softwareTypeMAS, softwareTypeSystemApp:
			s.appPaths[e.InstallPath] = struct{}{}
			if resolved, err := filepath.EvalSymlinks(e.InstallPath); err == nil {
				s.appPaths[resolved] = struct{}{}
			}
		case softwareTypeHomebrew:
			dir := e.InstallPath
			if resolved, err := filepath.EvalSymlinks(dir); err == nil {
				dir = resolved
			}
			s.homebrewDirs = append(s.homebrewDirs, dir)
		case softwareTypeMacPorts:
			if prefix := macPortsPrefix(e.InstallPath); prefix != "" {
				if _, ok := macPortsPrefixes[prefix]; !ok {
					macPortsPrefixes[prefix] = struct{}{}
					s.macPorts = append(s.macPorts, newMacPortsFiles(prefix))
				}
			}
		}
	}
	return s
}

func (s *darwinPathScanner) isBundle(name string) bool {
	return strings.HasSuffix(name, ".app")
}

func (s *darwinPathScanner) bundleEntry(path string) (*Entry, *Warning) {
	ctx, cancel := deadlineContext(s.deadline)
	defer cancel()
	e, plistData, warning := buildAppBundleEntry(ctx, path, darwinUserForPath(path))
	if ctx.Err() != nil {
		// The walk drops the item anyway, and reports why.
		return nil, nil
	}
	if e != nil {
		s.plistData[e] = plistData
	}
	return e, warning
}

func (s *darwinPathScanner) candidate(_ string, info fs.FileInfo) bool {
	return info.Mode().Perm()&0o111 != 0
}

func (s *darwinPathScanner) executableEntry(path string, info fs.FileInfo) *Entry {
	is64Bit, ok := readMachOExecutable(path)
	if !ok {
		return nil
	}
	return &Entry{
		DisplayName: filepath.Base(path),
		ProductCode: path,
		InstallDate: info.ModTime().UTC().Format(time.RFC3339),
		Source:      softwareTypeApp,
		Status:      statusInstalled,
		Is64Bit:     is64Bit,
		InstallPath: path,
		UserSID:     darwinUserForPath(path),
	}
}

func (s *darwinPathScanner) ownedByPath(resolvedPath string, bundle bool) bool {
	// The bundle is the unit of inventory: a bundle or file nested inside another
	// bundle belongs to that bundle.
	if hasBundleAncestor(resolvedPath, ".app") {
		return true
	}
	if _, reported := s.appPaths[resolvedPath]; bundle && reported {
		return true
	}
	for _, dir := range s.homebrewDirs {
		if isUnderDir(resolvedPath, dir) {
			return true
		}
	}
	return false
}

func (s *darwinPathScanner) owned(resolvedPath string) bool {
	for _, ports := range s.macPorts {
		if ports.activeFile(resolvedPath) {
			return true
		}
	}
	s.receiptFilesOnce.Do(func() {
		s.receiptFiles = receiptExecutableOwners(s.receiptsDir, s.reportedPkgs, s.deadline)
	})
	_, listed := s.receiptFiles[resolvedPath]
	return listed
}

func (s *darwinPathScanner) key(path string) string {
	return path
}

func (s *darwinPathScanner) followFileLinks() bool {
	return true
}

// descend stays on the filesystem of the configured path, which keeps the walk off
// network volumes and autofs mounts that sit below it.
func (s *darwinPathScanner) descend(root, dir fs.FileInfo) bool {
	rootStat, ok1 := root.Sys().(*syscall.Stat_t)
	dirStat, ok2 := dir.Sys().(*syscall.Stat_t)
	if !ok1 || !ok2 {
		return true
	}
	return rootStat.Dev == dirStat.Dev
}

func (s *darwinPathScanner) accessWarning(path string, err error) *Warning {
	if errors.Is(err, fs.ErrPermission) {
		return warnf("additional path %s: %v; grant Full Disk Access to system-probe to scan privacy-protected folders", path, err)
	}
	return warnf("additional path %s: %v", path, err)
}

// close releases the walk's resources even when a stalled walk finishes too late
// for the collector to read metadata.
func (s *darwinPathScanner) close() {
	for _, ports := range s.macPorts {
		ports.close()
	}
}

// finish reads the embedded Info.plist of loose executables until deadline, and looks
// bundles up in the receipt index. Publishers come from plist data already read.
func (s *darwinPathScanner) finish(entries []*Entry, deadline time.Time) int {
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	var publishers []entryWithPath
	incomplete := 0
	for _, e := range entries {
		path := e.InstallPath
		plistData, isBundle := s.plistData[e]
		if !isBundle {
			embedded, ok := readBefore(ctx.Done(), &metadataReadInFlight, func() map[string]string { return readEmbeddedInfoPlist(path) })
			if !ok {
				incomplete++
			} else if embedded != nil {
				e.Version = bundleVersion(embedded)
				publishers = append(publishers, entryWithPath{entry: e, path: path, plistData: embedded})
			}
			continue
		}
		publishers = append(publishers, entryWithPath{entry: e, path: path, plistData: plistData})
		// The receipt index only holds apps under /Applications and /Users. Only the
		// applications collector builds it: a build abandoned at the deadline would keep
		// the index and BOM cache locks, and stall the next collection's collectors.
		if appNeedsPkgLookup(e) && (strings.HasPrefix(path, "/Applications/") || strings.HasPrefix(path, "/Users/")) {
			if pkgID, _ := getGlobalAppToPkgIndex().cachedPkgForApp(path); pkgID != "" {
				e.InstallSource = installSourcePkg
				e.PkgID = pkgID
			}
		}
	}
	populatePublishersParallel(publishers)
	return incomplete
}

// darwinUserForPath returns the account name when path is inside a local user's
// home directory, matching how ~/Applications apps are reported.
func darwinUserForPath(path string) string {
	rest, ok := strings.CutPrefix(path, "/Users/")
	if !ok {
		return ""
	}
	name, _, hasMore := strings.Cut(rest, "/")
	if !hasMore || !isLocalUserDirName(name) {
		return ""
	}
	return name
}

// readMachOExecutable reads the header of path and reports whether it is a thin
// Mach-O main executable or a plausible fat binary, and whether it is 64-bit.
func readMachOExecutable(path string) (is64Bit bool, ok bool) {
	f, _, err := openRegularFile(path)
	if err != nil {
		return false, false
	}
	defer f.Close()

	return parseMachOExecutable(f)
}

// parseMachOExecutable classifies the Mach-O header at the start of r. For a fat
// binary the first architecture's header decides whether it is a main executable,
// and the binary is 64-bit when any architecture is.
//
// Only the headers are read: macho.NewFile and macho.NewFatFile also load every
// load command and the symbol table, which is too much for a walk over thousands
// of files.
func parseMachOExecutable(r io.ReaderAt) (is64Bit bool, ok bool) {
	arches, ok := readFatArches(r)
	if !ok {
		return false, false
	}
	if arches == nil {
		return thinMachOExecutable(r, 0)
	}
	for _, arch := range arches {
		if arch.Cpu&machoCPUArch64 != 0 {
			is64Bit = true
		}
	}
	if _, isExecutable := thinMachOExecutable(r, int64(arches[0].Offset)); !isExecutable {
		return false, false
	}
	return is64Bit, true
}

// readFatArches returns the architectures of a fat binary, or nil for a thin file.
// ok is false when the file is too short or the fat header is implausible.
func readFatArches(r io.ReaderAt) (arches []macho.FatArchHeader, ok bool) {
	var fat struct {
		Magic uint32
		Count uint32
	}
	if err := binary.Read(io.NewSectionReader(r, 0, 8), binary.BigEndian, &fat); err != nil {
		return nil, false
	}
	if fat.Magic != macho.MagicFat {
		return nil, true
	}
	if fat.Count < 1 || fat.Count > machoMaxFatArches {
		return nil, false
	}
	arches = make([]macho.FatArchHeader, fat.Count)
	if err := binary.Read(io.NewSectionReader(r, 8, int64(fatArchHeaderSize)*int64(fat.Count)), binary.BigEndian, arches); err != nil {
		return nil, false
	}
	return arches, true
}

// thinMachOExecutable classifies the single-architecture Mach-O header at offset.
func thinMachOExecutable(r io.ReaderAt, offset int64) (is64Bit bool, ok bool) {
	header, _, ok := readThinHeader(r, offset)
	if !ok {
		return false, false
	}
	return header.Magic == macho.Magic64, header.Type == macho.TypeExec
}

// readThinHeader reads the single-architecture Mach-O header at offset, in either
// byte order, and returns the byte order the rest of the slice uses.
func readThinHeader(r io.ReaderAt, offset int64) (macho.FileHeader, binary.ByteOrder, bool) {
	raw := make([]byte, machoFileHeaderSize)
	if _, err := r.ReadAt(raw, offset); err != nil {
		return macho.FileHeader{}, nil, false
	}
	for _, order := range []binary.ByteOrder{binary.BigEndian, binary.LittleEndian} {
		var header macho.FileHeader
		if err := binary.Read(bytes.NewReader(raw), order, &header); err != nil {
			return macho.FileHeader{}, nil, false
		}
		if header.Magic == macho.Magic32 || header.Magic == macho.Magic64 {
			return header, order, true
		}
	}
	return macho.FileHeader{}, nil, false
}

// readEmbeddedInfoPlist returns the Info.plist embedded in the executable at path,
// or nil when it has none. Vendor command-line tools such as jamf or santactl
// carry one, with the same version, identifier and copyright keys as a bundle.
func readEmbeddedInfoPlist(path string) map[string]string {
	f, _, err := openRegularFile(path)
	if err != nil {
		return nil
	}
	defer f.Close()

	data := embeddedInfoPlist(f)
	if data == nil {
		return nil
	}
	plistData, err := parsePlistData(data)
	if err != nil || len(plistData) == 0 {
		return nil
	}
	return plistData
}

// embeddedInfoPlist returns the __TEXT,__info_plist section of a 64-bit Mach-O
// file, from the first architecture of a fat binary. Only the load commands and
// the section are read: macho.NewFile also loads the symbol table.
func embeddedInfoPlist(r io.ReaderAt) []byte {
	arches, ok := readFatArches(r)
	if !ok {
		return nil
	}
	var base int64
	if len(arches) > 0 {
		base = int64(arches[0].Offset)
	}
	header, order, ok := readThinHeader(r, base)
	if !ok || header.Magic != macho.Magic64 || header.Cmdsz > machoMaxLoadCommandsSize {
		return nil
	}
	cmds := make([]byte, header.Cmdsz)
	if _, err := r.ReadAt(cmds, base+machoFileHeader64Size); err != nil {
		return nil
	}

	segmentSize := binary.Size(macho.Segment64{})
	sectionSize := binary.Size(macho.Section64{})
	for i := uint32(0); i < header.Ncmd && len(cmds) >= 8; i++ {
		cmdSize := order.Uint32(cmds[4:8])
		if cmdSize < 8 || uint64(cmdSize) > uint64(len(cmds)) {
			return nil
		}
		cmd := cmds[:cmdSize]
		cmds = cmds[cmdSize:]
		if macho.LoadCmd(order.Uint32(cmd[0:4])) != macho.LoadCmdSegment64 || len(cmd) < segmentSize {
			continue
		}
		var segment macho.Segment64
		if err := binary.Read(bytes.NewReader(cmd), order, &segment); err != nil || machoName(segment.Name) != "__TEXT" {
			continue
		}
		sections := cmd[segmentSize:]
		for j := uint32(0); j < segment.Nsect && len(sections) >= sectionSize; j++ {
			var section macho.Section64
			if err := binary.Read(bytes.NewReader(sections[:sectionSize]), order, &section); err != nil {
				return nil
			}
			sections = sections[sectionSize:]
			if machoName(section.Name) != "__info_plist" {
				continue
			}
			if section.Size == 0 || section.Size > machoMaxInfoPlistSize {
				return nil
			}
			data := make([]byte, section.Size)
			if _, err := r.ReadAt(data, base+int64(section.Offset)); err != nil {
				return nil
			}
			return data
		}
		return nil
	}
	return nil
}

// machoName returns a segment or section name without its NUL padding.
func machoName(name [16]byte) string {
	return string(bytes.TrimRight(name[:], "\x00"))
}

var (
	// bomExecCache holds, per BOM file, the executable file paths it lists outside
	// .app bundles, relative to the receipt prefix. The list does not depend on the
	// configured paths, so one cache entry serves every configuration. Entries
	// expire after defaultBomCacheTTL; the keys are the receipts on disk, so there
	// is no janitor.
	bomExecCache     = gocache.New(defaultBomCacheTTL, 0)
	lsbomExecFetcher = lsbomExecutables // test seam for hermetic tests
)

// receiptExecutableOwners maps the absolute path of every executable file listed in
// the BOM of a reported receipt, outside .app bundles, to the package that
// installed it. Receipts that no existing entry reports are left out: the receipt
// collector drops some, and their files are then reported by no one. A path whose
// directory goes through a symlink (/var is /private/var) is also mapped under its
// resolved directory, the form the walk uses. BOMs not listed by deadline are left
// out.
func receiptExecutableOwners(receiptsDir string, reported map[string]struct{}, deadline time.Time) map[string]string {
	ctx, cancel := deadlineContext(deadline)
	defer cancel()
	items, _ := listReceiptBoms(ctx, receiptsDir)
	owners := make(map[string]string)
	resolvedDirs := make(map[string]string)
	for _, item := range items {
		if ctx.Err() != nil {
			break
		}
		if _, ok := reported[item.pkgID]; !ok {
			continue
		}
		base := normalizePrefixPath(item.prefixPath)
		if base == "" {
			base = "/"
		}
		for _, rel := range bomExecutables(ctx, item.bomPath) {
			path := filepath.Join(base, rel)
			owners[path] = item.pkgID
			dir := filepath.Dir(path)
			resolved, ok := resolvedDirs[dir]
			if !ok {
				resolved = dir
				if r, err := filepath.EvalSymlinks(dir); err == nil {
					resolved = r
				}
				resolvedDirs[dir] = resolved
			}
			if resolved != dir {
				owners[filepath.Join(resolved, filepath.Base(path))] = item.pkgID
			}
		}
	}
	return owners
}

// deadlineContext returns a context that ends at deadline, or never when deadline
// is zero.
func deadlineContext(deadline time.Time) (context.Context, context.CancelFunc) {
	if deadline.IsZero() {
		return context.WithCancel(context.Background())
	}
	return context.WithDeadline(context.Background(), deadline)
}

func bomExecutables(ctx context.Context, bomPath string) []string {
	if cached, ok := bomExecCache.Get(bomPath); ok {
		return cached.([]string)
	}
	files, complete := lsbomExecFetcher(ctx, bomPath)
	if complete {
		bomExecCache.SetDefault(bomPath, files)
	}
	return files
}

// lsbomExecutables lists the files of one BOM with their modes and keeps those
// with an execute bit that are not inside an .app bundle.
func lsbomExecutables(ctx context.Context, bomPath string) ([]string, bool) {
	var files []string
	complete := streamLsbomContext(ctx, bomPath, []string{"-f", "-p", "mf"}, func(line string) {
		if path, ok := parseLsbomExecutableLine(line); ok {
			files = append(files, path)
		}
	})
	return files, complete
}

// parseLsbomExecutableLine parses one "mode<TAB>path" line of `lsbom -f -p mf`.
func parseLsbomExecutableLine(line string) (string, bool) {
	modeText, path, found := strings.Cut(line, "\t")
	if !found {
		return "", false
	}
	mode, err := strconv.ParseUint(strings.TrimSpace(modeText), 8, 32)
	if err != nil || mode&0o111 == 0 {
		return "", false
	}
	path = normalizeBomLine(path)
	if path == "" || strings.Contains("/"+path, ".app/") {
		return "", false
	}
	return path, true
}
