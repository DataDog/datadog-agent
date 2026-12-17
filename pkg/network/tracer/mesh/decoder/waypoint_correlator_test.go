// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package decoder

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"

	"github.com/DataDog/datadog-agent/pkg/network/tracer/mesh"
)

const (
	corrTestPid = uint32(9921)
	us          = uint64(1_000)
	ms          = 1_000 * us
)

// --- L7 tuple fallback ---

func l7Req(tsNs uint64) *L7Record {
	return &L7Record{
		Protocol: ProtocolHTTP1,
		Method:   "GET",
		Host:     "sb2-server:8080",
		Path:     "/echo",
		TsNs:     tsNs,
	}
}

// l7In records a waypoint inbound request. The returned record is the handle a
// response retires.
func l7In(c *waypointL7Correlator, tid uint32, tsNs uint64, src string) *L7Record {
	rec := l7Req(tsNs)
	c.recordInbound(corrTestPid, tid, rec, src, waypointCorrFallbackMaxAgeNs)
	return rec
}

func l7Out(t *testing.T, c *waypointL7Correlator, tid uint32, tsNs uint64) string {
	t.Helper()
	return l7OutRec(t, c, tid, l7Req(tsNs))
}

func l7OutRec(t *testing.T, c *waypointL7Correlator, tid uint32, rec *L7Record) string {
	t.Helper()
	m, ok := c.matchOutbound(corrTestPid, tid, rec)
	if !ok {
		return ""
	}
	return m.entry.originalSource
}

func TestWaypointL7TupleFIFOSameTID(t *testing.T) {
	c := newWaypointL7Correlator()
	l7In(c, 10, 0, "A")
	l7In(c, 10, 250*us, "B")

	// outA is closer in time to inB than to inA; FIFO must still pick inA.
	assert.Equal(t, "A", l7Out(t, c, 10, 440*us))
	assert.Equal(t, "B", l7Out(t, c, 10, 490*us))
}

func TestWaypointL7TupleFIFOTwoTIDsInterleaved(t *testing.T) {
	c := newWaypointL7Correlator()
	base := uint64(1_000_000)
	l7In(c, 10, base, "A10")
	l7In(c, 20, base, "A20")
	l7In(c, 10, base+250*us, "B10")
	l7In(c, 20, base+250*us, "B20")

	assert.Equal(t, "A20", l7Out(t, c, 20, base+440*us))
	assert.Equal(t, "A10", l7Out(t, c, 10, base+440*us))
	assert.Equal(t, "B10", l7Out(t, c, 10, base+490*us))
	assert.Equal(t, "B20", l7Out(t, c, 20, base+490*us))
}

// Two same-TID inbounds parsed from one read share a timestamp; arrival order wins.
func TestWaypointL7TupleEqualTimestampKeepsArrivalOrder(t *testing.T) {
	c := newWaypointL7Correlator()
	base := uint64(1_000_000)
	l7In(c, 10, base, "A")
	l7In(c, 10, base, "B")

	assert.Equal(t, "A", l7Out(t, c, 10, base+300*us))
	assert.Equal(t, "B", l7Out(t, c, 10, base+600*us))
}

func TestWaypointL7TupleIgnoresLaterInbound(t *testing.T) {
	c := newWaypointL7Correlator()
	base := uint64(1_000_000)
	l7In(c, 10, base+100*us, "later")

	// Only a later inbound exists: no match, and the entry stays available.
	assert.Equal(t, "", l7Out(t, c, 10, base))
	assert.Equal(t, "later", l7Out(t, c, 10, base+200*us))
}

// An outbound whose own inbound was missed must not take another worker's entry.
func TestWaypointL7TupleRequiresSameTID(t *testing.T) {
	c := newWaypointL7Correlator()
	base := uint64(1_000_000_000)
	l7In(c, 20, base, "B-on-w2")

	assert.Equal(t, "", l7Out(t, c, 10, base+500*us))
	assert.Equal(t, "B-on-w2", l7Out(t, c, 20, base+1*ms))
}

// The fallback age bound is below the TTL, so the TTL only matters for exact-ID
// matches; test it through traceparent.
func TestWaypointL7TTL(t *testing.T) {
	require.Less(t, waypointCorrFallbackMaxAgeNs, waypointCorrTTLNs)
	c := newWaypointL7Correlator()
	base := uint64(10_000_000_000)

	withTP := func(ts uint64, tp string) *L7Record {
		r := l7Req(ts)
		r.Path = "/other"
		r.Traceparent = tp
		return r
	}
	c.recordInbound(corrTestPid, 10, withTP(base, "tp-expired"), "expired", waypointCorrFallbackMaxAgeNs)
	c.recordInbound(corrTestPid, 10, withTP(base, "tp-live"), "live", waypointCorrFallbackMaxAgeNs)

	assert.Equal(t, "", l7OutRec(t, c, 10, withTP(base+waypointCorrTTLNs+1, "tp-expired")))
	assert.Equal(t, "live", l7OutRec(t, c, 10, withTP(base+waypointCorrTTLNs, "tp-live")))
}

// One local reply (an inbound answered without an outbound) under steady load must
// not shift every later same-tuple pair.
func TestWaypointL7LocalReplyDoesNotCascade(t *testing.T) {
	c := newWaypointL7Correlator()
	base := uint64(1_000_000_000)
	denied := l7In(c, 10, base, "denied")
	c.retire(denied) // Envoy writes the 403 downstream

	wrong := 0
	for i := 0; i < 200; i++ {
		in := base + 10*ms + uint64(i)*10*ms
		src := fmt.Sprintf("req-%d", i)
		rec := l7In(c, 10, in, src)
		if l7Out(t, c, 10, in+400*us) != src {
			wrong++
		}
		c.retire(rec)
	}
	assert.Zero(t, wrong)
}

