// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && nvml && test

package platformtest

import (
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/gpu/resources"
	"github.com/DataDog/datadog-agent/pkg/gpu/safenvml"
	"github.com/DataDog/datadog-agent/pkg/proto/pbgo/genresources"
	"google.golang.org/protobuf/proto"
)

// replayedDevices replays p and returns the physical GPUs the agent sees, in
// NVML order.
func replayedDevices(t *testing.T, p *Platform, mutators ...Mutator) (*Replayed, []safenvml.Device) {
	t.Helper()
	r := Replay(t, p, mutators...)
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
	p := HGXH100()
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
		require.Empty(t, gpu.UnresolvedNVLinks, "GPU %d", i)
		require.Len(t, gpu.SwitchConnections, 18, "GPU %d", i)
		perSwitch := map[string]int{}
		for _, conn := range gpu.SwitchConnections {
			assert.NotEmpty(t, conn.NVSwitchUUID)
			assert.Equal(t, strings.ToLower(conn.NVSwitchUUID), conn.NVSwitchUUID)
			assert.NotNil(t, conn.RemoteNVLinkPort)
			assert.Equal(t, "4.0", conn.Version)
			perSwitch[conn.RemotePCIBusID]++
		}
		assert.Equal(t, map[string]int{"0000:c1:00.0": 5, "0000:c2:00.0": 4, "0000:c3:00.0": 4, "0000:c4:00.0": 5}, perSwitch, "GPU %d", i)
	}
}

type platformEventRecorder struct {
	payloads [][]byte
}

func (r *platformEventRecorder) EventPlatformEvent(payload []byte, _ string) {
	r.payloads = append(r.payloads, payload)
}

func TestHGXH100PublishesNVSwitchesAndSwitchConnections(t *testing.T) {
	Replay(t, HGXH100())
	configmock.New(t).SetInTest("hostname", "hgx-h100-test-host")
	cache := safenvml.NewDeviceCache()
	require.NoError(t, cache.Refresh())

	opts := resources.Options{TTL: 15 * time.Minute, MaxPerRun: 64}
	pub, err := resources.NewPublisher(opts)
	require.NoError(t, err)
	dp, err := resources.NewDeviceProvider(cache, opts)
	require.NoError(t, err)
	sp, err := resources.NewNVSwitchProvider(opts)
	require.NoError(t, err)
	pub.RegisterProvider(resources.PriorityGPUDevice, dp)
	pub.RegisterProvider(resources.PriorityNVSwitch, sp)

	recorder := &platformEventRecorder{}
	require.NoError(t, pub.Publish(time.Unix(1700000000, 0), recorder))
	require.Len(t, recorder.payloads, 12, "8 GPUs + 4 NVSwitches")

	switchKeys := map[string]bool{}
	deviceCount := 0
	for _, raw := range recorder.payloads {
		var ev genresources.GenericResourceEvent
		require.NoError(t, proto.Unmarshal(raw, &ev))
		switch ev.Resource.Type {
		case resources.TypeNVSwitch:
			switchKeys[ev.Resource.Key] = true
			require.True(t, strings.HasPrefix(ev.Resource.Key, "swx-"))
		case resources.TypeGPUDevice:
			deviceCount++
			var dev resources.Device
			require.NoError(t, json.Unmarshal(ev.Resource.FieldsJson, &dev))
			require.Len(t, dev.SwitchConnections, 18)
			require.Empty(t, dev.UnresolvedNVLinks)
			for _, conn := range dev.SwitchConnections {
				require.NotNil(t, conn.RemoteNVLinkPort)
				require.True(t, strings.HasPrefix(conn.NVSwitchUUID, "swx-"))
			}
		}
	}
	require.Equal(t, 8, deviceCount)
	require.Len(t, switchKeys, 4)
}

func TestRegistry(t *testing.T) {
	a, b := All()["hgx-h100"], All()["hgx-h100"]
	a.GPUs[0].Links[0].State = Fail[nvml.EnableState](nvml.ERROR_UNKNOWN)
	assert.NotEqual(t, a.GPUs[0].Links[0], b.GPUs[0].Links[0], "every call builds fresh platforms")

	p, ok := Get("hgx-h100")
	require.True(t, ok)
	assert.Equal(t, "hgx-h100", p.Name)

	_, ok = Get("no-such-platform")
	assert.False(t, ok)
}

