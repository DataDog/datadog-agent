// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package decoder

import (
	"time"

	"github.com/DataDog/datadog-agent/pkg/network/tracer/mesh"
)

const (
	waypointCorrMaxEntries = 4096
	waypointCorrTTLNs      = uint64(2 * time.Second)
	// waypointCorrFallbackMaxAgeNs bounds how much older than the outbound an inbound
	// entry may be to qualify for fallback (tuple or fingerprint) pairing, for entries
	// the decoder retires once Envoy writes the response downstream (waypoint inner
	// HBONE requests, sidecar Leg 1 HTTP requests) or the inbound stream closes. Retirement keeps unpaired inbounds
	// (local replies, lost outbounds) out of the FIFO, so the bound only has to cover
	// slow dispatch: ext_authz, cold upstream pools and CPU throttling can push
	// inbound-to-outbound latency past 50 ms.
	waypointCorrFallbackMaxAgeNs = uint64(time.Second)
	// leg1L4FallbackMaxAgeNs is the bound for sidecar Leg 1 opaque TCP entries. A
	// denied or failed Leg 1 TCP connection gets no response and the decoder does not
	// see plaintext closes, so such an entry is never retired. A short bound limits
	// how long it can take later same-fingerprint Leg 2 writes.
	leg1L4FallbackMaxAgeNs = uint64(50 * time.Millisecond)
	l4FPMaxPrefixBytes     = 32
	l4FPMinBytes           = 4
)

// fifoCandidate is one live inbound entry offered to pickFIFO.
type fifoCandidate struct {
	tid      uint32
	tsNs     uint64
	maxAgeNs uint64
	source   string
}

// pickFIFO returns the index of the inbound entry an outbound event at outTsNs on
// worker outTID should pair with, or -1 if none qualifies. Callers pass only live
// (unconsumed, unretired, unexpired) entries, in arrival order. ambiguous reports
// whether the qualifying entries carried more than one distinct source.
//
// An entry qualifies when it is on the outbound's worker TID and was read no later
// than the outbound and at most its maxAgeNs earlier. Envoy runs a downstream
// connection, the internal listener and the upstream pools for a request on one
// worker, so an entry from another worker cannot be the cause. Among qualifying
// entries the oldest wins (FIFO), ties keep arrival order. Picking the closest
// timestamp instead swaps sources when one worker reads inA, inB and writes outA,
// outB. FIFO still swaps when the worker writes outB before outA.
func pickFIFO(n int, outTID uint32, outTsNs uint64, at func(i int) fifoCandidate) (best int, ambiguous bool) {
	best = -1
	var bestTs uint64
	var firstSrc string
	for i := 0; i < n; i++ {
		c := at(i)
		if c.tid != outTID || c.tsNs > outTsNs || outTsNs-c.tsNs > c.maxAgeNs {
			continue
		}
		if best < 0 {
			firstSrc = c.source
		} else if c.source != firstSrc {
			ambiguous = true
		}
		if best < 0 || c.tsNs < bestTs {
			best = i
			bestTs = c.tsNs
		}
	}
	return best, ambiguous
}

// --- L4 fingerprint pairing ---

type l4FPKey struct {
	pid     uint32
	dstPort uint16
	length  uint32
	hash    uint64
}

type l4InEntry struct {
	tid                uint32
	tsNs               uint64
	maxAgeNs           uint64
	inKey              tunnelKey
	originalSource     string
	destinationService string
	sourceWorkload     string
	sourceNamespace    string
	sourceCluster      string
}

type l4List struct {
	gen   uint64
	items []l4InEntry
}

type l4OrderEntry struct {
	key l4FPKey
	gen uint64
}

// waypointL4Correlator pairs inbound and outbound L4 (opaque_tcp) streams inside
// Envoy, for waypoint HBONE tunnels and for sidecar Leg 1 to Leg 2, by fingerprinting
// the first bytes of forwarded payload chunks. Identical payloads collide on one
// fingerprint; those are paired by pickFIFO. Once an inbound stream pairs, or its
// tunnel closes, all of its entries are dropped.
type waypointL4Correlator struct {
	entries map[l4FPKey]*l4List
	// byIn lists the fingerprints that may hold entries for an inbound stream.
	byIn  map[tunnelKey][]l4FPKey
	order []l4OrderEntry
	gen   uint64
	count int

	ambiguousPicks uint64
}

