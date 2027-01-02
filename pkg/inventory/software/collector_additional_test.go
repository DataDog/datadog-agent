// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build darwin || windows

package software

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeScanner reports files ending in ".bin" as executables and directories ending
// in ".bundle" as bundles. Paths in pathOwned are claimed before they are read,
// paths in ownedPaths after; checked and read record the paths given to the path
// rules and the paths that were read.
type fakeScanner struct {
	pathOwned  map[string]bool
	ownedPaths map[string]bool
	checked    []string
	read       []string
	finished   int
	incomplete int
}

func (s *fakeScanner) isBundle(name string) bool { return strings.HasSuffix(name, ".bundle") }

func (s *fakeScanner) ownedByPath(resolvedPath string, _ bool) bool {
	s.checked = append(s.checked, resolvedPath)
	return s.pathOwned[resolvedPath]
}

func (s *fakeScanner) candidate(path string, _ fs.FileInfo) bool {
	return strings.HasSuffix(path, ".bin")
}

func (s *fakeScanner) bundleEntry(path string) (*Entry, *Warning) {
	s.read = append(s.read, path)
	return &Entry{DisplayName: filepath.Base(path), Source: "app", InstallPath: path}, nil
}

func (s *fakeScanner) executableEntry(path string, _ fs.FileInfo) *Entry {
	s.read = append(s.read, path)
	return &Entry{DisplayName: filepath.Base(path), Source: "file", InstallPath: path}
}

func (s *fakeScanner) owned(resolvedPath string) bool { return s.ownedPaths[resolvedPath] }
func (s *fakeScanner) key(path string) string         { return path }
func (s *fakeScanner) followFileLinks() bool          { return runtime.GOOS != "windows" }
func (s *fakeScanner) descend(_, _ fs.FileInfo) bool  { return true }
func (s *fakeScanner) close()                         {}
func (s *fakeScanner) accessWarning(path string, err error) *Warning {
	return warnf("additional path %s: %v", path, err)
}
func (s *fakeScanner) finish([]*Entry, time.Time) int {
	s.finished++
	return s.incomplete
}

func writeFile(t *testing.T, path string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte("x"), 0o755))
}

func collectWith(t *testing.T, scanner *fakeScanner, paths ...PathSpec) ([]*Entry, []*Warning) {
	t.Helper()
	c := newAdditionalPathsCollector(paths)
	c.newScanner = func([]Entry, time.Time) pathScanner { return scanner }
	entries, warnings, err := c.Collect()
	require.NoError(t, err)
	return entries, warnings
}

func entryNames(entries []*Entry) []string {
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.DisplayName)
	}
	sort.Strings(names)
	return names
}

func TestAdditionalPathsDepthPerPath(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "top.bin"))
	writeFile(t, filepath.Join(root, "a", "b", "deep.bin"))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "Slack.bundle"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "vendor", "Nested.bundle"), 0o755))

	entries, warnings := collectWith(t, &fakeScanner{}, PathSpec{Path: root, MaxDepth: 1})
	assert.Empty(t, warnings)
	assert.Equal(t, []string{"Slack.bundle", "top.bin"}, entryNames(entries))

	entries, _ = collectWith(t, &fakeScanner{}, PathSpec{Path: root, MaxDepth: 2})
	assert.Equal(t, []string{"Nested.bundle", "Slack.bundle", "top.bin"}, entryNames(entries))

	entries, _ = collectWith(t, &fakeScanner{}, PathSpec{Path: root, MaxDepth: 3})
	assert.Equal(t, []string{"Nested.bundle", "Slack.bundle", "deep.bin", "top.bin"}, entryNames(entries))
}

