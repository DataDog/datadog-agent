// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build trivy && containerd && linux

package trivy

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/DataDog/datadog-agent/pkg/sbom"
)

// TestScanNonblocking checks that a scan opens every file with O_NONBLOCK, by
// which system-probe tells its opens. With the flag, the open of a file under a
// write lease fails at once, and without it, waits for the end of the lease.
func TestScanNonblocking(t *testing.T) {
	root := writeAlpineRoot(t)
	lodash := filepath.Join(root, "app/node_modules/lodash/package.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(lodash), 0o755))
	require.NoError(t, os.WriteFile(lodash, []byte(`{"name":"lodash","version":"4.17.21"}`), 0o644))
	var leased []*os.File
	require.NoError(t, filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		f, err := os.OpenFile(path, os.O_RDWR, 0)
		if err != nil {
			return err
		}
		t.Cleanup(func() { f.Close() })
		leased = append(leased, f)
		if _, err := unix.FcntlInt(f.Fd(), unix.F_SETLEASE, unix.F_WRLCK); err != nil {
			t.Skipf("lease: %v", err)
		}
		return nil
	}))
	opts := sbom.ScanOptions{Analyzers: []string{OSAnalyzers, LanguagesAnalyzers}}
	c := NewCollectorForCLI()

	report, err := c.ScanFilesystem(t.Context(), root, opts, true)
	require.NoError(t, err)
	assert.Empty(t, componentNames(report))

	for _, f := range leased {
		f.Close()
	}
	report, err = c.ScanFilesystem(t.Context(), root, opts, true)
	require.NoError(t, err)
	assert.Subset(t, componentNames(report), []string{"musl", "lodash"})
}
