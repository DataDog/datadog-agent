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

// Out-of-order dispatch on Leg 1 (inX, inY, outY, outX) swaps the request-time pairs.
// Y's write corrects the first; the second pair took Y and X is its only other
// candidate, so it is corrected to X as well.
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

// The response body arriving in a second read does not cancel the confirmation.
func TestResponsePairingBodyInSecondRead(t *testing.T) {
	dec := New(DefaultConfig())
	base := rpBaseTsNs
	leg1OutOfOrder(dec)

	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionRX, 10, base+10*ms, []byte("HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\n")))
	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionRX, 10, base+10*ms+50*us, []byte("OK")))
	dec.HandleEvent(leg1Response(leg1Y, 10, base+10*ms+200*us, rpResp, false))

	src := sourcesByDest(dec.Drain(base + 50*ms))
	assert.Equal(t, leg1SrcY, src[rpDestA])
	assert.Equal(t, leg1SrcX, src[rpDestB], "the swapped pair moves to X")
	assert.Equal(t, uint64(2), dec.Stats().FallbackPairsCorrected)
}

// Envoy can read two upstream responses before it writes either downstream
// response. With the same status and length, and both writes' requests candidates of
// both reads, the first write alone is ambiguous; the second write for the same two
// reads settles both in read order.
func TestResponsePairingDeferredWritesInReadOrder(t *testing.T) {
	dec := New(DefaultConfig())
	base := rpBaseTsNs
	leg1OutOfOrder(dec)

	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionRX, 10, base+10*ms, rpResp))
	dec.HandleEvent(wpEvent(rpLeg2B, mesh.DirectionRX, 10, base+10*ms+100*us, rpResp))
	dec.HandleEvent(leg1Response(leg1Y, 10, base+10*ms+300*us, rpResp, false))
	dec.HandleEvent(leg1Response(leg1X, 10, base+10*ms+400*us, rpResp, false))

	src := sourcesByDest(dec.Drain(base + 50*ms))
	assert.Equal(t, leg1SrcY, src[rpDestA])
	assert.Equal(t, leg1SrcX, src[rpDestB])
	st := dec.Stats()
	assert.Equal(t, uint64(2), st.FallbackPairsCorrected)
	assert.Zero(t, st.FallbackPairsUnconfirmed)
}

// A single ambiguous write, with no second write for the same reads, keeps the
// request-time picks.
func TestResponsePairingSingleAmbiguousWriteKeepsPicks(t *testing.T) {
	dec := New(DefaultConfig())
	base := rpBaseTsNs
	leg1OutOfOrder(dec)

	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionRX, 10, base+10*ms, rpResp))
	dec.HandleEvent(wpEvent(rpLeg2B, mesh.DirectionRX, 10, base+10*ms+100*us, rpResp))
	dec.HandleEvent(leg1Response(leg1Y, 10, base+10*ms+300*us, rpResp, false))

	src := sourcesByDest(dec.Drain(base + 50*ms))
	assert.Equal(t, leg1SrcX, src[rpDestA])
	assert.Equal(t, leg1SrcY, src[rpDestB])
	assert.Zero(t, dec.Stats().FallbackPairsCorrected)
}

// With different status codes the same two reads are unambiguous: each write
// matches the read with its status.
func TestResponsePairingDeferredWritesByStatus(t *testing.T) {
	dec := New(DefaultConfig())
	base := rpBaseTsNs
	leg1OutOfOrder(dec)
	notFound := []byte("HTTP/1.1 404 Not Found\r\nContent-Length: 0\r\n\r\n")

	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionRX, 10, base+10*ms, notFound))
	dec.HandleEvent(wpEvent(rpLeg2B, mesh.DirectionRX, 10, base+10*ms+100*us, rpResp))
	dec.HandleEvent(leg1Response(leg1Y, 10, base+10*ms+300*us, notFound, false))
	dec.HandleEvent(leg1Response(leg1X, 10, base+10*ms+400*us, rpResp, false))

	src := sourcesByDest(dec.Drain(base + 50*ms))
	assert.Equal(t, leg1SrcY, src[rpDestA])
	assert.Equal(t, leg1SrcX, src[rpDestB])
}

// A downstream write for a request that could not have been the outbound's (here a
// timer-fired local reply on another path) does not touch the pair, and the right
// write still confirms it.
func TestResponsePairingWriteMustBeCandidate(t *testing.T) {
	dec := New(DefaultConfig())
	base := rpBaseTsNs
	other := []byte("GET /other HTTP/1.1\r\nHost: sb1-server:8080\r\n\r\n")
	dec.HandleEvent(leg1Event(leg1Y, 10, base, other))
	dec.HandleEvent(leg1Event(leg1X, 10, base+1*ms, rpReq))
	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionTX, 10, base+2*ms, rpReq))
	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionRX, 10, base+10*ms, rpResp))
	dec.HandleEvent(leg1Response(leg1Y, 10, base+10*ms+100*us, []byte("HTTP/1.1 504 Gateway Timeout\r\n\r\n"), false))
	dec.HandleEvent(leg1Response(leg1X, 10, base+10*ms+200*us, rpResp, false))

	assert.Equal(t, leg1SrcX, sourcesByDest(dec.Drain(base + 50*ms))[rpDestA])
	st := dec.Stats()
	assert.Zero(t, st.FallbackPairsCorrected)
	assert.Equal(t, uint64(1), st.FallbackPairsConfirmed)
}

// A waypoint write that carries responses for two inbound streams, after two reads,
// settles both pairs in read order.
func TestResponsePairingWaypointBatchedWrite(t *testing.T) {
	dec := New(DefaultConfig())
	base := rpBaseTsNs
	req := []byte("GET /echo HTTP/1.1\r\nHost: sb2-server:8080\r\n\r\n")
	resp := []byte("HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nOK")

	dec.HandleEvent(wpEvent(wpInTuple, mesh.DirectionRX, 10, base,
		hboneFrames(t, true, 3, "172.20.24.198:8080", fwdDenied, req)))
	dec.HandleEvent(wpEvent(wpInTuple, mesh.DirectionRX, 10, base+1*ms,
		hboneFrames(t, false, 5, "172.20.24.198:8080", fwdAllow, req)))
	dec.HandleEvent(wpEvent(wpOutTuple, mesh.DirectionTX, 10, base+2*ms,
		hboneFrames(t, true, 7, "100.64.131.20:8080", "", req)))
	dec.HandleEvent(wpEvent(wpOutTuple, mesh.DirectionTX, 10, base+5*ms,
		hboneFrames(t, false, 9, "100.64.131.20:8080", "", req)))

	dec.HandleEvent(wpEvent(wpOutTuple, mesh.DirectionRX, 10, base+10*ms, hboneFrames(t, false, 7, "", "", resp)))
	dec.HandleEvent(wpEvent(wpOutTuple, mesh.DirectionRX, 10, base+10*ms+100*us, hboneFrames(t, false, 9, "", "", resp)))
	batch := append(hboneFrames(t, false, 5, "", "", resp), hboneFrames(t, false, 3, "", "", resp)...)
	dec.HandleEvent(wpEvent(wpInTuple, mesh.DirectionTX, 10, base+10*ms+300*us, batch))

	res := dec.Drain(base + 50*ms)
	assert.Equal(t, "100.64.69.20:40000", pairedOutboundSource(t, res, 7))
	assert.Equal(t, "100.64.69.10:40000", pairedOutboundSource(t, res, 9))
	assert.Equal(t, uint64(2), dec.Stats().FallbackPairsCorrected)
}

func leg2WithID(id string) []byte {
	return []byte("GET /svc HTTP/1.1\r\nHost: sb1-server:8080\r\nX-Request-Id: " + id + "\r\n\r\n")
}

// A correction carries over to a later retry of the same outbound request.
func TestResponsePairingCorrectionCarriesToRetry(t *testing.T) {
	dec := New(DefaultConfig())
	base := rpBaseTsNs
	dec.HandleEvent(leg1Event(leg1X, 10, base, rpReq))
	dec.HandleEvent(leg1Event(leg1Y, 10, base+1*ms, rpReq))
	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionTX, 10, base+2*ms, leg2WithID("r1")))
	dec.HandleEvent(wpEvent(rpLeg2B, mesh.DirectionTX, 10, base+5*ms, leg2WithID("r2")))
	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionRX, 10, base+10*ms, rpResp))
	dec.HandleEvent(leg1Response(leg1Y, 10, base+10*ms+200*us, rpResp, false))

	// A retry of r1 (say after a reset upstream) on a fresh connection.
	retry := makeTuple("100.64.6.6", 48980, "100.64.1.70", 8080, 200)
	dec.HandleEvent(wpEvent(retry, mesh.DirectionTX, 10, base+30*ms, leg2WithID("r1")))

	src := sourcesByDest(dec.Drain(base + 60*ms))
	assert.Equal(t, leg1SrcY, src[rpDestA])
	assert.Equal(t, leg1SrcY, src["100.64.1.70:8080"], "retry follows the corrected pair")
}

