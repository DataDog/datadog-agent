// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && bpf

package tracer

import (
	"bytes"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cilium/ebpf"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	ddebpf "github.com/DataDog/datadog-agent/pkg/ebpf"
	netebpf "github.com/DataDog/datadog-agent/pkg/network/ebpf"
	"github.com/DataDog/datadog-agent/pkg/network/ebpf/probes"
	usmtestutil "github.com/DataDog/datadog-agent/pkg/network/protocols/http/testutil"
	ddtls "github.com/DataDog/datadog-agent/pkg/network/protocols/tls"
	"github.com/DataDog/datadog-agent/pkg/network/tracer/connection/kprobe"
	tracertestutil "github.com/DataDog/datadog-agent/pkg/network/tracer/testutil"
)

const (
	tlsHandshakeServerKeyExchange  = 12
	tlsHandshakeCertificateStatus  = 22
	tlsECCurveTypeExplicitPrime    = 1
	tlsECCurveTypeExplicitChar2    = 2
	tlsECCurveTypeNamedCurve       = 3
	tlsGroupArbitraryExplicitPrime = 0xFF01
	tlsGroupArbitraryExplicitChar2 = 0xFF02
	// Cipher suites without ECDHE or DHE ServerKeyExchange parameters to parse
	tlsRSAWithAES128GCMSHA256       = 0x009C
	tlsECDHEPSKWithAES128CBCSHA256  = 0xC037
	tlsDHERSAWithAES128GCMSHA256    = 0x009E
	tlsDHERSAWithAES128CBCSHA       = 0x0033
	tlsDHERSAWithAES256CBCSHA       = 0x0039
	tlsFlightMaxBytes               = 16384
	tlsFlightMaxSegments            = 16
	tlsFlightMaxStepsPerSegment     = 12
	tlsFlightMaxReentries           = 4
	skeWalkFirstPort                = 21000
	skeWalkServerAddressLastByte    = 1
	skeWalkClientAddressLastByte    = 2
	skeWalkInitialSequenceNumber    = 0xFFFFF000 // wraps during the flight
	skeWalkClientSegmentPayloadSize = 64
	// BPF_PROG_TEST_RUN takes at most a page minus the skb headroom and tailroom, about 3.7 KB, for a socket filter.
	skeWalkMaxFrameSize = 3000
)

var (
	skeParsedCounter          = tlsTelemetryCounter{"tls_ske_parsed", func(tm netebpf.Telemetry) uint64 { return tm.Tls_ske_parsed }}
	skeAbsentCounter          = tlsTelemetryCounter{"tls_ske_absent", func(tm netebpf.Telemetry) uint64 { return tm.Tls_ske_absent }}
	skeTruncatedCounter       = tlsTelemetryCounter{"tls_ske_truncated", func(tm netebpf.Telemetry) uint64 { return tm.Tls_ske_truncated }}
	skeLimitCounter           = tlsTelemetryCounter{"tls_ske_limit", func(tm netebpf.Telemetry) uint64 { return tm.Tls_ske_limit }}
	skeMalformedCounter       = tlsTelemetryCounter{"tls_ske_malformed", func(tm netebpf.Telemetry) uint64 { return tm.Tls_ske_malformed }}
	serverFlightContinuedCntr = tlsTelemetryCounter{"tls_server_flight_continued", func(tm netebpf.Telemetry) uint64 { return tm.Tls_server_flight_continued }}
)

// TestTLSServerKeyExchangeWalk runs TLS 1.2 server flights of every shape through the loaded protocol classifier,
// cut into TCP segments that it sends in a chosen order, and checks the ECDHE curve or DHE prime size it reads from
// the ServerKeyExchange, or how it gives up.
func (s *TracerSuite) TestTLSServerKeyExchangeWalk() {
	t := s.T()
	cfg := testConfig()
	if !kprobe.ClassificationSupported(cfg) {
		t.Skip("protocol classification not supported")
	}
	tr := setupTracer(t, cfg)
	if !cfg.ProtocolClassificationEnabled {
		t.Skip("protocol classification is disabled for this tracer")
	}
	prog, err := tr.classifierEntryProgram()
	require.NoError(t, err)
	if _, err := prog.Run(&ebpf.RunOptions{Data: make([]byte, 64)}); errors.Is(err, ebpf.ErrNotSupported) {
		t.Skipf("kernel can't test-run socket filters: %s", err)
	}

	tests := skeWalkTests()
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			serverPort := uint16(skeWalkFirstPort + 2*i)
			clientPort := serverPort + 1
			t.Cleanup(func() { deleteSKEWalkState(t, tr, serverPort, clientPort) })

			before := readTracerTelemetry(t, tr)
			clientSeq := uint32(1)
			for j, seg := range tt.segments {
				if slices.Contains(tt.clientBefore, j) {
					frame := ipv4TCPFrame(skeWalkClientAddressLastByte, skeWalkServerAddressLastByte, clientPort, serverPort, clientSeq, make([]byte, skeWalkClientSegmentPayloadSize))
					clientSeq += skeWalkClientSegmentPayloadSize
					runClassifier(t, prog, frame)
				}
				if records, ok := tt.clientRecords[j]; ok {
					runClassifier(t, prog, ipv4TCPFrame(skeWalkClientAddressLastByte, skeWalkServerAddressLastByte, clientPort, serverPort, clientSeq, records))
					clientSeq += uint32(len(records))
				}
				seq := uint32(skeWalkInitialSequenceNumber + seg[0])
				runClassifier(t, prog, ipv4TCPFrame(skeWalkServerAddressLastByte, skeWalkClientAddressLastByte, serverPort, clientPort, seq, tt.flight[seg[0]:seg[1]]))
			}
			after := readTracerTelemetry(t, tr)

			wrapper, found := skeWalkTags(t, tr, serverPort, clientPort)
			require.True(t, found, "no TLS tags for the connection")
			tags := wrapper.Info
			if tt.notWalked {
				assert.Zero(t, wrapper.Flags&netebpf.TLSTagsServerFlightWalked, "server flight walk started")
			}
			assert.Equal(t, tt.group, tags.Key_exchange_group, "key_exchange_group")
			assert.Equal(t, tt.primeSize, tags.Dhe_prime_size, "dhe_prime_size")
			if tt.alert != 0 {
				assert.Equal(t, tt.alert, tags.Alert_description, "alert_description")
			}
			pending, found := skeWalkPending(t, tr, serverPort, clientPort)
			assert.Equal(t, tt.pending, found, "walk pending")
			if found {
				// The map cleaner drops entries by their start time.
				now, err := ddebpf.NowNanoseconds()
				require.NoError(t, err)
				assert.NotZero(t, pending.Started, "pending walk start time")
				assert.LessOrEqual(t, now-int64(pending.Started), time.Minute.Nanoseconds(), "pending walk start time is old")
				assert.GreaterOrEqual(t, now, int64(pending.Started), "pending walk start time is in the future")
			}
			// The counters are host-wide and the classifier sees live traffic too, so only the expected outcome is
			// checked, and as a lower bound.
			if tt.outcome != nil {
				assert.GreaterOrEqual(t, tt.outcome.get(after), tt.outcome.get(before)+max(tt.walks, 1), "telemetry counter %s", tt.outcome.name)
			}
			if tt.continued {
				assert.Greater(t, serverFlightContinuedCntr.get(after), serverFlightContinuedCntr.get(before), "telemetry counter %s did not grow", serverFlightContinuedCntr.name)
			}
		})
	}
}

// TestTLSServerKeyExchangeWalkDisabled checks that the tracer loads without the server flight walk program when
// network_config.enable_tls_server_key_exchange is off, and that a server flight then starts no walk.
func (s *TracerSuite) TestTLSServerKeyExchangeWalkDisabled() {
	t := s.T()
	cfg := testConfig()
	if !kprobe.ClassificationSupported(cfg) {
		t.Skip("protocol classification not supported")
	}
	cfg.EnableTLSServerKeyExchange = false
	tr := setupTracer(t, cfg)
	if !cfg.ProtocolClassificationEnabled {
		t.Skip("protocol classification is disabled for this tracer")
	}
	prog, err := tr.classifierEntryProgram()
	require.NoError(t, err)
	if _, err := prog.Run(&ebpf.RunOptions{Data: make([]byte, 64)}); errors.Is(err, ebpf.ErrNotSupported) {
		t.Skipf("kernel can't test-run socket filters: %s", err)
	}

	hello := tls12ServerHello(uint16(tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256))
	flight := recordPerMessage(hello, certificateMessage(2000), ecdheServerKeyExchange(tlsECCurveTypeNamedCurve, uint16(tls.CurveP256)), handshakeMessage(tlsHandshakeServerHelloDone, nil))
	// Past the ports of TestTLSServerKeyExchangeWalk
	serverPort := uint16(skeWalkFirstPort + 2*len(skeWalkTests()))
	clientPort := serverPort + 1
	t.Cleanup(func() { deleteSKEWalkState(t, tr, serverPort, clientPort) })
	// Cut in the Certificate, so a walk started by mistake would still be pending
	cut := len(recordPerMessage(hello)) + 1000
	for _, seg := range cuts(flight, cut) {
		runClassifier(t, prog, ipv4TCPFrame(skeWalkServerAddressLastByte, skeWalkClientAddressLastByte, serverPort, clientPort, uint32(skeWalkInitialSequenceNumber+seg[0]), flight[seg[0]:seg[1]]))
	}

	wrapper, found := skeWalkTags(t, tr, serverPort, clientPort)
	require.True(t, found, "no TLS tags for the connection")
	assert.Equal(t, uint16(tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256), wrapper.Info.Cipher_suite, "the ServerHello is still parsed")
	assert.Zero(t, wrapper.Flags&netebpf.TLSTagsServerFlightWalked, "server flight walk started")
	assert.Zero(t, wrapper.Info.Key_exchange_group, "key_exchange_group")
	_, pending := skeWalkPending(t, tr, serverPort, clientPort)
	assert.False(t, pending, "walk pending")
}

