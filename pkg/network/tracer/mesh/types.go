// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package mesh provides CNM-owned eBPF capture and flow-stitching attribution
// for Envoy (sidecars, waypoints) and ztunnel (Istio ambient HBONE).
package mesh

import (
	"encoding/binary"
	"fmt"
	"net/netip"
	"unsafe"
)

// EventType identifies the kind of ringbuf message emitted by mesh-stitching.o.
type EventType uint8

const (
	// EventTypeData carries plaintext TLS/AEAD payload bytes.
	EventTypeData EventType = 1
	// EventTypeBind correlates a previously-unbound handle (e.g., ztunnel TX call #1) to its 5-tuple.
	EventTypeBind EventType = 2
	// EventTypeClose signals handle teardown (SSL_shutdown/SSL_free or TLS 1.3 close_notify).
	EventTypeClose EventType = 3
)

// ProxyType identifies the proxy process emitting an event.
type ProxyType uint8

const (
	// ProxyTypeNone indicates an unrecognized or untracked process.
	ProxyTypeNone ProxyType = 0
	// ProxyTypeEnvoy indicates an Envoy sidecar, waypoint, or standalone proxy.
	ProxyTypeEnvoy ProxyType = 1
	// ProxyTypeZtunnel indicates an Istio ambient ztunnel daemon.
	ProxyTypeZtunnel ProxyType = 2
)

// Direction indicates whether plaintext was captured on TX or RX.
type Direction uint8

const (
	// DirectionTX corresponds to SSL_write / EVP_AEAD_CTX_seal(_scatter).
	DirectionTX Direction = 1
	// DirectionRX corresponds to SSL_read / EVP_AEAD_CTX_open.
	DirectionRX Direction = 2
)

// EventFlags holds bitflags from mesh_event_hdr_t.flags.
type EventFlags uint8

const (
	// FlagTupleBound indicates the event's ConnTuple is populated.
	FlagTupleBound EventFlags = 1 << 0
	// FlagTruncated indicates payload exceeded MaxPayload and was truncated.
	FlagTruncated EventFlags = 1 << 1
	// FlagCloseNotify indicates a TLS 1.3 close_notify alert triggered the close event.
	FlagCloseNotify EventFlags = 1 << 2
	// FlagPlaintext indicates a plaintext Leg 1 capture on Envoy's inbound sidecar listener (e.g., port 15001).
	FlagPlaintext EventFlags = 1 << 3
	// FlagSockClose indicates the close event came from tcp_close on the bound socket.
	FlagSockClose EventFlags = 1 << 4
	// FlagPlaintextResponse indicates the head of a plaintext Leg 1 response Envoy writes
	// back on its inbound sidecar listener. 1 << 4 is reserved for the socket-close flag.
	FlagPlaintextResponse EventFlags = 1 << 5
)

// MaxPayload matches MESH_MAX_PAYLOAD in pkg/network/ebpf/c/mesh/types.h.
const MaxPayload = 16384

// DefaultHBONEPort is the Istio ambient HBONE mTLS tunnel port (15008).
const DefaultHBONEPort uint16 = 15008

// DefaultEnvoyCapturePort is the Istio sidecar outbound capture listener port (15001).
const DefaultEnvoyCapturePort uint16 = 15001

// Metadata bit masks matching pkg/network/ebpf/c/conn_tuple.h.
const (
	connTypeTCP uint32 = 1 << 0
	connV6      uint32 = 1 << 1
)

// RawConnTuple matches conn_tuple_t in pkg/network/ebpf/c/conn_tuple.h (48 bytes).
type RawConnTuple struct {
	SaddrH   uint64
	SaddrL   uint64
	DaddrH   uint64
	DaddrL   uint64
	Sport    uint16
	Dport    uint16
	Netns    uint32
	Pid      uint32
	Metadata uint32
}

// ConnKey is a canonical, comparable Go representation of a CNM-normalized socket 5-tuple.
type ConnKey struct {
	SrcAddr netip.Addr
	DstAddr netip.Addr
	Sport   uint16
	Dport   uint16
	Netns   uint32
	IsV6    bool
}

// ToConnKey converts the raw eBPF conn_tuple_t into a canonical ConnKey.
func (t RawConnTuple) ToConnKey() ConnKey {
	isV6 := (t.Metadata & connV6) != 0
	return ConnKey{
		SrcAddr: rawToAddr(t.SaddrH, t.SaddrL, isV6),
		DstAddr: rawToAddr(t.DaddrH, t.DaddrL, isV6),
		Sport:   t.Sport,
		Dport:   t.Dport,
		Netns:   t.Netns,
		IsV6:    isV6,
	}
}

