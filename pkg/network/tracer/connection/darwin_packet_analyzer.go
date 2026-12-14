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
	"math"
	"math/bits"
	"sort"
	"sync"

	"github.com/google/gopacket/layers"

	"github.com/DataDog/datadog-agent/pkg/network"
	"github.com/DataDog/datadog-agent/pkg/network/protocols"
	tlstags "github.com/DataDog/datadog-agent/pkg/network/protocols/tls"
	"github.com/DataDog/datadog-agent/pkg/network/tracer/connection/ebpfless"
)

const (
	darwinPrefixLimit         = 8192
	darwinSegmentLimit        = 32
	tlsChangeCipherSpecRecord = 20
	tlsAlertRecord            = 21
	tlsHandshakeRecord        = 22
	tlsRecordHeaderLength     = 5
	tlsAlertLength            = 2
	tlsAlertLevelFatal        = 2
	tlsClientHello            = 1
	tlsServerHello            = 2
	tlsServerKeyExchange      = 12
	tlsServerHelloDone        = 14
	tlsNamedCurve             = 3
	tlsSupportedVersion       = 43
	tlsKeyShare               = 51
)

type darwinPacketAnalysis struct {
	direction      network.ConnectionDirection
	retransmits    uint32
	reset          bool
	handshakeSeen  bool
	protocolStack  protocols.Stack
	tlsTags        tlstags.Tags
	prefixTruncate bool
}

type darwinPacketFlowState struct {
	direction network.ConnectionDirection
	sentSeq   ebpfless.SentSeqTracker

	sawSynAck        bool
	established      bool
	failureLatched   bool
	retransmits      uint32
	captureTruncated bool

	outgoingPrefix darwinPrefixAssembler
	incomingPrefix darwinPrefixAssembler
	protocolStack  protocols.Stack
	tlsTags        tlstags.Tags
	classifyCount  int
}

// darwinPacketAnalyzer derives only packet-owned fields. It intentionally has
// no access to authoritative NStat counters or lifecycle maps.
type darwinPacketAnalyzer struct {
	mu       sync.Mutex
	maxFlows int
	flows    map[uint64]*darwinPacketFlowState
}

func newDarwinPacketAnalyzer(maxFlows int) *darwinPacketAnalyzer {
	return &darwinPacketAnalyzer{
		maxFlows: maxFlows,
		flows:    make(map[uint64]*darwinPacketFlowState, maxFlows),
	}
}

func (a *darwinPacketAnalyzer) process(cookie uint64, outgoing bool, captureTruncated bool, tcp *layers.TCP) darwinPacketAnalysis {
	a.mu.Lock()
	defer a.mu.Unlock()
	state := a.flows[cookie]
	if state == nil {
		if len(a.flows) >= a.maxFlows {
			return darwinPacketAnalysis{}
		}
		state = &darwinPacketFlowState{}
		a.flows[cookie] = state
	}
	state.captureTruncated = state.captureTruncated || captureTruncated

	if tcp.SYN && !tcp.ACK {
		if outgoing {
			state.direction = network.OUTGOING
		} else {
			state.direction = network.INCOMING
		}
	}
	if tcp.SYN && tcp.ACK {
		state.sawSynAck = true
	}
	if tcp.ACK && (state.sawSynAck || len(tcp.Payload) > 0) {
		state.established = true
	}

	accepted := false
	if outgoing {
		nextSeq := ebpfless.CalcNextSeq(tcp, uint16(len(tcp.Payload)))
		if _, _, retransmit := state.sentSeq.Observe(tcp.Seq, nextSeq); retransmit {
			state.retransmits++
		}
		accepted = state.outgoingPrefix.add(tcp.Seq, tcp.Payload)
	} else {
		accepted = state.incomingPrefix.add(tcp.Seq, tcp.Payload)
	}

	var reset bool
	if tcp.RST && !state.failureLatched {
		state.failureLatched = true
		reset = true
	}

	if accepted {
		state.classify()
	}
	return darwinPacketAnalysis{
		direction:      state.direction,
		retransmits:    state.retransmits,
		reset:          reset,
		handshakeSeen:  state.established,
		protocolStack:  state.protocolStack,
		tlsTags:        state.tlsTags,
		prefixTruncate: state.captureTruncated || state.outgoingPrefix.truncated || state.incomingPrefix.truncated,
	}
}

