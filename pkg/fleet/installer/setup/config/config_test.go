// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
)

// Helper: create initial datadog.yaml content in the test directory
func writeInitialDatadogConfig(t *testing.T, dir string, content string) string {
	t.Helper()
	path := filepath.Join(dir, datadogConfFile)
	err := os.WriteFile(path, []byte(content), 0644)
	require.NoError(t, err)
	return path
}

// Helper: read and unmarshal the resulting datadog.yaml into a generic map
func readDatadogYAML(t *testing.T, dir string) map[string]interface{} {
	t.Helper()
	path := filepath.Join(dir, datadogConfFile)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var m map[string]interface{}
	err = yaml.Unmarshal(data, &m)
	require.NoError(t, err)
	return m
}

func TestEmptyConfig(t *testing.T) {
	tempDir := t.TempDir()
	config := Config{}
	config.DatadogYAML.APIKey = "1234567890" // Required field

	err := WriteConfigs(config, tempDir)
	assert.NoError(t, err)

	// Check datadog.yaml
	datadogConfigPath := filepath.Join(tempDir, datadogConfFile)
	info, err := os.Stat(datadogConfigPath)
	assert.NoError(t, err)
	if runtime.GOOS != "windows" {
		assert.Equal(t, os.FileMode(0640), info.Mode())
	}
	datadogYAML, err := os.ReadFile(datadogConfigPath)
	assert.NoError(t, err)
	var datadog map[string]interface{}
	err = yaml.Unmarshal(datadogYAML, &datadog)
	assert.NoError(t, err)
	assert.Equal(t, map[string]interface{}{"api_key": "1234567890"}, datadog)

	// Assert no other files are created
	dir, err := os.ReadDir(tempDir)
	assert.NoError(t, err)
	assert.Len(t, dir, 1)
}

func TestMergeConfig(t *testing.T) {
	tempDir := t.TempDir()
	oldConfig := `---
api_key: "0987654321"
hostname: "old_hostname"
env: "old_env"
`
	writeInitialDatadogConfig(t, tempDir, oldConfig)
	config := Config{}
	config.DatadogYAML.APIKey = "1234567890" // Required field
	config.DatadogYAML.Hostname = "new_hostname"
	config.DatadogYAML.LogsEnabled = BoolToPtr(true)

	err := WriteConfigs(config, tempDir)
	assert.NoError(t, err)

	// Check datadog.yaml
	datadog := readDatadogYAML(t, tempDir)
	assert.Equal(t, map[string]interface{}{
		"api_key":      "1234567890",
		"hostname":     "new_hostname",
		"env":          "old_env",
		"logs_enabled": true,
	}, datadog)
}

func TestMergeReplacesExistingEnv(t *testing.T) {
	tempDir := t.TempDir()
	writeInitialDatadogConfig(t, tempDir, "api_key: old_key\nenv: production\n")

	config := Config{}
	config.DatadogYAML.APIKey = "old_key"
	config.DatadogYAML.Env = "staging"

	require.NoError(t, WriteConfigs(config, tempDir))
	assert.Equal(t, map[string]interface{}{
		"api_key": "old_key",
		"env":     "staging",
	}, readDatadogYAML(t, tempDir))
}

// Tests that writing a process_config toggle merges into an existing
// process_config block rather than clobbering its other keys.
func TestMergeProcessConfig(t *testing.T) {
	tempDir := t.TempDir()
	oldConfig := `---
api_key: "0987654321"
process_config:
  expvar_port: 6063
  container_collection:
    enabled: false
`
	writeInitialDatadogConfig(t, tempDir, oldConfig)
	config := Config{}
	config.DatadogYAML.APIKey = "0987654321" // Required field
	config.DatadogYAML.ProcessConfig.ProcessCollection.Enabled = BoolToPtr(true)

	err := WriteConfigs(config, tempDir)
	assert.NoError(t, err)

	datadog := readDatadogYAML(t, tempDir)
	assert.Equal(t, map[string]interface{}{
		"api_key": "0987654321",
		"process_config": map[string]interface{}{
			"expvar_port":          6063,                                     // pre-existing key preserved
			"container_collection": map[string]interface{}{"enabled": false}, // pre-existing subkey preserved
			"process_collection":   map[string]interface{}{"enabled": true},  // newly added
		},
	}, datadog)
}

