// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build darwin

package packages

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func writeStagedTree(t *testing.T, dir string) {
	t.Helper()
	for _, rel := range []string{"bin/agent/agent", "embedded/bin/installer", "etc/datadog.yaml.example", "Datadog Agent.app/Contents/Info.plist"} {
		require.NoError(t, os.MkdirAll(filepath.Join(dir, filepath.Dir(rel)), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, rel), []byte(rel), 0o644))
	}
}

func TestRegisterStagedTree(t *testing.T) {
	root := stubInstallerState(t)
	stubLaunchd(t)
	layout := defaultDmgLayout
	var commands [][]string
	hostCommand = func(_ context.Context, name string, args ...string) ([]byte, error) {
		commands = append(commands, append([]string{name}, args...))
		return nil, nil
	}
	// An in-place install with an older registered version.
	require.NoError(t, os.MkdirAll(filepath.Join(layout.installDir, "bin", "agent"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "datadog-agent", "7.0.0-1", "bin"), 0o755))
	staged := filepath.Join(t.TempDir(), "datadog-agent-7.1.0-1")
	writeStagedTree(t, staged)

	ctx := HookContext{Context: context.Background(), Package: agentPackage, PackageType: PackageTypeDMG}
	require.NoError(t, registerStagedTree(ctx, layout, staged))

	target := filepath.Join(root, "datadog-agent", "7.1.0-1")
	stable, err := os.Readlink(filepath.Join(root, "datadog-agent", "stable"))
	require.NoError(t, err)
	assert.Equal(t, target, stable)
	assert.ElementsMatch(t, []string{"stable", "experiment", "7.1.0-1"}, entryNames(t, filepath.Join(root, "datadog-agent")))
	for _, name := range []string{"bin", "embedded"} {
		link, err := os.Readlink(filepath.Join(layout.installDir, name))
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(root, "datadog-agent", "stable", name), link)
	}
	assert.FileExists(t, filepath.Join(layout.installDir, "bin", "agent", "agent"))
	assert.Contains(t, commands, []string{"/usr/bin/ditto", filepath.Join(root, "datadog-agent", "stable", "Datadog Agent.app"), filepath.Join(layout.applicationsDir, "Datadog Agent.app")})
}

func TestRegisterStagedTreeNextToAPkg(t *testing.T) {
	root := stubInstallerState(t)
	stubLaunchd(t)
	hostCommand = func(context.Context, string, ...string) ([]byte, error) { return nil, nil }
	target := filepath.Join(root, "datadog-agent", "7.1.0-1")
	require.NoError(t, os.MkdirAll(target, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(target, "agent.pkg"), nil, 0o644))
	staged := filepath.Join(t.TempDir(), "datadog-agent-7.1.0-1")
	writeStagedTree(t, staged)

	ctx := HookContext{Context: context.Background(), Package: agentPackage, PackageType: PackageTypeDMG}
	require.NoError(t, registerStagedTree(ctx, defaultDmgLayout, staged))

	assert.FileExists(t, filepath.Join(target, "agent.pkg"))
	assert.FileExists(t, filepath.Join(target, "bin", "agent", "agent"))
	assert.NoDirExists(t, staged)
}
