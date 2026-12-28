// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package report

import (
	"time"

	devicemetadata "github.com/DataDog/datadog-agent/pkg/networkdevice/metadata"
)

// LastKnownDeviceMetadata holds the identity fields of a device from the last poll that
// returned device values. They are resent while the device is unreachable, so a down device
// keeps its last known identity instead of having it blanked in the inventory.
//
// Status, tags, IP address, subnet and the other fields derived from the check config are
// not kept: they are always reported live.
type LastKnownDeviceMetadata struct {
	// CollectedAt is the Unix time (seconds) of the poll the fields come from.
	CollectedAt    int64  `json:"collected_at"`
	Name           string `json:"name,omitempty"`
	Description    string `json:"description,omitempty"`
	SysObjectID    string `json:"sys_object_id,omitempty"`
	Location       string `json:"location,omitempty"`
	Profile        string `json:"profile,omitempty"`
	ProfileVersion uint64 `json:"profile_version,omitempty"`
	Vendor         string `json:"vendor,omitempty"`
	SerialNumber   string `json:"serial_number,omitempty"`
	Version        string `json:"version,omitempty"`
	ProductName    string `json:"product_name,omitempty"`
	Model          string `json:"model,omitempty"`
	OsName         string `json:"os_name,omitempty"`
	OsVersion      string `json:"os_version,omitempty"`
	OsHostname     string `json:"os_hostname,omitempty"`
	DeviceType     string `json:"device_type,omitempty"`
}

// newLastKnownDeviceMetadata captures the identity fields of freshly collected device metadata.
func newLastKnownDeviceMetadata(device devicemetadata.DeviceMetadata, collectTime time.Time) *LastKnownDeviceMetadata {
	return &LastKnownDeviceMetadata{
		CollectedAt:    collectTime.Unix(),
		Name:           device.Name,
		Description:    device.Description,
		SysObjectID:    device.SysObjectID,
		Location:       device.Location,
		Profile:        device.Profile,
		ProfileVersion: device.ProfileVersion,
		Vendor:         device.Vendor,
		SerialNumber:   device.SerialNumber,
		Version:        device.Version,
		ProductName:    device.ProductName,
		Model:          device.Model,
		OsName:         device.OsName,
		OsVersion:      device.OsVersion,
		OsHostname:     device.OsHostname,
		DeviceType:     device.DeviceType,
	}
}

// SameFields reports whether both hold the same identity fields, ignoring CollectedAt.
func (m *LastKnownDeviceMetadata) SameFields(other *LastKnownDeviceMetadata) bool {
	if m == nil || other == nil {
		return m == other
	}
	a, b := *m, *other
	a.CollectedAt, b.CollectedAt = 0, 0
	return a == b
}

// applyTo fills the identity fields of device metadata built without device values. A
// non-empty last known value wins over the current one: the current values can only come
// from the profile (vendor, profile name) or from defaults (device type `other`), while the
// last known ones were read from the device.
func (m *LastKnownDeviceMetadata) applyTo(device *devicemetadata.DeviceMetadata) {
	device.Name = preferNonEmpty(m.Name, device.Name)
	device.Description = preferNonEmpty(m.Description, device.Description)
	device.SysObjectID = preferNonEmpty(m.SysObjectID, device.SysObjectID)
	device.Location = preferNonEmpty(m.Location, device.Location)
	if m.Profile != "" {
		device.Profile = m.Profile
		device.ProfileVersion = m.ProfileVersion
	}
	device.Vendor = preferNonEmpty(m.Vendor, device.Vendor)
	device.SerialNumber = preferNonEmpty(m.SerialNumber, device.SerialNumber)
	device.Version = preferNonEmpty(m.Version, device.Version)
	device.ProductName = preferNonEmpty(m.ProductName, device.ProductName)
	device.Model = preferNonEmpty(m.Model, device.Model)
	device.OsName = preferNonEmpty(m.OsName, device.OsName)
	device.OsVersion = preferNonEmpty(m.OsVersion, device.OsVersion)
	device.OsHostname = preferNonEmpty(m.OsHostname, device.OsHostname)
	device.DeviceType = preferNonEmpty(m.DeviceType, device.DeviceType)
	device.MetadataCollectedAt = m.CollectedAt
}

func preferNonEmpty(preferred, fallback string) string {
	if preferred != "" {
		return preferred
	}
	return fallback
}
