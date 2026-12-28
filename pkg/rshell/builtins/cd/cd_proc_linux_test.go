// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux

package cd_test

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/rshell/builtins/testutil"
	"github.com/DataDog/datadog-agent/pkg/rshell/interp"
)

// TestCdProcMagicLinksBlocked verifies that neither cd -P nor logical cd
// dereferences Linux procfs magic links (/proc/<pid>/root, /proc/<pid>/cwd,
// etc.) even when "/" is allowed. Splicing a magic link's readlink() string
// in cd -P would silently land in the host filesystem's path instead of the
// target process's mount namespace.
func TestCdProcMagicLinksBlocked(t *testing.T) {
	tmp := canonicalTempDir(t)
	indirect := filepath.Join(tmp, "proc-root")
	require.NoError(t, os.Symlink("/proc/self/root", indirect))

	pid := os.Getpid()
	opts := []interp.RunnerOption{
		interp.AllowedPaths([]string{"/"}),
	}

	cases := []struct {
		name   string
		target string
		flag   string
	}{
		{name: "cd -P /proc/self/root", flag: "-P", target: "/proc/self/root"},
		{name: "cd -P /proc/<pid>/root", flag: "-P", target: fmt.Sprintf("/proc/%d/root", pid)},
		{name: "cd -P /proc/<pid>/root/etc", flag: "-P", target: fmt.Sprintf("/proc/%d/root/etc", pid)},
		{name: "cd -P /proc/self/cwd", flag: "-P", target: "/proc/self/cwd"},
		{name: "cd -P /proc/<pid>/cwd", flag: "-P", target: fmt.Sprintf("/proc/%d/cwd", pid)},
		{name: "cd -P /proc/self/cwd/..", flag: "-P", target: "/proc/self/cwd/.."},
		{name: "cd -P indirect symlink to /proc/self/root", flag: "-P", target: indirect},
		{name: "cd /proc/self/root (logical)", flag: "-L", target: "/proc/self/root"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			script := fmt.Sprintf("cd %s %s; rc=$?; pwd; exit $rc", tc.flag, tc.target)
			stdout, stderr, code := testutil.RunScript(t, script, tmp, opts...)
			assert.Equal(t, 1, code, "procfs magic link must be rejected")
			assert.Equal(t, tmp, trim(stdout), "working directory must remain unchanged")
			assert.Contains(t, stderr, "path escapes from parent")
		})
	}
}

// TestCdPhysicalAllowsRelativeProcSymlinksAndOrdinaryAbsSymlinks verifies that
// blocking procfs magic links in cd -P preserves ordinary relative procfs
// symlinks (such as /proc/self) and ordinary non-procfs absolute symlinks.
func TestCdPhysicalAllowsRelativeProcSymlinksAndOrdinaryAbsSymlinks(t *testing.T) {
	tmp := canonicalTempDir(t)
	realDir := filepath.Join(tmp, "real")
	require.NoError(t, os.Mkdir(realDir, 0o755))
	absLink := filepath.Join(tmp, "abs-link")
	require.NoError(t, os.Symlink(realDir, absLink))

	pid := os.Getpid()
	opts := []interp.RunnerOption{
		interp.AllowedPaths([]string{"/"}),
	}

	stdout, stderr, code := testutil.RunScript(t, "cd -P /proc/self && pwd", tmp, opts...)
	require.Equal(t, 0, code, "stderr=%q", stderr)
	assert.Equal(t, fmt.Sprintf("/proc/%d", pid), trim(stdout))

	stdout, stderr, code = testutil.RunScript(t, "cd -P "+absLink+" && pwd", tmp, opts...)
	require.Equal(t, 0, code, "stderr=%q", stderr)
	assert.Equal(t, realDir, trim(stdout))
}
