// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package allowedpaths

import (
	"io"
	"os"
)

// OpenPinned opens the regular file at path read-only through the sandbox
// (directories and other non-regular files are refused, as by OpenRegular)
// and returns a handle
// that keeps the validated file's name from being swapped while it is held.
// The caller must Close it once it is done with the file.
//
// It exists for builtins that must hand a path *string* to an API that
// re-resolves the name itself (Windows EvtQuery for get-winevent --Path), so
// the usual "validate, then use the handle" pattern is not available. A
// plain sandbox handle is not enough there: os.Root opens files with
// FILE_SHARE_DELETE, so the directory entry can be renamed away and replaced
// by a symlink while the other API resolves the name, then restored
// afterwards. The returned handle is a second, read-only handle to the same
// object that denies FILE_SHARE_DELETE. While it is held, the validated entry
// cannot be renamed, deleted or replaced, and its parent directories cannot be
// renamed (NTFS refuses to rename a directory with an open descendant). This
// is verified on local NTFS only. Writes remain shared, so the contents can
// still change; only swaps of the entry and its parents are blocked.
//
// The pin is taken from the sandbox-opened handle, not from the path, so it is
// the file the sandbox approved. Its identity is also compared with the
// sandbox's own view of the path, and a mismatch is an error.
//
// Name reports the file's real path, read back from the pinned handle (see
// PinnedFile). Hand that name, not the caller's path, to the API that
// re-resolves it: the caller's path can go through a link above the
// AllowedPaths root, or a root that is itself a link, which the pin cannot
// lock (it is not a directory that contains the file), so retargeting it
// would send the API to another file while the sandbox, anchored to its root
// handle, still sees the approved one. The real path goes only through
// directories that contain the file, all of which the pin locks.
//
// Only Windows implements this; other platforms return an error wrapping
// errors.ErrUnsupported.
func (s *Sandbox) OpenPinned(path, cwd string) (PinnedFile, error) {
	if s == nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: os.ErrPermission}
	}
	return s.openPinned(path, cwd)
}

// PinnedFile is a pin taken by OpenPinned.
type PinnedFile interface {
	// Close releases the pin. It is safe to call more than once.
	io.Closer
	// Name is the file's real path as Windows reports it for the pinned
	// handle (GetFinalPathNameByHandle): absolute, with links resolved and
	// the on-disk case, in the \\?\ form (\\?\C:\dir\file.evtx, or
	// \\?\UNC\server\share\... on a share). The \\?\ prefix stops Win32 path
	// rewriting (such as trimming trailing dots), so the name opens exactly
	// the object it was read from; keep the prefix when passing it on.
	Name() string
}
