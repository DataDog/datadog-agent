// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && bpf

package tracer

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/network"
	"github.com/DataDog/datadog-agent/pkg/network/protocols"
	"github.com/DataDog/datadog-agent/pkg/network/protocols/tls"
	"github.com/DataDog/datadog-agent/pkg/process/util"
)

func evictionTestConn(sport uint16, established uint16, tags tls.Tags) network.ConnectionStats {
	return network.ConnectionStats{
		ConnectionTuple: network.ConnectionTuple{
			Source: util.AddressFromString("10.0.0.1"),
			SPort:  sport,
			Dest:   util.AddressFromString("10.0.0.2"),
			DPort:  443,
			Pid:    42,
			NetNS:  7,
			Family: network.AFINET,
			Type:   network.TCP,
		},
		Monotonic:     network.StatCounters{SentBytes: 100, TCPEstablished: established},
		ProtocolStack: protocols.Stack{Encryption: protocols.TLS},
		TLSTags:       tags,
	}
}

type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time { return c.t }

func newTestEvictedHandshakes(t *testing.T, size int) (*evictedHandshakes, *fakeClock) {
	e, err := newEvictedHandshakes(size)
	require.NoError(t, err)
	clock := &fakeClock{t: time.Unix(1_000_000, 0)}
	e.now = clock.now
	return e, clock
}

// resumes reports whether the stats recreated for conn's socket after its eviction are flagged
func resumes(e *evictedHandshakes, conn network.ConnectionStats) bool {
	resumed := conn
	resumed.Monotonic = network.StatCounters{SentBytes: 10}
	resumed.TLSTags = tls.Tags{}
	e.mark(&resumed)
	return resumed.HandshakeObserved
}

