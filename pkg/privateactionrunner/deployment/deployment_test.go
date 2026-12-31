// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build test

package deployment

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/config/mock"
	par "github.com/DataDog/datadog-agent/pkg/privateactionrunner"
)

func TestResolve(t *testing.T) {
	for _, tc := range []struct {
		name, goos, envValue                                          string
		disabled, containerized, fipsAgent, fipsProxy, processManager bool
		wantErr                                                       error
		want                                                          Mode
		settings                                                      map[string]any
	}{
		{name: "disabled", goos: "linux", disabled: true, want: Monolithic},
		{name: "linux host", goos: "linux", want: Split},
		{name: "host ignores direct environment override", goos: "linux", envValue: "false", want: Split},
		{name: "linux container explicit env", goos: "linux", containerized: true, envValue: "true", disabled: true, want: Split},
		{name: "container config alone is insufficient", goos: "linux", containerized: true, want: Monolithic},
		{name: "container explicit off", goos: "linux", containerized: true, envValue: "false", want: Monolithic},
		{name: "container env is case sensitive", goos: "linux", containerized: true, envValue: "TRUE", want: Monolithic},
		{name: "windows host", goos: "windows", processManager: true, want: Split},
		{name: "windows requires process manager", goos: "windows", want: Monolithic},
		{name: "windows container", goos: "windows", processManager: true, containerized: true, envValue: "true", want: Monolithic},
		{name: "unsupported host platform", goos: "darwin", want: Monolithic},
		{name: "FIPS Agent", goos: "linux", fipsAgent: true, want: Monolithic, wantErr: ErrFIPSUnsupported},
		{name: "FIPS proxy", goos: "linux", fipsProxy: true, want: Monolithic, wantErr: ErrFIPSProxyUnsupported},
		{name: "FIPS proxy on a FIPS Agent", goos: "linux", fipsAgent: true, fipsProxy: true, want: Monolithic, wantErr: ErrFIPSProxyUnsupported},
		{name: "commercial site", goos: "linux", settings: map[string]any{"site": "us3.datadoghq.com"}, want: Split},
		{name: "commercial site with Remote Config explicitly enabled", goos: "linux", settings: map[string]any{"site": "us5.datadoghq.com", "remote_configuration.enabled": true}, want: Split},
		{name: "commercial URL overrides", goos: "linux", settings: map[string]any{"site": "datadoghq.eu", "dd_url": "https://proxy.example.com", par.RunnerURL: "https://par-proxy.example.com"}, want: Split},
		{name: "Gov site", goos: "linux", settings: map[string]any{"site": "ddog-gov.com"}, want: Monolithic, wantErr: ErrGovRequiresFIPS},
		{name: "Gov regional site with split disabled", goos: "linux", disabled: true, settings: map[string]any{"site": "us2.ddog-gov.com"}, want: Monolithic, wantErr: ErrGovRequiresFIPS},
		{name: "Gov dd_url", goos: "linux", settings: map[string]any{"dd_url": "https://app.DDOG-GOV.COM"}, want: Monolithic, wantErr: ErrGovRequiresFIPS},
		{name: "Gov site with a commercial PAR site", goos: "linux", settings: map[string]any{"site": "DDOG-GOV.COM", par.RunnerSite: "datadoghq.com"}, want: Monolithic, wantErr: ErrGovRequiresFIPS},
		{name: "Gov PAR site override", goos: "linux", settings: map[string]any{par.RunnerSite: "DDOG-GOV.COM"}, want: Monolithic, wantErr: ErrGovRequiresFIPS},
		{name: "Gov PAR URL override", goos: "linux", settings: map[string]any{par.RunnerURL: "https://api.US2.ddog-gov.com"}, want: Monolithic, wantErr: ErrGovRequiresFIPS},
		{name: "Remote Config disabled", goos: "linux", settings: map[string]any{"remote_configuration.enabled": false}, want: Monolithic, wantErr: ErrRemoteConfigDisabled},
		{name: "Remote Config disabled with split disabled", goos: "linux", disabled: true, settings: map[string]any{"remote_configuration.enabled": false}, want: Monolithic, wantErr: ErrRemoteConfigDisabled},
		{name: "Gov takes precedence over Remote Config disabled", goos: "linux", settings: map[string]any{"site": "ddog-gov.com", "remote_configuration.enabled": false}, want: Monolithic, wantErr: ErrGovRequiresFIPS},
		{name: "Gov site on a FIPS Agent", goos: "linux", fipsAgent: true, settings: map[string]any{"site": "ddog-gov.com"}, want: Monolithic, wantErr: ErrFIPSUnsupported},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := mock.New(t)
			cfg.SetInTest(par.SplitEnabled, !tc.disabled)
			cfg.SetInTest("fips.enabled", tc.fipsProxy)
			cfg.SetInTest("process_manager.enabled", tc.processManager)
			for key, value := range tc.settings {
				cfg.SetInTest(key, value)
			}
			mode, err := resolve(cfg, tc.goos, tc.containerized, tc.envValue, tc.fipsAgent)
			require.Equal(t, tc.want, mode)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestSplitSupportedExcludesFIPSAgents(t *testing.T) {
	require.False(t, splitSupported(mock.New(t), "linux", false, true))
}

func TestIsFIPSAgent(t *testing.T) {
	detectionErr := errors.New("FIPS detection failed")
	for _, tc := range []struct {
		name           string
		built, runtime bool
		detectionErr   error
		want           bool
	}{
		{name: "not FIPS", want: false},
		{name: "FIPS build", built: true, want: true},
		{name: "FIPS build skips runtime detection", built: true, detectionErr: detectionErr, want: true},
		{name: "runtime FIPS mode", runtime: true, want: true},
		{name: "detection error", detectionErr: detectionErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := isFIPSAgent(func() bool { return tc.built }, func() (bool, error) { return tc.runtime, tc.detectionErr })
			require.Equal(t, tc.want, got)
			if tc.detectionErr != nil && !tc.built {
				require.ErrorIs(t, err, tc.detectionErr)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestIsUnsupportedEnvironment(t *testing.T) {
	for _, err := range []error{ErrFIPSProxyUnsupported, ErrFIPSUnsupported, ErrGovRequiresFIPS, ErrRemoteConfigDisabled} {
		require.True(t, IsUnsupportedEnvironment(err), err)
	}
	require.True(t, IsUnsupportedEnvironment(fmt.Errorf("wrapped: %w", ErrGovRequiresFIPS)))
	require.False(t, IsUnsupportedEnvironment(errors.New("other")))
	require.False(t, IsUnsupportedEnvironment(nil))
}
