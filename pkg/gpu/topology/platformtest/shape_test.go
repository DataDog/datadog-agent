// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && nvml && test

package platformtest

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"testing"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/gpu/safenvml"
	gpuutil "github.com/DataDog/datadog-agent/pkg/util/gpu"
)

// TestPlatformShapes checks that what the readers derive from every platform
// is what the platform's answers imply.
func TestPlatformShapes(t *testing.T) {
	for name, p := range All() {
		t.Run(name, func(t *testing.T) {
			r, devices := replayedDevices(t, p)
			assert.Equal(t, modelShape(t, r.Platform), Derive(devices))
		})
	}
}

// TestMutators checks that the mutated platforms replay, and that the readers
// see the change.
func TestMutators(t *testing.T) {
	for name, p := range All() {
		t.Run(name+"/link down", func(t *testing.T) {
			port := slices.IndexFunc(p.GPUs[0].Links, func(l Link) bool { return l.RemoteType.Ret == nvml.SUCCESS })
			require.GreaterOrEqual(t, port, 0, "GPU 0 has no connected port")
			before, original := linkCount(modelShape(t, p).GPUs[0]), p.GPUs[0].Links[port]

			r, devices := replayedDevices(t, p, WithLinkDown(0, port))
			got := Derive(devices)
			assert.Equal(t, modelShape(t, r.Platform), got)
			assert.Equal(t, before-1, linkCount(got.GPUs[0]))
			assert.Equal(t, original, p.GPUs[0].Links[port], "the original platform must not change")
		})
		for _, removed := range []int{0, len(p.GPUs) - 1} {
			t.Run(name+"/device removed "+strconv.Itoa(removed), func(t *testing.T) {
				r, devices := replayedDevices(t, p, WithDeviceRemoved(removed))
				require.Len(t, devices, len(p.GPUs)-1)
				for _, device := range devices {
					assert.NotEqual(t, p.GPUs[removed].UUID.Value, device.GetDeviceInfo().UUID)
				}
				_, ok := r.Platform.Sys.Get(path.Join("bus/pci/devices", BusID(p.GPUs[removed].PCI.Value)))
				assert.False(t, ok, "the removed GPU's sysfs entry must be gone")
				assert.Equal(t, modelShape(t, r.Platform), Derive(devices))
			})
		}
	}
}

// TestDeviceRemovedLeavesDanglingLinks checks that removing a GPU keeps its
// peers' direct links, which then land on a GPU the agent cannot see, as when
// a GPU falls off the bus.
func TestDeviceRemovedLeavesDanglingLinks(t *testing.T) {
	b := NewBuilder("direct-links")
	rc := b.RootComplex("0000:00", 0)
	spec := func(i int) GPUSpec {
		return GPUSpec{UUID: fmt.Sprintf("GPU-%d", i), Architecture: nvml.DEVICE_ARCH_AMPERE, Ports: 3, NVLinkVersion: 4}
	}
	for i := range 3 {
		b.GPU(rc, fmt.Sprintf("0000:%02x:00.0", i+1), spec(i))
	}
	b.NVLink(0, 0, 1, 0)
	b.NVLink(0, 1, 1, 1)
	b.NVLink(1, 2, 2, 0)
	p := b.Build()

	r, devices := replayedDevices(t, p, WithDeviceRemoved(1))
	got := Derive(devices)
	assert.Equal(t, modelShape(t, r.Platform), got)
	require.Len(t, got.GPUs, 2)
	for i, want := range []int{2, 1} {
		assert.Empty(t, got.GPUs[i].Direct, "GPU %d", i)
		assert.Equal(t, map[string]int{"gpu": want}, got.GPUs[i].Unresolved, "GPU %d", i)
	}
}

func linkCount(gpu GPUShape) int {
	n := 0
	for _, c := range gpu.Direct {
		n += c
	}
	for _, c := range gpu.Unresolved {
		n += c
	}
	return n
}

func TestMutatorErrors(t *testing.T) {
	p, ok := Get("hgx-h100")
	require.True(t, ok)
	for _, m := range []Mutator{WithLinkDown(-1, 0), WithLinkDown(0, 99), WithDeviceRemoved(len(p.GPUs))} {
		_, err := Apply(p, m)
		assert.Error(t, err)
	}
}

// TestCaptureMatchesSynthetic compares each local capture with the synthetic
// of the same name: the readers must derive the same shape from both, with
// identifiers normalized to indices. It is the only platform test that skips,
// because captures are never committed; point GPU_TOPOLOGY_CAPTURES at a
// directory of imported bundles to run it.
func TestCaptureMatchesSynthetic(t *testing.T) {
	root := os.Getenv(CapturesEnv)
	if root == "" {
		t.Skipf("set %s to a directory of imported captures to compare them with the synthetics", CapturesEnv)
	}
	dirs, err := FindBundles(root)
	require.NoError(t, err)
	require.NotEmpty(t, dirs, "no bundle under %s", root)
	for _, dir := range dirs {
		rel, _ := filepath.Rel(root, dir)
		t.Run(rel, func(t *testing.T) {
			b, err := Load(dir)
			require.NoError(t, err)
			synthetic, ok := Get(b.Manifest.Platform)
			require.True(t, ok, "no synthetic named %q to compare with", b.Manifest.Platform)
			captured, err := b.Platform()
			require.NoError(t, err)

			_, capturedDevices := replayedDevices(t, captured)
			capturedShape := Derive(capturedDevices)
			_, syntheticDevices := replayedDevices(t, synthetic)
			assert.Equal(t, Derive(syntheticDevices), capturedShape,
				"the synthetic %s does not derive what the capture in %s does", b.Manifest.Platform, dir)
		})
	}
}

