// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && nvml && test

package platformtest_test

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/gpu/resources"
	"github.com/DataDog/datadog-agent/pkg/gpu/safenvml"
	"github.com/DataDog/datadog-agent/pkg/gpu/topology/platformtest"
	_ "github.com/DataDog/datadog-agent/pkg/gpu/topology/platformtest/synthetic"
	"github.com/DataDog/datadog-agent/pkg/util/kernel"
	"github.com/DataDog/datadog-agent/pkg/util/pci"
)

func TestAllPlatformsRoundTrip(t *testing.T) {
	all := platformtest.All()
	require.NotEmpty(t, all, "expected registered synthetic platforms")

	for name, p := range all {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, p.Validate())
			replayed := platformtest.Replay(t, p)

			require.Equal(t, replayed.ProcRoot, kernel.ProcFSRoot())
			require.Equal(t, replayed.SysRoot, kernel.SysFSRoot())

			cache := safenvml.NewDeviceCache()
			require.NoError(t, cache.Refresh())
			devices, err := cache.AllPhysicalDevices()
			require.NoError(t, err)
			require.Len(t, devices, len(p.NVML.Devices))

			peering := resources.NewPeeringScanner(0).Scan(time.Now(), devices)
			snap := resources.Snapshot(devices, peering)

			// vGPU devices are excluded from physical peering, but still appear in Snapshot.
			require.Len(t, snap, len(p.NVML.Devices))

			sysfs := pci.NewSysfs(replayed.SysRoot)
			for _, dev := range devices {
				phys := dev.(*safenvml.PhysicalDevice)
				if phys.PCIBusID != "" {
					_, err := sysfs.UpstreamBridges(phys.PCIBusID)
					require.NoError(t, err, "pci UpstreamBridges failed for %s", phys.PCIBusID)
				}
			}

			// Verify InfiniBand device symlinks resolve to valid PCI device directories.
			ibDir := filepath.Join(replayed.SysRoot, "class", "infiniband")
			if ibEntries, err := os.ReadDir(ibDir); err == nil {
				for _, entry := range ibEntries {
					devLink := filepath.Join(ibDir, entry.Name(), "device")
					resolved, err := filepath.EvalSymlinks(devLink)
					require.NoError(t, err, "IB device symlink %s failed to resolve", devLink)
					info, err := os.Stat(resolved)
					require.NoError(t, err)
					require.True(t, info.IsDir())
				}
			}
		})
	}
}

func TestMutators(t *testing.T) {
	b, ok := platformtest.Get("hgx-a100-p4d")
	require.True(t, ok)

	t.Run("WithLinkDown", func(t *testing.T) {
		replayed := platformtest.Replay(t, b, platformtest.WithLinkDown(0, 0))
		state, ret := replayed.MockNVML.Device(0).GetNvLinkState(0)
		require.Equal(t, nvml.SUCCESS, ret)
		require.Equal(t, nvml.FEATURE_DISABLED, state)
	})

	t.Run("WithDeviceRemoved", func(t *testing.T) {
		platformtest.Replay(t, b, platformtest.WithDeviceRemoved(0))
		cache := safenvml.NewDeviceCache()
		require.NoError(t, cache.Refresh())
		devices, err := cache.AllPhysicalDevices()
		require.NoError(t, err)
		require.Len(t, devices, len(b.NVML.Devices)-1)
	})
}

func TestLoadBundleRoundTrip(t *testing.T) {
	b, ok := platformtest.Get("l4-pcie")
	require.True(t, ok)

	dir := t.TempDir()
	rawDir := filepath.Join(dir, "raw")
	require.NoError(t, os.MkdirAll(rawDir, 0o755))

	writeJSON := func(path string, v any) {
		data, err := json.MarshalIndent(v, "", "  ")
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(path, data, 0o644))
	}
	writeJSON(filepath.Join(dir, "manifest.json"), b.Manifest)
	writeJSON(filepath.Join(rawDir, "nvml.json"), b.NVML)
	writeJSON(filepath.Join(rawDir, "sysfs.json"), b.Sysfs)
	writeJSON(filepath.Join(rawDir, "proc.json"), b.Proc)

	loaded, err := platformtest.LoadBundle(dir)
	require.NoError(t, err)
	replayed := platformtest.Replay(t, loaded)

	cache := safenvml.NewDeviceCache()
	require.NoError(t, cache.Refresh())
	devices, err := cache.AllPhysicalDevices()
	require.NoError(t, err)
	require.Len(t, devices, len(b.NVML.Devices))
	_ = replayed
}