func (a *darwinPacketAnalyzer) remove(cookie uint64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.flows, cookie)
}

func (s *darwinPacketFlowState) classify() {
	s.classifyCount++
	prefixes := [][]byte{s.outgoingPrefix.bytes(), s.incomingPrefix.bytes()}
	for _, prefix := range prefixes {
		stack, tags := classifyDarwinPrefix(prefix)
		s.protocolStack.MergeWith(stack)
		s.tlsTags.MergeWith(tags)
	}
	// The alert walk needs the version the server chose, which is in the other direction's prefix.
	if s.protocolStack.Encryption != protocols.TLS || s.tlsTags.AlertDescription != 0 {
		return
	}
	for _, prefix := range prefixes {
		if alert := darwinTLSAlert(prefix, s.tlsTags.ChosenVersion); alert != 0 {
			s.tlsTags.AlertDescription = alert
			return
		}
	}
}

// darwinTLSAlert returns the description of the first plaintext fatal alert in the records one side sent, or 0 if
// there is none. A plaintext alert record holds exactly 2 bytes: TLS 1.2 encrypts alerts after ChangeCipherSpec,
// making them longer, and TLS 1.3 sends them as application data. The walk stops at the first record that isn't a
// handshake, alert, or ChangeCipherSpec, such as application data, and at a ChangeCipherSpec unless chosenVersion is
// TLS 1.3, where it is only for middlebox compatibility (RFC 8446 Appendix D.4) and a fatal alert can follow in
// plaintext, as after a HelloRetryRequest. records is the side's reassembled prefix (darwinPrefixLimit), so an alert
// after a larger handshake flight, such as a long certificate chain and a large CertificateRequest CA list, isn't seen.
func darwinTLSAlert(records []byte, chosenVersion uint16) uint8 {
	for offset := 0; offset+tlsRecordHeaderLength <= len(records); {
		header := records[offset : offset+tlsRecordHeaderLength]
		if header[1] != 3 || header[2] > 4 {
			return 0
		}
		body := offset + tlsRecordHeaderLength
		length := int(binary.BigEndian.Uint16(header[3:5]))
		if body+length > len(records) {
			return 0
		}
		switch header[0] {
		case tlsAlertRecord:
			// close_notify (0) isn't a rejection, and 0 means "no alert" in the tags
			if length == tlsAlertLength && records[body] == tlsAlertLevelFatal && records[body+1] != 0 {
				return records[body+1]
			}
		case tlsChangeCipherSpecRecord:
			if chosenVersion != tls.VersionTLS13 {
				return 0
			}
		case tlsHandshakeRecord:
		default:
			return 0
		}
		offset = body + length
	}
	return 0
}

type darwinPrefixSegment struct {
	seq  uint32
	data []byte
}

type darwinPrefixAssembler struct {
	segments  []darwinPrefixSegment
	truncated bool
}

func (a *darwinPrefixAssembler) add(seq uint32, payload []byte) bool {
	if len(payload) == 0 || a.truncated {
		return false
	}
	stored := 0
	for _, segment := range a.segments {
		stored += len(segment.data)
	}
	for index := range a.segments {
		if a.segments[index].seq == seq {
			existing := len(a.segments[index].data)
			if len(payload) <= existing {
				return false
			}
			if remaining := darwinPrefixLimit - (stored - existing); len(payload) > remaining {
				a.truncated = true
				if remaining <= existing {
					return false
				}
				payload = payload[:remaining]
			}
			a.segments[index].data = append(a.segments[index].data[:0], payload...)
			return true
		}
	}
	if len(a.segments) >= darwinSegmentLimit {
		a.truncated = true
		return false
	}
	total := stored + len(payload)
	if total > darwinPrefixLimit {
		remaining := darwinPrefixLimit - (total - len(payload))
		if remaining <= 0 {
			a.truncated = true
			return false
		}
		payload = payload[:remaining]
		a.truncated = true
	}
	a.segments = append(a.segments, darwinPrefixSegment{
		seq:  seq,
		data: append([]byte(nil), payload...),
	})
	return true
}

