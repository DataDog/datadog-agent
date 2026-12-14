// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build darwin

package software

import (
	"bytes"
	"context"
	"database/sql"
	"debug/macho"
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// thinMachO returns a little-endian 64-bit Mach-O header with the given file type.
func thinMachO(fileType macho.Type) []byte {
	b := make([]byte, 32)
	binary.LittleEndian.PutUint32(b[0:4], macho.Magic64)
	binary.LittleEndian.PutUint32(b[4:8], uint32(macho.CpuArm64))
	binary.LittleEndian.PutUint32(b[12:16], uint32(fileType))
	return b
}

// fatMachO returns a two-architecture fat binary with slice as both architectures.
func fatMachO(slice []byte) []byte {
	b := make([]byte, 0x3000)
	binary.BigEndian.PutUint32(b[0:4], macho.MagicFat)
	binary.BigEndian.PutUint32(b[4:8], 2)
	binary.BigEndian.PutUint32(b[8:12], uint32(macho.CpuAmd64))
	binary.BigEndian.PutUint32(b[16:20], 0x1000)
	binary.BigEndian.PutUint32(b[28:32], uint32(macho.CpuArm64))
	binary.BigEndian.PutUint32(b[36:40], 0x2000)
	copy(b[0x1000:], slice)
	copy(b[0x2000:], slice)
	return b
}

// machOWithInfoPlist returns a 64-bit executable with a __PAGEZERO segment and a
// __TEXT segment whose __info_plist section holds plist.
func machOWithInfoPlist(plist string) []byte {
	segmentSize := binary.Size(macho.Segment64{})
	sectionSize := binary.Size(macho.Section64{})
	cmdsSize := 2*segmentSize + sectionSize

	pageZero := macho.Segment64{Cmd: macho.LoadCmdSegment64, Len: uint32(segmentSize)}
	copy(pageZero.Name[:], "__PAGEZERO")
	text := macho.Segment64{Cmd: macho.LoadCmdSegment64, Len: uint32(segmentSize + sectionSize), Nsect: 1}
	copy(text.Name[:], "__TEXT")
	section := macho.Section64{Size: uint64(len(plist)), Offset: uint32(machoFileHeader64Size + cmdsSize)}
	copy(section.Name[:], "__info_plist")
	copy(section.Seg[:], "__TEXT")

	header := thinMachO(macho.TypeExec)
	binary.LittleEndian.PutUint32(header[16:20], 2)
	binary.LittleEndian.PutUint32(header[20:24], uint32(cmdsSize))
	var buf bytes.Buffer
	buf.Write(header)
	_ = binary.Write(&buf, binary.LittleEndian, pageZero)
	_ = binary.Write(&buf, binary.LittleEndian, text)
	_ = binary.Write(&buf, binary.LittleEndian, section)
	buf.WriteString(plist)
	return buf.Bytes()
}

func TestEmbeddedInfoPlist(t *testing.T) {
	withPlist := machOWithInfoPlist(testInfoPlist)
	truncated := bytes.Clone(withPlist)
	binary.LittleEndian.PutUint32(truncated[20:24], 1<<16)

	assert.Equal(t, []byte(testInfoPlist), embeddedInfoPlist(bytes.NewReader(withPlist)))
	assert.Equal(t, []byte(testInfoPlist), embeddedInfoPlist(bytes.NewReader(fatMachO(withPlist))), "first architecture of a fat binary")
	assert.Nil(t, embeddedInfoPlist(bytes.NewReader(thinMachO(macho.TypeExec))), "no load commands")
	assert.Nil(t, embeddedInfoPlist(bytes.NewReader(truncated)), "load commands past the end of the file")
	assert.Nil(t, embeddedInfoPlist(bytes.NewReader([]byte("#!/bin/sh\necho hello world\n"))))
}

func TestReadEmbeddedBinaryInfoPlist(t *testing.T) {
	cmd := exec.Command("plutil", "-convert", "binary1", "-o", "-", "-")
	cmd.Stdin = strings.NewReader(testInfoPlist)
	binaryPlist, err := cmd.Output()
	require.NoError(t, err)
	require.True(t, bytes.HasPrefix(binaryPlist, []byte("bplist")))

	path := filepath.Join(t.TempDir(), "acmectl")
	writeBytes(t, path, machOWithInfoPlist(string(binaryPlist)), 0o755)
	plistData := readEmbeddedInfoPlist(path)
	assert.Equal(t, "2.1", bundleVersion(plistData))
	assert.Equal(t, "Acme, Inc.", getPublisherFromPlistData(plistData))

	// plutil converts a bundle's binary Info.plist during the walk; it does not run
	// past the scan deadline.
	appPath := filepath.Join(t.TempDir(), "Acme.app")
	writeApp(t, appPath)
	writeBytes(t, filepath.Join(appPath, "Contents", "Info.plist"), binaryPlist, 0o644)
	e, warning := newDarwinPathScanner(nil, t.TempDir(), time.Now().Add(-time.Second)).bundleEntry(appPath)
	assert.Nil(t, e)
	assert.Nil(t, warning)
	e, warning = newDarwinPathScanner(nil, t.TempDir(), time.Now().Add(time.Minute)).bundleEntry(appPath)
	require.NotNil(t, e)
	assert.Nil(t, warning)
	assert.Equal(t, "2.1", e.Version)
}

// A plain open of a named pipe blocks until a writer appears; a hang here is a failure.
func TestNamedPipesAreNotRead(t *testing.T) {
	appPath := filepath.Join(t.TempDir(), "Pipe.app")
	require.NoError(t, os.MkdirAll(filepath.Join(appPath, "Contents"), 0o755))
	require.NoError(t, syscall.Mkfifo(filepath.Join(appPath, "Contents", "Info.plist"), 0o644))

	e, _, warning := buildAppBundleEntry(context.Background(), appPath, "")
	assert.Nil(t, e)
	require.NotNil(t, warning)
	assert.Contains(t, warning.Message, "not a regular file")

	pipe := filepath.Join(t.TempDir(), "tool")
	require.NoError(t, syscall.Mkfifo(pipe, 0o755))
	_, ok := readMachOExecutable(pipe)
	assert.False(t, ok)
	assert.Nil(t, readEmbeddedInfoPlist(pipe))
}

// sharedStringPlist returns a binary plist {"k": [s, s, ...]} holding n references
// to one string s of size bytes. Its XML form writes s out n times.
func sharedStringPlist(n, size int) []byte {
	var b bytes.Buffer
	b.WriteString("bplist00")
	offsets := []uint32{uint32(b.Len())}
	b.Write([]byte{0xd1, 1, 2}) // dict of one entry: key object 1, value object 2
	offsets = append(offsets, uint32(b.Len()))
	b.Write([]byte{0x51, 'k'})
	offsets = append(offsets, uint32(b.Len()))
	b.Write([]byte{0xaf, 0x12}) // array, with its count as a 4-byte integer
	_ = binary.Write(&b, binary.BigEndian, uint32(n))
	b.Write(bytes.Repeat([]byte{3}, n))
	offsets = append(offsets, uint32(b.Len()))
	b.Write([]byte{0x5f, 0x11}) // ASCII string, with its length as a 2-byte integer
	_ = binary.Write(&b, binary.BigEndian, uint16(size))
	b.Write(bytes.Repeat([]byte{'A'}, size))
	tableOffset := b.Len()
	_ = binary.Write(&b, binary.BigEndian, offsets)
	trailer := make([]byte, 32)
	trailer[6] = 4 // offset size
	trailer[7] = 1 // object reference size
	binary.BigEndian.PutUint64(trailer[8:], uint64(len(offsets)))
	binary.BigEndian.PutUint64(trailer[24:], uint64(tableOffset))
	b.Write(trailer)
	return b.Bytes()
}

func TestBinaryPlistConversionSizeLimit(t *testing.T) {
	_, err := parsePlistData(sharedStringPlist(10, 1000))
	require.NoError(t, err)

	data := sharedStringPlist(20000, 1000)
	require.Less(t, len(data), 32<<10)
	start := time.Now()
	_, err = parsePlistData(data)
	require.ErrorIs(t, err, errPlistTooLarge, "20 MB of XML from %d bytes", len(data))
	assert.Less(t, time.Since(start), plutilConvertTimeout, "plutil stops when its output is refused")
}

func TestReadPlistFileSizeLimit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "Info.plist")
	f, err := os.Create(path)
	require.NoError(t, err)
	require.NoError(t, f.Truncate(maxPlistFileSize+1), "a sparse file: no disk space used")
	require.NoError(t, f.Close())

	_, err = readPlistFile(path)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "larger than")
}

