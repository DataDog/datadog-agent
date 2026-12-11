// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

//go:build linux && bpf

package ssluprobes

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/DataDog/datadog-agent/pkg/network/config"
	"github.com/DataDog/datadog-agent/pkg/network/ebpf/probes"
)

func TestIsProbeUsed(t *testing.T) {
	localProbes := []probes.ProbeFuncName{probes.SSLDoHandshakeProbe, probes.I2DX509Probe, probes.I2DX509Retprobe}
	peerProbes := []probes.ProbeFuncName{
		probes.D2IX509Probe,
		probes.X509VerifyCertProbe,
		probes.X509VerifyCertRetprobe,
		probes.PEMASN1ReadBioProbe,
		probes.PEMX509InfoReadBioExRetprobe,
	}

	tests := []struct {
		name          string
		certs         bool
		peerCerts     bool
		expectedLocal bool
		expectedPeer  bool
	}{
		{name: "cert collection off", certs: false, peerCerts: true},
		{name: "cert collection on, peer off", certs: true, expectedLocal: true},
		{name: "cert collection on, peer on", certs: true, peerCerts: true, expectedLocal: true, expectedPeer: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &config.Config{EnableCertCollection: tt.certs, EnablePeerCertCollection: tt.peerCerts}
			for _, p := range localProbes {
				assert.Equal(t, tt.expectedLocal, IsProbeUsed(cfg, p), p)
			}
			for _, p := range peerProbes {
				assert.Equal(t, tt.expectedPeer, IsProbeUsed(cfg, p), p)
			}
			// not a cert collection probe
			assert.False(t, IsProbeUsed(cfg, probes.TCPSendMsg))
		})
	}
}

func TestPeerCertProbesArePaired(t *testing.T) {
	// every loader uprobe has its uretprobe, or d2i_X509 would stay ignored on that thread
	for _, pair := range notPeerCertLoaderUProbes {
		assert.Contains(t, OpenSSLUProbes, pair[0])
		assert.Contains(t, OpenSSLUProbes, pair[1])
		fn, ok := strings.CutPrefix(pair[0], "uprobe__")
		assert.True(t, ok, pair[0])
		assert.Equal(t, "uretprobe__"+fn, pair[1])
	}
}
