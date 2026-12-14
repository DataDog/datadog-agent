// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build darwin

package connection

import (
	"bytes"
	"crypto/tls"
	"encoding/binary"
	"testing"

	"github.com/google/gopacket/layers"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/network"
	"github.com/DataDog/datadog-agent/pkg/network/protocols"
	tlstags "github.com/DataDog/datadog-agent/pkg/network/protocols/tls"
)

func TestDarwinPacketAnalyzerDerivesOnlyPacketEvidence(t *testing.T) {
	analyzer := newDarwinPacketAnalyzer(10)
	syn := &layers.TCP{Seq: 100, SYN: true}
	analysis := analyzer.process(1, true, false, syn)
	require.Equal(t, network.OUTGOING, analysis.direction)

	payload := &layers.TCP{
		Seq:       101,
		ACK:       true,
		BaseLayer: layers.BaseLayer{Payload: []byte("payload")},
	}
	analyzer.process(1, true, false, payload)
	analysis = analyzer.process(1, true, false, payload)
	require.Equal(t, uint32(1), analysis.retransmits)

	reset := &layers.TCP{Seq: 200, ACK: true, RST: true}
	analysis = analyzer.process(1, false, false, reset)
	require.True(t, analysis.reset)
	require.True(t, analysis.handshakeSeen)
	analysis = analyzer.process(1, false, false, reset)
	require.False(t, analysis.reset)
}

func TestDarwinPacketAnalyzerReportsResetWithoutHandshake(t *testing.T) {
	analyzer := newDarwinPacketAnalyzer(10)
	analyzer.process(2, true, false, &layers.TCP{Seq: 10, SYN: true})

	analysis := analyzer.process(2, false, false, &layers.TCP{Seq: 20, ACK: true, RST: true})

	require.True(t, analysis.reset)
	require.False(t, analysis.handshakeSeen)
}

func TestDarwinPrefixAssemblerReordersAndMergesOverlap(t *testing.T) {
	var assembler darwinPrefixAssembler
	assembler.add(105, []byte(" world"))
	assembler.add(100, []byte("hello"))
	assembler.add(103, []byte("lo world!"))

	require.Equal(t, "hello world!", string(assembler.bytes()))
}

func TestDarwinPrefixAssemblerReplacementRespectsLimit(t *testing.T) {
	const half = darwinPrefixLimit / 2
	storedBytes := func(assembler *darwinPrefixAssembler) int {
		total := 0
		for _, segment := range assembler.segments {
			total += len(segment.data)
		}
		return total
	}

	t.Run("clamped", func(t *testing.T) {
		var assembler darwinPrefixAssembler
		require.True(t, assembler.add(0, make([]byte, half/2)))
		require.True(t, assembler.add(half, make([]byte, half)))

		require.True(t, assembler.add(0, make([]byte, half+half/2)))
		require.Equal(t, darwinPrefixLimit, storedBytes(&assembler))
		require.Len(t, assembler.segments[0].data, half)
		require.True(t, assembler.truncated)
	})

	t.Run("full", func(t *testing.T) {
		var assembler darwinPrefixAssembler
		require.True(t, assembler.add(0, make([]byte, half)))
		require.True(t, assembler.add(half, make([]byte, half)))

		require.False(t, assembler.add(0, make([]byte, half+half/2)))
		require.Equal(t, darwinPrefixLimit, storedBytes(&assembler))
		require.Len(t, assembler.segments[0].data, half)
		require.True(t, assembler.truncated)
	})
}

// TestDarwinPacketAnalyzerClassifiesOnlyWhenPrefixGrows skips classify on ACKs
// after the HTTP prefix has already been accepted.
func TestDarwinPacketAnalyzerClassifiesOnlyWhenPrefixGrows(t *testing.T) {
	analyzer := newDarwinPacketAnalyzer(10)
	request := []byte("GET / HTTP/1.1\r\nHost: example.com\r\n\r\n")
	analysis := analyzer.process(3, true, false, &layers.TCP{
		Seq:       100,
		ACK:       true,
		BaseLayer: layers.BaseLayer{Payload: request},
	})
	require.Equal(t, protocols.HTTP, analysis.protocolStack.Application)

	analyzer.mu.Lock()
	classified := analyzer.flows[3].classifyCount
	analyzer.mu.Unlock()
	require.Equal(t, 1, classified)

	for i := 0; i < 8; i++ {
		analysis = analyzer.process(3, true, false, &layers.TCP{Seq: 100 + uint32(len(request)), ACK: true})
		require.Equal(t, protocols.HTTP, analysis.protocolStack.Application)
	}

	analyzer.mu.Lock()
	require.Equal(t, classified, analyzer.flows[3].classifyCount)
	analyzer.mu.Unlock()
}

