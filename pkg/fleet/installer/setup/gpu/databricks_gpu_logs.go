// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package gpu

import (
	"os"

	"github.com/DataDog/datadog-agent/pkg/fleet/installer/setup/common"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/setup/config"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// Copied from the djm package, keep them identical.
var (
	driverLogs = []config.IntegrationConfigLogs{
		{
			Type:                   "file",
			Path:                   "/databricks/driver/logs/*.log",
			Source:                 "driver_logs",
			Service:                "databricks",
			AutoMultiLineDetection: config.BoolToPtr(true),
		},
		{
			Type:                   "file",
			Path:                   "/databricks/driver/logs/stderr",
			Source:                 "driver_stderr",
			Service:                "databricks",
			AutoMultiLineDetection: config.BoolToPtr(true),
		},
		{
			Type:    "file",
			Path:    "/databricks/driver/logs/stdout",
			Source:  "driver_stdout",
			Service: "databricks",
			LogProcessingRules: []config.LogProcessingRule{
				{Type: "multi_line", Name: "logger_multiline", Pattern: "(^\\+[-+]+\\n(\\|.*\\n)+\\+[-+]+$)|^(ERROR|INFO|DEBUG|WARN|CRITICAL|NOTSET|Traceback)"},
			},
			AutoMultiLineDetection: config.BoolToPtr(true),
		},
	}
	driverLogsStandardAccessMode = []config.IntegrationConfigLogs{
		{
			Type:                   "file",
			Path:                   "/var/log/databricks_privileged/*.log",
			Source:                 "driver_logs",
			Service:                "databricks",
			AutoMultiLineDetection: config.BoolToPtr(true),
		},
		{
			Type:                   "file",
			Path:                   "/var/log/databricks_privileged/stderr",
			Source:                 "driver_stderr",
			Service:                "databricks",
			AutoMultiLineDetection: config.BoolToPtr(true),
		},
		{
			Type:    "file",
			Path:    "/var/log/databricks_privileged/stdout",
			Source:  "driver_stdout",
			Service: "databricks",
			LogProcessingRules: []config.LogProcessingRule{
				{Type: "multi_line", Name: "logger_multiline", Pattern: "(^\\+[-+]+\\n(\\|.*\\n)+\\+[-+]+$)|^(ERROR|INFO|DEBUG|WARN|CRITICAL|NOTSET|Traceback)"},
			},
			AutoMultiLineDetection: config.BoolToPtr(true),
		},
	}
	workerLogs = []config.IntegrationConfigLogs{
		{
			Type:                   "file",
			Path:                   "/databricks/spark/work/*/*/stderr",
			Source:                 "worker_stderr",
			Service:                "databricks",
			AutoMultiLineDetection: config.BoolToPtr(true),
		},
		{
			Type:                   "file",
			Path:                   "/databricks/spark/work/*/*/stdout",
			Source:                 "worker_stdout",
			Service:                "databricks",
			AutoMultiLineDetection: config.BoolToPtr(true),
		},
	}
	workerLogsStandardAccessMode = []config.IntegrationConfigLogs{
		{
			Type:                   "file",
			Path:                   "/var/log/databricks_privileged/*/*/stderr",
			Source:                 "worker_stderr",
			Service:                "databricks",
			AutoMultiLineDetection: config.BoolToPtr(true),
		},
		{
			Type:                   "file",
			Path:                   "/var/log/databricks_privileged/*/*/stdout",
			Source:                 "worker_stdout",
			Service:                "databricks",
			AutoMultiLineDetection: config.BoolToPtr(true),
		},
	}
)

// setupDatabricksLogs sets up the Spark driver and worker logs like the djm package.
func setupDatabricksLogs(s *common.Setup) {
	var sparkIntegration config.IntegrationConfig
	if os.Getenv("DB_IS_DRIVER") == "TRUE" {
		if os.Getenv("DRIVER_LOGS_ENABLED") == "true" {
			s.Config.DatadogYAML.LogsEnabled = config.BoolToPtr(true)
			if os.Getenv("STANDARD_ACCESS_MODE") == "false" {
				sparkIntegration.Logs = driverLogs
				s.Span.SetTag("host_tag_set.driver_logs_enabled", "true")
			} else {
				setupPrivilegedLogs(s, "driver")
				sparkIntegration.Logs = driverLogsStandardAccessMode
				s.Span.SetTag("host_tag_set.driver_logs_enabled_standard_am", "true")
			}
		}
	} else if os.Getenv("WORKER_LOGS_ENABLED") == "true" {
		s.Config.DatadogYAML.LogsEnabled = config.BoolToPtr(true)
		if os.Getenv("STANDARD_ACCESS_MODE") == "false" {
			sparkIntegration.Logs = workerLogs
			s.Span.SetTag("host_tag_set.worker_logs_enabled", "true")
		} else {
			setupPrivilegedLogs(s, "worker")
			sparkIntegration.Logs = workerLogsStandardAccessMode
			s.Span.SetTag("host_tag_set.worker_logs_enabled_standard_am", "true")
		}
	}
	if sparkIntegration.Logs != nil {
		s.Config.IntegrationConfigs["spark.d/databricks.yaml"] = sparkIntegration
	}
}

func setupPrivilegedLogs(s *common.Setup, sparkNode string) {
	s.Out.WriteString("Setting up privileged logs with system probe for standard access mode\n")
	s.Span.SetTag("host_tag_set.privileged_logs_enabled", "true")

	var originalLogPath string
	if sparkNode == "driver" {
		originalLogPath = "/databricks/driver/logs"
	} else if sparkNode == "worker" {
		originalLogPath = "/databricks/spark/work"
	}
	if s.Config.SystemProbeYAML == nil {
		s.Config.SystemProbeYAML = &config.SystemProbeConfig{}
	}
	s.Config.SystemProbeYAML.PrivilegedLogsConfig.Enabled = config.BoolToPtr(true)

	if err := os.MkdirAll("/var/log/databricks_privileged", 0755); err != nil {
		log.Warnf("Failed to create /var/log/databricks_privileged directory: %v", err)
		return
	}
	if err := os.MkdirAll(originalLogPath, 0755); err != nil {
		log.Warnf("Failed to create %s directory: %v", originalLogPath, err)
		return
	}
	_, err := common.ExecuteCommandWithTimeout(s, "mount", "--bind", originalLogPath, "/var/log/databricks_privileged")
	if err != nil {
		log.Warnf("Failed to mount driver logs: %v", err)
	}
}
