// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package quic

import (
	"bytes"
	"slices"
	"time"

	"github.com/DataDog/datadog-agent/pkg/network/protocols/tls"
)

// minClientInitial is the smallest datagram a client may send an Initial in (RFC 9000 Section 14.1)
const minClientInitial = 1200

type flow struct {
	// the tuple direction the client sends in, which the kernel's per-datagram label may not keep: its budget entry can
	// be started by the server's Initial, or evicted and started again by either side's
	clientFlipped bool
	keyDCID       []byte // the client's first DCID, or the Retry's SCID
	keyed         bool   // keyDCID is set; a Retry may give an empty one
	retried       bool
	// after a Retry, the client's Initials still on its first connection ID open with that ID's keys
	preRetryDCID []byte
	preRetryKeys map[uint32]*initialKeys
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
	flipped    bool // the tuple direction it was sent in, kept for held datagrams
	packet     []byte
}

// heldDatagrams are datagrams read before the client Initial that starts their flow.
type heldDatagrams struct {
	datagrams []stashed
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
	// Rejected is set when the flow was given up because the datagrams that would have started it held no client
	// Initial that decrypted.
	Rejected bool
	// Failed is set when the flow was forgotten because a side's handshake stream can't start with its hello.
	Failed bool
	// Finished is set when a datagram of a flow that finished a while ago was read, so the kernel may be copying its
	// datagrams again.
	Finished bool
	// Dropped is set when DTLS fragments were dropped, or another flow's released, to bound the bytes held.
	Dropped bool
}

// maxPacketsPerDatagram bounds the coalesced long-header packets read from one datagram. A GSO batch of a first flight
// holds a few datagrams of up to a few packets each.
const maxPacketsPerDatagram = 32

// The perf buffers are per CPU and are read one at a time, so a server's datagrams can be read before the client
// Initial that started their flow, and so can a client's own later datagrams when it sends from several CPUs. They are
// held briefly, enough for a first flight.
const (
	maxHeldDatagrams = 12
	maxHeldBytes     = 16 << 10
	heldIdle         = time.Second
	// a Retry's flow may need a post-quantum ClientHello's two Initials and the server's
	maxStashed    = 4
	maxStashBytes = 6 << 10
)

// rejection counts a key's failed starts. A client's later Initials all address the server's connection ID, so each
// destination connection ID counts once. One is tried twice, so a corrupted copy read before the real Initial doesn't
// lose the flow, and then no more.
type rejection struct {
	n     uint8
	at    time.Time
	dcids [maxRejections]triedDCID
	// the other side's padded Initials tried as the client's, for a flow the server's Initial started
	swapTries uint8
	swapDCID  triedDCID
}

type triedDCID struct {
	tries uint8
	n     uint8
	b     [20]byte
}

// triesPerDCID is how many datagrams to one destination connection ID are tried before the rest are only held.
const triesPerDCID = 2

// find returns the entry for dcid, or nil. A parse failure uses an empty dcid.
func (r *rejection) find(dcid []byte) *triedDCID {
	for i := range r.dcids[:min(int(r.n), len(r.dcids))] {
		if d := &r.dcids[i]; bytes.Equal(d.b[:d.n], dcid) {
			return d
		}
	}
	return nil
}

func (r *rejection) exhausted(dcid []byte) bool {
	d := r.find(dcid)
	return d != nil && d.tries >= triesPerDCID
}

// maxSwapTries bounds the key derivations spent trying the other side's Initials as the client's.
const maxSwapTries = 2

// minClientDCID is the shortest destination connection ID a client's first Initial may use (RFC 9000 Section 7.2), and
// the kernel's too.
const minClientDCID = 8

// maxRejections is how many datagrams may fail to start a flow before it is given up. A client's later datagrams read
// before its first count, so it allows a post-quantum first flight's worth.
const maxRejections = 4

// A finished flow's key is remembered briefly, so copies of its datagrams read after it finished don't start it again:
// the socket filter sees a datagram once per interface it crosses, and the kernel keeps copying until it reads the
// flow is done.
const finishedIdle = 2 * time.Second

// finishedRecopy is how long after a flow finished its datagrams mean the kernel restarted its budget entry.
const finishedRecopy = 100 * time.Millisecond

// Tracker reads the TLS handshake of QUIC flows from their Initial datagrams. It is not safe for concurrent use.
type Tracker[K comparable] struct {
	flows    map[K]*flow
	held     map[K]*heldDatagrams
	finished map[K]time.Time
	// rejected counts the datagrams that failed to start each flow
	rejected map[K]rejection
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
		rejected: make(map[K]rejection),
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
	for k, r := range t.rejected {
		if now.Sub(r.at) > finishedIdle {
			delete(t.rejected, k)
		}
	}
}

