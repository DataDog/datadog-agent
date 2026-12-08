// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && nvml && test

package platformtest

// Temporary NVML backend adapter: adapts Platform to safenvml/testutil.SetupMockNVML.
//
// This file exists until Mokka (//deps/mokka, AXT-202) closes its remaining
// hardware-fidelity gaps:
//   - real HGX switch PCI BDFs when device_id is set (NVIDIA/k8s-test-infra#1473);
//   - ERROR_NOT_SUPPORTED on inactive/unconnected NVLink ports instead of SUCCESS;
//   - arbitrary per-call error codes from captured snapshots.
//
// Once Mokka supports those, Replay can switch to Mokka and this file
// (NVMLOptions / deviceOptions) can be deleted.

import (
	"maps"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	nvmlmock "github.com/NVIDIA/go-nvml/pkg/nvml/mock"

	"github.com/DataDog/datadog-agent/pkg/gpu/testutil"
)

// NVMLOptions returns the SetupMockNVML options that answer the platform's
// NVML calls, for unit tests that combine them with options of their own.
// Later options override earlier ones.
//
// Temporary: see the file comment on retiring the SetupMockNVML adapter.
func NVMLOptions(p *Platform) []testutil.NvmlMockOption {
	uuids := make([]string, len(p.GPUs))
	for i, gpu := range p.GPUs {
		uuids[i] = gpu.UUID.Value
	}
	driver := p.DriverVersion
	opts := []testutil.NvmlMockOption{
		testutil.WithPhysicalDeviceUUIDs(uuids),
		testutil.WithCustomLibHook(func(lib *nvmlmock.Interface) {
			lib.SystemGetDriverVersionFunc = func() (string, nvml.Return) {
				return driver.Value, driver.Ret
			}
		}),
	}
	for i := range p.GPUs {
		opts = append(opts, testutil.WithDeviceOptions(i, deviceOptions(p, i)...))
	}
	return opts
}

