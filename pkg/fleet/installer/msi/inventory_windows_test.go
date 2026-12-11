// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build windows

package msi

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows/registry"
)

func TestAgentRegistryTargetKind(t *testing.T) {
	for _, tc := range []struct {
		target agentRegistryTarget
		kind   string
	}{
		{agentRegistryTarget{value: "packed-code"}, "upgrade_mapping"},
		{agentRegistryTarget{path: installerUpgradesPath + `\packed-upgrade`, value: "packed-code"}, "installer_upgrade_mapping"},
		{agentRegistryTarget{emptyUserData: true}, "empty_user_data"},
		{agentRegistryTarget{path: uninstallRegistryPath + `\{code}`, view: registry.WOW64_64KEY}, "uninstall_64"},
		{agentRegistryTarget{path: uninstallRegistryPath + `\{code}`, view: registry.WOW64_32KEY}, "uninstall_32"},
		{agentRegistryTarget{path: classesProductsPath + `\packed-code`}, "classes_product"},
	} {
		require.Equal(t, tc.kind, agentRegistryTargetKind(tc.target))
	}
}

// Read-only validation of the detailed telemetry payload against a real MSI.
func TestInspectAgentMSIInventoryLab(t *testing.T) {
	if os.Getenv("DD_TEST_MSI_INVENTORY_VM") != "1" {
		t.Skip("requires the disposable Windows VM with only signed FIPS 7.86 installed")
	}
	result, err := InspectAgentMSIInventory(true)
	require.NoError(t, err)
	require.Equal(t, "Datadog FIPS Agent", result.ProductName)
	require.Len(t, result.Products, 1)
	product := result.Products[0]
	require.Equal(t, "{BA59B6E3-5CB0-40F8-8F1F-5A31CF7CC012}", product.Code)
	require.Equal(t, "Datadog FIPS Agent", product.Name)
	require.Equal(t, "7.86.0.0", product.Version)
	require.Equal(t, "installed (5)", product.MSIState)
	require.True(t, product.InProductInventory)
	require.True(t, product.UpgradeRelated)
	require.Equal(t, []string{"64-bit"}, product.UninstallViews)
	require.True(t, product.ClassesProduct)
	require.True(t, product.UpgradeMapping)
	require.True(t, product.InstallerMapping)
	require.Equal(t, "nonempty", product.UserData)
	require.NotNil(t, product.ComponentClients)
	require.Positive(t, *product.ComponentClients)
	data, err := json.Marshal(result)
	require.NoError(t, err)
	require.Contains(t, string(data), `"product_version":"7.86.0.0"`)
	require.Contains(t, string(data), `"product_code":"{BA59B6E3-5CB0-40F8-8F1F-5A31CF7CC012}"`)
}