// A retry of a fallback pair is itself a fallback pair, so its response can still
// correct it.
func TestResponsePairingRetryOfFallbackIsChecked(t *testing.T) {
	dec := New(DefaultConfig())
	base := rpBaseTsNs
	dec.HandleEvent(leg1Event(leg1X, 10, base, rpReq))
	dec.HandleEvent(leg1Event(leg1Y, 10, base+1*ms, rpReq))
	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionTX, 10, base+2*ms, leg2WithID("r1")))
	// r1 gets a 503 and Envoy retries without writing downstream.
	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionRX, 10, base+10*ms, []byte("HTTP/1.1 503 Service Unavailable\r\nContent-Length: 0\r\n\r\n")))
	retry := makeTuple("100.64.6.6", 48980, "100.64.1.70", 8080, 200)
	dec.HandleEvent(wpEvent(retry, mesh.DirectionTX, 10, base+35*ms, leg2WithID("r1")))
	dec.HandleEvent(wpEvent(retry, mesh.DirectionRX, 10, base+40*ms, rpResp))
	dec.HandleEvent(leg1Response(leg1Y, 10, base+40*ms+200*us, rpResp, false))

	src := sourcesByDest(dec.Drain(base + 60*ms))
	assert.Equal(t, leg1SrcY, src["100.64.1.70:8080"])
	st := dec.Stats()
	assert.Equal(t, uint64(1), st.FallbackPairsCorrected)
	assert.Equal(t, uint64(1), st.FallbackPairsUnconfirmed, "the first attempt was emitted before its retry was answered")
}

// When a correction shows the fallback took another client's inbound, that inbound
// is released, so its own (still undispatched) outbound pairs with it.
func TestResponsePairingCorrectionReleasesEntry(t *testing.T) {
	dec := New(DefaultConfig())
	base := rpBaseTsNs
	dec.HandleEvent(leg1Event(leg1X, 10, base, rpReq))
	dec.HandleEvent(leg1Event(leg1Y, 10, base+1*ms, rpReq))
	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionTX, 10, base+2*ms, rpReq)) // Y's, takes X
	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionRX, 10, base+10*ms, rpResp))
	dec.HandleEvent(leg1Response(leg1Y, 10, base+10*ms+200*us, rpResp, false))
	dec.HandleEvent(wpEvent(rpLeg2B, mesh.DirectionTX, 10, base+80*ms, rpReq)) // X's, cold pool

	src := sourcesByDest(dec.Drain(base + 100*ms))
	assert.Equal(t, leg1SrcY, src[rpDestA])
	assert.Equal(t, leg1SrcX, src[rpDestB])
}

// A Leg 1 HTTP/2 response write whose HEADERS block was cut off answers a read the
// decoder cannot see; that read must not match a later write.
func TestResponsePairingTruncatedLeg1H2DropsReads(t *testing.T) {
	dec := New(DefaultConfig())
	base := rpBaseTsNs
	fields := [][2]string{{":method", "GET"}, {":authority", "sb1-server:8079"}, {":path", "/a"}}
	leg2 := makeTuple("100.64.6.6", 48990, "100.64.1.68", 8079, 200)

	dec.HandleEvent(leg1Event(leg1X, 10, base, innerH2HeadersSID(t, true, 1, false, fields...)))
	dec.HandleEvent(leg1Event(leg1Y, 10, base+1*ms, innerH2HeadersSID(t, true, 1, false, fields...)))
	dec.HandleEvent(wpEvent(leg2, mesh.DirectionTX, 10, base+2*ms, leg2H2Request(t, 1, fields...))) // X's
	dec.HandleEvent(wpEvent(leg2, mesh.DirectionRX, 10, base+10*ms, innerH2HeadersSID(t, false, 1, false, [2]string{":status", "200"})))
	full := innerH2HeadersSID(t, false, 1, false, [2]string{":status", "200"},
		[2]string{"content-type", "application/grpc"}, [2]string{"x-envoy-upstream-service-time", "7"})
	dec.HandleEvent(leg1Response(leg1X, 10, base+10*ms+100*us, full[:len(full)-4], true))
	dec.HandleEvent(leg1Response(leg1Y, 10, base+10*ms+300*us, innerH2HeadersSID(t, false, 1, true, [2]string{":status", "503"}), false))

	assert.Equal(t, []string{leg1SrcX}, l7Sources(dec.Drain(base+50*ms)))
	assert.Zero(t, dec.Stats().FallbackPairsCorrected)
}

// Out-of-order dispatch on Leg 1 HTTP/2 is corrected by the final response HEADERS.
func TestResponsePairingLeg1H2Corrects(t *testing.T) {
	dec := New(DefaultConfig())
	base := rpBaseTsNs
	fields := [][2]string{{":method", "GET"}, {":authority", "sb1-server:8079"}, {":path", "/a"}}
	leg2A := makeTuple("100.64.6.6", 48990, "100.64.1.68", 8079, 200)
	leg2B := makeTuple("100.64.6.6", 48992, "100.64.1.69", 8079, 200)

	dec.HandleEvent(leg1Event(leg1X, 10, base, innerH2HeadersSID(t, true, 1, false, fields...)))
	dec.HandleEvent(leg1Event(leg1Y, 10, base+1*ms, innerH2HeadersSID(t, true, 1, false, fields...)))
	dec.HandleEvent(wpEvent(leg2A, mesh.DirectionTX, 10, base+2*ms, leg2H2Request(t, 1, fields...))) // Y's
	dec.HandleEvent(wpEvent(leg2B, mesh.DirectionTX, 10, base+5*ms, leg2H2Request(t, 1, fields...))) // X's
	status := func() []byte { return innerH2HeadersSID(t, false, 1, true, [2]string{":status", "200"}) }
	dec.HandleEvent(wpEvent(leg2A, mesh.DirectionRX, 10, base+10*ms, status()))
	dec.HandleEvent(leg1Response(leg1Y, 10, base+10*ms+200*us, status(), false))
	dec.HandleEvent(wpEvent(leg2B, mesh.DirectionRX, 10, base+20*ms, status()))
	dec.HandleEvent(leg1Response(leg1X, 10, base+20*ms+200*us, status(), false))

	src := sourcesByDest(dec.Drain(base + 50*ms))
	assert.Equal(t, leg1SrcY, src["100.64.1.68:8079"])
	assert.Equal(t, leg1SrcX, src["100.64.1.69:8079"])
	assert.Equal(t, uint64(2), dec.Stats().FallbackPairsCorrected)
}

// A read that completes several outbound responses cannot tell which downstream
// write answers which, so it corrects nothing.
func TestResponsePairingMultiResponseReadSkips(t *testing.T) {
	dec := New(DefaultConfig())
	base := rpBaseTsNs
	dec.HandleEvent(leg1Event(leg1X, 10, base, rpReq))
	dec.HandleEvent(leg1Event(leg1Y, 10, base+1*ms, rpReq))
	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionTX, 10, base+2*ms, rpReq))
	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionTX, 10, base+5*ms, rpReq))
	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionRX, 10, base+10*ms, append(append([]byte(nil), rpResp...), rpResp...)))
	dec.HandleEvent(leg1Response(leg1Y, 10, base+10*ms+200*us, rpResp, false))
	dec.HandleEvent(leg1Response(leg1X, 10, base+10*ms+300*us, rpResp, false))

	assert.Equal(t, []string{leg1SrcX, leg1SrcY}, l7Sources(dec.Drain(base+50*ms)))
	st := dec.Stats()
	assert.Zero(t, st.FallbackPairsCorrected)
	assert.Zero(t, st.FallbackPairsConfirmed)
	assert.Equal(t, uint64(2), st.FallbackPairsUnconfirmed)
}

// A held record shows in Snapshot once and is drained once, unconfirmed.
func TestResponsePairingHeldInSnapshotAndDrain(t *testing.T) {
	dec := New(DefaultConfig())
	base := rpBaseTsNs
	dec.HandleEvent(leg1Event(leg1X, 10, base, rpReq))
	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionTX, 10, base+1*ms, rpReq))
	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionRX, 10, base+5*ms, rpResp))

	snap := dec.Snapshot()
	require.Len(t, snap.L7Records, 1)
	assert.Equal(t, rpDestA, snap.L7Records[0].TunnelDestination)

	res := dec.Drain(base + 6*ms)
	require.Len(t, res.L7Records, 1)
	assert.Equal(t, leg1SrcX, res.L7Records[0].OriginalSource)
	assert.Equal(t, uint64(1), dec.Stats().FallbackPairsUnconfirmed)

	// A late write after the drain changes nothing and emits nothing twice.
	dec.HandleEvent(leg1Response(leg1X, 10, base+5*ms+200*us, rpResp, false))
	assert.Empty(t, dec.Drain(base+20*ms).L7Records)
	assert.Empty(t, dec.Snapshot().L7Records)
	assert.Zero(t, dec.Stats().FallbackPairsConfirmed)
}

