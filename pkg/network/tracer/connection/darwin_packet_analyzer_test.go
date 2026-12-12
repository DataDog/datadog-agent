// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build darwin

package connection

import (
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

func TestClassifyDarwinTLSRejectsInvalidHellos(t *testing.T) {
	withVersionAt := func(record []byte, offset int, version uint16) []byte {
		out := append([]byte(nil), record...)
		binary.BigEndian.PutUint16(out[offset:], version)
		return out
	}
	// The record header, the handshake header, and the ServerHello up to its extensions length
	const recordVersionOffset, helloVersionOffset, serverExtensionsLengthOffset = 1, 9, 47
	extensionsPastHello := testDarwinServerHello()
	binary.BigEndian.PutUint16(extensionsPastHello[serverExtensionsLengthOffset:], 0x00ff)
	for _, tt := range []struct {
		name   string
		record []byte
	}{
		{"Record-Version-0200", withVersionAt(testDarwinServerHello(), recordVersionOffset, 0x0200)},
		{"Record-Garbage", withVersionAt(testDarwinClientHello(), recordVersionOffset, 0x5c36)},
		{"ClientHello-Version-0200", withVersionAt(testDarwinClientHello(), helloVersionOffset, 0x0200)},
		{"ServerHello-Version-0200", withVersionAt(testDarwinServerHello(), helloVersionOffset, 0x0200)},
		{"ServerHello-Garbage", withVersionAt(testDarwinServerHello(), helloVersionOffset, 0x5c36)},
		{
			"ServerHello-Selects-Garbage",
			testDarwinServerHelloWithExtensions(testDarwinExtension(tlsSupportedVersion, binary.BigEndian.AppendUint16(nil, 0x5c36))),
		},
		{
			// Only TLS 1.3 is selected through supported_versions.
			"ServerHello-Selects-TLS12",
			testDarwinServerHelloWithExtensions(testDarwinExtension(tlsSupportedVersion, binary.BigEndian.AppendUint16(nil, tls.VersionTLS12))),
		},
		{
			// A rejected ServerHello reports no key exchange group either.
			"ServerHello-Selects-TLS12-With-Key-Share",
			testDarwinServerHelloWithExtensions(
				testDarwinKeyShareExtension(tls.X25519, 32),
				testDarwinExtension(tlsSupportedVersion, binary.BigEndian.AppendUint16(nil, tls.VersionTLS12)),
			),
		},
		{
			// Longer than a selected version: its first two bytes are what counts.
			"ServerHello-Selects-Garbage-In-Longer-Extension",
			testDarwinServerHelloWithExtensions(testDarwinExtension(tlsSupportedVersion, []byte{0x5c, 0x36, 0x03, 0x04})),
		},
		{
			"ServerHello-Empty-Supported-Versions",
			testDarwinServerHelloWithExtensions(testDarwinExtension(tlsSupportedVersion, nil)),
		},
		// Like the socket filter, a ServerHello whose extensions don't parse publishes nothing.
		{"ServerHello-Extensions-Longer-Than-Hello", extensionsPastHello},
		{
			"ServerHello-Extension-Overruns-Extensions",
			testDarwinServerHelloWithExtensions(testDarwinExtension(tlsSupportedVersion, binary.BigEndian.AppendUint16(nil, 0x5c36)), []byte{0x00, 0x10, 0x00, 0xff}),
		},
		{"ServerHello-Bytes-After-Last-Extension", testDarwinServerHelloWithExtensions(testDarwinSupportedVersionsExtension(), []byte{0x00, 0x00})},
		{"ServerHello-Key-Share-Too-Short", testDarwinServerHelloWithExtensions(testDarwinSupportedVersionsExtension(), testDarwinExtension(tlsKeyShare, []byte{0x11}))},
		// TLS 1.3 sets legacy_version to TLS 1.2.
		{"ServerHello-Legacy-TLS13", withVersionAt(testDarwinServerHello(), helloVersionOffset, tls.VersionTLS13)},
		{"ServerHello-Legacy-TLS13-No-Extensions", withVersionAt(testDarwinServerHelloWithExtensions(), helloVersionOffset, tls.VersionTLS13)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			stack, tags := classifyDarwinPrefix(tt.record)
			require.Equal(t, protocols.Unknown, stack.Encryption)
			require.True(t, tags.IsEmpty())
		})
	}
}

// Like the socket filter, a ServerHello reports a legacy version other than TLS 1.2 without reading its extensions.
func TestClassifyDarwinTLSServerHelloLegacyVersionIgnoresExtensions(t *testing.T) {
	record := testDarwinServerHelloWithExtensions(testDarwinExtension(tlsSupportedVersion, binary.BigEndian.AppendUint16(nil, 0x5c36)))
	binary.BigEndian.PutUint16(record[9:], tls.VersionTLS11)
	stack, tags := classifyDarwinPrefix(record)
	require.Equal(t, protocols.TLS, stack.Encryption)
	require.Equal(t, uint16(tls.VersionTLS11), tags.ChosenVersion)
	require.Equal(t, uint16(tls.TLS_AES_128_GCM_SHA256), tags.CipherSuite)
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
			_, tags := classifyDarwinPrefix(tc.prefix)
			require.Equal(t, tc.want, tags.AlertDescription)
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