func TestClassifyDarwinHTTPPrefixes(t *testing.T) {
	stack, _ := classifyDarwinPrefix([]byte("GET / HTTP/1.1\r\nHost: example.com\r\n\r\n"))
	require.Equal(t, protocols.HTTP, stack.Application)

	stack, _ = classifyDarwinPrefix([]byte("PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n"))
	require.Equal(t, protocols.HTTP2, stack.Application)

	stack, _ = classifyDarwinPrefix([]byte("HTTP/1.1 101 Switching Protocols\r\nUpgrade: h2c\r\n\r\n"))
	require.Equal(t, protocols.HTTP2, stack.Application)
}

func TestClassifyDarwinTLSClientAndServerHello(t *testing.T) {
	clientStack, clientTags := classifyDarwinPrefix(testDarwinClientHello())
	require.Equal(t, protocols.TLS, clientStack.Encryption)
	require.Equal(
		t,
		tlstags.OfferedTLSVersion12|tlstags.OfferedTLSVersion13,
		clientTags.OfferedVersions,
	)

	serverStack, serverTags := classifyDarwinPrefix(testDarwinServerHello())
	require.Equal(t, protocols.TLS, serverStack.Encryption)
	require.Equal(t, uint16(tls.VersionTLS13), serverTags.ChosenVersion)
	require.Equal(t, uint16(tls.TLS_AES_128_GCM_SHA256), serverTags.CipherSuite)
}

func TestClassifyDarwinTLSKeyExchangeGroup(t *testing.T) {
	for _, tt := range []struct {
		name       string
		extensions [][]byte
		group      tls.CurveID
	}{
		{
			// The X25519MLKEM768 server share is 1120 bytes
			name:       "X25519MLKEM768-After-Supported-Versions",
			extensions: [][]byte{testDarwinSupportedVersionsExtension(), testDarwinKeyShareExtension(tls.X25519MLKEM768, 1120)},
			group:      tls.X25519MLKEM768,
		},
		{
			name:       "X25519-Before-Supported-Versions",
			extensions: [][]byte{testDarwinKeyShareExtension(tls.X25519, 32), testDarwinSupportedVersionsExtension()},
			group:      tls.X25519,
		},
		{
			// A HelloRetryRequest key_share holds the selected group alone
			name:       "HelloRetryRequest-Selected-Group",
			extensions: [][]byte{testDarwinSupportedVersionsExtension(), testDarwinExtension(tlsKeyShare, binary.BigEndian.AppendUint16(nil, uint16(tls.CurveP256)))},
			group:      tls.CurveP256,
		},
		{
			// A PSK-only resumption has no key_share
			name:       "No-Key-Share",
			extensions: [][]byte{testDarwinSupportedVersionsExtension()},
		},
		{
			name:       "Key-Share-Too-Short",
			extensions: [][]byte{testDarwinSupportedVersionsExtension(), testDarwinExtension(tlsKeyShare, []byte{0x11})},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			stack, tags := classifyDarwinPrefix(testDarwinServerHelloWithExtensions(tt.extensions...))
			require.Equal(t, protocols.TLS, stack.Encryption)
			require.Equal(t, uint16(tls.VersionTLS13), tags.ChosenVersion)
			require.Equal(t, uint16(tt.group), tags.KeyExchangeGroup)
		})
	}
}

