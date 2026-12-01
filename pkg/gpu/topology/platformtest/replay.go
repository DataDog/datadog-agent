// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && nvml && test

package platformtest

import (
	"encoding/binary"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	nvmlmock "github.com/NVIDIA/go-nvml/pkg/nvml/mock"
	"github.com/stretchr/testify/require"

	ddnvml "github.com/DataDog/datadog-agent/pkg/gpu/safenvml"
	safenvmltestutil "github.com/DataDog/datadog-agent/pkg/gpu/safenvml/testutil"
	"github.com/DataDog/datadog-agent/pkg/gpu/testutil"
	"github.com/DataDog/datadog-agent/pkg/util/kernel"
)

// ReplayOption mutates a Bundle before replaying it, allowing time-varying or
// degraded scenarios to be derived from any synthetic or captured platform.
type ReplayOption func(*Bundle)

// WithLinkDown marks the given NVLink port on deviceIdx as disabled.
func WithLinkDown(deviceIdx, linkIdx int) ReplayOption {
	return func(b *Bundle) {
		if deviceIdx < 0 || deviceIdx >= len(b.NVML.Devices) {
			return
		}
		dev := &b.NVML.Devices[deviceIdx]
		for i := range dev.NVLinks {
			if dev.NVLinks[i].Link == linkIdx {
				dev.NVLinks[i].State = ReturnValue[int]{
					Value:  int(nvml.FEATURE_DISABLED),
					Return: int(nvml.SUCCESS),
				}
			}
		}
	}
}

// WithDeviceRemoved removes the GPU at deviceIdx from NVML enumeration and remaps
// remaining device indices and P2P peer indices.
func WithDeviceRemoved(deviceIdx int) ReplayOption {
	return func(b *Bundle) {
		if deviceIdx < 0 || deviceIdx >= len(b.NVML.Devices) {
			return
		}
		filtered := make([]NVMLDeviceBundle, 0, len(b.NVML.Devices)-1)
		for i, dev := range b.NVML.Devices {
			if i == deviceIdx {
				continue
			}
			newIdx := len(filtered)
			dev.Index = newIdx
			var newP2P []RawP2PPeer
			for _, peer := range dev.P2P {
				if peer.PeerIndex == deviceIdx {
					continue
				}
				if peer.PeerIndex > deviceIdx {
					peer.PeerIndex--
				}
				newP2P = append(newP2P, peer)
			}
			dev.P2P = newP2P
			filtered = append(filtered, dev)
		}
		b.NVML.Devices = filtered
		b.NVML.DeviceCount.Value = len(filtered)
	}
}

// ReplayedPlatform holds the live mock NVML and materialized sysfs/procfs roots
// for a replayed Bundle.
type ReplayedPlatform struct {
	Bundle   *Bundle
	MockNVML *testutil.MockNVML
	SysRoot  string
	ProcRoot string
}

// Replay materializes b's sysfs and procfs trees into temp directories, wires
// HOST_SYS, HOST_PROC, and safenvml's PCI sysfs root, and configures mock NVML
// via safenvml/testutil.SetupMockNVML.
func Replay(tb testing.TB, b *Bundle, opts ...ReplayOption) *ReplayedPlatform {
	tb.Helper()
	cloned := cloneBundle(b)
	for _, opt := range opts {
		opt(cloned)
	}
	require.NoError(tb, cloned.Validate())

	sysRoot := materializeSysfs(tb, cloned.Sysfs)
	procRoot := materializeProc(tb, cloned.Proc)

	kernel.WithFakeProcFS(tb, procRoot)
	kernel.ResetProcSysRootCachesForTest()
	tb.Setenv("HOST_SYS", sysRoot)
	tb.Cleanup(kernel.ResetProcSysRootCachesForTest)

	nvmlOpts := buildNVMLOptions(cloned.NVML)
	mock := safenvmltestutil.SetupMockNVML(tb, nvmlOpts...)
	// SetupMockNVML installs an empty temp dir for safenvml's PCI sysfs; point it
	// at our materialized sysRoot so PCI ancestry and NUMA reads use the bundle.
	ddnvml.WithMockPCISysfs(tb, sysRoot)

	return &ReplayedPlatform{
		Bundle:   cloned,
		MockNVML: mock,
		SysRoot:  sysRoot,
		ProcRoot: procRoot,
	}
}

