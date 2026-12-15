// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package decoder

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/network/tracer/mesh"
)

var (
	rpLeg2A    = makeTuple("100.64.6.6", 48966, "100.64.1.68", 8080, 200)
	rpLeg2B    = makeTuple("100.64.6.6", 48970, "100.64.1.69", 8080, 200)
	rpLeg1Z    = makeTuple("127.0.0.1", 15001, "100.64.6.8", 51800, 200)
	rpReq      = []byte("GET /svc HTTP/1.1\r\nHost: sb1-server:8080\r\n\r\n")
	rpResp     = []byte("HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nOK")
	rpDestA    = "100.64.1.68:8080"
	rpDestB    = "100.64.1.69:8080"
	rpBaseTsNs = uint64(1_000_000_000)
)

func sourcesByDest(res DrainResult) map[string]string {
	m := map[string]string{}
	for _, r := range res.L7Records {
		m[r.TunnelDestination] = r.OriginalSource
	}
	return m
}

// leg1OutOfOrder sends X's then Y's Leg 1 request, then Y's Leg 2 write (on A)
// before X's (on B), so the FIFO fallback pairs A with X and B with Y.
func leg1OutOfOrder(dec *Decoder) {
	base := rpBaseTsNs
	dec.HandleEvent(leg1Event(leg1X, 10, base, rpReq))
	dec.HandleEvent(leg1Event(leg1Y, 10, base+1*ms, rpReq))
	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionTX, 10, base+2*ms, rpReq))
	dec.HandleEvent(wpEvent(rpLeg2B, mesh.DirectionTX, 10, base+5*ms, rpReq))
}

// Out-of-order dispatch on Leg 1 (inX, inY, outY, outX) swaps the request-time pairs;
// each response read followed by its Leg 1 write corrects them.
func TestResponsePairingLeg1CorrectsOutOfOrderDispatch(t *testing.T) {
	dec := New(DefaultConfig())
	base := rpBaseTsNs
	leg1OutOfOrder(dec)

	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionRX, 10, base+10*ms, rpResp))
	dec.HandleEvent(leg1Response(leg1Y, 10, base+10*ms+200*us, rpResp, false))
	dec.HandleEvent(wpEvent(rpLeg2B, mesh.DirectionRX, 10, base+20*ms, rpResp))
	dec.HandleEvent(leg1Response(leg1X, 10, base+20*ms+300*us, rpResp, false))

	src := sourcesByDest(dec.Drain(base + 50*ms))
	assert.Equal(t, leg1SrcY, src[rpDestA])
	assert.Equal(t, leg1SrcX, src[rpDestB])
	st := dec.Stats()
	assert.Equal(t, uint64(2), st.FallbackPairsCorrected)
	assert.Zero(t, st.FallbackPairsConfirmed)
	assert.Zero(t, st.FallbackPairsUnconfirmed)
}

// The same correction for a waypoint: the inner response read on an outbound tunnel
// followed by the inner response write into an inbound tunnel.
func TestResponsePairingWaypointCorrectsOutOfOrderDispatch(t *testing.T) {
	dec := New(DefaultConfig())
	base := rpBaseTsNs
	req := []byte("GET /echo HTTP/1.1\r\nHost: sb2-server:8080\r\n\r\n")
	resp := []byte("HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nOK")

	dec.HandleEvent(wpEvent(wpInTuple, mesh.DirectionRX, 10, base,
		hboneFrames(t, true, 3, "172.20.24.198:8080", fwdDenied, req)))
	dec.HandleEvent(wpEvent(wpInTuple, mesh.DirectionRX, 10, base+1*ms,
		hboneFrames(t, false, 5, "172.20.24.198:8080", fwdAllow, req)))
	// Outbound 7 carries request 5 and outbound 9 carries request 3, so FIFO swaps them.
	dec.HandleEvent(wpEvent(wpOutTuple, mesh.DirectionTX, 10, base+2*ms,
		hboneFrames(t, true, 7, "100.64.131.20:8080", "", req)))
	dec.HandleEvent(wpEvent(wpOutTuple, mesh.DirectionTX, 10, base+5*ms,
		hboneFrames(t, false, 9, "100.64.131.20:8080", "", req)))

	dec.HandleEvent(wpEvent(wpOutTuple, mesh.DirectionRX, 10, base+10*ms, hboneFrames(t, false, 7, "", "", resp)))
	dec.HandleEvent(wpEvent(wpInTuple, mesh.DirectionTX, 10, base+10*ms+200*us, hboneFrames(t, false, 5, "", "", resp)))
	dec.HandleEvent(wpEvent(wpOutTuple, mesh.DirectionRX, 10, base+20*ms, hboneFrames(t, false, 9, "", "", resp)))
	dec.HandleEvent(wpEvent(wpInTuple, mesh.DirectionTX, 10, base+20*ms+200*us, hboneFrames(t, false, 3, "", "", resp)))

	res := dec.Drain(base + 50*ms)
	byOuter := map[uint32]L7Record{}
	for _, r := range res.L7Records {
		if r.Dir == mesh.DirectionTX {
			byOuter[r.OuterStreamID] = r
		}
	}
	require.Contains(t, byOuter, uint32(7))
	require.Contains(t, byOuter, uint32(9))
	assert.Equal(t, "100.64.69.20:40000", byOuter[7].OriginalSource)
	assert.Equal(t, uint32(5), byOuter[7].PeerOuterStreamID)
	assert.Equal(t, "100.64.69.10:40000", byOuter[9].OriginalSource)
	assert.Equal(t, uint32(3), byOuter[9].PeerOuterStreamID)
	assert.Equal(t, uint64(2), dec.Stats().FallbackPairsCorrected)
}

