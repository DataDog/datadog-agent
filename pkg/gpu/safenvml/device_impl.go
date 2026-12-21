// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

//go:build linux && nvml

package safenvml

import (
	"fmt"
	"strings"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
)

// safeDeviceImpl implements the SafeDevice interface
type safeDeviceImpl struct {
	nvmlDevice nvml.Device
	lib        nvmlSafety
}

func (d *safeDeviceImpl) GetArchitecture() (nvml.DeviceArchitecture, error) {
	if err := d.lib.lookup(toNativeName("GetArchitecture")); err != nil {
		return 0, err
	}
	arch, ret := d.nvmlDevice.GetArchitecture()
	return arch, NewNvmlAPIErrorOrNil("GetArchitecture", ret)
}

func (d *safeDeviceImpl) GetAttributes() (nvml.DeviceAttributes, error) {
	if err := d.lib.lookup(toNativeName("GetAttributes")); err != nil {
		return nvml.DeviceAttributes{}, err
	}
	attrs, ret := d.nvmlDevice.GetAttributes()
	return attrs, NewNvmlAPIErrorOrNil("GetAttributes", ret)
}

func (d *safeDeviceImpl) GetBAR1MemoryInfo() (nvml.BAR1Memory, error) {
	if err := d.lib.lookup(toNativeName("GetBAR1MemoryInfo")); err != nil {
		return nvml.BAR1Memory{}, err
	}
	bar1Info, ret := d.nvmlDevice.GetBAR1MemoryInfo()
	return bar1Info, NewNvmlAPIErrorOrNil("GetBAR1MemoryInfo", ret)
}

func (d *safeDeviceImpl) GetBoardPartNumber() (string, error) {
	if err := d.lib.lookup(toNativeName("GetBoardPartNumber")); err != nil {
		return "", err
	}
	partNumber, ret := d.nvmlDevice.GetBoardPartNumber()
	return partNumber, NewNvmlAPIErrorOrNil("GetBoardPartNumber", ret)
}

func (d *safeDeviceImpl) GetC2cModeInfo() (nvml.C2cModeInfo_v1, error) {
	if err := d.lib.lookup(toNativeName("GetC2cModeInfoV")); err != nil {
		return nvml.C2cModeInfo_v1{}, err
	}
	return getC2cModeInfo(d.nvmlDevice.GetC2cModeInfoV().V1)
}

// getC2cModeInfo isolates the versioned NVML call, whose concrete handler
// cannot be mocked.
func getC2cModeInfo(getV1 func() (nvml.C2cModeInfo_v1, nvml.Return)) (nvml.C2cModeInfo_v1, error) {
	info, ret := getV1()
	if err := NewNvmlAPIErrorOrNil("GetC2cModeInfoV", ret); err != nil {
		return nvml.C2cModeInfo_v1{}, err
	}
	return info, nil
}

func (d *safeDeviceImpl) GetClockInfo(clockType nvml.ClockType) (uint32, error) {
	if err := d.lib.lookup(toNativeName("GetClockInfo")); err != nil {
		return 0, err
	}
	clock, ret := d.nvmlDevice.GetClockInfo(clockType)
	return clock, NewNvmlAPIErrorOrNil("GetClockInfo", ret)
}

// GetComputeRunningProcesses returns the list of compute processes running on the device
func (d *safeDeviceImpl) GetComputeRunningProcesses() ([]nvml.ProcessInfo, error) {
	if err := d.lib.lookup(toNativeName("GetComputeRunningProcesses")); err != nil {
		return nil, err
	}
	processes, ret := d.nvmlDevice.GetComputeRunningProcesses()
	return processes, NewNvmlAPIErrorOrNil("GetComputeRunningProcesses", ret)
}

func (d *safeDeviceImpl) GetCudaComputeCapability() (int, int, error) {
	if err := d.lib.lookup(toNativeName("GetCudaComputeCapability")); err != nil {
		return 0, 0, err
	}
	major, minor, ret := d.nvmlDevice.GetCudaComputeCapability()
	return major, minor, NewNvmlAPIErrorOrNil("GetCudaComputeCapability", ret)
}

func (d *safeDeviceImpl) GetCurrentClocksThrottleReasons() (uint64, error) {
	if err := d.lib.lookup(toNativeName("GetCurrentClocksThrottleReasons")); err != nil {
		return 0, err
	}
	reasons, ret := d.nvmlDevice.GetCurrentClocksThrottleReasons()
	return reasons, NewNvmlAPIErrorOrNil("GetCurrentClocksThrottleReasons", ret)
}

