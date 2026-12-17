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

// HGXH100 is an 8-GPU HGX H100 baseboard, written from what AWS p5 answers
// (observed-behaviour catalog, HGX H100 / A100 section): two NUMA nodes of
// four GPUs, each GPU behind its own PCIe switch with a NIC next to it, and
// 18 NVLink 4 ports per GPU spread 5/4/4/5 over four NVSwitches that sit on
// PCIe with real bus IDs. Every GPU reaches every other through the switches,
// so none has a direct link.
func HGXH100() *Platform {
	b := NewBuilder("hgx-h100")

	const sockets, gpusPerSocket = 2, 4
	var gpus []int
	for g := range sockets * gpusPerSocket {
		// Bus numbers are spaced 0x10 apart per GPU; one root complex per
		// GPU, as on p5.
		bus := 0x10 * (g + 1)
		rc := b.RootComplex(fmt.Sprintf("0000:%02x", bus), g/gpusPerSocket)
		rootPort := b.Bridge(rc, fmt.Sprintf("0000:%02x:01.0", bus))
		upstream := b.Bridge(rootPort, fmt.Sprintf("0000:%02x:00.0", bus+1))
		gpuPort := b.Bridge(upstream, fmt.Sprintf("0000:%02x:00.0", bus+2))
		nicPort := b.Bridge(upstream, fmt.Sprintf("0000:%02x:01.0", bus+2))
		efa := b.Device(nicPort, fmt.Sprintf("0000:%02x:00.0", bus+4), 0x1d0f, 0x020000)
		b.IBDevice(efa, fmt.Sprintf("rdmap%ds0", bus+4), IBDeviceConfig{
			NodeGUID:     fmt.Sprintf("0000:0000:0000:%04x", bus+4),
			SysImageGUID: "0000:0000:0000:0000",
			NodeType:     "7: unspecified",
			LinkLayer:    "Unknown",
			State:        "4: ACTIVE",
			PhysState:    "5: LinkUp",
			Rate:         "100 Gb/sec (4X EDR)",
			LID:          "0x0",
			SMLID:        "0x0",
			GID0:         fmt.Sprintf("fe80:0000:0000:0000:04ff:00ff:fe00:%04x", bus+4),
		})
		gpus = append(gpus, b.GPU(gpuPort, fmt.Sprintf("0000:%02x:00.0", bus+3),
			WithUUID(fmt.Sprintf("GPU-00000000-0000-0000-0000-00000000000%d", g)),
			WithName("NVIDIA H100 80GB HBM3"),
			WithArchitecture(nvml.DEVICE_ARCH_HOPPER),
			WithComputeCapability(9, 0),
			WithDeviceID(0x233010de),
			WithPorts(18),
			WithNVLinkVersion(6), // NVLink 4.0
		))
	}

	switchRC := b.RootComplex("0000:c0", 1)
	var switches []nvml.PciInfo
	for s := range 4 {
		busID := fmt.Sprintf("0000:%02x:00.0", 0xc1+s)
		b.Device(switchRC, busID, 0x10de, 0x068000)
		b.NVSwitchProc(busID, "96.10.6d.00.01",
			fmt.Sprintf("SWX-00000000-0000-0000-0000-00000000000%d", s),
			fmt.Sprintf("%04x", s))
		switches = append(switches, MustParseBusID(busID))
	}
	linksPerSwitch := []int{5, 4, 4, 5}
	for _, gpu := range gpus {
		port := 0
		for s, n := range linksPerSwitch {
			for range n {
				b.SwitchLink(gpu, port, switches[s])
				port++
			}
		}
		for _, peer := range gpus {
			if peer != gpu {
				b.Linked(gpu, peer)
			}
		}
	}
	return b.Build()
}
