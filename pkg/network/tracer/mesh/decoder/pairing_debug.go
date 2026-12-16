// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package decoder

import (
	"fmt"
	"strings"
	"sync"
	"time"
)

// Pairing debug (Config.PairingDebug) counts why fallback pairs were emitted
// unconfirmed and reports each unconfirmed or corrected pair to
// Config.PairingDebugLog, with the downstream writes its worker made while the pair
// was held.

// unconfirmedReason says why a fallback pair was emitted unconfirmed. The write
// outcomes are ordered: a pair keeps the most specific one any write gave it.
type unconfirmedReason uint8

const (
	reasonNone unconfirmedReason = iota
	reasonWriteNoMatch
	reasonWriteLate
	reasonWriteAmbiguous
	reasonUnsettled
	reasonNoRead
	reasonNoWrite
)

var reasonNames = [...]string{
	reasonNone:           "none",
	reasonWriteNoMatch:   "write_no_match",
	reasonWriteLate:      "write_late",
	reasonWriteAmbiguous: "write_ambiguous",
	reasonUnsettled:      "unsettled",
	reasonNoRead:         "no_response_read",
	reasonNoWrite:        "no_write",
}

func (r unconfirmedReason) String() string { return reasonNames[r] }

// maxDebugWritesPerWorker bounds the downstream writes remembered per worker.
const maxDebugWritesPerWorker = 64

// PairingDebugWrite is a downstream response write on the worker that read a pair's
// response, and how many pending reads it matched (-1: its request was paired by an
// exact ID, so it matched nothing).
type PairingDebugWrite struct {
	TsNs    uint64
	Matches int
}

// PairingDebugEvent describes a fallback pair emitted unconfirmed or corrected.
type PairingDebugEvent struct {
	Outcome         string // "unconfirmed" or "corrected"
	Reason          string // why it stayed unconfirmed; empty when corrected
	XRequestID      string // the outbound request's x-request-id
	Pid             uint32
	Tid             uint32 // the worker that read the response; 0 if none was read
	PickedSource    string // the request-time pick
	CorrectedSource string // empty unless corrected
	Candidates      int
	RespReadNs      uint64 // 0 if no response was read
	Writes          []PairingDebugWrite
}

func (e PairingDebugEvent) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "mesh pairing: outcome=%s", e.Outcome)
	if e.Reason != "" {
		fmt.Fprintf(&b, " reason=%s", e.Reason)
	}
	fmt.Fprintf(&b, " x_request_id=%q pid=%d tid=%d picked=%s", e.XRequestID, e.Pid, e.Tid, e.PickedSource)
	if e.CorrectedSource != "" {
		fmt.Fprintf(&b, " corrected=%s", e.CorrectedSource)
	}
	fmt.Fprintf(&b, " candidates=%d resp_read_ns=%d writes=[", e.Candidates, e.RespReadNs)
	for i, w := range e.Writes {
		if i > 0 {
			b.WriteByte(' ')
		}
		fmt.Fprintf(&b, "%d:%d", w.TsNs, w.Matches)
	}
	b.WriteByte(']')
	return b.String()
}

// NewRateLimitedPairingLog returns a PairingDebugLog that passes at most perSec
// events a second to logf, reporting how many it dropped on the next line it passes.
func NewRateLimitedPairingLog(perSec int, logf func(string), now func() time.Time) func(PairingDebugEvent) {
	var (
		mu         sync.Mutex
		window     time.Time
		sent       int
		suppressed int
	)
	return func(e PairingDebugEvent) {
		mu.Lock()
		t := now()
		if t.Sub(window) >= time.Second {
			window, sent = t, 0
		}
		if sent >= perSec {
			suppressed++
			mu.Unlock()
			return
		}
		sent++
		dropped := suppressed
		suppressed = 0
		mu.Unlock()
		line := e.String()
		if dropped > 0 {
			line += fmt.Sprintf(" suppressed=%d", dropped)
		}
		logf(line)
	}
}

// noteDebugReason raises fp's write outcome to r.
func noteDebugReason(fp *fallbackPair, r unconfirmedReason) {
	if fp != nil && r > fp.reason {
		fp.reason = r
	}
}