func TestAdditionalPathsGlobAppliesSameDepth(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "alice", "Apps", "one.bin"))
	writeFile(t, filepath.Join(root, "alice", "Apps", "sub", "two.bin"))
	writeFile(t, filepath.Join(root, "bob", "Apps", "three.bin"))
	writeFile(t, filepath.Join(root, "bob", "Other", "ignored.bin"))

	entries, warnings := collectWith(t, &fakeScanner{}, PathSpec{Path: filepath.Join(root, "*", "Apps"), MaxDepth: 1})
	assert.Empty(t, warnings)
	assert.Equal(t, []string{"one.bin", "three.bin"}, entryNames(entries))
}

func TestAdditionalPathsGlobPartialAccess(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("directory mode bits do not deny access on Windows or for root")
	}
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "alice", "Apps", "tool.bin"))
	for _, name := range []string{"bob", "carol"} {
		locked := filepath.Join(root, name)
		require.NoError(t, os.Mkdir(locked, 0o000))
		t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
	}

	pattern := filepath.Join(root, "*", "Apps")
	entries, warnings := collectWith(t, &fakeScanner{}, PathSpec{Path: pattern, MaxDepth: 1})
	assert.Equal(t, []string{"tool.bin"}, entryNames(entries))
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0].Message, "additional path "+pattern)
	assert.Contains(t, warnings[0].Message, filepath.Join(root, "bob", "Apps"))
}

func TestAdditionalPathsSingleFileIgnoresDepth(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "tool.bin")
	writeFile(t, file)

	entries, warnings := collectWith(t, &fakeScanner{}, PathSpec{Path: file, MaxDepth: 1})
	assert.Empty(t, warnings)
	assert.Equal(t, []string{"tool.bin"}, entryNames(entries))
}

func TestAdditionalPathsDedupAcrossPathsAndOwned(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "a.bin"))
	writeFile(t, filepath.Join(root, "owned.bin"))
	resolvedRoot, err := filepath.EvalSymlinks(root)
	require.NoError(t, err)

	scanner := &fakeScanner{ownedPaths: map[string]bool{filepath.Join(resolvedRoot, "owned.bin"): true}}
	entries, _ := collectWith(t, scanner,
		PathSpec{Path: root, MaxDepth: 1},
		PathSpec{Path: root, MaxDepth: 4},
	)
	assert.Equal(t, []string{"a.bin"}, entryNames(entries))
	assert.Equal(t, 1, scanner.finished)
}

func TestAdditionalPathsPathRulesBeforeRead(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	writeFile(t, filepath.Join(root, "kept.bin"))
	writeFile(t, filepath.Join(root, "installed.bin"))
	writeFile(t, filepath.Join(root, "notes.txt"))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "Installed.bundle"), 0o755))

	scanner := &fakeScanner{pathOwned: map[string]bool{
		filepath.Join(root, "installed.bin"):    true,
		filepath.Join(root, "Installed.bundle"): true,
	}}
	entries, _ := collectWith(t, scanner, PathSpec{Path: root, MaxDepth: 1})
	assert.Equal(t, []string{"kept.bin"}, entryNames(entries))
	assert.Equal(t, []string{filepath.Join(root, "kept.bin")}, scanner.read, "items claimed by path are never opened")
	assert.NotContains(t, scanner.checked, filepath.Join(root, "notes.txt"), "files that cannot be executables get no check")
}

// Glob matches are files and bundles handed to the checks one by one, without a
// directory walk; the deadline still stops them.
func TestAdditionalPathsBudgetAcrossGlobMatches(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	writeFile(t, filepath.Join(root, "a.bin"))
	writeFile(t, filepath.Join(root, "b.bin"))

	start := time.Now()
	current := start
	scanner := &slowPathScanner{advance: func() { current = start.Add(additionalPathsScanBudget) }}
	c := newAdditionalPathsCollector([]PathSpec{
		{Path: filepath.Join(root, "*.bin"), MaxDepth: 1},
		{Path: root, MaxDepth: 1},
	})
	c.newScanner = func([]Entry, time.Time) pathScanner { return scanner }
	c.now = func() time.Time { return current }
	entries, warnings, err := c.Collect()
	require.NoError(t, err)
	assert.Empty(t, entries)
	assert.Len(t, scanner.checked, 1, "no match is checked after the deadline")
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0].Message, "results are partial")
}

