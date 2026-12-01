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
	pt.Register("l4-pcie", buildL4PCIe)
}

// buildL4PCIe models a 4x L4 PCIe-only host (GCP g2-standard-48): no NVLink,
// P2P PCI READ/WRITE OK, NVLink/atomics NOT_SUPPORTED.
func buildL4PCIe() *pt.Bundle {
	const numGPUs = 4
	gpuBuses := []uint32{0x04, 0x05, 0x84, 0x85}

	sys := pt.SysfsBundle{NodeOnline: "0\n"}
	p2pCaps := map[nvml.GpuP2PCapsIndex]pt.ReturnValue[int]{
		nvml.P2P_CAPS_INDEX_READ:    ok(int(nvml.P2P_STATUS_OK)),
		nvml.P2P_CAPS_INDEX_WRITE:   ok(int(nvml.P2P_STATUS_OK)),
		nvml.P2P_CAPS_INDEX_ATOMICS: errVal[int](nvml.ERROR_NOT_SUPPORTED),
		nvml.P2P_CAPS_INDEX_NVLINK:  errVal[int](nvml.ERROR_NOT_SUPPORTED),
		nvml.P2P_CAPS_INDEX_PCI:     ok(int(nvml.P2P_STATUS_OK)),
	}

	devices := make([]pt.NVMLDeviceBundle, numGPUs)
	for i := 0; i < numGPUs; i++ {
		bdf := fmt.Sprintf("0000:%02x:00.0", gpuBuses[i])
		addPCIDevice(&sys, "pci0000:00", "0000:00:01.0/"+bdf, 0, map[string]string{"vendor": "0x10de\n"})

		devices[i] = pt.NVMLDeviceBundle{
			Index:              i,
			UUID:               ok(fmt.Sprintf("GPU-l4pcie00-0000-0000-0000-%012x", i+1)),
			Name:               ok("NVIDIA L4"),
			Architecture:       ok(uint32(nvml.DEVICE_ARCH_ADA)),
			ComputeCapability:  ok(pt.RawComputeCapability{Major: 8, Minor: 9}),
			PciInfo:            ok(pt.MakePciInfo(0, gpuBuses[i], 0, 0)),
			VirtualizationMode: ok(int(nvml.GPU_VIRTUALIZATION_MODE_NONE)),
			MigMode:            ok(pt.RawMigMode{Current: nvml.DEVICE_MIG_DISABLE, Pending: nvml.DEVICE_MIG_DISABLE}),
			ModuleID:           ok(1),
			NumaNodeID:         errVal[int](nvml.ERROR_NOT_SUPPORTED),
			PlatformInfo:       ok(pt.RawPlatformInfo{Version: 2, HostID: 1, ModuleID: 1}),
			GpuFabricInfoV3:    errVal[pt.RawGpuFabricInfo](nvml.ERROR_NOT_SUPPORTED),
			FieldValues:        nvlinkFieldValues(0, 0),
			P2P:                fullP2P(numGPUs, i, p2pCaps),
		}
	}

	return &pt.Bundle{
		Name: "l4-pcie",
		Manifest: pt.Manifest{
			SchemaVersion: 1,
			Platform:      "l4-pcie",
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
		Proc:  pt.ProcBundle{Files: map[string]string{}},
	}
}