// Datagram processes one UDP payload of the flow key, sent in the tuple direction flipped. fromClient is the kernel's
// label: whether the side whose padded Initial started the flow's budget entry sent it. That side is usually the
// client, so the label picks the datagrams that may start a flow; once one has, flipped gives each datagram's side.
func (t *Tracker[K]) Datagram(key K, fromClient, flipped bool, payload []byte, now time.Time) Result {
	return t.datagram(key, fromClient, flipped, payload, now, false)
}

// datagram is Datagram, or with swap, an attempt to start the flow from a datagram the kernel saw from the server side.
func (t *Tracker[K]) datagram(key K, fromClient, flipped bool, payload []byte, now time.Time, swap bool) Result {
	f := t.flows[key]
	if f == nil {
		if at, ok := t.finished[key]; ok {
			// the copies queued when it finished are expected; a datagram well after may mean the kernel copies again
			if now.Sub(at) < finishedRecopy {
				return Result{}
			}
			t.finished[key] = now
			return Result{Finished: true}
		}
	} else {
		fromClient = flipped == f.clientFlipped
	}
	h := &t.scratch.header
	rest, err := h.parse(payload)
	started := f == nil
	if started && !fromClient {
		// only Initial and Retry packets lead, so nothing else is worth a held slot
		if err == nil && (h.typ == packetInitial || h.typ == packetRetry) {
			t.hold(key, false, flipped, payload, now)
			if _, ok := t.rejected[key]; ok {
				return t.trySwapped(key, now)
			}
		}
		return Result{}
	}
	if err != nil {
		if started {
			if r, ok := t.rejected[key]; ok && r.exhausted(nil) {
				return Result{}
			}
			return t.reject(key, nil, now)
		}
		return Result{}
	}
	if started {
		if h.typ == packetRetry {
			// the server's, when its Initial started the budget entry
			t.hold(key, true, flipped, payload, now)
			return Result{}
		}
		if h.typ != packetInitial || payload[0]&0x40 == 0 || len(payload) < minClientInitial {
			return Result{}
		}
		if !swap && t.holds(key, payload) {
			// a copy of one already tried, seen on another interface
			return Result{}
		}
		if r, ok := t.rejected[key]; ok && !swap && r.exhausted(h.dcid) {
			t.hold(key, true, flipped, payload, now)
			return Result{}
		}
		f = &flow{keys: make(map[uint32][2]*initialKeys), started: now, clientFlipped: flipped}
		t.flows[key] = f
	}
	startDCID := h.dcid
	f.lastSeen = now

	var res Result
	t.feed(f, fromClient, rest, &res)
	if started {
		if !f.decrypted {
			delete(t.flows, key)
			if swap {
				return Result{}
			}
			// A client Initial for keys we never saw would only hold a slot until it expired. It may be a later client
			// Initial read before the first, so it is held with the rest.
			t.hold(key, true, flipped, payload, now)
			res := t.reject(key, startDCID, now)
			if _, ok := t.rejected[key]; ok && !res.Rejected {
				return t.trySwapped(key, now)
			}
			return res
		}
		delete(t.rejected, key)
		held := t.held[key]
		delete(t.held, key)
		res.Started = true
		if held != nil {
			for _, d := range held.datagrams {
				if res.Done || f.failed {
					break
				}
				if rest, err := h.parse(d.packet); err == nil {
					t.feed(f, d.flipped == f.clientFlipped, rest, &res)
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

// trySwapped starts a flow whose budget entry the server's Initial started, so the kernel calls the server the client
// and every Initial from that side fails on the one connection ID the client chose. The other side's first padded
// Initial that doesn't answer that side is tried as the client's, up to maxSwapTries times per key.
func (t *Tracker[K]) trySwapped(key K, now time.Time) Result {
	r := t.rejected[key]
	held := t.held[key]
	if r.swapTries >= maxSwapTries || held == nil {
		return Result{}
	}
	var h longHeader
	// An Initial to a connection ID the kernel's client side chose answers that side, so it is tried only when nothing
	// else is: a server may also choose the client's first connection ID as its own.
	var answered [][]byte
	for _, d := range held.datagrams {
		if _, err := h.parse(d.packet); err == nil && d.fromClient && h.typ == packetInitial {
			answered = append(answered, h.scid)
		}
	}
	var pick *stashed
	pickAnswers := false
	for i := range held.datagrams {
		d := &held.datagrams[i]
		if d.fromClient || len(d.packet) < minClientInitial {
			continue
		}
		if _, err := h.parse(d.packet); err != nil || h.typ != packetInitial || len(h.dcid) < minClientDCID {
			continue
		}
		if r.swapTries > 0 && bytes.Equal(r.swapDCID.b[:r.swapDCID.n], h.dcid) {
			continue
		}
		answers := slices.ContainsFunc(answered, func(scid []byte) bool { return bytes.Equal(scid, h.dcid) })
		if pick == nil || (pickAnswers && !answers) {
			pick, pickAnswers = d, answers
		}
		if !answers {
			break
		}
	}
	if pick == nil {
		return Result{}
	}
	_, _ = h.parse(pick.packet)
	r.swapTries++
	r.swapDCID.n = uint8(copy(r.swapDCID.b[:], h.dcid))
	if _, ok := t.rejected[key]; ok || len(t.rejected) < 4*t.maxFlows {
		t.rejected[key] = r
	}
	// a failure leaves the flow as it was: it may be a client's later Initials waiting for its first
	return t.datagram(key, true, pick.flipped, pick.packet, now, true)
}

// reject counts a datagram that failed to start the flow key, and gives the flow up once maxRejections did, so the
// copies the kernel already queued don't each cost a key derivation.
func (t *Tracker[K]) reject(key K, dcid []byte, now time.Time) Result {
	r := t.rejected[key]
	r.at = now
	if d := r.find(dcid); d != nil {
		d.tries++
	} else {
		if int(r.n) < len(r.dcids) {
			d := &r.dcids[r.n]
			d.tries, d.n = 1, uint8(copy(d.b[:], dcid))
		}
		r.n++
	}
	if r.n >= maxRejections {
		t.finish(key, now)
		return Result{Rejected: true}
	}
	if _, ok := t.rejected[key]; ok || len(t.rejected) < 4*t.maxFlows {
		t.rejected[key] = r
	}
	return Result{}
}

// hold keeps a copy of a datagram whose flow hasn't started. When full, it forgets the flow held longest, since a
// datagram read out of order waits only until the other perf buffers are read.
func (t *Tracker[K]) hold(key K, fromClient, flipped bool, payload []byte, now time.Time) {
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
	if t.holds(key, payload) {
		return
	}
	held.datagrams = append(held.datagrams, stashed{fromClient: fromClient, flipped: flipped, packet: bytes.Clone(payload)})
	held.bytes += len(payload)
}

func (t *Tracker[K]) holds(key K, payload []byte) bool {
	if held := t.held[key]; held != nil {
		for _, d := range held.datagrams {
			if bytes.Equal(d.packet, payload) {
				return true
			}
		}
	}
	return false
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
	delete(t.rejected, key)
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
	if err != nil && fromClient && f.retried && bytes.Equal(h.dcid, f.preRetryDCID) {
		if pk := f.preRetryKeys[h.version]; pk != nil {
			payload, err = h.decryptInto(sc, pk)
		}
	}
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
			ch, err := parseClientHello(m.body, false)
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

// stashPacket keeps an Initial that didn't decrypt until a Retry is read, once the flow started. The server's Initials
// can't be read again, while the client's resend a ClientHello the flow may already hold, so a server packet makes room
// by dropping client ones.
func (f *flow) stashPacket(fromClient bool, p []byte) {
	if f.retried || !f.decrypted || len(p) > maxStashBytes {
		return
	}
	for _, s := range f.stash {
		if bytes.Equal(s.packet, p) {
			return
		}
	}
	n := len(f.stash)
	full := func() bool { return n == maxStashed || f.stashBytes+len(p) > maxStashBytes }
	if full() && !fromClient && f.roomWithoutClient(len(p)) {
		kept := f.stash[:0]
		for _, s := range f.stash {
			if s.fromClient && full() {
				f.stashBytes -= len(s.packet)
				n--
				continue
			}
			kept = append(kept, s)
		}
		clear(f.stash[len(kept):])
		f.stash = kept
	}
	if full() {
		return
	}
	f.stash = append(f.stash, stashed{fromClient: fromClient, packet: bytes.Clone(p)})
	f.stashBytes += len(p)
}

// roomWithoutClient reports whether the stash has room for n more bytes once its client Initials are dropped.
func (f *flow) roomWithoutClient(n int) bool {
	count, size := 0, 0
	for _, s := range f.stash {
		if !s.fromClient {
			count++
			size += len(s.packet)
		}
	}
	return count < maxStashed && size+n <= maxStashBytes
}

// rekey moves the handshake to keys from a Retry's connection ID. The client resends the same ClientHello at the same
// offsets, so its stream is kept, and so are its keys for Initials sent before the Retry and read after it.
func (f *flow) rekey(dcid []byte) {
	f.preRetryDCID = f.keyDCID
	f.preRetryKeys = make(map[uint32]*initialKeys, len(f.keys))
	for v, k := range f.keys {
		f.preRetryKeys[v] = k[0]
	}
	f.keyDCID = append([]byte(nil), dcid...)
	f.retried = true
	f.server = cryptoStream{}
	f.keys = make(map[uint32][2]*initialKeys)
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
		case tls.VersionDTLS10:
			mask |= tls.OfferedDTLSVersion10
		case tls.VersionDTLS12:
			mask |= tls.OfferedDTLSVersion12
		case tls.VersionDTLS13:
			mask |= tls.OfferedDTLSVersion13
		}
	}
	return mask
}
