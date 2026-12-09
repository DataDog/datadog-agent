// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

//go:build linux && nvml

package safenvml

import (
	"encoding/binary"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/NVIDIA/go-nvml/pkg/nvml"

	"github.com/DataDog/datadog-agent/pkg/gpu/amd/sysfsroot"
	gpuutil "github.com/DataDog/datadog-agent/pkg/util/gpu"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/util/pci"
)

// migProfileRegexp matches the MIG profile embedded in a MIG device name and
// captures its GPU-instance-level part. NVIDIA's profile names vary by
// generation: a plain "1g.35gb", suffixed variants such as "1g.24gb+me",
// "1g.24gb-me", "1g.24gb+me.all" or "1g.24gb+gfx" (Blackwell), and, when a GPU
// instance is split into several compute instances, a leading compute-slice
// count as in "1c.3g.20gb". The tag describes the GPU instance, so that
// leading "<n>c." is matched but not captured.
var migProfileRegexp = regexp.MustCompile(`^(?:[0-9]+c\.)?([0-9]+g\.[0-9]+gb(?:[+-][a-z]+(?:\.[a-z]+)*)?)$`)

// ParseMIGProfileFromDeviceName extracts the GPU-instance-level MIG profile
// name (e.g. "1g.35gb", "1g.24gb+me.all", or "3g.20gb" from a split-CI
// "1c.3g.20gb") from a MIG device name. NVML reports MIG device names as
// "<GPU name> MIG <profile>" (e.g. "NVIDIA H200 MIG 1g.35gb", verified on
// driver 580). This costs no NVML calls beyond the GetName the device cache
// already performs, and needs no privileges. Returns "" when the name does
// not carry a recognizable profile.
func ParseMIGProfileFromDeviceName(name string) string {
	idx := strings.LastIndex(name, " MIG ")
	if idx < 0 {
		return ""
	}
	m := migProfileRegexp.FindStringSubmatch(strings.TrimSpace(name[idx+len(" MIG "):]))
	if m == nil {
		return ""
	}
	return m[1]
}

