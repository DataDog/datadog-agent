// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package report

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/aggregator/mocksender"
	"github.com/DataDog/datadog-agent/pkg/networkdevice/metadata"
	"github.com/DataDog/datadog-agent/pkg/networkdevice/profile/profiledefinition"

	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/snmp/internal/checkconfig"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/snmp/internal/valuestore"
)

func reportLastKnownTestMetadata(t *testing.T, store *valuestore.ResultValueStore, deviceStatus metadata.DeviceStatus, lastKnown *LastKnownDeviceMetadata) (metadata.DeviceMetadata, *LastKnownDeviceMetadata) {
	t.Helper()
	setupHostname(t)
	sender := mocksender.NewMockSender(t, "testID")
	sender.On("EventPlatformEvent", mock.Anything, mock.Anything).Return()
	sender.On("Gauge", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
	ms := &MetricSender{sender: sender}

	config := &checkconfig.CheckConfig{
		IPAddress:    "1.2.3.4",
		DeviceID:     "default:1.2.3.4",
		DeviceIDTags: []string{"device_namespace:default", "snmp_device:1.2.3.4"},
		Namespace:    "default",
	}
	profile := profiledefinition.ProfileDefinition{
		Name:    "my-profile",
		Version: 3,
		Device:  profiledefinition.DeviceMeta{Vendor: "profile-vendor"},
		Metadata: profiledefinition.MetadataConfig{
			"device": {
				Fields: map[string]profiledefinition.MetadataField{
					"name":   {Symbol: profiledefinition.SymbolConfig{OID: "1.3.6.1.2.1.1.5.0", Name: "sysName"}},
					"vendor": {Symbol: profiledefinition.SymbolConfig{OID: "1.9.9", Name: "vendor"}},
					"type":   {Value: "router"},
				},
			},
		},
	}

	collected := ms.ReportNetworkDeviceMetadata(config, profile, store, []string{"tag1"}, nil, time.Unix(1_700_000_100, 0),
		deviceStatus, 0, nil, lastKnown)

	var device metadata.DeviceMetadata
	for _, call := range sender.Mock.Calls {
		if call.Method != "EventPlatformEvent" {
			continue
		}
		var payload metadata.NetworkDevicesMetadata
		require.NoError(t, json.Unmarshal(call.Arguments.Get(0).([]byte), &payload))
		require.Len(t, payload.Devices, 1)
		device = payload.Devices[0]
	}
	return device, collected
}

var testLastKnown = &LastKnownDeviceMetadata{
	CollectedAt:    1_700_000_000,
	Name:           "known-name",
	Description:    "known-desc",
	SysObjectID:    "1.3.6.1.4.1.9",
	Location:       "paris",
	Profile:        "known-profile",
	ProfileVersion: 7,
	Vendor:         "known-vendor",
	SerialNumber:   "SN1",
	Version:        "1.0",
	ProductName:    "product",
	Model:          "model",
	OsName:         "os",
	OsVersion:      "2.0",
	OsHostname:     "host",
	DeviceType:     "router",
}

func TestReportNetworkDeviceMetadata_UsesLastKnownWithoutDeviceValues(t *testing.T) {
	device, collected := reportLastKnownTestMetadata(t, nil, metadata.DeviceStatusUnreachable, testLastKnown)

	assert.Nil(t, collected, "nothing was collected from the device")
	assert.Equal(t, metadata.DeviceMetadata{
		ID:                  "default:1.2.3.4",
		IDTags:              []string{"device_namespace:default", "snmp_device:1.2.3.4"},
		Tags:                []string{"tag1"},
		IPAddress:           "1.2.3.4",
		Status:              metadata.DeviceStatusUnreachable,
		Name:                "known-name",
		Description:         "known-desc",
		SysObjectID:         "1.3.6.1.4.1.9",
		Location:            "paris",
		Profile:             "known-profile",
		ProfileVersion:      7,
		Vendor:              "known-vendor",
		SerialNumber:        "SN1",
		Version:             "1.0",
		ProductName:         "product",
		Model:               "model",
		OsName:              "os",
		OsVersion:           "2.0",
		OsHostname:          "host",
		Integration:         "snmp",
		DeviceType:          "router",
		AgentHostname:       "my-hostname",
		MetadataCollectedAt: 1_700_000_000,
	}, device)
}

func TestReportNetworkDeviceMetadata_KeepsCurrentValuesMissingFromLastKnown(t *testing.T) {
	device, _ := reportLastKnownTestMetadata(t, nil, metadata.DeviceStatusUnreachable, &LastKnownDeviceMetadata{
		CollectedAt: 1_700_000_000,
		Name:        "known-name",
	})

	assert.Equal(t, "known-name", device.Name)
	assert.Equal(t, "my-profile", device.Profile, "profile from the profile cache")
	assert.Equal(t, uint64(3), device.ProfileVersion)
	assert.Equal(t, "profile-vendor", device.Vendor, "vendor from the profile")
	assert.Equal(t, "other", device.DeviceType)
	assert.Equal(t, int64(1_700_000_000), device.MetadataCollectedAt)
}

func TestReportNetworkDeviceMetadata_WithoutLastKnown(t *testing.T) {
	device, collected := reportLastKnownTestMetadata(t, nil, metadata.DeviceStatusUnreachable, nil)

	assert.Nil(t, collected)
	assert.Empty(t, device.Name)
	assert.Equal(t, "other", device.DeviceType)
	assert.Zero(t, device.MetadataCollectedAt)
}

func TestReportNetworkDeviceMetadata_CollectsFreshDeviceValues(t *testing.T) {
	store := &valuestore.ResultValueStore{
		ScalarValues: valuestore.ScalarResultValuesType{
			"1.3.6.1.2.1.1.5.0": {Value: "fresh-name"},
		},
	}
	device, collected := reportLastKnownTestMetadata(t, store, metadata.DeviceStatusReachable, testLastKnown)

	assert.Equal(t, "fresh-name", device.Name)
	assert.Empty(t, device.Location, "last known values don't fill a fresh poll")
	assert.Equal(t, "profile-vendor", device.Vendor)
	assert.Equal(t, "router", device.DeviceType)
	assert.Zero(t, device.MetadataCollectedAt)

	assert.Equal(t, &LastKnownDeviceMetadata{
		CollectedAt:    1_700_000_100,
		Name:           "fresh-name",
		Profile:        "my-profile",
		ProfileVersion: 3,
		Vendor:         "profile-vendor",
		DeviceType:     "router",
	}, collected)
}

func TestReportNetworkDeviceMetadata_ColumnOnlyStoreIsNotFresh(t *testing.T) {
	// Only scalar values carry the device identity: a store with table values alone (or none)
	// means the device fields could not be read.
	store := &valuestore.ResultValueStore{ColumnValues: valuestore.ColumnResultValuesType{}}
	device, collected := reportLastKnownTestMetadata(t, store, metadata.DeviceStatusUnreachable, testLastKnown)

	assert.Nil(t, collected)
	assert.Equal(t, "known-name", device.Name)
	assert.Equal(t, "router", device.DeviceType)
}

func TestLastKnownDeviceMetadata_SameFields(t *testing.T) {
	a := *testLastKnown
	b := *testLastKnown
	b.CollectedAt++
	assert.True(t, a.SameFields(&b), "the collection time is ignored")

	b.Name = "other"
	assert.False(t, a.SameFields(&b))

	assert.False(t, a.SameFields(nil))
	var none *LastKnownDeviceMetadata
	assert.True(t, none.SameFields(nil))
}
