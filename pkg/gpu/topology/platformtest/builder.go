// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && nvml

package platformtest

import (
	"fmt"
	"maps"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
)

// Builder writes a synthetic platform: the PCI tree in sysfs, the GPUs in it,
// and the NVLinks between them, keeping the NVML answers and the files
// consistent. Identifiers should be obviously fake.
type Builder struct {
	p     *Platform
	nodes map[int]bool
	// linked records the GPU pairs joined by at least one NVLink.
	linked map[PairKey]bool

	// LinkedP2P and UnlinkedP2P are the P2P statuses Build answers between two
	// GPUs with and without an NVLink between them. They default to what HGX
	// H100 and B200 answer: everything but PCI over NVLink, nothing without.
	LinkedP2P   map[nvml.GpuP2PCapsIndex]nvml.GpuP2PStatus
	UnlinkedP2P map[nvml.GpuP2PCapsIndex]nvml.GpuP2PStatus
}

// PCINode is a position in the PCI tree that devices can be attached below.
type PCINode struct {
	// dir is the device's directory under /sys, e.g.
	// devices/pci0000:00/0000:00:01.0.
	dir  string
	numa int
}

// GPUSpec describes one GPU.
type GPUSpec struct {
	UUID              string
	Name              string
	Architecture      nvml.DeviceArchitecture
	ComputeCapability [2]int
	// DeviceID is the packed PCI identity word, (device<<16)|vendor.
	DeviceID uint32
	// Ports is the NVLink port count. Ports with no link answer state
	// DISABLED and NOT_SUPPORTED to the remote-end getters.
	Ports int
	// NVLinkVersion is what GetNvLinkVersion answers on every port.
	NVLinkVersion uint32
}

const nvidiaVendor = 0x10de

// NewBuilder starts a platform.
func NewBuilder(name string) *Builder {
	return &Builder{
		p: &Platform{
			Name:          name,
			DriverVersion: OK("580.95.05"),
			Pairs:         map[PairKey]Pair{},
		},
		nodes:  map[int]bool{},
		linked: map[PairKey]bool{},
		LinkedP2P: map[nvml.GpuP2PCapsIndex]nvml.GpuP2PStatus{
			nvml.P2P_CAPS_INDEX_READ:    nvml.P2P_STATUS_OK,
			nvml.P2P_CAPS_INDEX_WRITE:   nvml.P2P_STATUS_OK,
			nvml.P2P_CAPS_INDEX_ATOMICS: nvml.P2P_STATUS_OK,
			nvml.P2P_CAPS_INDEX_NVLINK:  nvml.P2P_STATUS_OK,
			nvml.P2P_CAPS_INDEX_PCI:     nvml.P2P_STATUS_NOT_SUPPORTED,
		},
		UnlinkedP2P: map[nvml.GpuP2PCapsIndex]nvml.GpuP2PStatus{
			nvml.P2P_CAPS_INDEX_READ:    nvml.P2P_STATUS_NOT_SUPPORTED,
			nvml.P2P_CAPS_INDEX_WRITE:   nvml.P2P_STATUS_NOT_SUPPORTED,
			nvml.P2P_CAPS_INDEX_ATOMICS: nvml.P2P_STATUS_NOT_SUPPORTED,
			nvml.P2P_CAPS_INDEX_NVLINK:  nvml.P2P_STATUS_NOT_SUPPORTED,
			nvml.P2P_CAPS_INDEX_PCI:     nvml.P2P_STATUS_NOT_SUPPORTED,
		},
	}
}

// RootComplex adds a PCI host bridge for domain:bus (e.g. "0000:00") on a
// NUMA node.
func (b *Builder) RootComplex(domainBus string, numa int) PCINode {
	if numa >= 0 {
		b.nodes[numa] = true
	}
	return PCINode{dir: "devices/pci" + strings.ToLower(domainBus), numa: numa}
}

// Bridge adds a PCI bridge (a root port or a switch port) below parent.
func (b *Builder) Bridge(parent PCINode, busID string) PCINode {
	return b.Device(parent, busID, 0x8086, 0x060400)
}

// Device adds a PCI function below parent, with the given vendor and class
// code (e.g. 0x15b3 and 0x020700 for a ConnectX InfiniBand adapter).
func (b *Builder) Device(parent PCINode, busID string, vendor, class uint32) PCINode {
	busID = strings.ToLower(busID)
	node := PCINode{dir: path.Join(parent.dir, busID), numa: parent.numa}
	b.p.Sys.File(path.Join(node.dir, "vendor"), fmt.Sprintf("0x%04x\n", vendor))
	b.p.Sys.File(path.Join(node.dir, "class"), fmt.Sprintf("0x%06x\n", class))
	b.p.Sys.File(path.Join(node.dir, "numa_node"), strconv.Itoa(parent.numa)+"\n")
	// The readers find a device through its /sys/bus/pci/devices link, whose
	// target spells out the path from the host bridge.
	b.p.Sys.Symlink(path.Join("bus/pci/devices", busID), "../../../"+node.dir)
	return node
}