// SafeDevice represents a safe wrapper around NVML device operations.
// It ensures that operations are only performed when the corresponding
// symbols are available in the loaded library.
type SafeDevice interface {
	// GetArchitecture returns the architecture of the device
	GetArchitecture() (nvml.DeviceArchitecture, error)
	// GetAttributes returns the attributes of the device
	GetAttributes() (nvml.DeviceAttributes, error)
	// GetBAR1MemoryInfo returns BAR1 memory information of the device
	GetBAR1MemoryInfo() (nvml.BAR1Memory, error)
	// GetBoardPartNumber returns the board part number of the device
	GetBoardPartNumber() (string, error)
	// GetC2cModeInfo returns whether the device reaches its host over NVLink-C2C
	GetC2cModeInfo() (nvml.C2cModeInfo_v1, error)
	// GetClockInfo returns the current clock speed for the given clock type
	GetClockInfo(clockType nvml.ClockType) (uint32, error)
	// GetComputeRunningProcesses returns the list of compute processes running on the device
	GetComputeRunningProcesses() ([]nvml.ProcessInfo, error)
	// GetRunningProcessDetailList returns the list of running processes on the device
	GetRunningProcessDetailList() (nvml.ProcessDetailList, error)
	// GetCudaComputeCapability returns the CUDA compute capability of the device
	GetCudaComputeCapability() (int, int, error)
	// GetCurrentClocksThrottleReasons returns the current clock throttle reasons bitmask
	GetCurrentClocksThrottleReasons() (uint64, error)
	// GetDecoderUtilization returns the decoder utilization
	GetDecoderUtilization() (uint32, uint32, error)
	// GetEncoderUtilization returns the encoder utilization
	GetEncoderUtilization() (uint32, uint32, error)
	// GetFanSpeed returns the fan speed percentage
	GetFanSpeed() (uint32, error)
	// GetFanSpeed_v2 returns the fan speed percentage for the given fan index
	GetFanSpeed_v2(fanIndex int) (uint32, error)
	// GetFieldValues returns the values for the specified fields
	GetFieldValues(values []nvml.FieldValue) error
	// ReadWritePRM_v1 performs a raw PRM read or write with TLV data.
	//nolint:revive // Maintaining consistency with go-nvml API naming
	ReadWritePRM_v1(buffer *nvml.PRMTLV_v1) error
	// GetGpuInstanceId returns the GPU instance ID for MIG devices
	//nolint:revive // Maintaining consistency with go-nvml API naming
	GetGpuInstanceId() (int, error)
	// GetComputeInstanceId returns the compute instance ID for MIG devices
	//nolint:revive // Maintaining consistency with go-nvml API naming
	GetComputeInstanceId() (int, error)
	// GetGpuInstanceProfileInfo returns the profile info for the given GPU instance profile ID
	GetGpuInstanceProfileInfo(profile int) (nvml.GpuInstanceProfileInfo, error)
	// GetMIGInstanceProfileName returns the canonical MIG profile name (e.g. "1g.35gb")
	// of the GPU instance with the given ID, as reported by the driver. Only
	// meaningful when called on the parent physical device of a MIG device.
	// Requires a privileged agent: nvml.h marks nvmlDeviceGetGpuInstanceById
	// as "Requires privileged user", so this fails on default non-privileged
	// core-agent deployments. Returns an error if the driver does not support
	// the versioned GPU instance profile info API.
	GetMIGInstanceProfileName(gpuInstanceID int) (string, error)
	// CheckGpuInstanceAccess looks up the GPU instance with the given ID, which only succeeds when the caller holds the
	// MIG config capability or CAP_SYS_ADMIN: a NO_PERMISSION error means it holds neither. Only meaningful when called
	// on the parent physical device of a MIG device.
	CheckGpuInstanceAccess(gpuInstanceID int) error
	// GetGpuFabricInfo returns the NVLink fabric information for the device.
	GetGpuFabricInfo() (nvml.GpuFabricInfo_v2, error)
	// GetGpuFabricInfoV3 returns the NVLink fabric information with the health summary. On drivers
	// that do not support version 3 it falls back to version 2, leaving the health summary unset.
	GetGpuFabricInfoV3() (nvml.GpuFabricInfo_v3, error)
	// GetIndex returns the index of the device
	GetIndex() (int, error)
	// GetPlatformInfo returns where the GPU sits in a rack-scale system (chassis, slot, tray, module).
	GetPlatformInfo() (nvml.PlatformInfo, error)
	// GetSerial returns the board serial number of the device
	GetSerial() (string, error)

	// GetMinorNumber returns the device's minor number, which is the N in the
	// /dev/nvidiaN device node. This is distinct from the enumeration index
	// returned by GetIndex and the two are not guaranteed to agree.
	GetMinorNumber() (int, error)
	// GetMaxClockInfo returns the maximum clock speed for the given clock type
	GetMaxClockInfo(clockType nvml.ClockType) (uint32, error)
	// GetMaxMigDeviceCount returns the maximum number of MIG devices that can be created
	GetMaxMigDeviceCount() (int, error)
	// GetMemoryBusWidth returns the memory bus width
	GetMemoryBusWidth() (uint32, error)
	// GetMemoryInfo returns memory information of the device
	GetMemoryInfo() (nvml.Memory, error)
	// GetMemoryInfoV2 returns extended memory information of the device (includes reserved memory)
	GetMemoryInfoV2() (nvml.Memory_v2, error)
	// GetMigDeviceHandleByIndex returns the MIG device handle at the given index
	GetMigDeviceHandleByIndex(index int) (SafeDevice, error)
	// GetMigMode returns the MIG mode of the device
	GetMigMode() (int, int, error)
	// GetName returns the name of the device
	GetName() (string, error)
	// GetNvLinkState returns the state of the specified NVLink
	GetNvLinkState(link int) (nvml.EnableState, error)
	// GetNvLinkVersion returns the version of the specified NVLink.
	GetNvLinkVersion(link int) (int, error)
	// GetNvLinkRemoteDeviceType returns the type of device at the remote end of a local NVLink port.
	GetNvLinkRemoteDeviceType(link int) (nvml.IntNvLinkDeviceType, error)
	// GetNvLinkRemotePciInfo returns the PCI information of the device at the remote end of a local NVLink port.
	GetNvLinkRemotePciInfo(link int) (nvml.PciInfo, error)
	// GetP2PStatus returns the status of a peer-to-peer capability from this device (as the
	// source) to the given peer device. The direction of the query is significant.
	GetP2PStatus(peer SafeDevice, capability nvml.GpuP2PCapsIndex) (nvml.GpuP2PStatus, error)
	// GetNvLinkErrorCounter returns the specified NVLink error counter for a link.
	GetNvLinkErrorCounter(link int, counter nvml.NvLinkErrorCounter) (uint64, error)
	// GetNumGpuCores returns the number of GPU cores in the device
	GetNumGpuCores() (int, error)
	// GetNumFans returns the number of fans in the device
	GetNumFans() (int, error)
	// GetPciInfo returns PCI information of the device
	GetPciInfo() (nvml.PciInfo, error)
	// GetPcieThroughput returns the PCIe throughput in bytes/sec
	GetPcieThroughput(counter nvml.PcieUtilCounter) (uint32, error)
	// GetCurrPcieLinkGeneration returns the current PCIe generation
	GetCurrPcieLinkGeneration() (int, error)
	// GetMaxPcieLinkGeneration returns the max PCIe generation supported by the device and the system together
	GetMaxPcieLinkGeneration() (int, error)
	// GetGpuMaxPcieLinkGeneration returns the max PCIe generation supported by the device itself
	GetGpuMaxPcieLinkGeneration() (int, error)
	// GetCurrPcieLinkWidth returns the current PCIe link width
	GetCurrPcieLinkWidth() (int, error)
	// GetMaxPcieLinkWidth returns the max PCIe link width
	GetMaxPcieLinkWidth() (int, error)
	// GetPerformanceState returns the current performance state
	GetPerformanceState() (nvml.Pstates, error)
	// GetPowerManagementLimit returns the power management limit in milliwatts
	GetPowerManagementLimit() (uint32, error)
	// GetPowerUsage returns the power usage in milliwatts
	GetPowerUsage() (uint32, error)
	// GetProcessUtilization returns process utilization samples since the given timestamp
	GetProcessUtilization(lastSeenTimestamp uint64) ([]nvml.ProcessUtilizationSample, error)
	// GetRemappedRows returns the remapped rows information
	GetRemappedRows() (int, int, bool, bool, error)
	// GetRepairStatus returns the ECC repair status flags for the device.
	GetRepairStatus() (nvml.RepairStatus, error)
	// GetSamples returns samples for the specified counter type
	GetSamples(samplingType nvml.SamplingType, lastSeenTimestamp uint64) (nvml.ValueType, []nvml.Sample, error)
	// GetTemperature returns the current temperature
	GetTemperature(sensorType nvml.TemperatureSensors) (uint32, error)
	// GetTotalEnergyConsumption returns the total energy consumption in millijoules
	GetTotalEnergyConsumption() (uint64, error)
	// GetUUID returns the universally unique identifier of the device
	GetUUID() (string, error)
	// GetUtilizationRates returns the utilization rates for the device
	GetUtilizationRates() (nvml.Utilization, error)
	// GpmQueryDeviceSupport returns true if the device supports GPM
	GpmQueryDeviceSupport() (nvml.GpmSupport, error)
	// GpmSampleGet gets a sample for GPM
	GpmSampleGet(sample nvml.GpmSample) error
	// GpmMigSampleGet gets a sample for GPM for a MIG device
	GpmMigSampleGet(migInstanceID int, sample nvml.GpmSample) error
	// IsMigDeviceHandle returns true if the device is a MIG device or false for a physical device
	IsMigDeviceHandle() (bool, error)
	// GetVirtualizationMode returns the virtualization mode of the device
	GetVirtualizationMode() (nvml.GpuVirtualizationMode, error)
	// GetGridLicensableFeatures returns the vGPU software licensable features
	// of the device and their license state
	GetGridLicensableFeatures() (nvml.GridLicensableFeatures, error)
	// GetSupportedEventTypes returns a bitmask of all supported device events
	GetSupportedEventTypes() (uint64, error)
	// RegisterEvents registers the device for events to be waited in the given set
	RegisterEvents(evtTypes uint64, evtSet nvml.EventSet) error
	// GetMemoryErrorCounter retrieves the requested memory error counter for the device.
	GetMemoryErrorCounter(errorType nvml.MemoryErrorType, eccCounterType nvml.EccCounterType, memoryLocation nvml.MemoryLocation) (uint64, error)
	// GetRetiredPagesCount retrieves the number of memory pages the driver has
	// retired, or will retire on the next driver reload, for the given retirement
	// cause. Only the number of retired pages is exposed, not their addresses.
	GetRetiredPagesCount(cause nvml.PageRetirementCause) (uint64, error)
	// GetSramEccErrorStatus retrieves the detailed SRAM ECC error status for the device.
	GetSramEccErrorStatus() (nvml.EccSramErrorStatus, error)
}

