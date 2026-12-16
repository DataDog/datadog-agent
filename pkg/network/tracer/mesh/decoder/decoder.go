// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package decoder

import (
	"net"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/net/http2/hpack"

	"github.com/DataDog/datadog-agent/pkg/network/tracer/mesh"
)

const (
	orderCompactBase        = 4096
	maxHTTP1PendingPerConn  = 64
	maxH2L7InFlight         = 16384
	maxPendingBodyWaitBytes = 256 * 1024
)

type handleKey struct {
	pid       uint32
	handlePtr uint64
}

type streamKey struct {
	conn      mesh.ConnKey
	proxyType mesh.ProxyType
	dir       mesh.Direction
}

type tunnelKey struct {
	conn     mesh.ConnKey
	streamID uint32
}

type http1QueueKey struct {
	conn          mesh.ConnKey
	outerStreamID uint32
}

type h2L7Key struct {
	conn          mesh.ConnKey
	outerStreamID uint32
	streamID      uint32
}

type bufferedEvent struct {
	hdr     mesh.EventHeader
	payload []byte
}

// pendingHandle holds the unbound data events of one (pid, handle) in arrival order.
type pendingHandle struct {
	events []bufferedEvent
	bytes  int
	lost   bool // older events were dropped by the cap, so the replay starts after a gap
	// shadow parses the ztunnel events the cap drops, in order, so the HPACK dynamic-table
	// inserts they carry survive the drop. Only the dropped events' own callbacks (their
	// tunnel records) are lost. It is adopted as the connection's parser on replay when the
	// connection has no stream yet; otherwise the drop counts as a loss.
	shadow *h2Stream
}

type http1ParserState struct {
	buf           []byte
	bodyRemaining int64 // > 0 when skipping remaining fixed Content-Length body across chunks
	// headNoted: the response being parsed was noted for response-path pairing when
	// its head arrived, before its chunked body completed.
	headNoted bool
}

type streamState struct {
	key       streamKey
	proto     Protocol
	lastTsNs  uint64
	orderTsNs uint64 // lastTsNs when the key was (re)queued in streamOrder, for second-chance eviction
	h2        *h2Stream
	// startDesynced is set when this connection's HPACK state was evicted while the connection
	// was still open: the peer's dynamic table carries on, so a fresh decoder would be out of step.
	startDesynced bool
	http1         http1ParserState
	probeBytes    int // bytes seen before deciding opaque TCP

	// Sidecar Leg 1 pairing state (plaintext RX streams only).
	leg1L4Recorded bool                 // the first fingerprintable chunk was indexed
	leg1Reqs       []leg1Request        // outstanding HTTP/1.1 requests, oldest first
	leg1H2Reqs     map[uint32]*L7Record // outstanding HTTP/2 requests by stream ID
	leg1RespH2     *h2Stream            // parser for Envoy's HTTP/2 responses on this connection
}

type leg1Request struct {
	rec    *L7Record
	readNs uint64 // timestamp of the read that carried the request
}

// maxLeg1H2Outstanding bounds leg1H2Reqs per connection; past it the map is reset and
// the dropped entries fall back to the age bound.
const maxLeg1H2Outstanding = 1024

type tunnelState struct {
	rec           TunnelRecord
	deltaSent     uint64
	deltaReceived uint64
	// Optional inner-HBONE L7 parser for Envoy waypoint tunnels (one per direction).
	innerTX *innerL7State
	innerRX *innerL7State
}

type innerL7State struct {
	proto Protocol
	h2    *h2Stream
	http1 http1ParserState
}

// Decoder consumes correlated ringbuf events from mesh.CaptureManager and
// produces bounded HBONE tunnel and Envoy L7 attribution records.
type Decoder struct {
	cfg Config
	mu  sync.Mutex

	// Pre-bind buffer for data events emitted before their handle is bound to a tuple:
	// ztunnel TX call #1 (bound by EventTypeBind from kprobe/tcp_sendmsg), and Envoy SSL*
	// reads and writes that precede the tcp_sendmsg/tcp_recvmsg bind (Envoy has no bind
	// event; its next bound data event for the same handle triggers the replay). Losing
	// these would lose HPACK dynamic-table inserts and desync the connection.
	pending      map[handleKey]*pendingHandle
	pendingOrder []handleKey
	pendingBytes int

	// Unidirectional stream parsers keyed by (ConnKey, ProxyType, Dir).
	// Keying by ConnKey makes TLS 1.3 KeyUpdate ctx rotations completely transparent.
	streams     map[streamKey]*streamState
	streamOrder []streamKey
	// Streams whose HPACK state was evicted before their connection closed. Bounded FIFO.
	evictedH2      map[streamKey]struct{}
	evictedH2Order []streamKey
	// Newest event timestamp seen (bpf_ktime_get_ns domain), the reference for idle eviction.
	maxEventTsNs uint64

	// Tracked HBONE tunnels keyed by (ConnKey, StreamID) so TX and RX DATA bytes
	// accumulate onto the same tunnel record.
	tunnels       map[tunnelKey]*tunnelState
	tunnelOrder   []tunnelKey
	closedTunnels []TunnelRecord

	// In-flight HTTP/1.1 requests awaiting responses on the reverse direction of (ConnKey, OuterStreamID).
	http1InFlight map[http1QueueKey][]*L7Record

	// In-flight HTTP/2 L7 requests accumulating RequestBytes and ResponseBytes across DATA frames.
	h2L7InFlight map[h2L7Key]*L7Record

	// Cross-waypoint correlators (L4 TCP payload fingerprinting & L7 inner-HBONE pairing).
	waypointL4 *waypointL4Correlator
	waypointL7 *waypointL7Correlator

	// Completed Envoy L7 attribution records (sidecar mTLS + waypoint inner-HBONE L7).
	l7Records []L7Record

	// Response-path pairing state; see response_pairing.go.
	fallbackPairs map[*L7Record]*fallbackPair
	// fallbackByOutID indexes fallback-paired records by outbound x-request-id, so a
	// retry's confirmation also settles the earlier attempts.
	fallbackByOutID map[l7IDKey][]*L7Record
	respReads       map[pidTid][]*responseRead
	ambWrites       map[pidTid][]*ambiguousWrite
	unconfirmed     map[*L7Record]*emittedPair
	debugWrites     map[pidTid][]PairingDebugWrite // pairing debug: recent downstream writes per worker
	l7Evicted       uint64                         // records evicted from the front of l7Records since the last Drain
	held            []heldRecord
	nowNs           uint64 // timestamp of the event being handled

	stats Stats
}

// New creates a bounded mesh protocol Decoder.
func New(cfg Config) *Decoder {
	cfg.setDefaults()
	return &Decoder{
		cfg:             cfg,
		pending:         make(map[handleKey]*pendingHandle),
		streams:         make(map[streamKey]*streamState),
		evictedH2:       make(map[streamKey]struct{}),
		tunnels:         make(map[tunnelKey]*tunnelState),
		http1InFlight:   make(map[http1QueueKey][]*L7Record),
		h2L7InFlight:    make(map[h2L7Key]*L7Record),
		waypointL4:      newWaypointL4Correlator(),
		waypointL7:      newWaypointL7Correlator(),
		fallbackPairs:   make(map[*L7Record]*fallbackPair),
		fallbackByOutID: make(map[l7IDKey][]*L7Record),
		respReads:       make(map[pidTid][]*responseRead),
		ambWrites:       make(map[pidTid][]*ambiguousWrite),
		unconfirmed:     make(map[*L7Record]*emittedPair),
		debugWrites:     make(map[pidTid][]PairingDebugWrite),
	}
}

// HandleEvent processes a single ringbuf event in FIFO order.
func (d *Decoder) HandleEvent(ev mesh.Event) {
	d.mu.Lock()
	defer d.mu.Unlock()

	d.stats.EventsReceived++
	d.stats.BytesProcessed += uint64(len(ev.Payload))
	if ev.Header.TsNs > d.maxEventTsNs {
		d.maxEventTsNs = ev.Header.TsNs
	}
	if ev.Header.TsNs > d.nowNs {
		d.nowNs = ev.Header.TsNs
	}
	d.expireHeldLocked(d.nowNs)

	switch ev.Header.EventType {
	case mesh.EventTypeBind:
		d.stats.BindEvents++
		d.handleBindLocked(ev.Header)
	case mesh.EventTypeClose:
		d.stats.CloseEvents++
		d.handleCloseLocked(ev.Header)
	case mesh.EventTypeData:
		d.handleDataLocked(ev.Header, ev.Payload)
	}
}

func (d *Decoder) handleBindLocked(hdr mesh.EventHeader) {
	d.replayPendingLocked(handleKey{pid: hdr.Pid, handlePtr: hdr.HandlePtr}, hdr.Tuple, hdr.TsNs)
}

