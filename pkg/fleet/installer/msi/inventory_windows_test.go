// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build windows

package msi

import (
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
