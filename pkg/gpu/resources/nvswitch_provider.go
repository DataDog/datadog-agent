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

// NVSwitchProvider collects node-visible NVSwitch resources from
// /proc/driver/nvidia-nvswitch and publishes them one resource per Publish call.
type NVSwitchProvider struct {
	*BaseProvider[NVSwitch]
	readFn func() ([]nvswitchproc.Switch, error)
}

// NewNVSwitchProvider creates a ResourceProvider for gpu_nvswitch resources.
func NewNVSwitchProvider(options Options) (*NVSwitchProvider, error) {
	return newNVSwitchProviderWithReader(options, nvswitchproc.Read)
}

func newNVSwitchProviderWithReader(options Options, readFn func() ([]nvswitchproc.Switch, error)) (*NVSwitchProvider, error) {
	sp := &NVSwitchProvider{readFn: readFn}
	bp, err := NewBaseProvider(TypeNVSwitch, options, sp.collect)
	if err != nil {
		return nil, err
	}
	sp.BaseProvider = bp
	return sp, nil
}

func (p *NVSwitchProvider) collect(_ time.Time, hostname string) ([]NVSwitch, bool, error) {
	switches, err := p.readFn()
	if err != nil {
		return nil, false, fmt.Errorf("NVSwitch /proc enumeration failed: %w", err)
	}
	items := make([]NVSwitch, 0, len(switches))
	for _, sw := range switches {
		items = append(items, NVSwitch{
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
