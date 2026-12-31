// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && bpf

package fentry

import (
	"errors"
	"testing"

	manager "github.com/DataDog/ebpf-manager"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	ddebpf "github.com/DataDog/datadog-agent/pkg/ebpf"
	"github.com/DataDog/datadog-agent/pkg/ebpf/bytecode"
	ddfeatures "github.com/DataDog/datadog-agent/pkg/ebpf/features"
	"github.com/DataDog/datadog-agent/pkg/network/config"
)

// An invalid socket-counters option falls back to its default instead of failing the fentry tracer.
func TestSocketCountersModes(t *testing.T) {
	tests := []struct {
		name            string
		sent, recv, pid string
		wantSent        uint64
		wantRecv        uint64
		wantPid         uint64
	}{
		{"defaults", "", "", "", socketCountersSentApp, socketCountersRecvApp, socketCountersPidConnect},
		{"explicit", "acked", "received", "closer", socketCountersSentAcked, socketCountersRecvReceived, socketCountersPidCloser},
		{"wire", "sent", "app", "connect", socketCountersSentWire, socketCountersRecvApp, socketCountersPidConnect},
		{"invalid", "bogus", "bogus", "bogus", socketCountersSentApp, socketCountersRecvApp, socketCountersPidConnect},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &config.Config{TCPSocketCountersSentBytes: tt.sent, TCPSocketCountersRecvBytes: tt.recv, TCPSocketCountersPid: tt.pid}
			sent, recv := socketCountersModes(c)
			assert.Equal(t, tt.wantSent, sent)
			assert.Equal(t, tt.wantRecv, recv)
			assert.Equal(t, tt.wantPid, socketCountersPidMode(c))
		})
	}
}

// A load that fails with socket counters, e.g. the verifier rejecting their programs, is retried with the syscall
// probes instead of failing the fentry tracer.
func TestLoadTracerRetriesWithoutSocketCounters(t *testing.T) {
	if err := ddfeatures.SupportsFentry("tcp_recvmsg"); err != nil {
		t.Skipf("fentry not supported: %s", err)
	}
	if err := SocketCountersSupported(); err != nil {
		t.Skipf("socket counters not supported: %s", err)
	}
	prevInit := fentryTracerInit
	t.Cleanup(func() { fentryTracerInit = prevInit })

	var sources []string
	fentryTracerInit = func(_ bytecode.AssetReader, _ manager.Options, c *config.Config, _ *ddebpf.Manager) (func(), error) {
		sources = append(sources, c.TCPStatsSource)
		if c.TCPSocketCountersEnabled() {
			return nil, errors.New("load program sk_counters_tcp_close: permission denied")
		}
		return nil, nil
	}

	cfg := config.New()
	cfg.EnableFentry = true
	cfg.TCPStatsSource = config.TCPStatsSourceSocketCounters
	_, _, err := LoadTracer(cfg, manager.Options{}, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{config.TCPStatsSourceSocketCounters, config.TCPStatsSourceSyscallProbes}, sources)
	assert.Equal(t, config.TCPStatsSourceSocketCounters, cfg.TCPStatsSource, "the caller's config is left as is")

	// the default mode keeps its error, after a single load
	sources = nil
	loadErr := errors.New("load program tcp_close: permission denied")
	fentryTracerInit = func(_ bytecode.AssetReader, _ manager.Options, c *config.Config, _ *ddebpf.Manager) (func(), error) {
		sources = append(sources, c.TCPStatsSource)
		return nil, loadErr
	}
	cfg = config.New()
	cfg.EnableFentry = true
	cfg.TCPStatsSource = config.TCPStatsSourceSyscallProbes
	_, _, err = LoadTracer(cfg, manager.Options{}, nil)
	require.ErrorIs(t, err, loadErr)
	assert.Equal(t, []string{config.TCPStatsSourceSyscallProbes}, sources)
}
