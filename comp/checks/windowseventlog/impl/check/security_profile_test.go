// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build windows

package evtlog

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	configComponent "github.com/DataDog/datadog-agent/comp/core/config"
	logsAgent "github.com/DataDog/datadog-agent/comp/logs/agent/def"
	core "github.com/DataDog/datadog-agent/pkg/collector/corechecks"
	"github.com/DataDog/datadog-agent/pkg/util/option"
)

func TestMapSecurityEventLevelToProfileFile(t *testing.T) {
	tcs := []struct {
		level    string
		expected string
		wantErr  bool
	}{
		{level: "low", expected: "dd_security_events_low.yaml"},
		{level: "high", expected: "dd_security_events_high.yaml"},
		{level: "ueba", expected: "dd_security_events_ueba.yaml"},
		// validateConfig accepts any case, so the lookup must too
		{level: "UEBA", expected: "dd_security_events_ueba.yaml"},
		{level: "High", expected: "dd_security_events_high.yaml"},
		{level: "LOW", expected: "dd_security_events_low.yaml"},
		{level: "", wantErr: true},
		{level: "medium", wantErr: true},
		{level: " ueba", wantErr: true},
		{level: "ueba ", wantErr: true},
		{level: "../ueba", wantErr: true},
		{level: "dd_security_events_ueba", wantErr: true},
	}
	for _, tc := range tcs {
		t.Run(tc.level, func(t *testing.T) {
			actual, err := mapSecurityEventLevelToProfileFile(tc.level)
			if tc.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.expected, actual)
		})
	}
}

// installShippedProfiles copies the shipped profiles into a confd directory the way the
// MSI installer does (dropping the .example suffix) and returns the confd path.
func installShippedProfiles(t *testing.T, levels ...string) string {
	t.Helper()
	confd := t.TempDir()
	dst := filepath.Join(confd, CheckName+".d", "profiles")
	require.NoError(t, os.MkdirAll(dst, 0o755))
	for _, level := range levels {
		name := "dd_security_events_" + level + ".yaml"
		data, err := os.ReadFile(filepath.Join(shippedProfilesDir, name+".example"))
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(dst, name), data, 0o644))
	}
	return confd
}

func newSecurityProfileTestCheck(t *testing.T, confd string, withLogsAgent bool) *Check {
	c := &Check{
		CheckBase:   core.NewCheckBase(CheckName),
		agentConfig: configComponent.NewMockWithOverrides(t, map[string]interface{}{"confd_path": confd}),
	}
	if withLogsAgent {
		// validateConfig only checks that a logs agent is available
		c.logsAgent = option.New[logsAgent.Component](nil)
	}
	return c
}

func TestLoadDDSecurityProfileShipped(t *testing.T) {
	confd := installShippedProfiles(t, "low", "high", "ueba")
	c := newSecurityProfileTestCheck(t, confd, true)
	for _, level := range []string{"low", "high", "ueba"} {
		t.Run(level, func(t *testing.T) {
			f, err := c.loadDDSecurityProfile(level)
			require.NoError(t, err)
			assert.NotNil(t, f)
		})
	}
}

// An upgraded install where the ueba profile file is missing must fail clearly, not
// fall back to another profile or collect every event.
func TestLoadDDSecurityProfileMissingFile(t *testing.T) {
	confd := installShippedProfiles(t, "low", "high")
	c := newSecurityProfileTestCheck(t, confd, true)
	_, err := c.loadDDSecurityProfile("ueba")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "dd_security_events_ueba.yaml")
}

func TestLoadDDSecurityProfileInvalidFile(t *testing.T) {
	confd := installShippedProfiles(t)
	path := filepath.Join(confd, CheckName+".d", "profiles", "dd_security_events_ueba.yaml")
	require.NoError(t, os.WriteFile(path, []byte("eventid:\n  - 5145\n"), 0o644))
	c := newSecurityProfileTestCheck(t, confd, true)
	_, err := c.loadDDSecurityProfile("ueba")
	assert.ErrorContains(t, err, "schema_version")
}

func TestValidateConfigDDSecurityEvents(t *testing.T) {
	confd := installShippedProfiles(t, "low", "high", "ueba")
	tcs := []struct {
		name          string
		instance      string
		withLogsAgent bool
		errContains   string
	}{
		{name: "ueba", instance: "dd_security_events: ueba", withLogsAgent: true},
		{name: "high", instance: "dd_security_events: high", withLogsAgent: true},
		{name: "low", instance: "dd_security_events: low", withLogsAgent: true},
		{name: "uppercase ueba", instance: "dd_security_events: UEBA", withLogsAgent: true},
		{name: "mixed case high", instance: "dd_security_events: High", withLogsAgent: true},
		{name: "unknown level", instance: "dd_security_events: medium", withLogsAgent: true, errContains: "'low', 'high' or 'ueba'"},
		{name: "ueba without logs agent", instance: "dd_security_events: ueba", errContains: "logs-agent is not available"},
		{name: "ueba with path", instance: "dd_security_events: ueba\npath: Security", withLogsAgent: true, errContains: "mutually exclusive"},
		{name: "neither set", instance: "start: now", withLogsAgent: true, errContains: "`path` or `dd_security_events` must be provided"},
	}
	for _, tc := range tcs {
		t.Run(tc.name, func(t *testing.T) {
			c := newSecurityProfileTestCheck(t, confd, tc.withLogsAgent)
			cfg, err := unmarshalConfig([]byte(tc.instance), []byte("legacy_mode: false"))
			require.NoError(t, err)
			c.config = cfg
			err = c.validateConfig()
			if tc.errContains == "" {
				require.NoError(t, err)
				assert.NotNil(t, c.ddSecurityEventsFilter)
				return
			}
			assert.ErrorContains(t, err, tc.errContains)
		})
	}
}