// slowPathScanner claims every item by path, unless unclaimed is set, and moves
// the clock past the deadline while doing so.
type slowPathScanner struct {
	fakeScanner
	advance   func()
	unclaimed bool
}

func (s *slowPathScanner) ownedByPath(resolvedPath string, _ bool) bool {
	s.checked = append(s.checked, resolvedPath)
	s.advance()
	return !s.unclaimed
}

func TestAdditionalPathsFinishOutOfTime(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "a.bin"))

	scanner := &fakeScanner{incomplete: 1}
	c := newAdditionalPathsCollector([]PathSpec{{Path: root, MaxDepth: 1}})
	c.newScanner = func([]Entry, time.Time) pathScanner { return scanner }
	start := time.Now()
	c.now = func() time.Time {
		if scanner.finished > 0 {
			return start.Add(additionalPathsFinishBudget)
		}
		return start
	}
	entries, warnings, err := c.Collect()
	require.NoError(t, err)
	assert.Len(t, entries, 1, "entries are kept without version and publisher")
	require.Len(t, warnings, 1)
	assert.Equal(t, "additional paths scan ran out of time; version and publisher were not read for 1 entries", warnings[0].Message)
}

func TestReadBefore(t *testing.T) {
	open := make(chan struct{})
	v, ok := readBefore(open, &metadataReadInFlight, func() int { return 7 })
	assert.True(t, ok)
	assert.Equal(t, 7, v)

	done := make(chan struct{})
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		defer close(release)
		_, ok := readBefore(done, &metadataReadInFlight, func() int { close(done); <-release; return 1 })
		assert.False(t, ok, "a blocked read is abandoned at the deadline")

		_, ok = readBefore(open, &metadataReadInFlight, func() int { return 2 })
		assert.False(t, ok, "the next collection cannot start a second metadata read")
		_, ok = readBefore(open, &headerReadInFlight, func() int { return 3 })
		assert.True(t, ok, "a blocked metadata read must not block header reads")
	})

	v, ok = readBefore(open, &metadataReadInFlight, func() int { return 3 })
	assert.True(t, ok, "the slot is released when the abandoned read returns")
	assert.Equal(t, 3, v)

	called := false
	_, ok = readBefore(done, &metadataReadInFlight, func() int { called = true; return 1 })
	assert.False(t, ok)
	assert.False(t, called, "no read starts after the deadline")
}

type blockedHeaderScanner struct {
	fakeScanner
	release <-chan struct{}
}

func (s *blockedHeaderScanner) executableEntry(path string, info fs.FileInfo) *Entry {
	if filepath.Base(path) == "b.bin" {
		<-s.release
	}
	return s.fakeScanner.executableEntry(path, info)
}

func TestAdditionalPathsBlockedHeader(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "a.bin"))
	writeFile(t, filepath.Join(root, "b.bin"))
	paths := []PathSpec{{Path: root, MaxDepth: 1}}

	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		defer close(release)
		c := newAdditionalPathsCollector(paths)
		c.newScanner = func([]Entry, time.Time) pathScanner { return &blockedHeaderScanner{release: release} }

		start := time.Now()
		entries, warnings, err := runCollectorWithDeadline(c, defaultCollectorTimeout)
		require.NoError(t, err)
		assert.Equal(t, additionalPathsScanBudget, time.Since(start))
		assert.Equal(t, []string{"a.bin"}, entryNames(entries))
		require.Len(t, warnings, 1)
		assert.Contains(t, warnings[0].Message, "results are partial")

		next := &fakeScanner{}
		entries, warnings = collectWith(t, next, paths...)
		assert.Empty(t, entries)
		assert.Empty(t, next.read, "a new collector must not stack reads behind the blocked one")
		require.Len(t, warnings, 1)
		assert.Contains(t, warnings[0].Message, "previous")
	})

	entries, warnings := collectWith(t, &fakeScanner{}, paths...)
	assert.Empty(t, warnings)
	assert.Equal(t, []string{"a.bin", "b.bin"}, entryNames(entries), "the next scan can read headers again")
}

