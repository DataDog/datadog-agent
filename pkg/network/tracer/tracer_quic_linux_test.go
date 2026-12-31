// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && bpf && test

package tracer

import (
	"crypto/rand"
	"crypto/tls"
	"fmt"
	"maps"
	"net"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/network"
	"github.com/DataDog/datadog-agent/pkg/network/protocols"
	"github.com/DataDog/datadog-agent/pkg/network/protocols/quic"
	ddtls "github.com/DataDog/datadog-agent/pkg/network/protocols/tls"
	"github.com/DataDog/datadog-agent/pkg/network/tracer/connection"
	"github.com/DataDog/datadog-agent/pkg/network/tracer/connection/kprobe"
)

// TestQUICTLSTags checks that UDP flows carrying a QUIC handshake get the TLS version, cipher suite, key exchange
// group, and offered post-quantum groups read from their Initial packets.
func (s *TracerSuite) TestQUICTLSTags() {
	t := s.T()
	cfg := testConfig()
	cfg.EnableQUICTLSTags = true
	if !kprobe.ClassificationSupported(cfg) || !quic.Supported(cfg) {
		t.Skip("QUIC TLS tags not supported")
	}
	tr := setupTracer(t, cfg)
	if tr.ebpfTracer.Type() == connection.TracerTypeSK {
		t.Skip("the SK tracer doesn't load the QUIC program")
	}

	tests := []struct {
		name         string
		version      uint32
		clientCurves []tls.CurveID
		serverCurves []tls.CurveID
		group        tls.CurveID
		// greaseServer clears the fixed bit in the server's Initials (RFC 9287)
		greaseServer bool
	}{
		{"v1", quic.Version1, []tls.CurveID{tls.X25519}, nil, tls.X25519, false},
		{"v2 post-quantum", quic.Version2, []tls.CurveID{tls.X25519MLKEM768, tls.X25519}, []tls.CurveID{tls.X25519MLKEM768}, tls.X25519MLKEM768, false},
		{"hello retry request", quic.Version1, []tls.CurveID{tls.X25519, tls.CurveP256}, []tls.CurveID{tls.CurveP256}, tls.CurveP256, false},
		{"server greases the fixed bit", quic.Version1, []tls.CurveID{tls.X25519}, nil, tls.X25519, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dcid, scid := make([]byte, 8), make([]byte, 8)
			_, _ = rand.Read(dcid)
			_, _ = rand.Read(scid)
			handshake := quic.HandshakeDatagrams
			if tt.greaseServer {
				handshake = quic.HandshakeDatagramsGreasedServer
			}
			clientDatagrams, serverDatagrams := handshake(t, tt.version, dcid, scid, tt.clientCurves, tt.serverCurves)

			server, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
			require.NoError(t, err)
			defer server.Close()
			client, err := net.DialUDP("udp4", nil, server.LocalAddr().(*net.UDPAddr))
			require.NoError(t, err)
			defer client.Close()
			require.NoError(t, server.SetDeadline(time.Now().Add(5*time.Second)))
			require.NoError(t, client.SetDeadline(time.Now().Add(5*time.Second)))

			buf := make([]byte, 2048)
			var clientAddr *net.UDPAddr
			for _, d := range clientDatagrams {
				_, err := client.Write(d)
				require.NoError(t, err)
				_, clientAddr, err = server.ReadFromUDP(buf)
				require.NoError(t, err)
			}
			for _, d := range serverDatagrams {
				_, err := server.WriteToUDP(d, clientAddr)
				require.NoError(t, err)
				_, err = client.Read(buf)
				require.NoError(t, err)
			}

			port := uint16(server.LocalAddr().(*net.UDPAddr).Port)
			want := []string{
				ddtls.VersionTags[tls.VersionTLS13],
				ddtls.ClientVersionTags[tls.VersionTLS13],
				fmt.Sprintf("%s0x%04X", ddtls.TagTLSCipherSuiteID, tls.TLS_AES_128_GCM_SHA256),
				fmt.Sprintf("%s0x%04X", ddtls.TagTLSKeyExchangeGroup, uint16(tt.group)),
			}
			offered := fmt.Sprintf("%s0x%04X", ddtls.TagTLSClientOfferedGroup, uint16(tls.X25519MLKEM768))
			wantOffered := slices.Contains(tt.clientCurves, tls.X25519MLKEM768)
			// The tags reach the connection stats on the flow's next packet, as the 1-RTT packets that follow a real
			// handshake do. A short-header datagram doesn't go to the QUIC program.
			oneRTT := make([]byte, 64)
			oneRTT[0] = 0x40
			require.EventuallyWithT(t, func(ct *assert.CollectT) {
				_, err := client.Write(oneRTT)
				require.NoError(ct, err)
				_, _, err = server.ReadFromUDP(buf)
				require.NoError(ct, err)
				tags, encrypted := udpConnectionTags(ct, tr, port)
				for _, tag := range want {
					assert.Contains(ct, tags, tag)
				}
				if wantOffered {
					assert.Contains(ct, tags, offered)
				} else {
					assert.NotContains(ct, tags, offered)
				}
				assert.True(ct, encrypted, "QUIC flow isn't classified as TLS")
			}, 3*time.Second, 100*time.Millisecond)
		})
	}
}