func TestParseMachOExecutable(t *testing.T) {
	thin32 := make([]byte, 32)
	binary.BigEndian.PutUint32(thin32[0:4], macho.Magic32)
	binary.BigEndian.PutUint32(thin32[12:16], uint32(macho.TypeExec))

	javaClass := []byte{0xca, 0xfe, 0xba, 0xbe, 0x00, 0x00, 0x00, 0x34, 0, 0, 0, 0, 0, 0, 0, 0}

	tests := []struct {
		name   string
		data   []byte
		wantOK bool
		want64 bool
	}{
		{name: "thin 64-bit executable", data: thinMachO(macho.TypeExec), wantOK: true, want64: true},
		{name: "thin 32-bit big-endian executable", data: thin32, wantOK: true},
		{name: "thin dylib", data: thinMachO(macho.TypeDylib)},
		{name: "fat executable", data: fatMachO(thinMachO(macho.TypeExec)), wantOK: true, want64: true},
		{name: "fat dylib", data: fatMachO(thinMachO(macho.TypeDylib))},
		{name: "java class file", data: javaClass},
		{name: "shebang script", data: []byte("#!/bin/sh\necho hello world\n")},
		{name: "short file", data: []byte{0xcf, 0xfa}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			is64, ok := parseMachOExecutable(bytes.NewReader(tt.data))
			assert.Equal(t, tt.wantOK, ok)
			if tt.wantOK {
				assert.Equal(t, tt.want64, is64)
			}
		})
	}
}