// TestTLSServerFlightContinuationDeletedOnClose checks that closing a real connection whose server flight walk waits
// for its next segment deletes the walk's continuation entry, which tcp_close deletes only when the protocol stack
// has a continuation.
func (s *TracerSuite) TestTLSServerFlightContinuationDeletedOnClose() {
	t := s.T()
	cfg := testConfig()
	if !kprobe.ClassificationSupported(cfg) {
		t.Skip("protocol classification not supported")
	}
	tr := setupTracer(t, cfg)
	if !cfg.ProtocolClassificationEnabled {
		t.Skip("protocol classification is disabled for this tracer")
	}

	hello := tls12ServerHello(uint16(tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256))
	flight := recordPerMessage(hello, certificateMessage(2000), ecdheServerKeyExchange(tlsECCurveTypeNamedCurve, uint16(tls.CurveP256)), handshakeMessage(tlsHandshakeServerHelloDone, nil))
	// The ServerHello and part of the Certificate, so the walk waits for the rest
	partial := flight[:len(recordPerMessage(hello))+1000]

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { ln.Close() })
	accepted := make(chan net.Conn, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			close(accepted)
			return
		}
		accepted <- c
	}()
	client, err := net.Dial("tcp", ln.Addr().String())
	require.NoError(t, err)
	t.Cleanup(func() { client.Close() })
	server, ok := <-accepted
	require.True(t, ok, "accept failed")
	t.Cleanup(func() { server.Close() })

	serverPort := uint16(server.LocalAddr().(*net.TCPAddr).Port)
	clientPort := uint16(client.LocalAddr().(*net.TCPAddr).Port)
	_, err = server.Write(partial)
	require.NoError(t, err)
	_, err = io.ReadFull(client, make([]byte, len(partial)))
	require.NoError(t, err)

	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		pending, found := skeWalkPending(t, tr, serverPort, clientPort)
		assert.True(ct, found, "no pending walk for the connection")
		// TLS_CONTINUATION_SERVER_FLIGHT
		assert.Equal(ct, uint8(1), pending.Kind, "pending continuation kind")
	}, 5*time.Second, 100*time.Millisecond)

	require.NoError(t, client.Close())
	require.NoError(t, server.Close())
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		_, found := skeWalkPending(t, tr, serverPort, clientPort)
		assert.False(ct, found, "the walk's continuation entry outlived the connection")
	}, 5*time.Second, 100*time.Millisecond)
}

// skeWalkTest is a server flight that TestTLSServerKeyExchangeWalk sends, and what the walk must make of it.
type skeWalkTest struct {
	name   string
	flight []byte
	// segments are the [start, end) ranges of the flight sent, in order
	segments [][2]int
	// clientBefore lists the segments before which the client sends one of its own
	clientBefore []int
	// clientRecords holds the records, such as a ClientHello, that the client sends before the segment of each index
	clientRecords map[int][]byte
	// alert is the alert description the connection must be tagged with, if not 0
	alert     uint8
	group     uint16
	primeSize uint8
	// outcome is the counter that grows when the walk ends, or nil if the flight isn't walked or is still pending
	outcome *tlsTelemetryCounter
	// walks is how many walks end with outcome, if more than one
	walks uint64
	// pending is set when the walk waits for a later segment
	pending   bool
	continued bool
	// notWalked is set when the connection must not start a walk at all
	notWalked bool
}

