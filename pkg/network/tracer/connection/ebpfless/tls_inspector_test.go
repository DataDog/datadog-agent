// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && bpf

package ebpfless

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"math/big"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/DataDog/datadog-agent/pkg/network"
	"github.com/DataDog/datadog-agent/pkg/network/config"
	"github.com/DataDog/datadog-agent/pkg/network/protocols"
	tlstags "github.com/DataDog/datadog-agent/pkg/network/protocols/tls"
)

const (
	tlsClientISN = 1000
	tlsServerISN = 5000
)

// recordingConn records what is written to it
type recordingConn struct {
	net.Conn
	mu      sync.Mutex
	written bytes.Buffer
}

func (c *recordingConn) Write(b []byte) (int, error) {
	c.mu.Lock()
	c.written.Write(b)
	c.mu.Unlock()
	return c.Conn.Write(b)
}

func (c *recordingConn) bytes() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]byte(nil), c.written.Bytes()...)
}

func testCertificate(t *testing.T) tls.Certificate {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now(), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// handshakeBytes runs a TLS handshake in memory and returns what the client and the server wrote
func handshakeBytes(t *testing.T, clientCfg, serverCfg *tls.Config) (client, server []byte) {
	// the module's godebug settings turn the ML-KEM hybrids off, but the processes the tracer observes use them
	t.Setenv("GODEBUG", "tlsmlkem=1")
	clientPipe, serverPipe := net.Pipe()
	clientConn := &recordingConn{Conn: clientPipe}
	serverConn := &recordingConn{Conn: serverPipe}
	serverCfg.Certificates = []tls.Certificate{testCertificate(t)}
	clientCfg.InsecureSkipVerify = true

	errs := make(chan error, 1)
	go func() {
		errs <- tls.Server(serverConn, serverCfg).Handshake()
		serverPipe.Close()
	}()
	require.NoError(t, tls.Client(clientConn, clientCfg).Handshake())
	clientPipe.Close()
	require.NoError(t, <-errs)
	return clientConn.bytes(), serverConn.bytes()
}

type tlsTestFlow struct {
	t    *testing.T
	tcp  *TCPProcessor
	conn *network.ConnectionStats
	// next sequence numbers of the client (outgoing) and server (incoming)
	clientSeq, serverSeq uint32
}

func newTLSTestFlow(t *testing.T, cfg *config.Config) *tlsTestFlow {
	return &tlsTestFlow{t: t, tcp: NewTCPProcessor(cfg), clientSeq: tlsClientISN, serverSeq: tlsServerISN}
}

func (f *tlsTestFlow) packet(outgoing bool, seq, ack uint32, flags uint8, payload []byte, wireLen int) {
	var pkt testCapture
	src, dst := localhost, remoteIP
	srcPort, dstPort := uint16(defaultLocalPort), uint16(defaultRemotePort)
	pkt.pktType = unix.PACKET_OUTGOING
	if !outgoing {
		src, dst = dst, src
		srcPort, dstPort = dstPort, srcPort
		pkt.pktType = unix.PACKET_HOST
	}
	ip := ipv4Packet(src, dst, uint16(minIhl*4+tcpHeaderSize+wireLen))
	tcp := tcpPacket(srcPort, dstPort, seq, ack, flags)
	tcp.Payload = payload
	pkt.ipv4, pkt.tcp = &ip, &tcp
	if f.conn == nil {
		f.conn = makeTCPStates(pkt)
	}
	_, err := f.tcp.Process(f.conn, 0, pkt.pktType, pkt.ipv4, nil, pkt.tcp)
	require.NoError(f.t, err)
}

func (f *tlsTestFlow) handshake() {
	f.packet(true, f.clientSeq, 0, SYN, nil, 0)
	f.packet(false, f.serverSeq, f.clientSeq+1, SYN|ACK, nil, 0)
	f.clientSeq++
	f.serverSeq++
	f.packet(true, f.clientSeq, f.serverSeq, ACK, nil, 0)
}

// send sends payload from the client (outgoing) or the server in one segment
func (f *tlsTestFlow) send(outgoing bool, payload []byte) {
	f.sendAt(outgoing, 0, payload)
	if outgoing {
		f.clientSeq += uint32(len(payload))
	} else {
		f.serverSeq += uint32(len(payload))
	}
}

// sendAt sends payload at offset bytes after the next sequence number, without advancing it
func (f *tlsTestFlow) sendAt(outgoing bool, offset uint32, payload []byte) {
	if outgoing {
		f.packet(true, f.clientSeq+offset, f.serverSeq, ACK, payload, len(payload))
	} else {
		f.packet(false, f.serverSeq+offset, f.clientSeq, ACK, payload, len(payload))
	}
}

func (f *tlsTestFlow) inspecting() bool {
	_, ok := f.tcp.tlsInspectors[MakeEbpflessTuple(f.conn.ConnectionTuple)]
	return ok
}

func (f *tlsTestFlow) requireTags(expected tlstags.Tags) {
	require.Equal(f.t, protocols.TLS, f.conn.ProtocolStack.Encryption)
	require.Equal(f.t, expected, f.conn.TLSTags, "got %s", f.conn.TLSTags.String())
}

func TestTLSInspectorHandshakes(t *testing.T) {
	tests := []struct {
		name      string
		clientCfg *tls.Config
		serverCfg *tls.Config
		expected  tlstags.Tags
	}{
		{
			name:      "TLS-1.2",
			clientCfg: &tls.Config{},
			serverCfg: &tls.Config{MaxVersion: tls.VersionTLS12, CipherSuites: []uint16{tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256}},
			expected: tlstags.Tags{
				ChosenVersion:   tls.VersionTLS12,
				CipherSuite:     tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256,
				OfferedVersions: tlstags.OfferedTLSVersion12 | tlstags.OfferedTLSVersion13,
			},
		},
		{
			name:      "TLS-1.3-X25519",
			clientCfg: &tls.Config{CurvePreferences: []tls.CurveID{tls.X25519}},
			serverCfg: &tls.Config{MinVersion: tls.VersionTLS13},
			expected: tlstags.Tags{
				ChosenVersion:    tls.VersionTLS13,
				CipherSuite:      tls.TLS_AES_128_GCM_SHA256,
				OfferedVersions:  tlstags.OfferedTLSVersion12 | tlstags.OfferedTLSVersion13,
				KeyExchangeGroup: uint16(tls.X25519),
			},
		},
		{
			name:      "TLS-1.3-X25519MLKEM768",
			clientCfg: &tls.Config{CurvePreferences: []tls.CurveID{tls.X25519MLKEM768}},
			serverCfg: &tls.Config{MinVersion: tls.VersionTLS13},
			expected: tlstags.Tags{
				ChosenVersion:    tls.VersionTLS13,
				CipherSuite:      tls.TLS_AES_128_GCM_SHA256,
				OfferedVersions:  tlstags.OfferedTLSVersion12 | tlstags.OfferedTLSVersion13,
				KeyExchangeGroup: uint16(tls.X25519MLKEM768),
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client, server := handshakeBytes(t, tt.clientCfg, tt.serverCfg)
			f := newTLSTestFlow(t, config.New())
			f.handshake()
			require.True(t, f.inspecting())
			f.send(true, client)
			f.send(false, server)
			if tt.expected.CipherSuite == tls.TLS_AES_128_GCM_SHA256 {
				// TLS 1.3 cipher suites aren't configurable, and the chosen one depends on the host's AES support
				require.NotZero(t, f.conn.TLSTags.CipherSuite)
				tt.expected.CipherSuite = f.conn.TLSTags.CipherSuite
			}
			f.requireTags(tt.expected)
			require.False(t, f.inspecting(), "the inspection should stop once both hellos are parsed")
		})
	}
}

func TestTLSInspectorReassemblesSegments(t *testing.T) {
	client, server := handshakeBytes(t, &tls.Config{CurvePreferences: []tls.CurveID{tls.X25519MLKEM768}}, &tls.Config{MinVersion: tls.VersionTLS13})
	f := newTLSTestFlow(t, config.New())
	f.handshake()

	// The ClientHello arrives in three segments: the last first, then the first twice, then the middle one.
	third := uint32(len(client) / 3)
	f.sendAt(true, 2*third, client[2*third:])
	f.sendAt(true, 0, client[:third])
	f.sendAt(true, 0, client[:third])
	require.Zero(t, f.conn.TLSTags.OfferedVersions)
	f.sendAt(true, third, client[third:2*third])
	f.clientSeq += uint32(len(client))
	require.Equal(t, tlstags.OfferedTLSVersion12|tlstags.OfferedTLSVersion13, f.conn.TLSTags.OfferedVersions)

	// The ServerHello arrives split in two segments.
	half := uint32(len(server) / 2)
	f.sendAt(false, 0, server[:half])
	f.sendAt(false, half, server[half:])
	require.Equal(t, tls.VersionTLS13, int(f.conn.TLSTags.ChosenVersion))
	require.Equal(t, uint16(tls.X25519MLKEM768), f.conn.TLSTags.KeyExchangeGroup)
	require.False(t, f.inspecting())
}

func TestTLSInspectorAlerts(t *testing.T) {
	client, server := handshakeBytes(t, &tls.Config{}, &tls.Config{MinVersion: tls.VersionTLS13})
	// keep only the ClientHello record: the client's ChangeCipherSpec would end the inspection of its stream
	helloLength, ok := tlstags.RecordLength(client)
	require.True(t, ok)
	client = client[:helloLength]
	alert := func(level, description byte) []byte {
		return []byte{tlstags.ContentTypeAlert, 0x03, 0x03, 0x00, 0x02, level, description}
	}
	const fatal, warning, handshakeFailure, protocolVersion = 2, 1, 40, 70

	t.Run("server-rejects-hello", func(t *testing.T) {
		f := newTLSTestFlow(t, config.New())
		f.handshake()
		f.send(true, client)
		f.send(false, alert(fatal, protocolVersion))
		f.requireTags(tlstags.Tags{OfferedVersions: tlstags.OfferedTLSVersion12 | tlstags.OfferedTLSVersion13, AlertDescription: protocolVersion})
		require.False(t, f.inspecting())
	})

	t.Run("client-alert-after-hello", func(t *testing.T) {
		f := newTLSTestFlow(t, config.New())
		f.handshake()
		f.send(true, append(append([]byte(nil), client...), alert(fatal, handshakeFailure)...))
		require.Equal(t, uint8(handshakeFailure), f.conn.TLSTags.AlertDescription)
	})

	for _, tt := range []struct {
		name  string
		alert []byte
	}{
		{"warning", alert(warning, handshakeFailure)},
		{"close-notify", alert(fatal, 0)},
		{"encrypted", append([]byte{tlstags.ContentTypeAlert, 0x03, 0x03, 0x00, 0x1a, fatal, handshakeFailure}, make([]byte, 0x1a-2)...)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newTLSTestFlow(t, config.New())
			f.handshake()
			f.send(true, client)
			f.send(false, tt.alert)
			require.Zero(t, f.conn.TLSTags.AlertDescription)
		})
	}

	t.Run("after-server-hello", func(t *testing.T) {
		f := newTLSTestFlow(t, config.New())
		f.handshake()
		f.send(true, client)
		f.send(false, server)
		f.send(true, alert(fatal, handshakeFailure))
		require.Zero(t, f.conn.TLSTags.AlertDescription)
	})

	t.Run("without-hello", func(t *testing.T) {
		f := newTLSTestFlow(t, config.New())
		f.handshake()
		f.send(false, alert(fatal, handshakeFailure))
		require.Zero(t, f.conn.TLSTags.AlertDescription)
		require.Equal(t, protocols.Unknown, f.conn.ProtocolStack.Encryption)
	})
}

