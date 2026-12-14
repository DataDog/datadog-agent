// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && bpf

package tracer

import (
	"bufio"
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/big"
	"net"
	"slices"
	"strconv"
	"strings"
	"syscall"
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
	"github.com/DataDog/datadog-agent/pkg/process/util"
)

const (
	tlsRecordHeaderLen         = 5
	tlsHandshakeHeaderLen      = 4
	tlsContentHandshake        = 0x16
	tlsContentApplicationData  = 0x17
	tlsContentAlert            = 0x15
	tlsContentChangeCipherSpec = 0x14
	tlsAlertLevelWarning       = 1
	tlsAlertLevelFatal         = 2
	tlsAlertHandshakeFailure   = 40
	tlsAlertProtocolVersion    = 70
	tlsAlertBadCertificate     = 42
	tlsAlertUnknownCA          = 48
	// no_application_protocol (RFC 7301 Section 3.2)
	tlsAlertNoApplicationProtocol  = 120
	tlsHandshakeClientHello        = 1
	tlsHandshakeServerHello        = 2
	tlsHandshakeServerHelloDone    = 14
	tlsHandshakeNewSessionTicket   = 4
	tlsHandshakeCertificate        = 11
	tlsHandshakeCertificateRequest = 13
	tlsHandshakeClientKeyExchange  = 16
	tlsExtSupportedVersions        = 0x002b
	tlsExtKeyShare                 = 0x0033
	tlsExtPadding                  = 0x0015
	tlsVersionGrease               = 0x3a3a
	// TLS_RSA_WITH_3DES_EDE_CBC_SHA, an SSL 3.0 cipher suite
	ssl30CipherSuite = 0x000a
)

// helloRetryRequestRandom is the random of a HelloRetryRequest (RFC 8446 Section 4.1.3)
var helloRetryRequestRandom = []byte{
	0xcf, 0x21, 0xad, 0x74, 0xe5, 0x9a, 0x61, 0x11, 0xbe, 0x1d, 0x8c, 0x02, 0x1e, 0x65, 0xb8, 0x91,
	0xc2, 0xa2, 0x11, 0x16, 0x7a, 0xbb, 0x8c, 0x5e, 0x07, 0x9e, 0x09, 0xe2, 0xc8, 0xa8, 0x33, 0x9c,
}

// cipherExpectation says whether a connection must have a cipher suite tag.
type cipherExpectation int

const (
	cipherAny cipherExpectation = iota
	cipherPresent
	cipherAbsent
)

type tlsTelemetryCounter struct {
	name string
	get  func(netebpf.Telemetry) uint64
}

var (
	helloParsedCounter           = tlsTelemetryCounter{"tls_hello_parsed", func(tm netebpf.Telemetry) uint64 { return tm.Tls_hello_parsed }}
	helloMultiMessageCounter     = tlsTelemetryCounter{"tls_hello_multi_message", func(tm netebpf.Telemetry) uint64 { return tm.Tls_hello_multi_message }}
	helloLongerThanSkbCounter    = tlsTelemetryCounter{"tls_hello_record_longer_than_skb", func(tm netebpf.Telemetry) uint64 { return tm.Tls_hello_record_longer_than_skb }}
	helloTruncatedCounter        = tlsTelemetryCounter{"tls_hello_truncated", func(tm netebpf.Telemetry) uint64 { return tm.Tls_hello_truncated }}
	helloExtLimitCounter         = tlsTelemetryCounter{"tls_hello_extension_limit", func(tm netebpf.Telemetry) uint64 { return tm.Tls_hello_extension_limit }}
	helloMalformedCounter        = tlsTelemetryCounter{"tls_hello_malformed", func(tm netebpf.Telemetry) uint64 { return tm.Tls_hello_malformed }}
	alertCounter                 = tlsTelemetryCounter{"tls_alert_before_server_hello", func(tm netebpf.Telemetry) uint64 { return tm.Tls_alert_before_server_hello }}
	alertAfterServerHelloCounter = tlsTelemetryCounter{"tls_alert_after_server_hello", func(tm netebpf.Telemetry) uint64 { return tm.Tls_alert_after_server_hello }}
	helloContinuedCounter        = tlsTelemetryCounter{"tls_hello_continued", func(tm netebpf.Telemetry) uint64 { return tm.Tls_hello_continued }}
)