// IsTCP reports whether the tuple metadata indicates a TCP socket.
func (t RawConnTuple) IsTCP() bool {
	return (t.Metadata & connTypeTCP) != 0
}

func rawToAddr(hi, lo uint64, isV6 bool) netip.Addr {
	if !isV6 {
		var b [4]byte
		binary.LittleEndian.PutUint32(b[:], uint32(lo))
		return netip.AddrFrom4(b)
	}
	var b [16]byte
	binary.LittleEndian.PutUint64(b[0:8], hi)
	binary.LittleEndian.PutUint64(b[8:16], lo)
	return netip.AddrFrom16(b)
}

// EventHeader matches mesh_event_hdr_t in pkg/network/ebpf/c/mesh/types.h (88 bytes).
type EventHeader struct {
	TsNs      uint64
	Tuple     RawConnTuple
	HandlePtr uint64
	Pid       uint32
	Tid       uint32
	Len       uint32
	EventType EventType
	ProxyType ProxyType
	Dir       Direction
	Flags     EventFlags
	AD        [5]byte
	_         [3]byte
}

// EventHeaderSize is the exact byte size of mesh_event_hdr_t (88 bytes).
const EventHeaderSize = int(unsafe.Sizeof(EventHeader{}))

// Event represents a decoded ringbuf record.
type Event struct {
	Header  EventHeader
	Payload []byte
}

// DecodeEvent parses a raw ringbuf byte slice into an Event.
// The returned Payload slice aliases raw; callers that retain it past the callback must copy it.
func DecodeEvent(raw []byte) (Event, error) {
	if len(raw) < EventHeaderSize {
		return Event{}, fmt.Errorf("mesh event too short: %d < %d", len(raw), EventHeaderSize)
	}
	hdr := *(*EventHeader)(unsafe.Pointer(&raw[0]))
	var payload []byte
	if hdr.EventType == EventTypeData && hdr.Len > 0 {
		end := EventHeaderSize + int(hdr.Len)
		if end > len(raw) {
			return Event{}, fmt.Errorf("mesh data event length %d exceeds record size %d", hdr.Len, len(raw)-EventHeaderSize)
		}
		payload = raw[EventHeaderSize:end]
	}
	return Event{
		Header:  hdr,
		Payload: payload,
	}, nil
}

// bpfStatCount matches MESH_STAT_MAX in pkg/network/ebpf/c/mesh/types.h.
const bpfStatCount = 19

// BPFStats mirrors mesh_stat_idx_t in pkg/network/ebpf/c/mesh/types.h.
type BPFStats struct {
	EventsEmitted     uint64 `json:"events_emitted"`
	EventsDropped     uint64 `json:"events_dropped"`
	BindEventsEmitted uint64 `json:"bind_events_emitted"`
	CloseEvents       uint64 `json:"close_events"`
	EnvoyRead         uint64 `json:"envoy_read"`
	EnvoyWrite        uint64 `json:"envoy_write"`
	EnvoyBound        uint64 `json:"envoy_bound"`
	EnvoyUnbound      uint64 `json:"envoy_unbound"`
	ZtunnelSeal       uint64 `json:"ztunnel_seal"`
	ZtunnelScatter    uint64 `json:"ztunnel_scatter"`
	ZtunnelOpen       uint64 `json:"ztunnel_open"`
	ZtunnelBound      uint64 `json:"ztunnel_bound"`
	ZtunnelUnbound    uint64 `json:"ztunnel_unbound"`
	// TxFPMatched and RxFPMatched count fingerprint matches that created or changed a
	// binding; a match that confirms the current binding is not counted.
	TxFPMatched uint64 `json:"tx_fp_matched"`
	RxFPMatched uint64 `json:"rx_fp_matched"`
	Truncated   uint64 `json:"truncated"`
	// HandleRebinds counts bindings replaced because the handle now belongs to a different socket.
	HandleRebinds uint64 `json:"handle_rebinds"`
	// SockCloseUnbinds counts bindings dropped by tcp_close on the bound socket.
	SockCloseUnbinds uint64 `json:"sock_close_unbinds"`
	// SockCloseUnindexed counts ztunnel HBONE socket closes with no TX handle indexed: the
	// socket never sealed a record, or its index entry was evicted and the TX handle stays
	// bound to the closed tuple. An upper bound on missed unbinds.
	SockCloseUnindexed uint64 `json:"sock_close_unindexed"`
}