// Dropping tracked pairs at the cap counts them as unconfirmed.
func TestResponsePairingCapCountsUnconfirmed(t *testing.T) {
	dec := New(DefaultConfig())
	for i := 0; i <= maxFallbackPairs; i++ {
		dec.markFallbackPairLocked(&L7Record{}, 1, l7Match{fallback: true})
	}
	assert.Equal(t, uint64(maxFallbackPairs), dec.Stats().FallbackPairsUnconfirmed)
	assert.Len(t, dec.fallbackPairs, 1)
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

// Two correct in-order fallback pairs (A->X, B->Y). Envoy reads both Leg 2 responses
// in one loop iteration (two reads), then flushes the deferred Leg 1 writes in order.
// The first Leg 1 write must not re-attribute B to X.
func TestResponsePairingDeferredWritesKeepCorrectPairs(t *testing.T) {
	dec := New(DefaultConfig())
	base := rpBaseTsNs
	dec.HandleEvent(leg1Event(leg1X, 10, base, rpReq))
	dec.HandleEvent(leg1Event(leg1Y, 10, base+1*ms, rpReq))
	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionTX, 10, base+2*ms, rpReq))
	dec.HandleEvent(wpEvent(rpLeg2B, mesh.DirectionTX, 10, base+3*ms, rpReq))

	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionRX, 10, base+10*ms, rpResp))
	dec.HandleEvent(wpEvent(rpLeg2B, mesh.DirectionRX, 10, base+10*ms+50*us, rpResp))
	dec.HandleEvent(leg1Response(leg1X, 10, base+10*ms+100*us, rpResp, false))
	dec.HandleEvent(leg1Response(leg1Y, 10, base+10*ms+150*us, rpResp, false))

	src := sourcesByDest(dec.Drain(base + 50*ms))
	assert.Equal(t, leg1SrcX, src[rpDestA])
	assert.Equal(t, leg1SrcY, src[rpDestB], "correct request-time pair was overwritten")
	assert.Zero(t, dec.Stats().FallbackPairsCorrected)
}

// A timer-driven local reply (fault delay then abort) to Y is flushed in the same
// iteration as A's response read; A's correct pair must not move to Y.
func TestResponsePairingTimerLocalReplyDoesNotSteal(t *testing.T) {
	dec := New(DefaultConfig())
	base := rpBaseTsNs
	dec.HandleEvent(leg1Event(leg1X, 10, base, rpReq))
	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionTX, 10, base+1*ms, rpReq))
	dec.HandleEvent(leg1Event(leg1Y, 10, base+2*ms, rpReq)) // delayed by fault filter, never dispatched

	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionRX, 10, base+152*ms, rpResp))
	dec.HandleEvent(leg1Response(leg1Y, 10, base+152*ms+50*us, []byte("HTTP/1.1 503 Service Unavailable\r\ncontent-length: 18\r\n\r\nfault filter abort"), false))
	dec.HandleEvent(leg1Response(leg1X, 10, base+152*ms+80*us, rpResp, false))

	assert.Equal(t, leg1SrcX, sourcesByDest(dec.Drain(base + 300*ms))[rpDestA])
}

// Waypoint: two separate inner-response reads on the outbound HBONE connection, then
// one write into the inbound tunnel carrying both inner responses (H2 output batching).
func TestResponsePairingWaypointBatchedWriteKeepsCorrectPairs(t *testing.T) {
	dec := New(DefaultConfig())
	base := rpBaseTsNs
	req := []byte("GET /echo HTTP/1.1\r\nHost: sb2-server:8080\r\n\r\n")
	resp := []byte("HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nOK")

	dec.HandleEvent(wpEvent(wpInTuple, mesh.DirectionRX, 10, base,
		hboneFrames(t, true, 3, "172.20.24.198:8080", fwdDenied, req)))
	dec.HandleEvent(wpEvent(wpInTuple, mesh.DirectionRX, 10, base+1*ms,
		hboneFrames(t, false, 5, "172.20.24.198:8080", fwdAllow, req)))
	// FIFO: 7 -> 3, 9 -> 5. Treat these as the truth.
	dec.HandleEvent(wpEvent(wpOutTuple, mesh.DirectionTX, 10, base+2*ms,
		hboneFrames(t, true, 7, "100.64.131.20:8080", "", req)))
	dec.HandleEvent(wpEvent(wpOutTuple, mesh.DirectionTX, 10, base+3*ms,
		hboneFrames(t, false, 9, "100.64.131.20:8080", "", req)))

	dec.HandleEvent(wpEvent(wpOutTuple, mesh.DirectionRX, 10, base+10*ms, hboneFrames(t, false, 7, "", "", resp)))
	dec.HandleEvent(wpEvent(wpOutTuple, mesh.DirectionRX, 10, base+10*ms+50*us, hboneFrames(t, false, 9, "", "", resp)))
	batched := append(hboneFrames(t, false, 3, "", "", resp), hboneFrames(t, false, 5, "", "", resp)...)
	dec.HandleEvent(wpEvent(wpInTuple, mesh.DirectionTX, 10, base+10*ms+100*us, batched))

	res := dec.Drain(base + 50*ms)
	byOuter := map[uint32]string{}
	for _, r := range res.L7Records {
		if r.Dir == mesh.DirectionTX {
			byOuter[r.OuterStreamID] = r.OriginalSource
		}
	}
	assert.Equal(t, "100.64.69.10:40000", byOuter[7])
	assert.Equal(t, "100.64.69.20:40000", byOuter[9], "correct request-time pair was overwritten")
}

// A retry carries the first attempt's x-request-id and inherits its fallback pair.
// The retry's response write corrects both the retry and the first attempt, which is
// still held.
func TestResponsePairingRetryCorrectsHeldFirstAttempt(t *testing.T) {
	dec := New(DefaultConfig())
	base := rpBaseTsNs
	leg2Req := []byte("GET /svc HTTP/1.1\r\nHost: sb1-server:8080\r\nx-request-id: r-1\r\n\r\n")
	leg2ReqOther := []byte("GET /svc HTTP/1.1\r\nHost: sb1-server:8080\r\nx-request-id: r-2\r\n\r\n")
	leg2C := makeTuple("100.64.6.6", 48980, "100.64.1.70", 8080, 200)
	resp503 := []byte("HTTP/1.1 503 Service Unavailable\r\nContent-Length: 0\r\n\r\n")

	dec.HandleEvent(leg1Event(leg1X, 10, base, rpReq))
	dec.HandleEvent(leg1Event(leg1Y, 10, base+1*ms, rpReq))
	// Y's request (r-1) is dispatched first, so FIFO pairs it with X (wrong).
	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionTX, 10, base+2*ms, leg2Req))
	dec.HandleEvent(wpEvent(rpLeg2B, mesh.DirectionTX, 10, base+5*ms, leg2ReqOther))
	// Upstream answers 503; Envoy retries r-1 on a new connection.
	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionRX, 10, base+10*ms, resp503))
	dec.HandleEvent(wpEvent(leg2C, mesh.DirectionTX, 10, base+10*ms+100*us, leg2Req))
	dec.HandleEvent(wpEvent(leg2C, mesh.DirectionRX, 10, base+15*ms, rpResp))
	dec.HandleEvent(leg1Response(leg1Y, 10, base+15*ms+100*us, rpResp, false))

	src := sourcesByDest(dec.Drain(base + 50*ms))
	assert.Equal(t, leg1SrcY, src["100.64.1.70:8080"], "retry attribution not corrected")
	assert.Equal(t, leg1SrcY, src[rpDestA], "first attempt not corrected")
}

// Two correct fallback pairs on one worker: r-1 (X) on A, r-2 (Y) on B. A answers
// 503, which Envoy reads and retries without writing downstream. B's response is
// read and written to Y within the window. A 5xx read can confirm a pair but not
// correct one, so Y's write passes A's read and confirms B; the retry of r-1 keeps X.
func TestResponsePairingRetriedReadDoesNotTakeWrite(t *testing.T) {
	dec := New(DefaultConfig())
	base := rpBaseTsNs
	leg2C := makeTuple("100.64.6.6", 48980, "100.64.1.70", 8080, 200)
	resp503 := []byte("HTTP/1.1 503 Service Unavailable\r\nContent-Length: 0\r\n\r\n")

	dec.HandleEvent(leg1Event(leg1X, 10, base, rpReq))
	dec.HandleEvent(leg1Event(leg1Y, 10, base+1*ms, rpReq))
	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionTX, 10, base+2*ms, leg2WithID("r-1"))) // X's
	dec.HandleEvent(wpEvent(rpLeg2B, mesh.DirectionTX, 10, base+3*ms, leg2WithID("r-2"))) // Y's

	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionRX, 10, base+10*ms, resp503))
	dec.HandleEvent(wpEvent(rpLeg2B, mesh.DirectionRX, 10, base+10*ms+200*us, rpResp))
	dec.HandleEvent(leg1Response(leg1Y, 10, base+10*ms+300*us, rpResp, false))

	dec.HandleEvent(wpEvent(leg2C, mesh.DirectionTX, 10, base+20*ms, leg2WithID("r-1")))
	dec.HandleEvent(wpEvent(leg2C, mesh.DirectionRX, 10, base+25*ms, rpResp))
	dec.HandleEvent(leg1Response(leg1X, 10, base+25*ms+100*us, rpResp, false))

	src := sourcesByDest(dec.Drain(base + 60*ms))
	assert.Equal(t, leg1SrcX, src[rpDestA], "first attempt of r-1 moved to Y")
	assert.Equal(t, leg1SrcY, src[rpDestB], "r-2 moved off its correct source")
	assert.Equal(t, leg1SrcX, src["100.64.1.70:8080"], "retry of r-1 inherited the wrong source")
	assert.Zero(t, dec.Stats().FallbackPairsCorrected)
}