// skeWalkTests returns the server flights of TestTLSServerKeyExchangeWalk.
func skeWalkTests() []skeWalkTest {
	ecdheSuite := uint16(tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256)
	hello := tls12ServerHello(ecdheSuite)
	cert := certificateMessage(2000)
	p256 := ecdheServerKeyExchange(tlsECCurveTypeNamedCurve, uint16(tls.CurveP256))
	p384 := ecdheServerKeyExchange(tlsECCurveTypeNamedCurve, uint16(tls.CurveP384))
	x25519 := ecdheServerKeyExchange(tlsECCurveTypeNamedCurve, uint16(tls.X25519))
	done := handshakeMessage(tlsHandshakeServerHelloDone, nil)

	// A flight with one record per message, as Go's crypto/tls sends it, and where its ServerKeyExchange starts
	perMessage := recordPerMessage(hello, cert, p256, done)
	skeRecord := len(recordPerMessage(hello, cert))
	skeMessage := skeRecord + tlsRecordHeaderLen
	skeBody := skeMessage + tlsHandshakeHeaderLen
	whole := func(flight []byte) [][2]int { return [][2]int{{0, len(flight)}} }
	dheFlight := recordPerMessage(tls12ServerHello(tlsDHERSAWithAES128GCMSHA256), cert, dheServerKeyExchange(256), done)
	dheFlightLen := len(dheFlight)
	// Short records, cut so the first segment uses up more than one call's steps and the walk then goes on in the
	// next one
	shortRecords := fragmentedRecords(100, hello, certificateMessage(2400), p256, done)
	// A whole flight in one record, too large for one segment, and its cuts after the ServerHello and then every
	// 1000 bytes
	largeRecord := oneRecord(hello, certificateMessage(4000), p256, done)
	largeRecordCuts := []int{tlsRecordHeaderLen + len(hello)}
	for off := largeRecordCuts[0] + 1000; off < len(largeRecord); off += 1000 {
		largeRecordCuts = append(largeRecordCuts, off)
	}
	// Two cuts in the Certificate, so the ServerKeyExchange is in the third segment
	firstCut, secondCut := skeRecord/2, skeRecord-64

	parsed, absent, truncated, limit, malformed := &skeParsedCounter, &skeAbsentCounter, &skeTruncatedCounter, &skeLimitCounter, &skeMalformedCounter
	serverAlert := tlsRecordOf(tlsContentAlert, []byte{tlsAlertLevelFatal, tlsAlertHandshakeFailure})

	tests := []skeWalkTest{
		{
			// OpenSSL and Java servers put the whole flight in one record.
			name:     "ECDHE-P256-One-Record",
			flight:   oneRecord(hello, cert, p256, done),
			segments: whole(oneRecord(hello, cert, p256, done)),
			group:    uint16(tls.CurveP256),
			outcome:  parsed,
		},
		{
			name:     "ECDHE-X25519-Record-Per-Message",
			flight:   recordPerMessage(hello, cert, x25519, done),
			segments: whole(recordPerMessage(hello, cert, x25519, done)),
			group:    uint16(tls.X25519),
			outcome:  parsed,
		},
		{
			name:      "ECDHE-P384-Record-Per-Message-Over-Segments",
			flight:    recordPerMessage(hello, certificateMessage(6000), p384, done),
			segments:  chunks(recordPerMessage(hello, certificateMessage(6000), p384, done), 1000),
			group:     uint16(tls.CurveP384),
			outcome:   parsed,
			continued: true,
		},
		{
			name:     "OCSP-Staple-Before-ServerKeyExchange",
			flight:   recordPerMessage(hello, cert, certificateStatusMessage(500), p256, done),
			segments: whole(recordPerMessage(hello, cert, certificateStatusMessage(500), p256, done)),
			group:    uint16(tls.CurveP256),
			outcome:  parsed,
		},
		{
			// The Certificate message continues in a second record.
			name:     "Certificate-Over-Two-Records",
			flight:   fragmentedRecords(2000, hello, cert, p256, done),
			segments: whole(fragmentedRecords(2000, hello, cert, p256, done)),
			group:    uint16(tls.CurveP256),
			outcome:  parsed,
		},
		{
			name:      "ServerHello-Ends-Segment",
			flight:    perMessage,
			segments:  cuts(perMessage, len(recordPerMessage(hello))),
			group:     uint16(tls.CurveP256),
			outcome:   parsed,
			continued: true,
		},
		{
			name:     "DHE-1024",
			flight:   recordPerMessage(tls12ServerHello(tlsDHERSAWithAES128GCMSHA256), cert, dheServerKeyExchange(128), done),
			segments: whole(recordPerMessage(tls12ServerHello(tlsDHERSAWithAES128GCMSHA256), cert, dheServerKeyExchange(128), done)),
			// 64-bit units
			primeSize: 16,
			outcome:   parsed,
		},
		{
			name:      "DHE-2048",
			flight:    oneRecord(tls12ServerHello(tlsDHERSAWithAES128GCMSHA256), cert, dheServerKeyExchange(256), done),
			segments:  whole(oneRecord(tls12ServerHello(tlsDHERSAWithAES128GCMSHA256), cert, dheServerKeyExchange(256), done)),
			primeSize: 32,
			outcome:   parsed,
		},
		{
			// A prime encoded with a leading zero byte
			name:      "DHE-2048-Leading-Zero",
			flight:    oneRecord(tls12ServerHello(tlsDHERSAWithAES128GCMSHA256), cert, dheLeadingZeroServerKeyExchange(257), done),
			segments:  whole(oneRecord(tls12ServerHello(tlsDHERSAWithAES128GCMSHA256), cert, dheLeadingZeroServerKeyExchange(257), done)),
			primeSize: 32,
			outcome:   parsed,
		},
		{
			// 256 bytes with a leading zero byte is a 2040-bit prime, reported as 1984 bits, not 2048.
			name:      "DHE-2040-Leading-Zero-Rounds-Down",
			flight:    oneRecord(tls12ServerHello(tlsDHERSAWithAES128GCMSHA256), cert, dheLeadingZeroServerKeyExchange(256), done),
			segments:  whole(oneRecord(tls12ServerHello(tlsDHERSAWithAES128GCMSHA256), cert, dheLeadingZeroServerKeyExchange(256), done)),
			primeSize: 31,
			outcome:   parsed,
		},
		{
			// Sizes between 64-bit steps round down.
			name:      "DHE-2016-Rounds-Down",
			flight:    oneRecord(tls12ServerHello(tlsDHERSAWithAES128GCMSHA256), cert, dheServerKeyExchange(252), done),
			segments:  whole(oneRecord(tls12ServerHello(tlsDHERSAWithAES128GCMSHA256), cert, dheServerKeyExchange(252), done)),
			primeSize: 31,
			outcome:   parsed,
		},
		{
			name:      "DHE-1000-Rounds-Down",
			flight:    oneRecord(tls12ServerHello(tlsDHERSAWithAES128GCMSHA256), cert, dheServerKeyExchange(125), done),
			segments:  whole(oneRecord(tls12ServerHello(tlsDHERSAWithAES128GCMSHA256), cert, dheServerKeyExchange(125), done)),
			primeSize: 15,
			outcome:   parsed,
		},
		{
			// The size comes from the prime's length in bytes: a 1020-bit prime in 128 bytes is reported as 1024.
			name:      "DHE-Size-Is-Byte-Length",
			flight:    oneRecord(tls12ServerHello(tlsDHERSAWithAES128GCMSHA256), cert, dheServerKeyExchangeWithPrime(append([]byte{0x0f}, bytes.Repeat([]byte{0xff}, 127)...)), done),
			segments:  whole(oneRecord(tls12ServerHello(tlsDHERSAWithAES128GCMSHA256), cert, dheServerKeyExchangeWithPrime(append([]byte{0x0f}, bytes.Repeat([]byte{0xff}, 127)...)), done)),
			primeSize: 16,
			outcome:   parsed,
		},
		{
			name:     "DHE-Prime-Shorter-Than-64-Bits",
			flight:   recordPerMessage(tls12ServerHello(tlsDHERSAWithAES128GCMSHA256), cert, dheServerKeyExchange(7), done),
			segments: whole(recordPerMessage(tls12ServerHello(tlsDHERSAWithAES128GCMSHA256), cert, dheServerKeyExchange(7), done)),
			outcome:  malformed,
		},
		{
			name:     "ECDHE-Explicit-Prime-Curve",
			flight:   recordPerMessage(hello, cert, ecdheServerKeyExchange(tlsECCurveTypeExplicitPrime, 0), done),
			segments: whole(recordPerMessage(hello, cert, ecdheServerKeyExchange(tlsECCurveTypeExplicitPrime, 0), done)),
			group:    tlsGroupArbitraryExplicitPrime,
			outcome:  parsed,
		},
		{
			name:     "ECDHE-Explicit-Char2-Curve",
			flight:   recordPerMessage(hello, cert, ecdheServerKeyExchange(tlsECCurveTypeExplicitChar2, 0), done),
			segments: whole(recordPerMessage(hello, cert, ecdheServerKeyExchange(tlsECCurveTypeExplicitChar2, 0), done)),
			group:    tlsGroupArbitraryExplicitChar2,
			outcome:  parsed,
		},
		{
			name:     "DHE-Zero-Length-Prime",
			flight:   recordPerMessage(tls12ServerHello(tlsDHERSAWithAES128GCMSHA256), cert, dheServerKeyExchange(0), done),
			segments: whole(recordPerMessage(tls12ServerHello(tlsDHERSAWithAES128GCMSHA256), cert, dheServerKeyExchange(0), done)),
			outcome:  malformed,
		},
		{
			name:     "DHE-Prime-Longer-Than-Message",
			flight:   recordPerMessage(tls12ServerHello(tlsDHERSAWithAES128GCMSHA256), cert, dhePrimeOnly(256, 100), done),
			segments: whole(recordPerMessage(tls12ServerHello(tlsDHERSAWithAES128GCMSHA256), cert, dhePrimeOnly(256, 100), done)),
			outcome:  malformed,
		},
		{
			// 257 units is more than the byte holds, so the size is left unknown rather than truncated to 1.
			name:     "DHE-Prime-Too-Large-To-Report",
			flight:   recordPerMessage(tls12ServerHello(tlsDHERSAWithAES128GCMSHA256), certificateMessage(100), dhePrimeOnly(2056, 2056), done),
			segments: whole(recordPerMessage(tls12ServerHello(tlsDHERSAWithAES128GCMSHA256), certificateMessage(100), dhePrimeOnly(2056, 2056), done)),
			outcome:  parsed,
		},
		{
			// The largest size the byte holds
			name:      "DHE-Prime-Largest-Reported",
			flight:    recordPerMessage(tls12ServerHello(tlsDHERSAWithAES128GCMSHA256), certificateMessage(100), dhePrimeOnly(2040, 2040), done),
			segments:  whole(recordPerMessage(tls12ServerHello(tlsDHERSAWithAES128GCMSHA256), certificateMessage(100), dhePrimeOnly(2040, 2040), done)),
			primeSize: 255,
			outcome:   parsed,
		},
		{
			name:     "ECDHE-Unknown-Curve-Type",
			flight:   recordPerMessage(hello, cert, ecdheServerKeyExchange(0, 0), done),
			segments: whole(recordPerMessage(hello, cert, ecdheServerKeyExchange(0, 0), done)),
			outcome:  malformed,
		},
		{
			name:     "Record-Longer-Than-TLS-Allows",
			flight:   append(recordPerMessage(hello), tlsContentHandshake, 0x03, 0x03, 0x40, 0x01),
			segments: whole(append(recordPerMessage(hello), tlsContentHandshake, 0x03, 0x03, 0x40, 0x01)),
			outcome:  malformed,
		},
		{
			// A resumed session goes on with ChangeCipherSpec.
			name:     "Abbreviated-Handshake",
			flight:   append(recordPerMessage(hello), tlsRecordOf(tlsContentChangeCipherSpec, []byte{1})...),
			segments: whole(append(recordPerMessage(hello), tlsRecordOf(tlsContentChangeCipherSpec, []byte{1})...)),
			outcome:  absent,
		},
		{
			name:     "ServerHelloDone-Without-ServerKeyExchange",
			flight:   recordPerMessage(hello, cert, done),
			segments: whole(recordPerMessage(hello, cert, done)),
			outcome:  absent,
		},
		{
			// The data already walked is skipped.
			name:     "Retransmit",
			flight:   perMessage,
			segments: pick(cuts(perMessage, firstCut, secondCut), 0, 1, 1, 2),
			group:    uint16(tls.CurveP256),
			outcome:  parsed,
		},
		{
			// A retransmit that coalesces data already walked with new data
			name:     "Overlapping-Retransmit",
			flight:   perMessage,
			segments: [][2]int{{0, firstCut}, {firstCut, secondCut}, {firstCut, len(perMessage)}},
			group:    uint16(tls.CurveP256),
			outcome:  parsed,
		},
		{
			// A ServerHello seen again, such as on another interface, doesn't restart the walk.
			name:     "ServerHello-Seen-Twice",
			flight:   perMessage,
			segments: pick(cuts(perMessage, firstCut, secondCut), 0, 0, 1, 2),
			group:    uint16(tls.CurveP256),
			outcome:  parsed,
		},
		{
			name:         "Client-Segments-Ignored",
			flight:       perMessage,
			segments:     cuts(perMessage, firstCut, secondCut),
			clientBefore: []int{1, 2},
			group:        uint16(tls.CurveP256),
			outcome:      parsed,
		},
		{
			// The walk doesn't guess what a missing segment held.
			name:     "Out-Of-Order",
			flight:   perMessage,
			segments: pick(cuts(perMessage, firstCut, secondCut), 0, 2, 1),
			outcome:  truncated,
		},
		{
			name:     "Missing-Segment",
			flight:   perMessage,
			segments: pick(cuts(perMessage, firstCut, secondCut), 0, 2),
			outcome:  truncated,
		},
		{
			name:     "Waits-For-Next-Segment",
			flight:   perMessage,
			segments: pick(cuts(perMessage, firstCut), 0),
			pending:  true,
		},
		{
			name:     "Too-Many-Segments",
			flight:   recordPerMessage(hello, certificateMessage(4000), p256, done),
			segments: chunks(recordPerMessage(hello, certificateMessage(4000), p256, done), 200),
			outcome:  limit,
		},
		{
			name:     "Too-Many-Bytes",
			flight:   fragmentedRecords(1<<14, hello, certificateMessage(tlsFlightMaxBytes), p256, done),
			segments: chunks(fragmentedRecords(1<<14, hello, certificateMessage(tlsFlightMaxBytes), p256, done), 2000),
			outcome:  limit,
		},
		{
			// Short records take two steps each, more than one call has, so the walk goes on in the same segment.
			name:     "Short-Records-In-One-Segment",
			flight:   fragmentedRecords(100, hello, certificateMessage(tlsFlightMaxStepsPerSegment*100), p256, done),
			segments: whole(fragmentedRecords(100, hello, certificateMessage(tlsFlightMaxStepsPerSegment*100), p256, done)),
			group:    uint16(tls.CurveP256),
			outcome:  parsed,
		},
		{
			name:      "Short-Records-Continue-In-Next-Segment",
			flight:    shortRecords,
			segments:  cuts(shortRecords, 1300),
			group:     uint16(tls.CurveP256),
			outcome:   parsed,
			continued: true,
		},
		{
			// The calls on one segment are bounded too.
			name:     "Too-Many-Steps-In-A-Segment",
			flight:   fragmentedRecords(30, hello, certificateMessage(tlsFlightMaxStepsPerSegment*(tlsFlightMaxReentries+1)*30), p256, done),
			segments: whole(fragmentedRecords(30, hello, certificateMessage(tlsFlightMaxStepsPerSegment*(tlsFlightMaxReentries+1)*30), p256, done)),
			outcome:  limit,
		},
		{
			// A ServerHello seen again after the walk ended, such as on a bridge and its veth, doesn't walk again.
			name:     "ServerHello-Seen-Again-After-The-Walk",
			flight:   recordPerMessage(hello, cert, done),
			segments: [][2]int{{0, len(recordPerMessage(hello, cert, done))}, {0, len(recordPerMessage(hello, cert, done))}},
			outcome:  absent,
		},
		{
			// A retransmit of the ServerHello segment merged with what follows it goes on from where the walk is.
			name:      "ServerHello-Retransmit-Merged-With-The-Rest",
			flight:    perMessage,
			segments:  [][2]int{{0, firstCut}, {0, len(perMessage)}},
			group:     uint16(tls.CurveP256),
			outcome:   parsed,
			continued: true,
		},
		{
			// The pending walk of a connection that went away without closing doesn't stop the next connection's.
			name:          "Tuple-Reuse-With-A-Walk-Pending",
			flight:        slices.Concat(dheFlight, perMessage),
			segments:      [][2]int{{0, firstCut}, {dheFlightLen, dheFlightLen + len(perMessage)}},
			clientRecords: map[int][]byte{0: dheClientHello(0x3e, tls.VersionTLS12), 1: dheClientHello(0x3f, tls.VersionTLS12)},
			group:         uint16(tls.CurveP256),
			outcome:       parsed,
		},
		{
			// A new connection on the tuple, told by its ClientHello random, gets its own walk and none of the
			// previous connection's tags.
			name:          "Tuple-Reuse-DHE-Then-ECDHE",
			flight:        slices.Concat(recordPerMessage(tls12ServerHello(tlsDHERSAWithAES128GCMSHA256), cert, dheServerKeyExchange(256), done), perMessage),
			segments:      [][2]int{{0, dheFlightLen}, {dheFlightLen, dheFlightLen + len(perMessage)}},
			clientRecords: map[int][]byte{0: dheClientHello(0x3c, tls.VersionTLS12), 1: dheClientHello(0x3d, tls.VersionTLS12)},
			group:         uint16(tls.CurveP256),
			outcome:       parsed,
			walks:         2,
		},
		{
			// OpenSSL and Java servers send the flight in one record, which a real network cuts into segments.
			name:      "ECDHE-P256-One-Record-Over-Segments",
			flight:    largeRecord,
			segments:  chunks(largeRecord, 1000),
			group:     uint16(tls.CurveP256),
			outcome:   parsed,
			continued: true,
		},
		{
			// The first segment ends with the ServerHello, inside the record.
			name:      "ECDHE-P256-One-Record-ServerHello-Ends-Segment",
			flight:    largeRecord,
			segments:  cuts(largeRecord, largeRecordCuts...),
			group:     uint16(tls.CurveP256),
			outcome:   parsed,
			continued: true,
		},
		{
			// A ServerHello split in its extensions continues in the next segment, and doesn't start a walk (see
			// start_tls_server_flight_after_hello).
			name:      "ServerHello-Split-In-Extensions-Not-Walked",
			notWalked: true,
			flight:    perMessage,
			segments:  cuts(perMessage, tlsRecordHeaderLen+len(hello)-3, firstCut),
		},
		{
			// The client's plaintext alert while the walk waits for the next server segment is tagged, and the walk
			// goes on.
			name:          "Client-Alert-While-Walk-Pending",
			flight:        perMessage,
			segments:      cuts(perMessage, firstCut),
			clientRecords: map[int][]byte{1: tlsRecordOf(tlsContentAlert, []byte{tlsAlertLevelFatal, tlsAlertBadCertificate})},
			alert:         tlsAlertBadCertificate,
			group:         uint16(tls.CurveP256),
			outcome:       parsed,
			continued:     true,
		},
		{
			// Another handshake's ServerHello, with another cipher suite and no ClientHello seen in between, as on a
			// tuple that sees only the server's packets: its tags replace the DHE prime size, and its flight is walked.
			name:     "Another-Handshakes-ServerHello-Without-ClientHello",
			flight:   slices.Concat(dheFlight, perMessage),
			segments: [][2]int{{0, dheFlightLen}, {dheFlightLen, dheFlightLen + len(perMessage)}},
			group:    uint16(tls.CurveP256),
			outcome:  parsed,
			walks:    2,
		},
		{
			// A server alert that starts a segment while the walk waits for it ends the walk, and is tagged.
			name:     "Server-Alert-Ends-Flight",
			flight:   slices.Concat(recordPerMessage(hello, cert), serverAlert),
			segments: cuts(slices.Concat(recordPerMessage(hello, cert), serverAlert), len(recordPerMessage(hello, cert))),
			alert:    tlsAlertHandshakeFailure,
			outcome:  absent,
		},
		{
			// Cut in the Certificate, so a walk started by mistake would still be pending.
			name:      "RSA-Key-Exchange-Not-Walked",
			notWalked: true,
			flight:    recordPerMessage(tls12ServerHello(tlsRSAWithAES128GCMSHA256), cert, done),
			segments:  [][2]int{{0, firstCut}},
		},
		{
			// An ECDHE_PSK ServerKeyExchange starts with a PSK identity hint.
			name:      "ECDHE-PSK-Not-Walked",
			notWalked: true,
			flight:    recordPerMessage(tls12ServerHello(tlsECDHEPSKWithAES128CBCSHA256), p256, done),
			segments:  whole(recordPerMessage(tls12ServerHello(tlsECDHEPSKWithAES128CBCSHA256), p256, done)),
		},
		{
			// TLS 1.0 and 1.1 send the same ServerKeyExchange prefix as TLS 1.2, in records of their own version.
			name:      "TLS10-DHE-1024",
			flight:    legacyFlight(tls.VersionTLS10, tlsDHERSAWithAES128CBCSHA, cert, dheServerKeyExchange(128), done),
			segments:  whole(legacyFlight(tls.VersionTLS10, tlsDHERSAWithAES128CBCSHA, cert, dheServerKeyExchange(128), done)),
			primeSize: 16,
			outcome:   parsed,
		},
		{
			name:     "TLS10-ECDHE-P256",
			flight:   legacyFlight(tls.VersionTLS10, tls.TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA, cert, p256, done),
			segments: whole(legacyFlight(tls.VersionTLS10, tls.TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA, cert, p256, done)),
			group:    uint16(tls.CurveP256),
			outcome:  parsed,
		},
		{
			name:      "TLS11-DHE-2048",
			flight:    legacyFlight(tls.VersionTLS11, tlsDHERSAWithAES256CBCSHA, cert, dheServerKeyExchange(256), done),
			segments:  whole(legacyFlight(tls.VersionTLS11, tlsDHERSAWithAES256CBCSHA, cert, dheServerKeyExchange(256), done)),
			primeSize: 32,
			outcome:   parsed,
		},
		{
			name:     "TLS11-ECDHE-X25519",
			flight:   legacyFlight(tls.VersionTLS11, tls.TLS_ECDHE_ECDSA_WITH_AES_256_CBC_SHA, cert, x25519, done),
			segments: whole(legacyFlight(tls.VersionTLS11, tls.TLS_ECDHE_ECDSA_WITH_AES_256_CBC_SHA, cert, x25519, done)),
			group:    uint16(tls.X25519),
			outcome:  parsed,
		},
		{
			// SSL 3.0 is left out. Cut in the Certificate, so a walk started by mistake would still be pending.
			name:      "SSL30-Not-Walked",
			notWalked: true,
			flight:    legacyFlight(ddtls.VersionSSL30, tlsDHERSAWithAES128CBCSHA, cert, dheServerKeyExchange(128), done),
			segments:  [][2]int{{0, firstCut}},
		},
		{
			// TLS 1.3 has no ServerKeyExchange; the group comes from the ServerHello key_share.
			name:      "TLS13-Not-Walked",
			notWalked: true,
			flight:    append(serverHelloWithExtensions(false, tlsExtension(tlsExtSupportedVersions, []byte{0x03, 0x04}), serverKeyShare(tls.X25519, 32)), tlsRecordOf(tlsContentChangeCipherSpec, []byte{1})...),
			segments:  whole(append(serverHelloWithExtensions(false, tlsExtension(tlsExtSupportedVersions, []byte{0x03, 0x04}), serverKeyShare(tls.X25519, 32)), tlsRecordOf(tlsContentChangeCipherSpec, []byte{1})...)),
			group:     uint16(tls.X25519),
		},
	}

	// A walk left pending by an earlier connection on the tuple ends when the next one's ServerHello starts none, so
	// the server records that follow are parsed as the new connection's.
	for _, next := range []struct {
		name  string
		hello []byte
		group uint16
	}{
		{"RSA", recordPerMessage(tls12ServerHello(tlsRSAWithAES128GCMSHA256)), 0},
		{"TLS13", serverHelloWithExtensions(false, tlsExtension(tlsExtSupportedVersions, []byte{0x03, 0x04}), serverKeyShare(tls.X25519, 32)), uint16(tls.X25519)},
	} {
		// The new connection's segments come first in the flight, so their sequence numbers are behind the one the
		// stale walk waits for, which would otherwise keep it pending.
		start := len(next.hello) + len(serverAlert)
		flight := slices.Concat(next.hello, serverAlert, perMessage)
		tests = append(tests, skeWalkTest{
			name:          "Stale-Walk-Ended-By-" + next.name + "-ServerHello",
			flight:        flight,
			segments:      [][2]int{{start, start + firstCut}, {0, len(next.hello)}, {len(next.hello), start}},
			clientRecords: map[int][]byte{1: dheClientHello(0x3e, tls.VersionTLS12)},
			alert:         tlsAlertHandshakeFailure,
			group:         next.group,
			outcome:       truncated,
			notWalked:     true,
		})
	}

	// A segment boundary splits each header, and the start of the ServerKeyExchange, at each byte.
	for _, split := range []struct {
		name  string
		start int
		len   int
	}{
		{"Record-Header", skeRecord, tlsRecordHeaderLen},
		{"Handshake-Header", skeMessage, tlsHandshakeHeaderLen},
		{"ServerKeyExchange-Start", skeBody, 4},
	} {
		for n := 1; n < split.len; n++ {
			tests = append(tests, skeWalkTest{
				name:      fmt.Sprintf("%s-Split-After-%d-Bytes", split.name, n),
				flight:    perMessage,
				segments:  cuts(perMessage, split.start+n),
				group:     uint16(tls.CurveP256),
				outcome:   parsed,
				continued: true,
			})
		}
	}
	// A record boundary splits the handshake header and the start of the ServerKeyExchange at each byte.
	coalesced := slices.Concat(hello, cert, p256, done)
	coalescedSKE := len(hello) + len(cert)
	for n := 1; n < tlsHandshakeHeaderLen+4; n++ {
		flight := slices.Concat(tlsRecordOf(tlsContentHandshake, coalesced[:coalescedSKE+n]), tlsRecordOf(tlsContentHandshake, coalesced[coalescedSKE+n:]))
		tests = append(tests, skeWalkTest{
			name:     fmt.Sprintf("Record-Boundary-%d-Bytes-Into-ServerKeyExchange", n),
			flight:   flight,
			segments: whole(flight),
			group:    uint16(tls.CurveP256),
			outcome:  parsed,
		})
	}
	return tests
}