// TestTLSHelloRecordShapes checks that the socket filter extracts TLS tags from hellos that are not alone in a
// record that fits in one packet, that it publishes no version it could not confirm, and that hello-shaped data
// that isn't TLS is still rejected.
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
		// counters that must grow while run executes. They count every hello on the host, so a background handshake
		// can move any of them: only growth is checked.
		counters []tlsTelemetryCounter
	}

	// getConnections returns each closed connection only once, so the helpers below keep what earlier polls saw:
	// otherwise a poll that rejects the connection makes every later poll report it missing.

	// expectTLS checks that the connection is classified as TLS, with the present tags and without the absent ones,
	// and with or without a cipher suite tag as cipher says.
	expectTLS := func(present, absent []string, cipher cipherExpectation) func(t *testing.T, port uint16) {
		return func(t *testing.T, port uint16) {
			found := false
			tags := make(map[string]struct{})
			require.EventuallyWithT(t, func(ct *assert.CollectT) {
				if connTags, ok := tlsConnectionTags(ct, tr, port); ok {
					found = true
					maps.Copy(tags, connTags)
				}
				require.True(ct, found, "couldn't find TLS connection matching: dst port %v", port)
				for _, tag := range present {
					require.Contains(ct, tags, tag)
				}
				for _, tag := range absent {
					require.NotContains(ct, tags, tag)
				}
				switch cipher {
				case cipherPresent:
					require.True(ct, hasCipherSuiteTag(tags), "no cipher suite tag in %v", tags)
				case cipherAbsent:
					require.False(ct, hasCipherSuiteTag(tags), "cipher suite tag in %v", tags)
				}
			}, 3*time.Second, 100*time.Millisecond)
		}
	}
	expectNotTLS := func(t *testing.T, port uint16) {
		found, classifiedTLS := false, false
		require.EventuallyWithT(t, func(ct *assert.CollectT) {
			payload, cleanup := getConnections(ct, tr)
			defer cleanup()
			for _, c := range payload.Conns {
				if c.DPort == port {
					found = true
					classifiedTLS = classifiedTLS || c.ProtocolStack.Contains(protocols.TLS)
				}
			}
			require.True(ct, found, "couldn't find connection matching: dst port %v", port)
		}, 3*time.Second, 100*time.Millisecond)
		require.False(t, classifiedTLS, "data classified as TLS")
	}
	// rawHellos sends each payload in its own write, so in its own TCP segment, on one connection.
	rawHellos := func(payloads ...[]byte) func(t *testing.T) uint16 {
		return func(t *testing.T) uint16 {
			addr := startSinkServer(t)
			conn, err := tracertestutil.DialTCP("tcp", addr)
			require.NoError(t, err)
			defer tracertestutil.GracefulCloseTCP(conn)
			for _, payload := range payloads {
				_, err = conn.Write(payload)
				require.NoError(t, err)
			}
			return portOf(t, addr)
		}
	}
	rawClientHello := func(payload []byte) func(t *testing.T) uint16 {
		return func(t *testing.T) uint16 {
			addr := startSinkServer(t)
			sendRaw(t, addr, payload)
			return portOf(t, addr)
		}
	}
	// rawSplitClientHello sends payload in one TCP segment per piece, split at the offsets splitAt returns.
	rawSplitClientHello := func(payload []byte, splitAt func([]byte) []int) func(t *testing.T) uint16 {
		return func(t *testing.T) uint16 {
			addr := startSinkServer(t)
			sendRawSegments(t, addr, payload, splitAt(payload))
			return portOf(t, addr)
		}
	}
	// tls13Handshake completes a TLS 1.3 handshake, splitting the first write of the client or of the server in two
	// TCP segments at the offset clientSplit or serverSplit returns.
	tls13Handshake := func(clientSplit, serverSplit func([]byte) int) func(t *testing.T) uint16 {
		return func(t *testing.T) uint16 {
			addr := startTLSServer(t, tls.VersionTLS13, serverSplit)
			conn, err := tracertestutil.DialTCP("tcp", addr)
			require.NoError(t, err)
			defer conn.Close()

			var clientConn net.Conn = conn
			if clientSplit != nil {
				clientConn = &splitFirstWriteConn{Conn: conn, splitAt: clientSplit}
			}
			tlsConn := tls.Client(clientConn, &tls.Config{
				MinVersion:             tls.VersionTLS13,
				MaxVersion:             tls.VersionTLS13,
				InsecureSkipVerify:     true,
				SessionTicketsDisabled: true,
			})
			require.NoError(t, tlsConn.Handshake())
			return portOf(t, addr)
		}
	}

	tls12CipherTag := fmt.Sprintf("%s0x%04X", ddtls.TagTLSCipherSuiteID, tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256)
	leakedGroupTag := fmt.Sprintf("%s0x%04X", ddtls.TagTLSKeyExchangeGroup, leakedKeyExchangeGroup)
	leakedAlertTag := fmt.Sprintf("%s0x%02X", ddtls.TagTLSAlert, leakedAlertDescription)
	ssl30CipherTag := fmt.Sprintf("%s0x%04X", ddtls.TagTLSCipherSuiteID, ssl30CipherSuite)
	offeredSSL30 := ddtls.ClientVersionTags[ddtls.VersionSSL30]
	offeredTLS10 := ddtls.ClientVersionTags[tls.VersionTLS10]
	offeredTLS11 := ddtls.ClientVersionTags[tls.VersionTLS11]
	offeredTLS12 := ddtls.ClientVersionTags[tls.VersionTLS12]
	offeredTLS13 := ddtls.ClientVersionTags[tls.VersionTLS13]
	chosenTLS12 := ddtls.VersionTags[tls.VersionTLS12]
	chosenTLS13 := ddtls.VersionTags[tls.VersionTLS13]
	chosenSSL30 := ddtls.VersionTags[ddtls.VersionSSL30]
	tls13Versions := []uint16{tlsVersionGrease, tls.VersionTLS13, tls.VersionTLS12}

	// The first extension's length, after the cipher_suites, compression_methods and extensions lengths
	malformedExtension := clientHelloWithExtensions(4, tls13Versions)
	binary.BigEndian.PutUint16(malformedExtension[tlsRecordHeaderLen+tlsHandshakeHeaderLen+2+32+1+32+4+2+2+2:], 0xfff0)

	malformedCipherSuites := clientHelloWithExtensions(4, tls13Versions)
	// cipher_suites_length, after the record header, handshake header, version, random, and 32-byte session_id
	binary.BigEndian.PutUint16(malformedCipherSuites[tlsRecordHeaderLen+tlsHandshakeHeaderLen+2+32+1+32:], 0xfff0)

	// A ClientHello with a 1,216-byte key share before supported_versions, the size of an X25519MLKEM768 share
	pqClientHello := clientHelloWithKeyShareFirst(1216, tls13Versions)
	keyShareStart, _ := findHelloExtension(pqClientHello, tlsHandshakeClientHello, tlsExtKeyShare)
	supportedVersionsStart, _ := findHelloExtension(pqClientHello, tlsHandshakeClientHello, tlsExtSupportedVersions)
	// A TLS 1.2 ClientHello without supported_versions whose last extension is padding
	// The same ClientHello, with key share bytes where the split below falls that look like a valid application data
	// record header that fits in the segment
	pqClientHelloAppDataSplit := slices.Clone(pqClientHello)
	copy(pqClientHelloAppDataSplit[keyShareStart+600:], []byte{tlsContentApplicationData, 0x03, 0x03, 0x00, 0x10})
	paddedTLS12Hello := tls12ClientHelloEndingInPadding(1216, 8)
	paddingStart, _ := findHelloExtension(paddedTLS12Hello, tlsHandshakeClientHello, tlsExtPadding)
	at := func(offsets ...int) func([]byte) []int { return func([]byte) []int { return offsets } }

	tests := []tlsHelloTest{
		{
			// TLS 1.2 servers such as Java's put the whole server flight in one handshake record.
			name:     "Server-Flight-In-One-Record",
			run:      func(t *testing.T) uint16 { return dialThroughFlightCoalescer(t, false) },
			validate: expectTLS([]string{chosenTLS12, offeredTLS12}, []string{offeredTLS13}, cipherPresent),
			counters: []tlsTelemetryCounter{helloMultiMessageCounter},
		},
		{
			name:     "Server-Flight-In-One-Record-Over-Two-Packets",
			run:      func(t *testing.T) uint16 { return dialThroughFlightCoalescer(t, true) },
			validate: expectTLS([]string{chosenTLS12, offeredTLS12}, []string{offeredTLS13}, cipherPresent),
			counters: []tlsTelemetryCounter{helloMultiMessageCounter, helloLongerThanSkbCounter},
		},
		{
			// A ClientHello with a post-quantum key share does not fit in one MTU-sized packet. The first packet holds
			// supported_versions.
			name:     "ClientHello-Over-Two-Packets",
			run:      tls13Handshake(splitAfterExtension(tlsHandshakeClientHello, tlsExtSupportedVersions), nil),
			validate: expectTLS([]string{chosenTLS13, offeredTLS13}, []string{offeredTLS12}, cipherPresent),
			counters: []tlsTelemetryCounter{helloLongerThanSkbCounter},
		},
		{
			// The parse resumes in the next segment, which starts with supported_versions.
			name:     "ClientHello-Split-Before-Supported-Versions",
			run:      tls13Handshake(splitBeforeExtension(tlsHandshakeClientHello, tlsExtSupportedVersions), nil),
			validate: expectTLS([]string{chosenTLS13, offeredTLS13}, []string{offeredTLS12}, cipherPresent),
			counters: []tlsTelemetryCounter{helloContinuedCounter, helloParsedCounter},
		},
		{
			// The rest of the key share is skipped in the next segment.
			name:     "ClientHello-Split-Inside-Key-Share",
			run:      rawSplitClientHello(pqClientHello, at(keyShareStart+600)),
			validate: expectTLS([]string{offeredTLS12, offeredTLS13}, nil, cipherAny),
			counters: []tlsTelemetryCounter{helloContinuedCounter, helloParsedCounter},
		},
		{
			// A continuation segment that starts like an application data record is still parsed as the rest of the
			// ClientHello, not sent to the TLS server program.
			name:     "ClientHello-Split-Before-Application-Data-Lookalike",
			run:      rawSplitClientHello(pqClientHelloAppDataSplit, at(keyShareStart+600)),
			validate: expectTLS([]string{offeredTLS12, offeredTLS13}, nil, cipherAny),
			counters: []tlsTelemetryCounter{helloContinuedCounter, helloParsedCounter},
		},
		{
			// The second segment is all key share.
			name:     "ClientHello-Over-Three-Segments",
			run:      rawSplitClientHello(pqClientHello, at(keyShareStart+300, keyShareStart+900)),
			validate: expectTLS([]string{offeredTLS12, offeredTLS13}, nil, cipherAny),
			counters: []tlsTelemetryCounter{helloContinuedCounter, helloParsedCounter},
		},
		{
			// The first bytes of the header are carried over.
			name:     "ClientHello-Split-Inside-Key-Share-Header",
			run:      rawSplitClientHello(pqClientHello, at(keyShareStart+2)),
			validate: expectTLS([]string{offeredTLS12, offeredTLS13}, nil, cipherAny),
			counters: []tlsTelemetryCounter{helloContinuedCounter, helloParsedCounter},
		},
		{
			name:     "ClientHello-Split-Inside-Supported-Versions-Header",
			run:      rawSplitClientHello(pqClientHello, at(supportedVersionsStart+2)),
			validate: expectTLS([]string{offeredTLS12, offeredTLS13}, nil, cipherAny),
			counters: []tlsTelemetryCounter{helloContinuedCounter, helloParsedCounter},
		},
		{
			// The next segment starts with the list length.
			name:     "ClientHello-Split-After-Supported-Versions-Header",
			run:      rawSplitClientHello(pqClientHello, at(supportedVersionsStart+4)),
			validate: expectTLS([]string{offeredTLS12, offeredTLS13}, nil, cipherAny),
			counters: []tlsTelemetryCounter{helloContinuedCounter, helloParsedCounter},
		},
		{
			// The split falls inside the first version, after the list length.
			name:     "ClientHello-Split-Inside-A-Supported-Version",
			run:      rawSplitClientHello(pqClientHello, at(supportedVersionsStart+6)),
			validate: expectTLS([]string{offeredTLS12, offeredTLS13}, nil, cipherAny),
			counters: []tlsTelemetryCounter{helloContinuedCounter, helloParsedCounter},
		},
		{
			// TLS 1.3 is read before the boundary and TLS 1.2 after it, inside the last version.
			name:     "ClientHello-Split-Inside-The-Last-Supported-Version",
			run:      rawSplitClientHello(pqClientHello, at(supportedVersionsStart+10)),
			validate: expectTLS([]string{offeredTLS12, offeredTLS13}, nil, cipherAny),
			counters: []tlsTelemetryCounter{helloContinuedCounter, helloParsedCounter},
		},
		{
			// The header is split over three segments: 1 byte, 1 byte, then the rest with the list.
			name:     "ClientHello-Supported-Versions-Header-Over-Three-Segments",
			run:      rawSplitClientHello(pqClientHello, at(supportedVersionsStart+1, supportedVersionsStart+2)),
			validate: expectTLS([]string{offeredTLS12, offeredTLS13}, nil, cipherAny),
			counters: []tlsTelemetryCounter{helloContinuedCounter, helloParsedCounter},
		},
		{
			// The header is split over three segments: 1 byte, 2 bytes, then the rest of the hello.
			name:     "ClientHello-Key-Share-Header-Over-Three-Segments",
			run:      rawSplitClientHello(pqClientHello, at(keyShareStart+1, keyShareStart+3)),
			validate: expectTLS([]string{offeredTLS12, offeredTLS13}, nil, cipherAny),
			counters: []tlsTelemetryCounter{helloContinuedCounter, helloParsedCounter},
		},
		{
			// The legacy version alone would wrongly report TLS 1.2 for a TLS 1.3 connection.
			name:     "TLS13-ServerHello-Split-Before-Supported-Versions",
			run:      tls13Handshake(nil, splitBeforeExtension(tlsHandshakeServerHello, tlsExtSupportedVersions)),
			validate: expectTLS([]string{offeredTLS13}, []string{chosenTLS12, chosenTLS13}, cipherPresent),
			counters: []tlsTelemetryCounter{helloTruncatedCounter},
		},
		{
			// supported_versions is in the first packet, before the ServerHello's other extensions.
			name:     "TLS13-ServerHello-Split-After-Supported-Versions",
			run:      tls13Handshake(nil, splitAfterExtension(tlsHandshakeServerHello, tlsExtSupportedVersions)),
			validate: expectTLS([]string{chosenTLS13, offeredTLS13}, []string{offeredTLS12}, cipherPresent),
			counters: []tlsTelemetryCounter{helloLongerThanSkbCounter},
		},
		{
			// Browsers shuffle their extensions and add GREASE and padding, so supported_versions can come late.
			name:     "ClientHello-Supported-Versions-Is-32nd-Extension",
			run:      rawClientHello(clientHelloWithExtensions(31, tls13Versions)),
			validate: expectTLS([]string{offeredTLS12, offeredTLS13}, nil, cipherAny),
			counters: []tlsTelemetryCounter{helloParsedCounter},
		},
		{
			name:     "ClientHello-Supported-Versions-Is-33rd-Extension",
			run:      rawClientHello(clientHelloWithExtensions(32, tls13Versions)),
			validate: expectTLS(nil, []string{offeredTLS12, offeredTLS13}, cipherAny),
			counters: []tlsTelemetryCounter{helloExtLimitCounter},
		},
		{
			name:     "ClientHello-TLS13-Is-5th-Supported-Version",
			run:      rawClientHello(clientHelloWithExtensions(4, []uint16{0x0a0a, 0x1a1a, 0x2a2a, 0x3a3a, tls.VersionTLS13, tls.VersionTLS12})),
			validate: expectTLS([]string{offeredTLS12, offeredTLS13}, nil, cipherAny),
			counters: []tlsTelemetryCounter{helloParsedCounter},
		},
		{
			// The versions after the 8th are not read, but the first 8 are still reported.
			name:     "ClientHello-TLS13-Is-8th-Of-9-Supported-Versions",
			run:      rawClientHello(clientHelloWithExtensions(4, []uint16{0x0a0a, 0x1a1a, 0x2a2a, 0x3a3a, 0x4a4a, 0x5a5a, 0x6a6a, tls.VersionTLS13, tls.VersionTLS12})),
			validate: expectTLS([]string{offeredTLS13}, []string{offeredTLS12}, cipherAny),
			counters: []tlsTelemetryCounter{helloExtLimitCounter},
		},
		{
			name:     "ClientHello-TLS13-Is-9th-Supported-Version",
			run:      rawClientHello(clientHelloWithExtensions(4, []uint16{0x0a0a, 0x1a1a, 0x2a2a, 0x3a3a, 0x4a4a, 0x5a5a, 0x6a6a, 0x7a7a, tls.VersionTLS13})),
			validate: expectTLS(nil, []string{offeredTLS12, offeredTLS13}, cipherAny),
			counters: []tlsTelemetryCounter{helloExtLimitCounter},
		},
		{
			name:     "ClientHello-TLS13-First-Of-12-Supported-Versions",
			run:      rawClientHello(clientHelloWithExtensions(4, []uint16{tls.VersionTLS13, tls.VersionTLS12, 0x0a0a, 0x1a1a, 0x2a2a, 0x3a3a, 0x4a4a, 0x5a5a, 0x6a6a, 0x7a7a, 0x8a8a, 0x9a9a})),
			validate: expectTLS([]string{offeredTLS12, offeredTLS13}, nil, cipherAny),
			counters: []tlsTelemetryCounter{helloExtLimitCounter},
		},
		{
			name:     "ClientHello-TLS13-Is-8th-Supported-Version",
			run:      rawClientHello(clientHelloWithExtensions(4, []uint16{0x0a0a, 0x1a1a, 0x2a2a, 0x3a3a, 0x4a4a, 0x5a5a, 0x6a6a, tls.VersionTLS13})),
			validate: expectTLS([]string{offeredTLS13}, []string{offeredTLS12}, cipherAny),
			counters: []tlsTelemetryCounter{helloParsedCounter},
		},
		{
			name:     "ClientHello-Empty-Supported-Versions",
			run:      rawClientHello(clientHelloWithExtensions(4, nil)),
			validate: expectTLS(nil, []string{offeredTLS12, offeredTLS13}, cipherAny),
			counters: []tlsTelemetryCounter{helloMalformedCounter},
		},
		{
			// The TLS 1.2 legacy version is not an offer when supported_versions is present.
			name:     "ClientHello-TLS13-Only",
			run:      rawClientHello(clientHelloWithExtensions(4, []uint16{tls.VersionTLS13})),
			validate: expectTLS([]string{offeredTLS13}, []string{offeredTLS12}, cipherAny),
			counters: []tlsTelemetryCounter{helloParsedCounter},
		},
		{
			name:     "ClientHello-Extension-Longer-Than-Extensions",
			run:      rawClientHello(malformedExtension),
			validate: expectTLS(nil, []string{offeredTLS12, offeredTLS13}, cipherAny),
			counters: []tlsTelemetryCounter{helloMalformedCounter},
		},
		{
			// The first connection's tags entry leaks, so the second one, on the same 5-tuple, finds it.
			name:     "Tuple-Reuse-Leaked-Tags",
			run:      func(t *testing.T) uint16 { return reuseTupleAfterLeak(t, tr, nil) },
			validate: expectTLS([]string{chosenTLS13, offeredTLS13}, []string{chosenTLS12, offeredTLS12, offeredTLS10, offeredTLS11, tls12CipherTag, leakedGroupTag, leakedAlertTag}, cipherPresent),
		},
		{
			// A TLS 1.2 handshake has no key_share, so only the new ClientHello can clear the leaked group.
			name: "Tuple-Reuse-Leaked-Tags-TLS12-After-TLS13",
			run: func(t *testing.T) uint16 {
				return reuseTupleAfterLeakVersions(t, tr, nil, tls.VersionTLS13, tls.VersionTLS12)
			},
			validate: expectTLS([]string{chosenTLS12, offeredTLS12, tls12CipherTag}, []string{chosenTLS13, offeredTLS13, offeredTLS10, offeredTLS11, leakedGroupTag, leakedAlertTag}, cipherPresent),
		},
		{
			// Another view of the same handshake, such as a NAT'd tuple's, has fewer tags: the connection keeps its own.
			name:     "Same-Handshake-View-With-Fewer-Tags",
			run:      func(t *testing.T) uint16 { return sameHandshakeViewWithFewerTags(t, tr) },
			validate: expectTLS([]string{chosenTLS12, offeredTLS12}, nil, cipherPresent),
		},
		{
			// The leaked protocol stack also has an application layer, set by USM on the decrypted traffic.
			name: "Tuple-Reuse-Leaked-Tags-And-Application-Layer",
			run: func(t *testing.T) uint16 {
				return reuseTupleAfterLeak(t, tr, &netebpf.ProtocolStack{
					Encryption:  protocols.FromProtocolType(protocols.TLS),
					Application: protocols.FromProtocolType(protocols.HTTP),
				})
			},
			validate: expectTLS([]string{chosenTLS13, offeredTLS13}, []string{chosenTLS12, offeredTLS12, offeredTLS10, offeredTLS11, tls12CipherTag}, cipherPresent),
		},
		{
			// The leaked protocol stack is fully classified, which the classifier otherwise skips.
			name: "Tuple-Reuse-Leaked-Tags-And-Fully-Classified-Stack",
			run: func(t *testing.T) uint16 {
				return reuseTupleAfterLeak(t, tr, &netebpf.ProtocolStack{
					Api:         protocols.FromProtocolType(protocols.GRPC),
					Application: protocols.FromProtocolType(protocols.HTTP2),
					Encryption:  protocols.FromProtocolType(protocols.TLS),
				})
			},
			validate: expectTLS([]string{chosenTLS13, offeredTLS13}, []string{chosenTLS12, offeredTLS12, offeredTLS10, offeredTLS11, tls12CipherTag}, cipherPresent),
		},
		{
			// The server only accepts P-256 key shares, so it answers the first ClientHello with a HelloRetryRequest.
			// The real ServerHello is split before supported_versions, so only the HelloRetryRequest gives the version:
			// the second ClientHello must not clear it.
			name: "HelloRetryRequest",
			run: func(t *testing.T) uint16 {
				return tls13HandshakeWithServerConfig(t, func(cfg *tls.Config) {
					cfg.CurvePreferences = []tls.CurveID{tls.CurveP256}
				}, splitServerHelloBeforeSupportedVersions)
			},
			validate: expectTLS([]string{chosenTLS13, offeredTLS13}, []string{chosenTLS12, offeredTLS12}, cipherPresent),
			counters: []tlsTelemetryCounter{helloTruncatedCounter},
		},
		{
			// No crypto/tls or OpenSSL server negotiates SSL 3.0 anymore, so the hellos are sent raw.
			name:     "SSL30-Hellos",
			run:      rawHellos(ssl30Hello(tlsHandshakeClientHello), ssl30Hello(tlsHandshakeServerHello)),
			validate: expectTLS([]string{chosenSSL30, offeredSSL30, ssl30CipherTag}, []string{offeredTLS10}, cipherPresent),
			counters: []tlsTelemetryCounter{helloParsedCounter},
		},
		{
			name:     "ServerHello",
			run:      rawClientHello(serverHelloRecord(false)),
			validate: expectTLS([]string{chosenTLS13}, nil, cipherPresent),
			counters: []tlsTelemetryCounter{helloParsedCounter},
		},
		{
			// A malformed hello publishes no tag, its cipher suite included.
			name:     "ServerHello-Extensions-Longer-Than-Hello",
			run:      rawClientHello(serverHelloRecord(true)),
			validate: expectTLS(nil, []string{chosenTLS12, chosenTLS13}, cipherAbsent),
			counters: []tlsTelemetryCounter{helloMalformedCounter},
		},
		{
			name:     "ClientHello-Cipher-Suites-Longer-Than-Hello",
			run:      rawClientHello(malformedCipherSuites),
			validate: expectTLS(nil, []string{offeredTLS12, offeredTLS13}, cipherAny),
			counters: []tlsTelemetryCounter{helloMalformedCounter},
		},
	}

	// Data that starts like a TLS record but isn't consistent must not be classified as TLS.
	// Long enough for a 33-byte session_id, so only the 32-byte limit rejects it
	sessionIDTooLong := make([]byte, 74)
	sessionIDTooLong[32] = 33 // session_id length, after the random
	sessionIDPastHello := make([]byte, 38)
	sessionIDPastHello[32] = 32
	for name, payload := range map[string][]byte{
		// The record doesn't fit in the packet, and the hello version is invalid.
		"Hello-Shaped-Invalid-Version-Longer-Than-Packet": helloShapedPayload(0x4000, 0x003ffc, 0xffff, make([]byte, 200)),
		// The record fits in the packet and the lengths match, but the hello version is invalid.
		"Hello-Shaped-Invalid-Version": helloShapedPayload(46, 42, 0xffff, make([]byte, 40)),
		// The hello is longer than the record that holds it.
		"Hello-Shaped-Longer-Than-Record": helloShapedPayload(0x0040, 0x000100, tls.VersionTLS12, make([]byte, 0x40-tlsHandshakeHeaderLen-2)),
		// With an empty session_id, the hello is too short to hold the fixed hello fields, and the record doesn't fit in
		// the packet.
		"Hello-Shaped-Too-Short-Longer-Than-Packet": helloShapedPayload(0x4000, 0x000010, tls.VersionTLS12, make([]byte, 200)),
		// The record fits in the packet and the lengths match, but with an empty session_id the 37-byte hello can't hold
		// the fixed hello fields.
		"Hello-Shaped-Too-Short": helloShapedPayload(41, 37, tls.VersionTLS12, make([]byte, 35)),
		// The 32-byte session_id runs past the end of the 40-byte hello.
		"Hello-Shaped-Session-ID-Past-Hello": helloShapedPayload(44, 40, tls.VersionTLS12, sessionIDPastHello),
		// The session_id is longer than 32 bytes.
		"Hello-Shaped-Session-ID-Too-Long": helloShapedPayload(80, 76, tls.VersionTLS12, sessionIDTooLong),
		// Only handshake records may continue past the packet.
		"Application-Data-Longer-Than-Packet": append([]byte{tlsContentApplicationData, 0x03, 0x03, 0x40, 0x00}, make([]byte, 100)...),
	} {
		tests = append(tests, tlsHelloTest{
			name:     name,
			run:      rawClientHello(payload),
			validate: expectNotTLS,
		})
	}

	// The next segment completes the last extension and ends the extensions, so the walk is finished there and the
	// legacy version is reported.
	for _, n := range []int{1, 2, 3} {
		tests = append(tests, tlsHelloTest{
			name:     fmt.Sprintf("TLS12-ClientHello-Split-%d-Bytes-Into-Last-Extension-Header", n),
			run:      rawSplitClientHello(paddedTLS12Hello, at(paddingStart+n)),
			validate: expectTLS([]string{offeredTLS12}, []string{offeredTLS13}, cipherAny),
			counters: []tlsTelemetryCounter{helloContinuedCounter, helloParsedCounter},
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
			// The counters cover the whole host, so read them before anything else can move them.
			after := readTracerTelemetry(t, tr)
			require.NoError(t, tr.Pause(), "disable probes - after traffic")
			for _, counter := range tt.counters {
				assert.Greater(t, counter.get(after), counter.get(before), "telemetry counter %s did not grow", counter.name)
			}
			tt.validate(t, port)
		})
	}
}