func (d *safeDeviceImpl) GetDecoderUtilization() (uint32, uint32, error) {
	if err := d.lib.lookup(toNativeName("GetDecoderUtilization")); err != nil {
		return 0, 0, err
	}
	utilization, samplingPeriod, ret := d.nvmlDevice.GetDecoderUtilization()
	return utilization, samplingPeriod, NewNvmlAPIErrorOrNil("GetDecoderUtilization", ret)
}

func (d *safeDeviceImpl) GetEncoderUtilization() (uint32, uint32, error) {
	if err := d.lib.lookup(toNativeName("GetEncoderUtilization")); err != nil {
		return 0, 0, err
	}
	utilization, samplingPeriod, ret := d.nvmlDevice.GetEncoderUtilization()
	return utilization, samplingPeriod, NewNvmlAPIErrorOrNil("GetEncoderUtilization", ret)
}

func (d *safeDeviceImpl) GetFanSpeed() (uint32, error) {
	if err := d.lib.lookup(toNativeName("GetFanSpeed")); err != nil {
		return 0, err
	}
	speed, ret := d.nvmlDevice.GetFanSpeed()
	return speed, NewNvmlAPIErrorOrNil("GetFanSpeed", ret)
}

//nolint:revive // Maintaining consistency with go-nvml API naming
func (d *safeDeviceImpl) GetFanSpeed_v2(fanIndex int) (uint32, error) {
	if err := d.lib.lookup(toNativeName("GetFanSpeed_v2")); err != nil {
		return 0, err
	}
	speed, ret := d.nvmlDevice.GetFanSpeed_v2(fanIndex)
	return speed, NewNvmlAPIErrorOrNil("GetFanSpeed_v2", ret)
}

func (d *safeDeviceImpl) GetFieldValues(values []nvml.FieldValue) error {
	if err := d.lib.lookup(toNativeName("GetFieldValues")); err != nil {
		return err
	}

	d.lib.fieldValuesLock()
	defer d.lib.fieldValuesUnlock()

	ret := d.nvmlDevice.GetFieldValues(values)
	return NewNvmlAPIErrorOrNil("GetFieldValues", ret)
}

//nolint:revive // Maintaining consistency with go-nvml API naming
func (d *safeDeviceImpl) ReadWritePRM_v1(buffer *nvml.PRMTLV_v1) error {
	if err := d.lib.lookup("nvmlDeviceReadWritePRM_v1"); err != nil {
		return err
	}
	ret := d.nvmlDevice.ReadWritePRM_v1(buffer)
	return NewNvmlAPIErrorOrNil("ReadWritePRM_v1", ret)
}

//nolint:revive // Maintaining consistency with go-nvml API naming
func (d *safeDeviceImpl) ReadPRMCounters_v1(counters []nvml.PRMCounterId, localPort int) ([]nvml.PRMCounter_v1, error) {
	if err := d.lib.lookup("nvmlDeviceReadPRMCounters_v1"); err != nil {
		return nil, err
	}
	result, ret := d.nvmlDevice.ReadPRMCounters_v1(counters, localPort)
	if err := NewNvmlAPIErrorOrNil("ReadPRMCounters_v1", ret); err != nil {
		return nil, err
	}
	return result, nil
}

//nolint:revive // Maintaining consistency with go-nvml API naming
func (d *safeDeviceImpl) GetGpuInstanceId() (int, error) {
	if err := d.lib.lookup(toNativeName("GetGpuInstanceId")); err != nil {
		return 0, err
	}
	id, ret := d.nvmlDevice.GetGpuInstanceId()
	return id, NewNvmlAPIErrorOrNil("GetGpuInstanceId", ret)
}

//nolint:revive // Maintaining consistency with go-nvml API naming
func (d *safeDeviceImpl) GetComputeInstanceId() (int, error) {
	if err := d.lib.lookup(toNativeName("GetComputeInstanceId")); err != nil {
		return 0, err
	}
	id, ret := d.nvmlDevice.GetComputeInstanceId()
	return id, NewNvmlAPIErrorOrNil("GetComputeInstanceId", ret)
}

func (d *safeDeviceImpl) GetGpuInstanceProfileInfo(profile int) (nvml.GpuInstanceProfileInfo, error) {
	if err := d.lib.lookup(toNativeName("GetGpuInstanceProfileInfo")); err != nil {
		return nvml.GpuInstanceProfileInfo{}, err
	}
	info, ret := d.nvmlDevice.GetGpuInstanceProfileInfo(profile)
	return info, NewNvmlAPIErrorOrNil("GetGpuInstanceProfileInfo", ret)
}