// modelShape computes, from the platform's answers alone, the shape the
// readers must derive. It restates the peering rules the readers document:
// a port is reported when its remote type answers; it is a direct link when
// it lands on another GPU of the host by bus ID; a peer is published when
// directly linked or when one P2P capability is supported.
func modelShape(t *testing.T, p *Platform) Shape {
	t.Helper()
	byBDF := map[string]int{}
	for i, gpu := range p.GPUs {
		byBDF[BusID(gpu.PCI.Value)] = i
	}
	shape := Shape{PCIeShared: map[string]int{}}
	paths := make([][]string, len(p.GPUs))
	for i, gpu := range p.GPUs {
		g := GPUShape{
			PCIeDepth:  -1,
			Direct:     map[int]int{},
			Unresolved: map[string]int{},
			P2P:        map[int]string{},
			Failed:     map[string]int{},
		}
		numa, bridges := sysfsPCI(t, p.Sys, BusID(gpu.PCI.Value))
		g.NUMANode = numa
		if bridges != nil {
			g.PCIeDepth = len(bridges)
			paths[i] = bridges
		}
		if gpu.NVLinkCount.Ret == nvml.SUCCESS && gpu.NVLinkCount.Value > 0 {
			g.NVLinkCount = gpu.NVLinkCount.Value
		}
		fail := func(name string, ret nvml.Return) {
			if ret != nvml.SUCCESS {
				g.Failed[name+" "+ReturnName(ret)]++
			}
		}
		var versions []string
		perSwitch := map[string]int{}
		for port := range g.NVLinkCount {
			link := Link{
				RemoteType: Fail[nvml.IntNvLinkDeviceType](nvml.ERROR_INVALID_ARGUMENT),
				RemotePCI:  Fail[nvml.PciInfo](nvml.ERROR_INVALID_ARGUMENT),
				Version:    Fail[uint32](nvml.ERROR_INVALID_ARGUMENT),
			}
			if port < len(gpu.Links) {
				link = gpu.Links[port]
			}
			fail("GetNvLinkRemoteDeviceType", link.RemoteType.Ret)
			if link.RemoteType.Ret != nvml.SUCCESS {
				continue
			}
			fail("GetNvLinkRemotePciInfo", link.RemotePCI.Ret)
			fail("GetNvLinkVersion", link.Version.Ret)
			version := ""
			if link.Version.Ret == nvml.SUCCESS {
				version = safenvml.NVLinkVersionString(int(link.Version.Value))
			}
			versions = append(versions, version)
			remote := ""
			if link.RemotePCI.Ret == nvml.SUCCESS && !gpuutil.IsUnsetPCIInfo(link.RemotePCI.Value) {
				remote = BusID(link.RemotePCI.Value)
			}
			kind := map[nvml.IntNvLinkDeviceType]string{
				nvml.NVLINK_DEVICE_TYPE_GPU: "gpu", nvml.NVLINK_DEVICE_TYPE_SWITCH: "switch", nvml.NVLINK_DEVICE_TYPE_IBMNPU: "other",
			}[link.RemoteType.Value]
			if kind == "" {
				kind = "unknown"
			}
			if peer, ok := byBDF[remote]; ok && remote != "" && kind == "gpu" && peer != i {
				g.Direct[peer]++
				continue
			}
			g.Unresolved[kind]++
			if kind == "switch" {
				if remote == "" {
					g.UnaddressedSwitchLinks++
				} else {
					perSwitch[remote]++
				}
			}
		}
		g.Switches = switchCounts(perSwitch)
		slices.Sort(versions)
		g.Versions = slices.Compact(versions)

		for j := range p.GPUs {
			if j == i {
				continue
			}
			pair := p.Pairs[PairKey{From: i, To: j}]
			flags, known, supported := "", false, false
			for _, capability := range P2PCapabilities {
				answer, ok := pair.P2P[capability]
				if !ok {
					// Unrecorded, which the replay answers as the mock does.
					answer = Fail[nvml.GpuP2PStatus](nvml.ERROR_NOT_SUPPORTED)
				}
				fail(fmt.Sprintf("GetP2PStatus(%d)", capability), answer.Ret)
				switch {
				case answer.Ret != nvml.SUCCESS:
					flags += "?"
				case answer.Value == nvml.P2P_STATUS_OK:
					flags, known, supported = flags+"+", true, true
				case answer.Value == nvml.P2P_STATUS_UNKNOWN:
					flags += "?"
				default:
					flags, known = flags+"-", true
				}
			}
			if known && (supported || g.Direct[j] > 0) {
				g.P2P[j] = flags
			}
		}
		shape.GPUs = append(shape.GPUs, g)
	}
	for i := range paths {
		for j := i + 1; j < len(paths); j++ {
			if paths[i] != nil && paths[j] != nil {
				shape.PCIeShared[fmt.Sprintf("%d-%d", i, j)] = sharedSuffix(paths[i], paths[j])
			}
		}
	}
	return shape
}