func TestAdditionalPathsSymlinks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symlinks needs a privilege on Windows")
	}
	root := t.TempDir()
	other := t.TempDir()
	writeFile(t, filepath.Join(other, "real.bin"))
	writeFile(t, filepath.Join(other, "dir", "behind_dir_link.bin"))
	require.NoError(t, os.Symlink(filepath.Join(other, "real.bin"), filepath.Join(root, "link.bin")))
	require.NoError(t, os.Symlink(filepath.Join(other, "dir"), filepath.Join(root, "dirlink")))
	require.NoError(t, os.Symlink(filepath.Join(root, "loop2"), filepath.Join(root, "loop1")))
	require.NoError(t, os.Symlink(filepath.Join(root, "loop1"), filepath.Join(root, "loop2")))

	entries, warnings := collectWith(t, &fakeScanner{},
		PathSpec{Path: root, MaxDepth: 4},
		PathSpec{Path: other, MaxDepth: 1},
	)
	assert.Empty(t, warnings)
	require.Len(t, entries, 1, "the link and its target are one entry; linked directories are not walked")
	resolvedOther, err := filepath.EvalSymlinks(other)
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(resolvedOther, "real.bin"), entries[0].InstallPath, "the target is reported, never the link")
}

func TestAdditionalPathsGlobLinks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows junctions are covered separately")
	}
	root, other := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(root, "alice", "Apps", "local.bin"))
	writeFile(t, filepath.Join(other, "Apps", "outside.bin"))
	require.NoError(t, os.Symlink(other, filepath.Join(root, "bob")))
	require.NoError(t, os.Mkdir(filepath.Join(root, "carol"), 0o755))
	require.NoError(t, os.Symlink(filepath.Join(other, "Apps"), filepath.Join(root, "carol", "Apps")))

	for _, pattern := range []string{"*", "*/Apps", "*/*", "*/Apps/*.bin"} {
		t.Run(pattern, func(t *testing.T) {
			entries, warnings := collectWith(t, &fakeScanner{}, PathSpec{Path: filepath.Join(root, pattern), MaxDepth: 2})
			assert.Empty(t, warnings)
			assert.Equal(t, []string{"local.bin"}, entryNames(entries))
		})
	}

	// The administrator can still name a linked prefix, and macOS follows file links.
	alias := filepath.Join(t.TempDir(), "alias")
	require.NoError(t, os.Symlink(root, alias))
	require.NoError(t, os.Symlink(filepath.Join(other, "Apps", "outside.bin"), filepath.Join(root, "tool.bin")))
	entries, warnings := collectWith(t, &fakeScanner{}, PathSpec{Path: filepath.Join(alias, "*"), MaxDepth: 2})
	assert.Empty(t, warnings)
	assert.Equal(t, []string{"local.bin", "outside.bin"}, entryNames(entries))
}

func TestAdditionalPathsTotalCap(t *testing.T) {
	first := t.TempDir()
	second := t.TempDir()
	for i := 0; i < 1500; i++ {
		writeFile(t, filepath.Join(first, fmt.Sprintf("a%04d.bin", i)))
		writeFile(t, filepath.Join(second, fmt.Sprintf("b%04d.bin", i)))
	}
	third := t.TempDir()
	writeFile(t, filepath.Join(third, "never.bin"))

	entries, warnings := collectWith(t, &fakeScanner{},
		PathSpec{Path: first, MaxDepth: 1},
		PathSpec{Path: second, MaxDepth: 1},
		PathSpec{Path: third, MaxDepth: 1},
	)
	require.Len(t, entries, MaxAdditionalPathEntries)
	var fromSecond int
	for _, e := range entries {
		if strings.HasPrefix(e.DisplayName, "b") {
			fromSecond++
		}
		assert.NotEqual(t, "never.bin", e.DisplayName)
	}
	assert.Equal(t, MaxAdditionalPathEntries-1500, fromSecond)
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0].Message, fmt.Sprintf("stopped at %d entries", MaxAdditionalPathEntries))
	assert.Contains(t, warnings[0].Message, second)
}

