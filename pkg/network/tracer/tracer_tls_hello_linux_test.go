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
	"sync"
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
	tlsRecordHeaderLen        = 5
	tlsHandshakeHeaderLen     = 4
	tlsContentHandshake       = 0x16
	tlsContentApplicationData = 0x17
	tlsContentAlert           = 0x15
	tlsAlertLevelWarning      = 1
	tlsAlertLevelFatal        = 2
	tlsAlertHandshakeFailure  = 40
	tlsAlertProtocolVersion   = 70
	tlsAlertBadCertificate    = 42
	tlsAlertUnknownCA         = 48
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
	tlsExtCookie                   = 0x002c
	tlsExtSupportedGroups          = 0x000a
	tlsExtPadding                  = 0x0015
	tlsExtRenegotiationInfo        = 0xff01
	tlsVersionGrease               = 0x3a3a
	// version0200 is a little-endian 2, which no SSL or TLS version uses (SSL 2.0 is 0x0002)
	version0200 = 0x0200
	// bogusVersion is neither a TLS version nor a cipher suite in use
	bogusVersion = 0x5c36
	// TLS_RSA_WITH_3DES_EDE_CBC_SHA, an SSL 3.0 cipher suite
	ssl30CipherSuite = 0x000a
)

// serverHelloSeenFinal is set in tls_info_wrapper_t's flags once a ServerHello that isn't a HelloRetryRequest has been
// seen.
const serverHelloSeenFinal = netebpf.TLSServerHelloSeenAny | netebpf.TLSServerHelloSeenFinal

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
	// afterHandshakeOutcome sends a TLS 1.3 ServerHello with an X25519 key share and then each of payloads, each in its
	// own segment, on one connection. Once the server has read them all, so the socket filter has seen them, it checks
	// that the connection's TLS tags entry still holds the handshake's version, cipher suite and key exchange group. The
	// connection's reported tags keep the first value of each field whatever later hellos do, so only this entry tells
	// whether a later hello replaced them. If outcome is set, it is the only hello outcome counter that grows after the
	// first ServerHello, which also counts as parsed.
	afterHandshakeOutcome := func(outcome *tlsTelemetryCounter, payloads ...[]byte) func(t *testing.T) uint16 {
		return func(t *testing.T) uint16 {
			baseline := serverHelloWithExtensions(false, tlsExtension(tlsExtSupportedVersions, binary.BigEndian.AppendUint16(nil, tls.VersionTLS13)), serverKeyShare(tls.X25519, 32))
			recs := []tlsTestRecord{{data: baseline}}
			for _, payload := range payloads {
				recs = append(recs, tlsTestRecord{data: payload})
			}
			addr, done := startExchangeServer(t, recs)
			serverAddr, err := net.ResolveTCPAddr("tcp", addr)
			require.NoError(t, err)
			conn, err := tracertestutil.DialTCP("tcp", addr)
			require.NoError(t, err)
			defer tracertestutil.GracefulCloseTCP(conn)
			tracertestutil.SetTestDeadline(conn)
			// The server acknowledges each record once read, so the socket filter has seen the first ServerHello.
			require.NoError(t, runExchangeSide(conn, recs[:1], false))
			before := readTracerTelemetry(t, tr)
			require.NoError(t, runExchangeSide(conn, recs[1:], false))
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				require.FailNow(t, "the server didn't read every payload")
			}
			after := readTracerTelemetry(t, tr)
			if outcome != nil {
				for _, counter := range []tlsTelemetryCounter{helloParsedCounter, helloTruncatedCounter, helloExtLimitCounter, helloMalformedCounter} {
					if counter.name == outcome.name {
						require.Greater(t, counter.get(after), counter.get(before), "the later hello didn't count as %s", counter.name)
					} else {
						require.Equal(t, counter.get(before), counter.get(after), "the later hello counted as %s", counter.name)
					}
				}
			}

			tagsMap, err := tr.GetMap(probes.EnhancedTLSTagsMap)
			require.NoError(t, err)
			key := normalizedClassificationKey(conn.LocalAddr(), serverAddr)
			var view netebpf.TLSTagsWrapper
			require.NoError(t, tagsMap.Lookup(unsafe.Pointer(&key), unsafe.Pointer(&view)))
			require.Equal(t, uint16(tls.VersionTLS13), view.Info.Chosen_version)
			require.Equal(t, uint16(tls.TLS_AES_128_GCM_SHA256), view.Info.Cipher_suite)
			require.Equal(t, uint16(tls.X25519), view.Info.Key_exchange_group)
			return portOf(t, addr)
		}
	}
	afterHandshake := func(payloads ...[]byte) func(t *testing.T) uint16 {
		return afterHandshakeOutcome(nil, payloads...)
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
	otherGroupTag := fmt.Sprintf("%s0x%04X", ddtls.TagTLSKeyExchangeGroup, uint16(tls.X25519MLKEM768))
	otherCipherTag := fmt.Sprintf("%s0x%04X", ddtls.TagTLSCipherSuiteID, tls.TLS_AES_256_GCM_SHA384)
	leakedOfferedGroupTag := fmt.Sprintf("%s0x%04X", ddtls.TagTLSClientOfferedGroup, 0x11EC)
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
	tls13CipherTag := fmt.Sprintf("%s0x%04X", ddtls.TagTLSCipherSuiteID, tls.TLS_AES_128_GCM_SHA256)
	bogusCipherTag := fmt.Sprintf("%s0x%04X", ddtls.TagTLSCipherSuiteID, bogusVersion)
	recordVersion0200 := serverHelloRecord(false)
	binary.BigEndian.PutUint16(recordVersion0200[1:], version0200)
	// A ServerHello whose claimed length runs past the packet, with extensions that continue past it
	truncatedServerHello := serverHelloPastPacket(bogusVersion)
	// A TLS 1.3 ServerHello with a P-256 key share before supported_versions, split inside the key share
	p256ServerHello := serverHelloWithExtensions(false, serverKeyShare(tls.CurveP256, 65), tlsExtension(tlsExtSupportedVersions, binary.BigEndian.AppendUint16(nil, tls.VersionTLS13)))
	p256KeyShareStart, _ := findHelloExtension(p256ServerHello, tlsHandshakeServerHello, tlsExtKeyShare)
	p256Split := p256KeyShareStart + 8
	p256GroupTag := fmt.Sprintf("%s0x%04X", ddtls.TagTLSKeyExchangeGroup, uint16(tls.CurveP256))
	// A TLS 1.3 ServerHello, and where its extensions_length starts
	tls13ServerHello := serverHelloWithExtensions(false, tlsExtension(tlsExtSupportedVersions, binary.BigEndian.AppendUint16(nil, tls.VersionTLS13)))
	tls13ServerHelloExtensionsLength := tlsRecordHeaderLen + tlsHandshakeHeaderLen + 2 + 32 + 1 + 32 + 2 + 1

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
	// A ServerHello without supported_versions, as a TLS 1.2 server writes it, whose first extension is long enough
	// to be split
	tls12ServerHello := serverHelloWithExtensions(false, tlsExtension(tlsExtPadding, make([]byte, 1200)), tlsExtension(tlsExtRenegotiationInfo, []byte{0}))
	tls12ServerHelloPaddingStart, _ := findHelloExtension(tls12ServerHello, tlsHandshakeServerHello, tlsExtPadding)

	// hrrNeverCompleted holds a ClientHello with a non-zero random, a HelloRetryRequest, the same ClientHello again,
	// and the start of a ServerHello that ends inside its key share, before supported_versions. hrrNeverCompletedSplits
	// puts each in its own segment.
	randomClientHello := clientHelloWithExtensions(4, []uint16{tls.VersionTLS13})
	copy(randomClientHello[tlsRecordHeaderLen+tlsHandshakeHeaderLen+2:], bytes.Repeat([]byte{0x5a}, 32))
	selectedVersion := tlsExtension(tlsExtSupportedVersions, binary.BigEndian.AppendUint16(nil, tls.VersionTLS13))
	retryRequest := serverHelloWithExtensions(true, selectedVersion, tlsExtension(tlsExtKeyShare, binary.BigEndian.AppendUint16(nil, uint16(tls.X25519MLKEM768))))
	keyShareFirstHello := serverHelloWithExtensions(false, serverKeyShare(tls.X25519MLKEM768, 1120), selectedVersion)
	keyShareFirstStart, _ := findHelloExtension(keyShareFirstHello, tlsHandshakeServerHello, tlsExtKeyShare)
	pqGroupTag := fmt.Sprintf("%s0x%04X", ddtls.TagTLSKeyExchangeGroup, uint16(tls.X25519MLKEM768))
	// A TLS 1.3 ServerHello without key_share, split inside the padding before supported_versions
	noKeyShareServerHello := serverHelloWithExtensions(false, tlsExtension(tlsExtPadding, make([]byte, 600)), selectedVersion)
	noKeyShareSplit, _ := findHelloExtension(noKeyShareServerHello, tlsHandshakeServerHello, tlsExtPadding)
	noKeyShareSplit += 300
	// The same with MAX_EXTENSIONS (32) empty extensions between the padding and supported_versions
	extLimitExtensions := [][]byte{tlsExtension(tlsExtPadding, make([]byte, 600))}
	for i := range 33 {
		extLimitExtensions = append(extLimitExtensions, tlsExtension(uint16(0xfe00+i), nil))
	}
	extLimitServerHello := serverHelloWithExtensions(false, append(extLimitExtensions, selectedVersion)...)
	extLimitSplit, _ := findHelloExtension(extLimitServerHello, tlsHandshakeServerHello, tlsExtPadding)
	extLimitSplit += 300
	hrrNeverCompleted := slices.Concat(randomClientHello, retryRequest, randomClientHello, keyShareFirstHello[:keyShareFirstStart+600])
	hrrNeverCompletedSplits := []int{
		len(randomClientHello),
		len(randomClientHello) + len(retryRequest),
		2*len(randomClientHello) + len(retryRequest),
	}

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
			// The parse resumes in the next segment, which starts with supported_versions. The legacy version alone would
			// wrongly report TLS 1.2 for a TLS 1.3 connection.
			name:     "TLS13-ServerHello-Split-Before-Supported-Versions",
			run:      tls13Handshake(nil, splitBeforeExtension(tlsHandshakeServerHello, tlsExtSupportedVersions)),
			validate: expectTLS([]string{chosenTLS13, offeredTLS13}, []string{chosenTLS12, offeredTLS12}, cipherPresent),
			counters: []tlsTelemetryCounter{helloContinuedCounter, helloParsedCounter},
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
			validate: expectTLS([]string{chosenTLS13, offeredTLS13}, []string{chosenTLS12, offeredTLS12, offeredTLS10, offeredTLS11, tls12CipherTag, leakedGroupTag, leakedAlertTag, leakedOfferedGroupTag}, cipherPresent),
		},
		{
			// A TLS 1.2 handshake has no key_share, so only the new ClientHello can clear the leaked group.
			name: "Tuple-Reuse-Leaked-Tags-TLS12-After-TLS13",
			run: func(t *testing.T) uint16 {
				return reuseTupleAfterLeakVersions(t, tr, nil, tls.VersionTLS13, tls.VersionTLS12, nil)
			},
			validate: expectTLS([]string{chosenTLS12, offeredTLS12, tls12CipherTag}, []string{chosenTLS13, offeredTLS13, offeredTLS10, offeredTLS11, leakedGroupTag, leakedAlertTag, leakedOfferedGroupTag}, cipherPresent),
		},
		{
			// The new ClientHello is split before supported_versions: its first segment has the random, so it clears
			// the leaked tags before its parse resumes in the next segment.
			name: "Tuple-Reuse-Leaked-Tags-Split-ClientHello",
			run: func(t *testing.T) uint16 {
				return reuseTupleAfterLeakVersions(t, tr, nil, tls.VersionTLS12, tls.VersionTLS13, splitBeforeExtension(tlsHandshakeClientHello, tlsExtSupportedVersions))
			},
			validate: expectTLS([]string{chosenTLS13, offeredTLS13}, []string{chosenTLS12, offeredTLS12, offeredTLS10, offeredTLS11, tls12CipherTag, leakedGroupTag, leakedAlertTag, leakedOfferedGroupTag}, cipherPresent),
			counters: []tlsTelemetryCounter{helloContinuedCounter},
		},
		{
			// Another view of the same handshake, such as a NAT'd tuple's, has fewer tags: the connection keeps its own.
			name:     "Same-Handshake-View-With-Fewer-Tags",
			run:      func(t *testing.T) uint16 { return sameHandshakeViewWithFewerTags(t, tr) },
			validate: expectTLS([]string{chosenTLS12, offeredTLS12}, nil, cipherPresent),
		},
		{
			// A TLS 1.3 ServerHello of another handshake reaches the tuple's entry after this connection's ClientHello,
			// so that ClientHello did not clear it: this connection's TLS 1.2 ServerHello must not keep its group.
			name: "TLS12-ServerHello-After-Another-Handshakes-TLS13-ServerHello",
			run: func(t *testing.T) uint16 {
				other := otherHandshakeTLS13Tags
				other.Alert_description = leakedAlertDescription
				return serverHelloAfterOtherHandshake(t, tr, tls.VersionTLS12, nil, other)
			},
			validate: expectTLS([]string{chosenTLS12, offeredTLS12, offeredTLS13, tls12CipherTag}, []string{chosenTLS13, otherGroupTag, otherCipherTag, leakedAlertTag}, cipherPresent),
		},
		{
			// The same with another handshake's TLS 1.2 ServerHello, and this connection's TLS 1.3 ServerHello split
			// before supported_versions, whose continuation gives up before reading it: the version it can't read must
			// not be the other handshake's.
			name: "TLS13-ServerHello-Split-Before-Supported-Versions-After-Another-Handshakes-TLS12-ServerHello",
			run: func(t *testing.T) uint16 {
				return serverHelloAfterOtherHandshake(t, tr, tls.VersionTLS13, serverHelloSegmentsTruncatedBeforeSupportedVersions, netebpf.TLSTags{
					Chosen_version: tls.VersionTLS12,
					Cipher_suite:   tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,
				})
			},
			validate: expectTLS([]string{offeredTLS12, offeredTLS13}, []string{chosenTLS12, chosenTLS13, tls12CipherTag}, cipherPresent),
			counters: []tlsTelemetryCounter{helloContinuedCounter, helloTruncatedCounter},
		},
		{
			// The accepted limitation: another handshake's tags with this connection's cipher suite make its split
			// ServerHello a later one of the same handshake, which publishes nothing before its version, so the entry
			// keeps the other handshake's group. crypto/tls picks TLS_AES_128_GCM_SHA256 where AES-GCM has hardware support.
			name: "TLS13-ServerHello-Split-Before-Supported-Versions-After-Same-Cipher-Suite-Handshake",
			run: func(t *testing.T) uint16 {
				return serverHelloAfterOtherHandshake(t, tr, tls.VersionTLS13, serverHelloSegmentsTruncatedBeforeSupportedVersions, netebpf.TLSTags{
					Cipher_suite:       tls.TLS_AES_128_GCM_SHA256,
					Key_exchange_group: leakedKeyExchangeGroup,
				})
			},
			validate: expectTLS([]string{offeredTLS13, tls13CipherTag, leakedGroupTag}, []string{chosenTLS12, chosenTLS13}, cipherPresent),
			counters: []tlsTelemetryCounter{helloContinuedCounter, helloTruncatedCounter},
		},
		{
			// This connection's TLS 1.3 ServerHello is split before supported_versions, and another handshake's TLS 1.2
			// ServerHello tags, with a group and an alert, reach the tuple's entry between its two segments. The
			// continuation must not add its version to the other handshake's tags.
			name:     "TLS13-ServerHello-Continuation-After-Another-Handshakes-TLS12-ServerHello",
			run:      func(t *testing.T) uint16 { return serverHelloContinuationAfterOtherHandshake(t, tr) },
			validate: expectTLS([]string{chosenTLS13, offeredTLS13}, []string{chosenTLS12, tls12CipherTag, leakedGroupTag, leakedAlertTag}, cipherPresent),
			counters: []tlsTelemetryCounter{helloContinuedCounter, helloParsedCounter},
		},
		{
			// A ServerHello with key_share before supported_versions, as BoringSSL and rustls write it, is split inside
			// key_share, and another handshake's TLS 1.2 tags without a group reach the entry between its segments.
			// The group read in the first segment must survive the continuation's replace of the other tags.
			name:     "Key-Share-First-ServerHello-Continuation-After-Another-Handshakes-TLS12-ServerHello",
			run:      func(t *testing.T) uint16 { return keyShareFirstContinuationAfterOtherHandshake(t, tr, false) },
			validate: expectTLS([]string{chosenTLS13, pqGroupTag}, nil, cipherPresent),
			counters: []tlsTelemetryCounter{helloContinuedCounter, helloParsedCounter},
		},
		{
			// The same, with a continuation that ends truncated: the group it carries must not go to the other
			// handshake's tags.
			name:     "Key-Share-First-ServerHello-Truncated-Continuation-After-Another-Handshakes-TLS12-ServerHello",
			run:      func(t *testing.T) uint16 { return keyShareFirstContinuationAfterOtherHandshake(t, tr, true) },
			validate: expectTLS(nil, nil, cipherPresent),
			counters: []tlsTelemetryCounter{helloContinuedCounter, helloTruncatedCounter},
		},
		{
			// After the connection took its TLS 1.2 tags, a view without a ClientHello has another handshake's TLS 1.3
			// tags: the connection must not take its group.
			name: "View-Of-Another-Handshake-Without-ClientHello",
			run: func(t *testing.T) uint16 {
				return otherHandshakeViewWithoutClientHello(t, tr, tls.VersionTLS12, otherHandshakeTLS13Tags)
			},
			validate: expectTLS([]string{chosenTLS12, offeredTLS12, tls12CipherTag}, []string{chosenTLS13, otherGroupTag, otherCipherTag}, cipherPresent),
		},
		{
			// The same, with a view that has the other handshake's version and group but no cipher suite, so only the
			// version tells the handshakes apart. parse_server_hello never writes a version without a cipher suite, so
			// this view is made up to test the version check alone, which matters for real views where only the
			// version differs: TLS 1.0, 1.1 and 1.2 can negotiate the same CBC suite.
			name: "View-Of-Another-Handshake-Without-ClientHello-Or-Cipher-Suite",
			run: func(t *testing.T) uint16 {
				other := otherHandshakeTLS13Tags
				other.Cipher_suite = 0
				return otherHandshakeViewWithoutClientHello(t, tr, tls.VersionTLS12, other)
			},
			validate: expectTLS([]string{chosenTLS12, offeredTLS12, tls12CipherTag}, []string{chosenTLS13, otherGroupTag}, cipherPresent),
		},
		{
			// The same, with a view that has only another handshake's fatal alert, as a tuple that saw no ClientHello
			// records when the server rejects that handshake: the connection's completed handshake must not take it.
			name: "View-Of-Another-Handshake-Without-ClientHello-With-Alert",
			run: func(t *testing.T) uint16 {
				return otherHandshakeViewWithoutClientHello(t, tr, tls.VersionTLS12, netebpf.TLSTags{Alert_description: leakedAlertDescription})
			},
			validate: expectTLS([]string{chosenTLS12, offeredTLS12, tls12CipherTag}, []string{leakedAlertTag}, cipherPresent),
		},
		{
			// A TLS 1.3 ServerHello without key_share, split before supported_versions, and another handshake's TLS 1.3
			// tags with a group reach the entry between its segments. The continuation completes with this
			// ServerHello's version, and must drop the other handshake's group: this ServerHello has none to replace it.
			name: "ServerHello-Without-Key-Share-Continuation-After-Another-Handshakes-Group",
			run: func(t *testing.T) uint16 {
				view, port := rawServerHelloContinuationAfterOtherHandshake(t, tr, noKeyShareServerHello, noKeyShareSplit, otherHandshakeTLS13Tags)
				require.Equal(t, uint16(tls.TLS_AES_128_GCM_SHA256), view.Info.Cipher_suite, "the continuation kept another handshake's cipher suite")
				require.Equal(t, uint16(tls.VersionTLS13), view.Info.Chosen_version)
				require.Zero(t, view.Info.Key_exchange_group, "the continuation kept another handshake's group")
				return port
			},
			validate: expectTLS([]string{chosenTLS13}, []string{otherGroupTag, otherCipherTag}, cipherPresent),
			counters: []tlsTelemetryCounter{helloContinuedCounter, helloParsedCounter},
		},
		{
			// The same with another handshake's TLS 1.2 tags, with a DHE prime size, and a continuation that walks
			// MAX_EXTENSIONS extensions before supported_versions, so it ends without a version: it must not keep the
			// other handshake's version or DHE prime size.
			name: "ServerHello-Continuation-Extension-Limit-After-Another-Handshakes-TLS12-ServerHello",
			run: func(t *testing.T) uint16 {
				view, port := rawServerHelloContinuationAfterOtherHandshake(t, tr, extLimitServerHello, extLimitSplit, netebpf.TLSTags{
					Chosen_version: tls.VersionTLS12,
					Cipher_suite:   tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,
					// 2,048 bits
					Dhe_prime_size: 32,
				})
				require.Equal(t, uint16(tls.TLS_AES_128_GCM_SHA256), view.Info.Cipher_suite, "the continuation kept another handshake's cipher suite")
				require.Zero(t, view.Info.Chosen_version, "the continuation kept another handshake's version")
				require.Zero(t, view.Info.Dhe_prime_size, "the continuation kept another handshake's DHE prime size")
				return port
			},
			validate: expectTLS(nil, []string{chosenTLS12, chosenTLS13, tls12CipherTag, ddtls.TagTLSDHEPrimeBits + "2048"}, cipherPresent),
			counters: []tlsTelemetryCounter{helloContinuedCounter, helloExtLimitCounter},
		},
		{
			// A view with the connection's own ClientHello random, but no ServerHello tags, has a fatal alert, as the
			// tuple that sees only the client's packets records when the client rejects the certificate after another
			// tuple saw the ServerHello. The connection must take that alert.
			name:     "Same-ClientHello-View-With-Alert-After-ServerHello-Tags",
			run:      func(t *testing.T) uint16 { return sameClientHelloViewWithAlert(t, tr) },
			validate: expectTLS([]string{chosenTLS12, offeredTLS12, tls12CipherTag, leakedAlertTag}, nil, cipherPresent),
		},
		{
			// The connection's TLS 1.3 ServerHello is split before supported_versions, so it has a cipher suite but no
			// version. A view without a ClientHello has another handshake's TLS 1.2 version and cipher suite: only the
			// cipher suite tells the handshakes apart, and the connection must not take that version.
			name: "Split-TLS13-ServerHello-View-Of-Another-Handshake-Without-ClientHello",
			run: func(t *testing.T) uint16 {
				return otherHandshakeViewWithoutClientHello(t, tr, tls.VersionTLS13, netebpf.TLSTags{
					Chosen_version: tls.VersionTLS12,
					Cipher_suite:   tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,
				})
			},
			validate: expectTLS([]string{offeredTLS13}, []string{chosenTLS12, chosenTLS13, tls12CipherTag}, cipherPresent),
			counters: []tlsTelemetryCounter{helloTruncatedCounter},
		},
		{
			// The same with a view that has only another handshake's fatal alert: a cipher suite without a version is
			// enough to show the connection got past the point where its handshake could have an alert.
			name: "Split-TLS13-ServerHello-View-Of-Another-Handshake-Without-ClientHello-With-Alert",
			run: func(t *testing.T) uint16 {
				return otherHandshakeViewWithoutClientHello(t, tr, tls.VersionTLS13, netebpf.TLSTags{Alert_description: leakedAlertDescription})
			},
			validate: expectTLS([]string{offeredTLS13}, []string{chosenTLS12, chosenTLS13, leakedAlertTag}, cipherPresent),
			counters: []tlsTelemetryCounter{helloTruncatedCounter},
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
			// The real ServerHello is split before supported_versions, and its parse resumes in the next segment.
			name: "HelloRetryRequest",
			run: func(t *testing.T) uint16 {
				return tls13HandshakeWithServerConfig(t, func(cfg *tls.Config) {
					cfg.CurvePreferences = []tls.CurveID{tls.CurveP256}
				}, splitServerHelloBeforeSupportedVersions)
			},
			validate: expectTLS([]string{chosenTLS13, offeredTLS13}, []string{chosenTLS12, offeredTLS12}, cipherPresent),
			counters: []tlsTelemetryCounter{helloContinuedCounter, helloParsedCounter},
		},
		{
			// A ClientHello, a HelloRetryRequest, the second ClientHello, and the first segment of a ServerHello whose
			// supported_versions never arrives. Only the HelloRetryRequest gives the version, so the second ClientHello,
			// which has the same random, must not clear it.
			name:     "HelloRetryRequest-Then-ServerHello-Never-Completed",
			run:      rawSplitClientHello(hrrNeverCompleted, at(hrrNeverCompletedSplits...)),
			validate: expectTLS([]string{chosenTLS13, offeredTLS13}, []string{chosenTLS12, offeredTLS12}, cipherPresent),
			counters: []tlsTelemetryCounter{helloContinuedCounter},
		},
		{
			// Only the first segment of a ServerHello is sent, cut inside its key share, as when the next one is lost to a
			// PMTU blackhole. With no HelloRetryRequest before it, the cipher suite and the group come from that segment,
			// published before the continuation state is dropped at close.
			name:     "ServerHello-First-Segment-Only",
			run:      rawClientHello(keyShareFirstHello[:keyShareFirstStart+600]),
			validate: expectTLS([]string{pqGroupTag}, []string{chosenTLS12, chosenTLS13}, cipherPresent),
			counters: []tlsTelemetryCounter{helloContinuedCounter},
		},
		{
			// A continued ServerHello whose extensions end without supported_versions chose TLS 1.2.
			name:     "TLS12-ServerHello-Split-Without-Supported-Versions",
			run:      rawSplitClientHello(tls12ServerHello, at(tls12ServerHelloPaddingStart+600)),
			validate: expectTLS([]string{chosenTLS12}, []string{chosenTLS13}, cipherPresent),
			counters: []tlsTelemetryCounter{helloContinuedCounter, helloParsedCounter},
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
		{
			// A ServerHello that selects something other than a TLS version is malformed and publishes no tag.
			name:     "ServerHello-Selects-Invalid-Version",
			run:      rawClientHello(serverHelloWithVersions(tls.VersionTLS12, bogusVersion, bogusVersion)),
			validate: expectTLS(nil, []string{chosenTLS12, chosenTLS13, bogusCipherTag}, cipherAbsent),
			counters: []tlsTelemetryCounter{helloMalformedCounter},
		},
		{
			// Only TLS 1.3 is selected through supported_versions (RFC 8446 Section 4.2.1).
			name:     "ServerHello-Selects-TLS12",
			run:      rawClientHello(serverHelloWithVersions(tls.VersionTLS12, tls.VersionTLS12, bogusVersion)),
			validate: expectTLS(nil, []string{chosenTLS12, chosenTLS13, bogusCipherTag}, cipherAbsent),
			counters: []tlsTelemetryCounter{helloMalformedCounter},
		},
		{
			// TLS 1.3 sets legacy_version to TLS 1.2 (RFC 8446 Section 4.1.3).
			name:     "ServerHello-Legacy-TLS13",
			run:      rawClientHello(serverHelloWithVersions(tls.VersionTLS13, 0, bogusVersion)),
			validate: expectTLS(nil, []string{chosenTLS12, chosenTLS13, bogusCipherTag}, cipherAbsent),
			counters: []tlsTelemetryCounter{helloMalformedCounter},
		},
		{
			// Data that looks like a ServerHello later in the connection must not replace the handshake's tags.
			name:     "ServerHello-Selecting-Invalid-Version-After-Handshake",
			run:      afterHandshake(serverHelloWithVersions(tls.VersionTLS12, bogusVersion, bogusVersion)),
			validate: expectTLS([]string{chosenTLS13, tls13CipherTag}, []string{bogusCipherTag}, cipherPresent),
			counters: []tlsTelemetryCounter{helloMalformedCounter},
		},
		{
			// A ServerHello whose parse stops before its version, and can't continue, publishes no cipher suite.
			name:     "ServerHello-Extension-Limit-Before-Supported-Versions",
			run:      rawClientHello(withServerHelloCipherSuite(serverHelloWithExtensions(false, slices.Concat(serverHelloFillers(32), tlsExtension(tlsExtSupportedVersions, binary.BigEndian.AppendUint16(nil, tls.VersionTLS13)))), bogusVersion)),
			validate: expectTLS(nil, []string{chosenTLS12, chosenTLS13}, cipherAbsent),
			counters: []tlsTelemetryCounter{helloExtLimitCounter},
		},
		{
			// The first segment ends before extensions_length: the walk resumes after it in the next segment.
			name:     "ServerHello-Split-Before-Extensions-Length",
			run:      rawSplitClientHello(tls13ServerHello, at(tls13ServerHelloExtensionsLength)),
			validate: expectTLS([]string{chosenTLS13, tls13CipherTag}, []string{chosenTLS12}, cipherPresent),
			counters: []tlsTelemetryCounter{helloContinuedCounter, helloParsedCounter},
		},
		{
			name:     "ServerHello-Split-Inside-Extensions-Length",
			run:      rawSplitClientHello(tls13ServerHello, at(tls13ServerHelloExtensionsLength+1)),
			validate: expectTLS([]string{chosenTLS13, tls13CipherTag}, []string{chosenTLS12}, cipherPresent),
			counters: []tlsTelemetryCounter{helloContinuedCounter, helloParsedCounter},
		},
		{
			// The sender re-segments its retransmit of the first segment before the parse moved past it: the shorter copy
			// replaces the pending hello, still publishing, and the rest completes it.
			name: "ServerHello-Start-Retransmitted-Shorter-Before-Continuation",
			run: func(t *testing.T) uint16 {
				return retransmittedServerHelloSegments(t, tr, p256ServerHello, p256Split, retransmitCase{copyEnd: p256Split - 8, outcome: retransmitReplaces, keepsPublish: true})
			},
			validate: expectTLS([]string{chosenTLS13, tls13CipherTag, p256GroupTag}, []string{chosenTLS12}, cipherPresent),
			counters: []tlsTelemetryCounter{helloContinuedCounter, helloParsedCounter},
		},
		{
			// A full copy of the first segment after the parse moved past it is ignored, and the hello completes from the
			// segment after the ones the parse has.
			name: "ServerHello-First-Segment-Retransmitted-After-Continuation",
			run: func(t *testing.T) uint16 {
				return retransmittedServerHelloSegments(t, tr, p256ServerHello, p256Split, retransmitCase{advanced: 8, copyEnd: p256Split, outcome: retransmitIgnored})
			},
			validate: expectTLS([]string{chosenTLS13, tls13CipherTag, p256GroupTag}, []string{chosenTLS12}, cipherPresent),
			counters: []tlsTelemetryCounter{helloContinuedCounter, helloParsedCounter},
		},
		{
			// The same with a shorter copy of the first segment.
			name: "ServerHello-Start-Retransmitted-Shorter-After-Continuation",
			run: func(t *testing.T) uint16 {
				return retransmittedServerHelloSegments(t, tr, p256ServerHello, p256Split, retransmitCase{advanced: 8, copyEnd: p256Split - 8, outcome: retransmitIgnored})
			},
			validate: expectTLS([]string{chosenTLS13, tls13CipherTag, p256GroupTag}, []string{chosenTLS12}, cipherPresent),
			counters: []tlsTelemetryCounter{helloContinuedCounter, helloParsedCounter},
		},
		{
			// A copy that starts after the hello's start and ends before where the parse has reached is ignored.
			name: "ServerHello-Middle-Retransmitted-After-Continuation",
			run: func(t *testing.T) uint16 {
				return retransmittedServerHelloSegments(t, tr, p256ServerHello, p256Split, retransmitCase{keepStart: true, advanced: 1, copyEnd: p256Split, outcome: retransmitIgnored})
			},
			validate: expectTLS([]string{chosenTLS13, tls13CipherTag, p256GroupTag}, []string{chosenTLS12}, cipherPresent),
			counters: []tlsTelemetryCounter{helloContinuedCounter, helloParsedCounter},
		},
		{
			// A retransmit merged with the next segment ends past where the parse has reached: it replaces the pending
			// hello, still publishing, and the rest completes it.
			name: "ServerHello-First-Segment-Retransmitted-With-Next-Segment",
			run: func(t *testing.T) uint16 {
				return retransmittedServerHelloSegments(t, tr, p256ServerHello, p256Split, retransmitCase{advanced: 1, copyEnd: p256Split + 4, outcome: retransmitReplaces, keepsPublish: true})
			},
			validate: expectTLS([]string{chosenTLS13, tls13CipherTag, p256GroupTag}, []string{chosenTLS12}, cipherPresent),
			counters: []tlsTelemetryCounter{helloContinuedCounter, helloParsedCounter},
		},
		{
			// A copy of the whole hello completes it: the pending hello is dropped, so the server's next records are
			// not taken for its continuation.
			name: "ServerHello-Retransmitted-Whole-After-Continuation",
			run: func(t *testing.T) uint16 {
				return retransmittedServerHelloSegments(t, tr, p256ServerHello, p256Split, retransmitCase{advanced: 1, copyEnd: len(p256ServerHello), outcome: retransmitCompletes})
			},
			validate: expectTLS([]string{chosenTLS13, tls13CipherTag, p256GroupTag}, nil, cipherPresent),
			counters: []tlsTelemetryCounter{helloParsedCounter},
		},
		{
			// A segment that starts before the pending hello's first byte is not a copy of it, but a new hello, as on a
			// reused tuple whose entry was left behind: it replaces the pending hello.
			name: "ServerHello-Before-Pending-Hello-Replaces-It",
			run: func(t *testing.T) uint16 {
				return retransmittedServerHelloSegments(t, tr, p256ServerHello, p256Split, retransmitCase{startDelta: 1, copyEnd: p256Split, outcome: retransmitReplaces})
			},
			validate: expectTLS([]string{tls13CipherTag, p256GroupTag}, []string{chosenTLS13}, cipherPresent),
			counters: []tlsTelemetryCounter{helloContinuedCounter},
		},
		{
			// The first ServerHello of a handshake that continues past the packet publishes its cipher suite right away,
			// as its next segment may never arrive, but no version.
			name:     "ServerHello-Longer-Than-Packet",
			run:      rawClientHello(truncatedServerHello),
			validate: expectTLS([]string{bogusCipherTag}, []string{chosenTLS12, chosenTLS13}, cipherPresent),
			counters: []tlsTelemetryCounter{helloContinuedCounter},
		},
		{
			// A later one of the same handshake, told by its cipher suite, publishes nothing until its version is read,
			// so the P-256 group in its key share, before the end of the packet, can't replace the handshake's. One with
			// another cipher suite is another handshake's, whose ClientHello the tuple may not have seen, and replaces
			// the tags.
			name:     "ServerHello-Longer-Than-Packet-After-Handshake",
			run:      afterHandshake(p256ServerHello[:p256Split]),
			validate: expectTLS([]string{chosenTLS13, tls13CipherTag}, nil, cipherPresent),
			counters: []tlsTelemetryCounter{helloContinuedCounter},
		},
		{
			// A later ServerHello that continues in the next segment, with a different group, publishes nothing from
			// either segment.
			name:     "Continued-ServerHello-After-Handshake",
			run:      afterHandshakeOutcome(&helloParsedCounter, p256ServerHello[:p256Split], p256ServerHello[p256Split:]),
			validate: expectTLS([]string{chosenTLS13, tls13CipherTag}, nil, cipherPresent),
			counters: []tlsTelemetryCounter{helloContinuedCounter, helloParsedCounter},
		},
		{
			// The same with the group read in the second segment, and the parse giving up after
			// TLS_HELLO_MAX_CONTINUATION_SEGMENTS segments: the carried group isn't published either.
			name: "Continued-ServerHello-After-Handshake-Over-Too-Many-Segments",
			run: afterHandshakeOutcome(&helloTruncatedCounter, p256ServerHello[:p256KeyShareStart], p256ServerHello[p256KeyShareStart:p256Split],
				p256ServerHello[p256Split:p256Split+12], p256ServerHello[p256Split+12:p256Split+32], p256ServerHello[p256Split+32:]),
			validate: expectTLS([]string{chosenTLS13, tls13CipherTag}, nil, cipherPresent),
			counters: []tlsTelemetryCounter{helloContinuedCounter, helloTruncatedCounter},
		},
		{
			name:     "Version-0200-ServerHello-After-Handshake",
			run:      afterHandshake(serverHelloWithVersions(version0200, 0, bogusVersion)),
			validate: expectTLS([]string{chosenTLS13, tls13CipherTag}, []string{bogusCipherTag}, cipherPresent),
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
		// The hello is consistent, but 0x0200 is no SSL or TLS version.
		"Hello-Shaped-Version-0200":     helloShapedPayload(46, 42, version0200, make([]byte, 40)),
		"Record-Version-0200":           recordVersion0200,
		"Application-Data-Version-0200": {tlsContentApplicationData, 0x02, 0x00, 0x00, 0x04, 1, 2, 3, 4},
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
	// rawSegments sends payload in one TCP segment per piece, split at offsets.
	rawSegments := func(payload []byte, offsets ...int) func(t *testing.T) uint16 {
		return func(t *testing.T) uint16 {
			addr := startSinkServer(t)
			sendRawSegments(t, addr, payload, offsets)
			return portOf(t, addr)
		}
	}
	// expectGroupVersionAndCipher checks that the connection is classified as TLS with the key exchange group tag for
	// group, or with no key exchange group tag if group is 0, with the TLS 1.3 version tag if version is set, or with no
	// version tag otherwise, and with the TLS_AES_128_GCM_SHA256 cipher suite tag if cipher is set.
	aes128GCMTag := fmt.Sprintf("%s0x%04X", ddtls.TagTLSCipherSuiteID, tls.TLS_AES_128_GCM_SHA256)
	expectGroupVersionAndCipher := func(group tls.CurveID, version, cipher bool) func(t *testing.T, port uint16) {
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
				if cipher {
					require.Contains(ct, tags, aes128GCMTag)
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

	expectGroupAndVersion := func(group tls.CurveID, version bool) func(t *testing.T, port uint16) {
		return expectGroupVersionAndCipher(group, version, false)
	}
	// expectGroupAndCipher checks the group and version as expectGroupAndVersion does, and that the connection has the
	// cipher suite tag of the raw ServerHellos, TLS_AES_128_GCM_SHA256.
	expectGroupAndCipher := func(group tls.CurveID, version bool) func(t *testing.T, port uint16) {
		return expectGroupVersionAndCipher(group, version, true)
	}

	// expectGroup checks the group as expectGroupAndVersion does, and that the connection has the TLS 1.3 version tag.
	expectGroup := func(group tls.CurveID) func(t *testing.T, port uint16) {
		return expectGroupAndVersion(group, true)
	}

	supportedVersions := tlsExtension(tlsExtSupportedVersions, binary.BigEndian.AppendUint16(nil, tls.VersionTLS13))
	x25519Share := serverKeyShare(tls.X25519, 32)
	// A ServerHello as BoringSSL and rustls write it, with key_share before supported_versions, and an
	// X25519MLKEM768 key share: 1,120 bytes, the ML-KEM-768 ciphertext and the X25519 share.
	pqServerHello := serverHelloWithExtensions(false, serverKeyShare(tls.X25519MLKEM768, 1120), supportedVersions)
	pqKeyShareStart, _ := findHelloExtension(pqServerHello, tlsHandshakeServerHello, tlsExtKeyShare)
	pqSupportedVersionsStart, _ := findHelloExtension(pqServerHello, tlsHandshakeServerHello, tlsExtSupportedVersions)
	// A first handshake whose ServerHello has no key_share, then a ClientHello with a new random that starts a second one
	tls13Hello := clientHelloWithExtensions(0, []uint16{tls.VersionTLS13})
	firstHandshake := slices.Concat(withClientRandom(tls13Hello, 0xa1), serverHelloWithExtensions(false, supportedVersions), withClientRandom(tls13Hello, 0xb2))
	pqHelloRetryRequest := serverHelloWithExtensions(true, supportedVersions, tlsExtension(tlsExtKeyShare, binary.BigEndian.AppendUint16(nil, uint16(tls.X25519MLKEM768))))
	// A HelloRetryRequest that only asks for a cookie (RFC 8446 Section 4.2.2)
	cookieHelloRetryRequest := serverHelloWithExtensions(true, supportedVersions, tlsExtension(tlsExtCookie, []byte{0x00, 0x04, 0xc0, 0x0c, 0x1e, 0x5a}))
	// A ClientHello with a key share of the X25519MLKEM768 size before supported_versions
	pqClientHello := clientHelloWithKeyShareFirst(1216, []uint16{tls.VersionTLS13, tls.VersionTLS12})
	pqClientKeyShareStart, _ := findHelloExtension(pqClientHello, tlsHandshakeClientHello, tlsExtKeyShare)

	// interleavedHellos sends, on one connection, the first segment of a hello that continues in a second segment,
	// then the peer's hello in two segments, then the second segment of the first hello. Both hellos are split inside
	// their key share. With clientFirst, the ClientHello is the one interrupted; otherwise the ServerHello is. Each
	// segment is read by the peer before the next one is sent, so they reach the socket filter in this order.
	interleavedHellos := func(clientFirst bool) func(t *testing.T) uint16 {
		return func(t *testing.T) uint16 {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			t.Cleanup(func() { ln.Close() })
			accepted := make(chan net.Conn, 1)
			go func() {
				defer close(accepted)
				if c, err := ln.Accept(); err == nil {
					accepted <- c
				}
			}()
			client, err := tracertestutil.DialTCP("tcp", ln.Addr().String())
			require.NoError(t, err)
			server, ok := <-accepted
			if !ok {
				client.Close()
				require.FailNow(t, "accept failed")
			}
			// Each side reads until the other one shuts down its write end, so they close concurrently.
			defer func() {
				closed := make(chan struct{})
				go func() {
					defer close(closed)
					_ = tracertestutil.GracefulCloseTCP(server)
				}()
				_ = tracertestutil.GracefulCloseTCP(client)
				<-closed
			}()
			tracertestutil.SetTestDeadline(client)
			tracertestutil.SetTestDeadline(server)

			first, firstHello, firstSplit := client, pqClientHello, pqClientKeyShareStart+600
			second, secondHello, secondSplit := server, pqServerHello, pqKeyShareStart+600
			if !clientFirst {
				first, firstHello, firstSplit, second, secondHello, secondSplit = second, secondHello, secondSplit, first, firstHello, firstSplit
			}
			send := func(from, to net.Conn, segment []byte) {
				_, err := from.Write(segment)
				require.NoError(t, err)
				_, err = io.ReadFull(to, make([]byte, len(segment)))
				require.NoError(t, err)
			}
			send(first, second, firstHello[:firstSplit])
			send(second, first, secondHello[:secondSplit])
			send(second, first, secondHello[secondSplit:])
			send(first, second, firstHello[firstSplit:])
			return portOf(t, ln.Addr().String())
		}
	}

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
			run:      withMLKEM(curveHandshake([]tls.CurveID{tls.X25519MLKEM768}, nil, tls.X25519MLKEM768, false)),
			validate: expectGroup(tls.X25519MLKEM768),
		},
		{
			// The client offers X25519 alone. With its default preferences, its first key share depends on the Go
			// toolchain and GODEBUG settings, and any other group makes the server send a HelloRetryRequest.
			name:     "X25519",
			run:      curveHandshake([]tls.CurveID{tls.X25519}, []tls.CurveID{tls.X25519}, tls.X25519, false),
			validate: expectGroup(tls.X25519),
		},
		{
			name:     "P256",
			run:      curveHandshake([]tls.CurveID{tls.CurveP256}, []tls.CurveID{tls.CurveP256}, tls.CurveP256, false),
			validate: expectGroup(tls.CurveP256),
		},
		{
			// The client sends an X25519 share only, so the server asks for a P-256 one.
			name:     "HelloRetryRequest",
			run:      curveHandshake([]tls.CurveID{tls.CurveP256}, []tls.CurveID{tls.X25519, tls.CurveP256}, tls.CurveP256, true),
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
			// The group is read in the first segment, and the parse resumes in the next one, which starts with
			// supported_versions.
			name:     "Split-After-Key-Share-Before-Supported-Versions",
			run:      rawSplit(serverHelloWithExtensions(false, x25519Share, supportedVersions), tlsExtSupportedVersions),
			validate: expectGroupAndCipher(tls.X25519, true),
			outcome:  &helloContinuedCounter,
		},
		{
			// The segment ends inside the key share, as when a post-quantum ServerHello is longer than the MSS. The rest
			// of the key share is skipped in the next segment.
			name:     "X25519MLKEM768-Key-Share-First-Split-Inside-Key-Share",
			run:      rawSegments(pqServerHello, pqKeyShareStart+600),
			validate: expectGroupAndCipher(tls.X25519MLKEM768, true),
			outcome:  &helloContinuedCounter,
		},
		{
			// The second segment is all key share.
			name:     "X25519MLKEM768-Key-Share-First-Over-Three-Segments",
			run:      rawSegments(pqServerHello, pqKeyShareStart+300, pqKeyShareStart+900),
			validate: expectGroupAndCipher(tls.X25519MLKEM768, true),
			outcome:  &helloContinuedCounter,
		},
		{
			// The parse gives up after TLS_HELLO_MAX_CONTINUATION_SEGMENTS segments, here before supported_versions, so
			// no version is reported.
			name:     "X25519MLKEM768-Key-Share-First-Over-Too-Many-Segments",
			run:      rawSegments(pqServerHello, pqKeyShareStart+100, pqKeyShareStart+300, pqKeyShareStart+500, pqKeyShareStart+700),
			validate: expectGroupAndCipher(tls.X25519MLKEM768, false),
			outcome:  &helloTruncatedCounter,
		},
		{
			// The group is read in the second segment, and the parse gives up after TLS_HELLO_MAX_CONTINUATION_SEGMENTS
			// segments, before supported_versions: the group carried so far is still reported.
			name:     "X25519MLKEM768-Key-Share-First-Group-In-Second-Segment-Over-Too-Many-Segments",
			run:      rawSegments(pqServerHello, pqKeyShareStart, pqKeyShareStart+300, pqKeyShareStart+600, pqKeyShareStart+900),
			validate: expectGroupAndCipher(tls.X25519MLKEM768, false),
			outcome:  &helloTruncatedCounter,
		},
		{
			// The group is read in the second segment, which ends inside the key share, and supported_versions is in the
			// third: the group is kept until the parse ends.
			name:     "X25519MLKEM768-Key-Share-First-Group-In-Second-Of-Three-Segments",
			run:      rawSegments(pqServerHello, pqKeyShareStart, pqKeyShareStart+600),
			validate: expectGroupAndCipher(tls.X25519MLKEM768, true),
			outcome:  &helloContinuedCounter,
		},
		{
			// The walk resumes at key_share, so the group is read in the second segment.
			name:     "X25519MLKEM768-Key-Share-First-Split-Before-Key-Share",
			run:      rawSegments(pqServerHello, pqKeyShareStart),
			validate: expectGroupAndCipher(tls.X25519MLKEM768, true),
			outcome:  &helloContinuedCounter,
		},
		{
			// The first bytes of the key_share header are carried over, and the group is read after the rest of it.
			name:     "X25519MLKEM768-Key-Share-First-Split-Inside-Key-Share-Header",
			run:      rawSegments(pqServerHello, pqKeyShareStart+2),
			validate: expectGroupAndCipher(tls.X25519MLKEM768, true),
			outcome:  &helloContinuedCounter,
		},
		{
			// The next segment starts with the group.
			name:     "X25519MLKEM768-Key-Share-First-Split-After-Key-Share-Header",
			run:      rawSegments(pqServerHello, pqKeyShareStart+4),
			validate: expectGroupAndCipher(tls.X25519MLKEM768, true),
			outcome:  &helloContinuedCounter,
		},
		{
			// The first byte of the group is carried over.
			name:     "X25519MLKEM768-Key-Share-First-Split-Inside-Group",
			run:      rawSegments(pqServerHello, pqKeyShareStart+5),
			validate: expectGroupAndCipher(tls.X25519MLKEM768, true),
			outcome:  &helloContinuedCounter,
		},
		{
			// The walk resumes at key_share in the second segment, which ends inside the group.
			name:     "X25519MLKEM768-Key-Share-First-Group-Split-Between-Second-And-Third-Segments",
			run:      rawSegments(pqServerHello, pqKeyShareStart, pqKeyShareStart+5),
			validate: expectGroupAndCipher(tls.X25519MLKEM768, true),
			outcome:  &helloContinuedCounter,
		},
		{
			// A server answers once it has the whole ClientHello, so the rest of a ClientHello still pending when the
			// ServerHello continues went by unparsed: the ClientHello ends as truncated, and the ServerHello resumes.
			name:     "ServerHello-Continues-While-ClientHello-Pending",
			run:      interleavedHellos(true),
			validate: expectGroupAndCipher(tls.X25519MLKEM768, true),
			outcome:  &helloTruncatedCounter,
		},
		{
			// A ClientHello doesn't take the place of the peer's pending ServerHello, which still resumes.
			name:     "ClientHello-While-ServerHello-Pending",
			run:      interleavedHellos(false),
			validate: expectGroupAndCipher(tls.X25519MLKEM768, true),
			outcome:  &helloTruncatedCounter,
		},
		{
			// The first bytes of the supported_versions header are carried over.
			name:     "X25519MLKEM768-Key-Share-First-Split-Inside-Supported-Versions-Header",
			run:      rawSegments(pqServerHello, pqSupportedVersionsStart+2),
			validate: expectGroupAndCipher(tls.X25519MLKEM768, true),
			outcome:  &helloContinuedCounter,
		},
		{
			// The next segment starts with the selected_version.
			name:     "X25519MLKEM768-Key-Share-First-Split-After-Supported-Versions-Header",
			run:      rawSegments(pqServerHello, pqSupportedVersionsStart+4),
			validate: expectGroupAndCipher(tls.X25519MLKEM768, true),
			outcome:  &helloContinuedCounter,
		},
		{
			// The first byte of the selected_version is carried over.
			name:     "X25519MLKEM768-Key-Share-First-Split-Inside-Selected-Version",
			run:      rawSegments(pqServerHello, pqSupportedVersionsStart+5),
			validate: expectGroupAndCipher(tls.X25519MLKEM768, true),
			outcome:  &helloContinuedCounter,
		},
		{
			// The ServerHello of a second handshake is the first of that handshake, so it publishes its group and cipher
			// suite although its parse continues in the next segment.
			name: "Second-Handshake-X25519MLKEM768-Key-Share-First-Split-Inside-Key-Share",
			run: rawSegments(slices.Concat(firstHandshake, pqServerHello),
				len(tls13Hello), len(tls13Hello)+len(serverHelloWithExtensions(false, supportedVersions)), len(firstHandshake),
				len(firstHandshake)+pqKeyShareStart+600),
			validate: expectGroupAndCipher(tls.X25519MLKEM768, true),
			outcome:  &helloContinuedCounter,
		},
		{
			// The HelloRetryRequest gives the version too, and the split ServerHello that follows it must not lose it.
			name: "HelloRetryRequest-Then-X25519MLKEM768-Key-Share-First-Split-Inside-Key-Share",
			run: rawSegments(slices.Concat(pqHelloRetryRequest, pqServerHello),
				len(pqHelloRetryRequest), len(pqHelloRetryRequest)+pqKeyShareStart+600),
			validate: expectGroupAndCipher(tls.X25519MLKEM768, true),
			outcome:  &helloContinuedCounter,
		},
		{
			// A HelloRetryRequest with a cookie and no key_share gives no group, and the ServerHello that follows it,
			// with the same cipher suite, is still the first of the handshake: it publishes the group from its first
			// segment.
			name: "Cookie-HelloRetryRequest-Then-X25519MLKEM768-Key-Share-First-Split-Inside-Key-Share",
			run: rawSegments(slices.Concat(cookieHelloRetryRequest, pqServerHello),
				len(cookieHelloRetryRequest), len(cookieHelloRetryRequest)+pqKeyShareStart+600),
			validate: expectGroupAndCipher(tls.X25519MLKEM768, true),
			outcome:  &helloContinuedCounter,
		},
		{
			// As above, with the group read by the continuation.
			name: "Cookie-HelloRetryRequest-Then-X25519MLKEM768-Key-Share-First-Split-Before-Key-Share",
			run: rawSegments(slices.Concat(cookieHelloRetryRequest, pqServerHello),
				len(cookieHelloRetryRequest), len(cookieHelloRetryRequest)+pqKeyShareStart),
			validate: expectGroupAndCipher(tls.X25519MLKEM768, true),
			outcome:  &helloContinuedCounter,
		},
		{
			// A ServerHello that selects TLS 1.2 in supported_versions is malformed, so its key_share isn't reported.
			name:     "Key-Share-With-TLS12-Selected",
			run:      raw(serverHelloWithExtensions(false, x25519Share, tlsExtension(tlsExtSupportedVersions, binary.BigEndian.AppendUint16(nil, tls.VersionTLS12)))),
			validate: expectGroupAndVersion(0, false),
			outcome:  &helloMalformedCounter,
		},
		{
			// The resumed parse finds that the ServerHello selects TLS 1.2, so it reports no version and counts the hello
			// as malformed. The group and cipher suite were published with the first segment.
			name:     "Split-Before-Supported-Versions-Selecting-TLS12",
			run:      rawSplit(serverHelloWithExtensions(false, x25519Share, tlsExtension(tlsExtSupportedVersions, binary.BigEndian.AppendUint16(nil, tls.VersionTLS12))), tlsExtSupportedVersions),
			validate: expectGroupAndCipher(tls.X25519, false),
			outcome:  &helloMalformedCounter,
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
	// exchangeCheckingState runs exchange, and then check, until it passes, before the connection closes.
	exchangeCheckingState := func(recs ...tlsTestRecord) func(check func(ct *assert.CollectT, client, server *net.TCPAddr)) func(t *testing.T) uint16 {
		return func(check func(ct *assert.CollectT, client, server *net.TCPAddr)) func(t *testing.T) uint16 {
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
				client, server := conn.LocalAddr().(*net.TCPAddr), conn.RemoteAddr().(*net.TCPAddr)
				require.EventuallyWithT(t, func(ct *assert.CollectT) { check(ct, client, server) }, 3*time.Second, 100*time.Millisecond)
				return portOf(t, addr)
			}
		}
	}
	// expectHint checks the entry program's encrypted sides hint, given the TLS_SIDE_* bit of the server's segments.
	expectHint := func(want func(serverBit uint8) uint8) func(ct *assert.CollectT, client, server *net.TCPAddr) {
		return func(ct *assert.CollectT, client, server *net.TCPAddr) {
			sides, serverBit, ok := tlsEncryptedSidesHint(tr, client, server)
			require.True(ct, ok, "no connection_protocol entry")
			require.Equal(ct, want(serverBit), sides)
		}
	}
	// stateCheckedInRun is the validate of cases that send no alert and check the eBPF state in run instead: their tags
	// would only show what another connection that reused the port left.
	stateCheckedInRun := func(*testing.T, uint16) {}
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
	// Ciphertext that starts like an application data record, but with an invalid version
	invalidApplicationData := []byte{tlsContentApplicationData, 0xff, 0xff, 0x00, 0x02, 0xaa, 0xbb}
	// The start of an application data record of length bytes, which doesn't fit in its segment
	applicationDataStart := func(length uint16) []byte {
		rec := binary.BigEndian.AppendUint16([]byte{tlsContentApplicationData, 0x03, 0x03}, length)
		return append(rec, bytes.Repeat([]byte{0xaa}, 64)...)
	}
	// A 16 KiB record, as in bulk transfers
	largeApplicationData := applicationDataStart(0x4000)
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
	// tls12ServerHello in two segments, split before its cipher suite: after the record and handshake headers, the
	// legacy version, the random, and the session_id.
	cipherSuiteOffset := tlsRecordHeaderLen + tlsHandshakeHeaderLen + 2 + 32 + 1 + int(tls12ServerHello[tlsRecordHeaderLen+tlsHandshakeHeaderLen+2+32])
	splitServerHello := [2][]byte{tls12ServerHello[:cipherSuiteOffset], tls12ServerHello[cipherSuiteOffset:]}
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
			// A full-size TLS 1.2 AES-GCM record: 2^14 bytes of plaintext, an 8-byte explicit nonce, and a 16-byte tag.
			name: "TLS12-Alert-After-Sender-Full-Size-GCM-Record",
			run: exchange(fromClient(tls12Hello), fromServer(tls12ServerHello), fromServer(applicationDataStart(0x4018)),
				fromServer(fatalAlert(tlsAlertHandshakeFailure))),
			validate: expectAlert(0),
		},
		{
			// A full-size TLS 1.3 record: 2^14 bytes of plaintext, the inner content type, and a 16-byte tag.
			name: "TLS13-Alert-After-Sender-Full-Size-Record",
			run: exchange(fromClient(tls13Hello), fromServer(serverHelloRecord(false)), fromServer(applicationDataStart(0x4011)),
				fromServer(fatalAlert(tlsAlertHandshakeFailure))),
			validate: expectAlert(0),
		},
		{
			// A length past 2^14+2048 isn't a record, so it doesn't mark its sender encrypted.
			name: "TLS12-Alert-After-Oversized-Application-Data-Header",
			run: exchange(fromClient(tls12Hello), fromServer(tls12ServerHello), fromServer(applicationDataStart(0x4801)),
				fromServer(fatalAlert(tlsAlertBadCertificate))),
			validate: expectAlert(tlsAlertBadCertificate),
			counter:  &alertAfterServerHelloCounter,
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
			run: exchangeCheckingState(fromClient(tls13Hello), fromServer(serverHelloRecord(false)),
				fromServer(applicationData))(expectHint(func(serverBit uint8) uint8 { return serverBit })),
			validate: expectAlert(0),
		},
		{
			// A TLS 1.2 ChangeCipherSpec, once the version is known, sets its sender's bit of the hint, so the entry
			// program stops sending that side's ChangeCipherSpec and application data records.
			name: "Encrypted-Sides-Hint-After-TLS12-ChangeCipherSpec",
			run: exchangeCheckingState(fromClient(tls12Hello), fromServer(tls12ServerHello),
				fromServer(changeCipherSpec))(expectHint(func(serverBit uint8) uint8 { return serverBit })),
			validate: stateCheckedInRun,
		},
		{
			// A TLS 1.3 ChangeCipherSpec encrypts nothing, so it leaves the hint alone.
			name: "Encrypted-Sides-Hint-After-TLS13-ChangeCipherSpec",
			run: exchangeCheckingState(fromClient(tls13Hello), fromServer(serverHelloRecord(false)),
				fromServer(changeCipherSpec))(expectHint(func(uint8) uint8 { return 0 })),
			validate: stateCheckedInRun,
		},
		{
			// A ClientHello with a new random clears the hint, which the earlier handshake's ChangeCipherSpec set.
			name: "Encrypted-Sides-Hint-Cleared-By-New-Handshake",
			run: exchangeCheckingState(fromClient(helloA), fromServer(tls12ServerHello), fromServer(changeCipherSpec),
				fromClient(helloB))(expectHint(func(uint8) uint8 { return 0 })),
			validate: stateCheckedInRun,
		},
		{
			// The new handshake's ChangeCipherSpec reaches the server program again, and closes its alert window.
			name: "New-Handshake-ChangeCipherSpec-After-ChangeCipherSpec",
			run: exchange(fromClient(helloA), fromServer(tls12ServerHello), fromServer(changeCipherSpec),
				fromClient(helloB), fromServer(tls12ServerHello), fromServer(changeCipherSpec),
				fromServer(fatalAlert(tlsAlertHandshakeFailure))),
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
			// A ClientHello with a new random starts a new handshake, so an alert before its ServerHello counts as
			// before it.
			name: "Alert-Before-ServerHello-Of-New-Handshake",
			run: exchange(fromClient(helloA), fromServer(tls12ServerHello), fromClient(helloB),
				fromServer(fatalAlert(tlsAlertProtocolVersion))),
			validate: expectAlert(tlsAlertProtocolVersion),
			counter:  &alertCounter,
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
			// The ServerHello is split before its cipher suite, so it publishes neither a version nor a cipher suite, but
			// the client's alert still counts as after the ServerHello.
			name: "TLS12-Client-Alert-After-Split-ServerHello",
			run: exchange(fromClient(tls12Hello), fromServer(splitServerHello[0]), fromServer(splitServerHello[1]),
				fromClient(fatalAlert(tlsAlertBadCertificate))),
			validate: expectAlert(tlsAlertBadCertificate),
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

// tlsTagsView returns the TLS tags entry of a loopback IPv4 TCP connection. ok is false if there is none.
func tlsTagsView(tr *Tracer, client, server *net.TCPAddr) (view netebpf.TLSTagsWrapper, ok bool) {
	m, err := tr.GetMap(probes.EnhancedTLSTagsMap)
	if err != nil {
		return view, false
	}
	key := normalizedClassificationKey(client, server)
	return view, m.Lookup(unsafe.Pointer(&key), unsafe.Pointer(&view)) == nil
}

// TestTLSClientHelloParsedOnce checks that the socket filter doesn't parse again a copy of a ClientHello it already
// read whole, and that a ClientHello with a new random is parsed.
func (s *TracerSuite) TestTLSClientHelloParsedOnce() {
	t := s.T()
	cfg := testConfig()

	if !kprobe.ClassificationSupported(cfg) {
		t.Skip("protocol classification not supported")
	}

	tr := setupTracer(t, cfg)
	helloA := withClientRandom(clientHelloWithExtensions(0, []uint16{tls.VersionTLS12}), 0xa1)
	helloB := withClientRandom(clientHelloWithExtensions(0, []uint16{tls.VersionTLS12}), 0xb2)

	addr := startSinkServer(t)
	conn, err := tracertestutil.DialTCP("tcp", addr)
	require.NoError(t, err)
	defer tracertestutil.GracefulCloseTCP(conn)
	tracertestutil.SetTestDeadline(conn)
	client, server := conn.LocalAddr().(*net.TCPAddr), conn.RemoteAddr().(*net.TCPAddr)

	// waitParsed writes hello and waits until the tags entry holds random with the parsed flag.
	waitParsed := func(hello []byte, random uint32) netebpf.TLSTagsWrapper {
		_, err := conn.Write(hello)
		require.NoError(t, err)
		var view netebpf.TLSTagsWrapper
		require.EventuallyWithT(t, func(ct *assert.CollectT) {
			var ok bool
			view, ok = tlsTagsView(tr, client, server)
			require.True(ct, ok, "no TLS tags entry")
			require.Equal(ct, random, view.Client_random)
			require.NotZero(ct, view.Flags&netebpf.TLSTagsClientHelloParsed, "ClientHello not marked as parsed")
			require.NotZero(ct, view.Info.Offered_versions, "no offered versions")
		}, 3*time.Second, 100*time.Millisecond)
		return view
	}

	view := waitParsed(helloA, 0xa1a1a1a1)
	// Clear the offered versions: a copy of helloA that were parsed again would set them again.
	view.Info.Offered_versions = 0
	tagsMap, err := tr.GetMap(probes.EnhancedTLSTagsMap)
	require.NoError(t, err)
	key := normalizedClassificationKey(client, server)
	require.NoError(t, tagsMap.Put(unsafe.Pointer(&key), unsafe.Pointer(&view)))

	before := readTracerTelemetry(t, tr)
	_, err = conn.Write(helloA)
	require.NoError(t, err)
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		require.Greater(ct, helloParsedCounter.get(readTracerTelemetry(t, tr)), helloParsedCounter.get(before), "the copy didn't reach the ClientHello program")
	}, 3*time.Second, 100*time.Millisecond)
	got, ok := tlsTagsView(tr, client, server)
	require.True(t, ok, "no TLS tags entry")
	assert.Zero(t, got.Info.Offered_versions, "the copy of the ClientHello was parsed again")

	waitParsed(helloB, 0xb2b2b2b2)
}

// TestTLSClientOfferedGroups checks that the socket filter reports the post-quantum groups a client offers in its
// ClientHello supported_groups, whatever group the server chooses, and that it reports none it could not read whole.
func (s *TracerSuite) TestTLSClientOfferedGroups() {
	t := s.T()
	cfg := testConfig()

	if !kprobe.ClassificationSupported(cfg) {
		t.Skip("protocol classification not supported")
	}

	tr := setupTracer(t, cfg)

	raw := func(payload []byte) func(t *testing.T) uint16 {
		return func(t *testing.T) uint16 {
			addr := startSinkServer(t)
			sendRaw(t, addr, payload)
			return portOf(t, addr)
		}
	}
	// rawSegments sends payload in one TCP segment per piece, split at the offsets split returns.
	rawSegments := func(payload []byte, split func([]byte) []int) func(t *testing.T) uint16 {
		return func(t *testing.T) uint16 {
			addr := startSinkServer(t)
			sendRawSegments(t, addr, payload, split(payload))
			return portOf(t, addr)
		}
	}
	// rawSplit sends payload in two TCP segments, the first one ending at the offset split returns.
	rawSplit := func(payload []byte, split func([]byte) int) func(t *testing.T) uint16 {
		return func(t *testing.T) uint16 {
			addr := startSinkServer(t)
			conn, err := tracertestutil.DialTCP("tcp", addr)
			require.NoError(t, err)
			defer tracertestutil.GracefulCloseTCP(conn)
			tracertestutil.SetTestDeadline(conn)
			_, err = (&splitFirstWriteConn{Conn: conn, splitAt: split}).Write(payload)
			require.NoError(t, err)
			return portOf(t, addr)
		}
	}
	// expectOffered checks that the connection is classified as TLS with exactly the client offered group tags of
	// offered, with the key exchange group tag of group unless it is 0, with the TLS 1.3 client version tag if
	// version is set, or with no client version tag otherwise, and without any of the absent tags.
	expectOffered := func(offered []uint16, group tls.CurveID, version bool, absent ...string) func(t *testing.T, port uint16) {
		return func(t *testing.T, port uint16) {
			expected := make([]string, 0, len(offered))
			for _, g := range offered {
				expected = append(expected, fmt.Sprintf("%s0x%04X", ddtls.TagTLSClientOfferedGroup, g))
			}
			found := false
			tags := make(map[string]struct{})
			require.EventuallyWithT(t, func(ct *assert.CollectT) {
				if connTags, ok := tlsConnectionTags(ct, tr, port); ok {
					found = true
					maps.Copy(tags, connTags)
				}
				require.True(ct, found, "couldn't find TLS connection matching: dst port %v", port)
				for _, tag := range expected {
					require.Contains(ct, tags, tag)
				}
				if group != 0 {
					require.Contains(ct, tags, fmt.Sprintf("%s0x%04X", ddtls.TagTLSKeyExchangeGroup, uint16(group)))
				}
				if version {
					require.Contains(ct, tags, ddtls.ClientVersionTags[tls.VersionTLS13])
				}
			}, 3*time.Second, 100*time.Millisecond)
			var got []string
			for tag := range tags {
				if strings.HasPrefix(tag, ddtls.TagTLSClientOfferedGroup) {
					got = append(got, tag)
				}
				if !version {
					require.False(t, strings.HasPrefix(tag, ddtls.TagTLSClientVersion), "unexpected tag %s", tag)
				}
			}
			require.ElementsMatch(t, expected, got, "client offered group tags")
			for _, tag := range absent {
				require.NotContains(t, tags, tag)
			}
		}
	}
	// A hello that offers only TLS 1.3 in supported_versions, read in an earlier segment, must not get the legacy
	// version too.
	noTLS12 := ddtls.ClientVersionTags[tls.VersionTLS12]

	supportedVersions := tlsExtension(tlsExtSupportedVersions, []byte{4, 0x03, 0x04, 0x03, 0x03})
	supportedVersions13 := tlsExtension(tlsExtSupportedVersions, []byte{2, 0x03, 0x04})
	supportedGroups := func(groups ...uint16) []byte {
		data := binary.BigEndian.AppendUint16(nil, uint16(2*len(groups)))
		for _, g := range groups {
			data = binary.BigEndian.AppendUint16(data, g)
		}
		return tlsExtension(tlsExtSupportedGroups, data)
	}
	const (
		secp256r1MLKEM768     = 0x11EB
		x25519MLKEM768        = 0x11EC
		secp384r1MLKEM1024    = 0x11ED
		mlkem512              = 0x0200
		mlkem768              = 0x0201
		mlkem1024             = 0x0202
		x25519Kyber768Draft00 = 0x6399
	)
	x25519 := uint16(tls.X25519)
	p256 := uint16(tls.CurveP256)
	p384 := uint16(tls.CurveP384)
	// Fifteen classical or GREASE groups, so that the sixteenth group is the last one read
	classical15 := []uint16{0x0a0a, x25519, p256, p384, 0x0019, 0x001e, 0x0100, 0x0101, 0x0102, 0x0103, 0x0104, 0x1a1a, 0x2a2a, 0x3a3a, 0x4a4a}
	pqAfter15 := supportedGroups(append(slices.Clone(classical15), secp384r1MLKEM1024, mlkem1024, x25519, p256, mlkem512)...)

	tests := []struct {
		name     string
		run      func(t *testing.T) uint16
		validate func(t *testing.T, port uint16)
		// outcome, when set, is the counter that must grow. Background handshakes can move any of them, so only growth
		// is checked.
		outcome *tlsTelemetryCounter
		// continued requires tls_hello_continued to grow.
		continued bool
		// unchanged, when set, is a counter that must not grow.
		unchanged *tlsTelemetryCounter
	}{
		{
			// The client is post-quantum capable even though the server chose a classical group.
			name:     "Client-Offers-X25519MLKEM768-Server-Chooses-X25519",
			run:      withMLKEM(curveHandshake([]tls.CurveID{tls.X25519}, []tls.CurveID{tls.X25519MLKEM768, tls.X25519}, tls.X25519, false)),
			validate: expectOffered([]uint16{x25519MLKEM768}, tls.X25519, true),
		},
		{
			name:     "Client-Offers-X25519MLKEM768-Server-Chooses-It",
			run:      withMLKEM(curveHandshake([]tls.CurveID{tls.X25519MLKEM768}, []tls.CurveID{tls.X25519MLKEM768, tls.X25519}, tls.X25519MLKEM768, false)),
			validate: expectOffered([]uint16{x25519MLKEM768}, tls.X25519MLKEM768, true),
		},
		{
			name:     "Classical-Client",
			run:      curveHandshake([]tls.CurveID{tls.X25519}, []tls.CurveID{tls.X25519, tls.CurveP256}, tls.X25519, false),
			validate: expectOffered(nil, tls.X25519, true),
		},
		{
			name:     "PQ-Groups-Among-Classical-Before-Supported-Versions",
			run:      raw(clientHelloWithEncodedExtensions(supportedGroups(0x0a0a, x25519MLKEM768, x25519, secp256r1MLKEM768, p256, mlkem768), supportedVersions)),
			validate: expectOffered([]uint16{x25519MLKEM768, secp256r1MLKEM768, mlkem768}, 0, true),
			outcome:  &helloParsedCounter,
		},
		{
			// The walk goes on past supported_versions to find supported_groups.
			name:     "Supported-Groups-After-Supported-Versions",
			run:      raw(clientHelloWithEncodedExtensions(supportedVersions, tlsExtension(0xfe00, make([]byte, 3)), supportedGroups(x25519Kyber768Draft00, x25519))),
			validate: expectOffered([]uint16{x25519Kyber768Draft00}, 0, true),
			outcome:  &helloParsedCounter,
		},
		{
			name:     "Duplicate-Groups-Reported-Once",
			run:      raw(clientHelloWithEncodedExtensions(supportedGroups(x25519MLKEM768, x25519, x25519MLKEM768), supportedVersions)),
			validate: expectOffered([]uint16{x25519MLKEM768}, 0, true),
			outcome:  &helloParsedCounter,
		},
		{
			// At most four tags, the most widely deployed groups first
			name: "All-Seven-PQ-Groups",
			run: raw(clientHelloWithEncodedExtensions(supportedGroups(mlkem512, mlkem768, mlkem1024, x25519Kyber768Draft00,
				secp384r1MLKEM1024, secp256r1MLKEM768, x25519MLKEM768), supportedVersions)),
			validate: expectOffered([]uint16{x25519MLKEM768, secp256r1MLKEM768, secp384r1MLKEM1024, x25519Kyber768Draft00}, 0, true),
			outcome:  &helloParsedCounter,
		},
		{
			// The first and last ML-KEM code points, without the hybrids that rank before them
			name:     "MLKEM512-And-MLKEM1024",
			run:      raw(clientHelloWithEncodedExtensions(supportedGroups(mlkem512, x25519, mlkem1024), supportedVersions)),
			validate: expectOffered([]uint16{mlkem512, mlkem1024}, 0, true),
			outcome:  &helloParsedCounter,
		},
		{
			// The first and last hybrid code points, without X25519MLKEM768
			name:     "SecP256r1MLKEM768-And-SecP384r1MLKEM1024",
			run:      raw(clientHelloWithEncodedExtensions(supportedGroups(secp256r1MLKEM768, p256, secp384r1MLKEM1024), supportedVersions)),
			validate: expectOffered([]uint16{secp256r1MLKEM768, secp384r1MLKEM1024}, 0, true),
			outcome:  &helloParsedCounter,
		},
		{
			// Only the first sixteen groups are read, and those read are reported.
			name:     "PQ-Group-Is-16th-Of-20",
			run:      raw(clientHelloWithEncodedExtensions(pqAfter15, supportedVersions)),
			validate: expectOffered([]uint16{secp384r1MLKEM1024}, 0, true),
			outcome:  &helloParsedCounter,
		},
		{
			// Unassigned code points near the two post-quantum ranges
			name:     "Neighbors-Of-PQ-Ranges",
			run:      raw(clientHelloWithEncodedExtensions(supportedGroups(0x11E8, 0x11F0, 0x0105, 0x0203), supportedVersions)),
			validate: expectOffered(nil, 0, true),
			outcome:  &helloParsedCounter,
		},
		{
			// A malformed supported_groups is skipped: the versions are still reported, with no group.
			name:     "Odd-Supported-Groups-Length",
			run:      raw(clientHelloWithEncodedExtensions(tlsExtension(tlsExtSupportedGroups, []byte{0x00, 0x03, 0x11, 0xec, 0x00}), supportedVersions)),
			validate: expectOffered(nil, 0, true),
			outcome:  &helloParsedCounter,
		},
		{
			name:     "Supported-Groups-List-Past-Extension",
			run:      raw(clientHelloWithEncodedExtensions(tlsExtension(tlsExtSupportedGroups, []byte{0x00, 0x04, 0x11, 0xec}), supportedVersions)),
			validate: expectOffered(nil, 0, true),
			outcome:  &helloParsedCounter,
		},
		{
			name:     "Supported-Groups-List-Shorter-Than-Extension",
			run:      raw(clientHelloWithEncodedExtensions(tlsExtension(tlsExtSupportedGroups, []byte{0x00, 0x02, 0x11, 0xec, 0x00, 0x00}), supportedVersions)),
			validate: expectOffered(nil, 0, true),
			outcome:  &helloParsedCounter,
		},
		{
			name:     "Supported-Groups-Shorter-Than-Length",
			run:      raw(clientHelloWithEncodedExtensions(tlsExtension(tlsExtSupportedGroups, []byte{0x00}), supportedVersions)),
			validate: expectOffered(nil, 0, true),
			outcome:  &helloParsedCounter,
		},
		{
			// The walk goes on past supported_versions and supported_groups, so a malformed extension after them, whose
			// length runs past the end of the extensions, makes the whole hello malformed: nothing is reported.
			name:     "Malformed-Extension-After-Supported-Versions-And-Groups",
			run:      raw(clientHelloWithEncodedExtensions(supportedVersions, supportedGroups(x25519MLKEM768), []byte{0xfe, 0x01, 0x00, 0xff})),
			validate: expectOffered(nil, 0, false),
			outcome:  &helloMalformedCounter,
		},
		{
			// The list continues in the next packet, so none of its groups is reported, not even the first one, which
			// is in this packet. The versions, read before it, are.
			name: "Split-Inside-Supported-Groups",
			run: rawSplit(clientHelloWithEncodedExtensions(supportedVersions, supportedGroups(x25519MLKEM768, x25519, p256)), func(record []byte) int {
				start, _ := findHelloExtension(record, tlsHandshakeClientHello, tlsExtSupportedGroups)
				// After the extension header, the list length and the first group
				return start + 4 + 2 + 2
			}),
			validate: expectOffered(nil, 0, true),
			outcome:  &helloParsedCounter,
		},
		{
			// supported_versions is parsed in the first segment, which publishes the versions, and the parse resumes in
			// the next one for supported_groups only.
			name:      "Split-Before-Supported-Groups",
			run:       rawSplit(clientHelloWithEncodedExtensions(supportedVersions13, supportedGroups(x25519MLKEM768, x25519)), splitBeforeExtension(tlsHandshakeClientHello, tlsExtSupportedGroups)),
			validate:  expectOffered([]uint16{x25519MLKEM768}, 0, true, noTLS12),
			outcome:   &helloParsedCounter,
			continued: true,
		},
		{
			// The same, with the boundary inside the supported_groups header
			name: "Split-Inside-Supported-Groups-Header-After-Supported-Versions",
			run: rawSplit(clientHelloWithEncodedExtensions(supportedVersions13, supportedGroups(x25519, secp384r1MLKEM1024)), func(record []byte) int {
				start, _ := findHelloExtension(record, tlsHandshakeClientHello, tlsExtSupportedGroups)
				return start + 2
			}),
			validate:  expectOffered([]uint16{secp384r1MLKEM1024}, 0, true, noTLS12),
			outcome:   &helloParsedCounter,
			continued: true,
		},
		{
			// The walk for supported_groups goes on over a segment that holds only extension data.
			name: "Supported-Groups-Two-Segments-After-Supported-Versions",
			run: rawSegments(clientHelloWithEncodedExtensions(supportedVersions13, tlsExtension(tlsExtPadding, make([]byte, 64)), supportedGroups(mlkem768, x25519)), func(record []byte) []int {
				padding, _ := findHelloExtension(record, tlsHandshakeClientHello, tlsExtPadding)
				groups, _ := findHelloExtension(record, tlsHandshakeClientHello, tlsExtSupportedGroups)
				return []int{padding + 8, groups}
			}),
			validate:  expectOffered([]uint16{mlkem768}, 0, true, noTLS12),
			outcome:   &helloParsedCounter,
			continued: true,
		},
		{
			// A malformed extension after supported_groups in the next segment: the versions, published by the first
			// segment, stay, but the groups aren't published.
			name:      "Malformed-After-Supported-Groups-In-Groups-Only-Segment",
			run:       rawSplit(clientHelloWithEncodedExtensions(supportedVersions13, supportedGroups(x25519MLKEM768), []byte{0xfe, 0x01, 0x00, 0xff}), splitBeforeExtension(tlsHandshakeClientHello, tlsExtSupportedGroups)),
			validate:  expectOffered(nil, 0, true),
			outcome:   &helloMalformedCounter,
			continued: true,
		},
		{
			// supported_groups is read whole before the split, and the parse resumes in the next segment for
			// supported_versions.
			name:     "Split-After-Supported-Groups-Before-Supported-Versions",
			run:      rawSplit(clientHelloWithEncodedExtensions(supportedGroups(x25519MLKEM768, x25519), supportedVersions), splitBeforeExtension(tlsHandshakeClientHello, tlsExtSupportedVersions)),
			validate: expectOffered([]uint16{x25519MLKEM768}, 0, true),
			outcome:  &helloParsedCounter,
		},
		{
			// The parse resumes in the next segment for supported_versions, and reads supported_groups there too.
			name: "Supported-Groups-In-Continued-Segment",
			run: rawSplit(clientHelloWithEncodedExtensions(tlsExtension(tlsExtPadding, make([]byte, 8)), supportedGroups(x25519, secp256r1MLKEM768), supportedVersions),
				splitBeforeExtension(tlsHandshakeClientHello, tlsExtSupportedGroups)),
			validate:  expectOffered([]uint16{secp256r1MLKEM768}, 0, true),
			outcome:   &helloParsedCounter,
			continued: true,
		},
		{
			// The same, with supported_groups after supported_versions in the continued segment
			name: "Supported-Groups-After-Supported-Versions-In-Continued-Segment",
			run: rawSplit(clientHelloWithEncodedExtensions(tlsExtension(tlsExtPadding, make([]byte, 8)), supportedVersions13, supportedGroups(x25519Kyber768Draft00, x25519)),
				splitBeforeExtension(tlsHandshakeClientHello, tlsExtSupportedVersions)),
			validate:  expectOffered([]uint16{x25519Kyber768Draft00}, 0, true, noTLS12),
			outcome:   &helloParsedCounter,
			continued: true,
		},
		{
			// supported_versions is read in the second segment, and supported_groups is in the third: the parse resumes
			// again for supported_groups only.
			name: "Supported-Groups-Segment-After-Continued-Supported-Versions",
			run: rawSegments(clientHelloWithEncodedExtensions(tlsExtension(tlsExtPadding, make([]byte, 8)), supportedVersions13, supportedGroups(mlkem1024, x25519)), func(record []byte) []int {
				versions, _ := findHelloExtension(record, tlsHandshakeClientHello, tlsExtSupportedVersions)
				groups, _ := findHelloExtension(record, tlsHandshakeClientHello, tlsExtSupportedGroups)
				return []int{versions, groups}
			}),
			validate:  expectOffered([]uint16{mlkem1024}, 0, true, noTLS12),
			outcome:   &helloParsedCounter,
			continued: true,
		},
		{
			// The boundary splits the supported_versions list, and supported_groups follows it in the next segment.
			name: "Split-Inside-Supported-Versions-Groups-After",
			run: rawSplit(clientHelloWithEncodedExtensions(tlsExtension(tlsExtPadding, make([]byte, 8)), supportedVersions, supportedGroups(x25519, x25519MLKEM768)), func(record []byte) int {
				start, _ := findHelloExtension(record, tlsHandshakeClientHello, tlsExtSupportedVersions)
				// After the extension header, the list length and the first version
				return start + 4 + 1 + 2
			}),
			validate:  expectOffered([]uint16{x25519MLKEM768}, 0, true),
			outcome:   &helloParsedCounter,
			continued: true,
		},
		{
			// The same, with supported_groups in a third segment
			name: "Split-Inside-Supported-Versions-Groups-In-Third-Segment",
			run: rawSegments(clientHelloWithEncodedExtensions(tlsExtension(tlsExtPadding, make([]byte, 8)), supportedVersions13, tlsExtension(tlsExtPadding, make([]byte, 8)), supportedGroups(mlkem512, x25519)), func(record []byte) []int {
				versions, _ := findHelloExtension(record, tlsHandshakeClientHello, tlsExtSupportedVersions)
				groups, _ := findHelloExtension(record, tlsHandshakeClientHello, tlsExtSupportedGroups)
				return []int{versions + 4 + 1 + 1, groups}
			}),
			validate:  expectOffered([]uint16{mlkem512}, 0, true, noTLS12),
			outcome:   &helloParsedCounter,
			continued: true,
		},
		{
			// The supported_versions list ends inside the third continuation segment, the last one allowed, with
			// supported_groups after it: walking the rest of that segment doesn't count as another segment.
			name: "Split-Inside-Supported-Versions-In-Last-Continuation-Segment",
			run: rawSegments(clientHelloWithEncodedExtensions(tlsExtension(tlsExtPadding, make([]byte, 64)), supportedVersions13, supportedGroups(x25519MLKEM768, x25519)), func(record []byte) []int {
				padding, _ := findHelloExtension(record, tlsHandshakeClientHello, tlsExtPadding)
				versions, _ := findHelloExtension(record, tlsHandshakeClientHello, tlsExtSupportedVersions)
				return []int{padding + 8, padding + 30, versions + 4 + 1 + 1}
			}),
			validate:  expectOffered([]uint16{x25519MLKEM768}, 0, true, noTLS12),
			outcome:   &helloParsedCounter,
			continued: true,
		},
		{
			// A walk for supported_groups only that needs more than three continuation segments ends as truncated: the
			// versions, published by the first segment, stay, and no group is reported.
			name: "Groups-Only-Continuation-Over-Segment-Cap",
			run: rawSegments(clientHelloWithEncodedExtensions(supportedVersions13, tlsExtension(tlsExtPadding, make([]byte, 64)), supportedGroups(x25519MLKEM768, x25519)), func(record []byte) []int {
				padding, _ := findHelloExtension(record, tlsHandshakeClientHello, tlsExtPadding)
				groups, _ := findHelloExtension(record, tlsHandshakeClientHello, tlsExtSupportedGroups)
				return []int{padding + 8, padding + 24, padding + 40, groups}
			}),
			validate:  expectOffered(nil, 0, true, noTLS12),
			outcome:   &helloTruncatedCounter,
			continued: true,
		},
		{
			// The boundary splits the supported_groups header, the next segment ends exactly at the end of its list,
			// and another extension follows in a third segment: the groups are read, which ends the walk for
			// supported_groups only.
			name: "Split-Supported-Groups-Header-List-Ends-Segment-Groups-Only",
			run: rawSegments(clientHelloWithEncodedExtensions(supportedVersions13, supportedGroups(x25519, mlkem768), tlsExtension(tlsExtPadding, make([]byte, 8))), func(record []byte) []int {
				start, end := findHelloExtension(record, tlsHandshakeClientHello, tlsExtSupportedGroups)
				return []int{start + 2, end}
			}),
			validate:  expectOffered([]uint16{mlkem768}, 0, true, noTLS12),
			outcome:   &helloParsedCounter,
			continued: true,
		},
		{
			// The same while supported_versions is still pending: the groups are read, and the parse goes on for
			// supported_versions in the third segment.
			name: "Split-Supported-Groups-Header-List-Ends-Segment-Versions-Pending",
			run: rawSegments(clientHelloWithEncodedExtensions(tlsExtension(tlsExtPadding, make([]byte, 8)), supportedGroups(x25519, secp256r1MLKEM768), supportedVersions13), func(record []byte) []int {
				start, end := findHelloExtension(record, tlsHandshakeClientHello, tlsExtSupportedGroups)
				return []int{start + 2, end}
			}),
			validate:  expectOffered([]uint16{secp256r1MLKEM768}, 0, true, noTLS12),
			outcome:   &helloParsedCounter,
			continued: true,
		},
		{
			// The second segment holds the whole supported_groups and ends inside the next extension, before
			// supported_versions: the groups are read while the parse goes on for supported_versions in the third.
			name: "Supported-Groups-In-Middle-Segment-Versions-Pending",
			run: rawSegments(clientHelloWithEncodedExtensions(tlsExtension(tlsExtPadding, make([]byte, 64)), supportedGroups(x25519MLKEM768, x25519), tlsExtension(tlsExtPadding, make([]byte, 64)),
				supportedVersions13, tlsExtension(tlsExtPadding, make([]byte, 64)), tlsExtension(0xfe00, make([]byte, 3))), func(record []byte) []int {
				_, groups := findHelloExtension(record, tlsHandshakeClientHello, tlsExtSupportedGroups)
				padding, _ := findHelloExtension(record, tlsHandshakeClientHello, tlsExtPadding)
				// Inside the data of the padding before supported_groups, then of the one after it
				return []int{padding + 4 + 32, groups + 4 + 32}
			}),
			validate:  expectOffered([]uint16{x25519MLKEM768}, 0, true, noTLS12),
			outcome:   &helloParsedCounter,
			unchanged: &helloTruncatedCounter,
			continued: true,
		},
		{
			// A malformed extension after supported_groups in the continued segment: nothing is published.
			name: "Malformed-After-Supported-Groups-In-Continued-Segment",
			run: rawSplit(clientHelloWithEncodedExtensions(tlsExtension(tlsExtPadding, make([]byte, 8)), supportedGroups(x25519MLKEM768), supportedVersions, []byte{0xfe, 0x01, 0x00, 0xff}),
				splitBeforeExtension(tlsHandshakeClientHello, tlsExtSupportedGroups)),
			validate:  expectOffered(nil, 0, false),
			outcome:   &helloMalformedCounter,
			continued: true,
		},
		{
			// A supported_versions list shorter than its extension is malformed, as on macOS.
			name:     "Supported-Versions-List-Shorter-Than-Extension",
			run:      raw(clientHelloWithEncodedExtensions(tlsExtension(tlsExtSupportedVersions, []byte{2, 0x03, 0x04, 0x03, 0x03}), supportedGroups(x25519MLKEM768))),
			validate: expectOffered(nil, 0, false),
			outcome:  &helloMalformedCounter,
		},
		{
			// A supported_versions list shorter than its extension is malformed: the bytes after it, which here look
			// like a supported_groups extension, would otherwise be walked as extensions once the split list is read.
			name: "Split-Supported-Versions-List-Shorter-Than-Extension",
			run: rawSplit(clientHelloWithEncodedExtensions(tlsExtension(tlsExtPadding, make([]byte, 8)),
				tlsExtension(tlsExtSupportedVersions, append([]byte{2, 0x03, 0x04}, supportedGroups(x25519MLKEM768)...))), func(record []byte) int {
				start, _ := findHelloExtension(record, tlsHandshakeClientHello, tlsExtSupportedVersions)
				// After the extension header, so that the list length is read in the continuation
				return start + 4
			}),
			validate:  expectOffered(nil, 0, false),
			outcome:   &helloMalformedCounter,
			continued: true,
		},
		{
			// supported_versions is parsed in the first segment and supported_groups opens the fourth, the last one
			// allowed: walking the rest of the first segment again for supported_groups doesn't count as a segment.
			name: "Groups-Only-Walk-Of-First-Segment-Not-Counted",
			run: rawSegments(clientHelloWithEncodedExtensions(supportedVersions13, tlsExtension(tlsExtPadding, make([]byte, 64)), supportedGroups(x25519MLKEM768, x25519)), func(record []byte) []int {
				padding, _ := findHelloExtension(record, tlsHandshakeClientHello, tlsExtPadding)
				groups, _ := findHelloExtension(record, tlsHandshakeClientHello, tlsExtSupportedGroups)
				return []int{padding + 8, padding + 24, groups}
			}),
			validate:  expectOffered([]uint16{x25519MLKEM768}, 0, true, noTLS12),
			outcome:   &helloParsedCounter,
			continued: true,
		},
		{
			// supported_groups is in the first segment, and supported_versions in the second, which ends inside the
			// header of the next extension. Another extension follows in the last segment. The hello ends once
			// supported_versions is read: had the first segment's supported_groups been forgotten, a walk for
			// supported_groups only would go on through three more segments, past the segment cap, and end as truncated.
			name: "Supported-Groups-Seen-In-Earlier-Segment-Ends-At-Supported-Versions",
			run: rawSegments(clientHelloWithEncodedExtensions(supportedGroups(x25519MLKEM768, x25519), supportedVersions13, tlsExtension(tlsExtPadding, make([]byte, 64)), tlsExtension(0xfe00, make([]byte, 3))), func(record []byte) []int {
				versions, _ := findHelloExtension(record, tlsHandshakeClientHello, tlsExtSupportedVersions)
				padding := versions + len(supportedVersions13)
				return []int{versions, padding + 2, padding + 16, padding + 24}
			}),
			validate:  expectOffered([]uint16{x25519MLKEM768}, 0, true, noTLS12),
			outcome:   &helloParsedCounter,
			unchanged: &helloTruncatedCounter,
			continued: true,
		},
		{
			// The same, with the boundary splitting the supported_groups header, and its list split by the next
			// boundary, so that no group is read. The extension was still seen in the second segment, so the hello ends
			// once supported_versions is read in the third.
			name: "Split-Supported-Groups-Header-Seen-In-Earlier-Segment-Ends-At-Supported-Versions",
			run: rawSegments(clientHelloWithEncodedExtensions(supportedGroups(x25519MLKEM768, x25519, p256), supportedVersions13, tlsExtension(tlsExtPadding, make([]byte, 64)), tlsExtension(0xfe00, make([]byte, 3))), func(record []byte) []int {
				groups, _ := findHelloExtension(record, tlsHandshakeClientHello, tlsExtSupportedGroups)
				versions, _ := findHelloExtension(record, tlsHandshakeClientHello, tlsExtSupportedVersions)
				padding := versions + len(supportedVersions13)
				// Inside the header, then after the list length and the first byte of the list
				return []int{groups + 2, groups + 4 + 2 + 1, padding + 2, padding + 16, padding + 24}
			}),
			validate:  expectOffered(nil, 0, true, noTLS12),
			outcome:   &helloParsedCounter,
			unchanged: &helloTruncatedCounter,
			continued: true,
		},
		{
			// supported_groups is in the first segment, and the supported_versions list is split over the next two: the
			// hello ends once the list is read, in the third, which ends inside the header of the next extension.
			name: "Supported-Groups-Seen-Before-Supported-Versions-Split-Twice",
			run: rawSegments(clientHelloWithEncodedExtensions(supportedGroups(x25519MLKEM768, x25519), supportedVersions, tlsExtension(tlsExtPadding, make([]byte, 64)), tlsExtension(0xfe00, make([]byte, 3))), func(record []byte) []int {
				versions, _ := findHelloExtension(record, tlsHandshakeClientHello, tlsExtSupportedVersions)
				padding := versions + len(supportedVersions)
				// After the list length and the first byte of each version
				return []int{versions + 4 + 1 + 1, versions + 4 + 1 + 3, padding + 2, padding + 16, padding + 24}
			}),
			validate:  expectOffered([]uint16{x25519MLKEM768}, 0, true),
			outcome:   &helloParsedCounter,
			unchanged: &helloTruncatedCounter,
			continued: true,
		},
		{
			// The boundary splits the supported_versions list, whose end is exactly the end of the next segment:
			// the walk for supported_groups resumes at the start of the third.
			name: "Supported-Versions-List-Ends-Segment-Groups-In-Next",
			run: rawSegments(clientHelloWithEncodedExtensions(tlsExtension(tlsExtPadding, make([]byte, 8)), supportedVersions13, tlsExtension(tlsExtPadding, make([]byte, 8)), supportedGroups(x25519MLKEM768, x25519)), func(record []byte) []int {
				versions, _ := findHelloExtension(record, tlsHandshakeClientHello, tlsExtSupportedVersions)
				// After the list length and the first byte of the version, then at the end of the list
				return []int{versions + 4 + 1 + 1, versions + len(supportedVersions13)}
			}),
			validate:  expectOffered([]uint16{x25519MLKEM768}, 0, true, noTLS12),
			outcome:   &helloParsedCounter,
			unchanged: &helloTruncatedCounter,
			continued: true,
		},
		{
			// The boundary splits the supported_versions header, and supported_groups is in a third segment: the walk
			// that completes the header reads supported_versions, then resumes for supported_groups only.
			name: "Split-Supported-Versions-Header-Groups-In-Third-Segment",
			run: rawSegments(clientHelloWithEncodedExtensions(tlsExtension(tlsExtPadding, make([]byte, 8)), supportedVersions13, tlsExtension(tlsExtPadding, make([]byte, 8)), supportedGroups(mlkem768, x25519)), func(record []byte) []int {
				versions, _ := findHelloExtension(record, tlsHandshakeClientHello, tlsExtSupportedVersions)
				groups, _ := findHelloExtension(record, tlsHandshakeClientHello, tlsExtSupportedGroups)
				return []int{versions + 2, groups}
			}),
			validate:  expectOffered([]uint16{mlkem768}, 0, true, noTLS12),
			outcome:   &helloParsedCounter,
			unchanged: &helloTruncatedCounter,
			continued: true,
		},
		{
			// The boundary falls between the supported_groups header and its list length: the list isn't read, and the
			// hello ends once supported_versions is read in the next segment.
			name: "Split-Before-Supported-Groups-List-Length",
			run: rawSegments(clientHelloWithEncodedExtensions(supportedGroups(x25519MLKEM768, x25519), supportedVersions13), func(record []byte) []int {
				groups, _ := findHelloExtension(record, tlsHandshakeClientHello, tlsExtSupportedGroups)
				return []int{groups + 4}
			}),
			validate:  expectOffered(nil, 0, true, noTLS12),
			outcome:   &helloParsedCounter,
			continued: true,
		},
		{
			// supported_groups opens the second segment of a walk for supported_groups only, and the boundary after it
			// splits the header of the last extension: the groups end the walk, and the hello counts as parsed.
			name: "Groups-Only-Walk-Finds-Groups-Before-Split-Extension",
			run: rawSegments(clientHelloWithEncodedExtensions(supportedVersions13, tlsExtension(tlsExtPadding, make([]byte, 8)), supportedGroups(x25519MLKEM768, x25519), tlsExtension(tlsExtPadding, make([]byte, 64))), func(record []byte) []int {
				groups, _ := findHelloExtension(record, tlsHandshakeClientHello, tlsExtSupportedGroups)
				padding := groups + 4 + 2 + 2*2
				return []int{groups, padding + 2}
			}),
			validate:  expectOffered([]uint16{x25519MLKEM768}, 0, true, noTLS12),
			outcome:   &helloParsedCounter,
			unchanged: &helloTruncatedCounter,
			continued: true,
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
			if tt.unchanged != nil {
				assert.Equal(t, tt.unchanged.get(before), tt.unchanged.get(after), "telemetry counter %s grew", tt.unchanged.name)
			}
			if tt.continued {
				assert.Greater(t, helloContinuedCounter.get(after), helloContinuedCounter.get(before), "telemetry counter %s did not grow", helloContinuedCounter.name)
			}
			tt.validate(t, port)
		})
	}
}

