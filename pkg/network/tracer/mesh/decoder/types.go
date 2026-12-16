// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package decoder implements userspace HTTP/2 + HPACK HBONE tunnel decoding
// and Envoy L7 (HTTP/1.1, HTTP/2, and inner-HBONE L7) flow-stitching attribution.
package decoder

import (
	"time"

	"github.com/DataDog/datadog-agent/pkg/network/tracer/mesh"
)

// CloseReason identifies why an HBONE tunnel ended.
type CloseReason string

const (
	// CloseReasonNone indicates the tunnel is still active.
	CloseReasonNone CloseReason = ""
	// CloseReasonRSTStream indicates an HTTP/2 RST_STREAM frame terminated the stream.
	CloseReasonRSTStream CloseReason = "rst_stream"
	// CloseReasonEndStream indicates an HTTP/2 END_STREAM flag closed the stream.
	CloseReasonEndStream CloseReason = "end_stream"
	// CloseReasonGoAway indicates an HTTP/2 GOAWAY closed all streams on the connection.
	CloseReasonGoAway CloseReason = "goaway"
	// CloseReasonCloseNotify indicates a TLS 1.3 close_notify alert closed the connection.
	CloseReasonCloseNotify CloseReason = "close_notify"
	// CloseReasonSSLShutdown indicates Envoy SSL_shutdown / SSL_free closed the connection.
	CloseReasonSSLShutdown CloseReason = "ssl_shutdown"
)

// Protocol classifies the L7 protocol detected on an Envoy or inner-HBONE stream.
type Protocol string

const (
	// ProtocolUnknown indicates the protocol has not yet been classified.
	ProtocolUnknown Protocol = ""
	// ProtocolHBONE indicates HTTP/2 CONNECT HBONE tunneling.
	ProtocolHBONE Protocol = "hbone"
	// ProtocolHTTP1 indicates HTTP/1.x request traffic.
	ProtocolHTTP1 Protocol = "http1"
	// ProtocolHTTP1Response indicates HTTP/1.x response traffic (paired FIFO with requests on the same ConnKey).
	ProtocolHTTP1Response Protocol = "http1_response"
	// ProtocolHTTP2 indicates non-CONNECT HTTP/2 (e.g., gRPC or HTTP/2 web).
	ProtocolHTTP2 Protocol = "http2"
	// ProtocolOpaqueTCP indicates non-HTTP binary/raw TCP traffic (e.g., tcp_proxy).
	ProtocolOpaqueTCP Protocol = "opaque_tcp"
)

// Config tunes memory bounds and eviction thresholds for Decoder.
type Config struct {
	MaxTrackedTunnels   int           // default 65536
	MaxTrackedStreams   int           // default 16384
	MaxTrackedL7Records int           // default 65536
	MaxPendingHandles   int           // default 1024
	MaxPendingPerHandle int           // default 4
	MaxStreamBufBytes   int           // default 256 KiB
	IdleStreamTTL       time.Duration // default 5m
	EnableInnerL7       bool          // default true: inspect HTTP/1.1 & HTTP/2 inside Envoy HBONE DATA frames

	// PairingDebug counts why fallback pairs were emitted unconfirmed and, when
	// PairingDebugLog is set, reports each unconfirmed or corrected pair to it. The
	// callback runs with the decoder locked, so it must not call back into it.
	PairingDebug    bool
	PairingDebugLog func(PairingDebugEvent)
}

func (c *Config) setDefaults() {
	if c.MaxTrackedTunnels <= 0 {
		c.MaxTrackedTunnels = 65536
	}
	if c.MaxTrackedStreams <= 0 {
		c.MaxTrackedStreams = 16384
	}
	if c.MaxTrackedL7Records <= 0 {
		c.MaxTrackedL7Records = 65536
	}
	if c.MaxPendingHandles <= 0 {
		c.MaxPendingHandles = 1024
	}
	if c.MaxPendingPerHandle <= 0 {
		c.MaxPendingPerHandle = 4
	}
	if c.MaxStreamBufBytes <= 0 {
		c.MaxStreamBufBytes = 256 * 1024
	}
	if c.IdleStreamTTL <= 0 {
		c.IdleStreamTTL = 5 * time.Minute
	}
}

