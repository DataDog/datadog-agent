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
	pt.Register("a100-mig", buildA100MIG)
}

// buildA100MIG models an HGX A100 with MIG enabled: P2P is NOT_SUPPORTED on all pairs,
// NVLink queries return NOT_SUPPORTED/DISABLED, field 147 returns OK with 0, while
// /proc/driver/nvidia-nvswitch still lists the 6 switches.
func buildA100MIG() *pt.Bundle {
	const numGPUs = 8
	const numSwitches = 6

	gpuBuses := []uint32{0x10, 0x13, 0x20, 0x23, 0x90, 0x93, 0xa0, 0xa3}
	swBuses := []uint32{0x05, 0x06, 0x07, 0xe5, 0xe6, 0xe7}

	sys := pt.SysfsBundle{NodeOnline: "0-1\n"}
	proc := pt.ProcBundle{Files: make(map[string]string)}
	for s := 0; s < numSwitches; s++ {
		bdf := fmt.Sprintf("0000:%02x:00.0", swBuses[s])
		proc.Files["driver/nvidia-nvswitch/devices/"+bdf] = fmt.Sprintf("UUID: SWX-00000000-0000-0000-0000-%012x\n", s+1)
	}

	p2pCaps := map[nvml.GpuP2PCapsIndex]pt.ReturnValue[int]{
		nvml.P2P_CAPS_INDEX_READ:    errVal[int](nvml.ERROR_NOT_SUPPORTED),
		nvml.P2P_CAPS_INDEX_WRITE:   errVal[int](nvml.ERROR_NOT_SUPPORTED),
		nvml.P2P_CAPS_INDEX_ATOMICS: errVal[int](nvml.ERROR_NOT_SUPPORTED),
		nvml.P2P_CAPS_INDEX_NVLINK:  errVal[int](nvml.ERROR_NOT_SUPPORTED),
		nvml.P2P_CAPS_INDEX_PCI:     errVal[int](nvml.ERROR_NOT_SUPPORTED),
	}

	devices := make([]pt.NVMLDeviceBundle, numGPUs)
	for i := 0; i < numGPUs; i++ {
		numa := i / 4
		rc := fmt.Sprintf("pci0000:%02x", gpuBuses[i]&0xf0)
		bdf := fmt.Sprintf("0000:%02x:00.0", gpuBuses[i])
		addPCIDevice(&sys, rc, fmt.Sprintf("0000:%02x:00.0/%s", gpuBuses[i]&0xf0, bdf), numa, map[string]string{"vendor": "0x10de\n"})

		devices[i] = pt.NVMLDeviceBundle{
			Index:              i,
			UUID:               ok(fmt.Sprintf("GPU-a100mig0-0000-0000-0000-%012x", i+1)),
			Name:               ok("NVIDIA A100-SXM4-40GB"),
			Architecture:       ok(uint32(nvml.DEVICE_ARCH_AMPERE)),
			ComputeCapability:  ok(pt.RawComputeCapability{Major: 8, Minor: 0}),
			PciInfo:            ok(pt.MakePciInfo(0, gpuBuses[i], 0, 0)),
			VirtualizationMode: ok(int(nvml.GPU_VIRTUALIZATION_MODE_NONE)),
			MigMode:            ok(pt.RawMigMode{Current: nvml.DEVICE_MIG_ENABLE, Pending: nvml.DEVICE_MIG_ENABLE}),
			ModuleID:           ok(i + 1),
			NumaNodeID:         errVal[int](nvml.ERROR_NOT_SUPPORTED),
			PlatformInfo:       ok(pt.RawPlatformInfo{Version: 2, HostID: 1}),
			GpuFabricInfoV3:    errVal[pt.RawGpuFabricInfo](nvml.ERROR_NOT_SUPPORTED),
			FieldValues:        nvlinkFieldValues(0, 0), // MIG returns OK with 0 links
			P2P:                fullP2P(numGPUs, i, p2pCaps),
		}
	}

	return &pt.Bundle{
		Name: "a100-mig",
		Manifest: pt.Manifest{
			SchemaVersion: 1,
			Platform:      "a100-mig",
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
