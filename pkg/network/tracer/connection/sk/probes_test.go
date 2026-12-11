// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && bpf

package sk

import (
	"fmt"
	"testing"

	manager "github.com/DataDog/ebpf-manager"
	"github.com/cilium/ebpf/btf"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	ddebpf "github.com/DataDog/datadog-agent/pkg/ebpf"
	"github.com/DataDog/datadog-agent/pkg/network/config"
)

func TestEnabledProgramsInetCskAcceptExit(t *testing.T) {
	cfg := config.New()
	cfg.CollectTCPv4Conns = true
	cfg.CollectTCPv6Conns = true
	cfg.CollectUDPv4Conns = false
	cfg.CollectUDPv6Conns = false

	tests := []struct {
		name        string
		paramCount  int
		lookupErr   error
		wantPre6100 bool
		wantCurrent bool
		wantErrIs   error // nil means the programs must be selected
	}{
		{name: "pre-6.10 signature", paramCount: 4, wantPre6100: true},
		{name: "6.10 signature", paramCount: 2, wantCurrent: true},
		{name: "unknown signature", paramCount: 3, wantErrIs: ErrorUnsupported},
		// a lookup failure or missing kernel BTF must not leave the caller without a
		// tracer: it returns ErrorUnsupported so it falls back to fentry or kprobe
		{name: "ambiguous BTF entry", lookupErr: btf.ErrMultipleMatches, wantErrIs: ErrorUnsupported},
		{name: "kernel BTF unavailable", lookupErr: fmt.Errorf("error loading kernel BTF: %w", assert.AnError), wantErrIs: ErrorUnsupported},
	}

	prev := inetCskAcceptArgCount
	t.Cleanup(func() { inetCskAcceptArgCount = prev })
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inetCskAcceptArgCount = func() (int, error) { return tt.paramCount, tt.lookupErr }
			enabled, err := enabledPrograms(cfg)
			if tt.wantErrIs != nil {
				require.ErrorIs(t, err, tt.wantErrIs)
				return
			}
			require.NoError(t, err)
			_, pre6100 := enabled["inet_csk_accept_exit_pre_6_10_0"]
			_, current := enabled["inet_csk_accept_exit"]
			assert.Equal(t, tt.wantPre6100, pre6100, "inet_csk_accept has %d parameters", tt.paramCount)
			assert.Equal(t, tt.wantCurrent, current, "inet_csk_accept has %d parameters", tt.paramCount)
		})
	}
}

// TestInitSKTracerPropagatesUnsupported checks that the sentinel from enabledPrograms survives
// initSKTracer's wrapping, so newEbpfTracer can recognize it and fall back to the fentry or
// kprobe tracer instead of failing to load any tracer.
func TestInitSKTracerPropagatesUnsupported(t *testing.T) {
	prev := inetCskAcceptArgCount
	t.Cleanup(func() { inetCskAcceptArgCount = prev })
	inetCskAcceptArgCount = func() (int, error) { return 0, btf.ErrMultipleMatches }

	cfg := config.New()
	cfg.CollectTCPv4Conns = true
	cfg.CollectTCPv6Conns = true

	err := initSKTracer(nil, manager.Options{}, cfg, &ddebpf.Manager{})
	require.ErrorIs(t, err, ErrorUnsupported)
	require.ErrorContains(t, err, "invalid probe configuration")
}
