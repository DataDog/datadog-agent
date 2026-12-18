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
	"fmt"
	"math/big"
	"net"
	"strings"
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
	localPort            uint16
	// nowNs is the timestamp of the packets
	nowNs uint64
	// stored is whether the processor asked to store conn. Until then, each packet gets a fresh conn, as the
	// tracer discards the ConnectionStats of a connection it doesn't store.
	stored bool
}

func newTLSTestFlow(t *testing.T, cfg *config.Config) *tlsTestFlow {
	return &tlsTestFlow{t: t, tcp: NewTCPProcessor(cfg), clientSeq: tlsClientISN, serverSeq: tlsServerISN, localPort: defaultLocalPort}
}

// otherFlow returns a flow of another connection, from another local port, tracked by the same processor
func (f *tlsTestFlow) otherFlow(localPort uint16) *tlsTestFlow {
	return &tlsTestFlow{t: f.t, tcp: f.tcp, clientSeq: tlsClientISN, serverSeq: tlsServerISN, localPort: localPort, nowNs: f.nowNs}
}

func (f *tlsTestFlow) packet(outgoing bool, seq, ack uint32, flags uint8, payload []byte, wireLen int) ProcessResult {
	var pkt testCapture
	src, dst := localhost, remoteIP
	srcPort, dstPort := f.localPort, uint16(defaultRemotePort)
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
	} else if !f.stored {
		fresh := &network.ConnectionStats{ConnectionTuple: f.conn.ConnectionTuple}
		fresh.Direction = f.conn.Direction
		f.conn = fresh
	}
	result, err := f.tcp.Process(f.conn, f.nowNs, pkt.pktType, pkt.ipv4, nil, pkt.tcp)
	require.NoError(f.t, err)
	if result == ProcessResultStoreConn {
		f.stored = true
	}
	return result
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

// defaultPQGroups stands for the post-quantum groups crypto/tls offers by default, which depend on the Go version and
// include X25519MLKEM768
const defaultPQGroups = 0xFF

// expectedPQGroups returns the offered post-quantum groups to expect: expected, or for defaultPQGroups the groups
// reported, once it checks they include X25519MLKEM768
func expectedPQGroups(t *testing.T, expected, reported uint8) uint8 {
	if expected != defaultPQGroups {
		return expected
	}
	require.NotZero(t, reported&tlstags.OfferedPQGroupX25519MLKEM768, "got offered groups %#x", reported)
	return reported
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
				OfferedPQGroups: defaultPQGroups,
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
				OfferedPQGroups:  tlstags.OfferedPQGroupX25519MLKEM768,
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
			tt.expected.OfferedPQGroups = expectedPQGroups(t, tt.expected.OfferedPQGroups, f.conn.TLSTags.OfferedPQGroups)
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
		f.requireTags(tlstags.Tags{OfferedVersions: tlstags.OfferedTLSVersion12 | tlstags.OfferedTLSVersion13, OfferedPQGroups: expectedPQGroups(t, defaultPQGroups, f.conn.TLSTags.OfferedPQGroups), AlertDescription: protocolVersion})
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

	serverHelloLength, ok := tlstags.RecordLength(server)
	require.True(t, ok)

	t.Run("after-server-hello", func(t *testing.T) {
		f := newTLSTestFlow(t, config.New())
		f.handshake()
		f.send(true, client)
		// the ServerHello record followed by an alert, in one segment
		f.send(false, append(append([]byte(nil), server[:serverHelloLength]...), alert(fatal, handshakeFailure)...))
		require.NotZero(t, f.conn.TLSTags.ChosenVersion)
		require.Zero(t, f.conn.TLSTags.AlertDescription)
	})

	t.Run("first-alert-wins", func(t *testing.T) {
		f := newTLSTestFlow(t, config.New())
		f.handshake()
		f.send(true, client)
		f.send(false, append(alert(fatal, protocolVersion), alert(fatal, handshakeFailure)...))
		require.Equal(t, uint8(protocolVersion), f.conn.TLSTags.AlertDescription)
	})

	t.Run("without-hello", func(t *testing.T) {
		f := newTLSTestFlow(t, config.New())
		f.handshake()
		f.send(false, alert(fatal, handshakeFailure))
		require.Zero(t, f.conn.TLSTags.AlertDescription)
		require.Equal(t, protocols.Unknown, f.conn.ProtocolStack.Encryption)
		st, ok := f.tcp.getConn(MakeEbpflessTuple(f.conn.ConnectionTuple))
		require.True(t, ok)
		require.Zero(t, st.tls.tags.AlertDescription, "an alert without a hello isn't a TLS rejection")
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
		for range tlsPlaintextSegments / 2 {
			f.send(true, []byte("PING\r\n"))
			f.send(false, []byte("+PONG\r\n"))
		}
		require.True(t, f.inspecting(), "TLS can follow a few plaintext segments")
		f.send(true, []byte("PING\r\n"))
		requireNoTLS(t, f)
		require.False(t, f.inspecting(), "the inspection should stop once the plaintext budget is spent")
	})

	for _, request := range []string{"GET / HTTP/1.1\r\nHost: example.com\r\n\r\n", "POST /x HTTP/1.1\r\n\r\n", "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n"} {
		t.Run("plaintext-http-"+strings.Fields(request)[0], func(t *testing.T) {
			f := newTLSTestFlow(t, config.New())
			f.handshake()
			f.send(true, []byte(request))
			requireNoTLS(t, f)
			require.False(t, f.inspecting(), "TLS never follows an HTTP request")
		})
	}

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
		require.False(t, f.inspecting(), "a stream with a gap can't be parsed")
	})

	t.Run("syn-ack-without-syn", func(t *testing.T) {
		f := newTLSTestFlow(t, config.New())
		f.packet(false, f.serverSeq, f.clientSeq+1, SYN|ACK, nil, 0)
		require.Empty(t, f.tcp.tlsInspectors)
	})

	// a ClientHello of 6KB, past the 4KB kept of each direction, that arrives in segments of 1KB
	t.Run("hello-past-limit", func(t *testing.T) {
		const helloLength = 6 * 1024
		record := []byte{tlstags.ContentTypeHandshake, 0x03, 0x01, byte(helloLength >> 8), byte(helloLength & 0xff),
			0x01, 0x00, byte((helloLength - 4) >> 8), byte((helloLength - 4) & 0xff)}
		record = append(record, make([]byte, helloLength-4)...)
		f := newTLSTestFlow(t, config.New())
		f.handshake()
		for offset := 0; offset < len(record); offset += 1024 {
			f.send(true, record[offset:min(offset+1024, len(record))])
			if !f.inspecting() {
				require.GreaterOrEqual(t, offset+1024, tlsPrefixLimit, "the inspection stopped before the limit")
				break
			}
		}
		requireNoTLS(t, f)
		require.False(t, f.inspecting(), "a direction that can't hold its hello should end the inspection")
	})
}

