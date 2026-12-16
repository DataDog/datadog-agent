// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package decoder

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math/rand"
	"net/netip"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"

	"github.com/DataDog/datadog-agent/pkg/network/tracer/mesh"
)

func makeTuple(srcIP string, sport uint16, dstIP string, dport uint16, netns uint32) mesh.RawConnTuple {
	s4 := netip.MustParseAddr(srcIP).As4()
	d4 := netip.MustParseAddr(dstIP).As4()
	return mesh.RawConnTuple{
		SaddrL:   uint64(binary.LittleEndian.Uint32(s4[:])),
		DaddrL:   uint64(binary.LittleEndian.Uint32(d4[:])),
		Sport:    sport,
		Dport:    dport,
		Netns:    netns,
		Metadata: 1, // CONN_TYPE_TCP | CONN_V4
	}
}

func encodeHPACK(t *testing.T, enc *hpack.Encoder, buf *bytes.Buffer, headers ...[2]string) []byte {
	t.Helper()
	buf.Reset()
	for _, kv := range headers {
		require.NoError(t, enc.WriteField(hpack.HeaderField{Name: kv[0], Value: kv[1]}))
	}
	return append([]byte(nil), buf.Bytes()...)
}

func buildH2Frames(t *testing.T, fn func(fr *http2.Framer)) []byte {
	t.Helper()
	var buf bytes.Buffer
	fr := http2.NewFramer(&buf, bytes.NewReader(nil))
	fn(fr)
	return buf.Bytes()
}

func dataEvent(tuple mesh.RawConnTuple, proxy mesh.ProxyType, dir mesh.Direction, handle uint64, ts uint64, payload []byte, bound bool) mesh.Event {
	var flags mesh.EventFlags
	if bound {
		flags = mesh.FlagTupleBound
	}
	return mesh.Event{
		Header: mesh.EventHeader{
			TsNs:      ts,
			Tuple:     tuple,
			HandlePtr: handle,
			Pid:       9729,
			Tid:       9730,
			Len:       uint32(len(payload)),
			EventType: mesh.EventTypeData,
			ProxyType: proxy,
			Dir:       dir,
			Flags:     flags,
		},
		Payload: payload,
	}
}

func TestParseForwardedAndBaggage(t *testing.T) {
	src, host := parseForwarded(`for="100.64.69.245:40216";host=sb2-server.sb2-servers.svc.cluster.local, for="10.0.0.1:9999";host=other`)
	assert.Equal(t, "100.64.69.245:40216", src)
	assert.Equal(t, "sb2-server.sb2-servers.svc.cluster.local", host)

	w, ns, cl := parseBaggage("k8s.cluster.name=Kubernetes,k8s.namespace.name=sb2-clients;foo=bar,k8s.workload.name=sb2-client")
	assert.Equal(t, "sb2-client", w)
	assert.Equal(t, "sb2-clients", ns)
	assert.Equal(t, "Kubernetes", cl)
}

