// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build darwin || windows

package software

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// additionalPathsScanBudget bounds the walk, and the data the duplicate rules
	// load during it, so that the scan returns partial results before the
	// per-collector deadline discards the whole collection.
	additionalPathsScanBudget = defaultCollectorTimeout - 5*time.Second
	// additionalPathsFinishBudget bounds the version and publisher reads after the
	// walk. The time left covers the read in progress.
	additionalPathsFinishBudget = defaultCollectorTimeout - 2*time.Second

	// Bound directory reads even when no files qualify for MaxAdditionalPathEntries.
	// Glob expansion and the walk share the same allowance.
	directoryBatchSize  = 256
	maxDirectoryEntries = 100_000
)

// pathScanner holds the platform rules applied while walking configured paths.
type pathScanner interface {
	// isBundle reports whether a directory with this name is reported as one item
	// instead of being walked (macOS .app bundles).
	isBundle(name string) bool
	// ownedByPath reports whether an existing collector already reports the item
	// at resolvedPath, judged from the path alone, before the item is read.
	ownedByPath(resolvedPath string, bundle bool) bool
	// bundleEntry builds the entry for a bundle. It returns nil when the directory
	// is not a valid bundle.
	bundleEntry(path string) (*Entry, *Warning)
	// candidate reports, from the name and mode alone, whether a regular file can
	// be a reportable executable. Other files get no further check.
	candidate(path string, info fs.FileInfo) bool
	// executableEntry builds the entry for a candidate file, or returns nil when
	// the file is not a reportable executable. It never runs the file. The read
	// can outlive the walk, so it must not modify the scanner or its entries.
	executableEntry(path string, info fs.FileInfo) *Entry
	// owned applies the costlier rules to an executable that ownedByPath did not
	// claim. Data these rules load stops loading at the scan deadline.
	owned(resolvedPath string) bool
	// key normalizes a path for duplicate detection across configured paths.
	key(path string) string
	// followFileLinks reports whether a symlinked file is resolved and its target
	// considered. Symlinked directories are never walked.
	followFileLinks() bool
	// descend reports whether the walk may enter dir, which sits below root.
	descend(root, dir fs.FileInfo) bool
	// accessWarning builds the warning for a configured path that cannot be read.
	accessWarning(path string, err error) *Warning
	// close releases resources used only during the walk, before finish.
	close()
	// finish completes the kept entries (for example publisher lookups) once the
	// walk is over. It stops waiting at deadline and returns the number of entries
	// left incomplete because a read timed out or a previous read was still running.
	finish(entries []*Entry, deadline time.Time) int
}

// additionalPathsCollector reports apps and executables found under the
// user-configured software_inventory.additional_paths entries, skipping anything an
// existing collector already reports.
type additionalPathsCollector struct {
	paths    []PathSpec
	existing []Entry

	// Overridden only in tests.
	newScanner func(existing []Entry, deadline time.Time) pathScanner
	now        func() time.Time
	openDir    func(string) (fs.ReadDirFile, error)
	maxVisited int
}

var _ existingEntriesConsumer = (*additionalPathsCollector)(nil)

func newAdditionalPathsCollector(paths []PathSpec) *additionalPathsCollector {
	return &additionalPathsCollector{
		paths:      paths,
		newScanner: newPlatformPathScanner,
		now:        time.Now,
		openDir:    func(path string) (fs.ReadDirFile, error) { return os.Open(path) },
		maxVisited: maxDirectoryEntries,
	}
}

func (c *additionalPathsCollector) setExistingEntries(entries []Entry) {
	c.existing = entries
}

