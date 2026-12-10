// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package gnmiimpl implements the gnmi component interface.
package gnmiimpl

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	secretsmock "github.com/DataDog/datadog-agent/comp/core/secrets/mock"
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
		ConnectionConfig: gnmidef.ConnectionConfig{Address: "127.0.0.1", Port: port, Credentials: gnmidef.InlineCredentials("user", "pass")},
		ProfileName:      "basic-interfaces",
		Profile:          config.ProfileDefinition{Metrics: []config.MetricConfig{{Path: "/system/state/uptime", Metric: "snmp.sysUpTime"}}},
	}
}

func TestRegisterSameConfigReturnsExistingDevice(t *testing.T) {
	provides, stop := newTestComponent(t)
	defer stop()

	first, err := provides.Comp.Register(context.Background(), testConfig(1))
	require.NoError(t, err)
	second, err := provides.Comp.Register(context.Background(), testConfig(1))
	require.NoError(t, err)
	assert.Same(t, first, second)

	found, ok := provides.Comp.Device("127.0.0.1", 1)
	require.True(t, ok)
	assert.Same(t, first, found)
}

func TestRegisterDifferentConfigReplacesDevice(t *testing.T) {
	provides, stop := newTestComponent(t)
	defer stop()

	first, err := provides.Comp.Register(context.Background(), testConfig(1))
	require.NoError(t, err)
	changed := testConfig(1)
	changed.Credentials = gnmidef.InlineCredentials("user", "other")
	second, err := provides.Comp.Register(context.Background(), changed)
	require.NoError(t, err)
	assert.NotSame(t, first, second)

	connection, ok := provides.Comp.Connection("127.0.0.1", 1)
	require.True(t, ok)
	username, password, err := connection.Credentials.Credentials(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "user", username)
	assert.Equal(t, "other", password)
	assert.NotContains(t, connection.String(), "other")
}

func TestRegisterInvalidConfigFails(t *testing.T) {
	provides, stop := newTestComponent(t)
	defer stop()

	cfg := testConfig(1)
	cfg.Credentials = gnmidef.InlineCredentials("", "pass")
	_, err := provides.Comp.Register(context.Background(), cfg)
	require.Error(t, err)
	_, ok := provides.Comp.Device("127.0.0.1", 1)
	assert.False(t, ok)
}

func TestUnregisterRemovesDevice(t *testing.T) {
	provides, stop := newTestComponent(t)
	defer stop()

	dev, err := provides.Comp.Register(context.Background(), testConfig(1))
	require.NoError(t, err)
	provides.Comp.Unregister(dev)

	_, ok := provides.Comp.Device("127.0.0.1", 1)
	assert.False(t, ok)
	_, ok = provides.Comp.Connection("127.0.0.1", 1)
	assert.False(t, ok)
	// Releasing an already released device is a no-op.
	provides.Comp.Unregister(dev)
}

func TestUnregisterKeepsSharedDeviceUntilLastRelease(t *testing.T) {
	provides, stop := newTestComponent(t)
	defer stop()

	first, err := provides.Comp.Register(context.Background(), testConfig(1))
	require.NoError(t, err)
	second, err := provides.Comp.Register(context.Background(), testConfig(1))
	require.NoError(t, err)
	require.Same(t, first, second)

	provides.Comp.Unregister(first)
	found, ok := provides.Comp.Device("127.0.0.1", 1)
	require.True(t, ok)
	assert.Same(t, second, found)
	provides.Comp.Unregister(second)
	_, ok = provides.Comp.Device("127.0.0.1", 1)
	assert.False(t, ok)
}

func TestUnregisterReplacedDeviceKeepsReplacement(t *testing.T) {
	provides, stop := newTestComponent(t)
	defer stop()

	old, err := provides.Comp.Register(context.Background(), testConfig(1))
	require.NoError(t, err)
	changed := testConfig(1)
	changed.Credentials = gnmidef.InlineCredentials("user", "other")
	replacement, err := provides.Comp.Register(context.Background(), changed)
	require.NoError(t, err)

	provides.Comp.Unregister(old)
	found, ok := provides.Comp.Device("127.0.0.1", 1)
	require.True(t, ok)
	assert.Same(t, replacement, found)
}

func TestStopRejectsRegistration(t *testing.T) {
	provides, stop := newTestComponent(t)
	_, err := provides.Comp.Register(context.Background(), testConfig(1))
	require.NoError(t, err)

	stop()

	_, ok := provides.Comp.Device("127.0.0.1", 1)
	assert.False(t, ok)
	_, err = provides.Comp.Register(context.Background(), testConfig(1))
	require.Error(t, err)
}

