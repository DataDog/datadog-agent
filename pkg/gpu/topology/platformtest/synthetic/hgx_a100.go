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
	pt.Register("hgx-a100-p4d", buildHGXA100)
}

// buildHGXA100 models an AWS p4d.24xlarge (8x A100-SXM4-40GB, 6 NVSwitches, 4 EFA NICs).
func buildHGXA100() *pt.Bundle {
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
		scopedFVs := make([]pt.RawFieldValue, 12)
		for l := 0; l < 18; l++ {
			if l < 12 {
				swIdx := l / 2
				links[l] = pt.RawNVLinkPort{
					Link:             l,
					State:            ok(int(nvml.FEATURE_ENABLED)),
					Version:          ok(uint32(4)), // NVML 4 -> marketing NVLink v3
					RemoteDeviceType: ok(int(nvml.NVLINK_DEVICE_TYPE_SWITCH)),
					RemotePCI:        ok(pt.MakePciInfo(0, swBuses[swIdx], 0, 0)),
				}
				scopedFVs[l] = pt.RawFieldValue{
					FieldID:    nvml.FI_DEV_NVLINK_REMOTE_NVLINK_ID,
					ScopeID:    uint32(l),
					ValueType:  uint32(nvml.VALUE_TYPE_UNSIGNED_LONG_LONG),
					NvmlReturn: uint32(nvml.SUCCESS),
					Value:      pt.EncodeUint64LE(uint64(8 + i)),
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
			UUID:               ok(fmt.Sprintf("GPU-a1000000-0000-0000-0000-%012x", i+1)),
			Name:               ok("NVIDIA A100-SXM4-40GB"),
			Architecture:       ok(uint32(nvml.DEVICE_ARCH_AMPERE)),
			ComputeCapability:  ok(pt.RawComputeCapability{Major: 8, Minor: 0}),
			PciInfo:            ok(pt.MakePciInfo(0, gpuBuses[i], 0, 0)),
			VirtualizationMode: ok(int(nvml.GPU_VIRTUALIZATION_MODE_NONE)),
			MigMode:            ok(pt.RawMigMode{Current: nvml.DEVICE_MIG_DISABLE, Pending: nvml.DEVICE_MIG_DISABLE}),
			ModuleID:           ok(i + 1),
			NumaNodeID:         errVal[int](nvml.ERROR_NOT_SUPPORTED),
			PlatformInfo:       ok(pt.RawPlatformInfo{Version: 2, HostID: 1}),
			GpuFabricInfoV3:    ok(pt.RawGpuFabricInfo{State: nvml.GPU_FABRIC_STATE_NOT_SUPPORTED, Status: uint32(nvml.SUCCESS)}),
			FieldValues:        nvlinkFieldValues(18, 0),
			ScopedFieldValues:  scopedFVs,
			NVLinks:            links,
			P2P:                fullP2P(numGPUs, i, p2pCaps),
		}
	}

	// 4 EFA NICs (1 per 2 GPUs) with all-zero node_guid.
	efaBuses := []uint32{0x11, 0x21, 0x91, 0xa1}
	for n, bus := range efaBuses {
		numa := n / 2
		rc := fmt.Sprintf("pci0000:%02x", bus&0xf0)
		bdf := fmt.Sprintf("0000:%02x:00.0", bus)
		bridge := fmt.Sprintf("0000:%02x:00.0", bus&0xf0)
		addPCIDevice(&sys, rc, bridge+"/"+bdf, numa, map[string]string{"vendor": "0x1d0f\n"})
		addEFADevice(&sys, fmt.Sprintf("rdmap%02xs0", bus), bdf, fmt.Sprintf("fe80:0000:0000:0000:0200:00ff:fe00:%04x", n+1))
	}

	return &pt.Bundle{
		Name: "hgx-a100-p4d",
		Manifest: pt.Manifest{
			SchemaVersion: 1,
			Platform:      "hgx-a100-p4d",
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