func TestHBONEConnectAndBidirectionalBytes(t *testing.T) {
	dec := New(DefaultConfig())
	tuple := makeTuple("100.64.69.245", 40624, "100.64.132.19", 15008, 4026532672)

	var hbuf bytes.Buffer
	henc := hpack.NewEncoder(&hbuf)
	hdrBlock := encodeHPACK(t, henc, &hbuf,
		[2]string{":method", "CONNECT"},
		[2]string{":authority", "100.64.131.20:8080"},
		[2]string{"forwarded", `for="100.64.69.245:51000";host=sb2-server.sb2-servers.svc.cluster.local`},
		[2]string{"baggage", "k8s.cluster.name=Kubernetes,k8s.namespace.name=sb2-clients,k8s.workload.name=sb2-client"},
		[2]string{"traceparent", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"},
	)

	txWire := append(append([]byte(nil), h2Preface...), buildH2Frames(t, func(fr *http2.Framer) {
		require.NoError(t, fr.WriteSettings())
		require.NoError(t, fr.WriteHeaders(http2.HeadersFrameParam{
			StreamID:      1,
			BlockFragment: hdrBlock,
			EndHeaders:    true,
			EndStream:     false,
		}))
		require.NoError(t, fr.WriteData(1, false, []byte("hello-tx-123"))) // 12 bytes
	})...)

	rxWire := buildH2Frames(t, func(fr *http2.Framer) {
		require.NoError(t, fr.WriteData(1, false, []byte("hello-rx-response-456"))) // 21 bytes
	})

	dec.HandleEvent(dataEvent(tuple, mesh.ProxyTypeZtunnel, mesh.DirectionTX, 0x100, 1000, txWire, true))
	dec.HandleEvent(dataEvent(tuple, mesh.ProxyTypeZtunnel, mesh.DirectionRX, 0x200, 2000, rxWire, true))

	// First Drain: tunnel still active, reports delta bytes.
	res1 := dec.Drain(3000)
	require.Len(t, res1.Tunnels, 1)
	tun := res1.Tunnels[0]
	assert.Equal(t, tuple.ToConnKey(), tun.Conn)
	assert.Equal(t, uint32(1), tun.StreamID)
	assert.Equal(t, "100.64.131.20:8080", tun.TunnelDestination)
	assert.Equal(t, "100.64.69.245:51000", tun.OriginalSource)
	assert.Equal(t, "sb2-server.sb2-servers.svc.cluster.local", tun.DestinationService)
	assert.Equal(t, "sb2-client", tun.SourceWorkload)
	assert.Equal(t, "sb2-clients", tun.SourceNamespace)
	assert.Equal(t, "Kubernetes", tun.SourceCluster)
	assert.Equal(t, "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01", tun.Traceparent)
	assert.False(t, tun.Closed)
	assert.Equal(t, uint64(12), tun.BytesSent)
	assert.Equal(t, uint64(21), tun.BytesReceived)

	// More DATA + END_STREAM closes tunnel.
	txMore := buildH2Frames(t, func(fr *http2.Framer) {
		require.NoError(t, fr.WriteData(1, true, []byte("bye!"))) // 4 bytes
	})
	dec.HandleEvent(dataEvent(tuple, mesh.ProxyTypeZtunnel, mesh.DirectionTX, 0x100, 4000, txMore, true))

	res2 := dec.Drain(5000)
	require.Len(t, res2.Tunnels, 1)
	assert.True(t, res2.Tunnels[0].Closed)
	assert.Equal(t, CloseReasonEndStream, res2.Tunnels[0].CloseReason)
	assert.Equal(t, uint64(4), res2.Tunnels[0].BytesSent)
	assert.Equal(t, uint64(0), res2.Tunnels[0].BytesReceived)

	// Next Drain: closed tunnel was drained and removed.
	res3 := dec.Drain(6000)
	assert.Empty(t, res3.Tunnels)
}

func TestHBONEFragmentedContinuationAndLifecycle(t *testing.T) {
	dec := New(DefaultConfig())
	tuple := makeTuple("100.64.132.19", 52288, "100.64.131.20", 15008, 4026532516)

	var hbuf bytes.Buffer
	henc := hpack.NewEncoder(&hbuf)
	hdr1 := encodeHPACK(t, henc, &hbuf,
		[2]string{":method", "CONNECT"},
		[2]string{":authority", "100.64.131.20:8079"},
		[2]string{"forwarded", `for="100.64.69.245:55555";host=sb2-server.sb2-servers.svc.cluster.local`},
	)
	split := len(hdr1) / 2

	hdr3 := encodeHPACK(t, henc, &hbuf,
		[2]string{":method", "CONNECT"},
		[2]string{":authority", "100.64.131.20:8078"},
	)

	wire := append(append([]byte(nil), h2Preface...), buildH2Frames(t, func(fr *http2.Framer) {
		// Stream 1: fragmented HEADERS + CONTINUATION, then RST_STREAM
		require.NoError(t, fr.WriteHeaders(http2.HeadersFrameParam{
			StreamID:      1,
			BlockFragment: hdr1[:split],
			EndHeaders:    false,
		}))
		require.NoError(t, fr.WriteContinuation(1, true, hdr1[split:]))
		require.NoError(t, fr.WriteRSTStream(1, http2.ErrCodeCancel))

		// Stream 3: open, then GOAWAY closes it
		require.NoError(t, fr.WriteHeaders(http2.HeadersFrameParam{
			StreamID:      3,
			BlockFragment: hdr3,
			EndHeaders:    true,
		}))
		require.NoError(t, fr.WriteGoAway(3, http2.ErrCodeNo, nil))
	})...)

	dec.HandleEvent(dataEvent(tuple, mesh.ProxyTypeEnvoy, mesh.DirectionTX, 0xaaa, 1000, wire, true))

	res := dec.Drain(2000)
	require.Len(t, res.Tunnels, 2)
	byStream := map[uint32]TunnelRecord{}
	for _, r := range res.Tunnels {
		byStream[r.StreamID] = r
	}
	assert.Equal(t, "100.64.131.20:8079", byStream[1].TunnelDestination)
	assert.Equal(t, CloseReasonRSTStream, byStream[1].CloseReason)
	assert.Equal(t, "100.64.131.20:8078", byStream[3].TunnelDestination)
	assert.Equal(t, CloseReasonGoAway, byStream[3].CloseReason)
}

func TestZtunnelPreBindTXReplayAndKeyUpdate(t *testing.T) {
	dec := New(DefaultConfig())
	tuple := makeTuple("100.64.69.246", 47498, "100.64.132.19", 15008, 4026532744)

	var hbuf bytes.Buffer
	henc := hpack.NewEncoder(&hbuf)
	hdr1 := encodeHPACK(t, henc, &hbuf,
		[2]string{":method", "CONNECT"},
		[2]string{":authority", "100.64.131.21:8080"},
		[2]string{"baggage", "k8s.workload.name=sb2-client"},
	)
	hdr3 := encodeHPACK(t, henc, &hbuf,
		[2]string{":method", "CONNECT"},
		[2]string{":authority", "100.64.131.21:8079"},
		[2]string{"baggage", "k8s.workload.name=sb2-client"}, // uses HPACK dynamic table entry from hdr1!
	)

	firstRecord := append(append([]byte(nil), h2Preface...), buildH2Frames(t, func(fr *http2.Framer) {
		require.NoError(t, fr.WriteHeaders(http2.HeadersFrameParam{
			StreamID:      1,
			BlockFragment: hdr1,
			EndHeaders:    true,
		}))
	})...)

	// 1. Ztunnel TX call #1 arrives UNBOUND (before kprobe/tcp_sendmsg matches fingerprint).
	dec.HandleEvent(dataEvent(mesh.RawConnTuple{}, mesh.ProxyTypeZtunnel, mesh.DirectionTX, 0x1111, 1000, firstRecord, false))
	assert.Equal(t, 1, dec.Stats().PendingBindHandles)
	assert.Empty(t, dec.Snapshot().Tunnels)

	// 2. EventTypeBind arrives microseconds later -> replays buffered TX call #1!
	dec.HandleEvent(mesh.Event{
		Header: mesh.EventHeader{
			TsNs:      1050,
			Tuple:     tuple,
			HandlePtr: 0x1111,
			Pid:       9729,
			EventType: mesh.EventTypeBind,
			ProxyType: mesh.ProxyTypeZtunnel,
			Dir:       mesh.DirectionTX,
			Flags:     mesh.FlagTupleBound,
		},
	})
	assert.Equal(t, 0, dec.Stats().PendingBindHandles)
	assert.Equal(t, uint64(1), dec.Stats().PreBindReplayed)

	// 3. Simulate TLS 1.3 KeyUpdate: brand-new EVP_AEAD_CTX* (0x2222 != 0x1111), SAME ConnKey!
	//    Because Decoder keys streams by (ConnKey, ProxyType, Dir), HPACK dynamic table stays intact.
	secondRecord := buildH2Frames(t, func(fr *http2.Framer) {
		require.NoError(t, fr.WriteHeaders(http2.HeadersFrameParam{
			StreamID:      3,
			BlockFragment: hdr3,
			EndHeaders:    true,
		}))
	})
	dec.HandleEvent(dataEvent(tuple, mesh.ProxyTypeZtunnel, mesh.DirectionTX, 0x2222, 2000, secondRecord, true))

	// 4. TLS 1.3 close_notify closes both tunnels on this ConnKey.
	dec.HandleEvent(mesh.Event{
		Header: mesh.EventHeader{
			TsNs:      3000,
			Tuple:     tuple,
			HandlePtr: 0x2222,
			Pid:       9729,
			EventType: mesh.EventTypeClose,
			ProxyType: mesh.ProxyTypeZtunnel,
			Dir:       mesh.DirectionTX,
			Flags:     mesh.FlagTupleBound | mesh.FlagCloseNotify,
		},
	})

	res := dec.Drain(4000)
	require.Len(t, res.Tunnels, 2)
	byStream := map[uint32]TunnelRecord{}
	for _, r := range res.Tunnels {
		byStream[r.StreamID] = r
	}
	assert.Equal(t, "100.64.131.21:8080", byStream[1].TunnelDestination)
	assert.Equal(t, "sb2-client", byStream[1].SourceWorkload)
	assert.Equal(t, CloseReasonCloseNotify, byStream[1].CloseReason)
	assert.Equal(t, "100.64.131.21:8079", byStream[3].TunnelDestination)
	assert.Equal(t, "sb2-client", byStream[3].SourceWorkload)
	assert.Equal(t, CloseReasonCloseNotify, byStream[3].CloseReason)
}

func TestZtunnelSocketCloseReason(t *testing.T) {
	dec := New(DefaultConfig())
	tuple := makeTuple("100.64.69.246", 47500, "100.64.132.19", 15008, 4026532744)

	var hbuf bytes.Buffer
	henc := hpack.NewEncoder(&hbuf)
	hdr1 := encodeHPACK(t, henc, &hbuf,
		[2]string{":method", "CONNECT"},
		[2]string{":authority", "100.64.131.21:8080"},
	)
	record := append(append([]byte(nil), h2Preface...), buildH2Frames(t, func(fr *http2.Framer) {
		require.NoError(t, fr.WriteHeaders(http2.HeadersFrameParam{StreamID: 1, BlockFragment: hdr1, EndHeaders: true}))
	})...)
	dec.HandleEvent(dataEvent(tuple, mesh.ProxyTypeZtunnel, mesh.DirectionTX, 0x3333, 1000, record, true))

	// tcp_close on the bound socket, no close_notify.
	dec.HandleEvent(mesh.Event{
		Header: mesh.EventHeader{
			TsNs:      2000,
			Tuple:     tuple,
			HandlePtr: 0x3333,
			Pid:       9729,
			EventType: mesh.EventTypeClose,
			ProxyType: mesh.ProxyTypeZtunnel,
			Dir:       mesh.DirectionTX,
			Flags:     mesh.FlagTupleBound | mesh.FlagSockClose,
		},
	})

	res := dec.Drain(3000)
	require.Len(t, res.Tunnels, 1)
	assert.True(t, res.Tunnels[0].Closed)
	assert.Equal(t, CloseReasonSocketClose, res.Tunnels[0].CloseReason)
}

func sockCloseEvent(tuple mesh.RawConnTuple, handle uint64, dir mesh.Direction, ts uint64) mesh.Event {
	return mesh.Event{
		Header: mesh.EventHeader{
			TsNs:      ts,
			Tuple:     tuple,
			HandlePtr: handle,
			Pid:       9729,
			EventType: mesh.EventTypeClose,
			ProxyType: mesh.ProxyTypeZtunnel,
			Dir:       dir,
			Flags:     mesh.FlagTupleBound | mesh.FlagSockClose,
		},
	}
}

func bindEvent(tuple mesh.RawConnTuple, handle uint64, ts uint64) mesh.Event {
	return mesh.Event{
		Header: mesh.EventHeader{
			TsNs:      ts,
			Tuple:     tuple,
			HandlePtr: handle,
			Pid:       9729,
			EventType: mesh.EventTypeBind,
			ProxyType: mesh.ProxyTypeZtunnel,
			Dir:       mesh.DirectionTX,
			Flags:     mesh.FlagTupleBound,
		},
	}
}

// connectRecord encodes a CONNECT on streamID with enc, prefixed by the h2 preface when first.
func connectRecord(t *testing.T, enc *hpack.Encoder, buf *bytes.Buffer, streamID uint32, authority string, first bool) []byte {
	t.Helper()
	block := encodeHPACK(t, enc, buf,
		[2]string{":method", "CONNECT"},
		[2]string{":authority", authority},
		[2]string{"baggage", "k8s.workload.name=sb2-client"},
	)
	frames := buildH2Frames(t, func(fr *http2.Framer) {
		require.NoError(t, fr.WriteHeaders(http2.HeadersFrameParam{StreamID: streamID, BlockFragment: block, EndHeaders: true}))
	})
	if !first {
		return frames
	}
	return append(append([]byte(nil), h2Preface...), frames...)
}

func tunnelsByConn(res DrainResult, ck mesh.ConnKey) []TunnelRecord {
	var out []TunnelRecord
	for _, r := range res.Tunnels {
		if r.Conn == ck {
			out = append(out, r)
		}
	}
	return out
}

// A seal on a reused handle can race the socket close of its old connection: it is
// emitted unbound, then the old connection's SOCK_CLOSE arrives before the new BIND.
// The kernel stamps the close before unbinding, so the racing seal is stamped later.
func TestZtunnelSockCloseKeepsNextConnPending(t *testing.T) {
	dec := New(DefaultConfig())
	const h = 0x4444
	tupleA := makeTuple("100.64.69.246", 47600, "100.64.132.19", 15008, 4026532744)
	tupleB := makeTuple("100.64.69.246", 47601, "100.64.132.19", 15008, 4026532744)

	var bufA, bufB bytes.Buffer
	encA, encB := hpack.NewEncoder(&bufA), hpack.NewEncoder(&bufB)
	dec.HandleEvent(dataEvent(tupleA, mesh.ProxyTypeZtunnel, mesh.DirectionTX, h, 1000,
		connectRecord(t, encA, &bufA, 1, "100.64.131.21:8080", true), true))

	dec.HandleEvent(dataEvent(mesh.RawConnTuple{}, mesh.ProxyTypeZtunnel, mesh.DirectionTX, h, 2150,
		connectRecord(t, encB, &bufB, 1, "100.64.131.21:9000", true), false))
	dec.HandleEvent(sockCloseEvent(tupleA, h, mesh.DirectionTX, 2100))
	dec.HandleEvent(bindEvent(tupleB, h, 2200))
	for i := uint32(0); i < 5; i++ {
		dec.HandleEvent(dataEvent(tupleB, mesh.ProxyTypeZtunnel, mesh.DirectionTX, h, 3000+uint64(i),
			connectRecord(t, encB, &bufB, 3+2*i, "100.64.131.21:9000", false), true))
	}

	st := dec.Stats()
	assert.Equal(t, uint64(1), st.PreBindReplayed)
	assert.Equal(t, uint64(0), st.H2HPACKResets)

	res := dec.Drain(5000)
	tunA := tunnelsByConn(res, tupleA.ToConnKey())
	require.Len(t, tunA, 1)
	assert.True(t, tunA[0].Closed)
	assert.Equal(t, CloseReasonSocketClose, tunA[0].CloseReason)

	tunB := tunnelsByConn(res, tupleB.ToConnKey())
	require.Len(t, tunB, 6)
	for _, r := range tunB {
		assert.False(t, r.Closed)
		assert.Equal(t, "100.64.131.21:9000", r.TunnelDestination)
		assert.Equal(t, "sb2-client", r.SourceWorkload)
	}
}

// Conn A's first record is pending because its BIND was lost, then A's socket closes.
// The record predates the close, so it must not replay under conn B's tuple when the
// reused handle binds to B.
func TestReviewSockCloseKeepsPreClosePending(t *testing.T) {
	dec := New(DefaultConfig())
	const h = 0x5555
	tupleA := makeTuple("100.64.69.246", 47610, "100.64.132.19", 15008, 4026532744)
	tupleB := makeTuple("100.64.69.246", 47611, "100.64.132.19", 15008, 4026532744)

	var bufA, bufB bytes.Buffer
	encA, encB := hpack.NewEncoder(&bufA), hpack.NewEncoder(&bufB)
	dec.HandleEvent(dataEvent(mesh.RawConnTuple{}, mesh.ProxyTypeZtunnel, mesh.DirectionTX, h, 1000,
		connectRecord(t, encA, &bufA, 1, "100.64.131.21:8080", true), false))
	// A's tuple reached the kernel binding (RX or a later seal), so its close is bound.
	dec.HandleEvent(sockCloseEvent(tupleA, h, mesh.DirectionTX, 2000))
	assert.Equal(t, 0, dec.Stats().PendingBindHandles)
	assert.Equal(t, uint64(1), dec.Stats().PreBindStaleDropped)

	dec.HandleEvent(dataEvent(mesh.RawConnTuple{}, mesh.ProxyTypeZtunnel, mesh.DirectionTX, h, 3000,
		connectRecord(t, encB, &bufB, 1, "100.64.131.21:9000", true), false))
	dec.HandleEvent(bindEvent(tupleB, h, 3100))

	st := dec.Stats()
	assert.Equal(t, uint64(1), st.PreBindReplayed)
	assert.Equal(t, uint64(0), st.H2HPACKResets)

	res := dec.Drain(5000)
	tunB := tunnelsByConn(res, tupleB.ToConnKey())
	require.Len(t, tunB, 1)
	assert.Equal(t, "100.64.131.21:9000", tunB[0].TunnelDestination)
	for _, r := range res.Tunnels {
		assert.NotEqual(t, "100.64.131.21:8080", r.TunnelDestination, "conn A's record replayed under %v", r.Conn)
	}
}

// A record pending from an earlier connection whose close never reached userspace
// (ringbuf drop, LRU eviction, KeyUpdate) must not replay under the next connection.
func TestReviewStalePendingReplaysWithoutSockClose(t *testing.T) {
	dec := New(DefaultConfig())
	const h = 0x7777
	tupleB := makeTuple("100.64.69.246", 47621, "100.64.132.19", 15008, 4026532744)

	var bufA, bufB bytes.Buffer
	encA, encB := hpack.NewEncoder(&bufA), hpack.NewEncoder(&bufB)
	dec.HandleEvent(dataEvent(mesh.RawConnTuple{}, mesh.ProxyTypeZtunnel, mesh.DirectionTX, h, 1_000,
		connectRecord(t, encA, &bufA, 5, "100.64.131.21:8080", true), false))
	dec.HandleEvent(dataEvent(mesh.RawConnTuple{}, mesh.ProxyTypeZtunnel, mesh.DirectionTX, h, 1_000_000_000,
		connectRecord(t, encB, &bufB, 1, "100.64.131.21:9000", true), false))
	dec.HandleEvent(bindEvent(tupleB, h, 1_000_000_100))

	st := dec.Stats()
	assert.Equal(t, uint64(1), st.PreBindReplayed)
	assert.Equal(t, uint64(1), st.PreBindStaleDropped)
	res := dec.Drain(2_000_000_000)
	for _, r := range res.Tunnels {
		assert.NotEqual(t, "100.64.131.21:8080", r.TunnelDestination)
	}
	tunB := tunnelsByConn(res, tupleB.ToConnKey())
	require.Len(t, tunB, 1)
	assert.Equal(t, "100.64.131.21:9000", tunB[0].TunnelDestination)
}

// A handle emptied by a socket close and buffered again must be evicted by its new
// position, not by the slot its earlier buffer left behind.
func TestReviewSockCloseLeavesStaleOrderSlot(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MaxPendingHandles = 2
	dec := New(cfg)
	const h1, h2, h3 = 0x1001, 0x1002, 0x1003
	tupleA := makeTuple("100.64.69.246", 47630, "100.64.132.19", 15008, 4026532744)
	tupleB := makeTuple("100.64.69.246", 47631, "100.64.132.19", 15008, 4026532744)

	var bufA, bufB bytes.Buffer
	encA, encB := hpack.NewEncoder(&bufA), hpack.NewEncoder(&bufB)
	dec.HandleEvent(dataEvent(mesh.RawConnTuple{}, mesh.ProxyTypeZtunnel, mesh.DirectionTX, h1, 1000,
		connectRecord(t, encA, &bufA, 1, "100.64.131.21:8080", true), false))
	dec.HandleEvent(sockCloseEvent(tupleA, h1, mesh.DirectionTX, 2000))
	dec.HandleEvent(dataEvent(mesh.RawConnTuple{}, mesh.ProxyTypeZtunnel, mesh.DirectionTX, h2, 2500, []byte("older"), false))
	dec.HandleEvent(dataEvent(mesh.RawConnTuple{}, mesh.ProxyTypeZtunnel, mesh.DirectionTX, h1, 3000,
		connectRecord(t, encB, &bufB, 1, "100.64.131.21:9000", true), false))
	dec.HandleEvent(dataEvent(mesh.RawConnTuple{}, mesh.ProxyTypeZtunnel, mesh.DirectionTX, h3, 3500, []byte("newest"), false))
	dec.HandleEvent(bindEvent(tupleB, h1, 3600))

	assert.Equal(t, uint64(1), dec.Stats().PreBindReplayed, "h1 (newer than h2) was evicted first")
	assert.Equal(t, uint64(1), dec.Stats().PreBindEvicted)
	assert.Equal(t, 1, dec.Stats().PendingBindHandles)
}

// Pending records on both sides of a socket close: only the later one survives.
func TestZtunnelSockCloseSplitsPending(t *testing.T) {
	dec := New(DefaultConfig())
	const h = 0x6666
	tupleA := makeTuple("100.64.69.246", 47612, "100.64.132.19", 15008, 4026532744)
	tupleB := makeTuple("100.64.69.246", 47613, "100.64.132.19", 15008, 4026532744)

	var bufA, bufB bytes.Buffer
	encA, encB := hpack.NewEncoder(&bufA), hpack.NewEncoder(&bufB)
	dec.HandleEvent(dataEvent(mesh.RawConnTuple{}, mesh.ProxyTypeZtunnel, mesh.DirectionTX, h, 1000,
		connectRecord(t, encA, &bufA, 1, "100.64.131.21:8080", true), false))
	dec.HandleEvent(dataEvent(mesh.RawConnTuple{}, mesh.ProxyTypeZtunnel, mesh.DirectionTX, h, 2100,
		connectRecord(t, encB, &bufB, 1, "100.64.131.21:9000", true), false))
	dec.HandleEvent(sockCloseEvent(tupleA, h, mesh.DirectionTX, 2000))
	assert.Equal(t, 1, dec.Stats().PendingBindHandles)
	dec.HandleEvent(bindEvent(tupleB, h, 2200))

	st := dec.Stats()
	assert.Equal(t, uint64(1), st.PreBindStaleDropped)
	assert.Equal(t, uint64(1), st.PreBindReplayed)
	res := dec.Drain(5000)
	require.Len(t, res.Tunnels, 1)
	assert.Equal(t, tupleB.ToConnKey(), res.Tunnels[0].Conn)
	assert.Equal(t, "100.64.131.21:9000", res.Tunnels[0].TunnelDestination)
}

// tcp_close emits one SOCK_CLOSE per bound slot (TX and RX) for the same socket.
func TestZtunnelSockCloseTXAndRX(t *testing.T) {
	dec := New(DefaultConfig())
	tuple := makeTuple("100.64.69.246", 47602, "100.64.132.19", 15008, 4026532744)

	var buf bytes.Buffer
	enc := hpack.NewEncoder(&buf)
	dec.HandleEvent(dataEvent(tuple, mesh.ProxyTypeZtunnel, mesh.DirectionTX, 0x10, 1000,
		connectRecord(t, enc, &buf, 1, "100.64.131.21:8080", true), true))
	rx := buildH2Frames(t, func(fr *http2.Framer) {
		require.NoError(t, fr.WriteData(1, false, []byte("resp")))
	})
	dec.HandleEvent(dataEvent(tuple, mesh.ProxyTypeZtunnel, mesh.DirectionRX, 0x20, 1500, rx, true))

	dec.HandleEvent(sockCloseEvent(tuple, 0x10, mesh.DirectionTX, 2000))
	dec.HandleEvent(sockCloseEvent(tuple, 0x20, mesh.DirectionRX, 2001))

	st := dec.Stats()
	assert.Equal(t, uint64(2), st.CloseEvents)
	assert.Equal(t, uint64(1), st.TunnelCloses)

	res := dec.Drain(3000)
	require.Len(t, res.Tunnels, 1)
	assert.True(t, res.Tunnels[0].Closed)
	assert.Equal(t, CloseReasonSocketClose, res.Tunnels[0].CloseReason)
	assert.Equal(t, uint64(4), res.Tunnels[0].BytesReceived)
	assert.Empty(t, dec.Drain(4000).Tunnels)
}

// After a SOCK_CLOSE, the same handles bound to a new connection start clean.
func TestZtunnelNewConnAfterSockClose(t *testing.T) {
	dec := New(DefaultConfig())
	tupleA := makeTuple("100.64.69.246", 47603, "100.64.132.19", 15008, 4026532744)
	tupleB := makeTuple("100.64.69.246", 47604, "100.64.132.19", 15008, 4026532744)

	var bufA, bufB bytes.Buffer
	encA, encB := hpack.NewEncoder(&bufA), hpack.NewEncoder(&bufB)
	dec.HandleEvent(dataEvent(tupleA, mesh.ProxyTypeZtunnel, mesh.DirectionTX, 0x10, 1000,
		connectRecord(t, encA, &bufA, 1, "100.64.131.21:8080", true), true))
	dec.HandleEvent(sockCloseEvent(tupleA, 0x10, mesh.DirectionTX, 2000))
	dec.HandleEvent(sockCloseEvent(tupleA, 0x20, mesh.DirectionRX, 2001))

	dec.HandleEvent(dataEvent(tupleB, mesh.ProxyTypeZtunnel, mesh.DirectionTX, 0x10, 3000,
		connectRecord(t, encB, &bufB, 1, "100.64.131.21:9000", true), true))
	dec.HandleEvent(dataEvent(tupleB, mesh.ProxyTypeZtunnel, mesh.DirectionTX, 0x10, 3100,
		connectRecord(t, encB, &bufB, 3, "100.64.131.21:9000", false), true))
	rx := buildH2Frames(t, func(fr *http2.Framer) {
		require.NoError(t, fr.WriteData(3, false, []byte("resp-b")))
	})
	dec.HandleEvent(dataEvent(tupleB, mesh.ProxyTypeZtunnel, mesh.DirectionRX, 0x20, 3200, rx, true))

	assert.Equal(t, uint64(0), dec.Stats().H2HPACKResets)
	res := dec.Drain(4000)
	tunA := tunnelsByConn(res, tupleA.ToConnKey())
	require.Len(t, tunA, 1)
	assert.Equal(t, CloseReasonSocketClose, tunA[0].CloseReason)

	tunB := tunnelsByConn(res, tupleB.ToConnKey())
	require.Len(t, tunB, 2)
	for _, r := range tunB {
		assert.False(t, r.Closed)
		assert.Equal(t, "100.64.131.21:9000", r.TunnelDestination)
		if r.StreamID == 3 {
			assert.Equal(t, uint64(6), r.BytesReceived)
		}
	}
}

func TestH2AlignedAbandonAndMidStreamResync(t *testing.T) {
	dec := New(DefaultConfig())
	tuple := makeTuple("100.64.69.247", 33246, "100.64.132.19", 15008, 4026532814)

	// Mid-stream attach: 5 garbage prefix bytes followed by two valid frames (SETTINGS + HEADERS).
	var hbuf bytes.Buffer
	henc := hpack.NewEncoder(&hbuf)
	hdr := encodeHPACK(t, henc, &hbuf,
		[2]string{":method", "CONNECT"},
		[2]string{":authority", "100.64.131.20:8080"},
	)
	validFrames := buildH2Frames(t, func(fr *http2.Framer) {
		require.NoError(t, fr.WriteSettings())
		require.NoError(t, fr.WriteHeaders(http2.HeadersFrameParam{
			StreamID:      5,
			BlockFragment: hdr,
			EndHeaders:    true,
		}))
	})
	midStream := append([]byte{0xff, 0xee, 0xdd, 0xcc, 0xbb}, validFrames...)
	dec.HandleEvent(dataEvent(tuple, mesh.ProxyTypeZtunnel, mesh.DirectionTX, 0x333, 1000, midStream, true))

	res := dec.Drain(2000)
	require.Len(t, res.Tunnels, 1)
	assert.Equal(t, uint32(5), res.Tunnels[0].StreamID)
	assert.Equal(t, "100.64.131.20:8080", res.Tunnels[0].TunnelDestination)
	assert.GreaterOrEqual(t, dec.Stats().H2Resyncs, uint64(1))

	// Now test preface-aligned stream encountering corrupt frame -> abandons cleanly.
	tuple2 := makeTuple("100.64.69.248", 39264, "100.64.132.19", 15008, 4026532885)
	corrupt := append(append([]byte(nil), h2Preface...), []byte{0xff, 0xff, 0xff, 0xfe, 0x00, 0x80, 0x00, 0x00, 0x01, 0x00}...)
	dec.HandleEvent(dataEvent(tuple2, mesh.ProxyTypeZtunnel, mesh.DirectionTX, 0x444, 3000, corrupt, true))
	assert.Equal(t, uint64(1), dec.Stats().H2StreamAbandons)
}

func TestBoundedMemoryEviction(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MaxTrackedTunnels = 2
	cfg.MaxTrackedStreams = 2
	cfg.MaxPendingHandles = 2
	cfg.MaxTrackedL7Records = 2
	cfg.IdleStreamTTL = 10 * time.Second
	dec := New(cfg)

	tuple := makeTuple("100.64.69.245", 40624, "100.64.132.19", 15008, 1)
	var hbuf bytes.Buffer
	henc := hpack.NewEncoder(&hbuf)

	wire := append(append([]byte(nil), h2Preface...), buildH2Frames(t, func(fr *http2.Framer) {
		for _, sid := range []uint32{1, 3, 5} {
			hb := encodeHPACK(t, henc, &hbuf, [2]string{":method", "CONNECT"}, [2]string{":authority", "10.0.0.1:8080"})
			require.NoError(t, fr.WriteHeaders(http2.HeadersFrameParam{StreamID: sid, BlockFragment: hb, EndHeaders: true}))
		}
	})...)
	dec.HandleEvent(dataEvent(tuple, mesh.ProxyTypeZtunnel, mesh.DirectionTX, 1, 1000, wire, true))

	st := dec.Stats()
	assert.Equal(t, 2, st.ActiveTunnels)
	assert.Equal(t, uint64(1), st.TunnelEvictions)

	// Pending pre-bind handles cap = 2
	for _, h := range []uint64{10, 20, 30} {
		dec.HandleEvent(dataEvent(mesh.RawConnTuple{}, mesh.ProxyTypeZtunnel, mesh.DirectionTX, h, 2000, []byte("abc"), false))
	}
	assert.Equal(t, 2, dec.Stats().PendingBindHandles)
	assert.Equal(t, uint64(1), dec.Stats().PreBindEvicted)

	// Idle stream TTL eviction on Drain: idle by the caller's clock alone is not enough while
	// the decoder has seen no newer traffic.
	later := 1000 + uint64((20 * time.Second).Nanoseconds())
	dec.Drain(later)
	assert.Equal(t, 1, dec.Stats().ActiveStreams)
	// Traffic on another connection 20s later: the first stream is now idle by both clocks.
	tuple2 := makeTuple("100.64.69.246", 40626, "100.64.132.19", 15008, 1)
	dec.HandleEvent(dataEvent(tuple2, mesh.ProxyTypeZtunnel, mesh.DirectionTX, 2, later, h2Preface, true))
	dec.Drain(later)
	assert.Equal(t, 1, dec.Stats().ActiveStreams, "only the stream still seeing frames remains")
	assert.GreaterOrEqual(t, dec.Stats().StreamEvictions, uint64(1))
}

func TestEnvoySidecarL7HTTP1AndHTTP2AndOpaqueTCP(t *testing.T) {
	dec := New(DefaultConfig())

	// 1. SB1 sidecar HTTP/1.1 (port 8080) with two pooled requests + X-Forwarded-For
	tHTTP1 := makeTuple("100.64.6.5", 33112, "100.64.1.68", 8080, 100)
	req1 := "GET /echo?size=10 HTTP/1.1\r\nHost: sb1-server:8080\r\nX-Forwarded-For: 100.64.6.5\r\nTraceparent: 00-aaa-bbb-01\r\nX-Request-Id: req-1\r\n\r\n"
	req2 := "POST /submit HTTP/1.1\r\nHost: sb1-server:8080\r\nX-Forwarded-For: 100.64.6.5\r\nContent-Length: 4\r\n\r\nBODY"
	dec.HandleEvent(dataEvent(tHTTP1, mesh.ProxyTypeEnvoy, mesh.DirectionTX, 0x1, 1000, []byte(req1+req2), true))

	// 2. SB1 sidecar gRPC / HTTP/2 (port 8079)
	tHTTP2 := makeTuple("100.64.6.5", 59928, "100.64.1.68", 8079, 100)
	var hbuf bytes.Buffer
	henc := hpack.NewEncoder(&hbuf)
	grpcHdr := encodeHPACK(t, henc, &hbuf,
		[2]string{":method", "POST"},
		[2]string{":authority", "sb1-server.sb1-servers.svc.cluster.local:8079"},
		[2]string{":path", "/fortio.Echo/Echo"},
		[2]string{"x-forwarded-for", "100.64.6.5"},
		[2]string{"traceparent", "00-ccc-ddd-01"},
		[2]string{"x-request-id", "grpc-1"},
	)
	grpcWire := append(append([]byte(nil), h2Preface...), buildH2Frames(t, func(fr *http2.Framer) {
		require.NoError(t, fr.WriteHeaders(http2.HeadersFrameParam{
			StreamID:      1,
			BlockFragment: grpcHdr,
			EndHeaders:    true,
		}))
	})...)
	dec.HandleEvent(dataEvent(tHTTP2, mesh.ProxyTypeEnvoy, mesh.DirectionTX, 0x2, 2000, grpcWire, true))

	// 3. SB1 sidecar raw TCP (port 8078 socat) -> cleanly bypassed as opaque TCP
	tTCP := makeTuple("100.64.6.5", 47850, "100.64.1.68", 8078, 100)
	dec.HandleEvent(dataEvent(tTCP, mesh.ProxyTypeEnvoy, mesh.DirectionTX, 0x3, 3000, []byte("socat-chat-line-0001-payload\n"), true))
	dec.HandleEvent(dataEvent(tTCP, mesh.ProxyTypeEnvoy, mesh.DirectionTX, 0x3, 4000, []byte("socat-chat-line-0002-payload\n"), true))

	res := dec.Drain(5000)
	assert.Empty(t, res.Tunnels)
	require.Len(t, res.L7Records, 3)

	assert.Equal(t, ProtocolHTTP1, res.L7Records[0].Protocol)
	assert.Equal(t, "GET", res.L7Records[0].Method)
	assert.Equal(t, "/echo?size=10", res.L7Records[0].Path)
	assert.Equal(t, "sb1-server:8080", res.L7Records[0].Host)
	assert.Equal(t, "100.64.6.5", res.L7Records[0].XForwardedFor)
	assert.Equal(t, "00-aaa-bbb-01", res.L7Records[0].Traceparent)
	assert.Equal(t, "req-1", res.L7Records[0].XRequestID)

	assert.Equal(t, ProtocolHTTP1, res.L7Records[1].Protocol)
	assert.Equal(t, "POST", res.L7Records[1].Method)
	assert.Equal(t, "/submit", res.L7Records[1].Path)

	assert.Equal(t, ProtocolHTTP2, res.L7Records[2].Protocol)
	assert.Equal(t, "POST", res.L7Records[2].Method)
	assert.Equal(t, "/fortio.Echo/Echo", res.L7Records[2].Path)
	assert.Equal(t, "sb1-server.sb1-servers.svc.cluster.local:8079", res.L7Records[2].Host)
	assert.Equal(t, "100.64.6.5", res.L7Records[2].XForwardedFor)
	assert.Equal(t, "00-ccc-ddd-01", res.L7Records[2].Traceparent)
	assert.Equal(t, "grpc-1", res.L7Records[2].XRequestID)

	assert.Equal(t, uint64(1), dec.Stats().OpaqueTCPBypassed)
	assert.Equal(t, uint64(0), dec.Stats().H2HPACKResets)
}

func TestEnvoyWaypointInnerHBONEL7AndRawTCP(t *testing.T) {
	dec := New(DefaultConfig())
	wpTuple := makeTuple("100.64.132.19", 52288, "100.64.131.20", 15008, 4026532516)

	var hbuf bytes.Buffer
	henc := hpack.NewEncoder(&hbuf)

	// Inner HTTP/2 gRPC bytes carried inside HBONE stream 3
	var innerHbuf bytes.Buffer
	innerHenc := hpack.NewEncoder(&innerHbuf)
	innerGRPCHdr := encodeHPACK(t, innerHenc, &innerHbuf,
		[2]string{":method", "POST"},
		[2]string{":authority", "sb2-server:8079"},
		[2]string{":path", "/fortio.Echo/Echo"},
		[2]string{"traceparent", "00-inner-grpc-01"},
	)
	innerGRPCWire := append(append([]byte(nil), h2Preface...), buildH2Frames(t, func(fr *http2.Framer) {
		require.NoError(t, fr.WriteHeaders(http2.HeadersFrameParam{
			StreamID:      1,
			BlockFragment: innerGRPCHdr,
			EndHeaders:    true,
		}))
	})...)

	outerWire := append(append([]byte(nil), h2Preface...), buildH2Frames(t, func(fr *http2.Framer) {
		// Stream 1: HBONE carrying inner HTTP/1.1 (port 8080)
		h1 := encodeHPACK(t, henc, &hbuf, [2]string{":method", "CONNECT"}, [2]string{":authority", "100.64.131.20:8080"})
		require.NoError(t, fr.WriteHeaders(http2.HeadersFrameParam{StreamID: 1, BlockFragment: h1, EndHeaders: true}))
		require.NoError(t, fr.WriteData(1, false, []byte("GET /fortio HTTP/1.1\r\nHost: sb2-server:8080\r\nTraceparent: 00-inner-h1-01\r\n\r\n")))

		// Stream 3: HBONE carrying inner HTTP/2 gRPC (port 8079)
		h3 := encodeHPACK(t, henc, &hbuf, [2]string{":method", "CONNECT"}, [2]string{":authority", "100.64.131.20:8079"})
		require.NoError(t, fr.WriteHeaders(http2.HeadersFrameParam{StreamID: 3, BlockFragment: h3, EndHeaders: true}))
		require.NoError(t, fr.WriteData(3, false, innerGRPCWire))

		// Stream 5: HBONE carrying raw TCP echo (port 8078 socat)
		h5 := encodeHPACK(t, henc, &hbuf, [2]string{":method", "CONNECT"}, [2]string{":authority", "100.64.131.20:8078"})
		require.NoError(t, fr.WriteHeaders(http2.HeadersFrameParam{StreamID: 5, BlockFragment: h5, EndHeaders: true}))
		require.NoError(t, fr.WriteData(5, false, []byte("raw-tcp-echo-line-1\n")))
	})...)

	dec.HandleEvent(dataEvent(wpTuple, mesh.ProxyTypeEnvoy, mesh.DirectionTX, 0x999, 1000, outerWire, true))

	res := dec.Drain(2000)
	require.Len(t, res.Tunnels, 3)
	byStream := map[uint32]TunnelRecord{}
	for _, r := range res.Tunnels {
		byStream[r.StreamID] = r
	}
	assert.Equal(t, ProtocolHTTP1, byStream[1].InnerProtocol)
	assert.Equal(t, ProtocolHTTP2, byStream[3].InnerProtocol)
	assert.Equal(t, ProtocolOpaqueTCP, byStream[5].InnerProtocol)
	assert.Equal(t, uint64(len("raw-tcp-echo-line-1\n")), byStream[5].BytesSent)

	require.Len(t, res.L7Records, 2)
	assert.Equal(t, uint32(1), res.L7Records[0].OuterStreamID)
	assert.Equal(t, ProtocolHTTP1, res.L7Records[0].Protocol)
	assert.Equal(t, "00-inner-h1-01", res.L7Records[0].Traceparent)
	assert.Equal(t, uint32(3), res.L7Records[1].OuterStreamID)
	assert.Equal(t, ProtocolHTTP2, res.L7Records[1].Protocol)
	assert.Equal(t, "/fortio.Echo/Echo", res.L7Records[1].Path)
	assert.Equal(t, "00-inner-grpc-01", res.L7Records[1].Traceparent)
	assert.Equal(t, uint64(2), dec.Stats().InnerL7Decoded)
}

func TestHTTP1InnerBytesExcludingMeshHeadersAndResponse(t *testing.T) {
	dec := New(DefaultConfig())
	tuple := makeTuple("100.64.6.6", 48966, "100.64.1.68", 8080, 100)

	// Inner app request (122 bytes total):
	innerReq := "GET /echo?size=512 HTTP/1.1\r\nHost: sb1-server.sb1-servers.svc.cluster.local:8080\r\nUser-Agent: fortio.org/fortio-1.68.0\r\n\r\n"
	// Envoy injects ~350 bytes of mesh headers on the mTLS wire:
	wireReq := "GET /echo?size=512 HTTP/1.1\r\n" +
		"Host: sb1-server.sb1-servers.svc.cluster.local:8080\r\n" +
		"User-Agent: fortio.org/fortio-1.68.0\r\n" +
		"X-Envoy-Attempt-Count: 1\r\n" +
		"X-Envoy-Peer-Metadata: CmsKDkFQUF9DT05UQUlORVJT...\r\n" +
		"X-Forwarded-Client-Cert: By=spiffe://cluster.local/ns/sb1-servers/sa/default;URI=spiffe://cluster.local/ns/sb1-clients/sa/default\r\n" +
		"X-Forwarded-Proto: http\r\n" +
		"X-Request-Id: 4cde5794-bd88-4f75-9ce2-dbaf16b45dbc\r\n\r\n"

	innerRespBody := string(bytes.Repeat([]byte("A"), 512))
	innerResp := "HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: 512\r\n\r\n" + innerRespBody
	wireResp := "HTTP/1.1 200 OK\r\n" +
		"Content-Type: text/plain\r\n" +
		"Content-Length: 512\r\n" +
		"x-envoy-upstream-service-time: 1\r\n" +
		"server: envoy\r\n\r\n" + innerRespBody

	dec.HandleEvent(dataEvent(tuple, mesh.ProxyTypeEnvoy, mesh.DirectionTX, 0x10, 1000, []byte(wireReq), true))
	dec.HandleEvent(dataEvent(tuple, mesh.ProxyTypeEnvoy, mesh.DirectionRX, 0x10, 2000, []byte(wireResp), true))

	res := dec.Drain(3000)
	require.Len(t, res.L7Records, 1)
	r := res.L7Records[0]
	assert.Equal(t, "4cde5794-bd88-4f75-9ce2-dbaf16b45dbc", r.XRequestID)
	assert.Equal(t, uint64(len(innerReq)), r.RequestBytes, "must exclude Envoy mesh headers from RequestBytes")
	assert.Equal(t, uint64(len(innerReq)), r.Bytes)
	assert.Equal(t, uint64(len(innerResp)), r.ResponseBytes, "must exclude Envoy response headers and include Content-Length body")
	assert.Equal(t, uint64(1), dec.Stats().HTTP1ResponsesMatched)

	// Chunked request + chunked response
	chunkReq := "POST /upload HTTP/1.1\r\nHost: svc:8080\r\nTransfer-Encoding: chunked\r\nX-Envoy-Attempt-Count: 1\r\n\r\n5\r\nhello\r\n6\r\n world\r\n0\r\n\r\n"
	chunkResp := "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\nserver: istio-envoy\r\n\r\n2\r\nok\r\n0\r\n\r\n"
	dec.HandleEvent(dataEvent(tuple, mesh.ProxyTypeEnvoy, mesh.DirectionTX, 0x10, 4000, []byte(chunkReq), true))
	dec.HandleEvent(dataEvent(tuple, mesh.ProxyTypeEnvoy, mesh.DirectionRX, 0x10, 5000, []byte(chunkResp), true))

	res2 := dec.Drain(6000)
	require.Len(t, res2.L7Records, 1)
	expectedChunkReq := len("POST /upload HTTP/1.1\r\nHost: svc:8080\r\nTransfer-Encoding: chunked\r\n\r\n") + len("hello world")
	expectedChunkResp := len("HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n") + len("ok")
	assert.Equal(t, uint64(expectedChunkReq), res2.L7Records[0].RequestBytes)
	assert.Equal(t, uint64(expectedChunkResp), res2.L7Records[0].ResponseBytes)
}

func TestHTTP2InnerBytesRequestAndResponse(t *testing.T) {
	dec := New(DefaultConfig())
	tuple := makeTuple("100.64.6.6", 42892, "100.64.1.68", 8079, 100)

	var hbuf bytes.Buffer
	henc := hpack.NewEncoder(&hbuf)
	reqHdr := encodeHPACK(t, henc, &hbuf,
		[2]string{":method", "POST"},
		[2]string{":authority", "sb1-server:8079"},
		[2]string{":path", "/grpc.health.v1.Health/Check"},
		[2]string{"x-envoy-peer-metadata", "HUGE_MESH_BLOB_IGNORED_FOR_INNER_BYTES"},
		[2]string{"x-request-id", "grpc-req-99"},
	)
	txWire := append(append([]byte(nil), h2Preface...), buildH2Frames(t, func(fr *http2.Framer) {
		require.NoError(t, fr.WriteHeaders(http2.HeadersFrameParam{StreamID: 1, BlockFragment: reqHdr, EndHeaders: true}))
		require.NoError(t, fr.WriteData(1, true, []byte("grpc-req-payload-1234"))) // 21 bytes
	})...)

	var rbuf bytes.Buffer
	renc := hpack.NewEncoder(&rbuf)
	respHdr := encodeHPACK(t, renc, &rbuf,
		[2]string{":status", "200"},
		[2]string{"content-type", "application/grpc"},
		[2]string{"x-envoy-upstream-service-time", "1"},
	)
	rxWire := buildH2Frames(t, func(fr *http2.Framer) {
		require.NoError(t, fr.WriteHeaders(http2.HeadersFrameParam{StreamID: 1, BlockFragment: respHdr, EndHeaders: true}))
		require.NoError(t, fr.WriteData(1, true, []byte("grpc-resp-payload-abcdefghij"))) // 28 bytes
	})

	dec.HandleEvent(dataEvent(tuple, mesh.ProxyTypeEnvoy, mesh.DirectionTX, 0x20, 1000, txWire, true))
	dec.HandleEvent(dataEvent(tuple, mesh.ProxyTypeEnvoy, mesh.DirectionRX, 0x20, 2000, rxWire, true))

	res := dec.Drain(3000)
	require.Len(t, res.L7Records, 1)
	r := res.L7Records[0]
	assert.Equal(t, "grpc-req-99", r.XRequestID)
	// RequestBytes = inner non-mesh headers (:method, :authority, :path) + 21B DATA (excludes x-envoy-peer-metadata & x-request-id!)
	expectedReqHdr := len(":method") + len("POST") + 2 + len(":authority") + len("sb1-server:8079") + 2 + len(":path") + len("/grpc.health.v1.Health/Check") + 2
	assert.Equal(t, uint64(expectedReqHdr+21), r.RequestBytes)
	expectedRespHdr := len(":status") + len("200") + 2 + len("content-type") + len("application/grpc") + 2
	assert.Equal(t, uint64(expectedRespHdr+28), r.ResponseBytes)
}

func TestWaypointL4TCPPayloadFingerprinting(t *testing.T) {
	dec := New(DefaultConfig())

	// Two concurrent inbound tcp-chat streams on sb2-waypoint (different worker TIDs, BOTH sending identical "ping 0\n"!)
	inTuple1 := makeTuple("100.64.132.21", 15008, "100.64.69.242", 45836, 500) // st48m
	inTuple2 := makeTuple("100.64.132.21", 15008, "100.64.69.250", 39786, 500) // trmhc
	outTupleQgnfk := makeTuple("100.64.132.21", 56942, "100.64.131.20", 15008, 500)
	outTupleHk8wg := makeTuple("100.64.132.21", 47348, "100.64.131.21", 15008, 500)

	makeConnectAndData := func(sid uint32, auth, fwd string, payload []byte) []byte {
		var hb bytes.Buffer
		he := hpack.NewEncoder(&hb)
		hdrs := [][2]string{{":method", "CONNECT"}, {":authority", auth}}
		if fwd != "" {
			hdrs = append(hdrs, [2]string{"forwarded", fwd})
		}
		block := encodeHPACK(t, he, &hb, hdrs...)
		return append(append([]byte(nil), h2Preface...), buildH2Frames(t, func(fr *http2.Framer) {
			require.NoError(t, fr.WriteHeaders(http2.HeadersFrameParam{StreamID: sid, BlockFragment: block, EndHeaders: true}))
			require.NoError(t, fr.WriteData(sid, false, payload))
		})...)
	}

	evWithTid := func(tuple mesh.RawConnTuple, dir mesh.Direction, tid uint32, ts uint64, payload []byte) mesh.Event {
		ev := dataEvent(tuple, mesh.ProxyTypeEnvoy, dir, uint64(tid), ts, payload, true)
		ev.Header.Pid = 9921
		ev.Header.Tid = tid
		return ev
	}

	// Inbound st48m (tid=10) and trmhc (tid=20) arrive at waypoint
	dec.HandleEvent(evWithTid(inTuple1, mesh.DirectionRX, 10, 1_000_000,
		makeConnectAndData(9, "172.20.24.198:8078", `for="100.64.69.242:54648";host=sb2-server.sb2-servers.svc.cluster.local`, []byte("ping 0\n"))))
	dec.HandleEvent(evWithTid(inTuple2, mesh.DirectionRX, 20, 1_000_500,
		makeConnectAndData(3, "172.20.24.198:8078", `for="100.64.69.250:33902";host=sb2-server.sb2-servers.svc.cluster.local`, []byte("ping 0\n"))))

	// Outbound waypoint -> qgnfk (tid=10, NO forwarded header!) and waypoint -> hk8wg (tid=20, NO forwarded header!)
	dec.HandleEvent(evWithTid(outTupleQgnfk, mesh.DirectionTX, 10, 1_000_200,
		makeConnectAndData(7, "100.64.131.20:8078", "", []byte("ping 0\n"))))
	dec.HandleEvent(evWithTid(outTupleHk8wg, mesh.DirectionTX, 20, 1_000_800,
		makeConnectAndData(5, "100.64.131.21:8078", "", []byte("ping 0\n"))))

	assert.Equal(t, uint64(2), dec.Stats().WaypointL4Pairs)

	res := dec.Drain(2_000_000)
	require.Len(t, res.Tunnels, 4)
	byDstAndDir := map[string]TunnelRecord{}
	for _, r := range res.Tunnels {
		byDstAndDir[r.TunnelDestination+"|"+r.OriginalSource] = r
	}

	// Outbound to qgnfk must carry st48m's originalSource and link to inbound stream 9!
	outQ := byDstAndDir["100.64.131.20:8078|100.64.69.242:54648"]
	assert.Equal(t, uint32(7), outQ.StreamID)
	assert.Equal(t, uint32(9), outQ.PeerStreamID)
	assert.Equal(t, "sb2-server.sb2-servers.svc.cluster.local", outQ.DestinationService)

	// Inbound from st48m must carry qgnfk as PeerDestination and link to outbound stream 7!
	in1 := byDstAndDir["172.20.24.198:8078|100.64.69.242:54648"]
	assert.Equal(t, "100.64.131.20:8078", in1.PeerDestination)
	assert.Equal(t, uint32(7), in1.PeerStreamID)

	// Outbound to hk8wg must carry trmhc's originalSource (same-TID disambiguation!)
	outH := byDstAndDir["100.64.131.21:8078|100.64.69.250:33902"]
	assert.Equal(t, uint32(5), outH.StreamID)
	assert.Equal(t, uint32(3), outH.PeerStreamID)
}

func TestWaypointL7CrossPairing(t *testing.T) {
	dec := New(DefaultConfig())

	inTuple := makeTuple("100.64.132.21", 15008, "100.64.69.242", 45836, 500)
	outTuple := makeTuple("100.64.132.21", 56942, "100.64.131.20", 15008, 500)

	makeHBONE := func(sid uint32, auth, fwd string, inner []byte) []byte {
		var hb bytes.Buffer
		he := hpack.NewEncoder(&hb)
		hdrs := [][2]string{{":method", "CONNECT"}, {":authority", auth}}
		if fwd != "" {
			hdrs = append(hdrs, [2]string{"forwarded", fwd})
		}
		block := encodeHPACK(t, he, &hb, hdrs...)
		return append(append([]byte(nil), h2Preface...), buildH2Frames(t, func(fr *http2.Framer) {
			require.NoError(t, fr.WriteHeaders(http2.HeadersFrameParam{StreamID: sid, BlockFragment: block, EndHeaders: true}))
			require.NoError(t, fr.WriteData(sid, false, inner))
		})...)
	}

	// Inbound HTTP/1.1 without x-request-id (just like fortio!), outbound with Envoy-generated x-request-id
	inReq := []byte("GET /echo?size=512 HTTP/1.1\r\nHost: sb2-server:8080\r\n\r\n")
	outReq := []byte("GET /echo?size=512 HTTP/1.1\r\nHost: sb2-server:8080\r\nX-Forwarded-Proto: http\r\nX-Request-Id: envoy-gen-1\r\n\r\n")
	outResp := []byte("HTTP/1.1 200 OK\r\nContent-Length: 4\r\nserver: istio-envoy\r\n\r\nECHO")

	evIn := dataEvent(inTuple, mesh.ProxyTypeEnvoy, mesh.DirectionRX, 0x1, 1_000_000,
		makeHBONE(3, "172.20.24.198:8080", `for="100.64.69.242:51776";host=sb2-server.sb2-servers.svc.cluster.local`, inReq), true)
	evIn.Header.Pid = 9921
	evIn.Header.Tid = 15

	evOut := dataEvent(outTuple, mesh.ProxyTypeEnvoy, mesh.DirectionTX, 0x2, 1_000_100,
		makeHBONE(5, "100.64.131.20:8080", "", outReq), true)
	evOut.Header.Pid = 9921
	evOut.Header.Tid = 15

	evOutResp := dataEvent(outTuple, mesh.ProxyTypeEnvoy, mesh.DirectionRX, 0x2, 1_000_500,
		buildH2Frames(t, func(fr *http2.Framer) {
			require.NoError(t, fr.WriteData(5, false, outResp))
		}), true)
	evOutResp.Header.Pid = 9921
	evOutResp.Header.Tid = 15

	dec.HandleEvent(evIn)
	dec.HandleEvent(evOut)
	dec.HandleEvent(evOutResp)

	assert.Equal(t, uint64(1), dec.Stats().WaypointL7Pairs)
	res := dec.Drain(2_000_000)
	var pairedOut *L7Record
	for i := range res.L7Records {
		if res.L7Records[i].Dir == mesh.DirectionTX && res.L7Records[i].OuterStreamID == 5 {
			pairedOut = &res.L7Records[i]
		}
	}
	require.NotNil(t, pairedOut, "expected paired outbound inner-HBONE L7 record")
	assert.Equal(t, "100.64.69.242:51776", pairedOut.OriginalSource)
	assert.Equal(t, "100.64.131.20:8080", pairedOut.TunnelDestination)
	assert.Equal(t, uint32(3), pairedOut.PeerOuterStreamID)
	assert.Equal(t, uint64(len(inReq)), pairedOut.RequestBytes)
	assert.Equal(t, uint64(len("HTTP/1.1 200 OK\r\nContent-Length: 4\r\n\r\nECHO")), pairedOut.ResponseBytes)
}

func TestSidecarPlaintextLeg1MultiContainerDisambiguation(t *testing.T) {
	dec := New(DefaultConfig())

	// Two containers in the SAME pod (100.64.6.6) talking to the SAME VIP:8080 over Envoy's shared mTLS socket!
	leg1A := makeTuple("127.0.0.1", 15001, "100.64.6.6", 51774, 200) // container-A
	leg1B := makeTuple("127.0.0.1", 15001, "100.64.6.6", 51788, 200) // container-B
	leg2 := makeTuple("100.64.6.6", 48966, "100.64.1.68", 8080, 200) // shared upstream mTLS socket to vthl7

	plaintextEv := func(tuple mesh.RawConnTuple, tid uint32, ts uint64, payload []byte) mesh.Event {
		ev := dataEvent(tuple, mesh.ProxyTypeEnvoy, mesh.DirectionRX, 0, ts, payload, true)
		ev.Header.Pid = 10734
		ev.Header.Tid = tid
		ev.Header.Flags |= mesh.FlagPlaintext
		return ev
	}
	mtlsEv := func(tuple mesh.RawConnTuple, dir mesh.Direction, tid uint32, ts uint64, payload []byte) mesh.Event {
		ev := dataEvent(tuple, mesh.ProxyTypeEnvoy, dir, 0x555, ts, payload, true)
		ev.Header.Pid = 10734
		ev.Header.Tid = tid
		return ev
	}

	reqA := "GET /service-a HTTP/1.1\r\nHost: sb1-server:8080\r\n\r\n"
	reqB := "GET /service-b HTTP/1.1\r\nHost: sb1-server:8080\r\n\r\n"
	respOK := "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nOK"

	// Container A (port 51774) and Container B (port 51788) send plaintext to 127.0.0.1:15001
	dec.HandleEvent(plaintextEv(leg1A, 10, 1_000_000, []byte(reqA)))
	dec.HandleEvent(mtlsEv(leg2, mesh.DirectionTX, 10, 1_000_100, []byte(reqA)))
	dec.HandleEvent(mtlsEv(leg2, mesh.DirectionRX, 10, 1_000_200, []byte(respOK)))

	dec.HandleEvent(plaintextEv(leg1B, 20, 2_000_000, []byte(reqB)))
	dec.HandleEvent(mtlsEv(leg2, mesh.DirectionTX, 20, 2_000_100, []byte(reqB)))
	dec.HandleEvent(mtlsEv(leg2, mesh.DirectionRX, 20, 2_000_200, []byte(respOK)))

	// Raw TCP (port 8078 socat) from container-C (port 43278) -> mTLS Leg 2 to vthl7:8078
	leg1TCP := makeTuple("127.0.0.1", 15001, "100.64.6.6", 43278, 200)
	leg2TCP := makeTuple("100.64.6.6", 47676, "100.64.1.68", 8078, 200)
	dec.HandleEvent(plaintextEv(leg1TCP, 30, 3_000_000, []byte("ping 42\n")))
	dec.HandleEvent(mtlsEv(leg2TCP, mesh.DirectionTX, 30, 3_000_100, []byte("ping 42\n")))
	dec.HandleEvent(mtlsEv(leg2TCP, mesh.DirectionRX, 30, 3_000_200, []byte("ping 42\n")))

	res := dec.Drain(4_000_000)
	// Must NOT emit duplicate Leg 1 L7 records — only the 2 enriched Leg 2 records!
	require.Len(t, res.L7Records, 2)
	assert.Equal(t, "/service-a", res.L7Records[0].Path)
	assert.Equal(t, "100.64.6.6:51774", res.L7Records[0].OriginalSource)
	assert.Equal(t, "100.64.1.68:8080", res.L7Records[0].TunnelDestination)
	assert.Equal(t, uint64(len(reqA)), res.L7Records[0].RequestBytes)
	assert.Equal(t, uint64(len(respOK)), res.L7Records[0].ResponseBytes)

	assert.Equal(t, "/service-b", res.L7Records[1].Path)
	assert.Equal(t, "100.64.6.6:51788", res.L7Records[1].OriginalSource)
	assert.Equal(t, "100.64.1.68:8080", res.L7Records[1].TunnelDestination)

	// Raw TCP sidecar stream paired with exact client ephemeral port + bidirectional bytes!
	require.Len(t, res.Tunnels, 1)
	assert.Equal(t, "100.64.6.6:43278", res.Tunnels[0].OriginalSource)
	assert.Equal(t, "100.64.1.68:8078", res.Tunnels[0].TunnelDestination)
	assert.Equal(t, ProtocolOpaqueTCP, res.Tunnels[0].InnerProtocol)
	assert.Equal(t, uint64(8), res.Tunnels[0].BytesSent)
	assert.Equal(t, uint64(8), res.Tunnels[0].BytesReceived)
}

// TestReplayRawBin replays a recorded uprobe-hbone raw.bin capture when MESH_REPLAY_RAWBIN is set.
func TestReplayRawBin(t *testing.T) {
	rawPath := os.Getenv("MESH_REPLAY_RAWBIN")
	if rawPath == "" {
		t.Skip("set MESH_REPLAY_RAWBIN to replay a recorded uprobe-hbone raw.bin capture")
	}
	data, err := os.ReadFile(rawPath)
	require.NoError(t, err)

	// Legacy PoC raw.bin layout: 40-byte record header (37B fields + 3B tail pad) + payload
	// (with trailing 1-byte TLS 1.3 inner content type on older captures).
	const pocHdrLen = 40
	const pocPayloadOff = 37
	dec := New(DefaultConfig())
	records := 0
	for off := 0; off+pocHdrLen <= len(data); {
		tsNs := binary.LittleEndian.Uint64(data[off : off+8])
		pid := binary.LittleEndian.Uint32(data[off+8 : off+12])
		tid := binary.LittleEndian.Uint32(data[off+12 : off+16])
		ctxPtr := binary.LittleEndian.Uint64(data[off+16 : off+24])
		fn := binary.LittleEndian.Uint32(data[off+24 : off+28])
		inLen := binary.LittleEndian.Uint32(data[off+28 : off+32])
		var ad [5]byte
		copy(ad[:], data[off+32:off+37])
		n := int(inLen)
		if n > mesh.MaxPayload {
			n = mesh.MaxPayload
		}
		if off+pocHdrLen+n > len(data) {
			break
		}
		payload := data[off+pocPayloadOff : off+pocPayloadOff+n]
		if len(payload) > 0 && payload[len(payload)-1] == 0x17 {
			payload = payload[:len(payload)-1]
		}
		off += pocHdrLen + n
		records++

		dir := mesh.DirectionTX
		if fn >= 2 {
			dir = mesh.DirectionRX
		}
		// Synthesize a distinct ConnKey per legacy ctxPtr so the decoder tracks each stream.
		tuple := mesh.RawConnTuple{
			SaddrL:   ctxPtr,
			DaddrL:   0x0100007f,
			Sport:    uint16(ctxPtr & 0xffff),
			Dport:    mesh.DefaultHBONEPort,
			Pid:      pid,
			Metadata: 1,
		}
		dec.HandleEvent(mesh.Event{
			Header: mesh.EventHeader{
				TsNs:      tsNs,
				Tuple:     tuple,
				HandlePtr: ctxPtr,
				Pid:       pid,
				Tid:       tid,
				Len:       inLen,
				EventType: mesh.EventTypeData,
				ProxyType: mesh.ProxyTypeZtunnel,
				Dir:       dir,
				Flags:     mesh.FlagTupleBound,
				AD:        ad,
			},
			Payload: payload,
		})
	}

	st := dec.Stats()
	res := dec.Drain(0)
	t.Logf("replayed %d raw.bin records: h2_frames=%d headers=%d tun_open=%d tun_close=%d drained=%d resyncs=%d hpack_resets=%d",
		records, st.H2Frames, st.H2HeadersFrames, st.TunnelOpens, st.TunnelCloses, len(res.Tunnels), st.H2Resyncs, st.H2HPACKResets)
	assert.Greater(t, records, 0)
	assert.Greater(t, st.TunnelOpens, uint64(0))
	for i, tun := range res.Tunnels {
		if i < 5 {
			t.Logf("  tunnel[%d]: stream=%d dst=%q src=%q svc=%q workload=%q bytes=%d/%d closed=%v(%s)",
				i, tun.StreamID, tun.TunnelDestination, tun.OriginalSource, tun.DestinationService,
				tun.SourceWorkload, tun.BytesSent, tun.BytesReceived, tun.Closed, tun.CloseReason)
		}
		assert.NotEmpty(t, tun.TunnelDestination)
	}
}

// hboneConnect encodes a ztunnel/waypoint-style CONNECT header block with enc, so repeated
// calls for the same client reuse (and reference) the encoder's dynamic table entries.
func hboneConnect(t *testing.T, enc *hpack.Encoder, buf *bytes.Buffer, authority, workload string) []byte {
	t.Helper()
	return encodeHPACK(t, enc, buf,
		[2]string{":method", "CONNECT"},
		[2]string{":authority", authority},
		[2]string{"forwarded", `for="100.64.69.245:51000";host=sb2-server.sb2-servers.svc.cluster.local`},
		[2]string{"baggage", "k8s.namespace.name=sb2-clients,k8s.workload.name=" + workload},
	)
}

func headersFrame(t *testing.T, streamID uint32, block []byte) []byte {
	t.Helper()
	return buildH2Frames(t, func(fr *http2.Framer) {
		require.NoError(t, fr.WriteHeaders(http2.HeadersFrameParam{StreamID: streamID, BlockFragment: block, EndHeaders: true}))
	})
}

func tunnelsByStream(res DrainResult) map[uint32]TunnelRecord {
	m := map[uint32]TunnelRecord{}
	for _, r := range res.Tunnels {
		m[r.StreamID] = r
	}
	return m
}

// A pooled waypoint HBONE connection whose first HEADERS (with dynamic-table inserts) is read
// and written before the SSL* is bound to its tuple. The unbound events used to be dropped,
// after which every later CONNECT on the connection failed to decode and reset HPACK.
func TestEnvoyUnboundHeadersBufferedAndReplayedOnBind(t *testing.T) {
	dec := New(DefaultConfig())
	tuple := makeTuple("100.64.132.19", 52290, "100.64.131.20", 15008, 4026532516)
	const handle = 0x5000

	var hbuf bytes.Buffer
	henc := hpack.NewEncoder(&hbuf)
	var rbuf bytes.Buffer
	renc := hpack.NewEncoder(&rbuf)

	first := append(append([]byte(nil), h2Preface...), buildH2Frames(t, func(fr *http2.Framer) {
		require.NoError(t, fr.WriteSettings())
	})...)
	first = append(first, headersFrame(t, 1, hboneConnect(t, henc, &hbuf, "100.64.131.21:8080", "sb2-client"))...)
	resp := headersFrame(t, 1, encodeHPACK(t, renc, &rbuf, [2]string{":status", "200"}, [2]string{"server", "envoy"}))

	// Both directions of the SSL* arrive before it is bound.
	dec.HandleEvent(dataEvent(mesh.RawConnTuple{}, mesh.ProxyTypeEnvoy, mesh.DirectionTX, handle, 1000, first, false))
	dec.HandleEvent(dataEvent(mesh.RawConnTuple{}, mesh.ProxyTypeEnvoy, mesh.DirectionRX, handle, 1100, resp, false))
	assert.Equal(t, 1, dec.Stats().PendingBindHandles)
	assert.Empty(t, dec.Snapshot().Tunnels)

	// Envoy has no bind event: the first bound event of the handle replays the buffer first.
	var later []byte
	for _, sid := range []uint32{3, 5, 7} {
		later = append(later, headersFrame(t, sid, hboneConnect(t, henc, &hbuf, "100.64.131.21:8080", "sb2-client"))...)
	}
	dec.HandleEvent(dataEvent(tuple, mesh.ProxyTypeEnvoy, mesh.DirectionTX, handle, 2000, later, true))

	st := dec.Stats()
	assert.Equal(t, 0, st.PendingBindHandles)
	assert.Equal(t, uint64(2), st.PreBindReplayed)
	assert.Zero(t, st.UnboundDropped)
	assert.Zero(t, st.H2HPACKResets)
	assert.Zero(t, st.H2HPACKDesyncs)
	assert.Equal(t, uint64(4), st.TunnelOpens)

	byStream := tunnelsByStream(dec.Snapshot())
	require.Len(t, byStream, 4)
	for _, sid := range []uint32{1, 3, 5, 7} {
		assert.Equal(t, "100.64.131.21:8080", byStream[sid].TunnelDestination, "stream %d", sid)
		assert.Equal(t, "sb2-client", byStream[sid].SourceWorkload, "stream %d", sid)
		assert.Equal(t, "100.64.69.245:51000", byStream[sid].OriginalSource, "stream %d", sid)
	}
}

// The per-handle cap drops the oldest unbound events so what is replayed is a contiguous suffix.
func TestPreBindBufferBounds(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MaxPendingPerHandle = 2
	cfg.MaxPendingBytes = 10
	dec := New(cfg)

	for i := 0; i < 3; i++ {
		dec.HandleEvent(dataEvent(mesh.RawConnTuple{}, mesh.ProxyTypeEnvoy, mesh.DirectionRX, 0x10, uint64(i), []byte("abcd"), false))
	}
	st := dec.Stats()
	assert.Equal(t, uint64(3), st.PreBindBuffered)
	assert.Equal(t, uint64(1), st.PreBindOverflow)
	assert.Equal(t, uint64(1), st.UnboundDropped)
	assert.Equal(t, 1, st.PendingBindHandles)

	// A second handle pushes the total past MaxPendingBytes: the oldest handle is evicted.
	dec.HandleEvent(dataEvent(mesh.RawConnTuple{}, mesh.ProxyTypeEnvoy, mesh.DirectionRX, 0x20, 10, []byte("abcd"), false))
	st = dec.Stats()
	assert.Equal(t, uint64(1), st.PreBindEvicted)
	assert.Equal(t, uint64(3), st.UnboundDropped)
	assert.Equal(t, 1, st.PendingBindHandles)
	assert.Equal(t, 4, dec.pendingBytes)

	// An unbound close discards the handle's buffer.
	dec.HandleEvent(mesh.Event{Header: mesh.EventHeader{Pid: 9729, HandlePtr: 0x20, EventType: mesh.EventTypeClose, ProxyType: mesh.ProxyTypeEnvoy}})
	assert.Equal(t, 0, dec.Stats().PendingBindHandles)
	assert.Equal(t, 0, dec.pendingBytes)
}

// When the HEADERS frame that inserted dynamic-table entries is lost for good, later CONNECTs
// that reference those entries cannot decode. Instead of resetting HPACK on every frame, the
// stream goes desynced, skips and counts those blocks, and recovers when the peer clears its
// table; a new connection decodes from the start.
func TestHPACKDesyncSkipsInsteadOfResetLoopAndRecovers(t *testing.T) {
	dec := New(DefaultConfig())
	tuple := makeTuple("100.64.69.245", 40700, "100.64.132.19", 15008, 4026532672)

	var hbuf bytes.Buffer
	henc := hpack.NewEncoder(&hbuf)

	// Decoded: the preface and a first CONNECT, so the decoder's table is not empty.
	wire := append(append([]byte(nil), h2Preface...), headersFrame(t, 1, hboneConnect(t, henc, &hbuf, "100.64.131.19:8080", "sb1-client"))...)
	dec.HandleEvent(dataEvent(tuple, mesh.ProxyTypeZtunnel, mesh.DirectionTX, 0x100, 900, wire, true))
	require.Equal(t, uint64(1), dec.Stats().TunnelOpens)

	// Lost for good: a CONNECT inserting a new :authority and baggage, which every later one references.
	_ = hboneConnect(t, henc, &hbuf, "100.64.131.20:8080", "sb2-client")

	const later = 50
	sid := uint32(3)
	for i := 0; i < later; i++ {
		block := hboneConnect(t, henc, &hbuf, "100.64.131.20:8080", "sb2-client")
		dec.HandleEvent(dataEvent(tuple, mesh.ProxyTypeZtunnel, mesh.DirectionTX, 0x100, uint64(1000+i), headersFrame(t, sid, block), true))
		sid += 2
	}

	// First failure: the table held entries, so reset once (a fresh table may be enough). The
	// second fails on an empty table, which only missed history explains: desync, no more resets.
	st := dec.Stats()
	assert.Equal(t, uint64(1), st.H2HPACKResets, "resets stop once the stream is desynced")
	assert.Equal(t, uint64(1), st.H2HPACKDesyncs)
	assert.Equal(t, uint64(later-1), st.H2HPACKDesyncSkipped)
	assert.Equal(t, uint64(1), st.TunnelOpens, "no CONNECT may be attributed from an out-of-step table")

	// The peer shrinks its table to 0 and back (e.g. after SETTINGS_HEADER_TABLE_SIZE): the next
	// block starts with a size update to 0, after which both tables agree again.
	henc.SetMaxDynamicTableSize(0)
	henc.SetMaxDynamicTableSize(4096)
	recovered := []uint32{sid, sid + 2}
	for i, s := range recovered {
		block := hboneConnect(t, henc, &hbuf, "100.64.131.22:9090", "sb3-client")
		dec.HandleEvent(dataEvent(tuple, mesh.ProxyTypeZtunnel, mesh.DirectionTX, 0x100, uint64(5000+i), headersFrame(t, s, block), true))
	}
	st = dec.Stats()
	assert.Equal(t, uint64(1), st.H2HPACKResyncs)
	assert.Equal(t, uint64(3), st.TunnelOpens) // stream 1 plus the two recovered
	byStream := tunnelsByStream(dec.Snapshot())
	for _, s := range recovered {
		assert.Equal(t, "100.64.131.22:9090", byStream[s].TunnelDestination)
		assert.Equal(t, "sb3-client", byStream[s].SourceWorkload)
	}

	// Desync again, then the connection closes; the next connection from the same ztunnel decodes.
	for i := 0; i < hpackDesyncThreshold; i++ {
		dec.HandleEvent(dataEvent(tuple, mesh.ProxyTypeZtunnel, mesh.DirectionTX, 0x100, 6000, headersFrame(t, 1001+uint32(2*i), []byte{0xbf, 0x7f}), true))
	}
	assert.Equal(t, uint64(2), dec.Stats().H2HPACKDesyncs)
	dec.HandleEvent(mesh.Event{Header: mesh.EventHeader{TsNs: 7000, Tuple: tuple, HandlePtr: 0x100, Pid: 9729,
		EventType: mesh.EventTypeClose, ProxyType: mesh.ProxyTypeZtunnel, Dir: mesh.DirectionTX, Flags: mesh.FlagTupleBound | mesh.FlagCloseNotify}})

	tuple2 := makeTuple("100.64.69.245", 40702, "100.64.132.19", 15008, 4026532672)
	var hbuf2 bytes.Buffer
	henc2 := hpack.NewEncoder(&hbuf2)
	wire = append(append([]byte(nil), h2Preface...), headersFrame(t, 1, hboneConnect(t, henc2, &hbuf2, "100.64.131.23:8080", "sb4-client"))...)
	wire = append(wire, headersFrame(t, 3, hboneConnect(t, henc2, &hbuf2, "100.64.131.23:8080", "sb4-client"))...)
	dec.HandleEvent(dataEvent(tuple2, mesh.ProxyTypeZtunnel, mesh.DirectionTX, 0x200, 8000, wire, true))
	res := dec.Drain(9000)
	open := 0
	for _, r := range res.Tunnels {
		if r.Conn == tuple2.ToConnKey() {
			open++
			assert.Equal(t, "100.64.131.23:8080", r.TunnelDestination)
			assert.Equal(t, "sb4-client", r.SourceWorkload)
		}
	}
	assert.Equal(t, 2, open)
}

// A gap in the middle of a connection's HPACK history (older pre-bind events dropped after the
// stream already decoded HEADERS) shifts dynamic-table indices: decoding on would attribute
// wrong values. The replay of a lossy buffer resets HPACK so those references fail instead.
func TestPreBindLossMidStreamNeverAttributesWrongFields(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MaxPendingPerHandle = 2
	dec := New(cfg)
	tuple := makeTuple("100.64.69.246", 47600, "100.64.132.19", 15008, 4026532744)

	var hbuf bytes.Buffer
	henc := hpack.NewEncoder(&hbuf)
	// :method is never-indexed so that every later reference is to a shifted entry still in range.
	method := hpack.HeaderField{Name: ":method", Value: "CONNECT", Sensitive: true}
	block := func(fields ...hpack.HeaderField) []byte {
		hbuf.Reset()
		require.NoError(t, henc.WriteField(method))
		for _, f := range fields {
			require.NoError(t, henc.WriteField(f))
		}
		return append([]byte(nil), hbuf.Bytes()...)
	}
	authX := hpack.HeaderField{Name: ":authority", Value: "10.1.1.1:8080"}
	authY := hpack.HeaderField{Name: ":authority", Value: "10.2.2.2:8080"}
	fwd := hpack.HeaderField{Name: "forwarded", Value: `for="10.9.9.9:1234"`}
	bag := hpack.HeaderField{Name: "baggage", Value: "k8s.workload.name=client-a"}
	tp1 := hpack.HeaderField{Name: "traceparent", Value: "00-11111111111111111111111111111111-1111111111111111-01"}
	tp2 := hpack.HeaderField{Name: "traceparent", Value: "00-22222222222222222222222222222222-2222222222222222-01"}

	// Bound TX on ctx 0x1: decoded; inserts authX, fwd, bag, tp1.
	wire := append(append([]byte(nil), h2Preface...), headersFrame(t, 1, block(authX, fwd, bag, tp1))...)
	dec.HandleEvent(dataEvent(tuple, mesh.ProxyTypeZtunnel, mesh.DirectionTX, 0x1, 1000, wire, true))
	require.Equal(t, uint64(1), dec.Stats().TunnelOpens)

	// TLS KeyUpdate: new ctx 0x2 starts unbound. Its first record (inserting authY, tp2) is
	// pushed out of the per-handle buffer by two DATA records before the bind arrives.
	dec.HandleEvent(dataEvent(mesh.RawConnTuple{}, mesh.ProxyTypeZtunnel, mesh.DirectionTX, 0x2, 2000, headersFrame(t, 3, block(authY, tp2)), false))
	for i := 0; i < 2; i++ {
		data := buildH2Frames(t, func(fr *http2.Framer) { require.NoError(t, fr.WriteData(3, false, []byte("payload"))) })
		dec.HandleEvent(dataEvent(mesh.RawConnTuple{}, mesh.ProxyTypeZtunnel, mesh.DirectionTX, 0x2, uint64(2100+i), data, false))
	}
	dec.HandleEvent(mesh.Event{Header: mesh.EventHeader{TsNs: 2500, Tuple: tuple, HandlePtr: 0x2, Pid: 9729,
		EventType: mesh.EventTypeBind, ProxyType: mesh.ProxyTypeZtunnel, Dir: mesh.DirectionTX, Flags: mesh.FlagTupleBound}})
	assert.Equal(t, uint64(1), dec.Stats().PreBindLossReplays)

	// Peer table: tp2 62, authY 63, tp1 64, bag 65, fwd 66, authX 67. Stale table: tp1 62, bag 63,
	// fwd 64, authX 65. The peer references authY 63, tp1 64, bag 65; without the reset the stale
	// table decodes them as bag, fwd, authX: a CONNECT to the wrong :authority.
	dec.HandleEvent(dataEvent(tuple, mesh.ProxyTypeZtunnel, mesh.DirectionTX, 0x2, 3000, headersFrame(t, 5, block(authY, tp1, bag)), true))

	st := dec.Stats()
	assert.Equal(t, uint64(1), st.TunnelOpens, "stream 5 must be dropped, not mis-attributed")
	for _, r := range dec.Snapshot().Tunnels {
		if r.StreamID == 5 {
			t.Fatalf("stream 5 attributed from a desynced table: %+v", r)
		}
	}
}

func dataFrame(t *testing.T, streamID uint32, data string) []byte {
	t.Helper()
	return buildH2Frames(t, func(fr *http2.Framer) { require.NoError(t, fr.WriteData(streamID, false, []byte(data))) })
}

// Event timestamps are bpf_ktime_get_ns (time since boot). A Drain given wall-clock time used
// to see every stream as idle and evict all of them each cycle, so pooled HBONE connections
// restarted with a fresh HPACK decoder mid-connection and desynced on the next CONNECT.
func TestPooledConnectionSurvivesDrainWithForeignClock(t *testing.T) {
	dec := New(DefaultConfig())
	tuple := makeTuple("100.64.69.245", 40800, "100.64.132.19", 15008, 4026532672)
	var hbuf bytes.Buffer
	henc := hpack.NewEncoder(&hbuf)

	ts := uint64(5_000 * time.Second) // ~83 minutes of uptime
	wire := append(append([]byte(nil), h2Preface...), headersFrame(t, 1, hboneConnect(t, henc, &hbuf, "100.64.131.20:8080", "sb2-client"))...)
	dec.HandleEvent(dataEvent(tuple, mesh.ProxyTypeZtunnel, mesh.DirectionTX, 0x100, ts, wire, true))

	sid := uint32(3)
	for cycle := 0; cycle < 10; cycle++ {
		dec.Drain(uint64(time.Now().UnixNano()))
		ts += uint64(30 * time.Second)
		dec.HandleEvent(dataEvent(tuple, mesh.ProxyTypeZtunnel, mesh.DirectionTX, 0x100, ts,
			headersFrame(t, sid, hboneConnect(t, henc, &hbuf, "100.64.131.20:8080", "sb2-client")), true))
		sid += 2
	}

	st := dec.Stats()
	assert.Zero(t, st.StreamEvictions)
	assert.Zero(t, st.H2HPACKResets)
	assert.Zero(t, st.H2HPACKDesyncs)
	assert.Equal(t, uint64(11), st.TunnelOpens)
}

// A busy pooled connection must keep its HPACK state when short-lived connections push the
// stream table past its cap: the least recently active stream goes first.
func TestPooledConnectionPastStreamCap(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MaxTrackedStreams = 2
	dec := New(cfg)
	pooled := makeTuple("100.64.69.245", 40900, "100.64.132.19", 15008, 4026532672)
	var hbuf bytes.Buffer
	henc := hpack.NewEncoder(&hbuf)

	wire := append(append([]byte(nil), h2Preface...), headersFrame(t, 1, hboneConnect(t, henc, &hbuf, "100.64.131.20:8080", "sb2-client"))...)
	dec.HandleEvent(dataEvent(pooled, mesh.ProxyTypeZtunnel, mesh.DirectionTX, 0x100, 1000, wire, true))

	ts := uint64(2000)
	for i := 0; i < 10; i++ {
		other := makeTuple("100.64.69.250", uint16(41000+i), "100.64.132.19", 15008, 4026532672)
		dec.HandleEvent(dataEvent(other, mesh.ProxyTypeZtunnel, mesh.DirectionTX, uint64(0x200+i), ts, h2Preface, true))
		dec.HandleEvent(dataEvent(pooled, mesh.ProxyTypeZtunnel, mesh.DirectionTX, 0x100, ts+1, dataFrame(t, 1, "keepalive"), true))
		ts += 10
	}
	dec.HandleEvent(dataEvent(pooled, mesh.ProxyTypeZtunnel, mesh.DirectionTX, 0x100, ts,
		headersFrame(t, 3, hboneConnect(t, henc, &hbuf, "100.64.131.20:8080", "sb2-client")), true))

	st := dec.Stats()
	assert.GreaterOrEqual(t, st.StreamEvictions, uint64(9))
	assert.Zero(t, st.H2HPACKResets)
	assert.Zero(t, st.H2HPACKDesyncs)
	byStream := tunnelsByStream(dec.Snapshot())
	assert.Equal(t, "100.64.131.20:8080", byStream[3].TunnelDestination)
	assert.Equal(t, "sb2-client", byStream[3].SourceWorkload)
}

// If a still-open connection's stream state is evicted anyway (idle past the TTL), the peer's
// dynamic table outlives it. The recreated stream starts desynced: later CONNECTs that
// reference the table are skipped and counted, with no reset loop. Close clears the mark.
func TestEvictedLiveConnectionRestartsDesynced(t *testing.T) {
	cfg := DefaultConfig()
	cfg.IdleStreamTTL = 10 * time.Second
	dec := New(cfg)
	pooled := makeTuple("100.64.69.245", 41100, "100.64.132.19", 15008, 4026532672)
	var hbuf bytes.Buffer
	henc := hpack.NewEncoder(&hbuf)

	t0 := uint64(1000 * time.Second)
	wire := append(append([]byte(nil), h2Preface...), headersFrame(t, 1, hboneConnect(t, henc, &hbuf, "100.64.131.20:8080", "sb2-client"))...)
	dec.HandleEvent(dataEvent(pooled, mesh.ProxyTypeZtunnel, mesh.DirectionTX, 0x100, t0, wire, true))

	t1 := t0 + uint64(20*time.Second)
	other := makeTuple("100.64.69.250", 41200, "100.64.132.19", 15008, 4026532672)
	dec.HandleEvent(dataEvent(other, mesh.ProxyTypeZtunnel, mesh.DirectionTX, 0x200, t1, h2Preface, true))
	dec.Drain(t1)
	require.Equal(t, uint64(1), dec.Stats().StreamEvictions)

	for i, sid := range []uint32{3, 5, 7} {
		dec.HandleEvent(dataEvent(pooled, mesh.ProxyTypeZtunnel, mesh.DirectionTX, 0x100, t1+uint64(i+1),
			headersFrame(t, sid, hboneConnect(t, henc, &hbuf, "100.64.131.20:8080", "sb2-client")), true))
	}
	st := dec.Stats()
	assert.Equal(t, uint64(1), st.H2StreamsRecreatedDesynced)
	assert.Equal(t, uint64(1), st.H2HPACKDesyncs)
	assert.Zero(t, st.H2HPACKResets)
	assert.Equal(t, uint64(3), st.H2HPACKDesyncSkipped)
	assert.Equal(t, uint64(1), st.TunnelOpens)

	// Evicted again while idle, then closed: the close clears the mark for that connection.
	t2 := t1 + uint64(30*time.Second)
	dec.HandleEvent(dataEvent(other, mesh.ProxyTypeZtunnel, mesh.DirectionTX, 0x200, t2, dataFrame(t, 1, "x"), true))
	dec.Drain(t2)
	require.Len(t, dec.evictedH2, 1)
	dec.HandleEvent(mesh.Event{Header: mesh.EventHeader{TsNs: t2 + 1, Tuple: pooled, HandlePtr: 0x100, Pid: 9729,
		EventType: mesh.EventTypeClose, ProxyType: mesh.ProxyTypeZtunnel, Dir: mesh.DirectionTX, Flags: mesh.FlagTupleBound | mesh.FlagCloseNotify}})
	assert.Empty(t, dec.evictedH2)
}

// Randomized safety check for desync recovery: a peer encoder emits header blocks drawn from a
// small pool (repeats become dynamic-table references) plus unique values (inserts that turn
// the table over), with occasional table size changes. The decoder attaches after the first
// blocks, so it starts out of step. Every block it emits must match what was encoded, and it
// must get back to decoding.
func TestDesyncRecoveryNeverEmitsWrongFields(t *testing.T) {
	for _, seed := range []int64{1, 2, 3, 4, 5} {
		rng := rand.New(rand.NewSource(seed))
		var hbuf bytes.Buffer
		enc := hpack.NewEncoder(&hbuf)
		names := []string{":authority", "forwarded", "baggage", "traceparent", "x-envoy-peer", "x-request-id"}
		pool := []string{"a", "bb", "ccc", "10.0.0.1:8080", "k8s.workload.name=client", `for="10.9.9.9:1"`}

		const blocks, lost = 3000, 25
		truth := map[uint32][]hpack.HeaderField{}
		var wire [][]byte
		for i := 0; i < blocks; i++ {
			if rng.Intn(200) == 0 {
				enc.SetMaxDynamicTableSize(uint32(256 + rng.Intn(3841)))
			}
			hbuf.Reset()
			var fields []hpack.HeaderField
			for j, n := 0, 2+rng.Intn(5); j < n; j++ {
				v := pool[rng.Intn(len(pool))]
				if rng.Intn(3) == 0 {
					v = fmt.Sprintf("unique-%d-%d-%s", i, j, strings.Repeat("x", rng.Intn(60)))
				}
				hf := hpack.HeaderField{Name: names[rng.Intn(len(names))], Value: v, Sensitive: rng.Intn(20) == 0}
				require.NoError(t, enc.WriteField(hf))
				fields = append(fields, hpack.HeaderField{Name: hf.Name, Value: hf.Value})
			}
			sid := uint32(2*i + 1)
			truth[sid] = fields
			wire = append(wire, headersFrame(t, sid, append([]byte(nil), hbuf.Bytes()...)))
		}

		var stats Stats
		s := newH2Stream(256 * 1024)
		emitted := 0
		emittedWhileDesynced := 0
		for _, w := range wire[lost:] {
			desyncedBefore := s.desynced
			desyncsBefore := stats.H2HPACKDesyncs
			s.feed(w, &stats, h2Callbacks{onHeaders: func(sid uint32, got []hpack.HeaderField, _ bool) {
				emitted++
				// Desynced before or during this block (a stream with an empty table desyncs on
				// its first failure and reads that block through the insert model).
				desynced := desyncedBefore || s.desynced || stats.H2HPACKDesyncs > desyncsBefore
				if desynced {
					emittedWhileDesynced++
				}
				// Every emitted field must be one the peer sent, in order (a desynced block may
				// leave out fields whose entry predates the desync, never alter one).
				want := truth[sid]
				k := 0
				for _, g := range got {
					for k < len(want) && (want[k].Name != g.Name || want[k].Value != g.Value) {
						if !desynced {
							t.Fatalf("seed %d stream %d: in-sync decode differs: got %v want %v", seed, sid, got, want)
						}
						k++
					}
					require.Less(t, k, len(want), "seed %d stream %d: emitted %v not in %v", seed, sid, got, want)
					k++
				}
				if !desynced {
					require.Len(t, got, len(want), "seed %d stream %d", seed, sid)
				}
			}})
		}
		assert.NotZero(t, stats.H2HPACKDesyncs, "seed %d", seed)
		assert.NotZero(t, stats.H2HPACKResyncs, "seed %d: never recovered", seed)
		assert.NotZero(t, emittedWhileDesynced, "seed %d", seed)
		assert.Greater(t, emitted, blocks/2, "seed %d", seed)
		t.Logf("seed %d: emitted %d/%d, while desynced %d, %+v", seed, emitted, blocks-lost, emittedWhileDesynced,
			[]uint64{stats.H2HPACKResets, stats.H2HPACKDesyncs, stats.H2HPACKDesyncSkipped, stats.H2HPACKDesyncDecoded, stats.H2HPACKResyncs})
	}
}

// A pooled HBONE connection that desynced at attach (its first CONNECT was never seen) used
// to stay dark for as long as the pool kept it open. The stream now learns the peer's inserts
// as they happen and decodes what resolves. Headers whose every new value is inserted under a
// reference to the previous entry's name (here a per-tunnel forwarded and traceparent) keep a
// name the stream never saw, so they are left out; the rest of the CONNECT is reported.
func TestDesyncedPooledStreamRecovers(t *testing.T) {
	dec := New(DefaultConfig())
	tuple := makeTuple("100.64.69.245", 41300, "100.64.132.19", 15008, 4026532672)
	var hbuf bytes.Buffer
	henc := hpack.NewEncoder(&hbuf)
	connect := func(i int) []byte {
		return encodeHPACK(t, henc, &hbuf,
			[2]string{":method", "CONNECT"},
			[2]string{":authority", fmt.Sprintf("100.64.131.%d:8080", 20+i%3)},
			[2]string{"forwarded", fmt.Sprintf(`for="100.64.69.245:%d";host=sb2-server.sb2-servers.svc.cluster.local`, 50000+i)},
			[2]string{"baggage", "k8s.namespace.name=sb2-clients,k8s.workload.name=sb2-client"},
			[2]string{"traceparent", fmt.Sprintf("00-%032x-%016x-01", i+1, i+1)},
		)
	}
	_ = connect(0) // lost: inserted before the probes attached

	const total = 200
	for i := 1; i <= total; i++ {
		dec.HandleEvent(dataEvent(tuple, mesh.ProxyTypeZtunnel, mesh.DirectionTX, 0x100, uint64(1000+i), headersFrame(t, uint32(2*i+1), connect(i)), true))
	}

	st := dec.Stats()
	assert.Equal(t, uint64(1), st.H2HPACKDesyncs)
	assert.Zero(t, st.H2HPACKResets, "a stream with an empty table desyncs on its first failure, without resets")
	assert.Greater(t, st.TunnelOpens, uint64(total-60), "most CONNECTs are reported again")
	assert.NotZero(t, st.H2HPACKDesyncPartial)
	for _, r := range dec.Snapshot().Tunnels {
		i := int(r.StreamID-1) / 2
		assert.Equal(t, fmt.Sprintf("100.64.131.%d:8080", 20+i%3), r.TunnelDestination, "stream %d", r.StreamID)
		assert.Equal(t, "sb2-client", r.SourceWorkload, "stream %d", r.StreamID)
		// Left out (unknown name) or exact: never another tunnel's value.
		if r.Traceparent != "" {
			assert.Equal(t, fmt.Sprintf("00-%032x-%016x-01", i+1, i+1), r.Traceparent, "stream %d", r.StreamID)
		}
		if r.OriginalSource != "" {
			assert.Equal(t, fmt.Sprintf("100.64.69.245:%d", 50000+i), r.OriginalSource, "stream %d", r.StreamID)
		}
	}
	t.Logf("resets=%d desyncs=%d skipped=%d decoded=%d partial=%d resyncs=%d opens=%d", st.H2HPACKResets, st.H2HPACKDesyncs,
		st.H2HPACKDesyncSkipped, st.H2HPACKDesyncDecoded, st.H2HPACKDesyncPartial, st.H2HPACKResyncs, st.TunnelOpens)
}

// When every header the peer re-inserts after the desync carries a literal or static name,
// the stream re-learns the whole table and returns to the normal decoder.
func TestDesyncedPooledStreamResyncsFromTrackedInserts(t *testing.T) {
	dec := New(DefaultConfig())
	tuple := makeTuple("100.64.69.245", 41400, "100.64.132.19", 15008, 4026532672)
	var hbuf bytes.Buffer
	henc := hpack.NewEncoder(&hbuf)
	connect := func(i int) []byte {
		// :authority and :path have static names; the rest repeat exact values, so once the
		// peer evicts the lost entries it re-inserts them under literal names.
		return encodeHPACK(t, henc, &hbuf,
			[2]string{":method", "CONNECT"},
			[2]string{":authority", fmt.Sprintf("100.64.131.%d:%d", i%250, 8000+i)},
			[2]string{":path", fmt.Sprintf("/%064d", i)},
			[2]string{"baggage", "k8s.namespace.name=sb2-clients,k8s.workload.name=sb2-client"},
		)
	}
	_ = connect(0) // lost

	const total = 120
	for i := 1; i <= total; i++ {
		dec.HandleEvent(dataEvent(tuple, mesh.ProxyTypeZtunnel, mesh.DirectionTX, 0x100, uint64(1000+i), headersFrame(t, uint32(2*i+1), connect(i)), true))
	}
	st := dec.Stats()
	require.Equal(t, uint64(1), st.H2HPACKDesyncs)
	require.Equal(t, uint64(1), st.H2HPACKResyncs, "the stream must return to the normal decoder")
	for _, r := range dec.Snapshot().Tunnels {
		i := int(r.StreamID-1) / 2
		assert.Equal(t, fmt.Sprintf("100.64.131.%d:%d", i%250, 8000+i), r.TunnelDestination, "stream %d", r.StreamID)
		if r.SourceWorkload != "" {
			assert.Equal(t, "sb2-client", r.SourceWorkload, "stream %d", r.StreamID)
		}
	}

	// After the resync nothing is skipped or partial, and later CONNECTs decode in full.
	skipped, partial, opens := st.H2HPACKDesyncSkipped, st.H2HPACKDesyncPartial, st.TunnelOpens
	for i := total + 1; i <= total+20; i++ {
		dec.HandleEvent(dataEvent(tuple, mesh.ProxyTypeZtunnel, mesh.DirectionTX, 0x100, uint64(1000+i), headersFrame(t, uint32(2*i+1), connect(i)), true))
	}
	st = dec.Stats()
	assert.Equal(t, skipped, st.H2HPACKDesyncSkipped)
	assert.Equal(t, partial, st.H2HPACKDesyncPartial)
	assert.Equal(t, opens+20, st.TunnelOpens)
	assert.Zero(t, st.H2HPACKResets)
	byStream := tunnelsByStream(dec.Snapshot())
	for i := total + 1; i <= total+20; i++ {
		assert.Equal(t, "sb2-client", byStream[uint32(2*i+1)].SourceWorkload)
	}
}

// A known loss on a desynced stream (here a HEADERS frame whose CONTINUATION still arrives)
// may have hidden inserts, which would shift every tracked index: the stream must forget the
// inserts it tracked rather than resolve references against them.
func TestDesyncModelForgetsInsertsOnLoss(t *testing.T) {
	var stats Stats
	s := newH2Stream(256 * 1024)
	s.markDesynced(&stats)
	var hbuf bytes.Buffer
	enc := hpack.NewEncoder(&hbuf)
	var got [][]hpack.HeaderField
	cb := h2Callbacks{onHeaders: func(_ uint32, f []hpack.HeaderField, _ bool) { got = append(got, f) }}

	s.feed(headersFrame(t, 1, encodeHPACK(t, enc, &hbuf, [2]string{"x-peer", "one"})), &stats, cb)
	require.Len(t, got, 1, "a literal-name insert decodes while desynced")

	// Lost: HEADERS inserting x-peer=two (named after the tracked entry). Only its CONTINUATION arrives.
	_ = encodeHPACK(t, enc, &hbuf, [2]string{"x-peer", "two"})
	s.feed(buildH2Frames(t, func(fr *http2.Framer) { require.NoError(t, fr.WriteContinuation(3, true, nil)) }), &stats, cb)

	// x-peer=two is now the newest entry on the peer; the stale model would resolve it to "one".
	s.feed(headersFrame(t, 5, encodeHPACK(t, enc, &hbuf, [2]string{"x-peer", "two"})), &stats, cb)
	assert.Len(t, got, 1, "the reference must not resolve: %v", got)
	assert.Equal(t, uint64(1), stats.H2HPACKDesyncSkipped)
}

// The desync model's memory is bounded by bytes as well as entries; dropped (oldest) entries
// only become unresolvable.
func TestDesyncModelBounds(t *testing.T) {
	var m desyncModel
	big := strings.Repeat("v", 8*1024)
	for i := 0; i < 100; i++ {
		m.insert(hpackEntry{name: "x-big", value: big, known: true})
	}
	assert.LessOrEqual(t, m.bytes, maxDesyncModelBytes)
	assert.Less(t, len(m.ents), 10)
	_, ok := m.field(hpackStaticTableLen + 1 + uint64(len(m.ents)))
	assert.False(t, ok, "entries past the model are unresolvable")

	for i := 0; i < 3*maxDesyncModelEntries; i++ {
		m.insert(hpackEntry{name: "a", value: "b", known: true})
	}
	assert.Equal(t, maxDesyncModelEntries, len(m.ents))
	assert.Equal(t, maxDesyncModelEntries*(2+32), m.bytes)
}

// A whole-node reconnect burst can push a ztunnel handle past MaxPendingPerHandle before its
// bind arrives. The cap drops the oldest events, which hold the preface and the first
// CONNECT, whose HPACK inserts every later CONNECT on the pooled connection references.
// The dropped events are parsed so their inserts survive: later CONNECTs decode in full.
func TestPreBindOverflowKeepsFirstHeadersInserts(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MaxPendingPerHandle = 2
	dec := New(cfg)
	tuple := makeTuple("100.64.0.25", 41500, "100.64.132.19", 15008, 4026532672)
	var hbuf bytes.Buffer
	henc := hpack.NewEncoder(&hbuf)
	connect := func(i int) []byte {
		return encodeHPACK(t, henc, &hbuf,
			[2]string{":method", "CONNECT"},
			[2]string{":authority", "100.64.131.20:8080"},
			[2]string{"forwarded", fmt.Sprintf(`for="100.64.0.25:%d";host=sb2-server.sb2-servers.svc.cluster.local`, 50000+i)},
			[2]string{"baggage", "k8s.namespace.name=clients,k8s.workload.name=client"},
			[2]string{"traceparent", fmt.Sprintf("00-%032x-%016x-01", i+1, i+1)},
		)
	}
	// The first CONNECT (stream 1) is split across the first two records; both get dropped.
	first := append(append([]byte(nil), h2Preface...), headersFrame(t, 1, connect(0))...)
	cut := len(first) / 2
	unbound := [][]byte{first[:cut], first[cut:]}
	for i := 1; i <= 2; i++ {
		unbound = append(unbound, headersFrame(t, uint32(2*i+1), connect(i)))
	}
	for i, p := range unbound {
		dec.HandleEvent(dataEvent(mesh.RawConnTuple{}, mesh.ProxyTypeZtunnel, mesh.DirectionTX, 0x700, uint64(1000+i), p, false))
	}
	st := dec.Stats()
	require.Equal(t, uint64(2), st.PreBindOverflow)
	require.Equal(t, uint64(2), st.PreBindShadowed)

	dec.HandleEvent(mesh.Event{Header: mesh.EventHeader{TsNs: 2000, Tuple: tuple, HandlePtr: 0x700, Pid: 9729,
		EventType: mesh.EventTypeBind, ProxyType: mesh.ProxyTypeZtunnel, Dir: mesh.DirectionTX, Flags: mesh.FlagTupleBound}})
	for i := 3; i <= 5; i++ {
		dec.HandleEvent(dataEvent(tuple, mesh.ProxyTypeZtunnel, mesh.DirectionTX, 0x700, uint64(3000+i), headersFrame(t, uint32(2*i+1), connect(i)), true))
	}

	st = dec.Stats()
	assert.Equal(t, uint64(1), st.PreBindShadowAdopted)
	assert.Zero(t, st.PreBindLossReplays)
	assert.Zero(t, st.H2HPACKResets)
	assert.Zero(t, st.H2HPACKDesyncs)
	assert.Zero(t, st.H2HPACKDesyncPartial)
	byStream := tunnelsByStream(dec.Snapshot())
	assert.NotContains(t, byStream, uint32(1), "the dropped CONNECT's own record is lost")
	for i := 1; i <= 5; i++ {
		r, ok := byStream[uint32(2*i+1)]
		require.True(t, ok, "stream %d", 2*i+1)
		assert.Equal(t, fmt.Sprintf("100.64.0.25:%d", 50000+i), r.OriginalSource, "stream %d", r.StreamID)
		assert.Equal(t, "sb2-server.sb2-servers.svc.cluster.local", r.DestinationService, "stream %d", r.StreamID)
		assert.Equal(t, fmt.Sprintf("00-%032x-%016x-01", i+1, i+1), r.Traceparent, "stream %d", r.StreamID)
		assert.Equal(t, "clients", r.SourceNamespace, "stream %d", r.StreamID)
	}
}

// ztunnelConnectSensitiveMethod encodes a CONNECT whose :method is never indexed (so it
// always resolves), with per-stream forwarded and traceparent values. Each new value is
// inserted under a reference to the previous entry's name, as real encoders do.
func ztunnelConnectSensitiveMethod(t *testing.T, enc *hpack.Encoder, buf *bytes.Buffer, i int) []byte {
	t.Helper()
	buf.Reset()
	for _, hf := range []hpack.HeaderField{
		{Name: ":method", Value: "CONNECT", Sensitive: true},
		{Name: ":authority", Value: fmt.Sprintf("100.64.131.%d:8080", 20+i%3)},
		{Name: "forwarded", Value: fmt.Sprintf(`for="100.64.0.28:%d";host=direct-server.servers.svc.cluster.local`, 40000+i)},
		{Name: "baggage", Value: "k8s.namespace.name=clients,k8s.workload.name=client-28"},
		{Name: "traceparent", Value: fmt.Sprintf("00-%032x-%016x-01", i+1, i+1)},
	} {
		require.NoError(t, enc.WriteField(hf))
	}
	return append([]byte(nil), buf.Bytes()...)
}

// A ztunnel connection whose first CONNECT went out before the probes attached: later CONNECTs
// name forwarded and traceparent by reference to entries never seen. Their values strictly
// match RFC 7239 Forwarded and W3C traceparent, which names the chain, and the exact index
// tracking carries the learned name to every later stream.
func TestDesyncedZtunnelLearnsNamesFromValues(t *testing.T) {
	dec := New(DefaultConfig())
	tuple := makeTuple("100.64.0.28", 55440, "100.64.132.19", 15008, 4026532672)
	var hbuf bytes.Buffer
	henc := hpack.NewEncoder(&hbuf)
	// Sent before the uprobes attached. Its :authority (100.64.131.20) is only ever referenced
	// afterwards, so CONNECTs to that backend stay unreported until the peer evicts the entry.
	_ = ztunnelConnectSensitiveMethod(t, henc, &hbuf, 0)

	const n = 30
	for i := 1; i <= n; i++ {
		dec.HandleEvent(dataEvent(tuple, mesh.ProxyTypeZtunnel, mesh.DirectionTX, 0x100, uint64(1000+i),
			headersFrame(t, uint32(2*i+1), ztunnelConnectSensitiveMethod(t, henc, &hbuf, i)), true))
	}

	st := dec.Stats()
	assert.Equal(t, uint64(2), st.H2HPACKNamesLearned, "forwarded and traceparent, once each")
	assert.Zero(t, st.H2HPACKNameLearnConflicts)
	assert.Zero(t, st.H2HPACKResets)
	byStream := tunnelsByStream(dec.Snapshot())
	reported := 0
	for i := 1; i <= n; i++ {
		r, ok := byStream[uint32(2*i+1)]
		if !ok {
			// Only CONNECTs to the backend whose :authority entry predates the gap, until the
			// peer evicts that entry and inserts it again.
			assert.Zero(t, i%3, "stream %d", 2*i+1)
			continue
		}
		reported++
		assert.Equal(t, fmt.Sprintf("100.64.131.%d:8080", 20+i%3), r.TunnelDestination, "stream %d", r.StreamID)
		assert.Equal(t, fmt.Sprintf("100.64.0.28:%d", 40000+i), r.OriginalSource, "stream %d", r.StreamID)
		assert.Equal(t, "direct-server.servers.svc.cluster.local", r.DestinationService, "stream %d", r.StreamID)
		assert.Equal(t, fmt.Sprintf("00-%032x-%016x-01", i+1, i+1), r.Traceparent, "stream %d", r.StreamID)
	}
	assert.GreaterOrEqual(t, reported, n-n/3)
	assert.NotZero(t, st.TunnelsWithoutAuthority)
	t.Logf("reported %d/%d, without authority %d", reported, n, st.TunnelsWithoutAuthority)
}

// Names are learned only on ztunnel streams (fixed CONNECT header set), and a learned name is
// dropped for good, and counted, as soon as the same chain carries a value of another shape.
func TestLearnedNameConflictsAndScope(t *testing.T) {
	trace := func(i int) string { return fmt.Sprintf("00-%032x-%016x-01", i, i) }
	run := func(learn bool, values ...string) ([][]hpack.HeaderField, Stats) {
		var stats Stats
		s := newH2Stream(256 * 1024)
		s.learnNames = learn
		s.markDesynced(&stats)
		var hbuf bytes.Buffer
		enc := hpack.NewEncoder(&hbuf)
		_ = encodeHPACK(t, enc, &hbuf, [2]string{"x-app-header", "lost"}) // never delivered
		var got [][]hpack.HeaderField
		for i, v := range values {
			s.feed(headersFrame(t, uint32(2*i+1), encodeHPACK(t, enc, &hbuf, [2]string{"x-app-header", v})), &stats,
				h2Callbacks{onHeaders: func(_ uint32, f []hpack.HeaderField, _ bool) { got = append(got, f) }})
		}
		return got, stats
	}

	// Envoy-style stream: no learning, the unknown-name fields stay out.
	got, stats := run(false, trace(1), trace(2))
	assert.Empty(t, got)
	assert.Zero(t, stats.H2HPACKNamesLearned)

	// A chain learned as traceparent, then a Forwarded-shaped value, then traceparent again:
	// the conflict drops the name, and the chain is never named again.
	got, stats = run(true, trace(1), trace(2), `for="10.0.0.1:1"`, trace(3), "plain")
	require.Len(t, got, 2)
	assert.Equal(t, []hpack.HeaderField{{Name: "traceparent", Value: trace(1)}}, got[0])
	assert.Equal(t, []hpack.HeaderField{{Name: "traceparent", Value: trace(2)}}, got[1])
	assert.Equal(t, uint64(1), stats.H2HPACKNamesLearned)
	assert.Equal(t, uint64(1), stats.H2HPACKNameLearnConflicts)

	// Strict shapes only.
	for v, want := range map[string]string{
		trace(7): "traceparent",
		"00-" + strings.Repeat("0", 32) + "-0000000000000007-01":       "",
		"00-ABCDEF" + strings.Repeat("0", 26) + "-0000000000000007-01": "",
		trace(7) + "-extra": "",
		`for="100.64.0.28:40001";host=svc.ns.svc.cluster.local`: "forwarded",
		`for=192.0.2.43, for="[2001:db8:cafe::17]";proto=https`: "forwarded",
		`for=192.0.2.43:80`:   "",
		`host=svc;proto=http`: "",
		"192.0.2.43":          "",
		`for="a\"b"`:          "",
	} {
		assert.Equal(t, want, valueShapeName(v), "value %q", v)
	}
}

// A waypoint's inbound HBONE connection from ztunnel that was open before the probes attached.
// ztunnel is the HPACK encoder on Envoy's RX side, so the same strict shapes name forwarded
// and traceparent, and the recovered terminate records carry the forwarded original source.
// Envoy's own TX side (its encoder) never learns, and learned names stay on their stream.
func TestDesyncedEnvoyTerminateLearnsNames(t *testing.T) {
	dec := New(DefaultConfig())
	in := makeTuple("100.64.132.19", 15008, "100.64.0.28", 55440, 4026532516)
	out := makeTuple("100.64.132.19", 52290, "100.64.131.20", 15008, 4026532516)
	var ibuf, obuf bytes.Buffer
	ienc, oenc := hpack.NewEncoder(&ibuf), hpack.NewEncoder(&obuf)
	_ = ztunnelConnectSensitiveMethod(t, ienc, &ibuf, 0) // before attach
	_ = ztunnelConnectSensitiveMethod(t, oenc, &obuf, 0)

	const n = 30
	for i := 1; i <= n; i++ {
		sid := uint32(2*i + 1)
		dec.HandleEvent(dataEvent(in, mesh.ProxyTypeEnvoy, mesh.DirectionRX, 0x200, uint64(1000+2*i),
			headersFrame(t, sid, ztunnelConnectSensitiveMethod(t, ienc, &ibuf, i)), true))
		dec.HandleEvent(dataEvent(out, mesh.ProxyTypeEnvoy, mesh.DirectionTX, 0x300, uint64(1001+2*i),
			headersFrame(t, sid, ztunnelConnectSensitiveMethod(t, oenc, &obuf, i)), true))
	}

	st := dec.Stats()
	assert.Equal(t, uint64(2), st.H2HPACKNamesLearned, "forwarded and traceparent, on the RX stream only")
	assert.Zero(t, st.H2HPACKNameLearnConflicts)
	reported := 0
	for _, r := range dec.Snapshot().Tunnels {
		require.Equal(t, mesh.ProxyTypeEnvoy, r.ProxyType)
		i := int(r.StreamID-1) / 2
		if r.Dir == mesh.DirectionTX {
			assert.Empty(t, r.OriginalSource, "TX stream %d", r.StreamID)
			assert.Empty(t, r.Forwarded, "TX stream %d", r.StreamID)
			assert.Empty(t, r.Traceparent, "TX stream %d", r.StreamID)
			continue
		}
		reported++
		fwd := fmt.Sprintf(`for="100.64.0.28:%d";host=direct-server.servers.svc.cluster.local`, 40000+i)
		assert.Equal(t, fmt.Sprintf("100.64.131.%d:8080", 20+i%3), r.TunnelDestination, "stream %d", r.StreamID)
		assert.Equal(t, fwd, r.Forwarded, "stream %d", r.StreamID)
		assert.Equal(t, fmt.Sprintf("100.64.0.28:%d", 40000+i), r.OriginalSource, "stream %d", r.StreamID)
		assert.Equal(t, "direct-server.servers.svc.cluster.local", r.DestinationService, "stream %d", r.StreamID)
		assert.Equal(t, fmt.Sprintf("00-%032x-%016x-01", i+1, i+1), r.Traceparent, "stream %d", r.StreamID)
	}
	assert.GreaterOrEqual(t, reported, n-n/3)
}

// On an Envoy terminate stream, a forwarded chain that later carries a value of another shape
// loses its learned name for good, so no later CONNECT gets an original source from it.
func TestDesyncedEnvoyTerminateLearnConflict(t *testing.T) {
	dec := New(DefaultConfig())
	in := makeTuple("100.64.132.19", 15008, "100.64.0.28", 55440, 4026532516)
	var hbuf bytes.Buffer
	enc := hpack.NewEncoder(&hbuf)
	connect := func(fwd string) []byte {
		hbuf.Reset()
		for _, hf := range []hpack.HeaderField{
			{Name: ":method", Value: "CONNECT", Sensitive: true},
			{Name: ":authority", Value: "100.64.131.20:8080", Sensitive: true},
			{Name: "forwarded", Value: fwd},
		} {
			require.NoError(t, enc.WriteField(hf))
		}
		return append([]byte(nil), hbuf.Bytes()...)
	}
	_ = connect(`for="100.64.0.28:39999"`) // before attach
	values := []string{`for="100.64.0.28:40001"`, `for="100.64.0.28:40002"`, "not-a-forwarded-value", `for="100.64.0.28:40004"`}
	for i, v := range values {
		dec.HandleEvent(dataEvent(in, mesh.ProxyTypeEnvoy, mesh.DirectionRX, 0x200, uint64(1000+i),
			headersFrame(t, uint32(2*i+1), connect(v)), true))
	}

	st := dec.Stats()
	assert.Equal(t, uint64(1), st.H2HPACKNamesLearned)
	assert.Equal(t, uint64(1), st.H2HPACKNameLearnConflicts)
	byStream := tunnelsByStream(dec.Snapshot())
	assert.Equal(t, "100.64.0.28:40001", byStream[1].OriginalSource)
	assert.Equal(t, "100.64.0.28:40002", byStream[3].OriginalSource)
	assert.Empty(t, byStream[5].OriginalSource)
	assert.Empty(t, byStream[7].OriginalSource, "a poisoned name is never learned again")
}

func TestLearnsNamesScope(t *testing.T) {
	for _, tc := range []struct {
		proxy mesh.ProxyType
		dir   mesh.Direction
		proto Protocol
		want  bool
	}{
		{mesh.ProxyTypeZtunnel, mesh.DirectionTX, ProtocolHBONE, true},
		{mesh.ProxyTypeZtunnel, mesh.DirectionRX, ProtocolHBONE, true},
		{mesh.ProxyTypeEnvoy, mesh.DirectionRX, ProtocolHBONE, true},
		{mesh.ProxyTypeEnvoy, mesh.DirectionTX, ProtocolHBONE, false},
		{mesh.ProxyTypeEnvoy, mesh.DirectionRX, ProtocolHTTP2, false},
		{mesh.ProxyTypeEnvoy, mesh.DirectionTX, ProtocolHTTP2, false},
	} {
		st := &streamState{key: streamKey{proxyType: tc.proxy, dir: tc.dir}, proto: tc.proto}
		assert.Equal(t, tc.want, learnsNames(st), "%v %v %v", tc.proxy, tc.dir, tc.proto)
	}
}
