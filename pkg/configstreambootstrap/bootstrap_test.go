// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package configstreambootstrap

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	pkgconfigmodel "github.com/DataDog/datadog-agent/pkg/config/model"
	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup"
)

func TestSeedGlobalBuilderResolvesIPCArtifactsNextToDatadogYaml(t *testing.T) {
	dir := t.TempDir()
	yamlPath := filepath.Join(dir, "datadog.yaml")
	pkgconfigsetup.InitConfigObjects()
	SeedGlobalBuilder(Settings{CmdHost: "localhost", CmdPort: 5001}, yamlPath)
	require.Equal(t, filepath.Join(dir, "auth_token"), pkgconfigsetup.Datadog().GetString("auth_token_file_path"))
}

func envVarSettings(t *testing.T, cfg pkgconfigmodel.Reader) map[string][]string {
	t.Helper()
	control, ok := cfg.(pkgconfigmodel.EnvVarControl)
	require.True(t, ok, "the global config must implement EnvVarControl")
	return control.EnvVarSettings()
}

func TestEnvVarSettingsNamesOnlyTheVarsSetOnThisProcess(t *testing.T) {
	t.Setenv("DD_SITE", "datadoghq.eu")
	t.Setenv("DD_API_KEY", "some-secret-value")
	pkgconfigsetup.InitConfigObjects()
	cfg := pkgconfigsetup.Datadog()

	// A higher-precedence source is irrelevant: the env var was still set, and streaming ignores it.
	cfg.Set("api_key", "from-cli", pkgconfigmodel.SourceCLI)

	settings := envVarSettings(t, cfg)
	require.Equal(t, []string{"DD_SITE"}, settings["site"])
	require.Equal(t, []string{"DD_API_KEY"}, settings["api_key"])
	require.NotContains(t, settings, "log_level", "DD_LOG_LEVEL is not set on this process")
}

func TestSuppliedEnvVarsNamesTheVarHoldingTheValue(t *testing.T) {
	// Only the second alias is set, so the config reports that one.
	t.Setenv("DD_PROCESS_AGENT_LOG_LEVEL", "debug")
	t.Setenv("DD_SITE", "datadoghq.eu")
	pkgconfigsetup.InitConfigObjects()

	supplied := SuppliedEnvVars(envVarSettings(t, pkgconfigsetup.Datadog()))
	require.Equal(t, "DD_PROCESS_AGENT_LOG_LEVEL", supplied["process_config.log_level"])
	require.Equal(t, "DD_SITE", supplied["site"])
	require.Equal(t, "DD_SITE", supplied["security_agent.internal_profiling.site"])

	// Without the source, every bound var is named.
	require.Equal(t, map[string]string{"a": "DD_A or DD_B"}, SuppliedEnvVars(map[string][]string{"a": {"DD_A", "DD_B"}}))
}

func TestDescribeByEnvVarGroupsSettingsFedBySameVar(t *testing.T) {
	require.Equal(t,
		[]string{"DD_APM_RECEIVER_PORT (apm_config.receiver_port)", "DD_SITE (security_agent.internal_profiling.site, site)", "unknown env var (other)"},
		DescribeByEnvVar(
			[]string{"other", "site", "apm_config.receiver_port", "security_agent.internal_profiling.site"},
			map[string]string{
				"apm_config.receiver_port":               "DD_APM_RECEIVER_PORT",
				"site":                                   "DD_SITE",
				"security_agent.internal_profiling.site": "DD_SITE",
			}))
	require.Empty(t, DescribeByEnvVar(nil, nil))
}

func TestIgnoredEnvVarsLeaveOutTheSettingsReadBeforeStreaming(t *testing.T) {
	t.Setenv("DD_SITE", "datadoghq.eu")
	t.Setenv("DD_CMD_PORT", "5002")
	t.Setenv("DD_REMOTE_AGENT_CONFIGSTREAM_CONSUMER_ENABLED", "true")
	pkgconfigsetup.InitConfigObjects()
	t.Cleanup(pkgconfigsetup.InitConfigObjects)

	DisableLocalEnvLayer("test-agent")
	ignored := ReportIgnoredEnvVars("test-agent")
	require.Contains(t, ignored, "site")
	require.NotContains(t, ignored, "cmd_port", "read locally to reach the core Agent")
	require.NotContains(t, ignored, "remote_agent.configstream.consumer.enabled", "read locally to turn streaming on")
}
