// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSDKOverlay(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("dyninst fixture SDKs are only supported on Linux and macOS")
	}
	root := t.TempDir()
	goroot := filepath.Join(root, "sdk")
	src := filepath.Join(goroot, "src", "crypto")
	require.NoError(t, os.MkdirAll(src, 0o755))
	goFile := filepath.Join(src, "table.go")
	require.NoError(t, os.WriteFile(goFile, []byte("package crypto"), 0o600))
	data := filepath.Join(root, "actual-table.bin")
	require.NoError(t, os.WriteFile(data, []byte("embedded table"), 0o600))
	link := filepath.Join(src, "table.bin")
	require.NoError(t, os.Symlink(data, link))

	path, err := sdkOverlay(goroot, root)
	require.NoError(t, err)
	content, err := os.ReadFile(path)
	require.NoError(t, err)
	var overlay struct{ Replace map[string]string }
	require.NoError(t, json.Unmarshal(content, &overlay))
	require.Equal(t, map[string]string{goFile: goFile, link: link}, overlay.Replace)
	// Keep sandbox paths and compiler bytes unchanged, even for symlink inputs.
	content, err = os.ReadFile(overlay.Replace[link])
	require.NoError(t, err)
	require.Equal(t, "embedded table", string(content))
}

func TestSDKOverlayMissingSource(t *testing.T) {
	root := t.TempDir()
	_, err := sdkOverlay(filepath.Join(root, "missing-sdk"), root)
	require.Error(t, err)
}
