// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package resources

import (
	"fmt"
	"strings"
	"time"

	"github.com/DataDog/datadog-agent/pkg/gpu/topology/nvswitchproc"
)

// FabricSwitchProvider collects node-visible NVSwitch resources from
// /proc/driver/nvidia-nvswitch and publishes them one resource per Publish call.
type FabricSwitchProvider struct {
	*BaseProvider[FabricSwitch]
	readFn func() ([]nvswitchproc.Switch, error)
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

func (p *FabricSwitchProvider) collect(_ time.Time, hostname string) ([]FabricSwitch, bool, error) {
	switches, err := p.readFn()
	if err != nil {
		return nil, false, fmt.Errorf("NVSwitch /proc enumeration failed: %w", err)
	}
	items := make([]FabricSwitch, 0, len(switches))
	for _, sw := range switches {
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