// Collect scans paths in order until the time, directory or result limit is reached.
func (c *additionalPathsCollector) Collect() ([]*Entry, []*Warning, error) {
	start := c.now()
	deadline := start.Add(additionalPathsScanBudget)
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	w := &pathWalk{
		seen:      make(map[string]struct{}),
		now:       c.now,
		deadline:  deadline,
		done:      ctx.Done(),
		openDir:   c.openDir,
		remaining: c.maxVisited,
	}
	// Filesystem calls (including root resolution) can't be cancelled. Bound the
	// whole walk once, rather than starting a goroutine for every file or batch.
	timedOut, ok := readBefore(ctx.Done(), &walkInFlight, func() bool {
		w.scanner = c.newScanner(c.existing, deadline)
		defer w.scanner.close()
		for _, spec := range c.paths {
			if w.stopped {
				break
			}
			w.scanSpec(spec)
		}
		return w.timedOut
	})
	if !ok && ctx.Err() == nil {
		return nil, []*Warning{warnf("additional paths scan skipped because the previous walk is still running; results are partial")}, nil
	}
	if !ok || timedOut {
		// The worker may still own the scanner. Never call finish concurrently
		// with it or let late results change the snapshot returned to the caller.
		w.mu.Lock()
		defer w.mu.Unlock()
		stage := "during initialization"
		if w.spec.Path != "" {
			stage = "while walking " + w.spec.Path
		}
		warning := warnf("additional paths scan stopped after %s %s; results are partial", additionalPathsScanBudget, stage)
		return slices.Clone(w.entries), append(slices.Clone(w.warnings), warning), nil
	}
	if w.skippedHeaders > 0 {
		w.warnings = append(w.warnings, warnf("additional paths scan skipped %d executable candidates because a previous header read was still running; results are partial", w.skippedHeaders))
	}
	finishDeadline := start.Add(additionalPathsFinishBudget)
	if incomplete := w.scanner.finish(w.entries, finishDeadline); incomplete > 0 {
		reason := "ran out of time"
		if c.now().Before(finishDeadline) {
			reason = "skipped metadata because a previous read was still running"
		}
		w.warnings = append(w.warnings, warnf("additional paths scan %s; version and publisher were not read for %d entries", reason, incomplete))
	}
	return w.entries, w.warnings, nil
}

// pathWalk is the state of one collection across all configured paths.
type pathWalk struct {
	// Only the walk writes these fields. The collector may take a snapshot at
	// the deadline. Never hold mu across I/O or mutate a published entry.
	mu       sync.Mutex
	spec     PathSpec
	entries  []*Entry
	warnings []*Warning

	scanner   pathScanner
	seen      map[string]struct{}
	stopped   bool
	timedOut  bool
	now       func() time.Time
	deadline  time.Time
	done      <-chan struct{}
	openDir   func(string) (fs.ReadDirFile, error)
	remaining int

	skippedHeaders int
}

func (w *pathWalk) warn(warning *Warning) {
	w.mu.Lock()
	w.warnings = append(w.warnings, warning)
	w.mu.Unlock()
}

func (w *pathWalk) scanSpec(spec PathSpec) {
	w.mu.Lock()
	w.spec = spec
	w.mu.Unlock()
	if w.overBudget() {
		return
	}

	// Only the fixed prefix was explicitly named. Resolve it once (e.g. /var
	// on macOS), never a directory introduced by a glob.
	prefix, parts := splitGlob(spec.Path)
	resolved, err := filepath.EvalSymlinks(prefix)
	if err != nil {
		resolved = prefix // Some volumes do not support resolution.
	}
	if w.overBudget() {
		return
	}
	info, err := os.Stat(resolved)
	if w.overBudget() {
		return
	}
	if err == nil && len(parts) == 0 {
		w.scanRoot(resolved, info)
		return
	}

	var matched bool
	if err == nil && info.IsDir() {
		matched, err = w.expandGlob(resolved, info, parts)
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		w.warn(w.scanner.accessWarning(spec.Path, err))
	} else if !matched && !w.stopped {
		w.warn(warnf("additional path %s: no such file or directory", spec.Path))
	}
}

func (w *pathWalk) scanRoot(path string, info fs.FileInfo) {
	switch {
	case info.IsDir():
		if w.scanner.isBundle(filepath.Base(path)) {
			w.addBundle(path)
			return
		}
		w.walkDir(path, info)
	case info.Mode().IsRegular():
		w.addFile(path, info)
	}
}

