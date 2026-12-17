// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && nvml

// Package testutil provides a plain Go fake for pkg/gpu/safenvsdm used in unit tests.
package testutil

import (
	"github.com/DataDog/datadog-agent/pkg/gpu/safenvsdm"
)

// MockLib is an in-memory fake implementing safenvsdm.Lib.
type MockLib struct {
	InitErr        error
	FinalizeErr    error
	DiscoverErr    error
	DiscoverFunc   func(srcCA string, srcPort int) error
	Devices        []*MockDevice
	MissingSymbols map[string]bool

	Initialized   bool
	DiscoverCalls []DiscoverCall
}

// DiscoverCall records one call to DiscoverTopology.
type DiscoverCall struct {
	SrcCA   string
	SrcPort int
}

var _ safenvsdm.Lib = (*MockLib)(nil)

// Initialize implements safenvsdm.Lib.
func (m *MockLib) Initialize() error {
	if m.InitErr != nil {
		return m.InitErr
	}
	m.Initialized = true
	return nil
}

// Finalize implements safenvsdm.Lib.
func (m *MockLib) Finalize() error {
	m.Initialized = false
	return m.FinalizeErr
}

// DiscoverTopology implements safenvsdm.Lib.
func (m *MockLib) DiscoverTopology(srcCA string, srcPort int) error {
	m.DiscoverCalls = append(m.DiscoverCalls, DiscoverCall{SrcCA: srcCA, SrcPort: srcPort})
	if !m.Initialized {
		return safenvsdm.ErrNotInitialized
	}
	if srcCA == "" {
		return &safenvsdm.NVSDMError{Op: "nvsdmDiscoverTopology", Code: safenvsdm.ErrorInvalidArg, Msg: "empty srcCA"}
	}
	if m.DiscoverFunc != nil {
		return m.DiscoverFunc(srcCA, srcPort)
	}
	return m.DiscoverErr
}

// GetAllDevices implements safenvsdm.Lib.
func (m *MockLib) GetAllDevices() ([]safenvsdm.Device, error) {
	if !m.Initialized {
		return nil, safenvsdm.ErrNotInitialized
	}
	out := make([]safenvsdm.Device, len(m.Devices))
	for i, d := range m.Devices {
		d.lib = m
		for _, p := range d.Ports {
			p.lib = m
			p.device = d
		}
		out[i] = d
	}
	return out, nil
}

// HasSymbol implements safenvsdm.Lib.
func (m *MockLib) HasSymbol(name string) bool {
	if m.MissingSymbols == nil {
		return true
	}
	return !m.MissingSymbols[name]
}

// MockDevice is an in-memory fake implementing safenvsdm.Device.
type MockDevice struct {
	Type            safenvsdm.DeviceType
	GUID            uint64
	LID             uint16
	DevID           uint16
	VendorID        uint32
	Name            string
	FirmwareVersion safenvsdm.VersionInfo
	FirmwareErr     error
	PCIInfo         safenvsdm.PCIInfo
	PCIErr          error
	Ports           []*MockPort
	PortsErr        error

	lib *MockLib
}

var _ safenvsdm.Device = (*MockDevice)(nil)

func (d *MockDevice) GetType() (safenvsdm.DeviceType, error) { return d.Type, nil }
func (d *MockDevice) GetGUID() (uint64, error)               { return d.GUID, nil }
func (d *MockDevice) GetLID() (uint16, error)                { return d.LID, nil }
func (d *MockDevice) GetDevID() (uint16, error)              { return d.DevID, nil }
func (d *MockDevice) GetVendorID() (uint32, error)           { return d.VendorID, nil }
func (d *MockDevice) GetName() (string, error)               { return d.Name, nil }

func (d *MockDevice) GetFirmwareVersion() (safenvsdm.VersionInfo, error) {
	if d.lib != nil && !d.lib.HasSymbol("nvsdmDeviceGetFirmwareVersion") {
		return safenvsdm.VersionInfo{}, safenvsdm.ErrSymbolNotAvailable
	}
	return d.FirmwareVersion, d.FirmwareErr
}

func (d *MockDevice) GetPCIInfo() (safenvsdm.PCIInfo, error) {
	if d.lib != nil && !d.lib.HasSymbol("nvsdmDeviceGetPCIInfo") {
		return safenvsdm.PCIInfo{}, safenvsdm.ErrSymbolNotAvailable
	}
	return d.PCIInfo, d.PCIErr
}

func (d *MockDevice) GetPorts() ([]safenvsdm.Port, error) {
	if d.PortsErr != nil {
		return nil, d.PortsErr
	}
	out := make([]safenvsdm.Port, len(d.Ports))
	for i, p := range d.Ports {
		p.lib = d.lib
		p.device = d
		out[i] = p
	}
	return out, nil
}

// MockPort is an in-memory fake implementing safenvsdm.Port.
type MockPort struct {
	Num      uint32
	LocalNum uint32
	GUID     uint64
	LID      uint16
	Info     safenvsdm.PortInfo
	InfoErr  error
	Remote   *MockPort

	device *MockDevice
	lib    *MockLib
}

var _ safenvsdm.Port = (*MockPort)(nil)

func (p *MockPort) GetNum() (uint32, error)      { return p.Num, nil }
func (p *MockPort) GetLocalNum() (uint32, error) { return p.LocalNum, nil }
func (p *MockPort) GetGUID() (uint64, error)     { return p.GUID, nil }
func (p *MockPort) GetLID() (uint16, error)      { return p.LID, nil }
func (p *MockPort) GetInfo() (safenvsdm.PortInfo, error) {
	return p.Info, p.InfoErr
}

func (p *MockPort) GetRemote() (safenvsdm.Port, error) {
	if p.Remote == nil {
		return nil, nil
	}
	return p.Remote, nil
}

func (p *MockPort) GetDevice() (safenvsdm.Device, error) {
	return p.device, nil
}

// ConnectPorts wires two MockPorts as each other's remote end.
func ConnectPorts(a, b *MockPort) {
	a.Remote = b
	b.Remote = a
}
