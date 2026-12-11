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

// TestQUICTLSTags checks that UDP flows carrying a QUIC handshake get the TLS version, cipher suite, and key
// exchange group read from their Initial packets.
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
	}{
		{"v1", quic.Version1, []tls.CurveID{tls.X25519}, nil, tls.X25519},
		{"v2 post-quantum", quic.Version2, []tls.CurveID{tls.X25519MLKEM768, tls.X25519}, []tls.CurveID{tls.X25519MLKEM768}, tls.X25519MLKEM768},
		{"hello retry request", quic.Version1, []tls.CurveID{tls.X25519, tls.CurveP256}, []tls.CurveID{tls.CurveP256}, tls.CurveP256},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dcid, scid := make([]byte, 8), make([]byte, 8)
			_, _ = rand.Read(dcid)
			_, _ = rand.Read(scid)
			clientDatagrams, serverDatagrams := quic.HandshakeDatagrams(t, tt.version, dcid, scid, tt.clientCurves, tt.serverCurves)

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

// TestDTLSTLSTags checks that UDP flows carrying a DTLS handshake get the DTLS version, cipher suite, and key exchange
// group read from their hellos, including hellos fragmented over several datagrams.
func (s *TracerSuite) TestDTLSTLSTags() {
	t := s.T()
	cfg := testConfig()
	cfg.EnableDTLSTLSTags = true
	if !kprobe.ClassificationSupported(cfg) || !quic.Supported(cfg) {
		t.Skip("DTLS TLS tags not supported")
	}
	tr := setupTracer(t, cfg)
	if tr.ebpfTracer.Type() == connection.TracerTypeSK {
		t.Skip("the SK tracer doesn't load the QUIC program")
	}

	type testCase struct {
		name      string
		datagrams []quic.CapturedDatagram
		want      []string
	}
	var tests []testCase
	for _, name := range quic.DTLS12Captures {
		tests = append(tests, testCase{name, quic.DTLSCapture(t, name), []string{
			ddtls.VersionTags[ddtls.VersionDTLS12],
			ddtls.ClientVersionTags[ddtls.VersionDTLS12],
			fmt.Sprintf("%s0x%04X", ddtls.TagTLSCipherSuiteID, tls.TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384),
		}})
	}
	for _, tt := range []struct {
		name         string
		clientCurves []tls.CurveID
		serverCurves []tls.CurveID
		mtu          int
		group        tls.CurveID
	}{
		{"dtls13", []tls.CurveID{tls.X25519}, nil, 1400, tls.X25519},
		{"dtls13 post-quantum fragmented", []tls.CurveID{tls.X25519MLKEM768, tls.X25519}, []tls.CurveID{tls.X25519MLKEM768}, 600, tls.X25519MLKEM768},
	} {
		client, server := quic.DTLS13Datagrams(t, tt.clientCurves, tt.serverCurves, tt.mtu)
		var datagrams []quic.CapturedDatagram
		for _, d := range client {
			datagrams = append(datagrams, quic.CapturedDatagram{FromClient: true, Payload: d})
		}
		for _, d := range server {
			datagrams = append(datagrams, quic.CapturedDatagram{Payload: d})
		}
		tests = append(tests, testCase{tt.name, datagrams, []string{
			ddtls.VersionTags[ddtls.VersionDTLS13],
			ddtls.ClientVersionTags[ddtls.VersionDTLS13],
			fmt.Sprintf("%s0x%04X", ddtls.TagTLSCipherSuiteID, tls.TLS_AES_128_GCM_SHA256),
			fmt.Sprintf("%s0x%04X", ddtls.TagTLSKeyExchangeGroup, uint16(tt.group)),
		}})
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client, server, port := replayUDP(t, tt.datagrams)
			// The tags reach the connection stats on the flow's next packet, as application data does after a real
			// handshake. An epoch 1 record doesn't go to userspace.
			appData := []byte{0x17, 0xfe, 0xfd, 0, 1, 0, 0, 0, 0, 0, 1, 0, 4, 1, 2, 3, 4}
			buf := make([]byte, 2048)
			require.EventuallyWithT(t, func(ct *assert.CollectT) {
				_, err := client.Write(appData)
				require.NoError(ct, err)
				_, _, err = server.ReadFromUDP(buf)
				require.NoError(ct, err)
				tags, encrypted := udpConnectionTags(ct, tr, port)
				for _, tag := range tt.want {
					assert.Contains(ct, tags, tag)
				}
				assert.True(ct, encrypted, "DTLS flow isn't classified as TLS")
			}, 3*time.Second, 100*time.Millisecond)
		})
	}
}

// TestDTLSTLSTagsNeedTheirFlag checks that DTLS flows aren't tagged when only QUIC TLS tags are on.
func (s *TracerSuite) TestDTLSTLSTagsNeedTheirFlag() {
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

	client, server, port := replayUDP(t, quic.DTLSCapture(t, quic.DTLS12Captures[0]))
	appData := []byte{0x17, 0xfe, 0xfd, 0, 1, 0, 0, 0, 0, 0, 1, 0, 4, 1, 2, 3, 4}
	buf := make([]byte, 2048)
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		_, err := client.Write(appData)
		require.NoError(ct, err)
		_, _, err = server.ReadFromUDP(buf)
		require.NoError(ct, err)
		conns, cleanup := getConnections(ct, tr)
		defer cleanup()
		found := false
		for _, c := range conns.Conns {
			if c.Type == network.UDP && (c.DPort == port || c.SPort == port) {
				found = true
				assert.False(ct, c.ProtocolStack.Contains(protocols.TLS), "DTLS classified as TLS with its flag off")
				assert.True(ct, c.TLSTags.IsEmpty(), "DTLS got TLS tags with its flag off")
			}
		}
		assert.True(ct, found, "UDP connection not found")
	}, 3*time.Second, 100*time.Millisecond)
}

// replayUDP sends datagrams over a new loopback UDP flow, each from the side that sent it, and returns the flow's
// sockets and the server's port.
func replayUDP(t *testing.T, datagrams []quic.CapturedDatagram) (*net.UDPConn, *net.UDPConn, uint16) {
	server, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	t.Cleanup(func() { server.Close() })
	client, err := net.DialUDP("udp4", nil, server.LocalAddr().(*net.UDPAddr))
	require.NoError(t, err)
	t.Cleanup(func() { client.Close() })
	require.NoError(t, server.SetDeadline(time.Now().Add(5*time.Second)))
	require.NoError(t, client.SetDeadline(time.Now().Add(5*time.Second)))

	buf := make([]byte, 2048)
	clientAddr := client.LocalAddr().(*net.UDPAddr)
	for _, d := range datagrams {
		if d.FromClient {
			_, err := client.Write(d.Payload)
			require.NoError(t, err)
			_, _, err = server.ReadFromUDP(buf)
			require.NoError(t, err)
		} else {
			_, err := server.WriteToUDP(d.Payload, clientAddr)
			require.NoError(t, err)
			_, err = client.Read(buf)
			require.NoError(t, err)
		}
	}
	return client, server, uint16(server.LocalAddr().(*net.UDPAddr).Port)
}
