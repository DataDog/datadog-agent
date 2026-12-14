// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package status

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"

	corestatus "github.com/DataDog/datadog-agent/comp/core/status"
	gnmidef "github.com/DataDog/datadog-agent/comp/networkdevices/gnmi/def"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/network-devices/gnmi/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type testDevices struct {
	devices []gnmidef.DeviceStatus
}

func (d *testDevices) list() []gnmidef.DeviceStatus { return d.devices }

func newTestProvider() (corestatus.Provider, *testDevices) {
	devices := &testDevices{}
	return NewProvider(devices.list), devices
}

func TestNewProvider(t *testing.T) {
	provider, _ := newTestProvider()
	require.NotNil(t, provider)
	assert.Equal(t, "GNMI", provider.Name())
	assert.Equal(t, "GNMI", provider.Section())
}

func TestStatusWithDevices(t *testing.T) {
	provider, registry := newTestProvider()

	registry.devices = []gnmidef.DeviceStatus{{
		Address:         "10.0.0.1",
		Port:            57400,
		ProfileName:     "interface-stats",
		CollectTopology: true,
		SubscriptionPaths: []string{
			"/openconfig/system/state/hostname",
			"/openconfig/interfaces/interface/state/admin-status{interface=name}",
		},
		Started:          true,
		DeviceName:       "router-1",
		StreamState:      client.StreamStateConnected,
		ReconnectCount:   2,
		ReceivedSamples:  42,
		MetricsCollected: 17,
		CachedPaths:      17,
		LastError:        errors.New("start gNMI client failed: dial failed"),
	}}

	tests := []struct {
		name       string
		assertFunc func(t *testing.T)
	}{
		{"JSON", func(t *testing.T) {
			stats := make(map[string]interface{})
			err := provider.JSON(false, stats)
			require.NoError(t, err)

			devices, ok := stats["devices"].([]DeviceDisplay)
			require.True(t, ok)
			require.Len(t, devices, 1)
			assert.Equal(t, "10.0.0.1", devices[0].Address)
			assert.Equal(t, 57400, devices[0].Port)
			assert.Equal(t, "router-1", devices[0].DeviceName)
			assert.Equal(t, "connected", devices[0].StreamState)
			assert.Equal(t, 42, devices[0].ReceivedSamples)
			assert.Equal(t, 17, devices[0].MetricsCollected)
			assert.Equal(t, statusLevelOK, devices[0].StatusLevel)
		}},
		{"Text summary", func(t *testing.T) {
			b := new(bytes.Buffer)
			err := provider.Text(false, b)
			require.NoError(t, err)

			output := strings.ReplaceAll(b.String(), "\r\n", "\n")
			assert.Contains(t, output, "router-1")
			assert.Contains(t, output, "10.0.0.1:57400")
			assert.Contains(t, output, "state=connected")
			assert.Contains(t, output, "metrics=17")
			assert.NotContains(t, output, "Subscription paths:")
		}},
		{"Text verbose", func(t *testing.T) {
			b := new(bytes.Buffer)
			err := provider.Text(true, b)
			require.NoError(t, err)

			output := strings.ReplaceAll(b.String(), "\r\n", "\n")
			assert.Contains(t, output, "/openconfig/system/state/hostname")
		}},
		{"HTML summary", func(t *testing.T) {
			b := new(bytes.Buffer)
			err := provider.HTML(false, b)
			require.NoError(t, err)

			output := strings.ReplaceAll(b.String(), "\r\n", "\n")
			assert.Contains(t, output, "<span class=\"stat_title\">gNMI Devices</span>")
			assert.Contains(t, output, "router-1")
			assert.Contains(t, output, "10.0.0.1:57400")
			assert.NotContains(t, output, "gnmi_devices_table")
		}},
		{"HTML verbose", func(t *testing.T) {
			b := new(bytes.Buffer)
			err := provider.HTML(true, b)
			require.NoError(t, err)

			output := strings.ReplaceAll(b.String(), "\r\n", "\n")
			assert.Contains(t, output, "gnmi_devices_table")
			assert.Contains(t, output, "gnmi-device-filter")
			assert.Contains(t, output, "router-1")
		}},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			test.assertFunc(t)
		})
	}
}

