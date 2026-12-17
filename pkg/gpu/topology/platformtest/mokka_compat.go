// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && nvml && test

package platformtest

// Temporary Mokka compatibility layer (to be retired as AXT-202 lands):
//
// MokkaAnswers downgrades a Platform to match what Mokka currently answers so
// TestMokka can compare Mokka against SetupMockNVML. This file is temporary
// until Mokka returns ERROR_NOT_SUPPORTED on inactive/unconnected ports
// (AXT-203) and supports per-pair P2P, at which point this file can be
// deleted and TestMokka can compare directly against Replay(t, p).

import (
	"path"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
)

// MokkaAnswers returns the platform Mokka answers for the profile of p, so
// that Mokka can be checked against SetupMockNVML replaying the same answers.
//
// Temporary: see the file comment for the retirement plan.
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
				if _, onPCI := p.Sys.Get(path.Join("bus/pci/devices", BusID(remote))); onPCI {
					link.RemotePCI = OK(remote)
				} else {
					link.RemotePCI = OK(PlaceholderPCI)
				}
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
	pciNotSupported := mokkaPCIP2PNotSupported(p)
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
				if capability == nvml.P2P_CAPS_INDEX_PCI && pciNotSupported {
					pair.P2P[capability] = OK(nvml.P2P_STATUS_NOT_SUPPORTED)
					continue
				}
				pair.P2P[capability] = OK(status)
			}
			out.Pairs[PairKey{From: from, To: to}] = pair
		}
	}
	return out
}
