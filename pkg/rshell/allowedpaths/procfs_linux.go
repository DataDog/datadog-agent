// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux

package allowedpaths

import (
	"io/fs"
	"os"
	"path/filepath"
	"syscall"

	"github.com/DataDog/datadog-agent/pkg/rshell/allowedpaths/internal/fsstat"
)

func rootProcFSStatus(r *os.Root) procFSStatus {
	isProc, err := fsstat.IsProcFS(r, ".")
	if err != nil {
		return procFSUnknown
	}
	if isProc {
		return procFSYes
	}
	return procFSNo
}

func sameDevice(a, b fs.FileInfo) bool {
	if a == nil || b == nil {
		return false
	}
	sa, okA := a.Sys().(*syscall.Stat_t)
	sb, okB := b.Sys().(*syscall.Stat_t)
	return okA && okB && sa.Dev == sb.Dev
}

// isProcFSMagicLink reports whether a symlink at partial inside ar with
// Lstat metadata info and readlink result target is a Linux procfs magic link
// (such as /proc/<pid>/root, /proc/<pid>/cwd, /proc/<pid>/exe,
// /proc/<pid>/fd/*, or /proc/<pid>/map_files/*).
//
// On Linux, procfs magic links jump directly to a dentry/vfsmount in the
// target process's mount namespace, whereas readlink() returns a display path
// relative to that namespace (for example "/" for /proc/<pid>/root).
// Re-resolving that string against host sandbox roots silently targets the
// wrong mount namespace and bypasses os.Root's rejection of procfs portals.
// Ordinary procfs symlinks (/proc/self, /proc/thread-self, /proc/mounts,
// /proc/net) have relative targets and remain traversable.
//
// When info shares the root's device ID (no mount crossed), the cached root
// filesystem classification answers with zero extra syscalls. Only cross-mount
// absolute symlinks fall back to fsstat.IsProcFS.
func isProcFSMagicLink(ar *root, partial string, info fs.FileInfo, target string) bool {
	if !filepath.IsAbs(target) {
		return false
	}
	if ar.procFS != procFSUnknown && sameDevice(ar.identity, info) {
		return ar.procFS == procFSYes
	}
	isProc, err := fsstat.IsProcFS(ar.root, partial)
	if err != nil {
		// Fail closed if the symlink's filesystem cannot be verified.
		return true
	}
	return isProc
}

// IsProcFSMagicLink reports whether path resolves (without following the final
// component) to a Linux procfs magic link. Builtins that walk symlinks via
// LstatFile + ReadlinkFile (such as cd -P and pwd -P) call this before
// splicing an absolute target back into path resolution.
func (s *Sandbox) IsProcFSMagicLink(path, cwd string) bool {
	absPath := toAbs(path, cwd)
	ar, relPath, ok := s.resolve(absPath)
	if !ok {
		return false
	}
	info, err := ar.root.Lstat(relPath)
	if err != nil {
		if !isPathEscapeError(err) {
			return false
		}
		ar, relPath, ok = s.resolveRootFollowingSymlinks(absPath, true)
		if !ok {
			return false
		}
		info, err = ar.root.Lstat(relPath)
		if err != nil {
			return false
		}
	}
	if info.Mode()&fs.ModeSymlink == 0 {
		return false
	}
	target, err := ar.root.Readlink(relPath)
	if err != nil {
		return false
	}
	return isProcFSMagicLink(ar, relPath, info, target)
}
