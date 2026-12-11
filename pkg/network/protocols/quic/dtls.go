// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package quic

import (
	"encoding/binary"
	"time"

	"github.com/DataDog/datadog-agent/pkg/network/protocols/tls"
)

// DTLS hellos are sent in plaintext records (RFC 6347 Section 4.1, RFC 9147 Section 4): a 13-byte header of content
// type, version, epoch, sequence number, and length. Each handshake message in them has a 12-byte header of type,
// length, message_seq, fragment_offset, and fragment_length, so a message can span records and datagrams.
const (
	dtlsRecordHeader    = 13
	dtlsHandshakeHeader = 12
	dtlsHandshake       = 22
	// a ClientHello with several post-quantum key shares fits
	maxDTLSMessage = 16 << 10
	// messages being reassembled per side: a ClientHello can be retransmitted, or resent with a cookie, while an
	// earlier one is incomplete
	maxDTLSPending = 2
	// records read from one datagram
	maxDTLSRecords = 16
)

// IsDTLS reports whether payload starts with a DTLS handshake record. QUIC packets can't: their first bit is set.
func IsDTLS(payload []byte) bool {
	return len(payload) >= dtlsRecordHeader && payload[0] == dtlsHandshake && payload[1] == 0xfe &&
		(payload[2] == 0xff || payload[2] == 0xfd || payload[2] == 0xfc)
}

type dtlsMessage struct {
	typ  uint8
	seq  uint16
	body []byte
	have []uint64 // a bit per body byte received
	got  int
}

type dtlsFlow struct {
	// pending messages per side, indexed by the tuple direction they were sent in: each side numbers its own
	pending   [2][]*dtlsMessage
	tags      tls.Tags
	sawClient bool
	sawServer bool
	started   time.Time
	lastSeen  time.Time
}

// DTLSTracker reads the ClientHello and ServerHello of DTLS flows. It is not safe for concurrent use.
type DTLSTracker[K comparable] struct {
	flows    map[K]*dtlsFlow
	finished map[K]time.Time
	maxFlows int
	idle     time.Duration
}

// NewDTLSTracker returns a DTLSTracker that follows at most maxFlows handshakes at once and forgets one idle for
// longer than idle. When full, it forgets the flow that started first.
func NewDTLSTracker[K comparable](maxFlows int, idle time.Duration) *DTLSTracker[K] {
	return &DTLSTracker[K]{
		flows:    make(map[K]*dtlsFlow),
		finished: make(map[K]time.Time),
		maxFlows: maxFlows,
		idle:     idle,
	}
}

// Len returns the number of handshakes in progress.
func (t *DTLSTracker[K]) Len() int {
	return len(t.flows)
}

// Expire forgets the flows idle for longer than the tracker's idle timeout.
func (t *DTLSTracker[K]) Expire(now time.Time) {
	for k, f := range t.flows {
		if now.Sub(f.lastSeen) > t.idle {
			delete(t.flows, k)
		}
	}
	for k, at := range t.finished {
		if now.Sub(at) > finishedIdle {
			delete(t.finished, k)
		}
	}
}

// Datagram processes one UDP payload of the flow key, sent in the tuple direction flipped. Result.Started is set when
// the flow's ClientHello is read, and Result.Done once the ServerHello is too.
func (t *DTLSTracker[K]) Datagram(key K, flipped bool, payload []byte, now time.Time) Result {
	if !IsDTLS(payload) {
		return Result{}
	}
	f := t.flows[key]
	evicted := false
	if f == nil {
		if at, ok := t.finished[key]; ok {
			// copies queued before the kernel read the flow was done are expected; later ones mean it copies again
			if now.Sub(at) < finishedRecopy {
				return Result{}
			}
			t.finished[key] = now
			return Result{Finished: true}
		}
		f = &dtlsFlow{started: now}
		t.flows[key] = f
		evicted = len(t.flows) > t.maxFlows
		if evicted {
			t.evictOldest(key)
		}
	}
	f.lastSeen = now
	side := 0
	if flipped {
		side = 1
	}

	res := Result{Evicted: evicted}
	for n := 0; n < maxDTLSRecords && IsDTLS(payload); n++ {
		length := int(binary.BigEndian.Uint16(payload[11:]))
		if dtlsRecordHeader+length > len(payload) {
			break
		}
		epoch := binary.BigEndian.Uint16(payload[3:])
		record := payload[dtlsRecordHeader : dtlsRecordHeader+length]
		payload = payload[dtlsRecordHeader+length:]
		// the hellos are sent in epoch 0, before any keys
		if epoch != 0 {
			continue
		}
		if f.records(side, record, &res) {
			t.finish(key, now)
			if !res.Done {
				return Result{Failed: true, Evicted: evicted}
			}
			break
		}
	}
	res.Tags = f.tags
	return res
}

