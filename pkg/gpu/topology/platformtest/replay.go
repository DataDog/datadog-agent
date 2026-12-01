// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && nvml && test

package platformtest

import (
	"testing"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	nvmlmock "github.com/NVIDIA/go-nvml/pkg/nvml/mock"
	"github.com/stretchr/testify/require"

	ddnvml "github.com/DataDog/datadog-agent/pkg/gpu/safenvml"
	safenvmltestutil "github.com/DataDog/datadog-agent/pkg/gpu/safenvml/testutil"
	"github.com/DataDog/datadog-agent/pkg/gpu/testutil"
	"github.com/DataDog/datadog-agent/pkg/util/kernel"
)

// Replayed is a platform being served to the code under test.
type Replayed struct {
	// Platform is the platform as served, a copy of the one passed to Replay.
	Platform *Platform
	NVML     *testutil.MockNVML
	// SysRoot and ProcRoot are the fixture roots behind HOST_SYS and
	// HOST_PROC.
	SysRoot  string
	ProcRoot string
}

// Replay serves p until the end of the test:
// NVML through safenvml/testutil.SetupMockNVML, /sys behind HOST_SYS and
// safenvml's PCI reader, and /proc behind HOST_PROC through
// kernel.WithFakeProcFS. It changes process-wide state, so tests that replay
// must not run in parallel.
func Replay(tb testing.TB, p *Platform) *Replayed {
	tb.Helper()
	p = p.Clone()

	r := &Replayed{Platform: p, SysRoot: tb.TempDir(), ProcRoot: tb.TempDir()}
	require.NoError(tb, p.Sys.WriteTo(r.SysRoot))
	require.NoError(tb, p.Proc.WriteTo(r.ProcRoot))

	kernel.WithFakeProcFS(tb, r.ProcRoot)
	tb.Setenv("HOST_SYS", r.SysRoot)
	kernel.ResetProcSysRootCachesForTest()

	r.NVML = safenvmltestutil.SetupMockNVML(tb, NVMLOptions(p)...)
	// SetupMockNVML points safenvml's PCI reader at an empty directory; serve
	// the platform's tree instead.
	ddnvml.WithMockPCISysfs(tb, r.SysRoot)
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

	// NVLink: the link options answer the per-port state and remote end;
	// the version is answered per port by a hook, since the option has one
	// generation for the whole device.
	states := make([]nvml.EnableState, len(gpu.Links))
	stateErrors := map[int]nvml.Return{}
	remotes := map[int]testutil.NVLinkRemote{}
	generation := 0
	for port, link := range gpu.Links {
		states[port] = link.State.Value
		if link.State.Ret != nvml.SUCCESS {
			stateErrors[port] = link.State.Ret
		}
		remotes[port] = testutil.NVLinkRemote{
			Type:       link.RemoteType.Value,
			TypeReturn: link.RemoteType.Ret,
			PCI:        link.RemotePCI.Value,
			PCIReturn:  link.RemotePCI.Ret,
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
		testutil.WithNVLinkRemotes(remotes),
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

	p2p := map[string]map[nvml.GpuP2PCapsIndex]testutil.MockP2PStatus{}
	for peer := range p.GPUs {
		pair, ok := p.Pairs[PairKey{From: index, To: peer}]
		if !ok || peer == index {
			continue
		}
		statuses := map[nvml.GpuP2PCapsIndex]testutil.MockP2PStatus{}
		for capability, answer := range pair.P2P {
			statuses[capability] = testutil.MockP2PStatus{Status: answer.Value, Return: answer.Ret}
		}
		p2p[uuids[peer]] = statuses
	}
	opts = append(opts, testutil.WithP2PStatuses(p2p))
	if gpu.PCI.Ret == nvml.SUCCESS {
		opts = append(opts, testutil.WithPCIInfo(gpu.PCI.Value))
	}

	// Identity, answered exactly, failures included.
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
