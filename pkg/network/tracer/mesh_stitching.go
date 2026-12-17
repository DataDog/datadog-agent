// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && bpf

package tracer

import (
	"fmt"
	"time"

	ddebpf "github.com/DataDog/datadog-agent/pkg/ebpf"
	"github.com/DataDog/datadog-agent/pkg/network"
	"github.com/DataDog/datadog-agent/pkg/network/config"
	"github.com/DataDog/datadog-agent/pkg/network/tracer/mesh"
	meshdecoder "github.com/DataDog/datadog-agent/pkg/network/tracer/mesh/decoder"
	"github.com/DataDog/datadog-agent/pkg/process/util"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// MeshStitchingDebugSnapshot is returned by /network_tracer/debug/mesh_stitching.
type MeshStitchingDebugSnapshot struct {
	Enabled        bool                       `json:"enabled"`
	EnvoyEnabled   bool                       `json:"envoy_enabled"`
	ZtunnelEnabled bool                       `json:"ztunnel_enabled"`
	AttachedProbes uint64                     `json:"attached_probes"`
	TrackedPIDs    map[uint32]mesh.ProxyType  `json:"tracked_pids,omitempty"`
	BPFStats       mesh.BPFStats              `json:"bpf_stats"`
	DecoderStats   meshdecoder.Stats          `json:"decoder_stats"`
	Tunnels        []meshdecoder.TunnelRecord `json:"tunnels,omitempty"`
	L7Records      []meshdecoder.L7Record     `json:"l7_records,omitempty"`
}

// pairingDebugLogsPerSec bounds the pairing debug log lines.
const pairingDebugLogsPerSec = 50

type meshStitcher struct {
	envoyEnabled   bool
	ztunnelEnabled bool
	capture        *mesh.CaptureManager
	dec            *meshdecoder.Decoder
}

func newMeshStitcher(cfg *config.Config) (*meshStitcher, error) {
	if !cfg.EnableMeshEnvoyStitching && !cfg.EnableMeshZtunnelStitching {
		return nil, nil
	}

	decCfg := meshdecoder.DefaultConfig()
	if cfg.MeshStitchingPairingDebug {
		decCfg.PairingDebug = true
		decCfg.PairingDebugLog = meshdecoder.NewRateLimitedPairingLog(pairingDebugLogsPerSec, func(s string) { log.Info(s) }, time.Now)
	}
	dec := meshdecoder.New(decCfg)
	capture, err := mesh.NewCaptureManager(mesh.CaptureConfig{
		EbpfConfig:       &cfg.Config,
		EnableEnvoy:      cfg.EnableMeshEnvoyStitching,
		EnableZtunnel:    cfg.EnableMeshZtunnelStitching,
		HBONEPort:        cfg.MeshStitchingHBONEPort,
		EnvoyCapturePort: cfg.MeshStitchingEnvoyCapturePort,
		RingBufferSize:   cfg.MeshStitchingRingBufferSize,
	}, dec.HandleEvent)
	if err != nil {
		return nil, fmt.Errorf("initialize mesh flow stitching: %w", err)
	}

	return &meshStitcher{
		envoyEnabled:   cfg.EnableMeshEnvoyStitching,
		ztunnelEnabled: cfg.EnableMeshZtunnelStitching,
		capture:        capture,
		dec:            dec,
	}, nil
}

func (m *meshStitcher) Start() error {
	if m == nil {
		return nil
	}
	if err := m.capture.Start(); err != nil {
		return err
	}
	log.Infof("CNM mesh flow stitching started (envoy=%v ztunnel=%v)", m.envoyEnabled, m.ztunnelEnabled)
	return nil
}

func (m *meshStitcher) Stop() {
	if m == nil {
		return
	}
	m.capture.Stop()
	log.Info("CNM mesh flow stitching stopped")
}

func (m *meshStitcher) Drain() meshdecoder.DrainResult {
	if m == nil {
		return meshdecoder.DrainResult{}
	}
	// Event timestamps come from bpf_ktime_get_ns, so idle-stream eviction needs the same
	// CLOCK_MONOTONIC clock. Wall time here evicted every live stream on each Drain, dropping
	// pooled HBONE connections' HPACK state mid-connection. On error, skip idle eviction (0).
	var nowNs uint64
	if now, err := ddebpf.NowNanoseconds(); err == nil && now > 0 {
		nowNs = uint64(now)
	}
	return m.dec.Drain(nowNs)
}

// DrainInto drains decoded HBONE tunnels and Envoy L7 records into conns for the current check cycle.
func (m *meshStitcher) DrainInto(conns *network.Connections) {
	if m == nil || conns == nil {
		return
	}
	res := m.Drain()
	if len(res.Tunnels) > 0 {
		tunnels := make([]network.ProxyTunnel, 0, len(res.Tunnels))
		for i := range res.Tunnels {
			t := &res.Tunnels[i]
			tunnels = append(tunnels, network.ProxyTunnel{
				Source:             util.Address{Addr: t.Conn.SrcAddr},
				Dest:               util.Address{Addr: t.Conn.DstAddr},
				SPort:              t.Conn.Sport,
				DPort:              t.Conn.Dport,
				Family:             meshFamily(t.Conn.IsV6),
				NetNS:              t.Conn.Netns,
				Pid:                t.Pid,
				ProxyType:          convertProxyType(t.ProxyType),
				Direction:          convertMeshDir(t.Dir),
				StreamID:           t.StreamID,
				TunnelDestination:  t.TunnelDestination,
				OriginalSource:     t.OriginalSource,
				DestinationService: t.DestinationService,
				SourceWorkload:     t.SourceWorkload,
				SourceNamespace:    t.SourceNamespace,
				SourceCluster:      t.SourceCluster,
				Traceparent:        t.Traceparent,
				InnerProtocol:      convertProxyL7Protocol(t.InnerProtocol),
				OpenTimestampNs:    t.OpenTsNs,
				CloseTimestampNs:   t.CloseTsNs,
				Closed:             t.Closed,
				CloseReason:        convertCloseReason(t.CloseReason),
				LastBytesSent:      t.BytesSent,
				LastBytesReceived:  t.BytesReceived,
				PeerDestination:    t.PeerDestination,
				PeerStreamID:       t.PeerStreamID,
			})
		}
		conns.ProxyTunnels = tunnels
	}
	if len(res.L7Records) > 0 {
		l7s := make([]network.ProxyL7Request, 0, len(res.L7Records))
		for i := range res.L7Records {
			r := &res.L7Records[i]
			l7s = append(l7s, network.ProxyL7Request{
				Source:            util.Address{Addr: r.Conn.SrcAddr},
				Dest:              util.Address{Addr: r.Conn.DstAddr},
				SPort:             r.Conn.Sport,
				DPort:             r.Conn.Dport,
				Family:            meshFamily(r.Conn.IsV6),
				NetNS:             r.Conn.Netns,
				Pid:               r.Pid,
				ProxyType:         convertProxyType(r.ProxyType),
				Direction:         convertMeshDir(r.Dir),
				Protocol:          convertProxyL7Protocol(r.Protocol),
				OuterStreamID:     r.OuterStreamID,
				StreamID:          r.StreamID,
				Method:            r.Method,
				Host:              r.Host,
				Path:              r.Path,
				XForwardedFor:     r.XForwardedFor,
				Traceparent:       r.Traceparent,
				XRequestID:        r.XRequestID,
				TimestampNs:       r.TsNs,
				Bytes:             r.Bytes,
				RequestBytes:      r.RequestBytes,
				ResponseBytes:     r.ResponseBytes,
				OriginalSource:    r.OriginalSource,
				TunnelDestination: r.TunnelDestination,
				PeerOuterStreamID: r.PeerOuterStreamID,
			})
		}
		conns.ProxyL7Requests = l7s
	}
}

func meshFamily(isV6 bool) network.ConnectionFamily {
	if isV6 {
		return network.AFINET6
	}
	return network.AFINET
}

func convertProxyType(p mesh.ProxyType) network.ProxyType {
	switch p {
	case mesh.ProxyTypeEnvoy:
		return network.ProxyTypeEnvoy
	case mesh.ProxyTypeZtunnel:
		return network.ProxyTypeZtunnel
	default:
		return network.ProxyTypeUnknown
	}
}

func convertMeshDir(d mesh.Direction) network.ConnectionDirection {
	switch d {
	case mesh.DirectionTX:
		return network.OUTGOING
	case mesh.DirectionRX:
		return network.INCOMING
	default:
		return network.NONE
	}
}

func convertProxyL7Protocol(p meshdecoder.Protocol) network.ProxyL7Protocol {
	switch p {
	case meshdecoder.ProtocolHTTP1:
		return network.ProxyL7ProtocolHTTP1
	case meshdecoder.ProtocolHTTP2:
		return network.ProxyL7ProtocolHTTP2
	case meshdecoder.ProtocolOpaqueTCP:
		return network.ProxyL7ProtocolOpaqueTCP
	default:
		return network.ProxyL7ProtocolUnknown
	}
}

func convertCloseReason(r meshdecoder.CloseReason) network.ProxyTunnelCloseReason {
	switch r {
	case meshdecoder.CloseReasonRSTStream:
		return network.ProxyTunnelCloseReasonRSTStream
	case meshdecoder.CloseReasonEndStream:
		return network.ProxyTunnelCloseReasonEndStream
	case meshdecoder.CloseReasonGoAway:
		return network.ProxyTunnelCloseReasonGoAway
	case meshdecoder.CloseReasonCloseNotify:
		return network.ProxyTunnelCloseReasonCloseNotify
	case meshdecoder.CloseReasonSSLShutdown:
		return network.ProxyTunnelCloseReasonSSLShutdown
	case meshdecoder.CloseReasonSocketClose:
		// The payload has no socket-close reason yet; report the nearest connection-level close.
		return network.ProxyTunnelCloseReasonSSLShutdown
	default:
		return network.ProxyTunnelCloseReasonNone
	}
}

func (m *meshStitcher) DebugSnapshot() *MeshStitchingDebugSnapshot {
	if m == nil {
		return &MeshStitchingDebugSnapshot{Enabled: false}
	}
	snap := m.dec.Snapshot()
	return &MeshStitchingDebugSnapshot{
		Enabled:        true,
		EnvoyEnabled:   m.envoyEnabled,
		ZtunnelEnabled: m.ztunnelEnabled,
		AttachedProbes: m.capture.AttachedProbeCount(),
		TrackedPIDs:    m.capture.TrackedPIDs(),
		BPFStats:       m.capture.Stats(),
		DecoderStats:   m.dec.Stats(),
		Tunnels:        snap.Tunnels,
		L7Records:      snap.L7Records,
	}
}