// Swapped picks: Y's outbound (A) took X, X's outbound (B) took Y. Y's write
// corrects A, but X's entry stays taken because B, still pending, lists it as a
// candidate (B may be X's outbound, as it is here). Z's outbound pairs with Z.
func TestResponsePairingNoReleaseWhileCandidate(t *testing.T) {
	dec := New(DefaultConfig())
	base := rpBaseTsNs
	leg2C := makeTuple("100.64.6.6", 48980, "100.64.1.70", 8080, 200)

	dec.HandleEvent(leg1Event(leg1X, 10, base, rpReq))
	dec.HandleEvent(leg1Event(leg1Y, 10, base+1*ms, rpReq))
	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionTX, 10, base+2*ms, rpReq)) // Y's, takes X
	dec.HandleEvent(wpEvent(rpLeg2B, mesh.DirectionTX, 10, base+3*ms, rpReq)) // X's, takes Y
	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionRX, 10, base+10*ms, rpResp))
	dec.HandleEvent(leg1Response(leg1Y, 10, base+10*ms+200*us, rpResp, false))

	dec.HandleEvent(leg1Event(rpLeg1Z, 10, base+12*ms, rpReq))
	dec.HandleEvent(wpEvent(leg2C, mesh.DirectionTX, 10, base+13*ms, rpReq)) // Z's

	src := sourcesByDest(dec.Drain(base + 60*ms))
	assert.Equal(t, "100.64.6.8:51800", src["100.64.1.70:8080"], "Z's outbound took X's released entry")
}

// Settled and expired pairs leave no index or candidate references behind.
func TestResponsePairingStateCleanedUp(t *testing.T) {
	dec := New(DefaultConfig())
	base := rpBaseTsNs
	dec.HandleEvent(leg1Event(leg1X, 10, base, rpReq))
	dec.HandleEvent(leg1Event(leg1Y, 10, base+1*ms, rpReq))
	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionTX, 10, base+2*ms, leg2WithID("r-1")))
	dec.HandleEvent(wpEvent(rpLeg2B, mesh.DirectionTX, 10, base+3*ms, leg2WithID("r-2")))
	require.Len(t, dec.fallbackByOutID, 2)

	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionRX, 10, base+10*ms, rpResp))
	dec.HandleEvent(leg1Response(leg1X, 10, base+10*ms+100*us, rpResp, false))  // settles r-1
	dec.HandleEvent(wpEvent(rpLeg2B, mesh.DirectionRX, 10, base+20*ms, rpResp)) // r-2 held, never written
	dec.HandleEvent(leg1Event(rpLeg1Z, 20, base+40*ms, rpReq))                  // time passes the hold

	assert.Empty(t, dec.fallbackPairs)
	assert.Empty(t, dec.fallbackByOutID)
	for _, e := range dec.waypointL7.order {
		assert.Zero(t, e.candRefs)
	}
	st := dec.Stats()
	assert.Equal(t, uint64(1), st.FallbackPairsConfirmed)
	assert.Equal(t, uint64(1), st.FallbackPairsUnconfirmed)
}

var (
	rpLeg2C   = makeTuple("100.64.6.6", 48980, "100.64.1.70", 8080, 200)
	rpDestC   = "100.64.1.70:8080"
	rpSrcZ    = "100.64.6.8:51800"
	rpResp500 = []byte("HTTP/1.1 500 Internal Server Error\r\nContent-Length: 0\r\n\r\n")
)

// Three clients X, Y, Z on one worker. A is Y's outbound and FIFO-picks X; C is X's
// and picks Y; B is Z's and picks Z (correct). A's upstream answers 500, which
// Envoy does not retry and relays to Y. Envoy reads A's 500 and B's 200 in one loop
// iteration, then writes Y and Z in order. Y's write skips the 5xx read (Y is not A's
// pick) and lands on B's read, where Y is a candidate. Matching by status sends Y's
// write to A's read (corrected to Y) and Z's to B's (confirmed).
func TestResponsePairingRelayed5xxMatchesByStatus(t *testing.T) {
	dec := New(DefaultConfig())
	base := rpBaseTsNs
	dec.HandleEvent(leg1Event(leg1X, 10, base, rpReq))
	dec.HandleEvent(leg1Event(leg1Y, 10, base+1*ms, rpReq))
	dec.HandleEvent(leg1Event(rpLeg1Z, 10, base+2*ms, rpReq))
	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionTX, 10, base+3*ms, rpReq)) // Y's, takes X
	dec.HandleEvent(wpEvent(rpLeg2C, mesh.DirectionTX, 10, base+4*ms, rpReq)) // X's, takes Y
	dec.HandleEvent(wpEvent(rpLeg2B, mesh.DirectionTX, 10, base+5*ms, rpReq)) // Z's, takes Z

	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionRX, 10, base+10*ms, rpResp500))
	dec.HandleEvent(wpEvent(rpLeg2B, mesh.DirectionRX, 10, base+10*ms+100*us, rpResp))
	dec.HandleEvent(leg1Response(leg1Y, 10, base+10*ms+200*us, rpResp500, false))
	dec.HandleEvent(leg1Response(rpLeg1Z, 10, base+10*ms+300*us, rpResp, false))

	src := sourcesByDest(dec.Drain(base + 60*ms))
	assert.Equal(t, rpSrcZ, src[rpDestB], "B's correct pair moved to Y")
}

// Two clients, swapped picks (A is Y's and took X, B is X's and took Y). A's 500 is
// relayed, not retried. Both reads land in one iteration, then Y's and X's writes.
// The status codes tell the reads apart: A is corrected to Y, and B, which took Y
// with X as its only other candidate, is corrected to X.
func TestResponsePairingRelayed5xxSwapCorrected(t *testing.T) {
	dec := New(DefaultConfig())
	base := rpBaseTsNs
	leg1OutOfOrder(dec) // A (Y's) takes X, B (X's) takes Y

	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionRX, 10, base+10*ms, rpResp500))
	dec.HandleEvent(wpEvent(rpLeg2B, mesh.DirectionRX, 10, base+10*ms+100*us, rpResp))
	dec.HandleEvent(leg1Response(leg1Y, 10, base+10*ms+200*us, rpResp500, false))
	dec.HandleEvent(leg1Response(leg1X, 10, base+10*ms+300*us, rpResp, false))

	src := sourcesByDest(dec.Drain(base + 60*ms))
	assert.Equal(t, leg1SrcY, src[rpDestA])
	assert.Equal(t, leg1SrcX, src[rpDestB])
	assert.Zero(t, dec.Stats().FallbackPairsConfirmed, "wrong pairs counted as confirmed")
}

// X then Y arrive; X's outbound A is dispatched (correct FIFO pick, Y is a
// candidate). Y is held by an async filter (fault delay, ext_authz, rate limit) whose
// local reply fires in the same loop iteration as A's response read, and is written
// before X's. Y's 403 does not match the 200 read, so A stays X and X's write
// confirms it.
func TestResponsePairingAsyncLocalReplyDoesNotCorrect(t *testing.T) {
	dec := New(DefaultConfig())
	base := rpBaseTsNs
	dec.HandleEvent(leg1Event(leg1X, 10, base, rpReq))
	dec.HandleEvent(leg1Event(leg1Y, 10, base+200*us, rpReq)) // held by a filter, never dispatched
	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionTX, 10, base+500*us, rpReq))

	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionRX, 10, base+150*ms, rpResp))
	dec.HandleEvent(leg1Response(leg1Y, 10, base+150*ms+50*us, []byte("HTTP/1.1 403 Forbidden\r\ncontent-length: 0\r\n\r\n"), false))
	dec.HandleEvent(leg1Response(leg1X, 10, base+150*ms+80*us, rpResp, false))

	assert.Equal(t, leg1SrcX, sourcesByDest(dec.Drain(base + 300*ms))[rpDestA])
}

// X, Y, Z arrive. A (Y's) takes X; B (Z's) takes Y. Y's write corrects A. B took Y
// and could be X's or Z's, so X's entry is released, and X's own outbound C (cold
// pool) pairs with it instead of taking Z.
func TestResponsePairingAmbiguousSwapReleasesEntry(t *testing.T) {
	dec := New(DefaultConfig())
	base := rpBaseTsNs
	dec.HandleEvent(leg1Event(leg1X, 10, base, rpReq))
	dec.HandleEvent(leg1Event(leg1Y, 10, base+1*ms, rpReq))
	dec.HandleEvent(leg1Event(rpLeg1Z, 10, base+2*ms, rpReq))
	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionTX, 10, base+3*ms, rpReq)) // Y's, takes X
	dec.HandleEvent(wpEvent(rpLeg2B, mesh.DirectionTX, 10, base+4*ms, rpReq)) // Z's, takes Y
	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionRX, 10, base+10*ms, rpResp))
	dec.HandleEvent(leg1Response(leg1Y, 10, base+10*ms+200*us, rpResp, false))

	dec.HandleEvent(wpEvent(rpLeg2C, mesh.DirectionTX, 10, base+80*ms, rpReq)) // X's, cold pool

	src := sourcesByDest(dec.Drain(base + 200*ms))
	assert.NotEqual(t, rpSrcZ, src[rpDestC], "X's outbound attributed to Z")
}