// TestSKEWalkTestFrames checks, without loading anything, that the segments of each walk test are in its flight and
// fit in a frame that BPF_PROG_TEST_RUN accepts.
func TestSKEWalkTestFrames(t *testing.T) {
	for _, tt := range skeWalkTests() {
		for _, seg := range tt.segments {
			require.True(t, 0 <= seg[0] && seg[0] <= seg[1] && seg[1] <= len(tt.flight), "%s: segment %v outside the %d-byte flight", tt.name, seg, len(tt.flight))
			frame := ipv4TCPFrame(skeWalkServerAddressLastByte, skeWalkClientAddressLastByte, skeWalkFirstPort, skeWalkFirstPort+1, 0, tt.flight[seg[0]:seg[1]])
			require.LessOrEqual(t, len(frame), skeWalkMaxFrameSize, "%s: segment %v", tt.name, seg)
		}
	}
}

// runClassifier runs the classifier on frame. BPF_PROG_TEST_RUN consumes an Ethernet header for socket filters,
// so the frame, with its own Ethernet header, goes after a blank one.
func runClassifier(t *testing.T, prog *ebpf.Program, frame []byte) {
	t.Helper()
	require.LessOrEqual(t, len(frame), skeWalkMaxFrameSize, "frame too large to test-run")
	_, err := prog.Run(&ebpf.RunOptions{Data: append(make([]byte, 14), frame...)})
	require.NoError(t, err)
}

