// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package decoder

import (
	"time"

	"github.com/DataDog/datadog-agent/pkg/network/tracer/mesh"
)

// Response-path pairing confirms or corrects request-time fallback pairs.
//
// Envoy relays a response on the worker that read it: after reading an upstream
// response it writes the downstream response, at the latest on the next event loop
// iteration. Request-side delays (fault injection, ext_authz, cold upstream pools)
// reorder dispatch but not this read-then-write step, so it fixes the pairs FIFO
// swaps when dispatch runs out of order.
//
// Each worker keeps the upstream response reads it has not yet matched to a
// downstream write, for responsePairHoldNs. A read matches a downstream write for an
// inbound request when it has the same status code and, where both are known, the
// same Content-Length (Envoy relays both; a local reply or a retried 5xx differs),
// and its outbound record was a fallback pair with that inbound among its
// candidates. A write settles a pair only when exactly one read matches and that read
// is within responsePairWindowNs; a unique match on an older read only marks that
// read answered. When two writes for requests that were dispatched upstream both
// match the same two separate in-window reads, they are settled in read order, the
// order Envoy activates the writes in. A settle removes a read, so an earlier
// ambiguous write left with one in-window read is then settled too, when its request
// went upstream. Otherwise the request-time pick stays, unconfirmed. A pair emitted
// unconfirmed can still be corrected by a later swap until the next Drain. Exact-ID
// pairs are left alone.
const (
	// responsePairWindowNs bounds the gap between the upstream response read and the
	// downstream response write.
	responsePairWindowNs = uint64(8 * time.Millisecond)
	// responsePairHoldNs is how long after its response read a fallback-paired record
	// is held for the downstream write before it is emitted unconfirmed.
	responsePairHoldNs = uint64(15 * time.Millisecond)
	// maxFallbackPairs bounds the fallback-paired records tracked at once, and the
	// workers with pending reads.
	maxFallbackPairs = 16384
	// maxPendingReadsPerWorker bounds the unmatched response reads kept per worker.
	maxPendingReadsPerWorker = 64
	// maxAmbiguousWritesPerWorker bounds the ambiguous writes kept per worker.
	maxAmbiguousWritesPerWorker = 16
)

type pidTid struct {
	pid uint32
	tid uint32
}

// responseRead is the set of outbound responses one read on a worker completed.
type responseRead struct {
	tsNs uint64
	recs []readResponse
}

type readResponse struct {
	rec    *L7Record
	status int
	length int64 // Content-Length, or -1 if unknown
}

// writeMatch is a pending read response a downstream write matched.
type writeMatch struct {
	rr   *responseRead
	rec  *L7Record
	e    *l7InEntry // the written request's entry among rec's candidates
	late bool       // the read is older than responsePairWindowNs
}

// ambiguousWrite is a write that matched more than one read.
type ambiguousWrite struct {
	tsNs    uint64
	in      *L7Record
	matches []writeMatch
}

// fallbackPair tracks an outbound record paired by the tuple fallback until a
// downstream response write confirms or corrects it.
type fallbackPair struct {
	pid        uint32
	match      l7Match // the request-time pick and its candidates
	respReadNs uint64  // when its response was read; 0 until then
	held       bool    // emitted by its stream and waiting in d.held

	// Pairing debug only.
	readOn pidTid            // the worker that read its response
	reason unconfirmedReason // the most specific outcome a write gave it
}

type heldRecord struct {
	rec        *L7Record
	deadlineNs uint64
}

// forgetFallbackPairLocked stops tracking rec's fallback pair.
func (d *Decoder) forgetFallbackPairLocked(rec *L7Record, fp *fallbackPair) {
	delete(d.fallbackPairs, rec)
	for _, e := range fp.match.cands {
		e.candRefs--
	}
	if rec.XRequestID == "" {
		return
	}
	k := l7IDKey{pid: fp.pid, id: rec.XRequestID}
	l := d.fallbackByOutID[k]
	for i, r := range l {
		if r == rec {
			l = append(l[:i:i], l[i+1:]...)
			break
		}
	}
	if len(l) == 0 {
		delete(d.fallbackByOutID, k)
	} else {
		d.fallbackByOutID[k] = l
	}
}

// resetFallbackPairsLocked stops tracking every fallback pair, counting them unconfirmed.
func (d *Decoder) resetFallbackPairsLocked() {
	d.stats.FallbackPairsUnconfirmed += uint64(len(d.fallbackPairs))
	for rec, fp := range d.fallbackPairs {
		d.debugUnconfirmedLocked(rec, fp)
		for _, e := range fp.match.cands {
			e.candRefs--
		}
	}
	d.fallbackPairs = make(map[*L7Record]*fallbackPair)
	d.fallbackByOutID = make(map[l7IDKey][]*L7Record)
}