func TestAdditionalPathsCapStopsAtLastEntry(t *testing.T) {
	first := t.TempDir()
	for i := 0; i < MaxAdditionalPathEntries; i++ {
		writeFile(t, filepath.Join(first, fmt.Sprintf("a%04d.bin", i)))
	}
	second, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	writeFile(t, filepath.Join(second, "never.bin"))

	scanner := &fakeScanner{}
	entries, warnings := collectWith(t, scanner,
		PathSpec{Path: first, MaxDepth: 1},
		PathSpec{Path: second, MaxDepth: 1},
	)
	assert.Len(t, entries, MaxAdditionalPathEntries)
	assert.NotContains(t, scanner.checked, filepath.Join(second, "never.bin"), "later paths are not walked")
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0].Message, first)
}

func TestExpandGlobStopsAtDeadline(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "a", "bin", "x.bin"))
	pattern := filepath.Join(root, "*", "bin")
	paths := []PathSpec{{Path: pattern, MaxDepth: 1}}
	entries, warnings := collectWith(t, &fakeScanner{}, paths...)
	assert.Empty(t, warnings)
	assert.Equal(t, []string{"x.bin"}, entryNames(entries))

	now := time.Now()
	scanner := &slowFolderScanner{below: true, advance: func() { now = now.Add(additionalPathsScanBudget) }}
	c := newAdditionalPathsCollector(paths)
	c.newScanner = func([]Entry, time.Time) pathScanner { return scanner }
	c.now = func() time.Time { return now }
	entries, warnings, err := c.Collect()
	require.NoError(t, err)
	assert.Empty(t, entries)
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0].Message, "results are partial")
}

type observedDir struct {
	fs.ReadDirFile
	beforeRead func(int)
}

func (d observedDir) ReadDir(n int) ([]fs.DirEntry, error) {
	d.beforeRead(n)
	return d.ReadDirFile.ReadDir(n)
}

func TestAdditionalPathsDirectoryBudget(t *testing.T) {
	root := t.TempDir()
	first := filepath.Join(t.TempDir(), "kept.bin")
	last := filepath.Join(t.TempDir(), "not-visited.bin")
	writeFile(t, first)
	writeFile(t, last)
	for i := range directoryBatchSize + 10 {
		writeFile(t, filepath.Join(root, fmt.Sprintf("%04d.txt", i)))
	}
	for _, path := range []string{root, filepath.Join(root, "*.bin")} {
		t.Run(filepath.Base(path), func(t *testing.T) {
			c := newAdditionalPathsCollector([]PathSpec{{Path: first}, {Path: path, MaxDepth: 1}, {Path: last}})
			c.maxVisited = directoryBatchSize + 2
			c.newScanner = func([]Entry, time.Time) pathScanner { return &fakeScanner{} }
			var reads []int
			c.openDir = func(path string) (fs.ReadDirFile, error) {
				dir, err := os.Open(path)
				return observedDir{dir, func(n int) { reads = append(reads, n) }}, err
			}
			entries, warnings, err := c.Collect()
			require.NoError(t, err)
			assert.Equal(t, []int{directoryBatchSize, 2}, reads)
			assert.Equal(t, []string{"kept.bin"}, entryNames(entries))
			require.Len(t, warnings, 1)
			assert.Contains(t, warnings[0].Message, "directory entry limit")
			assert.Contains(t, warnings[0].Message, path)
		})
	}
}