// debugWriteLocked records a downstream write on worker k for pairing debug, and the
// outcome it gave the pairs whose responses the worker read: a write that matched no
// read marks the pending pairs listing its request, a late unique match marks its
// pair, and an ambiguous write marks the pairs it matched (unsettled when another
// pending ambiguous write already matched one of them).
func (d *Decoder) debugWriteLocked(k pidTid, tsNs uint64, in *L7Record, reads []*responseRead, matches []writeMatch, amb []*ambiguousWrite, exact bool) {
	n := len(matches)
	if exact {
		n = -1
	}
	ws := d.debugWrites[k]
	i := 0
	for i < len(ws) && tsNs > ws[i].TsNs && tsNs-ws[i].TsNs > 2*responsePairHoldNs {
		i++
	}
	ws = ws[i:]
	if len(ws) >= maxDebugWritesPerWorker {
		ws = ws[1:]
	}
	if _, ok := d.debugWrites[k]; !ok && len(d.debugWrites) >= maxFallbackPairs {
		d.debugWrites = make(map[pidTid][]PairingDebugWrite)
	}
	d.debugWrites[k] = append(ws, PairingDebugWrite{TsNs: tsNs, Matches: n})

	switch {
	case n < 0:
	case n == 0:
		for _, rr := range reads {
			for _, r := range rr.recs {
				if fp := d.fallbackPairs[r.rec]; fp != nil && candidateFor(fp.match.cands, in) != nil {
					noteDebugReason(fp, reasonWriteNoMatch)
				}
			}
		}
	case n == 1:
		if matches[0].late {
			noteDebugReason(d.fallbackPairs[matches[0].rec], reasonWriteLate)
		}
	default:
		for _, m := range matches {
			r := reasonWriteAmbiguous
			for _, w := range amb {
				for _, pm := range w.matches {
					if pm.rec == m.rec {
						r = reasonUnsettled
					}
				}
			}
			noteDebugReason(d.fallbackPairs[m.rec], r)
		}
	}
}

// debugUnsettledLocked marks the pairs an elimination pass left ambiguous.
func (d *Decoder) debugUnsettledLocked(amb []*ambiguousWrite) {
	for _, w := range amb {
		for _, m := range w.matches {
			noteDebugReason(d.fallbackPairs[m.rec], reasonUnsettled)
		}
	}
}

// classifyUnconfirmed says why fp is being emitted unconfirmed.
func classifyUnconfirmed(fp *fallbackPair) unconfirmedReason {
	switch {
	case fp.respReadNs == 0:
		return reasonNoRead
	case fp.reason == reasonNone:
		return reasonNoWrite
	}
	return fp.reason
}

func (d *Decoder) countUnconfirmed(r unconfirmedReason, delta int) {
	var c *uint64
	switch r {
	case reasonNoRead:
		c = &d.stats.FallbackUnconfirmedNoRead
	case reasonNoWrite:
		c = &d.stats.FallbackUnconfirmedNoWrite
	case reasonWriteNoMatch:
		c = &d.stats.FallbackUnconfirmedWriteNoMatch
	case reasonWriteLate:
		c = &d.stats.FallbackUnconfirmedWriteLate
	case reasonWriteAmbiguous:
		c = &d.stats.FallbackUnconfirmedWriteAmbiguous
	case reasonUnsettled:
		c = &d.stats.FallbackUnconfirmedUnsettled
	default:
		return
	}
	*c = uint64(int64(*c) + int64(delta))
}

// debugUnconfirmedLocked counts and reports rec's pair as emitted unconfirmed, and
// returns the reason.
func (d *Decoder) debugUnconfirmedLocked(rec *L7Record, fp *fallbackPair) unconfirmedReason {
	if !d.cfg.PairingDebug {
		return reasonNone
	}
	r := classifyUnconfirmed(fp)
	d.countUnconfirmed(r, 1)
	d.reportPairLocked("unconfirmed", r.String(), rec, fp, nil)
	return r
}

// debugCorrectedLocked reports rec's pair as corrected to e.
func (d *Decoder) debugCorrectedLocked(rec *L7Record, fp *fallbackPair, e *l7InEntry) {
	if d.cfg.PairingDebug {
		d.reportPairLocked("corrected", "", rec, fp, e)
	}
}

func (d *Decoder) reportPairLocked(outcome, reason string, rec *L7Record, fp *fallbackPair, e *l7InEntry) {
	if d.cfg.PairingDebugLog == nil {
		return
	}
	ev := PairingDebugEvent{
		Outcome:    outcome,
		Reason:     reason,
		XRequestID: rec.XRequestID,
		Pid:        fp.pid,
		Tid:        fp.readOn.tid,
		Candidates: len(fp.match.cands),
		RespReadNs: fp.respReadNs,
	}
	if fp.match.entry != nil {
		ev.PickedSource = fp.match.entry.originalSource
	}
	if e != nil {
		ev.CorrectedSource = e.originalSource
	}
	if fp.respReadNs != 0 {
		for _, w := range d.debugWrites[fp.readOn] {
			if w.TsNs >= fp.respReadNs && w.TsNs-fp.respReadNs <= responsePairHoldNs {
				ev.Writes = append(ev.Writes, w)
			}
		}
	}
	d.cfg.PairingDebugLog(ev)
}