// 10% local replies at 200 rps.
func TestWaypointL7PeriodicLocalReplies(t *testing.T) {
	c := newWaypointL7Correlator()
	base := uint64(1_000_000_000)
	wrong, unpaired := 0, 0
	for i := 0; i < 1000; i++ {
		in := base + uint64(i)*5*ms
		src := fmt.Sprintf("req-%d", i)
		rec := l7In(c, 10, in, src)
		if i%10 == 0 {
			c.retire(rec)
			continue
		}
		switch l7Out(t, c, 10, in+400*us) {
		case "":
			unpaired++
		case src:
		default:
			wrong++
		}
		c.retire(rec)
	}
	assert.Zero(t, wrong)
	assert.Zero(t, unpaired)
}

// A retry is a second outbound for one inbound. Envoy reuses the x-request-id it put
// on the first attempt, so the retry pairs with the same inbound and does not take
// the next request's.
func TestWaypointL7RetryPairsWithSameInbound(t *testing.T) {
	c := newWaypointL7Correlator()
	base := uint64(1_000_000_000)
	withID := func(ts uint64, id string) *L7Record {
		r := l7Req(ts)
		r.XRequestID = id
		return r
	}

	l7In(c, 10, base, "A")
	assert.Equal(t, "A", l7OutRec(t, c, 10, withID(base+1*ms, "rid-a")))
	l7In(c, 10, base+20*ms, "B")
	assert.Equal(t, "A", l7OutRec(t, c, 10, withID(base+20*ms+500*us, "rid-a")), "retry")
	assert.Equal(t, "B", l7OutRec(t, c, 10, withID(base+21*ms, "rid-b")))
}

// Dispatch slower than 50 ms (ext_authz, cold upstream pool, CPU throttling) still pairs.
func TestWaypointL7SlowDispatchPairs(t *testing.T) {
	c := newWaypointL7Correlator()
	base := uint64(1_000_000_000)
	l7In(c, 10, base, "solo")
	assert.Equal(t, "solo", l7Out(t, c, 10, base+60*ms))

	// 50 rps with a constant 60 ms dispatch delay: three requests in flight.
	c = newWaypointL7Correlator()
	recs := make([]*L7Record, 100)
	wrong, unpaired := 0, 0
	for i := 0; i < 100; i++ {
		recs[i] = l7In(c, 10, base+uint64(i)*20*ms, fmt.Sprintf("r%d", i))
		if i < 3 {
			continue
		}
		j := i - 3
		switch l7Out(t, c, 10, base+uint64(j)*20*ms+60*ms+1) {
		case "":
			unpaired++
		case fmt.Sprintf("r%d", j):
		default:
			wrong++
		}
		c.retire(recs[j])
	}
	assert.Zero(t, wrong)
	assert.Zero(t, unpaired)
}

// When one worker reads inA, inB and writes outB before outA (B's upstream pool is
// warm, A's is cold), the request-time FIFO pick swaps the two sources. The decoder
// corrects them on the response path (response_pairing_test.go); the correlator alone
// has nothing to tell them apart.
func TestWaypointL7OutOfOrderDispatchSwaps(t *testing.T) {
	c := newWaypointL7Correlator()
	base := uint64(1_000_000_000)
	l7In(c, 10, base, "A")
	l7In(c, 10, base+1*ms, "B")

	assert.Equal(t, "A", l7Out(t, c, 10, base+2*ms), "outB takes A")
	assert.Equal(t, "B", l7Out(t, c, 10, base+5*ms), "outA takes B")
	assert.Equal(t, uint64(1), c.ambiguousPicks, "only the first pick saw two sources")
}

// Each entry carries its own age bound.
func TestWaypointL7HonoursEntryBound(t *testing.T) {
	c := newWaypointL7Correlator()
	base := uint64(1_000_000_000)
	c.recordInbound(corrTestPid, 10, l7Req(base), "leg1", leg1L4FallbackMaxAgeNs)
	assert.Equal(t, "", l7Out(t, c, 10, base+leg1L4FallbackMaxAgeNs+1))
	c.recordInbound(corrTestPid, 10, l7Req(base+100*ms), "leg1-fresh", leg1L4FallbackMaxAgeNs)
	assert.Equal(t, "leg1-fresh", l7Out(t, c, 10, base+100*ms+leg1L4FallbackMaxAgeNs))
}

// Filling the correlator drops consumed entries instead of wiping in-flight ones.
func TestWaypointL7CompactionKeepsInFlight(t *testing.T) {
	c := newWaypointL7Correlator()
	base := uint64(1_000_000_000)
	var prev *L7Record
	wrong, unpaired := 0, 0
	for i := 0; i < 5*waypointCorrMaxEntries; i++ {
		in := base + uint64(i)*200*us
		rec := l7In(c, 10, in, fmt.Sprintf("s%d", i))
		if prev != nil {
			// The outbound for request i-1 follows inbound i.
			switch l7Out(t, c, 10, in+100*us) {
			case "":
				unpaired++
			case fmt.Sprintf("s%d", i-1):
			default:
				wrong++
			}
			c.retire(prev)
		}
		prev = rec
		require.LessOrEqual(t, len(c.order), waypointCorrMaxEntries)
	}
	assert.Zero(t, wrong)
	assert.Zero(t, unpaired)
}

