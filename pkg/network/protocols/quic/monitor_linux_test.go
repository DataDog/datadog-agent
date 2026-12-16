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

	manager "github.com/DataDog/ebpf-manager"
	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/rlimit"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	ddebpf "github.com/DataDog/datadog-agent/pkg/ebpf"
	"github.com/DataDog/datadog-agent/pkg/ebpf/maps"
	"github.com/DataDog/datadog-agent/pkg/network/config"
	netebpf "github.com/DataDog/datadog-agent/pkg/network/ebpf"
	"github.com/DataDog/datadog-agent/pkg/network/ebpf/probes"
	"github.com/DataDog/datadog-agent/pkg/network/protocols"
)

// newTestMonitor returns a Monitor over standalone maps, without a perf reader, following at most maxDTLSFlows DTLS
// handshakes.
func newTestMonitor(t *testing.T, maxDTLSFlows int) *Monitor {
	if os.Geteuid() != 0 {
		t.Skip("creating eBPF maps requires root")
	}
	require.NoError(t, rlimit.RemoveMemlock())
	clock, err := newKtimeClock()
	require.NoError(t, err)
	return &Monitor{
		tags:       newTestMap[netebpf.ConnTuple, netebpf.TLSTagsWrapper](t),
		protocols:  newTestMap[netebpf.ConnTuple, netebpf.ProtocolStackWrapper](t),
		budget:     newTestMap[netebpf.ConnTuple, netebpf.QUICFlowBudget](t),
		written:    make(map[netebpf.ConnTuple]sharedEntries),
		maxWritten: 64,
		tracker:    NewTracker[netebpf.ConnTuple](maxFlows, flowIdle),
		dtls:       NewDTLSTracker[netebpf.ConnTuple](maxDTLSFlows, flowIdle),
		clock:      clock,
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

// An evicted flow is marked done as soon as it is evicted, so the kernel doesn't copy a hello it retransmits after
// the tracker forgot it finished.
func TestMonitorMarksEvictedDTLSDone(t *testing.T) {
	m := newTestMonitor(t, 1)
	evicted, kept := testTuple(50002), testTuple(50003)
	partial := dtlsFragment(handshakeClientHello, 200, 0, make([]byte, 100))
	handleDatagram(m, evicted, false, partial)
	assert.False(t, markedDone(m, evicted))
	handleDatagram(m, kept, false, partial)
	assert.True(t, markedDone(m, evicted))
	assert.False(t, markedDone(m, kept))
	assert.Equal(t, 1, m.dtls.Len())
}

// A flow over the monitor's share of the connection maps is forgotten and marked done, not tagged.
func TestMonitorSharedMapsFullDTLS(t *testing.T) {
	m := newTestMonitor(t, 4)
	m.maxWritten = 0
	key := testTuple(50004)
	for _, d := range DTLSCapture(t, DTLSCaptures[0].Name) {
		handleDatagram(m, key, !d.FromClient, d.Payload)
		if markedDone(m, key) {
			break
		}
	}
	assert.True(t, markedDone(m, key))
	assert.Zero(t, m.dtls.Len())
	var tags netebpf.TLSTagsWrapper
	assert.Error(t, m.tags.Lookup(&key, &tags))
	var stack netebpf.ProtocolStackWrapper
	assert.Error(t, m.protocols.Lookup(&key, &stack))
}

// TestKtimeClock checks that the clock converts time.Now readings to CLOCK_MONOTONIC time, which bpf_ktime_get_ns reads.
func TestKtimeClock(t *testing.T) {
	clock, err := newKtimeClock()
	require.NoError(t, err)
	before, err := ddebpf.NowNanoseconds()
	require.NoError(t, err)
	got := clock.at(time.Now())
	after, err := ddebpf.NowNanoseconds()
	require.NoError(t, err)
	// the readings in newKtimeClock are a few hundred nanoseconds apart
	slack := time.Millisecond.Nanoseconds()
	assert.GreaterOrEqual(t, got, before-slack)
	assert.LessOrEqual(t, got, after+slack)
}

// TestMapSpecEditors checks that the maps whose types older kernels can't create get them only for a tracer that loads
// the QUIC program, including when an earlier loader attempt that did shares the editors.
func TestMapSpecEditors(t *testing.T) {
	o := &manager.Options{MapSpecEditors: map[string]manager.MapSpecEditor{}}
	AddConstants(o, &config.Config{EnableQUICTLSTags: true, MaxTrackedConnections: 65536})
	assert.Equal(t, ebpf.LRUHash, o.MapSpecEditors[probes.QUICFlowBudgetMap].Type)
	assert.Equal(t, ebpf.PerCPUArray, o.MapSpecEditors[probes.QUICSkippedMap].Type)
	ShrinkMaps(o)
	assert.Equal(t, ebpf.Hash, o.MapSpecEditors[probes.QUICFlowBudgetMap].Type)
	assert.Equal(t, ebpf.Array, o.MapSpecEditors[probes.QUICSkippedMap].Type)
}

// TestBudgetEntries checks that the budget map is sized for each protocol on, since their flows share it.
func TestBudgetEntries(t *testing.T) {
	perProtocol := max(minBudgetEntries, 256*onlineCPUs())
	for _, tt := range []struct {
		quic, dtls bool
		want       int
	}{
		{true, false, perProtocol},
		{false, true, perProtocol},
		{true, true, 2 * perProtocol},
	} {
		c := &config.Config{EnableQUICTLSTags: tt.quic, EnableDTLSTLSTags: tt.dtls}
		assert.Equal(t, tt.want, budgetEntries(c), "quic %v, dtls %v", tt.quic, tt.dtls)
	}
}

// Each protocol's new flows per second limit is lower for small connection maps, halved when both protocols are on,
// and at least 1.
func TestNewFlowsPerSecond(t *testing.T) {
	for _, tt := range []struct {
		name        string
		connections uint32
		quic, dtls  bool
		want        uint64
	}{
		{"default map, QUIC", 65536, true, false, NewFlowsPerSecond},
		{"default map, DTLS", 65536, false, true, NewFlowsPerSecond},
		{"default map, both", 65536, true, true, NewFlowsPerSecond / 2},
		{"small map, QUIC", 6400, true, false, 100},
		{"small map, both", 6400, true, true, 50},
		{"tiny map, DTLS", 32, false, true, 1},
		{"tiny map, both", 64, true, true, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := &config.Config{MaxTrackedConnections: tt.connections, EnableQUICTLSTags: tt.quic, EnableDTLSTLSTags: tt.dtls}
			assert.Equal(t, tt.want, newFlowsPerSecond(c))
		})
	}
}
