// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package artifactstore atomically publishes immutable artifacts in a filesystem cache.

package artifactstore

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/gofrs/flock"
)

const (
	artifactsDirectoryName  = "artifacts"
	locksDirectoryName      = "locks"
	metadataDirectoryName   = "metadata"
	stagingDirectoryName    = "staging"
	stagingDirectoryPrefix  = "artifact-"
	lockFileSuffix          = ".lock"
	sizeFileSuffix          = ".size"
	privateDirectoryMode    = 0o700
	defaultLockPollInterval = 100 * time.Millisecond
)

// Key identifies an artifact variant, such as package/sha256-digest/materialization.
type Key struct {
	Namespace string
	ID        string
	Variant   string
}

func (k Key) String() string {
	return k.Namespace + ":" + k.ID + "/" + k.Variant
}

// Lease is a shared lease on a cached artifact directory. While a lease is held,
// the artifact is neither repaired nor evicted.
type Lease struct {
	Directory string
	lock      *keyLock
}

// Release releases the lease. It is safe to call multiple times and on a nil Lease.
func (l *Lease) Release() error {
	if l == nil || l.lock == nil {
		return nil
	}
	return l.lock.unlock()
}

// PopulateFunc writes a complete artifact into stagingDirectory.
type PopulateFunc func(ctx context.Context, stagingDirectory string) error

// ValidateFunc verifies an artifact
type ValidateFunc func(ctx context.Context, artifactDirectory string) error

// Store coordinates concurrent access to artifacts. File locks coordinate
// leases and eviction across processes.
type Store struct {
	root             string
	lockPollInterval time.Duration
	now              func() time.Time

	// pins counts in-progress Acquire calls per key. Prune skips pinned keys, so
	// an artifact is not evicted between its publication and the caller's lease.
	pinsMu sync.Mutex
	pins   map[Key]int

	// pruneMu lets only one Prune run at a time on this Store.
	pruneMu sync.Mutex
}

type storePaths struct {
	artifactDirectory      string
	lockFile               string
	size                   sizeRecord
	stagingParentDirectory string
}

func New(root string) (*Store, error) {
	if root == "" {
		return nil, errors.New("artifact store root is required")
	}
	if !filepath.IsAbs(root) {
		return nil, fmt.Errorf("artifact store root %q must be absolute", root)
	}

	cleanRoot := filepath.Clean(root)
	if cleanRoot == filepath.VolumeName(cleanRoot)+string(filepath.Separator) {
		return nil, fmt.Errorf("artifact store root %q cannot be a filesystem root", root)
	}

	return &Store{
		root:             cleanRoot,
		lockPollInterval: defaultLockPollInterval,
		now:              time.Now,
		pins:             make(map[Key]int),
	}, nil
}

// Acquire returns a lease on a validated artifact, populating and publishing it
// on a cache miss.
func (s *Store) Acquire(ctx context.Context, key Key, populate PopulateFunc, validate ValidateFunc) (*Lease, error) {
	if err := validateRequest(ctx, key, populate, validate); err != nil {
		return nil, err
	}
	if err := createPrivateDirectory(s.root); err != nil {
		return nil, fmt.Errorf("could not create artifact store root: %w", err)
	}

	s.pin(key)
	defer s.unpin(key)

	paths := s.paths(key)
	lock, err := newKeyLock(key, paths)
	if err != nil {
		return nil, err
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		// Fast path: reuse a valid cached artifact under a shared lock.
		locked, err := lock.tryShared()
		if err != nil {
			return nil, err
		}
		if locked {
			usable, err := isArtifactUsable(ctx, paths.artifactDirectory, validate)
			if err == nil && usable {
				s.touch(paths.artifactDirectory)
				return &Lease{Directory: paths.artifactDirectory, lock: lock}, nil
			}
			err = errors.Join(err, lock.unlock())
			if err != nil {
				return nil, fmt.Errorf("could not inspect artifact %s: %w", key, err)
			}
		}

		// Slow path: populate or repair under an exclusive lock, then retry the fast path.
		locked, err = lock.tryExclusive()
		if err != nil {
			return nil, err
		}
		if locked {
			err := s.ensureLocked(ctx, key, paths, populate, validate)
			if err := errors.Join(err, lock.unlock()); err != nil {
				return nil, err
			}
			continue
		}

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(s.lockPollInterval):
		}
	}
}

func (s *Store) ensureLocked(ctx context.Context, key Key, paths storePaths, populate PopulateFunc, validate ValidateFunc) error {
	usable, err := isArtifactUsable(ctx, paths.artifactDirectory, validate)
	if err != nil {
		return fmt.Errorf("could not inspect artifact %s after acquiring exclusive lock: %w", key, err)
	}
	if usable {
		return nil
	}
	return s.populateAndPublish(ctx, key, paths, populate, validate)
}

