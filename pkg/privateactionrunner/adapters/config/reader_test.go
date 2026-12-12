// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package config

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	par "github.com/DataDog/datadog-agent/pkg/privateactionrunner"
	parconfigmock "github.com/DataDog/datadog-agent/pkg/privateactionrunner/adapters/config/mock"
)

func TestConfigProperties(t *testing.T) {
	for _, test := range []struct {
		key   string
		value any
		read  func(Config) any
	}{
		{par.HTTPAllowlist, []string{"example.com"}, func(c Config) any { return c.HTTPAllowlist() }},
		{par.DomainAllowlist, []string{"example.com"}, func(c Config) any { return c.DomainAllowlist() }},
		{par.HTTPAllowIMDSEndpoint, true, func(c Config) any { return c.AllowIMDSEndpoint() }},
		{par.HTTPTimeoutSeconds, int32(5), func(c Config) any { return int32(c.HTTPTimeout() / time.Second) }},
		{par.TaskTimeoutSeconds, int32(30), func(c Config) any { return int32(c.TaskTimeout() / time.Second) }},
		{par.TaskConcurrency, int32(3), func(c Config) any { return c.TaskConcurrency() }},
		{par.OPMSExtraHeaders, map[string]string{"X-Test": "value"}, func(c Config) any { return c.OPMSExtraHeaders() }},
		{par.KubernetesAllowedCustomResources, []string{"example.com/v1/widgets"}, func(c Config) any { return c.KubernetesAllowedCustomResources() }},
		{par.RestrictedShellAllowedPaths, []string{"/tmp"}, func(c Config) any { return c.RShellAllowedPaths() }},
		{par.RestrictedShellAllowedCommands, []string{"rshell:echo"}, func(c Config) any { return c.RShellAllowedCommands() }},
		{par.RestrictedShellAllowedSystemServices, map[string][]string{"example.service": {"read"}}, func(c Config) any { return c.RShellAllowedSystemServices() }},
		{par.RestrictedShellDisableDetailedTelemetry, true, func(c Config) any { return c.RShellDisableDetailedTelemetry() }},
		{par.RestrictedShellPrivilegedEnabled, true, func(c Config) any { return c.RShellPrivilegedEnabled() }},
		{par.RestrictedShellPrivilegedSocket, "/helper.sock", func(c Config) any { return c.RShellPrivilegedSocket() }},
		{par.RestrictedShellPrivilegedElevatableCommands, []string{"rshell:echo"}, func(c Config) any { return c.RShellPrivilegedElevatableCommands() }},
	} {
		t.Run(test.key, func(t *testing.T) {
			cfg := New(parconfigmock.New(map[string]any{test.key: test.value}))
			assert.Equal(t, test.value, test.read(cfg))
		})
	}
}

func TestConfigConfiguredPoliciesDistinguishEmptyFromUnset(t *testing.T) {
	t.Run("unset", func(t *testing.T) {
		cfg := New(parconfigmock.New(nil))
		assert.False(t, cfg.RShellAllowedCommandsConfigured())
		assert.False(t, cfg.RShellAllowedPathsConfigured())
		assert.Nil(t, cfg.KubernetesAllowedCustomResources())
		assert.Nil(t, cfg.RShellAllowedSystemServices())
		assert.Nil(t, cfg.RShellPrivilegedElevatableCommands())
	})
	t.Run("explicit empty", func(t *testing.T) {
		// The reader can represent an explicitly empty YAML list as a typed nil.
		cfg := New(parconfigmock.New(map[string]any{
			par.RestrictedShellAllowedCommands:              []string(nil),
			par.RestrictedShellAllowedPaths:                 []string(nil),
			par.KubernetesAllowedCustomResources:            []string(nil),
			par.RestrictedShellPrivilegedElevatableCommands: []string(nil),
			par.RestrictedShellAllowedSystemServices:        map[string][]string{},
		}))
		assert.True(t, cfg.RShellAllowedCommandsConfigured())
		assert.True(t, cfg.RShellAllowedPathsConfigured())
		require.NotNil(t, cfg.KubernetesAllowedCustomResources())
		assert.Empty(t, cfg.KubernetesAllowedCustomResources())
		require.NotNil(t, cfg.RShellAllowedSystemServices())
		assert.Empty(t, cfg.RShellAllowedSystemServices())
		require.NotNil(t, cfg.RShellPrivilegedElevatableCommands())
		assert.Empty(t, cfg.RShellPrivilegedElevatableCommands())
	})
}

func TestRunnerID(t *testing.T) {
	for _, test := range []struct {
		urn     string
		want    string
		invalid bool
	}{
		{urn: "urn:dd:apps:on-prem-runner:us1:42:runner", want: "runner"},
		{urn: "", invalid: true},
		{urn: "invalid", invalid: true},
		{urn: "urn:dd:apps:on-prem-runner:us1:invalid:runner", invalid: true},
	} {
		t.Run(test.urn, func(t *testing.T) {
			cfg := New(parconfigmock.New(map[string]any{par.URN: test.urn}))
			id, err := cfg.RunnerID()
			if test.invalid {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, test.want, id)
		})
	}
}
