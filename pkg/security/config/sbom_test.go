// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
)

// TestSBOMResolverGates checks the settings that bring up the SBOM resolver of
// CWS and the usage recorder. CWS sets the resolver and its index of the host
// packages in system-probe.yaml. Runtime usage enrichment sets the recorder in
// datadog.yaml, where the usage of the host also needs the host SBOM that takes
// it. While the setting of the enrichment is unset, CWS turns it on for the
// SBOMs the Agent scans.
func TestSBOMResolverGates(t *testing.T) {
	for _, tc := range []struct {
		name      string
		sysprobe  []string
		core      []string
		resolver  bool
		host      bool
		usage     bool
		usageHost bool
	}{
		{
			name: "defaults",
		},
		{
			name:     "CWS",
			sysprobe: []string{"runtime_security_config.sbom.enabled", "runtime_security_config.sbom.host.enabled"},
			resolver: true,
			host:     true,
		},
		{
			name:     "CWS for containers",
			sysprobe: []string{"runtime_security_config.sbom.enabled"},
			resolver: true,
		},
		{
			name:      "usage enrichment of the host",
			core:      []string{"sbom.enabled", "sbom.host.enabled", "sbom.enrichment.usage.enabled"},
			usage:     true,
			usageHost: true,
		},
		{
			name:  "usage enrichment of containers",
			core:  []string{"sbom.enabled", "sbom.enrichment.usage.enabled"},
			usage: true,
		},
		{
			name:  "usage enrichment with SBOM collection off",
			core:  []string{"sbom.host.enabled", "sbom.enrichment.usage.enabled"},
			usage: true,
		},
		{
			name: "host SBOM alone",
			core: []string{"sbom.enabled", "sbom.host.enabled"},
		},
		{
			name:      "CWS and usage enrichment",
			sysprobe:  []string{"runtime_security_config.sbom.enabled"},
			core:      []string{"sbom.enabled", "sbom.host.enabled", "sbom.enrichment.usage.enabled"},
			resolver:  true,
			usage:     true,
			usageHost: true,
		},
		{
			name:      "CWS with the host SBOM",
			sysprobe:  []string{"runtime_security_config.enabled"},
			core:      []string{"sbom.enabled", "sbom.host.enabled"},
			usage:     true,
			usageHost: true,
		},
		{
			name:     "CWS with container image SBOMs",
			sysprobe: []string{"runtime_security_config.enabled"},
			core:     []string{"sbom.enabled", "sbom.container_image.enabled"},
			usage:    true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The default of the enrichment reads the environment of the runner.
			t.Setenv("ECS_FARGATE", "")
			t.Setenv("AWS_EXECUTION_ENV", "")
			core := configmock.New(t)
			sysprobe := configmock.NewSystemProbe(t)
			for _, key := range tc.core {
				core.SetInTest(key, true)
			}
			for _, key := range tc.sysprobe {
				sysprobe.SetInTest(key, true)
			}

			cfg, err := NewRuntimeSecurityConfig()
			require.NoError(t, err)
			assert.Equal(t, tc.resolver, cfg.SBOMResolverEnabled, "SBOMResolverEnabled")
			assert.Equal(t, tc.host, cfg.SBOMResolverHostEnabled, "SBOMResolverHostEnabled")
			assert.Equal(t, tc.usage, cfg.SBOMResolverUsageEnabled, "SBOMResolverUsageEnabled")
			assert.Equal(t, tc.usageHost, cfg.SBOMUsageHostEnabled, "SBOMUsageHostEnabled")
		})
	}
}

func TestAnomalyDetectionSilentRuleEventsDisabledOnV2(t *testing.T) {
	configmock.New(t)
	sysprobe := configmock.NewSystemProbe(t)
	sysprobe.SetInTest("runtime_security_config.security_profile.v2.enabled", true)
	sysprobe.SetInTest("runtime_security_config.security_profile.anomaly_detection.silent_rule_events.enabled", true)

	cfg, err := NewRuntimeSecurityConfig()
	require.NoError(t, err)
	assert.True(t, cfg.SecurityProfileV2Enabled)
	assert.False(t, cfg.AnomalyDetectionSilentRuleEventsEnabled)
}