// curveHandshake returns a function that completes a TLS 1.3 handshake between a server and a client preferring the
// given groups, checks that it negotiated group, with a HelloRetryRequest if hrr is set, and returns the port the
// client connected to.
func curveHandshake(serverCurves, clientCurves []tls.CurveID, group tls.CurveID, hrr bool) func(t *testing.T) uint16 {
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

// withMLKEM runs run with the ML-KEM hybrids enabled. The module's godebug settings turn them off for the Agent's own
// connections, but the other processes the Agent observes use them.
func withMLKEM(run func(t *testing.T) uint16) func(t *testing.T) uint16 {
	return func(t *testing.T) uint16 {
		t.Setenv("GODEBUG", "tlsmlkem=1")
		return run(t)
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

// clientHelloWithEncodedExtensions builds a ClientHello record with the given encoded extensions, in order.
func clientHelloWithEncodedExtensions(extensions ...[]byte) []byte {
	return clientHelloRecord(slices.Concat(extensions...))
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

// serverHelloWithVersions builds a ServerHello record with legacy_version legacy and cipherSuite, and with a
// supported_versions extension that selects selected, unless selected is 0.
func serverHelloWithVersions(legacy, selected, cipherSuite uint16) []byte {
	var hello []byte
	hello = binary.BigEndian.AppendUint16(hello, legacy)
	hello = append(hello, make([]byte, 32)...) // random
	hello = append(hello, 0)                   // empty session_id
	hello = binary.BigEndian.AppendUint16(hello, cipherSuite)
	hello = append(hello, 0) // compression_method: null
	if selected != 0 {
		extension := tlsExtension(tlsExtSupportedVersions, binary.BigEndian.AppendUint16(nil, selected))
		hello = binary.BigEndian.AppendUint16(hello, uint16(len(extension)))
		hello = append(hello, extension...)
	}

	handshake := []byte{tlsHandshakeServerHello, byte(len(hello) >> 16), byte(len(hello) >> 8), byte(len(hello))}
	handshake = append(handshake, hello...)

	record := []byte{tlsContentHandshake, 0x03, 0x03}
	record = binary.BigEndian.AppendUint16(record, uint16(len(handshake)))
	return append(record, handshake...)
}

// serverHelloPastPacket builds the start of a TLS 1.2 ServerHello with cipherSuite whose record, hello, and
// extensions claim more bytes than it holds: the extension walk stops at the end of the payload.
// serverHelloFillers returns n empty extensions of unassigned types, for a ServerHello.
func serverHelloFillers(n int) []byte {
	var fillers []byte
	for i := 0; i < n; i++ {
		fillers = append(fillers, tlsExtension(uint16(0xfe00+i), nil)...)
	}
	return fillers
}

// withServerHelloCipherSuite returns a copy of a ServerHello record from serverHelloWithExtensions with cipherSuite.
func withServerHelloCipherSuite(record []byte, cipherSuite uint16) []byte {
	record = slices.Clone(record)
	sessionIDLengthOffset := tlsRecordHeaderLen + tlsHandshakeHeaderLen + 2 + 32
	cipherSuiteOffset := sessionIDLengthOffset + 1 + int(record[sessionIDLengthOffset])
	binary.BigEndian.PutUint16(record[cipherSuiteOffset:], cipherSuite)
	return record
}

func serverHelloPastPacket(cipherSuite uint16) []byte {
	const extensionsLength = 0x100
	var hello []byte
	hello = binary.BigEndian.AppendUint16(hello, tls.VersionTLS12)
	hello = append(hello, make([]byte, 32)...) // random
	hello = append(hello, 0)                   // empty session_id
	hello = binary.BigEndian.AppendUint16(hello, cipherSuite)
	hello = append(hello, 0) // compression_method: null
	hello = binary.BigEndian.AppendUint16(hello, extensionsLength)
	helloLength := len(hello) + extensionsLength
	// One extension whose data, and the extensions after it, are not sent
	hello = append(hello, 0x00, 0x00, 0x00, 0xf0)

	handshake := []byte{tlsHandshakeServerHello, byte(helloLength >> 16), byte(helloLength >> 8), byte(helloLength)}
	handshake = append(handshake, hello...)

	record := []byte{tlsContentHandshake, 0x03, 0x03}
	record = binary.BigEndian.AppendUint16(record, uint16(tlsHandshakeHeaderLen+helloLength))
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

// serverHelloSegmentsBeforeSupportedVersions splits a record holding a ServerHello, but not a HelloRetryRequest, just
// before its supported_versions extension, so that its parse resumes in the next segment.
func serverHelloSegmentsBeforeSupportedVersions(record []byte) []int {
	if start := splitServerHelloBeforeSupportedVersions(record); start > 0 {
		return []int{start}
	}
	return nil
}

// serverHelloSegmentsTruncatedBeforeSupportedVersions splits a record holding a ServerHello, but not a
// HelloRetryRequest, just before its supported_versions extension, then sends the extension header one byte per
// segment. The continuation gives up after TLS_HELLO_MAX_CONTINUATION_SEGMENTS segments, before supported_versions, so
// the ServerHello publishes its cipher suite but no version.
func serverHelloSegmentsTruncatedBeforeSupportedVersions(record []byte) []int {
	if start := splitServerHelloBeforeSupportedVersions(record); start > 0 {
		return []int{start, start + 1, start + 2, start + 3}
	}
	return nil
}

// segmentedFirstWriteConn sends its first write that segments splits, which starts with the hello record, in one TCP
// segment per piece. Writes that segments doesn't split are sent whole. If release is set, it waits for it to be
// closed after the first piece. Go's TCP connections disable Nagle's algorithm, so each write leaves as its own segment.
type segmentedFirstWriteConn struct {
	net.Conn
	segments func([]byte) []int
	release  <-chan struct{}
	written  bool
}

func (c *segmentedFirstWriteConn) Write(b []byte) (int, error) {
	var offsets []int
	if !c.written {
		offsets = c.segments(b)
	}
	if len(offsets) == 0 {
		return c.Conn.Write(b)
	}
	c.written = true
	start := 0
	for i, end := range append(offsets, len(b)) {
		if i == 1 && c.release != nil {
			select {
			case <-c.release:
			case <-time.After(5 * time.Second):
				return start, errors.New("ServerHello continuation not released")
			}
		}
		n, err := c.Conn.Write(b[start:end])
		if err != nil {
			return start + n, err
		}
		start = end
	}
	return len(b), nil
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

// otherHandshakeTLS13Tags are the tags of a TLS 1.3 handshake with X25519MLKEM768, as another connection's
// ServerHello leaves them in a TLS tags entry.
var otherHandshakeTLS13Tags = netebpf.TLSTags{
	Chosen_version:     tls.VersionTLS13,
	Cipher_suite:       tls.TLS_AES_256_GCM_SHA384,
	Key_exchange_group: uint16(tls.X25519MLKEM768),
}

// ecdheServer starts a TLS server that negotiates at most maxVersion, with one ECDHE cipher suite for TLS 1.2, and
// returns its address. If wrap is set, it wraps each accepted connection.
func ecdheServer(t *testing.T, maxVersion uint16, wrap func(net.Conn) net.Conn) string {
	return startTLSServerWithConfig(t, tls.VersionTLS12, func(cfg *tls.Config) {
		cfg.MaxVersion = maxVersion
		cfg.CipherSuites = []uint16{tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256}
	}, wrap)
}

// heldFirstWriteConn holds its first write, the server's ServerHello flight, until release is closed.
type heldFirstWriteConn struct {
	net.Conn
	release <-chan struct{}
	held    bool
}

func (c *heldFirstWriteConn) Write(b []byte) (int, error) {
	if !c.held {
		c.held = true
		select {
		case <-c.release:
		case <-time.After(5 * time.Second):
			return 0, errors.New("ServerHello not released")
		}
	}
	return c.Conn.Write(b)
}

// serverHelloAfterOtherHandshake runs a handshake from a client that offers TLS 1.2 and 1.3 to a server that
// negotiates serverVersion, and returns the server's port. The server holds its ServerHello until the ClientHello is in
// the tuple's TLS tags entry, and the test then puts other's ServerHello tags there, as when another handshake's
// ServerHello reaches a tuple that doesn't see its ClientHello. With segments, the server sends its ServerHello in one
// TCP segment per piece, split at the offsets segments returns. Once the ServerHello is parsed, the entry itself must have dropped
// other's alert: a connection that replaces its tags with the entry's, as it does for a ClientHello random it hasn't
// seen, doesn't go through merge_tls_info's alert guard.
func serverHelloAfterOtherHandshake(t *testing.T, tr *Tracer, serverVersion uint16, segments func([]byte) []int, other netebpf.TLSTags) uint16 {
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseServer := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseServer)
	addr := ecdheServer(t, serverVersion, func(c net.Conn) net.Conn {
		if segments != nil {
			c = &segmentedFirstWriteConn{Conn: c, segments: segments}
		}
		return &heldFirstWriteConn{Conn: c, release: release}
	})
	serverAddr, err := net.ResolveTCPAddr("tcp", addr)
	require.NoError(t, err)

	conn, err := net.DialTimeout("tcp", addr, time.Second)
	require.NoError(t, err)
	tracertestutil.SetTestDeadline(conn)
	tlsConn := tls.Client(conn, &tls.Config{
		MinVersion:             tls.VersionTLS12,
		MaxVersion:             tls.VersionTLS13,
		InsecureSkipVerify:     true,
		SessionTicketsDisabled: true,
	})
	handshakeErr := make(chan error, 1)
	go func() { handshakeErr <- tlsConn.Handshake() }()

	tagsMap, err := tr.GetMap(probes.EnhancedTLSTagsMap)
	require.NoError(t, err)
	key := normalizedClassificationKey(conn.LocalAddr(), serverAddr)
	var view netebpf.TLSTagsWrapper
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		require.NoError(ct, tagsMap.Lookup(unsafe.Pointer(&key), unsafe.Pointer(&view)))
		require.NotZero(ct, view.Info.Offered_versions&ddtls.OfferedTLSVersion13)
	}, 3*time.Second, 100*time.Millisecond, "no ClientHello in the TLS tags entry")
	view.Info.Chosen_version = other.Chosen_version
	view.Info.Cipher_suite = other.Cipher_suite
	view.Info.Key_exchange_group = other.Key_exchange_group
	view.Info.Alert_description = other.Alert_description
	// As for a tuple that saw the other handshake's ServerHello but not this handshake's ClientHello
	view.Flags |= serverHelloSeenFinal
	require.NoError(t, tagsMap.Put(unsafe.Pointer(&key), unsafe.Pointer(&view)))

	releaseServer()
	require.NoError(t, <-handshakeErr)
	require.Equal(t, serverVersion, tlsConn.ConnectionState().Version)
	ownCipherSuite := tlsConn.ConnectionState().CipherSuite
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		require.NoError(ct, tagsMap.Lookup(unsafe.Pointer(&key), unsafe.Pointer(&view)))
		require.Equal(ct, ownCipherSuite, view.Info.Cipher_suite)
	}, 3*time.Second, 100*time.Millisecond, "the ServerHello is not in the TLS tags entry")
	require.Zero(t, view.Info.Alert_description, "the TLS tags entry kept another handshake's alert after the ServerHello")
	_, err = tlsConn.Write([]byte("ping"))
	require.NoError(t, err)
	require.NoError(t, conn.Close())
	return portOf(t, addr)
}

// serverHelloContinuationAfterOtherHandshake runs a TLS 1.3 handshake whose ServerHello the server sends in two TCP
// segments, split before supported_versions. Once the first segment is in the tuple's TLS tags entry, the test puts
// another handshake's TLS 1.2 ServerHello tags there, with leakedKeyExchangeGroup and leakedAlertDescription, before
// the server sends the second segment. The continuation must leave the entry with this ServerHello's tags only. It
// returns the server's port.
func serverHelloContinuationAfterOtherHandshake(t *testing.T, tr *Tracer) uint16 {
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseServer := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseServer)
	addr := startTLSServerWithConfig(t, tls.VersionTLS13, nil, func(c net.Conn) net.Conn {
		return &segmentedFirstWriteConn{Conn: c, segments: serverHelloSegmentsBeforeSupportedVersions, release: release}
	})
	serverAddr, err := net.ResolveTCPAddr("tcp", addr)
	require.NoError(t, err)

	conn, err := net.DialTimeout("tcp", addr, time.Second)
	require.NoError(t, err)
	tracertestutil.SetTestDeadline(conn)
	tlsConn := tls.Client(conn, &tls.Config{
		MinVersion:             tls.VersionTLS13,
		MaxVersion:             tls.VersionTLS13,
		InsecureSkipVerify:     true,
		SessionTicketsDisabled: true,
	})
	handshakeErr := make(chan error, 1)
	go func() { handshakeErr <- tlsConn.Handshake() }()

	tagsMap, err := tr.GetMap(probes.EnhancedTLSTagsMap)
	require.NoError(t, err)
	key := normalizedClassificationKey(conn.LocalAddr(), serverAddr)
	var view netebpf.TLSTagsWrapper
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		require.NoError(ct, tagsMap.Lookup(unsafe.Pointer(&key), unsafe.Pointer(&view)))
		require.NotZero(ct, view.Info.Cipher_suite)
	}, 3*time.Second, 100*time.Millisecond, "the ServerHello's first segment is not in the TLS tags entry")
	require.Zero(t, view.Info.Chosen_version, "the ServerHello's version was read before its second segment")
	ownCipherSuite := view.Info.Cipher_suite
	view.Info.Chosen_version = tls.VersionTLS12
	view.Info.Cipher_suite = tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256
	view.Info.Key_exchange_group = leakedKeyExchangeGroup
	view.Info.Alert_description = leakedAlertDescription
	require.NoError(t, tagsMap.Put(unsafe.Pointer(&key), unsafe.Pointer(&view)))

	releaseServer()
	require.NoError(t, <-handshakeErr)
	require.Equal(t, ownCipherSuite, tlsConn.ConnectionState().CipherSuite)
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		require.NoError(ct, tagsMap.Lookup(unsafe.Pointer(&key), unsafe.Pointer(&view)))
		require.Equal(ct, uint16(tls.VersionTLS13), view.Info.Chosen_version)
	}, 3*time.Second, 100*time.Millisecond, "the ServerHello's continuation didn't publish its version")
	require.Equal(t, ownCipherSuite, view.Info.Cipher_suite, "the continuation kept another handshake's cipher suite")
	require.NotEqual(t, leakedKeyExchangeGroup, view.Info.Key_exchange_group, "the continuation kept another handshake's group")
	require.Zero(t, view.Info.Alert_description, "the continuation kept another handshake's alert")
	_, err = tlsConn.Write([]byte("ping"))
	require.NoError(t, err)
	require.NoError(t, conn.Close())
	return portOf(t, addr)
}