func TestClassifyDarwinTLSClientHelloOfferedVersions(t *testing.T) {
	for _, tt := range []struct {
		name     string
		versions []uint16
		offered  uint8
	}{
		// The TLS 1.2 legacy version is not an offer when supported_versions is present.
		{"TLS13-Only", []uint16{tls.VersionTLS13}, tlstags.OfferedTLSVersion13},
		{"TLS12-Only", []uint16{tls.VersionTLS12}, tlstags.OfferedTLSVersion12},
		{"Empty", nil, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			stack, tags := classifyDarwinPrefix(testDarwinClientHelloOffering(tt.versions...))
			require.Equal(t, protocols.TLS, stack.Encryption)
			require.Equal(t, tt.offered, tags.OfferedVersions)
		})
	}

	// Without supported_versions, the legacy version is the offer.
	body := make([]byte, 0, 40)
	body = binary.BigEndian.AppendUint16(body, tls.VersionTLS12)
	body = append(body, make([]byte, 32)...)
	body = append(body, 0) // session ID
	body = binary.BigEndian.AppendUint16(body, 2)
	body = binary.BigEndian.AppendUint16(body, tls.TLS_AES_128_GCM_SHA256)
	body = append(body, 1, 0) // one null compression method
	stack, tags := classifyDarwinPrefix(testDarwinTLSRecord(tlsClientHello, body))
	require.Equal(t, protocols.TLS, stack.Encryption)
	require.Equal(t, tlstags.OfferedTLSVersion12, tags.OfferedVersions)
}

func TestClassifyDarwinTLSRejectsTruncation(t *testing.T) {
	hello := testDarwinClientHello()
	for length := 0; length < len(hello); length++ {
		stack, tags := classifyDarwinPrefix(hello[:length])
		require.NotPanics(t, func() {
			_, _ = classifyDarwinPrefix(hello[:length])
		})
		if length < len(hello) {
			require.Equal(t, protocols.Unknown, stack.Encryption)
			require.True(t, tags.IsEmpty())
		}
	}

	crossRecord := append([]byte(nil), hello...)
	binary.BigEndian.PutUint16(crossRecord[3:5], 4)
	stack, tags := classifyDarwinPrefix(crossRecord)
	require.Equal(t, protocols.Unknown, stack.Encryption)
	require.True(t, tags.IsEmpty())
}

func TestDarwinPacketAnalyzerTLSAlert(t *testing.T) {
	alert := func(level, description byte) []byte {
		return []byte{tlsAlertRecord, 0x03, 0x03, 0x00, tlsAlertLength, level, description}
	}
	fatal := func(description byte) []byte { return alert(tlsAlertLevelFatal, description) }
	changeCipherSpec := []byte{tlsChangeCipherSpecRecord, 0x03, 0x03, 0x00, 0x01, 0x01}
	// A record of another handshake message, such as a TLS 1.2 CertificateRequest
	otherHandshake := []byte{tlsHandshakeRecord, 0x03, 0x03, 0x00, 0x04, 13, 0x00, 0x00, 0x00}
	applicationData := []byte{0x17, 0x03, 0x03, 0x00, 0x02, 0xaa, 0xbb}
	// TLS 1.2 encrypts alerts after ChangeCipherSpec, which makes them longer than 2 bytes. Its body starts like a
	// fatal handshake_failure, so only the record length keeps it from being read as one.
	encryptedAlert := append([]byte{tlsAlertRecord, 0x03, 0x03, 0x00, 0x1a, tlsAlertLevelFatal, 40}, make([]byte, 0x1a-2)...)
	tls12ServerHello := testDarwinServerHelloWithExtensions()
	// The analyzer reads the version from a HelloRetryRequest as from a ServerHello
	tls13ServerHello := testDarwinServerHello()
	concat := func(records ...[]byte) []byte {
		var out []byte
		for _, record := range records {
			out = append(out, record...)
		}
		return out
	}

	for _, tt := range []struct {
		name     string
		outgoing []byte
		incoming []byte
		want     uint8
	}{
		{"Before-ServerHello", testDarwinClientHello(), fatal(70), 70},
		{"TLS12-Client-Rejects-Server-Certificate", concat(testDarwinClientHello(), fatal(42)), concat(tls12ServerHello, otherHandshake), 42},
		{"TLS12-Client-Certificate-Rejected", concat(testDarwinClientHello(), changeCipherSpec), concat(tls12ServerHello, otherHandshake, fatal(42)), 42},
		{"TLS12-After-Server-ChangeCipherSpec", testDarwinClientHello(), concat(tls12ServerHello, changeCipherSpec, fatal(40)), 0},
		{"TLS12-Client-Alert-After-Its-ChangeCipherSpec", concat(testDarwinClientHello(), changeCipherSpec, fatal(40)), tls12ServerHello, 0},
		{"TLS13-After-HelloRetryRequest", concat(testDarwinClientHello(), changeCipherSpec, testDarwinClientHello()), concat(tls13ServerHello, changeCipherSpec, fatal(120)), 120},
		{"After-Application-Data", testDarwinClientHello(), concat(tls13ServerHello, applicationData, fatal(40)), 0},
		{"Encrypted-Alert", testDarwinClientHello(), concat(tls12ServerHello, encryptedAlert), 0},
		{"Warning-Alert", testDarwinClientHello(), concat(tls12ServerHello, alert(1, 40)), 0},
		{"Close-Notify", testDarwinClientHello(), concat(tls12ServerHello, fatal(0)), 0},
		{"Truncated-Alert", testDarwinClientHello(), concat(tls12ServerHello, fatal(40)[:6]), 0},
		{"Not-TLS", []byte("GET / HTTP/1.1\r\n\r\n"), fatal(40), 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			analyzer := newDarwinPacketAnalyzer(10)
			analyzer.process(1, true, false, &layers.TCP{Seq: 100, ACK: true, BaseLayer: layers.BaseLayer{Payload: tt.outgoing}})
			analysis := analyzer.process(1, false, false, &layers.TCP{Seq: 500, ACK: true, BaseLayer: layers.BaseLayer{Payload: tt.incoming}})
			require.Equal(t, tt.want, analysis.tlsTags.AlertDescription)
		})
	}
}