func TestWaypointL7AmbiguousPicksStat(t *testing.T) {
	c := newWaypointL7Correlator()
	base := uint64(1_000_000_000)
	l7In(c, 10, base, "same")
	l7In(c, 10, base+1*ms, "same")
	l7In(c, 20, base+1*ms, "other-worker")
	assert.Equal(t, "same", l7Out(t, c, 10, base+2*ms))
	assert.Zero(t, c.ambiguousPicks, "one distinct source on this worker")

	l7In(c, 10, base+3*ms, "different")
	assert.Equal(t, "same", l7Out(t, c, 10, base+4*ms))
	assert.Equal(t, uint64(1), c.ambiguousPicks)
}

// --- L4 fingerprint ---

var l4Payload = []byte("ping 0\n")

var l4TestStreamID uint32

// l4In records the first chunk of a new inbound stream and returns the stream's key.
func l4In(c *waypointL4Correlator, tid uint32, tsNs uint64, src string) tunnelKey {
	l4TestStreamID++
	return l4InKey(c, tid, tsNs, src, tunnelKey{streamID: l4TestStreamID})
}

func l4InKey(c *waypointL4Correlator, tid uint32, tsNs uint64, src string, inKey tunnelKey) tunnelKey {
	c.recordInbound(corrTestPid, tid, 8078, tsNs, waypointCorrFallbackMaxAgeNs, inKey, &TunnelRecord{OriginalSource: src}, l4Payload)
	return inKey
}

func l4Out(t *testing.T, c *waypointL4Correlator, tid uint32, tsNs uint64) string {
	t.Helper()
	e, ok := c.matchOutbound(corrTestPid, tid, 8078, tsNs, l4Payload)
	if !ok {
		return ""
	}
	return e.originalSource
}

func TestWaypointL4FIFOSameTID(t *testing.T) {
	c := newWaypointL4Correlator()
	l4In(c, 10, 0, "A")
	l4In(c, 10, 250*us, "B")

	assert.Equal(t, "A", l4Out(t, c, 10, 440*us))
	assert.Equal(t, "B", l4Out(t, c, 10, 490*us))
	assert.Equal(t, 0, c.count)
}

func TestWaypointL4FIFOTwoTIDsInterleaved(t *testing.T) {
	c := newWaypointL4Correlator()
	base := uint64(1_000_000)
	l4In(c, 10, base, "A10")
	l4In(c, 20, base, "A20")
	l4In(c, 10, base+250*us, "B10")
	l4In(c, 20, base+250*us, "B20")

	assert.Equal(t, "A20", l4Out(t, c, 20, base+440*us))
	assert.Equal(t, "A10", l4Out(t, c, 10, base+440*us))
	assert.Equal(t, "B10", l4Out(t, c, 10, base+490*us))
	assert.Equal(t, "B20", l4Out(t, c, 20, base+490*us))
}

func TestWaypointL4IgnoresLaterInboundAndOtherTID(t *testing.T) {
	c := newWaypointL4Correlator()
	base := uint64(1_000_000)
	l4In(c, 10, base+100*us, "later")

	assert.Equal(t, "", l4Out(t, c, 10, base))
	require.Equal(t, 1, c.count)

	l4In(c, 20, base+50*us, "earlier-other-tid")
	assert.Equal(t, "later", l4Out(t, c, 10, base+200*us))
	assert.Equal(t, "", l4Out(t, c, 10, base+300*us))
	assert.Equal(t, 1, c.count)
}

// An inbound tunnel closed without being forwarded is retired and cannot shift later pairs.
func TestWaypointL4ClosedTunnelDoesNotCascade(t *testing.T) {
	c := newWaypointL4Correlator()
	base := uint64(1_000_000_000)
	orphan := l4In(c, 10, base, "orphan")
	c.retire(orphan)

	for i := 0; i < 200; i++ {
		in := base + 5*ms + uint64(i)*5*ms
		src := fmt.Sprintf("conn-%d", i)
		l4In(c, 10, in, src)
		assert.Equal(t, src, l4Out(t, c, 10, in+400*us), "outbound %d", i)
	}
	assert.Equal(t, 0, c.count)
}

// Pairing drops the inbound stream's other entries, so chunks it sent before Envoy
// forwarded the first cannot pair with another stream's outbound.
func TestWaypointL4PairRetiresSiblingChunks(t *testing.T) {
	c := newWaypointL4Correlator()
	base := uint64(1_000_000_000)
	x := tunnelKey{streamID: 3}
	l4InKey(c, 10, base, "podX", x)
	l4InKey(c, 10, base+1*ms, "podX", x)
	assert.Equal(t, "podX", l4Out(t, c, 10, base+2*ms))
	assert.Equal(t, 0, c.count)

	l4In(c, 10, base+5*ms, "podY")
	assert.Equal(t, "podY", l4Out(t, c, 10, base+5*ms+300*us))
}

func TestWaypointL4SlowConnectPairs(t *testing.T) {
	c := newWaypointL4Correlator()
	base := uint64(1_000_000_000)
	l4In(c, 10, base, "client")
	assert.Equal(t, "client", l4Out(t, c, 10, base+70*ms))
}

func TestWaypointL4TTLPrunes(t *testing.T) {
	c := newWaypointL4Correlator()
	base := uint64(10_000_000_000)
	l4In(c, 10, base, "expired")
	require.Equal(t, 1, c.count)

	assert.Equal(t, "", l4Out(t, c, 10, base+waypointCorrTTLNs+1))
	assert.Equal(t, 0, c.count)
	assert.Empty(t, c.entries)
}

