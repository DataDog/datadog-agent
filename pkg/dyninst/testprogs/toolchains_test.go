// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package testprogs

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestToolchains(t *testing.T) {
	entries, err := Toolchains()
	require.NoError(t, err)
	var defaults, metadata []string
	for _, entry := range entries {
		if entry.Default {
			defaults = append(defaults, entry.Version)
		}
		if entry.ModuleMetadata != "" {
			metadata = append(metadata, entry.Version)
		}
		if entry.ModuleMetadata == "required" {
			require.True(t, entry.Default, "required metadata fixtures must be built by default")
		}
	}
	require.NotEmpty(t, defaults)
	require.NotEmpty(t, metadata)
}

func TestParseToolchains(t *testing.T) {
	for _, input := range []string{
		`not json`,
		`[]`,
		`[{"version":"not-go","default":true,"module_metadata":"required"}]`,
		`[{"version":"go1.25.0","default":true,"module_metadata":"unknown"}]`,
		`[{"version":"go1.25.0","default":false,"module_metadata":"optional"}]`,
		`[{"version":"go1.25.0","default":true,"module_metadata":""}]`,
		`[{"version":"go1.25.0","default":true,"module_metadata":"required"},{"version":"go1.25.0"}]`,
	} {
		t.Run(input, func(t *testing.T) {
			_, err := parseToolchains([]byte(input))
			require.Error(t, err)
		})
	}
	entries, err := parseToolchains([]byte(`[{"version":"go1.26rc1","default":true,"module_metadata":"required"},{"version":"go1.26.10","default":false,"module_metadata":"optional"}]`))
	require.NoError(t, err)
	require.Len(t, entries, 2)
	require.True(t, entries[0].Default)
	require.False(t, entries[1].Default)
}