// DeviceEventData holds basic information about a device event
type DeviceEventData struct {
	DeviceUUID        string
	EventType         uint64
	EventData         uint64
	GPUInstanceID     uint32
	ComputeInstanceID uint32
}

// DeviceInfo holds common cached properties for a GPU device
type DeviceInfo struct {
	SMVersion              uint32
	UUID                   string
	Name                   string
	CoreCount              int
	Architecture           nvml.DeviceArchitecture
	VirtualizationMode     nvml.GpuVirtualizationMode
	VirtualizationModeName string
	DriverVersion          string
	MemoryBusWidth         uint32
	BoardSerial            string
	ChassisSerial          string
	FabricGUID             string
	FabricClusterUUID      string
	FabricCliqueID         uint32
	SlotNumber             uint8
	TrayIndex              uint8
	ModuleID               uint8
	// HostID is the NVML node index within the slot containing the GPU.
	HostID uint8
	// PCIBusID is the normalized PCI BDF from the last successful enumeration.
	PCIBusID string
	// PCIDeviceID and PCISubsystemID combine the PCI device ID (high 16 bits)
	// and vendor ID (low 16 bits). Zero when unknown.
	PCIDeviceID    uint32
	PCISubsystemID uint32
	// BoardPartNumber is empty when unknown.
	BoardPartNumber string
	// BAR1TotalBytes is the BAR1 aperture size. Zero when unknown.
	BAR1TotalBytes uint64
	// NUMANode is the host NUMA node closest to the device. Nil when unknown.
	NUMANode *int
	// PCIePath lists the upstream bridges from the device toward its root
	// port, excluding the device. Nil when unknown.
	PCIePath []string
	// HostLink holds the maximum capabilities of the GPU-to-host link.
	HostLink HostLinkInfo

	// NVLinkLinkCount is the number of NVLink links available on the device.
	NVLinkLinkCount int
	// NVLinkVersion is the version reported by the device's NVLink links.
	NVLinkVersion string

	// Index of the device in the host. For MIG devices, this is the index of the MIG device in the parent device.
	Index int

	// Memory size of the device in bytes
	Memory uint64
}

// Device represents a GPU device, implementing SafeDevice and providing common device info
type Device interface {
	SafeDevice

	// GetDeviceInfo returns the common device info for a GPU device
	GetDeviceInfo() *DeviceInfo
}

// PhysicalDevice represents a physical GPU device
type PhysicalDevice struct {
	SafeDevice
	DeviceInfo

	// HasMIGFeatureEnabled is true if the device has the MIG feature enabled. Note that a device might
	// have the MIG feature enabled but no MIG devices created yet.
	HasMIGFeatureEnabled bool

	// MIGChildren is a list of MIG devices that are children of this physical device
	MIGChildren []*MIGDevice

	// MinorNumber is the N in this device's /dev/nvidiaN node. -1 when the
	// driver does not expose it (the API is non-critical). Anything resolving
	// a device-node path to a GPU must match on this rather than on Index:
	// the two coincide on ordinary configurations but are separate NVML
	// concepts, and a mismatch silently attributes a container to the wrong
	// physical card.
	MinorNumber int
}

var _ Device = &PhysicalDevice{}

// MIGDevice represents a MIG device, implementing Device and providing common device info
type MIGDevice struct {
	SafeDevice
	DeviceInfo

	// Parent is the physical device that this MIG device belongs to
	Parent *PhysicalDevice

	// MIGInstanceID is the instance ID of the MIG device
	MIGInstanceID int

	// Profile is the canonical MIG profile name of the device (e.g. "1g.35gb",
	// "1g.18gb+me"), parsed from the device name when it carries one and
	// otherwise resolved through the GPU instance handle (which requires a
	// privileged agent). Empty when neither source resolves.
	Profile string

	// ComputeInstanceID is the compute instance ID of the MIG device. -1 when
	// the driver does not expose it (older drivers / non-critical API missing);
	// 0 is a real compute instance ID (the first CI), never "unknown".
	ComputeInstanceID int
}

var _ Device = &MIGDevice{}