func TestTLSInspectorReleased(t *testing.T) {
	t.Run("close", func(t *testing.T) {
		f := newTLSTestFlow(t, config.New())
		f.handshake()
		require.True(t, f.inspecting())
		f.packet(false, f.serverSeq, f.clientSeq, RST|ACK, nil, 0)
		require.Empty(t, f.tcp.tlsInspectors)
	})

	t.Run("remove", func(t *testing.T) {
		f := newTLSTestFlow(t, config.New())
		f.handshake()
		require.True(t, f.inspecting())
		f.tcp.RemoveConn(MakeEbpflessTuple(f.conn.ConnectionTuple))
		require.Empty(t, f.tcp.tlsInspectors)
	})

	t.Run("pending-expired", func(t *testing.T) {
		f := newTLSTestFlow(t, config.New())
		f.packet(true, f.clientSeq, 0, SYN, nil, 0)
		require.True(t, f.inspecting())
		require.Less(t, pendingConnTimeoutNs, tlsInspectionTimeoutNs)
		f.tcp.CleanupExpiredPendingConns(pendingConnTimeoutNs)
		require.Empty(t, f.tcp.pendingConns)
		require.Empty(t, f.tcp.tlsInspectors)
	})
}

// TestTLSInspectorTagsKeptOnClose checks that the packet closing a TLS connection reports it with its tags.
func TestTLSInspectorTagsKeptOnClose(t *testing.T) {
	client, server := handshakeBytes(t, &tls.Config{}, &tls.Config{})
	tlsFlow := func(t *testing.T) *tlsTestFlow {
		f := newTLSTestFlow(t, config.New())
		f.handshake()
		f.send(true, client)
		f.send(false, server)
		require.Equal(t, protocols.TLS, f.conn.ProtocolStack.Encryption)
		return f
	}
	requireClosedWithTags := func(t *testing.T, f *tlsTestFlow, result ProcessResult) {
		require.Equal(t, ProcessResultCloseConn, result)
		require.Equal(t, protocols.TLS, f.conn.ProtocolStack.Encryption)
		require.NotZero(t, f.conn.TLSTags.ChosenVersion)
		require.NotZero(t, f.conn.TLSTags.OfferedVersions)
	}

	t.Run("fin", func(t *testing.T) {
		f := tlsFlow(t)
		f.packet(true, f.clientSeq, f.serverSeq, FIN|ACK, nil, 0)
		f.clientSeq++
		f.packet(false, f.serverSeq, f.clientSeq, FIN|ACK, nil, 0)
		f.serverSeq++
		requireClosedWithTags(t, f, f.packet(true, f.clientSeq, f.serverSeq, ACK, nil, 0))
	})

	t.Run("rst", func(t *testing.T) {
		f := tlsFlow(t)
		requireClosedWithTags(t, f, f.packet(false, f.serverSeq, f.clientSeq, RST|ACK, nil, 0))
	})
}