// A response read on one worker and a Leg 1 write on another are unrelated.
func TestResponsePairingRequiresSameTID(t *testing.T) {
	dec := New(DefaultConfig())
	base := rpBaseTsNs
	leg1OutOfOrder(dec)

	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionRX, 10, base+10*ms, rpResp))
	dec.HandleEvent(leg1Response(leg1Y, 20, base+10*ms+200*us, rpResp, false))

	src := sourcesByDest(dec.Drain(base + 50*ms))
	assert.Equal(t, leg1SrcX, src[rpDestA], "request-time pair kept")
	st := dec.Stats()
	assert.Zero(t, st.FallbackPairsCorrected)
	assert.Zero(t, st.FallbackPairsConfirmed)
}

// Another read on the worker between the response read and the Leg 1 write breaks
// the read-then-write step.
func TestResponsePairingInterveningReadSkips(t *testing.T) {
	dec := New(DefaultConfig())
	base := rpBaseTsNs
	leg1OutOfOrder(dec)

	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionRX, 10, base+10*ms, rpResp))
	dec.HandleEvent(leg1Event(rpLeg1Z, 10, base+10*ms+100*us, rpReq))
	dec.HandleEvent(leg1Response(leg1Y, 10, base+10*ms+200*us, rpResp, false))

	src := sourcesByDest(dec.Drain(base + 50*ms))
	assert.Equal(t, leg1SrcX, src[rpDestA])
	assert.Zero(t, dec.Stats().FallbackPairsCorrected)
}

// A Leg 1 write later than the window does not count.
func TestResponsePairingWindow(t *testing.T) {
	dec := New(DefaultConfig())
	base := rpBaseTsNs
	leg1OutOfOrder(dec)

	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionRX, 10, base+10*ms, rpResp))
	dec.HandleEvent(leg1Response(leg1Y, 10, base+10*ms+responsePairWindowNs+1, rpResp, false))

	assert.Equal(t, leg1SrcX, sourcesByDest(dec.Drain(base + 50*ms))[rpDestA])
	assert.Zero(t, dec.Stats().FallbackPairsCorrected)
}

// An in-order pair is confirmed, and the held record is emitted once.
func TestResponsePairingConfirmsAndEmitsOnce(t *testing.T) {
	dec := New(DefaultConfig())
	base := rpBaseTsNs
	dec.HandleEvent(leg1Event(leg1X, 10, base, rpReq))
	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionTX, 10, base+1*ms, rpReq))
	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionRX, 10, base+5*ms, rpResp))
	dec.HandleEvent(leg1Response(leg1X, 10, base+5*ms+100*us, rpResp, false))

	res := dec.Drain(base + 50*ms)
	require.Len(t, res.L7Records, 1)
	assert.Equal(t, leg1SrcX, res.L7Records[0].OriginalSource)
	st := dec.Stats()
	assert.Equal(t, uint64(1), st.FallbackPairsConfirmed)
	assert.Zero(t, st.FallbackPairsUnconfirmed)
}

// A held record with no Leg 1 write is emitted unconfirmed once the hold passes.
func TestResponsePairingHoldExpires(t *testing.T) {
	dec := New(DefaultConfig())
	base := rpBaseTsNs
	dec.HandleEvent(leg1Event(leg1X, 10, base, rpReq))
	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionTX, 10, base+1*ms, rpReq))
	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionRX, 10, base+5*ms, rpResp))

	dec.HandleEvent(leg1Event(rpLeg1Z, 20, base+5*ms+responsePairHoldNs+1, rpReq))
	assert.Equal(t, uint64(1), dec.Stats().FallbackPairsUnconfirmed)

	res := dec.Drain(base + 50*ms)
	var got []string
	for _, r := range res.L7Records {
		got = append(got, r.TunnelDestination)
	}
	assert.Equal(t, []string{rpDestA}, got)
}

// Exact-ID pairs are never touched.
func TestResponsePairingLeavesExactIDPairs(t *testing.T) {
	dec := New(DefaultConfig())
	base := rpBaseTsNs
	withTP := []byte("GET /svc HTTP/1.1\r\nHost: sb1-server:8080\r\nTraceparent: 00-abc-01\r\n\r\n")
	dec.HandleEvent(leg1Event(leg1X, 10, base, withTP))
	dec.HandleEvent(leg1Event(leg1Y, 10, base+1*ms, rpReq))
	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionTX, 10, base+2*ms, withTP))
	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionRX, 10, base+5*ms, rpResp))
	dec.HandleEvent(leg1Response(leg1Y, 10, base+5*ms+100*us, rpResp, false))

	assert.Equal(t, leg1SrcX, sourcesByDest(dec.Drain(base + 50*ms))[rpDestA])
	st := dec.Stats()
	assert.Zero(t, st.FallbackPairsCorrected)
	assert.Zero(t, st.FallbackPairsConfirmed)
}