// replayPendingLocked feeds the buffered unbound events of hk, in order, as bound to tuple.
func (d *Decoder) replayPendingLocked(hk handleKey, tuple mesh.RawConnTuple, tsNs uint64) {
	ph, ok := d.pending[hk]
	if !ok {
		return
	}
	d.removePendingLocked(hk)

	ck := tuple.ToConnKey()
	if ph.shadow != nil && len(ph.events) > 0 {
		first := ph.events[0].hdr
		sk := streamKey{conn: ck, proxyType: first.ProxyType, dir: first.Dir}
		_, exists := d.streams[sk]
		_, evicted := d.evictedH2[sk] // the connection had history before this handle
		if !exists && !evicted {
			// A fresh connection: the shadow saw every dropped byte from the handle's first
			// event, so it carries on exactly where the buffered events resume.
			first.Tuple = tuple
			st := d.getOrCreateStreamLocked(ck, first)
			st.proto = ProtocolHBONE
			st.h2 = ph.shadow
			ph.lost = false
			d.stats.PreBindShadowAdopted++
		}
	}
	if ph.lost {
		// Events before these were dropped. If the connection's streams already decoded
		// HEADERS, that gap sits in the middle of their HPACK history.
		d.stats.PreBindLossReplays++
		for _, bev := range ph.events {
			sk := streamKey{conn: ck, proxyType: bev.hdr.ProxyType, dir: bev.hdr.Dir}
			if st, ok := d.streams[sk]; ok && st.h2 != nil {
				st.h2.noteLoss(&d.stats)
			}
		}
	}
	for _, bev := range ph.events {
		// The seal-to-BIND gap is microseconds. A much older record belongs to an earlier
		// connection whose close never reached us (ringbuf drop, LRU eviction, KeyUpdate).
		if bev.hdr.TsNs+uint64(d.cfg.MaxPendingAge) < tsNs {
			d.stats.PreBindStaleDropped++
			continue
		}
		bev.hdr.Tuple = tuple
		bev.hdr.Flags |= mesh.FlagTupleBound
		d.stats.PreBindReplayed++
		d.processBoundDataLocked(ck, bev.hdr, bev.payload)
	}
}

func (d *Decoder) removePendingLocked(hk handleKey) {
	if ph, ok := d.pending[hk]; ok {
		d.pendingBytes -= ph.bytes
		delete(d.pending, hk)
	}
}

func (d *Decoder) handleCloseLocked(hdr mesh.EventHeader) {
	hk := handleKey{pid: hdr.Pid, handlePtr: hdr.HandlePtr}
	// A socket close only ends the handle's old binding: records sealed after the kernel
	// unbound it belong to the next connection; older ones belonged to the closed one.
	sockClose := (hdr.Flags & mesh.FlagSockClose) != 0
	if sockClose {
		d.dropPendingBeforeLocked(hk, hdr.TsNs)
	}

	if (hdr.Flags & mesh.FlagTupleBound) == 0 {
		if !sockClose {
			d.removePendingLocked(hk)
		}
		return
	}
	if !sockClose {
		// Decode whatever was still waiting for this handle before tearing the connection down.
		d.replayPendingLocked(hk, hdr.Tuple, hdr.TsNs)
	}
	ck := hdr.Tuple.ToConnKey()
	reason := CloseReasonSSLShutdown
	switch {
	case (hdr.Flags & mesh.FlagCloseNotify) != 0:
		reason = CloseReasonCloseNotify
	case (hdr.Flags & mesh.FlagSockClose) != 0:
		reason = CloseReasonSocketClose
	}

	// The connection is gone, so requests that arrived on it cannot be forwarded.
	d.waypointL4.retireConn(ck)
	d.waypointL7.retireConn(ck)
	d.closeConnTunnelsLocked(ck, hdr.TsNs, reason)
	d.flushConnInFlightL7Locked(ck)

	// Clean up unidirectional stream buffers for this connection.
	for _, dir := range []mesh.Direction{mesh.DirectionTX, mesh.DirectionRX} {
		if hdr.Dir != 0 && hdr.Dir != dir {
			continue
		}
		sk := streamKey{conn: ck, proxyType: hdr.ProxyType, dir: dir}
		delete(d.streams, sk)
		delete(d.evictedH2, sk)
	}
}

// dropPendingBeforeLocked drops records pending on hk that were sealed before a socket
// close at tsNs. The kernel stamps the close before it unbinds the handle, so a seal that
// found the handle unbound by this close is stamped later and belongs to the next connection.
func (d *Decoder) dropPendingBeforeLocked(hk handleKey, tsNs uint64) {
	ph, ok := d.pending[hk]
	if !ok {
		return
	}
	kept := ph.events[:0]
	for _, bev := range ph.events {
		if bev.hdr.TsNs < tsNs {
			d.stats.PreBindStaleDropped++
			ph.bytes -= len(bev.payload)
			d.pendingBytes -= len(bev.payload)
			continue
		}
		kept = append(kept, bev)
	}
	if len(kept) == 0 {
		d.removePendingLocked(hk)
		return
	}
	ph.events = kept
}

func (d *Decoder) flushConnInFlightL7Locked(ck mesh.ConnKey) {
	for qk, q := range d.http1InFlight {
		if qk.conn == ck {
			for _, rec := range q {
				d.appendL7RecordLocked(*rec)
			}
			delete(d.http1InFlight, qk)
		}
	}
	for k, rec := range d.h2L7InFlight {
		if k.conn == ck {
			d.appendL7RecordLocked(*rec)
			delete(d.h2L7InFlight, k)
		}
	}
}

func (d *Decoder) handleDataLocked(hdr mesh.EventHeader, payload []byte) {
	if len(payload) == 0 {
		return
	}

	if (hdr.Flags & mesh.FlagTupleBound) == 0 {
		// Unbound: buffer until the handle is bound (EventTypeBind for ztunnel TX, or the
		// handle's next bound data event), then replay in order so no HEADERS frame and
		// none of its HPACK dynamic-table inserts are lost.
		d.bufferPreBindLocked(hdr, payload)
		return
	}

	if len(d.pending) > 0 {
		d.replayPendingLocked(handleKey{pid: hdr.Pid, handlePtr: hdr.HandlePtr}, hdr.Tuple, hdr.TsNs)
	}
	ck := hdr.Tuple.ToConnKey()
	d.processBoundDataLocked(ck, hdr, payload)
}

func (d *Decoder) bufferPreBindLocked(hdr mesh.EventHeader, payload []byte) {
	hk := handleKey{pid: hdr.Pid, handlePtr: hdr.HandlePtr}
	ph, ok := d.pending[hk]
	if !ok {
		for len(d.pending) >= d.cfg.MaxPendingHandles {
			if !d.evictOldestPendingLocked() {
				break
			}
		}
		ph = &pendingHandle{}
		d.pending[hk] = ph
		// Drop a slot an earlier buffer on this handle left, so the handle keeps its new age.
		for i, k := range d.pendingOrder {
			if k == hk {
				d.pendingOrder = append(d.pendingOrder[:i:i], d.pendingOrder[i+1:]...)
				break
			}
		}
		d.pendingOrder = append(d.pendingOrder, hk)
	}

	cp := append([]byte(nil), payload...)
	ph.events = append(ph.events, bufferedEvent{hdr: hdr, payload: cp})
	ph.bytes += len(cp)
	d.pendingBytes += len(cp)
	d.stats.PreBindBuffered++

	// Drop the oldest events past the per-handle cap so the replay stays a contiguous
	// suffix: a gap at the start of a connection's history is safe for HPACK, one in the
	// middle is not. Handles that never bind (e.g., istiod:15012 control plane) cycle here.
	for len(ph.events) > d.cfg.MaxPendingPerHandle {
		d.dropOldestPendingEventLocked(ph)
	}
	for d.pendingBytes > d.cfg.MaxPendingBytes {
		if !d.evictOldestPendingLocked() {
			break
		}
	}

	if len(d.pendingOrder) > orderCompactBase && len(d.pendingOrder) > 2*len(d.pending) {
		kept := d.pendingOrder[:0]
		for _, k := range d.pendingOrder {
			if _, ok := d.pending[k]; ok {
				kept = append(kept, k)
			}
		}
		d.pendingOrder = kept
	}
}

