// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build unix

package wc_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/rshell/interp"
)

func TestWcSymlinkToFile(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "target.txt", "hello\n")
	require.NoError(t, os.Symlink("target.txt", filepath.Join(dir, "link.txt")))
	stdout, _, code := cmdRun(t, "wc link.txt", dir)
	assert.Equal(t, 0, code)
	assert.Equal(t, "1 1 6 link.txt\n", stdout)
}

func TestWcDanglingSymlink(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.Symlink("nonexistent", filepath.Join(dir, "dangle.txt")))
	stdout, stderr, code := cmdRun(t, "wc dangle.txt", dir)
	assert.Equal(t, 1, code)
	assert.Equal(t, "", stdout)
	assert.Contains(t, stderr, "wc:")
}

func TestWcNonRegularOperandPadding(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "input.txt", "one\ntwo\n")
	opts := interp.AllowedPaths([]string{dir, "/dev"})

	t.Run("regular_stdin_with_dev_null", func(t *testing.T) {
		stdout, stderr, code := runScript(t, "wc - /dev/null < input.txt", dir, opts)
		assert.Equal(t, 0, code)
		assert.Empty(t, stderr)
		assert.Equal(t, "      2       2       8 -\n      0       0       0 /dev/null\n      2       2       8 total\n", stdout)
	})

	t.Run("dev_null_with_regular_file", func(t *testing.T) {
		stdout, stderr, code := runScript(t, "wc /dev/null input.txt", dir, opts)
		assert.Equal(t, 0, code)
		assert.Empty(t, stderr)
		assert.Equal(t, "      0       0       0 /dev/null\n      2       2       8 input.txt\n      2       2       8 total\n", stdout)
	})

	t.Run("dev_null_only_multi_col", func(t *testing.T) {
		stdout, stderr, code := runScript(t, "wc /dev/null", dir, opts)
		assert.Equal(t, 0, code)
		assert.Empty(t, stderr)
		assert.Equal(t, "      0       0       0 /dev/null\n", stdout)
	})

	t.Run("dev_null_only_single_col", func(t *testing.T) {
		stdout, stderr, code := runScript(t, "wc -l /dev/null", dir, opts)
		assert.Equal(t, 0, code)
		assert.Empty(t, stderr)
		assert.Equal(t, "0 /dev/null\n", stdout)
	})
}