// Tests that existing API key is not overwritten if not provided again to setup command
func TestKeepExistingAPIKey(t *testing.T) {
	tempDir := t.TempDir()
	existing := `---
api_key: "0987654321"
hostname: "old_hostname"
env: "old_env"
`
	writeInitialDatadogConfig(t, tempDir, existing)
	config := Config{}

	err := WriteConfigs(config, tempDir)
	assert.NoError(t, err)

	datadog := readDatadogYAML(t, tempDir)
	assert.Equal(t, map[string]interface{}{
		"api_key":  "0987654321",
		"hostname": "old_hostname",
		"env":      "old_env",
	}, datadog)
}

// Test that config can handle values in the secret management format
func TestAPIKeyHasSecretsFormat(t *testing.T) {
	tempDir := t.TempDir()
	existing := `---
api_key: ENC[My-Secrets;prodApiKey]
`
	writeInitialDatadogConfig(t, tempDir, existing)
	config := Config{}
	config.DatadogYAML.APIKey = "ENC[My-Secrets;prodApiKey2]"

	err := WriteConfigs(config, tempDir)
	assert.NoError(t, err)

	datadog := readDatadogYAML(t, tempDir)
	assert.Equal(t, map[string]interface{}{
		"api_key": "ENC[My-Secrets;prodApiKey2]",
	}, datadog)
}

func TestIntegrationConfigInstanceSpark(t *testing.T) {
	tempDir := t.TempDir()
	config := Config{
		IntegrationConfigs: make(map[string]IntegrationConfig),
	}
	config.IntegrationConfigs["spark.d/kebabricks.yaml"] = IntegrationConfig{
		Logs: []IntegrationConfigLogs{
			{
				Type:    "file",
				Path:    "/databricks/spark/work/*/*/stderr",
				Source:  "worker_stderr",
				Service: "databricks",
			},
		},
		Instances: []any{
			IntegrationConfigInstanceSpark{
				SparkURL:         "http://localhost:4040",
				SparkClusterMode: "spark_driver_mode",
				ClusterName:      "big-kebab-data",
				StreamingMetrics: true,
			},
		},
	}

	err := WriteConfigs(config, tempDir)
	assert.NoError(t, err)

	// Check spark.d/kebabricks.yaml
	sparkConfigPath := filepath.Join(tempDir, "conf.d", "spark.d", "kebabricks.yaml")
	assert.FileExists(t, sparkConfigPath)
	sparkYAML, err := os.ReadFile(sparkConfigPath)
	assert.NoError(t, err)
	var spark map[string]interface{}
	err = yaml.Unmarshal(sparkYAML, &spark)
	assert.NoError(t, err)
	assert.Equal(t, map[string]interface{}{
		"init_config": nil,
		"logs": []interface{}{
			map[string]interface{}{
				"type":    "file",
				"path":    "/databricks/spark/work/*/*/stderr",
				"service": "databricks",
				"source":  "worker_stderr",
			},
		},
		"instances": []interface{}{
			map[string]interface{}{
				"spark_url":          "http://localhost:4040",
				"spark_cluster_mode": "spark_driver_mode",
				"cluster_name":       "big-kebab-data",
				"streaming_metrics":  true,
			},
		},
	}, spark)
}

func TestDoubleWriteConfig(t *testing.T) {
	tempDir := t.TempDir()
	config := Config{}
	config.DatadogYAML.APIKey = "1234567890" // Required field
	config.DatadogYAML.Hostname = "new_hostname"
	config.DatadogYAML.LogsEnabled = BoolToPtr(true)

	err := WriteConfigs(config, tempDir)
	assert.NoError(t, err)

	err = WriteConfigs(config, tempDir)
	assert.NoError(t, err)

	// Check datadog.yaml
	datadogYAML, err := os.ReadFile(filepath.Join(tempDir, datadogConfFile))
	assert.NoError(t, err)
	assert.True(t, strings.HasPrefix(string(datadogYAML), disclaimerGenerated+"\n\n"))
}