// TestTLSKeyExchangeGroup checks that the socket filter reports the key exchange group of TLS 1.3 connections from
// the ServerHello key_share, wherever key_share is among the extensions, and from a HelloRetryRequest.
func (s *TracerSuite) TestTLSKeyExchangeGroup() {
	t := s.T()
	cfg := testConfig()

	if !kprobe.ClassificationSupported(cfg) {
		t.Skip("protocol classification not supported")
	}

	tr := setupTracer(t, cfg)

	// handshake completes a TLS 1.3 handshake between a server and a client preferring the given groups, checks that
	// it negotiated group, with a HelloRetryRequest if hrr is set, and returns the port the client connected to.
	handshake := func(serverCurves, clientCurves []tls.CurveID, group tls.CurveID, hrr bool) func(t *testing.T) uint16 {
		return func(t *testing.T) uint16 {
			crtPath, keyPath, err := usmtestutil.GetCertsPaths()
			require.NoError(t, err)
			cert, err := tls.LoadX509KeyPair(crtPath, keyPath)
			require.NoError(t, err)
			addr := serveTLS(t, &tls.Config{
				Certificates:     []tls.Certificate{cert},
				MinVersion:       tls.VersionTLS13,
				MaxVersion:       tls.VersionTLS13,
				CurvePreferences: serverCurves,
			}, nil)

			conn, err := tracertestutil.DialTCP("tcp", addr)
			require.NoError(t, err)
			defer conn.Close()
			tlsConn := tls.Client(conn, &tls.Config{
				MinVersion:             tls.VersionTLS13,
				MaxVersion:             tls.VersionTLS13,
				InsecureSkipVerify:     true,
				SessionTicketsDisabled: true,
				CurvePreferences:       clientCurves,
			})
			require.NoError(t, tlsConn.Handshake())
			state := tlsConn.ConnectionState()
			require.Equal(t, group, state.CurveID, "negotiated group")
			require.Equal(t, hrr, state.HelloRetryRequest, "HelloRetryRequest")
			return portOf(t, addr)
		}
	}
	// withMLKEM runs run with the ML-KEM hybrids enabled. The module's godebug settings turn them off for the
	// Agent's own connections, but the other processes the Agent observes use them.
	withMLKEM := func(run func(t *testing.T) uint16) func(t *testing.T) uint16 {
		return func(t *testing.T) uint16 {
			t.Setenv("GODEBUG", "tlsmlkem=1")
			return run(t)
		}
	}
	raw := func(payload []byte) func(t *testing.T) uint16 {
		return func(t *testing.T) uint16 {
			addr := startSinkServer(t)
			sendRaw(t, addr, payload)
			return portOf(t, addr)
		}
	}
	// rawSplit sends payload in two TCP segments, the first one ending just before the extension extType.
	rawSplit := func(payload []byte, extType uint16) func(t *testing.T) uint16 {
		return func(t *testing.T) uint16 {
			addr := startSinkServer(t)
			conn, err := tracertestutil.DialTCP("tcp", addr)
			require.NoError(t, err)
			defer tracertestutil.GracefulCloseTCP(conn)
			tracertestutil.SetTestDeadline(conn)
			split := &splitFirstWriteConn{Conn: conn, splitAt: splitBeforeExtension(tlsHandshakeServerHello, extType)}
			_, err = split.Write(payload)
			require.NoError(t, err)
			return portOf(t, addr)
		}
	}
	// expectGroupAndVersion checks that the connection is classified as TLS with the key exchange group tag for group,
	// or with no key exchange group tag if group is 0, and with the TLS 1.3 version tag if version is set, or with no
	// version tag otherwise.
	expectGroupAndVersion := func(group tls.CurveID, version bool) func(t *testing.T, port uint16) {
		return func(t *testing.T, port uint16) {
			found := false
			tags := make(map[string]struct{})
			require.EventuallyWithT(t, func(ct *assert.CollectT) {
				if connTags, ok := tlsConnectionTags(ct, tr, port); ok {
					found = true
					maps.Copy(tags, connTags)
				}
				require.True(ct, found, "couldn't find TLS connection matching: dst port %v", port)
				if version {
					require.Contains(ct, tags, ddtls.VersionTags[tls.VersionTLS13])
				}
				if group != 0 {
					require.Contains(ct, tags, fmt.Sprintf("%s0x%04X", ddtls.TagTLSKeyExchangeGroup, uint16(group)))
				}
			}, 3*time.Second, 100*time.Millisecond)
			if group == 0 {
				for tag := range tags {
					require.False(t, strings.HasPrefix(tag, ddtls.TagTLSKeyExchangeGroup), "unexpected tag %s", tag)
				}
			}
			if !version {
				for tag := range tags {
					require.False(t, strings.HasPrefix(tag, ddtls.TagTLSVersion), "unexpected tag %s", tag)
				}
			}
		}
	}

	// expectGroup checks the group as expectGroupAndVersion does, and that the connection has the TLS 1.3 version tag.
	expectGroup := func(group tls.CurveID) func(t *testing.T, port uint16) {
		return expectGroupAndVersion(group, true)
	}

	supportedVersions := tlsExtension(tlsExtSupportedVersions, binary.BigEndian.AppendUint16(nil, tls.VersionTLS13))
	x25519Share := serverKeyShare(tls.X25519, 32)

	tests := []struct {
		name     string
		run      func(t *testing.T) uint16
		validate func(t *testing.T, port uint16)
		// outcome, when set, is the counter that must grow. Background handshakes can move any of them, so only growth
		// is checked.
		outcome *tlsTelemetryCounter
	}{
		{
			name:     "X25519MLKEM768",
			run:      withMLKEM(handshake([]tls.CurveID{tls.X25519MLKEM768}, nil, tls.X25519MLKEM768, false)),
			validate: expectGroup(tls.X25519MLKEM768),
		},
		{
			name:     "X25519",
			run:      handshake([]tls.CurveID{tls.X25519}, nil, tls.X25519, false),
			validate: expectGroup(tls.X25519),
		},
		{
			name:     "P256",
			run:      handshake([]tls.CurveID{tls.CurveP256}, []tls.CurveID{tls.CurveP256}, tls.CurveP256, false),
			validate: expectGroup(tls.CurveP256),
		},
		{
			// The client sends an X25519 share only, so the server asks for a P-256 one.
			name:     "HelloRetryRequest",
			run:      handshake([]tls.CurveID{tls.CurveP256}, []tls.CurveID{tls.X25519, tls.CurveP256}, tls.CurveP256, true),
			validate: expectGroup(tls.CurveP256),
		},
		{
			// A HelloRetryRequest on its own: its key_share holds the selected group alone.
			name:     "HelloRetryRequest-Selected-Group",
			run:      raw(serverHelloWithExtensions(true, supportedVersions, tlsExtension(tlsExtKeyShare, binary.BigEndian.AppendUint16(nil, uint16(tls.CurveP384))))),
			validate: expectGroup(tls.CurveP384),
			outcome:  &helloParsedCounter,
		},
		{
			name:     "Key-Share-After-Supported-Versions",
			run:      raw(serverHelloWithExtensions(false, supportedVersions, x25519Share)),
			validate: expectGroup(tls.X25519),
			outcome:  &helloParsedCounter,
		},
		{
			name:     "Key-Share-Before-Supported-Versions",
			run:      raw(serverHelloWithExtensions(false, x25519Share, supportedVersions)),
			validate: expectGroup(tls.X25519),
			outcome:  &helloParsedCounter,
		},
		{
			// Other extensions before, between and after the two
			name: "Key-Share-Among-Other-Extensions",
			run: raw(serverHelloWithExtensions(false, tlsExtension(0x0a0a, nil), serverKeyShare(tls.X25519MLKEM768, 1120),
				tlsExtension(0xfe00, make([]byte, 3)), supportedVersions, tlsExtension(0x1a1a, make([]byte, 1)))),
			validate: expectGroup(tls.X25519MLKEM768),
			outcome:  &helloParsedCounter,
		},
		{
			// Reading two bytes would take the first byte of the next extension's type. A malformed hello publishes
			// nothing.
			name:     "Key-Share-Shorter-Than-Group",
			run:      raw(serverHelloWithExtensions(false, tlsExtension(tlsExtKeyShare, []byte{0x11}), supportedVersions)),
			validate: expectGroupAndVersion(0, false),
			outcome:  &helloMalformedCounter,
		},
		{
			// The walk goes on past supported_versions to find key_share, so it also sees a malformed extension there.
			name:     "Malformed-Extension-After-Supported-Versions",
			run:      raw(serverHelloWithExtensions(false, supportedVersions, x25519Share, []byte{0xfe, 0x01, 0x00, 0xff})),
			validate: expectGroupAndVersion(0, false),
			outcome:  &helloMalformedCounter,
		},
		{
			// Like the cipher suite, the group is reported even though supported_versions is in the next packet.
			name:     "Split-After-Key-Share-Before-Supported-Versions",
			run:      rawSplit(serverHelloWithExtensions(false, x25519Share, supportedVersions), tlsExtSupportedVersions),
			validate: expectGroupAndVersion(tls.X25519, false),
			outcome:  &helloTruncatedCounter,
		},
		{
			// A PSK-only resumption has no key_share.
			name:     "No-Key-Share",
			run:      raw(serverHelloWithExtensions(false, supportedVersions)),
			validate: expectGroup(0),
			outcome:  &helloParsedCounter,
		},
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
			// The counters cover the whole host, so read them before anything else can move them.
			after := readTracerTelemetry(t, tr)
			require.NoError(t, tr.Pause(), "disable probes - after traffic")
			if tt.outcome != nil {
				assert.Greater(t, tt.outcome.get(after), tt.outcome.get(before), "telemetry counter %s did not grow", tt.outcome.name)
			}
			tt.validate(t, port)
		})
	}
}

