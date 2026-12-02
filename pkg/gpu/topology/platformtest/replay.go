// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && nvml && test

package platformtest

import (
	"maps"
	"os"
	"testing"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	nvmlmock "github.com/NVIDIA/go-nvml/pkg/nvml/mock"
	"github.com/stretchr/testify/require"

	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	ddnvml "github.com/DataDog/datadog-agent/pkg/gpu/safenvml"
	safenvmltestutil "github.com/DataDog/datadog-agent/pkg/gpu/safenvml/testutil"
	"github.com/DataDog/datadog-agent/pkg/gpu/testutil"
	"github.com/DataDog/datadog-agent/pkg/util/kernel"
)

// Replayed is a platform being served to the code under test.
type Replayed struct {
	// Platform is the platform as served, mutators applied. The one passed
	// to Replay is not changed.
	Platform *Platform
	// NVML is the mock answering NVML, nil when Mokka does.
	NVML *testutil.MockNVML
	// SysRoot and ProcRoot are the fixture roots behind HOST_SYS and
	// HOST_PROC.
	SysRoot  string
	ProcRoot string
}

// Replay serves p, with the mutators applied, until the end of the test:
// NVML through safenvml/testutil.SetupMockNVML, /sys behind HOST_SYS and
// safenvml's PCI reader, and /proc behind HOST_PROC through
// kernel.WithFakeProcFS. It changes process-wide state, so tests that replay
// must not run in parallel.
func Replay(tb testing.TB, p *Platform, mutators ...Mutator) *Replayed {
	tb.Helper()
	p, err := Apply(p, mutators...)
	require.NoError(tb, err)

	r := replayFiles(tb, p)
	r.NVML = safenvmltestutil.SetupMockNVML(tb, NVMLOptions(p)...)
	// SetupMockNVML points safenvml's PCI reader at an empty directory; serve
	// the platform's tree instead.
	ddnvml.WithMockPCISysfs(tb, r.SysRoot)
	return r
}

// ReplayMokka serves p like Replay, but NVML through Mokka's library at lib,
// loaded the way the agent loads libnvidia-ml.so, with gpu.nvml_lib_path.
// Mokka answers MokkaAnswers(p), not p.
//
// Mokka reads its profile once, from the environment the process started
// with: setting MOCK_NVML_CONFIG in a test is too late. The process must
// have been started with MOCK_NVML_CONFIG naming MokkaProfile(p), so it
// replays at most one platform this way.
func ReplayMokka(tb testing.TB, p *Platform, lib string) *Replayed {
	tb.Helper()
	want, err := MokkaProfile(p)
	require.NoError(tb, err)
	profilePath := os.Getenv(MokkaProfileEnv)
	require.NotEmpty(tb, profilePath, "start the process with %s naming the platform's profile", MokkaProfileEnv)
	got, err := os.ReadFile(profilePath)
	require.NoError(tb, err)
	require.Equal(tb, string(want), string(got), "%s is not the platform's profile", MokkaProfileEnv)

	r := replayFiles(tb, MokkaAnswers(p))
	configmock.New(tb).SetInTest("gpu.nvml_lib_path", lib)
	ddnvml.WithMockPCISysfs(tb, r.SysRoot)
	return r
}

func replayFiles(tb testing.TB, p *Platform) *Replayed {
	tb.Helper()
	r := &Replayed{Platform: p, SysRoot: tb.TempDir(), ProcRoot: tb.TempDir()}
	require.NoError(tb, p.Sys.WriteTo(r.SysRoot))
	require.NoError(tb, p.Proc.WriteTo(r.ProcRoot))

	kernel.WithFakeProcFS(tb, r.ProcRoot)
	tb.Setenv("HOST_SYS", r.SysRoot)
	kernel.ResetProcSysRootCachesForTest()
	return r
}

// NVMLOptions returns the SetupMockNVML options that answer the platform's
// NVML calls, for unit tests that combine them with options of their own.
// Later options override earlier ones.
func NVMLOptions(p *Platform) []testutil.NvmlMockOption {
	uuids := make([]string, len(p.GPUs))
	for i, gpu := range p.GPUs {
		uuids[i] = gpu.UUID.Value
	}
	driver := p.DriverVersion
	opts := []testutil.NvmlMockOption{
		testutil.WithPhysicalDeviceUUIDs(uuids),
		testutil.WithCustomLibHook(func(lib *nvmlmock.Interface) {
			lib.SystemGetDriverVersionFunc = func() (string, nvml.Return) {
				return driver.Value, driver.Ret
			}
		}),
	}
	for i := range p.GPUs {
		opts = append(opts, testutil.WithDeviceOptions(i, deviceOptions(p, i, uuids)...))
	}
	return opts
}

