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
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/aggregator/mocksender"
	checkid "github.com/DataDog/datadog-agent/pkg/collector/check/id"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/network-devices/gnmi/client"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/network-devices/gnmi/config"
	devicemetadata "github.com/DataDog/datadog-agent/pkg/networkdevice/metadata"
)

func TestShouldReportMetadata(t *testing.T) {
	interval := 10 * time.Minute
	now := time.Unix(1000, 0)

	assert.True(t, ShouldReportMetadata(time.Time{}, interval, now))
	assert.True(t, ShouldReportMetadata(now.Add(-11*time.Minute), interval, now))
	assert.False(t, ShouldReportMetadata(now.Add(-5*time.Minute), interval, now))
}

func TestBuildDeviceMetadata(t *testing.T) {
	defaultMetadata := config.DefaultOpenConfigMetadata()
	cfg := &config.CheckConfig{
		Instance: config.InstanceConfig{Address: "10.0.0.5"},
		Profile:  config.ProfileDefinition{Name: "interface-stats"},
	}
	snapshot := []client.CachedValue{
		{Key: client.CacheKey{Path: defaultMetadata.Device.Hostname}, Entry: client.CacheEntry{Value: "router-1"}},
		{
			Key:   client.CacheKey{Path: defaultMetadata.Device.VendorName, Keys: map[string]string{"name": "Chassis"}},
			Entry: client.CacheEntry{Value: "Cisco"},
		},
		{
			Key:   client.CacheKey{Path: defaultMetadata.Device.VendorName, Keys: map[string]string{"name": "FanTray3"}},
			Entry: client.CacheEntry{Value: "Nokia"},
		},
		{
			Key:   client.CacheKey{Path: defaultMetadata.Device.SerialNumber, Keys: map[string]string{"name": "Chassis"}},
			Entry: client.CacheEntry{Value: "ABC123"},
		},
		{
			Key:   client.CacheKey{Path: defaultMetadata.Device.Platform, Keys: map[string]string{"name": "Chassis"}},
			Entry: client.CacheEntry{Value: "ASR9000"},
		},
		{
			Key:   client.CacheKey{Path: defaultMetadata.Device.Platform, Keys: map[string]string{"name": "FanTray3"}},
			Entry: client.CacheEntry{Value: "imm48-25g-sfp28"},
		},
		{Key: client.CacheKey{Path: defaultMetadata.Device.SoftwareVersion}, Entry: client.CacheEntry{Value: "7.3.2"}},
		{
			Key:   client.CacheKey{Path: defaultMetadata.Device.HardwareVersion, Keys: map[string]string{"name": "Chassis"}},
			Entry: client.CacheEntry{Value: "Sim Part No."},
		},
		{
			Key:   client.CacheKey{Path: defaultMetadata.Device.HardwareVersion, Keys: map[string]string{"name": "FanTray3"}},
			Entry: client.CacheEntry{Value: "Unknown"},
		},
	}

	device := buildDeviceMetadata("default:10.0.0.5", cfg, snapshot, []string{"device_ip:10.0.0.5"})
	assert.Equal(t, "default:10.0.0.5", device.ID)
	assert.Equal(t, []string{"device_namespace:default", "snmp_device:10.0.0.5"}, device.IDTags)
	assert.Equal(t, "router-1", device.Name)
	assert.Equal(t, "router-1", device.OsHostname)
	assert.Equal(t, "Cisco", device.Vendor)
	assert.Equal(t, "ABC123", device.SerialNumber)
	assert.Equal(t, "ASR9000", device.ProductName)
	assert.Equal(t, "Sim Part No.", device.Version)
	assert.Equal(t, "7.3.2", device.OsVersion)
	assert.Equal(t, "gnmi", device.Integration)
}

func TestBuildDeviceMetadataSelectsComponentByChassisType(t *testing.T) {
	metadata := config.DefaultOpenConfigMetadata()
	cfg := &config.CheckConfig{
		Instance: config.InstanceConfig{Address: "10.0.0.5"},
		Profile:  config.ProfileDefinition{Metadata: metadata},
	}
	snapshot := []client.CachedValue{
		{
			Key:   client.CacheKey{Path: metadata.Device.ComponentType, Keys: map[string]string{"name": "Linecard0"}},
			Entry: client.CacheEntry{Value: "openconfig-platform-types:LINECARD"},
		},
		{
			Key:   client.CacheKey{Path: metadata.Device.VendorName, Keys: map[string]string{"name": "Linecard0"}},
			Entry: client.CacheEntry{Value: "wrong-vendor"},
		},
		{
			Key:   client.CacheKey{Path: metadata.Device.ComponentType, Keys: map[string]string{"name": "MainEnclosure"}},
			Entry: client.CacheEntry{Value: "openconfig-platform-types:CHASSIS"},
		},
		{
			Key:   client.CacheKey{Path: metadata.Device.VendorName, Keys: map[string]string{"name": "MainEnclosure"}},
			Entry: client.CacheEntry{Value: "chassis-vendor"},
		},
	}

	device := buildDeviceMetadata("default:10.0.0.5", cfg, snapshot, nil)
	assert.Equal(t, "chassis-vendor", device.Vendor)
}

func TestBuildDeviceMetadataUsesIPAddressWhenHostnameMissing(t *testing.T) {
	cfg := &config.CheckConfig{
		Instance: config.InstanceConfig{Address: "10.0.0.9"},
		Profile:  config.ProfileDefinition{Name: "interface-stats"},
	}

	device := buildDeviceMetadata("default:10.0.0.9", cfg, nil, nil)
	assert.Equal(t, "10.0.0.9", device.Name)
	assert.Empty(t, device.OsHostname)
}

