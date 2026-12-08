// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package resources

import (
	"encoding/json"
	"math"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// contractProperty mirrors a gpu_device.yaml property, pinned in testdata.
type contractProperty struct {
	Type       string                      `json:"type"`
	Required   bool                        `json:"required"`
	Enum       []string                    `json:"enum"`
	Items      *contractProperty           `json:"items"`
	Properties map[string]contractProperty `json:"properties"`
}

func TestPublishedDeviceMatchesREDAPLSchema(t *testing.T) {
	data, err := os.ReadFile("testdata/gpu_device_contract.json")
	require.NoError(t, err)
	var contract struct {
		Source           string `json:"source"`
		ResourceType     string `json:"resource_type"`
		HostRelationship struct {
			Source string `json:"source"`
		} `json:"host_relationship"`
		Properties map[string]contractProperty `json:"properties"`
	}
	require.NoError(t, json.Unmarshal(data, &contract))
	require.Contains(t, contract.Properties, "gpu_nvlink_partition")
	require.Equal(t, "string", contract.Properties["gpu_nvlink_partition"].Type)
	require.False(t, contract.Properties["gpu_nvlink_partition"].Required)
	require.NotContains(t, contract.Properties, "nvlink_domain")
	clique := uint32(math.MaxUint32)
	zeroClique := uint32(0)
	numa, slot, tray, module := 0, uint8(0), uint8(255), uint8(7)
	remotePort := int32(0)
	unresolvedRemotePort := int32(12)
	yes, no := true, false
	for _, tc := range []struct {
		name   string
		device Device
	}{
		{name: "required fields", device: Device{UUID: testUUID}},
		{name: "clique zero", device: Device{
			UUID: testUUID, FabricClusterUUID: "01020304-0506-0708-090a-0b0c0d0e0f10", FabricCliqueID: &zeroClique,
			NVLinkPartition: "01020304-0506-0708-090a-0b0c0d0e0f10:0",
		}},
		{name: "all collected fields", device: Device{
			UUID: testUUID, Vendor: "nvidia", Model: "tesla_t4", Architecture: "turing",
			BoardPartNumber: "900-2g183-0000-000", ComputeCapability: "7.5", CoreCount: 2560,
			MemoryTotalBytes: 16 << 30, MemoryBusWidth: 256, BAR1TotalBytes: 256 << 20,
			DriverVersion: "580.1", VirtualizationMode: "none",
			PCIBusID: "0000:01:00.0", PCIDeviceID: "1eb810de", PCISubsystemID: "12a210de",
			PCIePath: &[]string{"0000:00:01.0"}, NUMANode: &numa,
			FabricGUID: "0x0123456789abcdef", FabricClusterUUID: "01020304-0506-0708-090a-0b0c0d0e0f10",
			FabricCliqueID: &clique, NVLinkPartition: "01020304-0506-0708-090a-0b0c0d0e0f10:4294967295",
			NVLinkLinkCount: 18, BoardSerial: "board", ChassisSerial: "chassis",
			SlotNumber: &slot, TrayIndex: &tray, ModuleID: &module, Platform: &Platform{HostID: 1},
			HostLink: &HostLink{
				Protocol: "nvlink_c2c", PCIeMaxGeneration: 6, PCIeGPUMaxGeneration: 6, PCIeMaxWidth: 16,
				PCIeMaxBandwidthBytesPerSecond: 121000000000, C2CLinkCount: 10, C2CMaxBandwidthMbps: 357696,
			},
			GPUPeers: []GPUPeer{{
				UUID:            "gpu-00000000-0000-0000-0000-000000000002",
				P2PCapabilities: &P2PCapabilities{Read: &yes, Write: &no, Atomics: &yes, NVLink: &yes, PCI: &no},
				DirectNVLinks:   []DirectNVLink{{Port: 0, RemotePCIBusID: "0000:19:00.0", Version: "3.1"}},
			}},
			SwitchConnections: []SwitchConnection{{
				Port: 1, NVSwitchUUID: "swx-00000000-0000-0000-0000-000000000000",
				RemoteNVLinkPort: &remotePort, RemotePCIBusID: "0000:cf:00.0", Version: "4.0",
			}},
			UnresolvedNVLinks: []UnresolvedNVLink{{Port: math.MaxInt32, RemoteType: "switch", RemotePCIBusID: "0000:80:00.0", RemotePort: &unresolvedRemotePort, Version: "4.0"}},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sender := &recordingSender{}
			device := tc.device
			device.Hostname = "canonical-host"
			device.UUID = strings.ToLower(device.UUID)
			bp, err := NewBaseProvider[Device](TypeGPUDevice, Options{TTL: 15 * time.Minute, MaxPerRun: 64}, nil)
			require.NoError(t, err)
			require.NoError(t, bp.Submit([]Device{device}, true))
			pub := newTestPublisher(t)
			pub.RegisterProvider(PriorityGPUDevice, bp)
			require.NoError(t, pub.Publish(time.Unix(1700000000, 0), sender))
			require.Len(t, sender.payloads, 1)
			event, _ := decodeEvent(t, sender.payloads[0])
			require.Equal(t, contract.ResourceType, event.Resource.Type)
			var fields map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(event.Resource.FieldsJson, &fields))
			require.NotContains(t, fields, "nvlink_domain")
			if tc.device.NVLinkPartition == "" {
				require.NotContains(t, fields, "gpu_nvlink_partition")
			} else {
				require.JSONEq(t, strconv.Quote(tc.device.NVLinkPartition), string(fields["gpu_nvlink_partition"]))
			}
			if tc.name == "all collected fields" {
				require.Len(t, fields, reflect.TypeOf(Device{}).NumField(), "exercise every published field")
				var hostLink map[string]json.RawMessage
				require.NoError(t, json.Unmarshal(fields["host_link"], &hostLink))
				require.Len(t, hostLink, reflect.TypeOf(HostLink{}).NumField(), "exercise every host_link field")
			}
			requireMatchesContract(t, contract.Source, contract.Properties, fields)
			require.JSONEq(t, strconv.Quote(event.Resource.Key), string(fields["gpu_uuid"]))
			require.Equal(t, strings.ToLower(testUUID), event.Resource.Key)
			require.JSONEq(t, `"canonical-host"`, string(fields[strings.TrimPrefix(contract.HostRelationship.Source, ".")]))
		})
	}
}