// TestTLSHandshakeAlert checks that the socket filter tags a handshake that a peer rejected with a plaintext fatal
// alert, before or after the ServerHello, and ignores alerts that aren't such a rejection.
func (s *TracerSuite) TestTLSHandshakeAlert() {
	t := s.T()
	cfg := testConfig()

	if !kprobe.ClassificationSupported(cfg) {
		t.Skip("protocol classification not supported")
	}

	tr := setupTracer(t, cfg)

	crtPath, keyPath, err := usmtestutil.GetCertsPaths()
	require.NoError(t, err)
	cert, err := tls.LoadX509KeyPair(crtPath, keyPath)
	require.NoError(t, err)

	// rejected runs a handshake that the server must refuse and returns the port the client connected to.
	rejected := func(serverCfg, clientCfg *tls.Config) func(t *testing.T) uint16 {
		return func(t *testing.T) uint16 {
			serverCfg.Certificates = []tls.Certificate{cert}
			addr := serveTLS(t, serverCfg, nil)

			conn, err := tracertestutil.DialTCP("tcp", addr)
			require.NoError(t, err)
			defer conn.Close()
			tracertestutil.SetTestDeadline(conn)
			clientCfg.InsecureSkipVerify = true
			require.Error(t, tls.Client(conn, clientCfg).Handshake(), "handshake should be rejected")
			return portOf(t, addr)
		}
	}
	// exchange sends each entry of recs in its own TCP segment, from the client or from the server, as the socket
	// filter reads only a segment's first record. The peer acknowledges each entry, and when the next entry comes from
	// the other side, that side waits for its acknowledgment to be read before writing (see runExchangeSide). An entry
	// can hold several records, as in a real flight. Most cases send each ChangeCipherSpec as its own entry, which real
	// TLS 1.2 flights rarely do; the Coalesced cases cover that.
	exchange := func(recs ...tlsTestRecord) func(t *testing.T) uint16 {
		return func(t *testing.T) uint16 {
			addr, done := startExchangeServer(t, recs)
			conn, err := tracertestutil.DialTCP("tcp", addr)
			require.NoError(t, err)
			defer tracertestutil.GracefulCloseTCP(conn)
			tracertestutil.SetTestDeadline(conn)
			require.NoError(t, runExchangeSide(conn, recs, false))
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				require.FailNow(t, "server didn't finish the exchange")
			}
			return portOf(t, addr)
		}
	}
	fromClient := func(rec []byte) tlsTestRecord { return tlsTestRecord{data: rec} }
	fromServer := func(rec []byte) tlsTestRecord { return tlsTestRecord{data: rec, fromServer: true} }
	alertRecord := func(level, description byte) []byte {
		return []byte{tlsContentAlert, 0x03, 0x03, 0x00, 0x02, level, description}
	}
	fatalAlert := func(description byte) []byte { return alertRecord(tlsAlertLevelFatal, description) }
	changeCipherSpec := []byte{tlsContentChangeCipherSpec, 0x03, 0x03, 0x00, 0x01, 0x01}
	// An alert encrypted after ChangeCipherSpec in TLS 1.2 is longer than two bytes. Its body starts like a fatal
	// handshake_failure, so only the record length keeps it from being read as a rejection.
	encryptedAlert := append([]byte{tlsContentAlert, 0x03, 0x03, 0x00, 0x1a, tlsAlertLevelFatal, tlsAlertHandshakeFailure}, make([]byte, 0x1a-2)...)
	tls12Hello := clientHelloWithExtensions(0, []uint16{tls.VersionTLS12})
	tls13Hello := clientHelloWithExtensions(0, []uint16{tls.VersionTLS13})
	// A ServerHello without supported_versions chooses TLS 1.2
	tls12ServerHello := serverHelloWithExtensions(false)
	helloRetryRequest := serverHelloWithExtensions(true,
		tlsExtension(tlsExtSupportedVersions, binary.BigEndian.AppendUint16(nil, tls.VersionTLS13)),
		tlsExtension(tlsExtKeyShare, binary.BigEndian.AppendUint16(nil, uint16(tls.CurveP256))))
	applicationData := []byte{tlsContentApplicationData, 0x03, 0x03, 0x00, 0x02, 0xaa, 0xbb}
	// The start of a 16 KiB application data record, as in bulk transfers: the record doesn't fit in its segment.
	// Ciphertext that starts like an application data record, but with an invalid version
	invalidApplicationData := []byte{tlsContentApplicationData, 0xff, 0xff, 0x00, 0x02, 0xaa, 0xbb}
	largeApplicationData := append([]byte{tlsContentApplicationData, 0x03, 0x03, 0x40, 0x00}, bytes.Repeat([]byte{0xaa}, 64)...)
	// handshakeRecord builds a handshake record holding one message of msgType with a zeroed body of bodyLen bytes.
	handshakeRecord := func(msgType byte, bodyLen int) []byte {
		rec := []byte{tlsContentHandshake, 0x03, 0x03, 0x00, byte(tlsHandshakeHeaderLen + bodyLen), msgType, 0x00, 0x00, byte(bodyLen)}
		return append(rec, make([]byte, bodyLen)...)
	}
	// An encrypted Finished, as sent right after ChangeCipherSpec
	encryptedFinished := append([]byte{tlsContentHandshake, 0x03, 0x03, 0x00, 0x28}, bytes.Repeat([]byte{0x5c}, 0x28)...)
	// Realistic TLS 1.2 flights, each in one segment, where ChangeCipherSpec never starts the segment.
	// ServerHello, Certificate, CertificateRequest, ServerHelloDone
	tls12ServerFlight := slices.Concat(tls12ServerHello, handshakeRecord(tlsHandshakeCertificate, 64),
		handshakeRecord(tlsHandshakeCertificateRequest, 8), handshakeRecord(tlsHandshakeServerHelloDone, 0))
	// Certificate (empty), ClientKeyExchange, ChangeCipherSpec, Finished
	tls12ClientFlight := slices.Concat(handshakeRecord(tlsHandshakeCertificate, 3), handshakeRecord(tlsHandshakeClientKeyExchange, 66),
		changeCipherSpec, encryptedFinished)
	// NewSessionTicket, ChangeCipherSpec, Finished
	tls12ServerFinishFlight := slices.Concat(handshakeRecord(tlsHandshakeNewSessionTicket, 32), changeCipherSpec, encryptedFinished)
	// Two ClientHellos with different randoms start different handshakes.
	helloA := withClientRandom(tls12Hello, 0xa1)
	helloB := withClientRandom(tls12Hello, 0xb2)
	alertTag := func(description byte) string { return fmt.Sprintf("%s0x%02X", ddtls.TagTLSAlert, description) }

	// expectAlert checks that the connection is classified as TLS with the alert tag for description, or with no
	// alert tag if description is 0. Over loopback both sockets share one TLS tags entry, and the first to close
	// takes the tags, so the tags of both sides are checked.
	expectAlert := func(description byte) func(t *testing.T, port uint16) {
		return func(t *testing.T, port uint16) {
			found := false
			tags := make(map[string]struct{})
			require.EventuallyWithT(t, func(ct *assert.CollectT) {
				if connTags, ok := tlsLoopbackTags(ct, tr, port); ok {
					found = true
					maps.Copy(tags, connTags)
				}
				require.True(ct, found, "couldn't find TLS connection matching: dst port %v", port)
				if description != 0 {
					require.Contains(ct, tags, alertTag(description))
				}
			}, 3*time.Second, 100*time.Millisecond)
			if description == 0 {
				for tag := range tags {
					require.False(t, strings.HasPrefix(tag, ddtls.TagTLSAlert), "unexpected tag %s", tag)
				}
			}
		}
	}

	// TLS 1.2 servers that ask for a client certificate. The client offers only TLS 1.2: a TLS 1.3 server encrypts
	// the alert.
	tls12Client := func(certs ...tls.Certificate) *tls.Config {
		return &tls.Config{MinVersion: tls.VersionTLS12, MaxVersion: tls.VersionTLS12, Certificates: certs}
	}
	requireClientCert := func(auth tls.ClientAuthType, verify func([][]byte, [][]*x509.Certificate) error) *tls.Config {
		return &tls.Config{MinVersion: tls.VersionTLS12, MaxVersion: tls.VersionTLS12, ClientAuth: auth, VerifyPeerCertificate: verify}
	}
	refuse := func([][]byte, [][]*x509.Certificate) error { return errors.New("refused") }

	tests := []struct {
		name     string
		run      func(t *testing.T) uint16
		validate func(t *testing.T, port uint16)
		// counter is the alert counter that must grow, or nil if neither must
		counter *tlsTelemetryCounter
	}{
		{
			name: "Protocol-Version",
			run: rejected(
				&tls.Config{MinVersion: tls.VersionTLS13, MaxVersion: tls.VersionTLS13},
				&tls.Config{MinVersion: tls.VersionTLS12, MaxVersion: tls.VersionTLS12},
			),
			validate: expectAlert(tlsAlertProtocolVersion),
			counter:  &alertCounter,
		},
		{
			name: "Handshake-Failure-No-Shared-Cipher",
			run: rejected(
				&tls.Config{MinVersion: tls.VersionTLS12, MaxVersion: tls.VersionTLS12, CipherSuites: []uint16{tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256}},
				&tls.Config{MinVersion: tls.VersionTLS12, MaxVersion: tls.VersionTLS12, CipherSuites: []uint16{tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384}},
			),
			validate: expectAlert(tlsAlertHandshakeFailure),
			counter:  &alertCounter,
		},
		{
			// The client sends an empty Certificate, then its ChangeCipherSpec. The server hasn't sent its own, so its
			// alert is plaintext.
			name:     "TLS12-Missing-Client-Certificate",
			run:      rejected(requireClientCert(tls.RequireAnyClientCert, nil), tls12Client()),
			validate: expectAlert(tlsAlertHandshakeFailure),
			counter:  &alertAfterServerHelloCounter,
		},
		{
			name:     "TLS12-Bad-Client-Certificate",
			run:      rejected(requireClientCert(tls.RequireAnyClientCert, refuse), tls12Client(cert)),
			validate: expectAlert(tlsAlertBadCertificate),
			counter:  &alertAfterServerHelloCounter,
		},
		{
			// A fresh self-signed certificate: valid, but not signed by a CA the server trusts.
			name:     "TLS12-Untrusted-Client-Certificate",
			run:      rejected(requireClientCert(tls.RequireAndVerifyClientCert, nil), tls12Client(selfSignedCert(t))),
			validate: expectAlert(tlsAlertUnknownCA),
			counter:  &alertAfterServerHelloCounter,
		},
		{
			// The client sends X25519 key shares only, so the server asks for a P-256 one, and sends a ChangeCipherSpec
			// for middlebox compatibility. It rejects the second ClientHello for its ALPN, in plaintext.
			name: "TLS13-Rejected-After-HelloRetryRequest",
			run: rejected(
				&tls.Config{MinVersion: tls.VersionTLS13, CurvePreferences: []tls.CurveID{tls.CurveP256}, NextProtos: []string{"h2"}},
				&tls.Config{MinVersion: tls.VersionTLS13, CurvePreferences: []tls.CurveID{tls.X25519, tls.CurveP256}, NextProtos: []string{"dd-test"}},
			),
			validate: expectAlert(tlsAlertNoApplicationProtocol),
			counter:  &alertAfterServerHelloCounter,
		},
		{
			name:     "Fatal-Alert-After-ClientHello",
			run:      exchange(fromClient(tls12Hello), fromServer(fatalAlert(tlsAlertHandshakeFailure))),
			validate: expectAlert(tlsAlertHandshakeFailure),
			counter:  &alertCounter,
		},
		{
			name:     "Warning-Alert",
			run:      exchange(fromClient(tls12Hello), fromServer(alertRecord(tlsAlertLevelWarning, tlsAlertHandshakeFailure))),
			validate: expectAlert(0),
		},
		{
			name:     "Close-Notify",
			run:      exchange(fromClient(tls12Hello), fromServer(fatalAlert(0))),
			validate: expectAlert(0),
		},
		{
			name:     "Encrypted-Alert",
			run:      exchange(fromClient(tls12Hello), fromServer(tls12ServerHello), fromServer(encryptedAlert)),
			validate: expectAlert(0),
		},
		{
			name:     "TLS12-Alert-After-ServerHello",
			run:      exchange(fromClient(tls12Hello), fromServer(tls12ServerHello), fromServer(fatalAlert(tlsAlertBadCertificate))),
			validate: expectAlert(tlsAlertBadCertificate),
			counter:  &alertAfterServerHelloCounter,
		},
		{
			// The client's ChangeCipherSpec doesn't encrypt what the server sends.
			name:     "TLS12-Server-Alert-After-Client-ChangeCipherSpec",
			run:      exchange(fromClient(tls12Hello), fromServer(tls12ServerHello), fromClient(changeCipherSpec), fromServer(fatalAlert(tlsAlertBadCertificate))),
			validate: expectAlert(tlsAlertBadCertificate),
			counter:  &alertAfterServerHelloCounter,
		},
		{
			// Not a real TLS 1.2 alert after ChangeCipherSpec, which would be encrypted: shows the sender's
			// ChangeCipherSpec ends the alerts it can tag.
			name:     "TLS12-Alert-After-Server-ChangeCipherSpec",
			run:      exchange(fromClient(tls12Hello), fromServer(tls12ServerHello), fromServer(changeCipherSpec), fromServer(fatalAlert(tlsAlertHandshakeFailure))),
			validate: expectAlert(0),
		},
		{
			name:     "TLS12-Client-Alert-After-Its-ChangeCipherSpec",
			run:      exchange(fromClient(tls12Hello), fromServer(tls12ServerHello), fromClient(changeCipherSpec), fromClient(fatalAlert(tlsAlertHandshakeFailure))),
			validate: expectAlert(0),
		},
		{
			// A TLS 1.2 client rejecting the server certificate before its ChangeCipherSpec
			name:     "TLS12-Client-Alert-After-ServerHello",
			run:      exchange(fromClient(tls12Hello), fromServer(tls12ServerHello), fromClient(fatalAlert(tlsAlertBadCertificate))),
			validate: expectAlert(tlsAlertBadCertificate),
			counter:  &alertAfterServerHelloCounter,
		},
		{
			// A TLS 1.2 server refusing the client's flight, which carries the client's ChangeCipherSpec after other
			// records, with a plaintext alert.
			name: "TLS12-Server-Alert-After-Coalesced-Client-Flight",
			run: exchange(fromClient(tls12Hello), fromServer(tls12ServerFlight), fromClient(tls12ClientFlight),
				fromServer(fatalAlert(tlsAlertBadCertificate))),
			validate: expectAlert(tlsAlertBadCertificate),
			counter:  &alertAfterServerHelloCounter,
		},
		{
			// Neither ChangeCipherSpec starts a segment, so neither side is marked encrypted: only the record length
			// keeps the encrypted alerts from being tagged.
			name: "TLS12-Encrypted-Alerts-After-Coalesced-ChangeCipherSpecs",
			run: exchange(fromClient(tls12Hello), fromServer(tls12ServerFlight), fromClient(tls12ClientFlight),
				fromServer(tls12ServerFinishFlight), fromClient(encryptedAlert), fromServer(encryptedAlert)),
			validate: expectAlert(0),
		},
		{
			// Once a side sends application data, its records are encrypted: ciphertext shaped like an alert isn't one.
			name:     "Alert-After-Sender-Application-Data",
			run:      exchange(fromClient(tls13Hello), fromServer(serverHelloRecord(false)), fromServer(applicationData), fromServer(fatalAlert(tlsAlertHandshakeFailure))),
			validate: expectAlert(0),
		},
		{
			// An application data record larger than its segment marks its sender encrypted too.
			name: "TLS12-Alert-After-Sender-Large-Application-Data",
			run: exchange(fromClient(tls12Hello), fromServer(tls12ServerHello), fromServer(largeApplicationData),
				fromServer(fatalAlert(tlsAlertHandshakeFailure))),
			validate: expectAlert(0),
		},
		{
			// A segment that only looks like application data doesn't mark its sender encrypted.
			name: "TLS12-Alert-After-Invalid-Application-Data-Header",
			run: exchange(fromClient(tls12Hello), fromServer(tls12ServerHello), fromServer(invalidApplicationData),
				fromServer(fatalAlert(tlsAlertBadCertificate))),
			validate: expectAlert(tlsAlertBadCertificate),
			counter:  &alertAfterServerHelloCounter,
		},
		{
			// The server's first application data record sets only the server's bit of the entry program's hint.
			name: "Encrypted-Sides-Hint-After-Server-Application-Data",
			run: func(t *testing.T) uint16 {
				recs := []tlsTestRecord{fromClient(tls13Hello), fromServer(serverHelloRecord(false)), fromServer(applicationData)}
				addr, done := startExchangeServer(t, recs)
				conn, err := tracertestutil.DialTCP("tcp", addr)
				require.NoError(t, err)
				defer tracertestutil.GracefulCloseTCP(conn)
				tracertestutil.SetTestDeadline(conn)
				require.NoError(t, runExchangeSide(conn, recs, false))
				select {
				case <-done:
				case <-time.After(5 * time.Second):
					require.FailNow(t, "server didn't finish the exchange")
				}
				client, server := conn.LocalAddr().(*net.TCPAddr), conn.RemoteAddr().(*net.TCPAddr)
				require.EventuallyWithT(t, func(ct *assert.CollectT) {
					sides, serverBit, ok := tlsEncryptedSidesHint(tr, client, server)
					require.True(ct, ok, "no connection_protocol entry")
					require.Equal(ct, serverBit, sides)
				}, 3*time.Second, 100*time.Millisecond)
				return portOf(t, addr)
			},
			validate: expectAlert(0),
		},
		{
			// A TLS 1.2 client sending application data before the server's Finished (False Start) doesn't encrypt
			// what the server sends.
			name:     "Server-Alert-After-Client-Application-Data",
			run:      exchange(fromClient(tls12Hello), fromServer(tls12ServerHello), fromClient(applicationData), fromServer(fatalAlert(tlsAlertBadCertificate))),
			validate: expectAlert(tlsAlertBadCertificate),
			counter:  &alertAfterServerHelloCounter,
		},
		{
			// The encrypted hint is per side: the client's application data must not keep the server's first one from
			// closing the server's alert window.
			name: "Server-Alert-After-Client-Then-Server-Application-Data",
			run: exchange(fromClient(tls13Hello), fromServer(serverHelloRecord(false)), fromClient(applicationData),
				fromServer(applicationData), fromServer(fatalAlert(tlsAlertHandshakeFailure))),
			validate: expectAlert(0),
		},
		{
			// A ClientHello with a new random starts a new handshake, whose alerts are plaintext again.
			name: "New-Handshake-After-ChangeCipherSpec",
			run: exchange(fromClient(helloA), fromServer(tls12ServerHello), fromServer(changeCipherSpec),
				fromClient(helloB), fromServer(tls12ServerHello), fromServer(fatalAlert(tlsAlertHandshakeFailure))),
			validate: expectAlert(tlsAlertHandshakeFailure),
			counter:  &alertAfterServerHelloCounter,
		},
		{
			// The control for the case above: a retransmitted ClientHello continues the same handshake.
			name: "Same-Handshake-After-ChangeCipherSpec",
			run: exchange(fromClient(helloA), fromServer(tls12ServerHello), fromServer(changeCipherSpec),
				fromClient(helloA), fromServer(tls12ServerHello), fromServer(fatalAlert(tlsAlertHandshakeFailure))),
			validate: expectAlert(0),
		},
		{
			// A TLS 1.3 ChangeCipherSpec is for middlebox compatibility, and the alert after it is still plaintext.
			name: "TLS13-Alert-After-HelloRetryRequest",
			run: exchange(fromClient(tls13Hello), fromServer(helloRetryRequest), fromServer(changeCipherSpec),
				fromClient(changeCipherSpec), fromClient(tls13Hello), fromServer(fatalAlert(tlsAlertHandshakeFailure))),
			validate: expectAlert(tlsAlertHandshakeFailure),
			counter:  &alertAfterServerHelloCounter,
		},
		{
			name:     "Completed-Handshake-TLS13",
			run:      handshakeTLS13,
			validate: expectAlert(0),
		},
		{
			// The client and the server each end with an encrypted close_notify.
			name:     "Completed-Handshake-TLS12",
			run:      handshakeTLS12,
			validate: expectAlert(0),
		},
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
			after := readTracerTelemetry(t, tr)
			require.NoError(t, tr.Pause(), "disable probes - after traffic")
			for _, counter := range []*tlsTelemetryCounter{&alertCounter, &alertAfterServerHelloCounter} {
				if counter == tt.counter {
					assert.Greater(t, counter.get(after), counter.get(before), "telemetry counter %s did not grow", counter.name)
				} else {
					assert.Equal(t, counter.get(before), counter.get(after), "telemetry counter %s grew", counter.name)
				}
			}
			tt.validate(t, port)
		})
	}
}