func TestApplicationMonitoring(t *testing.T) {
	tempDir := t.TempDir()
	config := Config{
		ApplicationMonitoringYAML: &ApplicationMonitoringConfig{
			Default: APMConfigurationDefault{
				TraceDebug:                    BoolToPtr(true),
				DataJobsEnabled:               BoolToPtr(true),
				IntegrationsEnabled:           BoolToPtr(false),
				DataJobsCommandPattern:        "I am a string",
				DataJobsSparkSpanLinksEnabled: BoolToPtr(true),
				DataJobsDatabricksIdleTimeout: "120",
			},
		},
	}

	err := WriteConfigs(config, tempDir)
	assert.NoError(t, err)

	// Check application_monitoring.yaml
	configPath := filepath.Join(tempDir, "application_monitoring.yaml")
	assert.FileExists(t, configPath)
	configYAML, err := os.ReadFile(configPath)
	assert.NoError(t, err)
	assert.Contains(t, string(configYAML), "DD_DATA_JOBS_SPARK_SPAN_LINKS_ENABLED: true")
	assert.Contains(t, string(configYAML), `DD_DATA_JOBS_SPARK_DATABRICKS_TASK_IDLE_TIMEOUT_SECONDS: "120"`)
	cfgres := ApplicationMonitoringConfig{}
	err = yaml.Unmarshal(configYAML, &cfgres)
	assert.NoError(t, err)

	assert.Equal(t, *config.ApplicationMonitoringYAML, cfgres)
}

func TestApplicationMonitoringKeepsExplicitFalse(t *testing.T) {
	tempDir := t.TempDir()
	config := Config{
		ApplicationMonitoringYAML: &ApplicationMonitoringConfig{
			Default: APMConfigurationDefault{
				DataJobsSparkSpanLinksEnabled: BoolToPtr(false),
			},
		},
	}

	err := WriteConfigs(config, tempDir)
	assert.NoError(t, err)

	configYAML, err := os.ReadFile(filepath.Join(tempDir, "application_monitoring.yaml"))
	assert.NoError(t, err)
	assert.Contains(t, string(configYAML), "DD_DATA_JOBS_SPARK_SPAN_LINKS_ENABLED: false")
}

func TestRemoteUpdatesTrue(t *testing.T) {
	tempDir := t.TempDir()
	existing := `---
api_key: "key"
remote_updates: false
`
	writeInitialDatadogConfig(t, tempDir, existing)

	cfg := Config{}
	cfg.DatadogYAML.APIKey = "key"
	cfg.DatadogYAML.RemoteUpdates = BoolToPtr(true)

	err := WriteConfigs(cfg, tempDir)
	assert.NoError(t, err)

	datadog := readDatadogYAML(t, tempDir)
	assert.Equal(t, map[string]interface{}{
		"api_key":        "key",
		"remote_updates": true,
	}, datadog)
}

func TestRemoteUpdatesFalse(t *testing.T) {
	tempDir := t.TempDir()
	existing := `---
api_key: "key"
remote_updates: true
`
	writeInitialDatadogConfig(t, tempDir, existing)

	cfg := Config{}
	cfg.DatadogYAML.APIKey = "key"
	cfg.DatadogYAML.RemoteUpdates = BoolToPtr(false)

	err := WriteConfigs(cfg, tempDir)
	assert.NoError(t, err)

	datadog := readDatadogYAML(t, tempDir)

	assert.Equal(t, map[string]interface{}{
		"api_key":        "key",
		"remote_updates": false,
	}, datadog)
}

func TestLogsEnabledFalse(t *testing.T) {
	tempDir := t.TempDir()
	existing := `---
api_key: "key"
logs_enabled: true
`
	writeInitialDatadogConfig(t, tempDir, existing)

	cfg := Config{}
	cfg.DatadogYAML.APIKey = "key"
	cfg.DatadogYAML.LogsEnabled = BoolToPtr(false)

	err := WriteConfigs(cfg, tempDir)
	assert.NoError(t, err)

	datadog := readDatadogYAML(t, tempDir)
	assert.Equal(t, map[string]interface{}{
		"api_key":      "key",
		"logs_enabled": false,
	}, datadog)
}

