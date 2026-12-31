// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && nvml && test

package platformtest

import (
	"testing"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/stretchr/testify/require"

	ddnvml "github.com/DataDog/datadog-agent/pkg/gpu/safenvml"
	safenvmltestutil "github.com/DataDog/datadog-agent/pkg/gpu/safenvml/testutil"
	"github.com/DataDog/datadog-agent/pkg/gpu/testutil"
	"github.com/DataDog/datadog-agent/pkg/util/kernel"
)

// Replayed is a platform being served to the code under test.
type Replayed struct {
	// Platform is the platform as served, mutators applied. The one passed
	// to Replay is not changed.
	Platform *Platform
	// NVML is the mock answering NVML; nil when Mokka does.
	NVML *testutil.MockNVML
	// SysRoot and ProcRoot are the fixture roots behind HOST_SYS and
	// HOST_PROC.
	SysRoot  string
	ProcRoot string
}

// Replay serves p, with the mutators applied, until the end of the test: NVML
// through the temporary SetupMockNVML backend (replay_mock.go; will switch to
// Mokka once AXT-202 closes its remaining fidelity gaps), /sys behind HOST_SYS
// and safenvml's PCI reader, and /proc behind HOST_PROC through
// kernel.WithFakeProcFS. It changes process-wide state, so tests that replay
// must not run in parallel.
func Replay(tb testing.TB, p *Platform, mutators ...Mutator) *Replayed {
	tb.Helper()
	p, err := Apply(p, mutators...)
	require.NoError(tb, err)

	r := replayFiles(tb, p)
	r.NVML = safenvmltestutil.SetupMockNVML(tb, NVMLOptions(p)...)
	// SetupMockNVML points safenvml's PCI reader at an empty directory; serve
	// the platform's tree instead.
	ddnvml.WithMockPCISysfs(tb, r.SysRoot)
	return r
}

// ReplayMokka serves p like Replay, but answers NVML through Mokka's Go engine
// in-process. Mokka answers MokkaAnswers(p), not p.
func ReplayMokka(tb testing.TB, p *Platform, mutators ...Mutator) *Replayed {
	tb.Helper()
	p, err := Apply(p, mutators...)
	require.NoError(tb, err)

	r := replayFiles(tb, MokkaAnswers(p))
	r.NVML = safenvmltestutil.SetupMockNVML(tb, mokkaNVMLOptions(tb, p)...)
	ddnvml.WithMockPCISysfs(tb, r.SysRoot)
	return r
}

func replayFiles(tb testing.TB, p *Platform) *Replayed {
	tb.Helper()
	r := &Replayed{Platform: p, SysRoot: tb.TempDir(), ProcRoot: tb.TempDir()}
	require.NoError(tb, p.Sys.WriteTo(r.SysRoot))
	require.NoError(tb, p.Proc.WriteTo(r.ProcRoot))

	// Register before WithFakeProcFS and Setenv so LIFO cleanup resets the
	// caches after HOST_PROC and HOST_SYS are restored.
	tb.Cleanup(kernel.ResetProcSysRootCachesForTest)
	kernel.WithFakeProcFS(tb, r.ProcRoot)
	tb.Setenv("HOST_SYS", r.SysRoot)
	kernel.ResetProcSysRootCachesForTest()
	return r
}

func archName(arch nvml.DeviceArchitecture) string {
	for _, name := range []string{"kepler", "maxwell", "pascal", "volta", "turing", "ampere", "hopper", "ada", "blackwell"} {
		if a, _, _ := testutil.ArchNameToNVML(name); a == arch {
			return name
		}
	}
	return ""
}
