// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build darwin

package connection

import (
	"crypto/tls"
	"encoding/binary"
	"fmt"
	"strings"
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

func TestDarwinPrefixAssemblerWindow(t *testing.T) {
	const mss = 1448
	segment := func(index int) []byte {
		data := make([]byte, mss)
		for i := range data {
			data[i] = byte(index)
		}
		return data
	}

	t.Run("Bytes-Past-Window-Dropped", func(t *testing.T) {
		var assembler darwinPrefixAssembler
		for index := 0; index < 8; index++ {
			assembler.add(1000+uint32(index*mss), segment(index))
		}
		require.True(t, assembler.truncated)
		require.Len(t, assembler.buffer, darwinPrefixLimit)
		require.Len(t, assembler.bytes(), darwinPrefixLimit)
		require.False(t, assembler.add(1000+uint32(darwinPrefixLimit), []byte("past")))
	})

	t.Run("Late-First-Segment-Moves-Window", func(t *testing.T) {
		var assembler darwinPrefixAssembler
		for index := 1; index < 8; index++ {
			assembler.add(1000+uint32(index*mss), segment(index))
		}
		// Without a SYN, the window starts at the lowest segment seen.
		require.Equal(t, segment(1)[0], assembler.bytes()[0])
		require.True(t, assembler.add(1000, segment(0)))
		prefix := assembler.bytes()
		require.Len(t, prefix, darwinPrefixLimit)
		require.Equal(t, segment(0), prefix[:mss])
		require.Equal(t, segment(4), prefix[4*mss:5*mss])
		require.Len(t, assembler.buffer, darwinPrefixLimit)
	})

	t.Run("Anchored-Gap-Until-First-Segment", func(t *testing.T) {
		var assembler darwinPrefixAssembler
		assembler.anchor(1000)
		for index := 1; index < 8; index++ {
			assembler.add(1000+uint32(index*mss), segment(index))
		}
		require.Nil(t, assembler.bytes())
		require.True(t, assembler.truncated)
		require.True(t, assembler.add(1000, segment(0)))
		require.Len(t, assembler.bytes(), darwinPrefixLimit)
	})

	t.Run("Anchored-Bytes-Before-Start-Dropped", func(t *testing.T) {
		var assembler darwinPrefixAssembler
		assembler.anchor(100)
		require.True(t, assembler.add(90, []byte("0123456789abcdefghij")))
		require.Equal(t, "abcdefghij", string(assembler.bytes()))
		require.False(t, assembler.add(80, []byte("0123456789")))
	})

	t.Run("Anchor-Above-Data", func(t *testing.T) {
		var assembler darwinPrefixAssembler
		require.True(t, assembler.add(90, []byte("0123456789abcdefghij")))
		assembler.anchor(100)
		require.Equal(t, "abcdefghij", string(assembler.bytes()))
	})

	t.Run("Anchor-Above-All-Data", func(t *testing.T) {
		var assembler darwinPrefixAssembler
		require.True(t, assembler.add(90, []byte("0123")))
		assembler.anchor(100)
		require.Nil(t, assembler.bytes())
		require.True(t, assembler.add(100, []byte("fresh")))
		require.Equal(t, "fresh", string(assembler.bytes()))
	})

	t.Run("Anchor-After-Data", func(t *testing.T) {
		var assembler darwinPrefixAssembler
		require.True(t, assembler.add(105, []byte(" world")))
		assembler.anchor(100)
		require.Nil(t, assembler.bytes())
		require.True(t, assembler.add(100, []byte("hello")))
		require.Equal(t, "hello world", string(assembler.bytes()))
	})

	t.Run("Unanchored-Far-Segments-Ignored", func(t *testing.T) {
		var assembler darwinPrefixAssembler
		require.True(t, assembler.add(1_000_000, []byte("hello")))
		// More than a window before the start
		require.False(t, assembler.add(1_000_000-darwinPrefixLimit, []byte("stale")))
		// Half the sequence space after the start, which int32 arithmetic sees as before it
		require.False(t, assembler.add(1_000_000+1<<31+5, []byte("wrapped")))
		require.Equal(t, "hello", string(assembler.bytes()))
		// Within a window before the start, it moves the start down.
		require.True(t, assembler.add(1_000_000-5, []byte("say, ")))
		require.Equal(t, "say, hello", string(assembler.bytes()))
	})

	t.Run("Unanchored-No-Move-Down-After-Wrap", func(t *testing.T) {
		var assembler darwinPrefixAssembler
		start := uint32(1_000_000)
		require.True(t, assembler.add(start, []byte("hello")))
		// The stream advances through the whole sequence space, in steps under half of it.
		seq := start
		for step := 0; step < 4; step++ {
			seq += 1 << 30
			assembler.add(seq, []byte("x"))
		}
		// Back within a window below the start, 4 GB later
		require.False(t, assembler.add(start-100, []byte("GET / HTTP/1.1\r\n")))
		require.True(t, assembler.closed)
	})

	t.Run("Unanchored-No-Move-Down-After-Reorder-Limit", func(t *testing.T) {
		var assembler darwinPrefixAssembler
		start := uint32(1_000_000)
		require.True(t, assembler.add(start, []byte("hello")))
		// Past the reorder limit, short of the close limit
		end := start + (darwinReorderLimit+darwinCloseLimit)/2
		assembler.add(end-1, []byte{1})
		require.GreaterOrEqual(t, assembler.progressed, uint64(darwinReorderLimit))
		require.False(t, assembler.closed)
		require.False(t, assembler.add(start-100, []byte("GET / HTTP/1.1\r\n")))
		require.Equal(t, "hello", string(assembler.bytes()))
	})

	t.Run("Closes-After-Stream-Advances", func(t *testing.T) {
		var assembler darwinPrefixAssembler
		assembler.anchor(1000)
		// The first segment is lost, so the window has a gap at its start.
		require.True(t, assembler.add(1000+mss, segment(1)))
		seq := uint32(1000 + 2*mss)
		for ; seq-1000 < darwinCloseLimit-mss; seq += mss {
			assembler.add(seq, segment(2))
		}
		require.False(t, assembler.closed)
		require.False(t, assembler.add(seq, segment(2)))
		require.True(t, assembler.closed)
		require.True(t, assembler.truncated)
		require.Nil(t, assembler.buffer)
		// The stream wraps, and later bytes land in the gap: they are not its first segment.
		for step := 0; step < 4; step++ {
			seq += 1 << 30
			require.False(t, assembler.add(seq, segment(2)))
		}
		require.False(t, assembler.add(1000, []byte("GET / HTTP/1.1\r\n")))
		require.Nil(t, assembler.bytes())
	})

	t.Run("Buffer-Capacity-Bounded", func(t *testing.T) {
		for _, anchored := range []bool{true, false} {
			var assembler darwinPrefixAssembler
			if anchored {
				assembler.anchor(1000)
			}
			for index := 1; index < 8; index++ {
				assembler.add(1000+uint32(index*mss), segment(index))
				require.LessOrEqual(t, cap(assembler.buffer), darwinPrefixLimit)
			}
			assembler.add(1000, segment(0))
			require.Len(t, assembler.bytes(), darwinPrefixLimit)
			require.Equal(t, segment(1), assembler.bytes()[mss:2*mss])
			require.LessOrEqual(t, cap(assembler.buffer), darwinPrefixLimit)
		}
	})

	t.Run("Covered-Bytes-Not-Accepted", func(t *testing.T) {
		var assembler darwinPrefixAssembler
		require.True(t, assembler.add(100, []byte("hello world")))
		require.False(t, assembler.add(100, []byte("hello")))
		require.False(t, assembler.add(106, []byte("world")))
		require.True(t, assembler.add(106, []byte("world!")))
		require.Equal(t, "hello world!", string(assembler.bytes()))
	})

	t.Run("Range-Limit", func(t *testing.T) {
		var assembler darwinPrefixAssembler
		assembler.anchor(0)
		for index := 0; index < 2*darwinSegmentLimit; index++ {
			assembler.add(uint32(2*index+1), []byte{1})
		}
		require.Len(t, assembler.ranges, darwinSegmentLimit)
		require.True(t, assembler.truncated)
		// A range past the limit is dropped and not reported as added.
		require.False(t, assembler.add(uint32(4*darwinSegmentLimit+1), []byte{1}))
		// The lowest ranges are kept, and filling the gaps joins them.
		require.True(t, assembler.add(0, make([]byte, 2*darwinSegmentLimit)))
		require.Len(t, assembler.bytes(), 2*darwinSegmentLimit)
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

func TestClassifyDarwinTLSMalformedServerHello(t *testing.T) {
	for _, tt := range []struct {
		name       string
		extensions [][]byte
	}{
		{
			name:       "Key-Share-Too-Short",
			extensions: [][]byte{testDarwinSupportedVersionsExtension(), testDarwinExtension(tlsKeyShare, []byte{0x11})},
		},
		{
			name:       "Supported-Versions-Too-Long",
			extensions: [][]byte{testDarwinExtension(tlsSupportedVersion, []byte{0x03, 0x04, 0x03})},
		},
		{
			// An extension whose length runs past the end of the extensions, after supported_versions
			name:       "Extension-Past-End",
			extensions: [][]byte{testDarwinSupportedVersionsExtension(), {0x00, 0x17, 0x00, 0x10}},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			// A malformed hello publishes nothing, its cipher suite and the TLS 1.2 legacy version included.
			stack, tags := classifyDarwinPrefix(testDarwinServerHelloWithExtensions(tt.extensions...))
			require.Equal(t, protocols.TLS, stack.Encryption)
			require.True(t, tags.IsEmpty(), "tags: %+v", tags)
		})
	}
}

// TestClassifyDarwinTLSTruncatedServerHello checks that a ServerHello cut short publishes its cipher suite and the
// group it has read, and its version only once supported_versions is read: its TLS 1.2 legacy version is not the
// chosen version of a TLS 1.3 handshake.
func TestClassifyDarwinTLSTruncatedServerHello(t *testing.T) {
	for _, sessionLength := range []int{0, 32} {
		t.Run(fmt.Sprintf("Session-%d", sessionLength), func(t *testing.T) {
			keyShare := testDarwinKeyShareExtension(tls.X25519MLKEM768, 1120)
			hello := testDarwinServerHelloWithSession(sessionLength, keyShare, testDarwinSupportedVersionsExtension())
			// The record header, hello header, version, random, session_id, cipher suite, compression method and
			// extensions length
			keyShareOffset := 5 + 4 + 2 + 32 + 1 + sessionLength + 2 + 1 + 2
			supportedVersionsOffset := keyShareOffset + len(keyShare)
			cipher := uint16(tls.TLS_AES_128_GCM_SHA256)
			group := uint16(tls.X25519MLKEM768)

			for _, tt := range []struct {
				name   string
				length int
				want   tlstags.Tags
			}{
				{"Before-Cipher-Suite", keyShareOffset - 4, tlstags.Tags{}},
				{"Before-Key-Share", keyShareOffset, tlstags.Tags{CipherSuite: cipher}},
				{"Inside-Key-Share", keyShareOffset + 100, tlstags.Tags{CipherSuite: cipher, KeyExchangeGroup: group}},
				{"Before-Supported-Versions", supportedVersionsOffset, tlstags.Tags{CipherSuite: cipher, KeyExchangeGroup: group}},
				{"Inside-Supported-Versions", supportedVersionsOffset + 5, tlstags.Tags{CipherSuite: cipher, KeyExchangeGroup: group}},
				{"Complete", len(hello), tlstags.Tags{ChosenVersion: tls.VersionTLS13, CipherSuite: cipher, KeyExchangeGroup: group}},
			} {
				t.Run(tt.name, func(t *testing.T) {
					stack, tags := classifyDarwinPrefix(hello[:tt.length])
					require.Equal(t, protocols.TLS, stack.Encryption)
					require.Equal(t, tt.want, tags)
				})
			}
		})
	}
}

// TestDarwinPacketAnalyzerMalformedServerHelloAcrossSegments sends a ServerHello whose malformed extension is in its
// second segment. The second parse publishes nothing, and what the first segment published stays.
func TestDarwinPacketAnalyzerMalformedServerHelloAcrossSegments(t *testing.T) {
	keyShare := testDarwinKeyShareExtension(tls.X25519, 32)
	// After supported_versions, an extension whose length runs past the end of the extensions
	hello := testDarwinServerHelloWithExtensions(keyShare, testDarwinSupportedVersionsExtension(), []byte{0x00, 0x17, 0x00, 0x10})
	_, tags := classifyDarwinPrefix(hello)
	require.True(t, tags.IsEmpty(), "tags: %+v", tags)
	split := 5 + 4 + 2 + 32 + 1 + 2 + 1 + 2 + len(keyShare)
	partial := tlstags.Tags{CipherSuite: tls.TLS_AES_128_GCM_SHA256, KeyExchangeGroup: uint16(tls.X25519)}

	analyzer := newDarwinPacketAnalyzer(10)
	analyzer.process(6, true, false, &layers.TCP{Seq: 99, SYN: true})
	analysis := analyzer.process(6, false, false, &layers.TCP{Seq: 1000, ACK: true, BaseLayer: layers.BaseLayer{Payload: hello[:split]}})
	require.Equal(t, partial, analysis.tlsTags)

	analysis = analyzer.process(6, false, false, &layers.TCP{Seq: 1000 + uint32(split), ACK: true, BaseLayer: layers.BaseLayer{Payload: hello[split:]}})
	require.Equal(t, protocols.TLS, analysis.protocolStack.Encryption)
	require.Equal(t, partial, analysis.tlsTags)
}

// TestDarwinPacketAnalyzerServerFlightLargerThanPrefix sends a TLS 1.2 server flight coalesced in one record larger
// than the reassembly limit: the ServerHello is parsed from the first segment, without the rest of the record.
func TestDarwinPacketAnalyzerServerFlightLargerThanPrefix(t *testing.T) {
	serverHello := testDarwinHandshakeMessage(tlsServerHello, testDarwinServerHelloBody(tls.VersionTLS12, tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,
		testDarwinExtension(0xff01, []byte{0}), // renegotiation_info
		testDarwinExtension(0x0017, nil),       // extended_master_secret
	))
	// A long certificate chain, then ServerKeyExchange and ServerHelloDone
	certificate := testDarwinHandshakeMessage(11, make([]byte, 3*darwinPrefixLimit/2))
	serverKeyExchange := testDarwinHandshakeMessage(12, make([]byte, 300))
	serverHelloDone := testDarwinHandshakeMessage(14, nil)
	flight := testDarwinHandshakeRecord(serverHello, certificate, serverKeyExchange, serverHelloDone)
	require.Greater(t, len(flight), darwinPrefixLimit)

	analyzer := newDarwinPacketAnalyzer(10)
	analyzer.process(4, true, false, &layers.TCP{Seq: 99, SYN: true})
	const mss = 1448
	var analysis darwinPacketAnalysis
	for offset := 0; offset < len(flight); offset += mss {
		segment := flight[offset:min(offset+mss, len(flight))]
		analysis = analyzer.process(4, false, false, &layers.TCP{Seq: 1000 + uint32(offset), ACK: true, BaseLayer: layers.BaseLayer{Payload: segment}})
		require.Equal(t, protocols.TLS, analysis.protocolStack.Encryption, "after the segment at %d", offset)
		require.Equal(t, tlstags.Tags{ChosenVersion: tls.VersionTLS12, CipherSuite: tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256}, analysis.tlsTags)
	}
	// The reassembly stays bounded.
	require.True(t, analysis.prefixTruncate)
	analyzer.mu.Lock()
	require.Len(t, analyzer.flows[4].incomingPrefix.bytes(), darwinPrefixLimit)
	analyzer.mu.Unlock()
}

// TestDarwinPacketAnalyzerSYNWithData sends a ClientHello in a SYN, as TCP Fast Open does. Its data starts after the
// SYN's sequence number, so the retransmission of the same bytes in the next segment adds nothing.
func TestDarwinPacketAnalyzerSYNWithData(t *testing.T) {
	hello := testDarwinClientHello()
	analyzer := newDarwinPacketAnalyzer(10)
	analysis := analyzer.process(8, true, false, &layers.TCP{Seq: 99, SYN: true, BaseLayer: layers.BaseLayer{Payload: hello}})
	require.Equal(t, protocols.TLS, analysis.protocolStack.Encryption)
	require.Equal(t, tlstags.OfferedTLSVersion12|tlstags.OfferedTLSVersion13, analysis.tlsTags.OfferedVersions)

	analyzer.mu.Lock()
	classified := analyzer.flows[8].classifyCount
	analyzer.mu.Unlock()
	analyzer.process(8, true, false, &layers.TCP{Seq: 100, ACK: true, BaseLayer: layers.BaseLayer{Payload: hello}})
	analyzer.mu.Lock()
	require.Equal(t, classified, analyzer.flows[8].classifyCount)
	analyzer.mu.Unlock()
}

// TestDarwinPacketAnalyzerRangeLimitStopsClassify checks that segments dropped at the range limit don't classify the
// flow again.
func TestDarwinPacketAnalyzerRangeLimitStopsClassify(t *testing.T) {
	analyzer := newDarwinPacketAnalyzer(10)
	analyzer.process(9, true, false, &layers.TCP{Seq: 99, SYN: true})
	send := func(offset int) {
		analyzer.process(9, true, false, &layers.TCP{Seq: 100 + uint32(offset), ACK: true, BaseLayer: layers.BaseLayer{Payload: []byte{1}}})
	}
	classifyCount := func() int {
		analyzer.mu.Lock()
		defer analyzer.mu.Unlock()
		return analyzer.flows[9].classifyCount
	}
	// Disjoint one-byte segments, none at the start of the stream
	for index := 0; index < darwinSegmentLimit; index++ {
		send(2*index + 1)
	}
	analyzer.mu.Lock()
	require.Len(t, analyzer.flows[9].outgoingPrefix.ranges, darwinSegmentLimit)
	analyzer.mu.Unlock()
	before := classifyCount()
	for index := darwinSegmentLimit; index < 4*darwinSegmentLimit; index++ {
		send(2*index + 1)
	}
	require.Equal(t, before, classifyCount())
}

// TestDarwinPacketAnalyzerClassifyBoundedForSmallSegments sends 8 KB per direction in small segments, as interactive
// protocols do, and checks how often each prefix is classified: a TLS hello a few times, and other data at most
// darwinSegmentLimit times, while the tags still come out right.
// TestDarwinPacketAnalyzerClassifyBoundedForWindowMoves sends ClientHellos at ever lower sequence numbers on a flow
// without a SYN. Each one moves the window down and starts its classification over, so only the lifetime limit of
// 2*darwinSegmentLimit runs per direction bounds them.
func TestDarwinPacketAnalyzerClassifyBoundedForWindowMoves(t *testing.T) {
	hello := testDarwinClientHello()
	analyzer := newDarwinPacketAnalyzer(10)
	const moves = 4 * darwinSegmentLimit
	var analysis darwinPacketAnalysis
	for index := 0; index < moves; index++ {
		seq := uint32(1_000_000 - index*len(hello))
		analysis = analyzer.process(13, true, false, &layers.TCP{Seq: seq, ACK: true, BaseLayer: layers.BaseLayer{Payload: hello}})
	}
	require.Equal(t, protocols.TLS, analysis.protocolStack.Encryption)
	analyzer.mu.Lock()
	defer analyzer.mu.Unlock()
	state := analyzer.flows[13]
	// Every move was taken, so the window starts at the last hello.
	require.Equal(t, uint32(1_000_000-(moves-1)*len(hello)), state.outgoingPrefix.start)
	require.Equal(t, 2*darwinSegmentLimit, state.classifyCount)
}

func TestDarwinPacketAnalyzerClassifyBoundedForSmallSegments(t *testing.T) {
	sendAll := func(analyzer *darwinPacketAnalyzer, cookie uint64, outgoing bool, data []byte, size int) darwinPacketAnalysis {
		var analysis darwinPacketAnalysis
		for offset := 0; offset < len(data); offset += size {
			analysis = analyzer.process(cookie, outgoing, false, &layers.TCP{
				Seq: 100 + uint32(offset), ACK: true, BaseLayer: layers.BaseLayer{Payload: data[offset:min(offset+size, len(data))]},
			})
		}
		return analysis
	}
	classifyCount := func(analyzer *darwinPacketAnalyzer, cookie uint64) int {
		analyzer.mu.Lock()
		defer analyzer.mu.Unlock()
		return analyzer.flows[cookie].classifyCount
	}

	for _, size := range []int{10, 40} {
		t.Run(fmt.Sprintf("Opaque-%d", size), func(t *testing.T) {
			analyzer := newDarwinPacketAnalyzer(10)
			analyzer.process(1, true, false, &layers.TCP{Seq: 99, SYN: true})
			data := append([]byte("SSH-2.0-OpenSSH_9.6\r\n"), make([]byte, darwinPrefixLimit)...)
			analysis := sendAll(analyzer, 1, true, data, size)
			require.Equal(t, protocols.Stack{}, analysis.protocolStack)
			require.LessOrEqual(t, classifyCount(analyzer, 1), darwinSegmentLimit)
		})

		t.Run(fmt.Sprintf("HTTP-%d", size), func(t *testing.T) {
			analyzer := newDarwinPacketAnalyzer(10)
			analyzer.process(2, true, false, &layers.TCP{Seq: 99, SYN: true})
			request := []byte("GET / HTTP/1.1\r\nHost: example.com\r\n" + strings.Repeat("X-Header: value\r\n", 500) + "\r\n")
			analysis := sendAll(analyzer, 2, true, request, size)
			require.Equal(t, protocols.HTTP, analysis.protocolStack.Application)
			require.LessOrEqual(t, classifyCount(analyzer, 2), 2)
		})

		t.Run(fmt.Sprintf("ClientHello-%d", size), func(t *testing.T) {
			analyzer := newDarwinPacketAnalyzer(10)
			analyzer.process(3, true, false, &layers.TCP{Seq: 99, SYN: true})
			hello := testDarwinClientHelloWithExtensions(
				testDarwinClientKeyShareExtension(testDarwinKeyShareEntry(tls.X25519MLKEM768, 1216), testDarwinKeyShareEntry(tls.X25519, 32)),
				testDarwinClientSupportedVersionsExtension(tls.VersionTLS13, tls.VersionTLS12),
			)
			analysis := sendAll(analyzer, 3, true, append(hello, make([]byte, darwinPrefixLimit)...), size)
			require.Equal(t, protocols.TLS, analysis.protocolStack.Encryption)
			require.Equal(t, tlstags.OfferedTLSVersion12|tlstags.OfferedTLSVersion13, analysis.tlsTags.OfferedVersions)
			require.LessOrEqual(t, classifyCount(analyzer, 3), 8)
		})

		t.Run(fmt.Sprintf("ServerHello-%d", size), func(t *testing.T) {
			analyzer := newDarwinPacketAnalyzer(10)
			analyzer.process(4, true, false, &layers.TCP{Seq: 99, SYN: true})
			hello := testDarwinServerHelloWithExtensions(testDarwinKeyShareExtension(tls.X25519MLKEM768, 1120), testDarwinSupportedVersionsExtension())
			analysis := sendAll(analyzer, 4, false, append(hello, make([]byte, darwinPrefixLimit)...), size)
			require.Equal(t, tlstags.Tags{ChosenVersion: tls.VersionTLS13, CipherSuite: tls.TLS_AES_128_GCM_SHA256, KeyExchangeGroup: uint16(tls.X25519MLKEM768)}, analysis.tlsTags)
			require.LessOrEqual(t, classifyCount(analyzer, 4), 8)
		})
	}
}

// TestDarwinPacketAnalyzerServerFlightFirstSegmentLast sends the segments of a server flight larger than the
// reassembly limit with the first one, which holds the ServerHello, last: it is still parsed, whether or not the
// SYN-ACK was seen.
func TestDarwinPacketAnalyzerServerFlightFirstSegmentLast(t *testing.T) {
	serverHello := testDarwinHandshakeMessage(tlsServerHello, testDarwinServerHelloBody(tls.VersionTLS12, tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,
		testDarwinExtension(0x0017, nil), // extended_master_secret
	))
	flight := testDarwinHandshakeRecord(serverHello, testDarwinHandshakeMessage(11, make([]byte, 3*darwinPrefixLimit/2)))
	require.Greater(t, len(flight), darwinPrefixLimit+1448)
	const mss = 1448
	var offsets []int
	for offset := mss; offset < len(flight); offset += mss {
		offsets = append(offsets, offset)
	}
	offsets = append(offsets, 0)

	for _, synAck := range []bool{true, false} {
		t.Run(fmt.Sprintf("SYN-ACK-%t", synAck), func(t *testing.T) {
			analyzer := newDarwinPacketAnalyzer(10)
			analyzer.process(7, true, false, &layers.TCP{Seq: 99, SYN: true})
			if synAck {
				analyzer.process(7, false, false, &layers.TCP{Seq: 999, SYN: true, ACK: true})
			}
			var analysis darwinPacketAnalysis
			for _, offset := range offsets {
				segment := flight[offset:min(offset+mss, len(flight))]
				analysis = analyzer.process(7, false, false, &layers.TCP{Seq: 1000 + uint32(offset), ACK: true, BaseLayer: layers.BaseLayer{Payload: segment}})
				if offset != 0 {
					require.Equal(t, protocols.Unknown, analysis.protocolStack.Encryption)
				}
			}
			require.Equal(t, protocols.TLS, analysis.protocolStack.Encryption)
			require.Equal(t, tlstags.Tags{ChosenVersion: tls.VersionTLS12, CipherSuite: tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256}, analysis.tlsTags)
			require.True(t, analysis.prefixTruncate)
			analyzer.mu.Lock()
			require.Len(t, analyzer.flows[7].incomingPrefix.bytes(), darwinPrefixLimit)
			analyzer.mu.Unlock()
		})
	}
}

// TestDarwinPacketAnalyzerServerFlightPastWindowFirst sends the segments of a server flight more than a window past
// the start of the stream first, then those from the start. With the SYN-ACK seen, the window starts after it and
// the ServerHello is parsed. Without it, the first segment seen starts the window, and the start of the stream is too
// far below it to move it there.
func TestDarwinPacketAnalyzerServerFlightPastWindowFirst(t *testing.T) {
	serverHello := testDarwinHandshakeMessage(tlsServerHello, testDarwinServerHelloBody(tls.VersionTLS12, tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,
		testDarwinExtension(0x0017, nil), // extended_master_secret
	))
	flight := testDarwinHandshakeRecord(serverHello, testDarwinHandshakeMessage(11, make([]byte, 3*darwinPrefixLimit/2)))
	const mss = 1448
	require.Greater(t, 6*mss, darwinPrefixLimit)
	require.Greater(t, len(flight), 7*mss)
	var offsets []int
	for offset := 6 * mss; offset < len(flight); offset += mss {
		offsets = append(offsets, offset)
	}
	for offset := 0; offset < 6*mss; offset += mss {
		offsets = append(offsets, offset)
	}

	for _, synAck := range []bool{true, false} {
		t.Run(fmt.Sprintf("SYN-ACK-%t", synAck), func(t *testing.T) {
			analyzer := newDarwinPacketAnalyzer(10)
			analyzer.process(10, true, false, &layers.TCP{Seq: 99, SYN: true})
			if synAck {
				analyzer.process(10, false, false, &layers.TCP{Seq: 999, SYN: true, ACK: true})
			}
			var analysis darwinPacketAnalysis
			for _, offset := range offsets {
				segment := flight[offset:min(offset+mss, len(flight))]
				analysis = analyzer.process(10, false, false, &layers.TCP{Seq: 1000 + uint32(offset), ACK: true, BaseLayer: layers.BaseLayer{Payload: segment}})
			}
			require.True(t, analysis.prefixTruncate)
			if !synAck {
				require.Equal(t, protocols.Stack{}, analysis.protocolStack)
				require.True(t, analysis.tlsTags.IsEmpty(), "tags: %+v", analysis.tlsTags)
				return
			}
			require.Equal(t, protocols.TLS, analysis.protocolStack.Encryption)
			require.Equal(t, tlstags.Tags{ChosenVersion: tls.VersionTLS12, CipherSuite: tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256}, analysis.tlsTags)
		})
	}
}

// TestDarwinPacketAnalyzerClientHelloStalledAfterSupportedVersions sends the first three segments of a post-quantum
// ClientHello, the third holding supported_versions, and never the rest. The prefix hasn't doubled since the last
// parse, but it reaches the bytes that parse stopped short of, so the offered versions are published.
func TestDarwinPacketAnalyzerClientHelloStalledAfterSupportedVersions(t *testing.T) {
	const mss = 1448
	supportedVersions := testDarwinClientSupportedVersionsExtension(tls.VersionTLS13, tls.VersionTLS12)
	hello := testDarwinClientHelloWithExtensions(
		testDarwinExtension(0x0000, make([]byte, 20)), // server_name
		testDarwinClientKeyShareExtension(
			testDarwinKeyShareEntry(tls.X25519MLKEM768, 1216),
			testDarwinKeyShareEntry(0x11ED, 1665), // SecP384r1MLKEM1024
			testDarwinKeyShareEntry(tls.X25519, 32),
		),
		supportedVersions,
		testDarwinExtension(21, make([]byte, 3300)), // padding
	)
	supportedVersionsEnd := strings.Index(string(hello), string(supportedVersions)) + len(supportedVersions)
	require.Greater(t, supportedVersionsEnd, 2*mss)
	require.LessOrEqual(t, supportedVersionsEnd, 3*mss)
	require.Greater(t, len(hello), 4*mss)

	analyzer := newDarwinPacketAnalyzer(10)
	analyzer.process(11, true, false, &layers.TCP{Seq: 99, SYN: true})
	var analysis darwinPacketAnalysis
	for index := 0; index < 3; index++ {
		segment := hello[index*mss : (index+1)*mss]
		analysis = analyzer.process(11, true, false, &layers.TCP{Seq: 100 + uint32(index*mss), ACK: true, BaseLayer: layers.BaseLayer{Payload: segment}})
	}
	require.Equal(t, protocols.TLS, analysis.protocolStack.Encryption)
	require.Equal(t, tlstags.OfferedTLSVersion12|tlstags.OfferedTLSVersion13, analysis.tlsTags.OfferedVersions)
}

// TestDarwinPacketAnalyzerInitialSequenceNumbers sends a ClientHello and then more data after a SYN, with initial
// sequence numbers across the sequence space: the hello is classified, and the window closes only once the stream
// has advanced darwinCloseLimit from its start.
func TestDarwinPacketAnalyzerInitialSequenceNumbers(t *testing.T) {
	const mss = 1448
	hello := testDarwinClientHello()
	for _, isn := range []uint32{0x12345678, 0x90000000, 0xFFFFF000} {
		t.Run(fmt.Sprintf("ISN-%#x", isn), func(t *testing.T) {
			analyzer := newDarwinPacketAnalyzer(10)
			analyzer.process(12, true, false, &layers.TCP{Seq: isn, SYN: true})
			send := func(offset int, payload []byte) darwinPacketAnalysis {
				return analyzer.process(12, true, false, &layers.TCP{Seq: isn + 1 + uint32(offset), ACK: true, BaseLayer: layers.BaseLayer{Payload: payload}})
			}
			closed := func() bool {
				analyzer.mu.Lock()
				defer analyzer.mu.Unlock()
				return analyzer.flows[12].outgoingPrefix.closed
			}

			analysis := send(0, hello)
			require.Equal(t, protocols.TLS, analysis.protocolStack.Encryption)
			require.Equal(t, tlstags.OfferedTLSVersion12|tlstags.OfferedTLSVersion13, analysis.tlsTags.OfferedVersions)
			require.False(t, analysis.prefixTruncate)
			require.False(t, closed())

			offset := len(hello)
			for ; offset+mss < darwinCloseLimit; offset += mss {
				send(offset, make([]byte, mss))
			}
			require.False(t, closed(), "after %d bytes", offset)
			analysis = send(offset, make([]byte, mss))
			require.True(t, closed(), "after %d bytes", offset+mss)
			require.Equal(t, tlstags.OfferedTLSVersion12|tlstags.OfferedTLSVersion13, analysis.tlsTags.OfferedVersions)
		})
	}
}

// TestClassifyDarwinTLSServerHelloWithoutExtensions checks that a TLS 1.2 ServerHello with no extensions publishes its
// legacy version as the chosen one, alone and followed by more handshake messages in its record.
func TestClassifyDarwinTLSServerHelloWithoutExtensions(t *testing.T) {
	body := testDarwinServerHelloBody(tls.VersionTLS12, tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256)
	body = body[:len(body)-2] // no extensions length
	serverHello := testDarwinHandshakeMessage(tlsServerHello, body)
	want := tlstags.Tags{ChosenVersion: tls.VersionTLS12, CipherSuite: tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256}

	for name, record := range map[string][]byte{
		"Alone":                testDarwinHandshakeRecord(serverHello),
		"Followed-By-Messages": testDarwinHandshakeRecord(serverHello, testDarwinHandshakeMessage(11, make([]byte, 64)), testDarwinHandshakeMessage(14, nil)),
	} {
		t.Run(name, func(t *testing.T) {
			stack, tags := classifyDarwinPrefix(record)
			require.Equal(t, protocols.TLS, stack.Encryption)
			require.Equal(t, want, tags)
		})
	}
}

// TestDarwinPacketAnalyzerPostQuantumClientHello reassembles a ClientHello with several post-quantum key shares,
// sent in three segments with the last one first, and supported_versions after the key shares.
func TestDarwinPacketAnalyzerPostQuantumClientHello(t *testing.T) {
	for _, sessionLength := range []int{0, 32} {
		t.Run(fmt.Sprintf("Session-%d", sessionLength), func(t *testing.T) {
			keyShares := testDarwinClientKeyShareExtension(
				testDarwinKeyShareEntry(tls.X25519MLKEM768, 1216),
				testDarwinKeyShareEntry(0x11ED, 1665), // SecP384r1MLKEM1024
				testDarwinKeyShareEntry(tls.X25519, 32),
			)
			hello := testDarwinClientHelloWithSession(sessionLength,
				testDarwinExtension(0x0000, make([]byte, 20)), // server_name
				keyShares,
				testDarwinClientSupportedVersionsExtension(tls.VersionTLS13, tls.VersionTLS12),
			)
			require.Greater(t, len(hello), 2*1448)
			segments := [][]byte{hello[:1448], hello[1448 : 2*1448], hello[2*1448:]}

			analyzer := newDarwinPacketAnalyzer(10)
			analyzer.process(5, true, false, &layers.TCP{Seq: 99, SYN: true})
			seq := func(index int) uint32 { return 100 + uint32(index*1448) }

			analysis := analyzer.process(5, true, false, &layers.TCP{Seq: seq(2), ACK: true, BaseLayer: layers.BaseLayer{Payload: segments[2]}})
			require.Equal(t, protocols.Unknown, analysis.protocolStack.Encryption)

			analysis = analyzer.process(5, true, false, &layers.TCP{Seq: seq(0), ACK: true, BaseLayer: layers.BaseLayer{Payload: segments[0]}})
			require.Equal(t, protocols.TLS, analysis.protocolStack.Encryption)
			// supported_versions is past the gap, and the TLS 1.2 legacy version is not an offer.
			require.True(t, analysis.tlsTags.IsEmpty(), "tags: %+v", analysis.tlsTags)

			analysis = analyzer.process(5, true, false, &layers.TCP{Seq: seq(1), ACK: true, BaseLayer: layers.BaseLayer{Payload: segments[1]}})
			require.Equal(t, tlstags.OfferedTLSVersion12|tlstags.OfferedTLSVersion13, analysis.tlsTags.OfferedVersions)
			require.False(t, analysis.prefixTruncate)
		})
	}
}

// TestClassifyDarwinTLSClientHelloLargerThanPrefix checks that a ClientHello longer than the reassembly limit still
// publishes its offered versions when supported_versions comes before the limit.
func TestClassifyDarwinTLSClientHelloLargerThanPrefix(t *testing.T) {
	hello := testDarwinClientHelloWithExtensions(
		testDarwinClientSupportedVersionsExtension(tls.VersionTLS13),
		testDarwinExtension(21, make([]byte, darwinPrefixLimit)), // padding
	)
	require.Greater(t, len(hello), darwinPrefixLimit)

	var assembler darwinPrefixAssembler
	for offset := 0; offset < len(hello); offset += 1448 {
		assembler.add(100+uint32(offset), hello[offset:min(offset+1448, len(hello))])
	}
	require.True(t, assembler.truncated)
	stack, tags := classifyDarwinPrefix(assembler.bytes())
	require.Equal(t, protocols.TLS, stack.Encryption)
	require.Equal(t, tlstags.OfferedTLSVersion13, tags.OfferedVersions)
}

func TestClassifyDarwinTLSClientHelloManyExtensions(t *testing.T) {
	// More extensions than the eBPF parser walks before supported_versions
	extensions := make([][]byte, 0, 41)
	for i := 0; i < 40; i++ {
		extensions = append(extensions, testDarwinExtension(uint16(0x1000+i), nil))
	}
	extensions = append(extensions, testDarwinClientSupportedVersionsExtension(tls.VersionTLS13))
	_, tags := classifyDarwinPrefix(testDarwinClientHelloWithExtensions(extensions...))
	require.Equal(t, tlstags.OfferedTLSVersion13, tags.OfferedVersions)
}

// TestClassifyDarwinTLSClientHelloWithoutSupportedVersions checks the common TLS 1.2 ClientHello, with extensions but no
// supported_versions: its legacy version is the offer once every extension header is read, and nothing before.
func TestClassifyDarwinTLSClientHelloWithoutSupportedVersions(t *testing.T) {
	hello := testDarwinClientHelloWithExtensions(
		testDarwinExtension(0x0000, make([]byte, 20)), // server_name
		testDarwinExtension(0x000b, []byte{1, 0}),     // ec_point_formats
		testDarwinExtension(0x000d, make([]byte, 10)), // signature_algorithms
	)
	stack, tags := classifyDarwinPrefix(hello)
	require.Equal(t, protocols.TLS, stack.Encryption)
	require.Equal(t, tlstags.Tags{OfferedVersions: tlstags.OfferedTLSVersion12}, tags)

	// Cut inside the last extension's data: every extension header is read, so supported_versions is known to be
	// absent.
	for _, cut := range []int{1, 10} {
		_, tags = classifyDarwinPrefix(hello[:len(hello)-cut])
		require.Equal(t, tlstags.Tags{OfferedVersions: tlstags.OfferedTLSVersion12}, tags, "cut %d", cut)
	}
	// Cut inside or before an extension header: supported_versions may be in what is missing.
	for _, cut := range []int{11, 14, 20} {
		stack, tags = classifyDarwinPrefix(hello[:len(hello)-cut])
		require.Equal(t, protocols.TLS, stack.Encryption)
		require.True(t, tags.IsEmpty(), "cut %d: %+v", cut, tags)
	}
}

// TestClassifyDarwinTLSClientHelloUnreadExtensions checks that the legacy version is not published as an offer when
// the extensions, which can hold supported_versions, can't be read.
// TestClassifyDarwinTLSClientHelloStopsAtSupportedVersions cuts a ClientHello inside an extension header after
// supported_versions: the walk stops at supported_versions, so the offered versions are published.
func TestClassifyDarwinTLSClientHelloStopsAtSupportedVersions(t *testing.T) {
	hello := testDarwinClientHelloWithExtensions(
		testDarwinClientSupportedVersionsExtension(tls.VersionTLS13, tls.VersionTLS12),
		testDarwinExtension(0x0000, make([]byte, 20)), // server_name
		testDarwinExtension(0x000a, make([]byte, 8)),  // supported_groups
	)
	// Two bytes into the supported_groups header
	stack, tags := classifyDarwinPrefix(hello[:len(hello)-8-2])
	require.Equal(t, protocols.TLS, stack.Encryption)
	require.Equal(t, tlstags.OfferedTLSVersion12|tlstags.OfferedTLSVersion13, tags.OfferedVersions)
}

// TestClassifyDarwinTLSMalformedClientHello checks the ClientHello malformations the eBPF parser rejects: they publish
// no offered version.
func TestClassifyDarwinTLSMalformedClientHello(t *testing.T) {
	oddCipherSuites := func() []byte {
		body := binary.BigEndian.AppendUint16(nil, tls.VersionTLS12)
		body = append(body, make([]byte, 32)...)
		body = append(body, 0)                   // empty session_id
		body = append(body, 0, 3, 0x13, 0x01, 0) // cipher_suites of odd length
		body = append(body, 1, 0)                // one null compression method
		extension := testDarwinClientSupportedVersionsExtension(tls.VersionTLS13)
		body = binary.BigEndian.AppendUint16(body, uint16(len(extension)))
		return testDarwinTLSRecord(tlsClientHello, append(body, extension...))
	}
	for _, tt := range []struct {
		name  string
		hello []byte
	}{
		{"Odd-Cipher-Suites-Length", oddCipherSuites()},
		{"Supported-Versions-List-Shorter-Than-Extension", testDarwinClientHelloWithExtensions(testDarwinExtension(tlsSupportedVersion, []byte{2, 0x03, 0x04, 0x03, 0x03}))},
		{"Supported-Versions-List-Past-Extension", testDarwinClientHelloWithExtensions(testDarwinExtension(tlsSupportedVersion, []byte{4, 0x03, 0x04}))},
		{"Supported-Versions-Odd-Length", testDarwinClientHelloWithExtensions(testDarwinExtension(tlsSupportedVersion, []byte{3, 0x03, 0x04, 0x03}))},
		{"Supported-Versions-Empty", testDarwinClientHelloWithExtensions(testDarwinExtension(tlsSupportedVersion, []byte{0}))},
	} {
		t.Run(tt.name, func(t *testing.T) {
			stack, tags := classifyDarwinPrefix(tt.hello)
			require.Equal(t, protocols.TLS, stack.Encryption)
			require.True(t, tags.IsEmpty(), "tags: %+v", tags)
		})
	}
}

func TestClassifyDarwinTLSClientHelloUnreadExtensions(t *testing.T) {
	t.Run("Malformed", func(t *testing.T) {
		stack, tags := classifyDarwinPrefix(testDarwinClientHelloWithExtensions([]byte{0x00, 0x17, 0x00, 0x10}))
		require.Equal(t, protocols.TLS, stack.Encryption)
		require.True(t, tags.IsEmpty(), "tags: %+v", tags)
	})
	t.Run("Truncated", func(t *testing.T) {
		hello := testDarwinClientHelloWithExtensions(
			testDarwinExtension(0x0000, make([]byte, 20)),
			testDarwinClientSupportedVersionsExtension(tls.VersionTLS13),
		)
		stack, tags := classifyDarwinPrefix(hello[:len(hello)-10])
		require.Equal(t, protocols.TLS, stack.Encryption)
		require.True(t, tags.IsEmpty(), "tags: %+v", tags)
	})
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

// TestClassifyDarwinTLSTruncatedClientHello checks that a ClientHello cut before the end of its supported_versions is
// TLS once its fixed fields up to the session_id length are in, but publishes no offered version.
func TestClassifyDarwinTLSTruncatedClientHello(t *testing.T) {
	// The record and hello headers, version, random and session_id length
	const fixedLength = 5 + 4 + 2 + 32 + 1
	for _, sessionLength := range []int{0, 32} {
		t.Run(fmt.Sprintf("Session-%d", sessionLength), func(t *testing.T) {
			hello := testDarwinClientHelloWithSession(sessionLength, testDarwinClientSupportedVersionsExtension(tls.VersionTLS13, tls.VersionTLS12))
			_, tags := classifyDarwinPrefix(hello)
			require.Equal(t, tlstags.OfferedTLSVersion12|tlstags.OfferedTLSVersion13, tags.OfferedVersions)
			for length := 0; length < len(hello); length++ {
				var stack protocols.Stack
				var tags tlstags.Tags
				require.NotPanics(t, func() {
					stack, tags = classifyDarwinPrefix(hello[:length])
				})
				if length < fixedLength {
					require.Equal(t, protocols.Unknown, stack.Encryption, "length %d", length)
				} else {
					require.Equal(t, protocols.TLS, stack.Encryption, "length %d", length)
				}
				require.True(t, tags.IsEmpty(), "length %d", length)
			}
		})
	}
}

// TestClassifyDarwinTLSRejectsInvalidHeaders checks that data starting with a handshake record type but with
// inconsistent record or hello headers is not TLS: the whole record isn't required, so these checks replace that bound.
func TestClassifyDarwinTLSRejectsInvalidHeaders(t *testing.T) {
	// The hello the Session-Length-33 case uses is still TLS with a 32-byte session_id.
	hello := testDarwinClientHelloWithSession(0, testDarwinExtension(0, make([]byte, 64)))
	hello[43] = 32
	stack, _ := classifyDarwinPrefix(hello)
	require.Equal(t, protocols.TLS, stack.Encryption)

	for _, tt := range []struct {
		name   string
		hello  func() []byte
		modify func([]byte)
	}{
		{"Record-Version-0x0000", testDarwinClientHello, func(b []byte) { binary.BigEndian.PutUint16(b[1:3], 0) }},
		{"Record-Version-0x0305", testDarwinServerHello, func(b []byte) { binary.BigEndian.PutUint16(b[1:3], 0x0305) }},
		{"Record-Length-0xFFFF", testDarwinClientHello, func(b []byte) { binary.BigEndian.PutUint16(b[3:5], 0xFFFF) }},
		{"Record-Length-Over-16384", testDarwinServerHello, func(b []byte) { binary.BigEndian.PutUint16(b[3:5], 1<<14+1) }},
		{"Hello-Version-0x0000", testDarwinClientHello, func(b []byte) { binary.BigEndian.PutUint16(b[9:11], 0) }},
		{"Hello-Version-0x7F1C", testDarwinServerHello, func(b []byte) { binary.BigEndian.PutUint16(b[9:11], 0x7F1C) }},
		// A hello split across records
		{"Record-Shorter-Than-Hello", testDarwinClientHello, func(b []byte) { binary.BigEndian.PutUint16(b[3:5], 4) }},
		{
			// Long enough to hold a 33-byte session_id, so only the 32-byte limit rejects it
			"Session-Length-33",
			func() []byte { return testDarwinClientHelloWithSession(0, testDarwinExtension(0, make([]byte, 64))) },
			func(b []byte) { b[43] = 33 },
		},
		{
			// A 32-byte session_id in a hello one byte shorter than the minimum that holds it
			"Hello-Shorter-Than-Session",
			func() []byte { return testDarwinClientHelloWithSession(32) },
			func(b []byte) { b[6], b[7], b[8] = 0, 0, tlsMinHelloLength+31 },
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			data := tt.hello()
			stack, _ := classifyDarwinPrefix(data)
			require.Equal(t, protocols.TLS, stack.Encryption)
			tt.modify(data)
			stack, tags := classifyDarwinPrefix(data)
			require.Equal(t, protocols.Unknown, stack.Encryption)
			require.True(t, tags.IsEmpty(), "tags: %+v", tags)
		})
	}
}

func testDarwinClientHello() []byte {
	return testDarwinClientHelloOffering(tls.VersionTLS13, tls.VersionTLS12)
}

// testDarwinClientHelloOffering builds a ClientHello with a TLS 1.2 legacy version and a supported_versions extension
// listing versions.
func testDarwinClientHelloOffering(versions ...uint16) []byte {
	return testDarwinClientHelloWithExtensions(testDarwinClientSupportedVersionsExtension(versions...))
}

// testDarwinClientHelloWithExtensions builds a ClientHello record with a TLS 1.2 legacy version, an empty session_id
// and the given encoded extensions, in order.
func testDarwinClientHelloWithExtensions(extensions ...[]byte) []byte {
	return testDarwinClientHelloWithSession(0, extensions...)
}

// testDarwinClientHelloWithSession is testDarwinClientHelloWithExtensions with a sessionLength-byte session_id.
func testDarwinClientHelloWithSession(sessionLength int, extensions ...[]byte) []byte {
	body := make([]byte, 0, 64)
	body = binary.BigEndian.AppendUint16(body, tls.VersionTLS12)
	body = append(body, make([]byte, 32)...)
	body = append(body, byte(sessionLength))
	body = append(body, make([]byte, sessionLength)...)
	body = binary.BigEndian.AppendUint16(body, 2)
	body = binary.BigEndian.AppendUint16(body, tls.TLS_AES_128_GCM_SHA256)
	body = append(body, 1, 0) // one null compression method
	var encoded []byte
	for _, extension := range extensions {
		encoded = append(encoded, extension...)
	}
	body = binary.BigEndian.AppendUint16(body, uint16(len(encoded)))
	body = append(body, encoded...)
	return testDarwinTLSRecord(tlsClientHello, body)
}

// testDarwinClientSupportedVersionsExtension builds a ClientHello supported_versions extension listing versions.
func testDarwinClientSupportedVersionsExtension(versions ...uint16) []byte {
	list := []byte{byte(2 * len(versions))}
	for _, version := range versions {
		list = binary.BigEndian.AppendUint16(list, version)
	}
	return testDarwinExtension(tlsSupportedVersion, list)
}

// testDarwinKeyShareEntry builds a KeyShareEntry for group with a keyLength-byte key.
func testDarwinKeyShareEntry(group tls.CurveID, keyLength int) []byte {
	entry := binary.BigEndian.AppendUint16(nil, uint16(group))
	entry = binary.BigEndian.AppendUint16(entry, uint16(keyLength))
	return append(entry, make([]byte, keyLength)...)
}

// testDarwinClientKeyShareExtension builds a ClientHello key_share listing entries.
func testDarwinClientKeyShareExtension(entries ...[]byte) []byte {
	var list []byte
	for _, entry := range entries {
		list = append(list, entry...)
	}
	return testDarwinExtension(tlsKeyShare, append(binary.BigEndian.AppendUint16(nil, uint16(len(list))), list...))
}

func testDarwinServerHello() []byte {
	return testDarwinServerHelloWithExtensions(testDarwinSupportedVersionsExtension())
}

// testDarwinServerHelloWithExtensions builds a TLS 1.3 ServerHello record with an empty session_id and the given
// encoded extensions, in order.
func testDarwinServerHelloWithExtensions(extensions ...[]byte) []byte {
	return testDarwinServerHelloWithSession(0, extensions...)
}

// testDarwinServerHelloWithSession is testDarwinServerHelloWithExtensions with a sessionLength-byte session_id.
func testDarwinServerHelloWithSession(sessionLength int, extensions ...[]byte) []byte {
	return testDarwinTLSRecord(tlsServerHello, testDarwinServerHelloBodyWithSession(sessionLength, tls.VersionTLS12, tls.TLS_AES_128_GCM_SHA256, extensions...))
}

// testDarwinServerHelloBody builds the body of a ServerHello with an empty session_id and the given legacy version,
// cipher suite and encoded extensions, in order.
func testDarwinServerHelloBody(version, cipherSuite uint16, extensions ...[]byte) []byte {
	return testDarwinServerHelloBodyWithSession(0, version, cipherSuite, extensions...)
}

func testDarwinServerHelloBodyWithSession(sessionLength int, version, cipherSuite uint16, extensions ...[]byte) []byte {
	body := make([]byte, 0, 64)
	body = binary.BigEndian.AppendUint16(body, version)
	body = append(body, make([]byte, 32)...)
	body = append(body, byte(sessionLength))
	body = append(body, make([]byte, sessionLength)...)
	body = binary.BigEndian.AppendUint16(body, cipherSuite)
	body = append(body, 0) // null compression method
	var encoded []byte
	for _, extension := range extensions {
		encoded = append(encoded, extension...)
	}
	body = binary.BigEndian.AppendUint16(body, uint16(len(encoded)))
	return append(body, encoded...)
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
	return testDarwinExtension(tlsKeyShare, testDarwinKeyShareEntry(group, keyLength))
}

func testDarwinHandshakeMessage(handshakeType byte, body []byte) []byte {
	message := []byte{handshakeType, byte(len(body) >> 16), byte(len(body) >> 8), byte(len(body))}
	return append(message, body...)
}

// testDarwinHandshakeRecord builds one handshake record holding messages.
func testDarwinHandshakeRecord(messages ...[]byte) []byte {
	var handshake []byte
	for _, message := range messages {
		handshake = append(handshake, message...)
	}
	record := []byte{tlsHandshakeRecord, 0x03, 0x03}
	record = binary.BigEndian.AppendUint16(record, uint16(len(handshake)))
	return append(record, handshake...)
}

func testDarwinTLSRecord(handshakeType byte, body []byte) []byte {
	return testDarwinHandshakeRecord(testDarwinHandshakeMessage(handshakeType, body))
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
	send := func(analyzer *darwinPacketAnalyzer, outgoing bool, seq uint32, payload []byte) darwinPacketAnalysis {
		return analyzer.process(1, outgoing, false, &layers.TCP{Seq: seq, ACK: true, BaseLayer: layers.BaseLayer{Payload: payload}})
	}

	rejected := newDarwinPacketAnalyzer(10)
	send(rejected, true, 100, testDarwinClientHello())
	analysis := send(rejected, false, 500, alert)
	require.Equal(t, protocols.TLS, analysis.protocolStack.Encryption)
	require.Equal(t, uint8(70), analysis.tlsTags.AlertDescription)

	// The alert classified before the ClientHello still counts once the flow is TLS.
	reordered := newDarwinPacketAnalyzer(10)
	analysis = send(reordered, false, 500, alert)
	require.Zero(t, analysis.tlsTags.AlertDescription)
	analysis = send(reordered, true, 100, testDarwinClientHello())
	require.Equal(t, uint8(70), analysis.tlsTags.AlertDescription)

	plain := newDarwinPacketAnalyzer(10)
	analysis = send(plain, false, 500, alert)
	require.Zero(t, analysis.tlsTags.AlertDescription)
	analysis = send(plain, true, 100, []byte("GET / HTTP/1.1\r\n\r\n"))
	require.Zero(t, analysis.tlsTags.AlertDescription)
}

// BenchmarkDarwinPacketAnalyzerSmallSegments measures a flow carrying 8 KB of opaque data each way in small segments,
// the worst case for classification: classifications/op is per flow.
func BenchmarkDarwinPacketAnalyzerSmallSegments(b *testing.B) {
	data := append([]byte("SSH-2.0-OpenSSH_9.6\r\n"), make([]byte, darwinPrefixLimit)...)
	for _, size := range []int{10, 40} {
		b.Run(fmt.Sprintf("Segment-%d", size), func(b *testing.B) {
			b.ReportAllocs()
			var classifications int
			for i := 0; i < b.N; i++ {
				analyzer := newDarwinPacketAnalyzer(1)
				analyzer.process(1, true, false, &layers.TCP{Seq: 99, SYN: true})
				analyzer.process(1, false, false, &layers.TCP{Seq: 999, SYN: true, ACK: true})
				for offset := 0; offset < len(data); offset += size {
					payload := data[offset:min(offset+size, len(data))]
					analyzer.process(1, true, false, &layers.TCP{Seq: 100 + uint32(offset), ACK: true, BaseLayer: layers.BaseLayer{Payload: payload}})
					analyzer.process(1, false, false, &layers.TCP{Seq: 1000 + uint32(offset), ACK: true, BaseLayer: layers.BaseLayer{Payload: payload}})
				}
				classifications = analyzer.flows[1].classifyCount
			}
			b.ReportMetric(float64(classifications), "classifications/op")
		})
	}
}