func newWaypointL4Correlator() *waypointL4Correlator {
	return &waypointL4Correlator{
		entries: make(map[l4FPKey]*l4List),
		byIn:    make(map[tunnelKey][]l4FPKey),
	}
}

func makeL4FPKey(pid uint32, dstPort uint16, data []byte) (l4FPKey, bool) {
	if len(data) < l4FPMinBytes {
		return l4FPKey{}, false
	}
	prefix := data
	if len(prefix) > l4FPMaxPrefixBytes {
		prefix = prefix[:l4FPMaxPrefixBytes]
	}
	return l4FPKey{
		pid:     pid,
		dstPort: dstPort,
		length:  uint32(len(data)),
		hash:    fnv64a(prefix),
	}, true
}

// recordInbound indexes one inbound chunk. It reports whether the chunk was long
// enough to fingerprint.
func (c *waypointL4Correlator) recordInbound(pid, tid uint32, dstPort uint16, tsNs, maxAgeNs uint64, inKey tunnelKey, rec *TunnelRecord, data []byte) bool {
	fk, ok := makeL4FPKey(pid, dstPort, data)
	if !ok {
		return false
	}
	for c.count >= waypointCorrMaxEntries && len(c.order) > 0 {
		oldest := c.order[0]
		c.order = c.order[1:]
		if l, exists := c.entries[oldest.key]; exists && l.gen == oldest.gen {
			c.count -= len(l.items)
			delete(c.entries, oldest.key)
		}
	}

	l, exists := c.entries[fk]
	if !exists {
		c.gen++
		l = &l4List{gen: c.gen}
		c.entries[fk] = l
		c.order = append(c.order, l4OrderEntry{key: fk, gen: l.gen})
		c.compactOrder()
	}
	l.items = append(l.items, l4InEntry{
		tid:                tid,
		tsNs:               tsNs,
		maxAgeNs:           maxAgeNs,
		inKey:              inKey,
		originalSource:     rec.OriginalSource,
		destinationService: rec.DestinationService,
		sourceWorkload:     rec.SourceWorkload,
		sourceNamespace:    rec.SourceNamespace,
		sourceCluster:      rec.SourceCluster,
	})
	c.count++

	fks := c.byIn[inKey]
	for _, k := range fks {
		if k == fk {
			return true
		}
	}
	if len(c.byIn) >= 2*waypointCorrMaxEntries {
		c.rebuildByIn()
	}
	c.byIn[inKey] = append(fks, fk)
	return true
}

// compactOrder drops order entries whose fingerprint list was deleted or recreated,
// so the slice stays proportional to the live lists.
func (c *waypointL4Correlator) compactOrder() {
	if len(c.order) <= 2*len(c.entries)+orderCompactBase {
		return
	}
	kept := c.order[:0]
	for _, o := range c.order {
		if l, ok := c.entries[o.key]; ok && l.gen == o.gen {
			kept = append(kept, o)
		}
	}
	c.order = kept
}

// rebuildByIn drops byIn entries for streams that no longer hold entries.
func (c *waypointL4Correlator) rebuildByIn() {
	c.byIn = make(map[tunnelKey][]l4FPKey, len(c.byIn)/2)
	for fk, l := range c.entries {
		for _, e := range l.items {
			fks := c.byIn[e.inKey]
			if len(fks) == 0 || fks[len(fks)-1] != fk {
				c.byIn[e.inKey] = append(fks, fk)
			}
		}
	}
}

// retireConn drops every entry recorded for inbound streams on a closed connection.
func (c *waypointL4Correlator) retireConn(conn mesh.ConnKey) {
	var keys []tunnelKey
	for k := range c.byIn {
		if k.conn == conn {
			keys = append(keys, k)
		}
	}
	for _, k := range keys {
		c.retire(k)
	}
}

// retire drops every entry recorded for an inbound stream.
func (c *waypointL4Correlator) retire(inKey tunnelKey) {
	fks, ok := c.byIn[inKey]
	if !ok {
		return
	}
	delete(c.byIn, inKey)
	for _, fk := range fks {
		l, exists := c.entries[fk]
		if !exists {
			continue
		}
		kept := l.items[:0]
		for _, e := range l.items {
			if e.inKey == inKey {
				c.count--
				continue
			}
			kept = append(kept, e)
		}
		l.items = kept
		if len(kept) == 0 {
			delete(c.entries, fk)
		}
	}
}