// TestDarwinPacketAnalyzerTLSAlertAfterLargeServerFlight checks a TLS 1.2 server rejecting a client certificate after
// a realistic flight: a certificate chain and a CertificateRequest with a CA list, in MSS-sized segments. Only what
// fits in the reassembled prefix is read, so an alert after a larger flight isn't tagged.
func TestDarwinPacketAnalyzerTLSAlertAfterLargeServerFlight(t *testing.T) {
	const mss = 1448
	handshakeRecord := func(handshakeType byte, length int) []byte {
		record := []byte{tlsHandshakeRecord, 0x03, 0x03}
		record = binary.BigEndian.AppendUint16(record, uint16(4+length))
		record = append(record, handshakeType, byte(length>>16), byte(length>>8), byte(length))
		return append(record, make([]byte, length)...)
	}
	const certificate, certificateRequest, serverHelloDone = 11, 13, 14
	alert := []byte{tlsAlertRecord, 0x03, 0x03, 0x00, tlsAlertLength, tlsAlertLevelFatal, 42}

	for _, tt := range []struct {
		name       string
		chainBytes int
		caBytes    int
		want       uint8
	}{
		// About 4 KB of certificates and a few CA names
		{"Typical", 4000, 1500, 42},
		// A long chain and a large CA list run past the 8 KiB prefix: a known gap.
		{"Past-Prefix-Limit", 6000, 3000, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var flight []byte
			for _, record := range [][]byte{
				testDarwinServerHelloWithExtensions(),
				handshakeRecord(certificate, tt.chainBytes),
				handshakeRecord(certificateRequest, tt.caBytes),
				handshakeRecord(serverHelloDone, 0),
			} {
				flight = append(flight, record...)
			}

			analyzer := newDarwinPacketAnalyzer(10)
			analyzer.process(1, true, false, &layers.TCP{Seq: 100, ACK: true, BaseLayer: layers.BaseLayer{Payload: testDarwinClientHello()}})
			seq := uint32(500)
			for start := 0; start < len(flight); start += mss {
				segment := flight[start:min(start+mss, len(flight))]
				analyzer.process(1, false, false, &layers.TCP{Seq: seq, ACK: true, BaseLayer: layers.BaseLayer{Payload: segment}})
				seq += uint32(len(segment))
			}
			analysis := analyzer.process(1, false, false, &layers.TCP{Seq: seq, ACK: true, BaseLayer: layers.BaseLayer{Payload: alert}})
			require.Equal(t, tt.want, analysis.tlsTags.AlertDescription)
		})
	}
}