func TestEvictedHandshakes(t *testing.T) {
	tls12 := tls.Tags{ChosenVersion: 0x0303, CipherSuite: 0xC02F, OfferedVersions: tls.OfferedTLSVersion12}

	t.Run("evict then resume", func(t *testing.T) {
		e, _ := newTestEvictedHandshakes(t, 16)

		observed := evictionTestConn(50000, 1, tls12)
		observed.Direction = network.OUTGOING
		e.evicted(&observed)

		// the recreated stats have neither TCPEstablished nor handshake tags, and another task may use the socket
		resumed := evictionTestConn(50000, 0, tls.Tags{})
		resumed.Pid = 43
		require.True(t, resumed.IsPreexistingTLS(0))
		e.mark(&resumed)
		assert.True(t, resumed.HandshakeObserved)
		assert.False(t, resumed.IsPreexistingTLS(0))

		// it stays flagged after another eviction
		again := evictionTestConn(50000, 0, tls.Tags{})
		e.evicted(&again)
		e.mark(&again)
		assert.True(t, again.HandshakeObserved)

		// its final stats are flagged, then the tuple is forgotten
		final := evictionTestConn(50000, 0, tls.Tags{})
		final.IsClosed = true
		e.closed(&final)
		assert.True(t, final.HandshakeObserved)
		assert.Zero(t, e.tuples.Len())
		assert.False(t, resumes(e, observed))
	})

	t.Run("handshake tags without established", func(t *testing.T) {
		e, _ := newTestEvictedHandshakes(t, 16)
		midHandshake := evictionTestConn(50000, 0, tls12)
		e.evicted(&midHandshake)
		assert.True(t, resumes(e, midHandshake))
	})

	t.Run("USM TLS library tag", func(t *testing.T) {
		e, _ := newTestEvictedHandshakes(t, 16)
		usm := evictionTestConn(50000, 1, tls.Tags{})
		usm.ProtocolStack = protocols.Stack{}
		usm.StaticTags = tls.ConnTagGo
		e.evicted(&usm)
		assert.True(t, resumes(e, usm))
	})

	t.Run("not recorded", func(t *testing.T) {
		plain := evictionTestConn(50000, 1, tls.Tags{})
		plain.ProtocolStack = protocols.Stack{Application: protocols.HTTP}
		udp := evictionTestConn(50000, 1, tls12)
		udp.Type = network.UDP
		closed := evictionTestConn(50000, 1, tls12)
		closed.IsClosed = true

		for desc, conn := range map[string]network.ConnectionStats{
			"pre-existing":                       evictionTestConn(50000, 0, tls.Tags{}),
			"pre-existing with a record version": evictionTestConn(50000, 0, tls.Tags{ChosenVersion: 0x0301}),
			"plain TCP":                          plain,
			"UDP":                                udp,
			"closed":                             closed,
		} {
			t.Run(desc, func(t *testing.T) {
				e, _ := newTestEvictedHandshakes(t, 16)
				e.evicted(&conn)
				assert.Zero(t, e.tuples.Len())
			})
		}
	})

	t.Run("other tuple", func(t *testing.T) {
		e, _ := newTestEvictedHandshakes(t, 16)
		observed := evictionTestConn(50000, 1, tls12)
		e.evicted(&observed)
		assert.False(t, resumes(e, evictionTestConn(50001, 0, tls.Tags{})))
	})

	t.Run("expiry", func(t *testing.T) {
		e, clock := newTestEvictedHandshakes(t, 16)
		observed := evictionTestConn(50000, 1, tls12)
		e.evicted(&observed)

		// being seen again restarts the countdown
		clock.t = clock.t.Add(evictedHandshakeTTL - time.Minute)
		assert.True(t, resumes(e, observed))
		clock.t = clock.t.Add(evictedHandshakeTTL - time.Minute)
		assert.True(t, resumes(e, observed))

		clock.t = clock.t.Add(evictedHandshakeTTL + time.Minute)
		assert.False(t, resumes(e, observed))
	})

	t.Run("prune", func(t *testing.T) {
		e, clock := newTestEvictedHandshakes(t, 16)
		old := evictionTestConn(50000, 1, tls12)
		e.evicted(&old)
		clock.t = clock.t.Add(evictedHandshakeTTL / 2)
		recent := evictionTestConn(50001, 1, tls12)
		e.evicted(&recent)

		clock.t = clock.t.Add(evictedHandshakeTTL/2 + time.Minute)
		e.prune()
		require.Equal(t, 1, e.tuples.Len())
		assert.True(t, resumes(e, recent))
	})

	t.Run("full", func(t *testing.T) {
		e, _ := newTestEvictedHandshakes(t, 2)
		conns := []network.ConnectionStats{
			evictionTestConn(50000, 1, tls12),
			evictionTestConn(50001, 1, tls12),
			evictionTestConn(50002, 1, tls12),
		}
		for i := range conns {
			e.evicted(&conns[i])
		}
		assert.False(t, resumes(e, conns[0]), "least recently seen entry kept")
		assert.True(t, resumes(e, conns[1]))
		assert.True(t, resumes(e, conns[2]))
	})
}

func TestMarkSharedSockets(t *testing.T) {
	tls12 := tls.Tags{ChosenVersion: 0x0303, CipherSuite: 0xC02F, OfferedVersions: tls.OfferedTLSVersion12}

	// the stats of two processes using one socket: only the first recorded the handshake
	first := evictionTestConn(50000, 1, tls12)
	second := evictionTestConn(50000, 0, tls.Tags{})
	second.Pid = 43
	// a pre-existing connection on another port, and one whose sharer's handshake tags show it
	pre := evictionTestConn(50001, 0, tls.Tags{})
	tagged := evictionTestConn(50002, 0, tls12)
	taggedSharer := evictionTestConn(50002, 0, tls.Tags{})
	taggedSharer.Pid = 43

	conns := []network.ConnectionStats{second, first, pre, taggedSharer, tagged}
	require.True(t, conns[0].IsPreexistingTLS(0))
	markSharedSockets(conns)

	assert.True(t, conns[0].HandshakeObserved, "second process")
	assert.False(t, conns[0].IsPreexistingTLS(0))
	assert.False(t, conns[2].HandshakeObserved, "pre-existing")
	assert.True(t, conns[2].IsPreexistingTLS(0))
	assert.True(t, conns[3].HandshakeObserved, "sharer of a tagged connection")
}
