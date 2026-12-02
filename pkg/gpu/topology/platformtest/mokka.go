// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && nvml && test

package platformtest

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"

	"github.com/NVIDIA/go-nvml/pkg/nvml"

	"github.com/DataDog/datadog-agent/pkg/gpu/testutil"
)

// Mokka is NVIDIA's mock libnvidia-ml.so (github.com/NVIDIA/k8s-test-infra,
// pkg/gpu/mocknvml), which //deps/mokka builds from a pinned commit. It
// answers from a YAML profile named by MOCK_NVML_CONFIG, and models a host
// less finely than a Platform: MokkaProfile renders what it can express, and
// MokkaAnswers says what Mokka answers in return.

// MokkaProfileEnv names the profile Mokka loads.
const MokkaProfileEnv = "MOCK_NVML_CONFIG"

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
			// Mokka takes the compute capability from the device defaults
			// only, so every GPU must share it.
			cc := &mokkaComputeCapability{Major: gpu.ComputeCapability.Value[0], Minor: gpu.ComputeCapability.Value[1]}
			if profile.DeviceDefaults.ComputeCapability == nil {
				profile.DeviceDefaults.ComputeCapability = cc
			} else if *profile.DeviceDefaults.ComputeCapability != *cc {
				return nil, fmt.Errorf("GPU %d: Mokka answers one compute capability for all GPUs", i)
			}
		}
		profile.Devices = append(profile.Devices, device)

		// An empty list rather than none: Mokka gives a GPU without a list
		// links_per_gpu switch links when the platform has switches.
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
		profile.NVLink.Switches = append(profile.NVLink.Switches, mokkaSwitch{BDF: bdf})
	}
	return json.MarshalIndent(profile, "", "  ")
}

// MokkaAnswers returns the platform Mokka answers for the profile of p, so
// that Mokka can be checked against SetupMockNVML replaying the same answers.
// It differs from p where Mokka models less (§8.4 of the design):
//   - every call answers SUCCESS: Mokka has no failing getters;
//   - a switch's remote address is a placeholder, as on NVLink 5, so HGX
//     switch identity is lost;
//   - the NVLink link count is the number of active links, not of ports;
//   - P2P is supported on every capability between GPUs that reach each
//     other over NVLink, and on none otherwise.
func MokkaAnswers(p *Platform) *Platform {
	out := p.Clone()
	// Mokka answers the profile's one generation on every port; a platform
	// with none to render keeps its own, as MokkaProfile rejects it anyway.
	_, version, _ := mokkaGeneration(p)
	nvCount := make([]map[int]int, len(p.GPUs))
	switchLinks := make([]int, len(p.GPUs))
	index := map[string]int{}
	for i, gpu := range p.GPUs {
		index[BusID(gpu.PCI.Value)] = i
	}
	for i := range out.GPUs {
		gpu := &out.GPUs[i]
		gpu.UUID.Ret, gpu.Name.Ret, gpu.Architecture.Ret, gpu.PCI.Ret = nvml.SUCCESS, nvml.SUCCESS, nvml.SUCCESS, nvml.SUCCESS
		gpu.ComputeCapability.Ret, gpu.VirtualizationMode = nvml.SUCCESS, OK(nvml.GPU_VIRTUALIZATION_MODE_NONE)
		nvCount[i] = map[int]int{}
		active := 0
		for port := range gpu.Links {
			link := &gpu.Links[port]
			declared := link.State.Value == nvml.FEATURE_ENABLED || link.RemoteType.Ret == nvml.SUCCESS
			enabled := link.State.Value == nvml.FEATURE_ENABLED
			portVersion := version
			if portVersion == 0 {
				portVersion = link.Version.Value
			}
			remote := link.RemotePCI.Value
			kind := link.RemoteType.Value
			*link = Link{
				State:      OK(nvml.FEATURE_DISABLED),
				RemoteType: OK(nvml.IntNvLinkDeviceType(nvml.NVLINK_DEVICE_TYPE_UNKNOWN)),
				Version:    OK(portVersion),
			}
			if !declared {
				continue
			}
			switch kind {
			case nvml.NVLINK_DEVICE_TYPE_GPU:
				link.RemotePCI = OK(remote)
				if peer, ok := index[BusID(remote)]; ok && enabled && peer != i {
					nvCount[i][peer]++
				}
			case nvml.NVLINK_DEVICE_TYPE_SWITCH:
				link.RemotePCI = OK(PlaceholderPCI)
				if enabled {
					switchLinks[i]++
				}
			}
			if enabled {
				link.State = OK(nvml.FEATURE_ENABLED)
				link.RemoteType = OK(kind)
				active++
			}
		}
		gpu.NVLinkCount = OK(active)
	}
	for from := range out.GPUs {
		for to := range out.GPUs {
			if from == to {
				continue
			}
			status := nvml.P2P_STATUS_NOT_SUPPORTED
			if nvCount[from][to] > 0 || (switchLinks[from] > 0 && switchLinks[to] > 0) {
				status = nvml.P2P_STATUS_OK
			}
			pair := Pair{P2P: map[nvml.GpuP2PCapsIndex]Answer[nvml.GpuP2PStatus]{}}
			for _, capability := range P2PCapabilities {
				pair.P2P[capability] = OK(status)
			}
			out.Pairs[PairKey{From: from, To: to}] = pair
		}
	}
	return out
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
	Version        string        `json:"version"`
	System         mokkaSystem   `json:"system"`
	DeviceDefaults mokkaDefaults `json:"device_defaults"`
	Devices        []mokkaDevice `json:"devices"`
	NVLink         *mokkaNVLink  `json:"nvlink,omitempty"`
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
	BDF string `json:"bdf"`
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
