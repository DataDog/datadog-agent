// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package network

import "github.com/DataDog/datadog-agent/pkg/process/util"

// ProxyType identifies the proxy process emitting flow-stitching attribution.
type ProxyType uint8

const (
	// ProxyTypeUnknown indicates an unrecognized proxy type.
	ProxyTypeUnknown ProxyType = 0
	// ProxyTypeEnvoy indicates an Envoy sidecar, waypoint, or standalone proxy.
	ProxyTypeEnvoy ProxyType = 1
	// ProxyTypeZtunnel indicates an Istio ambient ztunnel daemon.
	ProxyTypeZtunnel ProxyType = 2
)

// ProxyTunnelCloseReason identifies why an HBONE tunnel ended.
type ProxyTunnelCloseReason uint8

const (
	// ProxyTunnelCloseReasonNone indicates the tunnel is still active.
	ProxyTunnelCloseReasonNone ProxyTunnelCloseReason = 0
	// ProxyTunnelCloseReasonRSTStream indicates an HTTP/2 RST_STREAM terminated the tunnel.
	ProxyTunnelCloseReasonRSTStream ProxyTunnelCloseReason = 1
	// ProxyTunnelCloseReasonEndStream indicates an HTTP/2 END_STREAM closed the tunnel.
	ProxyTunnelCloseReasonEndStream ProxyTunnelCloseReason = 2
	// ProxyTunnelCloseReasonGoAway indicates an HTTP/2 GOAWAY closed the connection.
	ProxyTunnelCloseReasonGoAway ProxyTunnelCloseReason = 3
	// ProxyTunnelCloseReasonCloseNotify indicates a TLS 1.3 close_notify alert closed the connection.
	ProxyTunnelCloseReasonCloseNotify ProxyTunnelCloseReason = 4
	// ProxyTunnelCloseReasonSSLShutdown indicates Envoy SSL_shutdown / SSL_free closed the connection.
	ProxyTunnelCloseReasonSSLShutdown ProxyTunnelCloseReason = 5
)

// ProxyL7Protocol identifies the L7 protocol observed on a proxied connection or inner HBONE stream.
type ProxyL7Protocol uint8

const (
	// ProxyL7ProtocolUnknown indicates an unclassified protocol.
	ProxyL7ProtocolUnknown ProxyL7Protocol = 0
	// ProxyL7ProtocolHTTP1 indicates HTTP/1.x traffic.
	ProxyL7ProtocolHTTP1 ProxyL7Protocol = 1
	// ProxyL7ProtocolHTTP2 indicates HTTP/2 / gRPC traffic.
	ProxyL7ProtocolHTTP2 ProxyL7Protocol = 2
	// ProxyL7ProtocolOpaqueTCP indicates non-HTTP raw TCP traffic.
	ProxyL7ProtocolOpaqueTCP ProxyL7Protocol = 3
)

// ProxyTunnel represents a single HBONE CONNECT tunnel multiplexed over a proxy socket,
// carrying the socket's CNM-normalized 5-tuple for deterministic stitching.
type ProxyTunnel struct {
	Source             util.Address
	Dest               util.Address
	SPort              uint16
	DPort              uint16
	Family             ConnectionFamily
	NetNS              uint32
	Pid                uint32
	ProxyType          ProxyType
	Direction          ConnectionDirection
	StreamID           uint32
	TunnelDestination  string
	OriginalSource     string
	DestinationService string
	SourceWorkload     string
	SourceNamespace    string
	SourceCluster      string
	Traceparent        string
	InnerProtocol      ProxyL7Protocol
	OpenTimestampNs    uint64
	CloseTimestampNs   uint64
	Closed             bool
	CloseReason        ProxyTunnelCloseReason
	LastBytesSent      uint64
	LastBytesReceived  uint64
	PeerDestination    string
	PeerStreamID       uint32
	// SourceContainerID is the container whose connection an outbound ztunnel stream carries, when its forwarded
	// address names exactly one container's connection that was open when the stream opened; empty otherwise
	SourceContainerID string
}

// ProxyL7Request represents an Envoy sidecar mTLS or waypoint inner-HBONE L7 attribution record.
type ProxyL7Request struct {
	Source            util.Address
	Dest              util.Address
	SPort             uint16
	DPort             uint16
	Family            ConnectionFamily
	NetNS             uint32
	Pid               uint32
	ProxyType         ProxyType
	Direction         ConnectionDirection
	Protocol          ProxyL7Protocol
	OuterStreamID     uint32
	StreamID          uint32
	Method            string
	Host              string
	Path              string
	XForwardedFor     string
	Traceparent       string
	XRequestID        string
	TimestampNs       uint64
	Bytes             uint64
	RequestBytes      uint64
	ResponseBytes     uint64
	OriginalSource    string
	TunnelDestination string
	PeerOuterStreamID uint32
}