// markFallbackPairLocked records that rec was paired by the tuple fallback.
func (d *Decoder) markFallbackPairLocked(rec *L7Record, pid uint32, m l7Match) {
	if len(d.fallbackPairs) >= maxFallbackPairs {
		d.flushHeldLocked()
		d.resetFallbackPairsLocked()
	}
	d.fallbackPairs[rec] = &fallbackPair{pid: pid, match: m}
	for _, e := range m.cands {
		e.candRefs++
	}
	if rec.XRequestID != "" {
		k := l7IDKey{pid: pid, id: rec.XRequestID}
		d.fallbackByOutID[k] = append(d.fallbackByOutID[k], rec)
	}
}

// noteResponseReadLocked records that the read in hdr carried the response to the
// outbound request rec.
func (d *Decoder) noteResponseReadLocked(hdr mesh.EventHeader, rec *L7Record, status int, length int64) {
	if fp := d.fallbackPairs[rec]; fp != nil && fp.respReadNs == 0 {
		fp.respReadNs = hdr.TsNs
		fp.readOn = pidTid{pid: hdr.Pid, tid: hdr.Tid}
	}
	k := pidTid{pid: hdr.Pid, tid: hdr.Tid}
	reads := pruneReads(d.respReads[k], hdr.TsNs)
	if n := len(reads); n > 0 && reads[n-1].tsNs == hdr.TsNs {
		reads[n-1].recs = append(reads[n-1].recs, readResponse{rec: rec, status: status, length: length})
		d.respReads[k] = reads
		return
	}
	if len(reads) >= maxPendingReadsPerWorker {
		reads[0] = nil
		reads = reads[1:]
	}
	if _, ok := d.respReads[k]; !ok && len(d.respReads) >= maxFallbackPairs {
		d.respReads = make(map[pidTid][]*responseRead)
	}
	d.respReads[k] = append(reads, &responseRead{tsNs: hdr.TsNs, recs: []readResponse{{rec: rec, status: status, length: length}}})
}

// pruneReads drops reads too old to count for a write at nowNs.
func pruneReads(reads []*responseRead, nowNs uint64) []*responseRead {
	i := 0
	for i < len(reads) && (len(reads[i].recs) == 0 || nowNs > reads[i].tsNs && nowNs-reads[i].tsNs > responsePairHoldNs) {
		reads[i] = nil
		i++
	}
	return reads[i:]
}

// dropResponseReadsLocked forgets the pending reads of a worker whose downstream
// write could not be parsed: a later write must not match a read this one answered.
func (d *Decoder) dropResponseReadsLocked(hdr mesh.EventHeader) {
	delete(d.respReads, pidTid{pid: hdr.Pid, tid: hdr.Tid})
}