func TestBuildBaseTagsIncludesSNMPHost(t *testing.T) {
	cfg := &config.CheckConfig{
		Instance: config.InstanceConfig{Address: "10.0.0.5"},
		Profile:  config.ProfileDefinition{Name: "interface-stats"},
	}
	snapshot := []client.CachedValue{
		{
			Key:   client.CacheKey{Path: "/openconfig/system/state/hostname"},
			Entry: client.CacheEntry{Value: "router-1"},
		},
	}

	tags := buildBaseTags(cfg, snapshot)
	assert.Contains(t, tags, "snmp_host:router-1")
	assert.Contains(t, tags, "snmp_profile:interface-stats")
	assert.Contains(t, tags, "snmp_device:10.0.0.5")
	assert.Contains(t, tags, "device_namespace:default")
	assert.Contains(t, tags, integrationSourceGNMITag)
	assert.Contains(t, tags, internalDeviceResourceTag("default:10.0.0.5"))
}

func TestBuildDeviceIDTags(t *testing.T) {
	cfg := &config.CheckConfig{
		Instance: config.InstanceConfig{Address: "10.0.0.5"},
	}
	assert.Equal(t, []string{"device_namespace:default", "snmp_device:10.0.0.5"}, buildDeviceIDTags(cfg))
}

func TestReportMetadataUsesConfigAddressForDeviceID(t *testing.T) {
	cfg := &config.CheckConfig{
		Instance: config.InstanceConfig{Address: "srl1"},
		Profile:  config.ProfileDefinition{Name: "interface-stats"},
	}
	snapshot := []client.CachedValue{
		{Key: client.CacheKey{Path: config.DefaultOpenConfigMetadata().Device.Hostname}, Entry: client.CacheEntry{Value: "router-1"}},
		{
			Key:   client.CacheKey{Path: "/openconfig/interfaces/interface/state/name", Keys: map[string]string{"name": "Ethernet1"}},
			Entry: client.CacheEntry{Value: "Ethernet1"},
		},
	}

	mockSender := mocksender.NewMockSender(t, checkid.ID("gnmi"))
	mockSender.SetupAcceptAll()

	sent, err := ReportMetadata(mockSender, cfg, snapshot, time.Unix(123, 0))
	require.NoError(t, err)
	require.True(t, sent)

	var rawEvent []byte
	for _, call := range mockSender.Calls {
		if call.Method == "EventPlatformEvent" {
			rawEvent = call.Arguments[0].([]byte)
			break
		}
	}
	require.NotEmpty(t, rawEvent)

	var metadata devicemetadata.NetworkDevicesMetadata
	require.NoError(t, json.Unmarshal(rawEvent, &metadata))
	require.Len(t, metadata.Devices, 1)
	assert.Equal(t, "default:srl1", metadata.Devices[0].ID)
	assert.Equal(t, "srl1", metadata.Devices[0].IPAddress)
	assert.Equal(t, "router-1", metadata.Devices[0].Name)
}

func TestReportMetadataUsesConfigAddressForLoopbackDeviceID(t *testing.T) {
	cfg := &config.CheckConfig{
		Instance: config.InstanceConfig{Address: "127.0.0.1"},
		Profile:  config.ProfileDefinition{Name: "interface-stats"},
	}
	snapshot := []client.CachedValue{
		{Key: client.CacheKey{Path: config.DefaultOpenConfigMetadata().Device.Hostname}, Entry: client.CacheEntry{Value: "srl2"}},
	}

	mockSender := mocksender.NewMockSender(t, checkid.ID("gnmi"))
	mockSender.SetupAcceptAll()

	sent, err := ReportMetadata(mockSender, cfg, snapshot, time.Unix(123, 0))
	require.NoError(t, err)
	require.True(t, sent)

	var rawEvent []byte
	for _, call := range mockSender.Calls {
		if call.Method == "EventPlatformEvent" {
			rawEvent = call.Arguments[0].([]byte)
			break
		}
	}
	require.NotEmpty(t, rawEvent)

	var metadata devicemetadata.NetworkDevicesMetadata
	require.NoError(t, json.Unmarshal(rawEvent, &metadata))
	require.Len(t, metadata.Devices, 1)
	assert.Equal(t, "default:127.0.0.1", metadata.Devices[0].ID)
	assert.Equal(t, "127.0.0.1", metadata.Devices[0].IPAddress)
	assert.Equal(t, "srl2", metadata.Devices[0].Name)
}

func TestResolveDeviceHostnameFallback(t *testing.T) {
	snapshot := []client.CachedValue{
		{
			Key:   client.CacheKey{Path: "/openconfig/system/config/hostname"},
			Entry: client.CacheEntry{Value: "srl2"},
		},
	}

	hostname := ResolveDeviceHostname(snapshot, config.MetadataConfig{})
	assert.Equal(t, "srl2", hostname)
}