// Fingerprint keys deleted and re-added must not grow the order slice without bound.
func TestWaypointL4OrderStaysBounded(t *testing.T) {
	c := newWaypointL4Correlator()
	for i := 0; i < 200_000; i++ {
		data := []byte(fmt.Sprintf("unique-%08d-payload", i))
		ts := uint64(i) * us
		inKey := tunnelKey{streamID: uint32(i + 1)}
		require.True(t, c.recordInbound(corrTestPid, 10, 443, ts, waypointCorrFallbackMaxAgeNs, inKey, &TunnelRecord{OriginalSource: "x"}, data))
		_, ok := c.matchOutbound(corrTestPid, 10, 443, ts+100, data)
		require.True(t, ok)
	}
	assert.Equal(t, 0, c.count)
	assert.LessOrEqual(t, len(c.order), 2*len(c.entries)+orderCompactBase+1)
	assert.Empty(t, c.byIn)
}

// --- Decoder paths that retire inbound entries ---

func wpEvent(tuple mesh.RawConnTuple, dir mesh.Direction, tid uint32, ts uint64, payload []byte) mesh.Event {
	ev := dataEvent(tuple, mesh.ProxyTypeEnvoy, dir, uint64(tid), ts, payload, true)
	ev.Header.Pid = corrTestPid
	ev.Header.Tid = tid
	return ev
}

// hboneFrames builds outer HBONE frames: an optional client preface, a CONNECT for
// sid (when auth is set) and one DATA frame carrying inner.
func hboneFrames(t *testing.T, preface bool, sid uint32, auth, fwd string, inner []byte) []byte {
	t.Helper()
	var out []byte
	if preface {
		out = append(out, h2Preface...)
	}
	return append(out, buildH2Frames(t, func(fr *http2.Framer) {
		if auth != "" {
			var hb bytes.Buffer
			hdrs := [][2]string{{":method", "CONNECT"}, {":authority", auth}}
			if fwd != "" {
				hdrs = append(hdrs, [2]string{"forwarded", fwd})
			}
			block := encodeHPACK(t, hpack.NewEncoder(&hb), &hb, hdrs...)
			require.NoError(t, fr.WriteHeaders(http2.HeadersFrameParam{StreamID: sid, BlockFragment: block, EndHeaders: true}))
		}
		require.NoError(t, fr.WriteData(sid, false, inner))
	})...)
}

// innerH2Headers builds inner HTTP/2 HEADERS for inner stream 1, with the client
// preface when preface is set.
func innerH2Headers(t *testing.T, preface bool, endStream bool, fields ...[2]string) []byte {
	t.Helper()
	var hb bytes.Buffer
	block := encodeHPACK(t, hpack.NewEncoder(&hb), &hb, fields...)
	var out []byte
	if preface {
		out = append(out, h2Preface...)
	}
	return append(out, buildH2Frames(t, func(fr *http2.Framer) {
		require.NoError(t, fr.WriteHeaders(http2.HeadersFrameParam{StreamID: 1, BlockFragment: block, EndHeaders: true, EndStream: endStream}))
	})...)
}

func pairedOutboundSource(t *testing.T, res DrainResult, outerStreamID uint32) string {
	t.Helper()
	for _, r := range res.L7Records {
		if r.Dir == mesh.DirectionTX && r.OuterStreamID == outerStreamID {
			return r.OriginalSource
		}
	}
	require.Failf(t, "no outbound record", "outer stream %d", outerStreamID)
	return ""
}

var (
	// One ztunnel HBONE connection into the waypoint carries every inbound request.
	wpInTuple  = makeTuple("100.64.132.21", 15008, "100.64.69.242", 45836, 500)
	wpOutTuple = makeTuple("100.64.132.21", 56942, "100.64.131.20", 15008, 500)
)

const (
	fwdDenied = `for="100.64.69.10:40000";host=sb2-server.sb2-servers.svc.cluster.local`
	fwdAllow  = `for="100.64.69.20:40000";host=sb2-server.sb2-servers.svc.cluster.local`
)

// A local reply on an inner HTTP/1.1 request (Envoy writes the 403 back into the
// inbound tunnel) retires that inbound, so the next request's outbound pairs with
// its own inbound.
func TestWaypointInnerHTTP1LocalReplyRetiresInbound(t *testing.T) {
	dec := New(DefaultConfig())
	base := uint64(1_000_000_000)
	req := []byte("GET /echo HTTP/1.1\r\nHost: sb2-server:8080\r\n\r\n")

	dec.HandleEvent(wpEvent(wpInTuple, mesh.DirectionRX, 10, base,
		hboneFrames(t, true, 3, "172.20.24.198:8080", fwdDenied, req)))
	dec.HandleEvent(wpEvent(wpInTuple, mesh.DirectionTX, 10, base+1*ms,
		hboneFrames(t, false, 3, "", "", []byte("HTTP/1.1 403 Forbidden\r\nContent-Length: 0\r\n\r\n"))))

	dec.HandleEvent(wpEvent(wpInTuple, mesh.DirectionRX, 10, base+10*ms,
		hboneFrames(t, false, 5, "172.20.24.198:8080", fwdAllow, req)))
	dec.HandleEvent(wpEvent(wpOutTuple, mesh.DirectionTX, 10, base+10*ms+400*us,
		hboneFrames(t, true, 7, "100.64.131.20:8080", "",
			[]byte("GET /echo HTTP/1.1\r\nHost: sb2-server:8080\r\nX-Request-Id: rid-1\r\n\r\n"))))

	assert.Equal(t, "100.64.69.20:40000", pairedOutboundSource(t, dec.Drain(base+20*ms), 7))
}