// NewPhysicalDevice creates a new Device from the nvml.Device and caches some properties.
func NewPhysicalDevice(dev nvml.Device) (*PhysicalDevice, error) {
	lib, err := GetSafeNvmlLib()
	if err != nil {
		return nil, err
	}

	// Create the safe device implementation
	safeDev := &safeDeviceImpl{
		nvmlDevice: dev,
		lib:        lib,
	}

	// Create the device with embedded safe device
	device := &PhysicalDevice{
		SafeDevice: safeDev,
		// "Unknown" until the query below succeeds: 0 is a real minor number
		// (/dev/nvidia0), never "unavailable".
		MinorNumber: -1,
	}

	if err := device.fillBasicDataFromNVML(safeDev); err != nil {
		return nil, fmt.Errorf("error filling basic data from NVML: %w", err)
	}

	if err := device.fillPhysicalDeviceData(safeDev); err != nil {
		return nil, fmt.Errorf("error filling physical device data: %w", err)
	}
	if driverVersion, err := lib.SystemGetDriverVersion(); err == nil {
		device.DriverVersion = driverVersion
	} else {
		singleton.logDeviceWarning(device.UUID, "cannot get driver version: %v", err)
	}

	// Queried after the required fills, so a device that is already unusable
	// fails on that rather than here. Non-fatal in its own right: GetMinorNumber
	// is a non-critical API and only device-node matching needs it, which checks
	// for -1.
	if minor, err := safeDev.GetMinorNumber(); err == nil {
		device.MinorNumber = minor
	} else if logLimiter.ShouldLog() {
		// -1 will silently disable device-node matching (CDI → /dev/nvidiaN
		// resolution), so a warning makes the cause findable when that path
		// stops working.
		log.Warnf("could not get minor number for device %s: %v", device.GetDeviceInfo().UUID, err)
	}

	migEnabled, _, err := safeDev.GetMigMode()
	if err == nil && migEnabled == nvml.DEVICE_MIG_ENABLE {
		device.HasMIGFeatureEnabled = true

		if err := device.fillMigChildren(); err != nil {
			// Return an error if we can't get the MIG children. We need them in order to
			// get values for the physical device, such as memory and core count, so if
			// something failed then the device data is not usable.
			return nil, err
		}

		// If the device is MIG enabled, we cannot know the memory and core
		// count of the device directly. However, we can query one of the MIG
		// profiles, and see how many of them fit into the device. An important
		// thing to note is that this can return a lower number of cores than
		// what the device without MIG reports, at least in A100 devices.
		// There's no official documentation that mentions why this is, but
		// there are references to some compute instances being "reserved" for
		// other purposes in NVIDIA's official docs: For example,
		// https://docs.nvidia.com/datacenter/tesla/mig-user-guide/concepts.html
		// mentions that memory slices are "one eighth" of the total memory,
		// while compute slices are "one seventh". In both cases, it's mentioned
		// that it's "roughly" that partition.
		//
		// However, it's still a reasonable approximation, specially because
		// using the instance profiles will give us the total capacity available
		// to MIG instances, without reporting cores that can never be used when
		// MIG is enabled.
		//
		// The smallest profile does not give that capacity on its own: on an
		// H200, 7 x 1g.18gb instances have 112 SMs and 112 GiB, while one
		// 7g.141gb instance has 132 SMs and 140 GiB and a 1g.35gb instance
		// has 26 SMs. Take the largest capacity any profile provides, so that
		// no MIG device reports more memory or cores than the GPU hosting it.
		// For the same reason, the capacity is never below the total of the
		// MIG devices, in case the profiles report less (e.g. on vGPU).
		childrenMemory, childrenCores := device.migChildrenCapacity()
		profiles, profilesErr := device.migInstanceProfiles()
		if profilesErr == nil {
			var multiprocessors, memoryMB uint64
			for _, info := range profiles {
				profileMultiprocessors, profileMemoryMB := migProfileCapacity(info)
				multiprocessors = max(multiprocessors, profileMultiprocessors)
				memoryMB = max(memoryMB, profileMemoryMB)
			}

			device.Memory = max(memoryMB*1024*1024, childrenMemory)
			device.CoreCount = max(int(multiprocessors)*coresPerMultiprocessor(device.Architecture), childrenCores)
		} else if err := device.fillMIGCapacityWithoutProfiles(profilesErr, childrenMemory, childrenCores); err != nil {
			// No profile to compute the capacity from, which can happen on
			// MIG-backed vGPU, and no core count reported by the device either.
			return nil, err
		}
	} else {
		cores, err := device.SafeDevice.GetNumGpuCores()
		if err != nil {
			return nil, err
		}
		device.CoreCount = int(cores)

		memInfo, err := device.SafeDevice.GetMemoryInfo()
		if err != nil {
			log.Warnf("error getting physical device memory info for device %s: %v", device.Name, err)
			// Zero denotes unavailable device-local memory. Some devices have no on-chip
			// memory and use shared host memory, so callers must omit capacity-derived metrics.
		} else {
			device.Memory = memInfo.Total
		}
	}

	return device, nil
}

// lastMIGInstanceProfiles holds the last complete list of GPU instance profiles of each GPU, by GPU UUID, used when
// a profile cannot be queried. The profiles of a GPU do not change while it is in MIG mode.
var lastMIGInstanceProfiles sync.Map

// migInstanceProfiles returns the GPU instance profiles that the GPU supports, by profile index
// (nvml.GPU_INSTANCE_PROFILE_*). Profiles that the GPU does not support are skipped, including the smallest one
// (profile 0), which MIG-backed vGPU can report as not supported while the profile backing the VM works. On any other
// error, the last complete list of the GPU is used, so that a transient failure neither reports a smaller capacity
// nor drops the GPU, and the profile is skipped if there is none. It returns an error when no profile is left.
func (d *PhysicalDevice) migInstanceProfiles() (map[int]nvml.GpuInstanceProfileInfo, error) {
	profiles := make(map[int]nvml.GpuInstanceProfileInfo)
	complete := true
	var firstErr error
	for profile := 0; profile < nvml.GPU_INSTANCE_PROFILE_COUNT; profile++ {
		info, err := d.SafeDevice.GetGpuInstanceProfileInfo(profile)
		switch {
		case err == nil:
			profiles[profile] = info
		case isUnsupportedMIGProfile(err):
			// profile not supported by this GPU
		default:
			complete = false
			if firstErr == nil {
				firstErr = err
			}
			if last, ok := lastMIGInstanceProfiles.Load(d.UUID); ok {
				singleton.logDeviceWarning(d.UUID, "cannot get the info of MIG profile %d, using the last known profiles: %v", profile, err)
				return last.(map[int]nvml.GpuInstanceProfileInfo), nil
			}
			singleton.logDeviceWarning(d.UUID, "cannot get the info of MIG profile %d, skipping it: %v", profile, err)
		}
	}
	if len(profiles) == 0 {
		if firstErr != nil {
			return nil, fmt.Errorf("error getting MIG device profile info: %w", firstErr)
		}
		return nil, errNoMIGInstanceProfile
	}
	if complete && d.UUID != "" {
		lastMIGInstanceProfiles.Store(d.UUID, profiles)
	}
	return profiles, nil
}

