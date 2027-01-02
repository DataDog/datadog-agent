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
	"github.com/DataDog/datadog-agent/pkg/network/config"
	netebpf "github.com/DataDog/datadog-agent/pkg/network/ebpf"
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
	e, err := newEvictedHandshakes(size, true)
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

	t.Run("classification off", func(t *testing.T) {
		// USM can still find TLS through a library tag at encoding time, so any TCP connection is recorded
		e, _ := newTestEvictedHandshakes(t, 16)
		e.classified = false
		unclassified := evictionTestConn(50000, 1, tls.Tags{})
		unclassified.ProtocolStack = protocols.Stack{}
		e.evicted(&unclassified)
		assert.True(t, resumes(e, unclassified))

		pre := evictionTestConn(50001, 0, tls.Tags{})
		pre.ProtocolStack = protocols.Stack{}
		e.evicted(&pre)
		assert.False(t, resumes(e, pre), "pre-existing")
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
	sharer := func(c network.ConnectionStats) network.ConnectionStats {
		c.Pid = 43
		c.Monotonic.TCPEstablished = 0
		c.TLSTags = tls.Tags{}
		return c
	}

	// the stats of two processes using one socket: only the first recorded the handshake
	first := evictionTestConn(50000, 1, tls12)
	// a pre-existing connection on another port, and one whose handshake tags show it
	pre := evictionTestConn(50001, 0, tls.Tags{})
	tagged := evictionTestConn(50002, 0, tls12)
	// a plain TCP connection, which classification shows cannot carry the tag
	plain := evictionTestConn(50003, 1, tls.Tags{})
	plain.ProtocolStack = protocols.Stack{Application: protocols.HTTP}

	conns := func() []network.ConnectionStats {
		return []network.ConnectionStats{sharer(first), first, pre, sharer(tagged), tagged, sharer(plain), plain}
	}

	t.Run("classified", func(t *testing.T) {
		e, _ := newTestEvictedHandshakes(t, 16)
		got := conns()
		require.True(t, got[0].IsPreexistingTLS(0))
		e.markSharedSockets(got)

		assert.True(t, got[0].HandshakeObserved, "second process")
		assert.False(t, got[0].IsPreexistingTLS(0))
		assert.False(t, got[2].HandshakeObserved, "pre-existing")
		assert.True(t, got[2].IsPreexistingTLS(0))
		assert.True(t, got[3].HandshakeObserved, "sharer of a tagged connection")
		assert.False(t, got[5].HandshakeObserved, "plain TCP is not a candidate")
	})

	t.Run("classification off", func(t *testing.T) {
		e, _ := newTestEvictedHandshakes(t, 16)
		e.classified = false
		got := conns()
		e.markSharedSockets(got)
		assert.True(t, got[5].HandshakeObserved, "plain TCP can be TLS through USM")
	})

	// many long-lived connections that predate the tracer, all candidates without classification, and one shared
	// socket: the map holds the observed side, so the work does not grow with the pre-existing connections
	t.Run("classification off with many pre-existing connections", func(t *testing.T) {
		e, _ := newTestEvictedHandshakes(t, 16)
		e.classified = false
		got := []network.ConnectionStats{sharer(plain), plain}
		for port := uint16(51000); port < 52000; port++ {
			c := evictionTestConn(port, 0, tls.Tags{})
			c.ProtocolStack = protocols.Stack{}
			got = append(got, c)
		}
		e.markSharedSockets(got)
		assert.True(t, got[0].HandshakeObserved, "second process")
		for i := 2; i < len(got); i++ {
			require.False(t, got[i].HandshakeObserved, "pre-existing connection %d", i)
		}

		allocs := testing.AllocsPerRun(10, func() { e.markSharedSockets(got) })
		assert.LessOrEqual(t, allocs, 4.0)
	})

	// with classification the observed stats usually outnumber the candidates, so the map holds the candidates
	t.Run("classified with more observed than candidates", func(t *testing.T) {
		e, _ := newTestEvictedHandshakes(t, 16)
		otherNS := sharer(first)
		otherNS.NetNS = 8
		got := []network.ConnectionStats{sharer(first), first, pre, otherNS, sharer(plain), plain}
		for port := uint16(51000); port < 51010; port++ {
			got = append(got, evictionTestConn(port, 1, tls.Tags{}))
		}
		e.markSharedSockets(got)
		assert.True(t, got[0].HandshakeObserved, "second process")
		for i := 1; i < len(got); i++ {
			assert.False(t, got[i].HandshakeObserved, "connection %d", i)
		}

		for i := range got {
			got[i].HandshakeObserved = false
		}
		allocs := testing.AllocsPerRun(10, func() { e.markSharedSockets(got) })
		assert.LessOrEqual(t, allocs, 4.0)
	})
}

func TestNewEvictedHandshakesForConfig(t *testing.T) {
	noTLS := func() *config.Config {
		cfg := config.New()
		cfg.ProtocolClassificationEnabled = false
		cfg.ServiceMonitoringEnabled = false
		return cfg
	}

	t.Run("no TLS source", func(t *testing.T) {
		e, err := newEvictedHandshakesForConfig(noTLS())
		require.NoError(t, err)
		require.Nil(t, e)

		// the methods accept the nil set
		c := evictionTestConn(50000, 1, tls.Tags{})
		e.evicted(&c)
		e.mark(&c)
		e.closed(&c)
		e.prune()
		e.markSharedSockets([]network.ConnectionStats{c})
		assert.False(t, c.HandshakeObserved)
	})

	t.Run("eBPF-less", func(t *testing.T) {
		cfg := config.New()
		cfg.EnableEbpfless = true
		e, err := newEvictedHandshakesForConfig(cfg)
		require.NoError(t, err)
		require.Nil(t, e)
	})

	t.Run("USM TLS without classification", func(t *testing.T) {
		cfg := noTLS()
		cfg.ServiceMonitoringEnabled = true
		cfg.EnableGoTLSSupport = true
		e, err := newEvictedHandshakesForConfig(cfg)
		require.NoError(t, err)
		require.NotNil(t, e)
		assert.False(t, e.classified)
	})

	t.Run("USM TLS monitors without USM", func(t *testing.T) {
		cfg := noTLS()
		cfg.EnableGoTLSSupport = true
		e, err := newEvictedHandshakesForConfig(cfg)
		require.NoError(t, err)
		require.Nil(t, e)
	})
}

func TestEvictedHandshakesTCPStatsLookup(t *testing.T) {
	tls12 := tls.Tags{ChosenVersion: 0x0303, CipherSuite: 0xC02F, OfferedVersions: tls.OfferedTLSVersion12}
	var lookups int
	var transitions uint16
	newSet := func(t *testing.T) *evictedHandshakes {
		e, _ := newTestEvictedHandshakes(t, 16)
		lookups, transitions = 0, 1<<netebpf.Established
		e.tcpStats = func(*network.ConnectionStats) (netebpf.TCPStats, bool) {
			lookups++
			return netebpf.TCPStats{State_transitions: transitions}, true
		}
		return e
	}

	t.Run("candidate without the handshake in its stats", func(t *testing.T) {
		e := newSet(t)
		c := evictionTestConn(50000, 0, tls.Tags{})
		e.evicted(&c)
		assert.Equal(t, 1, lookups)
		assert.True(t, e.contains(handshakeKey(&c)))
	})

	t.Run("candidate that never established", func(t *testing.T) {
		e := newSet(t)
		transitions = 0
		c := evictionTestConn(50000, 0, tls.Tags{})
		e.evicted(&c)
		assert.Equal(t, 1, lookups)
		assert.Zero(t, e.tuples.Len())
	})

	t.Run("no lookup", func(t *testing.T) {
		e := newSet(t)
		plain := evictionTestConn(50000, 0, tls.Tags{})
		plain.ProtocolStack = protocols.Stack{Application: protocols.HTTP}
		established := evictionTestConn(50001, 1, tls.Tags{})
		tagged := evictionTestConn(50002, 0, tls12)
		flagged := evictionTestConn(50003, 0, tls.Tags{})
		flagged.HandshakeObserved = true
		udp := evictionTestConn(50004, 0, tls.Tags{})
		udp.Type = network.UDP
		closed := evictionTestConn(50005, 0, tls.Tags{})
		closed.IsClosed = true
		for _, c := range []network.ConnectionStats{plain, established, tagged, flagged, udp, closed} {
			e.evicted(&c)
		}
		assert.Zero(t, lookups, "plain TCP, stats showing the handshake, UDP or closed")
		assert.Equal(t, 3, e.tuples.Len())

		// a remembered connection is refreshed without a lookup
		again := evictionTestConn(50001, 0, tls.Tags{})
		e.evicted(&again)
		assert.Zero(t, lookups)
	})

	t.Run("no tcp_stats map", func(t *testing.T) {
		e, _ := newTestEvictedHandshakes(t, 16)
		c := evictionTestConn(50000, 0, tls.Tags{})
		e.evicted(&c)
		assert.Zero(t, e.tuples.Len())
	})
}