func cloneBundle(b *Bundle) *Bundle {
	out := *b
	out.Manifest.SkippedPaths = slices.Clone(b.Manifest.SkippedPaths)
	out.NVML.Devices = make([]NVMLDeviceBundle, len(b.NVML.Devices))
	for i, d := range b.NVML.Devices {
		dc := d
		dc.FieldValues = slices.Clone(d.FieldValues)
		dc.ScopedFieldValues = slices.Clone(d.ScopedFieldValues)
		dc.NVLinks = slices.Clone(d.NVLinks)
		dc.MIGDevices = slices.Clone(d.MIGDevices)
		dc.P2P = make([]RawP2PPeer, len(d.P2P))
		for j, p := range d.P2P {
			pc := p
			pc.Caps = maps.Clone(p.Caps)
			dc.P2P[j] = pc
		}
		out.NVML.Devices[i] = dc
	}
	out.Sysfs.PCISymlinks = maps.Clone(b.Sysfs.PCISymlinks)
	out.Sysfs.PCIFiles = make(map[string]map[string]string, len(b.Sysfs.PCIFiles))
	for k, v := range b.Sysfs.PCIFiles {
		out.Sysfs.PCIFiles[k] = maps.Clone(v)
	}
	out.Sysfs.IBSymlinks = maps.Clone(b.Sysfs.IBSymlinks)
	out.Sysfs.IBFiles = maps.Clone(b.Sysfs.IBFiles)
	out.Proc.Files = maps.Clone(b.Proc.Files)
	return &out
}

func materializeSysfs(tb testing.TB, s SysfsBundle) string {
	tb.Helper()
	root := tb.TempDir()

	pciBusDir := filepath.Join(root, "bus", "pci", "devices")
	require.NoError(tb, os.MkdirAll(pciBusDir, 0o755))

	if s.NodeOnline != "" {
		nodeDir := filepath.Join(root, "devices", "system", "node")
		require.NoError(tb, os.MkdirAll(nodeDir, 0o755))
		require.NoError(tb, os.WriteFile(filepath.Join(nodeDir, "online"), []byte(s.NodeOnline), 0o644))
	}

	for bdf, target := range s.PCISymlinks {
		cleanTarget := filepath.FromSlash(target)
		linkPath := filepath.Join(pciBusDir, bdf)
		// Materialize the target directory under root/devices/... if target is relative like ../../../devices/...
		resolved := filepath.Clean(filepath.Join(pciBusDir, cleanTarget))
		if strings.HasPrefix(resolved, root) {
			require.NoError(tb, os.MkdirAll(resolved, 0o755))
			for attr, val := range s.PCIFiles[bdf] {
				require.NoError(tb, os.WriteFile(filepath.Join(resolved, attr), []byte(val), 0o644))
			}
		}
		require.NoError(tb, os.Symlink(cleanTarget, linkPath))
	}

	ibClassDir := filepath.Join(root, "class", "infiniband")
	if len(s.IBFiles) > 0 || len(s.IBSymlinks) > 0 {
		require.NoError(tb, os.MkdirAll(ibClassDir, 0o755))

		// Group IB files/symlinks by device name so we can place each device under
		// its PCI device's devices/.../infiniband/<dev> directory (matching real sysfs)
		// when its PCI BDF is present in PCISymlinks.
		devPCI := make(map[string]string)
		for rel, target := range s.IBSymlinks {
			parts := strings.SplitN(filepath.ToSlash(rel), "/", 2)
			if len(parts) == 2 && parts[1] == "device" {
				bdf := filepath.Base(filepath.ToSlash(target))
				if pciTarget, ok := s.PCISymlinks[bdf]; ok {
					devPCI[parts[0]] = filepath.Clean(filepath.Join(pciBusDir, filepath.FromSlash(pciTarget)))
				}
			}
		}

		for rel, val := range s.IBFiles {
			parts := strings.SplitN(filepath.ToSlash(rel), "/", 2)
			var full string
			if len(parts) == 2 {
				if pciDir, ok := devPCI[parts[0]]; ok {
					full = filepath.Join(pciDir, "infiniband", parts[0], filepath.FromSlash(parts[1]))
				}
			}
			if full == "" {
				full = filepath.Join(ibClassDir, filepath.FromSlash(rel))
			}
			require.NoError(tb, os.MkdirAll(filepath.Dir(full), 0o755))
			require.NoError(tb, os.WriteFile(full, []byte(val), 0o644))
		}

		for devName, pciDir := range devPCI {
			devDir := filepath.Join(pciDir, "infiniband", devName)
			require.NoError(tb, os.MkdirAll(devDir, 0o755))
			devLink := filepath.Join(devDir, "device")
			if _, err := os.Lstat(devLink); os.IsNotExist(err) {
				require.NoError(tb, os.Symlink(filepath.Join("..", "..", "..", filepath.Base(pciDir)), devLink))
			}
			relTarget, err := filepath.Rel(ibClassDir, devDir)
			require.NoError(tb, err)
			require.NoError(tb, os.Symlink(relTarget, filepath.Join(ibClassDir, devName)))
		}

		for rel, target := range s.IBSymlinks {
			parts := strings.SplitN(filepath.ToSlash(rel), "/", 2)
			if len(parts) == 2 {
				if _, ok := devPCI[parts[0]]; ok {
					continue // handled above via real devices/.../infiniband/<dev> layout
				}
			}
			full := filepath.Join(ibClassDir, filepath.FromSlash(rel))
			require.NoError(tb, os.MkdirAll(filepath.Dir(full), 0o755))
			require.NoError(tb, os.Symlink(filepath.FromSlash(target), full))
		}
	}

	return root
}

