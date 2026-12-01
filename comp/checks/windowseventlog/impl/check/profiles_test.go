// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package evtlog

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
)

// shippedProfilesDir is the directory holding the profile files shipped with the Agent,
// relative to this package.
var shippedProfilesDir = filepath.Join("..", "..", "..", "..", "..", "cmd", "agent", "dist", "conf.d", "win32_event_log.d", "profiles")

func readShippedProfileEventIDs(t *testing.T, level string) []int {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(shippedProfilesDir, "dd_security_events_"+level+".yaml.example"))
	require.NoError(t, err)
	var profile struct {
		SchemaVersion string `yaml:"schema_version"`
		EventIDs      []int  `yaml:"eventid"`
	}
	require.NoError(t, yaml.Unmarshal(data, &profile))
	require.Equal(t, "1.0", profile.SchemaVersion, "%s profile schema_version", level)
	// An empty list makes the filter accept every event, so it must never ship empty.
	require.NotEmpty(t, profile.EventIDs, "%s profile has no event IDs", level)
	return profile.EventIDs
}

func uniqueSorted(ids []int) []int {
	out := slices.Clone(ids)
	slices.Sort(out)
	return slices.Compact(out)
}

// TestShippedUEBAProfileIsHighPlus5145 guards the ueba profile against drifting from high.
func TestShippedUEBAProfileIsHighPlus5145(t *testing.T) {
	high := uniqueSorted(readShippedProfileEventIDs(t, "high"))
	ueba := readShippedProfileEventIDs(t, "ueba")

	assert.Equal(t, uniqueSorted(ueba), ueba, "ueba event IDs must be sorted and unique")
	assert.NotContains(t, high, 5145, "high must not include 5145, ueba is the only profile adding it")
	assert.Contains(t, ueba, 5145, "ueba must include 5145 (detailed file share access)")

	expected := uniqueSorted(append(slices.Clone(high), 5145))
	assert.Equal(t, expected, uniqueSorted(ueba), "ueba must be exactly high + 5145")
	assert.Len(t, uniqueSorted(ueba), 371)
}

// TestShippedLowProfileIsSubsetOfHigh checks the existing presets keep their documented relationship.
func TestShippedLowProfileIsSubsetOfHigh(t *testing.T) {
	high := uniqueSorted(readShippedProfileEventIDs(t, "high"))
	for _, id := range uniqueSorted(readShippedProfileEventIDs(t, "low")) {
		assert.Contains(t, high, id, "low event ID %d missing from high", id)
	}
}