func TestDarwinUserForPath(t *testing.T) {
	assert.Equal(t, "alice", darwinUserForPath("/Users/alice/Desktop/Applications/Slack.app"))
	assert.Equal(t, "", darwinUserForPath("/Users/Shared/tools/x"))
	assert.Equal(t, "", darwinUserForPath("/Users/.hidden/x"))
	assert.Equal(t, "", darwinUserForPath("/Users/alice"))
	assert.Equal(t, "", darwinUserForPath("/opt/tools/x"))
}

func TestParseLsbomExecutableLine(t *testing.T) {
	path, ok := parseLsbomExecutableLine("100755\t./usr/local/bin/tool")
	assert.True(t, ok)
	assert.Equal(t, "usr/local/bin/tool", path)

	_, ok = parseLsbomExecutableLine("100644\t./usr/local/share/doc.txt")
	assert.False(t, ok, "no execute bit")
	_, ok = parseLsbomExecutableLine("100755\t./Foo.app/Contents/MacOS/Foo")
	assert.False(t, ok, "inside an app bundle")
	_, ok = parseLsbomExecutableLine("100755\t./Applications/Foo.app/Contents/MacOS/Foo")
	assert.False(t, ok, "inside an app bundle")
	_, ok = parseLsbomExecutableLine("garbage")
	assert.False(t, ok)
}

const testInfoPlist = `<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict>
<key>CFBundleName</key><string>Tool</string>
<key>CFBundleIdentifier</key><string>com.acme.tool</string>
<key>CFBundleShortVersionString</key><string>2.1</string>
<key>CFBundleExecutable</key><string>Tool</string>
<key>NSHumanReadableCopyright</key><string>Copyright 2024 Acme, Inc.</string>
</dict></plist>`

func writeBytes(t *testing.T, path string, data []byte, mode os.FileMode) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, data, mode))
}

func writeApp(t *testing.T, appPath string) {
	t.Helper()
	writeBytes(t, filepath.Join(appPath, "Contents", "Info.plist"), []byte(testInfoPlist), 0o644)
	writeBytes(t, filepath.Join(appPath, "Contents", "MacOS", "Tool"), thinMachO(macho.TypeExec), 0o755)
}

