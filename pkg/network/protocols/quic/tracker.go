// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package quic

import (
	"bytes"
	"time"

	"github.com/DataDog/datadog-agent/pkg/network/protocols/tls"
)

// minClientInitial is the smallest datagram a client may send an Initial in (RFC 9000 Section 14.1)
const minClientInitial = 1200

type flow struct {
	keyDCID []byte // the client's first DCID, or the Retry's SCID
	keyed   bool   // keyDCID is set; a Retry may give an empty one
	retried bool
	// a client Initial on a new connection ID was tried as following a Retry; only one is, since each costs a key
	// derivation
	retryTried bool
	// Initials that didn't decrypt before a Retry was read, since they may follow it
	stash      []stashed
	stashBytes int
	failed     bool                       // a stream can't hold the hello it should start with
	keys       map[uint32][2]*initialKeys // client and server keys for each version seen
	client     cryptoStream
	server     cryptoStream
	tags       tls.Tags
	sawClient  bool
	sawServer  bool
	decrypted  bool // a client Initial decrypted with keys from its own connection ID
	started    time.Time
	lastSeen   time.Time
}

type stashed struct {
	fromClient bool
	packet     []byte
}

// heldDatagrams are server datagrams read before the client Initial that starts their flow.
type heldDatagrams struct {
	datagrams [][]byte
	bytes     int
	since     time.Time
}

// Result is what a datagram added to its flow's tags.
type Result struct {
	// Tags holds every tag read so far. It is only meaningful when Updated is set.
	Tags tls.Tags
	// Updated is set when the datagram added a tag.
	Updated bool
	// Done is set once the ClientHello and ServerHello were read, after which the flow is forgotten.
	Done bool
	// Evicted is set when the tracker was full and forgot its oldest flow to follow this one.
	Evicted bool
	// Started is set when the datagram started a flow with a client Initial that decrypted.
	Started bool
	// Rejected is set when the datagram would have started a flow but held no client Initial that decrypted.
	Rejected bool
	// Failed is set when the flow was forgotten because a side's handshake stream can't start with its hello.
	Failed bool
}

// maxPacketsPerDatagram bounds the coalesced long-header packets read from one datagram. A GSO batch of a first flight
// holds a few datagrams of up to a few packets each.
const maxPacketsPerDatagram = 32

// The perf buffers are per CPU and are read one at a time, so a server's datagrams can be read before the client
// Initial that started their flow. They are held briefly, enough for a server's first flight.
const (
	maxHeldDatagrams = 4
	maxHeldBytes     = 16 << 10
	heldIdle         = time.Second
	// a Retry's flow may need a post-quantum ClientHello's two Initials and the server's
	maxStashed    = 4
	maxStashBytes = 6 << 10
)

// A finished flow's key is remembered briefly, so copies of its datagrams read after it finished don't start it again:
// the socket filter sees a datagram once per interface it crosses, and the kernel keeps copying until it reads the
// flow is done.
const finishedIdle = 2 * time.Second

// Tracker reads the TLS handshake of QUIC flows from their Initial datagrams. It is not safe for concurrent use.
type Tracker[K comparable] struct {
	flows    map[K]*flow
	held     map[K]*heldDatagrams
	finished map[K]time.Time
	maxFlows int
	maxHeld  int
	idle     time.Duration
	scratch  scratch
}

// NewTracker returns a Tracker that follows at most maxFlows handshakes at once and forgets one idle for longer than
// idle. When full, it forgets the flow that started first, so a flood of handshakes that never finish can't keep new
// ones out for longer than it takes maxFlows more to start.
func NewTracker[K comparable](maxFlows int, idle time.Duration) *Tracker[K] {
	return &Tracker[K]{
		flows:    make(map[K]*flow),
		held:     make(map[K]*heldDatagrams),
		finished: make(map[K]time.Time),
		maxFlows: maxFlows,
		maxHeld:  max(maxFlows/8, 1),
		idle:     idle,
	}
}

// Len returns the number of handshakes in progress.
func (t *Tracker[K]) Len() int {
	return len(t.flows)
}

// Expire forgets the flows that have been idle for longer than the tracker's idle timeout.
func (t *Tracker[K]) Expire(now time.Time) {
	for k, f := range t.flows {
		if now.Sub(f.lastSeen) > t.idle {
			delete(t.flows, k)
		}
	}
	for k, h := range t.held {
		if now.Sub(h.since) > heldIdle {
			delete(t.held, k)
		}
	}
	for k, at := range t.finished {
		if now.Sub(at) > finishedIdle {
			delete(t.finished, k)
		}
	}
}