func TestStatusIsDerivedFromClient(t *testing.T) {
	provides, stop := newTestComponent(t)
	defer stop()

	device, err := provides.Comp.Register(context.Background(), testConfig(1))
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

type failingCredentials struct{}

func (failingCredentials) Credentials(context.Context) (string, string, error) {
	return "", "", errors.New("vault unavailable")
}

func TestRegisterFailsWhenCredentialsCannotBeResolved(t *testing.T) {
	provides, stop := newTestComponent(t)
	defer stop()

	cfg := testConfig(1)
	cfg.Credentials = failingCredentials{}
	_, err := provides.Comp.Register(context.Background(), cfg)
	require.ErrorContains(t, err, "vault unavailable")

	cfg.Credentials = nil
	_, err = provides.Comp.Register(context.Background(), cfg)
	require.ErrorContains(t, err, "credentials are required")
	assert.Empty(t, provides.Comp.Devices())
}

func TestRegisterContextIsNotRetained(t *testing.T) {
	provides, stop := newTestComponent(t)
	defer stop()

	ctx, cancel := context.WithCancel(context.Background())
	device, err := provides.Comp.Register(ctx, testConfig(1))
	require.NoError(t, err)
	cancel()

	// The stream keeps running after the registering caller's context ends.
	require.Eventually(t, func() bool { return device.Status().AttemptsTotal >= 2 }, 10*time.Second, 20*time.Millisecond)
	require.Len(t, provides.Comp.Devices(), 1)
}

func TestDeviceConfigStringRedactsPassword(t *testing.T) {
	cfg := testConfig(1)
	cfg.Credentials = gnmidef.InlineCredentials("user", "s3cret")
	assert.NotContains(t, fmt.Sprintf("%v %+v %#v %s", cfg, cfg, cfg, cfg), "s3cret")
}

type fakeProfiles struct{}

func (fakeProfiles) Get(name string) (*config.ProfileDefinition, error) {
	return &config.ProfileDefinition{Name: name}, nil
}

func TestProfileUsesProvider(t *testing.T) {
	provides, stop := newTestComponent(t)
	defer stop()
	comp := provides.Comp.(*component)
	comp.profiles = fakeProfiles{}

	profile, err := comp.Profile("custom")
	require.NoError(t, err)
	assert.Equal(t, "custom", profile.Name)
}

func TestReplacedDeviceStaysListedUntilReleased(t *testing.T) {
	provides, stop := newTestComponent(t)
	defer stop()

	old, err := provides.Comp.Register(context.Background(), testConfig(1))
	require.NoError(t, err)
	changed := testConfig(1)
	changed.Credentials = gnmidef.InlineCredentials("user", "other")
	replacement, err := provides.Comp.Register(context.Background(), changed)
	require.NoError(t, err)
	assert.Len(t, provides.Comp.Devices(), 2)

	provides.Comp.Unregister(old)
	assert.Len(t, provides.Comp.Devices(), 1)
	provides.Comp.Unregister(replacement)
	assert.Empty(t, provides.Comp.Devices())
}

func TestStopClosesReplacedDevices(t *testing.T) {
	provides, stop := newTestComponent(t)

	_, err := provides.Comp.Register(context.Background(), testConfig(1))
	require.NoError(t, err)
	changed := testConfig(1)
	changed.Credentials = gnmidef.InlineCredentials("user", "other")
	_, err = provides.Comp.Register(context.Background(), changed)
	require.NoError(t, err)

	stop()
	c := provides.Comp.(*component)
	assert.Empty(t, c.live)
	assert.Empty(t, c.devices)
}

func TestRegisterSameSecretConfigReturnsExistingDevice(t *testing.T) {
	resolver := secretsmock.New(t)
	resolver.SetSecrets(map[string]string{"pw": "s3cret"})
	lifecycle := compdef.NewTestLifecycle(t)
	provides := NewComponent(Requires{Lifecycle: lifecycle, Secrets: resolver})
	defer func() { require.NoError(t, lifecycle.Stop(context.Background())) }()

	cfg := func() gnmidef.DeviceConfig {
		c := testConfig(1)
		c.Credentials = provides.Comp.SecretCredentials("user", "pw")
		return c
	}
	first, err := provides.Comp.Register(context.Background(), cfg())
	require.NoError(t, err)
	second, err := provides.Comp.Register(context.Background(), cfg())
	require.NoError(t, err)
	assert.Same(t, first, second)
}
