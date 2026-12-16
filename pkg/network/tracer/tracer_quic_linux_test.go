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
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/network"
	"github.com/DataDog/datadog-agent/pkg/network/config"
	netebpf "github.com/DataDog/datadog-agent/pkg/network/ebpf"
	"github.com/DataDog/datadog-agent/pkg/network/ebpf/probes"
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

// TestDTLSTLSTags checks that UDP flows replaying captured DTLS 1.2 and 1.3 handshakes get the DTLS version, cipher
// suite, and key exchange group read from their hellos, including hellos fragmented over several datagrams.
func (s *TracerSuite) TestDTLSTLSTags() {
	t := s.T()
	tr := setupUDPTLSTagsTracer(t, false, true, nil)
	for _, c := range quic.DTLSCaptures {
		t.Run(c.Name, func(t *testing.T) {
			want := c.Tags.GetDynamicTags()
			require.NotEmpty(t, want)
			f := replayUDP(t, quic.DTLSCapture(t, c.Name))
			requireTagged(t, tr, f, dtlsAppData, want)
		})
	}
}

// TestDTLSTLSTagsAfterSTUN checks that a DTLS flow is tagged when STUN, as WebRTC sends, precedes its ClientHello.
func (s *TracerSuite) TestDTLSTLSTagsAfterSTUN() {
	t := s.T()
	tr := setupUDPTLSTagsTracer(t, false, true, nil)
	c := quic.DTLSCaptures[0]
	request := slices.Concat([]byte{0x00, 0x01, 0x00, 0x00, 0x21, 0x12, 0xa4, 0x42}, make([]byte, 12))
	response := slices.Concat([]byte{0x01, 0x01, 0x00, 0x00, 0x21, 0x12, 0xa4, 0x42}, make([]byte, 12))
	datagrams := slices.Concat([]quic.CapturedDatagram{{FromClient: true, Payload: request}, {Payload: response}}, quic.DTLSCapture(t, c.Name))
	f := replayUDP(t, datagrams)
	requireTagged(t, tr, f, dtlsAppData, c.Tags.GetDynamicTags())
}

// TestDTLSTLSTagsClientOnFixedPort checks that a DTLS flow is tagged when its client sends from a fixed port to a
// server on an ephemeral one, as a WebRTC media server does when it answers as the DTLS client.
func (s *TracerSuite) TestDTLSTLSTagsClientOnFixedPort() {
	t := s.T()
	tr := setupUDPTLSTagsTracer(t, false, true, nil)
	c := quic.DTLSCaptures[0]
	f := replayUDPFrom(t, fixedPortConn(t), quic.DTLSCapture(t, c.Name))
	requireTagged(t, tr, f, dtlsAppData, c.Tags.GetDynamicTags())
}

// fixedPortConn returns a UDP socket on a loopback port below the ephemeral range.
func fixedPortConn(t *testing.T) *net.UDPConn {
	for port := 7882; port < 7982; port++ {
		c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port})
		if err == nil {
			t.Cleanup(func() { c.Close() })
			return c
		}
	}
	t.Fatal("no free UDP port in 7882-7981")
	return nil
}

// TestDTLSTLSTagsIgnoreServerFirst checks that a flow whose first datagrams are a DTLS server's flight, without a
// ClientHello, neither takes a budget entry nor gets tagged.
func (s *TracerSuite) TestDTLSTLSTagsIgnoreServerFirst() {
	t := s.T()
	tr := setupUDPTLSTagsTracer(t, false, true, nil)
	c := quic.DTLSCaptures[0]
	var serverFlight []quic.CapturedDatagram
	for _, d := range quic.DTLSCapture(t, c.Name) {
		if !d.FromClient {
			serverFlight = append(serverFlight, d)
		}
	}
	ignored := replayUDP(t, serverFlight)
	// a tagged flow replayed after it means the monitor has read past the ignored one
	requireTagged(t, tr, replayUDP(t, quic.DTLSCapture(t, c.Name)), dtlsAppData, c.Tags.GetDynamicTags())
	requireUntagged(t, tr, ignored, dtlsAppData)
	assert.False(t, hasBudgetEntry(t, tr, ignored.port), "server-first flow took a budget entry")
}

