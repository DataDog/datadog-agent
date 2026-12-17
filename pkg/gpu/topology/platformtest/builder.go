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
	p         *Platform
	numaNodes map[int]bool
	// linked records the GPU pairs joined by at least one NVLink.
	linked map[PairKey]bool

	// linkedP2P and unlinkedP2P are the P2P statuses Build answers between two
	// GPUs with and without an NVLink between them. They default to what HGX
	// H100 and B200 answer: everything but PCI over NVLink, nothing without.
	linkedP2P   map[nvml.GpuP2PCapsIndex]nvml.GpuP2PStatus
	unlinkedP2P map[nvml.GpuP2PCapsIndex]nvml.GpuP2PStatus
}

// WithNUMANodes adds NUMA node IDs to /sys/devices/system/node/online, e.g.
// for CPU-less generic-initiator nodes (2-33 on GB200 NVL72).
func WithNUMANodes(nodes ...int) BuilderOption {
	return func(b *Builder) {
		for _, n := range nodes {
			if n >= 0 {
				b.numaNodes[n] = true
			}
		}
	}
}

// BuilderOption configures a Builder.
type BuilderOption func(*Builder)

// WithDriverVersion sets the NVML driver version answered by the platform.
func WithDriverVersion(v string) BuilderOption {
	return func(b *Builder) {
		b.p.DriverVersion = OK(v)
	}
}

// WithLinkedP2P sets the P2P statuses Build answers between two GPUs joined by
// an NVLink.
func WithLinkedP2P(p2p map[nvml.GpuP2PCapsIndex]nvml.GpuP2PStatus) BuilderOption {
	return func(b *Builder) {
		b.linkedP2P = maps.Clone(p2p)
	}
}

// WithUnlinkedP2P sets the P2P statuses Build answers between two GPUs without
// an NVLink between them.
func WithUnlinkedP2P(p2p map[nvml.GpuP2PCapsIndex]nvml.GpuP2PStatus) BuilderOption {
	return func(b *Builder) {
		b.unlinkedP2P = maps.Clone(p2p)
	}
}

// PCINode is a position in the PCI tree that devices can be attached below.
type PCINode struct {
	// dir is the device's directory under /sys, e.g.
	// devices/pci0000:00/0000:00:01.0.
	dir  string
	numa int
}

type gpuConfig struct {
	uuid               string
	name               string
	architecture       nvml.DeviceArchitecture
	computeCapability  [2]int
	deviceID           uint32
	subsystemID        uint32
	virtualizationMode *nvml.GpuVirtualizationMode
	ports              int
	nvlinkCount        *Answer[int]
	nvlinkVersion      uint32
}

// GPUOption configures a GPU added with Builder.GPU.
type GPUOption func(*gpuConfig)

// WithUUID sets the GPU's NVML UUID.
func WithUUID(uuid string) GPUOption {
	return func(c *gpuConfig) { c.uuid = uuid }
}

// WithName sets the GPU's NVML product name.
func WithName(name string) GPUOption {
	return func(c *gpuConfig) { c.name = name }
}

// WithArchitecture sets the GPU's NVML device architecture.
func WithArchitecture(arch nvml.DeviceArchitecture) GPUOption {
	return func(c *gpuConfig) { c.architecture = arch }
}

// WithComputeCapability sets the GPU's CUDA compute capability (major, minor).
func WithComputeCapability(major, minor int) GPUOption {
	return func(c *gpuConfig) { c.computeCapability = [2]int{major, minor} }
}

// WithDeviceID sets the GPU's packed PCI identity word, (device<<16)|vendor.
func WithDeviceID(deviceID uint32) GPUOption {
	return func(c *gpuConfig) { c.deviceID = deviceID }
}

// WithSubsystemID sets the GPU's packed PCI subsystem identity word.
func WithSubsystemID(subsystemID uint32) GPUOption {
	return func(c *gpuConfig) { c.subsystemID = subsystemID }
}

// WithVirtualizationMode sets the GPU's NVML virtualization mode.
func WithVirtualizationMode(mode nvml.GpuVirtualizationMode) GPUOption {
	return func(c *gpuConfig) { c.virtualizationMode = &mode }
}

// WithPorts sets the GPU's NVLink port count. Ports with no link answer
// DISABLED and NOT_SUPPORTED to the remote-end getters.
func WithPorts(ports int) GPUOption {
	return func(c *gpuConfig) { c.ports = ports }
}

// WithNVLinkCount overrides FI_DEV_NVLINK_LINK_COUNT when it differs from the
// enumerated port count (e.g. A100 enumerating 18 ports with 12 present, or a
// GPU without NVLink returning ERROR_NOT_SUPPORTED).
func WithNVLinkCount(count Answer[int]) GPUOption {
	return func(c *gpuConfig) { c.nvlinkCount = &count }
}