func (d *Decoder) dropOldestPendingEventLocked(ph *pendingHandle) {
	ev := ph.events[0]
	n := len(ev.payload)
	// ztunnel handles carry HBONE HTTP/2 in one direction. Parse the dropped event so its
	// HPACK inserts are kept; start only at the handle's first drop, so the shadow has seen
	// every byte since the handle's first event.
	if ev.hdr.ProxyType == mesh.ProxyTypeZtunnel && (ph.shadow != nil || !ph.lost) {
		if ph.shadow == nil {
			ph.shadow = newH2Stream(d.cfg.MaxStreamBufBytes)
			ph.shadow.learnNames = true
		}
		ph.shadow.feed(ev.payload, &d.stats, h2Callbacks{})
		d.stats.PreBindShadowed++
	}
	ph.events[0] = bufferedEvent{}
	ph.events = ph.events[1:]
	ph.bytes -= n
	d.pendingBytes -= n
	ph.lost = true
	d.stats.PreBindOverflow++
	d.stats.UnboundDropped++
}

func (d *Decoder) evictOldestPendingLocked() bool {
	for len(d.pendingOrder) > 0 {
		k := d.pendingOrder[0]
		d.pendingOrder = d.pendingOrder[1:]
		if ph, ok := d.pending[k]; ok {
			d.stats.UnboundDropped += uint64(len(ph.events))
			d.removePendingLocked(k)
			d.stats.PreBindEvicted++
			return true
		}
	}
	return false
}

func (d *Decoder) getOrCreateStreamLocked(ck mesh.ConnKey, hdr mesh.EventHeader) *streamState {
	sk := streamKey{conn: ck, proxyType: hdr.ProxyType, dir: hdr.Dir}
	if st, ok := d.streams[sk]; ok {
		st.lastTsNs = hdr.TsNs
		return st
	}

	for len(d.streams) >= d.cfg.MaxTrackedStreams {
		if !d.evictOldestStreamLocked() {
			break
		}
	}

	st := &streamState{
		key:       sk,
		lastTsNs:  hdr.TsNs,
		orderTsNs: hdr.TsNs,
	}
	if _, ok := d.evictedH2[sk]; ok {
		delete(d.evictedH2, sk)
		st.startDesynced = true
	}
	// ztunnel port 15008 is always HBONE HTTP/2.
	if hdr.ProxyType == mesh.ProxyTypeZtunnel {
		st.proto = ProtocolHBONE
		d.initStreamH2Locked(st)
	}
	d.streams[sk] = st
	d.streamOrder = append(d.streamOrder, sk)

	if len(d.streamOrder) > orderCompactBase && len(d.streamOrder) > 2*len(d.streams) {
		kept := d.streamOrder[:0]
		for _, k := range d.streamOrder {
			if _, ok := d.streams[k]; ok {
				kept = append(kept, k)
			}
		}
		d.streamOrder = kept
	}
	return st
}

// initStreamH2Locked gives st its HTTP/2 parser. A connection whose HPACK state was
// evicted while it stayed open starts desynced rather than with a falsely fresh table.
func (d *Decoder) initStreamH2Locked(st *streamState) {
	st.h2 = newH2Stream(d.cfg.MaxStreamBufBytes)
	st.h2.learnNames = learnsNames(st)
	if st.startDesynced {
		st.startDesynced = false
		st.h2.desynced = true
		d.stats.H2HPACKDesyncs++
		d.stats.H2StreamsRecreatedDesynced++
	}
}

// learnsNames reports whether st's HPACK encoder sends only a fixed HBONE header set, so a
// strict value shape can name a header (see valueShapeName): every ztunnel stream, and the
// RX side of an Envoy HBONE connection, whose peer is ztunnel (or another HBONE endpoint).
// Envoy's own HBONE writes carry headers from mesh config, and its plain HTTP/2 streams
// carry application headers, so neither learns.
func learnsNames(st *streamState) bool {
	switch st.key.proxyType {
	case mesh.ProxyTypeZtunnel:
		return true
	case mesh.ProxyTypeEnvoy:
		return st.proto == ProtocolHBONE && st.key.dir == mesh.DirectionRX
	}
	return false
}

// evictOldestStreamLocked evicts the least recently active stream (second-chance order):
// a stream that saw frames since it was queued is requeued instead of evicted, so the cap
// never drops the state of a busy long-lived pooled connection ahead of idle ones.
func (d *Decoder) evictOldestStreamLocked() bool {
	for len(d.streamOrder) > 0 {
		k := d.streamOrder[0]
		d.streamOrder = d.streamOrder[1:]
		st, ok := d.streams[k]
		if !ok {
			continue
		}
		if st.lastTsNs > st.orderTsNs {
			st.orderTsNs = st.lastTsNs
			d.streamOrder = append(d.streamOrder, k)
			continue
		}
		d.removeStreamLocked(k, st)
		return true
	}
	return false
}

// removeStreamLocked evicts a stream before its connection closed. If it held HPACK state,
// remember it so a recreated stream on the same connection starts desynced.
func (d *Decoder) removeStreamLocked(k streamKey, st *streamState) {
	delete(d.streams, k)
	d.stats.StreamEvictions++
	if st.h2 == nil || (!st.h2.inserts && !st.h2.desynced) {
		return
	}
	if _, ok := d.evictedH2[k]; ok {
		return
	}
	for len(d.evictedH2) >= d.cfg.MaxTrackedStreams && len(d.evictedH2Order) > 0 {
		delete(d.evictedH2, d.evictedH2Order[0])
		d.evictedH2Order = d.evictedH2Order[1:]
	}
	d.evictedH2[k] = struct{}{}
	d.evictedH2Order = append(d.evictedH2Order, k)
	if len(d.evictedH2Order) > orderCompactBase && len(d.evictedH2Order) > 2*len(d.evictedH2) {
		kept := d.evictedH2Order[:0]
		for _, ek := range d.evictedH2Order {
			if _, ok := d.evictedH2[ek]; ok {
				kept = append(kept, ek)
			}
		}
		d.evictedH2Order = kept
	}
}

func connDstHostPort(ck mesh.ConnKey) string {
	if !ck.DstAddr.IsValid() || ck.Dport == 0 {
		return ""
	}
	return net.JoinHostPort(ck.DstAddr.String(), strconv.Itoa(int(ck.Dport)))
}

func (d *Decoder) processBoundDataLocked(ck mesh.ConnKey, hdr mesh.EventHeader, payload []byte) {
	if hdr.ProxyType == mesh.ProxyTypeEnvoy && (hdr.Flags&mesh.FlagPlaintextResponse) != 0 {
		d.processEnvoyPlaintextLeg1ResponseLocked(ck, hdr, payload)
		return
	}
	st := d.getOrCreateStreamLocked(ck, hdr)
	isPlaintextLeg1 := hdr.ProxyType == mesh.ProxyTypeEnvoy && (hdr.Flags&mesh.FlagPlaintext) != 0

	// Classify Envoy stream protocol on initial bytes if unknown.
	if st.proto == ProtocolUnknown {
		d.classifyEnvoyStreamLocked(st, ck, payload, isPlaintextLeg1)
	}

	if isPlaintextLeg1 {
		d.processEnvoyPlaintextLeg1Locked(st, ck, hdr, payload)
		return
	}

	switch st.proto {
	case ProtocolOpaqueTCP:
		// Sidecar mTLS tcp_proxy (e.g., port 8078 socat): pair Leg 2 with Leg 1 via L4 fingerprint
		// and track exact inner plaintext byte counts in both directions.
		if hdr.ProxyType == mesh.ProxyTypeEnvoy {
			d.processEnvoySidecarTCPLocked(ck, hdr, payload)
		}
		return

	case ProtocolHBONE, ProtocolHTTP2:
		if st.h2 == nil {
			d.initStreamH2Locked(st)
		}
		st.h2.feed(payload, &d.stats, h2Callbacks{
			onHeaders: func(streamID uint32, fields []hpack.HeaderField, endStream bool) {
				d.onOuterH2HeadersLocked(ck, hdr, streamID, fields, endStream)
			},
			onData: func(streamID uint32, data []byte, endStream bool) {
				d.onOuterH2DataLocked(ck, hdr, streamID, data, endStream)
			},
			onRSTStream: func(streamID uint32) {
				d.retireTunnelLocked(tunnelKey{conn: ck, streamID: streamID})
				d.closeTunnelLocked(ck, streamID, hdr.TsNs, CloseReasonRSTStream)
				d.completeH2L7Locked(h2L7Key{conn: ck, outerStreamID: 0, streamID: streamID})
			},
			onGoAway: func(_ uint32) {
				d.closeConnTunnelsLocked(ck, hdr.TsNs, CloseReasonGoAway)
			},
		})

	case ProtocolHTTP1:
		d.feedHTTP1RequestsLocked(&st.http1, ck, hdr, payload, 0, nil)

	case ProtocolHTTP1Response:
		d.feedHTTP1ResponsesLocked(&st.http1, ck, hdr, payload, 0)
	}
}

