// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build darwin

package connection

import (
	"bytes"
	"sync"

	"github.com/google/gopacket/layers"

	"github.com/DataDog/datadog-agent/pkg/network"
	"github.com/DataDog/datadog-agent/pkg/network/protocols"
	tlstags "github.com/DataDog/datadog-agent/pkg/network/protocols/tls"
	"github.com/DataDog/datadog-agent/pkg/network/tracer/connection/ebpfless"
)

type darwinPacketAnalysis struct {
	direction      network.ConnectionDirection
	retransmits    uint32
	reset          bool
	handshakeSeen  bool
	protocolStack  protocols.Stack
	tlsTags        tlstags.Tags
	prefixTruncate bool
}

type darwinPacketFlowState struct {
	direction network.ConnectionDirection
	sentSeq   ebpfless.SentSeqTracker

	sawSynAck        bool
	established      bool
	failureLatched   bool
	retransmits      uint32
	captureTruncated bool

	outgoingPrefix ebpfless.PrefixAssembler
	incomingPrefix ebpfless.PrefixAssembler
	protocolStack  protocols.Stack
	tlsTags        tlstags.Tags
	classifyCount  int
}

// darwinPacketAnalyzer derives only packet-owned fields. It intentionally has
// no access to authoritative NStat counters or lifecycle maps.
type darwinPacketAnalyzer struct {
	mu       sync.Mutex
	maxFlows int
	flows    map[uint64]*darwinPacketFlowState
}

func newDarwinPacketAnalyzer(maxFlows int) *darwinPacketAnalyzer {
	return &darwinPacketAnalyzer{
		maxFlows: maxFlows,
		flows:    make(map[uint64]*darwinPacketFlowState, maxFlows),
	}
}

func (a *darwinPacketAnalyzer) process(cookie uint64, outgoing bool, captureTruncated bool, tcp *layers.TCP) darwinPacketAnalysis {
	a.mu.Lock()
	defer a.mu.Unlock()
	state := a.flows[cookie]
	if state == nil {
		if len(a.flows) >= a.maxFlows {
			return darwinPacketAnalysis{}
		}
		state = &darwinPacketFlowState{}
		a.flows[cookie] = state
	}
	state.captureTruncated = state.captureTruncated || captureTruncated

	if tcp.SYN && !tcp.ACK {
		if outgoing {
			state.direction = network.OUTGOING
		} else {
			state.direction = network.INCOMING
		}
	}
	if tcp.SYN && tcp.ACK {
		state.sawSynAck = true
	}
	if tcp.ACK && (state.sawSynAck || len(tcp.Payload) > 0) {
		state.established = true
	}

	accepted := false
	if outgoing {
		nextSeq := ebpfless.CalcNextSeq(tcp, uint16(len(tcp.Payload)))
		if _, _, retransmit := state.sentSeq.Observe(tcp.Seq, nextSeq); retransmit {
			state.retransmits++
		}
		accepted = state.outgoingPrefix.Add(tcp.Seq, tcp.Payload)
	} else {
		accepted = state.incomingPrefix.Add(tcp.Seq, tcp.Payload)
	}

	var reset bool
	if tcp.RST && !state.failureLatched {
		state.failureLatched = true
		reset = true
	}

	if accepted {
		state.classify()
	}
	return darwinPacketAnalysis{
		direction:      state.direction,
		retransmits:    state.retransmits,
		reset:          reset,
		handshakeSeen:  state.established,
		protocolStack:  state.protocolStack,
		tlsTags:        state.tlsTags,
		prefixTruncate: state.captureTruncated || state.outgoingPrefix.Truncated() || state.incomingPrefix.Truncated(),
	}
}

func (a *darwinPacketAnalyzer) remove(cookie uint64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.flows, cookie)
}

func (s *darwinPacketFlowState) classify() {
	s.classifyCount++
	for _, prefix := range [][]byte{s.outgoingPrefix.Bytes(), s.incomingPrefix.Bytes()} {
		stack, tags := classifyDarwinPrefix(prefix)
		s.protocolStack.MergeWith(stack)
		s.tlsTags.MergeWith(tags)
	}
	// An alert counts only on a TLS flow: the other side's prefix must hold a ClientHello.
	if s.protocolStack.Encryption != protocols.TLS {
		s.tlsTags.AlertDescription = 0
	}
}

func classifyDarwinPrefix(prefix []byte) (protocols.Stack, tlstags.Tags) {
	var stack protocols.Stack
	var tags tlstags.Tags
	if len(prefix) == 0 {
		return stack, tags
	}

	if parsed, ok := tlstags.ParseHello(prefix); ok {
		stack.Encryption = protocols.TLS
		tlstags.ParseServerKeyExchange(prefix, &parsed)
		tags.MergeWith(parsed)
	}
	// as the first record from that side, an alert precedes any ServerHello
	if description, ok := tlstags.ParseAlert(prefix); ok {
		tags.AlertDescription = description
	}

	upper := bytes.ToUpper(prefix)
	if bytes.HasPrefix(prefix, []byte("PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n")) ||
		(bytes.HasPrefix(upper, []byte("HTTP/1.1 101")) &&
			bytes.Contains(upper, []byte("UPGRADE: H2C"))) {
		stack.Application = protocols.HTTP2
	} else if isDarwinHTTPPrefix(upper) {
		stack.Application = protocols.HTTP
	}
	return stack, tags
}

func isDarwinHTTPPrefix(prefix []byte) bool {
	if bytes.HasPrefix(prefix, []byte("HTTP/1.")) {
		return true
	}
	for _, method := range []string{"GET ", "POST ", "PUT ", "DELETE ", "HEAD ", "OPTIONS ", "PATCH ", "CONNECT ", "TRACE "} {
		if bytes.HasPrefix(prefix, []byte(method)) {
			return true
		}
	}
	return false
}