func TestBuildInterfaceMetadata(t *testing.T) {
	snapshot := []client.CachedValue{
		{
			Key:   client.CacheKey{Path: "/openconfig/interfaces/interface/state/name", Keys: map[string]string{"name": "eth0"}},
			Entry: client.CacheEntry{Value: "eth0"},
		},
		{
			Key:   client.CacheKey{Path: "/openconfig/interfaces/interface/state/admin-status", Keys: map[string]string{"name": "eth0"}},
			Entry: client.CacheEntry{Value: "UP"},
		},
		{
			Key:   client.CacheKey{Path: "/openconfig/interfaces/interface/state/oper-status", Keys: map[string]string{"name": "eth0"}},
			Entry: client.CacheEntry{Value: "UP"},
		},
		{
			Key:   client.CacheKey{Path: "/openconfig/interfaces/interface/ethernet/state/hw-mac-address", Keys: map[string]string{"name": "eth0"}},
			Entry: client.CacheEntry{Value: "00:11:22:33:44:55"},
		},
		{
			Key:   client.CacheKey{Path: "/openconfig/interfaces/interface/state/ifindex", Keys: map[string]string{"name": "eth0"}},
			Entry: client.CacheEntry{Value: int32(42)},
		},
		{
			Key:   client.CacheKey{Path: "/openconfig/interfaces/interface/state/type", Keys: map[string]string{"name": "eth0"}},
			Entry: client.CacheEntry{Value: "iana-if-type:ethernetCsmacd"},
		},
	}

	interfaces := buildInterfaceMetadata("default:10.0.0.5", config.DefaultOpenConfigMetadata(), snapshot, nil)
	require.Len(t, interfaces, 1)
	assert.Equal(t, int32(42), interfaces[0].Index)
	assert.Equal(t, "eth0", interfaces[0].Name)
	assert.Equal(t, []string{"interface:eth0"}, interfaces[0].IDTags)
	assert.Equal(t, devicemetadata.AdminStatusUp, interfaces[0].AdminStatus)
	assert.Equal(t, devicemetadata.OperStatusUp, interfaces[0].OperStatus)
	require.NotNil(t, interfaces[0].IsPhysical)
	assert.True(t, *interfaces[0].IsPhysical)
	assert.Equal(t, "eth0", interfaces[0].RawID)
	assert.Equal(t, "gnmi", interfaces[0].RawIDType)
	assert.Equal(t, "default:10.0.0.5:gnmi-eth0", buildInterfaceID(interfaces[0].DeviceID, interfaces[0].RawIDType, interfaces[0].RawID))
}

func TestBuildInterfaceMetadataIncludesInterfacesWithoutIfIndex(t *testing.T) {
	snapshot := []client.CachedValue{
		{
			Key:   client.CacheKey{Path: "/openconfig/interfaces/interface/state/name", Keys: map[string]string{"name": "eth0"}},
			Entry: client.CacheEntry{Value: "eth0"},
		},
		{
			Key:   client.CacheKey{Path: "/openconfig/interfaces/interface/state/name", Keys: map[string]string{"name": "eth1"}},
			Entry: client.CacheEntry{Value: "eth1"},
		},
		{
			Key:   client.CacheKey{Path: "/openconfig/interfaces/interface/state/ifindex", Keys: map[string]string{"name": "eth1"}},
			Entry: client.CacheEntry{Value: int32(7)},
		},
	}

	interfaces := buildInterfaceMetadata("default:10.0.0.5", config.DefaultOpenConfigMetadata(), snapshot, nil)
	require.Len(t, interfaces, 2)
	assert.Equal(t, "eth0", interfaces[0].Name)
	assert.Equal(t, int32(0), interfaces[0].Index)
	assert.Equal(t, []string{"interface:eth0"}, interfaces[0].IDTags)
	assert.Equal(t, "eth1", interfaces[1].Name)
	assert.Equal(t, int32(7), interfaces[1].Index)
	assert.Equal(t, []string{"interface:eth1"}, interfaces[1].IDTags)
}

func TestInterfaceSnapshotComplete(t *testing.T) {
	metadata := config.DefaultOpenConfigMetadata()
	assert.True(t, InterfaceSnapshotComplete(nil, metadata))

	assert.True(t, InterfaceSnapshotComplete([]client.CachedValue{
		{
			Key:   client.CacheKey{Path: "/openconfig/interfaces/interface/state/name", Keys: map[string]string{"name": "eth0"}},
			Entry: client.CacheEntry{Value: "eth0"},
		},
	}, metadata))
}

func TestReportInterfaceStatus(t *testing.T) {
	cfg := &config.CheckConfig{
		Instance: config.InstanceConfig{Address: "10.0.0.5"},
		Profile:  config.ProfileDefinition{Name: "interface-stats"},
	}
	snapshot := []client.CachedValue{
		{
			Key:   client.CacheKey{Path: "/openconfig/interfaces/interface/state/name", Keys: map[string]string{"name": "Ethernet1"}},
			Entry: client.CacheEntry{Value: "Ethernet1"},
		},
		{
			Key:   client.CacheKey{Path: "/openconfig/interfaces/interface/state/description", Keys: map[string]string{"name": "Ethernet1"}},
			Entry: client.CacheEntry{Value: "uplink"},
		},
		{
			Key:   client.CacheKey{Path: "/openconfig/interfaces/interface/state/admin-status", Keys: map[string]string{"name": "Ethernet1"}},
			Entry: client.CacheEntry{Value: "UP"},
		},
		{
			Key:   client.CacheKey{Path: "/openconfig/interfaces/interface/state/oper-status", Keys: map[string]string{"name": "Ethernet1"}},
			Entry: client.CacheEntry{Value: "UP"},
		},
		{
			Key:   client.CacheKey{Path: "/openconfig/interfaces/interface/state/ifindex", Keys: map[string]string{"name": "Ethernet1"}},
			Entry: client.CacheEntry{Value: int32(42)},
		},
	}

	mockSender := mocksender.NewMockSender(t, checkid.ID("gnmi"))
	mockSender.SetupAcceptAll()

	require.NoError(t, ReportInterfaceStatus(mockSender, cfg, snapshot))
	mockSender.AssertMetric(t, "Gauge", interfaceStatusMetric, 1, "", []string{
		"status:up",
		"admin_status:up",
		"oper_status:up",
		"interface:Ethernet1",
		"interface_alias:uplink",
		"device_namespace:default",
		"device_ip:10.0.0.5",
		"device_id:default:10.0.0.5",
		"snmp_device:10.0.0.5",
		"integration_source:gnmi",
		"dd.internal.resource:ndm_interface:default:10.0.0.5:gnmi-Ethernet1",
	})
}

