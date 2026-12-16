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
// downstream write, for responsePairWindowNs. A downstream write for an inbound
// request matches the oldest pending read whose outbound record was a fallback pair
// with that inbound among its candidates; Envoy activates downstream writes in the
// order it read the upstream responses. A read that completed several outbound
// responses absorbs a matching write without correcting anything. Exact-ID pairs are
// left alone.
const (
	// responsePairWindowNs bounds the gap between the upstream response read and the
	// downstream response write.
	responsePairWindowNs = uint64(time.Millisecond)
	// responsePairHoldNs is how long after its response read a fallback-paired record
	// is held for the downstream write before it is emitted unconfirmed.
	responsePairHoldNs = uint64(10 * time.Millisecond)
	// maxFallbackPairs bounds the fallback-paired records tracked at once, and the
	// workers with pending reads.
	maxFallbackPairs = 16384
	// maxPendingReadsPerWorker bounds the unmatched response reads kept per worker.
	maxPendingReadsPerWorker = 64
)

type pidTid struct {
	pid uint32
	tid uint32
}

// responseRead is the set of outbound requests whose responses one read on a worker
// completed.
type responseRead struct {
	tsNs uint64
	recs []*L7Record
	// multi: the read completed more than one response, so none of them is matched.
	multi bool
	// serverError: a 5xx response. Envoy may retry it rather than write it
	// downstream, so it can confirm a pair but never correct one.
	serverError bool
}

// fallbackPair tracks an outbound record paired by the tuple fallback until a
// downstream response write confirms or corrects it.
type fallbackPair struct {
	pid        uint32
	match      l7Match // the request-time pick and its candidates
	respReadNs uint64  // when its response was read; 0 until then
	held       bool    // emitted by its stream and waiting in d.held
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
	for _, fp := range d.fallbackPairs {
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
func (d *Decoder) noteResponseReadLocked(hdr mesh.EventHeader, rec *L7Record, serverError bool) {
	if fp := d.fallbackPairs[rec]; fp != nil && fp.respReadNs == 0 {
		fp.respReadNs = hdr.TsNs
	}
	k := pidTid{pid: hdr.Pid, tid: hdr.Tid}
	reads := pruneReads(d.respReads[k], hdr.TsNs)
	if n := len(reads); n > 0 && reads[n-1].tsNs == hdr.TsNs {
		reads[n-1].recs = append(reads[n-1].recs, rec)
		reads[n-1].multi = true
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
	d.respReads[k] = append(reads, &responseRead{tsNs: hdr.TsNs, recs: []*L7Record{rec}, serverError: serverError})
}

// pruneReads drops reads too old for a write at nowNs to match.
func pruneReads(reads []*responseRead, nowNs uint64) []*responseRead {
	i := 0
	for i < len(reads) && nowNs > reads[i].tsNs && nowNs-reads[i].tsNs > responsePairWindowNs {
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

// confirmResponseWriteLocked handles Envoy writing the final response to the inbound
// request in (a waypoint inner request or a sidecar Leg 1 request).
func (d *Decoder) confirmResponseWriteLocked(hdr mesh.EventHeader, in *L7Record) {
	if in == nil {
		return
	}
	k := pidTid{pid: hdr.Pid, tid: hdr.Tid}
	reads := pruneReads(d.respReads[k], hdr.TsNs)
	defer func() {
		if len(reads) == 0 {
			delete(d.respReads, k)
		} else {
			d.respReads[k] = reads
		}
	}()
	for ri, rr := range reads {
		for i, rec := range rr.recs {
			fp := d.fallbackPairs[rec]
			if fp == nil {
				continue
			}
			e := candidateFor(fp.match.cands, in)
			if e == nil {
				continue
			}
			if e.exact {
				return // in was paired by an exact ID with another outbound
			}
			if rr.multi {
				// Several responses in one read: which one this write answers is a guess.
				rr.recs = append(rr.recs[:i:i], rr.recs[i+1:]...)
				return
			}
			if rr.serverError && e != fp.match.entry {
				continue // likely retried, not written: look for the read this write answers
			}
			reads = append(reads[:ri:ri], reads[ri+1:]...)
			d.applyResponsePairLocked(rec, fp, e)
			return
		}
	}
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
}

func (d *Decoder) settleFallbackPairLocked(rec *L7Record, fp *fallbackPair, e *l7InEntry) {
	d.forgetFallbackPairLocked(rec, fp)
	if e == fp.match.entry {
		d.stats.FallbackPairsConfirmed++
	} else {
		rec.OriginalSource = e.originalSource
		if e.peerOuterStreamID != 0 {
			rec.PeerOuterStreamID = e.peerOuterStreamID
		}
		d.stats.FallbackPairsCorrected++
		// The entry the fallback took belongs to another outbound. Unless a pending
		// fallback pair could still turn out to be that outbound, it has not been
		// dispatched yet, so give the entry back.
		if fp.match.entry.candRefs == 0 {
			d.waypointL7.release(fp.match.entry, rec)
		}
	}
	if fp.held {
		d.appendL7RecordLocked(*rec)
	}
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
		d.forgetFallbackPairLocked(rec, fp)
		d.stats.FallbackPairsUnconfirmed++
		d.appendL7RecordLocked(*rec)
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
	d.forgetFallbackPairLocked(rec, fp)
	d.stats.FallbackPairsUnconfirmed++
	d.appendL7RecordLocked(*rec)
}
