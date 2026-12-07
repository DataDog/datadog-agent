// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2024-present Datadog, Inc.

//go:build linux

package bininspect

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/bazelbuild/rules_go/go/runfiles"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/network/protocols/http/testutil"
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

func findStagedPCLNTABFixture(curDir string) string {
	testdataPath := filepath.Join(curDir, "testdata", "pclntab_fixture")
	if fi, err := os.Stat(testdataPath); err == nil && !fi.IsDir() {
		return testdataPath
	}

	// Fallback when :pclntab_fixture is staged directly; with_cfg wraps the
	// binary in multiple nested pclntab_fixture_/ directories.
	nestedRoot := filepath.Join(curDir, "pclntab_fixture_")
	if fi, err := os.Stat(nestedRoot); err != nil || !fi.IsDir() {
		return ""
	}
	var found string
	_ = filepath.WalkDir(nestedRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if d.Name() == "pclntab_fixture" {
			found = path
			return filepath.SkipAll
		}
		return nil
	})
	return found
}

func resolvePCLNTABFixture(curDir, exe, callerFile string) (string, bool, error) {
	if loc := os.Getenv("BININSPECT_PCLNTAB_FIXTURE"); loc != "" {
		if fi, err := os.Stat(loc); err == nil && !fi.IsDir() {
			return loc, true, nil
		}
		fixture, err := runfiles.Rlocation(loc)
		if err != nil {
			return "", false, err
		}
		return fixture, true, nil
	}
	if isBazelTest() {
		return "", false, errors.New("expected BININSPECT_PCLNTAB_FIXTURE to be set by the Bazel test rule")
	}
	// KMT stages Bazel-built fixtures beside the test binary without Bazel runfiles env vars.
	if staged := findStagedPCLNTABFixture(curDir); staged != "" {
		return staged, true, nil
	}
	if filepath.Base(exe) == "testsuite" {
		// Bazel-built KMT testsuites (-trimpath -> non-absolute caller path) must
		// stage pclntab_fixture; legacy go test -c KMT builds do not stage a
		// separate fixture and rely on unstripped /proc/<pid>/exe symbols.
		if !filepath.IsAbs(callerFile) {
			return "", false, fmt.Errorf("expected staged pclntab_fixture under %s for KMT testsuite", curDir)
		}
		return "/proc/" + strconv.Itoa(os.Getpid()) + "/exe", true, nil
	}
	return "/proc/" + strconv.Itoa(os.Getpid()) + "/exe", false, nil
}

func TestResolvePCLNTABFixture(t *testing.T) {
	const (
		kmtExe       = "/opt/kmt-ramfs/system-probe-tests/pkg/network/go/bininspect/testsuite"
		goTestExe    = "/tmp/go-build/bininspect.test"
		bazelCaller  = "pclntab_test.go"
		goTestCaller = "/repo/pkg/network/go/bininspect/pclntab_test.go"
	)

	clearEnv := func(t *testing.T) {
		t.Helper()
		t.Setenv("BININSPECT_PCLNTAB_FIXTURE", "")
		t.Setenv("TEST_SRCDIR", "")
		t.Setenv("RUNFILES_DIR", "")
		t.Setenv("RUNFILES_MANIFEST_FILE", "")
	}

	t.Run("direct env path", func(t *testing.T) {
		clearEnv(t)
		dir := t.TempDir()
		fixture := filepath.Join(dir, "pclntab_fixture")
		require.NoError(t, os.WriteFile(fixture, []byte("fixture"), 0o600))
		t.Setenv("BININSPECT_PCLNTAB_FIXTURE", fixture)

		got, requireSymbols, err := resolvePCLNTABFixture(t.TempDir(), goTestExe, goTestCaller)
		require.NoError(t, err)
		assert.Equal(t, fixture, got)
		assert.True(t, requireSymbols)
	})

	t.Run("bazel missing env", func(t *testing.T) {
		clearEnv(t)
		t.Setenv("TEST_SRCDIR", t.TempDir())

		_, _, err := resolvePCLNTABFixture(t.TempDir(), "/bazel/bininspect_test", bazelCaller)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "BININSPECT_PCLNTAB_FIXTURE")
	})

	t.Run("kmt staged fixture testdata layout", func(t *testing.T) {
		clearEnv(t)
		dir := t.TempDir()
		testdataPath := filepath.Join(dir, "testdata", "pclntab_fixture")
		nestedPath := filepath.Join(dir, "pclntab_fixture_", "pclntab_fixture_", "pclntab_fixture_", "pclntab_fixture")
		require.NoError(t, os.MkdirAll(filepath.Dir(testdataPath), 0o755))
		require.NoError(t, os.WriteFile(testdataPath, []byte("testdata"), 0o600))
		require.NoError(t, os.MkdirAll(filepath.Dir(nestedPath), 0o755))
		require.NoError(t, os.WriteFile(nestedPath, []byte("nested"), 0o600))

		got, requireSymbols, err := resolvePCLNTABFixture(dir, kmtExe, bazelCaller)
		require.NoError(t, err)
		assert.Equal(t, testdataPath, got)
		assert.True(t, requireSymbols)
	})

	t.Run("kmt staged fixture nested rules_go layout", func(t *testing.T) {
		clearEnv(t)
		dir := t.TempDir()
		nestedPath := filepath.Join(dir, "pclntab_fixture_", "pclntab_fixture_", "pclntab_fixture_", "pclntab_fixture")
		require.NoError(t, os.MkdirAll(filepath.Dir(nestedPath), 0o755))
		require.NoError(t, os.WriteFile(nestedPath, []byte("nested"), 0o600))

		got, requireSymbols, err := resolvePCLNTABFixture(dir, kmtExe, bazelCaller)
		require.NoError(t, err)
		assert.Equal(t, nestedPath, got)
		assert.True(t, requireSymbols)
	})

	t.Run("bazel kmt staged testsuite missing fixture fails", func(t *testing.T) {
		clearEnv(t)

		_, _, err := resolvePCLNTABFixture(t.TempDir(), kmtExe, bazelCaller)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "pclntab_fixture")
	})

	t.Run("legacy go test -c kmt testsuite requires symbols on proc exe", func(t *testing.T) {
		clearEnv(t)

		got, requireSymbols, err := resolvePCLNTABFixture(t.TempDir(), kmtExe, goTestCaller)
		require.NoError(t, err)
		assert.Equal(t, "/proc/"+strconv.Itoa(os.Getpid())+"/exe", got)
		assert.True(t, requireSymbols)
	})

	t.Run("ordinary go test proc exe fallback", func(t *testing.T) {
		clearEnv(t)

		got, requireSymbols, err := resolvePCLNTABFixture(t.TempDir(), goTestExe, goTestCaller)
		require.NoError(t, err)
		assert.Equal(t, "/proc/"+strconv.Itoa(os.Getpid())+"/exe", got)
		assert.False(t, requireSymbols)
	})
}

// TestGetPCLNTABSymbolParser tests the GetPCLNTABSymbolParser function with strings set symbol filter.
// We are looking to find all symbols of a Go fixture executable and check if they are found in the PCLNTAB.
func TestGetPCLNTABSymbolParser(t *testing.T) {
	curDir, err := testutil.CurDir()
	require.NoError(t, err)

	exePath, _ := os.Executable()
	_, callerFile, _, _ := runtime.Caller(0)
	exe, requireSymbols, err := resolvePCLNTABFixture(curDir, exePath, callerFile)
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
