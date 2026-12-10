// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && bpf

package tracer

import (
	"crypto/tls"
	"encoding/binary"
	"io"
	"maps"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/network/protocols"
	ddtls "github.com/DataDog/datadog-agent/pkg/network/protocols/tls"
	"github.com/DataDog/datadog-agent/pkg/network/tracer/connection/kprobe"
	tracertestutil "github.com/DataDog/datadog-agent/pkg/network/tracer/testutil"
)

const (
	tlsContentChangeCipherSpec = 0x14
	tlsContentAlert            = 0x15
	// SSL 3.0's record version; crypto/tls.VersionSSL30 is deprecated.
	sslVersion30 = 0x0300
)

// TestTLSVersionFromRecordHeader checks which record headers the socket filter takes a TLS version from: application
// data at TLS 1.0 or 1.1 only, and never in place of a version from a hello.
func (s *TracerSuite) TestTLSVersionFromRecordHeader() {
	t := s.T()
	cfg := testConfig()
	if !kprobe.ClassificationSupported(cfg) {
		t.Skip("protocol classification not supported")
	}
	tr := setupTracer(t, cfg)

	tls10 := ddtls.VersionTags[tls.VersionTLS10]
	tls11 := ddtls.VersionTags[tls.VersionTLS11]
	tls13 := ddtls.VersionTags[tls.VersionTLS13]

	tests := []struct {
		name string
		// records are sent in order, each in its own segment
		records [][]byte
		// version is the only version tag the connection must have, or "" for none
		version string
	}{
		{"TLS10-Application-Data", [][]byte{tlsRecord(tlsContentApplicationData, tls.VersionTLS10, 32)}, tls10},
		{"TLS11-Application-Data", [][]byte{tlsRecord(tlsContentApplicationData, tls.VersionTLS11, 32)}, tls11},
		// TLS 1.2 and 1.3 both write 0x0303, so it says nothing.
		{"TLS12-Application-Data", [][]byte{tlsRecord(tlsContentApplicationData, tls.VersionTLS12, 32)}, ""},
		{"SSL30-Application-Data", [][]byte{tlsRecord(tlsContentApplicationData, sslVersion30, 32)}, ""},
		// Only application data carries the negotiated version.
		{"TLS10-Alert", [][]byte{tlsRecord(tlsContentAlert, tls.VersionTLS10, 2)}, ""},
		{"TLS10-Change-Cipher-Spec", [][]byte{tlsRecord(tlsContentChangeCipherSpec, tls.VersionTLS10, 1)}, ""},
		{
			// Once the connection is TLS, a later record still sets the version.
			name: "TLS10-After-TLS12-Record",
			records: [][]byte{
				tlsRecord(tlsContentApplicationData, tls.VersionTLS12, 32),
				tlsRecord(tlsContentApplicationData, tls.VersionTLS10, 32),
			},
			version: tls10,
		},
		{
			// A version from a hello is never replaced.
			name:    "ServerHello-Then-TLS10-Application-Data",
			records: [][]byte{serverHelloRecord(false), tlsRecord(tlsContentApplicationData, tls.VersionTLS10, 32)},
			version: tls13,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Each case gets its own server, so it can't match an earlier case's connection.
			addr := net.JoinHostPort("127.0.0.1", startEchoServer(t, "127.0.0.1:0", "tcp"))
			sendRecordsInTurn(t, addr, tt.records)
			port := portOf(t, addr)

			// getConnections returns a closed connection only once, so keep what earlier polls saw.
			found := false
			tags := make(map[string]struct{})
			require.EventuallyWithT(t, func(ct *assert.CollectT) {
				if connTags, ok := tlsConnectionTags(ct, tr, port); ok {
					found = true
					maps.Copy(tags, connTags)
				}
				require.True(ct, found, "couldn't find TLS connection matching: dst port %v", port)
				if tt.version != "" {
					require.Contains(ct, tags, tt.version)
				}
			}, 3*time.Second, 100*time.Millisecond)
			assert.Equal(t, tt.version, versionTag(tags), "version tags: %v", tags)
		})
	}
}