// TestDTLSTLSTagsIgnoreLookalikes checks that datagrams with a ClientHello's first bytes don't take a budget entry,
// so they can't spend the new-flow budget, unless they start a ClientHello that fits the datagram.
func (s *TracerSuite) TestDTLSTLSTagsIgnoreLookalikes() {
	t := s.T()
	tr := setupUDPTLSTagsTracer(t, false, true, nil)
	var laterFragment []byte
	clientSeen := 0
	for _, d := range quic.DTLSCapture(t, "dtls12_fragmented") {
		if d.FromClient {
			if clientSeen++; clientSeen == 2 {
				laterFragment = d.Payload
			}
		}
	}
	require.NotNil(t, laterFragment)
	laterMessage := clientHelloLookalike(67, 0, 55, 80)
	laterMessage[18] = 2 // message_seq
	tests := []struct {
		name    string
		payload []byte
		starts  bool
	}{
		{"shorter than a hello", clientHelloLookalike(1, 0, 1, 14), false},
		{"later fragment", laterFragment, false},
		{"fragment shorter than a hello", clientHelloLookalike(67, 0, 10, 80), false},
		{"record past the datagram", clientHelloLookalike(200, 0, 60, 80), false},
		{"fragment past the record", clientHelloLookalike(67, 0, 60, 80), false},
		{"message_seq no hello has", laterMessage, false},
		// the control: the kernel can't tell it from a real ClientHello
		{"fits", clientHelloLookalike(67, 0, 55, 80), true},
	}
	flows := make([]udpFlow, len(tests))
	for i, tt := range tests {
		d := quic.CapturedDatagram{FromClient: true, Payload: tt.payload}
		flows[i] = replayUDP(t, []quic.CapturedDatagram{d, d})
	}
	c := quic.DTLSCaptures[0]
	requireTagged(t, tr, replayUDP(t, quic.DTLSCapture(t, c.Name)), dtlsAppData, c.Tags.GetDynamicTags())
	for i, tt := range tests {
		assert.Equal(t, tt.starts, hasBudgetEntry(t, tr, flows[i].port), tt.name)
	}
}

// clientHelloLookalike returns size bytes starting with an epoch 0 DTLS 1.2 record of recordLen bytes holding a
// fragment of a 200-byte ClientHello, then zeros.
func clientHelloLookalike(recordLen, fragOff, fragLen, size int) []byte {
	d := []byte{0x16, 0xfe, 0xfd, 0, 0, 0, 0, 0, 0, 0, 0, byte(recordLen >> 8), byte(recordLen), 0x01, 0, 0, 200, 0, 0,
		byte(fragOff >> 16), byte(fragOff >> 8), byte(fragOff), byte(fragLen >> 16), byte(fragLen >> 8), byte(fragLen)}
	if size < len(d) {
		return d[:size]
	}
	return append(d, make([]byte, size-len(d))...)
}

