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
	pt.Register("gb200-nvl72", buildGB200NVL72)
}

// buildGB200NVL72 models a GB200 NVL72 compute tray (4x GB200, aarch64, NVLinks 0-17 active,
// 18-35 NOT_SUPPORTED, 36 INVALID_ARGUMENT, PlatformInfo filled, NumaNodeId NOT_SUPPORTED).
func buildGB200NVL72() *pt.Bundle {
	const numGPUs = 4

	gpuDomains := []uint32{0x0008, 0x0009, 0x0018, 0x0019}
	moduleOrder := []int{2, 1, 4, 3}
	gpuNumaNodes := []int{2, 2, 18, 18} // CPU-less NUMA nodes on Grace

	sys := pt.SysfsBundle{NodeOnline: "0-33\n"}
	proc := pt.ProcBundle{Files: map[string]string{}}

	p2pCaps := map[nvml.GpuP2PCapsIndex]pt.ReturnValue[int]{
		nvml.P2P_CAPS_INDEX_READ:    ok(int(nvml.P2P_STATUS_OK)),
		nvml.P2P_CAPS_INDEX_WRITE:   ok(int(nvml.P2P_STATUS_OK)),
		nvml.P2P_CAPS_INDEX_ATOMICS: ok(int(nvml.P2P_STATUS_OK)),
		nvml.P2P_CAPS_INDEX_NVLINK:  ok(int(nvml.P2P_STATUS_OK)),
		nvml.P2P_CAPS_INDEX_PCI:     errVal[int](nvml.ERROR_NOT_SUPPORTED),
	}

	var chassisSerial [16]uint8
	copy(chassisSerial[:], "CHASSIS-NVL72-01")
	rackUUID := [16]uint8{0xaa, 0xbb, 0xcc, 0xdd, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0a, 0x0b, 0x0c}

	devices := make([]pt.NVMLDeviceBundle, numGPUs)
	for i := 0; i < numGPUs; i++ {
		dom := gpuDomains[i]
		rc := fmt.Sprintf("pci%04x:00", dom)
		bdf := fmt.Sprintf("%04x:01:00.0", dom)
		addPCIDevice(&sys, rc, fmt.Sprintf("%04x:00:00.0/%s", dom, bdf), gpuNumaNodes[i], map[string]string{"vendor": "0x10de\n"})

		// NVLinks 0-17 active, 18-35 NOT_SUPPORTED (36 returns INVALID_ARGUMENT and stops enumeration).
		links := make([]pt.RawNVLinkPort, 36)
		scopedFVs := make([]pt.RawFieldValue, 18)
		for l := 0; l < 36; l++ {
			if l < 18 {
				links[l] = pt.RawNVLinkPort{
					Link:             l,
					State:            ok(int(nvml.FEATURE_ENABLED)),
					Version:          ok(uint32(7)),
					RemoteDeviceType: ok(int(nvml.NVLINK_DEVICE_TYPE_SWITCH)),
					RemotePCI:        ok(pt.MakeSentinelPciInfo()),
				}
				scopedFVs[l] = pt.RawFieldValue{
					FieldID:    nvml.FI_DEV_NVLINK_REMOTE_NVLINK_ID,
					ScopeID:    uint32(l),
					ValueType:  uint32(nvml.VALUE_TYPE_UNSIGNED_LONG_LONG),
					NvmlReturn: uint32(nvml.SUCCESS),
					Value:      pt.EncodeUint64LE(0),
				}
			} else {
				links[l] = pt.RawNVLinkPort{
					Link:             l,
					State:            errVal[int](nvml.ERROR_NOT_SUPPORTED),
					Version:          errVal[uint32](nvml.ERROR_NOT_SUPPORTED),
					RemoteDeviceType: errVal[int](nvml.ERROR_NOT_SUPPORTED),
					RemotePCI:        errVal[pt.RawPciInfo](nvml.ERROR_NOT_SUPPORTED),
				}
			}
		}

		devices[i] = pt.NVMLDeviceBundle{
			Index:              i,
			UUID:               ok(fmt.Sprintf("GPU-gb200000-0000-0000-0000-%012x", i+1)),
			Name:               ok("NVIDIA GB200"),
			Architecture:       ok(uint32(nvml.DEVICE_ARCH_BLACKWELL)),
			ComputeCapability:  ok(pt.RawComputeCapability{Major: 10, Minor: 0}),
			PciInfo:            ok(pt.MakePciInfo(dom, 1, 0, 0)),
			VirtualizationMode: ok(int(nvml.GPU_VIRTUALIZATION_MODE_NONE)),
			MigMode:            ok(pt.RawMigMode{Current: nvml.DEVICE_MIG_DISABLE, Pending: nvml.DEVICE_MIG_DISABLE}),
			ModuleID:           ok(moduleOrder[i]),
			NumaNodeID:         errVal[int](nvml.ERROR_NOT_SUPPORTED),
			PlatformInfo: ok(pt.RawPlatformInfo{
				Version:             2,
				ChassisSerialNumber: chassisSerial,
				SlotNumber:          1,
				TrayIndex:           0,
				HostID:              1,
				ModuleID:            uint8(moduleOrder[i]),
			}),
			GpuFabricInfoV3: ok(pt.RawGpuFabricInfo{
				ClusterUUID:   rackUUID,
				Status:        uint32(nvml.SUCCESS),
				CliqueID:      32766,
				State:         nvml.GPU_FABRIC_STATE_COMPLETED,
				HealthMask:    0xaa,
				HealthSummary: nvml.GPU_FABRIC_HEALTH_SUMMARY_HEALTHY,
			}),
			FieldValues:       nvlinkFieldValues(18, 1),
			ScopedFieldValues: scopedFVs,
			NVLinks:           links,
			P2P:               fullP2P(numGPUs, i, p2pCaps),
		}

		// 1 CX-7 per GPU on the same CPU socket NUMA node (0 or 1).
		socketNuma := i / 2
		nicBDF := fmt.Sprintf("%04x:02:00.0", dom)
		addPCIDevice(&sys, rc, fmt.Sprintf("%04x:00:00.0/%s", dom, nicBDF), socketNuma, map[string]string{"vendor": "0x15b3\n"})
		addMlx5Device(&sys, fmt.Sprintf("mlx5_%d", i), nicBDF,
			fmt.Sprintf("1000:c903:0000:%04x", i+1),
			fmt.Sprintf("1000:c903:0000:%04x", i+1),
			"MT4129", "InfiniBand", fmt.Sprintf("0x%x", 20+i), "0x1")
	}

	// 1 BF-3 RoCE NIC on socket 0.
	addPCIDevice(&sys, "pci0000:00", "0000:00:01.0/0000:01:00.0", 0, map[string]string{"vendor": "0x15b3\n"})
	addMlx5Device(&sys, "mlx5_4", "0000:01:00.0", "1000:c903:0000:00ff", "1000:c903:0000:00ff", "MT41692", "Ethernet", "", "")

	return &pt.Bundle{
		Name: "gb200-nvl72",
		Manifest: pt.Manifest{
			SchemaVersion: 1,
			Platform:      "gb200-nvl72",
			Arch:          "arm64",
			OS:            "linux",
			DriverVersion: "610.43.02",
		},
		NVML: pt.NVMLBundle{
			DriverVersion: ok("610.43.02"),
			NVMLVersion:   ok("12.610.43.02"),
			DeviceCount:   ok(numGPUs),
			Devices:       devices,
		},
		Sysfs: sys,
		Proc:  proc,
	}
}