// errNoMIGInstanceProfile is returned by migInstanceProfiles when the GPU supports none of the GPU instance profiles.
var errNoMIGInstanceProfile = errors.New("error getting MIG device profile info: the GPU supports no GPU instance profile")

// migChildrenCapacity returns the total memory, in bytes, and the total core count of the MIG devices of the GPU.
func (d *PhysicalDevice) migChildrenCapacity() (memory uint64, cores int) {
	for _, child := range d.MIGChildren {
		memory += child.Memory
		cores += child.CoreCount
	}
	return memory, cores
}

// fillMIGCapacityWithoutProfiles sets the memory and core count of a GPU in MIG mode whose GPU instance profiles
// cannot be read (profilesErr). It uses the values that the GPU reports itself, as for a GPU not in MIG mode, and
// raises them to the total of its MIG devices (childrenMemory, in bytes, and childrenCores), so that the GPU never
// reports less than the MIG devices it hosts. It returns an error, and the GPU is not listed, only when no core
// count is known.
func (d *PhysicalDevice) fillMIGCapacityWithoutProfiles(profilesErr error, childrenMemory uint64, childrenCores int) error {
	cores, coresErr := d.SafeDevice.GetNumGpuCores()
	d.CoreCount = childrenCores
	if coresErr == nil {
		d.CoreCount = max(cores, childrenCores)
	}
	if d.CoreCount <= 0 {
		if coresErr != nil {
			return fmt.Errorf("%w; cannot get the core count of the device either: %w", profilesErr, coresErr)
		}
		return fmt.Errorf("%w; the device reports no cores either", profilesErr)
	}

	// Zero denotes unavailable device-local memory, as for a GPU not in MIG mode
	if memInfo, err := d.SafeDevice.GetMemoryInfo(); err == nil {
		d.Memory = memInfo.Total
	}
	d.Memory = max(d.Memory, childrenMemory)

	singleton.logDeviceWarning(d.UUID, "cannot compute the capacity of the GPU in MIG mode from its GPU instance profiles, using the memory (%d bytes) and core count (%d) of the device and its MIG devices: %v", d.Memory, d.CoreCount, profilesErr)
	return nil
}

// isUnsupportedMIGProfile returns true for the errors NVML returns for a GPU instance profile the GPU does not have.
func isUnsupportedMIGProfile(err error) bool {
	var nvmlErr *NvmlAPIError
	return IsUnsupported(err) || IsInvalidArgument(err) ||
		(errors.As(err, &nvmlErr) && errors.Is(nvmlErr.NvmlErrorCode, nvml.ERROR_NOT_FOUND))
}

// migProfileCapacity returns the multiprocessors and the memory, in MiB, of all the instances of a GPU instance
// profile that fit in the GPU.
func migProfileCapacity(info nvml.GpuInstanceProfileInfo) (multiprocessors uint64, memoryMB uint64) {
	return uint64(info.MultiprocessorCount) * uint64(info.InstanceCount), info.MemorySizeMB * uint64(info.InstanceCount)
}

func (d *PhysicalDevice) fillMigChildren() error {
	// note that this returns the number of MIG devices that are supported by the device,
	// not the number of MIG devices that are currently enabled.
	migDeviceCount, err := d.SafeDevice.GetMaxMigDeviceCount()
	if err != nil {
		return fmt.Errorf("error getting MIG device count: %s", err)
	}

	d.MIGChildren = make([]*MIGDevice, 0, migDeviceCount)
	for i := 0; i < migDeviceCount; i++ {
		migChild, err := d.GetMigDeviceHandleByIndex(i)
		var nvmlErr *NvmlAPIError
		if errors.As(err, &nvmlErr) && nvmlErr.NvmlErrorCode == nvml.ERROR_NOT_FOUND {
			continue // No MIG device at this index, ignore the error
		} else if err != nil {
			return fmt.Errorf("error getting MIG device handle by index %d: %w", i, err)
		}

		migChildDevice, err := NewMIGDevice(migChild)
		if err != nil {
			return fmt.Errorf("error creating MIG device %d: %w", i, err)
		}

		// The SM version of a MIG device is the same as the parent device, and the API doesn't work
		// for MIG devices.
		migChildDevice.SMVersion = d.SMVersion
		migChildDevice.Parent = d
		migChildDevice.Architecture = d.Architecture
		// MIG instances share their parent's PCI function.
		migChildDevice.PCIBusID = d.PCIBusID
		migChildDevice.MemoryBusWidth = d.MemoryBusWidth
		// MIG slices do not have NVLink ports; keep the parent's protocol version for tags.
		migChildDevice.NVLinkVersion = d.NVLinkVersion
		migChildDevice.CoreCount *= coresPerMultiprocessor(d.Architecture)

		gpuInstanceID, err := migChildDevice.GetGpuInstanceId()
		if err != nil {
			return fmt.Errorf("error getting MIG device GPU instance ID: %w", err)
		}
		migChildDevice.MIGInstanceID = gpuInstanceID

		// Primary source: the profile is embedded in the device's own name
		// ("<GPU name> MIG <profile>") and is already fetched by NewMIGDevice,
		// so this costs no additional NVML calls and needs no privileges.
		migChildDevice.Profile = ParseMIGProfileFromDeviceName(migChildDevice.Name)

		// Fallback for names without a recognizable profile: resolve through
		// the GPU instance handle, which needs a privileged agent. Best effort
		if migChildDevice.Profile == "" {
			if profile, err := d.SafeDevice.GetMIGInstanceProfileName(gpuInstanceID); err != nil {
				if logLimiter.ShouldLog() {
					log.Infof("MIG device %s (GPU instance %d on %s): the gpu_mig_profile tag is unavailable because its name carries no profile and resolving it through the GPU instance handle requires a privileged agent (nvmlDeviceGetGpuInstanceById): %v", migChildDevice.UUID, gpuInstanceID, d.UUID, err)
				}
			} else {
				migChildDevice.Profile = profile
			}
		}

		// Compute instance ID is a non-critical API: on drivers where the symbol
		// is unavailable (or the call fails) we must degrade gracefully rather
		// than abort the whole MIG enumeration — GetGpuInstanceId above is
		// critical, this one is not. Mark it -1 ("unknown") and log; callers
		// that need CI (e.g. the DRA Container<->GPU resolution) then fall back
		// to GI-only matching for that child. 0 is a real compute instance ID,
		// never used as the unknown marker.
		if computeInstanceID, err := migChildDevice.GetComputeInstanceId(); err == nil {
			migChildDevice.ComputeInstanceID = computeInstanceID
		} else {
			migChildDevice.ComputeInstanceID = -1
			log.Debugf("MIG device %s: cannot get compute instance ID: %s", migChildDevice.GetDeviceInfo().UUID, err)
		}

		d.MIGChildren = append(d.MIGChildren, migChildDevice)
	}

	return nil
}

