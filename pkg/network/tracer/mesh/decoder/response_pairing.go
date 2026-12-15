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
// Envoy relays a response on the worker that read it: it reads the upstream
// response, then writes the downstream response before it reads anything else.
// When an outbound request's response is the only thing a worker read, and that
// worker writes an inbound request's response right after, the two are the same
// request. Request-side delays (fault injection, ext_authz, cold upstream pools)
// reorder dispatch but not this read-then-write step, so it fixes the pairs FIFO
// swaps when dispatch runs out of order. Exact-ID pairs are left alone.
const (
	// responsePairWindowNs bounds the gap between the upstream response read and the
	// downstream response write.
	responsePairWindowNs = uint64(time.Millisecond)
	// responsePairHoldNs is how long after its response read a fallback-paired record
	// is held for the downstream write before it is emitted unconfirmed.
	responsePairHoldNs = uint64(10 * time.Millisecond)
	// maxFallbackPairs bounds the fallback-paired records tracked at once.
	maxFallbackPairs = 16384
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
}

// fallbackPair tracks an outbound record paired by the tuple fallback until its
// downstream response write confirms or corrects it.
type fallbackPair struct {
	respReadNs uint64 // when its response was read; 0 until then
	held       bool   // emitted by its stream and waiting in d.held
}

type heldRecord struct {
	rec        *L7Record
	deadlineNs uint64
}

// markFallbackPairLocked records that rec was paired by the tuple fallback.
func (d *Decoder) markFallbackPairLocked(rec *L7Record) {
	if len(d.fallbackPairs) >= maxFallbackPairs {
		d.flushHeldLocked()
		d.fallbackPairs = make(map[*L7Record]*fallbackPair)
	}
	d.fallbackPairs[rec] = &fallbackPair{}
}

// clearResponseReadLocked forgets the last response read on a worker: any Envoy read
// breaks the read-then-write step.
func (d *Decoder) clearResponseReadLocked(hdr mesh.EventHeader) {
	if hdr.ProxyType == mesh.ProxyTypeEnvoy && hdr.Dir == mesh.DirectionRX {
		delete(d.respReads, pidTid{pid: hdr.Pid, tid: hdr.Tid})
	}
}

// noteResponseReadLocked records that the read in hdr carried the response to the
// outbound request rec.
func (d *Decoder) noteResponseReadLocked(hdr mesh.EventHeader, rec *L7Record) {
	k := pidTid{pid: hdr.Pid, tid: hdr.Tid}
	rr := d.respReads[k]
	if rr == nil || rr.tsNs != hdr.TsNs {
		if len(d.respReads) >= maxFallbackPairs {
			d.respReads = make(map[pidTid]*responseRead)
		}
		rr = &responseRead{tsNs: hdr.TsNs}
		d.respReads[k] = rr
	}
	rr.recs = append(rr.recs, rec)
	if fp := d.fallbackPairs[rec]; fp != nil && fp.respReadNs == 0 {
		fp.respReadNs = hdr.TsNs
	}
}

// confirmResponseWriteLocked handles Envoy writing the final response to an inbound
// request from source (inner stream peerOuterSID for a waypoint, 0 for sidecar Leg 1).
// If the worker's last read carried exactly one outbound response, within the window,
// that outbound request is this one.
func (d *Decoder) confirmResponseWriteLocked(hdr mesh.EventHeader, source string, peerOuterSID uint32) {
	k := pidTid{pid: hdr.Pid, tid: hdr.Tid}
	rr := d.respReads[k]
	if rr == nil {
		return
	}
	delete(d.respReads, k)
	if len(rr.recs) != 1 || source == "" || hdr.TsNs < rr.tsNs || hdr.TsNs-rr.tsNs > responsePairWindowNs {
		return
	}
	rec := rr.recs[0]
	fp, ok := d.fallbackPairs[rec]
	if !ok {
		return // exact-ID or unpaired
	}
	delete(d.fallbackPairs, rec)
	if rec.OriginalSource == source {
		d.stats.FallbackPairsConfirmed++
	} else {
		rec.OriginalSource = source
		if peerOuterSID != 0 {
			rec.PeerOuterStreamID = peerOuterSID
		}
		d.stats.FallbackPairsCorrected++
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
		delete(d.fallbackPairs, rec)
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
	delete(d.fallbackPairs, rec)
	d.stats.FallbackPairsUnconfirmed++
	d.appendL7RecordLocked(*rec)
}
