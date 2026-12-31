// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package run

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// fakeMaxProcsConfig implements maxProcsConfig with settable keys.
type fakeMaxProcsConfig struct {
	values map[string]interface{}
}

func newFakeMaxProcsConfig() *fakeMaxProcsConfig {
	return &fakeMaxProcsConfig{values: map[string]interface{}{}}
}

func (f *fakeMaxProcsConfig) set(key string, value interface{}) {
	f.values[key] = value
}

func (f *fakeMaxProcsConfig) GetInt(key string) int {
	switch v := f.values[key].(type) {
	case int:
		return v
	default:
		return 8 // schema default
	}
}

func (f *fakeMaxProcsConfig) GetBool(key string) bool {
	v, ok := f.values[key].(bool)
	return ok && v
}

func (f *fakeMaxProcsConfig) IsConfigured(key string) bool {
	_, ok := f.values[key]
	return ok
}

func TestMaxProcsWithoutCPULimit(t *testing.T) {
	tests := []struct {
		name string
		// sysConfigKeys and coreConfigKeys hold the keys set on each config.
		sysConfigKeys  map[string]interface{}
		coreConfigKeys map[string]interface{}
		expectedLimit  int
		expectedSkips  []string
	}{
		{
			name:          "nothing configured: default cap",
			expectedLimit: 8,
		},
		{
			name: "network tracer enabled (NPM, network process events): default cap",
			sysConfigKeys: map[string]interface{}{
				"system_probe_config.network_config.enabled": true,
			},
			expectedLimit: 8,
		},
		{
			name: "USM enabled (event stream defaults on): default cap",
			sysConfigKeys: map[string]interface{}{
				"system_probe_config.service_monitoring_config.enabled": true,
			},
			expectedLimit: 8,
		},
		{
			name: "CWS enabled: no cap",
			sysConfigKeys: map[string]interface{}{
				cwsEnabledKey: true,
			},
			expectedLimit: 0,
			expectedSkips: []string{"runtime security (CWS) is enabled"},
		},
		{
			name: "FIM enabled: no cap",
			sysConfigKeys: map[string]interface{}{
				fimEnabledKey: true,
			},
			expectedLimit: 0,
			expectedSkips: []string{"file integrity monitoring (FIM) is enabled"},
		},
		{
			name: "runtime usage enabled: no cap",
			coreConfigKeys: map[string]interface{}{
				sbomUsageEnabledKey: true,
			},
			expectedLimit: 0,
			expectedSkips: []string{"runtime usage (SBOM enrichment) is enabled"},
		},
		{
			name: "dynamic instrumentation enabled: no cap",
			sysConfigKeys: map[string]interface{}{
				dynamicInstrumentationEnabledKey: true,
			},
			expectedLimit: 0,
			expectedSkips: []string{"dynamic instrumentation is enabled"},
		},
		{
			name: "CWS and FIM enabled: no cap, both reasons",
			sysConfigKeys: map[string]interface{}{
				cwsEnabledKey: true,
				fimEnabledKey: true,
			},
			expectedLimit: 0,
			expectedSkips: []string{
				"runtime security (CWS) is enabled",
				"file integrity monitoring (FIM) is enabled",
			},
		},
		{
			// An explicit value always applies, even with a CWS-class feature
			// enabled: the user takes responsibility for the trade-off.
			name: "explicit value applies with CWS enabled",
			sysConfigKeys: map[string]interface{}{
				cwsEnabledKey:              true,
				maxProcsWithoutCPULimitKey: 16,
			},
			expectedLimit: 16,
		},
		{
			name: "explicit value applies without CWS",
			sysConfigKeys: map[string]interface{}{
				maxProcsWithoutCPULimitKey: 3,
			},
			expectedLimit: 3,
		},
		{
			name: "explicit 0 disables the cap",
			sysConfigKeys: map[string]interface{}{
				maxProcsWithoutCPULimitKey: 0,
			},
			expectedLimit: 0,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			sysConfig := newFakeMaxProcsConfig()
			for k, v := range test.sysConfigKeys {
				sysConfig.set(k, v)
			}
			coreConfig := newFakeMaxProcsConfig()
			for k, v := range test.coreConfigKeys {
				coreConfig.set(k, v)
			}

			limit, skipReasons := maxProcsWithoutCPULimit(sysConfig, coreConfig)
			assert.Equal(t, test.expectedLimit, limit)
			assert.Equal(t, test.expectedSkips, skipReasons)
		})
	}
}
