// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package resources

import (
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/DataDog/datadog-agent/pkg/gpu/topology/nvswitchproc"
)

// FabricSwitchProvider collects node-visible NVSwitch resources from
// /proc/driver/nvidia-nvswitch and publishes them one resource per Publish call.
// Successful reads are cached for RefreshInterval/2 (failed reads retry
// immediately) so DeviceProvider can share the same switch snapshot without
// duplicate /proc scans.
type FabricSwitchProvider struct {
	*BaseProvider[FabricSwitch]
	readFn     func() ([]nvswitchproc.Switch, error)
	hasScanned bool
	lastScan   time.Time
	switches   []nvswitchproc.Switch
	byBDF      map[string]string
	lastErr    error
}

// NewFabricSwitchProvider creates a ResourceProvider for gpu_fabric_switch resources.
func NewFabricSwitchProvider(options Options) (*FabricSwitchProvider, error) {
	return newFabricSwitchProviderWithReader(options, nvswitchproc.Read)
}

func newFabricSwitchProviderWithReader(options Options, readFn func() ([]nvswitchproc.Switch, error)) (*FabricSwitchProvider, error) {
	sp := &FabricSwitchProvider{readFn: readFn}
	bp, err := NewBaseProvider(TypeFabricSwitch, options, sp.collect)
	if err != nil {
		return nil, err
	}
	sp.BaseProvider = bp
	return sp, nil
}

func (p *FabricSwitchProvider) scan(now time.Time) {
	if p.hasScanned && p.lastErr == nil && now.Sub(p.lastScan) < p.options.RefreshInterval/2 {
		return
	}
	switches, err := p.readFn()
	if err != nil {
		p.hasScanned = false
		p.switches = nil
		p.byBDF = nil
		p.lastErr = fmt.Errorf("NVSwitch /proc enumeration failed: %w", err)
		return
	}
	byBDF := make(map[string]string, len(switches))
	for _, sw := range switches {
		if sw.PCIBusID != "" && sw.UUID != "" {
			byBDF[strings.ToLower(sw.PCIBusID)] = strings.ToLower(sw.UUID)
		}
	}
	p.hasScanned = true
	p.lastScan = now
	p.switches = switches
	p.byBDF = byBDF
	p.lastErr = nil
}

// SwitchesByBDF returns the cached lowercased PCI BDF -> switch ID map,
// refreshing successful /proc reads at most once per RefreshInterval/2 and
// retrying failed reads immediately.
func (p *FabricSwitchProvider) SwitchesByBDF(now time.Time) (map[string]string, error) {
	p.scan(now)
	if p.lastErr != nil {
		return nil, p.lastErr
	}
	return maps.Clone(p.byBDF), nil
}

func (p *FabricSwitchProvider) collect(now time.Time, hostname string) ([]FabricSwitch, bool, error) {
	p.scan(now)
	if p.lastErr != nil {
		return nil, false, p.lastErr
	}
	items := make([]FabricSwitch, 0, len(p.switches))
	for _, sw := range p.switches {
		items = append(items, FabricSwitch{
			ID:              strings.ToLower(sw.UUID),
			IdentityKind:    "nvswitch_uuid",
			Hostname:        hostname,
			FirmwareVersion: sw.BIOSVersion,
			PhysicalID:      sw.PhysicalID,
			PCIBusID:        sw.PCIBusID,
		})
	}
	return items, true, nil
}
