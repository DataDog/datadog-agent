// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestFindScenarioImports(t *testing.T) {
	root := t.TempDir()

	files := []string{
		"test/new-e2e/tests/top/scenario.go",
		"test/new-e2e/tests/agent-health/demo/scenario.go",
		"test/new-e2e/tests/agent-health/other.go",
		"test/new-e2e/tests/.hidden/scenario.go",
		"test/new-e2e/tests/agent-health/testdata/scenario.go",
	}
	for _, rel := range files {
		p := filepath.Join(root, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte("package p\n"), 0o644))
	}

	got, err := findScenarioImports(root)
	require.NoError(t, err)
	require.Equal(t, []string{
		modulePrefix + "/test/new-e2e/tests/agent-health/demo",
		modulePrefix + "/test/new-e2e/tests/top",
	}, got)
}
