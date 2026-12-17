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

// HGXB200 is an 8-GPU HGX B200 baseboard, written from what Nebius
// gpu-b200-sxm (lugia) answers (observed-behaviour catalog, HGX B200 section):
// two NUMA nodes of four GPUs, each GPU sharing a PCIe switch with one
// ConnectX-7 rail VF (MT4126, reporting vf=no in sysfs), plus a 4-function
// ConnectX-7 management card (MT4129, numa_node=-1) on bus 0b. All 18 NVLink
// 5.0 ports per GPU report SWITCH with the placeholder remote PCI address
// FFFFFFFF:FF:FF.0; no NVSwitch appears on PCIe or in /proc.
func HGXB200() *Platform {
	b := NewBuilder("hgx-b200", WithDriverVersion("580.95.05"))

	// Management CX-7 card: 0000:00 -> 00:0b.0 -> 0b:00.0..3 (mlx5_0..3), numa_node -1.
	mgmtRC := b.RootComplex("0000:00", 0)
	mgmtRP := b.Bridge(mgmtRC, "0000:00:0b.0")
	for f := range 4 {
		dev := b.Device(mgmtRP, fmt.Sprintf("0000:0b:00.%d", f), 0x15b3, 0x020700)
		b.SetNUMANode(dev, -1)
		b.IBDevice(dev, fmt.Sprintf("mlx5_%d", f), IBDeviceConfig{
			NodeGUID:     fmt.Sprintf("0000:0000:0000:000%d", f),
			SysImageGUID: "0000:0000:0000:0000",
			NodeType:     "1: CA",
			FWVer:        "28.46.5020",
			HCAType:      "MT4129",
			BoardID:      "MT_0000001121",
			LinkLayer:    "InfiniBand",
			State:        "4: ACTIVE",
			PhysState:    "5: LinkUp",
			Rate:         "100 Gb/sec (2X HDR)",
			LID:          fmt.Sprintf("0x%x", 3+f),
			SMLID:        "0x5",
			GID0:         fmt.Sprintf("fe80:0000:0000:0000:0000:0000:0000:000%d", f),
		})
	}

	// NUMA 0: root complex 0000:89, GPUs 0..3 at 8d, 91, 95, 99; rail NICs mlx5_8..11 at 8c, 90, 94, 98.
	// NUMA 1: root complex 0000:a7, GPUs 4..7 at ab, af, b3, b7; rail NICs mlx5_4..7 at aa, ae, b2, b6.
	sockets := []struct {
		rcBus    string
		rpBus    int
		baseBus  int
		railBase int
		numa     int
	}{
		{"0000:89", 0x89, 0x8a, 8, 0},
		{"0000:a7", 0xa7, 0xa8, 4, 1},
	}

	var gpus []int
	for s, sock := range sockets {
		rc := b.RootComplex(sock.rcBus, sock.numa)
		for local := range 4 {
			g := s*4 + local
			swUpBus := sock.baseBus + local*4
			swDownBus := swUpBus + 1
			nicBus := swUpBus + 2
			gpuBus := swUpBus + 3

			rp := b.Bridge(rc, fmt.Sprintf("0000:%02x:0%d.0", sock.rpBus, local))
			upstream := b.Bridge(rp, fmt.Sprintf("0000:%02x:00.0", swUpBus))
			nicPort := b.Bridge(upstream, fmt.Sprintf("0000:%02x:00.0", swDownBus))
			gpuPort := b.Bridge(upstream, fmt.Sprintf("0000:%02x:01.0", swDownBus))

			nic := b.Device(nicPort, fmt.Sprintf("0000:%02x:00.0", nicBus), 0x15b3, 0x020700)
			railIdx := sock.railBase + local
			nodeGUID := fmt.Sprintf("0201:0000:0000:01%02x", 0x31+g)
			b.IBDevice(nic, fmt.Sprintf("mlx5_%d", railIdx), IBDeviceConfig{
				NodeGUID:     nodeGUID,
				SysImageGUID: fmt.Sprintf("0000:0000:0000:01%02x", railIdx),
				NodeType:     "1: CA",
				FWVer:        "28.43.2566",
				HCAType:      "MT4126",
				BoardID:      "MT_0000000838",
				LinkLayer:    "InfiniBand",
				State:        "4: ACTIVE",
				PhysState:    "5: LinkUp",
				Rate:         "400 Gb/sec (4X NDR)",
				LID:          fmt.Sprintf("0x%x", 0x9680+railIdx),
				SMLID:        "0x76a",
				GID0:         "fe80:0000:0000:0000:" + nodeGUID,
			})

			gpu := b.GPU(gpuPort, fmt.Sprintf("0000:%02x:00.0", gpuBus),
				WithUUID(fmt.Sprintf("GPU-00000000-0000-0000-0000-00000000000%d", g)),
				WithName("NVIDIA B200"),
				WithArchitecture(nvml.DEVICE_ARCH_BLACKWELL),
				WithComputeCapability(10, 0),
				WithDeviceID(0x290110de),
				WithSubsystemID(0x199910de),
				WithPorts(18),
				WithNVLinkVersion(7), // NVLink 5.0
			)
			for port := range 18 {
				b.SwitchLink(gpu, port, PlaceholderPCI)
			}
			gpus = append(gpus, gpu)
		}
	}

	for _, gpu := range gpus {
		for _, peer := range gpus {
			if peer != gpu {
				b.Linked(gpu, peer)
			}
		}
	}
	return b.Build()
}