// confirmResponseWriteLocked handles Envoy writing the final response, with status
// code status and Content-Length length (-1 if unknown), to the inbound request in
// (a waypoint inner request or a sidecar Leg 1 request).
func (d *Decoder) confirmResponseWriteLocked(hdr mesh.EventHeader, in *L7Record, status int, length int64) {
	if in == nil {
		return
	}
	k := pidTid{pid: hdr.Pid, tid: hdr.Tid}
	reads := pruneReads(d.respReads[k], hdr.TsNs)
	if len(reads) == 0 {
		delete(d.respReads, k)
	} else {
		d.respReads[k] = reads
	}
	// Earlier ambiguous writes on this worker, still within the window.
	amb := d.ambWrites[k][:0]
	for _, w := range d.ambWrites[k] {
		if hdr.TsNs-w.tsNs <= responsePairWindowNs {
			amb = append(amb, w)
		}
	}
	defer func() {
		if len(amb) == 0 {
			delete(d.ambWrites, k)
			return
		}
		if _, ok := d.ambWrites[k]; !ok && len(d.ambWrites) >= maxFallbackPairs {
			d.ambWrites = make(map[pidTid][]*ambiguousWrite)
		}
		d.ambWrites[k] = amb
	}()

	var matches []writeMatch
	for _, rr := range reads {
		late := hdr.TsNs > rr.tsNs && hdr.TsNs-rr.tsNs > responsePairWindowNs
		for _, r := range rr.recs {
			if r.status != status || (r.length >= 0 && length >= 0 && r.length != length) {
				continue
			}
			fp := d.fallbackPairs[r.rec]
			if fp == nil {
				continue
			}
			e := candidateFor(fp.match.cands, in)
			if e == nil {
				continue
			}
			if e.exact {
				// in was paired by an exact ID with another outbound
				if d.cfg.PairingDebug {
					d.debugWriteLocked(k, hdr.TsNs, in, reads, nil, amb, true)
				}
				return
			}
			matches = append(matches, writeMatch{rr: rr, rec: r.rec, e: e, late: late})
		}
	}

	if d.cfg.PairingDebug {
		d.debugWriteLocked(k, hdr.TsNs, in, reads, matches, amb, false)
	}
	switch {
	case len(matches) == 0:
		return
	case len(matches) == 1:
		m := matches[0]
		removeReadResponse(m.rr, m.rec)
		if m.late {
			return // answered, but too late to tell it from another read
		}
		d.settleMatchLocked(m)
		amb = d.eliminateLocked(amb)
		return
	case len(matches) == 2 && !matches[0].late && !matches[1].late && matches[0].rr != matches[1].rr:
		// Two writes for requests that went upstream, matching the same two reads:
		// settle them in read order.
		for i := len(amb) - 1; i >= 0; i-- {
			w := amb[i]
			if w.in == in || !sameReads(w.matches, matches) || !writesWentUpstream(w.matches[0].e, matches[0].e) {
				continue
			}
			amb = append(amb[:i:i], amb[i+1:]...)
			first, second := matches[0].rec, matches[1].rec
			for _, pm := range w.matches {
				if pm.rec == first {
					removeReadResponse(pm.rr, pm.rec)
					d.settleMatchLocked(pm)
				}
			}
			for _, m := range matches {
				if m.rec == second {
					removeReadResponse(m.rr, m.rec)
					d.settleMatchLocked(m)
				}
			}
			amb = d.eliminateLocked(amb)
			return
		}
	}
	// Ambiguous: keep it, so later writes can settle it by elimination or read order.
	if len(amb) >= maxAmbiguousWritesPerWorker {
		amb = amb[1:]
	}
	amb = append(amb, &ambiguousWrite{tsNs: hdr.TsNs, in: in, matches: matches})
}

// eliminateLocked settles ambiguous writes left with a single read that is still
// unanswered, repeating while that narrows others. Only a write whose request went
// upstream is settled this way; a local reply's request did not.
func (d *Decoder) eliminateLocked(amb []*ambiguousWrite) []*ambiguousWrite {
	for changed := true; changed; {
		changed = false
		kept := amb[:0]
		for _, w := range amb {
			var rem []writeMatch
			for _, m := range w.matches {
				if d.fallbackPairs[m.rec] != nil && hasReadResponse(m.rr, m.rec) {
					rem = append(rem, m)
				}
			}
			w.matches = rem
			switch {
			case len(rem) == 0:
				continue
			case len(rem) == 1 && !rem[0].late && rem[0].e.owner != nil:
				removeReadResponse(rem[0].rr, rem[0].rec)
				d.settleMatchLocked(rem[0])
				changed = true
				continue
			}
			kept = append(kept, w)
		}
		amb = kept
	}
	if d.cfg.PairingDebug {
		d.debugUnsettledLocked(amb)
	}
	return amb
}

func hasReadResponse(rr *responseRead, rec *L7Record) bool {
	for _, r := range rr.recs {
		if r.rec == rec {
			return true
		}
	}
	return false
}

// writesWentUpstream reports whether both written requests were dispatched upstream:
// a fallback pick took each one's entry. A local reply's request never was, so it
// cannot take part in read-order settling.
func writesWentUpstream(a, b *l7InEntry) bool {
	return a != b && a.owner != nil && b.owner != nil
}

func (d *Decoder) settleMatchLocked(m writeMatch) {
	if fp := d.fallbackPairs[m.rec]; fp != nil {
		d.applyResponsePairLocked(m.rec, fp, m.e)
	}
}

func removeReadResponse(rr *responseRead, rec *L7Record) {
	for i, r := range rr.recs {
		if r.rec == rec {
			rr.recs = append(rr.recs[:i:i], rr.recs[i+1:]...)
			return
		}
	}
}