func testDarwinClientHello() []byte {
	return testDarwinClientHelloOffering(tls.VersionTLS13, tls.VersionTLS12)
}

// testDarwinClientHelloOffering builds a ClientHello with a TLS 1.2 legacy version and a supported_versions extension
// listing versions.
func testDarwinClientHelloOffering(versions ...uint16) []byte {
	body := make([]byte, 0, 64)
	body = binary.BigEndian.AppendUint16(body, tls.VersionTLS12)
	body = append(body, make([]byte, 32)...)
	body = append(body, 0) // session ID
	body = binary.BigEndian.AppendUint16(body, 2)
	body = binary.BigEndian.AppendUint16(body, tls.TLS_AES_128_GCM_SHA256)
	body = append(body, 1, 0) // one null compression method
	extensions := make([]byte, 0, 5+2*len(versions))
	extensions = binary.BigEndian.AppendUint16(extensions, tlsSupportedVersion)
	extensions = binary.BigEndian.AppendUint16(extensions, uint16(1+2*len(versions)))
	extensions = append(extensions, byte(2*len(versions)))
	for _, version := range versions {
		extensions = binary.BigEndian.AppendUint16(extensions, version)
	}
	body = binary.BigEndian.AppendUint16(body, uint16(len(extensions)))
	body = append(body, extensions...)
	return testDarwinTLSRecord(tlsClientHello, body)
}

func testDarwinServerHello() []byte {
	return testDarwinServerHelloWithExtensions(testDarwinSupportedVersionsExtension())
}

// testDarwinServerHelloWithExtensions builds a ServerHello record with the given encoded extensions, in order.
func testDarwinServerHelloWithExtensions(extensions ...[]byte) []byte {
	body := make([]byte, 0, 64)
	body = binary.BigEndian.AppendUint16(body, tls.VersionTLS12)
	body = append(body, make([]byte, 32)...)
	body = append(body, 0) // session ID
	body = binary.BigEndian.AppendUint16(body, tls.TLS_AES_128_GCM_SHA256)
	body = append(body, 0) // null compression method
	var encoded []byte
	for _, extension := range extensions {
		encoded = append(encoded, extension...)
	}
	body = binary.BigEndian.AppendUint16(body, uint16(len(encoded)))
	body = append(body, encoded...)
	return testDarwinTLSRecord(tlsServerHello, body)
}

func testDarwinExtension(typ uint16, data []byte) []byte {
	extension := binary.BigEndian.AppendUint16(nil, typ)
	extension = binary.BigEndian.AppendUint16(extension, uint16(len(data)))
	return append(extension, data...)
}

func testDarwinSupportedVersionsExtension() []byte {
	return testDarwinExtension(tlsSupportedVersion, binary.BigEndian.AppendUint16(nil, tls.VersionTLS13))
}

// testDarwinKeyShareExtension builds a ServerHello key_share holding one entry for group with a keyLength-byte key.
func testDarwinKeyShareExtension(group tls.CurveID, keyLength int) []byte {
	entry := binary.BigEndian.AppendUint16(nil, uint16(group))
	entry = binary.BigEndian.AppendUint16(entry, uint16(keyLength))
	return testDarwinExtension(tlsKeyShare, append(entry, make([]byte, keyLength)...))
}

func testDarwinTLSRecord(handshakeType byte, body []byte) []byte {
	handshake := []byte{
		handshakeType,
		byte(len(body) >> 16),
		byte(len(body) >> 8),
		byte(len(body)),
	}
	handshake = append(handshake, body...)
	record := []byte{tlsHandshakeRecord, 0x03, 0x03}
	record = binary.BigEndian.AppendUint16(record, uint16(len(handshake)))
	return append(record, handshake...)
}