// GPU adds a GPU below parent and returns its NVML index. GPUs are indexed in
// the order they are added, which is the order NVML enumerates them in.
// busID may be in NVML's form or the kernel's; the trees use the kernel's.
func (b *Builder) GPU(parent PCINode, busID string, spec GPUSpec) int {
	pci, err := ParseBusID(busID, spec.DeviceID, 0)
	if err != nil {
		panic(err)
	}
	busID = BusID(pci)
	b.Device(parent, busID, nvidiaVendor, 0x030200)
	gpu := GPU{
		UUID:               OK(spec.UUID),
		Name:               OK(spec.Name),
		Architecture:       OK(spec.Architecture),
		PCI:                OK(pci),
		ComputeCapability:  OK(spec.ComputeCapability),
		VirtualizationMode: OK(nvml.GPU_VIRTUALIZATION_MODE_NONE),
		NVLinkCount:        OK(spec.Ports),
		Links:              make([]Link, spec.Ports),
	}
	for port := range gpu.Links {
		gpu.Links[port] = Link{
			State:      OK(nvml.FEATURE_DISABLED),
			RemoteType: Fail[nvml.IntNvLinkDeviceType](nvml.ERROR_NOT_SUPPORTED),
			RemotePCI:  Fail[nvml.PciInfo](nvml.ERROR_NOT_SUPPORTED),
			Version:    OK(spec.NVLinkVersion),
		}
	}
	b.p.GPUs = append(b.p.GPUs, gpu)
	b.p.Proc.File(path.Join("driver/nvidia/gpus", busID, "information"),
		fmt.Sprintf("Model: \t\t %s\nGPU UUID: \t %s\nBus Location: \t %s\n", spec.Name, spec.UUID, busID))
	return len(b.p.GPUs) - 1
}

// NVLink joins port portA of GPU a to port portB of GPU b.
func (b *Builder) NVLink(a, portA, c, portB int) {
	b.connect(a, portA, nvml.NVLINK_DEVICE_TYPE_GPU, b.p.GPUs[c].PCI.Value)
	b.connect(c, portB, nvml.NVLINK_DEVICE_TYPE_GPU, b.p.GPUs[a].PCI.Value)
	b.linked[PairKey{a, c}] = true
	b.linked[PairKey{c, a}] = true
}

// SwitchLink attaches a port of a GPU to an NVSwitch, which NVML reports at
// remote; pass PlaceholderPCI for NVLink 5 platforms.
func (b *Builder) SwitchLink(gpu, port int, remote nvml.PciInfo) {
	b.connect(gpu, port, nvml.NVLINK_DEVICE_TYPE_SWITCH, remote)
}

// Linked marks two GPUs as reaching each other over NVLink through switches,
// for the P2P answers.
func (b *Builder) Linked(a, c int) {
	b.linked[PairKey{a, c}] = true
	b.linked[PairKey{c, a}] = true
}

func (b *Builder) connect(gpu, port int, remoteType nvml.IntNvLinkDeviceType, remote nvml.PciInfo) {
	link := &b.p.GPUs[gpu].Links[port]
	link.State = OK(nvml.FEATURE_ENABLED)
	link.RemoteType = OK(remoteType)
	link.RemotePCI = OK(remote)
}

// Build returns the platform. The builder must not be used afterwards.
func (b *Builder) Build() *Platform {
	for from := range b.p.GPUs {
		for to := range b.p.GPUs {
			if from == to {
				continue
			}
			statuses := b.UnlinkedP2P
			if b.linked[PairKey{from, to}] {
				statuses = b.LinkedP2P
			}
			pair := Pair{P2P: map[nvml.GpuP2PCapsIndex]Answer[nvml.GpuP2PStatus]{}}
			for capability, status := range statuses {
				pair.P2P[capability] = OK(status)
			}
			b.p.Pairs[PairKey{from, to}] = pair
		}
	}
	nodes := slices.Sorted(maps.Keys(b.nodes))
	b.p.Sys.File("devices/system/node/online", formatNodeList(nodes)+"\n")
	return b.p
}

func formatNodeList(nodes []int) string {
	if len(nodes) == 0 {
		return "0"
	}
	var parts []string
	start, end := nodes[0], nodes[0]
	flush := func() {
		if start == end {
			parts = append(parts, strconv.Itoa(start))
		} else {
			parts = append(parts, strconv.Itoa(start)+"-"+strconv.Itoa(end))
		}
	}
	for _, n := range nodes[1:] {
		if n == end+1 {
			end = n
			continue
		}
		flush()
		start, end = n, n
	}
	flush()
	return strings.Join(parts, ",")
}