// A (Y's, r-1) takes X, gets a 503 and is retried as C. C's write to Y corrects C
// and A and releases X's entry (owned by A, the same request). X's own outbound B,
// dispatched later on a cold pool, pairs with it.
func TestResponsePairingRetryCorrectionReleasesEntry(t *testing.T) {
	dec := New(DefaultConfig())
	base := rpBaseTsNs
	resp503 := []byte("HTTP/1.1 503 Service Unavailable\r\nContent-Length: 0\r\n\r\n")
	dec.HandleEvent(leg1Event(leg1X, 10, base, rpReq))
	dec.HandleEvent(leg1Event(leg1Y, 10, base+1*ms, rpReq))
	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionTX, 10, base+2*ms, leg2WithID("r-1"))) // Y's, takes X
	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionRX, 10, base+10*ms, resp503))
	dec.HandleEvent(wpEvent(rpLeg2C, mesh.DirectionTX, 10, base+35*ms, leg2WithID("r-1")))
	dec.HandleEvent(wpEvent(rpLeg2C, mesh.DirectionRX, 10, base+40*ms, rpResp))
	dec.HandleEvent(leg1Response(leg1Y, 10, base+40*ms+200*us, rpResp, false))

	dec.HandleEvent(wpEvent(rpLeg2B, mesh.DirectionTX, 10, base+80*ms, rpReq)) // X's, cold pool

	src := sourcesByDest(dec.Drain(base + 200*ms))
	assert.Equal(t, leg1SrcY, src[rpDestC])
	assert.Equal(t, leg1SrcX, src[rpDestB], "X's outbound left unpaired")
}

var (
	rpLeg2D = makeTuple("100.64.6.6", 48984, "100.64.1.71", 8080, 200)
	rpDestD = "100.64.1.71:8080"
)

// X, Y on one worker; both picks are correct (A is X's, B is Y's). B's
// response is read, then the loop iteration that writes Y runs more than
// responsePairWindowNs later (a long iteration or a CFS throttle) and reads A's
// response first. B's read is pruned, so Y's write sees exactly one same-status read
// listing Y (A's) in the window. B's read is older than the window but still counts,
// so the write is ambiguous and both correct picks stay.
func TestResponsePairingLateWriteDoesNotFlip(t *testing.T) {
	dec := New(DefaultConfig())
	base := rpBaseTsNs
	dec.HandleEvent(leg1Event(leg1X, 10, base, rpReq))
	dec.HandleEvent(leg1Event(leg1Y, 10, base+1*ms, rpReq))
	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionTX, 10, base+2*ms, rpReq)) // X's, takes X
	dec.HandleEvent(wpEvent(rpLeg2B, mesh.DirectionTX, 10, base+3*ms, rpReq)) // Y's, takes Y

	late := base + 10*ms + responsePairWindowNs + 500*us
	dec.HandleEvent(wpEvent(rpLeg2B, mesh.DirectionRX, 10, base+10*ms, rpResp))
	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionRX, 10, late, rpResp))
	dec.HandleEvent(leg1Response(leg1Y, 10, late+20*us, rpResp, false))
	dec.HandleEvent(leg1Response(leg1X, 10, late+40*us, rpResp, false))

	src := sourcesByDest(dec.Drain(base + 60*ms))
	assert.Equal(t, leg1SrcX, src[rpDestA], "A (X's) moved to Y")
	assert.Equal(t, leg1SrcY, src[rpDestB], "B (Y's) moved to X by the swap rule")
	assert.Zero(t, dec.Stats().FallbackPairsCorrected)
}

// X, Y, Z. A is Y's and takes X; B is Z's and takes Y. B's response is read and
// Z's write lands just past the window, so it settles nothing but retires Z. Then
// Y's write corrects A to Y. Z's write only marked B's read answered, so B is not
// settled on X by elimination (Z, answered, may be its inbound), X's entry is
// released, and X's own outbound C pairs with it.
func TestResponsePairingSwapRespectsAnsweredCandidate(t *testing.T) {
	dec := New(DefaultConfig())
	base := rpBaseTsNs
	dec.HandleEvent(leg1Event(leg1X, 10, base, rpReq))
	dec.HandleEvent(leg1Event(leg1Y, 10, base+1*ms, rpReq))
	dec.HandleEvent(leg1Event(rpLeg1Z, 10, base+2*ms, rpReq))
	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionTX, 10, base+3*ms, rpReq)) // Y's, takes X
	dec.HandleEvent(wpEvent(rpLeg2B, mesh.DirectionTX, 10, base+4*ms, rpReq)) // Z's, takes Y

	dec.HandleEvent(wpEvent(rpLeg2B, mesh.DirectionRX, 10, base+10*ms, rpResp))
	dec.HandleEvent(leg1Response(rpLeg1Z, 10, base+10*ms+responsePairWindowNs+200*us, rpResp, false)) // just past the window
	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionRX, 10, base+10*ms+responsePairWindowNs+3*ms, rpResp))
	dec.HandleEvent(leg1Response(leg1Y, 10, base+10*ms+responsePairWindowNs+3*ms+200*us, rpResp, false))

	dec.HandleEvent(wpEvent(rpLeg2D, mesh.DirectionTX, 10, base+40*ms, rpReq)) // X's, cold pool

	src := sourcesByDest(dec.Drain(base + 100*ms))
	assert.Equal(t, leg1SrcY, src[rpDestA])
	assert.NotEqual(t, leg1SrcX, src[rpDestB], "B (Z's) settled on X by elimination")
	assert.Equal(t, leg1SrcX, src[rpDestD], "X's own outbound unpaired")
}

// One read completing two responses keeps each response's status. A (/a, X's)
// answers 404 and B (Z's, but FIFO took Y) answers 200 in one read; Z's 200 write
// settles B.
func TestResponsePairingMultiReadStatusPerResponse(t *testing.T) {
	dec := New(DefaultConfig())
	base := rpBaseTsNs
	reqA := []byte("GET /a HTTP/1.1\r\nHost: sb1-server:8080\r\n\r\n")
	nf := []byte("HTTP/1.1 404 Not Found\r\nContent-Length: 0\r\n\r\n")
	dec.HandleEvent(leg1Event(leg1X, 10, base, reqA))
	dec.HandleEvent(leg1Event(leg1Y, 10, base+1*ms, rpReq))
	dec.HandleEvent(leg1Event(rpLeg1Z, 10, base+2*ms, rpReq))
	// One upstream connection, two pipelined-looking requests so one read completes both.
	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionTX, 10, base+3*ms, reqA))  // X's
	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionTX, 10, base+4*ms, rpReq)) // Z's, takes Y
	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionRX, 10, base+10*ms, append(append([]byte(nil), nf...), rpResp...)))
	dec.HandleEvent(leg1Response(leg1X, 10, base+10*ms+100*us, nf, false))
	dec.HandleEvent(leg1Response(rpLeg1Z, 10, base+10*ms+200*us, rpResp, false))

	assert.Equal(t, 1, int(dec.Stats().FallbackPairsCorrected), "Z's 200 write could not see B's 200")
}

// The batched case: Envoy reads A's then B's response in one epoll pass, then
// writes Y then X (activation order). Same status, but Content-Length (relayed
// unchanged, present in the Leg 2 read and the Leg 1 write head) differs, so each
// write matches one read.
func TestResponsePairingBatchedByContentLength(t *testing.T) {
	dec := New(DefaultConfig())
	base := rpBaseTsNs
	leg1OutOfOrder(dec) // A (Y's) takes X, B (X's) takes Y
	respA := []byte("HTTP/1.1 200 OK\r\nContent-Length: 5\r\n\r\nhello")
	respB := []byte("HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nOK")

	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionRX, 10, base+10*ms, respA))
	dec.HandleEvent(wpEvent(rpLeg2B, mesh.DirectionRX, 10, base+10*ms+100*us, respB))
	dec.HandleEvent(leg1Response(leg1Y, 10, base+10*ms+300*us, respA, false))
	dec.HandleEvent(leg1Response(leg1X, 10, base+10*ms+400*us, respB, false))

	src := sourcesByDest(dec.Drain(base + 50*ms))
	assert.Equal(t, leg1SrcY, src[rpDestA])
	assert.Equal(t, leg1SrcX, src[rpDestB])
}

// The same batch on HTTP/2 Leg 1 and Leg 2 (gRPC-style: every :status is 200),
// one upstream connection per request so each response is its own read. Status and
// length cannot tell them apart; the two writes for the same two reads settle in
// read order.
func TestResponsePairingBatchedH2InReadOrder(t *testing.T) {
	dec := New(DefaultConfig())
	base := rpBaseTsNs
	fields := [][2]string{{":method", "POST"}, {":authority", "sb1-server:8079"}, {":path", "/pkg.Svc/Call"}}
	leg2A := makeTuple("100.64.6.6", 48990, "100.64.1.68", 8079, 200)
	leg2B := makeTuple("100.64.6.6", 48992, "100.64.1.69", 8079, 200)
	dec.HandleEvent(leg1Event(leg1X, 10, base, innerH2HeadersSID(t, true, 1, false, fields...)))
	dec.HandleEvent(leg1Event(leg1Y, 10, base+1*ms, innerH2HeadersSID(t, true, 1, false, fields...)))
	dec.HandleEvent(wpEvent(leg2A, mesh.DirectionTX, 10, base+2*ms, leg2H2Request(t, 1, fields...))) // Y's
	dec.HandleEvent(wpEvent(leg2B, mesh.DirectionTX, 10, base+5*ms, leg2H2Request(t, 1, fields...))) // X's
	status := func() []byte { return innerH2HeadersSID(t, false, 1, false, [2]string{":status", "200"}) }
	dec.HandleEvent(wpEvent(leg2A, mesh.DirectionRX, 10, base+10*ms, status()))
	dec.HandleEvent(wpEvent(leg2B, mesh.DirectionRX, 10, base+10*ms+100*us, status()))
	dec.HandleEvent(leg1Response(leg1Y, 10, base+10*ms+300*us, status(), false))
	dec.HandleEvent(leg1Response(leg1X, 10, base+10*ms+400*us, status(), false))

	src := sourcesByDest(dec.Drain(base + 50*ms))
	assert.Equal(t, leg1SrcY, src["100.64.1.68:8079"])
	assert.Equal(t, leg1SrcX, src["100.64.1.69:8079"])
}