// handshakeTLS13 completes a TLS 1.3 handshake and returns the port the client connected to.
func handshakeTLS13(t *testing.T) uint16 {
	return completeHandshake(t, tls.VersionTLS13)
}

// handshakeTLS12 completes a TLS 1.2 handshake, closes it, and returns the port the client connected to.
func handshakeTLS12(t *testing.T) uint16 {
	return completeHandshake(t, tls.VersionTLS12)
}

func completeHandshake(t *testing.T, version uint16) uint16 {
	addr := startTLSServer(t, version, nil)
	conn, err := tracertestutil.DialTCP("tcp", addr)
	require.NoError(t, err)
	defer conn.Close()
	tracertestutil.SetTestDeadline(conn)
	tlsConn := tls.Client(conn, &tls.Config{MinVersion: version, MaxVersion: version, InsecureSkipVerify: true})
	require.NoError(t, tlsConn.Handshake())
	require.NoError(t, tlsConn.Close())
	return portOf(t, addr)
}

// tlsEncryptedSidesHint returns the encrypted sides hint of the connection_protocol entry of a loopback IPv4 TCP
// connection, and the TLS_SIDE_* bit the server's segments set, which depends on which orientation is the normalized
// key. ok is false if there is no entry.
func tlsEncryptedSidesHint(tr *Tracer, client, server *net.TCPAddr) (sides uint8, serverBit uint8, ok bool) {
	m, err := tr.GetMap(probes.ConnectionProtocolMap)
	if err != nil {
		return 0, 0, false
	}
	clientLow, clientHigh := util.ToLowHigh(util.AddressFromNetIP(client.IP))
	serverLow, serverHigh := util.ToLowHigh(util.AddressFromNetIP(server.IP))
	metadata := uint32(netebpf.TCP) | uint32(netebpf.IPv4)
	// The key in the server's orientation: its segments then aren't flipped and set TLS_SIDE_SOURCE (1).
	keys := []struct {
		key       netebpf.ConnTuple
		serverBit uint8
	}{
		{netebpf.ConnTuple{Saddr_h: serverHigh, Saddr_l: serverLow, Daddr_h: clientHigh, Daddr_l: clientLow,
			Sport: uint16(server.Port), Dport: uint16(client.Port), Metadata: metadata}, 1},
		{netebpf.ConnTuple{Saddr_h: clientHigh, Saddr_l: clientLow, Daddr_h: serverHigh, Daddr_l: serverLow,
			Sport: uint16(client.Port), Dport: uint16(server.Port), Metadata: metadata}, 2},
	}
	for _, k := range keys {
		var value netebpf.ProtocolStackWrapper
		if m.Lookup(unsafe.Pointer(&k.key), unsafe.Pointer(&value)) == nil {
			return value.Encrypted_sides, k.serverBit, true
		}
	}
	return 0, 0, false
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

func hasCipherSuiteTag(tags map[string]struct{}) bool {
	for tag := range tags {
		if strings.HasPrefix(tag, ddtls.TagTLSCipherSuiteID) {
			return true
		}
	}
	return false
}

// tlsConnectionTags returns the TLS tags of the connection to port, if it is classified as TLS.
func tlsConnectionTags(ct *assert.CollectT, tr *Tracer, port uint16) (map[string]struct{}, bool) {
	payload, cleanup := getConnections(ct, tr)
	defer cleanup()
	for _, c := range payload.Conns {
		if c.DPort == port && c.ProtocolStack.Contains(protocols.TLS) {
			return c.TLSTags.GetDynamicTags(), true
		}
	}
	return nil, false
}

// tlsLoopbackTags returns the TLS tags of both sides of a loopback connection to port, if either is classified as TLS.
func tlsLoopbackTags(ct *assert.CollectT, tr *Tracer, port uint16) (map[string]struct{}, bool) {
	payload, cleanup := getConnections(ct, tr)
	defer cleanup()
	tags := make(map[string]struct{})
	found := false
	for _, c := range payload.Conns {
		if (c.DPort == port || c.SPort == port) && c.ProtocolStack.Contains(protocols.TLS) {
			found = true
			maps.Copy(tags, c.TLSTags.GetDynamicTags())
		}
	}
	return tags, found
}

func portOf(t *testing.T, addr string) uint16 {
	t.Helper()
	_, portStr, err := net.SplitHostPort(addr)
	require.NoError(t, err)
	port, err := strconv.Atoi(portStr)
	require.NoError(t, err)
	return uint16(port)
}

// startTLSServer starts a TLS echo server pinned to version and returns its address. With split, the server sends
// its first write in two TCP segments, split at the offset split returns.
func startTLSServer(t *testing.T, version uint16, split func([]byte) int) string {
	var wrap func(net.Conn) net.Conn
	if split != nil {
		wrap = func(c net.Conn) net.Conn { return &splitFirstWriteConn{Conn: c, splitAt: split} }
	}
	return startTLSServerWithConfig(t, version, nil, wrap)
}

// startTLSServerWithConfig is startTLSServer, with configure, if set, changing the server's configuration, and wrap,
// if set, wrapping each accepted connection.
func startTLSServerWithConfig(t *testing.T, version uint16, configure func(*tls.Config), wrap func(net.Conn) net.Conn) string {
	crtPath, keyPath, err := usmtestutil.GetCertsPaths()
	require.NoError(t, err)
	cert, err := tls.LoadX509KeyPair(crtPath, keyPath)
	require.NoError(t, err)
	cfg := &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: version, MaxVersion: version}
	if configure != nil {
		configure(cfg)
	}
	return serveTLS(t, cfg, wrap)
}