func (d *Decoder) classifyEnvoyStreamLocked(st *streamState, ck mesh.ConnKey, payload []byte, isPlaintextLeg1 bool) {
	// HBONE port 15008 on Envoy (waypoint) is always HTTP/2 HBONE.
	if !isPlaintextLeg1 && (ck.Sport == mesh.DefaultHBONEPort || ck.Dport == mesh.DefaultHBONEPort) {
		st.proto = ProtocolHBONE
		d.initStreamH2Locked(st)
		return
	}

	if looksLikeH2(payload) {
		st.proto = ProtocolHTTP2
		d.initStreamH2Locked(st)
		return
	}

	if looksLikeHTTP1Request(payload) {
		st.proto = ProtocolHTTP1
		return
	}

	if !isPlaintextLeg1 && looksLikeHTTP1Response(payload) {
		st.proto = ProtocolHTTP1Response
		return
	}

	// For sidecar Leg 1 plaintext or Envoy raw TCP (e.g., 7-byte "ping 0\n" on port 8078),
	// classify immediately on non-HTTP bytes so the very first chunk is fingerprinted.
	if isPlaintextLeg1 || len(payload) >= l4FPMinBytes {
		st.proto = ProtocolOpaqueTCP
		d.stats.OpaqueTCPBypassed++
		return
	}

	st.probeBytes += len(payload)
	if st.probeBytes >= 24 {
		st.proto = ProtocolOpaqueTCP
		d.stats.OpaqueTCPBypassed++
	}
}

// processEnvoyPlaintextLeg1Locked indexes inbound plaintext traffic arriving at Envoy's
// sidecar capture port (127.0.0.1:15001 -> podIP:clientPort) into the L7/L4 correlators
// without emitting duplicate Leg 1 records.
func (d *Decoder) processEnvoyPlaintextLeg1Locked(st *streamState, ck mesh.ConnKey, hdr mesh.EventHeader, payload []byte) {
	origSrc := connDstHostPort(ck)
	if origSrc == "" {
		return
	}

	switch st.proto {
	case ProtocolHTTP1:
		ps := &st.http1
		if len(ps.buf)+len(payload) > d.cfg.MaxStreamBufBytes {
			ps.buf = ps.buf[:0]
			ps.bodyRemaining = 0
		}
		ps.buf = append(ps.buf, payload...)
		for len(ps.buf) > 0 {
			if ps.bodyRemaining > 0 {
				if int64(len(ps.buf)) <= ps.bodyRemaining {
					ps.bodyRemaining -= int64(len(ps.buf))
					ps.buf = ps.buf[:0]
					return
				}
				ps.buf = append(ps.buf[:0], ps.buf[ps.bodyRemaining:]...)
				ps.bodyRemaining = 0
			}
			req, hdrConsumed, needMore, invalid := parseHTTP1Request(ps.buf)
			if needMore {
				return
			}
			if invalid {
				next := findNextHTTP1Request(ps.buf)
				if next < 0 {
					ps.buf = keepTail(ps.buf, 16)
					return
				}
				ps.buf = append(ps.buf[:0], ps.buf[next:]...)
				continue
			}
			totalConsumed := hdrConsumed
			if req.contentLength > 0 {
				avail := int64(len(ps.buf) - hdrConsumed)
				if avail >= req.contentLength {
					totalConsumed += int(req.contentLength)
				} else {
					totalConsumed = len(ps.buf)
					ps.bodyRemaining = req.contentLength - avail
				}
			}
			ps.buf = append(ps.buf[:0], ps.buf[totalConsumed:]...)
			rec := &L7Record{
				Conn:        ck,
				Protocol:    ProtocolHTTP1,
				Method:      req.method,
				Host:        req.host,
				Path:        req.path,
				Traceparent: req.traceparent,
				XRequestID:  req.xRequestID,
				TsNs:        hdr.TsNs,
			}
			d.retireEarlierLeg1ReadsLocked(st, hdr.TsNs)
			st.leg1Reqs = append(st.leg1Reqs, leg1Request{rec: rec, readNs: hdr.TsNs})
			d.waypointL7.recordInbound(hdr.Pid, hdr.Tid, rec, origSrc, waypointCorrFallbackMaxAgeNs)
		}

	case ProtocolHTTP2:
		if st.h2 == nil {
			d.initStreamH2Locked(st)
		}
		st.h2.feed(payload, &d.stats, h2Callbacks{
			onRSTStream: func(streamID uint32) {
				d.retireLeg1H2Locked(st, streamID, false)
			},
			onHeaders: func(streamID uint32, fields []hpack.HeaderField, _ bool) {
				var method, authority, path, traceparent, xReqID string
				for _, hf := range fields {
					switch hf.Name {
					case ":method":
						method = hf.Value
					case ":authority":
						authority = hf.Value
					case ":path":
						path = hf.Value
					case "traceparent":
						traceparent = hf.Value
					case "x-request-id":
						xReqID = hf.Value
					}
				}
				if method == "" {
					return
				}
				rec := &L7Record{
					Conn:        ck,
					Protocol:    ProtocolHTTP2,
					Method:      method,
					Host:        authority,
					Path:        path,
					Traceparent: traceparent,
					XRequestID:  xReqID,
					TsNs:        hdr.TsNs,
				}
				if st.leg1H2Reqs == nil || len(st.leg1H2Reqs) >= maxLeg1H2Outstanding {
					st.leg1H2Reqs = make(map[uint32]*L7Record)
				}
				st.leg1H2Reqs[streamID] = rec
				d.waypointL7.recordInbound(hdr.Pid, hdr.Tid, rec, origSrc, waypointCorrFallbackMaxAgeNs)
			},
		})

	case ProtocolOpaqueTCP:
		// Only the first chunk of a Leg 1 connection is fingerprinted: Leg 2 pairs on its
		// first write, and later chunks (keepalives, pings) would linger in the FIFO for
		// another connection's Leg 2 to take.
		if st.leg1L4Recorded {
			return
		}
		// Wildcard dstPort=0 distinguishes sidecar Leg 1 L4 from waypoint HBONE L4 (dstPort > 0).
		st.leg1L4Recorded = d.waypointL4.recordInbound(hdr.Pid, hdr.Tid, 0, hdr.TsNs, leg1L4FallbackMaxAgeNs,
			tunnelKey{conn: ck, streamID: 0}, &TunnelRecord{OriginalSource: origSrc}, payload)
	}
}

// retireEarlierLeg1ReadsLocked retires outstanding Leg 1 HTTP/1.1 requests that
// arrived in an earlier read on this connection. Envoy stops reading an HTTP/1.1
// downstream connection while a request is in progress, so a later read means the
// earlier requests were answered. This covers a response event that was lost;
// requests that arrived together in one read share a timestamp and stay indexed.
func (d *Decoder) retireEarlierLeg1ReadsLocked(st *streamState, tsNs uint64) {
	kept := st.leg1Reqs[:0]
	for _, r := range st.leg1Reqs {
		if r.readNs == tsNs {
			kept = append(kept, r)
			continue
		}
		d.waypointL7.retire(r.rec)
	}
	clear(st.leg1Reqs[len(kept):])
	st.leg1Reqs = kept
	if len(st.leg1Reqs) >= maxHTTP1PendingPerConn {
		d.waypointL7.retire(st.leg1Reqs[0].rec)
		st.leg1Reqs[0] = leg1Request{}
		st.leg1Reqs = st.leg1Reqs[1:]
	}
}

// processEnvoyPlaintextLeg1ResponseLocked retires the Leg 1 request a plaintext
// response answers. Envoy writes it back on the sidecar capture listener, also for
// local replies that never reach Leg 2. Events carry only the head of each write.
func (d *Decoder) processEnvoyPlaintextLeg1ResponseLocked(ck mesh.ConnKey, hdr mesh.EventHeader, payload []byte) {
	d.stats.Leg1ResponsesSeen++
	st := d.streams[streamKey{conn: ck, proxyType: mesh.ProxyTypeEnvoy, dir: mesh.DirectionRX}]
	if st == nil {
		return
	}
	switch st.proto {
	case ProtocolHTTP1:
		// Envoy answers HTTP/1.1 requests in order and starts each response in a new
		// write, so a final status line at the start of a write answers the oldest one.
		code, ok := http1StatusCode(payload)
		if !ok || code < 200 || len(st.leg1Reqs) == 0 {
			return
		}
		r := st.leg1Reqs[0]
		st.leg1Reqs[0] = leg1Request{}
		st.leg1Reqs = st.leg1Reqs[1:]
		d.confirmResponseWriteLocked(hdr, r.rec, code, http1ContentLength(payload))
		if d.waypointL7.retire(r.rec) {
			d.stats.Leg1RequestsRetired++
		}

	case ProtocolHTTP2:
		if st.leg1RespH2 == nil {
			st.leg1RespH2 = newH2Stream(d.cfg.MaxStreamBufBytes)
		}
		st.leg1RespH2.feed(payload, &d.stats, h2Callbacks{
			onHeaders: func(streamID uint32, fields []hpack.HeaderField, _ bool) {
				for _, hf := range fields {
					if hf.Name == ":status" {
						if !strings.HasPrefix(hf.Value, "1") {
							d.confirmResponseWriteLocked(hdr, st.leg1H2Reqs[streamID], h2StatusCode(hf.Value), h2ContentLength(fields))
							d.retireLeg1H2Locked(st, streamID, true)
						}
						return
					}
				}
			},
			onRSTStream: func(streamID uint32) {
				d.retireLeg1H2Locked(st, streamID, true)
			},
		})
		if hdr.Flags&mesh.FlagTruncated != 0 {
			// The rest of the write was not captured; drop the partial frame so the next
			// write parses from its first frame. A response HEADERS block in it went
			// unseen, so the read it answered must not match a later write.
			if len(st.leg1RespH2.buf) > 0 {
				d.dropResponseReadsLocked(hdr)
			}
			st.leg1RespH2.buf = st.leg1RespH2.buf[:0]
		}
	}
}

