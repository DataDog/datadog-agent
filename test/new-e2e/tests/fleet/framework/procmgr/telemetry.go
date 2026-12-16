// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package procmgr contains dd-procmgrd assertions shared by the fleet and installer e2e tests.
package procmgr

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/components"
)

// procmgr COAT telemetry gauge names, reported via `datadog-agent diagnose show-metadata agent-full-telemetry`.
const (
	metricProcmgrDaemonReachable        = "runtime__procmgr_daemon_reachable"
	metricProcmgrDaemonReady            = "runtime__procmgr_daemon_ready"
	metricProcmgrDaemonServiceState     = "runtime__procmgr_daemon_service_state"
	metricProcmgrProcessRunning         = "runtime__procmgr_process_running"
	metricProcmgrProcessState           = "runtime__procmgr_process_state"
	metricAgentServiceInstalled         = "runtime__agent_service_installed"
	metricAgentServiceProcmgrConfigured = "runtime__agent_service_procmgr_configured"
	metricAgentServiceManagementMode    = "runtime__agent_service_management_mode"
	metricAgentServiceRunning           = "runtime__agent_service_running"
	procmgrManagementModeProcmgr        = "procmgr"
	procmgrProcessStateRunning          = "running"
)

// AssertTelemetry verifies the agent's COAT gauges report serviceID/processName as managed
// by dd-procmgrd. Linux only. Call AssertProcessRunning first so procmgr is reachable and the
// process is running.
func AssertTelemetry(t *testing.T, remoteHost *components.RemoteHost, serviceID, processName string) {
	t.Helper()

	// The procmgr reporter refreshes every 5 minutes; poll until gauges reflect the state already
	// confirmed by AssertProcessRunning.
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		out, err := remoteHost.Execute("sudo datadog-agent diagnose show-metadata agent-full-telemetry")
		require.NoError(c, err)

		assertTelemetryGaugeTrue(c, out, metricProcmgrDaemonReachable, nil)
		assertTelemetryGaugeTrue(c, out, metricProcmgrDaemonReady, nil)
		// Reachable and ready come from the gRPC socket. This one comes from the systemd unit, so
		// it stays reported when the daemon stops answering.
		assertTelemetryGaugeTrue(c, out, metricProcmgrDaemonServiceState, map[string]string{
			"state": procmgrProcessStateRunning,
		})
		assertTelemetryGaugeTrue(c, out, metricProcmgrProcessRunning, map[string]string{
			"process": processName,
		})
		assertTelemetryGaugeTrue(c, out, metricProcmgrProcessState, map[string]string{
			"process": processName,
			"state":   procmgrProcessStateRunning,
		})
		assertTelemetryGaugeTrue(c, out, metricAgentServiceInstalled, map[string]string{
			"service": serviceID,
		})
		assertTelemetryGaugeTrue(c, out, metricAgentServiceProcmgrConfigured, map[string]string{
			"service": serviceID,
		})
		assertTelemetryGaugeTrue(c, out, metricAgentServiceManagementMode, map[string]string{
			"service": serviceID,
			"mode":    procmgrManagementModeProcmgr,
		})
		assertTelemetryGaugeTrue(c, out, metricAgentServiceRunning, map[string]string{
			"service":    serviceID,
			"supervisor": procmgrManagementModeProcmgr,
		})
	}, 7*time.Minute, 10*time.Second, "procmgr telemetry gauges should be emitted")
}

func assertTelemetryGaugeTrue(c *assert.CollectT, output, metric string, labels map[string]string) {
	c.Helper()

	for _, line := range strings.Split(output, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if !strings.HasPrefix(trimmed, metric) {
			continue
		}

		fields := strings.Fields(trimmed)
		if len(fields) < 2 {
			continue
		}
		value := fields[len(fields)-1]
		if value != "1" && value != "1.0" {
			continue
		}

		missingLabel := false
		for key, val := range labels {
			if !strings.Contains(trimmed, key+`="`+val+`"`) {
				missingLabel = true
				break
			}
		}
		if missingLabel {
			continue
		}

		return
	}

	if len(labels) == 0 {
		assert.Failf(c, "telemetry gauge not found", "expected %s with value 1", metric)
		return
	}
	assert.Failf(c, "telemetry gauge not found", "expected %s with labels %v and value 1", metric, labels)
}
