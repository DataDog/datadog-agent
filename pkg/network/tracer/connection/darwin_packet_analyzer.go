// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build darwin

package connection

import (
	"bytes"
	"cmp"
	"crypto/tls"
	"encoding/binary"
	"sync"

	"github.com/google/gopacket/layers"

	"github.com/DataDog/datadog-agent/pkg/network"
	"github.com/DataDog/datadog-agent/pkg/network/protocols"
	tlstags "github.com/DataDog/datadog-agent/pkg/network/protocols/tls"
	"github.com/DataDog/datadog-agent/pkg/network/tracer/connection/ebpfless"
)

const (
	darwinPrefixLimit  = 8192
	darwinSegmentLimit = 32
	// darwinReorderLimit is how far a stream seen without its SYN can advance before a segment that arrives late
	// can no longer move the start of its window down: past it, a lower sequence number is the stream wrapping, not
	// a late first segment.
	darwinReorderLimit = 64 << 10
	// darwinCloseLimit is how far a stream can advance before its window closes: a gap left at its start is then
	// loss, and bytes that would fill it once the sequence numbers wrap are not the start of the stream.
	darwinCloseLimit    = darwinPrefixLimit + darwinReorderLimit
	tlsAlertRecord      = 21
	tlsHandshakeRecord  = 22
	tlsAlertLevelFatal  = 2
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

	outgoingPrefix     darwinPrefixAssembler
	incomingPrefix     darwinPrefixAssembler
	outgoingClassifier darwinPrefixClassifier
	incomingClassifier darwinPrefixClassifier
	protocolStack      protocols.Stack
	tlsTags            tlstags.Tags
	// classifyCount counts the classifications run on either prefix.
	classifyCount int
}

