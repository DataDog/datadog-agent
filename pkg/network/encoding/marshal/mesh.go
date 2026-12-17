// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package marshal

import (
	model "github.com/DataDog/agent-payload/v5/process"

	"github.com/DataDog/datadog-agent/pkg/network"
)

// FormatProxyTunnel encodes a CNM ProxyTunnel into a streaming protobuf builder.
func FormatProxyTunnel(w *model.ProxyTunnelBuilder, t *network.ProxyTunnel) {
	w.SetLaddr(func(ab *model.AddrBuilder) {
		if t.Source.IsValid() {
			ab.SetIp(t.Source.String())
		}
		ab.SetPort(int32(t.SPort))
	})
	w.SetRaddr(func(ab *model.AddrBuilder) {
		if t.Dest.IsValid() {
			ab.SetIp(t.Dest.String())
		}
		ab.SetPort(int32(t.DPort))
	})
	w.SetFamily(uint64(formatFamily(t.Family)))
	w.SetNetNS(t.NetNS)
	w.SetPid(int32(t.Pid))
	w.SetProxyType(uint64(formatProxyType(t.ProxyType)))
	w.SetDirection(uint64(formatDirection(t.Direction)))
	w.SetStreamId(t.StreamID)
	w.SetTunnelDestination(t.TunnelDestination)
	w.SetOriginalSource(t.OriginalSource)
	w.SetDestinationService(t.DestinationService)
	w.SetSourceWorkload(t.SourceWorkload)
	w.SetSourceNamespace(t.SourceNamespace)
	w.SetSourceCluster(t.SourceCluster)
	w.SetTraceparent(t.Traceparent)
	w.SetInnerProtocol(uint64(formatProxyL7Protocol(t.InnerProtocol)))
	w.SetOpenTimestampNs(t.OpenTimestampNs)
	w.SetCloseTimestampNs(t.CloseTimestampNs)
	w.SetClosed(t.Closed)
	w.SetCloseReason(uint64(formatProxyTunnelCloseReason(t.CloseReason)))
	w.SetLastBytesSent(t.LastBytesSent)
	w.SetLastBytesReceived(t.LastBytesReceived)
	w.SetPeerDestination(t.PeerDestination)
	w.SetPeerStreamId(t.PeerStreamID)
	w.SetSourceContainerId(t.SourceContainerID)
}

// FormatProxyL7Request encodes a CNM ProxyL7Request into a streaming protobuf builder.
func FormatProxyL7Request(w *model.ProxyL7RequestBuilder, r *network.ProxyL7Request) {
	w.SetLaddr(func(ab *model.AddrBuilder) {
		if r.Source.IsValid() {
			ab.SetIp(r.Source.String())
		}
		ab.SetPort(int32(r.SPort))
	})
	w.SetRaddr(func(ab *model.AddrBuilder) {
		if r.Dest.IsValid() {
			ab.SetIp(r.Dest.String())
		}
		ab.SetPort(int32(r.DPort))
	})
	w.SetFamily(uint64(formatFamily(r.Family)))
	w.SetNetNS(r.NetNS)
	w.SetPid(int32(r.Pid))
	w.SetProxyType(uint64(formatProxyType(r.ProxyType)))
	w.SetDirection(uint64(formatDirection(r.Direction)))
	w.SetProtocol(uint64(formatProxyL7Protocol(r.Protocol)))
	w.SetOuterStreamId(r.OuterStreamID)
	w.SetStreamId(r.StreamID)
	w.SetMethod(r.Method)
	w.SetHost(r.Host)
	w.SetPath(r.Path)
	w.SetXForwardedFor(r.XForwardedFor)
	w.SetTraceparent(r.Traceparent)
	w.SetXRequestId(r.XRequestID)
	w.SetTimestampNs(r.TimestampNs)
	w.SetBytes(r.Bytes)
	w.SetRequestBytes(r.RequestBytes)
	w.SetResponseBytes(r.ResponseBytes)
	w.SetOriginalSource(r.OriginalSource)
	w.SetTunnelDestination(r.TunnelDestination)
	w.SetPeerOuterStreamId(r.PeerOuterStreamID)
}

func formatProxyType(pt network.ProxyType) model.ProxyType {
	switch pt {
	case network.ProxyTypeEnvoy:
		return model.ProxyType_proxyTypeEnvoy
	case network.ProxyTypeZtunnel:
		return model.ProxyType_proxyTypeZtunnel
	default:
		return model.ProxyType_proxyTypeUnknown
	}
}

func formatProxyL7Protocol(p network.ProxyL7Protocol) model.ProxyL7Protocol {
	switch p {
	case network.ProxyL7ProtocolHTTP1:
		return model.ProxyL7Protocol_proxyL7ProtocolHTTP1
	case network.ProxyL7ProtocolHTTP2:
		return model.ProxyL7Protocol_proxyL7ProtocolHTTP2
	case network.ProxyL7ProtocolOpaqueTCP:
		return model.ProxyL7Protocol_proxyL7ProtocolOpaqueTCP
	default:
		return model.ProxyL7Protocol_proxyL7ProtocolUnknown
	}
}

func formatProxyTunnelCloseReason(r network.ProxyTunnelCloseReason) model.ProxyTunnelCloseReason {
	switch r {
	case network.ProxyTunnelCloseReasonRSTStream:
		return model.ProxyTunnelCloseReason_tunnelCloseReasonRstStream
	case network.ProxyTunnelCloseReasonEndStream:
		return model.ProxyTunnelCloseReason_tunnelCloseReasonEndStream
	case network.ProxyTunnelCloseReasonGoAway:
		return model.ProxyTunnelCloseReason_tunnelCloseReasonGoAway
	case network.ProxyTunnelCloseReasonCloseNotify:
		return model.ProxyTunnelCloseReason_tunnelCloseReasonCloseNotify
	case network.ProxyTunnelCloseReasonSSLShutdown:
		return model.ProxyTunnelCloseReason_tunnelCloseReasonSslShutdown
	default:
		return model.ProxyTunnelCloseReason_tunnelCloseReasonNone
	}
}
