// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && bpf

package module

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"github.com/DataDog/datadog-agent/pkg/dyninst/module/statedir"
)

// Check storage before allocating BPF resources or starting any DI workers. In
// particular, disabling the debug cache must not bypass the tombstone check.
// The security policy is the same for automatic and explicit enablement. Empty
// tombstone and SymDB cache paths disable persistence and need no directory.
func prepareStorage(cfg *Config) error {
	var dirs []string
	if cfg.ProbeTombstoneFilePath != "" {
		dirs = append(dirs, filepath.Dir(cfg.ProbeTombstoneFilePath))
	}
	if cfg.SymDBUploadEnabled && cfg.SymDBCacheDir != "" {
		dirs = append(dirs, cfg.SymDBCacheDir)
	}
	if cfg.DiskCacheEnabled {
		dirs = append(dirs, cfg.DiskCacheConfig.DirPath)
	}
	for _, dir := range dirs {
		if err := prepareStorageDirectory(dir); err != nil {
			return fmt.Errorf("%s: %w", dir, err)
		}
	}
	return nil
}

func prepareStorageDirectory(dir string) error {
	if !filepath.IsAbs(dir) {
		return errors.New("a root-owned absolute directory is required")
	}
	if err := validateStorageDirectoryPath(dir); err != nil {
		return err
	}
	// Also validate the canonical ancestry: a trusted symlink must not hide
	// an untrusted parent of its target. Preserve nonexistent suffixes so a
	// sticky ancestor is not mistaken for the final storage directory.
	existing := filepath.Clean(dir)
	for {
		_, err := os.Stat(existing)
		if err == nil {
			break
		}
		if !errors.Is(err, os.ErrNotExist) || existing == filepath.Dir(existing) {
			return err
		}
		existing = filepath.Dir(existing)
	}
	resolved, err := filepath.EvalSymlinks(existing)
	if err != nil {
		return err
	}
	suffix, err := filepath.Rel(existing, dir)
	if err != nil {
		return err
	}
	if err := validateStorageDirectoryPath(filepath.Join(resolved, suffix)); err != nil {
		return err
	}
	if err := statedir.EnsureSecure(dir); err != nil {
		return err
	}
	if err := validateStorageDirectoryPath(dir); err != nil {
		return err
	}
	// A mode check alone cannot detect a read-only mount (and root can bypass
	// DAC). Actually create a private file, without leaving state behind.
	f, err := os.CreateTemp(dir, ".di-write-check-*")
	if err != nil {
		return err
	}
	_, writeErr := f.WriteString("DI storage write check\n")
	return errors.Join(writeErr, f.Close(), os.Remove(f.Name()))
}

func validateStorageDirectoryPath(dir string) error {
	// Root-owned sticky directories (e.g. /tmp) are safe only as ancestors of
	// a private root-owned directory; never use one directly as DI storage.
	for p := filepath.Clean(dir); ; p = filepath.Dir(p) {
		info, err := os.Stat(p)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err == nil {
			// Root-owned symlinks such as /var/run are legitimate, but an
			// unprivileged user's link could be retargeted after validation.
			linkInfo, linkErr := os.Lstat(p)
			if linkErr != nil {
				return linkErr
			}
			linkStat, ok := linkInfo.Sys().(*syscall.Stat_t)
			if !ok || linkStat.Uid != 0 {
				return fmt.Errorf("%s must be owned by root", p)
			}
			stat, ok := info.Sys().(*syscall.Stat_t)
			if !ok || stat.Uid != 0 || !info.IsDir() ||
				(info.Mode().Perm()&0o022 != 0 && (p == filepath.Clean(dir) || info.Mode()&os.ModeSticky == 0)) {
				return fmt.Errorf("%s must be a root-owned directory not writable by group or others", p)
			}
		}
		if p == filepath.Dir(p) {
			return nil
		}
	}
}