func materializeProc(tb testing.TB, p ProcBundle) string {
	tb.Helper()
	root := tb.TempDir()
	for rel, val := range p.Files {
		full := filepath.Join(root, filepath.FromSlash(rel))
		require.NoError(tb, os.MkdirAll(filepath.Dir(full), 0o755))
		require.NoError(tb, os.WriteFile(full, []byte(val), 0o644))
	}
	return root
}

func buildNVMLOptions(nb NVMLBundle) []testutil.NvmlMockOption {
	var opts []testutil.NvmlMockOption

	if nb.InitReturn != 0 {
		opts = append(opts, testutil.WithInitReturn(nvml.Return(nb.InitReturn)))
	}
	if nb.DriverVersion.Value != "" || nb.DriverVersion.Return != 0 {
		drv := nb.DriverVersion
		opts = append(opts, testutil.WithCustomLibHook(func(lib *nvmlmock.Interface) {
			lib.SystemGetDriverVersionFunc = func() (string, nvml.Return) {
				return drv.Value, nvml.Return(drv.Return)
			}
		}))
	}

	uuids := make([]string, len(nb.Devices))
	handleErrors := make(map[int]nvml.Return)
	for i, d := range nb.Devices {
		if d.UUID.Value != "" {
			uuids[i] = d.UUID.Value
		} else {
			uuids[i] = fmt.Sprintf("GPU-unavailable-%d", i)
		}
		if d.HandleReturn != 0 {
			handleErrors[i] = nvml.Return(d.HandleReturn)
		}
	}
	opts = append(opts, testutil.WithPhysicalDeviceUUIDs(uuids))
	if nb.DeviceCount.Return != 0 {
		cntRet := nvml.Return(nb.DeviceCount.Return)
		cntVal := nb.DeviceCount.Value
		opts = append(opts, testutil.WithCustomLibHook(func(lib *nvmlmock.Interface) {
			lib.DeviceGetCountFunc = func() (int, nvml.Return) {
				return cntVal, cntRet
			}
		}))
	} else {
		opts = append(opts, testutil.WithDeviceCount(nb.DeviceCount.Value))
	}
	if len(handleErrors) > 0 {
		opts = append(opts, testutil.WithDeviceHandleByIndexCallback(func(idx int, dev nvml.Device) (nvml.Device, nvml.Return) {
			if ret, ok := handleErrors[idx]; ok {
				return nil, ret
			}
			return dev, nvml.SUCCESS
		}))
	}

	for i, d := range nb.Devices {
		dev := d
		var devOpts []testutil.NvmlDeviceOption

		if dev.PciInfo.Return == 0 {
			devOpts = append(devOpts, testutil.WithPCIInfo(toNvmlPciInfo(dev.PciInfo.Value)))
		}
		if dev.MigMode.Return == 0 && dev.MigMode.Value.Current == nvml.DEVICE_MIG_ENABLE {
			devOpts = append(devOpts, testutil.WithMIGEnabled())
			if len(dev.MIGDevices) > 0 {
				children := make(map[int]string, len(dev.MIGDevices))
				for _, child := range dev.MIGDevices {
					if child.UUID.Return == 0 && child.UUID.Value != "" {
						children[child.Index] = child.UUID.Value
					}
				}
				if len(children) > 0 {
					devOpts = append(devOpts, testutil.WithMIGChildUUIDs(children))
				}
			}
		}
		if dev.VirtualizationMode.Return == 0 && dev.VirtualizationMode.Value == int(nvml.GPU_VIRTUALIZATION_MODE_HOST_VGPU) {
			devOpts = append(devOpts, testutil.WithDeviceFeatureMode(testutil.DeviceFeatureVGPU))
		}

		hasActiveOrSupportedNVLink := false
		for _, port := range dev.NVLinks {
			if port.State.Return == 0 {
				hasActiveOrSupportedNVLink = true
				break
			}
		}
		if hasActiveOrSupportedNVLink {
			states := make([]nvml.EnableState, 0, len(dev.NVLinks))
			stateErrs := make(map[int]nvml.Return)
			remotes := make(map[int]testutil.NVLinkRemote)
			versions := make(map[int]ReturnValue[uint32], len(dev.NVLinks))
			for _, port := range dev.NVLinks {
				for len(states) <= port.Link {
					states = append(states, nvml.FEATURE_DISABLED)
				}
				states[port.Link] = nvml.EnableState(port.State.Value)
				if port.State.Return != 0 {
					stateErrs[port.Link] = nvml.Return(port.State.Return)
				}
				remotes[port.Link] = testutil.NVLinkRemote{
					Type:       nvml.IntNvLinkDeviceType(port.RemoteDeviceType.Value),
					TypeReturn: nvml.Return(port.RemoteDeviceType.Return),
					PCI:        toNvmlPciInfo(port.RemotePCI.Value),
					PCIReturn:  nvml.Return(port.RemotePCI.Return),
				}
				versions[port.Link] = port.Version
			}
			nvlinkGen := 0
			for _, port := range dev.NVLinks {
				if port.Version.Return == 0 && port.Version.Value > 0 {
					nvlinkGen = int(port.Version.Value)
					break
				}
			}
			if nvlinkGen == 0 {
				nvlinkGen = 1
			}
			devOpts = append(devOpts,
				testutil.WithNVLinkGeneration(nvlinkGen),
				testutil.WithNVLinkStates(states, stateErrs),
				testutil.WithNVLinkRemotes(remotes),
				testutil.WithCustomHook(func(md *testutil.MockDevice) {
					md.GetNvLinkVersionFunc = func(link int) (uint32, nvml.Return) {
						if v, ok := versions[link]; ok {
							return v.Value, nvml.Return(v.Return)
						}
						return 0, nvml.ERROR_NOT_SUPPORTED
					}
				}),
			)
		}

		if len(dev.FieldValues) > 0 {
			fvs := make(map[uint32]testutil.MockFieldValue, len(dev.FieldValues))
			for _, fv := range dev.FieldValues {
				fvs[fv.FieldID] = testutil.MockFieldValue{
					Value:     binary.LittleEndian.Uint64(fv.Value[:]),
					ValueType: nvml.ValueType(fv.ValueType),
					Return:    nvml.Return(fv.NvmlReturn),
				}
			}
			devOpts = append(devOpts, testutil.WithFieldValuesPartialOverride(fvs))
		}
		if len(dev.ScopedFieldValues) > 0 {
			sfvs := make(map[uint32]map[uint32]testutil.MockFieldValue)
			for _, fv := range dev.ScopedFieldValues {
				if sfvs[fv.FieldID] == nil {
					sfvs[fv.FieldID] = make(map[uint32]testutil.MockFieldValue)
				}
				sfvs[fv.FieldID][fv.ScopeID] = testutil.MockFieldValue{
					Value:     binary.LittleEndian.Uint64(fv.Value[:]),
					ValueType: nvml.ValueType(fv.ValueType),
					Return:    nvml.Return(fv.NvmlReturn),
				}
			}
			devOpts = append(devOpts, testutil.WithScopedFieldValues(sfvs))
		}

		if len(dev.P2P) > 0 {
			p2pMap := make(map[string]map[nvml.GpuP2PCapsIndex]testutil.MockP2PStatus, len(dev.P2P))
			for _, peer := range dev.P2P {
				if peer.PeerIndex < 0 || peer.PeerIndex >= len(uuids) {
					continue
				}
				peerUUID := uuids[peer.PeerIndex]
				caps := make(map[nvml.GpuP2PCapsIndex]testutil.MockP2PStatus, len(peer.Caps))
				for capIdx, rv := range peer.Caps {
					caps[nvml.GpuP2PCapsIndex(capIdx)] = testutil.MockP2PStatus{
						Status: nvml.GpuP2PStatus(rv.Value),
						Return: nvml.Return(rv.Return),
					}
				}
				p2pMap[peerUUID] = caps
			}
			devOpts = append(devOpts, testutil.WithP2PStatuses(p2pMap))
		}

		devOpts = append(devOpts, testutil.WithCustomHook(func(md *testutil.MockDevice) {
			md.GetUUIDFunc = func() (string, nvml.Return) {
				return dev.UUID.Value, nvml.Return(dev.UUID.Return)
			}
			md.GetNameFunc = func() (string, nvml.Return) {
				return dev.Name.Value, nvml.Return(dev.Name.Return)
			}
			md.GetArchitectureFunc = func() (nvml.DeviceArchitecture, nvml.Return) {
				return nvml.DeviceArchitecture(dev.Architecture.Value), nvml.Return(dev.Architecture.Return)
			}
			md.GetCudaComputeCapabilityFunc = func() (int, int, nvml.Return) {
				return dev.ComputeCapability.Value.Major, dev.ComputeCapability.Value.Minor, nvml.Return(dev.ComputeCapability.Return)
			}
			md.GetVirtualizationModeFunc = func() (nvml.GpuVirtualizationMode, nvml.Return) {
				return nvml.GpuVirtualizationMode(dev.VirtualizationMode.Value), nvml.Return(dev.VirtualizationMode.Return)
			}
			md.GetModuleIdFunc = func() (int, nvml.Return) {
				return dev.ModuleID.Value, nvml.Return(dev.ModuleID.Return)
			}
			md.GetNumaNodeIdFunc = func() (int, nvml.Return) {
				return dev.NumaNodeID.Value, nvml.Return(dev.NumaNodeID.Return)
			}
			md.GetPlatformInfoFunc = func() (nvml.PlatformInfo, nvml.Return) {
				return nvml.PlatformInfo{
					Version:             dev.PlatformInfo.Value.Version,
					IbGuid:              dev.PlatformInfo.Value.IbGUID,
					ChassisSerialNumber: dev.PlatformInfo.Value.ChassisSerialNumber,
					SlotNumber:          dev.PlatformInfo.Value.SlotNumber,
					TrayIndex:           dev.PlatformInfo.Value.TrayIndex,
					HostId:              dev.PlatformInfo.Value.HostID,
					PeerType:            dev.PlatformInfo.Value.PeerType,
					ModuleId:            dev.PlatformInfo.Value.ModuleID,
				}, nvml.Return(dev.PlatformInfo.Return)
			}
			md.GetGpuFabricInfoFunc = func() (nvml.GpuFabricInfo, nvml.Return) {
				return nvml.GpuFabricInfo{
					ClusterUuid: dev.GpuFabricInfoV3.Value.ClusterUUID,
					Status:      dev.GpuFabricInfoV3.Value.Status,
					CliqueId:    dev.GpuFabricInfoV3.Value.CliqueID,
					State:       dev.GpuFabricInfoV3.Value.State,
				}, nvml.Return(dev.GpuFabricInfoV3.Return)
			}
		}))

		opts = append(opts, testutil.WithDeviceOptions(i, devOpts...))
	}

	return opts
}

func toNvmlPciInfo(p RawPciInfo) nvml.PciInfo {
	return nvml.PciInfo{
		BusIdLegacy:    p.BusIDLegacy,
		Domain:         p.Domain,
		Bus:            p.Bus,
		Device:         p.Device,
		PciDeviceId:    p.PciDeviceID,
		PciSubSystemId: p.PciSubSystemID,
		BusId:          p.BusID,
	}
}
