// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux

package synthetic

import (
	"fmt"

	"github.com/NVIDIA/go-nvml/pkg/nvml"

	pt "github.com/DataDog/datadog-agent/pkg/gpu/topology/platformtest"
)

func init() {
	pt.Register("hgx-h100-p5", buildHGXH100)
}

// buildHGXH100 models an AWS p5.48xlarge (8x H100-SXM5-80GB, 4 NVSwitches, 32 EFA NICs).
func buildHGXH100() *pt.Bundle {
	const numGPUs = 8
	const numSwitches = 4

	gpuBuses := []uint32{0x18, 0x28, 0x38, 0x48, 0x98, 0xa8, 0xb8, 0xc8}
	swBuses := []uint32{0x05, 0x06, 0x85, 0x86}

	sys := pt.SysfsBundle{NodeOnline: "0-1\n"}
	proc := pt.ProcBundle{Files: make(map[string]string)}

	for s := 0; s < numSwitches; s++ {
		bdf := fmt.Sprintf("0000:%02x:00.0", swBuses[s])
		proc.Files["driver/nvidia-nvswitch/devices/"+bdf] = fmt.Sprintf("UUID: SWX-10000000-0000-0000-0000-%012x\n", s+1)
	}

	p2pCaps := map[nvml.GpuP2PCapsIndex]pt.ReturnValue[int]{
		nvml.P2P_CAPS_INDEX_READ:    ok(int(nvml.P2P_STATUS_OK)),
		nvml.P2P_CAPS_INDEX_WRITE:   ok(int(nvml.P2P_STATUS_OK)),
		nvml.P2P_CAPS_INDEX_ATOMICS: ok(int(nvml.P2P_STATUS_OK)),
		nvml.P2P_CAPS_INDEX_NVLINK:  ok(int(nvml.P2P_STATUS_OK)),
		nvml.P2P_CAPS_INDEX_PCI:     errVal[int](nvml.ERROR_NOT_SUPPORTED),
	}

	devices := make([]pt.NVMLDeviceBundle, numGPUs)
	for i := 0; i < numGPUs; i++ {
		numa := i / 4
		rc := fmt.Sprintf("pci0000:%02x", gpuBuses[i]&0xf0)
		bdf := fmt.Sprintf("0000:%02x:00.0", gpuBuses[i])
		bridge := fmt.Sprintf("0000:%02x:00.0", gpuBuses[i]&0xf0)
		addPCIDevice(&sys, rc, bridge+"/"+bdf, numa, map[string]string{"vendor": "0x10de\n"})

		links := make([]pt.RawNVLinkPort, 18)
		scopedFVs := make([]pt.RawFieldValue, 18)
		for l := 0; l < 18; l++ {
			swIdx := l % numSwitches
			links[l] = pt.RawNVLinkPort{
				Link:             l,
				State:            ok(int(nvml.FEATURE_ENABLED)),
				Version:          ok(uint32(6)), // NVML 6 -> marketing NVLink v4
				RemoteDeviceType: ok(int(nvml.NVLINK_DEVICE_TYPE_SWITCH)),
				RemotePCI:        ok(pt.MakePciInfo(0, swBuses[swIdx], 0, 0)),
			}
			scopedFVs[l] = pt.RawFieldValue{
				FieldID:    nvml.FI_DEV_NVLINK_REMOTE_NVLINK_ID,
				ScopeID:    uint32(l),
				ValueType:  uint32(nvml.VALUE_TYPE_UNSIGNED_LONG_LONG),
				NvmlReturn: uint32(nvml.SUCCESS),
				Value:      pt.EncodeUint64LE(uint64(i*8 + l/numSwitches)),
			}
		}

		devices[i] = pt.NVMLDeviceBundle{
			Index:              i,
			UUID:               ok(fmt.Sprintf("GPU-h1000000-0000-0000-0000-%012x", i+1)),
			Name:               ok("NVIDIA H100 80GB HBM3"),
			Architecture:       ok(uint32(nvml.DEVICE_ARCH_HOPPER)),
			ComputeCapability:  ok(pt.RawComputeCapability{Major: 9, Minor: 0}),
			PciInfo:            ok(pt.MakePciInfo(0, gpuBuses[i], 0, 0)),
			VirtualizationMode: ok(int(nvml.GPU_VIRTUALIZATION_MODE_NONE)),
			MigMode:            ok(pt.RawMigMode{Current: nvml.DEVICE_MIG_DISABLE, Pending: nvml.DEVICE_MIG_DISABLE}),
			ModuleID:           ok(i + 1),
			NumaNodeID:         errVal[int](nvml.ERROR_NOT_SUPPORTED),
			PlatformInfo:       ok(pt.RawPlatformInfo{Version: 2, HostID: 1}),
			GpuFabricInfoV3:    ok(pt.RawGpuFabricInfo{State: nvml.GPU_FABRIC_STATE_COMPLETED, Status: uint32(nvml.SUCCESS)}),
			FieldValues:        nvlinkFieldValues(18, 0),
			ScopedFieldValues:  scopedFVs,
			NVLinks:            links,
			P2P:                fullP2P(numGPUs, i, p2pCaps),
		}

		// 4 EFA NICs per GPU under the same root complex.
		for nic := 0; nic < 4; nic++ {
			nicBus := gpuBuses[i] + uint32(nic+1)
			nicBDF := fmt.Sprintf("0000:%02x:00.0", nicBus)
			addPCIDevice(&sys, rc, bridge+"/"+nicBDF, numa, map[string]string{"vendor": "0x1d0f\n"})
			addEFADevice(&sys, fmt.Sprintf("rdmap%02xs%d", nicBus, nic), nicBDF, fmt.Sprintf("fe80:0000:0000:0000:0200:00ff:fe%02x:%04x", i, nic+1))
		}
	}

	return &pt.Bundle{
		Name: "hgx-h100-p5",
		Manifest: pt.Manifest{
			SchemaVersion: 1,
			Platform:      "hgx-h100-p5",
			Arch:          "amd64",
			OS:            "linux",
			DriverVersion: "580.178.04",
		},
		NVML: pt.NVMLBundle{
			DriverVersion: ok("580.178.04"),
			NVMLVersion:   ok("12.580.178.04"),
			DeviceCount:   ok(numGPUs),
			Devices:       devices,
		},
		Sysfs: sys,
		Proc:  proc,
	}
}