func TestRejectedSubscriptionsRemainVisibleAfterRecovery(t *testing.T) {
	provider, registry := newTestProvider()
	rejections := map[string]string{"/missing": "NotFound: <script>device error</script>"}
	registry.devices = []gnmidef.DeviceStatus{{
		Address:     "127.0.0.1",
		Port:        57400,
		ProfileName: "test",
		StreamState: client.StreamStateConnected,
		Paths:       []gnmidef.PathStatus{{Path: "/missing", State: gnmidef.PathRejected, Error: rejections["/missing"]}},
	}}
	rejections["/missing"] = "mutated"
	devices := listDevicesForDisplay(registry.devices, time.Now())
	require.Len(t, devices, 1)
	require.Equal(t, statusLevelWarning, devices[0].StatusLevel)
	require.Equal(t, "Connected (partial)", devices[0].StatusLabel)
	require.Contains(t, devices[0].RejectedSubscriptions["/missing"], "NotFound")
	require.Contains(t, devices[0].SearchText, "/missing")
	devices[0].RejectedSubscriptions["/missing"] = "mutated again"
	require.Contains(t, listDevicesForDisplay(registry.devices, time.Now())[0].RejectedSubscriptions["/missing"], "NotFound")
	text := new(bytes.Buffer)
	require.NoError(t, provider.Text(true, text))
	require.Contains(t, text.String(), "Rejected subscriptions")
	require.Contains(t, text.String(), "/missing")
	html := new(bytes.Buffer)
	require.NoError(t, provider.HTML(true, html))
	require.Contains(t, html.String(), "Connected (partial)")
	require.Contains(t, html.String(), "NotFound")
	require.NotContains(t, html.String(), "<script>device error</script>")
}

func TestStatusWithoutDevices(t *testing.T) {
	provider, _ := newTestProvider()

	stats := make(map[string]interface{})
	require.NoError(t, provider.JSON(false, stats))

	devices, ok := stats["devices"].([]DeviceDisplay)
	require.True(t, ok)
	assert.Empty(t, devices)

	b := new(bytes.Buffer)
	require.NoError(t, provider.Text(false, b))
	assert.Contains(t, b.String(), "No gNMI devices configured.")
}

func TestStatusWithReconnectingDevice(t *testing.T) {
	provider, registry := newTestProvider()

	now := time.Now().UnixNano()
	registry.devices = []gnmidef.DeviceStatus{{
		Address:         "10.0.0.3",
		Port:            9339,
		ProfileName:     "interface-stats",
		Started:         true,
		StreamState:     client.StreamStateReconnecting,
		ReconnectCount:  3,
		EverConnected:   true,
		LastConnectedAt: time.Unix(0, now-int64(2*time.Minute)),
		LastError:       errors.New("receive subscribe response: rpc error: code = Unavailable desc = connection reset"),
		LastErrorAt:     time.Unix(0, now-int64(30*time.Second)),
		NextReconnectAt: time.Unix(0, now+int64(15*time.Second)),
	}}

	b := new(bytes.Buffer)
	require.NoError(t, provider.Text(false, b))

	output := strings.ReplaceAll(b.String(), "\r\n", "\n")
	assert.Contains(t, output, "state=reconnecting")
	assert.Contains(t, output, "receive subscribe response")

	b = new(bytes.Buffer)
	require.NoError(t, provider.Text(true, b))
	output = strings.ReplaceAll(b.String(), "\r\n", "\n")
	assert.Contains(t, output, "Connection details:")
	assert.Contains(t, output, "Next reconnect:")
}

func TestDeviceStatusLevel(t *testing.T) {
	level, label := deviceStatusLevel("connected", "", false)
	assert.Equal(t, statusLevelOK, level)
	assert.Equal(t, "Connected", label)

	level, label = deviceStatusLevel("reconnecting", "", false)
	assert.Equal(t, statusLevelWarning, level)
	assert.Equal(t, "Reconnecting", label)

	level, _ = deviceStatusLevel("reconnecting", "boom", false)
	assert.Equal(t, statusLevelError, level)
}