// readDir streams a directory for both glob expansion and the walk. Sorting
// within a batch keeps small directories in lexical order without buffering
// an arbitrarily large directory. Even unmatched names count against the cap.
func (w *pathWalk) readDir(path string, visit func(fs.DirEntry)) error {
	if w.overBudget() || w.remaining == 0 {
		return nil
	}
	dir, err := w.openDir(path)
	if err != nil {
		return err
	}
	defer dir.Close()
	for !w.overBudget() {
		batch, err := dir.ReadDir(min(directoryBatchSize, w.remaining))
		slices.SortFunc(batch, func(a, b fs.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
		for _, child := range batch {
			if w.overBudget() {
				return nil
			}
			w.remaining--
			visit(child)
			if w.remaining == 0 && !w.stopped {
				w.stopped = true
				w.warn(warnf("additional paths scan reached the directory entry limit while walking %s; results are partial", w.spec.Path))
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// Only macOS follows file links, and only to a regular file.
func (w *pathWalk) addFileLink(path string) {
	if !w.scanner.followFileLinks() {
		return
	}
	target, err := filepath.EvalSymlinks(path)
	if err != nil || w.overBudget() {
		return
	}
	info, err := os.Stat(target)
	if err == nil && info.Mode().IsRegular() && !w.overBudget() {
		w.addFile(target, info)
	}
}

// Each match starts its own depth and permission-error count.
func (w *pathWalk) walkDir(root string, rootInfo fs.FileInfo) {
	var denied int
	var firstDenied error
	var walk func(string, int)
	walk = func(dir string, depth int) {
		err := w.readDir(dir, func(d fs.DirEntry) {
			path := filepath.Join(dir, d.Name())
			switch {
			case d.Type()&fs.ModeIrregular != 0:
				// Windows can report a reparse point as both irregular and a directory.
				return
			case d.Type()&fs.ModeSymlink != 0:
				w.addFileLink(path)
			case d.IsDir():
				if w.scanner.isBundle(d.Name()) {
					w.addBundle(path)
				} else if depth < w.spec.MaxDepth {
					if info, err := d.Info(); err == nil && info.IsDir() && w.scanner.descend(rootInfo, info) {
						walk(path, depth+1)
					}
				}
			case d.Type().IsRegular():
				if info, err := d.Info(); err == nil && info.Mode().IsRegular() && !w.overBudget() {
					w.addFile(path, info)
				}
			}
		})
		if err != nil {
			switch {
			case dir == root:
				w.warn(w.scanner.accessWarning(root, err))
			case errors.Is(err, fs.ErrPermission):
				if denied == 0 {
					firstDenied = err
				}
				denied++
			}
		}
	}
	walk(root, 1)
	if denied > 0 {
		folders := "folders"
		if denied == 1 {
			folders = "folder"
		}
		err := fmt.Errorf("%d %s below it could not be read, first: %w", denied, folders, firstDenied)
		w.warn(w.scanner.accessWarning(root, err))
	}
}

// Collectors are recreated on every request, but a native read can outlive
// Collect. Keep one slot per phase across requests so a stuck version lookup
// cannot prevent subsequent scans from identifying executables.
var (
	walkInFlight         atomic.Bool
	headerReadInFlight   atomic.Bool
	metadataReadInFlight atomic.Bool
)

// readBefore returns false if the deadline passes or a previous read is still
// running. Only the worker releases the slot: the underlying I/O cannot be
// cancelled. An abandoned read must not modify the returned snapshot.
func readBefore[T any](done <-chan struct{}, inFlight *atomic.Bool, read func() T) (T, bool) {
	var zero T
	select {
	case <-done:
		return zero, false
	default:
	}
	if !inFlight.CompareAndSwap(false, true) {
		return zero, false
	}
	result := make(chan T, 1)
	go func() {
		v := read()
		// Release before publishing the result so the next file can start immediately.
		inFlight.Store(false)
		result <- v
	}()
	select {
	case r := <-result:
		return r, true
	case <-done:
		return zero, false
	}
}

func (w *pathWalk) overBudget() bool {
	if !w.stopped && !w.now().Before(w.deadline) {
		w.stopped = true
		w.timedOut = true
	}
	return w.stopped
}

func (w *pathWalk) addBundle(resolved string) {
	if w.markSeen(resolved) || w.scanner.ownedByPath(resolved, true) {
		return
	}
	e, warning := w.scanner.bundleEntry(resolved)
	if warning != nil {
		w.warn(warning)
	}
	if e == nil {
		// bundleEntry also returns nil when the deadline passed during its read,
		// and this bundle may be the last item of the scan.
		w.overBudget()
		return
	}
	w.add(e)
}

// addFile applies the path rules before opening the file: on Windows the first
// open of an executable can wait on an antivirus scan of the whole file. Each
// stage can be slow, so the deadline is checked after each one, whatever it found.
func (w *pathWalk) addFile(resolved string, info fs.FileInfo) {
	if !w.scanner.candidate(resolved, info) || w.markSeen(resolved) {
		return
	}
	if claimed := w.scanner.ownedByPath(resolved, false); w.overBudget() || claimed {
		return
	}
	scanner := w.scanner
	e, ok := readBefore(w.done, &headerReadInFlight, func() *Entry {
		return scanner.executableEntry(resolved, info)
	})
	if w.overBudget() {
		return
	}
	if !ok {
		w.skippedHeaders++
		return
	}
	if e == nil {
		return
	}
	if claimed := w.scanner.owned(resolved); w.overBudget() || claimed {
		return
	}
	w.add(e)
}

// markSeen records path and reports whether an earlier configured path, glob
// match or link already led to it.
func (w *pathWalk) markSeen(path string) bool {
	k := w.scanner.key(path)
	if _, ok := w.seen[k]; ok {
		return true
	}
	w.seen[k] = struct{}{}
	return false
}

// add keeps e unless the scan is out of time: the rules that checked e may have
// stopped loading their data at the deadline.
func (w *pathWalk) add(e *Entry) {
	if w.overBudget() {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.entries = append(w.entries, e)
	if len(w.entries) >= MaxAdditionalPathEntries {
		w.stopped = true
		w.warnings = append(w.warnings, warnf("additional paths scan stopped at %d entries while walking %s; later paths were not scanned", MaxAdditionalPathEntries, w.spec.Path))
	}
}

// splitGlob splits an absolute pattern just before the first wildcard component.
func splitGlob(pattern string) (string, []string) {
	pattern = filepath.Clean(pattern)
	volume := filepath.VolumeName(pattern)
	sep := string(filepath.Separator)
	parts := strings.Split(strings.TrimPrefix(pattern[len(volume):], sep), sep)
	for i, part := range parts {
		if hasGlobMeta(part) {
			return volume + sep + strings.Join(parts[:i], sep), parts[i:]
		}
	}
	return pattern, nil
}

// expandGlob passes each match straight to the scan. After the first wildcard,
// even a literal component can be a link. Inspect it without following it,
// just as for a directory entry found by the walk.
func (w *pathWalk) expandGlob(prefix string, rootInfo fs.FileInfo, parts []string) (bool, error) {
	var matched bool
	var accessErr error
	record := func(err error) {
		if accessErr == nil && errors.Is(err, fs.ErrPermission) {
			accessErr = err
		}
	}
	var expand func(string, []string)
	expand = func(dir string, parts []string) {
		if w.overBudget() {
			return
		}
		visit := func(path string, info fs.FileInfo, err error) {
			if err != nil || w.overBudget() {
				record(err)
				return
			}
			last := len(parts) == 1
			if last {
				matched = true
			}
			if info.Mode()&(fs.ModeSymlink|fs.ModeIrregular) != 0 {
				if last {
					w.addFileLink(path)
				}
				return
			}
			if info.IsDir() && !w.scanner.descend(rootInfo, info) {
				return
			}
			if last {
				w.scanRoot(path, info)
			} else if info.IsDir() {
				expand(path, parts[1:])
			}
		}
		part := parts[0]
		if !hasGlobMeta(part) {
			path := filepath.Join(dir, part)
			info, err := os.Lstat(path)
			visit(path, info, err)
			return
		}
		record(w.readDir(dir, func(child fs.DirEntry) {
			if ok, _ := filepath.Match(part, child.Name()); ok {
				info, err := child.Info()
				visit(filepath.Join(dir, child.Name()), info, err)
			}
		}))
	}
	expand(prefix, parts)
	return matched, accessErr
}

func hasGlobMeta(path string) bool {
	magic := `*?[`
	if filepath.Separator != '\\' {
		magic = `*?[\`
	}
	return strings.ContainsAny(path, magic)
}

// hasBundleAncestor reports whether any directory above the last element of path
// has the given extension (for example ".app").
func hasBundleAncestor(path, ext string) bool {
	dir := filepath.Dir(path)
	for {
		if strings.HasSuffix(strings.ToLower(filepath.Base(dir)), ext) {
			return true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return false
		}
		dir = parent
	}
}

// isUnderDir reports whether path equals dir or lies below it. Both must already
// be normalized the same way.
func isUnderDir(path, dir string) bool {
	if dir == "" {
		return false
	}
	dir = strings.TrimRight(dir, `/\`)
	if path == dir {
		return true
	}
	return strings.HasPrefix(path, dir) && len(path) > len(dir) && (path[len(dir)] == '/' || path[len(dir)] == '\\')
}
