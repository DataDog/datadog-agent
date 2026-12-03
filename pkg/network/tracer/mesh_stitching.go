// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && bpf

package tracer

import (
	"fmt"
	"time"

	"github.com/DataDog/datadog-agent/pkg/network/config"
	"github.com/DataDog/datadog-agent/pkg/network/tracer/mesh"
	meshdecoder "github.com/DataDog/datadog-agent/pkg/network/tracer/mesh/decoder"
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

	dec := meshdecoder.New(meshdecoder.DefaultConfig())
	capture, err := mesh.NewCaptureManager(mesh.CaptureConfig{
		EbpfConfig:     &cfg.Config,
		EnableEnvoy:    cfg.EnableMeshEnvoyStitching,
		EnableZtunnel:  cfg.EnableMeshZtunnelStitching,
		HBONEPort:      cfg.MeshStitchingHBONEPort,
		RingBufferSize: cfg.MeshStitchingRingBufferSize,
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
	return m.dec.Drain(uint64(time.Now().UnixNano()))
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
