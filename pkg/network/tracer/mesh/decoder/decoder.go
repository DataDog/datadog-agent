// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package decoder

import (
	"sync"

	"golang.org/x/net/http2/hpack"

	"github.com/DataDog/datadog-agent/pkg/network/tracer/mesh"
)

const orderCompactBase = 4096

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

type bufferedEvent struct {
	hdr     mesh.EventHeader
	payload []byte
}

type streamState struct {
	key        streamKey
	proto      Protocol
	lastTsNs   uint64
	h2         *h2Stream
	http1Buf   []byte
	probeBytes int // bytes seen before deciding opaque TCP
}

type tunnelState struct {
	rec           TunnelRecord
	deltaSent     uint64
	deltaReceived uint64
	// Optional inner-HBONE L7 parser for Envoy waypoint tunnels (one per direction).
	innerTX *innerL7State
	innerRX *innerL7State
}

type innerL7State struct {
	proto    Protocol
	h2       *h2Stream
	http1Buf []byte
}

// Decoder consumes correlated ringbuf events from mesh.CaptureManager and
// produces bounded HBONE tunnel and Envoy L7 attribution records.
type Decoder struct {
	cfg Config
	mu  sync.Mutex

	// Pre-bind buffer for ztunnel TX call #1 (emitted before kprobe/tcp_sendmsg binds ctx -> tuple).
	pending      map[handleKey][]bufferedEvent
	pendingOrder []handleKey

	// Unidirectional stream parsers keyed by (ConnKey, ProxyType, Dir).
	// Keying by ConnKey makes TLS 1.3 KeyUpdate ctx rotations completely transparent.
	streams     map[streamKey]*streamState
	streamOrder []streamKey

	// Tracked HBONE tunnels keyed by (ConnKey, StreamID) so TX and RX DATA bytes
	// accumulate onto the same tunnel record.
	tunnels       map[tunnelKey]*tunnelState
	tunnelOrder   []tunnelKey
	closedTunnels []TunnelRecord

	// Completed Envoy L7 attribution records (sidecar mTLS + waypoint inner-HBONE L7).
	l7Records []L7Record

	stats Stats
}

// New creates a bounded mesh protocol Decoder.
func New(cfg Config) *Decoder {
	cfg.setDefaults()
	return &Decoder{
		cfg:     cfg,
		pending: make(map[handleKey][]bufferedEvent),
		streams: make(map[streamKey]*streamState),
		tunnels: make(map[tunnelKey]*tunnelState),
	}
}

// HandleEvent processes a single ringbuf event in FIFO order.
func (d *Decoder) HandleEvent(ev mesh.Event) {
	d.mu.Lock()
	defer d.mu.Unlock()

	d.stats.EventsReceived++
	d.stats.BytesProcessed += uint64(len(ev.Payload))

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
	hk := handleKey{pid: hdr.Pid, handlePtr: hdr.HandlePtr}
	bufs, ok := d.pending[hk]
	if !ok {
		return
	}
	delete(d.pending, hk)

	ck := hdr.Tuple.ToConnKey()
	for _, bev := range bufs {
		bev.hdr.Tuple = hdr.Tuple
		bev.hdr.Flags |= mesh.FlagTupleBound
		d.stats.PreBindReplayed++
		d.processBoundDataLocked(ck, bev.hdr, bev.payload)
	}
}

func (d *Decoder) handleCloseLocked(hdr mesh.EventHeader) {
	hk := handleKey{pid: hdr.Pid, handlePtr: hdr.HandlePtr}
	delete(d.pending, hk)

	if (hdr.Flags & mesh.FlagTupleBound) == 0 {
		return
	}
	ck := hdr.Tuple.ToConnKey()
	reason := CloseReasonSSLShutdown
	if (hdr.Flags & mesh.FlagCloseNotify) != 0 {
		reason = CloseReasonCloseNotify
	}

	d.closeConnTunnelsLocked(ck, hdr.TsNs, reason)

	// Clean up unidirectional stream buffers for this connection.
	if hdr.Dir != 0 {
		delete(d.streams, streamKey{conn: ck, proxyType: hdr.ProxyType, dir: hdr.Dir})
	} else {
		delete(d.streams, streamKey{conn: ck, proxyType: hdr.ProxyType, dir: mesh.DirectionTX})
		delete(d.streams, streamKey{conn: ck, proxyType: hdr.ProxyType, dir: mesh.DirectionRX})
	}
}