func TestClassifyDarwinTLS12ServerKeyExchange(t *testing.T) {
	for _, tt := range []struct {
		name      string
		suite     uint16
		ske       []byte
		group     tls.CurveID
		primeBits uint16
	}{
		{"ECDHE-P256", tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256, testDarwinECDHEParams(tls.CurveP256, 65), tls.CurveP256, 0},
		{"ECDHE-P384", tls.TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384, testDarwinECDHEParams(tls.CurveP384, 97), tls.CurveP384, 0},
		{"ECDHE-X25519", tls.TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305_SHA256, testDarwinECDHEParams(tls.X25519, 32), tls.X25519, 0},
		{"DHE-2048", 0x009E, testDarwinDHEParams(testDarwinPrime(256)), 0, 2048},
		{"DHE-1024", 0x0033, testDarwinDHEParams(testDarwinPrime(128)), 0, 1024},
		// Leading zero bytes are not part of the prime's size
		{"DHE-1024-Zero-Padded", 0x0033, testDarwinDHEParams(append([]byte{0, 0}, testDarwinPrime(128)...)), 0, 1024},
		{"DHE-Odd-Bits", 0x0033, testDarwinDHEParams([]byte{0x01, 0xFF}), 0, 9},
		// Explicit curves are not a NamedGroup
		{"ECDHE-Explicit-Curve", tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256, []byte{1, 0, 23, 1, 4}, 0, 0},
		{"ECDHE-Empty-Point", tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256, []byte{tlsNamedCurve, 0, 23, 0}, 0, 0},
		{"DHE-Empty-Prime", 0x0033, []byte{0, 0}, 0, 0},
		{"DHE-Prime-Overruns-Message", 0x0033, []byte{0xFF, 0xFF, 0x80}, 0, 0},
		// An RSA key exchange has no ServerKeyExchange to read, whatever follows
		{"RSA", tls.TLS_RSA_WITH_AES_128_GCM_SHA256, testDarwinECDHEParams(tls.CurveP256, 65), 0, 0},
		// PSK suites put an identity hint before the parameters
		{"ECDHE-PSK", 0xC035, testDarwinECDHEParams(tls.CurveP256, 65), 0, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			messages := testDarwinTLS12Flight(tt.suite, 3000, tt.ske)
			for _, layout := range []struct {
				name string
				data []byte
			}{
				{"Record-Per-Message", testDarwinRecords(messages...)},
				{"One-Record", testDarwinRecords(bytes.Join(messages, nil))},
				{"Fragmented", testDarwinRecords(testDarwinFragment(bytes.Join(messages, nil), 1000)...)},
			} {
				t.Run(layout.name, func(t *testing.T) {
					stack, tags := classifyDarwinPrefix(layout.data)
					require.Equal(t, protocols.TLS, stack.Encryption)
					require.Equal(t, uint16(tls.VersionTLS12), tags.ChosenVersion)
					require.Equal(t, tt.suite, tags.CipherSuite)
					require.Equal(t, uint16(tt.group), tags.KeyExchangeGroup)
					require.Equal(t, tt.primeBits, tags.DHEPrimeBits)
				})
			}
		})
	}
}

func TestClassifyDarwinTLS12ServerKeyExchangeStopsAtServerHelloDone(t *testing.T) {
	messages := testDarwinTLS12Flight(tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256, 100, testDarwinECDHEParams(tls.CurveP256, 65))
	// Move ServerHelloDone ahead of ServerKeyExchange
	messages[2], messages[3] = messages[3], messages[2]
	_, tags := classifyDarwinPrefix(testDarwinRecords(messages...))
	require.Equal(t, uint16(tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256), tags.CipherSuite)
	require.Zero(t, tags.KeyExchangeGroup)
}

func TestClassifyDarwinTLS11IgnoresServerKeyExchange(t *testing.T) {
	messages := testDarwinTLS12Flight(tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256, 100, testDarwinECDHEParams(tls.CurveP256, 65))
	binary.BigEndian.PutUint16(messages[0][4:6], tls.VersionTLS11)
	_, tags := classifyDarwinPrefix(testDarwinRecords(messages...))
	require.Equal(t, uint16(tls.VersionTLS11), tags.ChosenVersion)
	require.Zero(t, tags.KeyExchangeGroup)
}

