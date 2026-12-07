// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package software

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAdditionalPathConstants(t *testing.T) {
	assert.Equal(t, 4, DefaultAdditionalPathMaxDepth)
	assert.Equal(t, 1, MinAdditionalPathMaxDepth)
	assert.Equal(t, 16, MaxAdditionalPathMaxDepth)
	assert.Equal(t, 2000, MaxAdditionalPathEntries)
}

func TestGetSoftwareInventoryWithOptionsPlumbing(t *testing.T) {
	orig := defaultCollectorsFn
	t.Cleanup(func() { defaultCollectorsFn = orig })

	var receivedOpts Options
	defaultCollectorsFn = func(opts Options) []Collector {
		receivedOpts = opts
		return []Collector{
			&MockCollector{
				entries: map[string]*Entry{
					"app1": {DisplayName: "App 1", Version: "1.0", Source: "app"},
				},
			},
		}
	}

	wantOpts := Options{
		AdditionalPaths: []PathSpec{
			{Path: filepath.Join(t.TempDir(), "custom"), MaxDepth: DefaultAdditionalPathMaxDepth},
		},
	}

	entries, warnings, err := GetSoftwareInventoryWithOptions(wantOpts)
	require.NoError(t, err)
	assert.Empty(t, warnings)
	require.Len(t, entries, 1)
	assert.Equal(t, "App 1", entries[0].DisplayName)
	assert.Equal(t, wantOpts, receivedOpts)

	// GetSoftwareInventory delegates with empty Options{}.
	entries, warnings, err = GetSoftwareInventory()
	require.NoError(t, err)
	assert.Empty(t, warnings)
	require.Len(t, entries, 1)
	assert.Equal(t, Options{}, receivedOpts)
}

func TestDefaultCollectorsUnchangedByAdditionalPaths(t *testing.T) {
	baseline := defaultCollectors(Options{})
	withPaths := defaultCollectors(Options{
		AdditionalPaths: []PathSpec{
			{Path: filepath.Join(t.TempDir(), "custom"), MaxDepth: DefaultAdditionalPathMaxDepth},
		},
	})

	require.Len(t, withPaths, len(baseline))
	for i := range baseline {
		assert.Equal(t, fmt.Sprintf("%T", baseline[i]), fmt.Sprintf("%T", withPaths[i]))
	}
}