func (d *Decoder) handleDataLocked(hdr mesh.EventHeader, payload []byte) {
	if len(payload) == 0 {
		return
	}

	if (hdr.Flags & mesh.FlagTupleBound) == 0 {
		// Unbound ztunnel TX call #1: buffer briefly until EventTypeBind arrives
		// from kprobe/tcp_sendmsg. Unbound Envoy or ztunnel RX events are dropped.
		if hdr.ProxyType == mesh.ProxyTypeZtunnel && hdr.Dir == mesh.DirectionTX {
			d.bufferPreBindLocked(hdr, payload)
		} else {
			d.stats.UnboundDropped++
		}
		return
	}

	ck := hdr.Tuple.ToConnKey()
	d.processBoundDataLocked(ck, hdr, payload)
}

func (d *Decoder) bufferPreBindLocked(hdr mesh.EventHeader, payload []byte) {
	hk := handleKey{pid: hdr.Pid, handlePtr: hdr.HandlePtr}
	existing := d.pending[hk]
	if len(existing) == 0 {
		for len(d.pending) >= d.cfg.MaxPendingHandles {
			if !d.evictOldestPendingLocked() {
				break
			}
		}
		d.pendingOrder = append(d.pendingOrder, hk)
	}
	if len(existing) >= d.cfg.MaxPendingPerHandle {
		// Likely non-HBONE control plane traffic (e.g., istiod:15012); stop buffering.
		d.stats.UnboundDropped++
		return
	}
	cp := append([]byte(nil), payload...)
	d.pending[hk] = append(existing, bufferedEvent{hdr: hdr, payload: cp})
	d.stats.PreBindBuffered++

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

func (d *Decoder) evictOldestPendingLocked() bool {
	for len(d.pendingOrder) > 0 {
		k := d.pendingOrder[0]
		d.pendingOrder = d.pendingOrder[1:]
		if _, ok := d.pending[k]; ok {
			delete(d.pending, k)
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
		key:      sk,
		lastTsNs: hdr.TsNs,
	}
	// ztunnel port 15008 is always HBONE HTTP/2.
	if hdr.ProxyType == mesh.ProxyTypeZtunnel {
		st.proto = ProtocolHBONE
		st.h2 = newH2Stream(d.cfg.MaxStreamBufBytes)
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

func (d *Decoder) evictOldestStreamLocked() bool {
	for len(d.streamOrder) > 0 {
		k := d.streamOrder[0]
		d.streamOrder = d.streamOrder[1:]
		if _, ok := d.streams[k]; ok {
			delete(d.streams, k)
			d.stats.StreamEvictions++
			return true
		}
	}
	return false
}

func (d *Decoder) processBoundDataLocked(ck mesh.ConnKey, hdr mesh.EventHeader, payload []byte) {
	st := d.getOrCreateStreamLocked(ck, hdr)

	// Classify Envoy stream protocol on initial bytes if unknown.
	if st.proto == ProtocolUnknown {
		d.classifyEnvoyStreamLocked(st, ck, payload)
	}

	switch st.proto {
	case ProtocolOpaqueTCP:
		return

	case ProtocolHBONE, ProtocolHTTP2:
		if st.h2 == nil {
			st.h2 = newH2Stream(d.cfg.MaxStreamBufBytes)
		}
		st.h2.feed(payload, &d.stats, h2Callbacks{
			onHeaders: func(streamID uint32, fields []hpack.HeaderField, endStream bool) {
				d.onOuterH2HeadersLocked(ck, hdr, streamID, fields, endStream)
			},
			onData: func(streamID uint32, data []byte, endStream bool) {
				d.onOuterH2DataLocked(ck, hdr, streamID, data, endStream)
			},
			onRSTStream: func(streamID uint32) {
				d.closeTunnelLocked(ck, streamID, hdr.TsNs, CloseReasonRSTStream)
			},
			onGoAway: func(_ uint32) {
				d.closeConnTunnelsLocked(ck, hdr.TsNs, CloseReasonGoAway)
			},
		})

	case ProtocolHTTP1:
		d.feedHTTP1Locked(st, ck, hdr, payload, 0)
	}
}

func (d *Decoder) classifyEnvoyStreamLocked(st *streamState, ck mesh.ConnKey, payload []byte) {
	// HBONE port 15008 on Envoy (waypoint) is always HTTP/2 HBONE.
	if ck.Sport == mesh.DefaultHBONEPort || ck.Dport == mesh.DefaultHBONEPort {
		st.proto = ProtocolHBONE
		st.h2 = newH2Stream(d.cfg.MaxStreamBufBytes)
		return
	}

	if looksLikeH2(payload) {
		st.proto = ProtocolHTTP2
		st.h2 = newH2Stream(d.cfg.MaxStreamBufBytes)
		return
	}

	if looksLikeHTTP1Request(payload) {
		st.proto = ProtocolHTTP1
		return
	}

	if looksLikeHTTP1Response(payload) {
		// Response-only direction of an HTTP/1.1 connection; skip decoding responses.
		st.proto = ProtocolOpaqueTCP
		d.stats.OpaqueTCPBypassed++
		return
	}

	st.probeBytes += len(payload)
	if st.probeBytes >= 24 {
		// Raw TCP (e.g., Envoy tcp_proxy / socat on port 8078): bypass permanently.
		st.proto = ProtocolOpaqueTCP
		d.stats.OpaqueTCPBypassed++
	}
}

func (d *Decoder) onOuterH2HeadersLocked(ck mesh.ConnKey, hdr mesh.EventHeader, streamID uint32, fields []hpack.HeaderField, endStream bool) {
	var method, authority, path, forwarded, baggage, traceparent, xff, xReqID string
	for _, hf := range fields {
		switch hf.Name {
		case ":method":
			method = hf.Value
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

	// Non-CONNECT HTTP/2 request on Envoy sidecar (e.g., gRPC / HTTP/2 on port 8079).
	if method != "" && hdr.ProxyType == mesh.ProxyTypeEnvoy {
		d.appendL7RecordLocked(L7Record{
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
		})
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

		// Waypoint inner-HBONE L7 inspection (Envoy HBONE tunnels only).
		if d.cfg.EnableInnerL7 && hdr.ProxyType == mesh.ProxyTypeEnvoy && len(data) > 0 {
			d.feedInnerHBONEL7Locked(ts, ck, hdr, streamID, data)
		}
	}

	if endStream {
		d.closeTunnelLocked(ck, streamID, hdr.TsNs, CloseReasonEndStream)
	}
}

func (d *Decoder) feedInnerHBONEL7Locked(ts *tunnelState, ck mesh.ConnKey, hdr mesh.EventHeader, outerStreamID uint32, data []byte) {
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

	if in.proto == ProtocolOpaqueTCP {
		return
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
			in.proto = ProtocolOpaqueTCP
			return
		default:
			// Raw TCP inside HBONE (e.g., port 8078 socat): bypass gracefully.
			in.proto = ProtocolOpaqueTCP
			if ts.rec.InnerProtocol == ProtocolUnknown {
				ts.rec.InnerProtocol = ProtocolOpaqueTCP
			}
			d.stats.OpaqueTCPBypassed++
			return
		}
	}

	switch in.proto {
	case ProtocolHTTP1:
		d.feedHTTP1BufLocked(&in.http1Buf, ck, hdr, data, outerStreamID)
	case ProtocolHTTP2:
		in.h2.feed(data, &d.stats, h2Callbacks{
			onHeaders: func(innerSID uint32, fields []hpack.HeaderField, _ bool) {
				var method, authority, path, xff, traceparent, xReqID string
				for _, hf := range fields {
					switch hf.Name {
					case ":method":
						method = hf.Value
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
				if method == "" {
					return
				}
				d.stats.InnerL7Decoded++
				d.appendL7RecordLocked(L7Record{
					Conn:          ck,
					ProxyType:     hdr.ProxyType,
					Dir:           hdr.Dir,
					Pid:           hdr.Pid,
					Protocol:      ProtocolHTTP2,
					OuterStreamID: outerStreamID,
					StreamID:      innerSID,
					Method:        method,
					Host:          authority,
					Path:          path,
					XForwardedFor: xff,
					Traceparent:   traceparent,
					XRequestID:    xReqID,
					TsNs:          hdr.TsNs,
				})
			},
		})
	}
}

func (d *Decoder) feedHTTP1Locked(st *streamState, ck mesh.ConnKey, hdr mesh.EventHeader, payload []byte, outerStreamID uint32) {
	d.feedHTTP1BufLocked(&st.http1Buf, ck, hdr, payload, outerStreamID)
}

func (d *Decoder) feedHTTP1BufLocked(buf *[]byte, ck mesh.ConnKey, hdr mesh.EventHeader, payload []byte, outerStreamID uint32) {
	if len(*buf)+len(payload) > d.cfg.MaxStreamBufBytes {
		*buf = (*buf)[:0]
	}
	*buf = append(*buf, payload...)

	for len(*buf) > 0 {
		req, consumed, needMore, invalid := parseHTTP1Request(*buf)
		if needMore {
			return
		}
		if invalid {
			next := findNextHTTP1Request(*buf)
			if next < 0 {
				// Keep a tiny tail in case a request method spans chunks.
				*buf = keepTail(*buf, 16)
				return
			}
			*buf = append((*buf)[:0], (*buf)[next:]...)
			continue
		}

		*buf = append((*buf)[:0], (*buf)[consumed:]...)
		if outerStreamID != 0 {
			d.stats.InnerL7Decoded++
		}
		d.appendL7RecordLocked(L7Record{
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
			Bytes:         uint64(req.headerBytes),
		})
	}
}

func (d *Decoder) openTunnelLocked(rec TunnelRecord) {
	tk := tunnelKey{conn: rec.Conn, streamID: rec.StreamID}
	if existing, ok := d.tunnels[tk]; ok {
		// Duplicate CONNECT (e.g., after resync): refresh metadata, preserve byte counters.
		rec.BytesSent = existing.rec.BytesSent
		rec.BytesReceived = existing.rec.BytesReceived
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
		// Drop oldest closed record if Drain() hasn't been called.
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
		d.stats.L7RecordsEvicted++
	}
	d.l7Records = append(d.l7Records, rec)
	d.stats.L7RecordsDecoded++
}

// Drain returns all active tunnels (with delta byte counts since the previous Drain),
// all tunnels closed since the previous Drain, and all decoded L7 records since the
// previous Drain. It also evicts idle streams older than IdleStreamTTL relative to nowNs.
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

	l7 := make([]L7Record, len(d.l7Records))
	copy(l7, d.l7Records)
	d.l7Records = d.l7Records[:0]

	// Evict idle stream reassembly buffers.
	if nowNs > 0 && d.cfg.IdleStreamTTL > 0 {
		ttlNs := uint64(d.cfg.IdleStreamTTL.Nanoseconds())
		for sk, st := range d.streams {
			if nowNs > st.lastTsNs && nowNs-st.lastTsNs > ttlNs {
				delete(d.streams, sk)
				d.stats.StreamEvictions++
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

	l7 := make([]L7Record, len(d.l7Records))
	copy(l7, d.l7Records)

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
	return s
}