// TestTLSLegacyVersionPreExistingConn checks that a connection whose handshake happened before the tracer started gets
// its version from the record header if it is TLS 1.0 or 1.1, and no version if it is TLS 1.2.
func (s *TracerSuite) TestTLSLegacyVersionPreExistingConn() {
	t := s.T()
	cfg := testConfig()
	if !kprobe.ClassificationSupported(cfg) {
		t.Skip("protocol classification not supported")
	}

	type preExisting struct {
		version uint16
		conn    *tls.Conn
		port    uint16
		// expected is the only version tag the connection must have, or "" for none
		expected string
	}
	conns := []*preExisting{
		{version: tls.VersionTLS10, expected: ddtls.VersionTags[tls.VersionTLS10]},
		{version: tls.VersionTLS11, expected: ddtls.VersionTags[tls.VersionTLS11]},
		{version: tls.VersionTLS12},
	}
	for _, c := range conns {
		addr := startTLSServer(t, c.version, nil)
		raw, err := tracertestutil.DialTCP("tcp", addr)
		require.NoError(t, err)
		tracertestutil.SetTestDeadline(raw)
		c.conn = tls.Client(raw, &tls.Config{
			MinVersion:             c.version,
			MaxVersion:             c.version,
			InsecureSkipVerify:     true,
			SessionTicketsDisabled: true,
		})
		t.Cleanup(func() { c.conn.Close() })
		require.NoError(t, c.conn.Handshake())
		require.Equal(t, c.version, c.conn.ConnectionState().Version)
		c.port = portOf(t, addr)
	}

	tr := setupTracer(t, cfg)

	for _, c := range conns {
		t.Run(tls.VersionName(c.version), func(t *testing.T) {
			// Several round trips, each sending and receiving application data records.
			for i := 0; i < 3; i++ {
				_, err := c.conn.Write([]byte("ping"))
				require.NoError(t, err)
				reply := make([]byte, 4)
				_, err = io.ReadFull(c.conn, reply)
				require.NoError(t, err)
			}

			tags := make(map[string]struct{})
			require.EventuallyWithT(t, func(ct *assert.CollectT) {
				payload, cleanup := getConnections(ct, tr)
				defer cleanup()
				found := false
				for _, conn := range payload.Conns {
					if conn.DPort != c.port || !conn.ProtocolStack.Contains(protocols.TLS) {
						continue
					}
					found = true
					// The handshake predates the tracer.
					require.Equal(ct, uint16(0), conn.Monotonic.TCPEstablished)
					maps.Copy(tags, conn.TLSTags.GetDynamicTags())
				}
				require.True(ct, found, "couldn't find TLS connection matching: dst port %v", c.port)
				if c.expected != "" {
					require.Contains(ct, tags, c.expected)
				}
			}, 3*time.Second, 100*time.Millisecond)
			assert.Equal(t, c.expected, versionTag(tags), "version tags: %v", tags)
		})
	}
}

// versionTag returns the connection's tls.version tag, or "" if it has none. It returns all of them, comma-separated,
// if there are several.
func versionTag(tags map[string]struct{}) string {
	var found []string
	for tag := range tags {
		if strings.HasPrefix(tag, ddtls.TagTLSVersion) {
			found = append(found, tag)
		}
	}
	return strings.Join(found, ",")
}

// tlsRecord builds a record of contentType at version, with length bytes of zeroed payload.
func tlsRecord(contentType byte, version uint16, length int) []byte {
	record := []byte{contentType}
	record = binary.BigEndian.AppendUint16(record, version)
	record = binary.BigEndian.AppendUint16(record, uint16(length))
	return append(record, make([]byte, length)...)
}

// sendRecordsInTurn sends each record on one connection to the echo server at addr, and waits for its echo before
// sending the next, so each record starts a segment.
func sendRecordsInTurn(t *testing.T, addr string, records [][]byte) {
	conn, err := tracertestutil.DialTCP("tcp", addr)
	require.NoError(t, err)
	defer tracertestutil.GracefulCloseTCP(conn)
	tracertestutil.SetTestDeadline(conn)
	for _, record := range records {
		_, err = conn.Write(record)
		require.NoError(t, err)
		_, err = io.ReadFull(conn, make([]byte, len(record)))
		require.NoError(t, err)
	}
}