// tlsHelloMaxContinuationSegments is TLS_HELLO_MAX_CONTINUATION_SEGMENTS: a hello continuation that would need more
// segments ends truncated.
const tlsHelloMaxContinuationSegments = 3

// keyShareFirstContinuationAfterOtherHandshake sends a raw TLS 1.3 ServerHello with an X25519MLKEM768 key_share
// before supported_versions, as BoringSSL and rustls write it, split inside key_share. Its first segment holds the
// cipher suite and group, and the continuation carries the group. Once that segment is in the tuple's TLS tags entry,
// the test puts another handshake's TLS 1.2 ServerHello tags, without a group, there. With truncate, the rest of
// key_share then comes in more segments than TLS_HELLO_MAX_CONTINUATION_SEGMENTS, so the continuation ends truncated
// and must not give its group to the other handshake's tags. Otherwise the rest of the ServerHello comes in one
// segment, and the entry must end with this ServerHello's cipher suite, version and group. It returns the port.
func keyShareFirstContinuationAfterOtherHandshake(t *testing.T, tr *Tracer, truncate bool) uint16 {
	supportedVersions := tlsExtension(tlsExtSupportedVersions, binary.BigEndian.AppendUint16(nil, tls.VersionTLS13))
	hello := serverHelloWithExtensions(false, serverKeyShare(tls.X25519MLKEM768, 1120), supportedVersions)
	keyShareStart, _ := findHelloExtension(hello, tlsHandshakeServerHello, tlsExtKeyShare)
	versionsStart, _ := findHelloExtension(hello, tlsHandshakeServerHello, tlsExtSupportedVersions)
	split := keyShareStart + 600
	const pieceLength = 100
	require.Less(t, split+(tlsHelloMaxContinuationSegments+1)*pieceLength, versionsStart, "key_share too short to truncate")

	addr := startSinkServer(t)
	conn, err := tracertestutil.DialTCP("tcp", addr)
	require.NoError(t, err)
	defer tracertestutil.GracefulCloseTCP(conn)
	tracertestutil.SetTestDeadline(conn)
	key := normalizedClassificationKey(conn.LocalAddr(), conn.RemoteAddr())
	tagsMap, err := tr.GetMap(probes.EnhancedTLSTagsMap)
	require.NoError(t, err)
	continuationMap, err := tr.GetMap(probes.TLSHandshakeContinuationMap)
	require.NoError(t, err)

	_, err = conn.Write(hello[:split])
	require.NoError(t, err)
	var view netebpf.TLSTagsWrapper
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		require.NoError(ct, tagsMap.Lookup(unsafe.Pointer(&key), unsafe.Pointer(&view)))
		require.Equal(ct, uint16(tls.TLS_AES_128_GCM_SHA256), view.Info.Cipher_suite)
		require.Equal(ct, uint16(tls.X25519MLKEM768), view.Info.Key_exchange_group)
	}, 3*time.Second, 100*time.Millisecond, "the ServerHello's first segment is not in the TLS tags entry")
	require.Zero(t, view.Info.Chosen_version, "the ServerHello's version was read before its second segment")
	pending := make([]byte, continuationMap.ValueSize())
	require.NoError(t, continuationMap.Lookup(unsafe.Pointer(&key), unsafe.Pointer(&pending[0])), "the ServerHello doesn't continue")

	view.Info.Chosen_version = tls.VersionTLS12
	view.Info.Cipher_suite = tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256
	view.Info.Key_exchange_group = 0
	require.NoError(t, tagsMap.Put(unsafe.Pointer(&key), unsafe.Pointer(&view)))

	if !truncate {
		_, err = conn.Write(hello[split:])
		require.NoError(t, err)
		require.EventuallyWithT(t, func(ct *assert.CollectT) {
			require.NoError(ct, tagsMap.Lookup(unsafe.Pointer(&key), unsafe.Pointer(&view)))
			require.Equal(ct, uint16(tls.VersionTLS13), view.Info.Chosen_version)
		}, 3*time.Second, 100*time.Millisecond, "the ServerHello's continuation didn't publish its version")
		require.Equal(t, uint16(tls.TLS_AES_128_GCM_SHA256), view.Info.Cipher_suite, "the continuation kept another handshake's cipher suite")
		require.Equal(t, uint16(tls.X25519MLKEM768), view.Info.Key_exchange_group, "the continuation lost the group of its first segment")
		return portOf(t, addr)
	}

	// Each write leaves as its own segment (no Nagle), and all of them end before supported_versions.
	for i := 0; i <= tlsHelloMaxContinuationSegments; i++ {
		_, err = conn.Write(hello[split+i*pieceLength : split+(i+1)*pieceLength])
		require.NoError(t, err)
	}
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		require.Error(ct, continuationMap.Lookup(unsafe.Pointer(&key), unsafe.Pointer(&pending[0])), "the continuation hasn't ended")
	}, 3*time.Second, 100*time.Millisecond)
	require.NoError(t, tagsMap.Lookup(unsafe.Pointer(&key), unsafe.Pointer(&view)))
	require.Equal(t, uint16(tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256), view.Info.Cipher_suite, "the truncated continuation replaced another handshake's cipher suite")
	require.Equal(t, uint16(tls.VersionTLS12), view.Info.Chosen_version, "the truncated continuation replaced another handshake's version")
	require.Zero(t, view.Info.Key_exchange_group, "the truncated continuation gave its group to another handshake's tags")
	return portOf(t, addr)
}