// ipv4TCPFrame returns an Ethernet frame holding a TCP segment from 192.0.2.<src> to 192.0.2.<dst>.
func ipv4TCPFrame(src, dst byte, sport, dport uint16, seq uint32, payload []byte) []byte {
	const ipHeaderLen, tcpHeaderLen = 20, 20
	frame := make([]byte, 12) // MAC addresses
	frame = binary.BigEndian.AppendUint16(frame, 0x0800)

	frame = append(frame, 0x45, 0)
	frame = binary.BigEndian.AppendUint16(frame, uint16(ipHeaderLen+tcpHeaderLen+len(payload)))
	frame = append(frame, 0, 0, 0x40, 0, 64, 6, 0, 0) // id, don't fragment, ttl, TCP, checksum
	frame = append(frame, 192, 0, 2, src, 192, 0, 2, dst)

	frame = binary.BigEndian.AppendUint16(frame, sport)
	frame = binary.BigEndian.AppendUint16(frame, dport)
	frame = binary.BigEndian.AppendUint32(frame, seq)
	frame = binary.BigEndian.AppendUint32(frame, 1) // ack
	frame = append(frame, tcpHeaderLen/4<<4, 0x18)  // data offset, PSH|ACK
	frame = append(frame, 0xff, 0xff, 0, 0, 0, 0)   // window, checksum, urgent pointer
	return append(frame, payload...)
}

func matchesPorts(tuple netebpf.ConnTuple, a, b uint16) bool {
	return (tuple.Sport == a && tuple.Dport == b) || (tuple.Sport == b && tuple.Dport == a)
}

// skeWalkTags returns the TLS tags the classifier stored for the connection between the two ports.
func skeWalkTags(t *testing.T, tr *Tracer, a, b uint16) (netebpf.TLSTagsWrapper, bool) {
	m, err := tr.GetMap(probes.EnhancedTLSTagsMap)
	require.NoError(t, err)
	var key netebpf.ConnTuple
	var value netebpf.TLSTagsWrapper
	it := m.Iterate()
	for it.Next(&key, &value) {
		if matchesPorts(key, a, b) {
			return value, true
		}
	}
	require.NoError(t, it.Err())
	return netebpf.TLSTagsWrapper{}, false
}

// skeWalkPending returns the continuation entry of the connection between the two ports, if a walk is pending.
func skeWalkPending(t *testing.T, tr *Tracer, a, b uint16) (netebpf.TLSHandshakeContinuation, bool) {
	m, err := tr.GetMap(probes.TLSHandshakeContinuationMap)
	require.NoError(t, err)
	var key netebpf.ConnTuple
	var value netebpf.TLSHandshakeContinuation
	it := m.Iterate()
	for it.Next(&key, &value) {
		if matchesPorts(key, a, b) {
			return value, true
		}
	}
	require.NoError(t, it.Err())
	return netebpf.TLSHandshakeContinuation{}, false
}

