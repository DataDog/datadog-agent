// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux

package synthetic

import (
	"github.com/NVIDIA/go-nvml/pkg/nvml"

	pt "github.com/DataDog/datadog-agent/pkg/gpu/topology/platformtest"
)

func init() {
	pt.Register("a10-vgpu", buildA10VGPU)
}

// buildA10VGPU models an Azure NV36ads A10 v5 (A10-24Q vGPU guest).
func buildA10VGPU() *pt.Bundle {
	sys := pt.SysfsBundle{NodeOnline: "0\n"}
	addPCIDevice(&sys, "pci0001:00", "0001:00:00.0", 0, map[string]string{"vendor": "0x10de\n"})

	dev := pt.NVMLDeviceBundle{
		Index:              0,
		UUID:               ok("GPU-a10vgpu0-0000-0000-0000-000000000001"),
		Name:               ok("NVIDIA A10-24Q"),
		Architecture:       ok(uint32(nvml.DEVICE_ARCH_AMPERE)),
		ComputeCapability:  ok(pt.RawComputeCapability{Major: 8, Minor: 6}),
		PciInfo:            ok(pt.MakePciInfo(1, 0, 0, 0)),
		VirtualizationMode: ok(int(nvml.GPU_VIRTUALIZATION_MODE_HOST_VGPU)),
		MigMode:            ok(pt.RawMigMode{Current: nvml.DEVICE_MIG_DISABLE, Pending: nvml.DEVICE_MIG_DISABLE}),
		ModuleID:           errVal[int](nvml.ERROR_NOT_SUPPORTED),
		NumaNodeID:         errVal[int](nvml.ERROR_NOT_SUPPORTED),
		PlatformInfo:       errVal[pt.RawPlatformInfo](nvml.ERROR_NOT_SUPPORTED),
		GpuFabricInfoV3:    errVal[pt.RawGpuFabricInfo](nvml.ERROR_NOT_SUPPORTED),
		FieldValues:        nvlinkFieldValues(0, 0),
	}

	return &pt.Bundle{
		Name: "a10-vgpu",
		Manifest: pt.Manifest{
			SchemaVersion: 1,
			Platform:      "a10-vgpu",
			Arch:          "amd64",
			OS:            "linux",
			DriverVersion: "580.178.04",
		},
		NVML: pt.NVMLBundle{
			DriverVersion: ok("580.178.04"),
			NVMLVersion:   ok("12.580.178.04"),
			DeviceCount:   ok(1),
			Devices:       []pt.NVMLDeviceBundle{dev},
		},
		Sysfs: sys,
		Proc:  pt.ProcBundle{Files: map[string]string{}},
	}
}