func TestBuilderBusIDs(t *testing.T) {
	b := NewBuilder("bus-ids")
	rc := b.RootComplex("0000:10", 0)
	b.GPU(rc, "00000000:1A:00.0", WithUUID("GPU-0"))
	assert.Panics(t, func() { b.GPU(rc, "0000:1b:00.1", WithUUID("GPU-1")) }, "NVML devices are function 0")
	p := b.Build()
	assert.Equal(t, "0000:1a:00.0", BusID(p.GPUs[0].PCI.Value))
	_, ok := p.Sys.Get("bus/pci/devices/0000:1a:00.0")
	assert.True(t, ok, "the trees use the kernel's form of an NVML bus ID")
	_, ok = p.Proc.Get("driver/nvidia/gpus/0000:1a:00.0/information")
	assert.True(t, ok)
}

func TestBuilderOptions(t *testing.T) {
	linked := map[nvml.GpuP2PCapsIndex]nvml.GpuP2PStatus{
		nvml.P2P_CAPS_INDEX_READ: nvml.P2P_STATUS_OK,
	}
	unlinked := map[nvml.GpuP2PCapsIndex]nvml.GpuP2PStatus{
		nvml.P2P_CAPS_INDEX_PCI: nvml.P2P_STATUS_OK,
	}
	b := NewBuilder("opts",
		WithDriverVersion("550.54.15"),
		WithLinkedP2P(linked),
		WithUnlinkedP2P(unlinked),
	)
	// Mutating caller maps must not affect the builder.
	linked[nvml.P2P_CAPS_INDEX_READ] = nvml.P2P_STATUS_NOT_SUPPORTED
	unlinked[nvml.P2P_CAPS_INDEX_PCI] = nvml.P2P_STATUS_NOT_SUPPORTED

	rc := b.RootComplex("0000:10", 0)
	g0 := b.GPU(rc, "0000:11:00.0",
		WithUUID("GPU-0"),
		WithDeviceID(0x233010de),
		WithSubsystemID(0x16c110de),
		WithPorts(1),
		WithNVLinkVersion(6),
	)
	g1 := b.GPU(rc, "0000:12:00.0", WithUUID("GPU-1"), WithPorts(1))
	g2 := b.GPU(rc, "0000:13:00.0", WithUUID("GPU-2"))
	b.NVLink(g0, 0, g1, 0)
	p := b.Build()

	assert.Equal(t, OK("550.54.15"), p.DriverVersion)
	assert.Equal(t, uint32(0x233010de), p.GPUs[0].PCI.Value.PciDeviceId)
	assert.Equal(t, uint32(0x16c110de), p.GPUs[0].PCI.Value.PciSubSystemId)
	assert.Equal(t, OK(nvml.P2P_STATUS_OK), p.Pairs[PairKey{g0, g1}].P2P[nvml.P2P_CAPS_INDEX_READ])
	assert.Equal(t, OK(nvml.P2P_STATUS_OK), p.Pairs[PairKey{g0, g2}].P2P[nvml.P2P_CAPS_INDEX_PCI])
}

func TestTreeWriteToRejectsSymlinkTraversal(t *testing.T) {
	t.Run("in-tree symlink ancestor", func(t *testing.T) {
		outside := t.TempDir()
		dest := t.TempDir()

		var tree Tree
		tree.Symlink("a", outside)
		tree.File("a/escape", "pwned")

		err := tree.WriteTo(dest)
		require.Error(t, err)
		_, statErr := os.Stat(filepath.Join(outside, "escape"))
		assert.ErrorIs(t, statErr, os.ErrNotExist)
	})

	t.Run("pre-existing directory symlink outside root", func(t *testing.T) {
		outside := t.TempDir()
		dest := t.TempDir()
		require.NoError(t, os.Symlink(outside, filepath.Join(dest, "a")))

		var tree Tree
		tree.File("a/escape", "pwned")

		err := tree.WriteTo(dest)
		require.Error(t, err)
		_, statErr := os.Stat(filepath.Join(outside, "escape"))
		assert.ErrorIs(t, statErr, os.ErrNotExist)
	})

	t.Run("pre-existing directory symlink inside root", func(t *testing.T) {
		dest := t.TempDir()
		sub := filepath.Join(dest, "sub")
		require.NoError(t, os.Mkdir(sub, 0o755))
		require.NoError(t, os.Symlink("sub", filepath.Join(dest, "a")))

		var tree Tree
		tree.File("a/inside", "pwned")

		err := tree.WriteTo(dest)
		require.Error(t, err)
		_, statErr := os.Stat(filepath.Join(sub, "inside"))
		assert.ErrorIs(t, statErr, os.ErrNotExist)
	})

	t.Run("pre-existing file symlink", func(t *testing.T) {
		outside := t.TempDir()
		target := filepath.Join(outside, "secret")
		require.NoError(t, os.WriteFile(target, []byte("original"), 0o644))

		dest := t.TempDir()
		require.NoError(t, os.Symlink(target, filepath.Join(dest, "a")))

		var tree Tree
		tree.File("a", "overwritten")

		err := tree.WriteTo(dest)
		require.Error(t, err)
		got, readErr := os.ReadFile(target)
		require.NoError(t, readErr)
		assert.Equal(t, "original", string(got))
	})
}