// sameReads reports whether two writes matched the same read responses.
func sameReads(a, b []writeMatch) bool {
	if len(a) != len(b) {
		return false
	}
	for _, x := range a {
		found := false
		for _, y := range b {
			if x.rec == y.rec {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func candidateFor(cands []*l7InEntry, in *L7Record) *l7InEntry {
	for _, e := range cands {
		if e.req == in {
			return e
		}
	}
	return nil
}

// applyResponsePairLocked settles rec's fallback pair on inbound entry e, together
// with the still-tracked records of earlier attempts of the same outbound request
// (same x-request-id), which a retry's response write settles too.
func (d *Decoder) applyResponsePairLocked(rec *L7Record, fp *fallbackPair, e *l7InEntry) {
	taken := fp.match.entry
	if rec.XRequestID != "" {
		attempts := append([]*L7Record(nil), d.fallbackByOutID[l7IDKey{pid: fp.pid, id: rec.XRequestID}]...)
		for _, r := range attempts {
			if afp := d.fallbackPairs[r]; r != rec && afp != nil {
				d.settleFallbackPairLocked(r, afp, e)
			}
		}
	}
	d.settleFallbackPairLocked(rec, fp, e)
	d.waypointL7.rebindOut(fp.pid, rec.XRequestID, e)
	if e != taken {
		d.reassignTakenLocked(rec, e, taken)
	}
}

func (d *Decoder) settleFallbackPairLocked(rec *L7Record, fp *fallbackPair, e *l7InEntry) {
	d.forgetFallbackPairLocked(rec, fp)
	if e == fp.match.entry {
		d.stats.FallbackPairsConfirmed++
	} else {
		d.debugCorrectedLocked(rec, fp, e)
		setPairSource(rec, e)
		d.stats.FallbackPairsCorrected++
	}
	if fp.held {
		d.appendL7RecordLocked(*rec)
	}
}

func setPairSource(rec *L7Record, e *l7InEntry) {
	rec.OriginalSource = e.originalSource
	if e.peerOuterStreamID != 0 {
		rec.PeerOuterStreamID = e.peerOuterStreamID
	}
}

// reassignTakenLocked runs after rec was corrected from entry taken to entry e. If a
// pending fallback pair took e, it is wrong: when taken is its only other candidate
// it is settled on taken (the two picks were swapped); otherwise taken is released
// for the outbound it belongs to. If no pending pair took e, taken is released unless a
// pending pair could still turn out to be its outbound.
func (d *Decoder) reassignTakenLocked(rec *L7Record, e, taken *l7InEntry) {
	other := e.owner
	if other != nil && !sameRequest(other, rec) {
		if p := d.fallbackPairs[other]; p != nil && p.match.entry == e {
			e.owner = rec
			// Elimination needs every other candidate still unanswered: once the pair's
			// response was read, an answered candidate may be the inbound it served.
			eliminate := !(p.respReadNs != 0 && hasRetiredCandidate(p.match.cands, e))
			if eliminate && onlyOtherCandidate(p.match.cands, e) == taken && taken.owner != nil && sameRequest(taken.owner, rec) {
				// The swap is settled by elimination.
				taken.owner = other
				d.forgetFallbackPairLocked(other, p)
				d.debugCorrectedLocked(other, p, taken)
				setPairSource(other, taken)
				d.stats.FallbackPairsCorrected++
				d.waypointL7.rebindOut(p.pid, other.XRequestID, taken)
				if p.held {
					d.appendL7RecordLocked(*other)
				}
				return
			}
			d.waypointL7.release(taken, rec)
			return
		}
		// The pair that took e may already be emitted unconfirmed (its own write was
		// lost); the same elimination still corrects its record before the drain.
		if ep := d.unconfirmed[other]; ep != nil && ep.fp.match.entry == e {
			e.owner = rec
			p := ep.fp
			eliminate := !(p.respReadNs != 0 && hasRetiredCandidate(p.match.cands, e))
			if eliminate && onlyOtherCandidate(p.match.cands, e) == taken && taken.owner != nil && sameRequest(taken.owner, rec) {
				taken.owner = other
				d.correctEmittedLocked(other, ep, taken)
				d.waypointL7.rebindOut(p.pid, other.XRequestID, taken)
				return
			}
		}
	}
	if taken.candRefs == 0 {
		d.waypointL7.release(taken, rec)
	}
}

// onlyOtherCandidate returns the single candidate other than e that can still be
// paired, or nil if there is not exactly one.
func onlyOtherCandidate(cands []*l7InEntry, e *l7InEntry) *l7InEntry {
	var only *l7InEntry
	for _, c := range cands {
		if c == e || c.retired || c.exact {
			continue
		}
		if only != nil {
			return nil
		}
		only = c
	}
	return only
}

func hasRetiredCandidate(cands []*l7InEntry, e *l7InEntry) bool {
	for _, c := range cands {
		if c != e && c.retired {
			return true
		}
	}
	return false
}

// sameRequest reports whether a and b are attempts of one outbound request.
func sameRequest(a, b *L7Record) bool {
	return a == b || (a.XRequestID != "" && a.XRequestID == b.XRequestID)
}

// emitL7Locked emits a completed record, holding a fallback-paired one until its
// downstream response write or the hold deadline.
func (d *Decoder) emitL7Locked(rec *L7Record) {
	fp, ok := d.fallbackPairs[rec]
	if !ok || fp.held {
		d.appendL7RecordLocked(*rec)
		return
	}
	if fp.respReadNs == 0 || fp.respReadNs+responsePairHoldNs < d.nowNs {
		// No response read, or its write is overdue: nothing can confirm it any more.
		d.emitUnconfirmedLocked(rec, fp)
		return
	}
	fp.held = true
	d.held = append(d.held, heldRecord{rec: rec, deadlineNs: fp.respReadNs + responsePairHoldNs})
}

// expireHeldLocked emits held records whose deadline passed before nowNs.
func (d *Decoder) expireHeldLocked(nowNs uint64) {
	i := 0
	for ; i < len(d.held) && d.held[i].deadlineNs < nowNs; i++ {
		d.releaseHeldLocked(d.held[i].rec)
		d.held[i] = heldRecord{}
	}
	d.held = d.held[i:]
}

// flushHeldLocked emits every held record unconfirmed.
func (d *Decoder) flushHeldLocked() {
	for i, h := range d.held {
		d.releaseHeldLocked(h.rec)
		d.held[i] = heldRecord{}
	}
	d.held = d.held[:0]
}

func (d *Decoder) releaseHeldLocked(rec *L7Record) {
	fp, ok := d.fallbackPairs[rec]
	if !ok || !fp.held {
		return // already confirmed and emitted
	}
	d.emitUnconfirmedLocked(rec, fp)
}

// emittedPair is a fallback pair emitted unconfirmed, kept until the next Drain so a
// later swap can still correct the emitted record.
type emittedPair struct {
	fp     *fallbackPair
	abs    uint64            // absolute index of the emitted copy in l7Records
	reason unconfirmedReason // pairing debug: why it was emitted unconfirmed
}

// emitUnconfirmedLocked emits rec unconfirmed and keeps its pair until the next Drain.
func (d *Decoder) emitUnconfirmedLocked(rec *L7Record, fp *fallbackPair) {
	d.forgetFallbackPairLocked(rec, fp)
	d.stats.FallbackPairsUnconfirmed++
	r := d.debugUnconfirmedLocked(rec, fp)
	if len(d.unconfirmed) >= maxFallbackPairs {
		d.unconfirmed = make(map[*L7Record]*emittedPair)
	}
	d.unconfirmed[rec] = &emittedPair{fp: fp, abs: d.l7Evicted + uint64(len(d.l7Records)), reason: r}
	d.appendL7RecordLocked(*rec)
}

// correctEmittedLocked sets the source of an emitted unconfirmed record to entry e,
// in the record and in its emitted copy if that is still undrained.
func (d *Decoder) correctEmittedLocked(rec *L7Record, ep *emittedPair, e *l7InEntry) {
	delete(d.unconfirmed, rec)
	if d.cfg.PairingDebug {
		d.countUnconfirmed(ep.reason, -1)
		d.debugCorrectedLocked(rec, ep.fp, e)
	}
	setPairSource(rec, e)
	if ep.abs >= d.l7Evicted {
		if i := ep.abs - d.l7Evicted; i < uint64(len(d.l7Records)) {
			setPairSource(&d.l7Records[i], e)
		}
	}
	d.stats.FallbackPairsUnconfirmed--
	d.stats.FallbackPairsCorrected++
}

// pruneResponsePairingLocked drops pending reads and ambiguous writes too old to
// matter, so workers that stopped writing do not keep them.
func (d *Decoder) pruneResponsePairingLocked(nowNs uint64) {
	nowNs = max(nowNs, d.nowNs)
	for k, reads := range d.respReads {
		if reads = pruneReads(reads, nowNs); len(reads) == 0 {
			delete(d.respReads, k)
		} else {
			d.respReads[k] = reads
		}
	}
	for k, ws := range d.ambWrites {
		if n := len(ws); n == 0 || (nowNs > ws[n-1].tsNs && nowNs-ws[n-1].tsNs > responsePairWindowNs) {
			delete(d.ambWrites, k)
		}
	}
}