// darwinPrefixClassifier tracks the classification of one direction's prefix, so it runs only while it can still
// change something: a few times per hello, and at most darwinSegmentLimit times for the application checks. A window
// that moves down starts the prefix over, but runs stay counted, at most 2*darwinSegmentLimit in all.
type darwinPrefixClassifier struct {
	start   uint32 // window start of the prefix looked at
	seen    int    // prefix length last looked at
	parsed  int    // prefix length of the last hello parse
	need    int    // prefix length the last hello parse stopped short of, or 0
	appRuns int    // application checks run
	runs    int    // classifications run
	alert   uint8  // description of a fatal plaintext alert that opens the prefix
	settled bool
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

	prefix, classifier := &state.incomingPrefix, &state.incomingClassifier
	if outgoing {
		nextSeq := ebpfless.CalcNextSeq(tcp, uint16(len(tcp.Payload)))
		if _, _, retransmit := state.sentSeq.Observe(tcp.Seq, nextSeq); retransmit {
			state.retransmits++
		}
		prefix, classifier = &state.outgoingPrefix, &state.outgoingClassifier
	}
	// The SYN takes one sequence number, so the stream, and any data the SYN carries, starts after it.
	dataSeq := tcp.Seq
	if tcp.SYN {
		dataSeq++
		prefix.anchor(dataSeq)
	}
	accepted := prefix.add(dataSeq, tcp.Payload)

	var reset bool
	if tcp.RST && !state.failureLatched {
		state.failureLatched = true
		reset = true
	}

	if accepted {
		state.classify(prefix, classifier)
		state.applyAlert()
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

// classify classifies the prefix of one direction when it has grown. A TLS hello is parsed when first seen, then
// only once the prefix has doubled, reached the length the last parse stopped short of, holds the whole hello or
// fills the window, since tags are published only once settled. Otherwise the application checks run until the
// application is known, at most darwinSegmentLimit times.
func (s *darwinPacketFlowState) classify(prefix *darwinPrefixAssembler, c *darwinPrefixClassifier) {
	if c.start != prefix.start {
		c.start, c.seen, c.parsed, c.need, c.alert, c.settled = prefix.start, 0, 0, 0, 0, false
	}
	data := prefix.bytes()
	if c.settled || len(data) <= c.seen {
		return
	}
	c.seen = len(data)
	if c.runs >= 2*darwinSegmentLimit {
		c.settled = true
		return
	}
	full := len(data) >= darwinPrefixLimit

	if data[0] == tlsHandshakeRecord {
		if len(data) < tlsHelloFixedLength {
			return
		}
		_, helloEnd, ok := darwinTLSHelloHeader(data)
		if !ok {
			c.settled = true
			return
		}
		complete := full || len(data) >= helloEnd
		reached := c.need > 0 && len(data) >= c.need
		if !complete && !reached && c.parsed > 0 && len(data) < 2*c.parsed {
			return
		}
		c.parsed = len(data)
		c.settled = complete
		c.runs++
		s.classifyCount++
		tags, need, _ := parseDarwinTLSHello(data)
		c.need = need
		s.protocolStack.MergeWith(protocols.Stack{Encryption: protocols.TLS})
		s.tlsTags.MergeWith(tags)
		return
	}

	if data[0] == tlsAlertRecord {
		// An alert record that opens this direction: a fatal plaintext one is kept for applyAlert.
		if len(data) < tlsAlertLength {
			return
		}
		c.alert = parseDarwinTLSAlert(data)
		c.settled = true
		c.runs++
		s.classifyCount++
		return
	}

	if s.protocolStack.Application != protocols.Unknown || c.appRuns >= darwinSegmentLimit {
		c.settled = true
		return
	}
	c.appRuns++
	c.runs++
	c.settled = full
	s.classifyCount++
	s.protocolStack.MergeWith(protocols.Stack{Application: classifyDarwinApplication(data)})
}

// applyAlert tags the alert that opens either direction once the flow is TLS: an alert counts only when the other
// side's prefix holds a ClientHello.
func (s *darwinPacketFlowState) applyAlert() {
	if s.protocolStack.Encryption != protocols.TLS || s.tlsTags.AlertDescription != 0 {
		return
	}
	s.tlsTags.AlertDescription = cmp.Or(s.outgoingClassifier.alert, s.incomingClassifier.alert)
}

// darwinPrefixRange is a range of stream offsets, relative to the assembler's start, whose bytes are in its buffer.
type darwinPrefixRange struct {
	lo, hi int
}

// darwinPrefixAssembler reassembles the first darwinPrefixLimit bytes of one direction of a TCP stream: the sequence
// window [start, start+darwinPrefixLimit). The start is the sequence number after the SYN when one is seen, and
// otherwise the lowest sequence number seen, so an earlier segment that arrives late moves the window down and
// evicts what falls past its end. Bytes past the window are dropped, so a segment lost and retransmitted after later
// ones still fills the start of the stream. The buffer grows to at most darwinPrefixLimit bytes, and holds at most
// darwinSegmentLimit separate ranges. Once the stream has advanced darwinCloseLimit, the window closes.
type darwinPrefixAssembler struct {
	start    uint32
	hasStart bool
	// anchored is set once start is the sequence number after the SYN, which no later segment moves.
	anchored bool
	buffer   []byte
	ranges   []darwinPrefixRange
	// highest is the end of the furthest segment seen, and progressed how far it has moved from the first start.
	highest    uint32
	progressed uint64
	// truncated is set once bytes of the stream past the window, or past darwinSegmentLimit ranges, were dropped.
	truncated bool
	// closed is set once the stream advanced darwinCloseLimit: the window takes no more bytes.
	closed bool
}

// anchor sets the start of the stream to the sequence number after the SYN, moving what was assembled so far.
func (a *darwinPrefixAssembler) anchor(start uint32) {
	if a.anchored || a.closed {
		return
	}
	if a.hasStart {
		a.rebase(start)
	} else {
		// Progress is measured from the start of the stream.
		a.highest = start
	}
	a.start, a.hasStart, a.anchored = start, true, true
}

// rebase moves the window to start at start, keeping the assembled bytes that stay within it.
func (a *darwinPrefixAssembler) rebase(start uint32) {
	shift := int(int32(a.start - start)) // > 0 when the window moves down
	a.start = start
	if len(a.ranges) == 0 {
		return
	}
	if shift >= darwinPrefixLimit || -shift >= len(a.buffer) {
		a.truncated = a.truncated || shift > 0
		a.buffer, a.ranges = a.buffer[:0], a.ranges[:0]
		return
	}
	if shift > 0 {
		kept := min(len(a.buffer), darwinPrefixLimit-shift)
		a.truncated = a.truncated || kept < len(a.buffer)
		a.resize(shift + kept)
		copy(a.buffer[shift:], a.buffer[:kept])
	} else {
		a.buffer = a.buffer[:copy(a.buffer, a.buffer[-shift:])]
	}
	ranges := a.ranges[:0]
	for _, r := range a.ranges {
		r.lo, r.hi = max(r.lo+shift, 0), min(r.hi+shift, len(a.buffer))
		if r.lo < r.hi {
			ranges = append(ranges, r)
		}
	}
	a.ranges = ranges
}

// add stores the payload of a segment starting at seq, and reports whether it added bytes not assembled before.
func (a *darwinPrefixAssembler) add(seq uint32, payload []byte) bool {
	if len(payload) == 0 || a.closed {
		return false
	}
	if !a.hasStart {
		a.start, a.hasStart, a.highest = seq, true, seq
	}
	if end := seq + uint32(len(payload)); ebpfless.IsSeqBefore(a.highest, end) {
		a.progressed += uint64(end - a.highest)
		a.highest = end
	}
	if a.progressed >= darwinCloseLimit {
		a.close()
		return false
	}
	offset := int(int32(seq - a.start))
	if offset < 0 {
		// Without a SYN, only a segment within a window of the start moves it down, and only until the stream has
		// advanced darwinReorderLimit: one further back, or one that comes after the sequence numbers wrapped, is not
		// the start of the stream.
		if !a.anchored && -offset < darwinPrefixLimit && a.progressed < darwinReorderLimit {
			a.rebase(seq)
			offset = 0
		} else if !a.anchored || -offset >= len(payload) {
			return false
		} else {
			payload, offset = payload[-offset:], 0
		}
	}
	if offset >= darwinPrefixLimit {
		a.truncated = true
		return false
	}
	if offset+len(payload) > darwinPrefixLimit {
		payload = payload[:darwinPrefixLimit-offset]
		a.truncated = true
	}
	end := offset + len(payload)
	if a.covers(offset, end) {
		return false
	}
	if len(a.buffer) < end {
		a.resize(end)
	}
	copy(a.buffer[offset:end], payload)
	return a.insert(darwinPrefixRange{lo: offset, hi: end})
}

// resize sets the buffer length to n, at most darwinPrefixLimit, growing its capacity no further than that. Bytes it
// exposes are outside any range.
func (a *darwinPrefixAssembler) resize(n int) {
	if n > cap(a.buffer) {
		grown := make([]byte, n, min(max(n, 2*cap(a.buffer)), darwinPrefixLimit))
		copy(grown, a.buffer)
		a.buffer = grown
		return
	}
	a.buffer = a.buffer[:n]
}

// close stops the window taking bytes and frees its buffer. A window not filled from its start loses its gaps.
func (a *darwinPrefixAssembler) close() {
	a.truncated = a.truncated || len(a.ranges) != 1 || a.ranges[0] != darwinPrefixRange{lo: 0, hi: darwinPrefixLimit}
	a.closed, a.buffer, a.ranges = true, nil, nil
}

func (a *darwinPrefixAssembler) covers(lo, hi int) bool {
	for _, r := range a.ranges {
		if r.lo <= lo && hi <= r.hi {
			return true
		}
	}
	return false
}

// insert adds a range, merging the ranges it overlaps or touches. Past darwinSegmentLimit ranges, it drops the last.
// It reports whether the added range was kept.
func (a *darwinPrefixAssembler) insert(added darwinPrefixRange) bool {
	ranges := make([]darwinPrefixRange, 0, len(a.ranges)+1)
	index := -1 // where the added range, merged with those it touches, is in ranges
	for _, r := range a.ranges {
		switch {
		case r.hi < added.lo:
			ranges = append(ranges, r)
		case added.hi < r.lo:
			if index < 0 {
				index = len(ranges)
				ranges = append(ranges, added)
			}
			ranges = append(ranges, r)
		default:
			added.lo, added.hi = min(added.lo, r.lo), max(added.hi, r.hi)
		}
	}
	if index < 0 {
		index = len(ranges)
		ranges = append(ranges, added)
	}
	if len(ranges) > darwinSegmentLimit {
		ranges = ranges[:darwinSegmentLimit]
		a.truncated = true
	}
	a.ranges = ranges
	return index < darwinSegmentLimit
}

// bytes returns the contiguous bytes assembled from the start of the window.
func (a *darwinPrefixAssembler) bytes() []byte {
	if len(a.ranges) == 0 || a.ranges[0].lo != 0 {
		return nil
	}
	return a.buffer[:a.ranges[0].hi:a.ranges[0].hi]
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
	tags.AlertDescription = parseDarwinTLSAlert(prefix)
	stack.Application = classifyDarwinApplication(prefix)
	return stack, tags
}

func classifyDarwinApplication(prefix []byte) protocols.ProtocolType {
	upper := bytes.ToUpper(prefix)
	if bytes.HasPrefix(prefix, []byte("PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n")) ||
		(bytes.HasPrefix(upper, []byte("HTTP/1.1 101")) &&
			bytes.Contains(upper, []byte("UPGRADE: H2C"))) {
		return protocols.HTTP2
	}
	if isDarwinHTTPPrefix(upper) {
		return protocols.HTTP
	}
	return protocols.Unknown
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

// tlsAlertLength is the length of a record header and a plaintext alert's level and description.
const tlsAlertLength = tlsRecordHeaderLength + 2

// parseDarwinTLSAlert returns the description of a fatal plaintext alert that opens a direction's prefix, or 0. As
// the first record from that side, it precedes any ServerHello. An encrypted alert is longer than two bytes.
func parseDarwinTLSAlert(data []byte) uint8 {
	if len(data) < tlsAlertLength || data[0] != tlsAlertRecord || data[1] != 3 || binary.BigEndian.Uint16(data[3:5]) != 2 {
		return 0
	}
	if data[5] != tlsAlertLevelFatal {
		return 0
	}
	return data[6]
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
	// need is the lowest data length a field cut short needs, or 0 when none was.
	need int
}

func (r *darwinHelloReader) read(offset, size, end int) ([]byte, darwinHelloStatus) {
	if offset+size > end {
		return nil, darwinHelloMalformed
	}
	if offset+size > len(r.data) {
		if r.need == 0 || offset+size < r.need {
			r.need = offset + size
		}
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
	tags, _, ok := parseDarwinTLSHello(data)
	return tags, ok
}

// parseDarwinTLSHello is parseDarwinTLSHandshake that also returns the data length the parse stopped short of, or 0
// when it needed no more bytes.
func parseDarwinTLSHello(data []byte) (tlstags.Tags, int, bool) {
	handshakeType, helloEnd, ok := darwinTLSHelloHeader(data)
	if !ok {
		return tlstags.Tags{}, 0, false
	}
	reader := darwinHelloReader{data: data}
	offset := tlsRecordHeaderLength + tlsHelloHeaderLength
	var tags tlstags.Tags
	if handshakeType == tlsClientHello {
		tags = reader.parseClientHello(offset, helloEnd)
	} else {
		tags = reader.parseServerHello(offset, helloEnd)
	}
	return tags, reader.need, true
}

// tlsHelloFixedLength is the length of the record and hello headers and the hello fields up to the session_id length.
const tlsHelloFixedLength = tlsRecordHeaderLength + tlsHelloHeaderLength + 2 + 32 + 1

// darwinTLSHelloHeader checks that data starts with a handshake record holding a ClientHello or ServerHello, and
// returns its type and where it ends in data.
func darwinTLSHelloHeader(data []byte) (byte, int, bool) {
	if len(data) < tlsHelloFixedLength || data[0] != tlsHandshakeRecord {
		return 0, 0, false
	}
	// The whole record isn't required, so its version, length and hello version guard against data that only starts
	// like a handshake record.
	recordLength := int(binary.BigEndian.Uint16(data[3:5]))
	if !isValidDarwinTLSVersion(binary.BigEndian.Uint16(data[1:3])) || recordLength > tlsMaxRecordLength ||
		!isValidDarwinTLSVersion(binary.BigEndian.Uint16(data[9:11])) {
		return 0, 0, false
	}
	handshakeType := data[5]
	handshakeLength := int(data[6])<<16 | int(data[7])<<8 | int(data[8])
	if handshakeType != tlsClientHello && handshakeType != tlsServerHello {
		return 0, 0, false
	}
	// A hello split across records has a record header in the middle of it.
	if handshakeLength < tlsMinHelloLength || handshakeLength+tlsHelloHeaderLength > recordLength {
		return 0, 0, false
	}
	if sessionLength := int(data[tlsHelloFixedLength-1]); sessionLength > tlsMaxSessionLength || handshakeLength < tlsMinHelloLength+sessionLength {
		return 0, 0, false
	}
	return handshakeType, tlsRecordHeaderLength + tlsHelloHeaderLength + handshakeLength, true
}

// skipFixedFields skips the version, the random and the session_id of a hello at offset, and returns the version.
func (r *darwinHelloReader) skipFixedFields(offset *int, helloEnd int) (uint16, darwinHelloStatus) {
	field, status := r.read(*offset, 2+32+1, helloEnd)
	if status != darwinHelloParsed {
		return 0, status
	}
	version := binary.BigEndian.Uint16(field)
	*offset += len(field) + int(field[len(field)-1])
	return version, darwinHelloParsed
}

// skipVector skips a vector with a lengthSize-byte length at offset.
func (r *darwinHelloReader) skipVector(offset *int, lengthSize, end int) (int, darwinHelloStatus) {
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
func (r *darwinHelloReader) walkExtensions(offset, helloEnd int, clientHello bool) (supportedVersions, keyShare darwinExtension, status darwinHelloStatus) {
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
func (r *darwinHelloReader) parseClientHello(offset, helloEnd int) tlstags.Tags {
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
func (r *darwinHelloReader) parseServerHello(offset, helloEnd int) tlstags.Tags {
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