func (c *waypointL4Correlator) matchOutbound(pid, tid uint32, dstPort uint16, tsNs uint64, data []byte) (l4InEntry, bool) {
	fk, ok := makeL4FPKey(pid, dstPort, data)
	if !ok {
		return l4InEntry{}, false
	}
	l := c.entries[fk]
	if l == nil {
		return l4InEntry{}, false
	}

	// Prune expired entries, then pick the candidate. See pickFIFO for the policy.
	kept := l.items[:0]
	for _, e := range l.items {
		if tsNs > e.tsNs && tsNs-e.tsNs > waypointCorrTTLNs {
			c.count--
			continue
		}
		kept = append(kept, e)
	}
	l.items = kept
	if len(kept) == 0 {
		delete(c.entries, fk)
		return l4InEntry{}, false
	}

	bestIdx, ambiguous := pickFIFO(len(kept), tid, tsNs, func(i int) fifoCandidate {
		return fifoCandidate{tid: kept[i].tid, tsNs: kept[i].tsNs, maxAgeNs: kept[i].maxAgeNs, source: kept[i].originalSource}
	})
	if bestIdx < 0 {
		return l4InEntry{}, false
	}
	if ambiguous {
		c.ambiguousPicks++
	}
	matched := kept[bestIdx]
	c.retire(matched.inKey)
	return matched, true
}

// --- L7 cross-waypoint pairing ---

type l7TupleKey struct {
	pid    uint32
	proto  Protocol
	method string
	host   string
	path   string
}

type l7IDKey struct {
	pid uint32
	id  string
}

type l7InEntry struct {
	tid               uint32
	tsNs              uint64
	maxAgeNs          uint64
	originalSource    string
	peerOuterStreamID uint32
	traceparent       string
	xRequestID        string
	tuple             l7TupleKey
	tunnel            tunnelKey
	req               *L7Record
	consumed          bool
	// retired: the inbound side answered or closed, so no outbound can belong to it.
	retired bool
	// exact: consumed by a traceparent or x-request-id match.
	exact bool
	// owner is the outbound record whose fallback pick took the entry.
	owner *L7Record
	// candRefs counts the pending fallback pairs (tracked by the decoder) that list
	// this entry among their candidates.
	candRefs int
}

// maxFallbackCandidates bounds the candidate set kept for one fallback pair. A pick
// among more candidates is not checked on the response path.
const maxFallbackCandidates = 32

// l7Match is the inbound entry an outbound request paired with.
type l7Match struct {
	entry *l7InEntry
	// fallback: paired by the tuple fallback (or a retry of such a pair), not an exact ID.
	fallback bool
	// cands are the inbound entries the fallback could have picked: live qualifying
	// entries plus entries other fallback picks took and that are not yet answered.
	// nil when there were more than maxFallbackCandidates.
	cands []*l7InEntry
}

// outPair is what byOutReqID remembers about a paired outbound request.
type outPair struct {
	l7Match
}

// waypointL7Correlator pairs inbound and outbound L7 requests inside Envoy, for
// waypoint inner HBONE requests and for sidecar Leg 1 to Leg 2, by traceparent, then
// x-request-id, then the (proto, method, host, path) tuple, falling back to the other
// HTTP protocol when the same protocol has no candidate. Plain clients send
// neither ID (Envoy adds x-request-id after the inbound read), so identical
// concurrent requests share one tuple list and are paired by pickFIFO. The decoder
// retires an inbound entry when the inbound side writes its response, so a request
// answered without an outbound (a local reply) leaves the FIFO instead of taking the
// next request's outbound.
type waypointL7Correlator struct {
	byTraceparent map[l7IDKey]*l7InEntry
	byReqID       map[l7IDKey]*l7InEntry
	// byOutReqID maps the x-request-id Envoy put on a paired outbound to its inbound
	// entry, so a retry of that outbound pairs with the same inbound.
	byOutReqID map[l7IDKey]*outPair
	byTuple    map[l7TupleKey][]*l7InEntry
	// taken holds, per tuple, entries consumed by a fallback pick and not yet
	// retired. They stay candidates for later fallback picks, so the response path
	// can tell when two picks swapped.
	taken map[l7TupleKey][]*l7InEntry
	byReq map[*L7Record]*l7InEntry
	// byTunnel indexes entries by the inbound tunnel (connection, outer stream) that
	// carried them, so closing that tunnel retires them.
	byTunnel map[tunnelKey][]*l7InEntry
	order    []*l7InEntry

	ambiguousPicks uint64
}

