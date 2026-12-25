// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && bpf

package fentry

import (
	"fmt"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/asm"
	"github.com/cilium/ebpf/features"

	ddfeatures "github.com/DataDog/datadog-agent/pkg/ebpf/features"
	"github.com/DataDog/datadog-agent/pkg/network/config"
	"github.com/DataDog/datadog-agent/pkg/util/funcs"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// sent_bytes and recv_bytes semantics in socket-counters mode; must match tracer/sk-counters.h
const (
	socketCountersSentApp   = 0
	socketCountersSentAcked = 1
	socketCountersSentWire  = 2

	socketCountersRecvApp      = 0
	socketCountersRecvReceived = 1

	socketCountersPidConnect = 0
	socketCountersPidCloser  = 1
)

// SocketCountersSupported returns nil when the kernel supports the fentry tracer's socket-counters mode:
// sk_storage maps used from tracing programs (5.11), iter/task_file (5.8) for pre-existing sockets and
// iter/bpf_sk_storage_map (5.9) for the per-poll sync
var SocketCountersSupported = funcs.MemoizeNoError(func() error {
	if err := features.HaveMapType(ebpf.SkStorage); err != nil {
		return fmt.Errorf("sk_storage maps: %w", err)
	}
	for _, h := range []asm.BuiltinFunc{asm.FnSkStorageGet, asm.FnSkStorageDelete, asm.FnSkcToTcpSock} {
		if err := ddfeatures.HaveHelperInFentry(h); err != nil {
			return fmt.Errorf("helper %s in fentry programs: %w", h, err)
		}
	}
	if err := ddfeatures.HaveIteratorType("task_file"); err != nil {
		return fmt.Errorf("iter/task_file: %w", err)
	}
	if err := haveMapIterator("bpf_sk_storage_map"); err != nil {
		return fmt.Errorf("iter/bpf_sk_storage_map: %w", err)
	}
	return nil
})

// haveMapIterator loads a trivial iterator program for a map iterator type. Unlike
// ddfeatures.HaveIteratorType it doesn't attach it, since attaching a map iterator needs a map.
func haveMapIterator(iteratorType string) error {
	prog, err := ebpf.NewProgramWithOptions(&ebpf.ProgramSpec{
		Type:       ebpf.Tracing,
		AttachType: ebpf.AttachTraceIter,
		AttachTo:   iteratorType,
		Instructions: asm.Instructions{
			asm.LoadImm(asm.R0, 0, asm.DWord),
			asm.Return(),
		},
		License: "GPL",
	}, ebpf.ProgramOptions{LogDisabled: true})
	if err != nil {
		return err
	}
	return prog.Close()
}

// useSocketCounters reports whether socket-counters mode is configured and supported, logging why when
// it is configured but can't be used
func useSocketCounters(c *config.Config) bool {
	if !c.TCPSocketCountersEnabled() {
		if src := c.TCPStatsSource; src != "" && src != config.TCPStatsSourceSyscallProbes {
			log.Warnf("invalid network_config.tcp_stats_source %q; using %s", src, config.TCPStatsSourceSyscallProbes)
		}
		return false
	}
	if !c.CollectTCPv4Conns && !c.CollectTCPv6Conns {
		return false
	}
	if err := SocketCountersSupported(); err != nil {
		log.Warnf("network_config.tcp_stats_source is %s, but the kernel doesn't support it (%s); using %s", config.TCPStatsSourceSocketCounters, err, config.TCPStatsSourceSyscallProbes)
		return false
	}
	return true
}

// withoutSocketCounters returns a copy of c that uses the syscall probes, for a retry after the tracer failed to load
// with socket counters
func withoutSocketCounters(c *config.Config, loadErr error) *config.Config {
	log.Warnf("fentry tracer failed to load with network_config.tcp_stats_source: %s (%s); retrying with %s", config.TCPStatsSourceSocketCounters, loadErr, config.TCPStatsSourceSyscallProbes)
	fallback := *c
	fallback.TCPStatsSource = config.TCPStatsSourceSyscallProbes
	return &fallback
}

// socketCountersPidMode returns the tcp_socket_counters_pid mode. An invalid value warns and uses the default
// rather than failing the tracer.
func socketCountersPidMode(c *config.Config) uint64 {
	switch c.TCPSocketCountersPid {
	case "", "connect":
		return socketCountersPidConnect
	case "closer":
		return socketCountersPidCloser
	default:
		log.Warnf("invalid network_config.tcp_socket_counters_pid %q; using connect", c.TCPSocketCountersPid)
		return socketCountersPidConnect
	}
}

// socketCountersModes returns the tcp_socket_counters_sent_bytes and _recv_bytes modes. An invalid value warns
// and uses the default rather than failing the tracer.
func socketCountersModes(c *config.Config) (sent, recv uint64) {
	switch c.TCPSocketCountersSentBytes {
	case "", "app":
		sent = socketCountersSentApp
	case "acked":
		sent = socketCountersSentAcked
	case "sent":
		sent = socketCountersSentWire
	default:
		log.Warnf("invalid network_config.tcp_socket_counters_sent_bytes %q; using app", c.TCPSocketCountersSentBytes)
		sent = socketCountersSentApp
	}
	switch c.TCPSocketCountersRecvBytes {
	case "", "app":
		recv = socketCountersRecvApp
	case "received":
		recv = socketCountersRecvReceived
	default:
		log.Warnf("invalid network_config.tcp_socket_counters_recv_bytes %q; using app", c.TCPSocketCountersRecvBytes)
		recv = socketCountersRecvApp
	}
	return sent, recv
}
