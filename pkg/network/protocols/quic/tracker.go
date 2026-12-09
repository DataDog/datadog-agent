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
	clientIsSaddr bool
	keyDCID       []byte // the client's first DCID, or the DCID it used after a Retry
	keyed         bool   // keyDCID is set; a Retry may give an empty one
	failed        bool   // a stream can't hold the hello it should start with
	retryPending  bool
	keys          map[uint32][2]*initialKeys // client and server keys for each version seen
	client        cryptoStream
	server        cryptoStream
	tags          tls.Tags
	sawClient     bool
	decrypted     bool // a client Initial decrypted with keys from its own connection ID
	started       time.Time
	lastSeen      time.Time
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

// Tracker reads the TLS handshake of QUIC flows from their Initial datagrams. It is not safe for concurrent use.
type Tracker[K comparable] struct {
	flows    map[K]*flow
	maxFlows int
	idle     time.Duration
	scratch  scratch
}

// NewTracker returns a Tracker that follows at most maxFlows handshakes at once and forgets one idle for longer than
// idle. When full, it forgets the flow that started first, so a flood of handshakes that never finish can't keep new
// ones out for longer than it takes maxFlows more to start.
func NewTracker[K comparable](maxFlows int, idle time.Duration) *Tracker[K] {
	return &Tracker[K]{flows: make(map[K]*flow), maxFlows: maxFlows, idle: idle}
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
}

// Datagram processes one UDP payload of the flow key. fromSaddr reports whether it was sent by the side the key
// calls the source.
func (t *Tracker[K]) Datagram(key K, fromSaddr bool, payload []byte, now time.Time) Result {
	h := &t.scratch.header
	rest, err := h.parse(payload)
	f := t.flows[key]
	started := f == nil
	if err != nil {
		return Result{Rejected: started}
	}
	if started {
		if h.typ != packetInitial || payload[0]&0x40 == 0 || len(payload) < minClientInitial {
			return Result{Rejected: true}
		}
		f = &flow{clientIsSaddr: fromSaddr, keys: make(map[uint32][2]*initialKeys), started: now}
	}
	f.lastSeen = now
	fromClient := fromSaddr == f.clientIsSaddr

	var res Result
	if started {
		t.flows[key] = f
	}
	for n := 1; ; n++ {
		if f.packet(fromClient, h, &res, &t.scratch) {
			delete(t.flows, key)
			res.Done = true
			break
		}
		if f.failed || n == maxPacketsPerDatagram || len(rest) == 0 || rest[0]&0x80 == 0 {
			break
		}
		if rest, err = h.parse(rest); err != nil {
			break
		}
	}
	if started && !f.decrypted {
		// a server Initial, or a client Initial for keys we never saw, would only hold a slot until it expired
		delete(t.flows, key)
		return Result{Rejected: true}
	}
	if f.failed {
		delete(t.flows, key)
		return Result{Failed: true}
	}
	res.Started = started
	if started && len(t.flows) > t.maxFlows {
		t.evictOldest(key)
		res.Evicted = true
	}
	res.Tags = f.tags
	return res
}

// Forget forgets the flow key.
func (t *Tracker[K]) Forget(key K) {
	delete(t.flows, key)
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
		if !fromClient {
			f.retryPending = true
		}
		return false
	case packetInitial:
	default:
		return false // Handshake and 0-RTT packets need the handshake's own keys
	}

	if fromClient && (!f.keyed || (f.retryPending && len(h.token) > 0 && !bytes.Equal(h.dcid, f.keyDCID))) {
		// after a Retry the client starts over with the Retry's connection ID
		if f.keyed {
			f.client, f.server = cryptoStream{}, cryptoStream{}
			clear(f.keys)
		}
		f.keyDCID = append([]byte(nil), h.dcid...)
		f.keyed = true
		f.retryPending = false
	}
	if !f.keyed {
		return false
	}
	// a side whose hello was read needs no more decrypting, and its stream was dropped
	if (fromClient && f.sawClient) || (!fromClient && f.tags.ChosenVersion != 0) {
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
		return false
	}
	if fromClient {
		f.decrypted = true
	}
	frames, _ := appendCryptoFrames(sc.frames[:0], payload)
	sc.frames = frames[:0]

	if fromClient {
		f.client.add(frames)
		if f.client.hopeless(handshakeClientHello) {
			f.failed = true
			return false
		}
		for _, m := range f.client.messages() {
			if m.typ != handshakeClientHello {
				continue
			}
			ch, err := parseClientHello(m.body)
			if err != nil {
				return false
			}
			f.sawClient = true
			f.client = cryptoStream{}
			f.tags.OfferedVersions = offeredVersions(ch.offeredVersions)
			res.Updated = true
			// the ServerHello may have been read first
			return f.tags.ChosenVersion != 0
		}
		return false
	}

	f.server.add(frames)
	if f.server.hopeless(handshakeServerHello) {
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
