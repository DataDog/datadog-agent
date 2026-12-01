// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && nvml

// Package platformtest replays a GPU host's topology without the hardware.
//
// A Platform is what the topology readers observe on one host: the NVML answers
// (values and return codes, never derived values), the pairwise P2P answers, and
// the sysfs and /proc trees. Synthetic platforms are written with a Builder (see
// hgx_h100.go) and committed; captures of real hosts are imported with Load
// and never committed (see bundle.go).
// Replay serves a Platform through the seams the readers already have:
// safenvml/testutil.SetupMockNVML for NVML, and fixture roots behind HOST_SYS
// and HOST_PROC for the files.
//
// Platform tests iterate over All(), so adding a platform adds a builder and no
// test code. Mutators derive degraded variants (a link down, a GPU gone) from
// any platform instead of committing one fixture per case.
package platformtest

import (
	"maps"
	"slices"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
)

// Answer is one NVML answer: the value and the return code it came with. A
// value is meaningful only when Ret is SUCCESS, but it is kept as answered,
// because some platforms answer SUCCESS with a placeholder.
type Answer[T any] struct {
	Value T
	Ret   nvml.Return
}

// OK returns a successful answer.
func OK[T any](value T) Answer[T] {
	return Answer[T]{Value: value, Ret: nvml.SUCCESS}
}

// Fail returns an answer with the given error code and a zero value.
func Fail[T any](ret nvml.Return) Answer[T] {
	return Answer[T]{Ret: ret}
}

// Platform is everything the topology readers observe on one host.
type Platform struct {
	// Name identifies the platform, e.g. "hgx-h100". A capture names the
	// platform it was taken on in its manifest, which is how the gated
	// comparison pairs it with the synthetic of the same name.
	Name string

	DriverVersion Answer[string]
	GPUs          []GPU

	// Pairs holds the pairwise answers, keyed by (from, to) device index.
	// NVML answers each direction separately.
	Pairs map[PairKey]Pair

	// Sys and Proc are the trees served behind HOST_SYS and HOST_PROC, with
	// paths relative to /sys and /proc.
	Sys  Tree
	Proc Tree
}

// GPU is one physical GPU, at the position of its NVML device index.
type GPU struct {
	UUID         Answer[string]
	Name         Answer[string]
	Architecture Answer[nvml.DeviceArchitecture]
	PCI          Answer[nvml.PciInfo]
	// ComputeCapability is (major, minor).
	ComputeCapability  Answer[[2]int]
	VirtualizationMode Answer[nvml.GpuVirtualizationMode]

	// NVLinkCount is the answer to field FI_DEV_NVLINK_LINK_COUNT, which is
	// how many ports the readers query.
	NVLinkCount Answer[int]
	// Links answers the per-port getters, by port index. Ports past the end
	// answer INVALID_ARGUMENT, as on hardware.
	Links []Link
}

// Link is what NVML answers for one local NVLink port.
type Link struct {
	State      Answer[nvml.EnableState]
	RemoteType Answer[nvml.IntNvLinkDeviceType]
	RemotePCI  Answer[nvml.PciInfo]
	Version    Answer[uint32]
}

// PairKey is an ordered pair of NVML device indices.
type PairKey struct {
	From, To int
}

// Pair is what NVML answers between two GPUs, from one to the other.
type Pair struct {
	// P2P is GetP2PStatus by capability index. A capability not listed
	// answers NOT_SUPPORTED.
	P2P map[nvml.GpuP2PCapsIndex]Answer[nvml.GpuP2PStatus]
}

// P2PCapabilities lists the capability indices the readers query, in order.
var P2PCapabilities = []nvml.GpuP2PCapsIndex{
	nvml.P2P_CAPS_INDEX_READ,
	nvml.P2P_CAPS_INDEX_WRITE,
	nvml.P2P_CAPS_INDEX_ATOMICS,
	nvml.P2P_CAPS_INDEX_NVLINK,
	nvml.P2P_CAPS_INDEX_PCI,
}

// Clone returns a deep copy, so mutators never change a registered platform.
func (p *Platform) Clone() *Platform {
	out := *p
	out.GPUs = make([]GPU, len(p.GPUs))
	for i, gpu := range p.GPUs {
		gpu.Links = slices.Clone(gpu.Links)
		out.GPUs[i] = gpu
	}
	out.Pairs = make(map[PairKey]Pair, len(p.Pairs))
	for key, pair := range p.Pairs {
		out.Pairs[key] = Pair{P2P: maps.Clone(pair.P2P)}
	}
	out.Sys = p.Sys.Clone()
	out.Proc = p.Proc.Clone()
	return &out
}