// TestTLSInspectorReusedTupleWithoutTLS starts a plaintext connection on the tuple of a TLS one the tracer still
// tracks, as after a missed FIN or RST: the TLS tags go away.
func TestTLSInspectorReusedTupleWithoutTLS(t *testing.T) {
	client, server := handshakeBytes(t, &tls.Config{}, &tls.Config{})
	f := newTLSTestFlow(t, config.New())
	f.handshake()
	f.send(true, client)
	f.send(false, server)
	require.Equal(t, protocols.TLS, f.conn.ProtocolStack.Encryption)

	f.clientSeq, f.serverSeq = tlsClientISN+100000, tlsServerISN+100000
	f.handshake()
	require.Equal(t, protocols.Unknown, f.conn.ProtocolStack.Encryption)
	require.True(t, f.conn.TLSTags.IsEmpty(), "got %s", f.conn.TLSTags.String())
	f.send(true, []byte("GET / HTTP/1.1\r\n\r\n"))
	require.Equal(t, protocols.Unknown, f.conn.ProtocolStack.Encryption)
}

// TestTLSInspectorRetransmittedSYNAfterHandshake resends the SYN after both hellos, once the inspection has ended:
// the connection keeps its tags.
func TestTLSInspectorRetransmittedSYNAfterHandshake(t *testing.T) {
	client, server := handshakeBytes(t, &tls.Config{}, &tls.Config{MinVersion: tls.VersionTLS13})
	f := newTLSTestFlow(t, config.New())
	f.handshake()
	f.send(true, client)
	f.send(false, server)
	require.False(t, f.inspecting())
	tags := f.conn.TLSTags
	require.NotZero(t, tags.ChosenVersion)

	f.packet(true, tlsClientISN, 0, SYN, nil, 0)
	require.False(t, f.inspecting())
	f.requireTags(tags)
	f.send(true, []byte{tlstags.ContentTypeApplicationData, 3, 3, 0, 1, 0})
	f.requireTags(tags)
}

// TestTLSInspectorPreambleThenRetransmittedSYN resends the SYN after a plaintext preamble moved the stream's start:
// the inspection goes on.
func TestTLSInspectorPreambleThenRetransmittedSYN(t *testing.T) {
	client, server := handshakeBytes(t, &tls.Config{}, &tls.Config{MinVersion: tls.VersionTLS13})
	f := newTLSTestFlow(t, config.New())
	f.handshake()
	f.send(true, []byte{0, 0, 0, 8, 0x04, 0xd2, 0x16, 0x2f}) // PostgreSQL SSLRequest
	f.send(false, []byte("S"))
	f.packet(true, tlsClientISN, 0, SYN, nil, 0)
	require.True(t, f.inspecting())
	f.send(true, client)
	f.send(false, server)
	require.Equal(t, tls.VersionTLS13, int(f.conn.TLSTags.ChosenVersion))
}

// TestTLSInspectorHelloBeforePreamble delivers the ClientHello before the plaintext preamble it follows: the preamble
// moves the stream's start onto the stored hello, which is parsed then, with no further client segment.
func TestTLSInspectorHelloBeforePreamble(t *testing.T) {
	client, _ := handshakeBytes(t, &tls.Config{}, &tls.Config{})
	helloLength, ok := tlstags.RecordLength(client)
	require.True(t, ok)
	hello := client[:helloLength]
	sslRequest := []byte{0, 0, 0, 8, 0x04, 0xd2, 0x16, 0x2f}
	f := newTLSTestFlow(t, config.New())
	f.handshake()
	f.sendAt(true, uint32(len(sslRequest)), hello)
	f.send(true, sslRequest)
	f.clientSeq += uint32(len(hello))
	f.send(false, []byte("S"))
	const protocolVersion = 70
	f.send(false, []byte{tlstags.ContentTypeAlert, 0x03, 0x03, 0x00, 0x02, 2, protocolVersion})
	f.requireTags(tlstags.Tags{
		OfferedVersions:  tlstags.OfferedTLSVersion12 | tlstags.OfferedTLSVersion13,
		OfferedPQGroups:  expectedPQGroups(t, defaultPQGroups, f.conn.TLSTags.OfferedPQGroups),
		AlertDescription: protocolVersion,
	})
	require.False(t, f.inspecting())
}