func (a *darwinPrefixAssembler) bytes() []byte {
	if len(a.segments) == 0 {
		return nil
	}
	segments := append([]darwinPrefixSegment(nil), a.segments...)
	sort.Slice(segments, func(i, j int) bool {
		return ebpfless.IsSeqBefore(segments[i].seq, segments[j].seq)
	})
	result := append([]byte(nil), segments[0].data...)
	next := segments[0].seq + uint32(len(segments[0].data))
	for _, segment := range segments[1:] {
		if ebpfless.IsSeqBefore(next, segment.seq) {
			break
		}
		overlap := uint32(0)
		if ebpfless.IsSeqBefore(segment.seq, next) {
			overlap = next - segment.seq
		}
		if overlap < uint32(len(segment.data)) {
			result = append(result, segment.data[overlap:]...)
			next = segment.seq + uint32(len(segment.data))
		}
	}
	return result
}

func classifyDarwinPrefix(prefix []byte) (protocols.Stack, tlstags.Tags) {
	var stack protocols.Stack
	var tags tlstags.Tags
	if len(prefix) == 0 {
		return stack, tags
	}

	if parsed, ok := parseDarwinTLSHandshake(prefix); ok {
		stack.Encryption = protocols.TLS
		tags.MergeWith(parsed)
	}

	upper := bytes.ToUpper(prefix)
	if bytes.HasPrefix(prefix, []byte("PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n")) ||
		(bytes.HasPrefix(upper, []byte("HTTP/1.1 101")) &&
			bytes.Contains(upper, []byte("UPGRADE: H2C"))) {
		stack.Application = protocols.HTTP2
	} else if isDarwinHTTPPrefix(upper) {
		stack.Application = protocols.HTTP
	}
	return stack, tags
}

func isDarwinHTTPPrefix(prefix []byte) bool {
	if bytes.HasPrefix(prefix, []byte("HTTP/1.")) {
		return true
	}
	for _, method := range []string{"GET ", "POST ", "PUT ", "DELETE ", "HEAD ", "OPTIONS ", "PATCH ", "CONNECT ", "TRACE "} {
		if bytes.HasPrefix(prefix, []byte(method)) {
			return true
		}
	}
	return false
}

func parseDarwinTLSHandshake(data []byte) (tlstags.Tags, bool) {
	if len(data) < 9 || data[0] != tlsHandshakeRecord {
		return tlstags.Tags{}, false
	}
	recordLength := int(binary.BigEndian.Uint16(data[3:5]))
	if recordLength < 4 || recordLength+5 > len(data) {
		return tlstags.Tags{}, false
	}
	handshakeType := data[5]
	handshakeLength := int(data[6])<<16 | int(data[7])<<8 | int(data[8])
	if handshakeLength+4 > recordLength || handshakeLength+9 > len(data) {
		return tlstags.Tags{}, false
	}
	body := data[9 : 9+handshakeLength]
	switch handshakeType {
	case tlsClientHello:
		tags, ok := parseDarwinClientHello(body)
		return tags, ok
	case tlsServerHello:
		tags, ok := parseDarwinServerHello(body)
		if ok && tags.ChosenVersion == tls.VersionTLS12 {
			parseDarwinServerKeyExchange(data, &tags)
		}
		return tags, ok
	default:
		return tlstags.Tags{}, false
	}
}

func parseDarwinClientHello(body []byte) (tlstags.Tags, bool) {
	if len(body) < 35 {
		return tlstags.Tags{}, false
	}
	legacyVersion := binary.BigEndian.Uint16(body[:2])
	offset := 34
	sessionLength := int(body[offset])
	offset++
	if offset+sessionLength+2 > len(body) {
		return tlstags.Tags{}, false
	}
	offset += sessionLength
	cipherLength := int(binary.BigEndian.Uint16(body[offset : offset+2]))
	offset += 2
	if cipherLength%2 != 0 || offset+cipherLength+1 > len(body) {
		return tlstags.Tags{}, false
	}
	offset += cipherLength
	compressionLength := int(body[offset])
	offset++
	if offset+compressionLength > len(body) {
		return tlstags.Tags{}, false
	}
	offset += compressionLength

	// The legacy version is an offer only without supported_versions (RFC 8446 Section 4.2.1): TLS 1.3 clients set it
	// to TLS 1.2 whatever they offer.
	tags := tlstags.Tags{OfferedVersions: offeredDarwinTLSVersion(legacyVersion)}
	extensions, ok := darwinTLSExtensions(body, offset)
	if !ok {
		return tags, true
	}
	if supported, found := extensions[tlsSupportedVersion]; found {
		tags.OfferedVersions = 0
		if len(supported) >= 1 {
			length := int(supported[0])
			if length <= len(supported)-1 && length%2 == 0 {
				for pos := 1; pos < 1+length; pos += 2 {
					tags.OfferedVersions |= offeredDarwinTLSVersion(binary.BigEndian.Uint16(supported[pos : pos+2]))
				}
			}
		}
	}
	return tags, true
}

