// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package artifactstore

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// PruneResult summarizes a Store.Prune run.
type PruneResult struct {
	Evicted int
	// SkippedInUse counts artifacts that were leased or pinned (being acquired).
	SkippedInUse int
	// RemainingBytes is the approximate size of the artifacts left in the cache.
	RemainingBytes int64
	// Errors lists per-artifact failures that did not abort the run.
	Errors []error
}

type cacheEntry struct {
	key       Key
	paths     storePaths
	sizeBytes int64
	lastUsed  time.Time
}

// Prune evicts idle artifacts, least recently used first, until the cache is at
// or below maxBytes. maxBytes <= 0 disables eviction. Leased artifacts and artifacts being acquired through this
// Store are never evicted. Sizes come from the records written at publication, so
// the budget is approximate.
//
// Prune returns immediately when another Prune on this Store is running. A non-nil
// error means Prune aborted (context done or the store could not be read);
// per-artifact failures are reported in PruneResult.Errors.
func (s *Store) Prune(ctx context.Context, maxBytes int64) (PruneResult, error) {
	var result PruneResult
	if maxBytes <= 0 {
		return result, nil
	}
	// Concurrent prunes would duplicate work and over-evict; one is enough.
	if !s.pruneMu.TryLock() {
		return result, nil
	}
	defer s.pruneMu.Unlock()

	entries, err := s.scanArtifacts(ctx)
	if err != nil {
		return result, err
	}
	for _, entry := range entries {
		result.RemainingBytes += entry.sizeBytes
	}
	if result.RemainingBytes <= maxBytes {
		return result, nil
	}

	slices.SortFunc(entries, func(a, b cacheEntry) int {
		return cmp.Or(a.lastUsed.Compare(b.lastUsed), cmp.Compare(a.key.String(), b.key.String()))
	})
	for _, entry := range entries {
		if result.RemainingBytes <= maxBytes {
			break
		}
		if err := ctx.Err(); err != nil {
			return result, err
		}
		if s.isPinned(entry.key) {
			result.SkippedInUse++
			continue
		}
		evicted, err := s.evict(entry)
		switch {
		case err != nil:
			result.Errors = append(result.Errors, err)
		case !evicted:
			result.SkippedInUse++
		default:
			result.Evicted++
			result.RemainingBytes -= entry.sizeBytes
		}
	}
	return result, nil
}

// scanArtifacts lists the published artifacts. Unreadable directories are skipped.
func (s *Store) scanArtifacts(ctx context.Context) ([]cacheEntry, error) {
	// fs.Glob on os.DirFS keeps the store root from being parsed as a pattern.
	matches, err := fs.Glob(os.DirFS(filepath.Join(s.root, artifactsDirectoryName)), "*/*/*")
	if err != nil {
		return nil, err
	}
	entries := make([]cacheEntry, 0, len(matches))
	for _, match := range matches {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		namespace, rest, _ := strings.Cut(match, "/")
		id, variant, _ := strings.Cut(rest, "/")
		key := Key{Namespace: namespace, ID: id, Variant: variant}
		if validateKey(key) != nil {
			continue
		}
		paths := s.paths(key)
		info, err := os.Lstat(paths.artifactDirectory)
		if err != nil || !info.IsDir() {
			continue
		}
		// A missing size record only makes the estimate lower.
		sizeBytes, _ := paths.size.load()
		entries = append(entries, cacheEntry{key: key, paths: paths, sizeBytes: sizeBytes, lastUsed: info.ModTime()})
	}
	return entries, nil
}

// evict removes an artifact unless it is leased, and reports whether it did.
func (s *Store) evict(entry cacheEntry) (evicted bool, err error) {
	lock, err := newKeyLock(entry.key, entry.paths)
	if err != nil {
		return false, err
	}
	locked, err := lock.tryExclusive()
	if err != nil || !locked {
		return false, err
	}
	defer func() {
		err = errors.Join(err, lock.unlock())
	}()
	if err := os.RemoveAll(entry.paths.artifactDirectory); err != nil {
		return false, fmt.Errorf("could not remove artifact %s: %w", entry.key, err)
	}
	entry.paths.size.remove()
	return true, nil
}
