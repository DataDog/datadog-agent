// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux

package find_test

import (
	"fmt"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/DataDog/datadog-agent/pkg/rshell/builtins/testutil"
	"github.com/DataDog/datadog-agent/pkg/rshell/interp"
)

// TestFindProcMagicLinksBlocked verifies that find does not traverse Linux
// procfs magic links (/proc/<pid>/root, /proc/<pid>/cwd, etc.) even when "/"
// is in AllowedPaths. Dereferencing those links via readlink() would silently
// walk the host's root filesystem instead of the target process's mount
// namespace and bypass os.Root confinement.
func TestFindProcMagicLinksBlocked(t *testing.T) {
	pid := os.Getpid()
	opts := []interp.RunnerOption{
		interp.AllowedPaths([]string{"/"}),
		interp.AllowedCommands([]string{"rshell:find"}),
	}

	blocked := []struct {
		name   string
		script string
	}{
		{
			name:   "find -L /proc/self/root",
			script: "find -L /proc/self/root -maxdepth 1 -print",
		},
		{
			name:   "find -L /proc/<pid>/root",
			script: fmt.Sprintf("find -L /proc/%d/root -maxdepth 1 -print", pid),
		},
		{
			name:   "find -L /proc/<pid>/root/etc",
			script: fmt.Sprintf("find -L /proc/%d/root/etc -maxdepth 1 -print", pid),
		},
		{
			name:   "find /proc/<pid>/root/etc without -L",
			script: fmt.Sprintf("find /proc/%d/root/etc -maxdepth 1 -print", pid),
		},
		{
			name:   "find -L /proc/<pid>/cwd",
			script: fmt.Sprintf("find -L /proc/%d/cwd -maxdepth 1 -print", pid),
		},
	}

	for _, tc := range blocked {
		t.Run(tc.name, func(t *testing.T) {
			stdout, stderr, code := testutil.RunScript(t, tc.script, "/", opts...)
			assert.Equal(t, 1, code, "procfs magic-link traversal must fail")
			assert.Empty(t, stdout, "must not silently traverse host filesystem")
			assert.Contains(t, stderr, "path escapes from parent")
		})
	}
}

// TestFindProcNonMagicEntriesAllowed verifies that non-traversal inspection of
// procfs symlinks (without -L) and ordinary procfs entries (including through
// the relative /proc/self symlink) continue to work.
func TestFindProcNonMagicEntriesAllowed(t *testing.T) {
	pid := os.Getpid()
	opts := []interp.RunnerOption{
		interp.AllowedPaths([]string{"/"}),
		interp.AllowedCommands([]string{"rshell:find"}),
	}

	allowed := []struct {
		name   string
		script string
		want   string
	}{
		{
			name:   "lstat /proc/self/root without -L",
			script: "find /proc/self/root -print",
			want:   "/proc/self/root\n",
		},
		{
			name:   "lstat /proc/<pid> child root without -L",
			script: fmt.Sprintf("find /proc/%d -maxdepth 1 -name root -print", pid),
			want:   fmt.Sprintf("/proc/%d/root\n", pid),
		},
		{
			name:   "ordinary file through relative /proc/self symlink with -L",
			script: "find -L /proc/self/stat -print",
			want:   "/proc/self/stat\n",
		},
	}

	for _, tc := range allowed {
		t.Run(tc.name, func(t *testing.T) {
			stdout, stderr, code := testutil.RunScript(t, tc.script, "/", opts...)
			assert.Equal(t, 0, code)
			assert.Equal(t, tc.want, stdout)
			assert.Empty(t, stderr)
		})
	}
}
