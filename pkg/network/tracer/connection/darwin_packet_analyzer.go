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
	darwinPrefixLimit   = 8192
	darwinSegmentLimit  = 32
	tlsHandshakeRecord  = 22
	tlsClientHello      = 1
	tlsServerHello      = 2
	tlsSupportedVersion = 43
	tlsKeyShare         = 51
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
	for _, prefix := range [][]byte{s.outgoingPrefix.bytes(), s.incomingPrefix.bytes()} {
		stack, tags := classifyDarwinPrefix(prefix)
		s.protocolStack.MergeWith(stack)
		s.tlsTags.MergeWith(tags)
	}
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

// darwinHelloStatus is the outcome of parsing a ClientHello or ServerHello.
type darwinHelloStatus uint8

const (
	// darwinHelloParsed: parsed to the end of the hello, or to a ClientHello's supported_versions.
	darwinHelloParsed darwinHelloStatus = iota
	// darwinHelloTruncated: the hello continues past the bytes reassembled so far.
	darwinHelloTruncated
	// darwinHelloMalformed: a length points past the end of the structure that contains it.
	darwinHelloMalformed
)

const (
	tlsRecordHeaderLength = 5
	tlsHelloHeaderLength  = 4
	// version(2) + random(32) + session_id length(1) + cipher_suites length(2) + compression_methods length(1)
	tlsMinHelloLength   = 38
	tlsMaxSessionLength = 32
	// A plaintext record holds at most 2^14 bytes (RFC 8446 Section 5.1).
	tlsMaxRecordLength = 1 << 14
)

// darwinHelloReader reads hello fields bounded by end, the end of the structure that contains them, and by the
// reassembled bytes in data.
type darwinHelloReader struct {
	data []byte
}

func (r darwinHelloReader) read(offset, size, end int) ([]byte, darwinHelloStatus) {
	if offset+size > end {
		return nil, darwinHelloMalformed
	}
	if offset+size > len(r.data) {
		return nil, darwinHelloTruncated
	}
	return r.data[offset : offset+size], darwinHelloParsed
}

// parseDarwinTLSHandshake parses the ClientHello or ServerHello that starts the handshake record at the start of data.
// The record can hold more handshake messages and continue past data: only the hello's own bytes are needed. It
// reports whether data starts with a hello, and the tags known so far. A tag is published only once the bytes so far
// settle it, so a later call with more bytes only adds tags, unless it finds the hello malformed: it then publishes
// nothing, and tags merged from an earlier, shorter prefix stay.
func parseDarwinTLSHandshake(data []byte) (tlstags.Tags, bool) {
	// The record and hello headers and the hello fields up to the session_id length
	const fixedLength = tlsRecordHeaderLength + tlsHelloHeaderLength + 2 + 32 + 1
	if len(data) < fixedLength || data[0] != tlsHandshakeRecord {
		return tlstags.Tags{}, false
	}
	// The whole record isn't required, so its version, length and hello version guard against data that only starts
	// like a handshake record.
	recordLength := int(binary.BigEndian.Uint16(data[3:5]))
	if !isValidDarwinTLSVersion(binary.BigEndian.Uint16(data[1:3])) || recordLength > tlsMaxRecordLength ||
		!isValidDarwinTLSVersion(binary.BigEndian.Uint16(data[9:11])) {
		return tlstags.Tags{}, false
	}
	handshakeType := data[5]
	handshakeLength := int(data[6])<<16 | int(data[7])<<8 | int(data[8])
	if handshakeType != tlsClientHello && handshakeType != tlsServerHello {
		return tlstags.Tags{}, false
	}
	// A hello split across records has a record header in the middle of it.
	if handshakeLength < tlsMinHelloLength || handshakeLength+tlsHelloHeaderLength > recordLength {
		return tlstags.Tags{}, false
	}
	if sessionLength := int(data[fixedLength-1]); sessionLength > tlsMaxSessionLength || handshakeLength < tlsMinHelloLength+sessionLength {
		return tlstags.Tags{}, false
	}

	reader := darwinHelloReader{data: data}
	offset := tlsRecordHeaderLength + tlsHelloHeaderLength
	helloEnd := offset + handshakeLength
	if handshakeType == tlsClientHello {
		return reader.parseClientHello(offset, helloEnd), true
	}
	return reader.parseServerHello(offset, helloEnd), true
}

// skipFixedFields skips the version, the random and the session_id of a hello at offset, and returns the version.
func (r darwinHelloReader) skipFixedFields(offset *int, helloEnd int) (uint16, darwinHelloStatus) {
	field, status := r.read(*offset, 2+32+1, helloEnd)
	if status != darwinHelloParsed {
		return 0, status
	}
	version := binary.BigEndian.Uint16(field)
	*offset += len(field) + int(field[len(field)-1])
	return version, darwinHelloParsed
}

// skipVector skips a vector with a lengthSize-byte length at offset.
func (r darwinHelloReader) skipVector(offset *int, lengthSize, end int) (int, darwinHelloStatus) {
	field, status := r.read(*offset, lengthSize, end)
	if status != darwinHelloParsed {
		return 0, status
	}
	length := int(field[0])
	if lengthSize == 2 {
		length = int(binary.BigEndian.Uint16(field))
	}
	*offset += lengthSize + length
	if *offset > end {
		return 0, darwinHelloMalformed
	}
	return length, darwinHelloParsed
}

// darwinExtension delimits the data of an extension found by walkExtensions.
type darwinExtension struct {
	start, end int
}

func (e darwinExtension) found() bool { return e.end != 0 }

