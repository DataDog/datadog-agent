// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build darwin || windows

package modules

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/inventory/software"
	"github.com/DataDog/datadog-agent/pkg/system-probe/api/module"
)

func testAbsPath(elems ...string) string {
	root := string(filepath.Separator)
	if runtime.GOOS == "windows" {
		root = `C:\`
	}
	return filepath.Join(append([]string{root}, elems...)...)
}

func TestParseAdditionalPaths(t *testing.T) {
	absApps := testAbsPath("opt", "apps")
	absGlob := testAbsPath("Users", "*", "Applications")
	absSpaces := testAbsPath("opt", "My Custom Apps", "bin")
	absBadGlob := testAbsPath("opt", "[bad")
	absBadGlobAfterStar := testAbsPath("opt", "*", "[bad")

	tests := []struct {
		name         string
		raw          any
		wantSpecs    []software.PathSpec
		wantWarnings []string
	}{
		{
			name: "nil value returns empty with no warnings",
			raw:  nil,
		},
		{
			name: "empty any slice returns empty with no warnings",
			raw:  []any{},
		},
		{
			name: "empty map slice returns empty with no warnings",
			raw:  []map[string]any{},
		},
		{
			name:         "non-list string ignored with one warning",
			raw:          absApps,
			wantWarnings: []string{"expected a list"},
		},
		{
			name:         "non-list integer ignored with one warning",
			raw:          42,
			wantWarnings: []string{"expected a list"},
		},
		{
			name:         "non-list map ignored with one warning",
			raw:          map[string]any{"path": absApps},
			wantWarnings: []string{"expected a list"},
		},
		{
			name:         "byte slice rejected as non-list",
			raw:          []byte("[]"),
			wantWarnings: []string{"expected a list"},
		},
		{
			name:         "bare string item dropped",
			raw:          []any{absApps},
			wantWarnings: []string{"additional_paths[0]: expected an object"},
		},
		{
			name:         "bare integer item dropped",
			raw:          []any{123},
			wantWarnings: []string{"additional_paths[0]: expected an object"},
		},
		{
			name:         "nil item dropped",
			raw:          []any{nil},
			wantWarnings: []string{"additional_paths[0]: expected an object"},
		},
		{
			name:         "typed nil map item dropped",
			raw:          []map[string]any{nil},
			wantWarnings: []string{"additional_paths[0]: expected an object"},
		},
		{
			name:         "relative path dropped",
			raw:          []any{map[string]any{"path": "relative/dir"}},
			wantWarnings: []string{"additional_paths[0]: \"path\" \"relative/dir\" must be an absolute path"},
		},
		{
			name:         "empty path dropped",
			raw:          []any{map[string]any{"path": ""}},
			wantWarnings: []string{"additional_paths[0]: \"path\" must not be empty"},
		},
		{
			name:         "missing path dropped",
			raw:          []any{map[string]any{"max_depth": 2}},
			wantWarnings: []string{"additional_paths[0]: missing required key \"path\""},
		},
		{
			name:         "non-string path dropped",
			raw:          []any{map[string]any{"path": 123}},
			wantWarnings: []string{"additional_paths[0]: \"path\" must be a string"},
		},
		{
			name:         "malformed glob dropped",
			raw:          []any{map[string]any{"path": absBadGlob}},
			wantWarnings: []string{"additional_paths[0]:", "malformed glob pattern"},
		},
		{
			name:         "malformed glob after wildcard dropped",
			raw:          []any{map[string]any{"path": absBadGlobAfterStar}},
			wantWarnings: []string{"additional_paths[0]:", "malformed glob pattern"},
		},
		{
			name:         "unknown key dropped",
			raw:          []any{map[string]any{"path": absApps, "maxdepth": 2}},
			wantWarnings: []string{"additional_paths[0]: unknown key \"maxdepth\""},
		},
		{
			name:         "non-string map key dropped",
			raw:          []any{map[any]any{1: absApps}},
			wantWarnings: []string{"additional_paths[0]: non-string key"},
		},
		{
			name:         "max_depth 0 dropped",
			raw:          []any{map[string]any{"path": absApps, "max_depth": 0}},
			wantWarnings: []string{"additional_paths[0]: \"max_depth\" 0 must be between 1 and 16"},
		},
		{
			name:         "max_depth -1 dropped",
			raw:          []any{map[string]any{"path": absApps, "max_depth": -1}},
			wantWarnings: []string{"additional_paths[0]: \"max_depth\" -1 must be between 1 and 16"},
		},
		{
			name:         "max_depth 20 dropped",
			raw:          []any{map[string]any{"path": absApps, "max_depth": 20}},
			wantWarnings: []string{"additional_paths[0]: \"max_depth\" 20 must be between 1 and 16"},
		},
		{
			name:         "max_depth string dropped",
			raw:          []any{map[string]any{"path": absApps, "max_depth": "3"}},
			wantWarnings: []string{"additional_paths[0]: \"max_depth\" must be an integer, got string"},
		},
		{
			name:         "max_depth float 2.5 dropped",
			raw:          []any{map[string]any{"path": absApps, "max_depth": 2.5}},
			wantWarnings: []string{"additional_paths[0]: \"max_depth\" 2.5 must be an integer"},
		},
		{
			name:         "max_depth boolean dropped",
			raw:          []any{map[string]any{"path": absApps, "max_depth": true}},
			wantWarnings: []string{"additional_paths[0]: \"max_depth\" must be an integer, got bool"},
		},
		{
			name:         "max_depth nil dropped",
			raw:          []any{map[string]any{"path": absApps, "max_depth": nil}},
			wantWarnings: []string{"additional_paths[0]: \"max_depth\" must be an integer, got <nil>"},
		},
		{
			name:         "max_depth NaN dropped",
			raw:          []any{map[string]any{"path": absApps, "max_depth": math.NaN()}},
			wantWarnings: []string{"additional_paths[0]:", "must be an integer"},
		},
		{
			name:         "max_depth Inf dropped",
			raw:          []any{map[string]any{"path": absApps, "max_depth": math.Inf(1)}},
			wantWarnings: []string{"additional_paths[0]:", "must be an integer"},
		},
		{
			name:      "valid with omitted max_depth defaults to 4",
			raw:       []any{map[string]any{"path": absApps}},
			wantSpecs: []software.PathSpec{{Path: absApps, MaxDepth: software.DefaultAdditionalPathMaxDepth}},
		},
		{
			name:      "valid with lower bound max_depth 1",
			raw:       []any{map[string]any{"path": absApps, "max_depth": 1}},
			wantSpecs: []software.PathSpec{{Path: absApps, MaxDepth: 1}},
		},
		{
			name:      "valid with upper bound max_depth 16",
			raw:       []any{map[string]any{"path": absApps, "max_depth": 16}},
			wantSpecs: []software.PathSpec{{Path: absApps, MaxDepth: 16}},
		},
		{
			name: "valid with JSON float64, int64, and uint64 whole numbers",
			raw: []any{
				map[string]any{"path": absApps, "max_depth": float64(8)},
				map[string]any{"path": absGlob, "max_depth": int64(3)},
				map[string]any{"path": absSpaces, "max_depth": uint64(5)},
			},
			wantSpecs: []software.PathSpec{
				{Path: absApps, MaxDepth: 8},
				{Path: absGlob, MaxDepth: 3},
				{Path: absSpaces, MaxDepth: 5},
			},
		},
		{
			name:      "valid glob path",
			raw:       []any{map[string]any{"path": absGlob}},
			wantSpecs: []software.PathSpec{{Path: absGlob, MaxDepth: 4}},
		},
		{
			name:      "valid path with spaces",
			raw:       []any{map[string]any{"path": absSpaces, "max_depth": 2}},
			wantSpecs: []software.PathSpec{{Path: absSpaces, MaxDepth: 2}},
		},
		{
			name:      "valid YAML map[any]any entry",
			raw:       []any{map[any]any{"path": absApps, "max_depth": 6}},
			wantSpecs: []software.PathSpec{{Path: absApps, MaxDepth: 6}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			specs, warnings := parseAdditionalPaths(tt.raw)
			assert.Equal(t, tt.wantSpecs, specs)
			if len(tt.wantWarnings) == 0 {
				assert.Empty(t, warnings)
			} else {
				require.Len(t, warnings, 1)
				for _, substr := range tt.wantWarnings {
					assert.Contains(t, warnings[0], substr)
				}
			}
		})
	}
}

func TestParseAdditionalPathsMixedValidAndInvalid(t *testing.T) {
	absApps := testAbsPath("opt", "apps")
	absGlob := testAbsPath("Users", "*", "Applications")

	raw := []any{
		absApps,                         // [0] bare string
		map[string]any{"path": absApps}, // [1] valid, default depth 4
		map[string]any{"path": absApps, "max_depth": 0},           // [2] invalid depth 0
		map[string]any{"path": absGlob, "max_depth": float64(16)}, // [3] valid, depth 16
		map[string]any{"path": absApps, "maxdepth": 2},            // [4] unknown key
	}

	specs, warnings := parseAdditionalPaths(raw)
	assert.Equal(t, []software.PathSpec{
		{Path: absApps, MaxDepth: 4},
		{Path: absGlob, MaxDepth: 16},
	}, specs)
	require.Len(t, warnings, 3)
	assert.Contains(t, warnings[0], "additional_paths[0]")
	assert.Contains(t, warnings[0], "expected an object")
	assert.Contains(t, warnings[1], "additional_paths[2]")
	assert.Contains(t, warnings[1], "between 1 and 16")
	assert.Contains(t, warnings[2], "additional_paths[4]")
	assert.Contains(t, warnings[2], "unknown key")
}

func TestSoftwareInventoryAdditionalPathsConfigLoading(t *testing.T) {
	absApps := testAbsPath("opt", "apps")
	absGlob := testAbsPath("Users", "*", "Applications")
	absSpaces := testAbsPath("opt", "My Apps", "bin")

	t.Run("default empty", func(t *testing.T) {
		cfg := configmock.New(t)
		mod := &softwareInventoryModule{coreConfig: cfg}
		opts, warnings := mod.collectionOptions()
		assert.Empty(t, opts.AdditionalPaths)
		assert.Empty(t, warnings)
	})

	t.Run("via YAML", func(t *testing.T) {
		yamlCfg := fmt.Sprintf(`
software_inventory:
  additional_paths:
    - path: %q
    - path: %q
      max_depth: 1
    - path: %q
      max_depth: 16
    - path: relative/ignored
`, absApps, absGlob, absSpaces)
		cfg := configmock.NewFromYAML(t, yamlCfg)
		mod := &softwareInventoryModule{coreConfig: cfg}
		opts, warnings := mod.collectionOptions()
		assert.Equal(t, []software.PathSpec{
			{Path: absApps, MaxDepth: 4},
			{Path: absGlob, MaxDepth: 1},
			{Path: absSpaces, MaxDepth: 16},
		}, opts.AdditionalPaths)
		require.Len(t, warnings, 1)
		assert.Contains(t, warnings[0], "additional_paths[3]")
		assert.Contains(t, warnings[0], "absolute path")
	})

	t.Run("via YAML non-list", func(t *testing.T) {
		yamlCfg := fmt.Sprintf("software_inventory:\n  additional_paths: %q\n", absApps)
		cfg := configmock.NewFromYAML(t, yamlCfg)
		mod := &softwareInventoryModule{coreConfig: cfg}
		opts, warnings := mod.collectionOptions()
		assert.Empty(t, opts.AdditionalPaths)
		require.Len(t, warnings, 1)
		assert.Contains(t, warnings[0], "expected a list")
	})

	t.Run("via JSON env var", func(t *testing.T) {
		payload, err := json.Marshal([]map[string]any{
			{"path": absApps},
			{"path": absGlob, "max_depth": 16},
			{"path": absSpaces, "max_depth": 2.5},
		})
		require.NoError(t, err)
		t.Setenv("DD_SOFTWARE_INVENTORY_ADDITIONAL_PATHS", string(payload))

		cfg := configmock.New(t)
		mod := &softwareInventoryModule{coreConfig: cfg}
		opts, warnings := mod.collectionOptions()
		assert.Equal(t, []software.PathSpec{
			{Path: absApps, MaxDepth: 4},
			{Path: absGlob, MaxDepth: 16},
		}, opts.AdditionalPaths)
		require.Len(t, warnings, 1)
		assert.Contains(t, warnings[0], "additional_paths[2]")
		assert.Contains(t, warnings[0], "must be an integer")
	})
}

func TestSoftwareInventoryModuleCheckPassesOptions(t *testing.T) {
	orig := getSoftwareInventoryWithOptions
	t.Cleanup(func() { getSoftwareInventoryWithOptions = orig })

	var gotOpts software.Options
	getSoftwareInventoryWithOptions = func(opts software.Options) ([]*software.Entry, []*software.Warning, error) {
		gotOpts = opts
		return []*software.Entry{
			{DisplayName: "ExampleApp", Version: "1.2.3", Source: "app"},
		}, nil, nil
	}

	absApps := testAbsPath("opt", "apps")
	yamlCfg := fmt.Sprintf("software_inventory:\n  additional_paths:\n    - path: %q\n      max_depth: 6\n", absApps)
	cfg := configmock.NewFromYAML(t, yamlCfg)

	mod, err := SoftwareInventory.Fn(nil, module.FactoryDependencies{CoreConfig: cfg})
	require.NoError(t, err)

	parent := http.NewServeMux()
	router := module.NewRouter("software_inventory", parent)
	require.NoError(t, mod.Register(router))

	rec := httptest.NewRecorder()
	parent.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/software_inventory/check", nil))

	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, software.Options{
		AdditionalPaths: []software.PathSpec{{Path: absApps, MaxDepth: 6}},
	}, gotOpts)
	assert.Contains(t, rec.Body.String(), `"ExampleApp"`)

	// Nil CoreConfig is handled safely.
	nilMod, err := SoftwareInventory.Fn(nil, module.FactoryDependencies{})
	require.NoError(t, err)
	nilParent := http.NewServeMux()
	nilRouter := module.NewRouter("software_inventory", nilParent)
	require.NoError(t, nilMod.Register(nilRouter))

	rec = httptest.NewRecorder()
	nilParent.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/software_inventory/check", nil))
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, software.Options{}, gotOpts)
}