// GetMIGInstanceProfileName resolves the canonical MIG profile name (e.g.
// "1g.35gb") of the GPU instance with the given ID, by walking the
// device -> GPU instance -> profile id -> versioned profile info chain. The
// profile name is taken verbatim from the driver: deriving it from geometry
// would conflate the media-extension (+me) profiles, which share slice count
// and memory size with their plain counterparts.
func (d *safeDeviceImpl) GetMIGInstanceProfileName(gpuInstanceID int) (string, error) {
	return d.getMIGInstanceProfileName(gpuInstanceID, func(profileID int) (nvml.GpuInstanceProfileInfo_v2, nvml.Return) {
		// The v1 struct carries geometry only; names require v2 or later.
		return d.nvmlDevice.GetGpuInstanceProfileInfoByIdV(profileID).V2()
	})
}

// CheckGpuInstanceAccess looks up a GPU instance, which needs the MIG config capability or CAP_SYS_ADMIN
func (d *safeDeviceImpl) CheckGpuInstanceAccess(gpuInstanceID int) error {
	if err := d.lib.lookup(toNativeName("GetGpuInstanceById")); err != nil {
		return err
	}
	_, ret := d.nvmlDevice.GetGpuInstanceById(gpuInstanceID)
	return NewNvmlAPIErrorOrNil("GetGpuInstanceById", ret)
}

// getMIGInstanceProfileName isolates the versioned NVML call, whose concrete
// handler cannot be mocked, so the lookup chain can be tested without hardware.
func (d *safeDeviceImpl) getMIGInstanceProfileName(gpuInstanceID int, getProfileInfo func(int) (nvml.GpuInstanceProfileInfo_v2, nvml.Return)) (string, error) {
	for _, symbol := range []string{
		toNativeName("GetGpuInstanceById"),
		"nvmlGpuInstanceGetInfo",
		toNativeName("GetGpuInstanceProfileInfoByIdV"),
	} {
		if err := d.lib.lookup(symbol); err != nil {
			return "", err
		}
	}

	gpuInstance, ret := d.nvmlDevice.GetGpuInstanceById(gpuInstanceID)
	if err := NewNvmlAPIErrorOrNil("GetGpuInstanceById", ret); err != nil {
		return "", err
	}

	instanceInfo, ret := gpuInstance.GetInfo()
	if err := NewNvmlAPIErrorOrNil("GpuInstanceGetInfo", ret); err != nil {
		return "", err
	}

	profileInfo, ret := getProfileInfo(int(instanceInfo.ProfileId))
	if err := NewNvmlAPIErrorOrNil("GetGpuInstanceProfileInfoByIdV", ret); err != nil {
		return "", err
	}

	// The driver reports the profile name with a "MIG" prefix (e.g.
	// "MIG 1g.35gb"); strip it so the value matches the canonical profile
	// name as it appears in device names and ResourceSlices.
	return normalizeMIGProfileName(fixedSizeString(profileInfo.Name[:])), nil
}

// normalizeMIGProfileName strips the driver's "MIG" prefix from a profile
// name, e.g. "MIG 1g.35gb" -> "1g.35gb". Names without the prefix pass
// through unchanged.
func normalizeMIGProfileName(name string) string {
	name = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(name), "MIG"))
	return strings.TrimSpace(name)
}

// fixedSizeString converts a fixed-size, NUL-terminated char array as used by
// versioned NVML info structs into a Go string.
func fixedSizeString(chars []int8) string {
	var b strings.Builder
	for _, c := range chars {
		if c == 0 {
			break
		}
		b.WriteByte(byte(c))
	}
	return strings.TrimSpace(b.String())
}

func (d *safeDeviceImpl) GetGpuFabricInfo() (nvml.GpuFabricInfo_v2, error) {
	if err := d.lib.lookup(toNativeName("GetGpuFabricInfoV")); err != nil {
		return nvml.GpuFabricInfo_v2{}, err
	}
	info, ret := d.nvmlDevice.GetGpuFabricInfoV().V2()
	if err := NewNvmlAPIErrorOrNil("GetGpuFabricInfoV", ret); err != nil {
		return nvml.GpuFabricInfo_v2{}, err
	}
	return info, nil
}

func (d *safeDeviceImpl) GetGpuFabricInfoV3() (nvml.GpuFabricInfo_v3, error) {
	if err := d.lib.lookup(toNativeName("GetGpuFabricInfoV")); err != nil {
		return nvml.GpuFabricInfo_v3{}, err
	}
	handler := d.nvmlDevice.GetGpuFabricInfoV()
	return getGpuFabricInfoV3(handler.V3, handler.V2)
}