func TestReplayVGPUPreservesRecordedNVLinkAndP2P(t *testing.T) {
	b := NewBuilder("vgpu-nvlink")
	rc := b.RootComplex("0000:10", 0)
	gpu0 := b.GPU(rc, "0000:11:00.0",
		WithUUID("GPU-00000000-0000-0000-0000-000000000000"),
		WithName("NVIDIA H100 vGPU"),
		WithArchitecture(nvml.DEVICE_ARCH_HOPPER),
		WithDeviceID(0x233010de),
		WithPorts(1),
		WithNVLinkVersion(6),
	)
	gpu1 := b.GPU(rc, "0000:12:00.0",
		WithUUID("GPU-00000000-0000-0000-0000-000000000001"),
		WithName("NVIDIA H100 vGPU"),
		WithArchitecture(nvml.DEVICE_ARCH_HOPPER),
		WithDeviceID(0x233010de),
		WithPorts(1),
		WithNVLinkVersion(6),
	)
	b.NVLink(gpu0, 0, gpu1, 0)
	p := b.Build()
	for i := range p.GPUs {
		p.GPUs[i].VirtualizationMode = OK(nvml.GPU_VIRTUALIZATION_MODE_VGPU)
	}

	_, devices := replayedDevices(t, p)
	require.Len(t, devices, 2)

	for i, dev := range devices {
		mode, err := dev.GetVirtualizationMode()
		require.NoError(t, err, "GPU %d", i)
		assert.Equal(t, nvml.GPU_VIRTUALIZATION_MODE_VGPU, mode, "GPU %d", i)

		remoteType, err := dev.GetNvLinkRemoteDeviceType(0)
		require.NoError(t, err, "GPU %d", i)
		assert.Equal(t, nvml.NVLINK_DEVICE_TYPE_GPU, remoteType, "GPU %d", i)

		remotePCI, err := dev.GetNvLinkRemotePciInfo(0)
		require.NoError(t, err, "GPU %d", i)
		assert.Equal(t, p.GPUs[1-i].PCI.Value, remotePCI, "GPU %d", i)

		version, err := dev.GetNvLinkVersion(0)
		require.NoError(t, err, "GPU %d", i)
		assert.Equal(t, 6, version, "GPU %d", i)

		status, err := dev.GetP2PStatus(devices[1-i], nvml.P2P_CAPS_INDEX_NVLINK)
		require.NoError(t, err, "GPU %d", i)
		assert.Equal(t, nvml.P2P_STATUS_OK, status, "GPU %d", i)

		pciStatus, err := dev.GetP2PStatus(devices[1-i], nvml.P2P_CAPS_INDEX_PCI)
		require.NoError(t, err, "GPU %d", i)
		assert.Equal(t, nvml.P2P_STATUS_NOT_SUPPORTED, pciStatus, "GPU %d", i)
	}
}

func TestBuilderSparseNUMANodes(t *testing.T) {
	for name, tc := range map[string]struct {
		nodes []int
		want  string
	}{
		"sparse":          {nodes: []int{0, 2}, want: "0,2\n"},
		"single non-zero": {nodes: []int{2}, want: "2\n"},
		"contiguous":      {nodes: []int{0, 1, 2}, want: "0-2\n"},
		"mixed runs":      {nodes: []int{0, 1, 3, 4, 6}, want: "0-1,3-4,6\n"},
	} {
		t.Run(name, func(t *testing.T) {
			b := NewBuilder("numa")
			for i, node := range tc.nodes {
				b.RootComplex(fmt.Sprintf("0000:%02x", 0x10+i), node)
			}
			p := b.Build()
			e, ok := p.Sys.Get("devices/system/node/online")
			require.True(t, ok)
			assert.Equal(t, tc.want, string(e.Data))
		})
	}

	t.Run("negative panics", func(t *testing.T) {
		b := NewBuilder("numa")
		assert.Panics(t, func() { b.RootComplex("0000:10", -1) })
	})
}