// TestNoCapturesInTestdata fails CI if anything capture-shaped is committed under testdata/.
func TestNoCapturesInTestdata(t *testing.T) {
	gpuRoot := filepath.Join("..", "..")
	err := filepath.WalkDir(gpuRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !d.IsDir() && strings.Contains(filepath.ToSlash(path), "/testdata/") {
			base := d.Name()
			if base == "manifest.json" || base == "nvml.json" || base == "sysfs.json" || base == "proc.json" {
				t.Errorf("capture-shaped file %q must never be committed under testdata/", path)
			}
		}
		return nil
	})
	require.NoError(t, err)
}

type derivedShape struct {
	DeviceCount       int
	NVLinkCounts      []int
	UnresolvedCounts  []int
	PeerPairIndices   [][2]int
	PCIeBridgeDepths  []int
	FailedNVLinkCalls []int
}

func extractShape(t *testing.T, b *platformtest.Bundle) derivedShape {
	t.Helper()
	replayed := platformtest.Replay(t, b)
	cache := safenvml.NewDeviceCache()
	require.NoError(t, cache.Refresh())
	devices, err := cache.AllPhysicalDevices()
	require.NoError(t, err)

	peering := resources.NewPeeringScanner(0).Scan(time.Now(), devices)
	sysfs := pci.NewSysfs(replayed.SysRoot)

	idxByUUID := make(map[string]int, len(devices))
	for i, dev := range devices {
		idxByUUID[strings.ToLower(dev.GetDeviceInfo().UUID)] = i
	}

	shape := derivedShape{
		DeviceCount: len(devices),
	}
	for i, dev := range devices {
		phys := dev.(*safenvml.PhysicalDevice)
		uuid := strings.ToLower(phys.UUID)
		p := peering[uuid]

		shape.NVLinkCounts = append(shape.NVLinkCounts, phys.NVLinkLinkCount)
		shape.UnresolvedCounts = append(shape.UnresolvedCounts, len(p.UnresolvedNVLinks))
		for _, peer := range p.GPUPeers {
			if j, ok := idxByUUID[strings.ToLower(peer.UUID)]; ok {
				shape.PeerPairIndices = append(shape.PeerPairIndices, [2]int{i, j})
			}
		}

		if phys.PCIBusID != "" {
			if bridges, err := sysfs.UpstreamBridges(phys.PCIBusID); err == nil {
				shape.PCIeBridgeDepths = append(shape.PCIeBridgeDepths, len(bridges))
			}
		}

		var failed int
		if i < len(b.NVML.Devices) {
			for _, link := range b.NVML.Devices[i].NVLinks {
				if link.State.Return != 0 {
					failed++
				}
			}
		}
		shape.FailedNVLinkCalls = append(shape.FailedNVLinkCalls, failed)
	}
	sort.Slice(shape.PeerPairIndices, func(a, c int) bool {
		if shape.PeerPairIndices[a][0] != shape.PeerPairIndices[c][0] {
			return shape.PeerPairIndices[a][0] < shape.PeerPairIndices[c][0]
		}
		return shape.PeerPairIndices[a][1] < shape.PeerPairIndices[c][1]
	})
	return shape
}

// TestCaptureMatchesSynthetic is the only gated test in the suite: when a local
// capture directory is provided via GPU_TOPO_CAPTURE_DIR, it verifies that the
// capture and its matching synthetic builder agree on derived structural shape.
func TestCaptureMatchesSynthetic(t *testing.T) {
	captureDir := os.Getenv("GPU_TOPO_CAPTURE_DIR")
	if captureDir == "" {
		t.Skip("set GPU_TOPO_CAPTURE_DIR to compare a local capture against its synthetic platform")
	}

	captured, err := platformtest.LoadBundle(captureDir)
	require.NoError(t, err)

	platformName := os.Getenv("GPU_TOPO_CAPTURE_PLATFORM")
	if platformName == "" {
		platformName = captured.Manifest.Platform
	}
	require.NotEmpty(t, platformName, "set GPU_TOPO_CAPTURE_PLATFORM or manifest.platform")

	syntheticBundle, ok := platformtest.Get(platformName)
	require.True(t, ok, "unknown synthetic platform %q", platformName)

	want := extractShape(t, captured)
	got := extractShape(t, syntheticBundle)
	require.Equal(t, want, got, "derived structural shape mismatch between capture and synthetic %q", platformName)
}