func newWaypointL7Correlator() *waypointL7Correlator {
	return &waypointL7Correlator{
		byTraceparent: make(map[l7IDKey]*l7InEntry),
		byReqID:       make(map[l7IDKey]*l7InEntry),
		byOutReqID:    make(map[l7IDKey]*outPair),
		byTuple:       make(map[l7TupleKey][]*l7InEntry),
		taken:         make(map[l7TupleKey][]*l7InEntry),
		byReq:         make(map[*L7Record]*l7InEntry),
		byTunnel:      make(map[tunnelKey][]*l7InEntry),
	}
}

func l7TupleOf(pid uint32, rec *L7Record) l7TupleKey {
	return l7TupleKey{pid: pid, proto: rec.Protocol, method: rec.Method, host: rec.Host, path: rec.Path}
}

func expired(nowNs, tsNs uint64) bool {
	return nowNs > tsNs && nowNs-tsNs > waypointCorrTTLNs
}

// recordInbound indexes an inbound request. rec also serves as the handle passed to
// retire when the inbound side writes the response.
func (c *waypointL7Correlator) recordInbound(pid, tid uint32, rec *L7Record, originalSource string, maxAgeNs uint64) {
	if originalSource == "" {
		return
	}
	if len(c.order) >= waypointCorrMaxEntries {
		c.compact(rec.TsNs)
	}

	e := &l7InEntry{
		tid:               tid,
		tsNs:              rec.TsNs,
		maxAgeNs:          maxAgeNs,
		originalSource:    originalSource,
		peerOuterStreamID: rec.OuterStreamID,
		traceparent:       rec.Traceparent,
		xRequestID:        rec.XRequestID,
		tuple:             l7TupleOf(pid, rec),
		tunnel:            tunnelKey{conn: rec.Conn, streamID: rec.OuterStreamID},
		req:               rec,
	}
	c.order = append(c.order, e)
	c.index(pid, e)
}

func (c *waypointL7Correlator) index(pid uint32, e *l7InEntry) {
	if e.traceparent != "" {
		c.byTraceparent[l7IDKey{pid: pid, id: e.traceparent}] = e
	}
	if e.xRequestID != "" {
		c.byReqID[l7IDKey{pid: pid, id: e.xRequestID}] = e
	}
	c.byTuple[e.tuple] = append(c.byTuple[e.tuple], e)
	c.byReq[e.req] = e
	c.byTunnel[e.tunnel] = append(c.byTunnel[e.tunnel], e)
}

// compact drops consumed (but not fallback-taken and unanswered) and expired entries. If more than half the capacity is
// still live, it also evicts the oldest live entries down to half, so memory stays
// bounded and the next compaction is at least half the capacity away.
func (c *waypointL7Correlator) compact(nowNs uint64) {
	kept := make([]*l7InEntry, 0, len(c.order))
	for _, e := range c.order {
		// Entries a fallback pick took stay until answered, so retire still reaches them.
		live := !e.consumed || (e.owner != nil && !e.retired)
		if live && !expired(nowNs, e.tsNs) {
			kept = append(kept, e)
		}
	}
	if half := waypointCorrMaxEntries / 2; len(kept) > half {
		kept = kept[len(kept)-half:]
	}

	c.byTraceparent = make(map[l7IDKey]*l7InEntry)
	c.byReqID = make(map[l7IDKey]*l7InEntry)
	c.byTuple = make(map[l7TupleKey][]*l7InEntry)
	c.byReq = make(map[*L7Record]*l7InEntry, len(kept))
	c.byTunnel = make(map[tunnelKey][]*l7InEntry)
	for _, e := range kept {
		c.index(e.tuple.pid, e)
	}
	if len(c.byOutReqID) >= waypointCorrMaxEntries {
		c.byOutReqID = make(map[l7IDKey]*outPair)
	} else {
		for k, op := range c.byOutReqID {
			if expired(nowNs, op.entry.tsNs) {
				delete(c.byOutReqID, k)
			}
		}
	}
	taken := make(map[l7TupleKey][]*l7InEntry)
	n := 0
	for tk, l := range c.taken {
		for _, e := range l {
			if !e.retired && !expired(nowNs, e.tsNs) && n < waypointCorrMaxEntries/2 {
				taken[tk] = append(taken[tk], e)
				n++
			}
		}
	}
	c.taken = taken
	c.order = kept
}

