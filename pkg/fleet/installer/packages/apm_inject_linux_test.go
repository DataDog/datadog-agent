// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package packages

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func writeInstallScan(t *testing.T, packagePath string, mode os.FileMode) {
	t.Helper()
	path := filepath.Join(packagePath, installScanBinary)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	script := "#!/bin/sh\ntouch \"$INSTALL_SCAN_MARKER\"\n"
	require.NoError(t, os.WriteFile(path, []byte(script), mode))
}

func TestStartInstallScanRunsPackagedBinary(t *testing.T) {
	packagePath := t.TempDir()
	marker := filepath.Join(t.TempDir(), "ran")
	t.Setenv("INSTALL_SCAN_MARKER", marker)
	writeInstallScan(t, packagePath, 0o755)

	startInstallScan(packagePath)

	require.Eventually(t, func() bool {
		_, err := os.Stat(marker)
		return err == nil
	}, 10*time.Second, 50*time.Millisecond)
}

func TestStartInstallScanIgnoresMissingOrNonExecutable(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ran")
	t.Setenv("INSTALL_SCAN_MARKER", marker)

	startInstallScan("")
	startInstallScan(t.TempDir()) // no binary

	nonExec := t.TempDir()
	writeInstallScan(t, nonExec, 0o644)
	startInstallScan(nonExec)

	_, err := os.Stat(marker)
	assert.True(t, os.IsNotExist(err))
}