// TestTLSInspectorStoredHelloAfterPreambleKeepsTimeout follows a MySQL connection whose ClientHello arrives before the
// client's SSLRequest, and whose ServerHello comes after the plaintext timeout: the parsed hello ends the plaintext
// timeout, so the ServerHello's tags land.
func TestTLSInspectorStoredHelloAfterPreambleKeepsTimeout(t *testing.T) {
	client, server := handshakeBytes(t, &tls.Config{}, &tls.Config{MinVersion: tls.VersionTLS13})
	helloLength, ok := tlstags.RecordLength(client)
	require.True(t, ok)
	greeting := append([]byte{0x4a, 0, 0, 0, 0x0a}, "8.0.36\x00"...)
	sslRequest := []byte{0x20, 0, 0, 1, 0x05, 0xae, 0xff, 0x01}
	f := newTLSTestFlow(t, config.New())
	f.handshake()
	f.send(false, greeting)
	f.sendAt(true, uint32(len(sslRequest)), client[:helloLength])
	f.send(true, sslRequest)
	f.clientSeq += uint32(helloLength)
	require.Equal(t, tlstags.OfferedTLSVersion12|tlstags.OfferedTLSVersion13, f.conn.TLSTags.OfferedVersions)
	f.tcp.CleanupExpiredPendingConns(f.nowNs + tlsPlaintextTimeoutNs)
	require.True(t, f.inspecting(), "a stream whose ClientHello was parsed isn't plaintext-only")
	f.nowNs += tlsPlaintextTimeoutNs + 1
	f.send(false, server)
	require.Equal(t, tls.VersionTLS13, int(f.conn.TLSTags.ChosenVersion))
	require.NotZero(t, f.conn.TLSTags.CipherSuite)
}

// TestTLSInspectorRetransmissionStraddlingStart sends a segment that repeats the end of a plaintext preamble and
// carries the ClientHello after it: the repeated bytes are trimmed.
func TestTLSInspectorRetransmissionStraddlingStart(t *testing.T) {
	client, _ := handshakeBytes(t, &tls.Config{}, &tls.Config{})
	sslRequest := []byte{0, 0, 0, 8, 0x04, 0xd2, 0x16, 0x2f}
	f := newTLSTestFlow(t, config.New())
	f.handshake()
	f.send(true, sslRequest)
	f.send(false, []byte("S"))
	const repeated = 3
	payload := append(append([]byte(nil), sslRequest[len(sslRequest)-repeated:]...), client...)
	f.packet(true, f.clientSeq-repeated, f.serverSeq, ACK, payload, len(payload))
	f.clientSeq += uint32(len(client))
	require.Equal(t, protocols.TLS, f.conn.ProtocolStack.Encryption)
	require.Equal(t, tlstags.OfferedTLSVersion12|tlstags.OfferedTLSVersion13, f.conn.TLSTags.OfferedVersions)
}

// TestTLSInspectorReorderedPreamble delivers the two segments of a plaintext preamble out of order: the second one,
// stored early, is skipped as plaintext once the first one arrives.
func TestTLSInspectorReorderedPreamble(t *testing.T) {
	client, server := handshakeBytes(t, &tls.Config{}, &tls.Config{MinVersion: tls.VersionTLS13})
	preamble := [][]byte{[]byte("CONNECT example.com:443 HTTP/1.1\r\n"), []byte("Host: example.com:443\r\n\r\n")}
	f := newTLSTestFlow(t, config.New())
	f.handshake()
	f.sendAt(true, uint32(len(preamble[0])), preamble[1])
	f.send(true, preamble[0])
	f.clientSeq += uint32(len(preamble[1]))
	require.True(t, f.inspecting())
	f.send(false, []byte("HTTP/1.1 200 Connection established\r\n\r\n"))
	f.send(true, client)
	f.send(false, server)
	require.Equal(t, tls.VersionTLS13, int(f.conn.TLSTags.ChosenVersion))
	require.Equal(t, tlstags.OfferedTLSVersion12|tlstags.OfferedTLSVersion13, f.conn.TLSTags.OfferedVersions)
}

// TestTLSInspectorReorderedPreambleThreeSegments delivers a three-segment preamble as P2, P1, P3, then the hello: P3
// isn't stored, so the stored P2 must not leave a gap before the hello.
func TestTLSInspectorReorderedPreambleThreeSegments(t *testing.T) {
	client, server := handshakeBytes(t, &tls.Config{}, &tls.Config{MinVersion: tls.VersionTLS13})
	preamble := [][]byte{
		[]byte("CONNECT example.com:443 HTTP/1.1\r\n"),
		[]byte("Host: example.com:443\r\n"),
		[]byte("User-Agent: test\r\n\r\n"),
	}
	f := newTLSTestFlow(t, config.New())
	f.handshake()
	f.sendAt(true, uint32(len(preamble[0])), preamble[1])
	f.send(true, preamble[0])
	f.clientSeq += uint32(len(preamble[1]))
	f.send(true, preamble[2])
	f.send(false, []byte("HTTP/1.1 200 Connection established\r\n\r\n"))
	f.send(true, client)
	f.send(false, server)
	require.Equal(t, tls.VersionTLS13, int(f.conn.TLSTags.ChosenVersion))
	require.Equal(t, tlstags.OfferedTLSVersion12|tlstags.OfferedTLSVersion13, f.conn.TLSTags.OfferedVersions)
	require.False(t, f.inspecting())
}

