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
	"io/fs"
	"os"
	"path/filepath"
	"strings"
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

	// newScanner and now are overridden only in tests.
	newScanner func(existing []Entry, deadline time.Time) pathScanner
	now        func() time.Time
}

var _ existingEntriesConsumer = (*additionalPathsCollector)(nil)

func newAdditionalPathsCollector(paths []PathSpec) *additionalPathsCollector {
	return &additionalPathsCollector{
		paths:      paths,
		newScanner: newPlatformPathScanner,
		now:        time.Now,
	}
}

func (c *additionalPathsCollector) setExistingEntries(entries []Entry) {
	c.existing = entries
}

// Collect walks every configured path in order and stops at
// MaxAdditionalPathEntries entries in total.
func (c *additionalPathsCollector) Collect() ([]*Entry, []*Warning, error) {
	start := c.now()
	deadline := start.Add(additionalPathsScanBudget)
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	w := &pathWalk{
		scanner:  c.newScanner(c.existing, deadline),
		seen:     make(map[string]struct{}),
		now:      c.now,
		deadline: deadline,
		done:     ctx.Done(),
	}
	for _, spec := range c.paths {
		if w.stopped {
			break
		}
		w.scanSpec(spec)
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
	scanner  pathScanner
	entries  []*Entry
	warnings []*Warning
	seen     map[string]struct{}
	stopped  bool
	now      func() time.Time
	deadline time.Time
	done     <-chan struct{}
	spec     PathSpec

	skippedHeaders int
}

func (w *pathWalk) scanSpec(spec PathSpec) {
	w.spec = spec
	if w.overBudget() {
		return
	}
	matches, accessErr := expandGlob(spec.Path, w.pastDeadline)
	if w.overBudget() {
		return
	}
	if accessErr != nil {
		w.warnings = append(w.warnings, w.scanner.accessWarning(spec.Path, accessErr))
	} else if len(matches) == 0 {
		w.warnings = append(w.warnings, warnf("additional path %s: no such file or directory", spec.Path))
	}
	for _, match := range matches {
		if w.stopped || w.overBudget() {
			return
		}
		w.scanRoot(match)
	}
}

// scanRoot handles one glob match. The match itself is resolved if it is or sits
// below a symlink, because the administrator named it, and so that every path found
// below it is canonical for duplicate detection.
func (w *pathWalk) scanRoot(path string) {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		// Some volumes (network shares, RAM disks on Windows) do not support
		// resolution; the path is still usable as named.
		resolved = path
	}
	info, err := os.Stat(resolved)
	if err != nil {
		w.warnings = append(w.warnings, w.scanner.accessWarning(path, err))
		return
	}
	switch {
	case info.IsDir():
		if w.scanner.isBundle(filepath.Base(resolved)) {
			w.addBundle(resolved)
			return
		}
		w.walkDir(resolved, info)
	case info.Mode().IsRegular():
		w.addFile(resolved, info)
	}
}

// walkDir reports what sits below root, down to the path's max_depth. An item
// directly inside root is at depth 1. Folders below root that cannot be read for
// lack of permission are reported together in one warning. WalkDir lists a folder,
// root included, when the callback returns nil for it, so the deadline is checked
// right before that.
func (w *pathWalk) walkDir(root string, rootInfo fs.FileInfo) {
	var denied int
	var firstDenied error
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			switch {
			case path == root:
				w.warnings = append(w.warnings, w.scanner.accessWarning(path, err))
			case errors.Is(err, fs.ErrPermission):
				if denied == 0 {
					firstDenied = err
				}
				denied++
			}
			return nil
		}
		if w.stopped || w.overBudget() {
			return filepath.SkipAll
		}
		if path == root {
			return nil
		}
		mode := d.Type()
		switch {
		case mode&(fs.ModeSymlink|fs.ModeIrregular) != 0:
			// Symlinks, junctions, mount points and other reparse points. Some
			// Windows reparse points, such as cloud placeholder folders, are also
			// directories, which WalkDir would enter.
			if d.IsDir() {
				return filepath.SkipDir
			}
			if !w.scanner.followFileLinks() {
				return nil
			}
			target, err := filepath.EvalSymlinks(path)
			if err != nil {
				return nil
			}
			info, err := os.Stat(target)
			if err == nil && info.Mode().IsRegular() {
				w.addFile(target, info)
			}
		case mode.IsDir():
			if w.scanner.isBundle(d.Name()) {
				w.addBundle(path)
				return filepath.SkipDir
			}
			if depthBelow(root, path) >= w.spec.MaxDepth {
				return filepath.SkipDir
			}
			info, err := d.Info()
			if err != nil || !w.scanner.descend(rootInfo, info) {
				return filepath.SkipDir
			}
			if w.overBudget() {
				return filepath.SkipAll
			}
		case mode.IsRegular():
			if info, err := d.Info(); err == nil {
				w.addFile(path, info)
			}
		}
		return nil
	})
	if denied > 0 {
		folders := "folders"
		if denied == 1 {
			folders = "folder"
		}
		err := fmt.Errorf("%d %s below it could not be read, first: %w", denied, folders, firstDenied)
		w.warnings = append(w.warnings, w.scanner.accessWarning(root, err))
	}
}

