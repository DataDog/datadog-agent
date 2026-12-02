// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build windows

package packages

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIISRumToolsCommand(t *testing.T) {
	cmd := iisRumToolsCommand(`C:\Program Files\O'Brien\datadog-apm-library-iis-rum\1.0.0`, "Install-Datadog-RUMModule")
	assert.Equal(t,
		`$ErrorActionPreference = 'Stop'; try { . 'C:\Program Files\O''Brien\datadog-apm-library-iis-rum\1.0.0\installer\RUMTools.ps1'; Install-Datadog-RUMModule -PackagePath 'C:\Program Files\O''Brien\datadog-apm-library-iis-rum\1.0.0' } catch { Write-Error $_; exit 1 }`,
		cmd)
}

func TestIISRumToolsHasFunction(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "installer"), 0755))
	script := filepath.Join(dir, "installer", "RUMTools.ps1")

	require.NoError(t, os.WriteFile(script, []byte("function Uninstall-Datadog-RUMConfiguration {\n}\n"), 0644))
	has, err := iisRumToolsHasFunction(dir, "Uninstall-Datadog-RUMModule")
	require.NoError(t, err)
	assert.False(t, has)

	require.NoError(t, os.WriteFile(script, []byte("function Uninstall-Datadog-RUMModule {\n}\n"), 0644))
	has, err = iisRumToolsHasFunction(dir, "Uninstall-Datadog-RUMModule")
	require.NoError(t, err)
	assert.True(t, has)
}

func TestPreRemoveAPMLibraryIISRumSkipsUpgrade(t *testing.T) {
	assert.NoError(t, preRemoveAPMLibraryIISRum(HookContext{Context: context.Background(), Upgrade: true}))
}