func TestReplayNVLinkStateBoundsAndErrorValue(t *testing.T) {
	b := NewBuilder("nvlink-state")
	rc := b.RootComplex("0000:10", 0)
	b.GPU(rc, "0000:11:00.0",
		WithUUID("GPU-00000000-0000-0000-0000-000000000000"),
		WithArchitecture(nvml.DEVICE_ARCH_HOPPER),
		WithPorts(1),
	)
	p := b.Build()
	p.GPUs[0].Links[0].State = Answer[nvml.EnableState]{
		Value: nvml.FEATURE_ENABLED,
		Ret:   nvml.ERROR_GPU_IS_LOST,
	}

	r := Replay(t, p)
	dev, ret := r.NVML.DeviceGetHandleByIndex(0)
	require.Equal(t, nvml.SUCCESS, ret)

	var state nvml.EnableState
	require.NotPanics(t, func() {
		state, ret = dev.GetNvLinkState(-1)
	})
	assert.Equal(t, nvml.EnableState(0), state)
	assert.Equal(t, nvml.ERROR_INVALID_ARGUMENT, ret)

	state, ret = dev.GetNvLinkState(1)
	assert.Equal(t, nvml.EnableState(0), state)
	assert.Equal(t, nvml.ERROR_INVALID_ARGUMENT, ret)

	state, ret = dev.GetNvLinkState(0)
	assert.Equal(t, nvml.FEATURE_ENABLED, state)
	assert.Equal(t, nvml.ERROR_GPU_IS_LOST, ret)
}

func TestReplayP2PStatusIndependentOfPeerUUID(t *testing.T) {
	t.Run("peer GetUUID fails", func(t *testing.T) {
		b := NewBuilder("p2p-peer-uuid-error")
		rc := b.RootComplex("0000:10", 0)
		g0 := b.GPU(rc, "0000:11:00.0", WithUUID("GPU-0"), WithPorts(1))
		g1 := b.GPU(rc, "0000:12:00.0", WithUUID("GPU-1"), WithPorts(1))
		b.NVLink(g0, 0, g1, 0)
		p := b.Build()
		p.GPUs[1].UUID = Fail[string](nvml.ERROR_GPU_IS_LOST)

		r := Replay(t, p)
		dev0, ret := r.NVML.DeviceGetHandleByIndex(0)
		require.Equal(t, nvml.SUCCESS, ret)
		dev1, ret := r.NVML.DeviceGetHandleByIndex(1)
		require.Equal(t, nvml.SUCCESS, ret)

		_, uuidRet := dev1.GetUUID()
		require.Equal(t, nvml.ERROR_GPU_IS_LOST, uuidRet)

		status, ret := dev0.GetP2PStatus(dev1, nvml.P2P_CAPS_INDEX_NVLINK)
		assert.Equal(t, nvml.SUCCESS, ret)
		assert.Equal(t, nvml.P2P_STATUS_OK, status)

		_, nilRet := dev0.GetP2PStatus(nil, nvml.P2P_CAPS_INDEX_NVLINK)
		assert.Equal(t, nvml.ERROR_INVALID_ARGUMENT, nilRet)
	})

	t.Run("peers share UUID", func(t *testing.T) {
		b := NewBuilder("p2p-duplicate-uuid")
		rc := b.RootComplex("0000:10", 0)
		g0 := b.GPU(rc, "0000:11:00.0", WithUUID("GPU-0"), WithPorts(1))
		g1 := b.GPU(rc, "0000:12:00.0", WithUUID("GPU-dup"), WithPorts(1))
		_ = b.GPU(rc, "0000:13:00.0", WithUUID("GPU-dup"), WithPorts(1))
		b.NVLink(g0, 0, g1, 0)
		p := b.Build()

		r := Replay(t, p)
		dev0, ret := r.NVML.DeviceGetHandleByIndex(0)
		require.Equal(t, nvml.SUCCESS, ret)
		dev1, ret := r.NVML.DeviceGetHandleByIndex(1)
		require.Equal(t, nvml.SUCCESS, ret)
		dev2, ret := r.NVML.DeviceGetHandleByIndex(2)
		require.Equal(t, nvml.SUCCESS, ret)

		status1, ret := dev0.GetP2PStatus(dev1, nvml.P2P_CAPS_INDEX_NVLINK)
		assert.Equal(t, nvml.SUCCESS, ret)
		assert.Equal(t, nvml.P2P_STATUS_OK, status1)

		status2, ret := dev0.GetP2PStatus(dev2, nvml.P2P_CAPS_INDEX_NVLINK)
		assert.Equal(t, nvml.SUCCESS, ret)
		assert.Equal(t, nvml.P2P_STATUS_NOT_SUPPORTED, status2)
	})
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
