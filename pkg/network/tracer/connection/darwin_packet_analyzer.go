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
	"math"
	"slices"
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
	darwinCloseLimit          = darwinPrefixLimit + darwinReorderLimit
	tlsChangeCipherSpecRecord = 20
	tlsAlertRecord            = 21
	tlsHandshakeRecord        = 22
	tlsApplicationData        = 23
	// A plaintext alert holds level(1) and description(1). Encrypted alerts are longer.
	tlsAlertLength       = 2
	tlsAlertLevelFatal   = 2
	tlsClientHello       = 1
	tlsServerHello       = 2
	tlsServerKeyExchange = 12
	tlsServerHelloDone   = 14
	tlsNamedCurve        = 3
	tlsSupportedGroups   = 10
	tlsSupportedVersion  = 43
	tlsKeyShare          = 51
	// Largest TLSCiphertext fragment (RFC 5246 Section 6.2.3)
	tlsMaxCiphertextLength = 1<<14 + 2048
)

// ECParameters curve types for explicit curves, and the NamedCurve code points that stand for them (RFC 8422
// Section 5.1.1)
const (
	tlsExplicitPrimeCurve           = 1
	tlsExplicitChar2Curve           = 2
	tlsArbitraryExplicitPrimeCurves = 0xFF01
	tlsArbitraryExplicitChar2Curves = 0xFF02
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
// fills the window, since tags are published only once settled. After a TLS 1.0 to 1.2 ServerHello, parsing goes on
// until the walk to the ServerKeyExchange is done. Otherwise the application checks run until the application is known, at most
// darwinSegmentLimit times.
func (s *darwinPacketFlowState) classify(prefix *darwinPrefixAssembler, c *darwinPrefixClassifier) {
	if c.start != prefix.start {
		c.start, c.seen, c.parsed, c.need, c.settled = prefix.start, 0, 0, 0, false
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
		helloSeen := len(data) >= helloEnd
		reached := c.need > 0 && len(data) >= c.need
		if !full && !reached && !(helloSeen && c.parsed < helloEnd) && c.parsed > 0 && len(data) < 2*c.parsed {
			return
		}
		c.parsed = len(data)
		c.runs++
		s.classifyCount++
		tags, need, _ := parseDarwinTLSHello(data)
		c.need = need
		c.settled = full || (helloSeen && need == 0)
		s.protocolStack.MergeWith(protocols.Stack{Encryption: protocols.TLS})
		s.tlsTags.MergeWith(tags)
		return
	}

	if data[0] == tlsAlertRecord {
		// An alert record that opens this direction isn't an application protocol: applyAlert reads it.
		if len(data) < tlsRecordHeaderLength+tlsAlertLength {
			return
		}
		c.settled = true
		c.runs++
		s.classifyCount++
		return
	}

	if version, ok := darwinTLSRecordVersion(data); ok {
		// An application data record that opens this direction shows the version of a TLS 1.0 or 1.1 connection whose
		// handshake was not captured. MergeWith keeps a version that a hello already set.
		c.settled = true
		c.runs++
		s.classifyCount++
		s.protocolStack.MergeWith(protocols.Stack{Encryption: protocols.TLS})
		s.tlsTags.MergeWith(tlstags.Tags{ChosenVersion: version})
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

// applyAlert tags the first plaintext fatal alert that either direction's prefix holds, once the flow is TLS. The walk
// needs the version the server chose, which is in the other direction's prefix.
func (s *darwinPacketFlowState) applyAlert() {
	if s.protocolStack.Encryption != protocols.TLS || s.tlsTags.AlertDescription != 0 {
		return
	}
	version := s.tlsTags.ChosenVersion
	s.tlsTags.AlertDescription = cmp.Or(darwinTLSAlert(s.outgoingPrefix.bytes(), version), darwinTLSAlert(s.incomingPrefix.bytes(), version))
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
	// The ranges are sorted and neither overlap nor touch, so those added touches are ranges[first:last].
	first := 0
	for first < len(a.ranges) && a.ranges[first].hi < added.lo {
		first++
	}
	last := first
	for last < len(a.ranges) && a.ranges[last].lo <= added.hi {
		last++
	}
	if first < last {
		added.lo, added.hi = min(added.lo, a.ranges[first].lo), max(added.hi, a.ranges[last-1].hi)
		a.ranges[first] = added
		a.ranges = slices.Delete(a.ranges, first+1, last)
	} else {
		a.ranges = slices.Insert(a.ranges, first, added)
	}
	if len(a.ranges) > darwinSegmentLimit {
		a.ranges = a.ranges[:darwinSegmentLimit]
		a.truncated = true
	}
	return first < darwinSegmentLimit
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
	} else if version, ok := darwinTLSRecordVersion(prefix); ok {
		// MergeWith keeps a version that a hello already set.
		stack.Encryption = protocols.TLS
		tags.ChosenVersion = version
	}
	tags.AlertDescription = darwinTLSAlert(prefix, tags.ChosenVersion)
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

// darwinHelloStatus is the outcome of parsing a ClientHello or ServerHello.
type darwinHelloStatus uint8

const (
	// darwinHelloParsed: parsed to the end of the hello.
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
// when it needed no more bytes. After a TLS 1.0 to 1.2 ServerHello, that includes the walk to the ServerKeyExchange.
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
		if reader.need == 0 && hasDarwinServerKeyExchange(tags.ChosenVersion) {
			reader.need = parseDarwinServerKeyExchange(data, &tags)
		}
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

// darwinHelloExtensions are the extensions found by walkExtensions.
type darwinHelloExtensions struct {
	supportedVersions, keyShare, supportedGroups darwinExtension
}

// walkExtensions walks the extensions of a hello from the extensions length at offset, and returns where
// supported_versions, key_share and, in a ClientHello, supported_groups are. The walk is bounded by the hello length,
// so unlike the eBPF parser it needs no limit on the number of extensions, and an extension listed after many others is
// still found. The extensions found before the walk stops are returned whatever the status.
func (r *darwinHelloReader) walkExtensions(offset, helloEnd int, clientHello bool) (extensions darwinHelloExtensions, status darwinHelloStatus) {
	length, status := r.skipVector(&offset, 2, helloEnd)
	if status != darwinHelloParsed {
		return extensions, status
	}
	extensionsEnd := offset
	for offset -= length; offset < extensionsEnd; {
		header, status := r.read(offset, 4, extensionsEnd)
		if status != darwinHelloParsed {
			return extensions, status
		}
		extension := darwinExtension{start: offset + 4, end: offset + 4 + int(binary.BigEndian.Uint16(header[2:]))}
		if extension.end > extensionsEnd {
			return extensions, darwinHelloMalformed
		}
		offset = extension.end
		switch binary.BigEndian.Uint16(header) {
		case tlsSupportedVersion:
			extensions.supportedVersions = extension
		case tlsKeyShare:
			extensions.keyShare = extension
		case tlsSupportedGroups:
			if clientHello {
				extensions.supportedGroups = extension
			}
		}
	}
	return extensions, darwinHelloParsed
}

// parseClientHello returns the versions a ClientHello offers. When supported_versions is present it lists them and the
// legacy version must be ignored (RFC 8446 Section 4.2.1): TLS 1.3 clients set it to TLS 1.2 whatever they offer. So
// the offered versions are published only once supported_versions has been read, or is known to be absent. The
// post-quantum groups offered are published once supported_groups has been read whole.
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
	extensions, walkStatus := r.walkExtensions(offset, helloEnd, true)
	if walkStatus == darwinHelloMalformed {
		return tlstags.Tags{}
	}
	tags := tlstags.Tags{OfferedPQGroups: r.offeredPQGroups(extensions.supportedGroups)}
	supportedVersions := extensions.supportedVersions
	if !supportedVersions.found() {
		// supported_versions can still be in the bytes the walk didn't reach.
		if walkStatus == darwinHelloParsed {
			tags.OfferedVersions = offeredDarwinTLSVersion(legacyVersion)
		}
		return tags
	}

	// A one-byte list length, then at least one version
	field, status := r.read(supportedVersions.start, 1, supportedVersions.end)
	if status == darwinHelloMalformed {
		return tlstags.Tags{}
	}
	if status != darwinHelloParsed {
		return tags
	}
	length := int(field[0])
	if length < 2 || length%2 != 0 || supportedVersions.start+1+length != supportedVersions.end {
		return tlstags.Tags{}
	}
	list, status := r.read(supportedVersions.start+1, length, supportedVersions.end)
	if status != darwinHelloParsed {
		return tags
	}
	for pos := 0; pos < len(list); pos += 2 {
		tags.OfferedVersions |= offeredDarwinTLSVersion(binary.BigEndian.Uint16(list[pos:]))
	}
	return tags
}

// darwinMaxSupportedGroups is the number of supported_groups entries read, as eBPF's MAX_SUPPORTED_GROUPS.
const darwinMaxSupportedGroups = 16

// offeredPQGroups returns the post-quantum and hybrid groups among the first darwinMaxSupportedGroups entries of a
// ClientHello supported_groups extension, as tlstags.OfferedPQGroup* bits, or 0 if the extension is absent, malformed
// or those entries are not all read yet.
func (r *darwinHelloReader) offeredPQGroups(supportedGroups darwinExtension) uint8 {
	if !supportedGroups.found() {
		return 0
	}
	header, status := r.read(supportedGroups.start, 2, supportedGroups.end)
	if status != darwinHelloParsed {
		return 0
	}
	length := int(binary.BigEndian.Uint16(header))
	if supportedGroups.start+2+length != supportedGroups.end || length%2 != 0 {
		return 0
	}
	list, status := r.read(supportedGroups.start+2, min(length, 2*darwinMaxSupportedGroups), supportedGroups.end)
	if status != darwinHelloParsed {
		return 0
	}
	var groups uint8
	for pos := 0; pos < len(list); pos += 2 {
		groups |= tlstags.OfferedPQGroupBit(binary.BigEndian.Uint16(list[pos:]))
	}
	return groups
}

// parseServerHello returns the version, cipher suite and key exchange group a ServerHello chose. The cipher suite and
// the group are published once read. In TLS 1.3 the legacy version is TLS 1.2 and the chosen one is in
// supported_versions, so the legacy version is published only once supported_versions is known to be absent. A hello
// found malformed in the bytes reassembled so far publishes nothing, but tags published from an earlier, shorter prefix
// stay merged into the flow.
func (r *darwinHelloReader) parseServerHello(offset, helloEnd int) tlstags.Tags {
	legacyVersion, status := r.skipFixedFields(&offset, helloEnd)
	// TLS 1.3 sets legacy_version to TLS 1.2 (RFC 8446 Section 4.1.3).
	if status != darwinHelloParsed || legacyVersion == tls.VersionTLS13 {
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

	extensions, walkStatus := r.walkExtensions(offset, helloEnd, false)
	supportedVersions, keyShare := extensions.supportedVersions, extensions.keyShare
	if walkStatus == darwinHelloMalformed {
		return tlstags.Tags{}
	}
	// Like the socket filter, only a TLS 1.2 legacy version can have its version or group in the extensions.
	if legacyVersion != tls.VersionTLS12 {
		if walkStatus == darwinHelloParsed {
			tags.ChosenVersion = legacyVersion
		}
		return tags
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
			// A ServerHello can only select TLS 1.3 here (RFC 8446 Section 4.2.1).
			if binary.BigEndian.Uint16(version) != tls.VersionTLS13 {
				return tlstags.Tags{}
			}
			tags.ChosenVersion = tls.VersionTLS13
		}
	} else if walkStatus == darwinHelloParsed {
		tags.ChosenVersion = legacyVersion
	}
	return tags
}

// isValidDarwinTLSVersion reports whether version is SSL 3.0 through TLS 1.3. SSL 2.0 (0x0002) has its own record
// format, so a TLS record never carries it.
func isValidDarwinTLSVersion(version uint16) bool {
	return offeredDarwinTLSVersion(version) != 0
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

// hasDarwinServerKeyExchange reports whether a ServerHello for version can be followed by a ServerKeyExchange that
// parseDarwinServerKeyExchange reads. TLS 1.0 to 1.2 lay out the ECDHE and DHE parameters the same way (RFC 2246 Section
// 7.4.3, RFC 4346 Section 7.4.3, RFC 5246 Section 7.4.3, RFC 8422 Section 5.4); only the signature after them differs,
// as TLS 1.2 adds its algorithm. SSL 3.0 is left out, and TLS 1.3 has no ServerKeyExchange.
func hasDarwinServerKeyExchange(version uint16) bool {
	return version >= tls.VersionTLS10 && version <= tls.VersionTLS12
}

type darwinKeyExchange uint8

const (
	darwinKeyExchangeOther darwinKeyExchange = iota
	darwinKeyExchangeDHE
	darwinKeyExchangeECDHE
)

// darwinTLSKeyExchange returns the ServerKeyExchange format of a cipher suite. PSK suites prefix the parameters with
// an identity hint and count as other.
func darwinTLSKeyExchange(cipherSuite uint16) darwinKeyExchange {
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

// parseDarwinServerKeyExchange walks the handshake messages after a TLS 1.0 to 1.2 ServerHello at the start of data to
// the ServerKeyExchange (RFC 5246 Section 7.4.3, RFC 8422 Section 5.4). It records the ECDHE named curve or the DHE prime
// size, and leaves tags unchanged when the message is not complete within data. It returns an estimate of the data
// length the walk needs to go on, or 0 when it is done.
func parseDarwinServerKeyExchange(data []byte, tags *tlstags.Tags) int {
	kind := darwinTLSKeyExchange(tags.CipherSuite)
	if kind == darwinKeyExchangeOther {
		return 0
	}
	stream, headers, more := darwinHandshakeStream(data)
	// need maps a stream length to a data length. It can fall short by the headers of records not yet seen, which
	// only costs another walk.
	need := func(streamLength int) int {
		if !more {
			return 0
		}
		return max(streamLength+headers*tlsRecordHeaderLength, len(data)+1)
	}
	for offset := 0; ; {
		if offset+4 > len(stream) {
			return need(offset + 4)
		}
		typ := stream[offset]
		length := int(stream[offset+1])<<16 | int(stream[offset+2])<<8 | int(stream[offset+3])
		offset += 4
		if typ == tlsServerHelloDone {
			return 0
		}
		if offset+length > len(stream) {
			return need(offset + length)
		}
		if typ == tlsServerKeyExchange {
			parseDarwinServerKeyExchangeParams(kind, stream[offset:offset+length], tags)
			return 0
		}
		offset += length
	}
}

func parseDarwinServerKeyExchangeParams(kind darwinKeyExchange, body []byte, tags *tlstags.Tags) {
	switch kind {
	case darwinKeyExchangeECDHE:
		if len(body) < 4 {
			return
		}
		switch body[0] {
		case tlsNamedCurve:
			// curve_type, named curve, then a non-empty public point
			if len(body) < 5 || body[3] == 0 || 4+int(body[3]) > len(body) {
				return
			}
			tags.KeyExchangeGroup = binary.BigEndian.Uint16(body[1:3])
		// Explicit curves get the NamedCurve code points that stand for them (RFC 8422 Section 5.1.1), as on Linux.
		case tlsExplicitPrimeCurve:
			tags.KeyExchangeGroup = tlsArbitraryExplicitPrimeCurves
		case tlsExplicitChar2Curve:
			tags.KeyExchangeGroup = tlsArbitraryExplicitChar2Curves
		}
	case darwinKeyExchangeDHE:
		if len(body) < 2 {
			return
		}
		length := int(binary.BigEndian.Uint16(body[:2]))
		if 2+length > len(body) {
			return
		}
		// As parse_server_key_exchange computes it on Linux, which keeps it in a byte of 64-bit units: 8 times the
		// byte length without a leading zero byte, rounded down to a multiple of 64. A prime under 64 bits, or over
		// 255 units, is left unknown.
		prime := body[2 : 2+length]
		if len(prime) > 0 && prime[0] == 0 {
			prime = prime[1:]
		}
		if units := len(prime) / 8; units > 0 && units <= math.MaxUint8 {
			tags.DHEPrimeBits = uint16(units * 64)
		}
	}
}

// darwinHandshakeStream joins the bodies of the leading handshake records, so messages can span records and records
// can hold several messages. The last record may be cut short. It also returns the number of record headers read,
// and whether the records may go on past data.
func darwinHandshakeStream(data []byte) (stream []byte, headers int, more bool) {
	for len(data) >= tlsRecordHeaderLength && data[0] == tlsHandshakeRecord {
		length := int(binary.BigEndian.Uint16(data[3:5]))
		data = data[tlsRecordHeaderLength:]
		headers++
		if length > len(data) {
			return append(stream, data...), headers, true
		}
		stream = append(stream, data[:length]...)
		data = data[length:]
	}
	return stream, headers, len(data) == 0 || (data[0] == tlsHandshakeRecord && len(data) < tlsRecordHeaderLength)
}