func (d *Decoder) retireLeg1H2Locked(st *streamState, streamID uint32, fromResponse bool) {
	rec, ok := st.leg1H2Reqs[streamID]
	if !ok {
		return
	}
	delete(st.leg1H2Reqs, streamID)
	if d.waypointL7.retire(rec) && fromResponse {
		d.stats.Leg1RequestsRetired++
	}
}

func (d *Decoder) processEnvoySidecarTCPLocked(ck mesh.ConnKey, hdr mesh.EventHeader, payload []byte) {
	tk := tunnelKey{conn: ck, streamID: 0}
	ts, exists := d.tunnels[tk]
	if !exists && hdr.Dir == mesh.DirectionTX {
		if matched, ok := d.waypointL4.matchOutbound(hdr.Pid, hdr.Tid, 0, hdr.TsNs, payload); ok {
			d.openTunnelLocked(TunnelRecord{
				Conn:              ck,
				ProxyType:         mesh.ProxyTypeEnvoy,
				Dir:               mesh.DirectionTX,
				Pid:               hdr.Pid,
				StreamID:          0,
				TunnelDestination: connDstHostPort(ck),
				OriginalSource:    matched.originalSource,
				InnerProtocol:     ProtocolOpaqueTCP,
				OpenTsNs:          hdr.TsNs,
			})
			d.stats.WaypointL4Pairs++
			ts = d.tunnels[tk]
			exists = ts != nil
		}
	}
	if exists {
		n := uint64(len(payload))
		if hdr.Dir == mesh.DirectionTX {
			ts.rec.BytesSent += n
			ts.deltaSent += n
		} else {
			ts.rec.BytesReceived += n
			ts.deltaReceived += n
		}
	}
}

func computeH2InnerHeaderBytes(fields []hpack.HeaderField, isResponse bool) uint64 {
	var total uint64
	for _, hf := range fields {
		name := strings.ToLower(hf.Name)
		if isResponse {
			if isEnvoyMeshResponseHeader(name, hf.Value) {
				continue
			}
		} else {
			if isEnvoyMeshHeader(name) {
				continue
			}
		}
		total += uint64(len(hf.Name) + len(hf.Value) + 2)
	}
	return total
}

func (d *Decoder) onOuterH2HeadersLocked(ck mesh.ConnKey, hdr mesh.EventHeader, streamID uint32, fields []hpack.HeaderField, endStream bool) {
	var method, status, authority, path, forwarded, baggage, traceparent, xff, xReqID string
	for _, hf := range fields {
		switch hf.Name {
		case ":method":
			method = hf.Value
		case ":status":
			status = hf.Value
		case ":authority":
			authority = hf.Value
		case ":path":
			path = hf.Value
		case "forwarded":
			forwarded = hf.Value
		case "baggage":
			baggage = hf.Value
		case "traceparent":
			traceparent = hf.Value
		case "x-forwarded-for":
			xff = hf.Value
		case "x-request-id":
			xReqID = hf.Value
		}
	}

	if method == "CONNECT" {
		if authority == "" {
			// An HBONE CONNECT always names its target (RFC 9113 §8.5). Without it (e.g. a
			// desynced stream left :authority out) the tunnel record would carry nothing.
			d.stats.TunnelsWithoutAuthority++
			return
		}
		origSrc, dstSvc := parseForwarded(forwarded)
		srcWorkload, srcNS, srcCluster := parseBaggage(baggage)
		rec := TunnelRecord{
			Conn:               ck,
			ProxyType:          hdr.ProxyType,
			Dir:                hdr.Dir,
			Pid:                hdr.Pid,
			StreamID:           streamID,
			TunnelDestination:  authority,
			OriginalSource:     origSrc,
			DestinationService: dstSvc,
			SourceWorkload:     srcWorkload,
			SourceNamespace:    srcNS,
			SourceCluster:      srcCluster,
			Baggage:            baggage,
			Forwarded:          forwarded,
			Traceparent:        traceparent,
			OpenTsNs:           hdr.TsNs,
		}
		d.openTunnelLocked(rec)
		if endStream {
			d.closeTunnelLocked(ck, streamID, hdr.TsNs, CloseReasonEndStream)
		}
		return
	}

	if hdr.ProxyType != mesh.ProxyTypeEnvoy {
		return
	}

	k := h2L7Key{conn: ck, outerStreamID: 0, streamID: streamID}
	if method != "" {
		reqBytes := computeH2InnerHeaderBytes(fields, false)
		rec := &L7Record{
			Conn:          ck,
			ProxyType:     hdr.ProxyType,
			Dir:           hdr.Dir,
			Pid:           hdr.Pid,
			Protocol:      ProtocolHTTP2,
			StreamID:      streamID,
			Method:        method,
			Host:          authority,
			Path:          path,
			XForwardedFor: xff,
			Traceparent:   traceparent,
			XRequestID:    xReqID,
			TsNs:          hdr.TsNs,
			Bytes:         reqBytes,
			RequestBytes:  reqBytes,
		}
		if hdr.Dir == mesh.DirectionTX {
			if m, ok := d.waypointL7.matchOutbound(hdr.Pid, hdr.Tid, rec); ok {
				rec.OriginalSource = m.entry.originalSource
				rec.TunnelDestination = connDstHostPort(ck)
				d.stats.WaypointL7Pairs++
				if m.fallback {
					d.markFallbackPairLocked(rec, hdr.Pid, m)
				}
			}
		}
		d.startH2L7Locked(k, rec)
		return
	}

	if status != "" {
		if rec, ok := d.h2L7InFlight[k]; ok {
			if !strings.HasPrefix(status, "1") {
				d.noteResponseLocked(hdr, rec, h2StatusCode(status), h2ContentLength(fields))
			}
			rec.ResponseBytes += computeH2InnerHeaderBytes(fields, true)
			if endStream {
				d.completeH2L7Locked(k)
			}
		}
	}
}

func (d *Decoder) onOuterH2DataLocked(ck mesh.ConnKey, hdr mesh.EventHeader, streamID uint32, data []byte, endStream bool) {
	tk := tunnelKey{conn: ck, streamID: streamID}
	if ts, ok := d.tunnels[tk]; ok {
		n := uint64(len(data))
		if hdr.Dir == mesh.DirectionTX {
			ts.rec.BytesSent += n
			ts.deltaSent += n
		} else {
			ts.rec.BytesReceived += n
			ts.deltaReceived += n
		}

		// Waypoint inner-HBONE L7 inspection & L4 payload fingerprinting (Envoy HBONE tunnels only).
		if d.cfg.EnableInnerL7 && hdr.ProxyType == mesh.ProxyTypeEnvoy && len(data) > 0 {
			d.feedInnerHBONEL7Locked(ts, tk, ck, hdr, streamID, data)
		}

		// Envoy ending its downstream half of an inbound tunnel means it is done with
		// the tunnel's requests. The client ending its half (RX) does not: a one-shot
		// client sends its payload and END_STREAM together, before Envoy forwards it.
		if endStream && ts.rec.Dir == mesh.DirectionRX && hdr.Dir == mesh.DirectionTX {
			d.retireTunnelLocked(tk)
		}
	} else if hdr.ProxyType == mesh.ProxyTypeEnvoy {
		// Non-HBONE Envoy HTTP/2 DATA frame (e.g., SB1 sidecar gRPC on port 8079).
		k := h2L7Key{conn: ck, outerStreamID: 0, streamID: streamID}
		if rec, ok := d.h2L7InFlight[k]; ok {
			if hdr.Dir == rec.Dir {
				rec.RequestBytes += uint64(len(data))
				rec.Bytes = rec.RequestBytes
			} else {
				rec.ResponseBytes += uint64(len(data))
				if endStream {
					d.completeH2L7Locked(k)
				}
			}
		}
	}

	if endStream {
		d.closeTunnelLocked(ck, streamID, hdr.TsNs, CloseReasonEndStream)
	}
}

