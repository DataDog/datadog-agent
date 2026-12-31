// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build !windows

package allowedpaths

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/DataDog/datadog-agent/pkg/rshell/allowedpaths/internal/writeopen"
)

// IsErrIsDirectory reports whether err is an "is a directory" error.
func IsErrIsDirectory(err error) bool {
	return errors.Is(err, syscall.EISDIR)
}

// FileIdentity extracts canonical file identity (dev+inode) from FileInfo.
// On Unix, this is extracted directly from Stat_t via info.Sys().
func FileIdentity(_ string, info fs.FileInfo, _ *Sandbox) (uint64, uint64, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, false
	}
	return uint64(st.Dev), uint64(st.Ino), true
}

// IsDevNullFile reports whether info identifies the platform's null device.
func IsDevNullFile(info fs.FileInfo) bool {
	nullInfo, err := os.Stat(os.DevNull)
	if err != nil {
		return false
	}
	dev, ino, ok := FileIdentity("", info, nil)
	nullDev, nullIno, nullOK := FileIdentity("", nullInfo, nil)
	return ok && nullOK && dev == nullDev && ino == nullIno
}

func sameOpenedRootAndPath(root *os.Root, path string) (bool, error) {
	rootInfo, err := root.Stat(".")
	if err != nil {
		return false, err
	}
	pathInfo, err := os.Stat(path)
	if err != nil {
		return false, err
	}
	rootDev, rootIno, rootOK := FileIdentity("", rootInfo, nil)
	pathDev, pathIno, pathOK := FileIdentity("", pathInfo, nil)
	if !rootOK || !pathOK {
		return false, nil
	}
	return rootDev == pathDev && rootIno == pathIno, nil
}

func (r *root) accessCheck(rel string, checkRead, checkWrite, checkExec bool) (fs.FileInfo, error) {
	// Write-only or exec-only checks (no read): single Stat + mode-bit
	// inspection. No TOCTOU because there is only one resolution.
	if !checkRead {
		info, err := r.root.Stat(rel)
		if err != nil {
			return nil, err
		}
		if !effectiveHasPerm(info, false, checkWrite, checkExec) {
			return info, os.ErrPermission
		}
		return info, nil
	}

	// Read checks: open-first to get an fd, then fstat the fd.
	// O_NONBLOCK prevents blocking on FIFOs (open returns immediately
	// even without a writer). It is harmless on regular files and dirs.
	f, openErr := r.root.OpenFile(rel, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if openErr != nil {
		// OpenFile failed. Possible reasons:
		//   - Permission denied on a regular file (kernel/ACL)
		//   - Unopenable type (Unix socket → ENXIO/EOPNOTSUPP)
		//   - Path does not exist or symlink escape blocked
		//
		// Fall back to Stat for metadata. This is NOT a TOCTOU risk:
		// the open already failed, so there is no fd pointing to a
		// wrong inode.
		info, err := r.root.Stat(rel)
		if err != nil {
			return nil, err
		}
		// For regular files, the open failure is the kernel's
		// authoritative answer (may reflect ACLs that mode bits
		// miss). Trust it.
		if info.Mode().IsRegular() {
			return info, os.ErrPermission
		}
		// Non-regular files that can't be opened (e.g. sockets):
		// fall back to mode-bit inspection.
		if !effectiveHasPerm(info, checkRead, checkWrite, checkExec) {
			return info, os.ErrPermission
		}
		return info, nil
	}

	// OpenFile succeeded — fstat the fd for metadata from this exact inode.
	info, err := f.Stat()
	closeErr := f.Close()
	if err != nil {
		return nil, err
	}
	if closeErr != nil {
		return nil, closeErr
	}

	// For regular files, the successful open proves read permission
	// (kernel-level, ACL-accurate). For FIFOs and directories,
	// O_NONBLOCK open succeeds regardless of read permission, so
	// mode-bit check is still needed.
	if !info.Mode().IsRegular() {
		if !effectiveHasPerm(info, checkRead, checkWrite, checkExec) {
			return info, os.ErrPermission
		}
		return info, nil
	}

	// Regular file: read proven. Check write/exec if needed.
	if checkWrite || checkExec {
		if !effectiveHasPerm(info, false, checkWrite, checkExec) {
			return info, os.ErrPermission
		}
	}
	return info, nil
}

// effectiveHasPerm checks whether the current process has the requested
// permission by inspecting the file's owner/group/other permission class
// that applies to the effective UID and GID of the running process.
//
// On Unix this uses the Stat_t from info.Sys() to determine the owning
// UID/GID and then selects the owner, group, or other permission bits
// accordingly.  If the type assertion fails (should not happen in practice),
// it falls back to checking any-class bits.
func effectiveHasPerm(info fs.FileInfo, checkRead, checkWrite, checkExec bool) bool {
	perm := info.Mode().Perm()

	// Determine which permission class applies to the current process.
	// Default to "other" bits and narrow down if we have Stat_t.
	ownerBits := fs.FileMode(0007) // other bits by default
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		uid := os.Getuid()
		if uid == 0 {
			// Root bypasses read/write permission checks (CAP_DAC_OVERRIDE).
			// Execute still requires at least one x bit to be set.
			if checkExec && perm&0111 == 0 {
				return false
			}
			return true
		}
		gid := os.Getgid()
		switch {
		case int(st.Uid) == uid:
			ownerBits = 0700
		case int(st.Gid) == gid:
			ownerBits = 0070
		default:
			ownerBits = 0007
			// Check supplementary groups — the process may belong to
			// additional groups beyond the primary GID.
			if groups, err := os.Getgroups(); err == nil {
				if slices.Contains(groups, int(st.Gid)) {
					ownerBits = 0070
				}
			}
		}
	}

	if checkRead {
		if perm&0444&ownerBits == 0 {
			return false
		}
	}
	if checkWrite {
		if perm&0222&ownerBits == 0 {
			return false
		}
	}
	if checkExec {
		if perm&0111&ownerBits == 0 {
			return false
		}
	}
	return true
}

