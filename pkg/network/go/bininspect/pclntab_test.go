// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2024-present Datadog, Inc.

//go:build linux

package bininspect

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bazelbuild/rules_go/go/runfiles"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/network/go/dwarfutils"
	"github.com/DataDog/datadog-agent/pkg/network/go/goid"
	"github.com/DataDog/datadog-agent/pkg/util/common"
	"github.com/DataDog/datadog-agent/pkg/util/safeelf"
)

const (
	// Info is composed of the type and binding of the symbol. Type is the lower 4 bits and binding is the upper 4 bits.
	// We are only interested in functions, which binding STB_GLOBAL (1) and type STT_FUNC (2).
	// Hence, we are interested in symbols with Info 18.
	infoFunction = byte(safeelf.STB_GLOBAL)<<4 | byte(safeelf.STT_FUNC)
)

func isBazelTest() bool {
	return os.Getenv("TEST_SRCDIR") != "" || os.Getenv("RUNFILES_DIR") != "" || os.Getenv("RUNFILES_MANIFEST_FILE") != ""
}

func resolvePCLNTABFixture() (string, bool, error) {
	if loc := os.Getenv("BININSPECT_PCLNTAB_FIXTURE"); loc != "" {
		fi, err := os.Stat(loc)
		if err == nil {
			if fi.IsDir() {
				return "", false, fmt.Errorf("BININSPECT_PCLNTAB_FIXTURE %q is a directory", loc)
			}
			return loc, true, nil
		}
		if isBazelTest() {
			fixture, rErr := runfiles.Rlocation(loc)
			if rErr != nil {
				return "", false, rErr
			}
			return fixture, true, nil
		}
		return "", false, fmt.Errorf("BININSPECT_PCLNTAB_FIXTURE %q: %w", loc, err)
	}
	if isBazelTest() {
		return "", false, errors.New("expected BININSPECT_PCLNTAB_FIXTURE to be set by the Bazel test rule")
	}
	return "/proc/self/exe", false, nil
}

func TestResolvePCLNTABFixture(t *testing.T) {
	clearEnv := func(t *testing.T) {
		t.Helper()
		t.Setenv("BININSPECT_PCLNTAB_FIXTURE", "")
		t.Setenv("TEST_SRCDIR", "")
		t.Setenv("RUNFILES_DIR", "")
		t.Setenv("RUNFILES_MANIFEST_FILE", "")
	}

	t.Run("direct env path", func(t *testing.T) {
		clearEnv(t)
		fixture := filepath.Join(t.TempDir(), "pclntab_fixture")
		require.NoError(t, os.WriteFile(fixture, []byte("fixture"), 0o600))
		t.Setenv("BININSPECT_PCLNTAB_FIXTURE", fixture)

		got, requireSymbols, err := resolvePCLNTABFixture()
		require.NoError(t, err)
		assert.Equal(t, fixture, got)
		assert.True(t, requireSymbols)
	})

	t.Run("direct env path missing fails", func(t *testing.T) {
		clearEnv(t)
		t.Setenv("BININSPECT_PCLNTAB_FIXTURE", filepath.Join(t.TempDir(), "testdata", "pclntab_fixture"))

		_, _, err := resolvePCLNTABFixture()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "BININSPECT_PCLNTAB_FIXTURE")
	})

	t.Run("direct env path directory fails", func(t *testing.T) {
		clearEnv(t)
		t.Setenv("BININSPECT_PCLNTAB_FIXTURE", t.TempDir())

		_, _, err := resolvePCLNTABFixture()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "is a directory")
	})

	t.Run("bazel missing env", func(t *testing.T) {
		clearEnv(t)
		t.Setenv("TEST_SRCDIR", t.TempDir())

		_, _, err := resolvePCLNTABFixture()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "BININSPECT_PCLNTAB_FIXTURE")
	})

	t.Run("fallback proc self exe", func(t *testing.T) {
		clearEnv(t)

		got, requireSymbols, err := resolvePCLNTABFixture()
		require.NoError(t, err)
		assert.Equal(t, "/proc/self/exe", got)
		assert.False(t, requireSymbols)
	})
}

func TestGoroutineIDOffsetMatchesFixture(t *testing.T) {
	exe, explicitFixture, err := resolvePCLNTABFixture()
	require.NoError(t, err)
	f, err := safeelf.Open(exe)
	require.NoError(t, err)
	defer f.Close()

	if !explicitFixture && f.Section(".debug_info") == nil && f.Section(".zdebug_info") == nil {
		t.Skip("fallback test executable has no DWARF debug info")
	}

	version, err := FindGoVersion(f)
	require.NoError(t, err)
	arch, err := GetArchitecture(f)
	require.NoError(t, err)
	debug, err := f.DWARF()
	require.NoError(t, err)
	expected, err := dwarfutils.NewTypeFinder(debug).FindStructFieldOffset("runtime.g", "goid")
	require.NoError(t, err)
	actual, err := goid.GetGoroutineIDOffset(version.GoVersion, string(arch))
	require.NoError(t, err)
	require.EqualValues(t, expected, actual, "runtime.g.goid offset for %s on %s", version, arch)
}

// TestGetPCLNTABSymbolParser tests the GetPCLNTABSymbolParser function with strings set symbol filter.
// We are looking to find all symbols of a Go fixture executable and check if they are found in the PCLNTAB.
func TestGetPCLNTABSymbolParser(t *testing.T) {
	exe, requireSymbols, err := resolvePCLNTABFixture()
	require.NoError(t, err)

	f, err := safeelf.Open(exe)
	require.NoError(t, err)
	defer f.Close()

	symbolSet := make(common.StringSet)
	staticSymbols, _ := f.Symbols()
	dynamicSymbols, _ := f.DynamicSymbols()
	for _, symbols := range [][]safeelf.Symbol{staticSymbols, dynamicSymbols} {
		for _, sym := range symbols {
			if sym.Info != infoFunction {
				continue
			}
			// Skipping types, runtime functions and ABI0 functions
			if strings.HasPrefix(sym.Name, "type:") || strings.HasPrefix(sym.Name, "runtime") || strings.HasSuffix(sym.Name, ".abi0") {
				continue
			}
			symbolSet[sym.Name] = struct{}{}
		}
	}
	if len(symbolSet) == 0 {
		if requireSymbols {
			require.NotEmpty(t, symbolSet, "expected unstripped symbols in PCLNTAB fixture %s", exe)
		}
		t.Skip("No symbols found")
	}

	got, err := GetPCLNTABSymbolParser(f, newStringSetSymbolFilter(symbolSet))
	assert.NoError(t, err)
	if err != nil {
		for sym := range symbolSet {
			if _, ok := got[sym]; !ok {
				t.Log("Missing symbol:", sym)
			}
		}
	}
}
