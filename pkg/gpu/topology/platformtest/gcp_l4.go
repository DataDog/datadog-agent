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

// GCPL4 is a 4-GPU GCP g2-standard-48 node, written from what spirou answers
// (observed-behaviour catalog, 4x L4 section): four NVIDIA L4 GPUs directly on
// the flat root bus 0000:00 (no bridges, empty PCIePath), no NVLink
// (FI_DEV_NVLINK_LINK_COUNT returns NOT_SUPPORTED), no RDMA devices, and P2P
// supported over PCIe (READ, WRITE, PCI OK; NVLINK, ATOMICS NOT_SUPPORTED).
// An Intel PIIX4 ACPI function (0x8086, class 0x068000) sits on the root bus to
// verify NVSwitch detection does not match non-NVIDIA class-0680 devices.
func GCPL4() *Platform {
	b := NewBuilder("gcp-l4",
		WithDriverVersion("580.178.04"),
		WithUnlinkedP2P(map[nvml.GpuP2PCapsIndex]nvml.GpuP2PStatus{
			nvml.P2P_CAPS_INDEX_READ:    nvml.P2P_STATUS_OK,
			nvml.P2P_CAPS_INDEX_WRITE:   nvml.P2P_STATUS_OK,
			nvml.P2P_CAPS_INDEX_ATOMICS: nvml.P2P_STATUS_NOT_SUPPORTED,
			nvml.P2P_CAPS_INDEX_NVLINK:  nvml.P2P_STATUS_NOT_SUPPORTED,
			nvml.P2P_CAPS_INDEX_PCI:     nvml.P2P_STATUS_OK,
		}),
	)

	rc := b.RootComplex("0000:00", 0)
	// Intel PIIX4 ACPI function: class 0680 (bridge, other) but vendor 8086.
	b.Device(rc, "0000:00:01.3", 0x8086, 0x068000)

	for g := range 4 {
		b.GPU(rc, fmt.Sprintf("0000:00:%02x.0", 3+g),
			WithUUID(fmt.Sprintf("GPU-00000000-0000-0000-0000-00000000000%d", g)),
			WithName("NVIDIA L4"),
			WithArchitecture(nvml.DEVICE_ARCH_ADA),
			WithComputeCapability(8, 9),
			WithDeviceID(0x27b810de),
			WithSubsystemID(0x16ee10de),
			WithPorts(0),
			WithNVLinkCount(Fail[int](nvml.ERROR_NOT_SUPPORTED)),
		)
	}

	return b.Build()
}
