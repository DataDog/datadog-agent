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
	l4FPMaxPrefixBytes     = 32
	l4FPMinBytes           = 4
)

type l4FPKey struct {
	pid     uint32
	dstPort uint16
	length  uint32
	hash    uint64
}

type l4InEntry struct {
	tid                uint32
	tsNs               uint64
	inKey              tunnelKey
	originalSource     string
	destinationService string
	sourceWorkload     string
	sourceNamespace    string
	sourceCluster      string
}

// waypointL4Correlator pairs inbound and outbound L4 (opaque_tcp) HBONE tunnels inside
// an Envoy waypoint by fingerprinting the first bytes of forwarded inner DATA frames.
type waypointL4Correlator struct {
	entries map[l4FPKey][]l4InEntry
	order   []l4FPKey
	count   int
}

func newWaypointL4Correlator() *waypointL4Correlator {
	return &waypointL4Correlator{
		entries: make(map[l4FPKey][]l4InEntry),
	}
}

func makeL4FPKey(pid uint32, dstPort uint16, data []byte) (l4FPKey, bool) {
	if len(data) < l4FPMinBytes || dstPort == 0 {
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

func (c *waypointL4Correlator) recordInbound(pid, tid uint32, dstPort uint16, tsNs uint64, inKey tunnelKey, rec *TunnelRecord, data []byte) {
	fk, ok := makeL4FPKey(pid, dstPort, data)
	if !ok {
		return
	}
	for c.count >= waypointCorrMaxEntries && len(c.order) > 0 {
		oldest := c.order[0]
		c.order = c.order[1:]
		if list, exists := c.entries[oldest]; exists {
			c.count -= len(list)
			delete(c.entries, oldest)
		}
	}
	if _, exists := c.entries[fk]; !exists {
		c.order = append(c.order, fk)
	}
	c.entries[fk] = append(c.entries[fk], l4InEntry{
		tid:                tid,
		tsNs:               tsNs,
		inKey:              inKey,
		originalSource:     rec.OriginalSource,
		destinationService: rec.DestinationService,
		sourceWorkload:     rec.SourceWorkload,
		sourceNamespace:    rec.SourceNamespace,
		sourceCluster:      rec.SourceCluster,
	})
	c.count++
}

func (c *waypointL4Correlator) matchOutbound(pid, tid uint32, dstPort uint16, tsNs uint64, data []byte) (l4InEntry, bool) {
	fk, ok := makeL4FPKey(pid, dstPort, data)
	if !ok {
		return l4InEntry{}, false
	}
	list := c.entries[fk]
	if len(list) == 0 {
		return l4InEntry{}, false
	}

	bestIdx := -1
	bestSameTID := false
	var bestDelta uint64

	// Prune expired entries while finding the best candidate (preferring same worker TID,
	// then closest preceding timestamp within waypointCorrTTLNs).
	kept := list[:0]
	for _, e := range list {
		if tsNs > e.tsNs && tsNs-e.tsNs > waypointCorrTTLNs {
			c.count--
			continue
		}
		kept = append(kept, e)
		idx := len(kept) - 1
		sameTID := e.tid == tid
		var delta uint64
		if tsNs >= e.tsNs {
			delta = tsNs - e.tsNs
		} else {
			delta = e.tsNs - tsNs
		}
		if bestIdx < 0 || (sameTID && !bestSameTID) || (sameTID == bestSameTID && delta < bestDelta) {
			bestIdx = idx
			bestSameTID = sameTID
			bestDelta = delta
		}
	}

	if bestIdx < 0 {
		if len(kept) == 0 {
			delete(c.entries, fk)
		} else {
			c.entries[fk] = kept
		}
		return l4InEntry{}, false
	}

	matched := kept[bestIdx]
	kept = append(kept[:bestIdx], kept[bestIdx+1:]...)
	c.count--
	if len(kept) == 0 {
		delete(c.entries, fk)
	} else {
		c.entries[fk] = kept
	}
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
	originalSource    string
	peerOuterStreamID uint32
	peerConn          mesh.ConnKey
	consumed          bool
}

// waypointL7Correlator pairs inbound and outbound inner-HBONE L7 requests inside
// an Envoy waypoint using traceparent, x-request-id, or (proto, method, host, path) FIFO.
type waypointL7Correlator struct {
	byTraceparent map[l7IDKey]*l7InEntry
	byReqID       map[l7IDKey]*l7InEntry
	byTuple       map[l7TupleKey][]*l7InEntry
	order         []*l7InEntry
}

func newWaypointL7Correlator() *waypointL7Correlator {
	return &waypointL7Correlator{
		byTraceparent: make(map[l7IDKey]*l7InEntry),
		byReqID:       make(map[l7IDKey]*l7InEntry),
		byTuple:       make(map[l7TupleKey][]*l7InEntry),
	}
}

func (c *waypointL7Correlator) recordInbound(pid, tid uint32, rec *L7Record, originalSource string) {
	if originalSource == "" {
		return
	}
	if len(c.order) >= waypointCorrMaxEntries {
		// Evict oldest half when full so memory stays strictly bounded.
		c.byTraceparent = make(map[l7IDKey]*l7InEntry)
		c.byReqID = make(map[l7IDKey]*l7InEntry)
		c.byTuple = make(map[l7TupleKey][]*l7InEntry)
		c.order = c.order[:0]
	}

	e := &l7InEntry{
		tid:               tid,
		tsNs:              rec.TsNs,
		originalSource:    originalSource,
		peerOuterStreamID: rec.OuterStreamID,
		peerConn:          rec.Conn,
	}
	c.order = append(c.order, e)
	if rec.Traceparent != "" {
		c.byTraceparent[l7IDKey{pid: pid, id: rec.Traceparent}] = e
	}
	if rec.XRequestID != "" {
		c.byReqID[l7IDKey{pid: pid, id: rec.XRequestID}] = e
	}
	tk := l7TupleKey{
		pid:    pid,
		proto:  rec.Protocol,
		method: rec.Method,
		host:   rec.Host,
		path:   rec.Path,
	}
	c.byTuple[tk] = append(c.byTuple[tk], e)
}

func (c *waypointL7Correlator) matchOutbound(pid, tid uint32, rec *L7Record) (originalSource string, peerOuterSID uint32, ok bool) {
	tryEntry := func(e *l7InEntry) bool {
		if e == nil || e.consumed {
			return false
		}
		if rec.TsNs > e.tsNs && rec.TsNs-e.tsNs > waypointCorrTTLNs {
			e.consumed = true
			return false
		}
		e.consumed = true
		originalSource = e.originalSource
		peerOuterSID = e.peerOuterStreamID
		return true
	}

	if rec.Traceparent != "" {
		k := l7IDKey{pid: pid, id: rec.Traceparent}
		if tryEntry(c.byTraceparent[k]) {
			delete(c.byTraceparent, k)
			return originalSource, peerOuterSID, true
		}
	}
	if rec.XRequestID != "" {
		k := l7IDKey{pid: pid, id: rec.XRequestID}
		if tryEntry(c.byReqID[k]) {
			delete(c.byReqID, k)
			return originalSource, peerOuterSID, true
		}
	}

	tk := l7TupleKey{
		pid:    pid,
		proto:  rec.Protocol,
		method: rec.Method,
		host:   rec.Host,
		path:   rec.Path,
	}
	list := c.byTuple[tk]
	if len(list) == 0 {
		return "", 0, false
	}

	bestIdx := -1
	bestSameTID := false
	var bestDelta uint64
	kept := list[:0]
	for _, e := range list {
		if e.consumed || (rec.TsNs > e.tsNs && rec.TsNs-e.tsNs > waypointCorrTTLNs) {
			continue
		}
		kept = append(kept, e)
		idx := len(kept) - 1
		sameTID := e.tid == tid
		var delta uint64
		if rec.TsNs >= e.tsNs {
			delta = rec.TsNs - e.tsNs
		} else {
			delta = e.tsNs - rec.TsNs
		}
		if bestIdx < 0 || (sameTID && !bestSameTID) || (sameTID == bestSameTID && delta < bestDelta) {
			bestIdx = idx
			bestSameTID = sameTID
			bestDelta = delta
		}
	}

	if bestIdx < 0 {
		delete(c.byTuple, tk)
		return "", 0, false
	}
	matched := kept[bestIdx]
	matched.consumed = true
	kept = append(kept[:bestIdx], kept[bestIdx+1:]...)
	if len(kept) == 0 {
		delete(c.byTuple, tk)
	} else {
		c.byTuple[tk] = kept
	}
	return matched.originalSource, matched.peerOuterStreamID, true
}