// GetDeviceInfo returns the common device info for a GPU device
func (d *PhysicalDevice) GetDeviceInfo() *DeviceInfo {
	return &d.DeviceInfo
}

// NewMIGDevice creates a new Device from the nvml.Device and caches some properties.
func NewMIGDevice(dev SafeDevice) (*MIGDevice, error) {
	device := &MIGDevice{
		SafeDevice: dev,
		// "Unknown" until fillMigChildren queries it: 0 is a real compute
		// instance ID, so the zero value would claim CI 0 rather than admit it
		// does not know.
		ComputeInstanceID: -1,
	}

	if err := device.fillBasicDataFromNVML(dev); err != nil {
		return nil, err
	}

	attr, err := dev.GetAttributes()
	if err != nil {
		return nil, fmt.Errorf("error getting MIG device attributes: %w", err)
	}

	device.Memory = attr.MemorySizeMB * 1024 * 1024
	device.CoreCount = int(attr.MultiprocessorCount)

	return device, nil
}

// GetDeviceInfo returns the common device info for a GPU device
func (d *MIGDevice) GetDeviceInfo() *DeviceInfo {
	return &d.DeviceInfo
}

// fillBasicDataFromNVML fills the basic data (common for MIG and non-MIG) for a device from the nvml.Device object
func (d *DeviceInfo) fillBasicDataFromNVML(dev SafeDevice) error {
	var err error
	d.UUID, err = dev.GetUUID()
	if err != nil {
		return err
	}

	d.Name, err = dev.GetName()
	if err != nil {
		return err
	}

	d.Index, err = dev.GetIndex()
	if err != nil {
		return err
	}

	return nil
}

// fillPhysicalDeviceData fills the device info for a physical device using NVML APIs
func (d *DeviceInfo) fillPhysicalDeviceData(dev SafeDevice) error {
	arch, err := dev.GetArchitecture()
	if err != nil {
		return fmt.Errorf("error getting physical device architecture: %w", err)
	}
	d.Architecture = arch

	major, minor, err := dev.GetCudaComputeCapability()
	if err != nil {
		return fmt.Errorf("error getting CUDA compute capability: %w", err)
	}
	d.SMVersion = uint32(major*10 + minor)

	if virtualizationMode, err := dev.GetVirtualizationMode(); err == nil {
		d.VirtualizationMode = virtualizationMode
		d.VirtualizationModeName = gpuutil.VirtualizationModeToString(virtualizationMode)
	} else {
		singleton.logDeviceWarning(d.UUID, "cannot get virtualization mode: %v", err)
	}

	pciInfo, err := dev.GetPciInfo()
	if err != nil {
		if logLimiter.ShouldLog() {
			log.Warnf("cannot get PCI info: %v", err)
		}
	} else {
		d.PCIBusID = gpuutil.PCIInfoToBusID(pciInfo)
		d.PCIDeviceID, d.PCISubsystemID = pciInfo.PciDeviceId, pciInfo.PciSubSystemId
	}

	d.fillNVLinkDataFromNVML(dev)
	d.fillStaticAttributes(dev)
	d.fillPCIAttributes(dev)

	return nil
}

func (d *DeviceInfo) fillStaticAttributes(dev SafeDevice) {
	if width, err := dev.GetMemoryBusWidth(); err == nil {
		d.MemoryBusWidth = width
	} else if !IsUnsupported(err) {
		singleton.logDeviceWarning(d.UUID, "cannot get memory bus width: %v", err)
	}
	if serial, err := dev.GetSerial(); err == nil {
		d.BoardSerial = strings.TrimSpace(serial)
	} else if !IsUnsupported(err) {
		singleton.logDeviceWarning(d.UUID, "cannot get board serial: %v", err)
	}
	if platform, err := dev.GetPlatformInfo(); err == nil {
		d.FabricGUID = gpuutil.PlatformFabricGUID(platform)
		d.ChassisSerial = gpuutil.PlatformChassisSerial(platform)
		d.SlotNumber, d.TrayIndex, d.ModuleID, d.HostID = platform.SlotNumber, platform.TrayIndex, platform.ModuleId, platform.HostId
	} else if !IsUnsupported(err) {
		singleton.logDeviceWarning(d.UUID, "cannot get platform info: %v", err)
	}
	if fabric, err := dev.GetGpuFabricInfo(); err == nil {
		d.FabricClusterUUID, d.FabricCliqueID, _ = gpuutil.FabricInfoToTags(fabric)
	} else if !IsUnsupported(err) {
		singleton.logDeviceWarning(d.UUID, "cannot get fabric info: %v", err)
	}
}

