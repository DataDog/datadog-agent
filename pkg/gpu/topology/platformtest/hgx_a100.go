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

// HGXA100 is an 8-GPU HGX A100 baseboard, written from what AWS p4d.24xlarge
// (yanmega) answers (observed-behaviour catalog, HGX H100 / A100 section):
// flat guest PCIe (no bridges, empty PCIePath) with two GPUs and one EFA device
// sharing each of four root buses (10, 20 on NUMA 0; 90, a0 on NUMA 1). EFA
// devices report an all-zero node_guid. Six NVSwitches sit on PCIe (80:1a..1f)
// and in /proc/driver/nvidia-nvswitch. Each GPU enumerates 18 NVLink ports
// while FI_DEV_NVLINK_LINK_COUNT reports 12: ports 0-11 are active NVLink 3.0
// (two per switch), and ports 12-17 are disabled and return NOT_SUPPORTED.
func HGXA100() *Platform {
	b := NewBuilder("hgx-a100", WithDriverVersion("580.178.04"))

	buses := []struct {
		bus  int
		numa int
	}{
		{0x10, 0},
		{0x20, 0},
		{0x90, 1},
		{0xa0, 1},
	}

	var gpus []int
	for i, bs := range buses {
		rc := b.RootComplex(fmt.Sprintf("0000:%02x", bs.bus), bs.numa)
		efa := b.Device(rc, fmt.Sprintf("0000:%02x:1b.0", bs.bus), 0x1d0f, 0x020000)
		b.IBDevice(efa, fmt.Sprintf("rdmap%ds27", bs.bus), IBDeviceConfig{
			NodeGUID:     "0000:0000:0000:0000",
			SysImageGUID: "0000:0000:0000:0000",
			NodeType:     "7: unspecified",
			LinkLayer:    "Unknown",
			State:        "4: ACTIVE",
			PhysState:    "5: LinkUp",
			Rate:         "100 Gb/sec (4X EDR)",
			LID:          "0x0",
			SMLID:        "0x0",
			GID0:         fmt.Sprintf("fe80:0000:0000:0000:00ff:00ff:fe00:000%d", i),
		})
		for slot := range 2 {
			g := i*2 + slot
			gpus = append(gpus, b.GPU(rc, fmt.Sprintf("0000:%02x:1%c.0", bs.bus, 'c'+slot),
				WithUUID(fmt.Sprintf("GPU-00000000-0000-0000-0000-00000000000%d", g)),
				WithName("NVIDIA A100-SXM4-40GB"),
				WithArchitecture(nvml.DEVICE_ARCH_AMPERE),
				WithComputeCapability(8, 0),
				WithDeviceID(0x20b010de),
				WithSubsystemID(0x134f10de),
				WithPorts(18),
				WithNVLinkCount(OK(12)),
				WithNVLinkVersion(4), // NVLink 3.0
			))
		}
	}

	// Six NVSwitches at 0000:80:1a.0..1f.0; link pairs 0-1->1d, 2-3->1a, 4-5->1c,
	// 6-7->1f, 8-9->1b, 10-11->1e as observed on p4d.
	switchRC := b.RootComplex("0000:80", 1)
	switches := make([]nvml.PciInfo, 6)
	for s := range 6 {
		busID := fmt.Sprintf("0000:80:1%c.0", 'a'+s)
		b.Device(switchRC, busID, nvidiaVendor, 0x068000)
		b.NVSwitchProc(busID, "92.10.18.00.01",
			fmt.Sprintf("SWX-00000000-0000-0000-0000-00000000000%d", s),
			fmt.Sprintf("%04x", 8+s))
		switches[s] = MustParseBusID(busID)
	}
	switchOrder := []int{3, 0, 2, 5, 1, 4} // 1d, 1a, 1c, 1f, 1b, 1e
	for _, gpu := range gpus {
		port := 0
		for _, s := range switchOrder {
			b.SwitchLink(gpu, port, switches[s])
			b.SwitchLink(gpu, port+1, switches[s])
			port += 2
		}
		for _, peer := range gpus {
			if peer != gpu {
				b.Linked(gpu, peer)
			}
		}
	}
	return b.Build()
}
