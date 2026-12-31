// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux

package ss

import (
	"context"
	"errors"
	"syscall"

	"github.com/DataDog/datadog-agent/pkg/rshell/builtins"
	"github.com/DataDog/datadog-agent/pkg/rshell/builtins/internal/procnetsocket"
	"github.com/DataDog/datadog-agent/pkg/rshell/builtins/internal/procpath"
)

// ProcPath is the proc filesystem root used to locate /proc/net/* files.
// It is a package-level variable so tests can point it at a synthetic directory
// instead of the real /proc.
//
// Concurrency contract: this variable is written only in tests and is never
// mutated by production code after package initialization. Test code that
// mutates ProcPath must hold a test-package-level mutex for the duration of
// the test to prevent data races between concurrent test goroutines.
var ProcPath = procpath.Default

// run is the Linux implementation. It reads socket state from /proc/net/.
func run(ctx context.Context, callCtx *builtins.CallContext, opts options) builtins.Result {
	if opts.summary {
		return runSummary(ctx, callCtx)
	}

	var entries []socketEntry
	var firstErr error

	collect := func(fn func(context.Context, string) ([]procnetsocket.SocketEntry, error), optionalIPv6 bool) {
		if firstErr != nil {
			return
		}
		got, err := fn(ctx, ProcPath)
		if err != nil {
			// Kernels without IPv6 support may omit tcp6 and udp6 entirely.
			if optionalIPv6 && errors.Is(err, syscall.ENOENT) {
				return
			}
			firstErr = err
			return
		}
		for _, e := range got {
			entries = append(entries, toSocketEntry(e))
		}
	}

	if opts.showTCP {
		if !opts.ipv6Only {
			collect(procnetsocket.ReadTCP4, false)
		}
		if !opts.ipv4Only {
			collect(procnetsocket.ReadTCP6, true)
		}
	}
	if opts.showUDP {
		if !opts.ipv6Only {
			collect(procnetsocket.ReadUDP4, false)
		}
		if !opts.ipv4Only {
			collect(procnetsocket.ReadUDP6, true)
		}
	}
	if opts.showUnix {
		collect(procnetsocket.ReadUnix, false)
	}

	if firstErr != nil {
		callCtx.Errf("ss: %v\n", firstErr)
		return builtins.Result{Code: 1}
	}

	// Filter entries and print.
	printHeader(callCtx, opts)
	for _, e := range entries {
		if filterEntry(opts, e) {
			printEntry(callCtx, opts, e)
		}
	}
	return builtins.Result{}
}

// runSummary reads /proc/net/sockstat, optional /proc/net/sockstat6, and
// /proc/net/snmp to print iproute2-compatible ss -s output.
func runSummary(ctx context.Context, callCtx *builtins.CallContext) builtins.Result {
	s4, err := procnetsocket.ReadSockstat(ctx, ProcPath)
	if err != nil {
		callCtx.Errf("ss: %v\n", err)
		return builtins.Result{Code: 1}
	}
	s6, err := procnetsocket.ReadSockstat6(ctx, ProcPath)
	if err != nil && !errors.Is(err, syscall.ENOENT) {
		callCtx.Errf("ss: %v\n", err)
		return builtins.Result{Code: 1}
	}
	estab, err := procnetsocket.ReadSNMPTCPCurrEstab(ctx, ProcPath)
	if err != nil {
		callCtx.Errf("ss: %v\n", err)
		return builtins.Result{Code: 1}
	}
	tcpInUse := s4.TCPInUse + s6.TCPInUse
	printSummary(callCtx, summaryStats{
		totalSockets: s4.TotalSockets,
		tcpTotal:     s4.TCPAlloc + s4.TCPTimeWait,
		tcpEstab:     estab,
		tcpClosed:    s4.TCPAlloc - (tcpInUse - s4.TCPTimeWait),
		tcpOrphans:   s4.TCPOrphan,
		tcpTimeWait:  s4.TCPTimeWait,
		tcp4InUse:    s4.TCPInUse,
		tcp6InUse:    s6.TCPInUse,
		udp4:         s4.UDPInUse,
		udp6:         s6.UDPInUse,
		raw4:         s4.RAWInUse,
		raw6:         s6.RAWInUse,
		frag4:        s4.FRAGInUse,
		frag6:        s6.FRAGInUse,
	})
	return builtins.Result{}
}

// toSocketEntry converts a procnetsocket.SocketEntry to the ss-internal
// socketEntry type.
func toSocketEntry(e procnetsocket.SocketEntry) socketEntry {
	kind := sockTCP4
	switch e.Kind {
	case procnetsocket.KindTCP6:
		kind = sockTCP6
	case procnetsocket.KindUDP4:
		kind = sockUDP4
	case procnetsocket.KindUDP6:
		kind = sockUDP6
	case procnetsocket.KindUnix:
		kind = sockUnix
	}
	return socketEntry{
		kind:        kind,
		state:       e.State,
		recvQ:       e.RecvQ,
		sendQ:       e.SendQ,
		localAddr:   e.LocalAddr,
		localPort:   e.LocalPort,
		peerAddr:    e.PeerAddr,
		peerPort:    e.PeerPort,
		uid:         e.UID,
		inode:       e.Inode,
		hasExtended: e.HasExtended,
	}
}
