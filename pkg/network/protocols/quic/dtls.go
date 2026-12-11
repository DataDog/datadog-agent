// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package quic

import (
	"bytes"
	"encoding/binary"
	"slices"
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
	// messages being reassembled per side. A hello's message_seq is 0, or 1 when it follows a HelloVerifyRequest or a
	// HelloRetryRequest, so a side starting a third is not sending a handshake we can read.
	maxDTLSPending = 2
	maxHelloSeq    = 1
	// bytes held for fragmented hellos across all flows: a few dozen post-quantum ClientHellos
	maxDTLSHeldBytes = 1 << 20
	// records read from one datagram
	maxDTLSRecords = 16
)

// IsDTLS reports whether payload starts with a DTLS handshake record. QUIC packets can't: their first bit is set.
func IsDTLS(payload []byte) bool {
	return len(payload) >= dtlsRecordHeader && payload[0] == dtlsHandshake && payload[1] == 0xfe &&
		(payload[2] == 0xff || payload[2] == 0xfd || payload[2] == 0xfc)
}

// dtlsMessage is a hello being reassembled. Only the fragments received are stored, so a fragment far into a long
// message costs its own bytes, not the gap before it.
type dtlsMessage struct {
	typ    uint8
	seq    uint16
	length int // the declared length
	frags  []heldFragment
	have   []uint64 // a bit per byte received
	got    int
	held   int // bytes charged to the tracker
}

type heldFragment struct {
	offset int
	data   []byte
}

type dtlsFlow struct {
	// pending messages per side, indexed by the tuple direction they were sent in: each side numbers its own
	pending [2][]*dtlsMessage
	// held counts the bytes charged for pending messages
	held      int
	tags      tls.Tags
	sawClient bool
	sawServer bool
	started   time.Time
	lastSeen  time.Time
}

// DTLSTracker reads the ClientHello and ServerHello of DTLS flows. It is not safe for concurrent use.
type DTLSTracker[K comparable] struct {
	flows    map[K]*dtlsFlow
	held     int // bytes charged across flows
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
			t.forget(k, f)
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
		// a late Certificate or retransmitted HelloVerifyRequest would only take a slot from a handshake in progress
		if !hasHello(payload) {
			return Result{}
		}
		f = &dtlsFlow{started: now}
		t.flows[key] = f
		evicted = len(t.flows) > t.maxFlows
		if evicted {
			t.evictOldest(key, now)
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
		if t.records(f, side, record, &res) {
			t.finish(key, now)
			if !res.Done {
				return Result{Failed: true, Evicted: evicted, Dropped: res.Dropped}
			}
			break
		}
	}
	res.Tags = f.tags
	return res
}

// hasHello reports whether a datagram holds a fragment of a ClientHello or ServerHello in an epoch 0 record.
func hasHello(payload []byte) bool {
	for n := 0; n < maxDTLSRecords && IsDTLS(payload); n++ {
		length := int(binary.BigEndian.Uint16(payload[11:]))
		if dtlsRecordHeader+length > len(payload) {
			return false
		}
		epoch := binary.BigEndian.Uint16(payload[3:])
		record := payload[dtlsRecordHeader : dtlsRecordHeader+length]
		payload = payload[dtlsRecordHeader+length:]
		for epoch == 0 && len(record) >= dtlsHandshakeHeader {
			typ, seq := record[0], binary.BigEndian.Uint16(record[4:])
			if (typ == handshakeClientHello || typ == handshakeServerHello) && seq <= maxHelloSeq {
				return true
			}
			fragLen := int(uint24(record[9:]))
			if dtlsHandshakeHeader+fragLen > len(record) {
				break
			}
			record = record[dtlsHandshakeHeader+fragLen:]
		}
	}
	return false
}

// Forget forgets the flow key.
func (t *DTLSTracker[K]) Forget(key K) {
	t.finish(key, time.Now())
}

