// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build (linux && bpf) || darwin

package ebpfless

import (
	"bytes"
	"time"

	"github.com/google/gopacket/layers"

	"github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	telemetryimpl "github.com/DataDog/datadog-agent/comp/core/telemetry/impl"
	"github.com/DataDog/datadog-agent/pkg/network"
	"github.com/DataDog/datadog-agent/pkg/network/filter"
	"github.com/DataDog/datadog-agent/pkg/network/protocols"
	tlstags "github.com/DataDog/datadog-agent/pkg/network/protocols/tls"
)

const (
	// tlsPrefixLimit is the number of bytes of each direction kept to find its hello. It holds a ClientHello with a
	// post-quantum key share, about 1.5KB, with room to spare.
	tlsPrefixLimit = 4096
	// maxTLSInspections is the number of connections whose handshake is inspected at once
	maxTLSInspections = 4096
	// tlsPlaintextSegments is the number of segments of a connection skipped before its first TLS records, which
	// covers the plaintext exchanges that precede TLS in protocols such as HTTP CONNECT, PostgreSQL, and MySQL
	tlsPlaintextSegments = 4
	// tlsMaxSegments is the number of payload segments of a connection inspected before giving up
	tlsMaxSegments = 64
	// tlsInspectionTimeoutNs is how long a connection's handshake is inspected before giving up
	tlsInspectionTimeoutNs = uint64(10 * time.Second)
	// tlsPlaintextTimeoutNs is how long a connection that sent only plaintext is inspected after its last plaintext
	// segment. The ClientHello follows the answer to a plaintext preamble at once.
	tlsPlaintextTimeoutNs = uint64(2 * time.Second)
	// tlsCleanupIntervalNs is the least time between two sweeps of the expired inspections when there are too many
	tlsCleanupIntervalNs = uint64(time.Second)
)

var tlsTelemetry = struct {
	droppedInspections telemetry.Counter
	hellos             telemetry.Counter
	alerts             telemetry.Counter
	expiredInspections telemetry.Counter
}{
	droppedInspections: telemetryimpl.GetCompatComponent().NewCounter(ebpflessModuleName, "tls_dropped_inspections", nil, "Counter measuring the TCP connections whose TLS handshake was not inspected because too many handshakes were inspected at once"),
	hellos:             telemetryimpl.GetCompatComponent().NewCounter(ebpflessModuleName, "tls_hellos", nil, "Counter measuring the TLS ClientHellos and ServerHellos parsed"),
	alerts:             telemetryimpl.GetCompatComponent().NewCounter(ebpflessModuleName, "tls_alerts", nil, "Counter measuring the fatal TLS alerts seen before a ServerHello"),
	expiredInspections: telemetryimpl.GetCompatComponent().NewCounter(ebpflessModuleName, "tls_expired_inspections", nil, "Counter measuring the TCP connections whose TLS handshake inspection timed out"),
}

// tlsResult is what the inspection of a connection found. It is kept in the connection's TCP state, since the
// ConnectionStats of a connection not yet established is discarded after each packet.
type tlsResult struct {
	found bool
	tags  tlstags.Tags
	// synSeq and synPktType identify the SYN that started the inspection, so that its retransmission after the
	// inspection ended keeps the tags
	synSeq     uint32
	synPktType uint8
	synSeen    bool
}

// apply sets conn's TLS encryption and tags from the inspection, clearing any left by an earlier connection on the
// tuple
func (r *tlsResult) apply(conn *network.ConnectionStats) {
	if r.found {
		conn.ProtocolStack.Encryption = protocols.TLS
		conn.TLSTags = r.tags
	} else if conn.ProtocolStack.Encryption == protocols.TLS {
		conn.ProtocolStack.Encryption = protocols.Unknown
		conn.TLSTags = tlstags.Tags{}
	}
}

// tlsStream follows the TLS records at the start of one direction of a connection
type tlsStream struct {
	// start is the sequence number of the first TLS record, set from the SYN and moved past any plaintext segment
	start uint32
	// isn is the initial sequence number of the direction, from its SYN
	isn     uint32
	started bool
	// anchored is set once a segment starting with a TLS record header was seen at start
	anchored bool
	prefix   PrefixAssembler
	// offset is the number of bytes of the prefix walked so far, which end at a record boundary
	offset   int
	sawHello bool
	done     bool
}

func (s *tlsStream) finish() {
	s.done = true
	s.prefix = PrefixAssembler{}
}

// tlsInspector extracts the TLS tags of a connection from its handshake, in the same way as the eBPF socket filter:
// the hellos' tags, and the first fatal alert sent before a ServerHello.
type tlsInspector struct {
	outgoing, incoming tlsStream
	sawClientHello     bool
	sawServerHello     bool
	createdNs          uint64
	lastPlaintextNs    uint64
	segments           int
	plaintext          int
}