// deleteSKEWalkState deletes what the classifier stored for the connection between the two ports, which never
// closes.
func deleteSKEWalkState(t *testing.T, tr *Tracer, a, b uint16) {
	for _, name := range []string{probes.EnhancedTLSTagsMap, probes.TLSHandshakeContinuationMap, probes.ConnectionProtocolMap} {
		m, err := tr.GetMap(name)
		require.NoError(t, err)
		var keys []netebpf.ConnTuple
		var key netebpf.ConnTuple
		value := make([]byte, m.ValueSize())
		it := m.Iterate()
		for it.Next(&key, value) {
			if matchesPorts(key, a, b) {
				keys = append(keys, key)
			}
		}
		require.NoError(t, it.Err())
		for _, k := range keys {
			_ = m.Delete(&k)
		}
	}
}

// cuts returns the ranges of flight between the given offsets.
func cuts(flight []byte, offsets ...int) [][2]int {
	var segments [][2]int
	start := 0
	for _, end := range append(offsets, len(flight)) {
		segments = append(segments, [2]int{start, end})
		start = end
	}
	return segments
}

// chunks returns the ranges of flight in pieces of size bytes.
func chunks(flight []byte, size int) [][2]int {
	var offsets []int
	for off := size; off < len(flight); off += size {
		offsets = append(offsets, off)
	}
	return cuts(flight, offsets...)
}

// pick returns the given segments in the given order.
func pick(segments [][2]int, order ...int) [][2]int {
	picked := make([][2]int, 0, len(order))
	for _, i := range order {
		picked = append(picked, segments[i])
	}
	return picked
}

func handshakeMessage(typ byte, body []byte) []byte {
	return append([]byte{typ, byte(len(body) >> 16), byte(len(body) >> 8), byte(len(body))}, body...)
}

func tlsRecordOf(contentType byte, payload []byte) []byte {
	record := []byte{contentType, 0x03, 0x03}
	record = binary.BigEndian.AppendUint16(record, uint16(len(payload)))
	return append(record, payload...)
}

// recordPerMessage frames each message in its own record, as Go's crypto/tls does.
func recordPerMessage(messages ...[]byte) []byte {
	var flight []byte
	for _, message := range messages {
		flight = append(flight, tlsRecordOf(tlsContentHandshake, message)...)
	}
	return flight
}

// oneRecord frames the messages in one record.
func oneRecord(messages ...[]byte) []byte {
	return tlsRecordOf(tlsContentHandshake, slices.Concat(messages...))
}

// fragmentedRecords frames the ServerHello in its own record, and the messages that follow in records of size bytes,
// which split messages anywhere.
func fragmentedRecords(size int, serverHello []byte, messages ...[]byte) []byte {
	flight := tlsRecordOf(tlsContentHandshake, serverHello)
	rest := slices.Concat(messages...)
	for len(rest) > 0 {
		n := min(size, len(rest))
		flight = append(flight, tlsRecordOf(tlsContentHandshake, rest[:n])...)
		rest = rest[n:]
	}
	return flight
}

// tls12ServerHello returns a TLS 1.2 ServerHello message with renegotiation_info and ec_point_formats.
func tls12ServerHello(cipherSuite uint16) []byte {
	extensions := slices.Concat(tlsExtension(0xff01, []byte{0}), tlsExtension(0x000b, []byte{1, 0}))
	var hello []byte
	hello = binary.BigEndian.AppendUint16(hello, tls.VersionTLS12)
	hello = append(hello, bytes.Repeat([]byte{0x5a}, 32)...) // random
	hello = append(hello, 0)                                 // session_id
	hello = binary.BigEndian.AppendUint16(hello, cipherSuite)
	hello = append(hello, 0) // compression_method
	hello = binary.BigEndian.AppendUint16(hello, uint16(len(extensions)))
	hello = append(hello, extensions...)
	return handshakeMessage(tlsHandshakeServerHello, hello)
}

// legacyServerHello returns a ServerHello message choosing version, without extensions, as TLS 1.0 and 1.1
// servers send it.
func legacyServerHello(version, cipherSuite uint16) []byte {
	var hello []byte
	hello = binary.BigEndian.AppendUint16(hello, version)
	hello = append(hello, bytes.Repeat([]byte{0x5a}, 32)...) // random
	hello = append(hello, 0)                                 // session_id
	hello = binary.BigEndian.AppendUint16(hello, cipherSuite)
	hello = append(hello, 0) // compression_method
	return handshakeMessage(tlsHandshakeServerHello, hello)
}

// legacyFlight returns a server flight for version, with one record per message, each with version as its record
// version: a ServerHello choosing cipherSuite, then messages.
func legacyFlight(version, cipherSuite uint16, messages ...[]byte) []byte {
	var flight []byte
	for _, m := range append([][]byte{legacyServerHello(version, cipherSuite)}, messages...) {
		record := tlsRecordOf(tlsContentHandshake, m)
		binary.BigEndian.PutUint16(record[1:], version)
		flight = append(flight, record...)
	}
	return flight
}

// certificateMessage returns a Certificate message holding one certificate of certLen bytes.
func certificateMessage(certLen int) []byte {
	u24 := func(n int) []byte { return []byte{byte(n >> 16), byte(n >> 8), byte(n)} }
	entry := slices.Concat(u24(certLen), bytes.Repeat([]byte{0x30}, certLen))
	return handshakeMessage(tlsHandshakeCertificate, slices.Concat(u24(len(entry)), entry))
}

// certificateStatusMessage returns a CertificateStatus message holding an OCSP response of n bytes.
func certificateStatusMessage(n int) []byte {
	return handshakeMessage(tlsHandshakeCertificateStatus, slices.Concat([]byte{1, byte(n >> 16), byte(n >> 8), byte(n)}, make([]byte, n)))
}

// signedParams appends a SHA-256 RSA signature to ServerKeyExchange parameters.
func signedParams(params []byte) []byte {
	params = append(params, 0x04, 0x01)
	params = binary.BigEndian.AppendUint16(params, 256)
	return append(params, bytes.Repeat([]byte{0x77}, 256)...)
}

// ecdheServerKeyExchange returns an ECDHE ServerKeyExchange with the given curve type and, for a named curve, group.
func ecdheServerKeyExchange(curveType byte, group uint16) []byte {
	params := []byte{curveType}
	if curveType == tlsECCurveTypeNamedCurve {
		params = binary.BigEndian.AppendUint16(params, group)
	} else {
		// Explicit curve parameters, or what follows an unknown curve type
		params = append(params, bytes.Repeat([]byte{0x11}, 40)...)
	}
	params = append(params, 65)
	params = append(params, bytes.Repeat([]byte{0x04}, 65)...)
	return handshakeMessage(tlsHandshakeServerKeyExchange, signedParams(params))
}

// dheServerKeyExchange returns a DHE ServerKeyExchange with a prime of primeLen bytes.
func dheServerKeyExchange(primeLen int) []byte {
	return dheServerKeyExchangeWithPrime(bytes.Repeat([]byte{0xff}, primeLen))
}

// dheLeadingZeroServerKeyExchange returns a DHE ServerKeyExchange whose prime of primeLen bytes starts with a zero
// byte, as an encoder that treats it as a signed integer writes it.
func dheLeadingZeroServerKeyExchange(primeLen int) []byte {
	return dheServerKeyExchangeWithPrime(append([]byte{0}, bytes.Repeat([]byte{0xff}, primeLen-1)...))
}

func dheServerKeyExchangeWithPrime(prime []byte) []byte {
	primeLen := len(prime)
	var params []byte
	params = binary.BigEndian.AppendUint16(params, uint16(primeLen))
	params = append(params, prime...)
	params = append(params, 0, 1, 2) // dh_g
	params = binary.BigEndian.AppendUint16(params, uint16(primeLen))
	params = append(params, bytes.Repeat([]byte{0x42}, primeLen)...) // dh_Ys
	return handshakeMessage(tlsHandshakeServerKeyExchange, signedParams(params))
}

// dhePrimeOnly returns a DHE ServerKeyExchange that declares a prime of primeLen bytes and holds only bodyLen bytes
// of it.
func dhePrimeOnly(primeLen, bodyLen int) []byte {
	params := binary.BigEndian.AppendUint16(nil, uint16(primeLen))
	return handshakeMessage(tlsHandshakeServerKeyExchange, append(params, bytes.Repeat([]byte{0xff}, bodyLen)...))
}