// retire marks the inbound entry recorded for req as done: the inbound side wrote
// the response, so no further outbound can belong to it. It reports whether req
// still had an entry.
func (c *waypointL7Correlator) retire(req *L7Record) bool {
	e, ok := c.byReq[req]
	if !ok {
		return false
	}
	e.consumed = true
	e.retired = true
	delete(c.byReq, req)
	return true
}

// retireTunnel retires every entry carried by an inbound tunnel that closed: no
// further outbound can be dispatched for its requests.
func (c *waypointL7Correlator) retireTunnel(tk tunnelKey) {
	for _, e := range c.byTunnel[tk] {
		e.consumed = true
		e.retired = true
		delete(c.byReq, e.req)
	}
	delete(c.byTunnel, tk)
}

// retireConn retires every entry carried by inbound tunnels on a closed connection.
func (c *waypointL7Correlator) retireConn(conn mesh.ConnKey) {
	var keys []tunnelKey
	for k := range c.byTunnel {
		if k.conn == conn {
			keys = append(keys, k)
		}
	}
	for _, k := range keys {
		c.retireTunnel(k)
	}
}

// matchOutbound pairs an outbound request with an inbound entry.
func (c *waypointL7Correlator) matchOutbound(pid, tid uint32, rec *L7Record) (l7Match, bool) {
	m, retry := c.matchEntry(pid, tid, rec)
	if m.entry == nil {
		return l7Match{}, false
	}
	if rec.XRequestID != "" && !retry {
		c.byOutReqID[l7IDKey{pid: pid, id: rec.XRequestID}] = &outPair{l7Match: m}
	}
	return m, true
}

// rebindOut records that the outbound request with x-request-id xrid belongs to
// inbound entry e, as settled on the response path, so its retries pair with e.
func (c *waypointL7Correlator) rebindOut(pid uint32, xrid string, e *l7InEntry) {
	if xrid == "" {
		return
	}
	if op := c.byOutReqID[l7IDKey{pid: pid, id: xrid}]; op != nil {
		// Keep it a fallback pair with its candidates, so a retry's own response can
		// still correct it.
		op.entry = e
	}
}

// release returns an entry the fallback pick for owner took by mistake to the tuple
// list, so the outbound it actually belongs to can still pair with it.
func (c *waypointL7Correlator) release(e *l7InEntry, owner *L7Record) {
	if e == nil || !e.consumed || e.retired || e.exact || e.owner == nil || !sameRequest(e.owner, owner) {
		return
	}
	e.consumed = false
	e.owner = nil
	l := c.taken[e.tuple]
	for i, t := range l {
		if t == e {
			c.taken[e.tuple] = append(l[:i:i], l[i+1:]...)
			break
		}
	}
	c.byTuple[e.tuple] = append(c.byTuple[e.tuple], e)
}

// matchEntry finds the inbound entry for an outbound request. retry reports a hit
// through byOutReqID.
func (c *waypointL7Correlator) matchEntry(pid, tid uint32, rec *L7Record) (m l7Match, retry bool) {
	take := func(e *l7InEntry) bool {
		if e == nil || e.consumed {
			return false
		}
		e.consumed = true
		e.exact = true
		return !expired(rec.TsNs, e.tsNs)
	}

	if rec.Traceparent != "" {
		k := l7IDKey{pid: pid, id: rec.Traceparent}
		if e := c.byTraceparent[k]; take(e) {
			delete(c.byTraceparent, k)
			return l7Match{entry: e}, false
		}
	}
	if rec.XRequestID != "" {
		k := l7IDKey{pid: pid, id: rec.XRequestID}
		if e := c.byReqID[k]; take(e) {
			delete(c.byReqID, k)
			return l7Match{entry: e}, false
		}
		// A retry carries the x-request-id of the attempt that already paired, and
		// inherits that pair, including whether it is still a fallback guess.
		if op := c.byOutReqID[k]; op != nil && !expired(rec.TsNs, op.entry.tsNs) {
			return op.l7Match, true
		}
	}

	// Envoy usually keeps the downstream protocol, so the same protocol goes first;
	// it can also serve an HTTP/1.1 downstream over HTTP/2 and the reverse.
	tk := l7TupleOf(pid, rec)
	if m, ok := c.matchTuple(tk, tid, rec); ok {
		return m, false
	}
	for _, p := range []Protocol{ProtocolHTTP1, ProtocolHTTP2} {
		if p == tk.proto {
			continue
		}
		alt := tk
		alt.proto = p
		if m, ok := c.matchTuple(alt, tid, rec); ok {
			return m, false
		}
	}
	return l7Match{}, false
}