// Same for inner HTTP/2: the final response HEADERS on the inbound inner stream
// retire it.
func TestWaypointInnerHTTP2LocalReplyRetiresInbound(t *testing.T) {
	dec := New(DefaultConfig())
	base := uint64(1_000_000_000)
	reqFields := [][2]string{{":method", "POST"}, {":authority", "sb2-server:8079"}, {":path", "/fortio.Echo/Echo"}}

	dec.HandleEvent(wpEvent(wpInTuple, mesh.DirectionRX, 10, base,
		hboneFrames(t, true, 3, "172.20.24.198:8079", fwdDenied, innerH2Headers(t, true, false, reqFields...))))
	dec.HandleEvent(wpEvent(wpInTuple, mesh.DirectionTX, 10, base+1*ms,
		hboneFrames(t, false, 3, "", "", innerH2Headers(t, false, true, [2]string{":status", "403"}))))

	dec.HandleEvent(wpEvent(wpInTuple, mesh.DirectionRX, 10, base+10*ms,
		hboneFrames(t, false, 5, "172.20.24.198:8079", fwdAllow, innerH2Headers(t, true, false, reqFields...))))
	dec.HandleEvent(wpEvent(wpOutTuple, mesh.DirectionTX, 10, base+10*ms+400*us,
		hboneFrames(t, true, 7, "100.64.131.20:8079", "", innerH2Headers(t, true, false, reqFields...))))

	assert.Equal(t, "100.64.69.20:40000", pairedOutboundSource(t, dec.Drain(base+20*ms), 7))
}

// 1xx informational headers do not answer the request, so the inbound stays pairable.
func TestWaypointInnerHTTP2InformationalKeepsInbound(t *testing.T) {
	dec := New(DefaultConfig())
	base := uint64(1_000_000_000)
	reqFields := [][2]string{{":method", "POST"}, {":authority", "sb2-server:8079"}, {":path", "/upload"}}

	dec.HandleEvent(wpEvent(wpInTuple, mesh.DirectionRX, 10, base,
		hboneFrames(t, true, 3, "172.20.24.198:8079", fwdAllow, innerH2Headers(t, true, false, reqFields...))))
	dec.HandleEvent(wpEvent(wpInTuple, mesh.DirectionTX, 10, base+1*ms,
		hboneFrames(t, false, 3, "", "", innerH2Headers(t, false, false, [2]string{":status", "100"}))))
	dec.HandleEvent(wpEvent(wpOutTuple, mesh.DirectionTX, 10, base+2*ms,
		hboneFrames(t, true, 7, "100.64.131.20:8079", "", innerH2Headers(t, true, false, reqFields...))))

	assert.Equal(t, "100.64.69.20:40000", pairedOutboundSource(t, dec.Drain(base+20*ms), 7))
}

var (
	leg1X = makeTuple("127.0.0.1", 15001, "100.64.6.6", 51774, 200)
	leg1Y = makeTuple("127.0.0.1", 15001, "100.64.6.7", 51788, 200)
)

func leg1Event(tuple mesh.RawConnTuple, tid uint32, ts uint64, payload []byte) mesh.Event {
	ev := wpEvent(tuple, mesh.DirectionRX, tid, ts, payload)
	ev.Header.Flags |= mesh.FlagPlaintext
	return ev
}

func tunnelSourceByDest(res DrainResult) map[string]string {
	m := map[string]string{}
	for _, r := range res.Tunnels {
		m[r.TunnelDestination] = r.OriginalSource
	}
	return m
}

// Only the first chunk of a Leg 1 opaque TCP connection is indexed: keepalives that
// a long-lived connection sends after its Leg 2 paired must not be handed to a new
// connection from another pod.
func TestSidecarLeg1L4KeepaliveDoesNotSteal(t *testing.T) {
	dec := New(DefaultConfig())
	base := uint64(1_000_000_000)
	ping := []byte("ping 0\n")
	leg2A := makeTuple("100.64.6.6", 47676, "100.64.1.68", 8078, 200)
	leg2B := makeTuple("100.64.6.6", 47680, "100.64.1.69", 8078, 200)

	dec.HandleEvent(leg1Event(leg1X, 10, base, ping))
	dec.HandleEvent(wpEvent(leg2A, mesh.DirectionTX, 10, base+300*us, ping))
	for i := uint64(1); i <= 10; i++ {
		dec.HandleEvent(leg1Event(leg1X, 10, base+i*10*ms, ping))
	}
	dec.HandleEvent(leg1Event(leg1Y, 10, base+105*ms, ping))
	dec.HandleEvent(wpEvent(leg2B, mesh.DirectionTX, 10, base+105*ms+300*us, ping))

	src := tunnelSourceByDest(dec.Drain(base + 200*ms))
	assert.Equal(t, "100.64.6.6:51774", src["100.64.1.68:8078"])
	assert.Equal(t, "100.64.6.7:51788", src["100.64.1.69:8078"])
}

