// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build test && gnmi

package gnmi_test

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	gnmidef "github.com/DataDog/datadog-agent/comp/networkdevices/gnmi/def"
	"github.com/DataDog/datadog-agent/pkg/aggregator/mocksender"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/network-devices/gnmi"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/network-devices/gnmi/internal/fakeserver"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/network-devices/gnmi/internal/gnmitest"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
)

const interfaceStatsProfile = `
metrics:
  - path: /openconfig/interfaces/interface/state/counters/in-octets
    metric: snmp.ifHCInOctets
    type: monotonic_count
    tags:
      interface: name
  - path: /openconfig/interfaces/interface/state/counters/out-octets
    metric: snmp.ifHCOutOctets
    type: monotonic_count
    tags:
      interface: name
`

func TestCheckRunReportsSNMPMetrics(t *testing.T) {
	mockConfig := configmock.New(t)
	profilesRoot := t.TempDir()
	mockConfig.SetInTest("confd_path", profilesRoot)

	profileDir := filepath.Join(profilesRoot, "gnmi.d", "profiles")
	require.NoError(t, os.MkdirAll(profileDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(profileDir, "interface-stats.yaml"), []byte(interfaceStatsProfile), 0o644))

	server, err := fakeserver.New()
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, server.Close())
	})
	server.SetExpectedCredentials("user", "test-password")

	host, port, err := hostPort(server.Addr())
	require.NoError(t, err)

	rawInstance := []byte(`
address: ` + host + `
port: ` + strconv.Itoa(port) + `
username: user
password: test-password
profile: interface-stats
min_collection_interval: 15
use_tls: false
`)

	factoryOpt := gnmi.Factory(testComponent(t))
	checkFactory, ok := factoryOpt.Get()
	require.True(t, ok)
	checkInstance := checkFactory()

	mockSender := mocksender.NewMockSender(t, "")
	mockSender.On("Gauge", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
	mockSender.On("MonotonicCount", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
	mockSender.On("Rate", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
	mockSender.On("EventPlatformEvent", mock.Anything, mock.Anything).Return()
	mockSender.On("Commit").Return()

	err = checkInstance.Configure(mockSender.GetSenderManager(), integration.FakeConfigHash, rawInstance, []byte(""), "test", "file")
	require.NoError(t, err)
	mocksender.SetSender(mockSender, checkInstance.ID())

	assert.Equal(t, gnmi.CheckName, checkInstance.String())

	err = checkInstance.Run()
	require.NoError(t, err)

	event := waitSubscribeEvent(t, server)
	require.NoError(t, server.SendUpdate(event.StreamID, fakeserver.InterfaceInOctetsUpdate("eth0", 42)))
	require.NoError(t, server.SendUpdate(event.StreamID, fakeserver.InterfaceOutOctetsUpdate("eth0", 84)))

	require.Eventually(t, func() bool {
		if err := checkInstance.Run(); err != nil {
			return false
		}
		gotIn := false
		gotOut := false
		for _, call := range mockSender.Calls {
			if call.Method != "MonotonicCount" {
				continue
			}
			switch call.Arguments[0] {
			case "snmp.ifHCInOctets":
				gotIn = true
			case "snmp.ifHCOutOctets":
				gotOut = true
			}
		}
		return gotIn && gotOut
	}, 2*time.Second, 10*time.Millisecond)

	assert.Equal(t, 1, server.ConnectionCount())
	mockSender.AssertCalled(t, "Gauge", "datadog.gnmi.stream_state", mock.Anything, "", mock.Anything)
	mockSender.AssertCalled(t, "Gauge", "datadog.gnmi.received_samples", mock.Anything, "", mock.Anything)
	mockSender.AssertCalled(t, "MonotonicCount", "snmp.ifHCInOctets", float64(42), "", mock.Anything)
	mockSender.AssertCalled(t, "MonotonicCount", "snmp.ifHCOutOctets", float64(84), "", mock.Anything)
	mockSender.AssertCalled(t, "Commit")

	checkInstance.Cancel()
}

func TestCheckRunEmitsHealthMetricsOnlyWhenCacheEmpty(t *testing.T) {
	mockConfig := configmock.New(t)
	profilesRoot := t.TempDir()
	mockConfig.SetInTest("confd_path", profilesRoot)

	profileDir := filepath.Join(profilesRoot, "gnmi.d", "profiles")
	require.NoError(t, os.MkdirAll(profileDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(profileDir, "interface-stats.yaml"), []byte(interfaceStatsProfile), 0o644))

	server, err := fakeserver.New()
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, server.Close())
	})
	server.SetExpectedCredentials("user", "test-password")

	host, port, err := hostPort(server.Addr())
	require.NoError(t, err)

	rawInstance := []byte(`
address: ` + host + `
port: ` + strconv.Itoa(port) + `
username: user
password: test-password
profile: interface-stats
min_collection_interval: 15
use_tls: false
`)

	factoryOpt := gnmi.Factory(testComponent(t))
	checkFactory, ok := factoryOpt.Get()
	require.True(t, ok)
	checkInstance := checkFactory()

	mockSender := mocksender.NewMockSender(t, "")
	mockSender.On("Gauge", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
	mockSender.On("MonotonicCount", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
	mockSender.On("Commit").Return()

	err = checkInstance.Configure(mockSender.GetSenderManager(), integration.FakeConfigHash, rawInstance, []byte(""), "test", "file")
	require.NoError(t, err)
	mocksender.SetSender(mockSender, checkInstance.ID())

	err = checkInstance.Run()
	require.NoError(t, err)
	waitSubscribeEvent(t, server)

	require.Eventually(t, func() bool {
		if err := checkInstance.Run(); err != nil {
			return false
		}
		for _, call := range mockSender.Calls {
			if call.Method == "Gauge" && call.Arguments[0] == "datadog.gnmi.received_samples" {
				return true
			}
		}
		return false
	}, 2*time.Second, 10*time.Millisecond)

	mockSender.AssertCalled(t, "Gauge", "datadog.gnmi.stream_state", mock.Anything, "", mock.Anything)
	mockSender.AssertCalled(t, "Gauge", "datadog.gnmi.reconnect_count", mock.Anything, "", mock.Anything)
	mockSender.AssertCalled(t, "Gauge", "datadog.gnmi.received_samples", float64(0), "", mock.Anything)
	mockSender.AssertCalled(t, "Gauge", "datadog.gnmi.sample_age_seconds", float64(0), "", mock.Anything)
	mockSender.AssertCalled(t, "MonotonicCount", "datadog.gnmi.connection_attempts", mock.Anything, "", mock.Anything)
	mockSender.AssertCalled(t, "MonotonicCount", "datadog.gnmi.connection_failures", mock.Anything, "", mock.Anything)
	for _, call := range mockSender.Calls {
		if call.Method == "MonotonicCount" {
			assert.Contains(t, call.Arguments[0], "datadog.gnmi.connection_", "no profile metric without cached values")
		}
	}
	mockSender.AssertCalled(t, "Commit")

	checkInstance.Cancel()
}

func waitSubscribeEvent(t *testing.T, server *fakeserver.Server) fakeserver.SubscribeEvent {
	t.Helper()
	select {
	case event := <-server.SubscribeRequests():
		return event
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for subscribe event")
		return fakeserver.SubscribeEvent{}
	}
}

func hostPort(addr string) (string, int, error) {
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return "", 0, err
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		return "", 0, err
	}
	return host, port, nil
}