func (d *DeviceInfo) fillNVLinkDataFromNVML(dev SafeDevice) {
	fields := []nvml.FieldValue{{FieldId: nvml.FI_DEV_NVLINK_LINK_COUNT}}
	if err := dev.GetFieldValues(fields); err != nil {
		singleton.logDeviceWarning(d.UUID, "cannot get NVLink link count: %v", err)
		return
	}
	if ret := nvml.Return(fields[0].NvmlReturn); ret != nvml.SUCCESS {
		singleton.logDeviceWarning(d.UUID, "cannot get NVLink link count: %s", nvml.ErrorString(ret))
		return
	}

	linkCount, err := nvmlFieldValueToInt(fields[0])
	if err != nil {
		singleton.logDeviceWarning(d.UUID, "cannot parse NVLink link count: %v", err)
		return
	}
	if linkCount < 0 {
		singleton.logDeviceWarning(d.UUID, "NVLink link count %d is negative", linkCount)
		return
	}

	d.NVLinkLinkCount = linkCount
	for link := range d.NVLinkLinkCount {
		version, err := dev.GetNvLinkVersion(link)
		if err != nil {
			singleton.logDeviceWarning(d.UUID, "cannot get NVLink version for link %d: %v", link, err)
			continue
		}

		if d.NVLinkVersion == "" {
			d.NVLinkVersion = NVLinkVersionString(version)
		} else if d.NVLinkVersion != NVLinkVersionString(version) {
			singleton.logDeviceWarning(d.UUID, "NVLink version %s for link %d differs from version %s reported by another link", NVLinkVersionString(version), link, d.NVLinkVersion)
		}
	}
}

func nvmlFieldValueToInt(fv nvml.FieldValue) (int, error) {
	switch nvml.ValueType(fv.ValueType) {
	case nvml.VALUE_TYPE_UNSIGNED_INT:
		return int(binary.LittleEndian.Uint32(fv.Value[:4])), nil
	case nvml.VALUE_TYPE_UNSIGNED_LONG, nvml.VALUE_TYPE_UNSIGNED_LONG_LONG:
		value := binary.LittleEndian.Uint64(fv.Value[:])
		if value > uint64(^uint(0)>>1) {
			return 0, fmt.Errorf("NVLink field value %d exceeds maximum integer value", value)
		}
		return int(value), nil
	case nvml.VALUE_TYPE_SIGNED_INT:
		return int(int32(binary.LittleEndian.Uint32(fv.Value[:4]))), nil
	case nvml.VALUE_TYPE_SIGNED_LONG_LONG:
		return int(int64(binary.LittleEndian.Uint64(fv.Value[:]))), nil
	default:
		return 0, fmt.Errorf("unsupported NVML value type %d", fv.ValueType)
	}
}

// NVLinkVersionString maps the NVML NVLink version enum to the protocol version (e.g. 6 -> "4.0").
func NVLinkVersionString(version int) string {
	switch version {
	case 1:
		return "1.0"
	case 2:
		return "2.0"
	case 3:
		return "2.2"
	case 4:
		return "3.0"
	case 5:
		return "3.1"
	case 6:
		return "4.0"
	case 7:
		return "5.0"
	default:
		return fmt.Sprintf("unknown_%d", version)
	}
}

// coresPerMultiprocessor returns the number of cores per multiprocessor for a given SM version. It's a fallback
// for MIG-enabled devices where the API doesn't work. For that reason, it only returns values for SM versions
// that support MIG
func coresPerMultiprocessor(arch nvml.DeviceArchitecture) int {
	if arch <= nvml.DEVICE_ARCH_AMPERE {
		return 64
	}
	return 128
}

// HostLinkInfo holds the maximum capabilities of a GPU-to-host link. Zero and
// nil values are unknown. Negotiated (current) values are metrics, not cached.
type HostLinkInfo struct {
	// C2CEnabled is true when the GPU reaches its host over NVLink-C2C (the mode
	// query says so, or, without that query, the link count is above zero), and
	// false when NVML reports that it does not or that the device has no C2C.
	C2CEnabled *bool
	// C2CLinkCount is the number of NVLink-C2C links, only set when C2C is enabled.
	C2CLinkCount int
	// C2CMaxBandwidthMBps is the highest per-link C2C bandwidth reported by
	// NVML, in megabytes per second. Only set when C2C is enabled.
	C2CMaxBandwidthMBps uint64
	// PCIeMaxGeneration is supported by the GPU and the system together.
	PCIeMaxGeneration int
	// PCIeGPUMaxGeneration is supported by the GPU itself.
	PCIeGPUMaxGeneration int
	// PCIeMaxWidth is the maximum lane count, not the current width.
	PCIeMaxWidth int
}