// DefaultConfig returns production-safe bounded memory defaults for Decoder.
func DefaultConfig() Config {
	cfg := Config{EnableInnerL7: true}
	cfg.setDefaults()
	return cfg
}

// TunnelRecord represents a single HBONE CONNECT tunnel multiplexed over a proxy socket.
type TunnelRecord struct {
	Conn               mesh.ConnKey   `json:"conn"`
	ProxyType          mesh.ProxyType `json:"proxy_type"`
	Dir                mesh.Direction `json:"dir"` // DirectionTX = egress originator, DirectionRX = ingress terminator
	Pid                uint32         `json:"pid"`
	StreamID           uint32         `json:"stream_id"`
	TunnelDestination  string         `json:"tunnel_destination"`            // :authority (e.g. podIP:port)
	OriginalSource     string         `json:"original_source,omitempty"`     // forwarded for="ip:port" (or propagated on waypoint outbound)
	DestinationService string         `json:"destination_service,omitempty"` // forwarded host=...
	SourceWorkload     string         `json:"source_workload,omitempty"`     // parsed k8s.workload.name from baggage
	SourceNamespace    string         `json:"source_namespace,omitempty"`    // parsed k8s.namespace.name from baggage
	SourceCluster      string         `json:"source_cluster,omitempty"`      // parsed k8s.cluster.name from baggage
	Baggage            string         `json:"baggage,omitempty"`             // raw baggage header
	Forwarded          string         `json:"forwarded,omitempty"`           // raw forwarded header
	Traceparent        string         `json:"traceparent,omitempty"`         // W3C traceparent
	InnerProtocol      Protocol       `json:"inner_protocol,omitempty"`      // detected protocol inside HBONE DATA
	OpenTsNs           uint64         `json:"open_ts_ns"`
	CloseTsNs          uint64         `json:"close_ts_ns,omitempty"`
	Closed             bool           `json:"closed"`
	CloseReason        CloseReason    `json:"close_reason,omitempty"`
	BytesSent          uint64         `json:"bytes_sent"`                 // delta since last Drain (or total in Snapshot)
	BytesReceived      uint64         `json:"bytes_received"`             // delta since last Drain (or total in Snapshot)
	PeerDestination    string         `json:"peer_destination,omitempty"` // paired backend pod IP:port on inbound waypoint tunnel
	PeerStreamID       uint32         `json:"peer_stream_id,omitempty"`   // paired opposite-side HBONE stream ID inside waypoint
}

// L7Record represents an Envoy sidecar mTLS or waypoint inner-HBONE L7 attribution record.
type L7Record struct {
	Conn              mesh.ConnKey   `json:"conn"`
	ProxyType         mesh.ProxyType `json:"proxy_type"`
	Dir               mesh.Direction `json:"dir"`
	Pid               uint32         `json:"pid"`
	Protocol          Protocol       `json:"protocol"`                  // http1 or http2
	OuterStreamID     uint32         `json:"outer_stream_id,omitempty"` // non-zero when carried inside an HBONE tunnel
	StreamID          uint32         `json:"stream_id,omitempty"`       // HTTP/2 stream ID (0 for HTTP/1.1)
	Method            string         `json:"method,omitempty"`
	Host              string         `json:"host,omitempty"` // Host / :authority
	Path              string         `json:"path,omitempty"`
	XForwardedFor     string         `json:"x_forwarded_for,omitempty"`
	Traceparent       string         `json:"traceparent,omitempty"`
	XRequestID        string         `json:"x_request_id,omitempty"`
	TsNs              uint64         `json:"ts_ns"`
	Bytes             uint64         `json:"bytes"`                          // alias of RequestBytes for backwards compatibility
	RequestBytes      uint64         `json:"request_bytes"`                  // inner request bytes excluding Envoy mesh headers
	ResponseBytes     uint64         `json:"response_bytes"`                 // inner response bytes excluding Envoy mesh headers
	OriginalSource    string         `json:"original_source,omitempty"`      // client pod IP:port from paired inbound HBONE tunnel
	TunnelDestination string         `json:"tunnel_destination,omitempty"`   // backend pod IP:port from outer/paired outbound HBONE tunnel
	PeerOuterStreamID uint32         `json:"peer_outer_stream_id,omitempty"` // paired opposite-side HBONE stream ID inside waypoint
}