// Datagram processes one UDP payload of the flow key. fromClient reports whether the side that sent the flow's first
// datagram sent it.
func (t *Tracker[K]) Datagram(key K, fromClient bool, payload []byte, now time.Time) Result {
	f := t.flows[key]
	if f == nil {
		if _, ok := t.finished[key]; ok {
			return Result{}
		}
	}
	if f == nil && !fromClient {
		t.hold(key, payload, now)
		return Result{}
	}
	h := &t.scratch.header
	rest, err := h.parse(payload)
	started := f == nil
	if err != nil {
		return Result{Rejected: started}
	}
	if started {
		if h.typ != packetInitial || payload[0]&0x40 == 0 || len(payload) < minClientInitial {
			// a client's later datagrams can be read before its first one from another CPU's buffer
			return Result{}
		}
		f = &flow{keys: make(map[uint32][2]*initialKeys), started: now}
		t.flows[key] = f
	}
	f.lastSeen = now

	var res Result
	t.feed(f, fromClient, rest, &res)
	if started {
		if !f.decrypted {
			// A client Initial for keys we never saw would only hold a slot until it expired. The held datagrams are
			// kept, since this can be a later client Initial read before the first.
			delete(t.flows, key)
			return Result{Rejected: true}
		}
		held := t.held[key]
		delete(t.held, key)
		res.Started = true
		if held != nil {
			for _, d := range held.datagrams {
				if res.Done || f.failed {
					break
				}
				if rest, err := h.parse(d); err == nil {
					t.feed(f, false, rest, &res)
				}
			}
		}
	}
	if f.retried && len(f.stash) > 0 && !res.Done && !f.failed {
		stash := f.stash
		f.stash = nil
		for _, p := range stash {
			if _, err := h.parse(p.packet); err == nil && f.packet(p.fromClient, h, &res, &t.scratch) {
				res.Done = true
				break
			}
		}
	}
	if res.Done {
		t.finish(key, now)
	} else if f.failed {
		t.finish(key, now)
		return Result{Failed: true}
	} else if started && len(t.flows) > t.maxFlows {
		t.evictOldest(key)
		res.Evicted = true
	}
	res.Tags = f.tags
	return res
}

// feed handles the long-header packets of a datagram, the first of which is parsed into the scratch header and rest
// holds the ones coalesced after it.
func (t *Tracker[K]) feed(f *flow, fromClient bool, rest []byte, res *Result) {
	h := &t.scratch.header
	for n := 1; ; n++ {
		if f.packet(fromClient, h, res, &t.scratch) {
			res.Done = true
			return
		}
		// a client datagram's coalesced Initials share its first one's keys, so one that didn't start the flow is junk
		if f.failed || (fromClient && !f.decrypted) || n == maxPacketsPerDatagram || len(rest) == 0 || rest[0]&0x80 == 0 {
			return
		}
		var err error
		if rest, err = h.parse(rest); err != nil {
			return
		}
	}
}

// hold keeps a copy of a server datagram whose flow hasn't started. When full, it forgets the flow held longest, since
// a datagram read out of order waits only until the other perf buffers are read.
func (t *Tracker[K]) hold(key K, payload []byte, now time.Time) {
	if len(payload) == 0 || payload[0]&0x80 == 0 {
		return
	}
	held := t.held[key]
	if held == nil {
		if len(t.held) >= t.maxHeld {
			t.forgetOldestHeld()
		}
		held = &heldDatagrams{since: now}
		t.held[key] = held
	}
	if len(held.datagrams) == maxHeldDatagrams || held.bytes+len(payload) > maxHeldBytes {
		return
	}
	// loopback and veth deliver a datagram more than once
	for _, d := range held.datagrams {
		if bytes.Equal(d, payload) {
			return
		}
	}
	held.datagrams = append(held.datagrams, bytes.Clone(payload))
	held.bytes += len(payload)
}

func (t *Tracker[K]) forgetOldestHeld() {
	var oldest K
	var oldestSince time.Time
	first := true
	for k, h := range t.held {
		if first || h.since.Before(oldestSince) {
			oldest, oldestSince, first = k, h.since, false
		}
	}
	if !first {
		delete(t.held, oldest)
	}
}

// Forget forgets the flow key.
func (t *Tracker[K]) Forget(key K) {
	t.finish(key, time.Now())
}

// finish forgets the flow key, and remembers it finished.
func (t *Tracker[K]) finish(key K, now time.Time) {
	delete(t.flows, key)
	delete(t.held, key)
	// the kernel's rate limit keeps this far smaller; when full, a late copy only starts a flow that finishes again
	if len(t.finished) < 4*t.maxFlows {
		t.finished[key] = now
	}
}