func TestReportMetadataSubmitsEvent(t *testing.T) {
	cfg := &config.CheckConfig{
		Instance: config.InstanceConfig{Address: "10.0.0.5"},
		Profile:  config.ProfileDefinition{Name: "interface-stats"},
	}
	snapshot := []client.CachedValue{
		{Key: client.CacheKey{Path: config.DefaultOpenConfigMetadata().Device.Hostname}, Entry: client.CacheEntry{Value: "router-1"}},
		{
			Key:   client.CacheKey{Path: "/openconfig/interfaces/interface/state/name", Keys: map[string]string{"name": "Ethernet1"}},
			Entry: client.CacheEntry{Value: "Ethernet1"},
		},
		{
			Key:   client.CacheKey{Path: "/openconfig/interfaces/interface/state/description", Keys: map[string]string{"name": "Ethernet1"}},
			Entry: client.CacheEntry{Value: "uplink"},
		},
		{
			Key:   client.CacheKey{Path: "/openconfig/interfaces/interface/state/admin-status", Keys: map[string]string{"name": "Ethernet1"}},
			Entry: client.CacheEntry{Value: "UP"},
		},
		{
			Key:   client.CacheKey{Path: "/openconfig/interfaces/interface/state/oper-status", Keys: map[string]string{"name": "Ethernet1"}},
			Entry: client.CacheEntry{Value: "UP"},
		},
		{
			Key:   client.CacheKey{Path: "/openconfig/interfaces/interface/state/ifindex", Keys: map[string]string{"name": "Ethernet1"}},
			Entry: client.CacheEntry{Value: int32(42)},
		},
	}

	mockSender := mocksender.NewMockSender(t, checkid.ID("gnmi"))
	mockSender.SetupAcceptAll()

	sent, err := ReportMetadata(mockSender, cfg, snapshot, time.Unix(123, 0))
	require.NoError(t, err)
	require.True(t, sent)

	mockSender.AssertCalled(t, "EventPlatformEvent", mock.AnythingOfType("[]uint8"), "network-devices-metadata")

	var rawEvent []byte
	for _, call := range mockSender.Calls {
		if call.Method == "EventPlatformEvent" {
			rawEvent = call.Arguments[0].([]byte)
			break
		}
	}
	require.NotEmpty(t, rawEvent)

	var metadata devicemetadata.NetworkDevicesMetadata
	require.NoError(t, json.Unmarshal(rawEvent, &metadata))
	assert.Equal(t, "default", metadata.Namespace)
	assert.Equal(t, "gnmi", string(metadata.Integration))
	assert.Equal(t, int64(123), metadata.CollectTimestamp)
	require.Len(t, metadata.Devices, 1)
	assert.Equal(t, "default:10.0.0.5", metadata.Devices[0].ID)
	assert.Equal(t, "10.0.0.5", metadata.Devices[0].IPAddress)
	assert.Equal(t, devicemetadata.DeviceStatusReachable, metadata.Devices[0].Status)
	assert.Equal(t, "router-1", metadata.Devices[0].Name)
	assert.Equal(t, "gnmi", metadata.Devices[0].Integration)
	require.Len(t, metadata.Interfaces, 1)
	assert.Equal(t, "default:10.0.0.5", metadata.Interfaces[0].DeviceID)
	assert.Equal(t, []string{"interface:Ethernet1"}, metadata.Interfaces[0].IDTags)
	assert.Equal(t, int32(42), metadata.Interfaces[0].Index)
	assert.Equal(t, "Ethernet1", metadata.Interfaces[0].Name)
	// The backend keys interfaces by <device_id>:<raw_id_type>-<raw_id> only when
	// the interface itself carries a raw-ID integration.
	assert.Equal(t, "gnmi", metadata.Interfaces[0].Integration)
	assert.Equal(t, "gnmi", metadata.Interfaces[0].RawIDType)
	assert.Equal(t, "Ethernet1", metadata.Interfaces[0].RawID)
	assert.Equal(t, "uplink", metadata.Interfaces[0].Description)
	assert.Equal(t, devicemetadata.AdminStatusUp, metadata.Interfaces[0].AdminStatus)
	assert.Equal(t, devicemetadata.OperStatusUp, metadata.Interfaces[0].OperStatus)
}

func TestBuildIPAddressMetadata(t *testing.T) {
	metadata := config.DefaultOpenConfigMetadata()
	deviceID := "default:router-1"
	snapshot := []client.CachedValue{
		{
			Key: client.CacheKey{
				Path: metadata.Interface.IfIndex,
				Keys: map[string]string{"name": "Ethernet1"},
			},
			Entry: client.CacheEntry{Value: int32(42)},
		},
		{
			Key: client.CacheKey{
				Path: metadata.IPAddress.IP,
				Keys: map[string]string{"name": "Ethernet1", "index": "0", "ip": "10.1.1.1"},
			},
			Entry: client.CacheEntry{Value: "10.1.1.1"},
		},
		{
			Key: client.CacheKey{
				Path: metadata.IPAddress.PrefixLength,
				Keys: map[string]string{"name": "Ethernet1", "index": "0", "ip": "10.1.1.1"},
			},
			Entry: client.CacheEntry{Value: int32(24)},
		},
	}
	interfaces := buildInterfaceMetadata(deviceID, metadata, snapshot, nil)
	require.Len(t, interfaces, 1)
	assert.Equal(t, int32(42), interfaces[0].Index)

	ipAddresses := buildIPAddressMetadata(deviceID, metadata, interfaces, snapshot)
	require.Len(t, ipAddresses, 1)
	assert.Equal(t, "default:router-1:gnmi-Ethernet1", ipAddresses[0].InterfaceID)
	assert.Equal(t, "10.1.1.1", ipAddresses[0].IPAddress)
	assert.Equal(t, int32(24), ipAddresses[0].Prefixlen)
}