func parseDarwinServerHello(body []byte) (tlstags.Tags, bool) {
	if len(body) < 38 {
		return tlstags.Tags{}, false
	}
	chosenVersion := binary.BigEndian.Uint16(body[:2])
	offset := 34
	sessionLength := int(body[offset])
	offset++
	if offset+sessionLength+3 > len(body) {
		return tlstags.Tags{}, false
	}
	offset += sessionLength
	cipherSuite := binary.BigEndian.Uint16(body[offset : offset+2])
	offset += 3 // cipher suite plus compression method
	var keyExchangeGroup uint16
	if extensions, ok := darwinTLSExtensions(body, offset); ok {
		if supported := extensions[tlsSupportedVersion]; len(supported) == 2 {
			chosenVersion = binary.BigEndian.Uint16(supported)
		}
		// A ServerHello key_share starts with the group, and a HelloRetryRequest's is the selected group alone.
		if keyShare := extensions[tlsKeyShare]; len(keyShare) >= 2 {
			keyExchangeGroup = binary.BigEndian.Uint16(keyShare)
		}
	}
	return tlstags.Tags{
		ChosenVersion:    chosenVersion,
		CipherSuite:      cipherSuite,
		KeyExchangeGroup: keyExchangeGroup,
	}, true
}

func darwinTLSExtensions(body []byte, offset int) (map[uint16][]byte, bool) {
	if offset == len(body) {
		return nil, false
	}
	if offset+2 > len(body) {
		return nil, false
	}
	length := int(binary.BigEndian.Uint16(body[offset : offset+2]))
	offset += 2
	if offset+length > len(body) {
		return nil, false
	}
	extensions := make(map[uint16][]byte)
	for end := offset + length; offset+4 <= end; {
		typ := binary.BigEndian.Uint16(body[offset : offset+2])
		extensionLength := int(binary.BigEndian.Uint16(body[offset+2 : offset+4]))
		offset += 4
		if offset+extensionLength > end {
			return nil, false
		}
		extensions[typ] = body[offset : offset+extensionLength]
		offset += extensionLength
	}
	return extensions, true
}

func offeredDarwinTLSVersion(version uint16) uint8 {
	switch version {
	case tlstags.VersionSSL30:
		return tlstags.OfferedSSLVersion30
	case tls.VersionTLS10:
		return tlstags.OfferedTLSVersion10
	case tls.VersionTLS11:
		return tlstags.OfferedTLSVersion11
	case tls.VersionTLS12:
		return tlstags.OfferedTLSVersion12
	case tls.VersionTLS13:
		return tlstags.OfferedTLSVersion13
	default:
		return 0
	}
}

type darwinKeyExchange uint8

const (
	darwinKeyExchangeOther darwinKeyExchange = iota
	darwinKeyExchangeDHE
	darwinKeyExchangeECDHE
)