// evictOldest forgets the flow that started first, other than keep.
func (t *Tracker[K]) evictOldest(keep K) {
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

// packet handles one long-header packet and reports whether the handshake tags are complete.
func (f *flow) packet(fromClient bool, h *longHeader, res *Result, sc *scratch) bool {
	switch h.typ {
	case packetRetry:
		// only one Retry is allowed, and none once the server has sent its Initial (RFC 9000 Section 17.2.5.2)
		if !fromClient && f.keyed && !f.retried && !f.sawServer && retryAuthentic(h.version, f.keyDCID, h.packet) {
			f.rekey(h.scid)
		}
		return false
	case packetInitial:
	default:
		return false // Handshake and 0-RTT packets need the handshake's own keys
	}

	if fromClient && !f.keyed {
		f.keyDCID = append([]byte(nil), h.dcid...)
		f.keyed = true
	}
	if !f.keyed {
		return false
	}
	// A client Initial with a token on a new connection ID may follow a Retry read later, or carry a NEW_TOKEN token
	// on the DCID the server chose, which keeps the keys.
	afterRetry := fromClient && f.decrypted && !f.retried && !f.retryTried && len(h.token) > 0 && !bytes.Equal(h.dcid, f.keyDCID)
	// a side whose hello was read needs no more decrypting, and its stream was dropped
	if (fromClient && f.sawClient && !afterRetry) || (!fromClient && f.sawServer) {
		return false
	}

	keys, ok := f.keys[h.version]
	if !ok {
		c, s, err := deriveInitialKeys(h.version, f.keyDCID)
		if err != nil {
			return false
		}
		keys = [2]*initialKeys{c, s}
		f.keys[h.version] = keys
	}
	k := keys[1]
	if fromClient {
		k = keys[0]
	}
	payload, err := h.decryptInto(sc, k)
	if err != nil {
		if !afterRetry {
			f.stashPacket(fromClient, h.packet)
			return false
		}
		f.retryTried = true
		c, s, err := deriveInitialKeys(h.version, h.dcid)
		if err != nil {
			return false
		}
		if payload, err = h.decryptInto(sc, c); err != nil {
			f.stashPacket(fromClient, h.packet)
			return false
		}
		f.rekey(h.dcid)
		f.keys[h.version] = [2]*initialKeys{c, s}
	}
	if fromClient && f.sawClient {
		return false
	}
	if fromClient {
		f.decrypted = true
	}
	frames, _ := appendCryptoFrames(sc.frames[:0], payload)
	sc.frames = frames[:0]

	if fromClient {
		f.client.add(frames, maxCryptoStream)
		if f.client.hopeless(handshakeClientHello, maxCryptoStream) {
			f.failed = true
			return false
		}
		for _, m := range f.client.messages() {
			if m.typ != handshakeClientHello {
				continue
			}
			ch, err := parseClientHello(m.body)
			if err != nil {
				continue
			}
			f.sawClient = true
			f.client = cryptoStream{}
			f.tags.OfferedVersions = offeredVersions(ch.offeredVersions)
			res.Updated = true
			// the ServerHello may have been read first
			return f.sawServer
		}
		return false
	}

	f.server.add(frames, maxServerStream)
	if f.server.hopeless(handshakeServerHello, maxServerStream) {
		f.failed = true
		return false
	}
	for _, m := range f.server.messages() {
		if m.typ != handshakeServerHello {
			continue
		}
		sh, err := parseServerHello(m.body)
		if err != nil || sh.isHRR {
			continue
		}
		f.sawServer = true
		f.tags.ChosenVersion = sh.version
		f.tags.CipherSuite = sh.cipher
		f.tags.KeyExchangeGroup = sh.group
		f.server = cryptoStream{}
		res.Updated = true
		// without the ClientHello, keep the flow so a retransmitted one can still add the offered versions
		return f.sawClient
	}
	return false
}

// stashPacket keeps an Initial that didn't decrypt until a Retry is read, once the flow started.
func (f *flow) stashPacket(fromClient bool, p []byte) {
	if f.retried || !f.decrypted || len(f.stash) == maxStashed || f.stashBytes+len(p) > maxStashBytes {
		return
	}
	for _, s := range f.stash {
		if bytes.Equal(s.packet, p) {
			return
		}
	}
	f.stash = append(f.stash, stashed{fromClient: fromClient, packet: bytes.Clone(p)})
	f.stashBytes += len(p)
}

// rekey starts the handshake over with keys from a Retry's connection ID. The ClientHello it resends is the same one.
func (f *flow) rekey(dcid []byte) {
	f.keyDCID = append(f.keyDCID[:0], dcid...)
	f.retried = true
	f.client, f.server = cryptoStream{}, cryptoStream{}
	clear(f.keys)
}

func offeredVersions(versions []uint16) uint8 {
	var mask uint8
	for _, v := range versions {
		switch v {
		case 0x0301:
			mask |= tls.OfferedTLSVersion10
		case 0x0302:
			mask |= tls.OfferedTLSVersion11
		case 0x0303:
			mask |= tls.OfferedTLSVersion12
		case 0x0304:
			mask |= tls.OfferedTLSVersion13
		}
	}
	return mask
}