// Envoy can serve an HTTP/1.1 Leg 1 over an HTTP/2 Leg 2; the fallback still pairs.
func TestSidecarLeg1HTTP1PairsWithHTTP2Leg2(t *testing.T) {
	dec := New(DefaultConfig())
	base := rpBaseTsNs
	leg2 := makeTuple("100.64.6.6", 48994, "100.64.1.68", 8080, 200)
	dec.HandleEvent(leg1Event(leg1X, 10, base, rpReq))
	dec.HandleEvent(wpEvent(leg2, mesh.DirectionTX, 10, base+1*ms, leg2H2Request(t, 1,
		[2]string{":method", "GET"}, [2]string{":authority", "sb1-server:8080"}, [2]string{":path", "/svc"})))

	assert.Equal(t, []string{leg1SrcX}, l7Sources(dec.Drain(base+50*ms)))
}

var (
	rpResp503Chunked = []byte("HTTP/1.1 503 Service Unavailable\r\nTransfer-Encoding: chunked\r\n\r\n0\r\n\r\n")
	rpWrite503Head   = []byte("HTTP/1.1 503 Service Unavailable\r\ntransfer-encoding: chunked\r\n\r\n")
	rpLocalReply503  = []byte("HTTP/1.1 503 Service Unavailable\r\ncontent-length: 19\r\n\r\nno healthy upstream")
	rpResp503NHU     = []byte("HTTP/1.1 503 Service Unavailable\r\ncontent-length: 19\r\n\r\nno healthy upstream")
)

// X, Y, Z on one worker; A is X's and takes X, B is Y's and takes Y (both picks
// correct). Z gets a local 503 (overflow), never reaching Leg 2. The upstream 503s are
// chunked, so their length is unknown and matches anything. Z's local reply is written
// first: it matches A and B (Z is a candidate of both) and is stored as ambiguous. Z
// is neither pair's pick, so X's write does not settle with it; X's and Y's writes,
// the two picks, settle A and B in read order (both confirmed).
func TestResponsePairingLocalReplyNotInReadOrder(t *testing.T) {
	dec := New(DefaultConfig())
	base := rpBaseTsNs
	dec.HandleEvent(leg1Event(leg1X, 10, base, rpReq))
	dec.HandleEvent(leg1Event(leg1Y, 10, base+1*ms, rpReq))
	dec.HandleEvent(leg1Event(rpLeg1Z, 10, base+2*ms, rpReq))
	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionTX, 10, base+3*ms, rpReq)) // X's, takes X
	dec.HandleEvent(wpEvent(rpLeg2B, mesh.DirectionTX, 10, base+4*ms, rpReq)) // Y's, takes Y

	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionRX, 10, base+10*ms, rpResp503Chunked))
	dec.HandleEvent(wpEvent(rpLeg2B, mesh.DirectionRX, 10, base+10*ms+100*us, rpResp503Chunked))
	dec.HandleEvent(leg1Response(rpLeg1Z, 10, base+10*ms+150*us, rpLocalReply503, false)) // local reply
	dec.HandleEvent(leg1Response(leg1X, 10, base+10*ms+200*us, rpWrite503Head, false))
	dec.HandleEvent(leg1Response(leg1Y, 10, base+10*ms+250*us, rpWrite503Head, false))

	src := sourcesByDest(dec.Drain(base + 60*ms))
	assert.Equal(t, leg1SrcX, src[rpDestA], "A (X's) settled on Z")
	assert.Equal(t, leg1SrcY, src[rpDestB], "B (Y's) settled on X")
	assert.Zero(t, dec.Stats().FallbackPairsCorrected)
}

// The same with known lengths: the server sidecar's own local reply ("no healthy
// upstream", 19 bytes) is relayed for A and B, and the client sidecar answers Z with
// the identical local reply. Status and length agree; the picks check still keeps
// Z's write out of the read-order rule.
func TestResponsePairingIdenticalLocalRepliesNotInReadOrder(t *testing.T) {
	dec := New(DefaultConfig())
	base := rpBaseTsNs
	dec.HandleEvent(leg1Event(leg1X, 10, base, rpReq))
	dec.HandleEvent(leg1Event(leg1Y, 10, base+1*ms, rpReq))
	dec.HandleEvent(leg1Event(rpLeg1Z, 10, base+2*ms, rpReq))
	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionTX, 10, base+3*ms, rpReq)) // X's, takes X
	dec.HandleEvent(wpEvent(rpLeg2B, mesh.DirectionTX, 10, base+4*ms, rpReq)) // Y's, takes Y

	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionRX, 10, base+10*ms, rpResp503NHU))
	dec.HandleEvent(wpEvent(rpLeg2B, mesh.DirectionRX, 10, base+10*ms+100*us, rpResp503NHU))
	dec.HandleEvent(leg1Response(rpLeg1Z, 10, base+10*ms+150*us, rpLocalReply503, false))
	dec.HandleEvent(leg1Response(leg1X, 10, base+10*ms+200*us, rpResp503NHU, false))
	dec.HandleEvent(leg1Response(leg1Y, 10, base+10*ms+250*us, rpResp503NHU, false))

	src := sourcesByDest(dec.Drain(base + 60*ms))
	assert.Equal(t, leg1SrcX, src[rpDestA], "A (X's) settled on Z")
	assert.Equal(t, leg1SrcY, src[rpDestB], "B (Y's) settled on X")
}

// Residual: both picks correct (A is X's, B is Y's). B's response is read first, then
// A's, but Y's downstream write is delayed behind X's (Y's socket not writable, or Y
// shares an H2 downstream connection whose socket is full). The events match a swap
// with writes in read order (reads A, B; writes Y, X with A on X), the common case
// the read-order rule exists for, so both picks flip.
func TestResponsePairingWriteOrderInversionResidual(t *testing.T) {
	dec := New(DefaultConfig())
	base := rpBaseTsNs
	dec.HandleEvent(leg1Event(leg1X, 10, base, rpReq))
	dec.HandleEvent(leg1Event(leg1Y, 10, base+1*ms, rpReq))
	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionTX, 10, base+2*ms, rpReq)) // X's, takes X
	dec.HandleEvent(wpEvent(rpLeg2B, mesh.DirectionTX, 10, base+3*ms, rpReq)) // Y's, takes Y

	dec.HandleEvent(wpEvent(rpLeg2B, mesh.DirectionRX, 10, base+10*ms, rpResp))
	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionRX, 10, base+10*ms+100*us, rpResp))
	dec.HandleEvent(leg1Response(leg1X, 10, base+10*ms+200*us, rpResp, false))
	dec.HandleEvent(leg1Response(leg1Y, 10, base+10*ms+300*us, rpResp, false))

	src := sourcesByDest(dec.Drain(base + 60*ms))
	assert.Equal(t, leg1SrcY, src[rpDestA], "residual: A (X's) settled on Y")
	assert.Equal(t, leg1SrcX, src[rpDestB], "residual: B (Y's) settled on X")
}

// A chunked response whose body spans two reads is noted when its head is parsed,
// since Envoy writes the downstream head before the body completes.
func TestResponsePairingChunkedHeadNoted(t *testing.T) {
	dec := New(DefaultConfig())
	base := rpBaseTsNs
	leg1OutOfOrder(dec) // A (Y's) takes X, B (X's) takes Y

	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionRX, 10, base+10*ms, []byte("HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n5\r\nhello\r\n")))
	dec.HandleEvent(leg1Response(leg1Y, 10, base+10*ms+100*us, []byte("HTTP/1.1 200 OK\r\ntransfer-encoding: chunked\r\n\r\n"), false))
	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionRX, 10, base+10*ms+500*us, []byte("0\r\n\r\n")))

	src := sourcesByDest(dec.Drain(base + 60*ms))
	assert.Equal(t, leg1SrcY, src[rpDestA], "A (Y's) left on X")
}

// Drain drops an ambiguous write past its window, even if the worker never writes
// again.
func TestResponsePairingAmbiguousWritePruned(t *testing.T) {
	dec := New(DefaultConfig())
	base := rpBaseTsNs
	leg1OutOfOrder(dec)
	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionRX, 10, base+10*ms, rpResp))
	dec.HandleEvent(wpEvent(rpLeg2B, mesh.DirectionRX, 10, base+10*ms+100*us, rpResp))
	dec.HandleEvent(leg1Response(leg1Y, 10, base+10*ms+300*us, rpResp, false))
	dec.Drain(base + 10*1000*ms)
	assert.Empty(t, dec.ambWrites, "ambiguous write retained after its window and the hold")
}

