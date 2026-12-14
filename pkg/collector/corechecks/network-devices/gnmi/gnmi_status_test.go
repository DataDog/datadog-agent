// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build test && gnmi

package gnmi

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	gnmipb "github.com/openconfig/gnmi/proto/gnmi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	gnmidef "github.com/DataDog/datadog-agent/comp/networkdevices/gnmi/def"
	"github.com/DataDog/datadog-agent/pkg/aggregator/mocksender"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/network-devices/gnmi/config"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/network-devices/gnmi/internal/fakeserver"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/network-devices/gnmi/internal/gnmitest"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
)

func TestRunWithoutConfigureFails(t *testing.T) {
	comp, _ := gnmitest.NewComponent(t)
	c := newCheck(comp).(*Check)

	require.EqualError(t, c.Run(), "gNMI check is not configured")
}

func TestStatusIsDerivedFromComponentClient(t *testing.T) {
	server, err := fakeserver.New()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	server.SetSubscribeErrorHandler(func(request *gnmipb.SubscribeRequest) error {
		for _, sub := range request.GetSubscribe().GetSubscription() {
			for _, elem := range sub.GetPath().GetElem() {
				if elem.Name == "missing" {
					return status.Error(codes.NotFound, "metric unavailable")
				}
			}
		}
		return nil
	}, true)
	host, portText, err := net.SplitHostPort(server.Addr())
	require.NoError(t, err)
	port, err := strconv.Atoi(portText)
	require.NoError(t, err)
	profile := config.ProfileDefinition{
		Metrics:  []config.MetricConfig{{Path: "/openconfig/system/state/missing"}, {Path: "/openconfig/system/state/uptime"}},
		Metadata: config.MetadataConfig{Device: config.DeviceMetadataConfig{Hostname: "/openconfig/system/state/hostname"}},
	}

	comp, statusJSON := gnmitest.NewComponent(t)
	device, err := comp.Register(context.Background(), gnmidef.DeviceConfig{
		ConnectionConfig: gnmidef.ConnectionConfig{Address: host, Port: port, Credentials: gnmidef.InlineCredentials("test", "test")},
		ProfileName:      "test",
		Profile:          profile,
	})
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		st := device.Status()
		return st.Connected && len(rejected(st)) == 1
	}, 5*time.Second, 5*time.Millisecond)

	st := device.Status()
	assert.Nil(t, st.LastError, "recovered connection error is cleared")
	assert.NotZero(t, st.AttemptsTotal)
	assert.Zero(t, st.ConsecutiveFailures)

	devices := gnmitest.Devices(t, statusJSON)
	require.Len(t, devices, 1)
	require.Equal(t, "Connected (partial)", devices[0].StatusLabel)
	require.Equal(t, "warning", devices[0].StatusLevel)
	require.Empty(t, devices[0].LastError)
	require.Contains(t, devices[0].RejectedSubscriptions["/openconfig/system/state/missing"], "metric unavailable")
}

func rejected(st gnmidef.DeviceStatus) []gnmidef.PathStatus {
	var out []gnmidef.PathStatus
	for _, path := range st.Paths {
		if path.State == gnmidef.PathRejected {
			out = append(out, path)
		}
	}
	return out
}

func TestCancelUnregistersDevice(t *testing.T) {
	server, err := fakeserver.New()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	host, portText, err := net.SplitHostPort(server.Addr())
	require.NoError(t, err)
	port, err := strconv.Atoi(portText)
	require.NoError(t, err)

	confdRoot := t.TempDir()
	configmock.New(t).SetInTest("confd_path", confdRoot)
	profileDir := filepath.Join(confdRoot, "gnmi.d", "profiles")
	require.NoError(t, os.MkdirAll(profileDir, 0o755))
	profile := "metrics:\n  - path: /openconfig/system/state/uptime\n    metric: snmp.sysUpTime\n    type: gauge\n"
	require.NoError(t, os.WriteFile(filepath.Join(profileDir, "interface-stats.yaml"), []byte(profile), 0o644))

	comp, statusJSON := gnmitest.NewComponent(t)
	c := newCheck(comp).(*Check)
	mockSender := mocksender.NewMockSender(t, "")
	rawInstance := []byte("address: " + host + "\nport: " + portText + "\nusername: user\npassword: pass\nprofile: interface-stats\n")
	mockSender.On("Gauge", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
	mockSender.On("MonotonicCount", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
	mockSender.On("Rate", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
	mockSender.On("EventPlatformEvent", mock.Anything, mock.Anything).Return()
	mockSender.On("Commit").Return()
	require.NoError(t, c.Configure(mockSender.GetSenderManager(), integration.FakeConfigHash, rawInstance, []byte(""), "test", "file"))
	mocksender.SetSender(mockSender, c.ID())
	// Configure alone does not open a session.
	require.Empty(t, gnmitest.Devices(t, statusJSON))
	require.NoError(t, c.Run())
	require.Len(t, gnmitest.Devices(t, statusJSON), 1)
	_, ok := comp.Device(host, port)
	require.True(t, ok)

	c.Cancel()

	assert.Empty(t, gnmitest.Devices(t, statusJSON))
	_, ok = comp.Device(host, port)
	assert.False(t, ok)
	c.mu.Lock()
	defer c.mu.Unlock()
	assert.Nil(t, c.config)
	assert.Nil(t, c.device)
}
