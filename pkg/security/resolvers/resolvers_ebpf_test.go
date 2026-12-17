// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package resolvers

import (
	"testing"

	"github.com/DataDog/datadog-go/v5/statsd"

	"github.com/DataDog/datadog-agent/pkg/security/config"
)

// TestNewSBOMResolver checks that newSBOMResolver builds the SBOM resolver only
// where the config turns it on, and that one that fails to build, as it does
// on a cache of workloads that holds none, is left out with its settings
// turned off where CWS or FIM runs, and stops the event monitor elsewhere.
func TestNewSBOMResolver(t *testing.T) {
	for _, tc := range []struct {
		name     string
		cfg      config.RuntimeSecurityConfig
		wantErr  bool
		wantHost bool
	}{
		{
			name:     "off",
			cfg:      config.RuntimeSecurityConfig{SBOMResolverHostEnabled: true},
			wantHost: true,
		},
		{
			name: "failed build with CWS",
			cfg: config.RuntimeSecurityConfig{
				RuntimeEnabled:           true,
				SBOMResolverEnabled:      true,
				SBOMResolverUsageEnabled: true,
				SBOMResolverHostEnabled:  true,
			},
		},
		{
			name: "failed build with FIM",
			cfg: config.RuntimeSecurityConfig{
				FIMEnabled:               true,
				SBOMResolverEnabled:      true,
				SBOMResolverUsageEnabled: true,
				SBOMResolverHostEnabled:  true,
			},
		},
		{
			name: "failed build for usage alone",
			cfg: config.RuntimeSecurityConfig{
				SBOMResolverEnabled:      true,
				SBOMResolverUsageEnabled: true,
				SBOMResolverHostEnabled:  true,
			},
			wantErr:  true,
			wantHost: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := tc.cfg
			r, err := newSBOMResolver(&cfg, &statsd.NoOpClient{}, nil)
			if r != nil {
				t.Errorf("newSBOMResolver() = %p, want nil", r)
			}
			if (err != nil) != tc.wantErr {
				t.Errorf("newSBOMResolver() error = %v, want an error: %t", err, tc.wantErr)
			}
			if !tc.wantErr && (cfg.SBOMResolverEnabled || cfg.SBOMResolverUsageEnabled) {
				t.Errorf("SBOM settings left on: resolver %t, usage %t", cfg.SBOMResolverEnabled, cfg.SBOMResolverUsageEnabled)
			}
			if cfg.SBOMResolverHostEnabled != tc.wantHost {
				t.Errorf("host SBOM setting = %t, want %t", cfg.SBOMResolverHostEnabled, tc.wantHost)
			}
		})
	}
}