func (d *DeviceInfo) queryHostLink(dev SafeDevice) HostLinkInfo {
	var link HostLinkInfo
	queries := []struct {
		name   string
		get    func() (int, error)
		target *int
	}{
		{"max PCIe link generation", dev.GetMaxPcieLinkGeneration, &link.PCIeMaxGeneration},
		{"GPU max PCIe link generation", dev.GetGpuMaxPcieLinkGeneration, &link.PCIeGPUMaxGeneration},
		{"max PCIe link width", dev.GetMaxPcieLinkWidth, &link.PCIeMaxWidth},
	}
	for _, query := range queries {
		if value, err := query.get(); err == nil && value > 0 {
			*query.target = value
		} else if err != nil && !IsUnsupported(err) {
			singleton.logDeviceWarning(d.UUID, "cannot get %s: %v", query.name, err)
		}
	}

	mode, err := dev.GetC2cModeInfo()
	var nvmlErr *NvmlAPIError
	switch {
	case err == nil:
		enabled := mode.IsC2cEnabled != 0
		link.C2CEnabled = &enabled
	case errors.As(err, &nvmlErr) && nvmlErr.NvmlErrorCode == nvml.ERROR_NOT_SUPPORTED:
		// The device has no C2C. A missing symbol (old driver) stays unknown
		// unless the link count shows C2C.
		disabled := false
		link.C2CEnabled = &disabled
	case !IsUnsupported(err):
		singleton.logDeviceWarning(d.UUID, "cannot get C2C mode: %v", err)
	}
	if link.C2CEnabled != nil && !*link.C2CEnabled {
		return link
	}
	// C2C is enabled or unknown. Drivers without the mode query still report the link count.
	count := d.queryC2CLinkCount(dev)
	if link.C2CEnabled == nil && count > 0 {
		enabled := true
		link.C2CEnabled = &enabled
	}
	if link.C2CEnabled != nil {
		link.C2CLinkCount, link.C2CMaxBandwidthMBps = count, d.queryC2CBandwidth(dev, count)
	}
	return link
}

// maxC2CLinks bounds the link count read from the driver. Real devices have
// around ten links; a larger value is treated as garbage.
const maxC2CLinks = 64

// queryC2CLinkCount returns the number of C2C links, zero when unknown or none.
func (d *DeviceInfo) queryC2CLinkCount(dev SafeDevice) int {
	countField := []nvml.FieldValue{{FieldId: nvml.FI_DEV_C2C_LINK_COUNT}}
	if err := dev.GetFieldValues(countField); err != nil {
		if !IsUnsupported(err) {
			singleton.logDeviceWarning(d.UUID, "cannot get C2C link count: %v", err)
		}
		return 0
	}
	switch ret := nvml.Return(countField[0].NvmlReturn); ret {
	case nvml.SUCCESS:
	case nvml.ERROR_NOT_SUPPORTED:
		return 0
	default:
		singleton.logDeviceWarning(d.UUID, "cannot get C2C link count: %v", ret)
		return 0
	}
	count, err := nvmlFieldValueToInt(countField[0])
	if err != nil || count <= 0 {
		return 0
	}
	if count > maxC2CLinks {
		singleton.logDeviceWarning(d.UUID, "ignoring implausible C2C link count %d", count)
		return 0
	}
	return count
}

// queryC2CBandwidth returns the highest per-link maximum bandwidth of the
// given number of C2C links, zero when unknown.
func (d *DeviceInfo) queryC2CBandwidth(dev SafeDevice, count int) uint64 {
	if count <= 0 {
		return 0
	}
	bandwidthFields := make([]nvml.FieldValue, count)
	for link := range bandwidthFields {
		bandwidthFields[link] = nvml.FieldValue{FieldId: nvml.FI_DEV_C2C_LINK_GET_MAX_BW, ScopeId: uint32(link)}
	}
	if err := dev.GetFieldValues(bandwidthFields); err != nil {
		singleton.logDeviceWarning(d.UUID, "cannot get C2C link bandwidth: %v", err)
		return 0
	}
	bandwidths := make([]uint64, 0, count)
	for _, field := range bandwidthFields {
		if nvml.Return(field.NvmlReturn) != nvml.SUCCESS {
			continue
		}
		if value, err := nvmlFieldValueToInt(field); err == nil && value > 0 {
			bandwidths = append(bandwidths, uint64(value))
		}
	}
	if len(bandwidths) == 0 {
		return 0
	}
	return slices.Max(bandwidths)
}

// newPCISysfs returns the sysfs reader for PCI facts, rooted where the GPU
// checks find the device tree. The host sysfs is often only partly mounted in
// containers, but the PCI device tree isn't namespaced, so the container's own
// /sys is tried next. Replaced in tests.
var newPCISysfs = func() *pci.Sysfs {
	return pci.NewSysfs(sysfsroot.DeviceSysFSRoot(), "/sys")
}

// fillPCIAttributes caches static board, PCI, NUMA and host-link facts. They are
// queried once per device construction, never per metric collection.
// Unsupported or failed queries leave the values unknown.
func (d *DeviceInfo) fillPCIAttributes(dev SafeDevice) {
	if partNumber, err := dev.GetBoardPartNumber(); err == nil {
		d.BoardPartNumber = strings.TrimSpace(partNumber)
	} else if !IsUnsupported(err) {
		singleton.logDeviceWarning(d.UUID, "cannot get board part number: %v", err)
	}
	if bar1, err := dev.GetBAR1MemoryInfo(); err == nil {
		d.BAR1TotalBytes = bar1.Bar1Total
	} else if !IsUnsupported(err) {
		singleton.logDeviceWarning(d.UUID, "cannot get BAR1 memory info: %v", err)
	}
	d.HostLink = d.queryHostLink(dev)

	if d.PCIBusID == "" {
		return
	}
	sysfs := newPCISysfs()
	// Host NUMA locality comes from sysfs only. nvmlDeviceGetNumaNodeId is
	// documented for platforms where GPUs are NUMA nodes, so it can report
	// the GPU's own memory node instead of the host node closest to it.
	if node, ok := sysfs.NUMANode(d.PCIBusID); ok {
		d.NUMANode = &node
	}
	if path, err := sysfs.UpstreamBridges(d.PCIBusID); err == nil {
		d.PCIePath = path
	} else if logLimiter.ShouldLog() {
		log.Debugf("cannot read PCIe path of GPU %s at %s: %v", d.UUID, d.PCIBusID, err)
	}
}
