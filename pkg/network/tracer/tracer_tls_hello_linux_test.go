// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && bpf

package tracer

import (
	"bufio"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"testing"
	"time"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	netebpf "github.com/DataDog/datadog-agent/pkg/network/ebpf"
	"github.com/DataDog/datadog-agent/pkg/network/ebpf/probes"
	"github.com/DataDog/datadog-agent/pkg/network/protocols"
	usmtestutil "github.com/DataDog/datadog-agent/pkg/network/protocols/http/testutil"
	ddtls "github.com/DataDog/datadog-agent/pkg/network/protocols/tls"
	"github.com/DataDog/datadog-agent/pkg/network/tracer/connection/kprobe"
	tracertestutil "github.com/DataDog/datadog-agent/pkg/network/tracer/testutil"
)

const (
	tlsRecordHeaderLen        = 5
	tlsHandshakeHeaderLen     = 4
	tlsContentHandshake       = 0x16
	tlsHandshakeServerHello   = 2
	tlsHandshakeServerHelloDn = 14 // ServerHelloDone
)

// TestTLSHelloRecordShapes checks that the socket filter extracts TLS tags from hellos that are not alone in a
// record that fits in one packet, and that hello-shaped data that isn't TLS is still rejected.
func (s *TracerSuite) TestTLSHelloRecordShapes() {
	t := s.T()
	cfg := testConfig()

	if !kprobe.ClassificationSupported(cfg) {
		t.Skip("protocol classification not supported")
	}

	tr := setupTracer(t, cfg)

	type tlsHelloTest struct {
		name string
		// run generates the traffic and returns the port the client connected to
		run      func(t *testing.T) uint16
		validate func(t *testing.T, port uint16)
		// counters that must grow while run executes
		counters []func(*netebpf.Telemetry) uint64
	}

	expectTags := func(version uint16) func(t *testing.T, port uint16) {
		return func(t *testing.T, port uint16) {
			require.EventuallyWithT(t, func(ct *assert.CollectT) {
				require.True(ct, validateTLSTags(ct, tr, port, version), "TLS tags not set")
			}, 3*time.Second, 100*time.Millisecond, "couldn't find TLS connection matching: dst port %v", port)
		}
	}
	multiMessage := func(tm *netebpf.Telemetry) uint64 { return tm.Tls_hello_multi_message }
	longerThanSkb := func(tm *netebpf.Telemetry) uint64 { return tm.Tls_hello_record_longer_than_skb }

	tests := []tlsHelloTest{
		{
			// TLS 1.2 servers such as Java's put the whole server flight in one handshake record.
			name: "Server-Flight-In-One-Record",
			run: func(t *testing.T) uint16 {
				return dialThroughFlightCoalescer(t, false)
			},
			validate: expectTags(tls.VersionTLS12),
			counters: []func(*netebpf.Telemetry) uint64{multiMessage},
		},
		{
			name: "Server-Flight-In-One-Record-Over-Two-Packets",
			run: func(t *testing.T) uint16 {
				return dialThroughFlightCoalescer(t, true)
			},
			validate: expectTags(tls.VersionTLS12),
			counters: []func(*netebpf.Telemetry) uint64{multiMessage, longerThanSkb},
		},
		{
			// A ClientHello with a post-quantum key share does not fit in one MTU-sized packet.
			name: "Large-ClientHello-Over-Two-Packets",
			run: func(t *testing.T) uint16 {
				addr := startTLSEchoServer(t, tls.VersionTLS13)
				conn, err := tracertestutil.DialTCP("tcp", addr)
				require.NoError(t, err)
				defer conn.Close()

				splitter := &splitFirstWriteConn{Conn: conn}
				tlsConn := tls.Client(splitter, &tls.Config{
					MinVersion:             tls.VersionTLS13,
					MaxVersion:             tls.VersionTLS13,
					InsecureSkipVerify:     true,
					SessionTicketsDisabled: true,
				})
				require.NoError(t, tlsConn.Handshake())
				require.Greater(t, splitter.firstWriteLen, 1500, "the ClientHello should not fit in one MTU-sized packet; is X25519MLKEM768 offered?")
				return portOf(t, addr)
			},
			validate: expectTags(tls.VersionTLS13),
			counters: []func(*netebpf.Telemetry) uint64{longerThanSkb},
		},
		{
			// Browsers shuffle their extensions and add GREASE and padding, so supported_versions can come late.
			name: "ClientHello-With-Supported-Versions-After-20-Extensions",
			run: func(t *testing.T) uint16 {
				addr := startSinkServer(t)
				sendRaw(t, addr, clientHelloWithManyExtensions(20))
				return portOf(t, addr)
			},
			validate: func(t *testing.T, port uint16) {
				require.EventuallyWithT(t, func(ct *assert.CollectT) {
					require.True(ct, hasClientOfferedTags(ct, tr, port, tls.VersionTLS12, tls.VersionTLS13), "client offered version tags not set")
				}, 3*time.Second, 100*time.Millisecond, "couldn't find TLS connection matching: dst port %v", port)
			},
		},
	}

	// Data that starts like a hello but isn't consistent must not be classified as TLS.
	for name, payload := range map[string][]byte{
		// The record doesn't fit in the packet, and the hello version is invalid.
		"Hello-Shaped-Invalid-Version": helloShapedPayload(0x4000, 0x003ffc, 0xffff, 200),
		// The hello is longer than the record that holds it.
		"Hello-Shaped-Longer-Than-Record": helloShapedPayload(0x0040, 0x000100, tls.VersionTLS12, 0x40-tlsHandshakeHeaderLen-2),
		// The hello is too short to hold the fixed hello fields.
		"Hello-Shaped-Too-Short": helloShapedPayload(0x4000, 0x000010, tls.VersionTLS12, 200),
	} {
		tests = append(tests, tlsHelloTest{
			name: name,
			run: func(t *testing.T) uint16 {
				addr := startSinkServer(t)
				sendRaw(t, addr, payload)
				return portOf(t, addr)
			},
			validate: func(t *testing.T, port uint16) {
				require.EventuallyWithT(t, func(ct *assert.CollectT) {
					payload, cleanup := getConnections(ct, tr)
					defer cleanup()
					found := false
					for _, c := range payload.Conns {
						if c.DPort != port {
							continue
						}
						found = true
						require.False(ct, c.ProtocolStack.Contains(protocols.TLS), "hello-shaped data classified as TLS")
					}
					require.True(ct, found, "couldn't find connection matching: dst port %v", port)
				}, 3*time.Second, 100*time.Millisecond)
			},
		})
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Cleanup(func() {
				tr.RemoveClient(clientID)
				_ = tr.Pause()
			})
			tr.RemoveClient(clientID)
			require.NoError(t, tr.RegisterClient(clientID))
			require.NoError(t, tr.Resume(), "enable probes - before traffic")
			before := readTracerTelemetry(t, tr)
			port := tt.run(t)
			require.NoError(t, tr.Pause(), "disable probes - after traffic")
			tt.validate(t, port)

			after := readTracerTelemetry(t, tr)
			for i, counter := range tt.counters {
				assert.Greater(t, counter(after), counter(before), "telemetry counter %d did not grow", i)
			}
		})
	}
}

