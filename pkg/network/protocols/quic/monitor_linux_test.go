// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && bpf && test

package quic

import (
	"os"
	"slices"
	"testing"
	"time"
	"unsafe"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/rlimit"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/ebpf/maps"
	netebpf "github.com/DataDog/datadog-agent/pkg/network/ebpf"
	"github.com/DataDog/datadog-agent/pkg/network/protocols"
)

// newTestMonitor returns a Monitor over standalone maps, without a perf reader, following at most maxDTLSFlows DTLS
// handshakes.
func newTestMonitor(t *testing.T, maxDTLSFlows int) *Monitor {
	if os.Geteuid() != 0 {
		t.Skip("creating eBPF maps requires root")
	}
	require.NoError(t, rlimit.RemoveMemlock())
	return &Monitor{
		tags:       newTestMap[netebpf.ConnTuple, netebpf.TLSTagsWrapper](t),
		protocols:  newTestMap[netebpf.ConnTuple, netebpf.ProtocolStackWrapper](t),
		budget:     newTestMap[netebpf.ConnTuple, netebpf.QUICFlowBudget](t),
		written:    make(map[netebpf.ConnTuple]sharedEntries),
		maxWritten: 64,
		tracker:    NewTracker[netebpf.ConnTuple](maxFlows, flowIdle),
		dtls:       NewDTLSTracker[netebpf.ConnTuple](maxDTLSFlows, flowIdle),
	}
}

func newTestMap[K, V any](t *testing.T) *maps.GenericMap[K, V] {
	m, err := maps.NewGenericMap[K, V](&ebpf.MapSpec{Type: ebpf.Hash, MaxEntries: 64})
	require.NoError(t, err)
	t.Cleanup(func() { m.Map().Close() })
	return m
}

func testTuple(sport uint16) netebpf.ConnTuple {
	return netebpf.ConnTuple{Saddr_l: 0x0100007f, Daddr_l: 0x0100007f, Sport: sport, Dport: 4433, Metadata: 2}
}

// handleDatagram feeds the monitor a datagram of the flow key as the kernel copies it.
func handleDatagram(m *Monitor, key netebpf.ConnTuple, flipped bool, payload []byte) {
	ev := netebpf.QUICInitialEvent{Tup: key, Len: uint32(len(payload))}
	if flipped {
		ev.Flipped = 1
	}
	header := unsafe.Slice((*byte)(unsafe.Pointer(&ev)), netebpf.SizeofQUICInitialEvent)
	m.handle(slices.Concat(header, payload), time.Now())
}

// markedDone reports whether the flow's budget entry tells the kernel to stop copying it.
func markedDone(m *Monitor, key netebpf.ConnTuple) bool {
	var b netebpf.QUICFlowBudget
	if m.budget.Lookup(&key, &b) != nil {
		return false
	}
	return b.Client_count == flowDone && b.Server_count == flowDone
}

func TestMonitorTagsDTLS(t *testing.T) {
	m := newTestMonitor(t, 4)
	c := DTLSCaptures[0]
	key := testTuple(50000)
	for _, d := range DTLSCapture(t, c.Name) {
		handleDatagram(m, key, !d.FromClient, d.Payload)
	}
	var tags netebpf.TLSTagsWrapper
	require.NoError(t, m.tags.Lookup(&key, &tags))
	assert.Equal(t, c.Tags.ChosenVersion, tags.Info.Chosen_version)
	assert.Equal(t, c.Tags.CipherSuite, tags.Info.Cipher_suite)
	assert.Equal(t, c.Tags.OfferedVersions, tags.Info.Offered_versions)
	assert.Equal(t, c.Tags.KeyExchangeGroup, tags.Info.Key_exchange_group)
	var stack netebpf.ProtocolStackWrapper
	require.NoError(t, m.protocols.Lookup(&key, &stack))
	assert.Equal(t, protocols.FromProtocolType(protocols.TLS), stack.Stack.Encryption)
	assert.True(t, markedDone(m, key))
}

// A hello that can't be read gets the flow marked done, so the kernel stops copying it.
func TestMonitorMarksFailedDTLSDone(t *testing.T) {
	m := newTestMonitor(t, 4)
	key := testTuple(50001)
	handleDatagram(m, key, false, dtlsFragment(handshakeClientHello, maxDTLSMessage+1, 0, make([]byte, 100)))
	assert.True(t, markedDone(m, key))
	var tags netebpf.TLSTagsWrapper
	assert.Error(t, m.tags.Lookup(&key, &tags))
}

// An evicted flow is marked done on its next datagram, instead of starting again.
func TestMonitorMarksEvictedDTLSDone(t *testing.T) {
	m := newTestMonitor(t, 1)
	evicted, kept := testTuple(50002), testTuple(50003)
	partial := dtlsFragment(handshakeClientHello, 200, 0, make([]byte, 100))
	handleDatagram(m, evicted, false, partial)
	handleDatagram(m, kept, false, partial)
	assert.False(t, markedDone(m, evicted))
	assert.False(t, markedDone(m, kept))
	assert.Equal(t, 1, m.dtls.Len())

	handleDatagram(m, evicted, false, dtlsFragment(handshakeClientHello, 200, 100, make([]byte, 100)))
	assert.True(t, markedDone(m, evicted))
	assert.False(t, markedDone(m, kept))
	assert.Equal(t, 1, m.dtls.Len())
}