// TestTLSInspectorRetransmittedPreamble retransmits the first segment of a two-segment preamble, which lies wholly
// before the stream's start: it is ignored.
func TestTLSInspectorRetransmittedPreamble(t *testing.T) {
	client, _ := handshakeBytes(t, &tls.Config{}, &tls.Config{})
	sslRequest := []byte{0, 0, 0, 8, 0x04, 0xd2, 0x16, 0x2f}
	f := newTLSTestFlow(t, config.New())
	f.handshake()
	f.send(true, sslRequest[:4])
	f.send(true, sslRequest[4:])
	inspector := f.tcp.tlsInspectors[MakeEbpflessTuple(f.conn.ConnectionTuple)]
	require.NotNil(t, inspector)
	require.Equal(t, 2, inspector.plaintext)
	f.packet(true, f.clientSeq-uint32(len(sslRequest)), f.serverSeq, ACK, sslRequest[:4], 4)
	require.Equal(t, 2, inspector.plaintext)
	f.send(true, client)
	require.Equal(t, tlstags.OfferedTLSVersion12|tlstags.OfferedTLSVersion13, f.conn.TLSTags.OfferedVersions)
}

// TestTLSInspectorSegmentLimit sends more distinct segments ahead of the stream's start than the prefix keeps: the
// stream can't be reassembled, so the inspection ends.
func TestTLSInspectorSegmentLimit(t *testing.T) {
	f := newTLSTestFlow(t, config.New())
	f.handshake()
	for i := range prefixSegmentLimit + 1 {
		// one byte every other byte, so no two segments join
		f.sendAt(true, uint32(1+2*i), []byte{tlstags.ContentTypeHandshake})
	}
	require.False(t, f.inspecting())
}

// TestTLSInspectorEstablishedMapFull establishes a connection when the established connections map is full: its
// inspection is dropped with it.
func TestTLSInspectorEstablishedMapFull(t *testing.T) {
	cfg := config.New()
	cfg.MaxTrackedConnections = 1
	f := newTLSTestFlow(t, cfg)
	f.handshake()
	require.True(t, f.inspecting())
	other := f.otherFlow(defaultLocalPort + 1)
	other.handshake()
	require.False(t, other.stored)
	require.False(t, other.inspecting())
	require.True(t, f.inspecting())
}

// TestTLSInspectorReusedTupleLiveInspector starts a TLS connection on the tuple of a short plaintext one whose close
// was missed while its inspection was still live: the new connection is inspected from its own SYN.
func TestTLSInspectorReusedTupleLiveInspector(t *testing.T) {
	client, server := handshakeBytes(t, &tls.Config{CurvePreferences: []tls.CurveID{tls.X25519}}, &tls.Config{MinVersion: tls.VersionTLS13})
	f := newTLSTestFlow(t, config.New())
	f.handshake()
	f.send(true, []byte("PING\r\n"))
	f.send(false, []byte("+PONG\r\n"))
	require.True(t, f.inspecting())

	f.clientSeq, f.serverSeq = tlsClientISN+100000, tlsServerISN+100000
	f.handshake()
	f.send(true, client)
	f.send(false, server)
	f.requireTags(tlstags.Tags{
		ChosenVersion:    tls.VersionTLS13,
		CipherSuite:      f.conn.TLSTags.CipherSuite,
		OfferedVersions:  tlstags.OfferedTLSVersion12 | tlstags.OfferedTLSVersion13,
		KeyExchangeGroup: uint16(tls.X25519),
	})
	require.NotZero(t, f.conn.TLSTags.CipherSuite)
	require.False(t, f.inspecting())
}

// TestTLSInspectorRetransmittedSYN keeps the inspection when the SYN is retransmitted.
func TestTLSInspectorRetransmittedSYN(t *testing.T) {
	client, server := handshakeBytes(t, &tls.Config{}, &tls.Config{MinVersion: tls.VersionTLS13})
	f := newTLSTestFlow(t, config.New())
	f.packet(true, f.clientSeq, 0, SYN, nil, 0)
	f.packet(false, f.serverSeq, f.clientSeq+1, SYN|ACK, nil, 0)
	f.packet(true, f.clientSeq, 0, SYN, nil, 0)
	f.clientSeq++
	f.serverSeq++
	f.packet(true, f.clientSeq, f.serverSeq, ACK, nil, 0)
	f.send(true, client)
	f.send(false, server)
	require.Equal(t, tls.VersionTLS13, int(f.conn.TLSTags.ChosenVersion))
}

func TestTLSInspectorDisabled(t *testing.T) {
	client, server := handshakeBytes(t, &tls.Config{}, &tls.Config{})
	f := newTLSTestFlow(t, config.New())
	f.tcp.DisableTLSInspection()
	dropped := tlsTelemetry.droppedInspections.WithValues().Get()
	f.handshake()
	require.False(t, f.inspecting())
	require.Equal(t, dropped, tlsTelemetry.droppedInspections.WithValues().Get(), "a disabled inspection isn't a dropped one")
	f.send(true, client)
	f.send(false, server)
	require.Equal(t, protocols.Unknown, f.conn.ProtocolStack.Encryption)
	require.True(t, f.conn.TLSTags.IsEmpty(), "got %s", f.conn.TLSTags.String())
}

