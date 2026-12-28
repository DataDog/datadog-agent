// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build trivy && linux && test

package procfs

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/sbom"
	"github.com/DataDog/datadog-agent/pkg/util/kernel"
	"github.com/DataDog/datadog-agent/pkg/util/trivy"
)

// writeFiles writes files, contents by path, below dir.
func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, data := range files {
		path := filepath.Join(dir, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(data), 0o644))
	}
}

// TestScan checks that the scan of a container reads the root of its process,
// with the options that it is given.
func TestScan(t *testing.T) {
	proc := t.TempDir()
	t.Setenv("HOST_PROC", proc)
	kernel.ResetProcSysRootCachesForTest()
	t.Cleanup(kernel.ResetProcSysRootCachesForTest)
	writeFiles(t, proc, map[string]string{
		"42/cgroup":                    "0::/docker/container\n",
		"42/root/etc/os-release":       "ID=alpine\nVERSION_ID=3.20.0\n",
		"42/root/lib/apk/db/installed": "P:musl\nV:1.2.5-r0\nA:x86_64\no:musl\n\n",
		"42/root/usr/lib/python3/dist-packages/six-1.16.0.dist-info/METADATA": "Metadata-Version: 2.1\nName: six\nVersion: 1.16.0\n",
	})
	c := &Collector{trivyCollector: trivy.NewCollectorForCLI()}
	for afterTimeout, want := range map[bool][]string{false: {"alpine", "musl", "six"}, true: {"alpine", "musl"}} {
		result := c.Scan(t.Context(), NewScanRequest("container"), sbom.ScanOptions{
			Analyzers: []string{trivy.OSAnalyzers, trivy.LanguagesAnalyzers}, AfterTimeout: afterTimeout,
		})
		require.NoError(t, result.Error)
		assert.Equal(t, afterTimeout, sbom.IsOSFallbackAfterTimeout(result.Report))
		var names []string
		for _, component := range result.Report.ToCycloneDX().GetComponents() {
			names = append(names, component.GetName())
		}
		assert.ElementsMatch(t, want, names)
	}
}

func TestScanRoot(t *testing.T) {
	root := t.TempDir()
	writeFiles(t, root, map[string]string{
		"etc/os-release":       "ID=alpine\nVERSION_ID=3.20.0\n",
		"lib/apk/db/installed": "P:musl\nV:1.2.5-r0\nA:x86_64\no:musl\n\n",
	})
	c := &Collector{
		trivyCollector: trivy.NewCollectorForCLI(),
		opts:           sbom.ScanOptions{Analyzers: []string{trivy.OSAnalyzers}},
	}

	t.Run("root", func(t *testing.T) {
		result := c.scanRoot(t.Context(), "container", root, c.opts)
		require.NoError(t, result.Error)
		assert.Equal(t, "container", result.RequestID)
		assert.NotEmpty(t, result.Report.ToCycloneDX().GetComponents())
	})

	t.Run("root gone", func(t *testing.T) {
		result := c.scanRoot(t.Context(), "container", filepath.Join(root, "gone"), c.opts)
		assert.Equal(t, ErrNotFound, result.Error)
		assert.Nil(t, result.Report)
	})

	// Any other failure, here a root that is a file, fails the scan.
	t.Run("root a file", func(t *testing.T) {
		result := c.scanRoot(t.Context(), "container", filepath.Join(root, "etc", "os-release"), c.opts)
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

	result := c.scanRoot(t.Context(), "container", root, c.opts)
	assert.ErrorIs(t, result.Error, trivy.ErrRootUnreadable)
	assert.ErrorIs(t, result.Error, sbom.ErrScanNotSupported)
	assert.Nil(t, result.Report)
}

// TestScanUnknownContainer checks that the scan of a container whose cgroup
// holds no process reports ErrNotFound under the ID of the container.
func TestScanUnknownContainer(t *testing.T) {
	const id = "sbom-procfs-test-unknown-container"
	result := (&Collector{}).Scan(t.Context(), NewScanRequest(id), sbom.ScanOptions{})
	assert.Equal(t, id, result.RequestID)
	assert.ErrorIs(t, result.Error, ErrNotFound)
}
