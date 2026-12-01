// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux

// Package platformtest defines the recorded-platform bundle format, synthetic
// platform builders, and replay harness for GPU interconnect topology testing.
package platformtest

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ReturnValue pairs a raw NVML value with the exact nvml.Return code.
type ReturnValue[T any] struct {
	Value  T   `json:"value"`
	Return int `json:"return"`
}

// RawPciInfo captures nvml.PciInfo fields verbatim without formatting.
type RawPciInfo struct {
	BusIDLegacy    [16]int8 `json:"bus_id_legacy"`
	Domain         uint32   `json:"domain"`
	Bus            uint32   `json:"bus"`
	Device         uint32   `json:"device"`
	PciDeviceID    uint32   `json:"pci_device_id"`
	PciSubSystemID uint32   `json:"pci_sub_system_id"`
	BusID          [32]int8 `json:"bus_id"`
}

// MakePciInfo builds a RawPciInfo from domain, bus, device, and function numbers.
func MakePciInfo(domain, bus, device, function uint32) RawPciInfo {
	var p RawPciInfo
	p.Domain = domain
	p.Bus = bus
	p.Device = device
	busID := fmt.Sprintf("%08x:%02x:%02x.%x", domain, bus, device, function)
	for i := 0; i < len(busID) && i < len(p.BusID); i++ {
		p.BusID[i] = int8(busID[i])
	}
	legacy := fmt.Sprintf("%04x:%02x:%02x.%x", domain&0xffff, bus, device, function)
	for i := 0; i < len(legacy) && i < len(p.BusIDLegacy); i++ {
		p.BusIDLegacy[i] = int8(legacy[i])
	}
	return p
}

// MakeSentinelPciInfo returns the NVLink-5 unset/sentinel remote PCI info (FFFFFFFF:FF:FF.0).
func MakeSentinelPciInfo() RawPciInfo {
	return MakePciInfo(0xFFFFFFFF, 0xFF, 0xFF, 0)
}

// EncodeUint64LE encodes a uint64 into an 8-byte little-endian NVML FieldValue payload.
func EncodeUint64LE(v uint64) [8]byte {
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], v)
	return b
}

// RawComputeCapability records major/minor CUDA compute capability.
type RawComputeCapability struct {
	Major int `json:"major"`
	Minor int `json:"minor"`
}

// RawMigMode records current and pending MIG mode.
type RawMigMode struct {
	Current int `json:"current"`
	Pending int `json:"pending"`
}

// RawPlatformInfo records nvml.PlatformInfo fields verbatim.
type RawPlatformInfo struct {
	Version             uint32    `json:"version"`
	IbGUID              [16]uint8 `json:"ib_guid"`
	ChassisSerialNumber [16]uint8 `json:"chassis_serial_number"`
	SlotNumber          uint8     `json:"slot_number"`
	TrayIndex           uint8     `json:"tray_index"`
	HostID              uint8     `json:"host_id"`
	PeerType            uint8     `json:"peer_type"`
	ModuleID            uint8     `json:"module_id"`
}

// RawGpuFabricInfo records nvml.GpuFabricInfo_v3 fields verbatim.
type RawGpuFabricInfo struct {
	ClusterUUID   [16]uint8 `json:"cluster_uuid"`
	Status        uint32    `json:"status"`
	CliqueID      uint32    `json:"clique_id"`
	State         uint8     `json:"state"`
	HealthMask    uint32    `json:"health_mask"`
	HealthSummary uint8     `json:"health_summary"`
}

// RawFieldValue records a single NVML field query result.
type RawFieldValue struct {
	FieldID    uint32  `json:"field_id"`
	ScopeID    uint32  `json:"scope_id,omitempty"`
	ValueType  uint32  `json:"value_type"`
	NvmlReturn uint32  `json:"nvml_return"`
	Value      [8]byte `json:"value"`
}

