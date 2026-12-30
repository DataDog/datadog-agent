// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package defaultscript

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/fleet/installer/env"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/setup/common"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/setup/config"
)

func TestSetConfigProcessAgent(t *testing.T) {
	tests := []struct {
		name                string
		env                 map[string]string
		processCollection   *bool
		containerCollection *bool
		processDiscovery    *bool
		expectErr           bool
	}{
		{
			name: "unset leaves all nil",
			env:  map[string]string{},
		},
		{
			name:              "process collection enabled",
			env:               map[string]string{"DD_PROCESS_CONFIG_PROCESS_COLLECTION_ENABLED": "true"},
			processCollection: config.BoolToPtr(true),
		},
		{
			name:              "process collection enabled with 1",
			env:               map[string]string{"DD_PROCESS_CONFIG_PROCESS_COLLECTION_ENABLED": "1"},
			processCollection: config.BoolToPtr(true),
		},
		{
			name:              "process collection disabled with 0",
			env:               map[string]string{"DD_PROCESS_CONFIG_PROCESS_COLLECTION_ENABLED": "0"},
			processCollection: config.BoolToPtr(false),
		},
		{
			name:              "process collection explicitly disabled",
			env:               map[string]string{"DD_PROCESS_CONFIG_PROCESS_COLLECTION_ENABLED": "false"},
			processCollection: config.BoolToPtr(false),
		},
		{
			name:      "invalid boolean value is rejected",
			env:       map[string]string{"DD_PROCESS_CONFIG_PROCESS_COLLECTION_ENABLED": "yes"},
			expectErr: true,
		},
		{
			name:                "container collection via process_agent alias",
			env:                 map[string]string{"DD_PROCESS_AGENT_CONTAINER_COLLECTION_ENABLED": "true"},
			containerCollection: config.BoolToPtr(true),
		},
		{
			name:             "process discovery disabled",
			env:              map[string]string{"DD_PROCESS_CONFIG_PROCESS_DISCOVERY_ENABLED": "false"},
			processDiscovery: config.BoolToPtr(false),
		},
		{
			name: "canonical name wins over alias",
			env: map[string]string{
				"DD_PROCESS_CONFIG_PROCESS_COLLECTION_ENABLED": "true",
				"DD_PROCESS_AGENT_PROCESS_COLLECTION_ENABLED":  "false",
			},
			processCollection: config.BoolToPtr(true),
		},
		{
			name: "all three set",
			env: map[string]string{
				"DD_PROCESS_CONFIG_PROCESS_COLLECTION_ENABLED":   "true",
				"DD_PROCESS_CONFIG_CONTAINER_COLLECTION_ENABLED": "false",
				"DD_PROCESS_CONFIG_PROCESS_DISCOVERY_ENABLED":    "false",
			},
			processCollection:   config.BoolToPtr(true),
			containerCollection: config.BoolToPtr(false),
			processDiscovery:    config.BoolToPtr(false),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			for k, v := range tc.env {
				t.Setenv(k, v)
			}

			s := &common.Setup{}
			err := setConfigProcessAgent(s)
			if tc.expectErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)

			pc := s.Config.DatadogYAML.ProcessConfig
			assert.Equal(t, tc.processCollection, pc.ProcessCollection.Enabled, "process_collection.enabled")
			assert.Equal(t, tc.containerCollection, pc.ContainerCollection.Enabled, "container_collection.enabled")
			assert.Equal(t, tc.processDiscovery, pc.ProcessDiscovery.Enabled, "process_discovery.enabled")
		})
	}
}

func TestSetConfigNetworkMonitoring(t *testing.T) {
	tests := []struct {
		name      string
		env       map[string]string
		enabled   *bool
		expectErr bool
	}{
		{
			name: "unset leaves system-probe.yaml untouched",
			env:  map[string]string{},
		},
		{
			name:    "enabled",
			env:     map[string]string{"DD_SYSTEM_PROBE_NETWORK_ENABLED": "true"},
			enabled: config.BoolToPtr(true),
		},
		{
			name:    "explicitly disabled",
			env:     map[string]string{"DD_SYSTEM_PROBE_NETWORK_ENABLED": "false"},
			enabled: config.BoolToPtr(false),
		},
		{
			name:      "invalid boolean value is rejected",
			env:       map[string]string{"DD_SYSTEM_PROBE_NETWORK_ENABLED": "yes"},
			expectErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			for k, v := range tc.env {
				t.Setenv(k, v)
			}

			s := &common.Setup{}
			err := setConfigNetworkMonitoring(s)
			if tc.expectErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)

			if tc.enabled == nil {
				assert.Nil(t, s.Config.SystemProbeYAML)
				return
			}
			require.NotNil(t, s.Config.SystemProbeYAML)
			assert.Equal(t, tc.enabled, s.Config.SystemProbeYAML.NetworkConfig.Enabled)
		})
	}
}