func TestTLSInspectorPlaintextPreamble(t *testing.T) {
	client, server := handshakeBytes(t, &tls.Config{}, &tls.Config{MinVersion: tls.VersionTLS13})
	for _, tt := range []struct {
		name     string
		preamble [][]byte
		// fromClient tells which side sends each preamble segment
		fromClient []bool
	}{
		{
			name:       "HTTP-CONNECT",
			preamble:   [][]byte{[]byte("CONNECT example.com:443 HTTP/1.1\r\n\r\n"), []byte("HTTP/1.1 200 Connection established\r\n\r\n")},
			fromClient: []bool{true, false},
		},
		{
			name:       "PostgreSQL-SSLRequest",
			preamble:   [][]byte{{0, 0, 0, 8, 0x04, 0xd2, 0x16, 0x2f}, []byte("S")},
			fromClient: []bool{true, false},
		},
		{
			name:       "MySQL",
			preamble:   [][]byte{append([]byte{0x4a, 0, 0, 0, 0x0a}, "8.0.36\x00"...), {0x20, 0, 0, 1, 0x05, 0xae, 0xff, 0x01}},
			fromClient: []bool{false, true},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newTLSTestFlow(t, config.New())
			f.handshake()
			for i, segment := range tt.preamble {
				f.send(tt.fromClient[i], segment)
			}
			f.send(true, client)
			f.send(false, server)
			require.Equal(t, protocols.TLS, f.conn.ProtocolStack.Encryption)
			require.Equal(t, tls.VersionTLS13, int(f.conn.TLSTags.ChosenVersion))
			require.Equal(t, tlstags.OfferedTLSVersion12|tlstags.OfferedTLSVersion13, f.conn.TLSTags.OfferedVersions)
			require.False(t, f.inspecting())
		})
	}
}

// TestTLSInspectorSplitHello splits the ClientHello's record header, as clients evading DPI do.
func TestTLSInspectorSplitHello(t *testing.T) {
	client, server := handshakeBytes(t, &tls.Config{}, &tls.Config{MinVersion: tls.VersionTLS13})
	for _, at := range []int{1, 2, 3} {
		t.Run(fmt.Sprintf("at-byte-%d", at), func(t *testing.T) {
			f := newTLSTestFlow(t, config.New())
			f.handshake()
			f.send(true, client[:at])
			require.True(t, f.inspecting())
			f.send(true, client[at:])
			require.Equal(t, tlstags.OfferedTLSVersion12|tlstags.OfferedTLSVersion13, f.conn.TLSTags.OfferedVersions)
			f.send(false, server)
			require.Equal(t, tls.VersionTLS13, int(f.conn.TLSTags.ChosenVersion))
			require.False(t, f.inspecting())
		})
	}

	t.Run("one-byte-not-tls", func(t *testing.T) {
		f := newTLSTestFlow(t, config.New())
		f.handshake()
		f.send(true, []byte{tlstags.ContentTypeHandshake})
		f.send(true, []byte("GET / HTTP/1.1\r\n\r\n"))
		require.Equal(t, protocols.Unknown, f.conn.ProtocolStack.Encryption)
		require.False(t, f.inspecting())
	})
}

// TestTLSInspectorReusedTuple starts a second connection on the tuple of one the tracer still tracks: its tags replace
// the first one's.
func TestTLSInspectorReusedTuple(t *testing.T) {
	client12, server12 := handshakeBytes(t, &tls.Config{}, &tls.Config{MaxVersion: tls.VersionTLS12, CipherSuites: []uint16{tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256}})
	client13, server13 := handshakeBytes(t, &tls.Config{CurvePreferences: []tls.CurveID{tls.X25519}}, &tls.Config{MinVersion: tls.VersionTLS13})
	f := newTLSTestFlow(t, config.New())
	f.handshake()
	f.send(true, client12)
	f.send(false, server12)
	require.Equal(t, tls.VersionTLS12, int(f.conn.TLSTags.ChosenVersion))

	f.clientSeq, f.serverSeq = tlsClientISN+100000, tlsServerISN+100000
	f.handshake()
	require.True(t, f.inspecting())
	f.send(true, client13)
	f.send(false, server13)
	require.Equal(t, tls.VersionTLS13, int(f.conn.TLSTags.ChosenVersion))
	require.Equal(t, uint16(tls.X25519), f.conn.TLSTags.KeyExchangeGroup)
	require.NotEqual(t, uint16(tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256), f.conn.TLSTags.CipherSuite)
}