func TestAdditionalPathsSharedDirectoryBudget(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "apps", "one.bin"))
	writeFile(t, filepath.Join(root, "apps", "two.bin"))
	c := newAdditionalPathsCollector([]PathSpec{{Path: filepath.Join(root, "*"), MaxDepth: 1}})
	c.newScanner = func([]Entry, time.Time) pathScanner { return &fakeScanner{} }
	c.maxVisited = 2 // One wildcard match, then one entry in the matched directory.
	entries, warnings, err := c.Collect()
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0].Message, "directory entry limit")
}

func TestAdditionalPathsBlockedDirectory(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "late.bin"))
	first := filepath.Join(t.TempDir(), "kept.bin")
	writeFile(t, first)
	for _, path := range []string{root, filepath.Join(root, "*.bin")} {
		t.Run(filepath.Base(path), func(t *testing.T) {
			paths := []PathSpec{{Path: first}, {Path: path, MaxDepth: 1}}
			synctest.Test(t, func(t *testing.T) {
				release := make(chan struct{})
				defer close(release)
				c := newAdditionalPathsCollector(paths)
				c.newScanner = func([]Entry, time.Time) pathScanner { return &fakeScanner{} }
				c.openDir = func(path string) (fs.ReadDirFile, error) {
					dir, err := os.Open(path)
					return observedDir{dir, func(int) { <-release }}, err
				}
				builtin := &MockCollector{entries: map[string]*Entry{"app": {DisplayName: "app"}}}
				start := time.Now()
				entries, warnings, err := GetSoftwareInventoryWithCollectors([]Collector{builtin, c})
				require.NoError(t, err)
				assert.Equal(t, additionalPathsScanBudget, time.Since(start))
				assert.Equal(t, []string{"app", "kept.bin"}, entryNames(entries))
				require.Len(t, warnings, 1)
				assert.Contains(t, warnings[0].Message, "results are partial")
				assert.Contains(t, warnings[0].Message, path)

				entries, warnings, err = GetSoftwareInventoryWithCollectors([]Collector{builtin, newAdditionalPathsCollector(paths)})
				require.NoError(t, err)
				assert.Equal(t, []string{"app"}, entryNames(entries))
				require.Len(t, warnings, 1)
				assert.Contains(t, warnings[0].Message, "previous walk")
			})
			entries, warnings := collectWith(t, &fakeScanner{}, paths...)
			assert.Empty(t, warnings)
			assert.Equal(t, []string{"kept.bin", "late.bin"}, entryNames(entries))
		})
	}
}

func TestAdditionalPathsMissingPath(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "nope")
	entries, warnings := collectWith(t, &fakeScanner{},
		PathSpec{Path: missing, MaxDepth: 1},
		PathSpec{Path: filepath.Join(missing, "*", "bin"), MaxDepth: 1},
	)
	assert.Empty(t, entries)
	require.Len(t, warnings, 2)
	assert.Contains(t, warnings[0].Message, "no such file or directory")
	assert.Contains(t, warnings[1].Message, "no such file or directory")
}

func TestAdditionalPathsDeniedFoldersFoldIntoOneWarning(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("directory mode bits do not deny access on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	writeFile(t, filepath.Join(root, "tool.bin"))
	for _, name := range []string{"a", "b", "c"} {
		locked := filepath.Join(root, name)
		require.NoError(t, os.Mkdir(locked, 0o000))
		t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
	}

	entries, warnings := collectWith(t, &fakeScanner{}, PathSpec{Path: root, MaxDepth: 2})
	assert.Equal(t, []string{"tool.bin"}, entryNames(entries))
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0].Message, "additional path "+root+": 3 folders below it could not be read, first: ")
	assert.Contains(t, warnings[0].Message, filepath.Join(root, "a"))
}

