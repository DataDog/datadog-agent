// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build (linux && bpf) || darwin

package ebpfless

import (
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
)

var tlsTelemetry = struct {
	droppedInspections telemetry.Counter
	hellos             telemetry.Counter
	alerts             telemetry.Counter
}{
	droppedInspections: telemetryimpl.GetCompatComponent().NewCounter(ebpflessModuleName, "tls_dropped_inspections", nil, "Counter measuring the TCP connections whose TLS handshake was not inspected because too many handshakes were inspected at once"),
	hellos:             telemetryimpl.GetCompatComponent().NewCounter(ebpflessModuleName, "tls_hellos", nil, "Counter measuring the TLS ClientHellos and ServerHellos parsed"),
	alerts:             telemetryimpl.GetCompatComponent().NewCounter(ebpflessModuleName, "tls_alerts", nil, "Counter measuring the fatal TLS alerts seen before a ServerHello"),
}

// tlsStream follows the TLS records at the start of one direction of a connection
type tlsStream struct {
	// start is the sequence number of the first payload byte, set from the SYN
	start   uint32
	started bool
	prefix  PrefixAssembler
	// offset is the number of bytes of the prefix walked so far, which end at a record boundary
	offset int
	done   bool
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
}

func (i *tlsInspector) stream(pktType uint8) *tlsStream {
	if pktType == filter.PacketOutgoing {
		return &i.outgoing
	}
	return &i.incoming
}

// done returns whether there is nothing left to find
func (i *tlsInspector) done(conn *network.ConnectionStats) bool {
	return (i.outgoing.done && i.incoming.done) ||
		(i.sawClientHello && i.sawServerHello) ||
		conn.TLSTags.AlertDescription != 0
}

// walk parses the complete records of s that it has not walked yet.
func (i *tlsInspector) walk(conn *network.ConnectionStats, s *tlsStream) {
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
				i.addHello(conn, tags)
			}
		case tlstags.ContentTypeAlert:
			i.addAlert(conn, record)
		default:
			// the handshake messages that matter come before any other record
			s.finish()
			return
		}
		length, _ := tlstags.RecordLength(record)
		if length > len(record) {
			break
		}
		s.offset += length
	}
	if !s.done && s.prefix.Truncated() {
		// the next record will never be complete
		s.finish()
	}
}

func (i *tlsInspector) addHello(conn *network.ConnectionStats, tags tlstags.Tags) {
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
	conn.ProtocolStack.Encryption = protocols.TLS
	conn.TLSTags.MergeWith(tags)
}

// addAlert records the alert at the start of record if it is the first fatal alert of a TLS connection before any
// ServerHello, which is how a server rejects a ClientHello.
func (i *tlsInspector) addAlert(conn *network.ConnectionStats, record []byte) {
	if conn.ProtocolStack.Encryption != protocols.TLS || i.sawServerHello || conn.TLSTags.AlertDescription != 0 {
		return
	}
	if description, ok := tlstags.ParseAlert(record); ok {
		tlsTelemetry.alerts.Inc()
		conn.TLSTags.AlertDescription = description
	}
}

// inspectTLS follows the TLS handshake of a connection whose state is stored, and adds its tags to conn.
// payloadLen is the length of the segment's payload on the wire, which can be longer than the captured tcp.Payload.
func (t *TCPProcessor) inspectTLS(conn *network.ConnectionStats, tuple PCAPTuple, pktType uint8, tcp *layers.TCP, payloadLen uint16) {
	inspector := t.tlsInspectors[tuple]
	if tcp.SYN {
		if inspector == nil {
			inspector = &tlsInspector{}
			if !WriteMapWithSizeLimit(t.tlsInspectors, tuple, inspector, maxTLSInspections) {
				tlsTelemetry.droppedInspections.Inc()
				return
			}
		}
		s := inspector.stream(pktType)
		if !s.started {
			s.start, s.started = tcp.Seq+1, true
			s.prefix.Limit = tlsPrefixLimit
		}
		// a SYN's payload (TCP Fast Open) is not inspected
		return
	}
	if inspector == nil || len(tcp.Payload) == 0 {
		return
	}
	s := inspector.stream(pktType)
	if !s.started || s.done {
		return
	}
	if first := tcp.Payload[0]; tcp.Seq == s.start && first != tlstags.ContentTypeHandshake && first != tlstags.ContentTypeAlert {
		// not TLS, which is most connections: skip copying the payload
		s.finish()
	} else if len(tcp.Payload) < int(payloadLen) {
		// the capture truncated the segment, so the stream has a gap from here on
		s.finish()
	} else if s.prefix.Add(tcp.Seq, tcp.Payload) {
		inspector.walk(conn, s)
	} else if s.prefix.Truncated() {
		s.finish()
	}
	if inspector.done(conn) {
		delete(t.tlsInspectors, tuple)
	}
}