// rawServerHelloContinuationAfterOtherHandshake sends a raw ServerHello, built by serverHelloWithExtensions with the
// cipher suite TLS_AES_128_GCM_SHA256, in two TCP segments split at split. Once the first segment is in the tuple's
// TLS tags entry and the ServerHello continues, the test puts other's ServerHello tags there, as another handshake's
// ServerHello would, then sends the second segment. It returns the entry once the continuation has ended, and the port.
func rawServerHelloContinuationAfterOtherHandshake(t *testing.T, tr *Tracer, hello []byte, split int, other netebpf.TLSTags) (netebpf.TLSTagsWrapper, uint16) {
	addr := startSinkServer(t)
	conn, err := tracertestutil.DialTCP("tcp", addr)
	require.NoError(t, err)
	defer tracertestutil.GracefulCloseTCP(conn)
	tracertestutil.SetTestDeadline(conn)
	key := normalizedClassificationKey(conn.LocalAddr(), conn.RemoteAddr())
	tagsMap, err := tr.GetMap(probes.EnhancedTLSTagsMap)
	require.NoError(t, err)
	continuationMap, err := tr.GetMap(probes.TLSHandshakeContinuationMap)
	require.NoError(t, err)
	pending := make([]byte, continuationMap.ValueSize())

	_, err = conn.Write(hello[:split])
	require.NoError(t, err)
	var view netebpf.TLSTagsWrapper
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		require.NoError(ct, tagsMap.Lookup(unsafe.Pointer(&key), unsafe.Pointer(&view)))
		require.Equal(ct, uint16(tls.TLS_AES_128_GCM_SHA256), view.Info.Cipher_suite)
	}, 3*time.Second, 100*time.Millisecond, "the ServerHello's first segment is not in the TLS tags entry")
	require.NoError(t, continuationMap.Lookup(unsafe.Pointer(&key), unsafe.Pointer(&pending[0])), "the ServerHello doesn't continue")
	view.Info.Chosen_version = other.Chosen_version
	view.Info.Cipher_suite = other.Cipher_suite
	view.Info.Key_exchange_group = other.Key_exchange_group
	view.Info.Dhe_prime_size = other.Dhe_prime_size
	view.Info.Alert_description = other.Alert_description
	require.NoError(t, tagsMap.Put(unsafe.Pointer(&key), unsafe.Pointer(&view)))

	_, err = conn.Write(hello[split:])
	require.NoError(t, err)
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		require.Error(ct, continuationMap.Lookup(unsafe.Pointer(&key), unsafe.Pointer(&pending[0])), "the continuation hasn't ended")
	}, 3*time.Second, 100*time.Millisecond)
	require.NoError(t, tagsMap.Lookup(unsafe.Pointer(&key), unsafe.Pointer(&view)))
	return view, portOf(t, addr)
}