// isPathExistenceOrNotDirError reports whether err is an existence or
// non-directory error from walking intermediate components before "..".
// CheckPath treats these as execution-time errors rather than policy denials.
func isPathExistenceOrNotDirError(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

// splitComponents splits a Unix path into non-empty components without
// collapsing "." or ".." so callers can walk them against the resolved location.
func splitComponents(path string) []string {
	var out []string
	start := 0
	for i := range len(path) {
		if path[i] != '/' {
			continue
		}
		if start < i {
			out = append(out, path[start:i])
		}
		start = i + 1
	}
	if start < len(path) {
		out = append(out, path[start:])
	}
	return out
}

// hasDotDotComponent reports whether path contains a ".." path component
// without allocating a component slice.
func hasDotDotComponent(path string) bool {
	start := 0
	for i := range len(path) {
		if path[i] != '/' {
			continue
		}
		if i-start == 2 && path[start] == '.' && path[start+1] == '.' {
			return true
		}
		start = i + 1
	}
	return len(path)-start == 2 && path[start] == '.' && path[start+1] == '.'
}

func countDotDot(parts []string) int {
	n := 0
	for _, p := range parts {
		if p == ".." {
			n++
		}
	}
	return n
}

func splitAbsBase(p string) (string, []string) {
	clean := filepath.Clean(p)
	if len(clean) > 0 && clean[0] == '/' {
		return "/", splitComponents(clean)
	}
	if clean == "." {
		return "", nil
	}
	return "", splitComponents(clean)
}

func joinAbsBase(base string, parts []string) string {
	if len(parts) == 0 {
		if base == "" {
			return "."
		}
		return base
	}
	if base == "" {
		return strings.Join(parts, "/")
	}
	if base[len(base)-1] == '/' {
		return base + strings.Join(parts, "/")
	}
	return base + "/" + strings.Join(parts, "/")
}

func prependComponents(prefix, rest []string) []string {
	out := make([]string, 0, len(prefix)+len(rest))
	out = append(out, prefix...)
	out = append(out, rest...)
	return out
}

func isUnderHostPrefix(p, hostPrefix string) bool {
	if hostPrefix == "" {
		return false
	}
	if hostPrefix == "/" {
		return strings.HasPrefix(p, "/")
	}
	return p == hostPrefix || strings.HasPrefix(p, hostPrefix+"/")
}

// resolveAbsPath resolves path (joined against cwd when relative) to an
// absolute path on Unix, walking one component at a time: ".." pops a level
// off the location resolved *so far*, and any component (including components
// of a logical cwd) found to be a symlink through a configured sandbox root
// is followed before continuing, whenever a later ".." could pop through it.
// This matches POSIX/kernel path-walk semantics while leaving components after
// the last ".." (including the final component, preserving lstat/readlink
// semantics) untouched for downstream os.Root / cross-root resolution.
//
// Components outside every configured root are joined lexically: Lstat cannot
// be performed on them without bypassing the sandbox, and resolve() rejects
// the resulting path downstream.
//
// Returns the underlying error (ENOENT, ENOTDIR, ELOOP, EACCES, or EPERM on
// path-escape races) if a component preceding ".." cannot be traversed.
func (s *Sandbox) resolveAbsPath(path, cwd string) (string, error) {
	abs, _, err := s.resolveAbsPathWithHops(path, cwd)
	return abs, err
}

func (s *Sandbox) resolveAbsPathWithHops(path, cwd string) (string, int, error) {
	if s == nil {
		return toAbs(path, cwd), 0, nil
	}
	if !hasDotDotComponent(path) {
		return filepath.Clean(toAbs(path, cwd)), 0, nil
	}

	var base string
	var parts []string
	var pending []string
	if filepath.IsAbs(path) {
		base = "/"
		pending = splitComponents(path)
	} else {
		// Walk cwd components as well so symlinks in a logical cwd are
		// resolved before ".." (or subsequent components) traverse them.
		var cwdParts []string
		base, cwdParts = splitAbsBase(cwd)
		pending = prependComponents(cwdParts, splitComponents(path))
	}

	var hostPrefixParts []string
	if s.hostPrefix != "" {
		hostPrefixParts = splitComponents(s.hostPrefix)
	}

	dotDotRemaining := countDotDot(pending)
	// minParts clamps ".." so host symlinks translated via hostPrefix cannot
	// pop above the host mount prefix into the container's own "/".
	minParts := 0
	// divergedAt is the component stack depth at which the walked path was
	// found to be neither inside nor an ancestor of any configured root;
	// deeper extensions cannot match a root until ".." pops below it.
	divergedAt := -1
	hops := 0
	for len(pending) > 0 {
		if dotDotRemaining == 0 {
			// No later ".." can pop through any remaining component; append
			// them lexically for downstream os.Root / cross-root handling.
			for _, rem := range pending {
				if rem != "." {
					parts = append(parts, rem)
				}
			}
			break
		}

		c := pending[0]
		pending = pending[1:]

		switch c {
		case ".":
			continue
		case "..":
			dotDotRemaining--
			if len(parts) > minParts {
				parts = parts[:len(parts)-1]
			}
			if divergedAt >= 0 && len(parts) < divergedAt {
				divergedAt = -1
			}
			continue
		}

		parts = append(parts, c)
		if divergedAt >= 0 && len(parts) >= divergedAt {
			continue
		}

		candidate := joinAbsBase(base, parts)
		ar, rel, ok := s.resolve(candidate)
		if !ok {
			if !s.isAncestorOfRoot(candidate) {
				divergedAt = len(parts)
			}
			continue
		}
		info, err := ar.root.Lstat(rel)
		if err != nil {
			// A later ".." depends on this component existing; return the
			// underlying error instead of collapsing past it.
			if isPathEscapeError(err) {
				return "", hops, os.ErrPermission
			}
			return "", hops, err
		}
		if !info.IsDir() && info.Mode()&fs.ModeSymlink == 0 {
			// The kernel rejects non-directory components before ".." with ENOTDIR.
			return "", hops, syscall.ENOTDIR
		}
		if info.Mode()&fs.ModeSymlink == 0 {
			continue
		}
		if hops >= maxSymlinkHops {
			return "", hops, syscall.ELOOP
		}
		target, err := ar.root.Readlink(rel)
		if err != nil {
			if isPathEscapeError(err) {
				return "", hops, os.ErrPermission
			}
			return "", hops, err
		}
		hops++

		// Pop the symlink component itself; its target replaces it.
		parts = parts[:len(parts)-1]
		divergedAt = -1

		if filepath.IsAbs(target) {
			base = "/"
			if s.hostPrefix != "" {
				// In containers, host symlinks use host-absolute paths (e.g.
				// /var/log/pods/...) without the mount prefix. Clamp ".." at
				// hostPrefix so "/.." stays at the host root instead of popping
				// into the container's own "/".
				parts = append(parts[:0], hostPrefixParts...)
				minParts = len(hostPrefixParts)
				rest := target
				if isUnderHostPrefix(target, s.hostPrefix) {
					rest = target[len(s.hostPrefix):]
				}
				targetParts := splitComponents(rest)
				dotDotRemaining += countDotDot(targetParts)
				pending = prependComponents(targetParts, pending)
			} else {
				parts = parts[:0]
				minParts = 0
				targetParts := splitComponents(target)
				dotDotRemaining += countDotDot(targetParts)
				pending = prependComponents(targetParts, pending)
			}
		} else {
			// Keep base/parts (parent dir of the symlink) as-is and prepend
			// target components so any ".." inside a relative symlink target
			// is also walked, not collapsed. Clamp ".." at hostPrefix when
			// following a relative symlink inside the host mount.
			if isUnderHostPrefix(candidate, s.hostPrefix) {
				minParts = len(hostPrefixParts)
			}
			targetParts := splitComponents(target)
			dotDotRemaining += countDotDot(targetParts)
			pending = prependComponents(targetParts, pending)
		}
	}
	return filepath.Clean(joinAbsBase(base, parts)), hops, nil
}

// resolveWriteAbsPath resolves path for write and remove operations.
//
// Write and remove operations keep literal symlink component names intact so
// writeopen's O_NOFOLLOW walk detects and rejects symlinks. When path contains
// "..", read operations (including pre-open non-regular-file guards such as
// rejectNonRegularRedirectTarget and tee's rejectNonRegularTarget) resolve
// ".." physically after following symlinks. Running resolveAbsPathWithHops
// here and failing closed whenever it errors, traverses a symlink, or diverges
// from the lexical path prevents guards and writes/removes from disagreeing on
// which file an operand names.
func (s *Sandbox) resolveWriteAbsPath(path, cwd string) (string, error) {
	lexical := filepath.Clean(toAbs(path, cwd))
	if s == nil || !hasDotDotComponent(path) {
		return lexical, nil
	}
	resolved, hops, err := s.resolveAbsPathWithHops(path, cwd)
	if err != nil {
		if hops > 0 && !errors.Is(err, syscall.ELOOP) {
			return "", writeopen.ErrSymlinkWriteTarget
		}
		return "", err
	}
	if resolved != lexical || hops > 0 {
		if ar, _, ok := s.resolve(resolved); !ok || ar.mode != pathModeReadWrite {
			return "", os.ErrPermission
		}
		return "", writeopen.ErrSymlinkWriteTarget
	}
	return lexical, nil
}
