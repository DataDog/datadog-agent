// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDefaultOpenConfigMetadata(t *testing.T) {
	metadata := DefaultOpenConfigMetadata()
	assert.Equal(t, "/openconfig/components/component/state/type", metadata.Device.ComponentType)
	assert.Equal(t, "/openconfig/system/state/hostname", metadata.Device.Hostname)
	assert.Equal(t, "/openconfig/components/component/state/hardware-version", metadata.Device.HardwareVersion)
	assert.Equal(t, "/openconfig/interfaces/interface/state/ifindex", metadata.Interface.IfIndex)
	assert.Equal(t, map[string]string{"interface": "name"}, metadata.Interface.Keys)
}

func TestMetadataConfigResolvedUsesDefaults(t *testing.T) {
	metadata := MetadataConfig{}.Resolved()
	assert.Equal(t, DefaultOpenConfigMetadata(), metadata)
}

func TestMetadataConfigSubscriptionPaths(t *testing.T) {
	paths := DefaultOpenConfigMetadata().SubscriptionPaths()
	require.NotEmpty(t, paths)

	seen := make(map[string]PathSubscriptionConfig)
	for _, path := range paths {
		seen[path.Path] = path
	}

	assert.Contains(t, seen, "/openconfig/system/state/hostname")
	assert.Equal(t, map[string]string{"component": "name"}, seen["/openconfig/components/component/state/type"].Tags)
	assert.Equal(t, map[string]string(nil), seen["/openconfig/system/state/hostname"].Tags)
	assert.Equal(t, map[string]string{"component": "name"}, seen["/openconfig/components/component/state/mfg-name"].Tags)
	assert.Equal(t, map[string]string{"interface": "name"}, seen["/openconfig/interfaces/interface/state/ifindex"].Tags)
	ipPath := "/openconfig/interfaces/interface/subinterfaces/subinterface/ipv4/addresses/address/state/ip"
	assert.Contains(t, seen, ipPath)
	assert.Equal(t, map[string]string{"interface": "name", "subinterface": "index", "address": "ip"}, seen[ipPath].Tags)

	ipv6Path := "/openconfig/interfaces/interface/subinterfaces/subinterface/ipv6/addresses/address/state/ip"
	assert.Contains(t, seen, ipv6Path)
	assert.Equal(t, map[string]string{"interface": "name", "subinterface": "index", "address": "ip"}, seen[ipv6Path].Tags)
}

func TestInterfaceKeyValues(t *testing.T) {
	keys := DefaultOpenConfigMetadata().InterfaceKeyValues("Ethernet1")
	assert.Equal(t, map[string]string{"name": "Ethernet1"}, keys)
}

func TestValidateMetadataConfigRequiresIfIndex(t *testing.T) {
	err := validateMetadataConfig(MetadataConfig{
		Interface: InterfaceMetadataConfig{
			Keys: map[string]string{"interface": "name"},
			Name: "/openconfig/interfaces/interface/state/name",
		},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "ifindex")
}

func TestValidateMetadataConfigRequiresComponentSelector(t *testing.T) {
	metadata := DefaultOpenConfigMetadata()
	metadata.Device.ComponentType = ""

	err := validateMetadataConfig(metadata)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "component_type")
}

func TestValidateMetadataConfigRejectsDuplicateKeyNames(t *testing.T) {
	metadata := DefaultOpenConfigMetadata()
	metadata.Device.Keys = map[string]string{
		"component":     "name",
		"sub-component": "name",
	}

	err := validateMetadataConfig(metadata)
	require.EqualError(t, err, `metadata.device.keys: gNMI key "name" is used by both path segments "component" and "sub-component"`)
}

// Bindings come from the block that owns a field, so custom origins and
// vendor paths keep their keys and get the same ambiguity checks.
func TestMetadataConfigCustomPathsKeepBlockBindings(t *testing.T) {
	metadata := DefaultOpenConfigMetadata()
	metadata.Interface.IfIndex = "native:/vendor:interfaces/interface/state/ifindex"
	metadata.Device.Hostname = "native:/system/state/hostname"

	seen := make(map[string]PathSubscriptionConfig)
	for _, path := range metadata.SubscriptionPaths() {
		seen[path.Path] = path
	}
	assert.Equal(t, map[string]string{"interface": "name"}, seen[metadata.Interface.IfIndex].Tags)
	assert.Nil(t, seen[metadata.Device.Hostname].Tags, "device keys apply only to segments present in the path")

	parsed, err := ParsePath(seen[metadata.Interface.IfIndex].Path, seen[metadata.Interface.IfIndex].Tags)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"name": "*"}, parsed.Elem[1].Key)

	metadata.Interface.IfIndex = "native:/vendor/interface/interface/ifindex"
	err = validateMetadataConfig(metadata)
	require.ErrorContains(t, err, "metadata.interface.ifindex")
	assert.ErrorContains(t, err, `ambiguous key binding for repeated element "interface"`)
}