// serveTLS starts a TLS echo server with cfg and returns its address. wrap, if set, wraps each accepted connection.
func serveTLS(t *testing.T, cfg *tls.Config, wrap func(net.Conn) net.Conn) string {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			if wrap != nil {
				conn = wrap(conn)
			}
			go func(c net.Conn) {
				defer c.Close()
				tracertestutil.SetTestDeadline(c)
				tlsConn := tls.Server(c, cfg)
				_, _ = io.Copy(tlsConn, tlsConn)
			}(conn)
		}
	}()
	return ln.Addr().String()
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

// withClientRandom returns a copy of a ClientHello record built by clientHelloRecord with every byte of its random set
// to b.
func withClientRandom(record []byte, b byte) []byte {
	out := slices.Clone(record)
	const randomStart = tlsRecordHeaderLen + tlsHandshakeHeaderLen + 2 // after legacy_version
	for i := randomStart; i < randomStart+32; i++ {
		out[i] = b
	}
	return out
}

// selfSignedCert returns a currently valid client certificate signed by its own new key, which no trust store holds.
func selfSignedCert(t *testing.T) tls.Certificate {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "client"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// tlsTestRecord is a record that the client or the server of an exchange sends.
type tlsTestRecord struct {
	data       []byte
	fromServer bool
}

// startExchangeServer accepts one connection and plays the server's side of recs (see runExchangeSide). done is closed
// once it has, and the server then reads until the client closes.
func startExchangeServer(t *testing.T, recs []tlsTestRecord) (string, <-chan struct{}) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { ln.Close() })
	done := make(chan struct{})
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			close(done)
			return
		}
		tracertestutil.SetTestDeadline(conn)
		defer tracertestutil.GracefulCloseTCP(conn)
		err = runExchangeSide(conn, recs, true)
		close(done)
		if err == nil {
			_, _ = io.Copy(io.Discard, conn)
		}
	}()
	return ln.Addr().String(), done
}