func TestSetConfigNetworkMonitoringKeepsSecurityProducts(t *testing.T) {
	t.Setenv("DD_RUNTIME_SECURITY_CONFIG_ENABLED", "true")
	t.Setenv("DD_SYSTEM_PROBE_NETWORK_ENABLED", "true")

	s := &common.Setup{}
	setConfigSecurityProducts(s)
	require.NoError(t, setConfigNetworkMonitoring(s))

	require.NotNil(t, s.Config.SystemProbeYAML)
	assert.Equal(t, config.BoolToPtr(true), s.Config.SystemProbeYAML.RuntimeSecurityConfig.Enabled)
	assert.Equal(t, config.BoolToPtr(true), s.Config.SystemProbeYAML.NetworkConfig.Enabled)
}

func TestSetConfigInstallerRegistries(t *testing.T) {
	t.Setenv("DD_INSTALLER_REGISTRY_USERNAME", "user")
	t.Setenv("DD_INSTALLER_REGISTRY_PASSWORD", "pass")

	s := &common.Setup{}
	setConfigInstallerRegistries(s)

	assert.Equal(t, config.DatadogConfigInstallerRegistry{Username: "user", Password: "pass"}, s.Config.DatadogYAML.Installer.Registry)
}

func TestGetLibraryVersionIISRum(t *testing.T) {
	e := &env.Env{ApmLibraries: map[env.ApmLibLanguage]env.ApmLibVersion{"iis-rum": ""}}
	assert.Equal(t, "1", getLibraryVersion(e, common.DatadogAPMLibraryIISRumPackage))
}

func TestSetConfigAgentOptions(t *testing.T) {
	t.Run("unset leaves everything empty", func(t *testing.T) {
		s := &common.Setup{}
		require.NoError(t, setConfigAgentOptions(s))
		assert.Equal(t, config.DatadogConfig{}, s.Config.DatadogYAML)
	})

	t.Run("all options set", func(t *testing.T) {
		t.Setenv("DD_APM_ENABLED", "false")
		t.Setenv("DD_APM_DD_URL", "https://trace.example.com")
		t.Setenv("DD_LOGS_CONFIG_LOGS_DD_URL", "logs.example.com:10516")
		t.Setenv("DD_PROCESS_CONFIG_PROCESS_DD_URL", "https://process.example.com")
		t.Setenv("DD_CMD_PORT", "5002")
		t.Setenv("DD_HOSTNAME_FQDN", "true")
		t.Setenv("DD_EC2_USE_WINDOWS_PREFIX_DETECTION", "1")

		s := &common.Setup{}
		require.NoError(t, setConfigAgentOptions(s))
		cfg := s.Config.DatadogYAML
		assert.Equal(t, config.BoolToPtr(false), cfg.APMConfig.Enabled)
		assert.Equal(t, "https://trace.example.com", cfg.APMConfig.APMDDURL)
		assert.Equal(t, "logs.example.com:10516", cfg.LogsConfig.LogsDDURL)
		assert.Empty(t, cfg.LogsConfig.ProcessingRules)
		assert.Equal(t, "https://process.example.com", cfg.ProcessConfig.ProcessDDURL)
		require.NotNil(t, cfg.CmdPort)
		assert.Equal(t, 5002, *cfg.CmdPort)
		assert.Equal(t, config.BoolToPtr(true), cfg.HostnameFQDN)
		assert.Equal(t, config.BoolToPtr(true), cfg.EC2UseWindowsPrefix)
	})

	t.Run("negative cmd_port is passed to the Agent", func(t *testing.T) {
		t.Setenv("DD_CMD_PORT", "-1")
		s := &common.Setup{}
		require.NoError(t, setConfigAgentOptions(s))
		require.NotNil(t, s.Config.DatadogYAML.CmdPort)
		assert.Equal(t, -1, *s.Config.DatadogYAML.CmdPort)
	})

	t.Run("zero cmd_port is passed to the Agent", func(t *testing.T) {
		t.Setenv("DD_CMD_PORT", "0")
		s := &common.Setup{}
		require.NoError(t, setConfigAgentOptions(s))
		require.NotNil(t, s.Config.DatadogYAML.CmdPort)
		assert.Equal(t, 0, *s.Config.DatadogYAML.CmdPort)
	})

	t.Run("empty values are ignored", func(t *testing.T) {
		t.Setenv("DD_APM_ENABLED", "")
		t.Setenv("DD_CMD_PORT", "")
		s := &common.Setup{}
		require.NoError(t, setConfigAgentOptions(s))
		assert.Nil(t, s.Config.DatadogYAML.APMConfig.Enabled)
		assert.Nil(t, s.Config.DatadogYAML.CmdPort)
	})

	for name, env := range map[string]map[string]string{
		"invalid boolean":    {"DD_HOSTNAME_FQDN": "maybe"},
		"invalid port":       {"DD_CMD_PORT": "abc"},
		"invalid apm toggle": {"DD_APM_ENABLED": "yes"},
	} {
		t.Run(name, func(t *testing.T) {
			for k, v := range env {
				t.Setenv(k, v)
			}
			require.Error(t, setConfigAgentOptions(&common.Setup{}))
		})
	}
}
