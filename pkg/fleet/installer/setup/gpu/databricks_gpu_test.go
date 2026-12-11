// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package gpu

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/fleet/installer/env"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/setup/common"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/setup/config"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/telemetry"
)

func TestCTracerVersion(t *testing.T) {
	tests := []struct {
		name     string
		env      string
		expected string
	}{
		{name: "unset uses latest major", env: "", expected: "0"},
		{name: "full version gets revision", env: "0.40.0", expected: "0.40.0-1"},
		{name: "version with revision kept", env: "0.40.0-1", expected: "0.40.0-1"},
		{name: "minor tag kept", env: "0.40", expected: "0.40"},
		{name: "major tag kept", env: "1", expected: "1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(envCTracerVersion, tt.env)
			assert.Equal(t, tt.expected, cTracerVersion())
		})
	}
}

func TestSetupGPUCheck(t *testing.T) {
	span, _ := telemetry.StartSpanFromContext(context.Background(), "test")
	s := &common.Setup{Span: span, Out: &common.Output{}}

	setupGPUCheck(s)

	assert.Equal(t, config.BoolToPtr(true), s.Config.DatadogYAML.GPUCheck.Enabled)
	assert.True(t, s.DelayedAgentRestartConfig.Scheduled)
	assert.Equal(t, gpuRestartDelay, s.DelayedAgentRestartConfig.Delay)
	assert.Equal(t, gpuRestartLogFile, s.DelayedAgentRestartConfig.LogFile)
}

func TestAgentVersion(t *testing.T) {
	tests := []struct {
		name     string
		env      *env.Env
		expected string
	}{
		{name: "no env uses latest Agent 7", env: nil, expected: "7"},
		{name: "unset uses latest Agent 7", env: &env.Env{}, expected: "7"},
		{name: "minor version pin", env: &env.Env{AgentMinorVersion: "86.0"}, expected: "7.86.0-1"},
		{name: "minor version with revision", env: &env.Env{AgentMinorVersion: "86.0-1"}, expected: "7.86.0-1"},
		{name: "major and minor", env: &env.Env{AgentMajorVersion: "7", AgentMinorVersion: "86"}, expected: "7.86"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, agentVersion(&common.Setup{Env: tt.env}))
		})
	}
}

func TestSetupDatabricksHostTags(t *testing.T) {
	tests := []struct {
		name          string
		env           map[string]string
		wantTags      []string
		wantExtraTags []string
	}{
		{
			name: "driver with all variables",
			env: map[string]string{
				"DB_IS_DRIVER":               "TRUE",
				"DB_CLUSTER_ID":              "cluster123",
				"DB_CLUSTER_NAME":            "my [gpu] cluster",
				"DATABRICKS_WORKSPACE":       "example_workspace",
				"WORKSPACE_URL":              "https://dbc-1234.cloud.databricks.com/",
				"DB_INSTANCE_TYPE":           "g5.xlarge",
				"DB_IS_JOB_CLUSTER":          "TRUE",
				"DATABRICKS_RUNTIME_VERSION": "15.4",
				"DD_TAGS":                    "team:gpu,env:prod",
				"DD_EXTRA_TAGS":              "foo:bar baz:qux",
			},
			wantTags: []string{
				"databricks_cluster_id:cluster123",
				"cluster_id:cluster123",
				"databricks_cluster_name:my_gpu_cluster",
				"cluster_name:my_gpu_cluster",
				"databricks_workspace:example_workspace",
				"workspace_url:https://dbc-1234.cloud.databricks.com/",
				"databricks_instance_type:g5.xlarge",
				"databricks_is_job_cluster:TRUE",
				"databricks_runtime:15.4",
				"spark_node:driver",
				"team:gpu",
				"env:prod",
			},
			wantExtraTags: []string{"foo:bar", "baz:qux"},
		},
		{
			name:     "worker without variables",
			env:      map[string]string{},
			wantTags: []string{"spark_node:worker"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, k := range []string{"DB_IS_DRIVER", "DB_CLUSTER_ID", "DB_CLUSTER_NAME", "DATABRICKS_WORKSPACE", "WORKSPACE_URL", "DB_INSTANCE_TYPE", "DB_IS_JOB_CLUSTER", "DATABRICKS_RUNTIME_VERSION", "DD_TAGS", "DD_EXTRA_TAGS"} {
				t.Setenv(k, "")
				require.NoError(t, os.Unsetenv(k))
			}
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			s := &common.Setup{}

			setupDatabricksHostTags(s)

			assert.Equal(t, tt.wantTags, s.Config.DatadogYAML.Tags)
			assert.Equal(t, tt.wantExtraTags, s.Config.DatadogYAML.ExtraTags)
		})
	}
}