func TestTLSInspectorSkips(t *testing.T) {
	client, server := handshakeBytes(t, &tls.Config{}, &tls.Config{})
	requireNoTLS := func(t *testing.T, f *tlsTestFlow) {
		require.Equal(t, protocols.Unknown, f.conn.ProtocolStack.Encryption)
		require.True(t, f.conn.TLSTags.IsEmpty(), "got %s", f.conn.TLSTags.String())
	}

	t.Run("plaintext", func(t *testing.T) {
		f := newTLSTestFlow(t, config.New())
		f.handshake()
		f.send(true, []byte("GET / HTTP/1.1\r\nHost: example.com\r\n\r\n"))
		f.send(false, []byte("HTTP/1.1 200 OK\r\n\r\n"))
		requireNoTLS(t, f)
		require.False(t, f.inspecting())
	})

	t.Run("classification-disabled", func(t *testing.T) {
		cfg := config.New()
		cfg.ProtocolClassificationEnabled = false
		f := newTLSTestFlow(t, cfg)
		f.handshake()
		f.send(true, client)
		f.send(false, server)
		requireNoTLS(t, f)
		require.Empty(t, f.tcp.tlsInspectors)
	})

	t.Run("missed-syn", func(t *testing.T) {
		f := newTLSTestFlow(t, config.New())
		f.send(true, client)
		f.send(false, server)
		requireNoTLS(t, f)
	})

	t.Run("truncated-capture", func(t *testing.T) {
		f := newTLSTestFlow(t, config.New())
		f.handshake()
		f.packet(true, f.clientSeq, f.serverSeq, ACK, client[:100], len(client))
		requireNoTLS(t, f)
	})

	t.Run("hello-past-limit", func(t *testing.T) {
		record := []byte{tlstags.ContentTypeHandshake, 0x03, 0x01, 0x30, 0x00, 0x01, 0x00, 0x2f, 0xfc}
		record = append(record, make([]byte, 0x3000-4)...)
		f := newTLSTestFlow(t, config.New())
		f.handshake()
		f.send(true, record)
		requireNoTLS(t, f)
		inspector := f.tcp.tlsInspectors[MakeEbpflessTuple(f.conn.ConnectionTuple)]
		require.NotNil(t, inspector)
		require.True(t, inspector.outgoing.done)
		require.Zero(t, inspector.outgoing.prefix.Stored(), "a finished stream should release its bytes")
	})
}

func TestTLSInspectorReleasedOnClose(t *testing.T) {
	f := newTLSTestFlow(t, config.New())
	f.handshake()
	require.True(t, f.inspecting())
	f.packet(false, f.serverSeq, f.clientSeq, RST|ACK, nil, 0)
	require.Empty(t, f.tcp.tlsInspectors)
}
