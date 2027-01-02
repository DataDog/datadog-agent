// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package main

import (
	"slices"
	"testing"
)

func TestPackageEnvVars(t *testing.T) {
	base := []string{"DD_SYSTEM_PROBE_BPF_DIR=/opt/bpf"}
	suiteDir := "/opt/kmt-ramfs/system-probe-tests/pkg/network/go/bininspect"
	wantFixture := "BININSPECT_PCLNTAB_FIXTURE=" + suiteDir + "/testdata/pclntab_fixture"

	t.Run("bazel runner sets bininspect fixture path", func(t *testing.T) {
		got := packageEnvVars("pkg/network/go/bininspect", suiteDir, base, true)
		want := []string{"DD_SYSTEM_PROBE_BPF_DIR=/opt/bpf", wantFixture}
		if !slices.Equal(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
		if len(base) != 1 {
			t.Fatalf("base env slice was mutated: %v", base)
		}
	})

	t.Run("bazel runner preserves explicit override", func(t *testing.T) {
		override := []string{"DD_SYSTEM_PROBE_BPF_DIR=/opt/bpf", "BININSPECT_PCLNTAB_FIXTURE=/custom/fixture"}
		got := packageEnvVars("pkg/network/go/bininspect", suiteDir, override, true)
		if !slices.Equal(got, override) {
			t.Fatalf("got %v, want %v", got, override)
		}
	})

	t.Run("bazel runner skips other packages", func(t *testing.T) {
		got := packageEnvVars("pkg/network/usm", "/opt/kmt-ramfs/system-probe-tests/pkg/network/usm", base, true)
		if !slices.Equal(got, base) {
			t.Fatalf("got %v, want %v", got, base)
		}
	})

	t.Run("legacy runner does not set fixture env", func(t *testing.T) {
		got := packageEnvVars("pkg/network/go/bininspect", suiteDir, base, false)
		if !slices.Equal(got, base) {
			t.Fatalf("got %v, want %v", got, base)
		}
	})
}