// DrainResult is returned on each CNM collection interval (e.g. every 30s).
type DrainResult struct {
	Tunnels   []TunnelRecord `json:"tunnels"`
	L7Records []L7Record     `json:"l7_records"`
}

// Stats tracks decoder throughput, health, and memory-cap telemetry.
type Stats struct {
	EventsReceived        uint64 `json:"events_received"`
	BytesProcessed        uint64 `json:"bytes_processed"`
	BindEvents            uint64 `json:"bind_events"`
	PreBindBuffered       uint64 `json:"pre_bind_buffered"`
	PreBindReplayed       uint64 `json:"pre_bind_replayed"`
	PreBindEvicted        uint64 `json:"pre_bind_evicted"`
	UnboundDropped        uint64 `json:"unbound_dropped"`
	CloseEvents           uint64 `json:"close_events"`
	H2Frames              uint64 `json:"h2_frames"`
	H2HeadersFrames       uint64 `json:"h2_headers_frames"`
	H2Resyncs             uint64 `json:"h2_resyncs"`
	H2HPACKResets         uint64 `json:"h2_hpack_resets"`
	H2StreamAbandons      uint64 `json:"h2_stream_abandons"`
	TunnelOpens           uint64 `json:"tunnel_opens"`
	TunnelCloses          uint64 `json:"tunnel_closes"`
	TunnelEvictions       uint64 `json:"tunnel_evictions"`
	StreamEvictions       uint64 `json:"stream_evictions"`
	L7RecordsDecoded      uint64 `json:"l7_records_decoded"`
	L7RecordsEvicted      uint64 `json:"l7_records_evicted"`
	InnerL7Decoded        uint64 `json:"inner_l7_decoded"`
	HTTP1ResponsesMatched uint64 `json:"http1_responses_matched"`
	WaypointL4Pairs       uint64 `json:"waypoint_l4_pairs"`
	WaypointL7Pairs       uint64 `json:"waypoint_l7_pairs"`
	// WaypointAmbiguousPicks counts fallback (tuple or fingerprint) pairs chosen among
	// candidates from more than one distinct source.
	WaypointAmbiguousPicks uint64 `json:"waypoint_ambiguous_picks"`
	// Leg1ResponsesSeen counts plaintext Leg 1 response events; Leg1RequestsRetired
	// counts the Leg 1 requests those responses retired.
	Leg1ResponsesSeen   uint64 `json:"leg1_responses_seen"`
	Leg1RequestsRetired uint64 `json:"leg1_requests_retired"`
	// FallbackPairs{Confirmed,Corrected,Unconfirmed} count tuple-fallback pairs that
	// response-path pairing confirmed, corrected, or could not check before emitting.
	FallbackPairsConfirmed   uint64 `json:"fallback_pairs_confirmed"`
	FallbackPairsCorrected   uint64 `json:"fallback_pairs_corrected"`
	FallbackPairsUnconfirmed uint64 `json:"fallback_pairs_unconfirmed"`
	// FallbackUnconfirmed* split FallbackPairsUnconfirmed by reason (only with
	// Config.PairingDebug): no response read; read, but no write for one of its
	// candidate requests matched or listed it; a write for a candidate matched no read; its only
	// match was a write past responsePairWindowNs; a single write matched it and others;
	// several ambiguous writes matched it and neither elimination nor read order settled it.
	FallbackUnconfirmedNoRead         uint64 `json:"fallback_unconfirmed_no_read"`
	FallbackUnconfirmedNoWrite        uint64 `json:"fallback_unconfirmed_no_write"`
	FallbackUnconfirmedWriteNoMatch   uint64 `json:"fallback_unconfirmed_write_no_match"`
	FallbackUnconfirmedWriteLate      uint64 `json:"fallback_unconfirmed_write_late"`
	FallbackUnconfirmedWriteAmbiguous uint64 `json:"fallback_unconfirmed_write_ambiguous"`
	FallbackUnconfirmedUnsettled      uint64 `json:"fallback_unconfirmed_unsettled"`
	OpaqueTCPBypassed                 uint64 `json:"opaque_tcp_bypassed"`
	ActiveStreams                     int    `json:"active_streams"`
	ActiveTunnels                     int    `json:"active_tunnels"`
	PendingBindHandles                int    `json:"pending_bind_handles"`
}
