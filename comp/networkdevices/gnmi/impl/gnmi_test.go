// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package gnmiimpl implements the gnmi component interface.
package gnmiimpl

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	compdef "github.com/DataDog/datadog-agent/comp/def"
	gnmidef "github.com/DataDog/datadog-agent/comp/networkdevices/gnmi/def"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/network-devices/gnmi/config"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/network-devices/gnmi/status"
)

func newTestComponent(t *testing.T) (Provides, func()) {
	t.Helper()
	lifecycle := compdef.NewTestLifecycle(t)
	provides := NewComponent(Requires{Lifecycle: lifecycle})
	stop := func() { require.NoError(t, lifecycle.Stop(context.Background())) }
	return provides, stop
}

// testConfig targets a closed local port: the client starts and keeps failing
// to connect, which is enough to exercise registration and failure counters.
func testConfig(port int) gnmidef.DeviceConfig {
	return gnmidef.DeviceConfig{
		ConnectionConfig: gnmidef.ConnectionConfig{Address: "127.0.0.1", Port: port, Username: "user", Password: "pass"},
		ProfileName:      "basic-interfaces",
		Profile:          config.ProfileDefinition{Metrics: []config.MetricConfig{{Path: "/system/state/uptime", Metric: "snmp.sysUpTime"}}},
	}
}

func TestRegisterSameConfigReturnsExistingDevice(t *testing.T) {
	provides, stop := newTestComponent(t)
	defer stop()

	first, err := provides.Comp.Register(testConfig(1))
	require.NoError(t, err)
	second, err := provides.Comp.Register(testConfig(1))
	require.NoError(t, err)
	assert.Same(t, first, second)

	found, ok := provides.Comp.Device("127.0.0.1", 1)
	require.True(t, ok)
	assert.Same(t, first, found)
}

func TestRegisterDifferentConfigReplacesDevice(t *testing.T) {
	provides, stop := newTestComponent(t)
	defer stop()

	first, err := provides.Comp.Register(testConfig(1))
	require.NoError(t, err)
	changed := testConfig(1)
	changed.Password = "other"
	second, err := provides.Comp.Register(changed)
	require.NoError(t, err)
	assert.NotSame(t, first, second)

	connection, ok := provides.Comp.Connection("127.0.0.1", 1)
	require.True(t, ok)
	assert.Equal(t, "other", connection.Password)
}

func TestRegisterInvalidConfigFails(t *testing.T) {
	provides, stop := newTestComponent(t)
	defer stop()

	cfg := testConfig(1)
	cfg.Username = ""
	_, err := provides.Comp.Register(cfg)
	require.Error(t, err)
	_, ok := provides.Comp.Device("127.0.0.1", 1)
	assert.False(t, ok)
}

func TestUnregisterRemovesDevice(t *testing.T) {
	provides, stop := newTestComponent(t)
	defer stop()

	_, err := provides.Comp.Register(testConfig(1))
	require.NoError(t, err)
	provides.Comp.Unregister("127.0.0.1", 1)

	_, ok := provides.Comp.Device("127.0.0.1", 1)
	assert.False(t, ok)
	_, ok = provides.Comp.Connection("127.0.0.1", 1)
	assert.False(t, ok)
	// Unregistering an unknown device is a no-op.
	provides.Comp.Unregister("127.0.0.1", 1)
}

func TestStopRejectsRegistration(t *testing.T) {
	provides, stop := newTestComponent(t)
	_, err := provides.Comp.Register(testConfig(1))
	require.NoError(t, err)

	stop()

	_, ok := provides.Comp.Device("127.0.0.1", 1)
	assert.False(t, ok)
	_, err = provides.Comp.Register(testConfig(1))
	require.Error(t, err)
}

func TestStatusIsDerivedFromClient(t *testing.T) {
	provides, stop := newTestComponent(t)
	defer stop()

	device, err := provides.Comp.Register(testConfig(1))
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		return device.Status().FailuresTotal > 0
	}, 5*time.Second, 10*time.Millisecond)

	st := device.Status()
	assert.False(t, st.Connected)
	assert.GreaterOrEqual(t, st.AttemptsTotal, st.FailuresTotal)
	assert.GreaterOrEqual(t, st.ConsecutiveFailures, 1)
	require.Error(t, st.LastError)
	assert.NotZero(t, st.LastErrorAt)
	require.NotEmpty(t, st.Paths)
	for _, path := range st.Paths {
		assert.Equal(t, gnmidef.PathPending, path.State, path.Path)
	}
	assert.Empty(t, device.Snapshot())

	stats := make(map[string]interface{})
	require.NoError(t, provides.StatusProvider.Provider.JSON(false, stats))
	devices, ok := stats["devices"].([]status.DeviceDisplay)
	require.True(t, ok)
	require.Len(t, devices, 1)
	assert.Equal(t, "127.0.0.1", devices[0].Address)
	assert.Equal(t, "error", devices[0].StatusLevel)
}
