// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product contains software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package run

import (
	"testing"

	"github.com/stretchr/testify/assert"

	sysconfigtypes "github.com/DataDog/datadog-agent/pkg/system-probe/config/types"
)

// fakeMaxProcsConfig implements maxProcsConfig for a single key.
type fakeMaxProcsConfig struct {
	value      int
	configured bool
}

func (f *fakeMaxProcsConfig) GetInt(key string) int {
	if key == maxProcsWithoutCPULimitKey {
		return f.value
	}
	return 0
}

func (f *fakeMaxProcsConfig) IsConfigured(key string) bool {
	if key == maxProcsWithoutCPULimitKey {
		return f.configured
	}
	return false
}

func sysCfgWithModules(mods ...sysconfigtypes.ModuleName) *sysconfigtypes.Config {
	cfg := &sysconfigtypes.Config{EnabledModules: map[sysconfigtypes.ModuleName]struct{}{}}
	for _, m := range mods {
		cfg.EnabledModules[m] = struct{}{}
	}
	return cfg
}

func TestMaxProcsWithoutCPULimit(t *testing.T) {
	const defaultCap = 8

	tests := []struct {
		name string
		// value is what GetInt returns, i.e. the configured value or the schema
		// default of 8 when the key is not configured.
		value      int
		configured bool
		mods       []sysconfigtypes.ModuleName
		expected   int
	}{
		{
			name:     "not configured, event monitor disabled: default cap",
			value:    defaultCap,
			expected: defaultCap,
		},
		{
			name:     "not configured, event monitor enabled: no cap",
			value:    defaultCap,
			mods:     []sysconfigtypes.ModuleName{sysconfigtypes.EventMonitorModule},
			expected: 0,
		},
		{
			name:  "not configured, event monitor enabled alongside other modules: no cap",
			value: defaultCap,
			mods: []sysconfigtypes.ModuleName{
				sysconfigtypes.NetworkTracerModule,
				sysconfigtypes.EventMonitorModule,
			},
			expected: 0,
		},
		{
			// An explicit value always applies, even with the event monitor
			// enabled: the user takes responsibility for the trade-off.
			name:       "configured value applies with event monitor enabled",
			value:      16,
			configured: true,
			mods:       []sysconfigtypes.ModuleName{sysconfigtypes.EventMonitorModule},
			expected:   16,
		},
		{
			name:       "configured value applies with event monitor disabled",
			value:      3,
			configured: true,
			expected:   3,
		},
		{
			name:       "configured 0 disables the cap",
			value:      0,
			configured: true,
			expected:   0,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cfg := &fakeMaxProcsConfig{value: test.value, configured: test.configured}
			assert.Equal(t, test.expected, maxProcsWithoutCPULimit(cfg, sysCfgWithModules(test.mods...)))
		})
	}
}