func (d *Decoder) feedInnerHBONEL7Locked(ts *tunnelState, tk tunnelKey, ck mesh.ConnKey, hdr mesh.EventHeader, outerStreamID uint32, data []byte) {
	var in *innerL7State
	if hdr.Dir == mesh.DirectionTX {
		if ts.innerTX == nil {
			ts.innerTX = &innerL7State{}
		}
		in = ts.innerTX
	} else {
		if ts.innerRX == nil {
			ts.innerRX = &innerL7State{}
		}
		in = ts.innerRX
	}

	if in.proto == ProtocolUnknown {
		switch {
		case looksLikeH2(data):
			in.proto = ProtocolHTTP2
			in.h2 = newH2Stream(d.cfg.MaxStreamBufBytes)
			ts.rec.InnerProtocol = ProtocolHTTP2
		case looksLikeHTTP1Request(data):
			in.proto = ProtocolHTTP1
			ts.rec.InnerProtocol = ProtocolHTTP1
		case looksLikeHTTP1Response(data):
			in.proto = ProtocolHTTP1Response
			if ts.rec.InnerProtocol == ProtocolUnknown {
				ts.rec.InnerProtocol = ProtocolHTTP1
			}
		default:
			// Raw TCP inside HBONE (e.g., port 8078 socat): mark opaque_tcp and pair via L4 fingerprinting.
			in.proto = ProtocolOpaqueTCP
			if ts.rec.InnerProtocol == ProtocolUnknown {
				ts.rec.InnerProtocol = ProtocolOpaqueTCP
			}
			d.stats.OpaqueTCPBypassed++
		}
	}

	switch in.proto {
	case ProtocolOpaqueTCP:
		// Cross-waypoint L4 TCP payload fingerprinting (P1 #1):
		// Inbound HBONE client->server DATA arrives when ts.rec.Dir == RX && hdr.Dir == RX.
		// Outbound HBONE client->server DATA leaves when ts.rec.Dir == TX && hdr.Dir == TX.
		dstPort := extractPort(ts.rec.TunnelDestination)
		if ts.rec.Dir == mesh.DirectionRX && hdr.Dir == mesh.DirectionRX && ts.rec.PeerStreamID == 0 && ts.rec.OriginalSource != "" {
			d.waypointL4.recordInbound(hdr.Pid, hdr.Tid, dstPort, hdr.TsNs, waypointCorrFallbackMaxAgeNs, tk, &ts.rec, data)
		} else if ts.rec.Dir == mesh.DirectionTX && hdr.Dir == mesh.DirectionTX && ts.rec.OriginalSource == "" {
			if matched, ok := d.waypointL4.matchOutbound(hdr.Pid, hdr.Tid, dstPort, hdr.TsNs, data); ok {
				ts.rec.OriginalSource = matched.originalSource
				ts.rec.DestinationService = matched.destinationService
				ts.rec.SourceWorkload = matched.sourceWorkload
				ts.rec.SourceNamespace = matched.sourceNamespace
				ts.rec.SourceCluster = matched.sourceCluster
				ts.rec.PeerStreamID = matched.inKey.streamID
				if inTS, exists := d.tunnels[matched.inKey]; exists {
					inTS.rec.PeerDestination = ts.rec.TunnelDestination
					inTS.rec.PeerStreamID = outerStreamID
				}
				d.stats.WaypointL4Pairs++
			}
		}

	case ProtocolHTTP1:
		d.feedHTTP1RequestsLocked(&in.http1, ck, hdr, data, outerStreamID, ts)

	case ProtocolHTTP1Response:
		d.feedHTTP1ResponsesLocked(&in.http1, ck, hdr, data, outerStreamID)

	case ProtocolHTTP2:
		in.h2.feed(data, &d.stats, h2Callbacks{
			onHeaders: func(innerSID uint32, fields []hpack.HeaderField, endStream bool) {
				d.onInnerH2HeadersLocked(ts, ck, hdr, outerStreamID, innerSID, fields, endStream)
			},
			onData: func(innerSID uint32, payload []byte, endStream bool) {
				k := h2L7Key{conn: ck, outerStreamID: outerStreamID, streamID: innerSID}
				if rec, ok := d.h2L7InFlight[k]; ok {
					if hdr.Dir == rec.Dir {
						rec.RequestBytes += uint64(len(payload))
						rec.Bytes = rec.RequestBytes
					} else {
						rec.ResponseBytes += uint64(len(payload))
						if endStream {
							d.completeH2L7Locked(k)
						}
					}
				}
			},
			onRSTStream: func(innerSID uint32) {
				k := h2L7Key{conn: ck, outerStreamID: outerStreamID, streamID: innerSID}
				if rec, ok := d.h2L7InFlight[k]; ok {
					d.waypointL7.retire(rec)
				}
				d.completeH2L7Locked(k)
			},
		})
	}
}

func (d *Decoder) onInnerH2HeadersLocked(ts *tunnelState, ck mesh.ConnKey, hdr mesh.EventHeader, outerStreamID, innerSID uint32, fields []hpack.HeaderField, endStream bool) {
	var method, status, authority, path, xff, traceparent, xReqID string
	for _, hf := range fields {
		switch hf.Name {
		case ":method":
			method = hf.Value
		case ":status":
			status = hf.Value
		case ":authority":
			authority = hf.Value
		case ":path":
			path = hf.Value
		case "x-forwarded-for":
			xff = hf.Value
		case "traceparent":
			traceparent = hf.Value
		case "x-request-id":
			xReqID = hf.Value
		}
	}

	k := h2L7Key{conn: ck, outerStreamID: outerStreamID, streamID: innerSID}
	if method != "" {
		reqBytes := computeH2InnerHeaderBytes(fields, false)
		rec := &L7Record{
			Conn:              ck,
			ProxyType:         hdr.ProxyType,
			Dir:               hdr.Dir,
			Pid:               hdr.Pid,
			Protocol:          ProtocolHTTP2,
			OuterStreamID:     outerStreamID,
			StreamID:          innerSID,
			Method:            method,
			Host:              authority,
			Path:              path,
			XForwardedFor:     xff,
			Traceparent:       traceparent,
			XRequestID:        xReqID,
			TsNs:              hdr.TsNs,
			Bytes:             reqBytes,
			RequestBytes:      reqBytes,
			OriginalSource:    ts.rec.OriginalSource,
			TunnelDestination: ts.rec.TunnelDestination,
		}
		d.correlateWaypointL7Locked(ts, hdr, rec)
		d.stats.InnerL7Decoded++
		d.startH2L7Locked(k, rec)
		return
	}

	if status != "" {
		if rec, ok := d.h2L7InFlight[k]; ok {
			// The final response HEADERS on the inbound inner stream mean Envoy answered
			// this request downstream; 1xx informational headers do not.
			if !strings.HasPrefix(status, "1") {
				d.waypointL7.retire(rec)
				d.noteResponseLocked(hdr, rec, h2StatusCode(status), h2ContentLength(fields))
			}
			rec.ResponseBytes += computeH2InnerHeaderBytes(fields, true)
			if endStream {
				d.completeH2L7Locked(k)
			}
		}
	}
}

func (d *Decoder) correlateWaypointL7Locked(ts *tunnelState, hdr mesh.EventHeader, rec *L7Record) {
	if ts == nil || hdr.ProxyType != mesh.ProxyTypeEnvoy {
		return
	}
	if ts.rec.Dir == mesh.DirectionRX && hdr.Dir == mesh.DirectionRX && ts.rec.OriginalSource != "" {
		d.waypointL7.recordInbound(hdr.Pid, hdr.Tid, rec, ts.rec.OriginalSource, waypointCorrFallbackMaxAgeNs)
	} else if ts.rec.Dir == mesh.DirectionTX && hdr.Dir == mesh.DirectionTX && rec.OriginalSource == "" {
		if m, ok := d.waypointL7.matchOutbound(hdr.Pid, hdr.Tid, rec); ok {
			rec.OriginalSource = m.entry.originalSource
			rec.PeerOuterStreamID = m.entry.peerOuterStreamID
			d.stats.WaypointL7Pairs++
			if m.fallback {
				d.markFallbackPairLocked(rec, hdr.Pid, m)
			}
		}
	}
}

func (d *Decoder) startH2L7Locked(k h2L7Key, rec *L7Record) {
	if existing, ok := d.h2L7InFlight[k]; ok {
		d.appendL7RecordLocked(*existing)
	}
	if len(d.h2L7InFlight) >= maxH2L7InFlight {
		// Flush all in-flight entries when cap is reached so memory stays strictly bounded.
		for kk, r := range d.h2L7InFlight {
			d.appendL7RecordLocked(*r)
			delete(d.h2L7InFlight, kk)
		}
	}
	d.h2L7InFlight[k] = rec
}

