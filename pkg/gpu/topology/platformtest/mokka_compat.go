// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && nvml && test

package platformtest

// Temporary Mokka compatibility layer (to be retired as AXT-202 lands):
//
// MokkaAnswers downgrades a Platform to match what Mokka currently answers so
// TestMokka can compare Mokka against SetupMockNVML. Each difference below is
// temporary and has a defined retirement step:
//   1. Switch RemotePCI -> PlaceholderPCI: delete once NVIDIA/k8s-test-infra#1473
//      merges, MOKKA_COMMIT is bumped, and MokkaProfile emits switch device_id.
//   2. SUCCESS on inactive/unconnected ports, active-only NVLinkCount, and
//      all-or-nothing P2P: delete this entire file once Mokka returns
//      ERROR_NOT_SUPPORTED on inactive links and per-pair P2P, then compare
//      TestMokka directly against modelShape(t, p).

import "github.com/NVIDIA/go-nvml/pkg/nvml"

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
				// Temporary until NVIDIA/k8s-test-infra#1473 + MOKKA_COMMIT bump.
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
