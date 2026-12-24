// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build test

package run

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx"

	"github.com/DataDog/datadog-agent/cmd/agent/command"
	"github.com/DataDog/datadog-agent/comp/core/config"
	telemetryimpl "github.com/DataDog/datadog-agent/comp/core/telemetry/impl"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/sbom"
	"github.com/DataDog/datadog-agent/pkg/sbom/collectors"
	hostsbom "github.com/DataDog/datadog-agent/pkg/sbom/collectors/host"
	sbomscanner "github.com/DataDog/datadog-agent/pkg/sbom/scanner"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
	"github.com/DataDog/datadog-agent/pkg/util/option"
)

// TestSBOMScanAtStop checks that the Agent records its SBOM scan in progress,
// and clears the record when it stops or fails to start, since the next Agent
// takes a record for a crash.
func TestSBOMScanAtStop(t *testing.T) {
	for _, tt := range []struct {
		name string
		run  func(t *testing.T, params *command.GlobalParams, scan func(config.Component))
	}{
		{"stop", func(t *testing.T, params *command.GlobalParams, scan func(config.Component)) {
			fxutil.TestOneShotSubcommand(t, Commands(params), []string{"run"}, run, scan)
		}},
		{"failed start", func(t *testing.T, params *command.GlobalParams, scan func(config.Component)) {
			// The telemetry component resets its registry when the app stops,
			// and this one never starts.
			defer telemetryimpl.GetCompatComponent().Reset()
			errStart := errors.New("port taken")
			cmds := CommandsWith(fx.Invoke(func(cfg config.Component) error {
				scan(cfg)
				return errStart
			}))(params)
			assert.ErrorIs(t, cmds[1].RunE(cmds[1], nil), errStart)
		}},
	} {
		t.Run(tt.name, func(t *testing.T) { testSBOMScanAtStop(t, tt.run) })
	}
}

func testSBOMScanAtStop(t *testing.T, run func(t *testing.T, params *command.GlobalParams, scan func(config.Component))) {
	dir := t.TempDir()
	params := newGlobalParamsTest(t)
	require.NoError(t, os.WriteFile(params.ConfFilePath, []byte("hostname: test\nrun_path: "+dir), 0o600))

	registered := collectors.Collectors
	defer func() {
		collectors.Collectors = registered
		sbomscanner.SetGlobalScanner(nil)
	}()
	scanning, release, stopped := make(chan struct{}), make(chan struct{}), make(chan struct{})
	collector := collectors.NewMockCollector()
	collector.On("Init", mock.Anything, mock.Anything).Return(nil)
	collector.On("Type").Return(collectors.HostScanType)
	collector.On("Options").Return(sbom.ScanOptions{})
	collector.On("Channel").Return(make(chan sbom.ScanResult, 1))
	collector.On("Shutdown").Run(func(mock.Arguments) { close(stopped) })
	collector.On("Scan", mock.Anything, mock.Anything, mock.Anything).Run(func(mock.Arguments) {
		close(scanning)
		<-release
	}).Return(sbom.ScanResult{Error: sbom.ErrScanNotSupported})
	collectors.Collectors = map[string]collectors.Collector{collectors.HostCollector: collector}

	record := func() string {
		b, err := os.ReadFile(filepath.Join(dir, "sbom", "scans"))
		require.NoError(t, err)
		return string(b)
	}
	ctx, cancel := context.WithCancel(t.Context())
	run(t, params, func(cfg config.Component) {
		scanner, err := sbomscanner.CreateGlobalScanner(cfg, option.None[workloadmeta.Component]())
		require.NoError(t, err)
		scanner.Start(ctx)
		require.NoError(t, scanner.Scan(hostsbom.NewScanRequest("/")))
		<-scanning
		assert.Contains(t, record(), `"current":{"target":"host /"`)
	})
	assert.NotContains(t, record(), "current")

	cancel()
	close(release)
	<-stopped
}