// retransmitCase describes a copy of a pending ServerHello's bytes for retransmittedServerHelloSegments. The pending
// hello's first segment is hello[:split], and the copy, hello[:copyEnd], is sent at the sequence number P where the
// socket's stream is. The pending hello's sequence numbers are set relative to P, so the copy falls where a retransmit
// would.
type retransmitCase struct {
	// The pending hello starts at P+startDelta, or keeps the start of the segment that created it, before P
	keepStart  bool
	startDelta uint32
	// The parse has reached P+split+advanced: advanced bytes past the first segment, P+split
	advanced uint32
	copyEnd  int
	// What the copy does to the pending hello
	outcome retransmitOutcome
	// Whether the copy replaces the pending hello as a copy, keeping its publish bit, or as a new hello with its own
	keepsPublish bool
}

type retransmitOutcome int

const (
	// The pending hello is left as it was
	retransmitIgnored retransmitOutcome = iota
	// The copy replaces the pending hello
	retransmitReplaces
	// The copy completes the hello, which is no longer pending
	retransmitCompletes
)

// retransmittedServerHelloSegments sends hello[:split], a ServerHello's first segment, whose parse continues in the
// next one, sets the pending hello's sequence numbers as c says, sends the copy, and checks what it did. Unless the copy
// completed the hello, it then sends the rest of the hello where the pending parse continues: after the copy if the copy
// replaced the pending hello, and otherwise after filler bytes up to where the parse has reached, as the stale
// segments a retransmit resends would be. It returns the server's port.
func retransmittedServerHelloSegments(t *testing.T, tr *Tracer, hello []byte, split int, c retransmitCase) uint16 {
	// tls_handshake_continuation_t, whose union holds the hello's resume
	var layout netebpf.TLSHandshakeContinuation
	const (
		continuationSize  = int(unsafe.Sizeof(layout))
		expectedSeqOffset = int(unsafe.Offsetof(layout.Expected_seq))
		publishOffset     = int(unsafe.Offsetof(layout.Resume) + unsafe.Offsetof(layout.Resume.Publish))
		startSeqOffset    = int(unsafe.Offsetof(layout.Start_seq))
		firstEndSeqOffset = int(unsafe.Offsetof(layout.First_end_seq))
	)
	addr := startSinkServer(t)
	conn, err := tracertestutil.DialTCP("tcp", addr)
	require.NoError(t, err)
	defer tracertestutil.GracefulCloseTCP(conn)
	tracertestutil.SetTestDeadline(conn)
	key := normalizedClassificationKey(conn.LocalAddr(), conn.RemoteAddr())
	continuationMap, err := tr.GetMap(probes.TLSHandshakeContinuationMap)
	require.NoError(t, err)
	require.Equal(t, uint32(continuationSize), continuationMap.ValueSize(), "tls_handshake_continuation_t changed")
	pending := make([]byte, continuationSize)
	seqAt := func(offset int) uint32 { return binary.NativeEndian.Uint32(pending[offset:]) }

	_, err = conn.Write(hello[:split])
	require.NoError(t, err)
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		require.NoError(ct, continuationMap.Lookup(unsafe.Pointer(&key), unsafe.Pointer(&pending[0])))
	}, 3*time.Second, 100*time.Millisecond, "the ServerHello doesn't continue")
	require.Equal(t, uint8(1), pending[publishOffset], "the first ServerHello of the handshake doesn't publish")
	// The copy is the next data the socket sends, so it starts at p.
	p := seqAt(expectedSeqOffset)
	reached := p + uint32(split) + c.advanced
	binary.NativeEndian.PutUint32(pending[expectedSeqOffset:], reached)
	binary.NativeEndian.PutUint32(pending[firstEndSeqOffset:], p+uint32(split))
	if !c.keepStart {
		binary.NativeEndian.PutUint32(pending[startSeqOffset:], p+c.startDelta)
	}
	require.NoError(t, continuationMap.Put(unsafe.Pointer(&key), unsafe.Pointer(&pending[0])))

	before := readTracerTelemetry(t, tr)
	_, err = conn.Write(hello[:c.copyEnd])
	require.NoError(t, err)
	// Each view of the copy, on loopback, is parsed as a hello.
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		now := readTracerTelemetry(t, tr)
		if c.outcome == retransmitCompletes {
			require.GreaterOrEqual(ct, now.Tls_hello_parsed, before.Tls_hello_parsed+2)
		} else {
			require.GreaterOrEqual(ct, now.Tls_hello_continued, before.Tls_hello_continued+2)
		}
	}, 3*time.Second, 100*time.Millisecond, "the copy wasn't parsed")

	if c.outcome == retransmitCompletes {
		require.Error(t, continuationMap.Lookup(unsafe.Pointer(&key), unsafe.Pointer(&pending[0])), "the completed hello is still pending")
		require.Equal(t, before.Tls_hello_truncated, readTracerTelemetry(t, tr).Tls_hello_truncated, "the completed hello counted as truncated")
		return portOf(t, addr)
	}
	require.NoError(t, continuationMap.Lookup(unsafe.Pointer(&key), unsafe.Pointer(&pending[0])))
	rest := hello[split:]
	if c.outcome == retransmitIgnored {
		require.Equal(t, reached, seqAt(expectedSeqOffset), "the copy replaced the pending hello")
		require.Equal(t, uint8(1), pending[publishOffset], "the copy changed whether the pending hello publishes")
		if filler := reached - (p + uint32(c.copyEnd)); filler > 0 {
			_, err = conn.Write(make([]byte, filler))
			require.NoError(t, err)
		}
	} else {
		require.Equal(t, p, seqAt(startSeqOffset), "the copy didn't replace the pending hello")
		require.Equal(t, p+uint32(c.copyEnd), seqAt(expectedSeqOffset), "the copy didn't replace the pending hello")
		if c.keepsPublish {
			require.Equal(t, uint8(1), pending[publishOffset], "the copy made the pending hello a later ServerHello")
		} else {
			// A new hello, not a copy, is parsed as a later ServerHello of the handshake.
			require.Equal(t, uint8(0), pending[publishOffset], "the new hello kept the pending hello's publish bit")
		}
		rest = hello[c.copyEnd:]
	}
	_, err = conn.Write(rest)
	require.NoError(t, err)
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		require.Error(ct, continuationMap.Lookup(unsafe.Pointer(&key), unsafe.Pointer(&pending[0])))
	}, 3*time.Second, 100*time.Millisecond, "the continuation hasn't ended")
	return portOf(t, addr)
}

