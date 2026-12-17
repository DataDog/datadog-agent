// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && bpf

package tracer

import (
	"time"

	lru "github.com/hashicorp/golang-lru/v2"

	"github.com/DataDog/datadog-agent/pkg/ebpf/maps"
	"github.com/DataDog/datadog-agent/pkg/network"
	"github.com/DataDog/datadog-agent/pkg/network/config"
	netebpf "github.com/DataDog/datadog-agent/pkg/network/ebpf"
	"github.com/DataDog/datadog-agent/pkg/network/ebpf/probes"
	"github.com/DataDog/datadog-agent/pkg/network/protocols"
	"github.com/DataDog/datadog-agent/pkg/network/tracer/connection"
	"github.com/DataDog/datadog-agent/pkg/network/tracer/connection/kprobe"
	"github.com/DataDog/datadog-agent/pkg/network/tracer/connection/util"
)

// evictedHandshakeTTL is how long an evicted connection is remembered without being seen again. It bounds how
// long a connection can stay idle and still be recognized when it resumes, and it ages out connections whose
// close was never reported.
const evictedHandshakeTTL = time.Hour

// evictedHandshakes remembers TLS connections whose handshake the tracer saw and whose stats it evicted while
// they were idle, without a conntrack entry or after the process that last used them exited. The stats recreated when such a connection resumes have no TCPEstablished and no handshake
// tags, like those of a connection that predates the tracer, so they are flagged instead. An entry expires
// evictedHandshakeTTL after the connection was last seen; when the set is full the least recently seen entries
// go first, and those connections can look pre-existing again.
//
// Without protocol classification, a connection can still be TLS through the library tags that the USM encoders
// add when the payload is encoded, so every TCP connection is a candidate.
//
// Expiry is checked on lookup and pruned from the oldest end, rather than with the expirable LRU, whose cleanup
// goroutine cannot be stopped.
type evictedHandshakes struct {
	// expiry time in nanoseconds since the epoch, by tuple
	tuples *lru.Cache[network.ConnectionTuple, int64]
	now    func() time.Time
	// classified is set when protocol classification marks TLS connections
	classified bool
	// tcpStats reads a connection's TCP stats, which connection tracers load only for the connections they
	// return; nil without a tcp_stats map
	tcpStats func(*network.ConnectionStats) (netebpf.TCPStats, bool)
}

// newEvictedHandshakesForConfig returns nil, which the methods accept, when no source can mark a connection as
// TLS: neither protocol classification nor a USM TLS monitor.
func newEvictedHandshakesForConfig(cfg *config.Config) (*evictedHandshakes, error) {
	if cfg.EnableEbpfless {
		return nil, nil
	}
	classified := kprobe.ClassificationSupported(cfg)
	usmTLS := cfg.ServiceMonitoringEnabled &&
		(cfg.EnableNativeTLSMonitoring || cfg.EnableGoTLSSupport || cfg.EnableNodeJSMonitoring || cfg.EnableIstioMonitoring)
	if !classified && !usmTLS {
		return nil, nil
	}
	return newEvictedHandshakes(max(int(cfg.MaxTrackedConnections), 1), classified)
}

func newEvictedHandshakes(size int, classified bool) (*evictedHandshakes, error) {
	tuples, err := lru.New[network.ConnectionTuple, int64](size)
	if err != nil {
		return nil, err
	}
	return &evictedHandshakes{tuples: tuples, now: time.Now, classified: classified}, nil
}

// candidate reports whether c can carry the tls.preexisting tag
func (e *evictedHandshakes) candidate(c *network.ConnectionStats) bool {
	return !e.classified || c.ProtocolStack.Encryption == protocols.TLS || c.TLSTags.HasHandshakeTags()
}

// handshakeKey identifies the socket across evictions. The direction is resolved after the connection is read,
// and the PID is the one of the task that last used the socket, which can differ when the connection resumes.
func handshakeKey(c *network.ConnectionStats) network.ConnectionTuple {
	key := c.ConnectionTuple
	key.Direction = network.UNKNOWN
	key.Pid = 0
	return key
}

func (e *evictedHandshakes) touch(key network.ConnectionTuple) {
	e.tuples.Add(key, e.now().Add(evictedHandshakeTTL).UnixNano())
}

func (e *evictedHandshakes) contains(key network.ConnectionTuple) bool {
	expiry, ok := e.tuples.Get(key)
	if !ok {
		return false
	}
	if e.now().UnixNano() > expiry {
		e.tuples.Remove(key)
		return false
	}
	return true
}

// prune removes expired entries. Entries are refreshed in the order they are seen, so the oldest expire first.
func (e *evictedHandshakes) prune() {
	if e == nil {
		return
	}
	now := e.now().UnixNano()
	for {
		key, expiry, ok := e.tuples.GetOldest()
		if !ok || expiry >= now {
			return
		}
		e.tuples.Remove(key)
	}
}