// udpConnectionTags returns the TLS tags of the UDP connections to or from port, and whether one is classified as TLS.
func udpConnectionTags(ct *assert.CollectT, tr *Tracer, port uint16) (map[string]struct{}, bool) {
	payload, cleanup := getConnections(ct, tr)
	defer cleanup()
	tags := make(map[string]struct{})
	encrypted := false
	for _, c := range payload.Conns {
		if c.Type == network.UDP && (c.DPort == port || c.SPort == port) {
			maps.Copy(tags, c.TLSTags.GetDynamicTags())
			encrypted = encrypted || c.ProtocolStack.Contains(protocols.TLS)
		}
	}
	return tags, encrypted
}

// TestQUICTLSTagsIgnoresOtherUDP checks that a UDP flow whose first byte looks like a QUIC long header, but whose version
// isn't QUIC's, is neither tagged nor classified as TLS.
func (s *TracerSuite) TestQUICTLSTagsIgnoresOtherUDP() {
	t := s.T()
	cfg := testConfig()
	cfg.EnableQUICTLSTags = true
	if !kprobe.ClassificationSupported(cfg) || !quic.Supported(cfg) {
		t.Skip("QUIC TLS tags not supported")
	}
	tr := setupTracer(t, cfg)
	if tr.ebpfTracer.Type() == connection.TracerTypeSK {
		t.Skip("the SK tracer doesn't load the QUIC program")
	}

	server, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	defer server.Close()
	client, err := net.DialUDP("udp4", nil, server.LocalAddr().(*net.UDPAddr))
	require.NoError(t, err)
	defer client.Close()
	require.NoError(t, server.SetDeadline(time.Now().Add(5*time.Second)))

	// a long-header first byte and padding like a client Initial, with an unknown version
	payload := make([]byte, 1200)
	copy(payload, []byte{0xc3, 0x0a, 0x0a, 0x0a, 0x0a})
	buf := make([]byte, 2048)
	port := uint16(server.LocalAddr().(*net.UDPAddr).Port)
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		_, err := client.Write(payload)
		require.NoError(ct, err)
		_, _, err = server.ReadFromUDP(buf)
		require.NoError(ct, err)
		conns, cleanup := getConnections(ct, tr)
		defer cleanup()
		found := false
		for _, c := range conns.Conns {
			if c.Type == network.UDP && (c.DPort == port || c.SPort == port) {
				found = true
				assert.False(ct, c.ProtocolStack.Contains(protocols.TLS), "non-QUIC UDP classified as TLS")
				assert.True(ct, c.TLSTags.IsEmpty(), "non-QUIC UDP got TLS tags")
			}
		}
		assert.True(ct, found, "UDP connection not found")
	}, 3*time.Second, 100*time.Millisecond)
}