func TestAllBasicEnvVars(t *testing.T) {
	tempDir := t.TempDir()
	existing := `---
api_key: "old_key"
`
	writeInitialDatadogConfig(t, tempDir, existing)

	cfg := Config{}
	cfg.DatadogYAML.APIKey = "full_test_key"
	cfg.DatadogYAML.Site = "datadoghq.com"
	cfg.DatadogYAML.DDURL = "https://app.datadoghq.com"
	cfg.DatadogYAML.RemoteUpdates = BoolToPtr(true)

	err := WriteConfigs(cfg, tempDir)
	assert.NoError(t, err)

	datadog := readDatadogYAML(t, tempDir)
	assert.Equal(t, map[string]interface{}{
		"api_key":        "full_test_key",
		"site":           "datadoghq.com",
		"dd_url":         "https://app.datadoghq.com",
		"remote_updates": true,
	}, datadog)
}

func TestNoChangesWhenNoFieldsProvided(t *testing.T) {
	tempDir := t.TempDir()
	existing := `---
api_key: "same_key"
site: "datadoghq.com"
dd_url: "https://app.datadoghq.com"
remote_updates: false
`
	writeInitialDatadogConfig(t, tempDir, existing)

	cfg := Config{}
	// Only set API key to the same value; no other fields (simulates no env vars / empty strings)
	cfg.DatadogYAML.APIKey = "same_key"

	err := WriteConfigs(cfg, tempDir)
	assert.NoError(t, err)

	datadog := readDatadogYAML(t, tempDir)
	assert.Equal(t, map[string]interface{}{
		"api_key":        "same_key",
		"site":           "datadoghq.com",
		"dd_url":         "https://app.datadoghq.com",
		"remote_updates": false,
	}, datadog)
}

func TestEmptyStringEnvVarsNoChange(t *testing.T) {
	tempDir := t.TempDir()
	existing := `---
api_key: "same_key"
site: "datadoghq.com"
dd_url: "https://app.datadoghq.com"
remote_updates: false
`
	writeInitialDatadogConfig(t, tempDir, existing)

	cfg := Config{}
	// Simulate empty env vars by not setting optional fields; keep API key same
	cfg.DatadogYAML.APIKey = "same_key"
	cfg.DatadogYAML.Site = ""  // omitted due to omitempty
	cfg.DatadogYAML.DDURL = "" // omitted due to omitempty
	// RemoteUpdates default false omitted due to omitempty

	err := WriteConfigs(cfg, tempDir)
	assert.NoError(t, err)

	datadog := readDatadogYAML(t, tempDir)
	assert.Equal(t, map[string]interface{}{
		"api_key":        "same_key",
		"site":           "datadoghq.com",
		"dd_url":         "https://app.datadoghq.com",
		"remote_updates": false,
	}, datadog)
}

func TestTagsAddedOnFreshConfig(t *testing.T) {
	tempDir := t.TempDir()
	existing := `---
# minimal config
`
	writeInitialDatadogConfig(t, tempDir, existing)

	cfg := Config{}
	cfg.DatadogYAML.APIKey = "key"
	cfg.DatadogYAML.Tags = []string{"env:prod", "team:sre"}

	err := WriteConfigs(cfg, tempDir)
	assert.NoError(t, err)

	datadog := readDatadogYAML(t, tempDir)
	assert.Equal(t, map[string]interface{}{
		"api_key": "key",
		"tags":    []interface{}{"env:prod", "team:sre"},
	}, datadog)
}

func TestTagsReplaceExisting(t *testing.T) {
	tempDir := t.TempDir()
	existing := `---
api_key: "key"
tags:
  - oldtag:legacy
  - team:old
`
	writeInitialDatadogConfig(t, tempDir, existing)

	cfg := Config{}
	cfg.DatadogYAML.APIKey = "key"
	cfg.DatadogYAML.Tags = []string{"env:qa", "team:platform"}

	err := WriteConfigs(cfg, tempDir)
	assert.NoError(t, err)

	datadog := readDatadogYAML(t, tempDir)
	assert.Equal(t, map[string]interface{}{
		"api_key": "key",
		"tags":    []interface{}{"env:qa", "team:platform"},
	}, datadog)
}

func TestDoesNotModifyIndentedTags(t *testing.T) {
	tempDir := t.TempDir()
	existing := `---
api_key: "key"
other_data:
  tags:
    - other tags
tags:
  - env:staging
  - team:infra
`
	writeInitialDatadogConfig(t, tempDir, existing)

	cfg := Config{}
	cfg.DatadogYAML.APIKey = "key"
	cfg.DatadogYAML.Tags = []string{"env:prod", "team:core"}

	err := WriteConfigs(cfg, tempDir)
	assert.NoError(t, err)

	datadog := readDatadogYAML(t, tempDir)
	// Ensure nested other_data.tags unchanged and top-level tags replaced
	assert.Equal(t, map[string]interface{}{
		"api_key": "key",
		"other_data": map[string]interface{}{
			"tags": []interface{}{"other tags"},
		},
		"tags": []interface{}{"env:prod", "team:core"},
	}, datadog)
}

