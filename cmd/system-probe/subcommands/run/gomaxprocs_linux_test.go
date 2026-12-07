// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package run

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	sysprobeconfigmock "github.com/DataDog/datadog-agent/comp/core/sysprobeconfig/mock"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
)

// TestMaxProcsWithoutCPULimitWithRealConfig exercises the GOMAXPROCS cap
// decision against a real system-probe config loaded from the schema, so the
// key names, defaults and the module adjustments are the ones production
// uses. NPM is enabled through the same key its environment variable
// DD_SYSTEM_PROBE_NETWORK_ENABLED binds to.
func TestMaxProcsWithoutCPULimitWithRealConfig(t *testing.T) {
	const defaultCap = 8 // schema default of max_procs_without_cpu_limit

	tests := []struct {
		name string
		// sysOverrides are applied to the system-probe config before it is
		// loaded; coreOverrides to the core agent config.
		sysOverrides  map[string]interface{}
		coreOverrides map[string]interface{}
		expectedLimit int
		expectSkipped bool
	}{
		{
			name: "default NPM install: cap applies",
			sysOverrides: map[string]interface{}{
				"system_probe_config.network_config.enabled": true,
			},
			expectedLimit: defaultCap,
		},
		{
			// network_process.enabled defaults to true, so this is the default
			// NPM install: the event monitor runs, but the cap stays on.
			name:          "default install, nothing enabled: cap applies",
			expectedLimit: defaultCap,
		},
		{
			name: "default USM install (event stream defaults on): cap applies",
			sysOverrides: map[string]interface{}{
				"system_probe_config.service_monitoring_config.enabled": true,
			},
			expectedLimit: defaultCap,
		},
		{
			name: "CWS enabled: default cap skipped",
			sysOverrides: map[string]interface{}{
				"system_probe_config.runtime_security_config.enabled": true,
			},
			expectedLimit: 0,
			expectSkipped: true,
		},
		{
			name: "FIM enabled: default cap skipped",
			sysOverrides: map[string]interface{}{
				"system_probe_config.runtime_security_config.fim_enabled": true,
			},
			expectedLimit: 0,
			expectSkipped: true,
		},
		{
			name: "runtime usage enabled: default cap skipped",
			coreOverrides: map[string]interface{}{
				"sbom.enrichment.usage.enabled": true,
			},
			expectedLimit: 0,
			expectSkipped: true,
		},
		{
			name: "dynamic instrumentation enabled: default cap skipped",
			sysOverrides: map[string]interface{}{
				"system_probe_config.dynamic_instrumentation.enabled": true,
			},
			expectedLimit: 0,
			expectSkipped: true,
		},
		{
			name: "explicit value applies with CWS enabled",
			sysOverrides: map[string]interface{}{
				"system_probe_config.runtime_security_config.enabled": true,
				"system_probe_config.max_procs_without_cpu_limit":     4,
			},
			expectedLimit: 4,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			sysConfig := sysprobeconfigmock.NewMockWithOverrides(t, test.sysOverrides)

			coreConfig := configmock.New(t)
			require.NotNil(t, coreConfig)
			for k, v := range test.coreOverrides {
				coreConfig.SetInTest(k, v)
			}

			limit, skipReasons := maxProcsWithoutCPULimit(sysConfig, coreConfig)
			assert.Equal(t, test.expectedLimit, limit)
			if test.expectSkipped {
				assert.NotEmpty(t, skipReasons)
			} else {
				assert.Empty(t, skipReasons)
			}
		})
	}
}