// RawNVLinkPort records all per-link NVML query results and return codes.
type RawNVLinkPort struct {
	Link             int                     `json:"link"`
	State            ReturnValue[int]        `json:"state"`
	Version          ReturnValue[uint32]     `json:"version"`
	RemoteDeviceType ReturnValue[int]        `json:"remote_device_type"`
	RemotePCI        ReturnValue[RawPciInfo] `json:"remote_pci"`
}

// RawP2PPeer records pairwise P2P capabilities towards a peer device index.
type RawP2PPeer struct {
	PeerIndex int                      `json:"peer_index"`
	Caps      map[int]ReturnValue[int] `json:"caps"`
}

// RawMIGDevice records basic identity of a MIG child device.
type RawMIGDevice struct {
	Index int                 `json:"index"`
	UUID  ReturnValue[string] `json:"uuid"`
	Name  ReturnValue[string] `json:"name"`
}

// NVMLDeviceBundle records all raw NVML facts for one physical GPU.
type NVMLDeviceBundle struct {
	Index              int                               `json:"index"`
	HandleReturn       int                               `json:"handle_return"`
	UUID               ReturnValue[string]               `json:"uuid"`
	Name               ReturnValue[string]               `json:"name"`
	Architecture       ReturnValue[uint32]               `json:"architecture"`
	ComputeCapability  ReturnValue[RawComputeCapability] `json:"compute_capability"`
	PciInfo            ReturnValue[RawPciInfo]           `json:"pci_info"`
	VirtualizationMode ReturnValue[int]                  `json:"virtualization_mode"`
	MigMode            ReturnValue[RawMigMode]           `json:"mig_mode"`
	ModuleID           ReturnValue[int]                  `json:"module_id"`
	NumaNodeID         ReturnValue[int]                  `json:"numa_node_id"`
	PlatformInfo       ReturnValue[RawPlatformInfo]      `json:"platform_info"`
	GpuFabricInfoV3    ReturnValue[RawGpuFabricInfo]     `json:"gpu_fabric_info_v3"`
	FieldValues        []RawFieldValue                   `json:"field_values,omitempty"`
	ScopedFieldValues  []RawFieldValue                   `json:"scoped_field_values,omitempty"`
	NVLinks            []RawNVLinkPort                   `json:"nvlinks,omitempty"`
	P2P                []RawP2PPeer                      `json:"p2p,omitempty"`
	MIGDevices         []RawMIGDevice                    `json:"mig_devices,omitempty"`
}

// NVMLBundle is the top-level raw NVML recording.
type NVMLBundle struct {
	InitReturn    int                 `json:"init_return"`
	DriverVersion ReturnValue[string] `json:"driver_version"`
	NVMLVersion   ReturnValue[string] `json:"nvml_version"`
	DeviceCount   ReturnValue[int]    `json:"device_count"`
	Devices       []NVMLDeviceBundle  `json:"devices,omitempty"`
}

// SysfsBundle records sysfs symlink targets and file contents.
type SysfsBundle struct {
	PCISymlinks map[string]string            `json:"pci_symlinks,omitempty"`
	PCIFiles    map[string]map[string]string `json:"pci_files,omitempty"`
	NodeOnline  string                       `json:"node_online,omitempty"`
	IBSymlinks  map[string]string            `json:"ib_symlinks,omitempty"`
	IBFiles     map[string]string            `json:"ib_files,omitempty"`
}

// ProcBundle records /proc trees relevant to GPU/NVSwitch topology.
type ProcBundle struct {
	Files map[string]string `json:"files,omitempty"`
}

// SkippedPath records a path or command that was skipped during capture.
type SkippedPath struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// Manifest describes the captured or synthetic platform provenance.
type Manifest struct {
	SchemaVersion        int           `json:"schema_version"`
	Platform             string        `json:"platform,omitempty"`
	GitSHA               string        `json:"git_sha,omitempty"`
	CapturedAt           string        `json:"captured_at,omitempty"`
	Arch                 string        `json:"arch,omitempty"`
	OS                   string        `json:"os,omitempty"`
	DriverVersion        string        `json:"driver_version,omitempty"`
	NVMLVersion          string        `json:"nvml_version,omitempty"`
	FabricManagerVersion string        `json:"fabric_manager_version,omitempty"`
	OFEDVersion          string        `json:"ofed_version,omitempty"`
	SkippedPaths         []SkippedPath `json:"skipped_paths,omitempty"`
}

