// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && nvml

package resources

import (
	"errors"
	"fmt"
	"time"

	"github.com/DataDog/datadog-agent/pkg/gpu/safenvml"
)

// DeviceProvider collects physical GPU device and peering snapshots and
// publishes them one resource per Publish call.
type DeviceProvider struct {
	*BaseProvider[Device]
	deviceCache    safenvml.DeviceCache
	peeringScanner *PeeringScanner
}

// DeviceProviderOption configures a DeviceProvider.
type DeviceProviderOption func(*DeviceProvider)

// WithSwitchLookup configures how DeviceProvider resolves switch PCI BDFs to
// gpu_fabric_switch IDs.
func WithSwitchLookup(lookup SwitchLookup) DeviceProviderOption {
	return func(dp *DeviceProvider) {
		dp.peeringScanner.SetSwitchLookup(lookup)
	}
}

// NewDeviceProvider creates a ResourceProvider for gpu_device resources.
func NewDeviceProvider(deviceCache safenvml.DeviceCache, options Options, opts ...DeviceProviderOption) (*DeviceProvider, error) {
	if deviceCache == nil {
		return nil, errors.New("GPU device cache is nil")
	}
	dp := &DeviceProvider{
		deviceCache: deviceCache,
	}
	bp, err := NewBaseProvider(TypeGPUDevice, options, dp.collect)
	if err != nil {
		return nil, err
	}
	// Peering is static: rescan it once per resource refresh, so a refreshed resource carries a
	// fresh scan without running O(GPUs²) NVML calls on every collection.
	dp.peeringScanner = NewPeeringScanner(bp.options.RefreshInterval)
	dp.BaseProvider = bp
	for _, opt := range opts {
		if opt != nil {
			opt(dp)
		}
	}
	return dp, nil
}

func (p *DeviceProvider) collect(now time.Time, hostname string) ([]Device, bool, error) {
	devices, err := p.deviceCache.AllPhysicalDevices()
	if err != nil {
		return nil, false, fmt.Errorf("GPU resource enumeration failed: %w", err)
	}
	peering := p.peeringScanner.Scan(now, devices)
	return snapshot(hostname, devices, peering), true, nil
}
