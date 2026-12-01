// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && nvml

package platformtest

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/DataDog/datadog-agent/pkg/gpu/resources"
	"github.com/DataDog/datadog-agent/pkg/gpu/safenvml"
)

// Shape is what the readers derive from a platform, with every identifier
// replaced by an index, so that a capture and the synthetic it stands for can
// be compared although their UUIDs and bus IDs differ. GPUs are indexed in
// NVML order; NVSwitches by order of first appearance.
type Shape struct {
	GPUs []GPUShape
	// PCIeShared counts the bridges two GPUs share on their way to the host
	// bridge, keyed "i-j" with i < j, when both paths are known: 0 means
	// different root ports, len(path) the same switch.
	PCIeShared map[string]int
}

// GPUShape is one GPU of a Shape.
type GPUShape struct {
	NUMANode *int
	// PCIeDepth is the number of bridges above the GPU, or -1 when unknown.
	PCIeDepth   int
	NVLinkCount int
	// Direct counts the direct NVLinks towards each peer GPU.
	Direct map[int]int
	// Unresolved counts the unresolved NVLinks by remote type.
	Unresolved map[string]int
	// Switches lists the NVSwitches the unresolved switch links land on,
	// with the number of links to each; links without a remote address count
	// under -1.
	Switches map[int]int
	// Versions are the distinct NVLink versions of the GPU's links.
	Versions []string
	// P2P is the published capabilities towards each peer, as five
	// characters for read, write, atomics, NVLink and PCI: + supported,
	// - unsupported, ? unknown.
	P2P map[int]string
	// Failed counts the failed NVML calls behind the peering, by getter and
	// return code, e.g. "GetNvLinkRemotePciInfo NOT_SUPPORTED".
	Failed map[string]int
}

// Derive runs the readers over devices, the physical GPUs of the replayed
// platform in NVML order, and returns what they derived.
func Derive(devices []safenvml.Device) Shape {
	var physical []*safenvml.PhysicalDevice
	for _, device := range devices {
		if p, ok := device.(*safenvml.PhysicalDevice); ok {
			physical = append(physical, p)
		}
	}
	index := map[string]int{}
	for i, device := range physical {
		index[strings.ToLower(device.UUID)] = i
	}
	peering := resources.NewPeeringScanner(time.Hour).Scan(time.Now(), devices)

	shape := Shape{PCIeShared: map[string]int{}}
	switches := map[string]int{}
	for _, device := range physical {
		gpu := GPUShape{
			NUMANode:    device.NUMANode,
			PCIeDepth:   -1,
			NVLinkCount: device.NVLinkLinkCount,
			Direct:      map[int]int{},
			Unresolved:  map[string]int{},
			Switches:    map[int]int{},
			P2P:         map[int]string{},
			Failed:      failedCalls(device, physical),
		}
		if device.PCIePath != nil {
			gpu.PCIeDepth = len(device.PCIePath)
		}
		var versions []string
		peers := peering[strings.ToLower(device.UUID)]
		for _, peer := range peers.GPUPeers {
			j := index[peer.UUID]
			if len(peer.DirectNVLinks) > 0 {
				gpu.Direct[j] = len(peer.DirectNVLinks)
			}
			for _, link := range peer.DirectNVLinks {
				versions = append(versions, link.Version)
			}
			if peer.P2PCapabilities != nil {
				gpu.P2P[j] = p2pString(*peer.P2PCapabilities)
			}
		}
		for _, link := range peers.UnresolvedNVLinks {
			gpu.Unresolved[link.RemoteType]++
			versions = append(versions, link.Version)
			if link.RemoteType != "switch" {
				continue
			}
			sw := -1
			if link.RemotePCIBusID != "" {
				if _, ok := switches[link.RemotePCIBusID]; !ok {
					switches[link.RemotePCIBusID] = len(switches)
				}
				sw = switches[link.RemotePCIBusID]
			}
			gpu.Switches[sw]++
		}
		slices.Sort(versions)
		gpu.Versions = slices.Compact(versions)
		shape.GPUs = append(shape.GPUs, gpu)
	}
	for i := range physical {
		for j := i + 1; j < len(physical); j++ {
			a, b := physical[i].PCIePath, physical[j].PCIePath
			if a == nil || b == nil {
				continue
			}
			shape.PCIeShared[fmt.Sprintf("%d-%d", i, j)] = sharedSuffix(a, b)
		}
	}
	return shape
}

// sharedSuffix counts the bridges two paths, ordered from the device towards
// the root port, have in common at their root end.
func sharedSuffix(a, b []string) int {
	n := 0
	for n < len(a) && n < len(b) && a[len(a)-1-n] == b[len(b)-1-n] {
		n++
	}
	return n
}

func p2pString(c resources.P2PCapabilities) string {
	var sb strings.Builder
	for _, v := range []*bool{c.Read, c.Write, c.Atomics, c.NVLink, c.PCI} {
		switch {
		case v == nil:
			sb.WriteByte('?')
		case *v:
			sb.WriteByte('+')
		default:
			sb.WriteByte('-')
		}
	}
	return sb.String()
}

// failedCalls replays the NVML calls the peering scan makes and counts the
// failures, which the scanner itself only logs.
func failedCalls(device *safenvml.PhysicalDevice, all []*safenvml.PhysicalDevice) map[string]int {
	failed := map[string]int{}
	record := func(name string, err error) {
		if err == nil {
			return
		}
		var apiErr *safenvml.NvmlAPIError
		ret := "error"
		if errors.As(err, &apiErr) {
			ret = ReturnName(apiErr.NvmlErrorCode)
		}
		failed[name+" "+ret]++
	}
	for link := range device.NVLinkLinkCount {
		_, err := device.GetNvLinkRemoteDeviceType(link)
		record("GetNvLinkRemoteDeviceType", err)
		_, err = device.GetNvLinkRemotePciInfo(link)
		record("GetNvLinkRemotePciInfo", err)
		_, err = device.GetNvLinkVersion(link)
		record("GetNvLinkVersion", err)
	}
	for _, peer := range all {
		if peer == device {
			continue
		}
		for _, capability := range P2PCapabilities {
			_, err := device.GetP2PStatus(peer, capability)
			record(fmt.Sprintf("GetP2PStatus(%d)", capability), err)
		}
	}
	return failed
}
