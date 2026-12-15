// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build windows

package msi

import (
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows/registry"
)

func TestRegistrationTargetsUseSnapshot(t *testing.T) {
	const code = "{6FD3BC04-9BEC-488B-B9C9-7426B52F00D2}"
	snapshot := agentRegistrationSnapshot{
		classesProduct:   &namedRegistrationKey{target: agentRegistryTarget{path: "classes-product", identityKey: "ProductName", allowMissingName: true}, name: "Datadog Agent"},
		uninstallEntries: []namedRegistrationKey{{target: agentRegistryTarget{path: "uninstall-entry", identityKey: "DisplayName", allowMissingName: true}}},
		userDataEntries:  []namedRegistrationKey{{target: agentRegistryTarget{path: "user-data-product", populatedUserData: true}}},
	}
	targets, reason := agentRegistrationTargetsFromSnapshot(code, "Datadog Agent", snapshot)
	require.Empty(t, reason)
	require.Len(t, targets, 3)
	require.Equal(t, []string{"uninstall-entry", "user-data-product", "classes-product"}, []string{targets[0].path, targets[1].path, targets[2].path})
	require.Equal(t, "Datadog Agent", targets[0].identityValue)
	require.Equal(t, "Datadog Agent", targets[1].identityValue)
	snapshot.userDataEntries[0].name = "Another Product"
	_, reason = agentRegistrationTargetsFromSnapshot(code, "Datadog Agent", snapshot)
	require.Equal(t, "conflicting_user_data_name", reason)
}

func TestNamedRegistrationRefusals(t *testing.T) {
	const name = "Datadog Agent"
	for _, tc := range []struct {
		name     string
		snapshot agentRegistrationSnapshot
		reason   string
	}{
		{"conflicting product", agentRegistrationSnapshot{classesProduct: &namedRegistrationKey{name: "Other Product"}}, "conflicting_product_name"},
		{"conflicting uninstall", agentRegistrationSnapshot{uninstallEntries: []namedRegistrationKey{{name: "Other Product"}}}, "conflicting_uninstall_name"},
		{"conflicting user data", agentRegistrationSnapshot{userDataEntries: []namedRegistrationKey{{name: "Other Product"}}}, "conflicting_user_data_name"},
		{"no Agent name", agentRegistrationSnapshot{}, "agent_ownership_unconfirmed"},
		{"unverified mapping", agentRegistrationSnapshot{classesProduct: &namedRegistrationKey{name: name}, upgradeMappings: []agentRegistryTarget{{path: "missing", value: "packed-code"}}}, "unverified_upgrade_mapping"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			targets, reason := agentRegistrationTargetsFromSnapshot("{6FD3BC04-9BEC-488B-B9C9-7426B52F00D2}", name, tc.snapshot)
			require.Empty(t, targets)
			require.Equal(t, tc.reason, reason)
		})
	}
}

func TestOrphanedUpgradeMappingRefusals(t *testing.T) {
	mapping := agentRegistryTarget{path: "mapping", value: "packed-code"}
	for _, tc := range []struct {
		name     string
		snapshot agentRegistrationSnapshot
		reason   string
	}{
		{"mapping disappeared", agentRegistrationSnapshot{}, "no_upgrade_mapping"},
		{"features without Agent name", agentRegistrationSnapshot{upgradeMappings: []agentRegistryTarget{mapping}, features: &agentRegistryTarget{}}, "unattributed_product_registration"},
		{"product without Agent name", agentRegistrationSnapshot{upgradeMappings: []agentRegistryTarget{mapping}, classesProduct: &namedRegistrationKey{}}, "unattributed_product_registration"},
		{"uninstall without Agent name", agentRegistrationSnapshot{upgradeMappings: []agentRegistryTarget{mapping}, uninstallEntries: []namedRegistrationKey{{}}}, "unattributed_product_registration"},
		{"user data without Agent name", agentRegistrationSnapshot{upgradeMappings: []agentRegistryTarget{mapping}, userDataEntries: []namedRegistrationKey{{}}}, "unattributed_product_registration"},
		{"mapping cannot be verified", agentRegistrationSnapshot{upgradeMappings: []agentRegistryTarget{mapping}}, "unverified_upgrade_mapping"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			targets, reason := orphanedUpgradeMappingTargetsFromSnapshot(tc.snapshot)
			require.Empty(t, targets)
			require.Equal(t, tc.reason, reason)
		})
	}
}

func TestAgentRegistryTargetPaths(t *testing.T) {
	path := uninstallRegistryPath + `\{5FB6A849-C515-4C16-A32A-553CD5C106E1}`
	base := agentRegistryTarget{path: path, view: registry.WOW64_64KEY}
	require.Equal(t, path, base.physicalPath())
	base.view = registry.WOW64_32KEY
	require.Equal(t, `SOFTWARE\Wow6432Node\Microsoft\Windows\CurrentVersion\Uninstall\{5FB6A849-C515-4C16-A32A-553CD5C106E1}`, base.physicalPath())
}

func TestPackMSIGUID(t *testing.T) {
	for _, tc := range []struct {
		guid, packed string
	}{
		{"{5071E877-08D6-4B59-8A3E-E9E87B451111}", "778E17056D8095B4A8E39E8EB7541111"},
		{agentUpgradeCode, "B12405C0BFEA51F48A90A72F656D805A"},
		{fipsAgentUpgradeCode, "471124ED51699EF48B8AB2F321B3CDF4"},
		{"{BA59B6E3-5CB0-40F8-8F1F-5A31CF7CC012}", "3E6B95AB0BC58F04F8F1A513FCC70C21"},
		{"{3E25F591-0DB8-4C2B-A18E-2788C56253FF}", "195F52E38BD0B2C41AE872885C2635FF"},
	} {
		got, err := packMSIGUID(tc.guid)
		require.NoError(t, err)
		require.Equal(t, tc.packed, got)
	}
	_, err := packMSIGUID("not a product code")
	require.Error(t, err)
	for _, code := range []string{"{5071E877-08D6-4B59-8A3E-E9E87B451111}", agentUpgradeCode, fipsAgentUpgradeCode} {
		packed, err := packMSIGUID(code)
		require.NoError(t, err)
		decoded, err := unpackMSIGUID(packed)
		require.NoError(t, err)
		require.Equal(t, code, decoded)
	}
	_, err = unpackMSIGUID("not-a-compressed-product-code")
	require.Error(t, err)
}