func TestBuildIPAddressMetadataExactPathPrecedence(t *testing.T) {
	for _, tt := range []struct {
		name        string
		ipv6        bool
		exactIP     any
		aliasIP     any
		exactPrefix any
		aliasPrefix any
		wantIP      string
		wantPrefix  int32
	}{
		{name: "exact prefix", exactIP: "10.1.1.1", aliasIP: "10.1.1.1", exactPrefix: 24, aliasPrefix: 30, wantIP: "10.1.1.1", wantPrefix: 24},
		{name: "exact IP", exactIP: "10.1.1.1", aliasIP: "10.1.1.2", exactPrefix: 24, aliasPrefix: 30, wantIP: "10.1.1.1", wantPrefix: 24},
		{name: "zero prefix", exactIP: "10.1.1.1", aliasIP: "10.1.1.1", exactPrefix: 0, aliasPrefix: 30, wantIP: "10.1.1.1"},
		{name: "IPv6 exact fields", ipv6: true, exactIP: "2001:db8::1", aliasIP: "2001:db8::2", exactPrefix: 64, aliasPrefix: 96, wantIP: "2001:db8::1", wantPrefix: 64},
		{name: "IPv6 zero prefix", ipv6: true, exactIP: "2001:db8::1", aliasIP: "2001:db8::1", exactPrefix: 0, aliasPrefix: 96, wantIP: "2001:db8::1"},
		{name: "alias prefix with exact IP", exactIP: "10.1.1.1", aliasIP: "10.1.1.2", aliasPrefix: 30, wantIP: "10.1.1.1", wantPrefix: 30},
		{name: "alias IP with exact prefix", aliasIP: "10.1.1.1", exactPrefix: 24, aliasPrefix: 30, wantIP: "10.1.1.1", wantPrefix: 24},
		{name: "unparseable exact prefix", exactIP: "10.1.1.1", aliasIP: "10.1.1.1", exactPrefix: "invalid", aliasPrefix: 30, wantIP: "10.1.1.1", wantPrefix: 30},
		{name: "empty exact IP uses address key", exactIP: "", aliasIP: "10.1.1.2", exactPrefix: 24, aliasPrefix: 30, wantIP: "10.1.1.1", wantPrefix: 24},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for _, reverse := range []bool{false, true} {
				order := "exact first"
				if reverse {
					order = "alias first"
				}
				t.Run(order, func(t *testing.T) {
					metadata := config.DefaultOpenConfigMetadata()
					family, address := "ipv4", "10.1.1.1"
					if tt.ipv6 {
						family, address = "ipv6", "2001:db8::1"
					}
					path := "/interfaces/interface/subinterfaces/subinterface/" + family + "/addresses/address/state/"
					keyedPath := "/interfaces/interface[name=Ethernet1]/subinterfaces/subinterface[index=0]/" + family + "/addresses/address[ip=" + address + "]/state/"
					if tt.ipv6 {
						metadata.IPAddress.IPv6 = "openconfig:" + path + "ip"
						metadata.IPAddress.IPv6PrefixLength = "openconfig:" + path + "prefix-length"
					} else {
						metadata.IPAddress.IP = "openconfig:" + path + "ip"
						metadata.IPAddress.PrefixLength = "openconfig:" + path + "prefix-length"
					}
					snapshot := []client.CachedValue{
						selectorCachedValue(t, "openconfig:/interfaces/interface[name=Ethernet1]/state/name", "Ethernet1"),
						selectorCachedValue(t, "openconfig:/interfaces/interface[name=Ethernet1]/state/ifindex", 42),
					}
					for _, sample := range []struct {
						origin string
						field  string
						value  any
					}{
						{"openconfig:", "ip", tt.exactIP}, {"", "ip", tt.aliasIP},
						{"openconfig:", "prefix-length", tt.exactPrefix}, {"", "prefix-length", tt.aliasPrefix},
					} {
						if sample.value != nil {
							snapshot = append(snapshot, selectorCachedValue(t, sample.origin+keyedPath+sample.field, sample.value))
						}
					}
					if reverse {
						for i, j := 0, len(snapshot)-1; i < j; i, j = i+1, j-1 {
							snapshot[i], snapshot[j] = snapshot[j], snapshot[i]
						}
					}
					interfaces := buildInterfaceMetadata("default:router", metadata, snapshot, nil)
					require.Len(t, interfaces, 1)
					require.EqualValues(t, 42, interfaces[0].Index)
					addresses := buildIPAddressMetadata("default:router", metadata, interfaces, snapshot)
					require.Equal(t, []devicemetadata.IPAddressMetadata{{
						InterfaceID: "default:router:gnmi-Ethernet1", IPAddress: tt.wantIP, Prefixlen: tt.wantPrefix,
					}}, addresses)
				})
			}
		})
	}
}

func TestBuildIPAddressMetadataSelectorIsolation(t *testing.T) {
	root := "/interfaces/interface/subinterfaces/subinterface[index=0]/ipv4/addresses/address/state/"
	metadata := config.DefaultOpenConfigMetadata()
	metadata.IPAddress.IP = "openconfig:" + root + "ip"
	metadata.IPAddress.PrefixLength = "openconfig:" + root + "prefix-length"
	interfaces := []devicemetadata.InterfaceMetadata{{Name: "Ethernet1"}}
	for _, path := range []string{
		"native:/interfaces/interface[name=Ethernet1]/subinterfaces/subinterface[index=0]/ipv4/addresses/address[ip=10.1.1.1]/state/",
		"openconfig:/interfaces/interface[name=Ethernet1]/subinterfaces[index=0]/subinterface/ipv4/addresses/address[ip=10.1.1.1]/state/",
	} {
		t.Run(path, func(t *testing.T) {
			snapshot := []client.CachedValue{
				selectorCachedValue(t, path+"ip", "10.1.1.1"),
				selectorCachedValue(t, path+"prefix-length", 30),
			}
			assert.Empty(t, buildIPAddressMetadata("default:router", metadata, interfaces, snapshot))
			snapshot = append(snapshot,
				selectorCachedValue(t, "openconfig:/interfaces/interface[name=Ethernet1]/subinterfaces/subinterface[index=0]/ipv4/addresses/address[ip=10.1.1.1]/state/ip", "10.1.1.1"),
				selectorCachedValue(t, "openconfig:/interfaces/interface[name=Ethernet1]/subinterfaces/subinterface[index=0]/ipv4/addresses/address[ip=10.1.1.1]/state/prefix-length", 24),
			)
			assert.Equal(t, []devicemetadata.IPAddressMetadata{{
				InterfaceID: "default:router:gnmi-Ethernet1", IPAddress: "10.1.1.1", Prefixlen: 24,
			}}, buildIPAddressMetadata("default:router", metadata, interfaces, snapshot))
		})
	}
}