// WithNVLinkVersion sets what GetNvLinkVersion answers on every port.
func WithNVLinkVersion(version uint32) GPUOption {
	return func(c *gpuConfig) { c.nvlinkVersion = version }
}

const nvidiaVendor = 0x10de

// NewBuilder starts a platform.
func NewBuilder(name string, opts ...BuilderOption) *Builder {
	b := &Builder{
		p: &Platform{
			Name:          name,
			DriverVersion: OK("580.95.05"),
			Pairs:         map[PairKey]Pair{},
		},
		numaNodes: map[int]bool{},
		linked:    map[PairKey]bool{},
		linkedP2P: map[nvml.GpuP2PCapsIndex]nvml.GpuP2PStatus{
			nvml.P2P_CAPS_INDEX_READ:    nvml.P2P_STATUS_OK,
			nvml.P2P_CAPS_INDEX_WRITE:   nvml.P2P_STATUS_OK,
			nvml.P2P_CAPS_INDEX_ATOMICS: nvml.P2P_STATUS_OK,
			nvml.P2P_CAPS_INDEX_NVLINK:  nvml.P2P_STATUS_OK,
			nvml.P2P_CAPS_INDEX_PCI:     nvml.P2P_STATUS_NOT_SUPPORTED,
		},
		unlinkedP2P: map[nvml.GpuP2PCapsIndex]nvml.GpuP2PStatus{
			nvml.P2P_CAPS_INDEX_READ:    nvml.P2P_STATUS_NOT_SUPPORTED,
			nvml.P2P_CAPS_INDEX_WRITE:   nvml.P2P_STATUS_NOT_SUPPORTED,
			nvml.P2P_CAPS_INDEX_ATOMICS: nvml.P2P_STATUS_NOT_SUPPORTED,
			nvml.P2P_CAPS_INDEX_NVLINK:  nvml.P2P_STATUS_NOT_SUPPORTED,
			nvml.P2P_CAPS_INDEX_PCI:     nvml.P2P_STATUS_NOT_SUPPORTED,
		},
	}
	for _, opt := range opts {
		opt(b)
	}
	return b
}