func (d *Decoder) completeH2L7Locked(k h2L7Key) {
	rec, ok := d.h2L7InFlight[k]
	if !ok {
		return
	}
	delete(d.h2L7InFlight, k)
	d.emitL7Locked(rec)
}

// noteResponseLocked handles Envoy reading or writing the final response to rec.
// Reading the response to an outbound request is noted for response-path pairing;
// writing the response to a waypoint inbound request confirms that pairing.
// status is the response status code.
func (d *Decoder) noteResponseLocked(hdr mesh.EventHeader, rec *L7Record, status int, length int64) {
	if hdr.ProxyType != mesh.ProxyTypeEnvoy || rec.Dir == hdr.Dir {
		return
	}
	if rec.Dir == mesh.DirectionTX {
		d.noteResponseReadLocked(hdr, rec, status, length)
		return
	}
	if rec.OuterStreamID != 0 {
		d.confirmResponseWriteLocked(hdr, rec, status, length)
	}
}

func (d *Decoder) feedHTTP1RequestsLocked(ps *http1ParserState, ck mesh.ConnKey, hdr mesh.EventHeader, payload []byte, outerStreamID uint32, ts *tunnelState) {
	if len(ps.buf)+len(payload) > d.cfg.MaxStreamBufBytes {
		ps.buf = ps.buf[:0]
		ps.bodyRemaining = 0
	}
	ps.buf = append(ps.buf, payload...)

	for len(ps.buf) > 0 {
		// Skip any remaining fixed Content-Length request body bytes from a previous chunk.
		if ps.bodyRemaining > 0 {
			if int64(len(ps.buf)) <= ps.bodyRemaining {
				ps.bodyRemaining -= int64(len(ps.buf))
				ps.buf = ps.buf[:0]
				return
			}
			ps.buf = append(ps.buf[:0], ps.buf[ps.bodyRemaining:]...)
			ps.bodyRemaining = 0
		}

		req, hdrConsumed, needMore, invalid := parseHTTP1Request(ps.buf)
		if needMore {
			return
		}
		if invalid {
			next := findNextHTTP1Request(ps.buf)
			if next < 0 {
				ps.buf = keepTail(ps.buf, 16)
				return
			}
			ps.buf = append(ps.buf[:0], ps.buf[next:]...)
			continue
		}

		var bodyBytes uint64
		totalConsumed := hdrConsumed
		if req.chunked {
			wireBody, decodedBody, bodyNeedMore, bodyInvalid := parseChunkedBody(ps.buf[hdrConsumed:])
			if bodyNeedMore {
				if len(ps.buf) < maxPendingBodyWaitBytes {
					return
				}
				// Oversized chunked body: emit headers now and let resync find the next request.
			} else if !bodyInvalid {
				bodyBytes = decodedBody
				totalConsumed += wireBody
			}
		} else if req.contentLength > 0 {
			bodyBytes = uint64(req.contentLength)
			avail := int64(len(ps.buf) - hdrConsumed)
			if avail >= req.contentLength {
				totalConsumed += int(req.contentLength)
			} else {
				totalConsumed = len(ps.buf)
				ps.bodyRemaining = req.contentLength - avail
			}
		}

		ps.buf = append(ps.buf[:0], ps.buf[totalConsumed:]...)
		reqBytes := req.innerHeaderBytes + bodyBytes

		if outerStreamID != 0 {
			d.stats.InnerL7Decoded++
		}
		rec := &L7Record{
			Conn:          ck,
			ProxyType:     hdr.ProxyType,
			Dir:           hdr.Dir,
			Pid:           hdr.Pid,
			Protocol:      ProtocolHTTP1,
			OuterStreamID: outerStreamID,
			Method:        req.method,
			Host:          req.host,
			Path:          req.path,
			XForwardedFor: req.xForwardedFor,
			Traceparent:   req.traceparent,
			XRequestID:    req.xRequestID,
			TsNs:          hdr.TsNs,
			Bytes:         reqBytes,
			RequestBytes:  reqBytes,
		}
		if ts != nil {
			rec.OriginalSource = ts.rec.OriginalSource
			rec.TunnelDestination = ts.rec.TunnelDestination
			d.correlateWaypointL7Locked(ts, hdr, rec)
		} else if hdr.ProxyType == mesh.ProxyTypeEnvoy && hdr.Dir == mesh.DirectionTX {
			if m, ok := d.waypointL7.matchOutbound(hdr.Pid, hdr.Tid, rec); ok {
				rec.OriginalSource = m.entry.originalSource
				rec.TunnelDestination = connDstHostPort(ck)
				d.stats.WaypointL7Pairs++
				if m.fallback {
					d.markFallbackPairLocked(rec, hdr.Pid, m)
				}
			}
		}

		qk := http1QueueKey{conn: ck, outerStreamID: outerStreamID}
		q := d.http1InFlight[qk]
		if len(q) >= maxHTTP1PendingPerConn {
			// Flush oldest unmatched request so queue stays bounded.
			d.appendL7RecordLocked(*q[0])
			q = q[1:]
		}
		d.http1InFlight[qk] = append(q, rec)
	}
}

func (d *Decoder) feedHTTP1ResponsesLocked(ps *http1ParserState, ck mesh.ConnKey, hdr mesh.EventHeader, payload []byte, outerStreamID uint32) {
	if len(ps.buf)+len(payload) > d.cfg.MaxStreamBufBytes {
		ps.buf = ps.buf[:0]
		ps.bodyRemaining = 0
		ps.headNoted = false
	}
	ps.buf = append(ps.buf, payload...)

	for len(ps.buf) > 0 {
		if ps.bodyRemaining > 0 {
			if int64(len(ps.buf)) <= ps.bodyRemaining {
				ps.bodyRemaining -= int64(len(ps.buf))
				ps.buf = ps.buf[:0]
				return
			}
			ps.buf = append(ps.buf[:0], ps.buf[ps.bodyRemaining:]...)
			ps.bodyRemaining = 0
		}

		resp, hdrConsumed, needMore, invalid := parseHTTP1Response(ps.buf)
		if needMore {
			return
		}
		if invalid {
			// The response being parsed is abandoned, so a noted head no longer
			// belongs to the next one.
			ps.headNoted = false
			next := findNextHTTP1Response(ps.buf)
			if next < 0 {
				ps.buf = keepTail(ps.buf, 16)
				return
			}
			ps.buf = append(ps.buf[:0], ps.buf[next:]...)
			continue
		}

		statusCode, _ := http1StatusCode(ps.buf)
		var bodyBytes uint64
		totalConsumed := hdrConsumed
		if resp.chunked {
			wireBody, decodedBody, bodyNeedMore, bodyInvalid := parseChunkedBody(ps.buf[hdrConsumed:])
			if bodyNeedMore {
				if len(ps.buf) < maxPendingBodyWaitBytes {
					// Envoy relays the head before the body completes, so note it now.
					if q := d.http1InFlight[http1QueueKey{conn: ck, outerStreamID: outerStreamID}]; len(q) > 0 && !ps.headNoted {
						d.noteResponseLocked(hdr, q[0], statusCode, -1)
						ps.headNoted = true
					}
					return
				}
			} else if !bodyInvalid {
				bodyBytes = decodedBody
				totalConsumed += wireBody
			}
		} else if resp.contentLength > 0 {
			bodyBytes = uint64(resp.contentLength)
			avail := int64(len(ps.buf) - hdrConsumed)
			if avail >= resp.contentLength {
				totalConsumed += int(resp.contentLength)
			} else {
				totalConsumed = len(ps.buf)
				ps.bodyRemaining = resp.contentLength - avail
			}
		}

		ps.buf = append(ps.buf[:0], ps.buf[totalConsumed:]...)
		respBytes := resp.innerHeaderBytes + bodyBytes
		headNoted := ps.headNoted
		ps.headNoted = false

		qk := http1QueueKey{conn: ck, outerStreamID: outerStreamID}
		if q := d.http1InFlight[qk]; len(q) > 0 {
			req := q[0]
			if len(q) == 1 {
				delete(d.http1InFlight, qk)
			} else {
				d.http1InFlight[qk] = q[1:]
			}
			// For an inbound waypoint request this is Envoy answering it downstream.
			d.waypointL7.retire(req)
			if !headNoted {
				d.noteResponseLocked(hdr, req, statusCode, resp.contentLength)
			}
			req.ResponseBytes = respBytes
			d.stats.HTTP1ResponsesMatched++
			d.emitL7Locked(req)
		}
	}
}

