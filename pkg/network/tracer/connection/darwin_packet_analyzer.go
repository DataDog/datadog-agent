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
	tlsApplicationData        = 23
	tlsRecordHeaderLength     = 5
	tlsAlertLength            = 2
	tlsAlertLevelFatal        = 2
	tlsClientHello            = 1
	tlsServerHello            = 2
	tlsSupportedGroups        = 10
	tlsSupportedVersion       = 43
	tlsKeyShare               = 51
	// Largest TLSCiphertext fragment (RFC 5246 Section 6.2.3)
	tlsMaxCiphertextLength = 1<<14 + 2048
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
	} else if version, ok := darwinTLSRecordVersion(prefix); ok {
		// MergeWith keeps a version that a hello already set.
		stack.Encryption = protocols.TLS
		tags.ChosenVersion = version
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

// darwinTLSRecordVersion returns the version of a TLS 1.0 or 1.1 connection from an application data record that
// starts data, so that a connection whose handshake was not captured still gets its version. After the handshake,
// those versions write the negotiated version in each record header. TLS 1.2 and 1.3 both write 0x0303 (RFC 8446
// Section 5.1), so that value can't tell them apart and is ignored.
func darwinTLSRecordVersion(data []byte) (uint16, bool) {
	if len(data) < 5 || data[0] != tlsApplicationData {
		return 0, false
	}
	version := binary.BigEndian.Uint16(data[1:3])
	if version != tls.VersionTLS10 && version != tls.VersionTLS11 {
		return 0, false
	}
	recordLength := int(binary.BigEndian.Uint16(data[3:5]))
	if recordLength == 0 || recordLength > tlsMaxCiphertextLength || recordLength+5 > len(data) {
		return 0, false
	}
	return version, true
}

func parseDarwinTLSHandshake(data []byte) (tlstags.Tags, bool) {
	if len(data) < 9 || data[0] != tlsHandshakeRecord || !isDarwinTLSVersion(binary.BigEndian.Uint16(data[1:3])) {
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
	if !isDarwinTLSVersion(legacyVersion) {
		return tlstags.Tags{}, false
	}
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
	tags.OfferedPQGroups = offeredDarwinPQGroups(extensions[tlsSupportedGroups])
	return tags, true
}

// offeredDarwinPQGroups returns the post-quantum and hybrid groups of a ClientHello supported_groups extension, as
// tlstags.OfferedPQGroup* bits, or 0 if the extension is absent or malformed.
func offeredDarwinPQGroups(supported []byte) uint8 {
	if len(supported) < 2 {
		return 0
	}
	length := int(binary.BigEndian.Uint16(supported[:2]))
	if length != len(supported)-2 || length%2 != 0 {
		return 0
	}
	var groups uint8
	for pos := 2; pos < len(supported); pos += 2 {
		groups |= tlstags.OfferedPQGroupBit(binary.BigEndian.Uint16(supported[pos : pos+2]))
	}
	return groups
}

func parseDarwinServerHello(body []byte) (tlstags.Tags, bool) {
	if len(body) < 38 {
		return tlstags.Tags{}, false
	}
	chosenVersion := binary.BigEndian.Uint16(body[:2])
	// TLS 1.3 sets legacy_version to TLS 1.2 (RFC 8446 Section 4.1.3).
	if !isDarwinTLSVersion(chosenVersion) || chosenVersion == tls.VersionTLS13 {
		return tlstags.Tags{}, false
	}
	offset := 34
	sessionLength := int(body[offset])
	offset++
	if offset+sessionLength+3 > len(body) {
		return tlstags.Tags{}, false
	}
	offset += sessionLength
	cipherSuite := binary.BigEndian.Uint16(body[offset : offset+2])
	offset += 3 // cipher suite plus compression method
	tags := tlstags.Tags{ChosenVersion: chosenVersion, CipherSuite: cipherSuite}
	// Like the socket filter, only a TLS 1.2 legacy version can have its version in the extensions, and a ServerHello
	// whose extensions don't parse publishes nothing.
	if chosenVersion != tls.VersionTLS12 || offset == len(body) {
		return tags, true
	}
	extensions, ok := darwinTLSExtensions(body, offset)
	if !ok {
		return tlstags.Tags{}, false
	}
	if supported, found := extensions[tlsSupportedVersion]; found {
		// A ServerHello can only select TLS 1.3 here (RFC 8446 Section 4.2.1). Like the socket filter, read the first
		// two bytes of a longer extension.
		if len(supported) < 2 || binary.BigEndian.Uint16(supported) != tls.VersionTLS13 {
			return tlstags.Tags{}, false
		}
		tags.ChosenVersion = tls.VersionTLS13
	}
	// A ServerHello key_share starts with the group, and a HelloRetryRequest's is the selected group alone.
	if keyShare, found := extensions[tlsKeyShare]; found {
		if len(keyShare) < 2 {
			return tlstags.Tags{}, false
		}
		tags.KeyExchangeGroup = binary.BigEndian.Uint16(keyShare)
	}
	return tags, true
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
	end := offset + length
	for offset+4 <= end {
		typ := binary.BigEndian.Uint16(body[offset : offset+2])
		extensionLength := int(binary.BigEndian.Uint16(body[offset+2 : offset+4]))
		offset += 4
		if offset+extensionLength > end {
			return nil, false
		}
		extensions[typ] = body[offset : offset+extensionLength]
		offset += extensionLength
	}
	// Bytes left over that can't hold an extension header
	if offset != end {
		return nil, false
	}
	return extensions, true
}

// isDarwinTLSVersion reports whether version is SSL 3.0 through TLS 1.3. SSL 2.0 (0x0002) has its own record format,
// so a TLS record never carries it.
func isDarwinTLSVersion(version uint16) bool {
	return version >= tlstags.VersionSSL30 && version <= tls.VersionTLS13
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