// TestUDPTLSTagsRateLimit checks that a flow over its protocol's new flows per second limit takes no budget entry and
// is counted, and that a DTLS burst leaves QUIC's limit alone.
func (s *TracerSuite) TestUDPTLSTagsRateLimit() {
	t := s.T()
	// small connection maps lower the limit to 4 new flows per second, halved to 2 per protocol with both on
	tr := setupUDPTLSTagsTracer(t, true, true, func(cfg *config.Config) { cfg.MaxTrackedConnections = 256 })
	c := quic.DTLSCaptures[0]
	var flows []udpFlow
	for range 3 {
		flows = append(flows, replayUDP(t, quic.DTLSCapture(t, c.Name)))
	}
	quicFlow := replayUDP(t, quicHandshake(t))
	assert.True(t, hasBudgetEntry(t, tr, flows[0].port), "the first flow took no budget entry")
	assert.True(t, hasBudgetEntry(t, tr, flows[1].port), "the second flow took no budget entry")
	assert.False(t, hasBudgetEntry(t, tr, flows[2].port), "the third flow took a budget entry")
	requireTagged(t, tr, quicFlow, quicOneRTT, quicTags())

	m, err := tr.GetMap(probes.QUICRateLimitMap)
	require.NoError(t, err)
	rejected := func(key uint32) uint32 {
		var rl struct {
			WindowStart uint64
			NewFlows    uint32
			Rejected    uint32
		}
		require.NoError(t, m.Lookup(unsafe.Pointer(&key), unsafe.Pointer(&rl)))
		return rl.Rejected
	}
	// QUIC_RATE_LIMIT_QUIC and QUIC_RATE_LIMIT_DTLS
	assert.Zero(t, rejected(0))
	assert.GreaterOrEqual(t, rejected(1), uint32(1))
}

// TestUDPTLSTagsSkipUnreadDatagrams checks that the kernel doesn't copy a flow's datagrams that userspace wouldn't read,
// a QUIC Handshake or 0-RTT packet or a DTLS handshake record that holds no hello, and counts them instead, while the
// flow's hellos are still copied and tagged.
func (s *TracerSuite) TestUDPTLSTagsSkipUnreadDatagrams() {
	t := s.T()
	tr := setupUDPTLSTagsTracer(t, true, true, nil)

	// QUIC v1 long headers: a server's Handshake packet and a client's 0-RTT packet
	handshake := append([]byte{0xe0, 0, 0, 0, 1, 8}, make([]byte, 120)...)
	zeroRTT := append([]byte{0xd0, 0, 0, 0, 1, 8}, make([]byte, 120)...)
	q := quicHandshake(t)
	firstServer := slices.IndexFunc(q, func(d quic.CapturedDatagram) bool { return !d.FromClient })
	require.Positive(t, firstServer)
	unread := []quic.CapturedDatagram{{Payload: handshake}, {FromClient: true, Payload: zeroRTT}, {Payload: handshake}}
	quicFlow := replayUDP(t, slices.Concat(q[:firstServer], unread, q[firstServer:]))
	requireTagged(t, tr, quicFlow, quicOneRTT, quicTags())

	// an epoch 0 DTLS 1.2 record holding a Certificate fragment, message_seq 2
	certificate := []byte{0x16, 0xfe, 0xfd, 0, 0, 0, 0, 0, 0, 0, 5, 0, 16, 11, 0, 0, 4, 0, 2, 0, 0, 0, 0, 0, 4, 1, 2, 3, 4}
	c := quic.DTLSCaptures[0]
	d := quic.DTLSCapture(t, c.Name)
	require.True(t, d[0].FromClient)
	dtlsUnread := []quic.CapturedDatagram{{Payload: certificate}, {Payload: certificate}, {FromClient: true, Payload: certificate}}
	dtlsFlow := replayUDP(t, slices.Concat(d[:1], dtlsUnread, d[1:]))
	requireTagged(t, tr, dtlsFlow, dtlsAppData, c.Tags.GetDynamicTags())

	m, err := tr.GetMap(probes.QUICSkippedMap)
	require.NoError(t, err)
	skipped := func(key uint32) uint64 {
		var perCPU []uint64
		require.NoError(t, m.Lookup(unsafe.Pointer(&key), &perCPU))
		var total uint64
		for _, n := range perCPU {
			total += n
		}
		return total
	}
	// QUIC_RATE_LIMIT_QUIC and QUIC_RATE_LIMIT_DTLS. Loopback shows the socket filter each datagram at least once.
	assert.GreaterOrEqual(t, skipped(0), uint64(len(unread)))
	assert.GreaterOrEqual(t, skipped(1), uint64(len(dtlsUnread)))
}