// Collectors are recreated on every request, but a native read can outlive
// Collect. Keep one slot per phase across requests so a stuck version lookup
// cannot prevent subsequent scans from identifying executables.
var (
	headerReadInFlight   atomic.Bool
	metadataReadInFlight atomic.Bool
)

// readBefore returns false if the deadline passes or a previous read is still
// running. Only the worker releases the slot: the underlying I/O cannot be
// cancelled. An abandoned read must not modify shared state.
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

// depthBelow returns how many levels path sits below root.
func depthBelow(root, path string) int {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return 0
	}
	return strings.Count(rel, string(filepath.Separator)) + 1
}

func (w *pathWalk) pastDeadline() bool {
	return !w.now().Before(w.deadline)
}

func (w *pathWalk) overBudget() bool {
	if !w.pastDeadline() {
		return false
	}
	w.stopped = true
	w.warnings = append(w.warnings, warnf("additional paths scan stopped after %s while walking %s; results are partial", additionalPathsScanBudget, w.spec.Path))
	return true
}

func (w *pathWalk) addBundle(path string) {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		resolved = path
	}
	if w.markSeen(resolved) || w.scanner.ownedByPath(resolved, true) {
		return
	}
	e, warning := w.scanner.bundleEntry(resolved)
	if warning != nil {
		w.warnings = append(w.warnings, warning)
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
	if w.stopped || w.overBudget() {
		return
	}
	w.entries = append(w.entries, e)
	if len(w.entries) >= MaxAdditionalPathEntries {
		w.stopped = true
		w.warnings = append(w.warnings, warnf("additional paths scan stopped at %d entries while walking %s; later paths were not scanned", MaxAdditionalPathEntries, w.spec.Path))
	}
}

// expandGlob returns the existing paths that match pattern, in directory order.
// It also returns the first permission error met along the way, so that a path
// hidden by access control is reported as such rather than as missing:
// filepath.Glob matches the same way but drops those errors. It returns no match
// once expired reports true.
func expandGlob(pattern string, expired func() bool) ([]string, error) {
	pattern = filepath.Clean(pattern)
	if !hasGlobMeta(pattern) {
		if _, err := os.Lstat(pattern); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil, nil
			}
			return nil, err
		}
		return []string{pattern}, nil
	}

	volume := filepath.VolumeName(pattern)
	sep := string(filepath.Separator)
	current := []string{volume + sep}
	var accessErr error
	record := func(err error) {
		if accessErr == nil && errors.Is(err, fs.ErrPermission) {
			accessErr = err
		}
	}

	for _, part := range strings.Split(strings.Trim(pattern[len(volume):], sep), sep) {
		var next []string
		for _, dir := range current {
			if expired() {
				return nil, accessErr
			}
			if !hasGlobMeta(part) {
				candidate := filepath.Join(dir, part)
				if _, err := os.Lstat(candidate); err != nil {
					record(err)
					continue
				}
				next = append(next, candidate)
				continue
			}
			children, err := os.ReadDir(dir)
			if err != nil {
				record(err)
				continue
			}
			for _, child := range children {
				if ok, _ := filepath.Match(part, child.Name()); ok {
					next = append(next, filepath.Join(dir, child.Name()))
				}
			}
		}
		current = next
		if len(current) == 0 {
			break
		}
	}
	return current, accessErr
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