func (s *Store) populateAndPublish(ctx context.Context, key Key, paths storePaths, populate PopulateFunc, validate ValidateFunc) error {
	// Remove an existing entry that failed validation. Its size record is left
	// in place and overwritten below before the new artifact is published.
	if err := os.RemoveAll(paths.artifactDirectory); err != nil {
		return fmt.Errorf("could not remove unusable artifact %s: %w", key, err)
	}

	// Populate and validate in a private staging directory.
	if err := prepareStagingParent(paths); err != nil {
		return fmt.Errorf("could not prepare staging for artifact %s: %w", key, err)
	}
	defer func() {
		_ = os.RemoveAll(paths.stagingParentDirectory)
	}()

	stagingRoot, err := os.MkdirTemp(paths.stagingParentDirectory, stagingDirectoryPrefix)
	if err != nil {
		return fmt.Errorf("could not create staging directory for artifact %s: %w", key, err)
	}
	if err := populate(ctx, stagingRoot); err != nil {
		return fmt.Errorf("could not populate artifact %s: %w", key, err)
	}
	if err := validate(ctx, stagingRoot); err != nil {
		return fmt.Errorf("could not validate artifact %s: %w", key, err)
	}
	// Record the size before publishing so every published artifact has one.
	sizeBytes, err := measure(ctx, stagingRoot)
	if err != nil {
		return fmt.Errorf("could not measure artifact %s: %w", key, err)
	}
	if err := paths.size.store(sizeBytes); err != nil {
		return fmt.Errorf("could not record size of artifact %s: %w", key, err)
	}

	// Atomically publish the complete artifact.
	if err := createPrivateDirectory(filepath.Dir(paths.artifactDirectory)); err != nil {
		return fmt.Errorf("could not create artifact cache directory: %w", err)
	}
	if err := os.Rename(stagingRoot, paths.artifactDirectory); err != nil {
		return fmt.Errorf("could not publish artifact %s: %w", key, err)
	}
	// Mark the new artifact as most recently used for LRU eviction.
	s.touch(paths.artifactDirectory)
	return nil
}

// touch records a use of the artifact through its directory modification time,
// which Prune uses for LRU ordering. Failure only degrades eviction ordering.
func (s *Store) touch(directory string) {
	now := s.now()
	_ = os.Chtimes(directory, now, now)
}

func (s *Store) pin(key Key) {
	s.pinsMu.Lock()
	s.pins[key]++
	s.pinsMu.Unlock()
}

func (s *Store) unpin(key Key) {
	s.pinsMu.Lock()
	if s.pins[key] <= 1 {
		delete(s.pins, key)
	} else {
		s.pins[key]--
	}
	s.pinsMu.Unlock()
}

func (s *Store) isPinned(key Key) bool {
	s.pinsMu.Lock()
	defer s.pinsMu.Unlock()
	return s.pins[key] > 0
}

func (s *Store) paths(key Key) storePaths {
	return storePaths{
		artifactDirectory: filepath.Join(s.root, artifactsDirectoryName, key.Namespace, key.ID, key.Variant),
		lockFile:          filepath.Join(s.root, locksDirectoryName, key.Namespace, key.ID, key.Variant+lockFileSuffix),
		size: sizeRecord{
			path: filepath.Join(s.root, metadataDirectoryName, key.Namespace, key.ID, key.Variant+sizeFileSuffix),
		},
		stagingParentDirectory: filepath.Join(s.root, stagingDirectoryName, key.Namespace, key.ID, key.Variant),
	}
}

// keyLock is the cross-process lock guarding one artifact key. Shared holders
// use the artifact; an exclusive holder populates, repairs, or evicts it.
type keyLock struct {
	key  Key
	lock *flock.Flock
}

func newKeyLock(key Key, paths storePaths) (*keyLock, error) {
	if err := createPrivateDirectory(filepath.Dir(paths.lockFile)); err != nil {
		return nil, fmt.Errorf("could not create lock directory for artifact %s: %w", key, err)
	}
	return &keyLock{key: key, lock: flock.New(paths.lockFile)}, nil
}

func (l *keyLock) tryShared() (bool, error) {
	locked, err := l.lock.TryRLock()
	if err != nil {
		return false, fmt.Errorf("could not acquire shared lock for artifact %s: %w", l.key, err)
	}
	return locked, nil
}

func (l *keyLock) tryExclusive() (bool, error) {
	locked, err := l.lock.TryLock()
	if err != nil {
		return false, fmt.Errorf("could not acquire exclusive lock for artifact %s: %w", l.key, err)
	}
	return locked, nil
}

// unlock releases the lock. It is a no-op when the lock is not held.
func (l *keyLock) unlock() error {
	if err := l.lock.Unlock(); err != nil {
		return fmt.Errorf("could not release lock for artifact %s: %w", l.key, err)
	}
	return nil
}

func validateRequest(ctx context.Context, key Key, populate PopulateFunc, validate ValidateFunc) error {
	if populate == nil {
		return errors.New("artifact populate function is required")
	}
	if validate == nil {
		return errors.New("artifact validate function is required")
	}
	if err := validateKey(key); err != nil {
		return err
	}
	return ctx.Err()
}

func validateKey(key Key) error {
	for _, component := range []struct {
		name  string
		value string
	}{
		{name: "namespace", value: key.Namespace},
		{name: "id", value: key.ID},
		{name: "variant", value: key.Variant},
	} {
		if !isPathComponent(component.value) {
			return fmt.Errorf("artifact key %s %q must be a single, non-empty path component", component.name, component.value)
		}
	}
	return nil
}

func isPathComponent(value string) bool {
	return value != "" && value != "." && filepath.IsLocal(value) && !strings.ContainsAny(value, `/\`)
}

func isArtifactUsable(ctx context.Context, directory string, validate ValidateFunc) (bool, error) {
	info, err := os.Lstat(directory)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.IsDir() {
		return false, nil
	}
	if err := validate(ctx, directory); err != nil {
		if contextErr := ctx.Err(); contextErr != nil {
			return false, contextErr
		}
		return false, nil
	}
	return true, nil
}

func createPrivateDirectory(path string) error {
	if err := os.MkdirAll(path, privateDirectoryMode); err != nil {
		return err
	}
	return os.Chmod(path, privateDirectoryMode)
}

func prepareStagingParent(paths storePaths) error {
	if err := os.RemoveAll(paths.stagingParentDirectory); err != nil {
		return err
	}
	return createPrivateDirectory(paths.stagingParentDirectory)
}