// matchTuple picks an entry from one tuple list. See pickFIFO for the policy.
func (c *waypointL7Correlator) matchTuple(tk l7TupleKey, tid uint32, rec *L7Record) (l7Match, bool) {
	list := c.byTuple[tk]
	if len(list) == 0 {
		return l7Match{}, false
	}

	kept := list[:0]
	for _, e := range list {
		if e.consumed || expired(rec.TsNs, e.tsNs) {
			continue
		}
		kept = append(kept, e)
	}
	bestIdx, ambiguous := pickFIFO(len(kept), tid, rec.TsNs, func(i int) fifoCandidate {
		return fifoCandidate{tid: kept[i].tid, tsNs: kept[i].tsNs, maxAgeNs: kept[i].maxAgeNs, source: kept[i].originalSource}
	})

	if bestIdx < 0 {
		c.setTuple(tk, kept)
		return l7Match{}, false
	}
	if ambiguous {
		c.ambiguousPicks++
	}
	matched := kept[bestIdx]
	cands := c.fallbackCandidates(tk, tid, rec.TsNs, kept)
	matched.consumed = true
	matched.owner = rec
	kept = append(kept[:bestIdx], kept[bestIdx+1:]...)
	c.setTuple(tk, kept)
	c.taken[tk] = append(c.taken[tk], matched)
	return l7Match{entry: matched, fallback: true, cands: cands}, true
}

func (c *waypointL7Correlator) setTuple(tk l7TupleKey, kept []*l7InEntry) {
	if len(kept) == 0 {
		delete(c.byTuple, tk)
	} else {
		c.byTuple[tk] = kept
	}
}

// fallbackCandidates returns the entries that qualify, by pickFIFO's rules, for an
// outbound on worker tid at tsNs: the live ones and the ones earlier fallback picks
// took that are not yet answered, from the tuple list the pick came from (live) and
// from the same tuple in the other HTTP protocol, since Envoy can change protocol
// upstream. It prunes answered and expired entries from taken.
func (c *waypointL7Correlator) fallbackCandidates(tk l7TupleKey, tid uint32, tsNs uint64, live []*l7InEntry) []*l7InEntry {
	qualifies := func(e *l7InEntry) bool {
		return e.tid == tid && e.tsNs <= tsNs && tsNs-e.tsNs <= e.maxAgeNs
	}
	var cands []*l7InEntry
	for _, e := range live {
		if qualifies(e) {
			cands = append(cands, e)
		}
	}
	keys := []l7TupleKey{tk}
	for _, p := range []Protocol{ProtocolHTTP1, ProtocolHTTP2} {
		if p == tk.proto {
			continue
		}
		alt := tk
		alt.proto = p
		keys = append(keys, alt)
		for _, e := range c.byTuple[alt] {
			if !e.consumed && !expired(tsNs, e.tsNs) && qualifies(e) {
				cands = append(cands, e)
			}
		}
	}
	for _, k := range keys {
		tl := c.taken[k][:0]
		for _, e := range c.taken[k] {
			if e.retired || expired(tsNs, e.tsNs) {
				continue
			}
			tl = append(tl, e)
			if qualifies(e) {
				cands = append(cands, e)
			}
		}
		clear(c.taken[k][len(tl):])
		if len(tl) == 0 {
			delete(c.taken, k)
		} else {
			c.taken[k] = tl
		}
	}
	if len(cands) > maxFallbackCandidates {
		return nil
	}
	return cands
}
