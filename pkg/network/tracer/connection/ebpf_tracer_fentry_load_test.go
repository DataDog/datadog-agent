// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

//go:build linux && bpf

package connection

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/ebpf/ebpftest"
	ebpftelemetry "github.com/DataDog/datadog-agent/pkg/ebpf/telemetry"
	"github.com/DataDog/datadog-agent/pkg/network"
	"github.com/DataDog/datadog-agent/pkg/network/config"
)

// TestFentryTracerLoads loads and starts the real fentry tracer, with the kprobe
// fallback disabled, on hosts where the fentry build mode is supported.
//
// ebpftest decides whether the fentry build mode runs from a probe that only
// attaches one fentry program (tcp_recvmsg). That probe can say yes on a kernel
// where the tracer itself cannot load or attach, for example because a probed
// function has a signature the fentry program selection does not handle or a
// trampoline target fails to attach. Every fentry-mode tracer test would then
// fail, since that mode runs without the kprobe fallback. This test turns that
// case into one failure that names the cause.
func TestFentryTracerLoads(t *testing.T) {
	if !slices.Contains(ebpftest.SupportedBuildModes(), ebpftest.Fentry) {
		t.Skip("fentry build mode is not supported on this host")
	}

	ebpftest.TestBuildMode(t, ebpftest.Fentry, "", func(t *testing.T) {
		// system-probe initializes the eBPF errors collector at startup; without it the telemetry
		// modifier never fills its maps, which hides failures that only happen in production
		ebpftelemetry.NewEBPFErrorsCollector()

		cfg := config.New()
		// the build mode env already sets these; assert them so the test cannot pass via a fallback
		require.True(t, cfg.EnableFentry, "fentry build mode did not enable the fentry tracer")
		require.False(t, cfg.AllowKprobeFallback, "fentry build mode did not disable the kprobe fallback")
		// the SK tracer is tried first; if the environment enables it, the fentry loader never runs
		cfg.EnableSKTracer = false

		tr, err := newEbpfTracer(cfg, nil, options{})
		if tr != nil {
			t.Cleanup(tr.Stop)
		}
		require.NoError(t, err, "the fentry build mode is supported on this host (the ebpftest "+
			"fentry probe passed), but the fentry network tracer failed to load; the error names the "+
			"rejected program or attach target. Fix the tracer for this kernel, or make the ebpftest "+
			"fentry probe exclude it")
		assert.Equal(t, TracerTypeFentry, tr.Type())
		require.NoError(t, tr.Start(func(*network.ConnectionStats) {}), "fentry tracer loaded but failed to attach")
	})
}
