// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && nvml

package safenvsdm

import (
	"os"
	"path/filepath"
	"sync"
	"unsafe"

	"github.com/DataDog/datadog-agent/pkg/config/env"
)

var criticalSymbols = []string{
	"nvsdmInitialize",
	"nvsdmFinalize",
	"nvsdmDiscoverTopology",
	"nvsdmGetAllDevices",
	"nvsdmGetNextDevice",
	"nvsdmDeviceGetType",
	"nvsdmDeviceGetGUID",
	"nvsdmDeviceGetPorts",
	"nvsdmGetNextPort",
	"nvsdmPortGetNum",
	"nvsdmPortGetRemote",
	"nvsdmPortGetDevice",
}

// Option configures NewLib.
type Option func(*libOptions)

type libOptions struct {
	libPath string
}

// WithLibPath overrides the shared library path passed to dlopen.
func WithLibPath(path string) Option {
	return func(o *libOptions) {
		o.libPath = path
	}
}

type safeLib struct {
	mu          sync.Mutex
	handle      *cgoHandle
	symbols     map[string]bool
	initialized bool
}

// NewLib opens libnvsdm via dlopen, checks critical and non-critical symbols,
// and returns a Lib ready for Initialize.
func NewLib(opts ...Option) (Lib, error) {
	var o libOptions
	for _, opt := range opts {
		opt(&o)
	}
	paths := DefaultLibPaths()
	if o.libPath != "" {
		paths = []string{o.libPath}
	}
	handle, syms, err := openCGOLib(paths)
	if err != nil {
		return nil, err
	}
	return &safeLib{
		handle:  handle,
		symbols: syms,
	}, nil
}

// DefaultLibPaths returns the candidate paths searched for libnvsdm,
// including standard system/DOCA paths and NVIDIA GPU Operator driver roots,
// prefixed with HOST_ROOT (or /host when containerized) when applicable.
func DefaultLibPaths() []string {
	paths := []string{"libnvsdm.so.1", "libnvsdm.so"}

	systemPaths := []string{
		"/usr/lib/x86_64-linux-gnu/libnvsdm.so.1",
		"/run/nvidia/driver/usr/lib/x86_64-linux-gnu/libnvsdm.so.1",
		"/usr/lib/aarch64-linux-gnu/libnvsdm.so.1",
		"/run/nvidia/driver/usr/lib/aarch64-linux-gnu/libnvsdm.so.1",
	}

	hostRoot := os.Getenv("HOST_ROOT")
	if hostRoot == "" && env.IsContainerized() {
		hostRoot = "/host"
	}

	if hostRoot == "" {
		return append(paths, systemPaths...)
	}

	for _, p := range systemPaths {
		paths = append(paths, filepath.Join(hostRoot, p))
	}
	return paths
}

func (l *safeLib) HasSymbol(name string) bool {
	return l.symbols[name]
}

func (l *safeLib) Initialize() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.handle == nil || l.handle.funcs == nil {
		return ErrLibraryLoad
	}
	if l.initialized {
		return nil
	}
	if err := l.handle.initialize(); err != nil {
		return err
	}
	l.initialized = true
	return nil
}

func (l *safeLib) Finalize() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.handle == nil || l.handle.funcs == nil {
		return nil
	}
	var err error
	if l.initialized {
		err = l.handle.finalize()
		l.initialized = false
	}
	l.handle.close()
	return err
}

func (l *safeLib) DiscoverTopology(srcCA string, srcPort int) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.initialized {
		return ErrNotInitialized
	}
	// Never call nvsdmDiscoverTopology(NULL, ...): it can hang or take >4s on
	// the wrong CA. Callers must pass a pre-validated CA name.
	if srcCA == "" {
		return &NVSDMError{Op: "nvsdmDiscoverTopology", Code: ErrorInvalidArg, Msg: "empty srcCA"}
	}
	return l.handle.discoverTopology(srcCA, srcPort)
}

func (l *safeLib) GetAllDevices() ([]Device, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.initialized {
		return nil, ErrNotInitialized
	}
	ptrs, err := l.handle.getAllDevices()
	if err != nil {
		return nil, err
	}
	devices := make([]Device, 0, len(ptrs))
	for _, ptr := range ptrs {
		devices = append(devices, &safeDevice{lib: l, handle: ptr})
	}
	return devices, nil
}

