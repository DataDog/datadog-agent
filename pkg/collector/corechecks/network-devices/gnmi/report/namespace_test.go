// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package report

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/aggregator/mocksender"
	checkid "github.com/DataDog/datadog-agent/pkg/collector/check/id"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/network-devices/gnmi/client"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/network-devices/gnmi/config"
	devicemetadata "github.com/DataDog/datadog-agent/pkg/networkdevice/metadata"
)

func namespaceTestConfig(namespace string) *config.CheckConfig {
	return &config.CheckConfig{
		Instance: config.InstanceConfig{Address: "10.0.0.5", Namespace: namespace, CollectTopology: true},
		Profile:  config.ProfileDefinition{Name: "interface-stats", Topology: config.DefaultOpenConfigLLDP()},
	}
}

func namespaceTestSnapshot() []client.CachedValue {
	ifKeys := map[string]string{"name": "Ethernet1"}
	topology := config.DefaultOpenConfigLLDP()
	lldpKeys := map[string]string{"name": "Ethernet1", "id": "1"}
	return []client.CachedValue{
		{Key: client.CacheKey{Path: config.DefaultOpenConfigMetadata().Device.Hostname}, Entry: client.CacheEntry{Value: "router-1"}},
		{Key: client.CacheKey{Path: "/openconfig/interfaces/interface/state/name", Keys: ifKeys}, Entry: client.CacheEntry{Value: "Ethernet1"}},
		{Key: client.CacheKey{Path: "/openconfig/interfaces/interface/state/admin-status", Keys: ifKeys}, Entry: client.CacheEntry{Value: "UP"}},
		{Key: client.CacheKey{Path: "/openconfig/interfaces/interface/state/oper-status", Keys: ifKeys}, Entry: client.CacheEntry{Value: "UP"}},
		{Key: client.CacheKey{Path: topology.LLDP.ChassisIDType, Keys: lldpKeys}, Entry: client.CacheEntry{Value: "MAC_ADDRESS"}},
		{Key: client.CacheKey{Path: topology.LLDP.ChassisID, Keys: lldpKeys}, Entry: client.CacheEntry{Value: "00:11:22:33:44:55"}},
		{Key: client.CacheKey{Path: topology.LLDP.PortIDType, Keys: lldpKeys}, Entry: client.CacheEntry{Value: "INTERFACE_NAME"}},
		{Key: client.CacheKey{Path: topology.LLDP.PortID, Keys: lldpKeys}, Entry: client.CacheEntry{Value: "Gi0/1"}},
		{Key: client.CacheKey{Path: topology.LLDP.ManagementAddress, Keys: lldpKeys}, Entry: client.CacheEntry{Value: "10.0.0.9"}},
	}
}

func TestReportUsesConfiguredNamespace(t *testing.T) {
	tests := []struct {
		name      string
		namespace string
		want      string
	}{
		{name: "unset falls back to default", namespace: "", want: "default"},
		{name: "configured namespace", namespace: "gnmi-lab", want: "gnmi-lab"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := namespaceTestConfig(tt.namespace)
			snapshot := namespaceTestSnapshot()
			deviceID := tt.want + ":10.0.0.5"

			assert.Equal(t, deviceID, buildDeviceID(cfg))
			assert.Equal(t, []string{"device_namespace:" + tt.want, "snmp_device:10.0.0.5"}, buildDeviceIDTags(cfg))

			statusSender := mocksender.NewMockSender(t, checkid.ID("gnmi"))
			statusSender.SetupAcceptAll()
			require.NoError(t, ReportInterfaceStatus(statusSender, cfg, snapshot))
			statusSender.AssertMetricTaggedWith(t, "Gauge", interfaceStatusMetric, []string{
				"device_namespace:" + tt.want,
				"device_id:" + deviceID,
				"dd.internal.resource:ndm_interface:" + deviceID + ":gnmi-Ethernet1",
			})

			metadataSender := mocksender.NewMockSender(t, checkid.ID("gnmi"))
			metadataSender.SetupAcceptAll()
			sent, err := ReportMetadata(metadataSender, cfg, snapshot, time.Unix(123, 0))
			require.NoError(t, err)
			require.True(t, sent)

			var metadata devicemetadata.NetworkDevicesMetadata
			for _, call := range metadataSender.Calls {
				if call.Method == "EventPlatformEvent" {
					require.NoError(t, json.Unmarshal(call.Arguments[0].([]byte), &metadata))
					break
				}
			}
			assert.Equal(t, tt.want, metadata.Namespace)
			require.Len(t, metadata.Devices, 1)
			assert.Equal(t, deviceID, metadata.Devices[0].ID)
			assert.Contains(t, metadata.Devices[0].Tags, "device_namespace:"+tt.want)
			assert.Contains(t, metadata.Devices[0].Tags, "dd.internal.resource:ndm_device:"+deviceID)
			require.Len(t, metadata.Interfaces, 1)
			assert.Equal(t, deviceID, metadata.Interfaces[0].DeviceID)
			require.Len(t, metadata.Links, 1)
			assert.Equal(t, deviceID, metadata.Links[0].Local.Device.DDID)
			assert.Equal(t, tt.want+":10.0.0.9", metadata.Links[0].Remote.Device.DDID)
		})
	}
}