func TestBuildIPAddressMetadataWithoutIfIndex(t *testing.T) {
	metadata := config.DefaultOpenConfigMetadata()
	deviceID := "default:router-1"
	snapshot := []client.CachedValue{
		{Key: client.CacheKey{Path: metadata.Interface.Name, Keys: map[string]string{"name": "Ethernet1"}}, Entry: client.CacheEntry{Value: "Ethernet1"}},
		{Key: client.CacheKey{Path: metadata.IPAddress.IP, Keys: map[string]string{"name": "Ethernet1", "index": "0", "ip": "10.1.1.1"}}, Entry: client.CacheEntry{Value: "10.1.1.1"}},
	}
	interfaces := buildInterfaceMetadata(deviceID, metadata, snapshot, nil)
	require.Len(t, interfaces, 1)
	assert.Zero(t, interfaces[0].Index)

	addresses := buildIPAddressMetadata(deviceID, metadata, interfaces, snapshot)
	require.Len(t, addresses, 1)
	assert.Equal(t, buildInterfaceID(deviceID, interfaces[0].RawIDType, interfaces[0].RawID), addresses[0].InterfaceID)
	assert.Equal(t, "10.1.1.1", addresses[0].IPAddress)
}

func TestBuildIPAddressMetadataUsesConfiguredKeyNames(t *testing.T) {
	metadata := config.DefaultOpenConfigMetadata()
	metadata.Interface.Keys = map[string]string{"interface": "if_name"}
	metadata.IPAddress.Keys = map[string]string{
		"interface":    "if_name",
		"subinterface": "subif_id",
		"address":      "address",
	}
	deviceID := "default:router-1"
	interfaces := []devicemetadata.InterfaceMetadata{{DeviceID: deviceID, Index: 42, Name: "Ethernet1"}}
	snapshot := []client.CachedValue{
		{
			Key: client.CacheKey{
				Path: "/interfaces/interface/subinterfaces/subinterface/ipv4/addresses/address/state/ip",
				Keys: map[string]string{"if_name": "Ethernet1", "subif_id": "0", "address": "10.1.1.1"},
			},
			Entry: client.CacheEntry{Value: ""},
		},
		{
			Key: client.CacheKey{
				Path: "/interfaces/interface/subinterfaces/subinterface/ipv4/addresses/address/state/prefix-length",
				Keys: map[string]string{"if_name": "Ethernet1", "subif_id": "0", "address": "10.1.1.1"},
			},
			Entry: client.CacheEntry{Value: int32(24)},
		},
		{
			Key: client.CacheKey{
				Path: "/interfaces/interface/subinterfaces/subinterface/ipv4/addresses/address/state/ip",
				Keys: map[string]string{"if_name": "Ethernet1", "subif_id": "0", "address": "10.1.1.2"},
			},
			Entry: client.CacheEntry{Value: "10.1.1.2"},
		},
		{
			Key: client.CacheKey{
				Path: "/interfaces/interface/subinterfaces/subinterface/ipv4/addresses/address/state/prefix-length",
				Keys: map[string]string{"if_name": "Ethernet1", "subif_id": "0", "address": "10.1.1.2"},
			},
			Entry: client.CacheEntry{Value: int32(25)},
		},
	}

	ipAddresses := buildIPAddressMetadata(deviceID, metadata, interfaces, snapshot)
	require.Len(t, ipAddresses, 2)
	assert.Equal(t, "10.1.1.1", ipAddresses[0].IPAddress)
	assert.Equal(t, int32(24), ipAddresses[0].Prefixlen)
	assert.Equal(t, "10.1.1.2", ipAddresses[1].IPAddress)
	assert.Equal(t, int32(25), ipAddresses[1].Prefixlen)
}

func TestBuildIPAddressMetadataIncludesIPv6(t *testing.T) {
	metadata := config.DefaultOpenConfigMetadata()
	deviceID := "default:router-1"
	snapshot := []client.CachedValue{
		{
			Key: client.CacheKey{
				Path: metadata.Interface.IfIndex,
				Keys: map[string]string{"name": "Ethernet1"},
			},
			Entry: client.CacheEntry{Value: int32(42)},
		},
		{
			Key: client.CacheKey{
				Path: metadata.IPAddress.IP,
				Keys: map[string]string{"name": "Ethernet1", "index": "0", "ip": "10.1.1.1"},
			},
			Entry: client.CacheEntry{Value: "10.1.1.1"},
		},
		{
			Key: client.CacheKey{
				Path: metadata.IPAddress.PrefixLength,
				Keys: map[string]string{"name": "Ethernet1", "index": "0", "ip": "10.1.1.1"},
			},
			Entry: client.CacheEntry{Value: int32(24)},
		},
		{
			Key: client.CacheKey{
				Path: metadata.IPAddress.IPv6,
				Keys: map[string]string{"name": "Ethernet1", "index": "0", "ip": "2001:db8::1"},
			},
			Entry: client.CacheEntry{Value: "2001:db8::1"},
		},
		{
			Key: client.CacheKey{
				Path: metadata.IPAddress.IPv6PrefixLength,
				Keys: map[string]string{"name": "Ethernet1", "index": "0", "ip": "2001:db8::1"},
			},
			Entry: client.CacheEntry{Value: int32(64)},
		},
	}
	interfaces := buildInterfaceMetadata(deviceID, metadata, snapshot, nil)

	ipAddresses := buildIPAddressMetadata(deviceID, metadata, interfaces, snapshot)
	require.Len(t, ipAddresses, 2)
	assert.Equal(t, "default:router-1:gnmi-Ethernet1", ipAddresses[0].InterfaceID)
	assert.Equal(t, "10.1.1.1", ipAddresses[0].IPAddress)
	assert.Equal(t, int32(24), ipAddresses[0].Prefixlen)
	assert.Equal(t, "default:router-1:gnmi-Ethernet1", ipAddresses[1].InterfaceID)
	assert.Equal(t, "2001:db8::1", ipAddresses[1].IPAddress)
	assert.Equal(t, int32(64), ipAddresses[1].Prefixlen)
}