func TestPublishedNVSwitchMatchesREDAPLSchema(t *testing.T) {
	data, err := os.ReadFile("testdata/gpu_nvswitch_contract.json")
	require.NoError(t, err)
	var contract struct {
		Source           string `json:"source"`
		ResourceType     string `json:"resource_type"`
		HostRelationship struct {
			Source string `json:"source"`
		} `json:"host_relationship"`
		Properties map[string]contractProperty `json:"properties"`
	}
	require.NoError(t, json.Unmarshal(data, &contract))

	const testSwitchUUID = "SWX-179F3529-BB47-9286-9084-5EFCD1CD5E00"
	for _, tc := range []struct {
		name     string
		nvswitch NVSwitch
	}{
		{name: "required fields", nvswitch: NVSwitch{UUID: testSwitchUUID}},
		{name: "all collected fields", nvswitch: NVSwitch{
			UUID:               testSwitchUUID,
			PCIBusID:           "0000:cf:00.0",
			BIOSVersion:        "96.10.6d.00.01",
			PhysicalLocationID: "0000",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sender := &recordingSender{}
			sw := tc.nvswitch
			sw.Hostname = "canonical-host"
			sw.UUID = strings.ToLower(sw.UUID)
			bp, err := NewBaseProvider[NVSwitch](TypeNVSwitch, Options{TTL: 15 * time.Minute, MaxPerRun: 64}, nil)
			require.NoError(t, err)
			require.NoError(t, bp.Submit([]NVSwitch{sw}, true))
			pub := newTestPublisher(t)
			pub.RegisterProvider(PriorityNVSwitch, bp)
			require.NoError(t, pub.Publish(time.Unix(1700000000, 0), sender))
			require.Len(t, sender.payloads, 1)
			event, _ := decodeEvent(t, sender.payloads[0])
			require.Equal(t, contract.ResourceType, event.Resource.Type)
			var fields map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(event.Resource.FieldsJson, &fields))
			if tc.name == "all collected fields" {
				require.Len(t, fields, reflect.TypeOf(NVSwitch{}).NumField(), "exercise every published field")
			}
			requireMatchesContract(t, contract.Source, contract.Properties, fields)
			require.JSONEq(t, strconv.Quote(event.Resource.Key), string(fields["nvswitch_uuid"]))
			require.Equal(t, strings.ToLower(testSwitchUUID), event.Resource.Key)
			require.JSONEq(t, `"canonical-host"`, string(fields[strings.TrimPrefix(contract.HostRelationship.Source, ".")]))
		})
	}
}

func requireMatchesContract(t *testing.T, source string, properties map[string]contractProperty, fields map[string]json.RawMessage) {
	t.Helper()
	for name, property := range properties {
		if property.Required {
			require.Contains(t, fields, name, source)
		}
	}
	for name, value := range fields {
		property, exists := properties[name]
		require.True(t, exists, "field %s missing from %s", name, source)
		requireValueMatches(t, source, name, property, value)
	}
}

func requireValueMatches(t *testing.T, source, name string, property contractProperty, value json.RawMessage) {
	t.Helper()
	switch property.Type {
	case "string":
		var text string
		require.NoError(t, json.Unmarshal(value, &text), name)
		if property.Required {
			require.NotEmpty(t, text, name)
		}
		if len(property.Enum) > 0 {
			require.True(t, slices.Contains(property.Enum, text), "%s=%q is not in %v", name, text, property.Enum)
		}
	case "int32", "int64":
		bits := 64
		if property.Type == "int32" {
			bits = 32
		}
		_, err := strconv.ParseInt(string(value), 10, bits)
		require.NoError(t, err, "%s must fit schema type %s", name, property.Type)
	case "array":
		require.NotNil(t, property.Items, "add item coverage for %s", name)
		var items []json.RawMessage
		require.NoError(t, json.Unmarshal(value, &items), name)
		for _, item := range items {
			requireValueMatches(t, source, name+"[]", *property.Items, item)
		}
	case "object":
		require.NotEmpty(t, property.Properties, "add property coverage for %s", name)
		var nested map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(value, &nested), name)
		requireMatchesContract(t, source, property.Properties, nested)
	case "boolean":
		var flag bool
		require.NoError(t, json.Unmarshal(value, &flag), name)
	default:
		t.Fatalf("add contract coverage for emitted %s of type %s", name, property.Type)
	}
}