// otherHandshakeViewWithoutClientHello runs a handshake that negotiates ownVersion, waits for the connection to take
// its tags, then replaces the tuple's TLS tags entry with a view that saw no ClientHello and has another handshake's
// tags, other. A TLS 1.3 ServerHello is split before supported_versions, and its continuation gives up before reading
// it, so the connection has a cipher suite but no version: only the cipher suite tells the handshakes apart. It returns
// the server's port.
func otherHandshakeViewWithoutClientHello(t *testing.T, tr *Tracer, ownVersion uint16, other netebpf.TLSTags) uint16 {
	return replaceViewAfterConnectionTags(t, tr, ownVersion, func(own netebpf.TLSTagsWrapper) netebpf.TLSTagsWrapper {
		return netebpf.TLSTagsWrapper{Updated: own.Updated, Info: other}
	})
}

// sameClientHelloViewWithAlert runs a TLS 1.2 handshake, waits for the connection to take its tags, then replaces the
// tuple's TLS tags entry with a view of the same handshake that has its ClientHello random and offered versions, no
// ServerHello tags, and a fatal alert. That is the view of a tuple that sees only the client's packets, such as the
// client's tuple before DNAT, when the client rejects the certificate after another tuple saw the ServerHello. It
// returns the server's port.
func sameClientHelloViewWithAlert(t *testing.T, tr *Tracer) uint16 {
	return replaceViewAfterConnectionTags(t, tr, tls.VersionTLS12, func(own netebpf.TLSTagsWrapper) netebpf.TLSTagsWrapper {
		require.NotZero(t, own.Client_random, "the TLS tags entry has no ClientHello random")
		return netebpf.TLSTagsWrapper{
			Updated:       own.Updated,
			Client_random: own.Client_random,
			Info: netebpf.TLSTags{
				Offered_versions:  own.Info.Offered_versions,
				Alert_description: leakedAlertDescription,
			},
		}
	})
}