// TestTLSInspectorFastOpen sends the ClientHello as the payload of the SYN (TCP Fast Open), before the connection is
// established and stored by the tracer.
func TestTLSInspectorFastOpen(t *testing.T) {
	client, server := handshakeBytes(t, &tls.Config{}, &tls.Config{MinVersion: tls.VersionTLS13})
	helloLength, ok := tlstags.RecordLength(client)
	require.True(t, ok)
	offered := tlstags.OfferedTLSVersion12 | tlstags.OfferedTLSVersion13
	handshake := func(f *tlsTestFlow) {
		f.packet(true, f.clientSeq, 0, SYN, client[:helloLength], helloLength)
		f.clientSeq += 1 + uint32(helloLength)
		f.packet(false, f.serverSeq, f.clientSeq, SYN|ACK, nil, 0)
		f.serverSeq++
		f.packet(true, f.clientSeq, f.serverSeq, ACK, nil, 0)
		require.True(t, f.stored)
	}

	t.Run("server-hello", func(t *testing.T) {
		f := newTLSTestFlow(t, config.New())
		handshake(f)
		require.Equal(t, protocols.TLS, f.conn.ProtocolStack.Encryption)
		require.Equal(t, offered, f.conn.TLSTags.OfferedVersions)
		f.send(false, server)
		require.Equal(t, tls.VersionTLS13, int(f.conn.TLSTags.ChosenVersion))
		require.Equal(t, offered, f.conn.TLSTags.OfferedVersions)
		require.False(t, f.inspecting())
	})

	t.Run("server-rejects-hello", func(t *testing.T) {
		const protocolVersion = 70
		f := newTLSTestFlow(t, config.New())
		handshake(f)
		f.send(false, []byte{tlstags.ContentTypeAlert, 0x03, 0x03, 0x00, 0x02, 2, protocolVersion})
		f.requireTags(tlstags.Tags{OfferedVersions: offered, OfferedPQGroups: expectedPQGroups(t, defaultPQGroups, f.conn.TLSTags.OfferedPQGroups), AlertDescription: protocolVersion})
		require.False(t, f.inspecting())
	})
}

// TestTLSInspectorInbound follows a connection accepted by a local server: the SYN is incoming, and the ServerHello
// outgoing.
func TestTLSInspectorInbound(t *testing.T) {
	client, server := handshakeBytes(t, &tls.Config{}, &tls.Config{MinVersion: tls.VersionTLS13})
	f := newTLSTestFlow(t, config.New())
	remoteSeq, localSeq := uint32(tlsClientISN), uint32(tlsServerISN)
	f.packet(false, remoteSeq, 0, SYN, nil, 0)
	require.True(t, f.inspecting())
	f.packet(true, localSeq, remoteSeq+1, SYN|ACK, nil, 0)
	remoteSeq++
	localSeq++
	f.packet(false, remoteSeq, localSeq, ACK, nil, 0)
	require.Equal(t, network.INCOMING, f.conn.Direction)

	f.packet(false, remoteSeq, localSeq, ACK, client, len(client))
	remoteSeq += uint32(len(client))
	require.Equal(t, tlstags.OfferedTLSVersion12|tlstags.OfferedTLSVersion13, f.conn.TLSTags.OfferedVersions)
	f.packet(true, localSeq, remoteSeq, ACK, server, len(server))
	require.Equal(t, tls.VersionTLS13, int(f.conn.TLSTags.ChosenVersion))
	require.NotZero(t, f.conn.TLSTags.CipherSuite)
	require.False(t, f.inspecting())
}

