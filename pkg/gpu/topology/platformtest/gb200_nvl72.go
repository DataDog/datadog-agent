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

// GB200NVL72 is a 4-GPU GB200 NVL72 compute tray, written from what mewtwo
// answers (observed-behaviour catalog, GB200 NVL72 section): two Grace sockets
// (NUMA 0 and 1, plus CPU-less generic-initiator nodes 2-33), four GPUs each
// behind a Grace root port in its own PCI domain (0008, 0009, 0018, 0019),
// 36 NVLink ports enumerated with 0-17 active NVLink 5.0 pointing at the
// placeholder remote PCI address (NVSwitches live in switch trays), and
// 18-35 returning NOT_SUPPORTED. Four CX-7 IB HCAs and two BF-3 NICs sit on
// separate PCI segments.
func GB200NVL72() *Platform {
	nodes := make([]int, 34)
	for i := range nodes {
		nodes[i] = i
	}
	b := NewBuilder("gb200-nvl72",
		WithDriverVersion("610.43.02"),
		WithNUMANodes(nodes...),
	)

	// 4 GPUs: 0008, 0009 on NUMA 0; 0018, 0019 on NUMA 1.
	gpuDomains := []struct {
		domain string
		numa   int
	}{
		{"0008", 0},
		{"0009", 0},
		{"0018", 1},
		{"0019", 1},
	}
	var gpus []int
	for g, gd := range gpuDomains {
		rc := b.RootComplex(gd.domain+":00", gd.numa)
		rp := b.Device(rc, gd.domain+":00:00.0", nvidiaVendor, 0x060400)
		gpu := b.GPU(rp, gd.domain+":01:00.0",
			WithUUID(fmt.Sprintf("GPU-00000000-0000-0000-0000-00000000000%d", g)),
			WithName("NVIDIA GB200"),
			WithArchitecture(nvml.DEVICE_ARCH_BLACKWELL),
			WithComputeCapability(10, 0),
			WithDeviceID(0x294110de),
			WithSubsystemID(0x204610de),
			WithPorts(36),
			WithNVLinkCount(OK(18)),
			WithNVLinkVersion(7), // NVLink 5.0
		)
		for port := range 18 {
			b.SwitchLink(gpu, port, PlaceholderPCI)
		}
		for port := 18; port < 36; port++ {
			b.LinkUnsupported(gpu, port)
		}
		gpus = append(gpus, gpu)
	}
	for _, gpu := range gpus {
		for _, peer := range gpus {
			if peer != gpu {
				b.Linked(gpu, peer)
			}
		}
	}

	// 4x ConnectX-7 IB HCAs (mlx5_0, 1, 4, 5) on their own PCI segments.
	cx7s := []struct {
		domain string
		numa   int
		ibdev  string
	}{
		{"0000", 0, "mlx5_0"},
		{"0002", 0, "mlx5_1"},
		{"0010", 1, "mlx5_4"},
		{"0012", 1, "mlx5_5"},
	}
	for i, cx := range cx7s {
		rc := b.RootComplex(cx.domain+":00", cx.numa)
		rp := b.Device(rc, cx.domain+":00:00.0", nvidiaVendor, 0x060400)
		swUp := b.Device(rp, cx.domain+":01:00.0", 0x15b3, 0x060400)
		swDown := b.Device(swUp, cx.domain+":02:00.0", 0x15b3, 0x060400)
		nic := b.Device(swDown, cx.domain+":03:00.0", 0x15b3, 0x020700)
		guid := fmt.Sprintf("0000:0000:0000:010%d", i)
		b.IBDevice(nic, cx.ibdev, IBDeviceConfig{
			NodeGUID:     guid,
			SysImageGUID: guid,
			NodeType:     "1: CA",
			FWVer:        "28.47.2526",
			HCAType:      "MT4129",
			BoardID:      "NVD0000000054",
			LinkLayer:    "InfiniBand",
			State:        "4: ACTIVE",
			PhysState:    "5: LinkUp",
			Rate:         "400 Gb/sec (4X NDR)",
			LID:          fmt.Sprintf("0x%x", 0x10+i),
			SMLID:        "0xed",
			GID0:         "fe80:0000:0000:0000:" + guid,
		})
	}

	// 2x BlueField-3 (f0 Ethernet/RoCE, f1 IB DOWN) on segments 0006 and 0016.
	bf3s := []struct {
		domain string
		numa   int
		ibEth  string
		ibDown string
	}{
		{"0006", 0, "mlx5_2", "mlx5_3"},
		{"0016", 1, "mlx5_6", "mlx5_7"},
	}
	for i, bf := range bf3s {
		rc := b.RootComplex(bf.domain+":00", bf.numa)
		rp := b.Device(rc, bf.domain+":00:00.0", nvidiaVendor, 0x060400)
		swUp := b.Device(rp, bf.domain+":01:00.0", 0x15b3, 0x060400)
		f0 := b.Device(swUp, bf.domain+":03:00.0", 0x15b3, 0x020000)
		f1 := b.Device(swUp, bf.domain+":03:00.1", 0x15b3, 0x020700)
		sysGUID := fmt.Sprintf("0000:0000:0000:02%d0", i)
		b.IBDevice(f0, bf.ibEth, IBDeviceConfig{
			NodeGUID:     sysGUID,
			SysImageGUID: sysGUID,
			NodeType:     "1: CA",
			FWVer:        "32.47.2526",
			HCAType:      "MT41692",
			BoardID:      "MT_0000001188",
			LinkLayer:    "Ethernet",
			State:        "4: ACTIVE",
			PhysState:    "5: LinkUp",
			Rate:         "400 Gb/sec (4X NDR)",
			LID:          "0x0",
			SMLID:        "0x0",
		})
		b.IBDevice(f1, bf.ibDown, IBDeviceConfig{
			NodeGUID:     fmt.Sprintf("0000:0000:0000:02%d1", i),
			SysImageGUID: sysGUID,
			NodeType:     "1: CA",
			FWVer:        "32.47.2526",
			HCAType:      "MT41692",
			BoardID:      "MT_0000001188",
			LinkLayer:    "InfiniBand",
			State:        "1: DOWN",
			PhysState:    "3: Disabled",
			Rate:         "10 Gb/sec (4X SDR)",
			LID:          "0xffff",
			SMLID:        "0x0",
		})
	}

	return b.Build()
}

// GB200NVL72Degraded is mewtwo ps15: a GB200 NVL72 tray where GPU 3 is cut off
// the NVLink fabric (all 18 links report DISABLED with PlaceholderPCI, and
// P2P with GPU 3 is NOT_SUPPORTED).
func GB200NVL72Degraded() *Platform {
	p := GB200NVL72()
	p.Name = "gb200-nvl72-degraded"
	const degraded = 3
	for port := range 18 {
		p.GPUs[degraded].Links[port].State = OK(nvml.FEATURE_DISABLED)
	}
	for key, pair := range p.Pairs {
		if key.From != degraded && key.To != degraded {
			continue
		}
		for capIdx := range pair.P2P {
			pair.P2P[capIdx] = OK(nvml.P2P_STATUS_NOT_SUPPORTED)
		}
	}
	return p
}