// replaceViewAfterConnectionTags runs a handshake that negotiates ownVersion, waits for the connection to take its
// tags, then replaces the tuple's TLS tags entry with the one view returns from the entry the connection took, and
// sends more data so the connection reads it. A TLS 1.3 ServerHello is split before supported_versions, and its
// continuation gives up before reading it, so the connection has a cipher suite but no version. It returns the
// server's port.
func replaceViewAfterConnectionTags(t *testing.T, tr *Tracer, ownVersion uint16, view func(own netebpf.TLSTagsWrapper) netebpf.TLSTagsWrapper) uint16 {
	var wrap func(net.Conn) net.Conn
	ownChosenVersion := ownVersion
	if ownVersion == tls.VersionTLS13 {
		wrap = func(c net.Conn) net.Conn {
			return &segmentedFirstWriteConn{Conn: c, segments: serverHelloSegmentsTruncatedBeforeSupportedVersions}
		}
		ownChosenVersion = 0
	}
	addr := ecdheServer(t, ownVersion, wrap)
	serverAddr, err := net.ResolveTCPAddr("tcp", addr)
	require.NoError(t, err)
	port := portOf(t, addr)

	conn, err := net.DialTimeout("tcp", addr, time.Second)
	require.NoError(t, err)
	tracertestutil.SetTestDeadline(conn)
	tlsConn := tls.Client(conn, &tls.Config{
		MinVersion:             ownVersion,
		MaxVersion:             ownVersion,
		InsecureSkipVerify:     true,
		SessionTicketsDisabled: true,
	})
	require.NoError(t, tlsConn.Handshake())

	tagsMap, err := tr.GetMap(probes.EnhancedTLSTagsMap)
	require.NoError(t, err)
	key := normalizedClassificationKey(conn.LocalAddr(), serverAddr)
	var own netebpf.TLSTagsWrapper
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		require.NoError(ct, tagsMap.Lookup(unsafe.Pointer(&key), unsafe.Pointer(&own)))
		require.NotZero(ct, own.Info.Cipher_suite)
		require.Equal(ct, ownChosenVersion, own.Info.Chosen_version)
	}, 3*time.Second, 100*time.Millisecond, "no TLS tags for the connection")
	ownCipherTag := fmt.Sprintf("%s0x%04X", ddtls.TagTLSCipherSuiteID, own.Info.Cipher_suite)
	_, err = tlsConn.Write([]byte("ping"))
	require.NoError(t, err)
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		tags, ok := tlsConnectionTags(ct, tr, port)
		require.True(ct, ok, "connection not reported")
		require.Contains(ct, tags, ownCipherTag)
	}, 3*time.Second, 100*time.Millisecond, "the connection didn't take its tags")

	replacement := view(own)
	require.NoError(t, tagsMap.Put(unsafe.Pointer(&key), unsafe.Pointer(&replacement)))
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
	return reuseTupleAfterLeakVersions(t, tr, leakedStack, tls.VersionTLS12, tls.VersionTLS13, nil)
}