// RFC 3526 group 14, the 2048-bit MODP group
const dhParams2048 = `-----BEGIN DH PARAMETERS-----
MIIBCAKCAQEA///////////JD9qiIWjCNMTGYouA3BzRKQJOCIpnzHQCC76mOxOb
IlFKCHmONATd75UZs806QxswKwpt8l8UN0/hNW1tUcJF5IW1dmJefsb0TELppjft
awv/XLb0Brft7jhr+1qJn6WunyQRfEsf5kkoZlHs5Fs9wgB8uKFjvwWY2kg2HFXT
mmkWP6j9JM9fg2VdI9yjrZYcYvNWIIVSu57VKQdwlpZtZww1Tkq8mATxdGwIyhgh
fDKQXkYuNs474553LBgOhgObJ4Oi7Aeij7XFXfBvTFLJ3ivL9pVYFxg5lUl86pVq
5RXSJhiY+gUQFXKOWoqsqmj//////////wIBAg==
-----END DH PARAMETERS-----
`

// 1024-bit parameters from openssl dhparam 1024
const dhParams1024 = `-----BEGIN DH PARAMETERS-----
MIGLAoGBAMLRbsjRo4/nZcqRHAd8Vb4YY5nAPdsXy2OKCWhBJOoq6Kvcd8qqoE3o
OYnP16WdrtX89SzgR9du/cfBdeY/0IvUhdvaMUBRHbHaBD/ekbDWmSJOAfO0QdVd
cSae0K0Hi7BtBuu0yTijQ8YuL7Lo2WD8yMQGIvzJkfoRsiTL41AvAgECAgIArw==
-----END DH PARAMETERS-----
`

// TestTLSServerKeyExchange checks the ECDHE curve and DHE prime size tags of TLS 1.2 handshakes with Go and OpenSSL
// servers, and that a TLS 1.3 handshake is left alone.
func (s *TracerSuite) TestTLSServerKeyExchange() {
	t := s.T()
	cfg := testConfig()
	if !kprobe.ClassificationSupported(cfg) {
		t.Skip("protocol classification not supported")
	}
	tr := setupTracer(t, cfg)

	groupTag := func(group tls.CurveID) string {
		return fmt.Sprintf("%s0x%04X", ddtls.TagTLSKeyExchangeGroup, uint16(group))
	}
	bitsTag := func(bits int) string { return ddtls.TagTLSDHEPrimeBits + strconv.Itoa(bits) }
	chosenTLS10 := ddtls.VersionTags[tls.VersionTLS10]
	chosenTLS11 := ddtls.VersionTags[tls.VersionTLS11]
	chosenTLS12 := ddtls.VersionTags[tls.VersionTLS12]
	chosenTLS13 := ddtls.VersionTags[tls.VersionTLS13]

	type skeTest struct {
		name string
		// run makes the connection and returns the server's port
		run      func(t *testing.T) uint16
		present  []string
		absent   []string
		counters []tlsTelemetryCounter
	}

	tests := []skeTest{
		{
			name:     "Go-ECDHE-P256",
			run:      goTLS12Handshake(tls.CurveP256, 0),
			present:  []string{chosenTLS12, groupTag(tls.CurveP256)},
			absent:   []string{ddtls.TagTLSDHEPrimeBits},
			counters: []tlsTelemetryCounter{skeParsedCounter},
		},
		{
			name:     "Go-ECDHE-P384",
			run:      goTLS12Handshake(tls.CurveP384, 0),
			present:  []string{chosenTLS12, groupTag(tls.CurveP384)},
			counters: []tlsTelemetryCounter{skeParsedCounter},
		},
		{
			name:     "Go-ECDHE-X25519",
			run:      goTLS12Handshake(tls.X25519, 0),
			present:  []string{chosenTLS12, groupTag(tls.X25519)},
			counters: []tlsTelemetryCounter{skeParsedCounter},
		},
		{
			// A chain of five 4096-bit RSA certificates puts the ServerKeyExchange about 7 KB into the flight, and the
			// server writes the flight in 1000-byte segments.
			name:     "Go-ECDHE-Large-Chain-Over-Segments",
			run:      goTLS12Handshake(tls.CurveP256, 1000),
			present:  []string{chosenTLS12, groupTag(tls.CurveP256)},
			counters: []tlsTelemetryCounter{skeParsedCounter, serverFlightContinuedCntr},
		},
		{
			name:     "OpenSSL-DHE-2048",
			run:      openSSLDHEHandshake(dhParams2048, tls.VersionTLS12),
			present:  []string{chosenTLS12, bitsTag(2048)},
			counters: []tlsTelemetryCounter{skeParsedCounter},
		},
		{
			name:     "OpenSSL-DHE-1024",
			run:      openSSLDHEHandshake(dhParams1024, tls.VersionTLS12),
			present:  []string{chosenTLS12, bitsTag(1024)},
			counters: []tlsTelemetryCounter{skeParsedCounter},
		},
		{
			// TLS 1.0 and 1.1 servers send the same ServerKeyExchange prefix as TLS 1.2.
			name:     "Go-TLS10-ECDHE-P256",
			run:      goTLSHandshake(tls.VersionTLS10, tls.CurveP256, 0),
			present:  []string{chosenTLS10, groupTag(tls.CurveP256)},
			counters: []tlsTelemetryCounter{skeParsedCounter},
		},
		{
			name:     "Go-TLS11-ECDHE-X25519",
			run:      goTLSHandshake(tls.VersionTLS11, tls.X25519, 0),
			present:  []string{chosenTLS11, groupTag(tls.X25519)},
			counters: []tlsTelemetryCounter{skeParsedCounter},
		},
		{
			name:     "OpenSSL-TLS10-DHE-1024",
			run:      openSSLDHEHandshake(dhParams1024, tls.VersionTLS10),
			present:  []string{chosenTLS10, bitsTag(1024)},
			counters: []tlsTelemetryCounter{skeParsedCounter},
		},
		{
			name:     "OpenSSL-TLS11-DHE-2048",
			run:      openSSLDHEHandshake(dhParams2048, tls.VersionTLS11),
			present:  []string{chosenTLS11, bitsTag(2048)},
			counters: []tlsTelemetryCounter{skeParsedCounter},
		},
		{
			// Short records take more steps than one call of the walk has.
			name:     "OpenSSL-ECDHE-Short-Records-In-One-Packet",
			run:      openSSLShortRecordsHandshake,
			present:  []string{chosenTLS12, groupTag(tls.CurveP256)},
			counters: []tlsTelemetryCounter{skeParsedCounter},
		},
		{
			// TLS13-Not-Walked in TestTLSServerKeyExchangeWalk checks that no walk starts; the counters here are
			// host-wide, so this checks the tags only.
			name:    "TLS13-Untouched",
			run:     handshakeTLS13,
			present: []string{chosenTLS13},
			absent:  []string{chosenTLS12, ddtls.TagTLSDHEPrimeBits},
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

			for _, counter := range tt.counters {
				assert.Greater(t, counter.get(after), counter.get(before), "telemetry counter %s did not grow", counter.name)
			}

			tags := make(map[string]struct{})
			require.EventuallyWithT(t, func(ct *assert.CollectT) {
				connTags, ok := tlsConnectionTags(ct, tr, port)
				require.True(ct, ok, "couldn't find TLS connection matching: dst port %v", port)
				maps.Copy(tags, connTags)
				for _, tag := range tt.present {
					require.Contains(ct, tags, tag)
				}
			}, 3*time.Second, 100*time.Millisecond)
			for tag := range tags {
				for _, prefix := range tt.absent {
					assert.False(t, strings.HasPrefix(tag, prefix), "unexpected tag %s", tag)
				}
			}
		})
	}
}

// goTLS12Handshake returns a function that completes a TLS 1.2 handshake with a Go server limited to curve, and
// returns the server's port. With chunk, the server sends a chain of five certificates and writes its first flight
// in TCP segments of chunk bytes.
func goTLS12Handshake(curve tls.CurveID, chunk int) func(t *testing.T) uint16 {
	return goTLSHandshake(tls.VersionTLS12, curve, chunk)
}

// goTLSHandshake is goTLS12Handshake for the given TLS version, 1.0 to 1.2.
func goTLSHandshake(version uint16, curve tls.CurveID, chunk int) func(t *testing.T) uint16 {
	return func(t *testing.T) uint16 {
		crtPath, keyPath, err := usmtestutil.GetCertsPaths()
		require.NoError(t, err)
		cert, err := tls.LoadX509KeyPair(crtPath, keyPath)
		require.NoError(t, err)
		if chunk > 0 {
			// The client skips verification, so the chain can repeat the certificate.
			for len(cert.Certificate) < 5 {
				cert.Certificate = append(cert.Certificate, cert.Certificate[0])
			}
		}
		addr := serveTLSChunked(t, &tls.Config{
			Certificates:     []tls.Certificate{cert},
			MinVersion:       version,
			MaxVersion:       version,
			CurvePreferences: []tls.CurveID{curve},
		}, chunk)

		conn, err := tracertestutil.DialTCP("tcp", addr)
		require.NoError(t, err)
		defer conn.Close()
		tracertestutil.SetTestDeadline(conn)
		tlsConn := tls.Client(conn, &tls.Config{
			MinVersion:             version,
			MaxVersion:             version,
			InsecureSkipVerify:     true,
			SessionTicketsDisabled: true,
		})
		require.NoError(t, tlsConn.Handshake())
		require.Equal(t, version, tlsConn.ConnectionState().Version, "negotiated version")
		require.Equal(t, curve, tlsConn.ConnectionState().CurveID, "negotiated curve")
		return portOf(t, addr)
	}
}

