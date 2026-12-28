// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package report

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/network-devices/gnmi/client"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/network-devices/gnmi/config"
	devicemetadata "github.com/DataDog/datadog-agent/pkg/networkdevice/metadata"
)

func TestBuildTopologyLinks(t *testing.T) {
	topology := config.DefaultOpenConfigLLDP()
	deviceID := "default:10.0.0.5"
	keys := map[string]string{"name": "eth0", "id": "1"}
	snapshot := []client.CachedValue{
		{Key: client.CacheKey{Path: topology.LLDP.ChassisIDType, Keys: keys}, Entry: client.CacheEntry{Value: "MAC_ADDRESS"}},
		{Key: client.CacheKey{Path: topology.LLDP.ChassisID, Keys: keys}, Entry: client.CacheEntry{Value: "00:aa:bb:cc:dd:ee"}},
		{Key: client.CacheKey{Path: topology.LLDP.PortIDType, Keys: keys}, Entry: client.CacheEntry{Value: "INTERFACE_NAME"}},
		{Key: client.CacheKey{Path: topology.LLDP.PortID, Keys: keys}, Entry: client.CacheEntry{Value: "Gi0/1"}},
		{Key: client.CacheKey{Path: topology.LLDP.SystemName, Keys: keys}, Entry: client.CacheEntry{Value: "remote-switch"}},
		{Key: client.CacheKey{Path: topology.LLDP.ManagementAddress, Keys: keys}, Entry: client.CacheEntry{Value: "10.0.0.9"}},
	}

	interfaces := []devicemetadata.InterfaceMetadata{
		{
			DeviceID: deviceID,
			Index:    1,
			Name:     "eth0",
		},
	}

	links := buildTopologyLinks("default", deviceID, topology, snapshot, interfaces)
	require.Len(t, links, 1)
	assert.Equal(t, deviceID+":eth0.00:aa:bb:cc:dd:ee", links[0].ID)
	assert.Equal(t, topologyLinkSourceTypeLLDP, links[0].SourceType)
	assert.Equal(t, "gnmi", links[0].Integration)
	require.NotNil(t, links[0].Remote)
	assert.Equal(t, "default:10.0.0.9", links[0].Remote.Device.DDID)
	assert.Equal(t, "remote-switch", links[0].Remote.Device.Name)
	assert.Equal(t, "mac_address", links[0].Remote.Device.IDType)
	assert.Equal(t, "00:aa:bb:cc:dd:ee", links[0].Remote.Device.ID)
	assert.Equal(t, "10.0.0.9", links[0].Remote.Device.IPAddress)
	assert.Equal(t, "interface_name", links[0].Remote.Interface.IDType)
	assert.Equal(t, "Gi0/1", links[0].Remote.Interface.ID)
	require.NotNil(t, links[0].Local)
	assert.Equal(t, deviceID+":gnmi-eth0", links[0].Local.Interface.DDID)
	assert.Equal(t, "eth0", links[0].Local.Interface.ID)
}

func TestBuildTopologyLinksSRLinuxStyle(t *testing.T) {
	topology := config.DefaultOpenConfigLLDP()
	deviceID := "default:srl2"
	keys := map[string]string{"id": "1A:E1:02:FF:00:00", "name": "ethernet-1/1"}
	snapshot := []client.CachedValue{
		{Key: client.CacheKey{Path: topology.LLDP.ChassisIDType, Keys: keys}, Entry: client.CacheEntry{Value: "MAC_ADDRESS"}},
		{Key: client.CacheKey{Path: topology.LLDP.ChassisID, Keys: keys}, Entry: client.CacheEntry{Value: "1A:E1:02:FF:00:00"}},
		{Key: client.CacheKey{Path: topology.LLDP.PortIDType, Keys: keys}, Entry: client.CacheEntry{Value: "INTERFACE_NAME"}},
		{Key: client.CacheKey{Path: topology.LLDP.PortID, Keys: keys}, Entry: client.CacheEntry{Value: "ethernet-1/1"}},
		{Key: client.CacheKey{Path: topology.LLDP.SystemName, Keys: keys}, Entry: client.CacheEntry{Value: "srl1"}},
		{Key: client.CacheKey{Path: topology.LLDP.SystemDescription, Keys: keys}, Entry: client.CacheEntry{Value: "SRLinux srl1"}},
	}

	interfaces := []devicemetadata.InterfaceMetadata{
		{
			DeviceID: deviceID,
			Index:    9,
			Name:     "ethernet-1/1",
		},
	}

	links := buildTopologyLinks("default", deviceID, topology, snapshot, interfaces)
	require.Len(t, links, 1)
	assert.Equal(t, deviceID+":ethernet-1/1.1a:e1:02:ff:00:00", links[0].ID)
	require.NotNil(t, links[0].Remote)
	assert.Empty(t, links[0].Remote.Device.DDID)
	assert.Equal(t, "srl1", links[0].Remote.Device.Name)
	assert.Equal(t, "1a:e1:02:ff:00:00", links[0].Remote.Device.ID)
	assert.Equal(t, links[0].Remote.Device.ID, strings.TrimPrefix(links[0].ID, deviceID+":ethernet-1/1."))
	require.NotNil(t, links[0].Local)
	assert.Equal(t, deviceID+":gnmi-ethernet-1/1", links[0].Local.Interface.DDID)
	assert.Equal(t, "ethernet-1/1", links[0].Local.Interface.ID)
}

