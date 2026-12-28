// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package packages

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/fleet/installer/msi"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/paths"
)

func TestPreStartExperimentRejectsAgentFlavorMismatch(t *testing.T) {
	for _, fipsMode := range []bool{false, true} {
		t.Run(fmt.Sprintf("fips=%t", fipsMode), func(t *testing.T) {
			t.Setenv("DD_FIPS_MODE", strconv.FormatBool(fipsMode))
			expectedFIPSMode := getenv().FIPSMode
			mismatch := errors.New("opposite Agent flavor is installed")
			previous := checkAgentFlavorForExperiment
			checkAgentFlavorForExperiment = func(gotFIPSMode bool) error {
				assert.Equal(t, expectedFIPSMode, gotFIPSMode)
				return mismatch
			}
			t.Cleanup(func() { checkAgentFlavorForExperiment = previous })

			err := RunHook(HookContext{
				Context: context.Background(),
				Package: agentPackage,
				Hook:    "preStartExperiment",
			})
			require.ErrorIs(t, err, mismatch)
			require.ErrorContains(t, err, "cannot start remote update")
		})
	}
}

func TestSelectAgentRemovalCode(t *testing.T) {
	old := "{5FB6A849-C515-4C16-A32A-553CD5C106E1}"
	newer := "{BA59B6E3-5CB0-40F8-8F1F-5A31CF7CC012}"
	absent := "{70F6D30B-AC95-4A39-B6CD-E4687CACE980}"
	versions := map[string]string{old: "7.85.0.0", newer: "7.100.0.0"}
	lookup := func(code string) (string, error) { return versions[code], nil }
	lookupFailed := func(string) (string, error) { return "", errors.New("version unavailable") }

	// A matching stable MSI wins even over the running binary or a newer version.
	require.Equal(t, old, selectAgentRemovalCode([]string{newer, old}, old, "7.100.0.0", lookup, nil))
	require.Equal(t, old, selectAgentRemovalCode([]string{newer, old}, strings.ToLower(old), "", lookupFailed, nil))
	// Missing or non-installed stable MSI falls through to version selection.
	require.Equal(t, old, selectAgentRemovalCode([]string{newer, old}, "", "7.85.0.0", lookup, nil))
	require.Equal(t, newer, selectAgentRemovalCode([]string{old, newer}, absent, "7.70.0.0", lookup, nil))
	require.Equal(t, newer, selectAgentRemovalCode([]string{old, newer}, "", "", lookup, nil))
	// If versions cannot be read, prefer the first Uninstall entry that MSI
	// confirms installed, even if a stale entry was enumerated ahead of it.
	require.Equal(t, old, selectAgentRemovalCode([]string{newer, old}, "", "", lookupFailed, []*msi.Product{{Code: absent}, {Code: old}}))
	require.Equal(t, old, selectAgentRemovalCode([]string{newer, old}, "", "", lookupFailed, []*msi.Product{{Code: "not-a-guid"}, {Code: strings.ToLower(old)}}))
	require.Equal(t, newer, selectAgentRemovalCode([]string{old, newer}, "", "", lookupFailed, []*msi.Product{{Code: newer}, {Code: old}}))
	// If no Uninstall entry matches, retain the legacy first-key fallback.
	require.Equal(t, absent, selectAgentRemovalCode([]string{old, newer}, "", "", lookupFailed, []*msi.Product{{Code: absent}, {Code: "not-a-guid"}}))
	require.Empty(t, selectAgentRemovalCode([]string{old, newer}, "", "", lookupFailed, nil))
	require.Equal(t, 1, compareMSIVersions("7.100.0.0", "7.85.0.0"))
}

func TestPreStopExperimentRejectsInvalidMSI(t *testing.T) {
	for _, corrupt := range []bool{false, true} {
		t.Run(fmt.Sprintf("corrupt=%t", corrupt), func(t *testing.T) {
			paths.SetupTestPaths(t)
			t.Setenv("DD_FIPS_MODE", "true")
			if corrupt {
				dir := filepath.Join(paths.PackagesPath, "datadog-agent", "stable")
				require.NoError(t, os.MkdirAll(dir, 0700))
				require.NoError(t, os.WriteFile(filepath.Join(dir, "datadog-fips-agent-7.83.2-1-x86_64.msi"), nil, 0600))
			}
			err := RunHook(HookContext{
				Context: context.Background(),
				Package: "datadog-agent",
				Hook:    "preStopExperiment",
			})
			require.ErrorContains(t, err, "invalid rollback MSI")
		})
	}
}

// TestGetenvAgentUserKeepRightsFallback verifies getenv() falls back to the registry-stored
// DDAGENTUSER_KEEP_RIGHTS value when not provided on the command line.
func TestGetenvAgentUserKeepRightsFallback(t *testing.T) {
	tests := []struct {
		name               string
		envValue           string
		registryValue      string
		registryErr        error
		expectedKeepRights string
	}{
		{
			name:               "explicit env var takes precedence over registry",
			envValue:           "1",
			registryValue:      "0",
			expectedKeepRights: "1",
		},
		{
			name:               "falls back to registry when env var is unset",
			envValue:           "",
			registryValue:      "1",
			expectedKeepRights: "1",
		},
		{
			name:               "empty registry value leaves param empty",
			envValue:           "",
			registryValue:      "",
			expectedKeepRights: "",
		},
		{
			name:               "registry read error leaves param empty",
			envValue:           "",
			registryErr:        errors.New("registry unavailable"),
			expectedKeepRights: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("DDAGENTUSER_KEEP_RIGHTS", tt.envValue)

			previous := getAgentUserKeepRightsFromRegistry
			getAgentUserKeepRightsFromRegistry = func() (string, error) {
				return tt.registryValue, tt.registryErr
			}
			t.Cleanup(func() { getAgentUserKeepRightsFromRegistry = previous })

			env := getenv()
			assert.Equal(t, tt.expectedKeepRights, env.MsiParams.AgentUserKeepRights)
		})
	}
}

// TestArgsHaveProperty verifies the guard installAgentPackage uses to detect an MSI property
// already supplied via install args, so a getenv() fallback doesn't override it.
func TestArgsHaveProperty(t *testing.T) {
	tests := []struct {
		name     string
		args     []string
		property string
		expected bool
	}{
		{
			name:     "property present",
			args:     []string{"FLEET_INSTALL=1", "DDAGENTUSER_KEEP_RIGHTS=0"},
			property: "DDAGENTUSER_KEEP_RIGHTS",
			expected: true,
		},
		{
			name:     "property absent",
			args:     []string{"FLEET_INSTALL=1"},
			property: "DDAGENTUSER_KEEP_RIGHTS",
			expected: false,
		},
		{
			name:     "no args",
			args:     nil,
			property: "DDAGENTUSER_KEEP_RIGHTS",
			expected: false,
		},
		{
			name:     "does not match on property name prefix alone",
			args:     []string{"DDAGENTUSER_KEEP_RIGHTS_EXTRA=1"},
			property: "DDAGENTUSER_KEEP_RIGHTS",
			expected: false,
		},
		{
			name:     "agent user name property present",
			args:     []string{"DDAGENTUSER_NAME=.\\customuser"},
			property: "DDAGENTUSER_NAME",
			expected: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, argsHaveProperty(tt.args, tt.property))
		})
	}
}