func TestClassifyDarwinTLS13IgnoresFollowingMessages(t *testing.T) {
	hello := testDarwinServerHelloWithExtensions(testDarwinSupportedVersionsExtension())
	// Pretend a ServerKeyExchange follows, which TLS 1.3 never sends
	data := append(hello, testDarwinRecords(testDarwinHandshake(tlsServerKeyExchange, testDarwinECDHEParams(tls.CurveP256, 65)))...)
	_, tags := classifyDarwinPrefix(data)
	require.Equal(t, uint16(tls.VersionTLS13), tags.ChosenVersion)
	require.Zero(t, tags.KeyExchangeGroup)
	require.Zero(t, tags.DHEPrimeBits)
}

func TestClassifyDarwinTLS12ServerKeyExchangeTruncation(t *testing.T) {
	messages := testDarwinTLS12Flight(tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256, 200, testDarwinECDHEParams(tls.CurveP256, 65))
	flight := testDarwinRecords(messages...)
	// The ServerKeyExchange record ends where the ServerHelloDone record starts
	skeEnd := len(flight) - len(testDarwinRecords(messages[3]))
	for length := 0; length <= len(flight); length++ {
		var tags tlstags.Tags
		require.NotPanics(t, func() {
			_, tags = classifyDarwinPrefix(flight[:length])
		})
		if length >= skeEnd {
			require.Equal(t, uint16(tls.CurveP256), tags.KeyExchangeGroup, "length %d", length)
		} else {
			require.Zero(t, tags.KeyExchangeGroup, "length %d", length)
		}
	}
}

func TestDarwinPacketAnalyzerTLS12ServerKeyExchange(t *testing.T) {
	process := func(cookie uint64, certificateLength int, ske []byte, reverse bool) darwinPacketAnalysis {
		analyzer := newDarwinPacketAnalyzer(10)
		analyzer.process(cookie, true, false, &layers.TCP{Seq: 1, SYN: true})
		messages := testDarwinTLS12Flight(tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256, certificateLength, ske)
		segments := testDarwinFragment(testDarwinRecords(messages...), 1448)
		const isn = 5000
		offsets := make([]uint32, len(segments))
		for i := 1; i < len(segments); i++ {
			offsets[i] = offsets[i-1] + uint32(len(segments[i-1]))
		}
		order := make([]int, len(segments))
		for i := range order {
			order[i] = i
			if reverse {
				order[i] = len(segments) - 1 - i
			}
		}
		var analysis darwinPacketAnalysis
		for _, i := range order {
			analysis = analyzer.process(cookie, false, false, &layers.TCP{
				Seq:       isn + offsets[i],
				ACK:       true,
				BaseLayer: layers.BaseLayer{Payload: segments[i]},
			})
		}
		return analysis
	}

	t.Run("Out-Of-Order-Within-Prefix", func(t *testing.T) {
		analysis := process(1, 4000, testDarwinECDHEParams(tls.X25519, 32), true)
		require.Equal(t, protocols.TLS, analysis.protocolStack.Encryption)
		require.Equal(t, uint16(tls.X25519), analysis.tlsTags.KeyExchangeGroup)
		require.False(t, analysis.prefixTruncate)
	})

	t.Run("Beyond-Prefix-Limit", func(t *testing.T) {
		analysis := process(2, darwinPrefixLimit+1000, testDarwinECDHEParams(tls.CurveP256, 65), false)
		require.True(t, analysis.prefixTruncate)
		require.Equal(t, protocols.TLS, analysis.protocolStack.Encryption)
		require.Equal(t, uint16(tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256), analysis.tlsTags.CipherSuite)
		require.Zero(t, analysis.tlsTags.KeyExchangeGroup)
	})
}