// Envoy keeps the downstream protocol (the Istio default for an undeclared port). X
// is an HTTP/1.1 client, Y an h2c client, same (method, host, path). Y's outbound
// (H2) is dispatched before X's (HTTP/1.1). The same-protocol FIFO goes first, so
// each pairs with its own client.
func TestWaypointL7SameProtocolFirst(t *testing.T) {
	dec := New(DefaultConfig())
	base := rpBaseTsNs
	fields := [][2]string{{":method", "GET"}, {":authority", "sb1-server:8080"}, {":path", "/svc"}}
	leg2H2 := makeTuple("100.64.6.6", 48996, "100.64.1.70", 8080, 200)
	dec.HandleEvent(leg1Event(leg1X, 10, base, rpReq))                                                // HTTP/1.1
	dec.HandleEvent(leg1Event(leg1Y, 10, base+1*ms, innerH2HeadersSID(t, true, 1, false, fields...))) // h2c
	dec.HandleEvent(wpEvent(leg2H2, mesh.DirectionTX, 10, base+2*ms, leg2H2Request(t, 1, fields...))) // Y's
	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionTX, 10, base+3*ms, rpReq))                         // X's

	src := sourcesByDest(dec.Drain(base + 60*ms))
	assert.Equal(t, leg1SrcY, src["100.64.1.70:8080"], "Y's H2 outbound attributed to X")
	assert.Equal(t, leg1SrcX, src[rpDestA], "X's HTTP/1 outbound attributed to Y")
}

// Swapped picks (A is Y's and took X, B is X's and took Y); Z's outbound C gets a 500.
// Reads A, B (identical 200s), C. Writes X, Z, Y in read order of their own reads.
// Z's unique write leaves the pending ambiguous write, so Y's write settles the swap
// with it in read order.
func TestResponsePairingInterleavedWriteKeepsBatch(t *testing.T) {
	dec := New(DefaultConfig())
	base := rpBaseTsNs
	dec.HandleEvent(leg1Event(leg1X, 10, base, rpReq))
	dec.HandleEvent(leg1Event(leg1Y, 10, base+1*ms, rpReq))
	dec.HandleEvent(leg1Event(rpLeg1Z, 10, base+2*ms, rpReq))
	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionTX, 10, base+3*ms, rpReq)) // Y's, takes X
	dec.HandleEvent(wpEvent(rpLeg2B, mesh.DirectionTX, 10, base+4*ms, rpReq)) // X's, takes Y
	dec.HandleEvent(wpEvent(rpLeg2C, mesh.DirectionTX, 10, base+5*ms, rpReq)) // Z's, takes Z

	dec.HandleEvent(wpEvent(rpLeg2B, mesh.DirectionRX, 10, base+10*ms, rpResp))
	dec.HandleEvent(wpEvent(rpLeg2C, mesh.DirectionRX, 10, base+10*ms+50*us, rpResp500))
	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionRX, 10, base+10*ms+100*us, rpResp))
	dec.HandleEvent(leg1Response(leg1X, 10, base+10*ms+200*us, rpResp, false))
	dec.HandleEvent(leg1Response(rpLeg1Z, 10, base+10*ms+250*us, rpResp500, false))
	dec.HandleEvent(leg1Response(leg1Y, 10, base+10*ms+300*us, rpResp, false))

	src := sourcesByDest(dec.Drain(base + 60*ms))
	assert.Equal(t, leg1SrcY, src[rpDestA])
	assert.Equal(t, leg1SrcX, src[rpDestB])
}

// A three-way rotation: A (Y's) took X, B (Z's) took Y, C (X's) took Z. Reads A, B
// then writes Y, Z: the writes are the reads' owners but not both current picks.
// Both writes' requests went upstream, so the read-order rule settles them, and C is
// corrected by its own write later.
func TestResponsePairingRotation(t *testing.T) {
	dec := New(DefaultConfig())
	base := rpBaseTsNs
	dec.HandleEvent(leg1Event(leg1X, 10, base, rpReq))
	dec.HandleEvent(leg1Event(leg1Y, 10, base+1*ms, rpReq))
	dec.HandleEvent(leg1Event(rpLeg1Z, 10, base+2*ms, rpReq))
	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionTX, 10, base+3*ms, rpReq)) // Y's, takes X
	dec.HandleEvent(wpEvent(rpLeg2B, mesh.DirectionTX, 10, base+4*ms, rpReq)) // Z's, takes Y
	dec.HandleEvent(wpEvent(rpLeg2C, mesh.DirectionTX, 10, base+5*ms, rpReq)) // X's, takes Z
	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionRX, 10, base+10*ms, rpResp))
	dec.HandleEvent(wpEvent(rpLeg2B, mesh.DirectionRX, 10, base+10*ms+100*us, rpResp))
	dec.HandleEvent(leg1Response(leg1Y, 10, base+10*ms+200*us, rpResp, false))
	dec.HandleEvent(leg1Response(rpLeg1Z, 10, base+10*ms+300*us, rpResp, false))
	dec.HandleEvent(wpEvent(rpLeg2C, mesh.DirectionRX, 10, base+30*ms, rpResp))
	dec.HandleEvent(leg1Response(leg1X, 10, base+30*ms+200*us, rpResp, false))

	src := sourcesByDest(dec.Drain(base + 80*ms))
	assert.Equal(t, leg1SrcY, src[rpDestA])
	assert.Equal(t, rpSrcZ, src[rpDestB])
	assert.Equal(t, leg1SrcX, src[rpDestC])
}

// A write that matches no read (here an exact-paired traced client on another path)
// does not drop the pending ambiguous write, so the swap is still settled.
func TestResponsePairingUnrelatedTracedWriteKeepsBatch(t *testing.T) {
	dec := New(DefaultConfig())
	base := rpBaseTsNs
	zReq := []byte("GET /other HTTP/1.1\r\nHost: sb1-server:8080\r\nTraceparent: 00-zzz-01\r\n\r\n")
	dec.HandleEvent(leg1Event(leg1X, 10, base, rpReq))
	dec.HandleEvent(leg1Event(leg1Y, 10, base+1*ms, rpReq))
	dec.HandleEvent(leg1Event(rpLeg1Z, 10, base+2*ms, zReq))
	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionTX, 10, base+3*ms, rpReq)) // Y's, takes X
	dec.HandleEvent(wpEvent(rpLeg2B, mesh.DirectionTX, 10, base+4*ms, rpReq)) // X's, takes Y
	dec.HandleEvent(wpEvent(rpLeg2C, mesh.DirectionTX, 10, base+5*ms, zReq))  // Z's, exact
	dec.HandleEvent(wpEvent(rpLeg2B, mesh.DirectionRX, 10, base+10*ms, rpResp))
	dec.HandleEvent(wpEvent(rpLeg2C, mesh.DirectionRX, 10, base+10*ms+50*us, rpResp))
	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionRX, 10, base+10*ms+100*us, rpResp))
	dec.HandleEvent(leg1Response(leg1X, 10, base+10*ms+200*us, rpResp, false))
	dec.HandleEvent(leg1Response(rpLeg1Z, 10, base+10*ms+250*us, rpResp, false))
	dec.HandleEvent(leg1Response(leg1Y, 10, base+10*ms+300*us, rpResp, false))

	src := sourcesByDest(dec.Drain(base + 60*ms))
	assert.Equal(t, leg1SrcY, src[rpDestA])
	assert.Equal(t, leg1SrcX, src[rpDestB])
	assert.Equal(t, rpSrcZ, src[rpDestC])
}

// Envoy upgrades an HTTP/1.1 client to HTTP/2 upstream next to an h2c client. The
// same-protocol pick swaps them; candidates from both protocols let the response
// path correct it.
func TestResponsePairingUpgradedHTTP1Corrected(t *testing.T) {
	dec := New(DefaultConfig())
	base := rpBaseTsNs
	fields := [][2]string{{":method", "GET"}, {":authority", "sb1-server:8080"}, {":path", "/svc"}}
	leg2P := makeTuple("100.64.6.6", 48996, "100.64.1.70", 8080, 200)
	leg2Q := makeTuple("100.64.6.6", 48998, "100.64.1.71", 8080, 200)
	status := func() []byte { return innerH2HeadersSID(t, false, 1, false, [2]string{":status", "200"}) }
	dec.HandleEvent(leg1Event(leg1X, 10, base, rpReq))
	dec.HandleEvent(leg1Event(leg1Y, 10, base+1*ms, innerH2HeadersSID(t, true, 1, false, fields...)))
	dec.HandleEvent(wpEvent(leg2P, mesh.DirectionTX, 10, base+2*ms, leg2H2Request(t, 1, fields...))) // X's
	dec.HandleEvent(wpEvent(leg2Q, mesh.DirectionTX, 10, base+3*ms, leg2H2Request(t, 1, fields...))) // Y's
	dec.HandleEvent(wpEvent(leg2P, mesh.DirectionRX, 10, base+10*ms, status()))
	dec.HandleEvent(leg1Response(leg1X, 10, base+10*ms+100*us, rpResp, false))
	dec.HandleEvent(wpEvent(leg2Q, mesh.DirectionRX, 10, base+20*ms, status()))
	dec.HandleEvent(leg1Response(leg1Y, 10, base+20*ms+100*us, status(), false))

	src := sourcesByDest(dec.Drain(base + 60*ms))
	assert.Equal(t, leg1SrcX, src["100.64.1.70:8080"])
	assert.Equal(t, leg1SrcY, src["100.64.1.71:8080"])
}