// A later read on a Leg 1 HTTP/1.1 connection retires the requests from the earlier
// read: Envoy reads the next request only after answering the previous one.
func TestSidecarLeg1HTTP1NextReadRetiresPrevious(t *testing.T) {
	dec := New(DefaultConfig())
	base := uint64(1_000_000_000)
	req := []byte("GET /svc HTTP/1.1\r\nHost: sb1-server:8080\r\n\r\n")
	leg2 := makeTuple("100.64.6.6", 48966, "100.64.1.68", 8080, 200)

	// X's first request gets a local reply (no Leg 2 write); X sends its next request.
	dec.HandleEvent(leg1Event(leg1X, 10, base, req))
	dec.HandleEvent(leg1Event(leg1X, 10, base+5*ms, append(append([]byte(nil), req...), req...)))
	// Y sends one request; then three Leg 2 writes follow, for X, X and Y.
	dec.HandleEvent(leg1Event(leg1Y, 10, base+6*ms, req))
	dec.HandleEvent(wpEvent(leg2, mesh.DirectionTX, 10, base+7*ms, append(append([]byte(nil), req...), req...)))
	dec.HandleEvent(wpEvent(leg2, mesh.DirectionTX, 10, base+8*ms, req))

	res := dec.Drain(base + 20*ms)
	var got []string
	for _, r := range res.L7Records {
		got = append(got, r.OriginalSource)
	}
	assert.Equal(t, []string{"100.64.6.6:51774", "100.64.6.6:51774", "100.64.6.7:51788"}, got)
}

func TestDecoderStatsExposeAmbiguousPicks(t *testing.T) {
	dec := New(DefaultConfig())
	base := uint64(1_000_000_000)
	req := []byte("GET /echo HTTP/1.1\r\nHost: sb2-server:8080\r\n\r\n")

	dec.HandleEvent(wpEvent(wpInTuple, mesh.DirectionRX, 10, base,
		hboneFrames(t, true, 3, "172.20.24.198:8080", fwdDenied, req)))
	dec.HandleEvent(wpEvent(wpInTuple, mesh.DirectionRX, 10, base+1*ms,
		hboneFrames(t, false, 5, "172.20.24.198:8080", fwdAllow, req)))
	dec.HandleEvent(wpEvent(wpOutTuple, mesh.DirectionTX, 10, base+2*ms,
		hboneFrames(t, true, 7, "100.64.131.20:8080", "", req)))

	st := dec.Stats()
	assert.Equal(t, uint64(1), st.WaypointL7Pairs)
	assert.Equal(t, uint64(1), st.WaypointAmbiguousPicks)
}

func envoyCloseEvent(tuple mesh.RawConnTuple, ts uint64) mesh.Event {
	return mesh.Event{Header: mesh.EventHeader{
		TsNs:      ts,
		Tuple:     tuple,
		Pid:       corrTestPid,
		EventType: mesh.EventTypeClose,
		ProxyType: mesh.ProxyTypeEnvoy,
		Flags:     mesh.FlagTupleBound,
	}}
}

func rstFrame(t *testing.T, sid uint32) []byte {
	t.Helper()
	return buildH2Frames(t, func(fr *http2.Framer) {
		require.NoError(t, fr.WriteRSTStream(sid, http2.ErrCodeCancel))
	})
}

func endStreamFrame(t *testing.T, sid uint32) []byte {
	t.Helper()
	return buildH2Frames(t, func(fr *http2.Framer) {
		require.NoError(t, fr.WriteData(sid, true, nil))
	})
}

// Closing an inbound tunnel or its connection retires its L7 entries even when no
// response was parsed, so they cannot take the next request's outbound.
func TestWaypointL7InboundCloseRetires(t *testing.T) {
	req := []byte("GET /echo HTTP/1.1\r\nHost: sb2-server:8080\r\n\r\n")
	outReq := []byte("GET /echo HTTP/1.1\r\nHost: sb2-server:8080\r\nX-Request-Id: rid-1\r\n\r\n")
	otherConn := makeTuple("100.64.132.21", 15008, "100.64.69.243", 45900, 500)

	cases := []struct {
		name   string
		close  func(t *testing.T, dec *Decoder, ts uint64)
		nextIn mesh.RawConnTuple
	}{
		{"Envoy END_STREAM downstream", func(t *testing.T, dec *Decoder, ts uint64) {
			dec.HandleEvent(wpEvent(wpInTuple, mesh.DirectionTX, 10, ts, endStreamFrame(t, 3)))
		}, wpInTuple},
		{"RST_STREAM", func(t *testing.T, dec *Decoder, ts uint64) {
			dec.HandleEvent(wpEvent(wpInTuple, mesh.DirectionTX, 10, ts, rstFrame(t, 3)))
		}, wpInTuple},
		{"connection close", func(_ *testing.T, dec *Decoder, ts uint64) {
			dec.HandleEvent(envoyCloseEvent(wpInTuple, ts))
		}, otherConn},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dec := New(DefaultConfig())
			base := uint64(1_000_000_000)
			dec.HandleEvent(wpEvent(wpInTuple, mesh.DirectionRX, 10, base,
				hboneFrames(t, true, 3, "172.20.24.198:8080", fwdDenied, req)))
			tc.close(t, dec, base+1*ms)

			dec.HandleEvent(wpEvent(tc.nextIn, mesh.DirectionRX, 10, base+10*ms,
				hboneFrames(t, tc.nextIn != wpInTuple, 5, "172.20.24.198:8080", fwdAllow, req)))
			dec.HandleEvent(wpEvent(wpOutTuple, mesh.DirectionTX, 10, base+10*ms+400*us,
				hboneFrames(t, true, 7, "100.64.131.20:8080", "", outReq)))

			assert.Equal(t, "100.64.69.20:40000", pairedOutboundSource(t, dec.Drain(base+20*ms), 7))
		})
	}
}

func wpL4Sources(res DrainResult) map[uint32]string {
	m := map[uint32]string{}
	for _, r := range res.Tunnels {
		if r.Dir == mesh.DirectionTX {
			m[r.StreamID] = r.OriginalSource
		}
	}
	return m
}