func TestAdditionalPathsBudget(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "a.bin"))

	start := time.Now()
	calls := 0
	c := newAdditionalPathsCollector([]PathSpec{{Path: root, MaxDepth: 1}})
	c.newScanner = func([]Entry, time.Time) pathScanner { return &fakeScanner{} }
	c.now = func() time.Time {
		calls++
		if calls == 1 {
			return start
		}
		return start.Add(additionalPathsScanBudget)
	}
	entries, warnings, err := c.Collect()
	require.NoError(t, err)
	assert.Empty(t, entries)
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0].Message, "results are partial")
}

// An item whose checks ran past the deadline is dropped: the rules may have
// stopped loading their data part way.
func TestAdditionalPathsBudgetDuringChecks(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "a.bin"))

	start := time.Now()
	current := start
	scanner := &slowOwnedScanner{advance: func() { current = start.Add(additionalPathsScanBudget) }}
	c := newAdditionalPathsCollector([]PathSpec{{Path: root, MaxDepth: 1}})
	c.newScanner = func([]Entry, time.Time) pathScanner { return scanner }
	c.now = func() time.Time { return current }
	entries, warnings, err := c.Collect()
	require.NoError(t, err)
	assert.Empty(t, entries)
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0].Message, "results are partial")
}

// slowOwnedScanner moves the clock past the deadline while checking an item, and
// claims it when claim is set.
type slowOwnedScanner struct {
	fakeScanner
	advance func()
	claim   bool
}

func (s *slowOwnedScanner) owned(string) bool {
	s.advance()
	return s.claim
}

// slowReadScanner moves the clock past the deadline while reading a file, and
// then finds it is not an executable.
type slowReadScanner struct {
	fakeScanner
	advance func()
}

func (s *slowReadScanner) executableEntry(path string, _ fs.FileInfo) *Entry {
	s.read = append(s.read, path)
	s.advance()
	return nil
}

// The deadline is checked after each stage of an item's checks: no later stage
// starts, and the scan reports that it stopped even when the item was its last.
func TestAdditionalPathsBudgetAfterEachCheck(t *testing.T) {
	tests := []struct {
		name       string
		newScanner func(advance func()) (pathScanner, *fakeScanner)
		opened     bool
	}{
		{"claimed by path", func(advance func()) (pathScanner, *fakeScanner) {
			s := &slowPathScanner{advance: advance}
			return s, &s.fakeScanner
		}, false},
		{"not claimed by path", func(advance func()) (pathScanner, *fakeScanner) {
			s := &slowPathScanner{advance: advance, unclaimed: true}
			return s, &s.fakeScanner
		}, false},
		{"not an executable", func(advance func()) (pathScanner, *fakeScanner) {
			s := &slowReadScanner{advance: advance}
			return s, &s.fakeScanner
		}, true},
		{"claimed after the read", func(advance func()) (pathScanner, *fakeScanner) {
			s := &slowOwnedScanner{advance: advance, claim: true}
			return s, &s.fakeScanner
		}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			writeFile(t, filepath.Join(root, "a.bin"))

			start := time.Now()
			current := start
			scanner, fake := tt.newScanner(func() { current = start.Add(additionalPathsScanBudget) })
			c := newAdditionalPathsCollector([]PathSpec{{Path: root, MaxDepth: 1}})
			c.newScanner = func([]Entry, time.Time) pathScanner { return scanner }
			c.now = func() time.Time { return current }
			entries, warnings, err := c.Collect()
			require.NoError(t, err)
			assert.Empty(t, entries)
			assert.Equal(t, tt.opened, len(fake.read) > 0, "the file is not opened after the deadline")
			require.Len(t, warnings, 1)
			assert.Contains(t, warnings[0].Message, "results are partial")
		})
	}
}

