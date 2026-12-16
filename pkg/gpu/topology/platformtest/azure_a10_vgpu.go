// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && nvml

package platformtest

import (
	"fmt"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
)

// AzureA10VGPU is a single-GPU Azure NV36ads A10 v5 guest, written from what
// zekrom answers (observed-behaviour catalog, A10 vGPU section): one vGPU
// (GPU_VIRTUALIZATION_MODE_VGPU) in its own Hyper-V vPCI domain (0002:00:00.0)
// with no bridges, no NVLink (FI_DEV_NVLINK_LINK_COUNT returns NOT_SUPPORTED),
// and two ConnectX-5 VFs (MT4120) each in its own domain reporting vf=no in
// sysfs (no physfn symlink or sriov_numvfs).
func AzureA10VGPU() *Platform {
	b := NewBuilder("azure-a10-vgpu", WithDriverVersion("580.178.04"))

	gpuRC := b.RootComplex("0002:00", 0)
	b.GPU(gpuRC, "0002:00:00.0",
		WithUUID("GPU-00000000-0000-0000-0000-000000000000"),
		WithName("NVIDIA A10-24Q"),
		WithArchitecture(nvml.DEVICE_ARCH_AMPERE),
		WithComputeCapability(8, 6),
		WithDeviceID(0x223610de),
		WithSubsystemID(0x14bf10de),
		WithVirtualizationMode(nvml.GPU_VIRTUALIZATION_MODE_VGPU),
		WithPorts(0),
		WithNVLinkCount(Fail[int](nvml.ERROR_NOT_SUPPORTED)),
	)

	// Two ConnectX-5 VFs (MT4120), each in its own Hyper-V vPCI domain, without
	// physfn/sriov_numvfs so sysfs reports vf=no.
	vfDomains := []string{"a750", "0e1f"}
	for i, dom := range vfDomains {
		rc := b.RootComplex(dom+":00", 0)
		nic := b.Device(rc, dom+":00:02.0", 0x15b3, 0x020000)
		b.IBDevice(nic, fmt.Sprintf("mlx5_%d", i), IBDeviceConfig{
			NodeGUID:     fmt.Sprintf("0000:00ff:fe00:000%d", i),
			SysImageGUID: "0000:0000:0000:0000",
			NodeType:     "1: CA",
			FWVer:        "16.30.5026",
			HCAType:      "MT4120",
			BoardID:      "MSF0000000012",
			LinkLayer:    "Ethernet",
			State:        "4: ACTIVE",
			PhysState:    "5: LinkUp",
			Rate:         "100 Gb/sec (4X EDR)",
			LID:          "0x0",
			SMLID:        "0x0",
		})
	}

	return b.Build()
}