// RootComplex adds a PCI host bridge for domain:bus (e.g. "0000:00") on a
// NUMA node.
func (b *Builder) RootComplex(domainBus string, numa int) PCINode {
	if numa < 0 {
		panic(fmt.Sprintf("RootComplex %q: invalid NUMA node %d", domainBus, numa))
	}
	b.numaNodes[numa] = true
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
func (b *Builder) GPU(parent PCINode, busID string, opts ...GPUOption) int {
	var cfg gpuConfig
	for _, opt := range opts {
		opt(&cfg)
	}
	pci, err := ParseBusID(busID, cfg.deviceID, cfg.subsystemID)
	if err != nil {
		panic(err)
	}
	busID = BusID(pci)
	b.Device(parent, busID, nvidiaVendor, 0x030200)
	virtMode := nvml.GPU_VIRTUALIZATION_MODE_NONE
	if cfg.virtualizationMode != nil {
		virtMode = *cfg.virtualizationMode
	}
	nvlinkCount := OK(cfg.ports)
	if cfg.nvlinkCount != nil {
		nvlinkCount = *cfg.nvlinkCount
	}
	gpu := GPU{
		UUID:               OK(cfg.uuid),
		Name:               OK(cfg.name),
		Architecture:       OK(cfg.architecture),
		PCI:                OK(pci),
		ComputeCapability:  OK(cfg.computeCapability),
		VirtualizationMode: OK(virtMode),
		NVLinkCount:        nvlinkCount,
		Links:              make([]Link, cfg.ports),
	}
	for port := range gpu.Links {
		gpu.Links[port] = Link{
			State:      OK(nvml.FEATURE_DISABLED),
			RemoteType: Fail[nvml.IntNvLinkDeviceType](nvml.ERROR_NOT_SUPPORTED),
			RemotePCI:  Fail[nvml.PciInfo](nvml.ERROR_NOT_SUPPORTED),
			Version:    OK(cfg.nvlinkVersion),
		}
	}
	b.p.GPUs = append(b.p.GPUs, gpu)
	b.p.Proc.File(path.Join("driver/nvidia/gpus", busID, "information"),
		fmt.Sprintf("Model: \t\t %s\nGPU UUID: \t %s\nBus Location: \t %s\n", cfg.name, cfg.uuid, busID))
	return len(b.p.GPUs) - 1
}

// SetNUMANode overrides the sysfs numa_node file of a PCI device (e.g. -1 when
// the kernel does not know the node for a management function).
func (b *Builder) SetNUMANode(node PCINode, numa int) {
	b.p.Sys.File(path.Join(node.dir, "numa_node"), strconv.Itoa(numa)+"\n")
}

// IBDeviceConfig configures an InfiniBand / RDMA device added with IBDevice.
type IBDeviceConfig struct {
	NodeGUID     string
	SysImageGUID string
	NodeType     string
	FWVer        string
	HCAType      string
	BoardID      string
	LinkLayer    string
	State        string
	PhysState    string
	Rate         string
	LID          string
	SMLID        string
	GID0         string
}

// IBDevice adds a /sys/class/infiniband/<name> entry backed by PCI device node.
// SR-IOV physfn/sriov_numvfs are not created unless added separately, matching
// guest VFs (Azure ConnectX-5, Nebius B200 rail VFs) that report vf=no.
func (b *Builder) IBDevice(node PCINode, name string, cfg IBDeviceConfig) {
	base := path.Join("class/infiniband", name)
	b.p.Sys.Symlink(path.Join(base, "device"), "../../../"+node.dir)
	if cfg.NodeGUID != "" {
		b.p.Sys.File(path.Join(base, "node_guid"), cfg.NodeGUID+"\n")
	}
	if cfg.SysImageGUID != "" {
		b.p.Sys.File(path.Join(base, "sys_image_guid"), cfg.SysImageGUID+"\n")
	}
	if cfg.NodeType != "" {
		b.p.Sys.File(path.Join(base, "node_type"), cfg.NodeType+"\n")
	}
	if cfg.FWVer != "" {
		b.p.Sys.File(path.Join(base, "fw_ver"), cfg.FWVer+"\n")
	}
	if cfg.HCAType != "" {
		b.p.Sys.File(path.Join(base, "hca_type"), cfg.HCAType+"\n")
	}
	if cfg.BoardID != "" {
		b.p.Sys.File(path.Join(base, "board_id"), cfg.BoardID+"\n")
	}
	port := path.Join(base, "ports/1")
	if cfg.LinkLayer != "" {
		b.p.Sys.File(path.Join(port, "link_layer"), cfg.LinkLayer+"\n")
	}
	if cfg.State != "" {
		b.p.Sys.File(path.Join(port, "state"), cfg.State+"\n")
	}
	if cfg.PhysState != "" {
		b.p.Sys.File(path.Join(port, "phys_state"), cfg.PhysState+"\n")
	}
	if cfg.Rate != "" {
		b.p.Sys.File(path.Join(port, "rate"), cfg.Rate+"\n")
	}
	if cfg.LID != "" {
		b.p.Sys.File(path.Join(port, "lid"), cfg.LID+"\n")
	}
	if cfg.SMLID != "" {
		b.p.Sys.File(path.Join(port, "sm_lid"), cfg.SMLID+"\n")
	}
	if cfg.GID0 != "" {
		b.p.Sys.File(path.Join(port, "gids/0"), cfg.GID0+"\n")
	}
}

// NVSwitchProc writes /proc/driver/nvidia-nvswitch/devices/<busID>/information
// for a PCI-visible NVSwitch (HGX H100 and A100).
func (b *Builder) NVSwitchProc(busID, biosVersion, uuid, locationID string) {
	busID = strings.ToLower(busID)
	b.p.Proc.File(path.Join("driver/nvidia-nvswitch/devices", busID, "information"),
		fmt.Sprintf("BIOS Version: %s\nUUID: %s\nPhysical location ID: %s\n", biosVersion, uuid, locationID))
}

// LinkUnsupported marks a port as returning ERROR_NOT_SUPPORTED to all getters
// (e.g. links 18-35 of the 0-35 NVLink index space on GB200 NVL72).
func (b *Builder) LinkUnsupported(gpu, port int) {
	b.p.GPUs[gpu].Links[port] = Link{
		State:      Fail[nvml.EnableState](nvml.ERROR_NOT_SUPPORTED),
		RemoteType: Fail[nvml.IntNvLinkDeviceType](nvml.ERROR_NOT_SUPPORTED),
		RemotePCI:  Fail[nvml.PciInfo](nvml.ERROR_NOT_SUPPORTED),
		Version:    Fail[uint32](nvml.ERROR_NOT_SUPPORTED),
	}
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
			statuses := b.unlinkedP2P
			if b.linked[PairKey{from, to}] {
				statuses = b.linkedP2P
			}
			pair := Pair{P2P: map[nvml.GpuP2PCapsIndex]Answer[nvml.GpuP2PStatus]{}}
			for capability, status := range statuses {
				pair.P2P[capability] = OK(status)
			}
			b.p.Pairs[PairKey{from, to}] = pair
		}
	}
	nodes := slices.Sorted(maps.Keys(b.numaNodes))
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