// getGpuFabricInfoV3 isolates the versioned NVML calls, whose concrete handler
// cannot be mocked, so the V2 fallback can be tested without hardware.
func getGpuFabricInfoV3(getV3 func() (nvml.GpuFabricInfo_v3, nvml.Return), getV2 func() (nvml.GpuFabricInfo_v2, nvml.Return)) (nvml.GpuFabricInfo_v3, error) {
	info, ret := getV3()
	if ret == nvml.ERROR_ARGUMENT_VERSION_MISMATCH {
		v2, retV2 := getV2()
		info = nvml.GpuFabricInfo_v3{ClusterUuid: v2.ClusterUuid, Status: v2.Status, CliqueId: v2.CliqueId, State: v2.State, HealthMask: v2.HealthMask}
		ret = retV2
	}
	if err := NewNvmlAPIErrorOrNil("GetGpuFabricInfoV", ret); err != nil {
		return nvml.GpuFabricInfo_v3{}, err
	}
	return info, nil
}

func (d *safeDeviceImpl) GetPlatformInfo() (nvml.PlatformInfo, error) {
	if err := d.lib.lookup(toNativeName("GetPlatformInfo")); err != nil {
		return nvml.PlatformInfo{}, err
	}
	info, ret := d.nvmlDevice.GetPlatformInfo()
	return info, NewNvmlAPIErrorOrNil("GetPlatformInfo", ret)
}

func (d *safeDeviceImpl) GetSerial() (string, error) {
	if err := d.lib.lookup(toNativeName("GetSerial")); err != nil {
		return "", err
	}
	serial, ret := d.nvmlDevice.GetSerial()
	return serial, NewNvmlAPIErrorOrNil("GetSerial", ret)
}

func (d *safeDeviceImpl) GetIndex() (int, error) {
	if err := d.lib.lookup(toNativeName("GetIndex")); err != nil {
		return 0, err
	}
	index, ret := d.nvmlDevice.GetIndex()
	return index, NewNvmlAPIErrorOrNil("GetIndex", ret)
}

func (d *safeDeviceImpl) GetMinorNumber() (int, error) {
	if err := d.lib.lookup(toNativeName("GetMinorNumber")); err != nil {
		return 0, err
	}
	minor, ret := d.nvmlDevice.GetMinorNumber()
	return minor, NewNvmlAPIErrorOrNil("GetMinorNumber", ret)
}

func (d *safeDeviceImpl) GetMaxClockInfo(clockType nvml.ClockType) (uint32, error) {
	if err := d.lib.lookup(toNativeName("GetMaxClockInfo")); err != nil {
		return 0, err
	}
	clock, ret := d.nvmlDevice.GetMaxClockInfo(clockType)
	return clock, NewNvmlAPIErrorOrNil("GetMaxClockInfo", ret)
}

// GetMaxMigDeviceCount returns the maximum number of MIG devices that can be created
func (d *safeDeviceImpl) GetMaxMigDeviceCount() (int, error) {
	if err := d.lib.lookup(toNativeName("GetMaxMigDeviceCount")); err != nil {
		return 0, err
	}
	count, ret := d.nvmlDevice.GetMaxMigDeviceCount()
	return count, NewNvmlAPIErrorOrNil("GetMaxMigDeviceCount", ret)
}

func (d *safeDeviceImpl) GetMemoryBusWidth() (uint32, error) {
	if err := d.lib.lookup(toNativeName("GetMemoryBusWidth")); err != nil {
		return 0, err
	}
	width, ret := d.nvmlDevice.GetMemoryBusWidth()
	return width, NewNvmlAPIErrorOrNil("GetMemoryBusWidth", ret)
}

func (d *safeDeviceImpl) GetMemoryInfo() (nvml.Memory, error) {
	if err := d.lib.lookup(toNativeName("GetMemoryInfo")); err != nil {
		return nvml.Memory{}, err
	}
	memInfo, ret := d.nvmlDevice.GetMemoryInfo()
	return memInfo, NewNvmlAPIErrorOrNil("GetMemoryInfo", ret)
}

func (d *safeDeviceImpl) GetMemoryInfoV2() (nvml.Memory_v2, error) {
	if err := d.lib.lookup(toNativeName("GetMemoryInfo_v2")); err != nil {
		return nvml.Memory_v2{}, err
	}
	memInfo, ret := d.nvmlDevice.GetMemoryInfo_v2()
	return memInfo, NewNvmlAPIErrorOrNil("GetMemoryInfo_v2", ret)
}