// runExchangeSide plays one side of recs on conn: it writes its own records and reads the peer's. After each write,
// the peer sends one byte once it has read the record, so the writer's next record leaves in a segment of its own.
// When the next record comes from the peer, the writer also acknowledges that ack, and the peer waits for that before
// writing, so its ack and its record can't be merged into one segment (by autocorking, for example).
func runExchangeSide(conn net.Conn, recs []tlsTestRecord, server bool) error {
	ack := make([]byte, 1)
	for i, rec := range recs {
		turnPasses := i+1 < len(recs) && recs[i+1].fromServer != rec.fromServer
		if rec.fromServer == server {
			if _, err := conn.Write(rec.data); err != nil {
				return err
			}
			if _, err := io.ReadFull(conn, ack); err != nil {
				return err
			}
			if turnPasses {
				if _, err := conn.Write(ack); err != nil {
					return err
				}
			}
			continue
		}
		if _, err := io.ReadFull(conn, make([]byte, len(rec.data))); err != nil {
			return err
		}
		if _, err := conn.Write(ack); err != nil {
			return err
		}
		if turnPasses {
			if _, err := io.ReadFull(conn, ack); err != nil {
				return err
			}
		}
	}
	return nil
}

// sendRawSegments sends payload on a new connection to addr in one write per piece, split at the given offsets. Go's
// TCP connections disable Nagle's algorithm, so each write leaves as its own segment.
func sendRawSegments(t *testing.T, addr string, payload []byte, offsets []int) {
	conn, err := tracertestutil.DialTCP("tcp", addr)
	require.NoError(t, err)
	defer tracertestutil.GracefulCloseTCP(conn)
	tracertestutil.SetTestDeadline(conn)
	start := 0
	for _, end := range append(offsets, len(payload)) {
		require.Less(t, start, end, "split offsets must increase")
		_, err = conn.Write(payload[start:end])
		require.NoError(t, err)
		start = end
	}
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

// splitFirstWriteConn sends its first write, which starts with the hello record, in two TCP segments split at the
// offset splitAt returns. Go's TCP connections disable Nagle's algorithm, so each write leaves as its own segment.
// With skipUnsplittable, writes that splitAt can't split are sent whole, and the first one it can split is split.
type splitFirstWriteConn struct {
	net.Conn
	splitAt          func([]byte) int
	skipUnsplittable bool
	written          bool
}

func (c *splitFirstWriteConn) Write(b []byte) (int, error) {
	if c.written {
		return c.Conn.Write(b)
	}
	at := c.splitAt(b)
	if at <= 0 || at >= len(b) {
		if c.skipUnsplittable {
			return c.Conn.Write(b)
		}
		return 0, fmt.Errorf("can't split a %d-byte write at %d", len(b), at)
	}
	c.written = true
	n, err := c.Conn.Write(b[:at])
	if err != nil {
		return n, err
	}
	m, err := c.Conn.Write(b[at:])
	return n + m, err
}

// splitBeforeExtension returns a split function that splits a hello record of the given handshake type just before
// the extension extType.
func splitBeforeExtension(handshakeType byte, extType uint16) func([]byte) int {
	return func(record []byte) int {
		start, _ := findHelloExtension(record, handshakeType, extType)
		return start
	}
}

// splitAfterExtension returns a split function that splits a hello record of the given handshake type just after
// the extension extType.
func splitAfterExtension(handshakeType byte, extType uint16) func([]byte) int {
	return func(record []byte) int {
		_, end := findHelloExtension(record, handshakeType, extType)
		return end
	}
}

// findHelloExtension returns the offsets, in a record holding a hello of the given handshake type, of the start and
// end of the extension extType, or -1 if it isn't there.
func findHelloExtension(record []byte, handshakeType byte, extType uint16) (int, int) {
	u16 := func(off int) int { return int(binary.BigEndian.Uint16(record[off:])) }
	if len(record) < tlsRecordHeaderLen+tlsHandshakeHeaderLen || record[0] != tlsContentHandshake || record[tlsRecordHeaderLen] != handshakeType {
		return -1, -1
	}
	off := tlsRecordHeaderLen + tlsHandshakeHeaderLen + 2 + 32 // version, random
	off += 1 + int(record[off])                                // session_id
	if handshakeType == tlsHandshakeClientHello {
		off += 2 + u16(off)         // cipher_suites
		off += 1 + int(record[off]) // compression_methods
	} else {
		off += 2 + 1 // cipher_suite, compression_method
	}
	end := off + 2 + u16(off)
	for off += 2; off+4 <= end && off+4 <= len(record); {
		next := off + 4 + u16(off+2)
		if u16(off) == int(extType) {
			return off, next
		}
		off = next
	}
	return -1, -1
}

// dialThroughFlightCoalescer completes a TLS 1.2 handshake through a proxy that merges the server's first flight
// (ServerHello through ServerHelloDone) into one handshake record, and returns the proxy's port. With split, the
// record is sent in two TCP segments, the first one ending just after the ServerHello. Records only frame the
// handshake messages, so the client still completes the handshake.
func dialThroughFlightCoalescer(t *testing.T, split bool) uint16 {
	backend := startTLSServer(t, tls.VersionTLS12, nil)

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
		if messages[0] == tlsHandshakeServerHelloDone {
			return true
		}
		messages = messages[end:]
	}
	return false
}

// clientHelloWithExtensions builds a ClientHello record with `fillers` extensions (GREASE and unassigned types)
// before a supported_versions extension listing versions, which comes last.
func clientHelloWithExtensions(fillers int, versions []uint16) []byte {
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
	supportedVersions := []byte{byte(2 * len(versions))}
	for _, v := range versions {
		supportedVersions = binary.BigEndian.AppendUint16(supportedVersions, v)
	}
	addExtension(tlsExtSupportedVersions, supportedVersions)
	return clientHelloRecord(extensions)
}

// tls12ClientHelloEndingInPadding builds a ClientHello record without supported_versions, with a key_share extension
// of keyShareLen bytes and a final padding extension of paddingLen bytes.
func tls12ClientHelloEndingInPadding(keyShareLen, paddingLen int) []byte {
	var extensions []byte
	for _, ext := range []struct {
		typ uint16
		len int
	}{{tlsExtKeyShare, keyShareLen}, {tlsExtPadding, paddingLen}} {
		extensions = binary.BigEndian.AppendUint16(extensions, ext.typ)
		extensions = binary.BigEndian.AppendUint16(extensions, uint16(ext.len))
		extensions = append(extensions, make([]byte, ext.len)...)
	}
	return clientHelloRecord(extensions)
}

// clientHelloRecord builds a ClientHello record with a TLS 1.2 legacy_version and the given extensions.
func clientHelloRecord(extensions []byte) []byte {
	var hello []byte
	hello = binary.BigEndian.AppendUint16(hello, tls.VersionTLS12) // legacy_version
	hello = append(hello, make([]byte, 32)...)                     // random
	hello = append(hello, 32)                                      // session_id length
	hello = append(hello, make([]byte, 32)...)                     // session_id
	hello = append(hello, 0, 2, 0x13, 0x01)                        // cipher_suites: TLS_AES_128_GCM_SHA256
	hello = append(hello, 1, 0)                                    // compression_methods: null
	hello = binary.BigEndian.AppendUint16(hello, uint16(len(extensions)))
	hello = append(hello, extensions...)

	handshake := []byte{tlsHandshakeClientHello, byte(len(hello) >> 16), byte(len(hello) >> 8), byte(len(hello))}
	handshake = append(handshake, hello...)

	record := []byte{tlsContentHandshake, 0x03, 0x01}
	record = binary.BigEndian.AppendUint16(record, uint16(len(handshake)))
	return append(record, handshake...)
}

// clientHelloWithKeyShareFirst builds a ClientHello record with a key_share extension of keyShareLen bytes followed
// by supported_versions.
func clientHelloWithKeyShareFirst(keyShareLen int, versions []uint16) []byte {
	record := clientHelloWithExtensions(0, versions)
	// extensions_length follows the record and handshake headers, version, random, 32-byte session_id, one cipher
	// suite, and the null compression method.
	extensionsLengthOffset := tlsRecordHeaderLen + tlsHandshakeHeaderLen + 2 + 32 + 1 + 32 + 4 + 2
	keyShare := binary.BigEndian.AppendUint16(nil, tlsExtKeyShare)
	keyShare = binary.BigEndian.AppendUint16(keyShare, uint16(keyShareLen))
	keyShare = append(keyShare, make([]byte, keyShareLen)...)

	out := slices.Concat(record[:extensionsLengthOffset+2], keyShare, record[extensionsLengthOffset+2:])
	addLen16 := func(off int) {
		binary.BigEndian.PutUint16(out[off:], binary.BigEndian.Uint16(out[off:])+uint16(len(keyShare)))
	}
	addLen16(3) // record length
	handshakeLen := int(out[6])<<16 | int(out[7])<<8 | int(out[8]) + len(keyShare)
	out[6], out[7], out[8] = byte(handshakeLen>>16), byte(handshakeLen>>8), byte(handshakeLen)
	addLen16(extensionsLengthOffset)
	return out
}

// serverHelloRecord builds a TLS 1.3 ServerHello record. With malformed, its extensions_length runs past the hello.
func serverHelloRecord(malformed bool) []byte {
	var extensions []byte
	extensions = binary.BigEndian.AppendUint16(extensions, tlsExtSupportedVersions)
	extensions = binary.BigEndian.AppendUint16(extensions, 2)
	extensions = binary.BigEndian.AppendUint16(extensions, tls.VersionTLS13)
	extensionsLength := uint16(len(extensions))
	if malformed {
		extensionsLength = 0xfff0
	}

	var hello []byte
	hello = binary.BigEndian.AppendUint16(hello, tls.VersionTLS12) // legacy_version
	hello = append(hello, make([]byte, 32)...)                     // random
	hello = append(hello, 32)                                      // session_id length
	hello = append(hello, make([]byte, 32)...)                     // session_id
	hello = binary.BigEndian.AppendUint16(hello, tls.TLS_AES_128_GCM_SHA256)
	hello = append(hello, 0) // compression_method: null
	hello = binary.BigEndian.AppendUint16(hello, extensionsLength)
	hello = append(hello, extensions...)

	handshake := []byte{tlsHandshakeServerHello, byte(len(hello) >> 16), byte(len(hello) >> 8), byte(len(hello))}
	handshake = append(handshake, hello...)

	record := []byte{tlsContentHandshake, 0x03, 0x03}
	record = binary.BigEndian.AppendUint16(record, uint16(len(handshake)))
	return append(record, handshake...)
}

// helloShapedPayload builds a handshake record header announcing recordLength, followed by a ClientHello header
// announcing helloLength, the hello version, and body.
func helloShapedPayload(recordLength uint16, helloLength uint32, version uint16, body []byte) []byte {
	payload := []byte{tlsContentHandshake, 0x03, 0x01}
	payload = binary.BigEndian.AppendUint16(payload, recordLength)
	payload = append(payload, tlsHandshakeClientHello, byte(helloLength>>16), byte(helloLength>>8), byte(helloLength))
	payload = binary.BigEndian.AppendUint16(payload, version)
	return append(payload, body...)
}

