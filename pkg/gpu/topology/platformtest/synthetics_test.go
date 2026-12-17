// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && nvml && test

package platformtest

import (
	"path"
	"strings"
	"testing"
	"time"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/gpu/resources"
)

func TestCataloguedBehaviors(t *testing.T) {
	t.Run("gb200-nvl72 placeholder remote PCI and 0-33 NUMA", func(t *testing.T) {
		p, ok := Get("gb200-nvl72")
		require.True(t, ok)
		online, ok := p.Sys.Get("devices/system/node/online")
		require.True(t, ok)
		assert.Equal(t, "0-33\n", string(online.Data))

		_, devices := replayedDevices(t, p)
		require.Len(t, devices, 4)
		shape := Derive(devices)
		for g, gs := range shape.GPUs {
			assert.Equal(t, 18, gs.NVLinkCount, "GPU %d", g)
			assert.Equal(t, 18, gs.UnaddressedSwitchLinks, "GPU %d: NVLink 5 placeholder", g)
			assert.Equal(t, 1, gs.PCIeDepth, "GPU %d", g)
			assert.Equal(t, []string{"5.0"}, gs.Versions, "GPU %d", g)
		}
		// Links 18-35 exist in the 0-35 index space and return NOT_SUPPORTED.
		for g := range p.GPUs {
			require.Len(t, p.GPUs[g].Links, 36)
			assert.Equal(t, nvml.ERROR_NOT_SUPPORTED, p.GPUs[g].Links[18].State.Ret)
		}
	})

	t.Run("gb200-nvl72-degraded GPU cut off the fabric", func(t *testing.T) {
		p, ok := Get("gb200-nvl72-degraded")
		require.True(t, ok)
		for port := range 18 {
			assert.Equal(t, OK(nvml.FEATURE_DISABLED), p.GPUs[3].Links[port].State)
			assert.Equal(t, OK(PlaceholderPCI), p.GPUs[3].Links[port].RemotePCI)
		}
		_, devices := replayedDevices(t, p)
		shape := Derive(devices)
		// Healthy GPUs 0-2 have NVLink P2P with each other, but not with GPU 3
		// (PeeringScanner omits peers with no direct links and no P2P support).
		assert.Equal(t, "++++-", shape.GPUs[0].P2P[1])
		assert.Empty(t, shape.GPUs[0].P2P[3])
		assert.Empty(t, shape.GPUs[3].P2P[0])
	})

	t.Run("hgx-b200 placeholder remote PCI and rail VFs", func(t *testing.T) {
		p, ok := Get("hgx-b200")
		require.True(t, ok)
		_, devices := replayedDevices(t, p)
		require.Len(t, devices, 8)
		shape := Derive(devices)
		for g, gs := range shape.GPUs {
			assert.Equal(t, 18, gs.NVLinkCount, "GPU %d", g)
			assert.Equal(t, 18, gs.UnaddressedSwitchLinks, "GPU %d", g)
			assert.Equal(t, 3, gs.PCIeDepth, "GPU %d", g)
			assert.Equal(t, []string{"5.0"}, gs.Versions, "GPU %d", g)
		}
		// Rail VF mlx5_4 reports MT4126 with no physfn (vf=no).
		hca, ok := p.Sys.Get("class/infiniband/mlx5_4/hca_type")
		require.True(t, ok)
		assert.Equal(t, "MT4126\n", string(hca.Data))
		_, hasPhysfn := p.Sys.Get("bus/pci/devices/0000:aa:00.0/physfn")
		assert.False(t, hasPhysfn)
	})

	t.Run("hgx-a100 enumerates 18 links with 12 present and all-zero EFA node_guid", func(t *testing.T) {
		p, ok := Get("hgx-a100")
		require.True(t, ok)
		for g, gpu := range p.GPUs {
			require.Len(t, gpu.Links, 18, "GPU %d", g)
			assert.Equal(t, OK(12), gpu.NVLinkCount, "GPU %d", g)
			assert.Equal(t, nvml.ERROR_NOT_SUPPORTED, gpu.Links[12].RemoteType.Ret, "GPU %d link 12", g)
		}
		// All 4 EFA devices have an all-zero node_guid.
		for _, dev := range []string{"rdmap16s27", "rdmap32s27", "rdmap144s27", "rdmap160s27"} {
			guid, ok := p.Sys.Get(path.Join("class/infiniband", dev, "node_guid"))
			require.True(t, ok, dev)
			assert.Equal(t, "0000:0000:0000:0000\n", string(guid.Data), dev)
		}
		// 6 NVSwitches in /proc/driver/nvidia-nvswitch/devices.
		_, swProc := p.Proc.Get("driver/nvidia-nvswitch/devices/0000:80:1a.0/information")
		assert.True(t, swProc)

		_, devices := replayedDevices(t, p)
		shape := Derive(devices)
		for g, gs := range shape.GPUs {
			assert.Equal(t, 12, gs.NVLinkCount, "GPU %d", g)
			assert.Equal(t, []int{2, 2, 2, 2, 2, 2}, gs.Switches, "GPU %d", g)
			assert.Equal(t, 0, gs.PCIeDepth, "GPU %d: flat guest PCIe", g)
			assert.Equal(t, []string{"3.0"}, gs.Versions, "GPU %d", g)
		}
	})

	t.Run("azure-a10-vgpu ConnectX-5 vf=no and vGPU mode", func(t *testing.T) {
		p, ok := Get("azure-a10-vgpu")
		require.True(t, ok)
		_, devices := replayedDevices(t, p)
		require.Len(t, devices, 1)
		assert.Equal(t, nvml.GPU_VIRTUALIZATION_MODE_VGPU, devices[0].GetDeviceInfo().VirtualizationMode)
		assert.Empty(t, resources.NewPeeringScanner(time.Hour).Scan(time.Now(), devices))

		for _, dev := range []string{"mlx5_0", "mlx5_1"} {
			hca, ok := p.Sys.Get(path.Join("class/infiniband", dev, "hca_type"))
			require.True(t, ok, dev)
			assert.Equal(t, "MT4120\n", string(hca.Data))
		}
		for _, bdf := range []string{"a750:00:02.0", "0e1f:00:02.0"} {
			_, hasPhysfn := p.Sys.Get(path.Join("bus/pci/devices", bdf, "physfn"))
			assert.False(t, hasPhysfn, bdf)
			_, hasNumVFs := p.Sys.Get(path.Join("bus/pci/devices", bdf, "sriov_numvfs"))
			assert.False(t, hasNumVFs, bdf)
		}
	})

	t.Run("gcp-l4 PCIe P2P without NVLink and non-NVIDIA 0680 device", func(t *testing.T) {
		p, ok := Get("gcp-l4")
		require.True(t, ok)
		cls, ok := p.Sys.Get("devices/pci0000:00/0000:00:01.3/class")
		require.True(t, ok)
		assert.Equal(t, "0x068000\n", string(cls.Data))
		vendor, ok := p.Sys.Get("devices/pci0000:00/0000:00:01.3/vendor")
		require.True(t, ok)
		assert.Equal(t, "0x8086\n", string(vendor.Data))

		_, devices := replayedDevices(t, p)
		require.Len(t, devices, 4)
		peering := resources.NewPeeringScanner(time.Hour).Scan(time.Now(), devices)
		require.Len(t, peering, 4)
		yes, no := true, false
		pcieP2P := resources.P2PCapabilities{Read: &yes, Write: &yes, Atomics: &no, NVLink: &no, PCI: &yes}
		for _, dev := range devices {
			gpu := peering[strings.ToLower(dev.GetDeviceInfo().UUID)]
			require.Len(t, gpu.GPUPeers, 3)
			for _, peer := range gpu.GPUPeers {
				assert.Empty(t, peer.DirectNVLinks)
				assert.Equal(t, &pcieP2P, peer.P2PCapabilities)
			}
		}
	})
}
