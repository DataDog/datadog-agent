// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package decoder

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/network/tracer/mesh"
)

func newDebugDecoder() (*Decoder, *[]PairingDebugEvent) {
	var events []PairingDebugEvent
	cfg := DefaultConfig()
	cfg.PairingDebug = true
	cfg.PairingDebugLog = func(e PairingDebugEvent) { events = append(events, e) }
	return New(cfg), &events
}

// leg1OutOfOrderWithIDs is leg1OutOfOrder with x-request-ids r1 (on A) and r2 (on B).
func leg1OutOfOrderWithIDs(dec *Decoder) {
	base := rpBaseTsNs
	dec.HandleEvent(leg1Event(leg1X, 10, base, rpReq))
	dec.HandleEvent(leg1Event(leg1Y, 10, base+1*ms, rpReq))
	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionTX, 10, base+2*ms, leg2WithID("r1")))
	dec.HandleEvent(wpEvent(rpLeg2B, mesh.DirectionTX, 10, base+5*ms, leg2WithID("r2")))
}

func eventFor(t *testing.T, events []PairingDebugEvent, id string) PairingDebugEvent {
	t.Helper()
	for _, e := range events {
		if e.XRequestID == id {
			return e
		}
	}
	require.Failf(t, "no pairing debug event", "x-request-id %s", id)
	return PairingDebugEvent{}
}

// Without the flag nothing is counted or reported.
func TestPairingDebugOff(t *testing.T) {
	called := false
	cfg := DefaultConfig()
	cfg.PairingDebugLog = func(PairingDebugEvent) { called = true }
	dec := New(cfg)
	base := rpBaseTsNs
	leg1OutOfOrder(dec)
	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionRX, 10, base+10*ms, rpResp))
	dec.HandleEvent(wpEvent(rpLeg2B, mesh.DirectionRX, 10, base+10*ms+100*us, rpResp))
	dec.HandleEvent(leg1Response(leg1Y, 10, base+10*ms+300*us, rpResp, false))
	dec.Drain(base + 50*ms)

	st := dec.Stats()
	assert.Equal(t, uint64(2), st.FallbackPairsUnconfirmed)
	assert.Zero(t, st.FallbackUnconfirmedWriteAmbiguous)
	assert.False(t, called)
	assert.Empty(t, dec.debugWrites)
}

// A single write matching both reads leaves both pairs ambiguous; the log lists the
// write with its two matches.
func TestPairingDebugAmbiguous(t *testing.T) {
	dec, events := newDebugDecoder()
	base := rpBaseTsNs
	leg1OutOfOrderWithIDs(dec)
	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionRX, 10, base+10*ms, rpResp))
	dec.HandleEvent(wpEvent(rpLeg2B, mesh.DirectionRX, 10, base+10*ms+100*us, rpResp))
	dec.HandleEvent(leg1Response(leg1Y, 10, base+10*ms+300*us, rpResp, false))
	dec.Drain(base + 50*ms)

	st := dec.Stats()
	assert.Equal(t, uint64(2), st.FallbackPairsUnconfirmed)
	assert.Equal(t, uint64(2), st.FallbackUnconfirmedWriteAmbiguous)
	require.Len(t, *events, 2)
	e := eventFor(t, *events, "r1")
	assert.Equal(t, "unconfirmed", e.Outcome)
	assert.Equal(t, "write_ambiguous", e.Reason)
	assert.Equal(t, leg1SrcX, e.PickedSource)
	assert.Empty(t, e.CorrectedSource)
	assert.Equal(t, uint32(10), e.Tid)
	assert.Equal(t, base+10*ms, e.RespReadNs)
	assert.Equal(t, 2, e.Candidates)
	assert.Equal(t, []PairingDebugWrite{{TsNs: base + 10*ms + 300*us, Matches: 2}}, e.Writes)
}

// A write past the window that only matches one read leaves that pair late; a pair
// whose response was never read is counted as such.
func TestPairingDebugLateAndNoRead(t *testing.T) {
	dec, events := newDebugDecoder()
	base := rpBaseTsNs
	leg1OutOfOrderWithIDs(dec)
	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionRX, 10, base+10*ms, rpResp))
	dec.HandleEvent(leg1Response(leg1Y, 10, base+10*ms+responsePairWindowNs+1, rpResp, false))
	dec.Drain(base + 50*ms)

	st := dec.Stats()
	assert.Equal(t, uint64(1), st.FallbackUnconfirmedWriteLate)
	assert.Equal(t, "write_late", eventFor(t, *events, "r1").Reason)
	assert.Equal(t, uint64(1), st.FallbackUnconfirmedNoRead)
	e := eventFor(t, *events, "r2")
	assert.Equal(t, "no_response_read", e.Reason)
	assert.Zero(t, e.Tid)
	assert.Empty(t, e.Writes)
}