// tls13HandshakeWithServerConfig completes a TLS 1.3 handshake with a server whose configuration configure changes,
// and which sends the first write that split can split in two TCP segments. It returns the server's port.
func tls13HandshakeWithServerConfig(t *testing.T, configure func(*tls.Config), split func([]byte) int) uint16 {
	addr := startTLSServerWithConfig(t, tls.VersionTLS13, configure, func(c net.Conn) net.Conn {
		return &splitFirstWriteConn{Conn: c, splitAt: split, skipUnsplittable: true}
	})
	conn, err := tracertestutil.DialTCP("tcp", addr)
	require.NoError(t, err)
	defer conn.Close()
	tlsConn := tls.Client(conn, &tls.Config{
		MinVersion:             tls.VersionTLS13,
		MaxVersion:             tls.VersionTLS13,
		InsecureSkipVerify:     true,
		SessionTicketsDisabled: true,
	})
	require.NoError(t, tlsConn.Handshake())
	return portOf(t, addr)
}

// splitServerHelloBeforeSupportedVersions splits a record holding a ServerHello, but not a HelloRetryRequest, just
// before its supported_versions extension.
func splitServerHelloBeforeSupportedVersions(record []byte) int {
	randomStart := tlsRecordHeaderLen + tlsHandshakeHeaderLen + 2
	if len(record) < randomStart+len(helloRetryRequestRandom) || bytes.Equal(record[randomStart:randomStart+len(helloRetryRequestRandom)], helloRetryRequestRandom) {
		return -1
	}
	start, _ := findHelloExtension(record, tlsHandshakeServerHello, tlsExtSupportedVersions)
	return start
}

// sameHandshakeViewWithFewerTags completes a TLS 1.2 handshake, then replaces its TLS tags entry with one of the same
// handshake that only has the offered versions, and sends more data so the connection reads it. It returns the
// server's port. The connection is only reported once it is closed, so its tags are those it held last.
func sameHandshakeViewWithFewerTags(t *testing.T, tr *Tracer) uint16 {
	addr := startTLSServerWithConfig(t, tls.VersionTLS12, nil, nil)
	serverAddr, err := net.ResolveTCPAddr("tcp", addr)
	require.NoError(t, err)
	port := portOf(t, addr)

	conn, err := net.DialTimeout("tcp", addr, time.Second)
	require.NoError(t, err)
	tracertestutil.SetTestDeadline(conn)
	tlsConn := tls.Client(conn, &tls.Config{
		MinVersion:             tls.VersionTLS12,
		MaxVersion:             tls.VersionTLS12,
		InsecureSkipVerify:     true,
		SessionTicketsDisabled: true,
	})
	require.NoError(t, tlsConn.Handshake())

	tagsMap, err := tr.GetMap(probes.EnhancedTLSTagsMap)
	require.NoError(t, err)
	key := normalizedClassificationKey(conn.LocalAddr(), serverAddr)
	var view netebpf.TLSTagsWrapper
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		require.NoError(ct, tagsMap.Lookup(unsafe.Pointer(&key), unsafe.Pointer(&view)))
		require.Equal(ct, uint16(tls.VersionTLS12), view.Info.Chosen_version)
		require.NotZero(ct, view.Info.Cipher_suite)
	}, 3*time.Second, 100*time.Millisecond, "no TLS tags for the connection")
	// Let the connection take the full tags before the view loses some.
	_, err = tlsConn.Write([]byte("ping"))
	require.NoError(t, err)
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		tags, ok := tlsConnectionTags(ct, tr, port)
		require.True(ct, ok, "connection not reported")
		require.Contains(ct, tags, ddtls.VersionTags[tls.VersionTLS12])
	}, 3*time.Second, 100*time.Millisecond, "the connection didn't take the full tags")

	view.Info.Chosen_version = 0
	view.Info.Cipher_suite = 0
	require.NoError(t, tagsMap.Put(unsafe.Pointer(&key), unsafe.Pointer(&view)))
	_, err = tlsConn.Write([]byte("ping"))
	require.NoError(t, err)
	require.NoError(t, conn.Close())
	return port
}

// leakedKeyExchangeGroup is put in a leaked TLS tags entry, so a stale group stands out. Go negotiates no such group.
const leakedKeyExchangeGroup uint16 = 0x0100

// leakedAlertDescription is put in a leaked TLS tags entry, so a stale alert stands out on a completed handshake.
const leakedAlertDescription uint8 = tlsAlertHandshakeFailure

// reuseTupleAfterLeak completes a TLS 1.2 handshake, then a TLS 1.3 one on the same 5-tuple, and returns the server's
// port. Between the two, it puts back the TLS tags entry of the first connection, as if its deletion had been missed,
// and, if leakedStack is set, that protocol stack. The first connection is consumed from the tracer, so the port only
// matches the second one.
func reuseTupleAfterLeak(t *testing.T, tr *Tracer, leakedStack *netebpf.ProtocolStack) uint16 {
	return reuseTupleAfterLeakVersions(t, tr, leakedStack, tls.VersionTLS12, tls.VersionTLS13)
}

// reuseTupleAfterLeakVersions is reuseTupleAfterLeak with the first and second connections negotiating first and
// second. The leaked entry also gets leakedKeyExchangeGroup and leakedAlertDescription.
func reuseTupleAfterLeakVersions(t *testing.T, tr *Tracer, leakedStack *netebpf.ProtocolStack, first, second uint16) uint16 {
	addr := startTLSServerWithConfig(t, tls.VersionTLS12, func(cfg *tls.Config) {
		cfg.MaxVersion = tls.VersionTLS13
	}, nil)
	serverAddr, err := net.ResolveTCPAddr("tcp", addr)
	require.NoError(t, err)
	port := portOf(t, addr)

	// A free port for the client
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	clientAddr := ln.Addr().(*net.TCPAddr)
	require.NoError(t, ln.Close())

	dialer := net.Dialer{
		LocalAddr: clientAddr,
		Timeout:   time.Second,
		Control: func(_, _ string, c syscall.RawConn) error {
			var sockErr error
			err := c.Control(func(fd uintptr) {
				sockErr = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1)
			})
			if err != nil {
				return err
			}
			return sockErr
		},
	}
	handshake := func(version uint16) *net.TCPConn {
		conn, err := dialer.Dial("tcp", addr)
		require.NoError(t, err)
		tracertestutil.SetTestDeadline(conn)
		tlsConn := tls.Client(conn, &tls.Config{
			MinVersion:             version,
			MaxVersion:             version,
			InsecureSkipVerify:     true,
			SessionTicketsDisabled: true,
			CipherSuites:           []uint16{tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256},
		})
		require.NoError(t, tlsConn.Handshake())
		return conn.(*net.TCPConn)
	}

	tagsMap, err := tr.GetMap(probes.EnhancedTLSTagsMap)
	require.NoError(t, err)
	key := normalizedClassificationKey(clientAddr, serverAddr)

	firstConn := handshake(first)
	var leaked netebpf.TLSTagsWrapper
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		require.NoError(ct, tagsMap.Lookup(unsafe.Pointer(&key), unsafe.Pointer(&leaked)))
		require.Equal(ct, first, leaked.Info.Chosen_version)
	}, 3*time.Second, 100*time.Millisecond, "no TLS tags for the first connection")
	// Offered versions the second connection doesn't offer, and a group it doesn't negotiate, so leaked ones stand out
	leaked.Info.Offered_versions |= ddtls.OfferedTLSVersion10 | ddtls.OfferedTLSVersion11
	leaked.Info.Key_exchange_group = leakedKeyExchangeGroup
	leaked.Info.Alert_description = leakedAlertDescription

	// Close with a reset, so neither end lingers in TIME_WAIT and the 5-tuple can be reused at once.
	require.NoError(t, firstConn.SetLinger(0))
	require.NoError(t, firstConn.Close())
	seen := false
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		payload, cleanup := getConnections(ct, tr)
		defer cleanup()
		for _, c := range payload.Conns {
			seen = seen || (c.DPort == port && c.SPort == uint16(clientAddr.Port))
		}
		require.True(ct, seen, "first connection not reported")
	}, 3*time.Second, 100*time.Millisecond)

	require.NoError(t, tagsMap.Put(unsafe.Pointer(&key), unsafe.Pointer(&leaked)))
	if leakedStack != nil {
		setConnectionProtocolForAddrs(t, tr, clientAddr, serverAddr, *leakedStack)
	}

	secondConn := handshake(second)
	defer secondConn.Close()
	return port
}

// ssl30Hello builds an SSL 3.0 ClientHello or ServerHello record, without extensions, that offers or selects
// ssl30CipherSuite.
func ssl30Hello(handshakeType byte) []byte {
	var hello []byte
	hello = binary.BigEndian.AppendUint16(hello, ddtls.VersionSSL30)
	hello = append(hello, make([]byte, 32)...) // random
	hello = append(hello, 0)                   // empty session_id
	if handshakeType == tlsHandshakeClientHello {
		hello = binary.BigEndian.AppendUint16(hello, 2) // cipher_suites length
		hello = binary.BigEndian.AppendUint16(hello, ssl30CipherSuite)
		hello = append(hello, 1, 0) // compression_methods: null
	} else {
		hello = binary.BigEndian.AppendUint16(hello, ssl30CipherSuite)
		hello = append(hello, 0) // compression_method: null
	}
	handshake := []byte{handshakeType, byte(len(hello) >> 16), byte(len(hello) >> 8), byte(len(hello))}
	handshake = append(handshake, hello...)

	record := []byte{tlsContentHandshake, 0x03, 0x00}
	record = binary.BigEndian.AppendUint16(record, uint16(len(handshake)))
	return append(record, handshake...)
}

func tlsExtension(typ uint16, data []byte) []byte {
	extension := binary.BigEndian.AppendUint16(nil, typ)
	extension = binary.BigEndian.AppendUint16(extension, uint16(len(data)))
	return append(extension, data...)
}

// serverKeyShare builds a ServerHello key_share extension holding one entry for group with a keyLength-byte key.
func serverKeyShare(group tls.CurveID, keyLength int) []byte {
	entry := binary.BigEndian.AppendUint16(nil, uint16(group))
	entry = binary.BigEndian.AppendUint16(entry, uint16(keyLength))
	return tlsExtension(tlsExtKeyShare, append(entry, make([]byte, keyLength)...))
}

// serverHelloWithExtensions builds a TLS 1.3 ServerHello record, or a HelloRetryRequest if hrr is set, with the
// given encoded extensions, in order.
func serverHelloWithExtensions(hrr bool, extensions ...[]byte) []byte {
	var encoded []byte
	for _, extension := range extensions {
		encoded = append(encoded, extension...)
	}

	var hello []byte
	hello = binary.BigEndian.AppendUint16(hello, tls.VersionTLS12) // legacy_version
	if hrr {
		hello = append(hello, helloRetryRequestRandom...)
	} else {
		hello = append(hello, make([]byte, 32)...)
	}
	hello = append(hello, 32)                                                // legacy_session_id_echo length
	hello = append(hello, make([]byte, 32)...)                               // legacy_session_id_echo
	hello = binary.BigEndian.AppendUint16(hello, tls.TLS_AES_128_GCM_SHA256) // cipher_suite
	hello = append(hello, 0)                                                 // legacy_compression_method
	hello = binary.BigEndian.AppendUint16(hello, uint16(len(encoded)))
	hello = append(hello, encoded...)

	handshake := []byte{tlsHandshakeServerHello, byte(len(hello) >> 16), byte(len(hello) >> 8), byte(len(hello))}
	handshake = append(handshake, hello...)

	record := []byte{tlsContentHandshake, 0x03, 0x03}
	record = binary.BigEndian.AppendUint16(record, uint16(len(handshake)))
	return append(record, handshake...)
}