// GetMigDeviceHandleByIndex returns the MIG device handle at the given index
func (d *safeDeviceImpl) GetMigDeviceHandleByIndex(index int) (SafeDevice, error) {
	if err := d.lib.lookup(toNativeName("GetMigDeviceHandleByIndex")); err != nil {
		return nil, err
	}
	device, ret := d.nvmlDevice.GetMigDeviceHandleByIndex(index)
	if err := NewNvmlAPIErrorOrNil("GetMigDeviceHandleByIndex", ret); err != nil {
		return nil, err
	}
	return &safeDeviceImpl{
		nvmlDevice: device,
		lib:        d.lib,
	}, nil
}

// GetMigMode returns the MIG mode of the device
func (d *safeDeviceImpl) GetMigMode() (int, int, error) {
	if err := d.lib.lookup(toNativeName("GetMigMode")); err != nil {
		return 0, 0, err
	}
	mode, pendingMode, ret := d.nvmlDevice.GetMigMode()
	return mode, pendingMode, NewNvmlAPIErrorOrNil("GetMigMode", ret)
}

func (d *safeDeviceImpl) GetName() (string, error) {
	if err := d.lib.lookup(toNativeName("GetName")); err != nil {
		return "", err
	}
	name, ret := d.nvmlDevice.GetName()
	return name, NewNvmlAPIErrorOrNil("GetName", ret)
}

func (d *safeDeviceImpl) GetNumGpuCores() (int, error) {
	if err := d.lib.lookup(toNativeName("GetNumGpuCores")); err != nil {
		return 0, err
	}
	cores, ret := d.nvmlDevice.GetNumGpuCores()
	return cores, NewNvmlAPIErrorOrNil("GetNumGpuCores", ret)
}

func (d *safeDeviceImpl) GetNumFans() (int, error) {
	if err := d.lib.lookup(toNativeName("GetNumFans")); err != nil {
		return 0, err
	}
	fans, ret := d.nvmlDevice.GetNumFans()
	return fans, NewNvmlAPIErrorOrNil("GetNumFans", ret)
}

func (d *safeDeviceImpl) GetNvLinkState(link int) (nvml.EnableState, error) {
	if err := d.lib.lookup(toNativeName("GetNvLinkState")); err != nil {
		return 0, err
	}
	state, ret := d.nvmlDevice.GetNvLinkState(link)
	return state, NewNvmlAPIErrorOrNil("GetNvLinkState", ret)
}

func (d *safeDeviceImpl) GetNvLinkVersion(link int) (int, error) {
	if err := d.lib.lookup(toNativeName("GetNvLinkVersion")); err != nil {
		return 0, err
	}
	version, ret := d.nvmlDevice.GetNvLinkVersion(link)
	return int(version), NewNvmlAPIErrorOrNil("GetNvLinkVersion", ret)
}

func (d *safeDeviceImpl) GetNvLinkRemoteDeviceType(link int) (nvml.IntNvLinkDeviceType, error) {
	if err := d.lib.lookup(toNativeName("GetNvLinkRemoteDeviceType")); err != nil {
		return 0, err
	}
	deviceType, ret := d.nvmlDevice.GetNvLinkRemoteDeviceType(link)
	return deviceType, NewNvmlAPIErrorOrNil("GetNvLinkRemoteDeviceType", ret)
}

func (d *safeDeviceImpl) GetNvLinkRemotePciInfo(link int) (nvml.PciInfo, error) {
	if err := d.lib.lookup(toNativeName("GetNvLinkRemotePciInfo")); err != nil {
		return nvml.PciInfo{}, err
	}
	info, ret := d.nvmlDevice.GetNvLinkRemotePciInfo(link)
	return info, NewNvmlAPIErrorOrNil("GetNvLinkRemotePciInfo", ret)
}

func (d *safeDeviceImpl) GetP2PStatus(peer SafeDevice, capability nvml.GpuP2PCapsIndex) (nvml.GpuP2PStatus, error) {
	if err := d.lib.lookup(toNativeName("GetP2PStatus")); err != nil {
		return 0, err
	}
	peerHandle, err := nvmlHandleOf(peer)
	if err != nil {
		return 0, err
	}
	status, ret := d.nvmlDevice.GetP2PStatus(peerHandle, capability)
	return status, NewNvmlAPIErrorOrNil("GetP2PStatus", ret)
}