// A one-shot client sends its payload and END_STREAM in one frame; the client's
// half-close must not retire the entry before Envoy forwards the payload.
func TestWaypointL4ClientHalfCloseKeepsInbound(t *testing.T) {
	dec := New(DefaultConfig())
	base := uint64(1_000_000_000)
	ping := []byte("ping 0\n")

	var hb bytes.Buffer
	block := encodeHPACK(t, hpack.NewEncoder(&hb), &hb,
		[2]string{":method", "CONNECT"}, [2]string{":authority", "172.20.24.198:8078"}, [2]string{"forwarded", fwdAllow})
	in := append(append([]byte(nil), h2Preface...), buildH2Frames(t, func(fr *http2.Framer) {
		require.NoError(t, fr.WriteHeaders(http2.HeadersFrameParam{StreamID: 3, BlockFragment: block, EndHeaders: true}))
		require.NoError(t, fr.WriteData(3, true, ping))
	})...)
	dec.HandleEvent(wpEvent(wpInTuple, mesh.DirectionRX, 10, base, in))
	dec.HandleEvent(wpEvent(wpOutTuple, mesh.DirectionTX, 10, base+2*ms,
		hboneFrames(t, true, 7, "100.64.131.20:8078", "", ping)))

	assert.Equal(t, "100.64.69.20:40000", wpL4Sources(dec.Drain(base + 20*ms))[7])
}

// Closing the inbound connection retires its L4 entries.
func TestWaypointL4ConnectionCloseRetires(t *testing.T) {
	dec := New(DefaultConfig())
	base := uint64(1_000_000_000)
	ping := []byte("ping 0\n")
	otherConn := makeTuple("100.64.132.21", 15008, "100.64.69.243", 45900, 500)

	dec.HandleEvent(wpEvent(wpInTuple, mesh.DirectionRX, 10, base,
		hboneFrames(t, true, 3, "172.20.24.198:8078", fwdDenied, ping)))
	dec.HandleEvent(envoyCloseEvent(wpInTuple, base+1*ms))
	dec.HandleEvent(wpEvent(otherConn, mesh.DirectionRX, 10, base+10*ms,
		hboneFrames(t, true, 5, "172.20.24.198:8078", fwdAllow, ping)))
	dec.HandleEvent(wpEvent(wpOutTuple, mesh.DirectionTX, 10, base+10*ms+400*us,
		hboneFrames(t, true, 7, "100.64.131.20:8078", "", ping)))

	assert.Equal(t, "100.64.69.20:40000", wpL4Sources(dec.Drain(base + 20*ms))[7])
}

func leg1Response(tuple mesh.RawConnTuple, tid uint32, ts uint64, payload []byte, truncated bool) mesh.Event {
	ev := wpEvent(tuple, mesh.DirectionTX, tid, ts, payload)
	ev.Header.Flags |= mesh.FlagPlaintextResponse
	if truncated {
		ev.Header.Flags |= mesh.FlagTruncated
	}
	return ev
}

func l7Sources(res DrainResult) []string {
	var got []string
	for _, r := range res.L7Records {
		got = append(got, r.OriginalSource)
	}
	return got
}

const (
	leg1SrcX = "100.64.6.6:51774"
	leg1SrcY = "100.64.6.7:51788"
)

var leg2HTTP = makeTuple("100.64.6.6", 48966, "100.64.1.68", 8080, 200)

// A local reply on a fresh Leg 1 HTTP/1.1 connection retires its request, so the
// next client's Leg 2 write pairs with its own Leg 1.
func TestSidecarLeg1HTTP1LocalReplyRetires(t *testing.T) {
	dec := New(DefaultConfig())
	base := uint64(1_000_000_000)
	req := []byte("GET /svc HTTP/1.1\r\nHost: sb1-server:8080\r\n\r\n")

	dec.HandleEvent(leg1Event(leg1X, 10, base, req))
	dec.HandleEvent(leg1Response(leg1X, 10, base+1*ms, []byte("HTTP/1.1 503 Service Unavailable\r\ncontent-length: 19\r\n\r\nno healthy upstream"), false))
	dec.HandleEvent(leg1Event(leg1Y, 10, base+10*ms, req))
	dec.HandleEvent(wpEvent(leg2HTTP, mesh.DirectionTX, 10, base+10*ms+400*us, req))

	assert.Equal(t, []string{leg1SrcY}, l7Sources(dec.Drain(base+20*ms)))
	st := dec.Stats()
	assert.Equal(t, uint64(1), st.Leg1ResponsesSeen)
	assert.Equal(t, uint64(1), st.Leg1RequestsRetired)
}

// 100 Continue does not answer the request; with the 1 s bound a dispatch 150 ms
// later still pairs.
func TestSidecarLeg1HTTP1ContinueKeepsRequest(t *testing.T) {
	dec := New(DefaultConfig())
	base := uint64(1_000_000_000)
	req := []byte("POST /upload HTTP/1.1\r\nHost: sb1-server:8080\r\nExpect: 100-continue\r\nContent-Length: 4\r\n\r\n")

	dec.HandleEvent(leg1Event(leg1X, 10, base, req))
	dec.HandleEvent(leg1Response(leg1X, 10, base+1*ms, []byte("HTTP/1.1 100 Continue\r\n\r\n"), false))
	dec.HandleEvent(wpEvent(leg2HTTP, mesh.DirectionTX, 10, base+150*ms, req))

	assert.Equal(t, []string{leg1SrcX}, l7Sources(dec.Drain(base+200*ms)))
	assert.Zero(t, dec.Stats().Leg1RequestsRetired)
}