func TestDarwinAdditionalPathsCollect(t *testing.T) {
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	root := filepath.Join(tmp, "scan")
	exe := thinMachO(macho.TypeExec)

	writeApp(t, filepath.Join(root, "Tool.app"))
	writeApp(t, filepath.Join(root, "Known.app"))
	writeBytes(t, filepath.Join(root, "bin", "mytool"), exe, 0o755)
	writeBytes(t, filepath.Join(root, "bin", "script.sh"), []byte("#!/bin/sh\nexit 0\n"), 0o755)
	writeBytes(t, filepath.Join(root, "bin", "libfoo.dylib"), thinMachO(macho.TypeDylib), 0o755)
	writeBytes(t, filepath.Join(root, "bin", "noexec"), exe, 0o644)
	writeBytes(t, filepath.Join(root, "bin", "vendor-tool"), exe, 0o755)
	writeBytes(t, filepath.Join(root, "bin", "acmectl"), machOWithInfoPlist(testInfoPlist), 0o755)

	cellar := filepath.Join(tmp, "Cellar", "jq", "1.7")
	writeBytes(t, filepath.Join(cellar, "bin", "jq"), exe, 0o755)
	require.NoError(t, os.Symlink(filepath.Join(cellar, "bin", "jq"), filepath.Join(root, "bin", "jq")))

	writeBytes(t, filepath.Join(root, "bin", "agent-tool"), exe, 0o755)
	writeBytes(t, filepath.Join(root, "bin", "linked-tool"), exe, 0o755)

	receipts := filepath.Join(tmp, "receipts")
	fakeReceiptBom(t, receipts, "com.vendor.tool", filepath.Join(root, "bin", "vendor-tool"))
	fakeReceiptBom(t, receipts, "com.vendor.linked", filepath.Join(root, "bin", "linked-tool"))
	fakeReceiptBom(t, receipts, "com.vendor.unreported", filepath.Join(root, "bin", "agent-tool"))

	existing := []Entry{
		{Source: softwareTypeApp, DisplayName: "Known", InstallPath: filepath.Join(root, "Known.app")},
		{Source: softwareTypeApp, DisplayName: "Linked", InstallPath: "/Applications/Linked.app", PkgID: "com.vendor.linked"},
		{Source: softwareTypeHomebrew, DisplayName: "jq", InstallPath: cellar},
		{Source: softwareTypePkg, DisplayName: "com.vendor.tool", ProductCode: "com.vendor.tool"},
	}
	c := newAdditionalPathsCollector([]PathSpec{{Path: root, MaxDepth: 4}})
	c.newScanner = func(existing []Entry, deadline time.Time) pathScanner {
		return newDarwinPathScanner(existing, receipts, deadline)
	}
	c.setExistingEntries(existing)

	entries, warnings, err := c.Collect()
	require.NoError(t, err)
	assert.Empty(t, warnings)

	byPath := make(map[string]*Entry)
	for _, e := range entries {
		byPath[e.InstallPath] = e
	}
	require.Len(t, byPath, 4, "got %v", entryNames(entries))
	assert.Contains(t, byPath, filepath.Join(root, "bin", "agent-tool"), "a receipt no collector reports claims nothing")

	app := byPath[filepath.Join(root, "Tool.app")]
	require.NotNil(t, app)
	assert.Equal(t, softwareTypeApp, app.Source)
	assert.Equal(t, "Tool", app.DisplayName)
	assert.Equal(t, "2.1", app.Version)
	assert.Equal(t, "com.acme.tool", app.ProductCode)
	assert.Equal(t, "Acme, Inc.", app.Publisher)
	assert.Equal(t, statusInstalled, app.Status)

	tool := byPath[filepath.Join(root, "bin", "mytool")]
	require.NotNil(t, tool)
	assert.Equal(t, softwareTypeApp, tool.Source)
	assert.Equal(t, "mytool", tool.DisplayName)
	assert.Equal(t, tool.InstallPath, tool.ProductCode)
	assert.Empty(t, tool.Version)
	assert.Empty(t, tool.Publisher)
	assert.True(t, tool.Is64Bit)
	assert.NotEmpty(t, tool.InstallDate)
	assert.Equal(t, statusInstalled, tool.Status)

	vendorTool := byPath[filepath.Join(root, "bin", "acmectl")]
	require.NotNil(t, vendorTool)
	assert.Equal(t, "acmectl", vendorTool.DisplayName, "the file name, not CFBundleName")
	assert.Equal(t, vendorTool.InstallPath, vendorTool.ProductCode)
	assert.Equal(t, "2.1", vendorTool.Version, "from the embedded Info.plist")
	assert.Equal(t, "Acme, Inc.", vendorTool.Publisher, "from the embedded Info.plist")
}