func testComponent(t *testing.T) gnmidef.Component {
	t.Helper()
	comp, _ := gnmitest.NewComponent(t)
	return comp
}

// countingComponent counts Register and Unregister calls.
type countingComponent struct {
	gnmidef.Component
	mu                       sync.Mutex
	registered, unregistered int
}

func (c *countingComponent) Register(ctx context.Context, cfg gnmidef.DeviceConfig) (gnmidef.Device, error) {
	c.mu.Lock()
	c.registered++
	c.mu.Unlock()
	return c.Component.Register(ctx, cfg)
}

func (c *countingComponent) Unregister(dev gnmidef.Device) {
	c.mu.Lock()
	c.unregistered++
	c.mu.Unlock()
	c.Component.Unregister(dev)
}

func (c *countingComponent) counts() (registered, unregistered int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.registered, c.unregistered
}

// A configured check that never runs (HA standby, dropped duplicate) must not
// open a session; the first Run registers once and Cancel releases it.
func TestRegisterOnFirstRun(t *testing.T) {
	profilesRoot := t.TempDir()
	configmock.New(t).SetInTest("confd_path", profilesRoot)
	profileDir := filepath.Join(profilesRoot, "gnmi.d", "profiles")
	require.NoError(t, os.MkdirAll(profileDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(profileDir, "interface-stats.yaml"), []byte(interfaceStatsProfile), 0o644))
	comp := &countingComponent{Component: testComponent(t)}
	factoryOpt := gnmi.Factory(comp)
	checkFactory, ok := factoryOpt.Get()
	require.True(t, ok)
	checkInstance := checkFactory()

	rawInstance := []byte(`
address: 127.0.0.1
port: 1
username: user
password: pw
profile: interface-stats
use_tls: false
`)
	mockSender := mocksender.NewMockSender(t, "")
	mockSender.On("Gauge", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
	mockSender.On("MonotonicCount", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
	mockSender.On("Rate", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
	mockSender.On("EventPlatformEvent", mock.Anything, mock.Anything).Return()
	mockSender.On("Commit").Return()
	require.NoError(t, checkInstance.Configure(mockSender.GetSenderManager(), integration.FakeConfigHash, rawInstance, []byte(""), "test", "file"))
	mocksender.SetSender(mockSender, checkInstance.ID())
	registered, _ := comp.counts()
	assert.Equal(t, 0, registered, "Configure must not register")

	require.NoError(t, checkInstance.Run())
	require.NoError(t, checkInstance.Run())
	registered, _ = comp.counts()
	assert.Equal(t, 1, registered, "only the first Run registers")

	checkInstance.Cancel()
	_, unregistered := comp.counts()
	assert.Equal(t, 1, unregistered)
}

// The collector stops calling Run, without Cancel, when an HA Agent becomes
// standby. The check must then release its device session.
func TestReleaseDeviceWhenRunStops(t *testing.T) {
	profilesRoot := t.TempDir()
	configmock.New(t).SetInTest("confd_path", profilesRoot)
	profileDir := filepath.Join(profilesRoot, "gnmi.d", "profiles")
	require.NoError(t, os.MkdirAll(profileDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(profileDir, "interface-stats.yaml"), []byte(interfaceStatsProfile), 0o644))
	comp := &countingComponent{Component: testComponent(t)}
	factoryOpt := gnmi.Factory(comp)
	checkFactory, ok := factoryOpt.Get()
	require.True(t, ok)
	checkInstance := checkFactory()

	rawInstance := []byte(`
address: 127.0.0.1
port: 1
username: user
password: pw
profile: interface-stats
use_tls: false
min_collection_interval: 1
`)
	mockSender := mocksender.NewMockSender(t, "")
	mockSender.On("Gauge", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
	mockSender.On("MonotonicCount", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
	mockSender.On("Rate", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
	mockSender.On("EventPlatformEvent", mock.Anything, mock.Anything).Return()
	mockSender.On("Commit").Return()
	require.NoError(t, checkInstance.Configure(mockSender.GetSenderManager(), integration.FakeConfigHash, rawInstance, []byte(""), "test", "file"))
	mocksender.SetSender(mockSender, checkInstance.ID())
	t.Cleanup(checkInstance.Cancel)

	require.NoError(t, checkInstance.Run())
	_, found := comp.Device("127.0.0.1", 1)
	require.True(t, found)

	require.Eventually(t, func() bool {
		_, unregistered := comp.counts()
		return unregistered == 1
	}, 10*time.Second, 50*time.Millisecond, "the device is released after idle check intervals")
	_, found = comp.Device("127.0.0.1", 1)
	assert.False(t, found)

	require.NoError(t, checkInstance.Run())
	registered, _ := comp.counts()
	assert.Equal(t, 2, registered, "the next Run registers the device again")
}

func TestConfigureResolvesNamespace(t *testing.T) {
	tests := []struct {
		name     string
		instance string
		global   string
		want     string
	}{
		{name: "default", want: "default"},
		{name: "network_devices.namespace", global: "gnmi-lab", want: "gnmi-lab"},
		{name: "instance namespace", instance: "namespace: foo\n", global: "gnmi-lab", want: "foo"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockConfig := configmock.New(t)
			profilesRoot := t.TempDir()
			mockConfig.SetInTest("confd_path", profilesRoot)
			if tt.global != "" {
				mockConfig.SetInTest("network_devices.namespace", tt.global)
			}
			profileDir := filepath.Join(profilesRoot, "gnmi.d", "profiles")
			require.NoError(t, os.MkdirAll(profileDir, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(profileDir, "interface-stats.yaml"), []byte(interfaceStatsProfile), 0o644))

			factoryOpt := gnmi.Factory(testComponent(t))
			checkFactory, ok := factoryOpt.Get()
			require.True(t, ok)
			checkInstance := checkFactory()
			t.Cleanup(checkInstance.Cancel)

			rawInstance := []byte("address: 127.0.0.1\nport: 1\nusername: user\npassword: pw\nprofile: interface-stats\nuse_tls: false\n" + tt.instance)
			mockSender := mocksender.NewMockSender(t, "")
			mockSender.SetupAcceptAll()
			require.NoError(t, checkInstance.Configure(mockSender.GetSenderManager(), integration.FakeConfigHash, rawInstance, []byte(""), "test", "file"))
			mocksender.SetSender(mockSender, checkInstance.ID())

			require.NoError(t, checkInstance.Run())
			mockSender.AssertMetricTaggedWith(t, "Gauge", "datadog.gnmi.stream_state", []string{
				"device_namespace:" + tt.want,
				"device_id:" + tt.want + ":127.0.0.1",
			})
		})
	}
}

func TestConfigureRejectsInvalidNamespace(t *testing.T) {
	configmock.New(t)
	factoryOpt := gnmi.Factory(testComponent(t))
	checkFactory, ok := factoryOpt.Get()
	require.True(t, ok)
	checkInstance := checkFactory()

	rawInstance := []byte("address: 127.0.0.1\nusername: user\npassword: pw\nprofile: interface-stats\nnamespace: \"lab\\0\"\n")
	mockSender := mocksender.NewMockSender(t, "")
	err := checkInstance.Configure(mockSender.GetSenderManager(), integration.FakeConfigHash, rawInstance, []byte(""), "test", "file")
	require.ErrorContains(t, err, "invalid `namespace`")
}