// nvmlHandleOf returns the raw NVML handle behind a physical device. MIG devices are
// rejected: P2P is a property of physical GPUs.
func nvmlHandleOf(device SafeDevice) (nvml.Device, error) {
	switch d := device.(type) {
	case *safeDeviceImpl:
		return d.nvmlDevice, nil
	case *PhysicalDevice:
		return nvmlHandleOf(d.SafeDevice)
	default:
		return nil, fmt.Errorf("cannot get an NVML handle from %T", device)
	}
}

func (d *safeDeviceImpl) GetNvLinkErrorCounter(link int, counter nvml.NvLinkErrorCounter) (uint64, error) {
	if err := d.lib.lookup(toNativeName("GetNvLinkErrorCounter")); err != nil {
		return 0, err
	}
	value, ret := d.nvmlDevice.GetNvLinkErrorCounter(link, counter)
	return value, NewNvmlAPIErrorOrNil("GetNvLinkErrorCounter", ret)
}

func (d *safeDeviceImpl) GetPciInfo() (nvml.PciInfo, error) {
	if err := d.lib.lookup(toNativeName("GetPciInfo")); err != nil {
		return nvml.PciInfo{}, err
	}
	pciInfo, ret := d.nvmlDevice.GetPciInfo()
	return pciInfo, NewNvmlAPIErrorOrNil("GetPciInfo", ret)
}

func (d *safeDeviceImpl) GetPcieThroughput(counter nvml.PcieUtilCounter) (uint32, error) {
	if err := d.lib.lookup(toNativeName("GetPcieThroughput")); err != nil {
		return 0, err
	}
	throughput, ret := d.nvmlDevice.GetPcieThroughput(counter)
	return throughput, NewNvmlAPIErrorOrNil("GetPcieThroughput", ret)
}

func (d *safeDeviceImpl) GetCurrPcieLinkGeneration() (int, error) {
	if err := d.lib.lookup(toNativeName("GetCurrPcieLinkGeneration")); err != nil {
		return 0, err
	}
	gen, ret := d.nvmlDevice.GetCurrPcieLinkGeneration()
	return gen, NewNvmlAPIErrorOrNil("GetCurrPcieLinkGeneration", ret)
}

func (d *safeDeviceImpl) GetMaxPcieLinkGeneration() (int, error) {
	if err := d.lib.lookup(toNativeName("GetMaxPcieLinkGeneration")); err != nil {
		return 0, err
	}
	gen, ret := d.nvmlDevice.GetMaxPcieLinkGeneration()
	return gen, NewNvmlAPIErrorOrNil("GetMaxPcieLinkGeneration", ret)
}

func (d *safeDeviceImpl) GetGpuMaxPcieLinkGeneration() (int, error) {
	if err := d.lib.lookup(toNativeName("GetGpuMaxPcieLinkGeneration")); err != nil {
		return 0, err
	}
	gen, ret := d.nvmlDevice.GetGpuMaxPcieLinkGeneration()
	return gen, NewNvmlAPIErrorOrNil("GetGpuMaxPcieLinkGeneration", ret)
}

func (d *safeDeviceImpl) GetCurrPcieLinkWidth() (int, error) {
	if err := d.lib.lookup(toNativeName("GetCurrPcieLinkWidth")); err != nil {
		return 0, err
	}
	width, ret := d.nvmlDevice.GetCurrPcieLinkWidth()
	return width, NewNvmlAPIErrorOrNil("GetCurrPcieLinkWidth", ret)
}

func (d *safeDeviceImpl) GetMaxPcieLinkWidth() (int, error) {
	if err := d.lib.lookup(toNativeName("GetMaxPcieLinkWidth")); err != nil {
		return 0, err
	}
	width, ret := d.nvmlDevice.GetMaxPcieLinkWidth()
	return width, NewNvmlAPIErrorOrNil("GetMaxPcieLinkWidth", ret)
}

func (d *safeDeviceImpl) GetPerformanceState() (nvml.Pstates, error) {
	if err := d.lib.lookup(toNativeName("GetPerformanceState")); err != nil {
		return 0, err
	}
	state, ret := d.nvmlDevice.GetPerformanceState()
	return state, NewNvmlAPIErrorOrNil("GetPerformanceState", ret)
}

func (d *safeDeviceImpl) GetPowerManagementLimit() (uint32, error) {
	if err := d.lib.lookup(toNativeName("GetPowerManagementLimit")); err != nil {
		return 0, err
	}
	limit, ret := d.nvmlDevice.GetPowerManagementLimit()
	return limit, NewNvmlAPIErrorOrNil("GetPowerManagementLimit", ret)
}