func readTracerTelemetry(t *testing.T, tr *Tracer) netebpf.Telemetry {
	t.Helper()
	m, err := tr.GetMap(probes.TelemetryMap)
	require.NoError(t, err)
	var zero uint32
	var tm netebpf.Telemetry
	require.NoError(t, m.Lookup(unsafe.Pointer(&zero), unsafe.Pointer(&tm)))
	return tm
}

func portOf(t *testing.T, addr string) uint16 {
	t.Helper()
	_, portStr, err := net.SplitHostPort(addr)
	require.NoError(t, err)
	port, err := strconv.Atoi(portStr)
	require.NoError(t, err)
	return uint16(port)
}

// startTLSEchoServer starts a TLS echo server pinned to version and returns its address.
func startTLSEchoServer(t *testing.T, version uint16) string {
	srv := usmtestutil.NewTLSServerWithSpecificVersion("127.0.0.1:0", func(conn net.Conn) {
		defer conn.Close()
		tracertestutil.SetTestDeadline(conn)
		_, _ = io.Copy(conn, conn)
	}, version)
	done := make(chan struct{})
	require.NoError(t, srv.Run(done))
	t.Cleanup(func() { close(done) })
	return srv.Address()
}

// startSinkServer starts a TCP server that reads and discards what it receives, and returns its address.
func startSinkServer(t *testing.T) string {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				tracertestutil.SetTestDeadline(c)
				defer tracertestutil.GracefulCloseTCP(c)
				_, _ = io.Copy(io.Discard, c)
			}(conn)
		}
	}()
	return ln.Addr().String()
}