// testDarwinTLS12Flight returns the ServerHello, Certificate, ServerKeyExchange and ServerHelloDone messages of a
// TLS 1.2 server flight. skeParams is the start of the ServerKeyExchange, before the signature.
func testDarwinTLS12Flight(suite uint16, certificateLength int, skeParams []byte) [][]byte {
	hello := binary.BigEndian.AppendUint16(nil, tls.VersionTLS12)
	hello = append(hello, make([]byte, 32)...)
	hello = append(hello, 32) // session ID
	hello = append(hello, make([]byte, 32)...)
	hello = binary.BigEndian.AppendUint16(hello, suite)
	hello = append(hello, 0)                                                   // null compression method
	hello = append(hello, testDarwinUint16Vector([]byte{0xFF, 1, 0, 1, 0})...) // renegotiation_info

	certificate := []byte{byte(certificateLength >> 16), byte(certificateLength >> 8), byte(certificateLength)}
	certificate = append([]byte{byte((certificateLength + 3) >> 16), byte((certificateLength + 3) >> 8), byte(certificateLength + 3)}, certificate...)
	certificate = append(certificate, make([]byte, certificateLength)...)

	ske := append([]byte(nil), skeParams...)
	ske = binary.BigEndian.AppendUint16(ske, uint16(tls.PSSWithSHA256))
	ske = append(ske, testDarwinUint16Vector(make([]byte, 256))...)

	return [][]byte{
		testDarwinHandshake(tlsServerHello, hello),
		testDarwinHandshake(11, certificate),
		testDarwinHandshake(tlsServerKeyExchange, ske),
		testDarwinHandshake(tlsServerHelloDone, nil),
	}
}

func testDarwinECDHEParams(curve tls.CurveID, pointLength int) []byte {
	params := []byte{tlsNamedCurve}
	params = binary.BigEndian.AppendUint16(params, uint16(curve))
	params = append(params, byte(pointLength))
	return append(params, make([]byte, pointLength)...)
}

func testDarwinDHEParams(prime []byte) []byte {
	params := testDarwinUint16Vector(prime)
	params = append(params, testDarwinUint16Vector([]byte{2})...)
	return append(params, testDarwinUint16Vector(make([]byte, len(prime)))...)
}

// testDarwinPrime returns a stand-in prime of length bytes with its top bit set.
func testDarwinPrime(length int) []byte {
	prime := bytes.Repeat([]byte{0xFF}, length)
	prime[0] = 0x80
	return prime
}

func testDarwinUint16Vector(data []byte) []byte {
	return append(binary.BigEndian.AppendUint16(nil, uint16(len(data))), data...)
}

func testDarwinHandshake(typ byte, body []byte) []byte {
	return append([]byte{typ, byte(len(body) >> 16), byte(len(body) >> 8), byte(len(body))}, body...)
}

// testDarwinRecords wraps each payload in a handshake record.
func testDarwinRecords(payloads ...[]byte) []byte {
	var records []byte
	for _, payload := range payloads {
		records = append(records, tlsHandshakeRecord, 0x03, 0x03)
		records = binary.BigEndian.AppendUint16(records, uint16(len(payload)))
		records = append(records, payload...)
	}
	return records
}

func testDarwinFragment(data []byte, size int) [][]byte {
	var fragments [][]byte
	for len(data) > size {
		fragments = append(fragments, data[:size])
		data = data[size:]
	}
	return append(fragments, data)
}

func TestClassifyDarwinTLSAlert(t *testing.T) {
	for _, tc := range []struct {
		name   string
		prefix []byte
		want   uint8
	}{
		{"fatal protocol_version", []byte{21, 3, 3, 0, 2, 2, 70}, 70},
		{"fatal handshake_failure", []byte{21, 3, 1, 0, 2, 2, 40}, 40},
		{"warning", []byte{21, 3, 3, 0, 2, 1, 40}, 0},
		{"close_notify", []byte{21, 3, 3, 0, 2, 2, 0}, 0},
		{"encrypted", append([]byte{21, 3, 3, 0, 0x1a}, make([]byte, 0x1a)...), 0},
		{"truncated", []byte{21, 3, 3, 0, 2, 2}, 0},
		{"not an alert", testDarwinServerHello(), 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, darwinTLSAlert(tc.prefix, 0))
		})
	}
}

func TestDarwinFlowKeepsAlertOnlyOnTLSFlows(t *testing.T) {
	alert := []byte{21, 3, 3, 0, 2, 2, 70}

	var rejected darwinPacketFlowState
	rejected.outgoingPrefix.add(100, testDarwinClientHello())
	rejected.incomingPrefix.add(500, alert)
	rejected.classify()
	require.Equal(t, protocols.TLS, rejected.protocolStack.Encryption)
	require.Equal(t, uint8(70), rejected.tlsTags.AlertDescription)

	var plain darwinPacketFlowState
	plain.incomingPrefix.add(500, alert)
	plain.classify()
	require.Zero(t, plain.tlsTags.AlertDescription)
}