type safeDevice struct {
	lib    *safeLib
	handle unsafe.Pointer
}

func (d *safeDevice) GetType() (DeviceType, error) {
	return d.lib.handle.devGetType(d.handle)
}

func (d *safeDevice) GetGUID() (uint64, error) {
	return d.lib.handle.devGetGUID(d.handle)
}

func (d *safeDevice) GetLID() (uint16, error) {
	if !d.lib.HasSymbol("nvsdmDeviceGetLID") {
		return 0, ErrSymbolNotAvailable
	}
	return d.lib.handle.devGetLID(d.handle)
}

func (d *safeDevice) GetDevID() (uint16, error) {
	if !d.lib.HasSymbol("nvsdmDeviceGetDevID") {
		return 0, ErrSymbolNotAvailable
	}
	return d.lib.handle.devGetDevID(d.handle)
}

func (d *safeDevice) GetVendorID() (uint32, error) {
	if !d.lib.HasSymbol("nvsdmDeviceGetVendorID") {
		return 0, ErrSymbolNotAvailable
	}
	return d.lib.handle.devGetVendorID(d.handle)
}

func (d *safeDevice) GetName() (string, error) {
	if !d.lib.HasSymbol("nvsdmDeviceGetName") {
		return "", ErrSymbolNotAvailable
	}
	return d.lib.handle.devGetName(d.handle)
}

func (d *safeDevice) GetFirmwareVersion() (VersionInfo, error) {
	if !d.lib.HasSymbol("nvsdmDeviceGetFirmwareVersion") {
		return VersionInfo{}, ErrSymbolNotAvailable
	}
	return d.lib.handle.devGetFirmwareVersion(d.handle)
}

func (d *safeDevice) GetPCIInfo() (PCIInfo, error) {
	if !d.lib.HasSymbol("nvsdmDeviceGetPCIInfo") {
		return PCIInfo{}, ErrSymbolNotAvailable
	}
	return d.lib.handle.devGetPCIInfo(d.handle)
}

func (d *safeDevice) GetPorts() ([]Port, error) {
	ptrs, err := d.lib.handle.devGetPorts(d.handle)
	if err != nil {
		return nil, err
	}
	ports := make([]Port, 0, len(ptrs))
	for _, ptr := range ptrs {
		ports = append(ports, &safePort{lib: d.lib, handle: ptr})
	}
	return ports, nil
}

type safePort struct {
	lib    *safeLib
	handle unsafe.Pointer
}

func (p *safePort) GetNum() (uint32, error) {
	return p.lib.handle.portGetNum(p.handle)
}

func (p *safePort) GetLocalNum() (uint32, error) {
	if !p.lib.HasSymbol("nvsdmPortGetLocalNum") {
		return 0, ErrSymbolNotAvailable
	}
	return p.lib.handle.portGetLocalNum(p.handle)
}

func (p *safePort) GetGUID() (uint64, error) {
	if !p.lib.HasSymbol("nvsdmPortGetGUID") {
		return 0, ErrSymbolNotAvailable
	}
	return p.lib.handle.portGetGUID(p.handle)
}

func (p *safePort) GetLID() (uint16, error) {
	if !p.lib.HasSymbol("nvsdmPortGetLID") {
		return 0, ErrSymbolNotAvailable
	}
	return p.lib.handle.portGetLID(p.handle)
}

func (p *safePort) GetInfo() (PortInfo, error) {
	if !p.lib.HasSymbol("nvsdmPortGetInfo") {
		return PortInfo{}, ErrSymbolNotAvailable
	}
	return p.lib.handle.portGetInfo(p.handle)
}

func (p *safePort) GetRemote() (Port, error) {
	remote, err := p.lib.handle.portGetRemote(p.handle)
	if err != nil || remote == nil {
		return nil, err
	}
	return &safePort{lib: p.lib, handle: remote}, nil
}

func (p *safePort) GetDevice() (Device, error) {
	dev, err := p.lib.handle.portGetDevice(p.handle)
	if err != nil {
		return nil, err
	}
	return &safeDevice{lib: p.lib, handle: dev}, nil
}