func TestReplacesInlineArrayFormOfTags(t *testing.T) {
	tempDir := t.TempDir()
	existing := `---
api_key: "key"
tags: ['env:staging', 'team:infra']
`
	writeInitialDatadogConfig(t, tempDir, existing)

	cfg := Config{}
	cfg.DatadogYAML.APIKey = "key"
	cfg.DatadogYAML.Tags = []string{"env:prod", "team:core"}

	err := WriteConfigs(cfg, tempDir)
	assert.NoError(t, err)

	datadog := readDatadogYAML(t, tempDir)
	assert.Equal(t, map[string]interface{}{
		"api_key": "key",
		"tags":    []interface{}{"env:prod", "team:core"},
	}, datadog)
}

func TestTagsAfterCommentBlock(t *testing.T) {
	tempDir := t.TempDir()
	existing := `---
# tags:
#   - team:infra
#   - <TAG_KEY>:<TAG_VALUE>
api_key: "key"
tags:
  - env:staging
  - team:infra
`
	writeInitialDatadogConfig(t, tempDir, existing)

	cfg := Config{}
	cfg.DatadogYAML.APIKey = "key"
	cfg.DatadogYAML.Tags = []string{"env:prod", "team:core"}

	err := WriteConfigs(cfg, tempDir)
	assert.NoError(t, err)

	datadog := readDatadogYAML(t, tempDir)
	assert.Equal(t, map[string]interface{}{
		"api_key": "key",
		"tags":    []interface{}{"env:prod", "team:core"},
	}, datadog)
}

func TestWriteConfigWithEOLAtEnd(t *testing.T) {
	tempDir := t.TempDir()
	// Initial content with trailing EOL
	initial := "---\napi_key: \"key\"\nexisting_setting: value\n"
	writeInitialDatadogConfig(t, tempDir, initial)

	cfg := Config{}
	cfg.DatadogYAML.APIKey = "key"
	cfg.DatadogYAML.LogsEnabled = BoolToPtr(true)

	err := WriteConfigs(cfg, tempDir)
	assert.NoError(t, err)

	datadogPath := filepath.Join(tempDir, datadogConfFile)
	content, err := os.ReadFile(datadogPath)
	assert.NoError(t, err)
	// Output should end with newline
	assert.Greater(t, len(content), 0)
	assert.Equal(t, byte('\n'), content[len(content)-1])

	datadog := readDatadogYAML(t, tempDir)
	assert.Equal(t, map[string]interface{}{
		"api_key":          "key",
		"existing_setting": "value",
		"logs_enabled":     true,
	}, datadog)
}

func TestWriteConfigWithoutEOLAtEnd(t *testing.T) {
	tempDir := t.TempDir()
	// Initial content without trailing EOL
	initial := "---\napi_key: \"key\"\nexisting_setting: value_no_eol"
	writeInitialDatadogConfig(t, tempDir, initial)

	cfg := Config{}
	cfg.DatadogYAML.APIKey = "key"
	cfg.DatadogYAML.DDURL = "https://custom.datadoghq.com"

	err := WriteConfigs(cfg, tempDir)
	assert.NoError(t, err)

	datadogPath := filepath.Join(tempDir, datadogConfFile)
	content, err := os.ReadFile(datadogPath)
	assert.NoError(t, err)
	// Output should end with newline even if input lacked it
	assert.Greater(t, len(content), 0)
	assert.Equal(t, byte('\n'), content[len(content)-1])

	datadog := readDatadogYAML(t, tempDir)
	assert.Equal(t, map[string]interface{}{
		"api_key":          "key",
		"existing_setting": "value_no_eol",
		"dd_url":           "https://custom.datadoghq.com",
	}, datadog)
}