// evicted records an expired connection whose stats are about to be removed
func (e *evictedHandshakes) evicted(c *network.ConnectionStats) {
	if e == nil || c.Type != network.TCP || c.IsClosed {
		return
	}
	key := handshakeKey(c)
	// a connection that resumed after an earlier eviction has neither TCPEstablished nor handshake tags,
	// and is not flagged yet at this point
	if e.contains(key) {
		e.touch(key)
		return
	}
	if e.candidate(c) && (handshakeObserved(c) || e.established(c)) {
		e.touch(key)
	}
}

// established reads whether an expiring candidate recorded the TCP state transition, for the connections whose
// stats do not already show the handshake
func (e *evictedHandshakes) established(c *network.ConnectionStats) bool {
	if e.tcpStats == nil {
		return false
	}
	stats, ok := e.tcpStats(c)
	return ok && stats.State_transitions>>netebpf.Established&1 != 0
}

// mark flags the stats of an active connection that resumed after an eviction
func (e *evictedHandshakes) mark(c *network.ConnectionStats) {
	if e == nil || c.Type != network.TCP || c.Monotonic.TCPEstablished != 0 {
		return
	}
	key := handshakeKey(c)
	if e.contains(key) {
		e.touch(key)
		c.HandshakeObserved = true
	}
}

// closed flags the final stats of a connection that resumed after an eviction and forgets it
func (e *evictedHandshakes) closed(c *network.ConnectionStats) {
	if e == nil || c.Type != network.TCP {
		return
	}
	key := handshakeKey(c)
	if !e.contains(key) {
		return
	}
	e.tuples.Remove(key)
	if c.Monotonic.TCPEstablished == 0 {
		c.HandshakeObserved = true
	}
}

// handshakeObserved reports whether c shows that the tracer saw its connection's handshake
func handshakeObserved(c *network.ConnectionStats) bool {
	return c.Monotonic.TCPEstablished != 0 || c.HandshakeObserved || c.TLSTags.HasHandshakeTags()
}

// markSharedSockets flags the stats of a TCP connection without TCPEstablished when the stats of another process
// using the same socket show its handshake. Each process has its own stats, and only one of them records the
// state transition.
//
// The map is local to the call, which can run concurrently, and holds the smaller side: the unobserved candidates,
// few when classification marks TLS connections, or the observed stats, fewer when every TCP connection is a
// candidate and long-lived ones predate the tracer.
func (e *evictedHandshakes) markSharedSockets(conns []network.ConnectionStats) {
	if e == nil {
		return
	}
	var unobserved, observed int
	for i := range conns {
		switch sharedSocketSide(e, &conns[i]) {
		case sideUnobserved:
			unobserved++
		case sideObserved:
			observed++
		}
	}
	if unobserved == 0 || observed == 0 {
		return
	}
	if observed <= unobserved {
		seen := make(map[network.ConnectionTuple]struct{}, observed)
		for i := range conns {
			if sharedSocketSide(e, &conns[i]) == sideObserved {
				seen[handshakeKey(&conns[i])] = struct{}{}
			}
		}
		for i := range conns {
			c := &conns[i]
			if sharedSocketSide(e, c) != sideUnobserved {
				continue
			}
			if _, ok := seen[handshakeKey(c)]; ok {
				c.HandshakeObserved = true
			}
		}
		return
	}
	waiting := make(map[network.ConnectionTuple][]int, unobserved)
	for i := range conns {
		if sharedSocketSide(e, &conns[i]) == sideUnobserved {
			key := handshakeKey(&conns[i])
			waiting[key] = append(waiting[key], i)
		}
	}
	for i := range conns {
		if sharedSocketSide(e, &conns[i]) != sideObserved {
			continue
		}
		for _, j := range waiting[handshakeKey(&conns[i])] {
			conns[j].HandshakeObserved = true
		}
	}
}

const (
	sideNone = iota
	sideUnobserved
	sideObserved
)

// sharedSocketSide classifies c for markSharedSockets
func sharedSocketSide(e *evictedHandshakes, c *network.ConnectionStats) int {
	if c.Type != network.TCP {
		return sideNone
	}
	if handshakeObserved(c) {
		return sideObserved
	}
	if e.candidate(c) {
		return sideUnobserved
	}
	return sideNone
}

// newTCPStatsLookup returns a reader of the tcp_stats map, or nil when the connection tracer has none, as the
// eBPF-less tracer
func newTCPStatsLookup(ct connection.Tracer) func(*network.ConnectionStats) (netebpf.TCPStats, bool) {
	m, err := ct.GetMap(probes.TCPStatsMap)
	if err != nil || m == nil {
		return nil
	}
	tcpStats, err := maps.Map[netebpf.ConnTuple, netebpf.TCPStats](m)
	if err != nil {
		return nil
	}
	return func(c *network.ConnectionStats) (netebpf.TCPStats, bool) {
		var key netebpf.ConnTuple
		util.ConnTupleToEBPFTuple(&c.ConnectionTuple, &key)
		var stats netebpf.TCPStats
		return stats, tcpStats.Lookup(&key, &stats) == nil
	}
}