// A bundle read that ran past the deadline returns no entry. The scan still
// reports that it stopped when that bundle was its last item.
func TestAdditionalPathsBudgetDuringLastBundle(t *testing.T) {
	bundle := filepath.Join(t.TempDir(), "Last.bundle")
	require.NoError(t, os.MkdirAll(bundle, 0o755))

	start := time.Now()
	current := start
	scanner := &slowBundleScanner{advance: func() { current = start.Add(additionalPathsScanBudget) }}
	c := newAdditionalPathsCollector([]PathSpec{{Path: bundle, MaxDepth: 1}})
	c.newScanner = func([]Entry, time.Time) pathScanner { return scanner }
	c.now = func() time.Time { return current }
	entries, warnings, err := c.Collect()
	require.NoError(t, err)
	assert.Empty(t, entries)
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0].Message, "results are partial")
}

// slowBundleScanner moves the clock past the deadline while reading a bundle, and
// then returns no entry.
type slowBundleScanner struct {
	fakeScanner
	advance func()
}

func (s *slowBundleScanner) bundleEntry(string) (*Entry, *Warning) {
	s.advance()
	return nil, nil
}

// A folder is not listed once the deadline has passed, whether it is the
// configured folder or a folder below it. The folder cannot be read, so listing it
// would add a permission warning.
func TestAdditionalPathsBudgetBeforeFolderListing(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("directory mode bits do not deny access on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	tests := []struct {
		name  string
		below bool
	}{
		{"configured folder", false},
		{"folder below it", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			locked := root
			if tt.below {
				locked = filepath.Join(root, "locked")
				require.NoError(t, os.Mkdir(locked, 0o755))
			}
			require.NoError(t, os.Chmod(locked, 0o000))
			t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })

			start := time.Now()
			current := start
			scanner := &slowFolderScanner{advance: func() { current = start.Add(additionalPathsScanBudget) }, below: tt.below}
			c := newAdditionalPathsCollector([]PathSpec{{Path: root, MaxDepth: 2}})
			c.newScanner = func([]Entry, time.Time) pathScanner { return scanner }
			c.now = func() time.Time { return current }
			entries, warnings, err := c.Collect()
			require.NoError(t, err)
			assert.Empty(t, entries)
			require.Len(t, warnings, 1)
			assert.Contains(t, warnings[0].Message, "results are partial")
		})
	}
}

// slowFolderScanner moves the clock past the deadline while checking a folder:
// whether the configured folder is a bundle, or, with below set, whether to enter
// a folder below it.
type slowFolderScanner struct {
	fakeScanner
	advance func()
	below   bool
}

func (s *slowFolderScanner) isBundle(string) bool {
	if !s.below {
		s.advance()
	}
	return false
}

func (s *slowFolderScanner) descend(_, _ fs.FileInfo) bool {
	if s.below {
		s.advance()
	}
	return true
}

func TestIsUnderDir(t *testing.T) {
	assert.True(t, isUnderDir("/opt/homebrew/Cellar/jq/1.7/bin/jq", "/opt/homebrew/Cellar/jq/1.7"))
	assert.True(t, isUnderDir("/opt/homebrew/Cellar/jq/1.7", "/opt/homebrew/Cellar/jq/1.7/"))
	assert.False(t, isUnderDir("/opt/homebrew/Cellar/jq/1.70/bin/jq", "/opt/homebrew/Cellar/jq/1.7"))
	assert.True(t, isUnderDir(`c:\tools\tabby\tabby.exe`, `c:\tools\tabby`))
	assert.False(t, isUnderDir(`c:\tools\tabby2\x.exe`, `c:\tools\tabby`))
	assert.False(t, isUnderDir("/anything", ""))
}

func TestHasBundleAncestor(t *testing.T) {
	assert.True(t, hasBundleAncestor("/Applications/Foo.app/Contents/MacOS/Foo", ".app"))
	assert.True(t, hasBundleAncestor("/Applications/Foo.app/Contents/Helpers/Bar.app", ".app"))
	assert.False(t, hasBundleAncestor("/Applications/Foo.app", ".app"))
	assert.False(t, hasBundleAncestor("/usr/local/bin/tool", ".app"))
}