// reuseTupleAfterLeakVersions is reuseTupleAfterLeak with the first and second connections negotiating first and
// second. The leaked entry also gets leakedKeyExchangeGroup, leakedAlertDescription and X25519MLKEM768 as an offered
// group. With secondSplit, the second connection sends its ClientHello in two TCP segments, split at the offset
// secondSplit returns.
func reuseTupleAfterLeakVersions(t *testing.T, tr *Tracer, leakedStack *netebpf.ProtocolStack, first, second uint16, secondSplit func([]byte) int) uint16 {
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
	handshake := func(version uint16, split func([]byte) int) *net.TCPConn {
		conn, err := dialer.Dial("tcp", addr)
		require.NoError(t, err)
		tracertestutil.SetTestDeadline(conn)
		clientConn := conn
		if split != nil {
			clientConn = &splitFirstWriteConn{Conn: conn, splitAt: split}
		}
		tlsConn := tls.Client(clientConn, &tls.Config{
			MinVersion:             version,
			MaxVersion:             version,
			InsecureSkipVerify:     true,
			SessionTicketsDisabled: true,
			CipherSuites:           []uint16{tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256},
			// Classical groups only, so a post-quantum group offered can only come from the leaked entry
			CurvePreferences: []tls.CurveID{tls.X25519, tls.CurveP256},
		})
		require.NoError(t, tlsConn.Handshake())
		return conn.(*net.TCPConn)
	}

	tagsMap, err := tr.GetMap(probes.EnhancedTLSTagsMap)
	require.NoError(t, err)
	key := normalizedClassificationKey(clientAddr, serverAddr)

	firstConn := handshake(first, nil)
	var leaked netebpf.TLSTagsWrapper
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		require.NoError(ct, tagsMap.Lookup(unsafe.Pointer(&key), unsafe.Pointer(&leaked)))
		require.Equal(ct, first, leaked.Info.Chosen_version)
	}, 3*time.Second, 100*time.Millisecond, "no TLS tags for the first connection")
	// Offered versions the second connection doesn't offer, and a group it doesn't negotiate, so leaked ones stand out
	leaked.Info.Offered_versions |= ddtls.OfferedTLSVersion10 | ddtls.OfferedTLSVersion11
	leaked.Info.Key_exchange_group = leakedKeyExchangeGroup
	leaked.Info.Alert_description = leakedAlertDescription
	leaked.Info.Offered_pq_groups = ddtls.OfferedPQGroupX25519MLKEM768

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

	secondConn := handshake(second, secondSplit)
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
