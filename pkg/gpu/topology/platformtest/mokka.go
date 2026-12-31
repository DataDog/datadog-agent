// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && nvml && test

package platformtest

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"testing"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	nvmlmock "github.com/NVIDIA/go-nvml/pkg/nvml/mock"
	mokkaengine "github.com/NVIDIA/k8s-test-infra/pkg/gpu/mocknvml/engine"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/gpu/testutil"
)

// Mokka is NVIDIA's mock NVML engine (github.com/NVIDIA/k8s-test-infra,
// pkg/gpu/mocknvml/engine). It answers from a YAML profile named by
// MOCK_NVML_CONFIG, and models a host less finely than a Platform:
// MokkaProfile renders what it can express, and MokkaAnswers says what Mokka
// answers in return.

// MokkaProfileEnv names the profile Mokka loads.
const MokkaProfileEnv = "MOCK_NVML_CONFIG"

// mokkaNVMLOptions builds a fresh Mokka engine from MokkaProfile(p) and adapts
// it to SetupMockNVML so safenvml queries Mokka in-process without a second
// Go runtime.
func mokkaNVMLOptions(tb testing.TB, p *Platform) []testutil.NvmlMockOption {
	tb.Helper()
	profile, err := MokkaProfile(p)
	require.NoError(tb, err)

	profilePath := filepath.Join(tb.TempDir(), "profile.yaml")
	require.NoError(tb, os.WriteFile(profilePath, profile, 0o644))

	mokkaengine.ClearConfigCache()
	tb.Setenv(MokkaProfileEnv, profilePath)
	eng := mokkaengine.NewEngine(mokkaengine.LoadConfig())
	require.Equal(tb, nvml.SUCCESS, eng.Init())
	tb.Cleanup(func() {
		_ = eng.Shutdown()
		mokkaengine.ClearConfigCache()
	})

	count, ret := eng.DeviceGetCount()
	require.Equal(tb, nvml.SUCCESS, ret)
	uuids := make([]string, count)
	devs := make([]*mokkaengine.ConfigurableDevice, count)
	for i := range count {
		h, ret := eng.DeviceGetHandleByIndex(i)
		require.Equal(tb, nvml.SUCCESS, ret)
		dev := eng.LookupConfigurableDevice(h)
		require.NotNil(tb, dev)
		devs[i] = dev
		uuid, ret := dev.GetUUID()
		require.Equal(tb, nvml.SUCCESS, ret)
		uuids[i] = uuid
	}

	opts := []testutil.NvmlMockOption{
		testutil.WithPhysicalDeviceUUIDs(uuids),
		testutil.WithCustomLibHook(func(lib *nvmlmock.Interface) {
			lib.SystemGetDriverVersionFunc = eng.SystemGetDriverVersion
			lib.DeviceGetCountFunc = eng.DeviceGetCount
		}),
	}
	for i, dev := range devs {
		mdev := dev
		opts = append(opts, testutil.WithDeviceOptions(i, testutil.WithCustomHook(func(d *testutil.MockDevice) {
			d.GetUUIDFunc = mdev.GetUUID
			d.GetNameFunc = mdev.GetName
			d.GetArchitectureFunc = mdev.GetArchitecture
			d.GetPciInfoFunc = mdev.GetPciInfo
			d.GetCudaComputeCapabilityFunc = mdev.GetCudaComputeCapability
			d.GetVirtualizationModeFunc = mdev.GetVirtualizationMode
			d.GetNumGpuCoresFunc = mdev.GetNumGpuCores
			d.GetFieldValuesFunc = func(values []nvml.FieldValue) nvml.Return {
				return mokkaGetFieldValues(mdev, values)
			}
			d.GetNvLinkStateFunc = mdev.GetNvLinkState
			d.GetNvLinkVersionFunc = mdev.GetNvLinkVersion
			d.GetNvLinkRemoteDeviceTypeFunc = mdev.GetNvLinkRemoteDeviceType
			d.GetNvLinkRemotePciInfoFunc = mdev.GetNvLinkRemotePciInfo
			d.GetP2PStatusFunc = func(peer nvml.Device, capIndex nvml.GpuP2PCapsIndex) (nvml.GpuP2PStatus, nvml.Return) {
				if peer == nil {
					return nvml.P2P_STATUS_UNKNOWN, nvml.ERROR_INVALID_ARGUMENT
				}
				peerIdx, ret := peer.GetIndex()
				if ret != nvml.SUCCESS {
					return nvml.P2P_STATUS_UNKNOWN, ret
				}
				if peerIdx < 0 || peerIdx >= len(devs) {
					return nvml.P2P_STATUS_UNKNOWN, nvml.ERROR_INVALID_ARGUMENT
				}
				return mdev.GetP2PStatus(devs[peerIdx], capIndex)
			}
		})))
	}
	return opts
}