func (d *safeDeviceImpl) GetPowerUsage() (uint32, error) {
	if err := d.lib.lookup(toNativeName("GetPowerUsage")); err != nil {
		return 0, err
	}
	usage, ret := d.nvmlDevice.GetPowerUsage()
	return usage, NewNvmlAPIErrorOrNil("GetPowerUsage", ret)
}

// GetProcessUtilization returns process utilization samples since the given timestamp
func (d *safeDeviceImpl) GetProcessUtilization(lastSeenTimestamp uint64) ([]nvml.ProcessUtilizationSample, error) {
	if err := d.lib.lookup(toNativeName("GetProcessUtilization")); err != nil {
		return nil, err
	}
	samples, ret := d.nvmlDevice.GetProcessUtilization(lastSeenTimestamp)
	return samples, NewNvmlAPIErrorOrNil("GetProcessUtilization", ret)
}

func (d *safeDeviceImpl) GetRemappedRows() (int, int, bool, bool, error) {
	if err := d.lib.lookup(toNativeName("GetRemappedRows")); err != nil {
		return 0, 0, false, false, err
	}
	corrRows, uncorrRows, isPending, failureOccurred, ret := d.nvmlDevice.GetRemappedRows()
	return corrRows, uncorrRows, isPending, failureOccurred, NewNvmlAPIErrorOrNil("GetRemappedRows", ret)
}

func (d *safeDeviceImpl) GetRepairStatus() (nvml.RepairStatus, error) {
	if err := d.lib.lookup(toNativeName("GetRepairStatus")); err != nil {
		return nvml.RepairStatus{}, err
	}
	repairStatus, ret := d.nvmlDevice.GetRepairStatus()
	return repairStatus, NewNvmlAPIErrorOrNil("GetRepairStatus", ret)
}

func (d *safeDeviceImpl) GetSamples(samplingType nvml.SamplingType, lastSeenTimestamp uint64) (nvml.ValueType, []nvml.Sample, error) {
	if err := d.lib.lookup(toNativeName("GetSamples")); err != nil {
		return 0, nil, err
	}
	valueType, samples, ret := d.nvmlDevice.GetSamples(samplingType, lastSeenTimestamp)
	return valueType, samples, NewNvmlAPIErrorOrNil("GetSamples", ret)
}

func (d *safeDeviceImpl) GetTemperature(sensorType nvml.TemperatureSensors) (uint32, error) {
	if err := d.lib.lookup(toNativeName("GetTemperature")); err != nil {
		return 0, err
	}
	temp, ret := d.nvmlDevice.GetTemperature(sensorType)
	return temp, NewNvmlAPIErrorOrNil("GetTemperature", ret)
}

func (d *safeDeviceImpl) GetTotalEnergyConsumption() (uint64, error) {
	if err := d.lib.lookup(toNativeName("GetTotalEnergyConsumption")); err != nil {
		return 0, err
	}
	energy, ret := d.nvmlDevice.GetTotalEnergyConsumption()
	return energy, NewNvmlAPIErrorOrNil("GetTotalEnergyConsumption", ret)
}

func (d *safeDeviceImpl) GetUUID() (string, error) {
	if err := d.lib.lookup(toNativeName("GetUUID")); err != nil {
		return "", err
	}
	uuid, ret := d.nvmlDevice.GetUUID()
	return uuid, NewNvmlAPIErrorOrNil("GetUUID", ret)
}

func (d *safeDeviceImpl) GetUtilizationRates() (nvml.Utilization, error) {
	if err := d.lib.lookup(toNativeName("GetUtilizationRates")); err != nil {
		return nvml.Utilization{}, err
	}
	utilization, ret := d.nvmlDevice.GetUtilizationRates()
	return utilization, NewNvmlAPIErrorOrNil("GetUtilizationRates", ret)
}

func (d *safeDeviceImpl) GpmQueryDeviceSupport() (nvml.GpmSupport, error) {
	if err := d.lib.lookup("nvmlGpmQueryDeviceSupport"); err != nil {
		return nvml.GpmSupport{}, err
	}
	support, ret := d.nvmlDevice.GpmQueryDeviceSupport()
	return support, NewNvmlAPIErrorOrNil("GpmQueryDeviceSupport", ret)
}

func (d *safeDeviceImpl) GpmSampleGet(sample nvml.GpmSample) error {
	if err := d.lib.lookup("nvmlGpmSampleGet"); err != nil {
		return err
	}
	d.lib.gpmLock()
	defer d.lib.gpmUnlock()
	ret := d.nvmlDevice.GpmSampleGet(sample)
	return NewNvmlAPIErrorOrNil("GpmSampleGet", ret)
}