// Bundle represents a complete recorded or synthetic GPU platform.
type Bundle struct {
	Name     string      `json:"name,omitempty"`
	Manifest Manifest    `json:"manifest"`
	NVML     NVMLBundle  `json:"nvml"`
	Sysfs    SysfsBundle `json:"sysfs"`
	Proc     ProcBundle  `json:"proc"`
}

// LoadBundle imports a local capture directory written by gputopocapture and validates it.
func LoadBundle(dir string) (*Bundle, error) {
	b := &Bundle{
		Name: filepath.Base(dir),
	}
	if err := readJSONFile(filepath.Join(dir, "manifest.json"), &b.Manifest); err != nil {
		return nil, fmt.Errorf("read manifest.json: %w", err)
	}
	if err := readJSONFile(filepath.Join(dir, "raw", "nvml.json"), &b.NVML); err != nil {
		return nil, fmt.Errorf("read raw/nvml.json: %w", err)
	}
	if err := readJSONFile(filepath.Join(dir, "raw", "sysfs.json"), &b.Sysfs); err != nil {
		return nil, fmt.Errorf("read raw/sysfs.json: %w", err)
	}
	if err := readJSONFile(filepath.Join(dir, "raw", "proc.json"), &b.Proc); err != nil {
		return nil, fmt.Errorf("read raw/proc.json: %w", err)
	}
	if err := b.Validate(); err != nil {
		return nil, fmt.Errorf("validate bundle %q: %w", dir, err)
	}
	return b, nil
}

func readJSONFile(path string, dst any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, dst)
}

// Validate checks internal consistency of a platform bundle.
func (b *Bundle) Validate() error {
	if b == nil {
		return errors.New("bundle is nil")
	}
	if b.Manifest.SchemaVersion < 1 {
		return fmt.Errorf("unsupported schema_version %d", b.Manifest.SchemaVersion)
	}
	if b.NVML.InitReturn == 0 && b.NVML.DeviceCount.Return == 0 {
		if len(b.NVML.Devices) != b.NVML.DeviceCount.Value {
			return fmt.Errorf("device_count is %d but %d devices recorded", b.NVML.DeviceCount.Value, len(b.NVML.Devices))
		}
	}
	seenUUIDs := make(map[string]struct{}, len(b.NVML.Devices))
	for i, dev := range b.NVML.Devices {
		if dev.Index != i {
			return fmt.Errorf("device %d has index %d", i, dev.Index)
		}
		if dev.HandleReturn == 0 && dev.UUID.Return == 0 {
			if dev.UUID.Value == "" {
				return fmt.Errorf("device %d has empty UUID", i)
			}
			u := strings.ToLower(dev.UUID.Value)
			if _, dup := seenUUIDs[u]; dup {
				return fmt.Errorf("duplicate GPU UUID %q", dev.UUID.Value)
			}
			seenUUIDs[u] = struct{}{}
		}
		for _, peer := range dev.P2P {
			if peer.PeerIndex < 0 || peer.PeerIndex >= len(b.NVML.Devices) {
				return fmt.Errorf("device %d has out-of-range P2P peer index %d", i, peer.PeerIndex)
			}
		}
	}
	for bdf, target := range b.Sysfs.PCISymlinks {
		if bdf == "" || target == "" {
			return fmt.Errorf("empty PCI symlink entry (%q -> %q)", bdf, target)
		}
		if strings.Contains(target, "..") && !strings.Contains(target, "devices/") {
			return fmt.Errorf("unexpected PCI symlink target %q for %s", target, bdf)
		}
	}
	return nil
}
