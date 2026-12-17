// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && nvml

// Package safenvsdm provides a safe wrapper around NVIDIA's NVSDM library
// (libnvsdm), checking symbol availability at load time so missing symbols
// degrade gracefully instead of panicking system-probe.
package safenvsdm

// ManagementPortNumber is the special port number NVSDM assigns to a switch's
// management port (NVSDM_MANAGEMENT_PORT_NUMBER).
const ManagementPortNumber uint32 = 0xFFFFFFFF

// DeviceType identifies the NVSDM device type (enum nvsdmDevType).
type DeviceType uint32

const (
	// DevTypeCA is a channel adapter device.
	DevTypeCA DeviceType = 1
	// DevTypeSwitch is an NVSwitch device.
	DevTypeSwitch DeviceType = 2
	// DevTypeRouter is a router device.
	DevTypeRouter DeviceType = 3
	// DevTypeRNIC is an RNIC device.
	DevTypeRNIC DeviceType = 4
	// DevTypeGPU is a GPU device.
	DevTypeGPU DeviceType = 5
	// DevTypeNone indicates an unknown or unset device type.
	DevTypeNone DeviceType = 0xFFFFFFFF
)

// String returns a human-readable name for the device type.
func (d DeviceType) String() string {
	switch d {
	case DevTypeCA:
		return "ca"
	case DevTypeSwitch:
		return "switch"
	case DevTypeRouter:
		return "router"
	case DevTypeRNIC:
		return "rnic"
	case DevTypeGPU:
		return "gpu"
	default:
		return "unknown"
	}
}

// PortState represents the logical state of an NVSDM port (nvsdmPortState_t).
type PortState int32

const (
	// PortStateNoChange indicates no state change.
	PortStateNoChange PortState = 0
	// PortStateDown indicates the port is down.
	PortStateDown PortState = 1
	// PortStateInitialize indicates the port is initializing.
	PortStateInitialize PortState = 2
	// PortStateArmed indicates the port is armed.
	PortStateArmed PortState = 3
	// PortStateActive indicates the port is active.
	PortStateActive PortState = 4
	// PortStateNone indicates an unknown state.
	PortStateNone PortState = 0xFF
)

// VersionInfo holds firmware version numbers (nvsdmVersionInfo_t).
type VersionInfo struct {
	Major uint32
	Minor uint32
	Patch uint32
}

// PCIInfo holds PCI bus/device/function coordinates (nvsdmPCIInfo_t).
type PCIInfo struct {
	Domain uint16
	Bus    uint16
	Dev    uint16
	Func   uint16
}

// PortInfo holds link state, speed, and width information (nvsdmPortInfo_t).
type PortInfo struct {
	PortState          PortState
	PortPhysState      PortState
	LinkWidthActive    uint32
	LinkWidthEnabled   uint32
	LinkWidthSupported uint32
	LinkSpeedSupported uint32
	LinkSpeedActive    uint32
	LinkSpeedEnabled   uint32
	LinkSpeedExtActive uint32
	FDR10              uint32
}

// Lib is the safe interface to libnvsdm.
type Lib interface {
	Initialize() error
	Finalize() error
	DiscoverTopology(srcCA string, srcPort int) error
	GetAllDevices() ([]Device, error)
	HasSymbol(name string) bool
}

// Device represents an NVSDM device (switch, GPU, CA, etc.).
type Device interface {
	GetType() (DeviceType, error)
	GetGUID() (uint64, error)
	GetLID() (uint16, error)
	GetDevID() (uint16, error)
	GetVendorID() (uint32, error)
	GetName() (string, error)
	GetFirmwareVersion() (VersionInfo, error)
	GetPCIInfo() (PCIInfo, error)
	GetPorts() ([]Port, error)
}

// Port represents a port on an NVSDM device.
type Port interface {
	GetNum() (uint32, error)
	GetLocalNum() (uint32, error)
	GetGUID() (uint64, error)
	GetLID() (uint16, error)
	GetInfo() (PortInfo, error)
	GetRemote() (Port, error)
	GetDevice() (Device, error)
}