func deviceOptions(p *Platform, index int, uuids []string) []testutil.NvmlDeviceOption {
	gpu := p.GPUs[index]
	var opts []testutil.NvmlDeviceOption
	if name := archName(gpu.Architecture.Value); gpu.Architecture.Ret == nvml.SUCCESS && name != "" {
		// The mock gates other APIs on the architecture.
		opts = append(opts, testutil.WithArchitecture(name))
	}
	if gpu.VirtualizationMode.Ret == nvml.SUCCESS && gpu.VirtualizationMode.Value == nvml.GPU_VIRTUALIZATION_MODE_VGPU {
		opts = append(opts, testutil.WithDeviceFeatureMode(testutil.DeviceFeatureVGPU))
	}

	// NVLink: WithNVLinkStates answers the per-port state; the version and
	// remote-end getters are hooked directly below so recorded answers win
	// over mode gates such as DeviceFeatureVGPU.
	states := make([]nvml.EnableState, len(gpu.Links))
	stateErrors := map[int]nvml.Return{}
	generation := 0
	for port, link := range gpu.Links {
		states[port] = link.State.Value
		if link.State.Ret != nvml.SUCCESS {
			stateErrors[port] = link.State.Ret
		}
		if link.Version.Ret == nvml.SUCCESS {
			generation = max(generation, int(link.Version.Value))
		}
	}
	if len(gpu.Links) > 0 {
		// The mock answers NOT_SUPPORTED to every NVLink getter of a device
		// without a generation, whatever the per-port options say.
		generation = max(generation, 1)
	}
	opts = append(opts,
		testutil.WithNVLinkGeneration(generation),
		testutil.WithNVLinkStates(states, stateErrors),
		// After WithNVLinkStates, which sets the link count to len(states):
		// a platform can enumerate more ports than it counts.
		testutil.WithFieldValuesPartialOverride(map[uint32]testutil.MockFieldValue{
			nvml.FI_DEV_NVLINK_LINK_COUNT: {
				Value:     uint64(max(gpu.NVLinkCount.Value, 0)),
				ValueType: nvml.VALUE_TYPE_UNSIGNED_INT,
				Return:    gpu.NVLinkCount.Ret,
			},
		}),
	)

	p2p := map[string]map[nvml.GpuP2PCapsIndex]Answer[nvml.GpuP2PStatus]{}
	for peer := range p.GPUs {
		pair, ok := p.Pairs[PairKey{From: index, To: peer}]
		if !ok || peer == index {
			continue
		}
		p2p[uuids[peer]] = maps.Clone(pair.P2P)
	}
	if gpu.PCI.Ret == nvml.SUCCESS {
		opts = append(opts, testutil.WithPCIInfo(gpu.PCI.Value))
	}

	// Identity, remote NVLink, and P2P answers, answered exactly, failures included.
	links := gpu.Links
	opts = append(opts, testutil.WithCustomHook(func(d *testutil.MockDevice) {
		d.GetUUIDFunc = func() (string, nvml.Return) { return gpu.UUID.Value, gpu.UUID.Ret }
		d.GetNameFunc = func() (string, nvml.Return) { return gpu.Name.Value, gpu.Name.Ret }
		d.GetArchitectureFunc = func() (nvml.DeviceArchitecture, nvml.Return) {
			return gpu.Architecture.Value, gpu.Architecture.Ret
		}
		d.GetPciInfoFunc = func() (nvml.PciInfo, nvml.Return) { return gpu.PCI.Value, gpu.PCI.Ret }
		d.GetCudaComputeCapabilityFunc = func() (int, int, nvml.Return) {
			return gpu.ComputeCapability.Value[0], gpu.ComputeCapability.Value[1], gpu.ComputeCapability.Ret
		}
		d.GetVirtualizationModeFunc = func() (nvml.GpuVirtualizationMode, nvml.Return) {
			return gpu.VirtualizationMode.Value, gpu.VirtualizationMode.Ret
		}
		d.GetNvLinkVersionFunc = func(port int) (uint32, nvml.Return) {
			if port < 0 || port >= len(links) {
				return 0, nvml.ERROR_INVALID_ARGUMENT
			}
			return links[port].Version.Value, links[port].Version.Ret
		}
		d.GetNvLinkRemoteDeviceTypeFunc = func(port int) (nvml.IntNvLinkDeviceType, nvml.Return) {
			if port < 0 || port >= len(links) {
				return 0, nvml.ERROR_INVALID_ARGUMENT
			}
			return links[port].RemoteType.Value, links[port].RemoteType.Ret
		}
		d.GetNvLinkRemotePciInfoFunc = func(port int) (nvml.PciInfo, nvml.Return) {
			if port < 0 || port >= len(links) {
				return nvml.PciInfo{}, nvml.ERROR_INVALID_ARGUMENT
			}
			return links[port].RemotePCI.Value, links[port].RemotePCI.Ret
		}
		d.GetP2PStatusFunc = func(peer nvml.Device, capIndex nvml.GpuP2PCapsIndex) (nvml.GpuP2PStatus, nvml.Return) {
			if peer == nil {
				return 0, nvml.ERROR_INVALID_ARGUMENT
			}
			peerUUID, ret := peer.GetUUID()
			if ret != nvml.SUCCESS {
				return 0, ret
			}
			answer, ok := p2p[peerUUID][capIndex]
			if !ok {
				return 0, nvml.ERROR_NOT_SUPPORTED
			}
			return answer.Value, answer.Ret
		}
	}))
	return opts
}

func archName(arch nvml.DeviceArchitecture) string {
	for _, name := range []string{"kepler", "maxwell", "pascal", "volta", "turing", "ampere", "hopper", "ada", "blackwell"} {
		if a, _, _ := testutil.ArchNameToNVML(name); a == arch {
			return name
		}
	}
	return ""
}