func TestTLSInspectorLimits(t *testing.T) {
	t.Run("max-inspections", func(t *testing.T) {
		f := newTLSTestFlow(t, config.New())
		f.tcp.maxTLSInspections = 2
		flows := []*tlsTestFlow{f, f.otherFlow(defaultLocalPort + 1), f.otherFlow(defaultLocalPort + 2)}
		for _, flow := range flows {
			flow.handshake()
		}
		require.Len(t, f.tcp.tlsInspectors, 2)
		require.False(t, flows[2].inspecting(), "the connection past the limit should not be inspected")
	})

	t.Run("max-inspections-retried-on-syn-retransmit", func(t *testing.T) {
		client, server := handshakeBytes(t, &tls.Config{}, &tls.Config{MinVersion: tls.VersionTLS13})
		f := newTLSTestFlow(t, config.New())
		f.tcp.maxTLSInspections = 1
		f.handshake()
		other := f.otherFlow(defaultLocalPort + 1)
		other.packet(true, other.clientSeq, 0, SYN, nil, 0)
		require.False(t, other.inspecting(), "the map is full")
		// f's handshake ends its inspection, which frees the slot
		f.send(true, client)
		f.send(false, server)
		require.False(t, f.inspecting())
		other.handshake()
		require.True(t, other.inspecting(), "the retransmitted SYN should start the inspection")
		other.send(true, client)
		other.send(false, server)
		require.Equal(t, tls.VersionTLS13, int(other.conn.TLSTags.ChosenVersion))
	})

	t.Run("max-inspections-sweeps-expired", func(t *testing.T) {
		f := newTLSTestFlow(t, config.New())
		f.tcp.maxTLSInspections = 1
		f.handshake()
		other := f.otherFlow(defaultLocalPort + 1)
		other.nowNs = tlsInspectionTimeoutNs
		other.handshake()
		require.False(t, f.inspecting())
		require.True(t, other.inspecting())
	})

	t.Run("plaintext-expires-sooner", func(t *testing.T) {
		f := newTLSTestFlow(t, config.New())
		f.handshake()
		f.send(true, []byte("PING\r\n"))
		idle := f.otherFlow(defaultLocalPort + 1)
		idle.handshake()
		f.tcp.CleanupExpiredPendingConns(tlsPlaintextTimeoutNs - 1)
		require.True(t, f.inspecting())
		f.tcp.CleanupExpiredPendingConns(tlsPlaintextTimeoutNs)
		require.False(t, f.inspecting(), "a plaintext connection should give its slot back early")
		require.True(t, idle.inspecting(), "a connection that sent nothing yet keeps the full timeout")
	})

	t.Run("plaintext-timeout-from-last-segment", func(t *testing.T) {
		client, server := handshakeBytes(t, &tls.Config{}, &tls.Config{})
		f := newTLSTestFlow(t, config.New())
		f.handshake()
		// an HTTP CONNECT whose proxy answers after the plaintext timeout
		f.send(true, []byte("CONNECT example.com:443 HTTP/1.1\r\n\r\n"))
		f.nowNs = tlsPlaintextTimeoutNs + 1
		f.send(false, []byte("HTTP/1.1 200 Connection established\r\n\r\n"))
		f.tcp.CleanupExpiredPendingConns(f.nowNs + tlsPlaintextTimeoutNs - 1)
		require.True(t, f.inspecting(), "the timeout should count from the last plaintext segment")
		f.send(true, client)
		require.Equal(t, protocols.TLS, f.conn.ProtocolStack.Encryption)
		// once TLS records follow the preamble, the plaintext timeout no longer applies
		f.tcp.CleanupExpiredPendingConns(f.nowNs + tlsPlaintextTimeoutNs)
		require.True(t, f.inspecting(), "a connection past its preamble keeps the full timeout")
		f.send(false, server)
		require.NotZero(t, f.conn.TLSTags.ChosenVersion)

		other := f.otherFlow(defaultLocalPort + 1)
		other.nowNs = 0
		other.handshake()
		// within the plaintext budget, each segment after the last sweep, the last one under tlsPlaintextTimeoutNs
		// before the cap
		for i := range uint64(tlsPlaintextSegments) {
			other.nowNs = i * (tlsInspectionTimeoutNs - tlsPlaintextTimeoutNs/2) / (tlsPlaintextSegments - 1)
			other.send(true, []byte{0, 0, 0, 8, 0x04, 0xd2, 0x16, 0x2f})
		}
		require.True(t, other.inspecting())
		f.tcp.CleanupExpiredPendingConns(tlsInspectionTimeoutNs)
		require.False(t, other.inspecting(), "plaintext segments shouldn't extend the inspection past its cap")
	})

	t.Run("expired", func(t *testing.T) {
		f := newTLSTestFlow(t, config.New())
		f.handshake()
		f.tcp.CleanupExpiredPendingConns(tlsInspectionTimeoutNs - 1)
		require.True(t, f.inspecting())
		f.tcp.CleanupExpiredPendingConns(tlsInspectionTimeoutNs)
		require.False(t, f.inspecting(), "an idle connection should not be inspected forever")
	})

	t.Run("early-segments", func(t *testing.T) {
		client, _ := handshakeBytes(t, &tls.Config{}, &tls.Config{})
		f := newTLSTestFlow(t, config.New())
		f.handshake()
		// segments past the window, which would fill the kept bytes before the ClientHello arrives
		for i := range uint32(4) {
			f.sendAt(true, tlsPrefixLimit+i*1024, make([]byte, 1024))
		}
		require.True(t, f.inspecting())
		f.send(true, client)
		require.Equal(t, tlstags.OfferedTLSVersion12|tlstags.OfferedTLSVersion13, f.conn.TLSTags.OfferedVersions)
	})

	t.Run("max-segments", func(t *testing.T) {
		f := newTLSTestFlow(t, config.New())
		f.handshake()
		// segments past the start of the stream, which wait for it
		for i := range tlsMaxSegments - 1 {
			f.sendAt(false, uint32(1+i%16), []byte{tlstags.ContentTypeHandshake})
		}
		require.True(t, f.inspecting())
		f.sendAt(false, 1, []byte{tlstags.ContentTypeHandshake})
		require.False(t, f.inspecting())
	})
}