func TestBuildIPAddressMetadataIPv6Only(t *testing.T) {
	metadata := config.DefaultOpenConfigMetadata()
	deviceID := "default:router-1"
	snapshot := []client.CachedValue{
		{
			Key:   client.CacheKey{Path: metadata.Interface.Name, Keys: map[string]string{"name": "Ethernet1"}},
			Entry: client.CacheEntry{Value: "Ethernet1"},
		},
		{
			Key: client.CacheKey{
				Path: metadata.IPAddress.IPv6,
				Keys: map[string]string{"name": "Ethernet1", "index": "0", "ip": "2001:db8::1"},
			},
			Entry: client.CacheEntry{Value: "2001:db8::1"},
		},
		{
			Key: client.CacheKey{
				Path: metadata.IPAddress.IPv6PrefixLength,
				Keys: map[string]string{"name": "Ethernet1", "index": "0", "ip": "2001:db8::1"},
			},
			Entry: client.CacheEntry{Value: int32(64)},
		},
	}
	interfaces := buildInterfaceMetadata(deviceID, metadata, snapshot, nil)

	ipAddresses := buildIPAddressMetadata(deviceID, metadata, interfaces, snapshot)
	require.Len(t, ipAddresses, 1)
	assert.Equal(t, "default:router-1:gnmi-Ethernet1", ipAddresses[0].InterfaceID)
	assert.Equal(t, "2001:db8::1", ipAddresses[0].IPAddress)
	assert.Equal(t, int32(64), ipAddresses[0].Prefixlen)
}

func TestBuildIPAddressMetadataValidatesIPv6FamilyAndPrefix(t *testing.T) {
	metadata := config.DefaultOpenConfigMetadata()
	interfaces := []devicemetadata.InterfaceMetadata{{DeviceID: "default:router-1", Index: 42, Name: "Ethernet1"}}
	tests := []struct {
		name        string
		address     string
		prefix      int32
		want        bool
		wantAddress string
	}{
		{name: "invalid address", address: "not-an-ip", prefix: 64},
		{name: "IPv4 on IPv6 path", address: "10.1.1.1", prefix: 64},
		{name: "negative prefix", address: "2001:db8::1", prefix: -1},
		{name: "oversized prefix", address: "2001:db8::1", prefix: 129},
		{name: "canonical IPv6", address: "2001:0db8:0:0:0:0:0:1", prefix: 64, want: true, wantAddress: "2001:db8::1"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			keys := map[string]string{"name": "Ethernet1", "index": "0", "ip": tt.address}
			snapshot := []client.CachedValue{
				{Key: client.CacheKey{Path: metadata.IPAddress.IPv6, Keys: keys}, Entry: client.CacheEntry{Value: tt.address}},
				{Key: client.CacheKey{Path: metadata.IPAddress.IPv6PrefixLength, Keys: keys}, Entry: client.CacheEntry{Value: tt.prefix}},
			}

			addresses := buildIPAddressMetadata("default:router-1", metadata, interfaces, snapshot)
			if !tt.want {
				assert.Empty(t, addresses)
				return
			}
			require.Len(t, addresses, 1)
			assert.Equal(t, tt.wantAddress, addresses[0].IPAddress)
			assert.Equal(t, tt.prefix, addresses[0].Prefixlen)
		})
	}
}

func TestReportMetadataIncludesIPAddresses(t *testing.T) {
	cfg := &config.CheckConfig{
		Instance: config.InstanceConfig{Address: "10.0.0.5"},
		Profile:  config.ProfileDefinition{Name: "interface-stats"},
	}
	metadata := config.DefaultOpenConfigMetadata()
	snapshot := []client.CachedValue{
		{Key: client.CacheKey{Path: metadata.Device.Hostname}, Entry: client.CacheEntry{Value: "router-1"}},
		{
			Key:   client.CacheKey{Path: metadata.Interface.Name, Keys: map[string]string{"name": "Ethernet1"}},
			Entry: client.CacheEntry{Value: "Ethernet1"},
		},
		{
			Key:   client.CacheKey{Path: metadata.Interface.IfIndex, Keys: map[string]string{"name": "Ethernet1"}},
			Entry: client.CacheEntry{Value: int32(42)},
		},
		{
			Key: client.CacheKey{
				Path: metadata.IPAddress.IP,
				Keys: map[string]string{"name": "Ethernet1", "index": "0", "ip": "10.1.1.1"},
			},
			Entry: client.CacheEntry{Value: "10.1.1.1"},
		},
		{
			Key: client.CacheKey{
				Path: metadata.IPAddress.PrefixLength,
				Keys: map[string]string{"name": "Ethernet1", "index": "0", "ip": "10.1.1.1"},
			},
			Entry: client.CacheEntry{Value: int32(24)},
		},
	}

	mockSender := mocksender.NewMockSender(t, checkid.ID("gnmi"))
	mockSender.SetupAcceptAll()

	sent, err := ReportMetadata(mockSender, cfg, snapshot, time.Unix(123, 0))
	require.NoError(t, err)
	require.True(t, sent)

	var rawEvent []byte
	for _, call := range mockSender.Calls {
		if call.Method == "EventPlatformEvent" {
			rawEvent = call.Arguments[0].([]byte)
		}
	}
	require.NotEmpty(t, rawEvent)

	var payload devicemetadata.NetworkDevicesMetadata
	require.NoError(t, json.Unmarshal(rawEvent, &payload))
	require.Len(t, payload.IPAddresses, 1)
	assert.Equal(t, "default:10.0.0.5:gnmi-Ethernet1", payload.IPAddresses[0].InterfaceID)
	assert.Equal(t, "10.1.1.1", payload.IPAddresses[0].IPAddress)
	assert.Equal(t, int32(24), payload.IPAddresses[0].Prefixlen)
}