func (d *Decoder) openTunnelLocked(rec TunnelRecord) {
	tk := tunnelKey{conn: rec.Conn, streamID: rec.StreamID}
	if existing, ok := d.tunnels[tk]; ok {
		// Duplicate CONNECT (e.g., after resync): refresh metadata, preserve byte counters & peer link.
		rec.BytesSent = existing.rec.BytesSent
		rec.BytesReceived = existing.rec.BytesReceived
		if rec.PeerDestination == "" {
			rec.PeerDestination = existing.rec.PeerDestination
		}
		if rec.PeerStreamID == 0 {
			rec.PeerStreamID = existing.rec.PeerStreamID
		}
		existing.rec = rec
		return
	}

	for len(d.tunnels) >= d.cfg.MaxTrackedTunnels {
		if !d.evictOldestTunnelLocked() {
			break
		}
	}

	d.tunnels[tk] = &tunnelState{rec: rec}
	d.tunnelOrder = append(d.tunnelOrder, tk)
	d.stats.TunnelOpens++

	if len(d.tunnelOrder) > orderCompactBase && len(d.tunnelOrder) > 2*len(d.tunnels) {
		kept := d.tunnelOrder[:0]
		for _, k := range d.tunnelOrder {
			if _, ok := d.tunnels[k]; ok {
				kept = append(kept, k)
			}
		}
		d.tunnelOrder = kept
	}
}

// retireTunnelLocked retires the correlator entries recorded from an inbound tunnel.
func (d *Decoder) retireTunnelLocked(tk tunnelKey) {
	d.waypointL4.retire(tk)
	d.waypointL7.retireTunnel(tk)
}

func (d *Decoder) evictOldestTunnelLocked() bool {
	for len(d.tunnelOrder) > 0 {
		k := d.tunnelOrder[0]
		d.tunnelOrder = d.tunnelOrder[1:]
		if _, ok := d.tunnels[k]; ok {
			delete(d.tunnels, k)
			d.stats.TunnelEvictions++
			return true
		}
	}
	return false
}

func (d *Decoder) closeTunnelLocked(ck mesh.ConnKey, streamID uint32, tsNs uint64, reason CloseReason) {
	tk := tunnelKey{conn: ck, streamID: streamID}
	ts, ok := d.tunnels[tk]
	if !ok {
		return
	}
	delete(d.tunnels, tk)
	d.stats.TunnelCloses++

	rec := ts.rec
	rec.Closed = true
	rec.CloseTsNs = tsNs
	rec.CloseReason = reason
	rec.BytesSent = ts.deltaSent
	rec.BytesReceived = ts.deltaReceived

	if len(d.closedTunnels) >= d.cfg.MaxTrackedTunnels {
		d.closedTunnels = d.closedTunnels[1:]
		d.stats.TunnelEvictions++
	}
	d.closedTunnels = append(d.closedTunnels, rec)
}

func (d *Decoder) closeConnTunnelsLocked(ck mesh.ConnKey, tsNs uint64, reason CloseReason) {
	var toClose []uint32
	for tk := range d.tunnels {
		if tk.conn == ck {
			toClose = append(toClose, tk.streamID)
		}
	}
	for _, sid := range toClose {
		d.closeTunnelLocked(ck, sid, tsNs, reason)
	}
}

func (d *Decoder) appendL7RecordLocked(rec L7Record) {
	if len(d.l7Records) >= d.cfg.MaxTrackedL7Records {
		d.l7Records = d.l7Records[1:]
		d.l7Evicted++
		d.stats.L7RecordsEvicted++
	}
	d.l7Records = append(d.l7Records, rec)
	d.stats.L7RecordsDecoded++
}

// Drain returns all active tunnels (with delta byte counts since the previous Drain),
// all tunnels closed since the previous Drain, and all decoded L7 records since the
// previous Drain. It also flushes any in-flight L7 records and evicts idle streams.
func (d *Decoder) Drain(nowNs uint64) DrainResult {
	d.mu.Lock()
	defer d.mu.Unlock()

	tunnels := make([]TunnelRecord, 0, len(d.tunnels)+len(d.closedTunnels))
	for _, ts := range d.tunnels {
		rec := ts.rec
		rec.BytesSent = ts.deltaSent
		rec.BytesReceived = ts.deltaReceived
		ts.deltaSent = 0
		ts.deltaReceived = 0
		tunnels = append(tunnels, rec)
	}
	tunnels = append(tunnels, d.closedTunnels...)
	d.closedTunnels = d.closedTunnels[:0]

	// Emit held records, then flush remaining in-flight HTTP/1.1 & HTTP/2 L7 records so
	// request-only or slow streams are reported.
	d.flushHeldLocked()
	for qk, q := range d.http1InFlight {
		for _, rec := range q {
			d.appendL7RecordLocked(*rec)
		}
		delete(d.http1InFlight, qk)
	}
	for k, rec := range d.h2L7InFlight {
		d.appendL7RecordLocked(*rec)
		delete(d.h2L7InFlight, k)
	}
	// Fallback pairs still tracked belong to records just flushed or already gone.
	d.resetFallbackPairsLocked()
	d.pruneResponsePairingLocked(nowNs)

	l7 := make([]L7Record, len(d.l7Records))
	copy(l7, d.l7Records)
	d.l7Records = d.l7Records[:0]
	d.l7Evicted = 0
	d.unconfirmed = make(map[*L7Record]*emittedPair)

	// Evict idle stream reassembly buffers. Event timestamps come from bpf_ktime_get_ns
	// (CLOCK_MONOTONIC), so nowNs must be in that domain. A stream is idle only if it is also
	// older than the TTL relative to the newest event seen: a nowNs from another clock (e.g.
	// wall time) must never evict connections that are still seeing frames, because dropping
	// a live connection's HPACK state desyncs it.
	if nowNs > 0 && d.cfg.IdleStreamTTL > 0 {
		ttlNs := uint64(d.cfg.IdleStreamTTL.Nanoseconds())
		for sk, st := range d.streams {
			idleNow := nowNs > st.lastTsNs && nowNs-st.lastTsNs > ttlNs
			idleTraffic := d.maxEventTsNs > st.lastTsNs && d.maxEventTsNs-st.lastTsNs > ttlNs
			if idleNow && idleTraffic {
				d.removeStreamLocked(sk, st)
			}
		}
	}

	return DrainResult{
		Tunnels:   tunnels,
		L7Records: l7,
	}
}

// Snapshot returns a non-destructive point-in-time view of active/closed tunnels and L7 records
// (cumulative byte counts) for debugging endpoints such as /debug/mesh_stitching.
func (d *Decoder) Snapshot() DrainResult {
	d.mu.Lock()
	defer d.mu.Unlock()

	tunnels := make([]TunnelRecord, 0, len(d.tunnels)+len(d.closedTunnels))
	for _, ts := range d.tunnels {
		tunnels = append(tunnels, ts.rec)
	}
	tunnels = append(tunnels, d.closedTunnels...)

	l7 := make([]L7Record, 0, len(d.l7Records)+len(d.h2L7InFlight))
	l7 = append(l7, d.l7Records...)
	for _, q := range d.http1InFlight {
		for _, rec := range q {
			l7 = append(l7, *rec)
		}
	}
	for _, rec := range d.h2L7InFlight {
		l7 = append(l7, *rec)
	}
	for _, h := range d.held {
		if fp, ok := d.fallbackPairs[h.rec]; ok && fp.held {
			l7 = append(l7, *h.rec)
		}
	}

	return DrainResult{
		Tunnels:   tunnels,
		L7Records: l7,
	}
}

// Stats returns a snapshot of decoder telemetry counters.
func (d *Decoder) Stats() Stats {
	d.mu.Lock()
	defer d.mu.Unlock()
	s := d.stats
	s.ActiveStreams = len(d.streams)
	s.ActiveTunnels = len(d.tunnels)
	s.PendingBindHandles = len(d.pending)
	s.WaypointAmbiguousPicks = d.waypointL4.ambiguousPicks + d.waypointL7.ambiguousPicks
	return s
}

// h2StatusCode parses an HTTP/2 :status value, or returns 0.
func h2StatusCode(v string) int {
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0
	}
	return n
}

// h2ContentLength returns the content-length header in fields, or -1.
func h2ContentLength(fields []hpack.HeaderField) int64 {
	for _, hf := range fields {
		if hf.Name == "content-length" {
			if n, err := strconv.ParseInt(hf.Value, 10, 64); err == nil && n >= 0 {
				return n
			}
			return -1
		}
	}
	return -1
}

// http1ContentLength returns the Content-Length of the HTTP/1.x response head at the
// start of b, or -1 if it is absent or the head is incomplete.
func http1ContentLength(b []byte) int64 {
	resp, _, needMore, invalid := parseHTTP1Response(b)
	if needMore || invalid {
		return -1
	}
	return resp.contentLength
}