func TestBuildTopologyLinksRemoteDDIDMatchesDeviceIDForManagementIP(t *testing.T) {
	topology := config.DefaultOpenConfigLLDP()
	localDeviceID := "default:127.0.0.1"
	remoteConfigAddress := "10.0.0.9"
	remoteDeviceID := buildDeviceIDFromConfigAddress(defaultDeviceNamespace, remoteConfigAddress)
	keys := map[string]string{"name": "ethernet-1/1", "id": "1"}
	snapshot := []client.CachedValue{
		{Key: client.CacheKey{Path: topology.LLDP.ChassisIDType, Keys: keys}, Entry: client.CacheEntry{Value: "MAC_ADDRESS"}},
		{Key: client.CacheKey{Path: topology.LLDP.ChassisID, Keys: keys}, Entry: client.CacheEntry{Value: "00:11:22:33:44:55"}},
		{Key: client.CacheKey{Path: topology.LLDP.PortIDType, Keys: keys}, Entry: client.CacheEntry{Value: "INTERFACE_NAME"}},
		{Key: client.CacheKey{Path: topology.LLDP.PortID, Keys: keys}, Entry: client.CacheEntry{Value: "ethernet-1/1"}},
		{Key: client.CacheKey{Path: topology.LLDP.SystemName, Keys: keys}, Entry: client.CacheEntry{Value: "srl1"}},
		{Key: client.CacheKey{Path: topology.LLDP.ManagementAddress, Keys: keys}, Entry: client.CacheEntry{Value: "10.0.0.9"}},
	}

	links := buildTopologyLinks("default", localDeviceID, topology, snapshot, nil)
	require.Len(t, links, 1)
	require.NotNil(t, links[0].Remote)

	assert.Equal(t, remoteDeviceID, links[0].Remote.Device.DDID)
	assert.Equal(t, remoteDeviceID, buildDeviceID(&config.CheckConfig{
		Instance: config.InstanceConfig{Address: remoteConfigAddress},
	}))
	assert.Equal(t, "10.0.0.9", links[0].Remote.Device.IPAddress)
}

func TestBuildTopologyLinksRemoteDDIDEmptyForHostnameManagementAddress(t *testing.T) {
	topology := config.DefaultOpenConfigLLDP()
	keys := map[string]string{"name": "ethernet-1/1", "id": "1"}
	snapshot := []client.CachedValue{
		{Key: client.CacheKey{Path: topology.LLDP.ChassisIDType, Keys: keys}, Entry: client.CacheEntry{Value: "MAC_ADDRESS"}},
		{Key: client.CacheKey{Path: topology.LLDP.ChassisID, Keys: keys}, Entry: client.CacheEntry{Value: "00:11:22:33:44:55"}},
		{Key: client.CacheKey{Path: topology.LLDP.ManagementAddress, Keys: keys}, Entry: client.CacheEntry{Value: "srl1"}},
	}

	links := buildTopologyLinks("default", "default:127.0.0.1", topology, snapshot, nil)
	require.Len(t, links, 1)
	require.NotNil(t, links[0].Remote)

	assert.Empty(t, links[0].Remote.Device.DDID)
	assert.Equal(t, "srl1", links[0].Remote.Device.IPAddress)
	assert.NotEqual(t, buildDeviceID(&config.CheckConfig{
		Instance: config.InstanceConfig{Address: "127.0.0.1"},
	}), links[0].Remote.Device.DDID)
}