// serveTLSChunked starts a TLS echo server with cfg and returns its address. With chunk, each connection writes its
// first write, the server's first flight, in TCP segments of chunk bytes.
func serveTLSChunked(t *testing.T, cfg *tls.Config, chunk int) string {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			if chunk > 0 {
				conn = &chunkFirstWriteConn{Conn: conn, chunk: chunk}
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

// chunkFirstWriteConn sends its first write in pieces of chunk bytes. Go's TCP connections disable Nagle's
// algorithm, so each piece leaves as its own segment.
type chunkFirstWriteConn struct {
	net.Conn
	chunk   int
	written bool
}

func (c *chunkFirstWriteConn) Write(b []byte) (int, error) {
	if c.written {
		return c.Conn.Write(b)
	}
	c.written = true
	n := 0
	for n < len(b) {
		m, err := c.Conn.Write(b[n:min(n+c.chunk, len(b))])
		n += m
		if err != nil {
			return n, err
		}
	}
	return n, nil
}

// openSSLDHEHandshake returns a function that sends a ClientHello for version, 1.0 to 1.2, offering only DHE suites
// to an OpenSSL server limited to that version and using the given DH parameters, reads the server's first flight,
// and returns the server's port. Go's crypto/tls has no DHE suites.
func openSSLDHEHandshake(dhParams string, version uint16) func(t *testing.T) uint16 {
	return func(t *testing.T) uint16 {
		paramsPath := filepath.Join(t.TempDir(), "dhparams.pem")
		require.NoError(t, os.WriteFile(paramsPath, []byte(dhParams), 0o600))
		protocol := map[uint16]string{tls.VersionTLS10: "-tls1", tls.VersionTLS11: "-tls1_1", tls.VersionTLS12: "-tls1_2"}[version]
		require.NotEmpty(t, protocol, "TLS version 0x%04X", version)
		addr, _ := startOpenSSLServer(t, protocol, "DHE-RSA-AES128-GCM-SHA256:DHE-RSA-AES128-SHA", "-dhparam", paramsPath)

		conn, err := tracertestutil.DialTCP("tcp", addr)
		require.NoError(t, err)
		defer tracertestutil.GracefulCloseTCP(conn)
		tracertestutil.SetTestDeadline(conn)

		_, err = conn.Write(dheClientHello(0x3c, version))
		require.NoError(t, err)
		var header [tlsRecordHeaderLen]byte
		var messages []byte
		for !hasServerHelloDone(messages) {
			_, err := io.ReadFull(conn, header[:])
			if version < tls.VersionTLS12 && (err != nil || header[0] == tlsContentAlert) {
				// Some distributions' crypto policies keep OpenSSL from serving TLS 1.0 and 1.1, or from signing their
				// ServerKeyExchange with MD5 and SHA-1, so the server ends the handshake before ServerHelloDone.
				t.Skipf("openssl s_server ended the TLS 0x%04X handshake (read error %v, record type %d)", version, err, header[0])
			}
			require.NoError(t, err, "reading the server flight")
			require.Equal(t, byte(tlsContentHandshake), header[0], "record type before ServerHelloDone")
			body := make([]byte, binary.BigEndian.Uint16(header[3:]))
			_, err = io.ReadFull(conn, body)
			require.NoError(t, err)
			messages = append(messages, body...)
		}
		return portOf(t, addr)
	}
}

// openSSLShortRecordsHandshake makes a Go TLS 1.2 ECDHE P-256 handshake with an OpenSSL server that sends a chain
// of five certificates in records of at most 512 bytes, and returns the server's port. OpenSSL
// writes the flight at once, so on loopback it arrives in one packet holding about 15 records.
func openSSLShortRecordsHandshake(t *testing.T) uint16 {
	crtPath, _, err := usmtestutil.GetCertsPaths()
	require.NoError(t, err)
	crt, err := os.ReadFile(crtPath)
	require.NoError(t, err)
	// The client skips verification, so the chain can repeat the certificate.
	chainPath := filepath.Join(t.TempDir(), "chain.pem")
	require.NoError(t, os.WriteFile(chainPath, bytes.Repeat(crt, 4), 0o600))
	addr, openSSL10 := startOpenSSLServer(t, "-tls1_2", "ECDHE-RSA-AES128-GCM-SHA256", "-cert_chain", chainPath, "-max_send_frag", "512")
	if openSSL10 {
		t.Skip("-max_send_frag needs OpenSSL 1.1.0")
	}

	conn, err := tracertestutil.DialTCP("tcp", addr)
	require.NoError(t, err)
	defer conn.Close()
	tracertestutil.SetTestDeadline(conn)
	tlsConn := tls.Client(conn, &tls.Config{
		MinVersion:             tls.VersionTLS12,
		MaxVersion:             tls.VersionTLS12,
		CurvePreferences:       []tls.CurveID{tls.CurveP256},
		InsecureSkipVerify:     true,
		SessionTicketsDisabled: true,
	})
	require.NoError(t, tlsConn.Handshake())
	require.Len(t, tlsConn.ConnectionState().PeerCertificates, 5, "certificate chain")
	return portOf(t, addr)
}

// startOpenSSLServer starts an openssl s_server with the test certificate, the given protocol flag (such as -tls1_2),
// ciphers and extra arguments, and returns its address once it accepts connections, and whether it is OpenSSL 1.0.
// It skips the test if openssl isn't installed.
func startOpenSSLServer(t *testing.T, protocol string, ciphers string, args ...string) (string, bool) {
	openssl, err := exec.LookPath("openssl")
	if err != nil {
		t.Skipf("openssl not found: %s", err)
	}
	crtPath, keyPath, err := usmtestutil.GetCertsPaths()
	require.NoError(t, err)
	version, err := exec.Command(openssl, "version").Output()
	require.NoError(t, err)
	openSSL10 := strings.HasPrefix(string(version), "OpenSSL 1.0.")
	if openSSL10 && slices.Contains(args, "-max_send_frag") {
		return "", true
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := portOf(t, ln.Addr().String())
	require.NoError(t, ln.Close())
	accept := strconv.Itoa(int(port))
	if !openSSL10 {
		// Security levels, which reject 1024-bit DH parameters on some distributions, and host:port listen
		// addresses came with OpenSSL 1.1.0. Older versions listen on IPv4.
		ciphers += ":@SECLEVEL=0"
		accept = "127.0.0.1:" + accept
	}

	cmd := exec.Command(openssl, append([]string{"s_server", "-accept", accept, "-cert", crtPath, "-key", keyPath,
		"-cipher", ciphers, protocol, "-quiet"}, args...)...)
	// s_server stops at the end of its input.
	stdin, err := cmd.StdinPipe()
	require.NoError(t, err)
	var output bytes.Buffer
	cmd.Stdout = &output
	cmd.Stderr = &output
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		_ = stdin.Close()
		if t.Failed() {
			t.Logf("openssl s_server output:\n%s", output.String())
		}
	})

	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(int(port)))
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		conn, err := net.DialTimeout("tcp", addr, time.Second)
		require.NoError(ct, err)
		_ = conn.Close()
	}, 10*time.Second, 100*time.Millisecond, "openssl s_server didn't start")
	return addr, openSSL10
}

// dheClientHello returns a ClientHello record for version offering DHE_RSA suites, with a random of the given byte
// repeated. For TLS 1.2 it also offers an AES-GCM suite and SHA-256 and SHA-1 RSA signatures.
func dheClientHello(random byte, version uint16) []byte {
	extensions := tlsExtension(0xff01, []byte{0})
	suites := []uint16{tlsDHERSAWithAES128CBCSHA}
	if version == tls.VersionTLS12 {
		sigAlgs := []byte{0, 6, 0x04, 0x01, 0x08, 0x04, 0x02, 0x01}
		extensions = slices.Concat(tlsExtension(0x000d, sigAlgs), extensions)
		suites = append([]uint16{tlsDHERSAWithAES128GCMSHA256}, suites...)
	}
	var hello []byte
	hello = binary.BigEndian.AppendUint16(hello, version)
	hello = append(hello, bytes.Repeat([]byte{random}, 32)...)
	hello = append(hello, 0) // session_id
	hello = binary.BigEndian.AppendUint16(hello, uint16(2*len(suites)))
	for _, suite := range suites {
		hello = binary.BigEndian.AppendUint16(hello, suite)
	}
	hello = append(hello, 1, 0) // compression_methods: null
	hello = binary.BigEndian.AppendUint16(hello, uint16(len(extensions)))
	hello = append(hello, extensions...)
	record := tlsRecordOf(tlsContentHandshake, handshakeMessage(tlsHandshakeClientHello, hello))
	record[2] = 0x01 // TLS 1.0 record version, as clients send
	return record
}