func mokkaGetFieldValues(cdev *mokkaengine.ConfigurableDevice, values []nvml.FieldValue) nvml.Return {
	for i := range values {
		vt, val, ret := cdev.GetFieldValue(values[i].FieldId, values[i].ScopeId)
		values[i].NvmlReturn = uint32(ret)
		if ret != nvml.SUCCESS {
			continue
		}
		binary.LittleEndian.PutUint64(values[i].Value[:], val)
		switch vt {
		case mokkaengine.FieldValueUint:
			values[i].ValueType = uint32(nvml.VALUE_TYPE_UNSIGNED_INT)
		case mokkaengine.FieldValueUint64:
			values[i].ValueType = uint32(nvml.VALUE_TYPE_UNSIGNED_LONG_LONG)
		case mokkaengine.FieldValueDouble:
			values[i].ValueType = uint32(nvml.VALUE_TYPE_DOUBLE)
		case mokkaengine.FieldValueInt:
			values[i].ValueType = uint32(nvml.VALUE_TYPE_SIGNED_INT)
		default:
			values[i].NvmlReturn = uint32(nvml.ERROR_NOT_SUPPORTED)
		}
	}
	return nvml.SUCCESS
}

// MokkaProfile renders p as a Mokka profile. Mokka reads YAML through JSON
// field names, so the profile is written as JSON, which is also YAML.
func MokkaProfile(p *Platform) ([]byte, error) {
	if len(p.GPUs) == 0 {
		// Mokka answers eight GPUs for a profile with none.
		return nil, fmt.Errorf("platform %s has no GPU for Mokka to answer", p.Name)
	}
	generation, _, err := mokkaGeneration(p)
	if err != nil {
		return nil, err
	}
	profile := mokkaProfile{
		Version: "1.0",
		System: mokkaSystem{
			DriverVersion: p.DriverVersion.Value,
			NumDevices:    len(p.GPUs),
		},
		// Mokka takes the core count from the device defaults only, and
		// platforms don't model it: answer the mock's first count.
		DeviceDefaults: mokkaDefaults{NumGPUCores: testutil.GPUCores[0]},
		NVLink:         &mokkaNVLink{Version: generation},
	}
	switches := map[string]bool{}
	for i, gpu := range p.GPUs {
		device := mokkaDevice{
			Index:        i,
			UUID:         gpu.UUID.Value,
			Name:         gpu.Name.Value,
			Architecture: archName(gpu.Architecture.Value),
			PCI: &mokkaPCI{
				DeviceID:    gpu.PCI.Value.PciDeviceId,
				SubsystemID: gpu.PCI.Value.PciSubSystemId,
				BusID:       BusID(gpu.PCI.Value),
			},
		}
		if gpu.ComputeCapability.Ret == nvml.SUCCESS {
			// Workaround for Mokka: per-device compute_capability overrides are
			// ignored, so set it once in device_defaults.
			cc := &mokkaComputeCapability{Major: gpu.ComputeCapability.Value[0], Minor: gpu.ComputeCapability.Value[1]}
			if profile.DeviceDefaults.ComputeCapability == nil {
				profile.DeviceDefaults.ComputeCapability = cc
			} else if *profile.DeviceDefaults.ComputeCapability != *cc {
				return nil, fmt.Errorf("GPU %d: Mokka answers one compute capability for all GPUs", i)
			}
		}
		profile.Devices = append(profile.Devices, device)

		// Workaround for Mokka: emit an explicit empty list rather than omitting
		// links, otherwise Mokka auto-expands links_per_gpu switch links onto
		// disconnected GPUs.
		links := mokkaDeviceLinks{Index: i, Links: []mokkaLink{}}
		for port, link := range gpu.Links {
			if link.State.Value != nvml.FEATURE_ENABLED && link.RemoteType.Ret != nvml.SUCCESS {
				continue // nothing at the far end: Mokka's undeclared port
			}
			l := mokkaLink{Link: port, State: "inactive"}
			if link.State.Value == nvml.FEATURE_ENABLED {
				l.State = "active"
			}
			switch link.RemoteType.Value {
			case nvml.NVLINK_DEVICE_TYPE_GPU:
				l.RemoteDeviceType = "gpu"
				l.RemotePCIBusID = BusID(link.RemotePCI.Value)
			case nvml.NVLINK_DEVICE_TYPE_SWITCH:
				// Mokka answers a placeholder for every switch, so the
				// address only has to tell the switches apart.
				l.RemoteDeviceType = "switch"
				l.RemotePCIBusID = BusID(link.RemotePCI.Value)
				switches[l.RemotePCIBusID] = true
			}
			links.Links = append(links.Links, l)
			profile.NVLink.LinksPerGPU = max(profile.NVLink.LinksPerGPU, port+1)
		}
		profile.NVLink.DeviceLinks = append(profile.NVLink.DeviceLinks, links)
	}
	for _, bdf := range slices.Sorted(maps.Keys(switches)) {
		sw := mokkaSwitch{BDF: bdf}
		if _, onPCI := p.Sys.Get(path.Join("bus/pci/devices", bdf)); onPCI {
			// Setting a non-zero device_id tells Mokka (k8s-test-infra#1473) to
			// return the switch's real PCI BDF instead of FFFFFFFF:FF:FF.0.
			sw.DeviceID = 0x22a310de
		}
		profile.NVLink.Switches = append(profile.NVLink.Switches, sw)
	}
	if mokkaPCIP2PNotSupported(p) {
		profile.P2PStatus = &mokkaP2PStatus{PCI: "not_supported"}
	}
	return json.MarshalIndent(profile, "", "  ")
}