// Forget forgets the flow key.
func (t *DTLSTracker[K]) Forget(key K) {
	t.finish(key, time.Now())
}

func (t *DTLSTracker[K]) finish(key K, now time.Time) {
	delete(t.flows, key)
	if len(t.finished) < 4*t.maxFlows {
		t.finished[key] = now
	}
}

// records handles the handshake messages of one epoch 0 handshake record. It reports whether the flow is over:
// either both hellos were read (res.Done), or a hello can't be read.
func (f *dtlsFlow) records(side int, record []byte, res *Result) bool {
	for len(record) >= dtlsHandshakeHeader {
		typ := record[0]
		length := int(uint24(record[1:]))
		seq := binary.BigEndian.Uint16(record[4:])
		offset := int(uint24(record[6:]))
		fragLen := int(uint24(record[9:]))
		if dtlsHandshakeHeader+fragLen > len(record) {
			return false
		}
		frag := record[dtlsHandshakeHeader : dtlsHandshakeHeader+fragLen]
		record = record[dtlsHandshakeHeader+fragLen:]
		if (typ != handshakeClientHello || f.sawClient) && (typ != handshakeServerHello || f.sawServer) {
			continue
		}
		if offset+fragLen > length {
			continue
		}
		if length > maxDTLSMessage {
			return true
		}
		body := f.add(side, typ, seq, length, offset, frag)
		if body == nil {
			continue
		}
		if typ == handshakeClientHello {
			ch, err := parseClientHello(body, true)
			if err != nil {
				return true
			}
			f.sawClient = true
			f.tags.OfferedVersions = offeredVersions(ch.offeredVersions)
			res.Started, res.Updated = true, true
		} else {
			sh, err := parseServerHello(body)
			if err != nil {
				return true
			}
			// a HelloRetryRequest is followed by the ClientHello and ServerHello that count
			if sh.isHRR {
				continue
			}
			f.sawServer = true
			f.tags.ChosenVersion = sh.version
			f.tags.CipherSuite = sh.cipher
			f.tags.KeyExchangeGroup = sh.group
			res.Updated = true
		}
		// the other side's fragments of its hello are kept
		f.pending[side] = nil
		if f.sawClient && f.sawServer {
			res.Done = true
			return true
		}
	}
	return false
}

// add stores a fragment of a hello, and returns the message body once every byte of it was received.
func (f *dtlsFlow) add(side int, typ uint8, seq uint16, length, offset int, frag []byte) []byte {
	var m *dtlsMessage
	for _, p := range f.pending[side] {
		if p.typ == typ && p.seq == seq && len(p.body) == length {
			m = p
			break
		}
	}
	if m == nil {
		if offset == 0 && len(frag) == length {
			// unfragmented, the usual case
			return frag
		}
		m = &dtlsMessage{typ: typ, seq: seq, body: make([]byte, length), have: make([]uint64, (length+63)/64)}
		if len(f.pending[side]) == maxDTLSPending {
			f.pending[side] = append(f.pending[side][:0], f.pending[side][1:]...)
		}
		f.pending[side] = append(f.pending[side], m)
	}
	copy(m.body[offset:], frag)
	for i := offset; i < offset+len(frag); i++ {
		if m.have[i/64]&(1<<(i%64)) == 0 {
			m.have[i/64] |= 1 << (i % 64)
			m.got++
		}
	}
	if m.got < length {
		return nil
	}
	return m.body
}

func uint24(b []byte) uint32 {
	return uint32(b[0])<<16 | uint32(b[1])<<8 | uint32(b[2])
}

// evictOldest forgets the flow that started first, other than keep.
func (t *DTLSTracker[K]) evictOldest(keep K) {
	var oldest K
	var oldestStart time.Time
	first := true
	for k, f := range t.flows {
		if k == keep {
			continue
		}
		if first || f.started.Before(oldestStart) {
			oldest, oldestStart, first = k, f.started, false
		}
	}
	if !first {
		delete(t.flows, oldest)
	}
}