func TestDarwinAdditionalPathsHomebrewBundles(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	formula := filepath.Join(root, "Cellar", "tool", "1.0")
	cask := filepath.Join(root, "Caskroom", "tool", "2.0")
	unreported := filepath.Join(root, "Caskroom", "tool", "2.1", "Tool.app")
	writeApp(t, filepath.Join(formula, "Tool.app"))
	writeApp(t, filepath.Join(cask, "Tool.app"))
	writeApp(t, unreported)

	c := newAdditionalPathsCollector([]PathSpec{{Path: root, MaxDepth: 4}})
	c.setExistingEntries([]Entry{
		{Source: softwareTypeHomebrew, InstallPath: formula},
		{Source: softwareTypeHomebrew, InstallPath: cask},
	})
	entries, warnings, err := c.Collect()
	require.NoError(t, err)
	assert.Empty(t, warnings)
	require.Len(t, entries, 1)
	assert.Equal(t, unreported, entries[0].InstallPath)
}

func TestDarwinAdditionalPathsPermissionWarning(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	root := t.TempDir()
	locked := filepath.Join(root, "locked")
	require.NoError(t, os.Mkdir(locked, 0o000))
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })

	c := newAdditionalPathsCollector([]PathSpec{{Path: locked, MaxDepth: 1}})
	c.newScanner = func(existing []Entry, deadline time.Time) pathScanner {
		return newDarwinPathScanner(existing, t.TempDir(), deadline)
	}
	entries, warnings, err := c.Collect()
	require.NoError(t, err)
	assert.Empty(t, entries)
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0].Message, "Full Disk Access")
}

// fakeReceiptBom writes a receipt for pkgID, installed at /, whose BOM lists the
// given executable files.
func fakeReceiptBom(t *testing.T, receipts, pkgID string, files ...string) {
	t.Helper()
	writeBytes(t, filepath.Join(receipts, pkgID+".plist"), []byte(`<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict>
<key>PackageIdentifier</key><string>`+pkgID+`</string>
<key>InstallPrefixPath</key><string>/</string>
</dict></plist>`), 0o644)
	var listed []string
	for _, file := range files {
		listed = append(listed, strings.TrimPrefix(file, "/"))
	}
	origFetcher := lsbomExecFetcher
	t.Cleanup(func() { lsbomExecFetcher = origFetcher })
	lsbomExecFetcher = func(ctx context.Context, bomPath string) ([]string, bool) {
		if bomPath != filepath.Join(receipts, pkgID+".bom") {
			return origFetcher(ctx, bomPath)
		}
		return listed, true
	}
	t.Cleanup(func() { bomExecCache.Delete(filepath.Join(receipts, pkgID+".bom")) })
}

func TestReceiptExecutableOwnersResolvesDirectories(t *testing.T) {
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Join(tmp, "real", "bin"), 0o755))
	require.NoError(t, os.Symlink(filepath.Join(tmp, "real"), filepath.Join(tmp, "link")))
	receipts := filepath.Join(tmp, "receipts")
	fakeReceiptBom(t, receipts, "com.vendor.linked", filepath.Join(tmp, "link", "bin", "tool"))

	reported := map[string]struct{}{"com.vendor.linked": {}}
	owners := receiptExecutableOwners(receipts, reported, time.Time{})
	assert.Equal(t, "com.vendor.linked", owners[filepath.Join(tmp, "link", "bin", "tool")], "as listed")
	assert.Equal(t, "com.vendor.linked", owners[filepath.Join(tmp, "real", "bin", "tool")], "as the walk sees it")

	assert.Empty(t, receiptExecutableOwners(receipts, reported, time.Now().Add(-time.Second)), "no BOM is listed after the deadline")
	assert.Empty(t, receiptExecutableOwners(receipts, nil, time.Time{}), "an unreported receipt claims nothing")
}