// expired returns whether the inspection has taken too long at timestampNs: tlsInspectionTimeoutNs since the SYN, or
// for a connection that sent only plaintext, tlsPlaintextTimeoutNs since its last plaintext segment
func (i *tlsInspector) expired(timestampNs uint64) bool {
	if i.createdNs+tlsInspectionTimeoutNs <= timestampNs {
		return true
	}
	return i.plaintext > 0 && !i.outgoing.anchored && !i.incoming.anchored &&
		i.lastPlaintextNs+tlsPlaintextTimeoutNs <= timestampNs
}

func (i *tlsInspector) stream(pktType uint8) *tlsStream {
	if pktType == filter.PacketOutgoing {
		return &i.outgoing
	}
	return &i.incoming
}

// done returns whether there is nothing left to find: both hellos or an alert were seen, or a direction ended
// without its hello, or the inspection took too long
func (i *tlsInspector) done(res *tlsResult) bool {
	return (i.outgoing.done && !i.outgoing.sawHello) ||
		(i.incoming.done && !i.incoming.sawHello) ||
		(i.outgoing.done && i.incoming.done) ||
		(i.sawClientHello && i.sawServerHello) ||
		res.tags.AlertDescription != 0 ||
		i.segments >= tlsMaxSegments
}

// walk parses the complete records of s that it has not walked yet.
func (i *tlsInspector) walk(res *tlsResult, s *tlsStream) {
	data := s.prefix.BytesFrom(s.start)
	for !s.done && s.offset < len(data) {
		record := data[s.offset:]
		if len(record) < tlstags.RecordHeaderLength {
			break
		}
		// every TLS version since SSL 3.0 has major version 3
		if record[1] != 3 {
			s.finish()
			return
		}
		switch record[0] {
		case tlstags.ContentTypeHandshake:
			if tags, ok := tlstags.ParseHello(record); ok {
				s.sawHello = true
				i.addHello(res, tags)
			}
		case tlstags.ContentTypeAlert:
			i.addAlert(res, record)
		default:
			// the handshake messages that matter come before any other record
			s.finish()
			return
		}
		// the stream starts with TLS records, even if a segment stored early held its first one
		s.anchored = true
		length, _ := tlstags.RecordLength(record)
		if length > len(record) {
			break
		}
		s.offset += length
	}
	if !s.done && (s.prefix.Truncated() || len(data) >= tlsPrefixLimit) {
		// the next record will never be complete, as the bytes past the window aren't kept
		s.finish()
	}
}

func (i *tlsInspector) addHello(res *tlsResult, tags tlstags.Tags) {
	// a hello is parsed again until its record is complete
	if tags.ChosenVersion != 0 || tags.CipherSuite != 0 {
		if i.sawServerHello {
			return
		}
		i.sawServerHello = true
	} else {
		if i.sawClientHello {
			return
		}
		i.sawClientHello = true
	}
	tlsTelemetry.hellos.Inc()
	res.found = true
	res.tags.MergeWith(tags)
}

// addAlert records the alert at the start of record if it is the first fatal alert of a TLS connection before any
// ServerHello, which is how a server rejects a ClientHello.
func (i *tlsInspector) addAlert(res *tlsResult, record []byte) {
	if !res.found || i.sawServerHello || res.tags.AlertDescription != 0 {
		return
	}
	if description, ok := tlstags.ParseAlert(record); ok {
		tlsTelemetry.alerts.Inc()
		res.tags.AlertDescription = description
	}
}

// isRecordStart returns whether payload can start the header of a handshake or alert record. A 1-byte segment, which
// some clients send to split the ClientHello, can't be ruled out.
func isRecordStart(payload []byte) bool {
	if len(payload) == 0 || (payload[0] != tlstags.ContentTypeHandshake && payload[0] != tlstags.ContentTypeAlert) {
		return false
	}
	// every TLS version since SSL 3.0 has major version 3
	return len(payload) == 1 || payload[1] == 3
}

// skipPlaintext moves the start of s past the plaintext segment at it, and returns false if that ends the stream
func (i *tlsInspector) skipPlaintext(s *tlsStream, payload []byte, timestampNs uint64) bool {
	i.plaintext++
	i.lastPlaintextNs = timestampNs
	if i.plaintext > tlsPlaintextSegments || isPlaintextNoTLS(payload) {
		s.finish()
		return false
	}
	s.start += uint32(len(payload))
	// plaintext before start isn't stored, so the stored segments that end before it would leave a gap
	s.prefix.DropBefore(s.start)
	return true
}