// sendRaw sends payload in one write on a new connection to addr.
func sendRaw(t *testing.T, addr string, payload []byte) {
	conn, err := tracertestutil.DialTCP("tcp", addr)
	require.NoError(t, err)
	defer tracertestutil.GracefulCloseTCP(conn)
	tracertestutil.SetTestDeadline(conn)
	_, err = conn.Write(payload)
	require.NoError(t, err)
}

// splitFirstWriteConn sends its first write, the ClientHello, in two TCP segments.
type splitFirstWriteConn struct {
	net.Conn
	firstWriteLen int
}

func (c *splitFirstWriteConn) Write(b []byte) (int, error) {
	if c.firstWriteLen != 0 {
		return c.Conn.Write(b)
	}
	c.firstWriteLen = len(b)
	half := len(b) / 2
	n, err := c.Conn.Write(b[:half])
	if err != nil {
		return n, err
	}
	m, err := c.Conn.Write(b[half:])
	return n + m, err
}

// dialThroughFlightCoalescer completes a TLS 1.2 handshake through a proxy that merges the server's first flight
// (ServerHello through ServerHelloDone) into one handshake record, and returns the proxy's port. With split, the
// record is sent in two TCP segments, the first one ending just after the ServerHello. Records only frame the
// handshake messages, so the client still completes the handshake.
func dialThroughFlightCoalescer(t *testing.T, split bool) uint16 {
	backend := startTLSEchoServer(t, tls.VersionTLS12)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { ln.Close() })
	proxyErr := make(chan error, 1)
	go func() {
		client, err := ln.Accept()
		if err != nil {
			proxyErr <- err
			return
		}
		defer client.Close()
		tracertestutil.SetTestDeadline(client)
		server, err := net.Dial("tcp", backend)
		if err != nil {
			proxyErr <- err
			return
		}
		defer server.Close()
		tracertestutil.SetTestDeadline(server)
		go func() {
			_, _ = io.Copy(server, client)
			server.Close()
		}()

		serverReader := bufio.NewReader(server)
		if err := coalesceServerFlight(client, serverReader, split); err != nil {
			proxyErr <- err
			return
		}
		proxyErr <- nil
		_, _ = io.Copy(client, serverReader)
	}()

	conn, err := tracertestutil.DialTCP("tcp", ln.Addr().String())
	require.NoError(t, err)
	defer conn.Close()
	tlsConn := tls.Client(conn, &tls.Config{
		MinVersion:             tls.VersionTLS12,
		MaxVersion:             tls.VersionTLS12,
		InsecureSkipVerify:     true,
		SessionTicketsDisabled: true,
	})
	require.NoError(t, tlsConn.Handshake())
	require.NoError(t, <-proxyErr)
	return portOf(t, ln.Addr().String())
}

// coalesceServerFlight reads handshake records from src until ServerHelloDone and writes their messages to dst as
// one record.
func coalesceServerFlight(dst io.Writer, src io.Reader, split bool) error {
	var header [tlsRecordHeaderLen]byte
	var messages []byte
	for !hasServerHelloDone(messages) {
		if _, err := io.ReadFull(src, header[:]); err != nil {
			return err
		}
		if header[0] != tlsContentHandshake {
			return fmt.Errorf("unexpected record type %#x before ServerHelloDone", header[0])
		}
		body := make([]byte, binary.BigEndian.Uint16(header[3:]))
		if _, err := io.ReadFull(src, body); err != nil {
			return err
		}
		messages = append(messages, body...)
	}
	if len(messages) > 1<<14 {
		return fmt.Errorf("server flight is %d bytes, too long for one record", len(messages))
	}
	if messages[0] != tlsHandshakeServerHello {
		return errors.New("server flight doesn't start with a ServerHello")
	}

	record := append([]byte{tlsContentHandshake, header[1], header[2], 0, 0}, messages...)
	binary.BigEndian.PutUint16(record[3:], uint16(len(messages)))
	if !split {
		_, err := dst.Write(record)
		return err
	}
	serverHelloEnd := tlsRecordHeaderLen + tlsHandshakeHeaderLen + handshakeMessageLength(messages)
	if _, err := dst.Write(record[:serverHelloEnd]); err != nil {
		return err
	}
	_, err := dst.Write(record[serverHelloEnd:])
	return err
}