// mokkaPCIP2PNotSupported reports whether every recorded pair in p answers
// P2P_STATUS_NOT_SUPPORTED for P2P_CAPS_INDEX_PCI (as on HGX H100).
func mokkaPCIP2PNotSupported(p *Platform) bool {
	if len(p.Pairs) == 0 {
		return false
	}
	seen := false
	for _, pair := range p.Pairs {
		ans, ok := pair.P2P[nvml.P2P_CAPS_INDEX_PCI]
		if !ok {
			continue
		}
		seen = true
		if ans.Ret != nvml.SUCCESS || ans.Value != nvml.P2P_STATUS_NOT_SUPPORTED {
			return false
		}
	}
	return seen
}

// mokkaGeneration returns the one NVLink generation Mokka declares for all
// links, which every link of p must answer.
// It also returns the version NVML answers for that generation.
func mokkaGeneration(p *Platform) (int, uint32, error) {
	generations := map[nvml.NvlinkVersion]int{
		nvml.NVLINK_VERSION_1_0: 1,
		nvml.NVLINK_VERSION_2_0: 2,
		nvml.NVLINK_VERSION_3_0: 3,
		nvml.NVLINK_VERSION_4_0: 4,
		nvml.NVLINK_VERSION_5_0: 5,
	}
	generation, version := 0, uint32(0)
	for i, gpu := range p.GPUs {
		for port, link := range gpu.Links {
			if link.Version.Ret != nvml.SUCCESS {
				continue
			}
			g, ok := generations[nvml.NvlinkVersion(link.Version.Value)]
			if !ok {
				return 0, 0, fmt.Errorf("GPU %d port %d: Mokka has no NVLink generation for version %d", i, port, link.Version.Value)
			}
			if generation != 0 && g != generation {
				return 0, 0, fmt.Errorf("GPU %d port %d: Mokka declares one NVLink generation, not %d and %d", i, port, generation, g)
			}
			generation, version = g, link.Version.Value
		}
	}
	return generation, version, nil
}

// The profile subset MokkaProfile writes; field names are Mokka's
// (pkg/gpu/mocknvml/engine/config_types.go).
type mokkaProfile struct {
	Version        string          `json:"version"`
	System         mokkaSystem     `json:"system"`
	DeviceDefaults mokkaDefaults   `json:"device_defaults"`
	Devices        []mokkaDevice   `json:"devices"`
	NVLink         *mokkaNVLink    `json:"nvlink,omitempty"`
	P2PStatus      *mokkaP2PStatus `json:"p2p_status,omitempty"`
}

type mokkaP2PStatus struct {
	PCI string `json:"pci,omitempty"`
}

type mokkaSystem struct {
	DriverVersion string `json:"driver_version"`
	NumDevices    int    `json:"num_devices"`
}

type mokkaDevice struct {
	Index        int       `json:"index"`
	UUID         string    `json:"uuid"`
	Name         string    `json:"name,omitempty"`
	Architecture string    `json:"architecture,omitempty"`
	PCI          *mokkaPCI `json:"pci,omitempty"`
}

// mokkaDefaults holds the device fields Mokka reads from the defaults only.
type mokkaDefaults struct {
	NumGPUCores       int                     `json:"num_gpu_cores,omitempty"`
	ComputeCapability *mokkaComputeCapability `json:"compute_capability,omitempty"`
}

type mokkaComputeCapability struct {
	Major int `json:"major"`
	Minor int `json:"minor"`
}

type mokkaPCI struct {
	DeviceID    uint32 `json:"device_id,omitempty"`
	SubsystemID uint32 `json:"subsystem_id,omitempty"`
	BusID       string `json:"bus_id"`
}

type mokkaNVLink struct {
	Version     int                `json:"version,omitempty"`
	LinksPerGPU int                `json:"links_per_gpu,omitempty"`
	Switches    []mokkaSwitch      `json:"switches,omitempty"`
	DeviceLinks []mokkaDeviceLinks `json:"device_links,omitempty"`
}

type mokkaSwitch struct {
	BDF      string `json:"bdf"`
	DeviceID uint32 `json:"device_id,omitempty"`
}

type mokkaDeviceLinks struct {
	Index int         `json:"index"`
	Links []mokkaLink `json:"links"`
}

type mokkaLink struct {
	Link             int    `json:"link"`
	State            string `json:"state"`
	RemoteDeviceType string `json:"remote_device_type,omitempty"`
	RemotePCIBusID   string `json:"remote_pci_bus_id,omitempty"`
}