func TestSetupTracerEnv(t *testing.T) {
	newSetup := func() *common.Setup {
		span, _ := telemetry.StartSpanFromContext(context.Background(), "test")
		return &common.Setup{Span: span, Out: &common.Output{}}
	}

	t.Run("writes the tracer env and keeps existing lines", func(t *testing.T) {
		t.Setenv("DD_SERVICE", "")
		t.Setenv("DD_ENV", "")
		t.Setenv("DD_TRACE_LOG_FILE", "")
		t.Setenv("DD_TRACE_LOG_LEVEL", "")
		path := filepath.Join(t.TempDir(), "spark-env.sh")
		require.NoError(t, os.WriteFile(path, []byte("export FOO=bar"), 0644))

		require.NoError(t, setupTracerEnv(newSetup(), path))

		content, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, "export FOO=bar\n"+
			sparkEnvBlockStart+"\n"+
			"export DD_INJECT_NATIVE='always'\n"+
			"export DD_GPU_ENABLED='true'\n"+
			sparkEnvBlockEnd+"\n", string(content))
	})

	t.Run("passes DD_SERVICE, DD_ENV and the log settings through", func(t *testing.T) {
		t.Setenv("DD_SERVICE", "it's-a-service")
		t.Setenv("DD_ENV", "prod")
		t.Setenv("DD_TRACE_LOG_FILE", "stderr")
		t.Setenv("DD_TRACE_LOG_LEVEL", "debug")
		path := filepath.Join(t.TempDir(), "spark-env.sh")

		require.NoError(t, setupTracerEnv(newSetup(), path))

		content, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Contains(t, string(content), `export DD_SERVICE='it'\''s-a-service'`+"\n")
		assert.Contains(t, string(content), "export DD_ENV='prod'\n")
		assert.Contains(t, string(content), "export DD_TRACE_LOG_FILE='stderr'\n")
		assert.Contains(t, string(content), "export DD_TRACE_LOG_LEVEL='debug'\n")
	})

	t.Run("rerun replaces the previous block", func(t *testing.T) {
		t.Setenv("DD_ENV", "")
		path := filepath.Join(t.TempDir(), "spark-env.sh")
		require.NoError(t, os.WriteFile(path, []byte("export FOO=bar\n"), 0644))

		t.Setenv("DD_SERVICE", "first")
		require.NoError(t, setupTracerEnv(newSetup(), path))
		t.Setenv("DD_SERVICE", "second")
		require.NoError(t, setupTracerEnv(newSetup(), path))

		content, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, 1, strings.Count(string(content), sparkEnvBlockStart))
		assert.NotContains(t, string(content), "first")
		assert.Contains(t, string(content), "export DD_SERVICE='second'\n")
		assert.True(t, strings.HasPrefix(string(content), "export FOO=bar\n"+sparkEnvBlockStart))
	})

	t.Run("skips when the Spark conf directory is missing", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "missing", "spark-env.sh")

		require.NoError(t, setupTracerEnv(newSetup(), path))

		_, err := os.Stat(path)
		assert.True(t, os.IsNotExist(err))
	})
}

func TestSetupTracerConfig(t *testing.T) {
	newSetup := func() *common.Setup {
		span, _ := telemetry.StartSpanFromContext(context.Background(), "test")
		return &common.Setup{Span: span, Out: &common.Output{}}
	}

	t.Run("default", func(t *testing.T) {
		t.Setenv("DD_SERVICE", "")
		t.Setenv("DD_ENV", "")
		t.Setenv("DD_TRACE_LOG_FILE", "")
		t.Setenv("DD_TRACE_LOG_LEVEL", "")
		s := newSetup()

		setupTracerConfig(s)

		require.NotNil(t, s.Config.ApplicationMonitoringYAML)
		assert.Equal(t, config.APMConfigurationDefault{
			InjectNative: "always",
			GPUEnabled:   config.BoolToPtr(true),
		}, s.Config.ApplicationMonitoringYAML.Default)
	})

	t.Run("passes DD_SERVICE, DD_ENV and the log settings through", func(t *testing.T) {
		t.Setenv("DD_SERVICE", "my-service")
		t.Setenv("DD_ENV", "prod")
		t.Setenv("DD_TRACE_LOG_FILE", "/databricks/driver/logs/dd-trace-c.log")
		t.Setenv("DD_TRACE_LOG_LEVEL", "debug")
		s := newSetup()

		setupTracerConfig(s)

		assert.Equal(t, "my-service", s.Config.ApplicationMonitoringYAML.Default.Service)
		assert.Equal(t, "prod", s.Config.ApplicationMonitoringYAML.Default.Env)
		assert.Equal(t, "/databricks/driver/logs/dd-trace-c.log", s.Config.ApplicationMonitoringYAML.Default.TraceLogFile)
		assert.Equal(t, "debug", s.Config.ApplicationMonitoringYAML.Default.TraceLogLevel)
	})
}