func TestReportMetadataSkipsEmptyPayload(t *testing.T) {
	cfg := &config.CheckConfig{
		Instance: config.InstanceConfig{Address: "10.0.0.5"},
		Profile:  config.ProfileDefinition{Name: "interface-stats"},
	}

	mockSender := mocksender.NewMockSender(t, checkid.ID("gnmi"))
	mockSender.SetupAcceptAll()

	sent, err := ReportMetadata(mockSender, cfg, nil, time.Unix(123, 0))
	require.NoError(t, err)
	require.False(t, sent)
	mockSender.AssertNotCalled(t, "EventPlatformEvent", mock.Anything, mock.Anything)
}

func TestVRFParentMetadataDescriptionAndStatus(t *testing.T) {
	base := "native:/vrfs/vrf[vrf-id=blue]/interfaces/interface/state/"
	metadata := config.MetadataConfig{Interface: config.InterfaceMetadataConfig{
		Keys: map[string]string{"interface": "name"}, Name: base + "name", Description: base + "description", AdminStatus: base + "admin-status", OperStatus: base + "oper-status",
	}}
	var snapshot []client.CachedValue
	for field, value := range map[string]string{"name": "eth0", "description": "uplink", "admin-status": "UP", "oper-status": "UP"} {
		snapshot = append(snapshot, selectorCachedValue(t, "native:/vrfs/vrf[vrf-id=blue]/interfaces/interface[name=eth0]/state/"+field, value))
		snapshot = append(snapshot, selectorCachedValue(t, "native:/vrfs/vrf[vrf-id=red]/interfaces/interface[name=eth0]/state/"+field, "wrong-vrf"))
	}
	interfaces := buildInterfaceMetadata("default:router", metadata, snapshot, nil)
	require.Len(t, interfaces, 1)
	require.Equal(t, "uplink", interfaces[0].Description)
	require.Equal(t, devicemetadata.AdminStatusUp, interfaces[0].AdminStatus)
	require.Equal(t, devicemetadata.OperStatusUp, interfaces[0].OperStatus)
}

func TestSoftwareOnlyComponentMetadataFallback(t *testing.T) {
	metadata := config.DefaultOpenConfigMetadata()
	metadata.Device.SoftwareVersion = "openconfig:/components/component/state/software-version"
	cfg := &config.CheckConfig{Profile: config.ProfileDefinition{Metadata: metadata}}
	snapshot := []client.CachedValue{
		selectorCachedValue(t, "openconfig:/components/component[name=Chassis]/state/software-version", "1.2.3"),
		selectorCachedValue(t, "native:/components/component[name=Chassis]/state/software-version", "wrong-origin"),
	}
	device := buildDeviceMetadata("default:router", cfg, snapshot, nil)
	require.Equal(t, "1.2.3", device.OsVersion)
}

func TestQualifiedOpenConfigMetadataSelectorsMatchUnqualifiedSamples(t *testing.T) {
	root := "openconfig:/openconfig-interfaces:interfaces/interface"
	metadata := config.MetadataConfig{
		Interface: config.InterfaceMetadataConfig{Keys: map[string]string{"interface": "name"},
			Name: root + "/state/name", Description: root + "/state/description", IfIndex: root + "/state/ifindex",
		},
		IPAddress: config.IPAddressMetadataConfig{
			IP:           root + "/subinterfaces/subinterface/ipv4/addresses/address/state/ip",
			PrefixLength: root + "/subinterfaces/subinterface/ipv4/addresses/address/state/prefix-length",
		},
	}
	snapshot := []client.CachedValue{
		selectorCachedValue(t, "openconfig:/interfaces/interface[name=eth0]/state/name", "eth0"),
		selectorCachedValue(t, "openconfig:/interfaces/interface[name=eth0]/state/description", "uplink"),
		selectorCachedValue(t, "openconfig:/interfaces/interface[name=eth0]/state/ifindex", 7),
		selectorCachedValue(t, "openconfig:/interfaces/interface[name=eth0]/subinterfaces/subinterface[index=0]/ipv4/addresses/address[ip=192.0.2.1]/state/ip", "192.0.2.1"),
		selectorCachedValue(t, "openconfig:/interfaces/interface[name=eth0]/subinterfaces/subinterface[index=0]/ipv4/addresses/address[ip=192.0.2.1]/state/prefix-length", 24),
		selectorCachedValue(t, "native:/openconfig-interfaces:interfaces/interface[name=eth0]/state/description", "wrong-origin"),
	}
	interfaces := buildInterfaceMetadata("default:router", metadata, snapshot, nil)
	require.Len(t, interfaces, 1)
	require.Equal(t, "uplink", interfaces[0].Description)
	require.EqualValues(t, 7, interfaces[0].Index)
	addresses := buildIPAddressMetadata("default:router", metadata, interfaces, snapshot)
	require.Len(t, addresses, 1)
	require.Equal(t, "192.0.2.1", addresses[0].IPAddress)
	require.EqualValues(t, 24, addresses[0].Prefixlen)
}
