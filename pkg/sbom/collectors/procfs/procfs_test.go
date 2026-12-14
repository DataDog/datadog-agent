// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build trivy && linux

package procfs

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/sbom"
	"github.com/DataDog/datadog-agent/pkg/util/trivy"
)

func TestScanRoot(t *testing.T) {
	root := t.TempDir()
	for name, data := range map[string]string{
		"etc/os-release":       "ID=alpine\nVERSION_ID=3.20.0\n",
		"lib/apk/db/installed": "P:musl\nV:1.2.5-r0\nA:x86_64\no:musl\n\n",
	} {
		path := filepath.Join(root, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(data), 0o644))
	}
	c := &Collector{
		trivyCollector: trivy.NewCollectorForCLI(),
		opts:           sbom.ScanOptions{Analyzers: []string{trivy.OSAnalyzers}},
	}

	t.Run("root", func(t *testing.T) {
		result := c.scanRoot(t.Context(), "container", root)
		require.NoError(t, result.Error)
		assert.Equal(t, "container", result.RequestID)
		assert.NotEmpty(t, result.Report.ToCycloneDX().GetComponents())
	})

	t.Run("root gone", func(t *testing.T) {
		result := c.scanRoot(t.Context(), "container", filepath.Join(root, "gone"))
		assert.Equal(t, ErrNotFound, result.Error)
		assert.Nil(t, result.Report)
	})

	// Any other failure, here a root that is a file, fails the scan.
	t.Run("root a file", func(t *testing.T) {
		result := c.scanRoot(t.Context(), "container", filepath.Join(root, "etc", "os-release"))
		require.Error(t, result.Error)
		assert.NotErrorIs(t, result.Error, ErrNotFound)
		assert.NotErrorIs(t, result.Error, sbom.ErrScanNotSupported)
		assert.Nil(t, result.Report)
	})
}

// TestScanRootClosed checks that the scan of a container root the Agent
// cannot read fails for good, where it gave an empty SBOM.
func TestScanRootClosed(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a directory whatever its mode")
	}
	root := t.TempDir()
	require.NoError(t, os.Chmod(root, 0))
	t.Cleanup(func() { assert.NoError(t, os.Chmod(root, 0o700)) })
	c := &Collector{
		trivyCollector: trivy.NewCollectorForCLI(),
		opts:           sbom.ScanOptions{Analyzers: []string{trivy.OSAnalyzers}},
	}

	result := c.scanRoot(t.Context(), "container", root)
	assert.ErrorIs(t, result.Error, trivy.ErrRootUnreadable)
	assert.ErrorIs(t, result.Error, sbom.ErrScanNotSupported)
	assert.Nil(t, result.Report)
}

// TestScanUnknownContainer checks that the scan of a container whose cgroup
// holds no process reports ErrNotFound under the ID of the container.
func TestScanUnknownContainer(t *testing.T) {
	const id = "sbom-procfs-test-unknown-container"
	result := (&Collector{}).Scan(t.Context(), NewScanRequest(id))
	assert.Equal(t, id, result.RequestID)
	assert.ErrorIs(t, result.Error, ErrNotFound)
}
