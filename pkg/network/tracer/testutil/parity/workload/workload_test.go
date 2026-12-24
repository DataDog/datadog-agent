// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && test

package workload

import (
	"net/netip"
	"os"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/network"
	"github.com/DataDog/datadog-agent/pkg/process/util"
)

// TestDefaultCasesRun runs every case without a tracer, checking that the
// traffic itself succeeds and that both sides of each exchange are recorded
func TestDefaultCasesRun(t *testing.T) {
	rec := Run(t, Default())
	if t.Failed() {
		return
	}

	exps := rec.Expectations()
	require.NotEmpty(t, exps)

	oracle, filter := rec.Oracle(), rec.Filter()
	for _, e := range exps {
		family := network.AFINET
		if e.Local.Addr().Is6() {
			family = network.AFINET6
		}
		c := &network.ConnectionStats{ConnectionTuple: network.ConnectionTuple{
			Type:   e.Type,
			Family: family,
			Source: util.Address{Addr: e.Local.Addr()},
			SPort:  e.Local.Port(),
			Dest:   util.Address{Addr: e.Remote.Addr()},
			DPort:  e.Remote.Port(),
		}}
		want, ok := oracle(c)
		if assert.True(t, ok, "no oracle entry for %s -> %s", e.Local, e.Remote) {
			assert.Equal(t, e.Want, want)
		}
		assert.True(t, filter(c))
	}
}

func TestOracleMatchesTracerTuple(t *testing.T) {
	rec := NewRecorder()
	client, server := netip.MustParseAddrPort("127.0.0.1:40000"), netip.MustParseAddrPort("127.0.0.1:8080")
	rec.ExpectPair(network.TCP, client, server, tcpBytes(10, 20), tcpBytes(20, 10))

	oracle := rec.Oracle()
	conn := func(typ network.ConnectionType, src, dst netip.AddrPort) *network.ConnectionStats {
		return &network.ConnectionStats{ConnectionTuple: network.ConnectionTuple{
			Type: typ, Source: util.AddressFromString(src.Addr().String()), SPort: src.Port(),
			Dest: util.AddressFromString(dst.Addr().String()), DPort: dst.Port(),
		}}
	}

	want, ok := oracle(conn(network.TCP, client, server))
	require.True(t, ok)
	assert.Equal(t, tcpBytes(10, 20), want)

	want, ok = oracle(conn(network.TCP, server, client))
	require.True(t, ok)
	assert.Equal(t, tcpBytes(20, 10), want)

	_, ok = oracle(conn(network.UDP, client, server))
	assert.False(t, ok, "type is part of the key")

	assert.False(t, rec.Filter()(conn(network.TCP, netip.MustParseAddrPort("127.0.0.1:1"), netip.MustParseAddrPort("127.0.0.1:2"))))
}