// plaintextNoTLS lists the starts of plaintext segments that TLS never follows: HTTP/1 requests other than CONNECT,
// and the HTTP/2 prior-knowledge preface
var plaintextNoTLS = [][]byte{
	[]byte("GET "), []byte("POST "), []byte("PUT "), []byte("DELETE "), []byte("HEAD "), []byte("OPTIONS "),
	[]byte("PATCH "), []byte("TRACE "), []byte("PRI * HTTP/2.0"),
}

func isPlaintextNoTLS(payload []byte) bool {
	for _, prefix := range plaintextNoTLS {
		if bytes.HasPrefix(payload, prefix) {
			return true
		}
	}
	return false
}

// inspectTLS follows the TLS handshake of a connection whose state is stored, and records its tags in res.
// payloadLen is the length of the segment's payload on the wire, which can be longer than the captured tcp.Payload.
func (t *TCPProcessor) inspectTLS(res *tlsResult, tuple PCAPTuple, pktType uint8, tcp *layers.TCP, payloadLen uint16, timestampNs uint64) {
	if t.maxTLSInspections == 0 {
		return
	}
	inspector := t.tlsInspectors[tuple]
	seq := tcp.Seq
	if tcp.SYN {
		if inspector != nil && !tcp.ACK {
			// unless it retransmits the SYN that started the inspection, a SYN starts a new connection on the tuple,
			// whose predecessor's close was missed
			if s := inspector.stream(pktType); !s.started || s.isn != tcp.Seq {
				delete(t.tlsInspectors, tuple)
				inspector = nil
			}
		}
		if inspector == nil {
			// a SYN-ACK whose SYN was not inspected starts nothing, since the peer's start is unknown
			if tcp.ACK {
				return
			}
			// a retransmission of the SYN of a connection whose inspection ended
			if res.synSeen && res.synSeq == tcp.Seq && res.synPktType == pktType {
				return
			}
			// a new connection on the tuple: forget what an earlier one found
			*res = tlsResult{}
			inspector = &tlsInspector{createdNs: timestampNs}
			if len(t.tlsInspectors) >= t.maxTLSInspections && timestampNs >= t.tlsCleanupNs+tlsCleanupIntervalNs {
				t.cleanupTLSInspectors(timestampNs)
			}
			if !WriteMapWithSizeLimit(t.tlsInspectors, tuple, inspector, t.maxTLSInspections) {
				// a retransmission of this SYN can try again
				tlsTelemetry.droppedInspections.Inc()
				return
			}
			res.synSeq, res.synPktType, res.synSeen = tcp.Seq, pktType, true
		}
		s := inspector.stream(pktType)
		if !s.started {
			s.isn, s.start, s.started = tcp.Seq, tcp.Seq+1, true
			s.prefix.Limit = tlsPrefixLimit
		}
		// the payload of a SYN (TCP Fast Open) starts after it
		seq++
	}
	if inspector == nil || len(tcp.Payload) == 0 {
		return
	}
	s := inspector.stream(pktType)
	if !s.started || s.done {
		return
	}
	inspector.segments++
	payload := tcp.Payload
	if IsSeqBefore(seq, s.start) {
		// a retransmission of data before start
		skip := s.start - seq
		if skip >= uint32(len(payload)) {
			return
		}
		seq, payload = s.start, payload[skip:]
	}
	switch {
	case len(tcp.Payload) < int(payloadLen):
		// the capture truncated the segment, so the stream has a gap from here on
		s.finish()
	case !s.anchored && seq == s.start && !isRecordStart(payload):
		// plaintext before TLS, or not TLS at all, which is most connections: skip copying it
		if !inspector.skipPlaintext(s, payload, timestampNs) {
			break
		}
		// segments stored early can continue the plaintext, or start the TLS records
		for {
			stored, ok := s.prefix.SegmentAt(s.start)
			if !ok || isRecordStart(stored) || !inspector.skipPlaintext(s, stored, timestampNs) {
				break
			}
		}
		if !s.done {
			inspector.walk(res, s)
		}
	default:
		if seq == s.start {
			s.anchored = true
		}
		// keep only the bytes within tlsPrefixLimit of start, so segments that arrive early can't crowd it out
		if offset := seq - s.start; offset < tlsPrefixLimit {
			payload = payload[:min(len(payload), tlsPrefixLimit-int(offset))]
			if s.prefix.Add(seq, payload) {
				inspector.walk(res, s)
			} else if s.prefix.Truncated() {
				s.finish()
			}
		}
	}
	if inspector.done(res) {
		delete(t.tlsInspectors, tuple)
	}
}

// cleanupTLSInspectors stops inspecting the handshakes that took too long
func (t *TCPProcessor) cleanupTLSInspectors(timestampNs uint64) {
	t.tlsCleanupNs = timestampNs
	for tuple, inspector := range t.tlsInspectors {
		if inspector.expired(timestampNs) {
			delete(t.tlsInspectors, tuple)
			tlsTelemetry.expiredInspections.Inc()
		}
	}
}
