// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && bpf

package tracer

import (
	"time"

	lru "github.com/hashicorp/golang-lru/v2"

	"github.com/DataDog/datadog-agent/pkg/network"
	"github.com/DataDog/datadog-agent/pkg/network/protocols"
	"github.com/DataDog/datadog-agent/pkg/network/protocols/tls"
)

// evictedHandshakeTTL is how long an evicted connection is remembered without being seen again. It bounds how
// long a connection can stay idle and still be recognized when it resumes, and it ages out connections whose
// close was never reported.
const evictedHandshakeTTL = time.Hour

// evictedHandshakes remembers TLS connections whose handshake the tracer saw and whose stats it evicted while
// they were idle. The stats recreated when such a connection resumes have no TCPEstablished and no handshake
// tags, like those of a connection that predates the tracer, so they are flagged instead. An entry expires
// evictedHandshakeTTL after the connection was last seen; when the set is full the least recently seen entries
// go first, and those connections can look pre-existing again.
//
// Expiry is checked on lookup and pruned from the oldest end, rather than with the expirable LRU, whose cleanup
// goroutine cannot be stopped.
type evictedHandshakes struct {
	// expiry time in nanoseconds since the epoch, by tuple
	tuples *lru.Cache[network.ConnectionTuple, int64]
	now    func() time.Time
}

func newEvictedHandshakes(size int) (*evictedHandshakes, error) {
	tuples, err := lru.New[network.ConnectionTuple, int64](size)
	if err != nil {
		return nil, err
	}
	return &evictedHandshakes{tuples: tuples, now: time.Now}, nil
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
	// only TLS connections can carry the tag
	if c.ProtocolStack.Encryption != protocols.TLS && !c.TLSTags.HasHandshakeTags() && !tls.IsTLSTag(c.StaticTags) {
		return
	}
	if handshakeObserved(c) {
		e.touch(key)
	}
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
func markSharedSockets(conns []network.ConnectionStats) {
	var unobserved map[network.ConnectionTuple][]int
	for i := range conns {
		c := &conns[i]
		if c.Type != network.TCP || handshakeObserved(c) {
			continue
		}
		if unobserved == nil {
			unobserved = make(map[network.ConnectionTuple][]int)
		}
		key := handshakeKey(c)
		unobserved[key] = append(unobserved[key], i)
	}
	if len(unobserved) == 0 {
		return
	}
	for i := range conns {
		c := &conns[i]
		if c.Type != network.TCP || !handshakeObserved(c) {
			continue
		}
		for _, j := range unobserved[handshakeKey(c)] {
			conns[j].HandshakeObserved = true
		}
	}
}