// Leg 1 HTTP requests are retired on response, so they use the 1 s bound: a
// dispatch delayed by 150 ms (cold pool, ext_authz) still pairs.
func TestSidecarLeg1DelayedDispatchPairs(t *testing.T) {
	dec := New(DefaultConfig())
	base := uint64(1_000_000_000)
	req := []byte("GET /svc HTTP/1.1\r\nHost: sb1-server:8080\r\n\r\n")

	dec.HandleEvent(leg1Event(leg1X, 10, base, req))
	dec.HandleEvent(wpEvent(leg2HTTP, mesh.DirectionTX, 10, base+150*ms, req))

	assert.Equal(t, []string{leg1SrcX}, l7Sources(dec.Drain(base+200*ms)))
}

func leg2H2Request(t *testing.T, sid uint32, fields ...[2]string) []byte {
	t.Helper()
	return innerH2HeadersSID(t, true, sid, false, fields...)
}

// innerH2HeadersSID builds HTTP/2 HEADERS for stream sid, with the client preface
// when preface is set.
func innerH2HeadersSID(t *testing.T, preface bool, sid uint32, endStream bool, fields ...[2]string) []byte {
	t.Helper()
	var hb bytes.Buffer
	block := encodeHPACK(t, hpack.NewEncoder(&hb), &hb, fields...)
	var out []byte
	if preface {
		out = append(out, h2Preface...)
	}
	return append(out, buildH2Frames(t, func(fr *http2.Framer) {
		require.NoError(t, fr.WriteHeaders(http2.HeadersFrameParam{StreamID: sid, BlockFragment: block, EndHeaders: true, EndStream: endStream}))
	})...)
}

// A local reply on a Leg 1 HTTP/2 stream (final HEADERS or RST_STREAM) retires it.
func TestSidecarLeg1HTTP2LocalReplyRetires(t *testing.T) {
	reqFields := [][2]string{{":method", "POST"}, {":authority", "sb1-server:8079"}, {":path", "/svc.Echo/Echo"}}
	cases := map[string]func(t *testing.T) []byte{
		"final HEADERS": func(t *testing.T) []byte {
			return innerH2HeadersSID(t, false, 1, true, [2]string{":status", "503"})
		},
		"RST_STREAM": func(t *testing.T) []byte { return rstFrame(t, 1) },
	}
	for name, reply := range cases {
		t.Run(name, func(t *testing.T) {
			dec := New(DefaultConfig())
			base := uint64(1_000_000_000)
			leg2 := makeTuple("100.64.6.6", 48970, "100.64.1.68", 8079, 200)

			dec.HandleEvent(leg1Event(leg1X, 10, base, innerH2HeadersSID(t, true, 1, false, reqFields...)))
			dec.HandleEvent(leg1Response(leg1X, 10, base+1*ms, reply(t), false))
			dec.HandleEvent(leg1Event(leg1Y, 10, base+10*ms, innerH2HeadersSID(t, true, 1, false, reqFields...)))
			dec.HandleEvent(wpEvent(leg2, mesh.DirectionTX, 10, base+10*ms+400*us, leg2H2Request(t, 1, reqFields...)))

			assert.Equal(t, []string{leg1SrcY}, l7Sources(dec.Drain(base+20*ms)))
			assert.Equal(t, uint64(1), dec.Stats().Leg1RequestsRetired)
		})
	}
}

// A truncated response write drops its partial trailing frame, so the next write
// still parses.
func TestSidecarLeg1HTTP2TruncatedResponseResyncs(t *testing.T) {
	dec := New(DefaultConfig())
	base := uint64(1_000_000_000)
	reqFields := [][2]string{{":method", "GET"}, {":authority", "sb1-server:8079"}, {":path", "/a"}}

	var hb bytes.Buffer
	enc := hpack.NewEncoder(&hb)
	dec.HandleEvent(leg1Event(leg1X, 10, base, append(append([]byte(nil), h2Preface...), buildH2Frames(t, func(fr *http2.Framer) {
		require.NoError(t, fr.WriteHeaders(http2.HeadersFrameParam{StreamID: 1, BlockFragment: encodeHPACK(t, enc, &hb, reqFields...), EndHeaders: true}))
		require.NoError(t, fr.WriteHeaders(http2.HeadersFrameParam{StreamID: 3, BlockFragment: encodeHPACK(t, enc, &hb, reqFields...), EndHeaders: true}))
	})...)))

	var rb bytes.Buffer
	renc := hpack.NewEncoder(&rb)
	first := buildH2Frames(t, func(fr *http2.Framer) {
		require.NoError(t, fr.WriteHeaders(http2.HeadersFrameParam{StreamID: 1, BlockFragment: encodeHPACK(t, renc, &rb, [2]string{":status", "200"}), EndHeaders: true}))
		require.NoError(t, fr.WriteData(1, false, bytes.Repeat([]byte("x"), 4000)))
	})
	dec.HandleEvent(leg1Response(leg1X, 10, base+1*ms, first[:200], true))
	dec.HandleEvent(leg1Response(leg1X, 10, base+2*ms, buildH2Frames(t, func(fr *http2.Framer) {
		require.NoError(t, fr.WriteHeaders(http2.HeadersFrameParam{StreamID: 3, BlockFragment: encodeHPACK(t, renc, &rb, [2]string{":status", "503"}), EndHeaders: true, EndStream: true}))
	}), false))

	st := dec.Stats()
	assert.Equal(t, uint64(2), st.Leg1ResponsesSeen)
	assert.Equal(t, uint64(2), st.Leg1RequestsRetired)
}