func TestDarwinAdditionalPathsMacPorts(t *testing.T) {
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	prefix := filepath.Join(tmp, "local")
	exe := thinMachO(macho.TypeExec)
	for _, name := range []string{"port-tool", "inactive-tool", "own-tool"} {
		writeBytes(t, filepath.Join(prefix, "bin", name), exe, 0o755)
	}

	registryDir := filepath.Join(prefix, "var", "macports", "registry")
	require.NoError(t, os.MkdirAll(registryDir, 0o755))
	db, err := sql.Open("sqlite3", filepath.Join(registryDir, "registry.db"))
	require.NoError(t, err)
	_, err = db.Exec(`CREATE TABLE files (id INTEGER, path TEXT, actual_path TEXT, active INT, binary BOOL)`)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO files (id, path, actual_path, active) VALUES (1, ?, ?, 1), (2, ?, ?, 0)`,
		filepath.Join(prefix, "bin", "port-tool"), filepath.Join(prefix, "bin", "port-tool"),
		filepath.Join(prefix, "bin", "inactive-tool"), filepath.Join(prefix, "bin", "inactive-tool"))
	require.NoError(t, err)
	require.NoError(t, db.Close())

	existing := []Entry{{
		Source:      softwareTypeMacPorts,
		DisplayName: "port-tool",
		InstallPath: "file://" + filepath.Join(prefix, "var", "macports", "software", "port-tool", "port-tool-1.0_0.darwin_24.arm64.tbz2"),
	}}
	c := newAdditionalPathsCollector([]PathSpec{{Path: filepath.Join(prefix, "bin"), MaxDepth: 1}})
	c.newScanner = func(existing []Entry, deadline time.Time) pathScanner {
		return newDarwinPathScanner(existing, t.TempDir(), deadline)
	}
	c.setExistingEntries(existing)
	entries, warnings, err := c.Collect()
	require.NoError(t, err)
	assert.Empty(t, warnings)
	assert.Equal(t, []string{"inactive-tool", "own-tool"}, entryNames(entries))
}

func TestMacPortsPrefix(t *testing.T) {
	assert.Equal(t, "/opt/local", macPortsPrefix("/opt/local/var/macports/software/jq/1.7.1_0"))
	assert.Equal(t, "/opt/local", macPortsPrefix("file:///opt/local/var/macports/software/jq/jq-1.7.1_0.darwin_24.arm64.tbz2"))
	assert.Equal(t, "", macPortsPrefix("/opt/homebrew/Cellar/jq/1.7"))
}

func TestDarwinFinishStopsAtDeadline(t *testing.T) {
	path := filepath.Join(t.TempDir(), "acmectl")
	writeBytes(t, path, machOWithInfoPlist(testInfoPlist), 0o755)
	s := newDarwinPathScanner(nil, t.TempDir(), time.Time{})

	late := &Entry{InstallPath: path}
	assert.Equal(t, 1, s.finish([]*Entry{late}, time.Now().Add(-time.Second)))
	assert.Empty(t, late.Version)

	onTime := &Entry{InstallPath: path}
	assert.Equal(t, 0, s.finish([]*Entry{onTime}, time.Now().Add(time.Minute)))
	assert.Equal(t, "2.1", onTime.Version)
}

func TestDarwinFinishNeverBuildsPkgIndex(t *testing.T) {
	idx := getGlobalAppToPkgIndex()
	idx.mu.Lock()
	savedIndex, savedBuilt, savedBuiltAt := idx.index, idx.built, idx.builtAt
	idx.index, idx.built, idx.builtAt = nil, false, time.Time{}
	idx.mu.Unlock()
	t.Cleanup(func() {
		idx.mu.Lock()
		idx.index, idx.built, idx.builtAt = savedIndex, savedBuilt, savedBuiltAt
		idx.mu.Unlock()
	})

	const appPath = "/Users/someone/Desktop/Applications/Acme.app"
	finish := func() *Entry {
		s := newDarwinPathScanner(nil, t.TempDir(), time.Time{})
		e := &Entry{Source: softwareTypeApp, InstallPath: appPath}
		s.plistData[e] = map[string]string{"CFBundleIdentifier": "com.acme.app"}
		assert.Equal(t, 0, s.finish([]*Entry{e}, time.Now().Add(time.Minute)))
		return e
	}

	assert.Empty(t, finish().PkgID, "index not built")
	idx.mu.Lock()
	built := idx.built
	idx.mu.Unlock()
	assert.False(t, built, "finish must not build the index")

	idx.mu.Lock()
	idx.index, idx.built, idx.builtAt = map[string]string{appPath: "com.acme.pkg"}, true, time.Now()
	e := finish()
	idx.mu.Unlock()
	assert.Empty(t, e.PkgID, "index locked by a build")

	e = finish()
	assert.Equal(t, "com.acme.pkg", e.PkgID)
	assert.Equal(t, installSourcePkg, e.InstallSource)
}
