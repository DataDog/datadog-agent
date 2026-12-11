// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build !linux || !bpf

package mesh

import "errors"

// ErrUnsupported is returned on platforms without Linux eBPF support.
var ErrUnsupported = errors.New("mesh flow stitching is only supported on Linux with eBPF")

// CaptureConfig is a stub on non-Linux/non-BPF platforms.
type CaptureConfig struct {
	EnableEnvoy       bool
	EnableZtunnel     bool
	EnvoyBinaryName   string
	ZtunnelBinaryName string
	HBONEPort         uint16
	EnvoyCapturePort  uint16
	RingBufferSize    int
	ChannelSize       int
}

// ValidateSupported always returns ErrUnsupported on non-Linux/non-BPF platforms.
func ValidateSupported() error {
	return ErrUnsupported
}

// CaptureManager is a stub on non-Linux/non-BPF platforms.
type CaptureManager struct{}

// NewCaptureManager returns ErrUnsupported on non-Linux/non-BPF platforms.
func NewCaptureManager(_ CaptureConfig, _ func(Event)) (*CaptureManager, error) {
	return nil, ErrUnsupported
}

// Start is a no-op stub.
func (*CaptureManager) Start() error { return ErrUnsupported }

// Stop is a no-op stub.
func (*CaptureManager) Stop() {}

// AttachedProbeCount returns 0 on unsupported platforms.
func (*CaptureManager) AttachedProbeCount() uint64 { return 0 }

// TrackedPIDs returns an empty map on unsupported platforms.
func (*CaptureManager) TrackedPIDs() map[uint32]ProxyType { return nil }

// Stats returns zero stats on unsupported platforms.
func (*CaptureManager) Stats() BPFStats { return BPFStats{} }