// darwinTLS12KeyExchange returns the ServerKeyExchange format of a cipher suite. PSK suites prefix the parameters with
// an identity hint and count as other.
func darwinTLS12KeyExchange(cipherSuite uint16) darwinKeyExchange {
	switch cipherSuite {
	case 0x0011, 0x0012, 0x0013, 0x0014, 0x0015, 0x0016, 0x0017, 0x0018, 0x0019, 0x001A, 0x001B,
		0x0032, 0x0033, 0x0034, 0x0038, 0x0039, 0x003A, 0x0040, 0x0044, 0x0045, 0x0046,
		0x0067, 0x006A, 0x006B, 0x006C, 0x006D, 0x0087, 0x0088, 0x0089, 0x0099, 0x009A, 0x009B,
		0x009E, 0x009F, 0x00A2, 0x00A3, 0x00A6, 0x00A7, 0x00BD, 0x00BE, 0x00BF, 0x00C3, 0x00C4, 0x00C5,
		0xC042, 0xC043, 0xC044, 0xC045, 0xC046, 0xC047, 0xC052, 0xC053, 0xC056, 0xC057, 0xC05A, 0xC05B,
		0xC07C, 0xC07D, 0xC080, 0xC081, 0xC084, 0xC085, 0xC09E, 0xC09F, 0xC0A2, 0xC0A3, 0xCCAA:
		return darwinKeyExchangeDHE
	case 0xC006, 0xC007, 0xC008, 0xC009, 0xC00A, 0xC010, 0xC011, 0xC012, 0xC013, 0xC014,
		0xC015, 0xC016, 0xC017, 0xC018, 0xC019, 0xC023, 0xC024, 0xC027, 0xC028,
		0xC02B, 0xC02C, 0xC02F, 0xC030, 0xC048, 0xC049, 0xC04C, 0xC04D, 0xC05C, 0xC05D, 0xC060, 0xC061,
		0xC072, 0xC073, 0xC076, 0xC077, 0xC086, 0xC087, 0xC08A, 0xC08B, 0xC0AC, 0xC0AD, 0xC0AE, 0xC0AF,
		0xCCA8, 0xCCA9:
		return darwinKeyExchangeECDHE
	default:
		return darwinKeyExchangeOther
	}
}

// parseDarwinServerKeyExchange walks the handshake messages after a TLS 1.2 ServerHello at the start of data to the
// ServerKeyExchange (RFC 5246 Section 7.4.3, RFC 8422 Section 5.4). It records the ECDHE named curve or the DHE prime
// size, and leaves tags unchanged when the message is not complete within data.
func parseDarwinServerKeyExchange(data []byte, tags *tlstags.Tags) {
	kind := darwinTLS12KeyExchange(tags.CipherSuite)
	if kind == darwinKeyExchangeOther {
		return
	}
	stream := darwinHandshakeStream(data)
	for offset := 0; offset+4 <= len(stream); {
		typ := stream[offset]
		length := int(stream[offset+1])<<16 | int(stream[offset+2])<<8 | int(stream[offset+3])
		offset += 4
		if offset+length > len(stream) || typ == tlsServerHelloDone {
			return
		}
		if typ == tlsServerKeyExchange {
			parseDarwinServerKeyExchangeParams(kind, stream[offset:offset+length], tags)
			return
		}
		offset += length
	}
}

func parseDarwinServerKeyExchangeParams(kind darwinKeyExchange, body []byte, tags *tlstags.Tags) {
	switch kind {
	case darwinKeyExchangeECDHE:
		// curve_type, named curve, then a non-empty public point
		if len(body) < 5 || body[0] != tlsNamedCurve || body[3] == 0 || 4+int(body[3]) > len(body) {
			return
		}
		tags.KeyExchangeGroup = binary.BigEndian.Uint16(body[1:3])
	case darwinKeyExchangeDHE:
		if len(body) < 2 {
			return
		}
		length := int(binary.BigEndian.Uint16(body[:2]))
		if 2+length > len(body) {
			return
		}
		prime := bytes.TrimLeft(body[2:2+length], "\x00")
		if len(prime) == 0 {
			return
		}
		if primeBits := 8*len(prime) - bits.LeadingZeros8(prime[0]); primeBits <= math.MaxUint16 {
			tags.DHEPrimeBits = uint16(primeBits)
		}
	}
}

// darwinHandshakeStream joins the bodies of the leading handshake records, so messages can span records and records
// can hold several messages. The last record may be cut short by the prefix limit.
func darwinHandshakeStream(data []byte) []byte {
	var stream []byte
	for len(data) >= 5 && data[0] == tlsHandshakeRecord {
		length := int(binary.BigEndian.Uint16(data[3:5]))
		data = data[5:]
		if length > len(data) {
			return append(stream, data...)
		}
		stream = append(stream, data[:length]...)
		data = data[length:]
	}
	return stream
}
