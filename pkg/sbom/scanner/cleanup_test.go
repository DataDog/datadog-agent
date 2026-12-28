// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build test && trivy

package scanner

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"

	xos "github.com/aquasecurity/trivy/pkg/x/os"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/sbom"
	"github.com/DataDog/datadog-agent/pkg/sbom/collectors"
	"github.com/DataDog/datadog-agent/pkg/util/option"
)

// TestStopRemovesTrivyTempDir checks that the scanner removes the temporary
// directory of Trivy, files included, once it stops, after the scan in progress
// returns and the collectors shut down. The scanner drops the request left in
// its queue, and the directory of another process stays.
func TestStopRemovesTrivyTempDir(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	t.Setenv("TMP", tmp) // read by os.TempDir on Windows
	dir, err := xos.TempDir()
	require.NoError(t, err)
	if filepath.Dir(dir) != tmp {
		t.Skip("Trivy made its temporary directory, once per process, before this test")
	}
	require.DirExists(t, dir)
	other := filepath.Join(tmp, "trivy-other")
	require.NoError(t, os.Mkdir(other, 0o700))
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		collector := collectors.NewMockCollector()
		collector.On("Options").Return(sbom.ScanOptions{})
		collector.On("Type").Return(collectors.HostScanType)
		collector.On("Channel").Return(make(chan sbom.ScanResult, 1))
		collector.On("Scan", mock.Anything, mock.Anything, mock.Anything).Run(func(mock.Arguments) {
			if f, err := xos.CreateTemp("", "scan-"); assert.NoError(t, err) {
				assert.NoError(t, f.Close())
			}
			<-release
		}).Return(sbom.ScanResult{Error: context.Canceled})
		collector.On("Shutdown").Run(func(mock.Arguments) {
			assert.DirExists(t, dir, "removed before the collectors shut down")
		})
		queued := collectors.NewMockCollector()
		queued.On("Type").Return(collectors.HostScanType)
		queued.On("Options").Return(sbom.ScanOptions{})
		queued.On("Channel").Return(make(chan sbom.ScanResult, 1))
		queued.On("Scan", mock.Anything, mock.Anything, mock.Anything).Return(sbom.ScanResult{Error: context.Canceled})
		queued.On("Shutdown").Run(func(mock.Arguments) {
			assert.DirExists(t, dir, "removed before the collectors shut down")
		})
		scanner := NewScanner(configmock.New(t), map[string]collectors.Collector{"mock": collector, "queued": queued}, option.None[workloadmeta.Component]())
		ctx, cancel := context.WithCancel(context.Background())
		scanner.Start(ctx)
		require.NoError(t, scanner.Scan(&scanRequest{collectorName: "mock", id: "host", scanRequestType: sbom.ScanFilesystemType}))
		synctest.Wait()
		require.NoError(t, scanner.Scan(&scanRequest{collectorName: "queued", id: "host", scanRequestType: sbom.ScanFilesystemType}))
		cancel()
		synctest.Wait()
		assert.DirExists(t, dir, "removed during the scan in progress")
		close(release)
		synctest.Wait()
		collector.AssertCalled(t, "Shutdown")
		queued.AssertNotCalled(t, "Type")
		assert.NoDirExists(t, dir)
		assert.DirExists(t, other, "the directory of another process")
	})
}