func TestUnmet(t *testing.T) {
	client, server := netip.MustParseAddrPort("127.0.0.1:40000"), netip.MustParseAddrPort("127.0.0.1:8080")
	conn := func(src, dst netip.AddrPort, family network.ConnectionFamily, closed bool) network.ConnectionStats {
		return network.ConnectionStats{
			ConnectionTuple: network.ConnectionTuple{
				Type: network.TCP, Family: family,
				Source: util.AddressFromString(src.Addr().String()), SPort: src.Port(),
				Dest: util.AddressFromString(dst.Addr().String()), DPort: dst.Port(),
			},
			IsClosed: closed,
		}
	}
	both := []network.ConnectionStats{conn(client, server, network.AFINET, true), conn(server, client, network.AFINET, true)}

	t.Run("complete", func(t *testing.T) {
		rec := NewRecorder()
		rec.ExpectPair(network.TCP, client, server, nil, nil)
		assert.Empty(t, rec.Unmet(both))
	})

	t.Run("missing side", func(t *testing.T) {
		rec := NewRecorder()
		rec.ExpectPair(network.TCP, client, server, nil, nil)
		unmet := rec.Unmet(both[:1])
		require.Len(t, unmet, 1)
		assert.Contains(t, unmet[0], "not reported")
	})

	t.Run("nothing reported", func(t *testing.T) {
		rec := NewRecorder()
		rec.ExpectPair(network.TCP, client, server, nil, nil)
		assert.Len(t, rec.Unmet(nil), 2)
	})

	t.Run("IPv4 flow on an IPv6 tuple", func(t *testing.T) {
		rec := NewRecorder()
		rec.Expect(Expectation{Type: network.TCP, Local: client, Remote: server})
		mapped := conn(netip.MustParseAddrPort("[::ffff:127.0.0.1]:40000"), netip.MustParseAddrPort("[::ffff:127.0.0.1]:8080"), network.AFINET6, true)
		assert.Len(t, rec.Unmet([]network.ConnectionStats{mapped}), 1)
	})

	t.Run("open reported only as closed", func(t *testing.T) {
		rec := NewRecorder()
		rec.ExpectOpenPair(network.TCP, client, server, nil, nil)
		unmet := rec.Unmet(both)
		require.Len(t, unmet, 2)
		assert.Contains(t, unmet[0], "only as closed")
		assert.Empty(t, rec.Unmet([]network.ConnectionStats{conn(client, server, network.AFINET, false), conn(server, client, network.AFINET, false)}))
	})

	t.Run("counter differs from the workload", func(t *testing.T) {
		rec := NewRecorder()
		rec.ExpectPair(network.TCP, client, server, tcpBytes(10, 20), tcpBytes(20, 10))
		conns := slices.Clone(both)
		conns[0].Monotonic = network.StatCounters{SentBytes: 10, RecvBytes: 20}
		conns[1].Monotonic = network.StatCounters{SentBytes: 20, RecvBytes: 9}
		unmet := rec.Unmet(conns)
		require.Len(t, unmet, 1)
		assert.Contains(t, unmet[0], "RecvBytes = 9, the workload counted 10")
	})

	t.Run("counters summed over records", func(t *testing.T) {
		rec := NewRecorder()
		rec.Expect(Expectation{Type: network.TCP, Local: client, Remote: server, Want: tcpBytes(10, 0)})
		a, b := both[0], both[0]
		a.Monotonic.SentBytes, b.Monotonic.SentBytes = 4, 6
		assert.Empty(t, rec.Unmet([]network.ConnectionStats{a, b}))
	})

	t.Run("closed TCP connection reported only as active", func(t *testing.T) {
		rec := NewRecorder()
		rec.ExpectPair(network.TCP, client, server, nil, nil)
		active := []network.ConnectionStats{conn(client, server, network.AFINET, false), conn(server, client, network.AFINET, true)}
		unmet := rec.Unmet(active)
		require.Len(t, unmet, 1)
		assert.Contains(t, unmet[0], "not reported as closed")
	})

	t.Run("UDP needs no close", func(t *testing.T) {
		rec := NewRecorder()
		rec.Expect(Expectation{Type: network.UDP, Local: client, Remote: server})
		c := conn(client, server, network.AFINET, false)
		c.Type = network.UDP
		assert.Empty(t, rec.Unmet([]network.ConnectionStats{c}))
	})

	t.Run("check", func(t *testing.T) {
		rec := NewRecorder()
		rec.Expect(Expectation{Type: network.TCP, Local: client, Remote: server, Check: requireTLSTags})
		unmet := rec.Unmet(both)
		require.Len(t, unmet, 1)
		assert.Contains(t, unmet[0], "no TLS handshake tags")
	})
}

func TestDeferRunsAfterRun(t *testing.T) {
	var closed bool
	t.Run("parent", func(t *testing.T) {
		Run(t, []Case{{"case", func(_ testing.TB, rec *Recorder) {
			rec.Defer(func() { closed = true })
		}}})
		// the case's subtest has finished, but the parent hasn't
		assert.False(t, closed, "deferred func ran before the tracers could be read")
	})
	assert.True(t, closed, "deferred func didn't run when the test finished")
}

func TestFilter(t *testing.T) {
	rec := NewRecorder()
	rec.UsePorts(8080, 40000)
	filter := rec.Filter()
	conn := func(src, dst string, sport, dport uint16, pid uint32) *network.ConnectionStats {
		return &network.ConnectionStats{ConnectionTuple: network.ConnectionTuple{
			Type: network.TCP, Pid: pid,
			Source: util.AddressFromString(src), SPort: sport,
			Dest: util.AddressFromString(dst), DPort: dport,
		}}
	}
	self := uint32(os.Getpid())
	other := self + 1

	assert.True(t, filter(conn("127.0.0.1", "127.0.0.1", 40000, 8080, other)), "loopback flow on a workload port")
	assert.True(t, filter(conn("::1", "::1", 8080, 40000, 0)), "loopback flow on a workload port, kernel context")
	assert.True(t, filter(conn("::7f00:1:0:0", "::7f00:1:0:0", 40000, 8080, self)), "mangled addresses from this process")
	assert.True(t, filter(conn("127.0.0.1", "127.0.0.1", 41000, 8080, self)), "this process's flow on one workload port")
	assert.False(t, filter(conn("127.0.0.1", "127.0.0.1", 41000, 8080, other)), "another process's loopback flow sharing one port number")
	assert.False(t, filter(conn("10.0.0.1", "10.0.0.2", 40000, 8080, other)), "another process's non-loopback flow")
	assert.False(t, filter(conn("127.0.0.1", "10.0.0.2", 40000, 8080, other)), "another process's flow with one loopback side")
	assert.False(t, filter(conn("127.0.0.1", "127.0.0.1", 41000, 41001, self)), "no workload port")
}