// A read with no write at all, and a read whose candidate's write has another status.
func TestPairingDebugNoWriteAndNoMatch(t *testing.T) {
	dec, events := newDebugDecoder()
	base := rpBaseTsNs
	leg1OutOfOrderWithIDs(dec)
	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionRX, 10, base+10*ms, rpResp))
	dec.HandleEvent(wpEvent(rpLeg2B, mesh.DirectionRX, 20, base+10*ms, rpResp))
	notFound := []byte("HTTP/1.1 404 Not Found\r\nContent-Length: 0\r\n\r\n")
	dec.HandleEvent(leg1Response(leg1Y, 10, base+10*ms+200*us, notFound, false))
	dec.Drain(base + 50*ms)

	st := dec.Stats()
	assert.Equal(t, uint64(1), st.FallbackUnconfirmedWriteNoMatch)
	e := eventFor(t, *events, "r1")
	assert.Equal(t, "write_no_match", e.Reason)
	assert.Equal(t, []PairingDebugWrite{{TsNs: base + 10*ms + 200*us, Matches: 0}}, e.Writes)
	assert.Equal(t, uint64(1), st.FallbackUnconfirmedNoWrite)
	e = eventFor(t, *events, "r2")
	assert.Equal(t, "no_write", e.Reason)
	assert.Equal(t, uint32(20), e.Tid)
}

// Corrections are reported with the picked and corrected sources, the swap's second
// pair included.
func TestPairingDebugCorrected(t *testing.T) {
	dec, events := newDebugDecoder()
	base := rpBaseTsNs
	leg1OutOfOrderWithIDs(dec)
	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionRX, 10, base+10*ms, rpResp))
	dec.HandleEvent(leg1Response(leg1Y, 10, base+10*ms+200*us, rpResp, false))
	dec.HandleEvent(wpEvent(rpLeg2B, mesh.DirectionRX, 10, base+20*ms, rpResp))
	dec.HandleEvent(leg1Response(leg1X, 10, base+20*ms+300*us, rpResp, false))
	dec.Drain(base + 50*ms)

	require.Len(t, *events, 2)
	e := eventFor(t, *events, "r1")
	assert.Equal(t, "corrected", e.Outcome)
	assert.Equal(t, leg1SrcX, e.PickedSource)
	assert.Equal(t, leg1SrcY, e.CorrectedSource)
	assert.Equal(t, []PairingDebugWrite{{TsNs: base + 10*ms + 200*us, Matches: 1}}, e.Writes)
	e = eventFor(t, *events, "r2")
	assert.Equal(t, "corrected", e.Outcome)
	assert.Equal(t, leg1SrcY, e.PickedSource)
	assert.Equal(t, leg1SrcX, e.CorrectedSource)
	st := dec.Stats()
	assert.Zero(t, st.FallbackUnconfirmedNoRead+st.FallbackUnconfirmedNoWrite+st.FallbackUnconfirmedWriteNoMatch+
		st.FallbackUnconfirmedWriteLate+st.FallbackUnconfirmedWriteAmbiguous+st.FallbackUnconfirmedUnsettled)
}

func TestPairingDebugEventString(t *testing.T) {
	e := PairingDebugEvent{
		Outcome: "corrected", XRequestID: "r1", Pid: 7, Tid: 10, PickedSource: "a:1", CorrectedSource: "b:2",
		Candidates: 2, RespReadNs: 5, Writes: []PairingDebugWrite{{TsNs: 6, Matches: 1}, {TsNs: 8, Matches: 2}},
	}
	assert.Equal(t, `mesh pairing: outcome=corrected x_request_id="r1" pid=7 tid=10 picked=a:1 corrected=b:2 candidates=2 resp_read_ns=5 writes=[6:1 8:2]`, e.String())
}

func TestRateLimitedPairingLog(t *testing.T) {
	now := time.Unix(100, 0)
	var lines []string
	logf := NewRateLimitedPairingLog(2, func(s string) { lines = append(lines, s) }, func() time.Time { return now })
	e := PairingDebugEvent{Outcome: "unconfirmed", Reason: "no_write"}
	for range 5 {
		logf(e)
	}
	assert.Len(t, lines, 2)
	now = now.Add(time.Second)
	logf(e)
	require.Len(t, lines, 3)
	assert.Contains(t, lines[2], " suppressed=3")
}