// TestUDPTLSTagsBothOn checks that QUIC and DTLS flows are both tagged when both flags are on, so the program with
// both branches loads and runs.
func (s *TracerSuite) TestUDPTLSTagsBothOn() {
	t := s.T()
	tr := setupUDPTLSTagsTracer(t, true, true, nil)
	require.True(t, tr.config.EnableQUICTLSTags, "the tracer loaded without QUIC TLS tags")
	require.True(t, tr.config.EnableDTLSTLSTags, "the tracer loaded without DTLS TLS tags")
	quicFlow := replayUDP(t, quicHandshake(t))
	c := quic.DTLSCaptures[len(quic.DTLSCaptures)-1]
	dtlsFlow := replayUDP(t, quic.DTLSCapture(t, c.Name))
	requireTagged(t, tr, quicFlow, quicOneRTT, quicTags())
	requireTagged(t, tr, dtlsFlow, dtlsAppData, c.Tags.GetDynamicTags())
}

// hasBudgetEntry reports whether a flow to or from port has a QUIC budget entry.
func hasBudgetEntry(t *testing.T, tr *Tracer, port uint16) bool {
	budget, err := tr.GetMap(probes.QUICFlowBudgetMap)
	require.NoError(t, err)
	var key netebpf.ConnTuple
	var entry netebpf.QUICFlowBudget
	found := false
	it := budget.Iterate()
	for it.Next(unsafe.Pointer(&key), unsafe.Pointer(&entry)) {
		found = found || key.Sport == port || key.Dport == port
	}
	require.NoError(t, it.Err())
	return found
}

// TestDTLSTLSTagsNeedTheirFlag checks that DTLS flows aren't tagged when only QUIC TLS tags are on.
func (s *TracerSuite) TestDTLSTLSTagsNeedTheirFlag() {
	t := s.T()
	tr := setupUDPTLSTagsTracer(t, true, false, nil)
	ignored := replayUDP(t, quic.DTLSCapture(t, quic.DTLSCaptures[0].Name))
	// a tagged QUIC flow replayed after it means the monitor has read past the DTLS one
	requireTagged(t, tr, replayUDP(t, quicHandshake(t)), quicOneRTT, quicTags())
	requireUntagged(t, tr, ignored, dtlsAppData)
}

// TestQUICTLSTagsNeedTheirFlag checks that QUIC flows aren't tagged when only DTLS TLS tags are on.
func (s *TracerSuite) TestQUICTLSTagsNeedTheirFlag() {
	t := s.T()
	tr := setupUDPTLSTagsTracer(t, false, true, nil)
	ignored := replayUDP(t, quicHandshake(t))
	c := quic.DTLSCaptures[0]
	requireTagged(t, tr, replayUDP(t, quic.DTLSCapture(t, c.Name)), dtlsAppData, c.Tags.GetDynamicTags())
	requireUntagged(t, tr, ignored, quicOneRTT)
}

var (
	// an epoch 1 DTLS record, which doesn't go to userspace
	dtlsAppData = []byte{0x17, 0xfe, 0xfd, 0, 1, 0, 0, 0, 0, 0, 1, 0, 4, 1, 2, 3, 4}
	// a QUIC short-header datagram, which doesn't go to userspace
	quicOneRTT = append([]byte{0x40}, make([]byte, 63)...)
)

func setupUDPTLSTagsTracer(t *testing.T, quicOn, dtlsOn bool, configure func(*config.Config)) *Tracer {
	cfg := testConfig()
	cfg.EnableQUICTLSTags = quicOn
	cfg.EnableDTLSTLSTags = dtlsOn
	if configure != nil {
		configure(cfg)
	}
	if !kprobe.ClassificationSupported(cfg) || !quic.Supported(cfg) {
		t.Skip("QUIC and DTLS TLS tags not supported")
	}
	tr := setupTracer(t, cfg)
	if tr.ebpfTracer.Type() == connection.TracerTypeSK {
		t.Skip("the SK tracer doesn't load the QUIC program")
	}
	return tr
}