func TestSetupDatabricksEnv(t *testing.T) {
	tests := []struct {
		name       string
		workspace  string
		ddEnv      string
		currentEnv string
		expected   string
	}{
		{name: "defaults to the normalized workspace", workspace: "My Workspace", expected: "my_workspace"},
		{name: "DD_ENV wins", workspace: "My Workspace", ddEnv: "prod", expected: ""},
		{name: "keeps the env of a previous install", workspace: "My Workspace", currentEnv: "staging", expected: ""},
		{name: "no workspace", expected: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("DATABRICKS_WORKSPACE", tt.workspace)
			t.Setenv("DD_ENV", tt.ddEnv)
			dir := t.TempDir()
			if tt.currentEnv != "" {
				require.NoError(t, os.WriteFile(filepath.Join(dir, "datadog.yaml"), []byte("env: "+tt.currentEnv+"\n"), 0640))
			}
			span, _ := telemetry.StartSpanFromContext(context.Background(), "test")
			s := &common.Setup{Span: span, Out: &common.Output{}}

			setupDatabricksEnv(s, dir)

			assert.Equal(t, tt.expected, s.Config.DatadogYAML.Env)
		})
	}
}

func TestNormalizeWorkspaceName(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "lowercase and sanitize spaces",
			input:    "Example Workspace",
			expected: "example_workspace",
		},
		{
			name:     "trim quotes",
			input:    "\"example_workspace\"",
			expected: "example_workspace",
		},
		{
			name:     "dedupe underscores",
			input:    "example___workspace",
			expected: "example_workspace",
		},
		{
			name:     "remove leading and trailing underscores and other special characters except for colons and slash",
			input:    "_!:_/example_workspace!!",
			expected: ":_/example_workspace",
		},
		{
			name:     "remove leading digits",
			input:    "___123_[]workspace123",
			expected: "workspace123",
		},
		{
			name:     "allow  numbers if surrounded by alpha and non-ascii characters",
			input:    "___123_workspàce123workspacé",
			expected: "workspàce123workspacé",
		},
		{
			name:     "truncate to 200 characters",
			input:    strings.Repeat("a", 250),
			expected: strings.Repeat("a", 200),
		},
		{
			name:     "complex real-world case",
			input:    "\"___Example@Workspace#123!!___\"",
			expected: "example_workspace_123",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := normalizeWorkspaceName(tt.input)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestSetupDatabricksLogs(t *testing.T) {
	tests := []struct {
		name     string
		env      map[string]string
		wantLogs []config.IntegrationConfigLogs
	}{
		{name: "driver logs disabled by default", env: map[string]string{"DB_IS_DRIVER": "TRUE"}},
		{name: "worker logs disabled by default", env: map[string]string{}},
		{
			name:     "driver logs without standard access mode",
			env:      map[string]string{"DB_IS_DRIVER": "TRUE", "DRIVER_LOGS_ENABLED": "true", "STANDARD_ACCESS_MODE": "false"},
			wantLogs: driverLogs,
		},
		{
			name:     "worker logs without standard access mode",
			env:      map[string]string{"WORKER_LOGS_ENABLED": "true", "STANDARD_ACCESS_MODE": "false"},
			wantLogs: workerLogs,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, k := range []string{"DB_IS_DRIVER", "DRIVER_LOGS_ENABLED", "WORKER_LOGS_ENABLED", "STANDARD_ACCESS_MODE"} {
				t.Setenv(k, "")
				require.NoError(t, os.Unsetenv(k))
			}
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			span, _ := telemetry.StartSpanFromContext(context.Background(), "test")
			s := &common.Setup{Span: span, Out: &common.Output{}}
			s.Config.IntegrationConfigs = map[string]config.IntegrationConfig{}

			setupDatabricksLogs(s)

			if tt.wantLogs == nil {
				assert.Nil(t, s.Config.DatadogYAML.LogsEnabled)
				assert.NotContains(t, s.Config.IntegrationConfigs, "spark.d/databricks.yaml")
				return
			}
			assert.Equal(t, config.BoolToPtr(true), s.Config.DatadogYAML.LogsEnabled)
			assert.Equal(t, tt.wantLogs, s.Config.IntegrationConfigs["spark.d/databricks.yaml"].Logs)
			assert.Nil(t, s.Config.SystemProbeYAML)
		})
	}
}
