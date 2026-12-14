// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package main

import (
	"io/fs"
	"os"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/fleet/installer/fixtures"
)

// TestGenerationIsUpToDate tests that the generated units are up to date.
//
// Regenerate them with:
// bazelisk run //pkg/fleet/installer/units/generator -- "$PWD/pkg/fleet/installer/units"
func TestGenerationIsUpToDate(t *testing.T) {
	if os.Getenv("CI") == "true" && runtime.GOOS == "darwin" {
		t.Skip("TestGenerationIsUpToDate is known to fail on the macOS Gitlab runners.")
	}
	generated := t.TempDir()
	require.NoError(t, generate(generated))
	for _, registry := range []string{"linuxunits", "darwinunits", "windowsunits"} {
		fixtures.AssertEqualFS(t, os.DirFS("../"+registry+"/gen"), os.DirFS(generated+"/"+registry+"/gen"))
	}
}

func TestEveryRenderingHasItsOwnPath(t *testing.T) {
	seen := map[string]bool{}
	for _, r := range renderings() {
		assert.False(t, seen[r.path], "%s is rendered twice", r.path)
		seen[r.path] = true
	}
}

func TestEveryTemplateIsUsed(t *testing.T) {
	used := map[string]bool{}
	for _, r := range renderings() {
		used[r.template] = true
	}
	require.NoError(t, fs.WalkDir(templates, "tmpl", func(path string, entry fs.DirEntry, err error) error {
		if err == nil && !entry.IsDir() {
			assert.True(t, used[path], "template %s renders no unit", path)
		}
		return err
	}))
}
