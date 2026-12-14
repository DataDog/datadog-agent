// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build netbsd || openbsd || solaris || dragonfly || linux || aix

package defaultpaths

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestCommonRootOrPath(t *testing.T) {
	root := "/opt/datadog-agent"

	tests := []struct {
		name     string
		path     string
		expected string
	}{
		{
			name:     "empty root returns original path",
			path:     "/var/log/datadog/agent.log",
			expected: "/var/log/datadog/agent.log",
		},
		{
			name:     "log path is transformed",
			path:     "/var/log/datadog/agent.log",
			expected: "/opt/datadog-agent/logs/agent.log",
		},
		{
			name:     "log subdirectory path is transformed",
			path:     "/var/log/datadog/checks/mycheck.log",
			expected: "/opt/datadog-agent/logs/checks/mycheck.log",
		},
		{
			name:     "etc path is transformed",
			path:     "/etc/datadog-agent/datadog.yaml",
			expected: "/opt/datadog-agent/etc/datadog.yaml",
		},
		{
			name:     "etc conf.d path is transformed",
			path:     "/etc/datadog-agent/conf.d/cpu.d/conf.yaml",
			expected: "/opt/datadog-agent/etc/conf.d/cpu.d/conf.yaml",
		},
		{
			name:     "run path is transformed",
			path:     "/var/run/datadog/dsd.socket",
			expected: "/opt/datadog-agent/run/dsd.socket",
		},
		{
			name:     "dogstatsd protocol log file is transformed",
			path:     defaultDogstatsDProtocolLogFile,
			expected: "/opt/datadog-agent/logs/dogstatsd_info/dogstatsd-stats.log",
		},
		{
			name:     "defaultPyChecksPath is transformed",
			path:     defaultPyChecksPath,
			expected: "/opt/datadog-agent/checks.d",
		},
		{
			name:     "runPath is transformed",
			path:     "/var/run/datadog",
			expected: "/opt/datadog-agent/run",
		},
		{
			name:     "/run/datadog path is transformed",
			path:     "/run/datadog/rshell-privileged.sock",
			expected: "/opt/datadog-agent/run/rshell-privileged.sock",
		},
		{
			name:     "/run/datadog is transformed",
			path:     "/run/datadog",
			expected: "/opt/datadog-agent/run",
		},
		{
			name:     "other /run paths are not transformed",
			path:     "/run/datadog-procmgrd/dd-procmgrd.sock",
			expected: "/run/datadog-procmgrd/dd-procmgrd.sock",
		},
	}

	// Test with empty root - should return original path
	t.Run(tests[0].name, func(t *testing.T) {
		result := commonRootOrPath("", tests[0].path)
		assert.Equal(t, tests[0].expected, result)
	})

	// Test remaining cases with root set
	for _, tt := range tests[1:] {
		t.Run(tt.name, func(t *testing.T) {
			result := commonRootOrPath(root, tt.path)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestGettersWithCommonRoot(t *testing.T) {
	// Save original and restore after test
	originalRoot := commonRoot
	defer func() { commonRoot = originalRoot }()

	// Test without common root set
	t.Run("without common root", func(t *testing.T) {
		assert.Equal(t, "/etc/datadog-agent", GetDefaultConfPath())
		assert.Equal(t, "/var/log/datadog/agent.log", GetDefaultLogFile())
		assert.Equal(t, "/var/log/datadog/dogstatsd_info/dogstatsd-stats.log", GetDefaultDogstatsDProtocolLogFile())
		assert.Equal(t, "/opt/datadog-agent/checks.d", GetDefaultPyChecksPath())
		assert.Equal(t, "/opt/datadog-agent/run", GetDefaultRunPath())
		assert.Equal(t, "/run/datadog/rshell-privileged.sock", GetDefaultRShellPrivilegedSocket())
		assert.Equal(t, "/var/run/datadog/anomaly_detection", GetDefaultAnomalyDetectionRecordingDir())
		assert.False(t, CommonRootEnabled())
	})

	// Test with empty common root, will default to defaultCommonRoot
	t.Run("with default common root", func(t *testing.T) {
		t.Setenv("DD_COMMON_ROOT", "")
		setCommonRootFromEnv()
		assert.Equal(t, "/opt/datadog-agent/etc", GetDefaultConfPath())
		assert.Equal(t, "/opt/datadog-agent/logs/agent.log", GetDefaultLogFile())
		assert.Equal(t, "/opt/datadog-agent/logs/cluster-agent.log", GetDefaultDCALogFile())
		assert.Equal(t, "/opt/datadog-agent/logs/jmxfetch.log", GetDefaultJmxLogFile())
		// Note: filepath.Join strips trailing slashes when common root is applied
		assert.Equal(t, "/opt/datadog-agent/logs/checks", GetDefaultCheckFlareDirectory())
		assert.Equal(t, "/opt/datadog-agent/logs/jmxinfo", GetDefaultJMXFlareDirectory())
		assert.Equal(t, "/opt/datadog-agent/logs/dogstatsd_info/dogstatsd-stats.log", GetDefaultDogstatsDProtocolLogFile())
		assert.Equal(t, "/opt/datadog-agent/logs/streamlogs_info/streamlogs.log", GetDefaultStreamlogsLogFile())
		// pyChecksPath is under /opt/datadog-agent, so transformation applies
		assert.Equal(t, "/opt/datadog-agent/checks.d", GetDefaultPyChecksPath())
		// runPath transforms from /var/run/datadog to {root}/run
		assert.Equal(t, "/opt/datadog-agent/run", GetDefaultRunPath())
	})

	// Test with common root set
	t.Run("with common root", func(t *testing.T) {
		t.Setenv("DD_COMMON_ROOT", "/opt/datadog-agent")
		setCommonRootFromEnv()
		assert.Equal(t, "/opt/datadog-agent/etc", GetDefaultConfPath())
		assert.Equal(t, "/opt/datadog-agent/logs/agent.log", GetDefaultLogFile())
		assert.Equal(t, "/opt/datadog-agent/logs/cluster-agent.log", GetDefaultDCALogFile())
		assert.Equal(t, "/opt/datadog-agent/logs/jmxfetch.log", GetDefaultJmxLogFile())
		// Note: filepath.Join strips trailing slashes when common root is applied
		assert.Equal(t, "/opt/datadog-agent/logs/checks", GetDefaultCheckFlareDirectory())
		assert.Equal(t, "/opt/datadog-agent/logs/jmxinfo", GetDefaultJMXFlareDirectory())
		assert.Equal(t, "/opt/datadog-agent/logs/dogstatsd_info/dogstatsd-stats.log", GetDefaultDogstatsDProtocolLogFile())
		assert.Equal(t, "/opt/datadog-agent/logs/streamlogs_info/streamlogs.log", GetDefaultStreamlogsLogFile())
		// pyChecksPath is under /opt/datadog-agent, so transformation applies
		assert.Equal(t, "/opt/datadog-agent/checks.d", GetDefaultPyChecksPath())
		// runPath transforms from /var/run/datadog to {root}/run
		assert.Equal(t, "/opt/datadog-agent/run", GetDefaultRunPath())
	})

	// Test with custom common root
	t.Run("with custom common root", func(t *testing.T) {
		t.Setenv("DD_COMMON_ROOT", "/custom/path")
		setCommonRootFromEnv()
		assert.Equal(t, "/custom/path/etc", GetDefaultConfPath())
		assert.Equal(t, "/custom/path/logs/agent.log", GetDefaultLogFile())
		// pyChecksPath /opt/datadog-agent/checks.d transforms to {root}/checks.d
		assert.Equal(t, "/custom/path/checks.d", GetDefaultPyChecksPath())
		// runPath /var/run/datadog transforms to {root}/run
		assert.Equal(t, "/custom/path/run", GetDefaultRunPath())
		assert.Equal(t, "/custom/path/run/rshell-privileged.sock", GetDefaultRShellPrivilegedSocket())
		assert.Equal(t, "/custom/path/run/anomaly_detection", GetDefaultAnomalyDetectionRecordingDir())
		assert.True(t, CommonRootEnabled())
	})
}