func TestInfrastructureModeConfig(t *testing.T) {
	tempDir := t.TempDir()

	cfg := Config{}
	cfg.DatadogYAML.APIKey = "test_key"
	cfg.DatadogYAML.InfrastructureMode = "basic"

	err := WriteConfigs(cfg, tempDir)
	assert.NoError(t, err)

	datadog := readDatadogYAML(t, tempDir)
	assert.Equal(t, map[string]interface{}{
		"api_key":             "test_key",
		"infrastructure_mode": "basic",
	}, datadog)
}

func TestPrivateActionRunnerConfig(t *testing.T) {
	tempDir := t.TempDir()

	cfg := Config{}
	cfg.DatadogYAML.APIKey = "test_key"
	cfg.DatadogYAML.AppKey = "test_app_key"
	cfg.DatadogYAML.PrivateActionRunner.Enabled = BoolToPtr(true)
	cfg.DatadogYAML.PrivateActionRunner.SelfEnroll = BoolToPtr(true)
	cfg.DatadogYAML.PrivateActionRunner.SplitEnabled = BoolToPtr(true)
	cfg.DatadogYAML.PrivateActionRunner.ActionsAllowlist = []string{
		"com.datadoghq.script.runPredefinedScript",
		"com.datadoghq.script.testConnection",
	}

	err := WriteConfigs(cfg, tempDir)
	assert.NoError(t, err)

	datadog := readDatadogYAML(t, tempDir)
	assert.Equal(t, map[string]interface{}{
		"api_key": "test_key",
		"app_key": "test_app_key",
		"private_action_runner": map[string]interface{}{
			"enabled":       true,
			"self_enroll":   true,
			"split_enabled": true,
			"actions_allowlist": []interface{}{
				"com.datadoghq.script.runPredefinedScript",
				"com.datadoghq.script.testConnection",
			},
		},
	}, datadog)
}

func TestPrivateActionRunnerSplitModeDisabled(t *testing.T) {
	tempDir := t.TempDir()

	cfg := Config{}
	cfg.DatadogYAML.PrivateActionRunner.Enabled = BoolToPtr(true)
	cfg.DatadogYAML.PrivateActionRunner.SplitEnabled = BoolToPtr(false)

	err := WriteConfigs(cfg, tempDir)
	require.NoError(t, err)

	datadog := readDatadogYAML(t, tempDir)
	assert.Equal(t, map[string]interface{}{
		"private_action_runner": map[string]interface{}{
			"enabled":       true,
			"split_enabled": false,
		},
	}, datadog)
}

func TestPrivateActionRunnerConfigDisabled(t *testing.T) {
	tempDir := t.TempDir()

	cfg := Config{}
	cfg.DatadogYAML.APIKey = "test_key"

	err := WriteConfigs(cfg, tempDir)
	assert.NoError(t, err)

	datadog := readDatadogYAML(t, tempDir)
	assert.Equal(t, map[string]interface{}{
		"api_key": "test_key",
	}, datadog)
}

func TestPrivateActionRunnerConfigMerge(t *testing.T) {
	tempDir := t.TempDir()
	existing := `---
api_key: "key"
app_key: "old_app_key"
`
	writeInitialDatadogConfig(t, tempDir, existing)

	cfg := Config{}
	cfg.DatadogYAML.APIKey = "key"
	cfg.DatadogYAML.AppKey = "new_app_key"
	cfg.DatadogYAML.PrivateActionRunner.Enabled = BoolToPtr(true)
	cfg.DatadogYAML.PrivateActionRunner.SelfEnroll = BoolToPtr(true)

	err := WriteConfigs(cfg, tempDir)
	assert.NoError(t, err)

	datadog := readDatadogYAML(t, tempDir)
	assert.Equal(t, map[string]interface{}{
		"api_key": "key",
		"app_key": "new_app_key",
		"private_action_runner": map[string]interface{}{
			"enabled":     true,
			"self_enroll": true,
		},
	}, datadog)
}

func TestInfrastructureModeMerge(t *testing.T) {
	tempDir := t.TempDir()
	existing := `---
api_key: "key"
infrastructure_mode: "full"
`
	writeInitialDatadogConfig(t, tempDir, existing)

	cfg := Config{}
	cfg.DatadogYAML.APIKey = "key"
	cfg.DatadogYAML.InfrastructureMode = "end_user_device"

	err := WriteConfigs(cfg, tempDir)
	assert.NoError(t, err)

	datadog := readDatadogYAML(t, tempDir)
	assert.Equal(t, map[string]interface{}{
		"api_key":             "key",
		"infrastructure_mode": "end_user_device",
	}, datadog)
}