func TestBuildTopologyLinksDoesNotGuessDDIDFromIPv6(t *testing.T) {
	topology := config.DefaultOpenConfigLLDP()
	keys := map[string]string{"name": "ethernet-1/1", "id": "1"}
	snapshot := []client.CachedValue{
		{Key: client.CacheKey{Path: topology.LLDP.ChassisID, Keys: keys}, Entry: client.CacheEntry{Value: "00:11:22:33:44:55"}},
		{Key: client.CacheKey{Path: topology.LLDP.ManagementAddress, Keys: keys}, Entry: client.CacheEntry{Value: "2001:db8::1"}},
	}

	links := buildTopologyLinks("default", "default:127.0.0.1", topology, snapshot, nil)
	require.Len(t, links, 1)
	require.NotNil(t, links[0].Remote)
	assert.Empty(t, links[0].Remote.Device.DDID)
	assert.Equal(t, "2001:db8::1", links[0].Remote.Device.IPAddress)
}

func TestCanonicalManagementIPAddress(t *testing.T) {
	assert.Equal(t, "10.0.0.9", canonicalManagementIPAddress("10.0.0.9"))
	assert.Equal(t, "10.0.0.9", canonicalManagementIPAddress(" 10.0.0.9 "))
	assert.Empty(t, canonicalManagementIPAddress("2001:db8::1"))
	assert.Empty(t, canonicalManagementIPAddress("srl1"))
	assert.Empty(t, canonicalManagementIPAddress(""))
}

func TestBuildTopologyLinkIDUsesNormalizedChassisID(t *testing.T) {
	linkID := buildTopologyLinkID(
		"default:127.0.0.1",
		"ethernet-1/1",
		"mac_address",
		"1a:e1:02:ff:00:00",
		"1A:E1:02:FF:00:00",
	)
	assert.Equal(t, "default:127.0.0.1:ethernet-1/1.1a:e1:02:ff:00:00", linkID)
}

func TestBuildTopologyLinkIDFallsBackToNormalizedNeighborKey(t *testing.T) {
	linkID := buildTopologyLinkID(
		"default:10.0.0.5",
		"eth0",
		"mac_address",
		"",
		"00:AA:BB:CC:DD:EE",
	)
	assert.Equal(t, "default:10.0.0.5:eth0.00:aa:bb:cc:dd:ee", linkID)
}

func TestBuildTopologyLinksEmptyWhenNoNeighbors(t *testing.T) {
	links := buildTopologyLinks("default", "default:10.0.0.5", config.TopologyConfig{}, nil, nil)
	assert.Nil(t, links)
}

func TestNormalizeLLDPIDType(t *testing.T) {
	assert.Equal(t, "mac_address", normalizeLLDPChassisIDType("openconfig-lldp-types:MAC_ADDRESS"))
	assert.Equal(t, "mac_address", normalizeLLDPChassisIDType("4"))
	assert.Equal(t, "interface_name", normalizeLLDPPortIDType("INTERFACE_NAME"))
	assert.Equal(t, "interface_name", normalizeLLDPPortIDType("5"))
	assert.Equal(t, "mac_address", normalizeLLDPPortIDType("3"))
}

func TestVRFParentTopologyLookup(t *testing.T) {
	base := "native:/vrfs/vrf[vrf-id=blue]/lldp/interfaces/interface/neighbors/neighbor/state/"
	topology := config.TopologyConfig{LLDP: config.LLDPNeighborConfig{
		Keys: map[string]string{"interface": "name", "neighbor": "id"}, ChassisID: base + "chassis-id", SystemName: base + "system-name", PortID: base + "port-id",
	}}
	var snapshot []client.CachedValue
	for field, value := range map[string]string{"chassis-id": "remote-id", "system-name": "remote-host", "port-id": "remote-port"} {
		for _, vrf := range []string{"blue", "red"} {
			v := value
			if vrf == "red" {
				v = "wrong-vrf"
			}
			snapshot = append(snapshot, selectorCachedValue(t, "native:/vrfs/vrf[vrf-id="+vrf+"]/lldp/interfaces/interface[name=eth0]/neighbors/neighbor[id=1]/state/"+field, v))
		}
	}
	links := buildTopologyLinks("default", "default:router", topology, snapshot, nil)
	require.Len(t, links, 1)
	require.Equal(t, "remote-id", links[0].Remote.Device.ID)
	require.Equal(t, "remote-host", links[0].Remote.Device.Name)
	require.Equal(t, "remote-port", links[0].Remote.Interface.ID)
}