// finish forgets the flow key, and remembers it finished at.
func (t *DTLSTracker[K]) finish(key K, at time.Time) {
	if f := t.flows[key]; f != nil {
		t.forget(key, f)
	}
	if len(t.finished) < 4*t.maxFlows {
		t.finished[key] = at
	}
}

// forget drops the flow key and the bytes it held.
func (t *DTLSTracker[K]) forget(key K, f *dtlsFlow) {
	t.held -= f.held
	delete(t.flows, key)
}

// records handles the handshake messages of one epoch 0 handshake record. It reports whether the flow is over:
// either both hellos were read (res.Done), or a hello can't be read.
func (t *DTLSTracker[K]) records(f *dtlsFlow, side int, record []byte, res *Result) bool {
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
		if offset+fragLen > length || seq > maxHelloSeq {
			continue
		}
		if length > maxDTLSMessage {
			return true
		}
		body, ok := t.add(f, side, typ, seq, length, offset, frag, res)
		if !ok {
			return true
		}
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
		for _, m := range f.pending[side] {
			f.held -= m.held
			t.held -= m.held
		}
		f.pending[side] = nil
		if f.sawClient && f.sawServer {
			res.Done = true
			return true
		}
	}
	return false
}

// add stores a fragment of a hello, and returns the message body once every byte of it was received. It reports
// false when the side started more messages than a handshake has. A fragment that would take the tracker past
// maxDTLSHeldBytes is dropped and reported in res.Dropped.
func (t *DTLSTracker[K]) add(f *dtlsFlow, side int, typ uint8, seq uint16, length, offset int, frag []byte, res *Result) ([]byte, bool) {
	var m *dtlsMessage
	at := -1
	for i, p := range f.pending[side] {
		if p.typ == typ && p.seq == seq && p.length == length {
			m, at = p, i
			break
		}
	}
	if offset == 0 && len(frag) == length {
		// unfragmented, the usual case, or a whole retransmission of a message partly received
		if m != nil {
			f.held -= m.held
			t.held -= m.held
			f.pending[side] = slices.Delete(f.pending[side], at, at+1)
		}
		return frag, true
	}
	if m == nil {
		if len(f.pending[side]) == maxDTLSPending {
			return nil, false
		}
		m = &dtlsMessage{typ: typ, seq: seq, length: length}
		f.pending[side] = append(f.pending[side], m)
	}
	fresh := 0
	for i := offset; i < offset+len(frag); i++ {
		if m.have == nil || m.have[i/64]&(1<<(i%64)) == 0 {
			fresh++
		}
	}
	if fresh == 0 {
		return nil, true
	}
	cost := len(frag)
	if m.have == nil {
		cost += (length + 63) / 64 * 8
	}
	if t.held+cost > maxDTLSHeldBytes {
		// a retransmission may bring it once other flows finish
		res.Dropped = true
		return nil, true
	}
	if m.have == nil {
		m.have = make([]uint64, (length+63)/64)
	}
	for i := offset; i < offset+len(frag); i++ {
		m.have[i/64] |= 1 << (i % 64)
	}
	m.got += fresh
	m.frags = append(m.frags, heldFragment{offset: offset, data: bytes.Clone(frag)})
	m.held += cost
	f.held += cost
	t.held += cost
	if m.got < m.length {
		return nil, true
	}
	body := make([]byte, m.length)
	for _, fr := range m.frags {
		copy(body[fr.offset:], fr.data)
	}
	return body, true
}

func uint24(b []byte) uint32 {
	return uint32(b[0])<<16 | uint32(b[1])<<8 | uint32(b[2])
}

// evictOldest forgets the flow that started first, other than keep, and remembers it finished. Its next datagram
// reports Finished, so the kernel marks it done and stops copying it, instead of starting it again: unlike a flow that
// finished, nothing marked it done yet.
func (t *DTLSTracker[K]) evictOldest(keep K, now time.Time) {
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
		t.finish(oldest, now.Add(-finishedRecopy))
	}
}