func TestProcessConfigMarshal(t *testing.T) {
	// With each toggle set, the nested process_config keys are emitted with the
	// expected boolean values.
	cfg := DatadogConfig{
		ProcessConfig: DatadogConfigProcessConfig{
			ProcessCollection:   DatadogConfigProcessCollection{Enabled: BoolToPtr(true)},
			ContainerCollection: DatadogConfigProcessContainer{Enabled: BoolToPtr(false)},
			ProcessDiscovery:    DatadogConfigProcessDiscovery{Enabled: BoolToPtr(true)},
		},
	}
	out, err := yaml.Marshal(cfg)
	require.NoError(t, err)
	var got map[string]interface{}
	require.NoError(t, yaml.Unmarshal(out, &got))
	assert.Equal(t, map[string]interface{}{
		"process_config": map[string]interface{}{
			"process_collection":   map[string]interface{}{"enabled": true},
			"container_collection": map[string]interface{}{"enabled": false},
			"process_discovery":    map[string]interface{}{"enabled": true},
		},
	}, got)

	// A single toggle set emits only that nested key, leaving the others omitted.
	single := DatadogConfig{
		ProcessConfig: DatadogConfigProcessConfig{
			ProcessCollection: DatadogConfigProcessCollection{Enabled: BoolToPtr(true)},
		},
	}
	out, err = yaml.Marshal(single)
	require.NoError(t, err)
	got = nil
	require.NoError(t, yaml.Unmarshal(out, &got))
	assert.Equal(t, map[string]interface{}{
		"process_config": map[string]interface{}{
			"process_collection": map[string]interface{}{"enabled": true},
		},
	}, got)

	// An empty DatadogConfig must not emit a process_config block (omitempty on
	// the value sub-structs keeps unset toggles out of the written file).
	out, err = yaml.Marshal(DatadogConfig{})
	require.NoError(t, err)
	got = nil
	require.NoError(t, yaml.Unmarshal(out, &got))
	assert.Empty(t, got)
}

func TestMergeNetworkConfig(t *testing.T) {
	tempDir := t.TempDir()
	oldConfig := `---
network_config:
  dns_monitoring_ports:
    - 53
`
	err := os.WriteFile(filepath.Join(tempDir, "system-probe.yaml"), []byte(oldConfig), 0644)
	require.NoError(t, err)
	config := Config{}
	config.DatadogYAML.APIKey = "0987654321" // Required field
	config.SystemProbeYAML = &SystemProbeConfig{}
	config.SystemProbeYAML.NetworkConfig.Enabled = BoolToPtr(true)

	err = WriteConfigs(config, tempDir)
	require.NoError(t, err)

	data, err := os.ReadFile(filepath.Join(tempDir, "system-probe.yaml"))
	require.NoError(t, err)
	var systemProbe map[string]interface{}
	require.NoError(t, yaml.Unmarshal(data, &systemProbe))
	assert.Equal(t, map[string]interface{}{
		"network_config": map[string]interface{}{
			"dns_monitoring_ports": []interface{}{53}, // pre-existing key preserved
			"enabled":              true,              // newly added
		},
	}, systemProbe)
}

func TestAPMTraceWriterConfig(t *testing.T) {
	tempDir := t.TempDir()
	writeInitialDatadogConfig(t, tempDir, `apm_config:
  enabled: true
`)

	cfg := Config{}
	cfg.DatadogYAML.APMConfig.TraceWriter = &TraceWriterConfig{FlushPeriodSeconds: 1}
	require.NoError(t, WriteConfigs(cfg, tempDir))

	// The trace writer setting is merged into the existing apm_config section
	assert.Equal(t, map[string]interface{}{
		"apm_config": map[string]interface{}{
			"enabled":      true,
			"trace_writer": map[string]interface{}{"flush_period_seconds": 1},
		},
	}, readDatadogYAML(t, tempDir))

	// Without a trace writer config, no apm_config.trace_writer key is written
	out, err := yaml.Marshal(DatadogConfig{APMConfig: DatadogAPMConfig{ObfuscationConfig: &ObfuscationConfig{}}})
	require.NoError(t, err)
	assert.NotContains(t, string(out), "trace_writer")
}
