// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux

package allowedpaths

import (
	"os"
	"path/filepath"

	"github.com/DataDog/datadog-agent/pkg/rshell/allowedpaths/internal/fsstat"
)

// isProcFSMagicLink reports whether a symlink at partial inside root with
// readlink result target is a Linux procfs magic link (such as
// /proc/<pid>/root, /proc/<pid>/cwd, /proc/<pid>/exe, /proc/<pid>/fd/*, or
// /proc/<pid>/map_files/*).
//
// On Linux, procfs magic links jump directly to a dentry/vfsmount in the
// target process's mount namespace, whereas readlink() returns a display path
// relative to that namespace (for example "/" for /proc/<pid>/root).
// Re-resolving that string against host sandbox roots silently targets the
// wrong mount namespace and bypasses os.Root's rejection of procfs portals.
// Ordinary procfs symlinks (/proc/self, /proc/thread-self, /proc/mounts,
// /proc/net) have relative targets and remain traversable.
func isProcFSMagicLink(r *os.Root, partial, target string) bool {
	if !filepath.IsAbs(target) {
		return false
	}
	info, err := fsstat.Read(r, filepath.Dir(partial), true)
	if err != nil {
		// Fail closed if the parent filesystem cannot be verified.
		return true
	}
	return info.TypeName == "proc"
}