// walkExtensions walks the extensions of a hello from the extensions length at offset, and returns where
// supported_versions and key_share are. A ClientHello walk stops at supported_versions, the only one it needs. The walk
// is bounded by the hello length, so unlike the eBPF parser it needs no limit on the number of extensions, and an
// extension listed after many others is still found.
func (r darwinHelloReader) walkExtensions(offset, helloEnd int, clientHello bool) (supportedVersions, keyShare darwinExtension, status darwinHelloStatus) {
	length, status := r.skipVector(&offset, 2, helloEnd)
	if status != darwinHelloParsed {
		return supportedVersions, keyShare, status
	}
	extensionsEnd := offset
	for offset -= length; offset < extensionsEnd; {
		header, status := r.read(offset, 4, extensionsEnd)
		if status != darwinHelloParsed {
			return supportedVersions, keyShare, status
		}
		extension := darwinExtension{start: offset + 4, end: offset + 4 + int(binary.BigEndian.Uint16(header[2:]))}
		if extension.end > extensionsEnd {
			return supportedVersions, keyShare, darwinHelloMalformed
		}
		offset = extension.end
		switch binary.BigEndian.Uint16(header) {
		case tlsSupportedVersion:
			supportedVersions = extension
			if clientHello {
				return supportedVersions, keyShare, darwinHelloParsed
			}
		case tlsKeyShare:
			keyShare = extension
		}
	}
	return supportedVersions, keyShare, darwinHelloParsed
}

// parseClientHello returns the versions a ClientHello offers. When supported_versions is present it lists them and the
// legacy version must be ignored (RFC 8446 Section 4.2.1): TLS 1.3 clients set it to TLS 1.2 whatever they offer. So
// the offered versions are published only once supported_versions has been read, or is known to be absent.
func (r darwinHelloReader) parseClientHello(offset, helloEnd int) tlstags.Tags {
	legacyVersion, status := r.skipFixedFields(&offset, helloEnd)
	if status != darwinHelloParsed {
		return tlstags.Tags{}
	}
	cipherLength, status := r.skipVector(&offset, 2, helloEnd)
	if status != darwinHelloParsed || cipherLength%2 != 0 {
		return tlstags.Tags{}
	}
	if _, status = r.skipVector(&offset, 1, helloEnd); status != darwinHelloParsed {
		return tlstags.Tags{}
	}
	// The extensions are optional.
	if offset == helloEnd {
		return tlstags.Tags{OfferedVersions: offeredDarwinTLSVersion(legacyVersion)}
	}
	supportedVersions, _, status := r.walkExtensions(offset, helloEnd, true)
	if status != darwinHelloParsed {
		return tlstags.Tags{}
	}
	if !supportedVersions.found() {
		return tlstags.Tags{OfferedVersions: offeredDarwinTLSVersion(legacyVersion)}
	}

	// A one-byte list length, then at least one version
	field, status := r.read(supportedVersions.start, 1, supportedVersions.end)
	if status != darwinHelloParsed {
		return tlstags.Tags{}
	}
	length := int(field[0])
	if length < 2 || length%2 != 0 || supportedVersions.start+1+length != supportedVersions.end {
		return tlstags.Tags{}
	}
	list, status := r.read(supportedVersions.start+1, length, supportedVersions.end)
	if status != darwinHelloParsed {
		return tlstags.Tags{}
	}
	var tags tlstags.Tags
	for pos := 0; pos < len(list); pos += 2 {
		tags.OfferedVersions |= offeredDarwinTLSVersion(binary.BigEndian.Uint16(list[pos:]))
	}
	return tags
}

// parseServerHello returns the version, cipher suite and key exchange group a ServerHello chose. The cipher suite and
// the group are published once read. In TLS 1.3 the legacy version is TLS 1.2 and the chosen one is in
// supported_versions, so the legacy version is published only once supported_versions is known to be absent. A hello
// found malformed in the bytes reassembled so far publishes nothing, but tags published from an earlier, shorter prefix
// stay merged into the flow.
func (r darwinHelloReader) parseServerHello(offset, helloEnd int) tlstags.Tags {
	legacyVersion, status := r.skipFixedFields(&offset, helloEnd)
	if status != darwinHelloParsed {
		return tlstags.Tags{}
	}
	// cipher_suite(2) and compression_method(1)
	field, status := r.read(offset, 3, helloEnd)
	if status != darwinHelloParsed {
		return tlstags.Tags{}
	}
	tags := tlstags.Tags{CipherSuite: binary.BigEndian.Uint16(field)}
	offset += len(field)
	// The extensions are optional.
	if offset == helloEnd {
		tags.ChosenVersion = legacyVersion
		return tags
	}

	supportedVersions, keyShare, walkStatus := r.walkExtensions(offset, helloEnd, false)
	if walkStatus == darwinHelloMalformed {
		return tlstags.Tags{}
	}
	// A ServerHello key_share starts with the group, and a HelloRetryRequest's is the selected group alone.
	if keyShare.found() {
		group, status := r.read(keyShare.start, 2, keyShare.end)
		if status == darwinHelloMalformed {
			return tlstags.Tags{}
		}
		if status == darwinHelloParsed {
			tags.KeyExchangeGroup = binary.BigEndian.Uint16(group)
		}
	}
	if supportedVersions.found() {
		if supportedVersions.end != supportedVersions.start+2 {
			return tlstags.Tags{}
		}
		version, status := r.read(supportedVersions.start, 2, supportedVersions.end)
		if status == darwinHelloParsed {
			tags.ChosenVersion = binary.BigEndian.Uint16(version)
		}
	} else if walkStatus == darwinHelloParsed {
		tags.ChosenVersion = legacyVersion
	}
	return tags
}

// isValidDarwinTLSVersion reports whether version is an SSL or TLS version a record or hello can carry.
func isValidDarwinTLSVersion(version uint16) bool {
	return version == 0x0200 /* SSL 2.0 */ || offeredDarwinTLSVersion(version) != 0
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
