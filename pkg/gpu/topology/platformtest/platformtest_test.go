// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && nvml && test

package platformtest

import (
	"path"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/gpu/resources"
	"github.com/DataDog/datadog-agent/pkg/gpu/safenvml"
)

// replayedDevices replays p and returns the physical GPUs the agent sees, in
// NVML order.
func replayedDevices(t *testing.T, p *Platform) (*Replayed, []safenvml.Device) {
	t.Helper()
	r := Replay(t, p)
	cache := safenvml.NewDeviceCache()
	require.NoError(t, cache.Refresh())
	devices, err := cache.AllPhysicalDevices()
	require.NoError(t, err)
	slices.SortFunc(devices, func(a, b safenvml.Device) int {
		return a.GetDeviceInfo().Index - b.GetDeviceInfo().Index
	})
	return r, devices
}

// TestPlatforms checks that every platform round-trips builder -> replay ->
// readers: the device facts the agent reads are the ones the platform holds.
func TestPlatforms(t *testing.T) {
	for name, p := range All() {
		t.Run(name, func(t *testing.T) {
			r, devices := replayedDevices(t, p)
			require.Len(t, devices, len(p.GPUs))
			for i, device := range devices {
				gpu, info := p.GPUs[i], device.GetDeviceInfo()
				assert.Equal(t, gpu.UUID.Value, info.UUID, "GPU %d", i)
				assert.Equal(t, BusID(gpu.PCI.Value), info.PCIBusID, "GPU %d", i)
				assert.Equal(t, gpu.NVLinkCount.Value, info.NVLinkLinkCount, "GPU %d", i)

				numa, bridges := sysfsPCI(t, r.Platform.Sys, info.PCIBusID)
				assert.Equal(t, numa, info.NUMANode, "GPU %d", i)
				assert.Equal(t, bridges, info.PCIePath, "GPU %d", i)
			}
		})
	}
}

// TestHGXH100 pins what the peering reader derives from the hand-written
// platform.
func TestHGXH100(t *testing.T) {
	p, ok := Get("hgx-h100")
	require.True(t, ok)
	_, devices := replayedDevices(t, p)
	require.Len(t, devices, 8)

	peering := resources.NewPeeringScanner(time.Hour).Scan(time.Now(), devices)
	require.Len(t, peering, 8)
	yes, no := true, false
	nvlinkP2P := resources.P2PCapabilities{Read: &yes, Write: &yes, Atomics: &yes, NVLink: &yes, PCI: &no}
	for i, device := range devices {
		info := device.GetDeviceInfo()
		require.NotNil(t, info.NUMANode, "GPU %d", i)
		assert.Equal(t, i/4, *info.NUMANode, "GPU %d", i)
		assert.Len(t, info.PCIePath, 3, "GPU %d: GPU port, switch upstream port, root port", i)

		gpu := peering[strings.ToLower(info.UUID)]
		require.Len(t, gpu.GPUPeers, 7, "GPU %d", i)
		for _, peer := range gpu.GPUPeers {
			assert.Empty(t, peer.DirectNVLinks, "GPU %d: links go through NVSwitches", i)
			assert.Equal(t, &nvlinkP2P, peer.P2PCapabilities, "GPU %d to %s", i, peer.UUID)
		}
		require.Len(t, gpu.UnresolvedNVLinks, 18, "GPU %d", i)
		perSwitch := map[string]int{}
		for _, link := range gpu.UnresolvedNVLinks {
			assert.Equal(t, "switch", link.RemoteType)
			assert.Equal(t, "4.0", link.Version)
			perSwitch[link.RemotePCIBusID]++
		}
		assert.Equal(t, map[string]int{"0000:c1:00.0": 5, "0000:c2:00.0": 4, "0000:c3:00.0": 4, "0000:c4:00.0": 5}, perSwitch, "GPU %d", i)
	}
}

func TestRegistry(t *testing.T) {
	a, b := All()["hgx-h100"], All()["hgx-h100"]
	a.GPUs[0].Links[0].State = Fail[nvml.EnableState](nvml.ERROR_UNKNOWN)
	assert.NotEqual(t, a.GPUs[0].Links[0], b.GPUs[0].Links[0], "every call builds fresh platforms")

	assert.Panics(t, func() { Register("hgx-h100", hgxH100) }, "a name is registered once")
	assert.Panics(t, func() { Register("Bad Name", hgxH100) })
	_, ok := Get("no-such-platform")
	assert.False(t, ok)
}

func TestBuilderBusIDs(t *testing.T) {
	b := NewBuilder("bus-ids")
	rc := b.RootComplex("0000:10", 0)
	b.GPU(rc, "00000000:1A:00.0", GPUSpec{UUID: "GPU-0"})
	assert.Panics(t, func() { b.GPU(rc, "0000:1b:00.1", GPUSpec{UUID: "GPU-1"}) }, "NVML devices are function 0")
	p := b.Build()
	assert.Equal(t, "0000:1a:00.0", BusID(p.GPUs[0].PCI.Value))
	_, ok := p.Sys.Get("bus/pci/devices/0000:1a:00.0")
	assert.True(t, ok, "the trees use the kernel's form of an NVML bus ID")
	_, ok = p.Proc.Get("driver/nvidia/gpus/0000:1a:00.0/information")
	assert.True(t, ok)
}

// sysfsPCI reads a device's NUMA node and upstream bridges from the tree, the
// way the kernel lays them out.
func sysfsPCI(t *testing.T, sys Tree, busID string) (*int, []string) {
	t.Helper()
	link, ok := sys.Get(path.Join("bus/pci/devices", busID))
	if !ok || link.Link == "" {
		return nil, nil
	}
	dir := path.Clean(path.Join("bus/pci/devices", link.Link))
	var numa *int
	if e, ok := sys.Get(path.Join(dir, "numa_node")); ok {
		n, err := strconv.Atoi(strings.TrimSpace(string(e.Data)))
		require.NoError(t, err)
		if n >= 0 {
			numa = &n
		}
	}
	bridges := []string{}
	components := strings.Split(dir, "/")
	for i := len(components) - 2; i >= 0 && !strings.HasPrefix(components[i], "pci"); i-- {
		bridges = append(bridges, components[i])
	}
	return numa, bridges
}
