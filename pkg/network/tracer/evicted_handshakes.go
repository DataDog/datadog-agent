// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && bpf

package tracer

import (
	lru "github.com/hashicorp/golang-lru/v2"

	"github.com/DataDog/datadog-agent/pkg/network"
)

// evictedHandshakes remembers TCP connections whose handshake the tracer saw and whose stats it evicted
// while they were idle. The stats recreated when such a connection resumes have no TCPEstablished and no
// handshake tags, like those of a connection that predates the tracer, so they are flagged instead.
// When the set is full the oldest entries go first, and those connections can look pre-existing again.
type evictedHandshakes struct {
	tuples *lru.Cache[network.ConnectionTuple, struct{}]
}

func newEvictedHandshakes(size int) (*evictedHandshakes, error) {
	tuples, err := lru.New[network.ConnectionTuple, struct{}](size)
	if err != nil {
		return nil, err
	}
	return &evictedHandshakes{tuples: tuples}, nil
}

// handshakeKey drops the direction, which is resolved after the connection is read
func handshakeKey(c *network.ConnectionStats) network.ConnectionTuple {
	key := c.ConnectionTuple
	key.Direction = network.UNKNOWN
	return key
}

// evicted records an expired connection whose stats are about to be removed
func (e *evictedHandshakes) evicted(c *network.ConnectionStats) {
	if e == nil || c.Type != network.TCP || c.IsClosed {
		return
	}
	if c.Monotonic.TCPEstablished != 0 || c.HandshakeSeenBeforeEviction || c.TLSTags.HasHandshakeTags() {
		e.tuples.Add(handshakeKey(c), struct{}{})
	}
}

// mark flags the stats of an active connection that resumed after an eviction
func (e *evictedHandshakes) mark(c *network.ConnectionStats) {
	if e == nil || c.Type != network.TCP || c.Monotonic.TCPEstablished != 0 {
		return
	}
	if _, ok := e.tuples.Get(handshakeKey(c)); ok {
		c.HandshakeSeenBeforeEviction = true
	}
}

// closed flags the final stats of a connection that resumed after an eviction and forgets it
func (e *evictedHandshakes) closed(c *network.ConnectionStats) {
	if e == nil || c.Type != network.TCP {
		return
	}
	key := handshakeKey(c)
	if _, ok := e.tuples.Peek(key); !ok {
		return
	}
	e.tuples.Remove(key)
	if c.Monotonic.TCPEstablished == 0 {
		c.HandshakeSeenBeforeEviction = true
	}
}