// Regression guard: a plain swap with writes in read order is still corrected.
func TestResponsePairingSwapStillCorrected(t *testing.T) {
	dec := New(DefaultConfig())
	base := rpBaseTsNs
	leg1OutOfOrder(dec)
	dec.HandleEvent(wpEvent(rpLeg2B, mesh.DirectionRX, 10, base+10*ms, rpResp))
	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionRX, 10, base+10*ms+100*us, rpResp))
	dec.HandleEvent(leg1Response(leg1X, 10, base+10*ms+200*us, rpResp, false))
	dec.HandleEvent(leg1Response(leg1Y, 10, base+10*ms+300*us, rpResp, false))

	src := sourcesByDest(dec.Drain(base + 60*ms))
	assert.Equal(t, leg1SrcY, src[rpDestA])
	assert.Equal(t, leg1SrcX, src[rpDestB])
}

// A chunked response is noted once, at its head, not again when it completes.
func TestResponsePairingChunkedNotNotedTwice(t *testing.T) {
	dec := New(DefaultConfig())
	base := rpBaseTsNs
	leg1OutOfOrder(dec)
	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionRX, 10, base+10*ms, []byte("HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n5\r\nhello\r\n")))
	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionRX, 10, base+10*ms+50*us, []byte("0\r\n\r\n")))
	n := 0
	for k, reads := range dec.respReads {
		if k.tid != 10 {
			continue
		}
		for _, rr := range reads {
			n += len(rr.recs)
		}
	}
	assert.Equal(t, 1, n)
}

// A delayed request X (started 80 ms earlier) and two prompt requests Y and Z: A (Y's)
// takes X, B (Z's) takes Y. Y's write matches both reads; Z's write then matches only
// B. Z's entry was never taken (still live), but elimination only needs the earlier
// ambiguous write's request to have gone upstream, so A is settled on Y, and X's own
// outbound pairs with the released X.
func TestResponsePairingEliminationWithLiveEntry(t *testing.T) {
	dec := New(DefaultConfig())
	base := rpBaseTsNs
	dec.HandleEvent(leg1Event(leg1X, 10, base, rpReq))
	dec.HandleEvent(leg1Event(leg1Y, 10, base+80*ms, rpReq))
	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionTX, 10, base+80*ms+500*us, rpReq)) // Y's, takes X
	dec.HandleEvent(leg1Event(rpLeg1Z, 10, base+81*ms, rpReq))
	dec.HandleEvent(wpEvent(rpLeg2B, mesh.DirectionTX, 10, base+81*ms+500*us, rpReq)) // Z's, takes Y
	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionRX, 10, base+83*ms, rpResp))
	dec.HandleEvent(wpEvent(rpLeg2B, mesh.DirectionRX, 10, base+83*ms+100*us, rpResp))
	dec.HandleEvent(leg1Response(leg1Y, 10, base+83*ms+200*us, rpResp, false))
	dec.HandleEvent(leg1Response(rpLeg1Z, 10, base+83*ms+300*us, rpResp, false))
	dec.HandleEvent(wpEvent(rpLeg2C, mesh.DirectionTX, 10, base+180*ms, rpReq)) // X's, after the delay
	dec.HandleEvent(wpEvent(rpLeg2C, mesh.DirectionRX, 10, base+182*ms, rpResp))
	dec.HandleEvent(leg1Response(leg1X, 10, base+182*ms+200*us, rpResp, false))

	src := sourcesByDest(dec.Drain(base + 300*ms))
	assert.Equal(t, leg1SrcY, src[rpDestA])
	assert.Equal(t, rpSrcZ, src[rpDestB])
	assert.Equal(t, leg1SrcX, src[rpDestC])
}

var (
	rpLeg1W = makeTuple("127.0.0.1", 15001, "100.64.6.9", 51810, 200)
	rpSrcW  = "100.64.6.9:51810"
)

// Three prompt requests overlap a delayed one: A (Y's) takes X, B (Z's) takes Y, D
// (W's) takes Z. All three responses are read before any write. Y's write matches
// three reads and Z's two; W's write matches only D. Each settled read narrows the
// earlier ambiguous writes until each has one read left.
func TestResponsePairingEliminationChain(t *testing.T) {
	dec := New(DefaultConfig())
	base := rpBaseTsNs
	dec.HandleEvent(leg1Event(leg1X, 10, base, rpReq))
	dec.HandleEvent(leg1Event(leg1Y, 10, base+80*ms, rpReq))
	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionTX, 10, base+80*ms+200*us, rpReq))
	dec.HandleEvent(leg1Event(rpLeg1Z, 10, base+80*ms+400*us, rpReq))
	dec.HandleEvent(wpEvent(rpLeg2B, mesh.DirectionTX, 10, base+80*ms+600*us, rpReq))
	dec.HandleEvent(leg1Event(rpLeg1W, 10, base+80*ms+800*us, rpReq))
	dec.HandleEvent(wpEvent(rpLeg2D, mesh.DirectionTX, 10, base+81*ms, rpReq))
	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionRX, 10, base+83*ms, rpResp))
	dec.HandleEvent(wpEvent(rpLeg2B, mesh.DirectionRX, 10, base+83*ms+50*us, rpResp))
	dec.HandleEvent(wpEvent(rpLeg2D, mesh.DirectionRX, 10, base+83*ms+100*us, rpResp))
	dec.HandleEvent(leg1Response(leg1Y, 10, base+83*ms+150*us, rpResp, false))
	dec.HandleEvent(leg1Response(rpLeg1Z, 10, base+83*ms+200*us, rpResp, false))
	dec.HandleEvent(leg1Response(rpLeg1W, 10, base+83*ms+250*us, rpResp, false))
	dec.HandleEvent(wpEvent(rpLeg2C, mesh.DirectionTX, 10, base+180*ms, rpReq))
	dec.HandleEvent(wpEvent(rpLeg2C, mesh.DirectionRX, 10, base+182*ms, rpResp))
	dec.HandleEvent(leg1Response(leg1X, 10, base+182*ms+200*us, rpResp, false))

	src := sourcesByDest(dec.Drain(base + 300*ms))
	assert.Equal(t, leg1SrcY, src[rpDestA])
	assert.Equal(t, rpSrcZ, src[rpDestB])
	assert.Equal(t, rpSrcW, src[rpDestD])
	assert.Equal(t, leg1SrcX, src[rpDestC])
}

// Y's Leg 1 response write is lost, so A (Y's, took X) is emitted unconfirmed. X's
// own outbound C takes Y, and X's write corrects C to X. A's only other candidate is
// Y, the entry C held, so A's emitted record is corrected to Y before the drain.
func TestResponsePairingLostWriteSwapAfterEmit(t *testing.T) {
	dec := New(DefaultConfig())
	base := rpBaseTsNs
	dec.HandleEvent(leg1Event(leg1X, 10, base, rpReq))
	dec.HandleEvent(leg1Event(leg1Y, 10, base+80*ms, rpReq))
	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionTX, 10, base+80*ms+500*us, rpReq))
	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionRX, 10, base+83*ms, rpResp))
	dec.HandleEvent(wpEvent(rpLeg2C, mesh.DirectionTX, 10, base+180*ms, rpReq))
	dec.HandleEvent(wpEvent(rpLeg2C, mesh.DirectionRX, 10, base+182*ms, rpResp))
	dec.HandleEvent(leg1Response(leg1X, 10, base+182*ms+200*us, rpResp, false))

	src := sourcesByDest(dec.Drain(base + 300*ms))
	assert.Equal(t, leg1SrcY, src[rpDestA])
	assert.Equal(t, leg1SrcX, src[rpDestC])
}

// Under load the downstream write can trail the upstream read by a few milliseconds.
// A unique match 1.5 ms and 6 ms after its read still corrects both swapped pairs.
func TestResponsePairingWriteDelayedUnderLoad(t *testing.T) {
	dec := New(DefaultConfig())
	base := rpBaseTsNs
	leg1OutOfOrder(dec)

	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionRX, 10, base+10*ms, rpResp))
	dec.HandleEvent(leg1Response(leg1Y, 10, base+11*ms+500*us, rpResp, false))
	dec.HandleEvent(wpEvent(rpLeg2B, mesh.DirectionRX, 10, base+30*ms, rpResp))
	dec.HandleEvent(leg1Response(leg1X, 10, base+36*ms, rpResp, false))

	src := sourcesByDest(dec.Drain(base + 80*ms))
	assert.Equal(t, leg1SrcY, src[rpDestA])
	assert.Equal(t, leg1SrcX, src[rpDestB])
	st := dec.Stats()
	assert.Equal(t, uint64(2), st.FallbackPairsCorrected)
	assert.Zero(t, st.FallbackPairsUnconfirmed)
}

// A delayed write still counts only when it is the only match: with a second
// same-status read in the window, it is ambiguous and the picks stay.
func TestResponsePairingDelayedWriteWithSecondReadAmbiguous(t *testing.T) {
	dec := New(DefaultConfig())
	base := rpBaseTsNs
	leg1OutOfOrder(dec)

	dec.HandleEvent(wpEvent(rpLeg2A, mesh.DirectionRX, 10, base+10*ms, rpResp))
	dec.HandleEvent(wpEvent(rpLeg2B, mesh.DirectionRX, 10, base+14*ms, rpResp))
	dec.HandleEvent(leg1Response(leg1Y, 10, base+15*ms, rpResp, false))

	src := sourcesByDest(dec.Drain(base + 80*ms))
	assert.Equal(t, leg1SrcX, src[rpDestA])
	assert.Equal(t, leg1SrcY, src[rpDestB])
	assert.Zero(t, dec.Stats().FallbackPairsCorrected)
}
