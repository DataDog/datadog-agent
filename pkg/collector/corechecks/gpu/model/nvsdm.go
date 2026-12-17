// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package model

// NVSDMSwitchTopologyResponse contains the cached NVSwitch topology discovered
// by system-probe via NVSDM.
type NVSDMSwitchTopologyResponse struct {
	Switches []NVSDMSwitch `json:"switches"`
	Error    string        `json:"error,omitempty"`
}

// NVSDMSwitch describes a single NVSwitch discovered via NVSDM.
type NVSDMSwitch struct {
	GUID            string      `json:"guid"`
	FirmwareVersion string      `json:"firmware_version,omitempty"`
	PCIBusID        string      `json:"pci_bus_id,omitempty"`
	Links           []NVSDMLink `json:"links,omitempty"`
	Error           string      `json:"error,omitempty"`
}

// NVSDMLink describes a single active link on an NVSwitch port.
type NVSDMLink struct {
	Port             uint32 `json:"port"`
	RemoteType       string `json:"remote_type"`
	RemoteDeviceGUID string `json:"remote_device_guid,omitempty"`
	RemotePort       uint32 `json:"remote_port,omitempty"`
}