func deviceOptions(p *Platform, index int) []testutil.NvmlDeviceOption {
	gpu := p.GPUs[index]
	var opts []testutil.NvmlDeviceOption
	if name := archName(gpu.Architecture.Value); gpu.Architecture.Ret == nvml.SUCCESS && name != "" {
		// The mock gates other APIs on the architecture.
		opts = append(opts, testutil.WithArchitecture(name))
	}
	if gpu.VirtualizationMode.Ret == nvml.SUCCESS && gpu.VirtualizationMode.Value == nvml.GPU_VIRTUALIZATION_MODE_VGPU {
		opts = append(opts, testutil.WithDeviceFeatureMode(testutil.DeviceFeatureVGPU))
	}

	// NVLink: WithNVLinkGeneration and WithNVLinkStates configure the mock's
	// link count and capability gate; the per-port NVLink getters (including
	// GetNvLinkState) are hooked directly below so recorded answers and
	// bounds checks win over mock gates such as DeviceFeatureVGPU.
	states := make([]nvml.EnableState, len(gpu.Links))
	stateErrors := map[int]nvml.Return{}
	remoteLinkIDs := map[uint32]testutil.MockFieldValue{}
	generation := 0
	for port, link := range gpu.Links {
		states[port] = link.State.Value
		if link.State.Ret != nvml.SUCCESS {
			stateErrors[port] = link.State.Ret
		}
		if link.Version.Ret == nvml.SUCCESS {
			generation = max(generation, int(link.Version.Value))
		}
		if link.RemoteLinkID.Ret == nvml.SUCCESS {
			remoteLinkIDs[uint32(port)] = testutil.NewFieldValue(uint64(link.RemoteLinkID.Value))
		} else if link.RemoteLinkID.Ret != 0 {
			remoteLinkIDs[uint32(port)] = testutil.FieldError(link.RemoteLinkID.Ret)
		}
	}
	if len(gpu.Links) > 0 {
		// The mock answers NOT_SUPPORTED to every NVLink getter of a device
		// without a generation, whatever the per-port options say.
		generation = max(generation, 1)
	}
	opts = append(opts,
		testutil.WithNVLinkGeneration(generation),
		testutil.WithNVLinkStates(states, stateErrors),
		// After WithNVLinkStates, which sets the link count to len(states):
		// a platform can enumerate more ports than it counts.
		testutil.WithFieldValuesPartialOverride(map[uint32]testutil.MockFieldValue{
			nvml.FI_DEV_NVLINK_LINK_COUNT: {
				Value:     uint64(max(gpu.NVLinkCount.Value, 0)),
				ValueType: nvml.VALUE_TYPE_UNSIGNED_INT,
				Return:    gpu.NVLinkCount.Ret,
			},
		}),
		testutil.WithScopedFieldValues(map[uint32]map[uint32]testutil.MockFieldValue{
			nvml.FI_DEV_NVLINK_REMOTE_NVLINK_ID: remoteLinkIDs,
		}),
	)

	p2pByIndex := map[int]map[nvml.GpuP2PCapsIndex]Answer[nvml.GpuP2PStatus]{}
	for peer := range p.GPUs {
		pair, ok := p.Pairs[PairKey{From: index, To: peer}]
		if !ok || peer == index {
			continue
		}
		p2pByIndex[peer] = maps.Clone(pair.P2P)
	}
	if gpu.PCI.Ret == nvml.SUCCESS {
		opts = append(opts, testutil.WithPCIInfo(gpu.PCI.Value))
	}

	// Identity, remote NVLink, and P2P answers, answered exactly, failures included.
	links := gpu.Links
	opts = append(opts, testutil.WithCustomHook(func(d *testutil.MockDevice) {
		d.GetUUIDFunc = func() (string, nvml.Return) { return gpu.UUID.Value, gpu.UUID.Ret }
		d.GetNameFunc = func() (string, nvml.Return) { return gpu.Name.Value, gpu.Name.Ret }
		d.GetArchitectureFunc = func() (nvml.DeviceArchitecture, nvml.Return) {
			return gpu.Architecture.Value, gpu.Architecture.Ret
		}
		d.GetPciInfoFunc = func() (nvml.PciInfo, nvml.Return) { return gpu.PCI.Value, gpu.PCI.Ret }
		d.GetCudaComputeCapabilityFunc = func() (int, int, nvml.Return) {
			return gpu.ComputeCapability.Value[0], gpu.ComputeCapability.Value[1], gpu.ComputeCapability.Ret
		}
		d.GetVirtualizationModeFunc = func() (nvml.GpuVirtualizationMode, nvml.Return) {
			return gpu.VirtualizationMode.Value, gpu.VirtualizationMode.Ret
		}
		d.GetNvLinkStateFunc = func(port int) (nvml.EnableState, nvml.Return) {
			if port < 0 || port >= len(links) {
				return 0, nvml.ERROR_INVALID_ARGUMENT
			}
			return links[port].State.Value, links[port].State.Ret
		}
		d.GetNvLinkVersionFunc = func(port int) (uint32, nvml.Return) {
			if port < 0 || port >= len(links) {
				return 0, nvml.ERROR_INVALID_ARGUMENT
			}
			return links[port].Version.Value, links[port].Version.Ret
		}
		d.GetNvLinkRemoteDeviceTypeFunc = func(port int) (nvml.IntNvLinkDeviceType, nvml.Return) {
			if port < 0 || port >= len(links) {
				return 0, nvml.ERROR_INVALID_ARGUMENT
			}
			return links[port].RemoteType.Value, links[port].RemoteType.Ret
		}
		d.GetNvLinkRemotePciInfoFunc = func(port int) (nvml.PciInfo, nvml.Return) {
			if port < 0 || port >= len(links) {
				return nvml.PciInfo{}, nvml.ERROR_INVALID_ARGUMENT
			}
			return links[port].RemotePCI.Value, links[port].RemotePCI.Ret
		}
		d.GetP2PStatusFunc = func(peer nvml.Device, capIndex nvml.GpuP2PCapsIndex) (nvml.GpuP2PStatus, nvml.Return) {
			if peer == nil {
				return 0, nvml.ERROR_INVALID_ARGUMENT
			}
			peerIdx, ret := peer.GetIndex()
			if ret != nvml.SUCCESS {
				return 0, ret
			}
			answer, ok := p2pByIndex[peerIdx][capIndex]
			if !ok {
				return 0, nvml.ERROR_NOT_SUPPORTED
			}
			return answer.Value, answer.Ret
		}
	}))
	return opts
}
