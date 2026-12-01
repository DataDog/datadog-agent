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
	pt.Register("hgx-b200", buildHGXB200)
}

// buildHGXB200 models an HGX B200 (8x B200, 18 NVLink-5 links with FFFFFFFF:FF:FF.0 remote PCI,
// empty /proc/driver/nvidia-nvswitch, CX-7 management PF + 8 CX-7 VFs).
func buildHGXB200() *pt.Bundle {
	const numGPUs = 8

	gpuBuses := []uint32{0x8d, 0x91, 0x95, 0x99, 0xd1, 0xd5, 0xd9, 0xdd}
	moduleOrder := []int{7, 5, 6, 8, 3, 1, 2, 4}

	sys := pt.SysfsBundle{NodeOnline: "0-1\n"}
	proc := pt.ProcBundle{Files: map[string]string{}} // /proc/driver/nvidia-nvswitch empty on B200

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
		rc := "pci0000:89"
		if numa == 1 {
			rc = "pci0000:cd"
		}
		bdf := fmt.Sprintf("0000:%02x:00.0", gpuBuses[i])
		sharedSwitch := fmt.Sprintf("0000:%02x:00.0/0000:%02x:00.0", gpuBuses[i]-4, gpuBuses[i]-2)
		addPCIDevice(&sys, rc, sharedSwitch+"/"+bdf, numa, map[string]string{"vendor": "0x10de\n"})

		links := make([]pt.RawNVLinkPort, 18)
		scopedFVs := make([]pt.RawFieldValue, 18)
		for l := 0; l < 18; l++ {
			links[l] = pt.RawNVLinkPort{
				Link:             l,
				State:            ok(int(nvml.FEATURE_ENABLED)),
				Version:          ok(uint32(7)), // NVML 7 -> marketing NVLink v5
				RemoteDeviceType: ok(int(nvml.NVLINK_DEVICE_TYPE_SWITCH)),
				RemotePCI:        ok(pt.MakeSentinelPciInfo()),
			}
			scopedFVs[l] = pt.RawFieldValue{
				FieldID:    nvml.FI_DEV_NVLINK_REMOTE_NVLINK_ID,
				ScopeID:    uint32(l),
				ValueType:  uint32(nvml.VALUE_TYPE_UNSIGNED_LONG_LONG),
				NvmlReturn: uint32(nvml.SUCCESS),
				Value:      pt.EncodeUint64LE(0), // NVLink-5 sentinel reports remote link ID 0
			}
		}

		devices[i] = pt.NVMLDeviceBundle{
			Index:              i,
			UUID:               ok(fmt.Sprintf("GPU-b2000000-0000-0000-0000-%012x", i+1)),
			Name:               ok("NVIDIA B200"),
			Architecture:       ok(uint32(nvml.DEVICE_ARCH_BLACKWELL)),
			ComputeCapability:  ok(pt.RawComputeCapability{Major: 10, Minor: 0}),
			PciInfo:            ok(pt.MakePciInfo(0, gpuBuses[i], 0, 0)),
			VirtualizationMode: ok(int(nvml.GPU_VIRTUALIZATION_MODE_NONE)),
			MigMode:            ok(pt.RawMigMode{Current: nvml.DEVICE_MIG_DISABLE, Pending: nvml.DEVICE_MIG_DISABLE}),
			ModuleID:           ok(moduleOrder[i]),
			NumaNodeID:         errVal[int](nvml.ERROR_NOT_SUPPORTED),
			PlatformInfo:       ok(pt.RawPlatformInfo{Version: 2, SlotNumber: 255, TrayIndex: 255, HostID: 1}),
			GpuFabricInfoV3: ok(pt.RawGpuFabricInfo{
				State:         nvml.GPU_FABRIC_STATE_COMPLETED,
				Status:        uint32(nvml.SUCCESS),
				HealthMask:    0x80,
				HealthSummary: nvml.GPU_FABRIC_HEALTH_SUMMARY_HEALTHY,
			}),
			FieldValues:       nvlinkFieldValues(18, 0),
			ScopedFieldValues: scopedFVs,
			NVLinks:           links,
			P2P:               fullP2P(numGPUs, i, p2pCaps),
		}

		// 1 CX-7 VF sharing the PCIe switch with each GPU.
		nicBDF := fmt.Sprintf("0000:%02x:00.1", gpuBuses[i]-1)
		addPCIDevice(&sys, rc, sharedSwitch+"/"+nicBDF, numa, map[string]string{"vendor": "0x15b3\n"})
		addMlx5Device(&sys, fmt.Sprintf("mlx5_%d", i), nicBDF,
			fmt.Sprintf("0002:c903:0000:%04x", i+1),
			fmt.Sprintf("0002:c903:0000:%04x", i+1),
			"MT4129", "InfiniBand", fmt.Sprintf("0x%x", 10+i), "0x1")
	}

	// CX-7 NVLink management PF (node-local subnet).
	addPCIDevice(&sys, "pci0000:89", "0000:89:02.0/0000:8a:00.0", 0, map[string]string{"vendor": "0x15b3\n"})
	addMlx5Device(&sys, "mlx5_8", "0000:8a:00.0", "5002:c903:0000:0001", "5002:c903:0000:0001", "MT4129", "InfiniBand", "0x1", "0x1")

	return &pt.Bundle{
		Name: "hgx-b200",
		Manifest: pt.Manifest{
			SchemaVersion: 1,
			Platform:      "hgx-b200",
			Arch:          "amd64",
			OS:            "linux",
			DriverVersion: "580.95.05",
		},
		NVML: pt.NVMLBundle{
			DriverVersion: ok("580.95.05"),
			NVMLVersion:   ok("12.580.95.05"),
			DeviceCount:   ok(numGPUs),
			Devices:       devices,
		},
		Sysfs: sys,
		Proc:  proc,
	}
}