// quicHandshake returns a QUIC v1 handshake's Initial datagrams, the client's then the server's.
func quicHandshake(t *testing.T) []quic.CapturedDatagram {
	dcid, scid := make([]byte, 8), make([]byte, 8)
	_, _ = rand.Read(dcid)
	_, _ = rand.Read(scid)
	client, server := quic.HandshakeDatagrams(t, quic.Version1, dcid, scid, []tls.CurveID{tls.X25519}, nil)
	var out []quic.CapturedDatagram
	for _, d := range client {
		out = append(out, quic.CapturedDatagram{FromClient: true, Payload: d})
	}
	for _, d := range server {
		out = append(out, quic.CapturedDatagram{Payload: d})
	}
	return out
}

func quicTags() map[string]struct{} {
	return map[string]struct{}{
		ddtls.VersionTags[tls.VersionTLS13]:                                            {},
		ddtls.ClientVersionTags[tls.VersionTLS13]:                                      {},
		fmt.Sprintf("%s0x%04X", ddtls.TagTLSCipherSuiteID, tls.TLS_AES_128_GCM_SHA256): {},
	}
}

// udpFlow is a loopback UDP flow and its server's port.
type udpFlow struct {
	client *net.UDPConn
	server *net.UDPConn
	port   uint16
}

// nudge sends payload from the client, so the flow's connection stats pick up tags written since its last packet.
func (f udpFlow) nudge(ct *assert.CollectT, payload []byte) {
	_, err := f.client.Write(payload)
	require.NoError(ct, err)
	buf := make([]byte, 2048)
	_, _, err = f.server.ReadFromUDP(buf)
	require.NoError(ct, err)
}

func requireTagged(t *testing.T, tr *Tracer, f udpFlow, nudge []byte, want map[string]struct{}) {
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		f.nudge(ct, nudge)
		tags, encrypted := udpConnectionTags(ct, tr, f.port)
		for tag := range want {
			assert.Contains(ct, tags, tag)
		}
		assert.True(ct, encrypted, "flow isn't classified as TLS")
	}, 3*time.Second, 100*time.Millisecond)
}

func requireUntagged(t *testing.T, tr *Tracer, f udpFlow, nudge []byte) {
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		f.nudge(ct, nudge)
		conns, cleanup := getConnections(ct, tr)
		defer cleanup()
		found := false
		for _, c := range conns.Conns {
			if c.Type == network.UDP && (c.DPort == f.port || c.SPort == f.port) {
				found = true
				assert.False(ct, c.ProtocolStack.Contains(protocols.TLS), "flow classified as TLS")
				assert.True(ct, c.TLSTags.IsEmpty(), "flow got TLS tags: %v", c.TLSTags.GetDynamicTags())
			}
		}
		assert.True(ct, found, "UDP connection not found")
	}, 3*time.Second, 100*time.Millisecond)
}

// replayUDP sends datagrams over a new loopback UDP flow, each from the side that sent it.
func replayUDP(t *testing.T, datagrams []quic.CapturedDatagram) udpFlow {
	return replayUDPFrom(t, nil, datagrams)
}

// replayUDPFrom is replayUDP with the client's socket bound to the address of local, which it closes, or to an
// ephemeral port when local is nil.
func replayUDPFrom(t *testing.T, local *net.UDPConn, datagrams []quic.CapturedDatagram) udpFlow {
	server, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	t.Cleanup(func() { server.Close() })
	var laddr *net.UDPAddr
	if local != nil {
		laddr = local.LocalAddr().(*net.UDPAddr)
		require.NoError(t, local.Close())
	}
	client, err := net.DialUDP("udp4", laddr, server.LocalAddr().(*net.UDPAddr))
	require.NoError(t, err)
	t.Cleanup(func() { client.Close() })
	require.NoError(t, server.SetDeadline(time.Now().Add(10*time.Second)))
	require.NoError(t, client.SetDeadline(time.Now().Add(10*time.Second)))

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
	return udpFlow{client: client, server: server, port: uint16(server.LocalAddr().(*net.UDPAddr).Port)}
}
