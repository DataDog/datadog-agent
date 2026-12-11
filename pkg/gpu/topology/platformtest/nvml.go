// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && nvml

package platformtest

import (
	"fmt"
	"strings"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
)

// PCIInfo builds the nvml.PciInfo NVML answers for a device at
// domain:bus:device.0, with the given packed device and subsystem IDs.
func PCIInfo(domain uint32, bus, device uint32, deviceID, subsystemID uint32) nvml.PciInfo {
	info := nvml.PciInfo{
		Domain:         domain,
		Bus:            bus,
		Device:         device,
		PciDeviceId:    deviceID,
		PciSubSystemId: subsystemID,
	}
	setCString(info.BusId[:], fmt.Sprintf("%08X:%02X:%02X.0", domain, bus, device))
	setCString(info.BusIdLegacy[:], fmt.Sprintf("%04X:%02X:%02X.0", domain&0xffff, bus, device))
	return info
}

// ParseBusID builds the nvml.PciInfo for a bus ID such as "0000:1a:00.0" or
// NVML's "00000000:1A:00.0". NVML's PciInfo has no function number, so the
// function must be 0.
func ParseBusID(busID string, deviceID, subsystemID uint32) (nvml.PciInfo, error) {
	var domain, bus, device, function uint32
	if _, err := fmt.Sscanf(strings.ToLower(busID), "%x:%x:%x.%x", &domain, &bus, &device, &function); err != nil {
		return nvml.PciInfo{}, fmt.Errorf("bus ID %q: %w", busID, err)
	}
	if function != 0 {
		return nvml.PciInfo{}, fmt.Errorf("bus ID %q: NVML devices are function 0", busID)
	}
	return PCIInfo(domain, bus, device, deviceID, subsystemID), nil
}

// MustParseBusID is ParseBusID for literals in builders.
func MustParseBusID(busID string) nvml.PciInfo {
	info, err := ParseBusID(busID, 0, 0)
	if err != nil {
		panic(err)
	}
	return info
}

// BusID formats a PciInfo the way the readers normalize it, e.g. 0000:1a:00.0.
func BusID(info nvml.PciInfo) string {
	return strings.ToLower(fmt.Sprintf("%04x:%02x:%02x.0", info.Domain, info.Bus, info.Device))
}

// PlaceholderPCI is what NVLink 5 platforms (HGX B200, GB200) answer, with
// SUCCESS, for the remote end of a link to an NVSwitch.
var PlaceholderPCI = PCIInfo(0xffffffff, 0xff, 0xff, 0, 0)

func setCString(dst []int8, s string) {
	for i := range dst {
		dst[i] = 0
	}
	for i := 0; i < len(s) && i < len(dst)-1; i++ {
		dst[i] = int8(s[i])
	}
}
