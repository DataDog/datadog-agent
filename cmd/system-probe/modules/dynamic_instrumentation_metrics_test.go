// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package modules

import (
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	coreconfig "github.com/DataDog/datadog-agent/comp/core/config"
)

func TestMetricProbeClientDestinationAndIdentity(t *testing.T) {
	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	require.NoError(t, err)
	defer conn.Close()
	t.Setenv("STATSD_URL", conn.LocalAddr().String())
	t.Setenv("DD_ENV", "agent-env")
	t.Setenv("DD_SERVICE", "agent-service")
	t.Setenv("DD_VERSION", "agent-version")
	t.Setenv("DD_ENTITY_ID", "agent-pod")
	client, err := newMetricProbeStatsdClient(coreconfig.NewMockWithOverrides(t, map[string]interface{}{
		"dogstatsd_port": 1, // STATSD_URL must take precedence over the configured port.
	}))
	require.NoError(t, err)
	defer client.Close()
	require.NoError(t, client.Count("dynamic.instrumentation.metric.probe.calls", 7, []string{"service:target", "debugger.probeid:test"}, 1))
	require.NoError(t, client.Flush())
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	packet := make([]byte, 8192)
	n, _, err := conn.ReadFrom(packet)
	require.NoError(t, err)
	got := string(packet[:n])
	require.Contains(t, got, "dynamic.instrumentation.metric.probe.calls:7|c")
	require.Contains(t, got, "service:target")
	require.Contains(t, got, "debugger.probeid:test")
	require.NotContains(t, got, "agent-env")
	require.NotContains(t, got, "agent-service")
	require.NotContains(t, got, "agent-version")
	require.NotContains(t, got, "agent-pod")
	require.NotContains(t, got, "|c:")
}