func handshakeMessageLength(msg []byte) int {
	return int(msg[1])<<16 | int(msg[2])<<8 | int(msg[3])
}

func hasServerHelloDone(messages []byte) bool {
	for len(messages) >= tlsHandshakeHeaderLen {
		end := tlsHandshakeHeaderLen + handshakeMessageLength(messages)
		if end > len(messages) {
			return false
		}
		if messages[0] == tlsHandshakeServerHelloDn {
			return true
		}
		messages = messages[end:]
	}
	return false
}

// clientHelloWithManyExtensions builds a TLS 1.3 ClientHello record with `fillers` extensions (GREASE and unassigned
// types) before supported_versions, which comes last.
func clientHelloWithManyExtensions(fillers int) []byte {
	var extensions []byte
	addExtension := func(typ uint16, data []byte) {
		extensions = binary.BigEndian.AppendUint16(extensions, typ)
		extensions = binary.BigEndian.AppendUint16(extensions, uint16(len(data)))
		extensions = append(extensions, data...)
	}
	for i := 0; i < fillers; i++ {
		// GREASE values have the form 0x?a?a; alternate them with unassigned types.
		typ := uint16(0xfe00 + i)
		if i%2 == 0 {
			grease := uint16(i/2%16)<<4 | 0x0a
			typ = grease<<8 | grease
		}
		addExtension(typ, make([]byte, i%5))
	}
	// supported_versions: GREASE, TLS 1.3, TLS 1.2
	addExtension(0x002b, []byte{6, 0x3a, 0x3a, 0x03, 0x04, 0x03, 0x03})

	var hello []byte
	hello = binary.BigEndian.AppendUint16(hello, tls.VersionTLS12) // legacy_version
	hello = append(hello, make([]byte, 32)...)                     // random
	hello = append(hello, 32)                                      // session_id length
	hello = append(hello, make([]byte, 32)...)                     // session_id
	hello = append(hello, 0, 2, 0x13, 0x01)                        // cipher_suites: TLS_AES_128_GCM_SHA256
	hello = append(hello, 1, 0)                                    // compression_methods: null
	hello = binary.BigEndian.AppendUint16(hello, uint16(len(extensions)))
	hello = append(hello, extensions...)

	handshake := []byte{1, byte(len(hello) >> 16), byte(len(hello) >> 8), byte(len(hello))}
	handshake = append(handshake, hello...)

	record := []byte{tlsContentHandshake, 0x03, 0x01}
	record = binary.BigEndian.AppendUint16(record, uint16(len(handshake)))
	return append(record, handshake...)
}

// helloShapedPayload builds a handshake record header announcing recordLength, followed by a ClientHello header
// announcing helloLength, the hello version, and bodyLength zero bytes.
func helloShapedPayload(recordLength uint16, helloLength uint32, version uint16, bodyLength int) []byte {
	payload := []byte{tlsContentHandshake, 0x03, 0x01}
	payload = binary.BigEndian.AppendUint16(payload, recordLength)
	payload = append(payload, 1, byte(helloLength>>16), byte(helloLength>>8), byte(helloLength))
	payload = binary.BigEndian.AppendUint16(payload, version)
	return append(payload, make([]byte, bodyLength)...)
}

func hasClientOfferedTags(ct *assert.CollectT, tr *Tracer, port uint16, versions ...uint16) bool {
	payload, cleanup := getConnections(ct, tr)
	defer cleanup()
	for _, c := range payload.Conns {
		if c.DPort != port || !c.ProtocolStack.Contains(protocols.TLS) || c.TLSTags.IsEmpty() {
			continue
		}
		tags := c.TLSTags.GetDynamicTags()
		for _, v := range versions {
			if _, ok := tags[ddtls.ClientVersionTags[v]]; !ok {
				return false
			}
		}
		return true
	}
	return false
}