func (d *safeDeviceImpl) GpmMigSampleGet(migInstanceID int, sample nvml.GpmSample) error {
	if err := d.lib.lookup("nvmlGpmMigSampleGet"); err != nil {
		return err
	}
	d.lib.gpmLock()
	defer d.lib.gpmUnlock()
	ret := d.nvmlDevice.GpmMigSampleGet(migInstanceID, sample)
	return NewNvmlAPIErrorOrNil("GpmMigSampleGet", ret)
}

func (d *safeDeviceImpl) IsMigDeviceHandle() (bool, error) {
	if err := d.lib.lookup(toNativeName("IsMigDeviceHandle")); err != nil {
		return false, err
	}
	isMig, ret := d.nvmlDevice.IsMigDeviceHandle()
	return isMig, NewNvmlAPIErrorOrNil("IsMigDeviceHandle", ret)
}

func (d *safeDeviceImpl) GetVirtualizationMode() (nvml.GpuVirtualizationMode, error) {
	if err := d.lib.lookup(toNativeName("GetVirtualizationMode")); err != nil {
		return nvml.GPU_VIRTUALIZATION_MODE_NONE, err
	}
	mode, ret := d.nvmlDevice.GetVirtualizationMode()
	return mode, NewNvmlAPIErrorOrNil("GetVirtualizationMode", ret)
}

func (d *safeDeviceImpl) GetGridLicensableFeatures() (nvml.GridLicensableFeatures, error) {
	// The Go binding uses the v4 struct layout, which older versions of the
	// function would fill incorrectly, so require the _v4 symbol.
	if err := d.lib.lookup(toNativeName("GetGridLicensableFeatures_v4")); err != nil {
		return nvml.GridLicensableFeatures{}, err
	}
	features, ret := d.nvmlDevice.GetGridLicensableFeatures()
	return features, NewNvmlAPIErrorOrNil("GetGridLicensableFeatures_v4", ret)
}

func (d *safeDeviceImpl) GetSupportedEventTypes() (uint64, error) {
	if err := d.lib.lookup(toNativeName("GetSupportedEventTypes")); err != nil {
		return 0, err
	}
	types, ret := d.nvmlDevice.GetSupportedEventTypes()
	return types, NewNvmlAPIErrorOrNil("GetSupportedEventTypes", ret)
}

func (d *safeDeviceImpl) RegisterEvents(evtTypes uint64, evtSet nvml.EventSet) error {
	if err := d.lib.lookup(toNativeName("RegisterEvents")); err != nil {
		return err
	}
	ret := d.nvmlDevice.RegisterEvents(evtTypes, evtSet)
	return NewNvmlAPIErrorOrNil("RegisterEvents", ret)
}

func (d *safeDeviceImpl) GetMemoryErrorCounter(errorType nvml.MemoryErrorType, eccCounterType nvml.EccCounterType, memoryLocation nvml.MemoryLocation) (uint64, error) {
	if err := d.lib.lookup(toNativeName("GetMemoryErrorCounter")); err != nil {
		return 0, err
	}
	count, ret := d.nvmlDevice.GetMemoryErrorCounter(errorType, eccCounterType, memoryLocation)
	return count, NewNvmlAPIErrorOrNil("GetMemoryErrorCounter", ret)
}

func (d *safeDeviceImpl) GetRetiredPagesCount(cause nvml.PageRetirementCause) (uint64, error) {
	if err := d.lib.lookup(toNativeName("GetRetiredPages_v2")); err != nil {
		return 0, err
	}
	// We only need the number of retired pages, not their addresses
	addresses, _, ret := d.nvmlDevice.GetRetiredPages_v2(cause)
	return uint64(len(addresses)), NewNvmlAPIErrorOrNil("GetRetiredPages_v2", ret)
}

func (d *safeDeviceImpl) GetSramEccErrorStatus() (nvml.EccSramErrorStatus, error) {
	if err := d.lib.lookup(toNativeName("GetSramEccErrorStatus")); err != nil {
		return nvml.EccSramErrorStatus{}, err
	}
	status, ret := d.nvmlDevice.GetSramEccErrorStatus()
	return status, NewNvmlAPIErrorOrNil("GetSramEccErrorStatus", ret)
}

func (d *safeDeviceImpl) GetRunningProcessDetailList() (nvml.ProcessDetailList, error) {
	if err := d.lib.lookup(toNativeName("GetRunningProcessDetailList")); err != nil {
		return nvml.ProcessDetailList{}, err
	}
	processes, ret := d.nvmlDevice.GetRunningProcessDetailList()
	return processes, NewNvmlAPIErrorOrNil("GetRunningProcessDetailList", ret)
}
