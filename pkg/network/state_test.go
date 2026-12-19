// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux || windows

package network

import (
	"fmt"
	"math"
	"math/rand"
	"net/netip"
	"runtime"
	"strconv"
	"sync"
	"syscall"
	"testing"
	"time"
	"unique"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"
	"go4.org/intern"

	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup"
	"github.com/DataDog/datadog-agent/pkg/network/dns"
	"github.com/DataDog/datadog-agent/pkg/network/protocols"
	"github.com/DataDog/datadog-agent/pkg/network/protocols/tls"
	"github.com/DataDog/datadog-agent/pkg/network/slice"
	"github.com/DataDog/datadog-agent/pkg/process/util"
)

func BenchmarkConnectionsGet(b *testing.B) {
	conns := generateRandConnections(30000)
	closed := generateRandConnections(30000)

	for _, bench := range []struct {
		connCount   int
		closedCount int
	}{
		{
			connCount:   100,
			closedCount: 0,
		},
		{
			connCount:   100,
			closedCount: 50,
		},
		{
			connCount:   100,
			closedCount: 100,
		},
		{
			connCount:   1000,
			closedCount: 0,
		},
		{
			connCount:   1000,
			closedCount: 500,
		},
		{
			connCount:   1000,
			closedCount: 1000,
		},
		{
			connCount:   10000,
			closedCount: 0,
		},
		{
			connCount:   10000,
			closedCount: 5000,
		},
		{
			connCount:   10000,
			closedCount: 10000,
		},
		{
			connCount:   30000,
			closedCount: 0,
		},
		{
			connCount:   30000,
			closedCount: 15000,
		},
		{
			connCount:   30000,
			closedCount: 30000,
		},
	} {
		b.Run(fmt.Sprintf("ConnectionsGet-%d-%d", bench.connCount, bench.closedCount), func(b *testing.B) {
			ns := newDefaultState()

			// Initial fetch to set up client
			ns.GetDelta(DEBUGCLIENT, latestTime.Load(), nil, nil, nil)

			for _, c := range closed[:bench.closedCount] {
				ns.StoreClosedConnection(&c)
			}

			b.ResetTimer()
			b.ReportAllocs()

			for n := 0; n < b.N; n++ {
				ns.GetDelta(DEBUGCLIENT, latestTime.Load(), conns[:bench.connCount], nil, nil)
			}
		})
	}
}

func TestRemoveConnections(t *testing.T) {
	conn := ConnectionStats{ConnectionTuple: ConnectionTuple{
		Pid:    123,
		Type:   UDP,
		Family: AFINET,
		Source: util.AddressFromString("127.0.0.1"),
		Dest:   util.AddressFromString("127.0.0.1"),
		SPort:  31890,
		DPort:  80,
	},
		Monotonic: StatCounters{
			SentBytes:   12345,
			RecvBytes:   6789,
			Retransmits: 2,
		},
		Last: StatCounters{
			SentBytes:   12345,
			RecvBytes:   6789,
			Retransmits: 2,
		},
		IntraHost: true,
		Cookie:    0,
	}

	clientID := "1"
	state := newDefaultState()
	conns := state.GetDelta(clientID, latestEpochTime(), nil, nil, nil).Conns
	assert.Equal(t, 0, len(conns))

	conns = state.GetDelta(clientID, latestEpochTime(), []ConnectionStats{conn}, nil, nil).Conns
	require.Equal(t, 1, len(conns))
	assert.Equal(t, conn, conns[0])

	client := state.clients[clientID]
	assert.Equal(t, 1, len(client.stats))

	state.RemoveConnections([]*ConnectionStats{&conn})
	assert.Equal(t, 0, len(client.stats))
}

func TestRetrieveClosedConnection(t *testing.T) {
	conn := ConnectionStats{ConnectionTuple: ConnectionTuple{
		Pid:    123,
		Type:   TCP,
		Family: AFINET,
		Source: util.AddressFromString("127.0.0.1"),
		Dest:   util.AddressFromString("127.0.0.1"),
		SPort:  31890,
		DPort:  80,
	},
		Monotonic: StatCounters{
			SentBytes:   12345,
			RecvBytes:   6789,
			Retransmits: 2,
		},
		Last: StatCounters{
			SentBytes:   12345,
			RecvBytes:   6789,
			Retransmits: 2,
		},
		IntraHost: true,
		Cookie:    0,
	}

	clientID := "1"

	t.Run("without prior registration", func(t *testing.T) {
		state := newDefaultState()
		state.StoreClosedConnection(&conn)
		conns := state.GetDelta(clientID, latestEpochTime(), nil, nil, nil).Conns

		assert.Equal(t, 0, len(conns))
	})

	t.Run("with registration", func(t *testing.T) {
		state := newDefaultState()

		state.RegisterClient(clientID)

		state.StoreClosedConnection(&conn)

		conns := state.GetDelta(clientID, latestEpochTime(), nil, nil, nil).Conns
		assert.Equal(t, 1, len(conns))
		assert.Equal(t, conn, conns[0])

		// An other client that is not registered should not have the closed connection
		conns = state.GetDelta("2", latestEpochTime(), nil, nil, nil).Conns
		assert.Equal(t, 0, len(conns))

		// It should no more have connections stored
		conns = state.GetDelta(clientID, latestEpochTime(), nil, nil, nil).Conns
		assert.Equal(t, 0, len(conns))
	})
}

func TestDropActiveConnections(t *testing.T) {
	conn := ConnectionStats{ConnectionTuple: ConnectionTuple{
		Pid:    123,
		Type:   TCP,
		Family: AFINET,
		Source: util.AddressFromString("127.0.0.1"),
		Dest:   util.AddressFromString("127.0.0.1"),
		SPort:  31890,
		DPort:  80,
	},
		Monotonic: StatCounters{
			SentBytes:   12345,
			RecvBytes:   6789,
			Retransmits: 2,
		},
		Last: StatCounters{
			SentBytes:   12345,
			RecvBytes:   6789,
			Retransmits: 2,
		},
		IntraHost: true,
		Cookie:    1,
	}

	conn2 := conn
	conn2.Cookie = 2
	conn2.SPort = 31891 // so it does not get aggregated

	clientID := "1"

	state := newDefaultState()
	state.maxClientStats = 1
	state.RegisterClient(clientID)

	delta := state.GetDelta(clientID, latestEpochTime(), []ConnectionStats{conn, conn2}, nil, nil)
	if assert.Len(t, delta.Conns, 1, "connection was not dropped") {
		assert.Equal(t, delta.Conns[0].Cookie, conn.Cookie, "wrong connection dropped")
	}
	assert.Equal(t, int64(1), stateTelemetry.connDropped.Load(), "connection dropped count did not increase")
	if assert.Len(t, state.clients[clientID].stats, 1, "client connection stats should have 1 connection") {
		assert.Contains(t, state.clients[clientID].stats, conn.Cookie, "stats do not contain expected connection")
	}
}

func TestDropEmptyConnections(t *testing.T) {
	conn := ConnectionStats{ConnectionTuple: ConnectionTuple{
		Pid:    123,
		Type:   TCP,
		Family: AFINET,
		Source: util.AddressFromString("127.0.0.1"),
		Dest:   util.AddressFromString("127.0.0.1"),
		SPort:  31890,
		DPort:  80,
	},
		Monotonic: StatCounters{
			SentBytes:   12345,
			RecvBytes:   6789,
			Retransmits: 2,
		},
		Last: StatCounters{
			SentBytes:   12345,
			RecvBytes:   6789,
			Retransmits: 2,
		},
		IntraHost: true,
		Cookie:    1,
	}

	clientID := "1"

	t.Run("drop empty connection", func(t *testing.T) {
		//drop empty even though it's sent first
		state := newDefaultState()
		state.maxClosedConns = 1
		state.RegisterClient(clientID)

		state.storeClosedConnection(&ConnectionStats{})

		state.storeClosedConnection(&conn)

		conns := state.clients[clientID].closed.conns
		_, ok := state.clients[clientID].closed.byCookie[0]

		assert.Equal(t, 1, len(conns))
		assert.Equal(t, []ConnectionStats{conn}, conns)
		assert.False(t, ok)

	})
	t.Run("drop incoming empty connection", func(t *testing.T) {
		//drop incoming empty connection when conn is full
		state := newDefaultState()
		state.maxClosedConns = 1
		state.RegisterClient(clientID)

		state.storeClosedConnection(&conn)

		state.storeClosedConnection(&ConnectionStats{})

		conns := state.clients[clientID].closed.conns
		_, ok := state.clients[clientID].closed.byCookie[0]

		assert.Equal(t, 1, len(conns))
		assert.Equal(t, []ConnectionStats{conn}, conns)
		assert.False(t, ok)

	})
	t.Run("drop incoming closed connection when conns full", func(t *testing.T) {
		// drop incoming non-empty conn when conns is full
		state := newDefaultState()
		state.maxClosedConns = 1
		state.RegisterClient(clientID)

		state.storeClosedConnection(&conn)

		conn2 := conn
		conn2.Cookie = 2
		state.storeClosedConnection(&conn2)

		conns := state.clients[clientID].closed.conns
		_, ok := state.clients[clientID].closed.byCookie[2]

		assert.Equal(t, 1, len(conns))
		assert.Equal(t, []ConnectionStats{conn}, conns)
		assert.False(t, ok)

	})
	t.Run("replace empty connection with non-empty", func(t *testing.T) {
		state := newDefaultState()
		state.maxClosedConns = 5
		state.RegisterClient(clientID)

		state.storeClosedConnection(&ConnectionStats{})
		state.storeClosedConnection(&conn)

		emptyconn := ConnectionStats{}
		emptyconn.Cookie = 2
		state.storeClosedConnection(&emptyconn)

		conns := state.clients[clientID].closed.conns

		// Check that the emptyConn is at the last index
		assert.Equal(t, []ConnectionStats{conn, {}, emptyconn}, conns)

		// Send non-empty connection with same cookie
		conn2 := conn
		conn2.Cookie = 2
		conn2.LastUpdateEpoch = 100
		state.storeClosedConnection(&conn2)

		// Check that the index changed
		conns = state.clients[clientID].closed.conns
		assert.Equal(t, []ConnectionStats{conn, conn2, {}}, conns)
	})

	t.Run("replace non-empty connection with empty", func(t *testing.T) {
		state := newDefaultState()
		state.maxClosedConns = 5
		state.RegisterClient(clientID)

		state.storeClosedConnection(&ConnectionStats{})
		state.storeClosedConnection(&conn)

		// Send non-empty connection
		conn2 := conn
		conn2.Cookie = 2
		state.storeClosedConnection(&conn2)

		conns := state.clients[clientID].closed.conns

		// Check that it's stored correctly
		assert.Equal(t, []ConnectionStats{conn, conn2, {}}, conns)

		// Send empty connection with same cookie
		emptyconn := ConnectionStats{}
		emptyconn.Cookie = 2
		emptyconn.LastUpdateEpoch = 100
		state.storeClosedConnection(&conn2)

		// Check that the index stayed the same
		conns = state.clients[clientID].closed.conns
		assert.Equal(t, 3, len(conns))
		assert.Equal(t, []ConnectionStats{conn, conn2, {}}, conns)
	})
	t.Run("Replace with latest", func(t *testing.T) {
		state := newDefaultState()
		state.maxClosedConns = 5
		state.RegisterClient(clientID)

		state.storeClosedConnection(&ConnectionStats{})
		state.storeClosedConnection(&conn)

		// Send non-empty connection
		conn2 := conn
		conn2.Cookie = 2
		conn2.LastUpdateEpoch = 100
		state.storeClosedConnection(&conn2)

		conns := state.clients[clientID].closed.conns

		// Check that it's stored correctly
		assert.Equal(t, []ConnectionStats{conn, conn2, {}}, conns)

		// Send empty connection with same cookie
		emptyconn := ConnectionStats{}
		emptyconn.Cookie = 2
		state.storeClosedConnection(&conn2)

		// Check that the index stayed the same
		conns = state.clients[clientID].closed.conns
		assert.Equal(t, 3, len(conns))
		assert.Equal(t, []ConnectionStats{conn, conn2, {}}, conns)
	})
	t.Run("Replace at index", func(t *testing.T) {
		state := newDefaultState()
		state.maxClosedConns = 5
		state.RegisterClient(clientID)

		state.storeClosedConnection(&ConnectionStats{})
		state.storeClosedConnection(&conn)

		// Send non-empty connection
		conn2 := conn
		conn2.Cookie = 2
		state.storeClosedConnection(&conn2)

		conns := state.clients[clientID].closed.conns

		// Check that it's stored correctly
		assert.Equal(t, []ConnectionStats{conn, conn2, {}}, conns)

		// Send empty second connection with same cookie
		conn3 := conn
		conn3.Cookie = 2
		conn3.LastUpdateEpoch = 300
		conn3.Pid = 300
		conn3.Last = StatCounters{
			SentBytes:   22222,
			RecvBytes:   3333,
			Retransmits: 4,
		}
		state.storeClosedConnection(&conn3)

		// Check that the index stayed the same
		conns = state.clients[clientID].closed.conns
		assert.Equal(t, 3, len(conns))
		assert.Equal(t, []ConnectionStats{conn, conn3, {}}, conns)
	})
	t.Run("insert empty connection at end", func(t *testing.T) {
		state := newDefaultState()
		state.maxClosedConns = 5
		state.RegisterClient(clientID)

		state.storeClosedConnection(&conn)
		state.storeClosedConnection(&ConnectionStats{})

		conns := state.clients[clientID].closed.conns
		emptyConnStart := state.clients[clientID].closed.emptyStart

		// Check that it's stored correctly
		assert.Equal(t, []ConnectionStats{conn, {}}, conns)
		assert.Equal(t, emptyConnStart, 1)
	})
	t.Run("insert conn before empty connections", func(t *testing.T) {
		state := newDefaultState()
		state.maxClosedConns = 5
		state.RegisterClient(clientID)

		state.storeClosedConnection(&ConnectionStats{})
		state.storeClosedConnection(&conn)

		conns := state.clients[clientID].closed.conns
		emptyConnStart := state.clients[clientID].closed.emptyStart

		// Check that it's stored correctly
		assert.Equal(t, []ConnectionStats{conn, {}}, conns)
		assert.Equal(t, emptyConnStart, 1)
	})
	t.Run("insert non-empty conn at the end", func(t *testing.T) {
		state := newDefaultState()
		state.maxClosedConns = 5
		state.RegisterClient(clientID)

		state.storeClosedConnection(&conn)

		conn2 := conn
		conn2.Cookie = 2
		state.storeClosedConnection(&conn2)

		conns := state.clients[clientID].closed.conns
		emptyConnStart := state.clients[clientID].closed.emptyStart

		// Check that it's stored correctly
		assert.Equal(t, []ConnectionStats{conn, conn2}, conns)
		assert.Equal(t, emptyConnStart, 2)
	})
}

func buildBasicTelemetry() map[ConnTelemetryType]int64 {
	var res = make(map[ConnTelemetryType]int64)
	for i, telType := range MonotonicConnTelemetryTypes {
		res[telType] = int64(i)
	}
	for i, telType := range ConnTelemetryTypes {
		res[telType] = int64(i)
	}

	return res
}

func TestFirstTelemetryRegistering(t *testing.T) {
	clientID := "1"
	state := newDefaultState()
	state.RegisterClient(clientID)
	telem := buildBasicTelemetry()
	delta := state.GetTelemetryDelta(clientID, telem)

	// On first call, delta and telemetry should be the same
	require.Equal(t, telem, delta)
}

func TestTelemetryDiffing(t *testing.T) {
	clientID := "1"
	t.Run("unique client", func(t *testing.T) {
		state := newDefaultState()
		state.RegisterClient(clientID)
		telem := buildBasicTelemetry()
		_ = state.GetTelemetryDelta(clientID, telem)
		delta := state.GetTelemetryDelta(clientID, telem)

		// As we're passing in the same telemetry for the second call,
		// monotonic values should be 0. The other ones should remain.
		for _, telType := range MonotonicConnTelemetryTypes {
			require.Equal(t, delta[telType], int64(0))
		}
		for _, telType := range ConnTelemetryTypes {
			require.Equal(t, delta[telType], telem[telType])
		}
	})
	t.Run("two clients", func(t *testing.T) {
		state := newDefaultState()
		client2 := "2"

		state.RegisterClient(clientID)
		state.RegisterClient(client2)

		telem := buildBasicTelemetry()

		_ = state.GetTelemetryDelta(clientID, telem)

		// when client2 calls this method, it should see previous telemetry data
		// for ones that aren't monotonic.
		delta := state.GetTelemetryDelta(client2, telem)
		for _, telType := range MonotonicConnTelemetryTypes {
			require.Equal(t, delta[telType], telem[telType])
		}
		for _, telType := range ConnTelemetryTypes {
			// As we've passed the same telemetry data for the two calls, we should
			// accumulate the data for the non monotonic part.
			require.Equal(t, delta[telType], telem[telType]*2)
		}
	})
}

func TestNoPriorRegistrationActiveConnections(t *testing.T) {
	clientID := "1"
	state := newDefaultState()
	conn := ConnectionStats{ConnectionTuple: ConnectionTuple{
		Pid:    123,
		Type:   TCP,
		Family: AFINET,
		Source: util.AddressFromString("127.0.0.1"),
		Dest:   util.AddressFromString("127.0.0.1"),
		SPort:  9000,
		DPort:  1234,
	},
		Monotonic: StatCounters{
			SentBytes: 1,
		},
		Cookie: 0,
	}

	delta := state.GetDelta(clientID, latestEpochTime(), []ConnectionStats{conn}, nil, nil)
	require.NotEmpty(t, delta.Conns)
	require.Equal(t, 1, len(delta.Conns))
}

func TestCleanupClient(t *testing.T) {
	clientID := "1"

	state := NewState(nil, 100*time.Millisecond, 50000, 75000, 75000, 7500, 7500, 7500, 7500, false, false, []int{53})
	clients := state.(*networkState).getClients()
	assert.Equal(t, 0, len(clients))

	state.RegisterClient(clientID)

	// Should be a no op
	state.(*networkState).RemoveExpiredClients(time.Now())

	clients = state.(*networkState).getClients()
	assert.Equal(t, 1, len(clients))
	assert.Equal(t, "1", clients[0])

	// Should delete the client 1
	state.(*networkState).RemoveExpiredClients(time.Now().Add(150 * time.Millisecond))

	clients = state.(*networkState).getClients()
	assert.Equal(t, 0, len(clients))
}

func TestLastStats(t *testing.T) {
	client1 := "1"
	client2 := "2"
	state := newDefaultState()

	dSent := uint64(42)
	dRecv := uint64(133)
	dRetransmits := uint32(7)

	m := StatCounters{
		SentBytes:   36,
		RecvBytes:   24,
		Retransmits: 2,
	}

	conn := ConnectionStats{ConnectionTuple: ConnectionTuple{
		Pid:    123,
		Type:   TCP,
		Family: AFINET,
		Source: util.AddressFromString("127.0.0.1"),
		Dest:   util.AddressFromString("127.0.0.1"),
		SPort:  31890,
		DPort:  80,
	},
		Monotonic: m,
	}

	conn2 := conn
	conn2.Monotonic.SentBytes += dSent
	conn2.Monotonic.RecvBytes += dRecv
	conn2.Monotonic.Retransmits += dRetransmits

	conn3 := conn2
	conn3.Monotonic.SentBytes += dSent
	conn3.Monotonic.RecvBytes += dRecv
	conn3.Monotonic.Retransmits += dRetransmits

	// Start by registering the two clients
	state.RegisterClient(client1)
	state.RegisterClient(client2)

	// First get, we should not have any connections stored
	conns := state.GetDelta(client1, latestEpochTime(), nil, nil, nil).Conns
	assert.Equal(t, 0, len(conns))

	// Same for an other client
	conns = state.GetDelta(client2, latestEpochTime(), nil, nil, nil).Conns
	assert.Equal(t, 0, len(conns))

	// We should have only one connection but with last stats equal to monotonic
	conns = state.GetDelta(client1, latestEpochTime(), []ConnectionStats{conn}, nil, nil).Conns
	assert.Equal(t, 1, len(conns))
	assert.Equal(t, conn.Monotonic.SentBytes, conns[0].Last.SentBytes)
	assert.Equal(t, conn.Monotonic.RecvBytes, conns[0].Last.RecvBytes)
	assert.Equal(t, conn.Monotonic.Retransmits, conns[0].Last.Retransmits)
	assert.Equal(t, conn.Monotonic.SentBytes, conns[0].Monotonic.SentBytes)
	assert.Equal(t, conn.Monotonic.RecvBytes, conns[0].Monotonic.RecvBytes)
	assert.Equal(t, conn.Monotonic.Retransmits, conns[0].Monotonic.Retransmits)

	// This client didn't collect the first connection so last stats = monotonic
	conns = state.GetDelta(client2, latestEpochTime(), []ConnectionStats{conn2}, nil, nil).Conns
	assert.Equal(t, 1, len(conns))
	assert.Equal(t, conn2.Monotonic.SentBytes, conns[0].Last.SentBytes)
	assert.Equal(t, conn2.Monotonic.RecvBytes, conns[0].Last.RecvBytes)
	assert.Equal(t, conn2.Monotonic.Retransmits, conns[0].Last.Retransmits)
	assert.Equal(t, conn2.Monotonic.SentBytes, conns[0].Monotonic.SentBytes)
	assert.Equal(t, conn2.Monotonic.RecvBytes, conns[0].Monotonic.RecvBytes)
	assert.Equal(t, conn2.Monotonic.Retransmits, conns[0].Monotonic.Retransmits)

	// client 1 should have conn3 - conn1 since it did not collected conn2
	conns = state.GetDelta(client1, latestEpochTime(), []ConnectionStats{conn3}, nil, nil).Conns
	assert.Equal(t, 1, len(conns))
	assert.Equal(t, 2*dSent, conns[0].Last.SentBytes)
	assert.Equal(t, 2*dRecv, conns[0].Last.RecvBytes)
	assert.Equal(t, 2*dRetransmits, conns[0].Last.Retransmits)
	assert.Equal(t, conn3.Monotonic.SentBytes, conns[0].Monotonic.SentBytes)
	assert.Equal(t, conn3.Monotonic.RecvBytes, conns[0].Monotonic.RecvBytes)
	assert.Equal(t, conn3.Monotonic.Retransmits, conns[0].Monotonic.Retransmits)

	// client 2 should have conn3 - conn2
	conns = state.GetDelta(client2, latestEpochTime(), []ConnectionStats{conn3}, nil, nil).Conns
	assert.Equal(t, 1, len(conns))
	assert.Equal(t, dSent, conns[0].Last.SentBytes)
	assert.Equal(t, dRecv, conns[0].Last.RecvBytes)
	assert.Equal(t, dRetransmits, conns[0].Last.Retransmits)
	assert.Equal(t, conn3.Monotonic.SentBytes, conns[0].Monotonic.SentBytes)
	assert.Equal(t, conn3.Monotonic.RecvBytes, conns[0].Monotonic.RecvBytes)
	assert.Equal(t, conn3.Monotonic.Retransmits, conns[0].Monotonic.Retransmits)
}

func TestLastStatsForClosedConnection(t *testing.T) {
	clientID := "1"
	state := newDefaultState()

	dSent := uint64(42)
	dRecv := uint64(133)
	dRetransmits := uint32(0)

	m := StatCounters{
		SentBytes:   36,
		RecvBytes:   24,
		Retransmits: 1,
	}

	conn := ConnectionStats{ConnectionTuple: ConnectionTuple{
		Pid:    123,
		Type:   TCP,
		Family: AFINET,
		Source: util.AddressFromString("127.0.0.1"),
		Dest:   util.AddressFromString("127.0.0.1"),
		SPort:  31890,
		DPort:  80,
	},
		Monotonic: m,
	}

	conn2 := conn
	conn2.Monotonic.SentBytes += dSent
	conn2.Monotonic.RecvBytes += dRecv
	conn2.Monotonic.Retransmits += dRetransmits

	state.RegisterClient(clientID)

	// First get, we should not have any connections stored
	conns := state.GetDelta(clientID, latestEpochTime(), nil, nil, nil).Conns
	assert.Equal(t, 0, len(conns))

	// We should have one connection with last stats equal to monotonic stats
	conns = state.GetDelta(clientID, latestEpochTime(), []ConnectionStats{conn}, nil, nil).Conns
	assert.Equal(t, 1, len(conns))
	assert.Equal(t, conn.Monotonic.SentBytes, conns[0].Last.SentBytes)
	assert.Equal(t, conn.Monotonic.RecvBytes, conns[0].Last.RecvBytes)
	assert.Equal(t, conn.Monotonic.Retransmits, conns[0].Last.Retransmits)
	assert.Equal(t, conn.Monotonic.SentBytes, conns[0].Monotonic.SentBytes)
	assert.Equal(t, conn.Monotonic.RecvBytes, conns[0].Monotonic.RecvBytes)
	assert.Equal(t, conn.Monotonic.Retransmits, conns[0].Monotonic.Retransmits)

	state.StoreClosedConnection(&conn2)

	// We should have one connection with last stats
	conns = state.GetDelta(clientID, latestEpochTime(), nil, nil, nil).Conns

	assert.Equal(t, 1, len(conns))
	assert.Equal(t, dSent, conns[0].Last.SentBytes)
	assert.Equal(t, dRecv, conns[0].Last.RecvBytes)
	assert.Equal(t, dRetransmits, conns[0].Last.Retransmits)
	assert.Equal(t, conn2.Monotonic.SentBytes, conns[0].Monotonic.SentBytes)
	assert.Equal(t, conn2.Monotonic.RecvBytes, conns[0].Monotonic.RecvBytes)
	assert.Equal(t, conn2.Monotonic.Retransmits, conns[0].Monotonic.Retransmits)
}

func TestRaceConditions(_ *testing.T) {
	nClients := 10

	// Generate random conns
	genConns := func(n uint32) []ConnectionStats {
		conns := make([]ConnectionStats, 0, n)
		for i := uint32(0); i < n; i++ {
			conns = append(conns, ConnectionStats{ConnectionTuple: ConnectionTuple{
				Pid:    1 + i,
				Type:   TCP,
				Family: AFINET,
				Source: util.AddressFromString("127.0.0.1"),
				Dest:   util.AddressFromString("127.0.0.1"),
				SPort:  uint16(rand.Int()),
				DPort:  uint16(rand.Int()),
			},
				Monotonic: StatCounters{
					SentBytes:   uint64(rand.Int()),
					RecvBytes:   uint64(rand.Int()),
					Retransmits: uint32(rand.Int()),
				},
			})
		}
		return conns
	}

	state := newDefaultState()
	nConns := uint32(100)

	var wg sync.WaitGroup
	wg.Add(nClients)

	// Spawn multiple clients to get multiple times
	for i := 1; i <= nClients; i++ {
		go func(c string) {
			defer wg.Done()
			defer state.RemoveClient(c)
			timer := time.NewTimer(1 * time.Second)
			for {
				select {
				case <-timer.C:
					return
				default:
					state.GetDelta(c, latestEpochTime(), genConns(nConns), nil, nil)
				}
			}
		}(strconv.Itoa(i))
	}

	wg.Wait()
}

func TestSameKeyEdgeCases(t *testing.T) {
	// For this test all the connections have the same key
	// Each vertical bar represents a collection for a given client
	// Each horizontal bar represents a connection lifespan (from start to end with the number of sent bytes written on top of the line)

	client := "c"
	conn := ConnectionStats{ConnectionTuple: ConnectionTuple{
		Pid:    123,
		Type:   TCP,
		Family: AFINET,
		Source: util.AddressFromString("127.0.0.1"),
		Dest:   util.AddressFromString("127.0.0.1"),
	},
		Monotonic: StatCounters{SentBytes: 3},
		Cookie:    1,
	}

	t.Run("ShortlivedConnection", func(t *testing.T) {
		// +     3 bytes      +
		// |                  |
		// |   +---------+    |
		// |                  |
		// +                  +

		// c0                 c1

		// We expect:
		// c0: Nothing
		// c1: Monotonic: 3 bytes, Last seen: 3 bytes
		state := newDefaultState()

		// Let's register our client
		state.RegisterClient(client)

		// First get, we should have nothing
		conns := state.GetDelta(client, latestEpochTime(), nil, nil, nil).Conns
		assert.Equal(t, 0, len(conns))

		// Store the connection as closed
		state.StoreClosedConnection(&conn)

		// Second get, we should have monotonic and last stats = 3
		conns = state.GetDelta(client, latestEpochTime(), nil, nil, nil).Conns
		assert.Equal(t, 1, len(conns))
		assert.Equal(t, 3, int(conns[0].Monotonic.SentBytes))
		assert.Equal(t, 3, int(conns[0].Last.SentBytes))

		// should not hold on to closed connection stats
		assert.Empty(t, state.clients["c"].stats)
	})

	t.Run("TwoShortlivedConnections", func(t *testing.T) {
		//  +    3 bytes       5 bytes    +
		//  |                             |
		//  |    +-----+       +-----+    |
		//  |                             |
		//  +                             +

		//  c0                            c1

		// We expect:
		// c0: Nothing
		// c1: Monotonic: 8 bytes, Last seen 8 bytes

		state := newDefaultState()

		// Let's register our client
		state.RegisterClient(client)

		// First get, we should have nothing
		conns := state.GetDelta(client, latestEpochTime(), nil, nil, nil).Conns
		assert.Equal(t, 0, len(conns))

		// Store the connection as closed
		state.StoreClosedConnection(&conn)

		conn2 := conn
		conn2.Cookie = 2
		conn2.Monotonic = StatCounters{SentBytes: 5}
		conn2.LastUpdateEpoch++
		// Store the connection another time
		state.StoreClosedConnection(&conn2)

		// Second get, we should have monotonic and last stats = 8
		conns = state.GetDelta(client, latestEpochTime(), nil, nil, nil).Conns
		assert.Equal(t, 1, len(conns))
		assert.Equal(t, 8, int(conns[0].Monotonic.SentBytes))
		assert.Equal(t, 8, int(conns[0].Last.SentBytes))

		// should not hold on to closed connection stats
		assert.Empty(t, state.clients["c"].stats)
	})

	t.Run("TwoShortlivedConnectionsCrossing-1", func(t *testing.T) {
		// +    1 b  +  1 bytes    1 b +   1 b        +
		// |         |                 |              |
		// |    +-----------+      +------------+     |
		// |         |                 |              |
		// +         +                 +              +

		// c0        c1                c2             c3
		// We expect:

		// c0: Nothing
		// c1: Monotonic: 1 bytes, Last seen: 1 bytes
		// c2: Monotonic: 3 bytes, Last seen: 2 bytes
		// c3: Monotonic: 2 bytes, Last seen: 1 bytes

		state := newDefaultState()

		// Let's register our client
		state.RegisterClient(client)

		// First get for client c, we should have nothing
		conns := state.GetDelta(client, latestEpochTime(), nil, nil, nil).Conns
		assert.Len(t, conns, 0)

		conn := ConnectionStats{ConnectionTuple: ConnectionTuple{
			Pid:    123,
			Type:   TCP,
			Family: AFINET,
			Source: util.AddressFromString("127.0.0.1"),
			Dest:   util.AddressFromString("127.0.0.1"),
			SPort:  9000,
			DPort:  1234,
		},
			Monotonic: StatCounters{SentBytes: 1},
			Cookie:    1,
		}

		// Simulate this connection starting
		conns = state.GetDelta(client, latestEpochTime(), []ConnectionStats{conn}, nil, nil).Conns
		require.Len(t, conns, 1)
		assert.EqualValues(t, 1, conns[0].Last.SentBytes)
		assert.EqualValues(t, 1, conns[0].Monotonic.SentBytes)

		// should not hold on to closed connection stats
		assert.Len(t, state.clients["c"].stats, 1)

		// Store the connection as closed
		conn.Monotonic.SentBytes++
		conn.LastUpdateEpoch = latestEpochTime()
		state.StoreClosedConnection(&conn)

		conn2 := conn
		conn2.Monotonic.SentBytes = 1
		conn2.Cookie = 2
		conn2.LastUpdateEpoch = latestEpochTime()
		// Retrieve the connections
		conns = state.GetDelta(client, latestEpochTime(), []ConnectionStats{conn2}, nil, nil).Conns
		require.Len(t, conns, 1)
		assert.EqualValues(t, uint64(2), conns[0].Last.SentBytes)
		assert.EqualValues(t, uint64(3), conns[0].Monotonic.SentBytes)
		// should not hold on to active connection stats
		assert.Len(t, state.clients["c"].stats, 1)
		assert.Contains(t, state.clients["c"].stats, conn2.Cookie)

		conn2.Monotonic.SentBytes++
		conn.LastUpdateEpoch = latestEpochTime()
		// Store the connection as closed
		state.StoreClosedConnection(&conn2)

		conns = state.GetDelta(client, latestEpochTime(), nil, nil, nil).Conns
		require.Len(t, conns, 1)
		assert.EqualValues(t, 1, conns[0].Last.SentBytes)
		assert.EqualValues(t, 2, conns[0].Monotonic.SentBytes)
		// should not hold on to closed connection stats
		assert.Len(t, state.clients["c"].stats, 0)
	})

	t.Run("TwoShortlivedConnectionsCrossing-2", func(t *testing.T) {
		// +    3 bytes    2 b  +  3 bytes    1 b +   2 b        +
		// |                    |                 |              |
		// |    +-----+    +-----------+      +------------+     |
		// |                    |                 |              |
		// +                    +                 +              +

		// c0                   c1                c2             c3
		// We expect:

		// c0: Nothing
		// c1: Monotonic: 5 bytes, Last seen: 5 bytes
		// c2: Monotonic: 6 bytes, Last seen: 4 bytes
		// c3: Monotonic: 3 bytes, Last seen: 2 bytes

		state := newDefaultState()

		// Let's register our client
		state.RegisterClient(client)

		// First get, we should have nothing
		conns := state.GetDelta(client, latestEpochTime(), nil, nil, nil).Conns
		assert.Equal(t, 0, len(conns))

		// Store the connection as closed
		state.StoreClosedConnection(&conn)

		conn2 := conn
		conn2.Cookie = 2
		conn2.Monotonic = StatCounters{SentBytes: 2}
		conn2.LastUpdateEpoch++
		// Store the connection as an opened connection
		cs := []ConnectionStats{conn2}

		// Second get, we should have monotonic and last stats = 5
		conns = state.GetDelta(client, latestEpochTime(), cs, nil, nil).Conns
		require.Equal(t, 1, len(conns))
		assert.Equal(t, 5, int(conns[0].Monotonic.SentBytes))
		assert.Equal(t, 5, int(conns[0].Last.SentBytes))
		// should not hold on to closed connection stats
		assert.Len(t, state.clients["c"].stats, 1)
		assert.Contains(t, state.clients["c"].stats, conn2.Cookie)

		// Store the connection as closed
		conn2.Monotonic.SentBytes += 3
		conn2.LastUpdateEpoch++
		state.StoreClosedConnection(&conn2)

		// Store the connection again
		conn3 := conn2
		conn3.Monotonic.SentBytes = 1
		conn3.Cookie = 3
		conn3.LastUpdateEpoch++
		cs = []ConnectionStats{conn3}

		// Third get, we should have monotonic = 6 and last stats = 4
		conns = state.GetDelta(client, latestEpochTime(), cs, nil, nil).Conns
		require.Equal(t, 1, len(conns))
		assert.Equal(t, 6, int(conns[0].Monotonic.SentBytes))
		assert.Equal(t, 4, int(conns[0].Last.SentBytes))
		// should not hold on to closed connection stats
		assert.Len(t, state.clients["c"].stats, 1)
		assert.Contains(t, state.clients["c"].stats, conn3.Cookie)

		// Store the connection as closed
		conn3.Monotonic.SentBytes += 2
		state.StoreClosedConnection(&conn3)

		// 4th get, we should have monotonic = 3 and last stats = 2
		conns = state.GetDelta(client, latestEpochTime(), nil, nil, nil).Conns
		assert.Equal(t, 1, len(conns))
		assert.Equal(t, 3, int(conns[0].Monotonic.SentBytes))
		assert.Equal(t, 2, int(conns[0].Last.SentBytes))
		// should not hold on to closed connection stats
		assert.Empty(t, state.clients["c"].stats)
	})

	t.Run("ConnectionCrossing", func(t *testing.T) {
		// 3 b  +  5 bytes        +
		//      |                 |
		// +-----------+          |
		//      |                 |
		//      +                 +

		//     c0                c1
		// We expect:

		// c0: Monotonic: 3 bytes, Last seen: 3 bytes
		// c1: Monotonic: 8 bytes, Last seen: 5 bytes

		state := newDefaultState()

		// Let's register our client
		state.RegisterClient(client)

		// First get we should have nothing
		conns := state.GetDelta(client, latestEpochTime(), nil, nil, nil).Conns
		assert.Equal(t, 0, len(conns))

		// Store the connection as opened
		cs := []ConnectionStats{conn}

		// First get, we should have monotonic = 3 and last seen = 3
		conns = state.GetDelta(client, latestEpochTime(), cs, nil, nil).Conns
		assert.Equal(t, 1, len(conns))
		assert.Equal(t, 3, int(conns[0].Monotonic.SentBytes))
		assert.Equal(t, 3, int(conns[0].Last.SentBytes))
		assert.Len(t, state.clients["c"].stats, 1)
		assert.Contains(t, state.clients["c"].stats, conn.Cookie)

		// Store the connection as closed
		conn2 := conn
		conn2.Monotonic = StatCounters{SentBytes: 8}
		state.StoreClosedConnection(&conn2)

		// Second get, we should have monotonic = 8 and last stats = 5
		conns = state.GetDelta(client, latestEpochTime(), nil, nil, nil).Conns
		assert.Equal(t, 1, len(conns))
		assert.Equal(t, 8, int(conns[0].Monotonic.SentBytes))
		assert.Equal(t, 5, int(conns[0].Last.SentBytes))
		assert.Empty(t, state.clients["c"].stats)
	})

	t.Run("TwoShortlivedConnectionsCrossingWithTwoClients", func(t *testing.T) {
		//              +    3 bytes    2 b  +  3 bytes    1 b +   2 b        +
		//              |                    |                 |              |
		// client c     |    +-----+    +-----------+      +------------+     |
		//              |                    |                 |              |
		//              +                    +                 +              +
		//
		//              c0                   c1                c2             c3
		//
		//
		//              +    3 bytes  +  3 b    +  2 b      2 b     +  1 b         +
		//              |             |         |                   |              |
		// client d     |    +-----+  |  +----------+      +------------+          |
		//              |             |         |                   |              |
		//              +             +         +                   +              +
		//
		//              d0            d1        d2                  d3             d4

		// We expect:
		// c0: Nothing
		// d0: Nothing
		// d1: Monotonic: 3 bytes, Last seen: 3 bytes (this connection started after closed + collect, so we reset monotonic)
		// c1: Monotonic: 5 bytes, Last seen: 5 bytes
		// d2: Monotonic: 3 bytes, Last seen 3 bytes
		// c2: Monotonic: 6 bytes, Last seen: 4 bytes
		// d3: Monotonic: 7 bytes, Last seen 4 bytes
		// c3: Monotonic: 3 bytes, Last seen: 2 bytes
		// d4: Monotonic: 3 bytes, Last seen: 1 bytes

		clientD := "d"

		state := newDefaultState()

		// Let's register our client
		state.RegisterClient(client)

		// First get for client c, we should have nothing
		conns := state.GetDelta(client, latestEpochTime(), nil, nil, nil).Conns
		assert.Equal(t, 0, len(conns))

		// First get for client d, we should have nothing
		conns = state.GetDelta(clientD, latestEpochTime(), nil, nil, nil).Conns
		assert.Equal(t, 0, len(conns))

		// Store the connection as closed
		state.StoreClosedConnection(&conn)

		// Second get for client d we should have monotonic and last stats = 3
		conns = state.GetDelta(clientD, latestEpochTime(), nil, nil, nil).Conns
		assert.Equal(t, 1, len(conns))
		assert.Equal(t, 3, int(conns[0].Monotonic.SentBytes))
		assert.Equal(t, 3, int(conns[0].Last.SentBytes))
		assert.Empty(t, state.clients["d"].stats)

		// Store the connection as an opened connection
		conn2 := conn
		conn2.Monotonic.SentBytes = 2
		conn2.Cookie = 2
		conn2.LastUpdateEpoch++
		cs := []ConnectionStats{conn2}

		// Second get, for client c we should have monotonic and last stats = 5
		conns = state.GetDelta(client, latestEpochTime(), cs, nil, nil).Conns
		require.Equal(t, 1, len(conns))
		assert.Equal(t, 5, int(conns[0].Monotonic.SentBytes))
		assert.Equal(t, 5, int(conns[0].Last.SentBytes))
		assert.Len(t, state.clients["c"].stats, 1)
		assert.Contains(t, state.clients["c"].stats, conn2.Cookie)

		// Store the connection as an opened connection
		conn2.Monotonic.SentBytes++
		conn2.LastUpdateEpoch++
		cs = []ConnectionStats{conn2}

		// Third get, for client d we should have monotonic = 3 and last stats = 3
		conns = state.GetDelta(clientD, latestEpochTime(), cs, nil, nil).Conns
		assert.Equal(t, 1, len(conns))
		assert.Equal(t, 3, int(conns[0].Monotonic.SentBytes))
		assert.Equal(t, 3, int(conns[0].Last.SentBytes))
		assert.Len(t, state.clients["d"].stats, 1)
		assert.Contains(t, state.clients["d"].stats, conn2.Cookie)

		// Store the connection as closed
		conn2.Monotonic.SentBytes += 2
		conn2.LastUpdateEpoch++
		state.StoreClosedConnection(&conn2)

		// Store the connection again
		conn3 := conn2
		conn3.Monotonic.SentBytes = 1
		conn3.Cookie = 3
		conn3.LastUpdateEpoch++
		cs = []ConnectionStats{conn3}

		// Third get, for client c, we should have monotonic = 6 and last stats = 4
		conns = state.GetDelta(client, latestEpochTime(), cs, nil, nil).Conns
		require.Equal(t, 1, len(conns))
		assert.Equal(t, 6, int(conns[0].Monotonic.SentBytes))
		assert.Equal(t, 4, int(conns[0].Last.SentBytes))
		assert.Len(t, state.clients["c"].stats, 1)
		assert.Contains(t, state.clients["c"].stats, conn3.Cookie)

		// Store the connection again
		conn3.Monotonic.SentBytes++
		conn3.LastUpdateEpoch++
		cs = []ConnectionStats{conn3}

		// 4th get, for client d, we should have monotonic = 7 and last stats = 4
		conns = state.GetDelta(clientD, latestEpochTime(), cs, nil, nil).Conns
		require.Equal(t, 1, len(conns))
		assert.Equal(t, 7, int(conns[0].Monotonic.SentBytes))
		assert.Equal(t, 4, int(conns[0].Last.SentBytes))
		assert.Len(t, state.clients["d"].stats, 1)
		assert.Contains(t, state.clients["d"].stats, conn3.Cookie)

		// Store the connection as closed
		conn3.Monotonic.SentBytes++
		conn3.LastUpdateEpoch++
		state.StoreClosedConnection(&conn3)

		// 4th get, for client c we should have monotonic = 3 and last stats = 2
		conns = state.GetDelta(client, latestEpochTime(), nil, nil, nil).Conns
		assert.Equal(t, 1, len(conns))
		assert.Equal(t, 3, int(conns[0].Monotonic.SentBytes))
		assert.Equal(t, 2, int(conns[0].Last.SentBytes))
		assert.Empty(t, state.clients["c"].stats)

		// 5th get, for client d we should have monotonic = 3 and last stats = 1
		conns = state.GetDelta(clientD, latestEpochTime(), nil, nil, nil).Conns
		assert.Equal(t, 1, len(conns))
		assert.Equal(t, 3, int(conns[0].Monotonic.SentBytes))
		assert.Equal(t, 1, int(conns[0].Last.SentBytes))
		assert.Empty(t, state.clients["d"].stats)
	})

	t.Run("ShortlivedConnectionCrossingWithThreeClients", func(t *testing.T) {
		//              +    3 bytes    2 b  +  3 bytes
		//              |                    |
		// client c     |    +-----+    +-----------+
		//              |                    |
		//              +                    +
		//
		//              c0                   c1
		//
		//
		//              +    3 bytes  +  3 b    +  2 b
		//              |             |         |
		// client d     |    +-----+  |  +----------+
		//              |             |         |
		//              +             +         +
		//
		//              d0            d1        d2
		//
		//
		//              +    2 b + 1b  +    5 bytes   +
		//              |        |     |              |
		// client e     |    +-----+   | +---------+  |
		//              |        |     |              |
		//              +        +     +              +
		//
		//              e0       e1    e2             e3

		// We expect:
		// c0, d0, e0: Nothing
		// e1: Monotonic: 2 bytes, Last seen 2 bytes
		// d1: Monotonic 3 bytes, Last seen: 3 bytes
		// e2: Monotonic: 3 bytes, Last seen: 1 bytes
		// c1: Monotonic: 5 bytes, Last seen: 5 bytes
		// d2: Monotonic: 3 bytes, Last seen 3 bytes
		// e3: Monotonic: 5 bytes, Last seen: 5 bytes

		clientD := "d"
		clientE := "e"

		state := newDefaultState()

		// Let's register our clients
		state.RegisterClient(client)
		state.RegisterClient(clientD)
		state.RegisterClient(clientE)

		// First get for client c, we should have nothing
		conns := state.GetDelta(client, latestEpochTime(), nil, nil, nil).Conns
		assert.Equal(t, 0, len(conns))

		// First get for client d, we should have nothing
		conns = state.GetDelta(clientD, latestEpochTime(), nil, nil, nil).Conns
		assert.Equal(t, 0, len(conns))

		// First get for client e, we should have nothing
		conns = state.GetDelta(clientE, latestEpochTime(), nil, nil, nil).Conns
		assert.Equal(t, 0, len(conns))

		// Store the connection
		conn.Monotonic.SentBytes = 2
		conn.LastUpdateEpoch++
		cs := []ConnectionStats{conn}

		// Second get for client e we should have monotonic and last stats = 2
		conns = state.GetDelta(clientE, latestEpochTime(), cs, nil, nil).Conns
		assert.Equal(t, 1, len(conns))
		assert.Equal(t, 2, int(conns[0].Monotonic.SentBytes))
		assert.Equal(t, 2, int(conns[0].Last.SentBytes))
		assert.Len(t, state.clients["e"].stats, 1)
		assert.Contains(t, state.clients["e"].stats, conn.Cookie)

		// Store the connection as closed
		conn.Monotonic.SentBytes++
		conn.LastUpdateEpoch++
		state.StoreClosedConnection(&conn)

		// Second get for client d we should have monotonic and last stats = 3
		conns = state.GetDelta(clientD, latestEpochTime(), nil, nil, nil).Conns
		assert.Equal(t, 1, len(conns))
		assert.Equal(t, 3, int(conns[0].Monotonic.SentBytes))
		assert.Equal(t, 3, int(conns[0].Last.SentBytes))
		assert.Empty(t, state.clients["d"].stats)

		// Third get for client e we should have monotonic = 3and last stats = 1
		conns = state.GetDelta(clientE, latestEpochTime(), nil, nil, nil).Conns
		assert.Equal(t, 1, len(conns))
		assert.Equal(t, 3, int(conns[0].Monotonic.SentBytes))
		assert.Equal(t, 1, int(conns[0].Last.SentBytes))
		assert.Empty(t, state.clients["e"].stats)

		// Store the connection as an opened connection
		conn2 := conn
		conn2.Monotonic.SentBytes = 2
		conn2.Cookie = 2
		conn2.LastUpdateEpoch++
		cs = []ConnectionStats{conn2}

		// Second get, for client c we should have monotonic and last stats = 5
		conns = state.GetDelta(client, latestEpochTime(), cs, nil, nil).Conns
		require.Equal(t, 1, len(conns))
		assert.Equal(t, 5, int(conns[0].Monotonic.SentBytes))
		assert.Equal(t, 5, int(conns[0].Last.SentBytes))
		assert.Len(t, state.clients["c"].stats, 1)
		assert.Contains(t, state.clients["c"].stats, conn2.Cookie)

		// Store the connection as an opened connection
		conn2.Monotonic.SentBytes++
		conn2.LastUpdateEpoch++
		cs = []ConnectionStats{conn2}

		// Third get, for client d we should have monotonic = 3 and last stats = 3
		conns = state.GetDelta(clientD, latestEpochTime(), cs, nil, nil).Conns
		assert.Equal(t, 1, len(conns))
		assert.Equal(t, 3, int(conns[0].Monotonic.SentBytes))
		assert.Equal(t, 3, int(conns[0].Last.SentBytes))
		assert.Len(t, state.clients["d"].stats, 1)
		assert.Contains(t, state.clients["d"].stats, conn2.Cookie)

		// Store the connection as closed
		conn2.Monotonic.SentBytes += 2
		conn2.LastUpdateEpoch++
		state.StoreClosedConnection(&conn2)

		// 4th get, for client e we should have monotonic = 5 and last stats = 5
		conns = state.GetDelta(clientE, latestEpochTime(), nil, nil, nil).Conns
		assert.Equal(t, 1, len(conns))
		assert.Equal(t, 5, int(conns[0].Monotonic.SentBytes))
		assert.Equal(t, 5, int(conns[0].Last.SentBytes))
		assert.Empty(t, state.clients["e"].stats)
	})

	t.Run("LonglivedConnectionWithTwoClientsJoiningAtDifferentTimes", func(t *testing.T) {
		//              +      3 bytes       +  1 + 3 b        +   2 b
		//              |                    |                 |
		// client c     |    +------------------------------------------+
		//              |                    |                 |
		//              +                    +                 +
		//
		//              c0                   c1                c2
		//
		//                                                5 bytes
		//                                        +                      +
		//                                        |                      |
		// client d                               |---------------------+|
		//                                        |                      |
		//                                        +                      +
		//
		//                                       d0                      d1

		// We expect:
		// c0: Nothing
		// c1: Monotonic: 3 bytes, Last seen: 3 bytes
		// d0: Monotonic: 4 bytes, Last seen: 4 bytes
		// c2: Monotonic: 7 bytes, Last seen: 4 bytes
		// d1: Monotonic: 9 bytes, Last seen: 5 bytes

		clientD := "d"

		state := newDefaultState()

		// First get for client c, we should have nothing
		conns := state.GetDelta(client, latestEpochTime(), nil, nil, nil).Conns
		assert.Equal(t, 0, len(conns))

		// Second get for client c we should have monotonic and last stats = 3
		conns = state.GetDelta(client, latestEpochTime(), []ConnectionStats{conn}, nil, nil).Conns
		assert.Len(t, conns, 1)
		assert.Equal(t, 3, int(conns[0].Monotonic.SentBytes))
		assert.Equal(t, 3, int(conns[0].Last.SentBytes))
		assert.Len(t, state.clients["c"].stats, 1)
		assert.Contains(t, state.clients["c"].stats, conn.Cookie)

		conn2 := conn
		conn2.Monotonic.SentBytes++
		conn2.LastUpdateEpoch++

		// First get for client d we should have monotonic = 4 and last bytes = 4
		conns = state.GetDelta(clientD, latestEpochTime(), []ConnectionStats{conn2}, nil, nil).Conns
		assert.Len(t, conns, 1)
		assert.Equal(t, 4, int(conns[0].Monotonic.SentBytes))
		assert.Equal(t, 4, int(conns[0].Last.SentBytes))
		assert.Len(t, state.clients["d"].stats, 1)
		assert.Contains(t, state.clients["d"].stats, conn2.Cookie)

		conn3 := conn2
		conn3.Monotonic.SentBytes += 3
		conn3.LastUpdateEpoch++

		// Third get for client c we should have monotonic = 7 and last bytes = 4
		conns = state.GetDelta(client, latestEpochTime(), []ConnectionStats{conn3}, nil, nil).Conns
		assert.Len(t, conns, 1)
		assert.Equal(t, 7, int(conns[0].Monotonic.SentBytes))
		assert.Equal(t, 4, int(conns[0].Last.SentBytes))
		assert.Len(t, state.clients["c"].stats, 1)
		assert.Contains(t, state.clients["c"].stats, conn3.Cookie)

		conn4 := conn3
		conn4.Monotonic.SentBytes += 2
		conn4.LastUpdateEpoch++

		// Second get for client d we should have monotonic = 9 and last bytes = 5
		conns = state.GetDelta(clientD, latestEpochTime(), []ConnectionStats{conn4}, nil, nil).Conns
		assert.Len(t, conns, 1)
		assert.Equal(t, 9, int(conns[0].Monotonic.SentBytes))
		assert.Equal(t, 5, int(conns[0].Last.SentBytes))
		assert.Len(t, state.clients["c"].stats, 1)
		assert.Contains(t, state.clients["c"].stats, conn4.Cookie)
	})
}

func TestStatsResetOnUnderflow(t *testing.T) {
	conn := ConnectionStats{ConnectionTuple: ConnectionTuple{
		Pid:    123,
		Type:   TCP,
		Family: AFINET,
		Source: util.AddressFromString("127.0.0.1"),
		Dest:   util.AddressFromString("127.0.0.1"),
	},
		Monotonic: StatCounters{SentBytes: 3},
		IntraHost: true,
	}

	client := "client"

	state := newDefaultState()

	// Register the client
	state.RegisterClient(client)

	// Get the connections once to register stats
	conns := state.GetDelta(client, latestEpochTime(), []ConnectionStats{conn}, nil, nil).Conns
	require.Len(t, conns, 1)

	// Expect LastStats to be 3
	conn.Last.SentBytes = 3
	assert.Equal(t, conn, conns[0])

	// Get the connections again but by simulating an underflow
	conn.Monotonic.SentBytes--

	conns = state.GetDelta(client, latestEpochTime(), []ConnectionStats{conn}, nil, nil).Conns
	require.Len(t, conns, 0) // dropped because last stats are zero
}

func TestDoubleCloseOnTwoClients(t *testing.T) {
	conn := ConnectionStats{ConnectionTuple: ConnectionTuple{
		Pid:    123,
		Type:   TCP,
		Family: AFINET,
		Source: util.AddressFromString("127.0.0.1"),
		Dest:   util.AddressFromString("127.0.0.1"),
	},
		Monotonic: StatCounters{SentBytes: 3},
		Last:      StatCounters{SentBytes: 3},
		IntraHost: true,
	}

	client1 := "1"
	client2 := "2"

	state := newDefaultState()

	// Register the clients
	state.RegisterClient(client1)
	state.RegisterClient(client2)

	// Store the closed connection twice
	state.StoreClosedConnection(&conn)
	conn.LastUpdateEpoch++
	state.StoreClosedConnection(&conn)

	// Get the connections for client1 we should have only one with stats counted only once
	conns := state.GetDelta(client1, latestEpochTime(), nil, nil, nil).Conns
	require.Len(t, conns, 1)
	assert.Equal(t, conn, conns[0])

	// Same for client2
	conns = state.GetDelta(client2, latestEpochTime(), nil, nil, nil).Conns
	require.Len(t, conns, 1)
	assert.Equal(t, conn, conns[0])
}

func TestUnorderedCloseEvent(t *testing.T) {
	stateTelemetry.statsUnderflows.Delete()
	conn := ConnectionStats{ConnectionTuple: ConnectionTuple{
		Pid:    123,
		Type:   TCP,
		Family: AFINET,
		Source: util.AddressFromString("127.0.0.1"),
		Dest:   util.AddressFromString("127.0.0.1"),
	},
		Monotonic: StatCounters{SentBytes: 3},
	}

	client := "client"
	state := newDefaultState()

	// Register the client
	state.RegisterClient(client)

	// Simulate storing a closed connection while we were reading from the eBPF map
	// in this case the closed conn will have an earlier epoch
	conn.LastUpdateEpoch = latestEpochTime() + 1
	conn.Monotonic.SentBytes++
	conn.Monotonic.RecvBytes = 1
	state.StoreClosedConnection(&conn)

	conn.LastUpdateEpoch--
	conn.Monotonic.SentBytes--
	conn.Monotonic.RecvBytes = 0
	conns := state.GetDelta(client, latestEpochTime(), []ConnectionStats{conn}, nil, nil).Conns
	require.Len(t, conns, 1)
	assert.EqualValues(t, 4, conns[0].Last.SentBytes)
	assert.EqualValues(t, 1, conns[0].Last.RecvBytes)

	// Simulate some other gets
	assert.Len(t, state.GetDelta(client, latestEpochTime(), nil, nil, nil).Conns, 0)
	assert.Len(t, state.GetDelta(client, latestEpochTime(), nil, nil, nil).Conns, 0)
	assert.Len(t, state.GetDelta(client, latestEpochTime(), nil, nil, nil).Conns, 0)

	// Simulate having the connection getting active again
	conn.LastUpdateEpoch = latestEpochTime()
	conn.Monotonic.SentBytes--
	state.StoreClosedConnection(&conn)

	conns = state.GetDelta(client, latestEpochTime(), nil, nil, nil).Conns
	require.Len(t, conns, 1)
	assert.EqualValues(t, 2, conns[0].Last.SentBytes)
	assert.EqualValues(t, 0, conns[0].Last.RecvBytes)

	// Ensure we don't have underflows / unordered conns
	assert.Zero(t, stateTelemetry.statsUnderflows.Load())

	assert.Len(t, state.GetDelta(client, latestEpochTime(), nil, nil, nil).Conns, 0)
}

func TestAggregateClosedConnectionsTimestamp(t *testing.T) {
	conn := ConnectionStats{ConnectionTuple: ConnectionTuple{
		Pid:    123,
		Type:   TCP,
		Family: AFINET,
		Source: util.AddressFromString("127.0.0.1"),
		Dest:   util.AddressFromString("127.0.0.1"),
	},
		Monotonic: StatCounters{SentBytes: 3},
	}

	client := "client"
	state := newDefaultState()

	// Let's register our client
	state.RegisterClient(client)

	conn.LastUpdateEpoch = latestEpochTime()
	state.StoreClosedConnection(&conn)

	conn.LastUpdateEpoch = latestEpochTime()
	state.StoreClosedConnection(&conn)

	conn.LastUpdateEpoch = latestEpochTime()
	state.StoreClosedConnection(&conn)

	// Make sure the connections we get has the latest timestamp
	delta := state.GetDelta(client, latestEpochTime(), nil, nil, nil)
	assert.Equal(t, conn.LastUpdateEpoch, delta.Conns[0].LastUpdateEpoch)
}

func TestDNSStatsWithMultipleClients(t *testing.T) {
	c := ConnectionStats{ConnectionTuple: ConnectionTuple{
		Pid:    123,
		Type:   TCP,
		Family: AFINET,
		Source: util.AddressFromString("127.0.0.1"),
		Dest:   util.AddressFromString("127.0.0.1"),
		SPort:  1000,
		DPort:  53,
	}}

	dKey := dns.Key{ClientIP: c.Source, ClientPort: c.SPort, ServerIP: c.Dest, Protocol: getIPProtocol(c.Type)}

	getStats := func() dns.StatsByKeyByNameByType {
		var d = dns.ToHostname("foo.com")
		statsByDomain := make(dns.StatsByKeyByNameByType)
		stats := make(map[dns.QueryType]dns.Stats)
		countByRcode := make(map[uint32]uint32)
		countByRcode[uint32(DNSResponseCodeNoError)] = 1
		stats[dns.TypeA] = dns.Stats{CountByRcode: countByRcode}
		statsByDomain[dKey] = make(map[dns.Hostname]map[dns.QueryType]dns.Stats)
		statsByDomain[dKey][d] = stats
		return statsByDomain
	}

	client1 := "client1"
	client2 := "client2"
	client3 := "client3"
	state := newDefaultState()

	getRCodeFrom := func(c ConnectionStats, domain string, qtype dns.QueryType, code int) uint32 {
		require.NotEmpty(t, c.DNSStats, "couldn't find DNSStats for connection: %+v", c)

		domainStats, ok := c.DNSStats[dns.ToHostname(domain)]
		require.Truef(t, ok, "couldn't find DNSStats for domain: %s", domain)

		queryTypeStats, ok := domainStats[qtype]
		require.Truef(t, ok, "couldn't find DNSStats for query type: %s", qtype)

		return queryTypeStats.CountByRcode[uint32(code)]
	}

	// Register the first two clients
	state.RegisterClient(client1)
	state.RegisterClient(client2)

	// We should have nothing on first call
	assert.Len(t, state.GetDelta(client1, latestEpochTime(), nil, nil, nil).Conns, 0)
	assert.Len(t, state.GetDelta(client2, latestEpochTime(), nil, nil, nil).Conns, 0)

	c.Monotonic = StatCounters{SentBytes: 100, RecvBytes: 200}
	c.Cookie = 1
	c.LastUpdateEpoch = latestEpochTime()

	delta := state.GetDelta(client1, latestEpochTime(), []ConnectionStats{c}, getStats(), nil)
	require.Len(t, delta.Conns, 1)

	rcode := getRCodeFrom(delta.Conns[0], "foo.com", dns.TypeA, DNSResponseCodeNoError)
	assert.EqualValues(t, 1, rcode)

	// Register the third client but also pass in dns stats
	delta = state.GetDelta(client3, latestEpochTime(), []ConnectionStats{c}, getStats(), nil)
	require.Len(t, delta.Conns, 1)

	// DNS stats should be available for the new client
	rcode = getRCodeFrom(delta.Conns[0], "foo.com", dns.TypeA, DNSResponseCodeNoError)
	assert.EqualValues(t, 1, rcode)

	delta = state.GetDelta(client2, latestEpochTime(), []ConnectionStats{c}, getStats(), nil)
	require.Len(t, delta.Conns, 1)

	// 2nd client should get accumulated stats
	rcode = getRCodeFrom(delta.Conns[0], "foo.com", dns.TypeA, DNSResponseCodeNoError)
	assert.EqualValues(t, 3, rcode)
}

func TestDetermineConnectionIntraHost(t *testing.T) {
	tests := []struct {
		name      string
		conn      ConnectionStats
		intraHost bool
	}{
		{
			name: "equal source/dest",
			conn: ConnectionStats{ConnectionTuple: ConnectionTuple{
				Source: util.AddressFromString("1.1.1.1"),
				Dest:   util.AddressFromString("1.1.1.1"),
				SPort:  123,
				DPort:  456,
			}},
			intraHost: true,
		},
		{
			name: "source/dest loopback",
			conn: ConnectionStats{ConnectionTuple: ConnectionTuple{
				Source: util.AddressFromString("127.0.0.1"),
				Dest:   util.AddressFromString("127.0.0.1"),
				SPort:  123,
				DPort:  456,
			}},
			intraHost: true,
		},
		{
			name: "dest nat'ed to loopback",
			conn: ConnectionStats{ConnectionTuple: ConnectionTuple{
				Source: util.AddressFromString("1.1.1.1"),
				Dest:   util.AddressFromString("2.2.2.2"),
				SPort:  123,
				DPort:  456,
			},
				IPTranslation: &IPTranslation{
					ReplSrcIP:   util.AddressFromString("127.0.0.1"),
					ReplDstIP:   util.AddressFromString("1.1.1.1"),
					ReplSrcPort: 456,
					ReplDstPort: 123,
				},
			},
			intraHost: true,
		},
		{
			name: "local connection with nat on both sides (outgoing)",
			conn: ConnectionStats{ConnectionTuple: ConnectionTuple{
				Source:    util.AddressFromString("1.1.1.1"),
				Dest:      util.AddressFromString("169.254.169.254"),
				SPort:     12345,
				DPort:     80,
				NetNS:     1212,
				Direction: OUTGOING,
			},
				IPTranslation: &IPTranslation{
					ReplSrcIP:   util.AddressFromString("127.0.0.1"),
					ReplDstIP:   util.AddressFromString("1.1.1.1"),
					ReplSrcPort: 8181,
					ReplDstPort: 12345,
				},
			},
			intraHost: true,
		},
		{
			name: "local connection with nat on both sides (incoming)",
			conn: ConnectionStats{ConnectionTuple: ConnectionTuple{
				Source:    util.AddressFromString("127.0.0.1"),
				Dest:      util.AddressFromString("1.1.1.1"),
				SPort:     8181,
				DPort:     12345,
				NetNS:     1233,
				Direction: INCOMING,
			},
				IPTranslation: &IPTranslation{
					ReplSrcIP:   util.AddressFromString("1.1.1.1"),
					ReplDstIP:   util.AddressFromString("169.254.169.254"),
					ReplSrcPort: 12345,
					ReplDstPort: 80,
				},
			},
			intraHost: true,
		},
		{
			name: "remote connection with source translation (redirect)",
			conn: ConnectionStats{ConnectionTuple: ConnectionTuple{
				Source:    util.AddressFromString("4.4.4.4"),
				Dest:      util.AddressFromString("2.2.2.2"),
				SPort:     12345,
				DPort:     80,
				NetNS:     2,
				Direction: INCOMING,
			},
				IPTranslation: &IPTranslation{
					ReplSrcIP:   util.AddressFromString("2.2.2.2"),
					ReplDstIP:   util.AddressFromString("127.0.0.1"),
					ReplSrcPort: 12345,
					ReplDstPort: 15006,
				},
			},
			intraHost: false,
		},
		{
			name: "local connection, same network ns",
			conn: ConnectionStats{ConnectionTuple: ConnectionTuple{
				Source:    util.AddressFromString("1.1.1.1"),
				Dest:      util.AddressFromString("2.2.2.2"),
				SPort:     12345,
				DPort:     80,
				NetNS:     1,
				Direction: OUTGOING,
			},
			},
			intraHost: true,
		},
		{
			name: "local connection, same network ns",
			conn: ConnectionStats{ConnectionTuple: ConnectionTuple{
				Source:    util.AddressFromString("2.2.2.2"),
				Dest:      util.AddressFromString("1.1.1.1"),
				SPort:     80,
				DPort:     12345,
				NetNS:     1,
				Direction: INCOMING,
			}},

			intraHost: true,
		},
		{
			name: "local connection, different network ns",
			conn: ConnectionStats{ConnectionTuple: ConnectionTuple{
				Source:    util.AddressFromString("1.1.1.1"),
				Dest:      util.AddressFromString("2.2.2.2"),
				SPort:     12345,
				DPort:     80,
				NetNS:     1,
				Direction: OUTGOING,
			},
			},
			intraHost: true,
		},
		{
			name: "local connection, different network ns",
			conn: ConnectionStats{ConnectionTuple: ConnectionTuple{
				Source:    util.AddressFromString("2.2.2.2"),
				Dest:      util.AddressFromString("1.1.1.1"),
				SPort:     80,
				DPort:     12345,
				NetNS:     2,
				Direction: INCOMING,
			},
			},
			intraHost: true,
		},
		{
			name: "remote connection",
			conn: ConnectionStats{ConnectionTuple: ConnectionTuple{
				Source:    util.AddressFromString("1.1.1.1"),
				Dest:      util.AddressFromString("3.3.3.3"),
				SPort:     12345,
				DPort:     80,
				NetNS:     1,
				Direction: OUTGOING,
			},
			},
			intraHost: false,
		},
	}

	conns := make([]ConnectionStats, 0, len(tests))
	for _, te := range tests {
		conns = append(conns, te.conn)
	}
	state := newDefaultState()
	state.determineConnectionIntraHost(slice.NewChain(conns))
	for i, te := range tests {
		if i >= len(conns) {
			assert.Failf(t, "missing connection for %s", te.name)
			continue
		}
		c := conns[i]
		assert.Equal(t, te.intraHost, c.IntraHost, "name: %s, conn: %+v", te.name, c)
		if c.Direction == INCOMING {
			if c.IntraHost {
				assert.Nil(t, c.IPTranslation, "name: %s, conn: %+v", te.name, c)
			} else {
				assert.NotNil(t, c.IPTranslation, "name: %s, conn: %+v", te.name, c)
			}
		}
	}
}

func TestIntraHostFixDirection(t *testing.T) {
	tests := []struct {
		name      string
		conn      ConnectionStats
		direction ConnectionDirection
	}{
		{
			name: "outgoing both non-ephemeral",
			conn: ConnectionStats{ConnectionTuple: ConnectionTuple{
				Source:    util.AddressFromString("1.1.1.1"),
				Dest:      util.AddressFromString("1.1.1.1"),
				SPort:     123,
				DPort:     456,
				Direction: OUTGOING,
			},
				IntraHost: true,
			},
			direction: OUTGOING,
		},
		{
			name: "outgoing non ephemeral to ephemeral",
			conn: ConnectionStats{ConnectionTuple: ConnectionTuple{
				Source:    util.AddressFromString("1.1.1.1"),
				Dest:      util.AddressFromString("1.1.1.1"),
				SPort:     123,
				DPort:     49612,
				Direction: OUTGOING,
			},
				IntraHost: true,
			},
			direction: INCOMING,
		},
		{
			name: "outgoing ephemeral to non ephemeral",
			conn: ConnectionStats{ConnectionTuple: ConnectionTuple{
				Source:    util.AddressFromString("1.1.1.1"),
				Dest:      util.AddressFromString("1.1.1.1"),
				SPort:     49612,
				DPort:     123,
				Direction: OUTGOING,
			},
				IntraHost: true,
			},
			direction: OUTGOING,
		},
		{
			name: "incoming udp non ephemeral to ephemeral",
			conn: ConnectionStats{ConnectionTuple: ConnectionTuple{
				Type:      UDP,
				Source:    util.AddressFromString("1.1.1.1"),
				Dest:      util.AddressFromString("1.1.1.1"),
				SPort:     49612,
				DPort:     123,
				Direction: INCOMING,
			},
				IntraHost: true,
			},
			direction: OUTGOING,
		},
		{
			name: "incoming udp ephemeral to non ephemeral",
			conn: ConnectionStats{ConnectionTuple: ConnectionTuple{
				Type:      UDP,
				Source:    util.AddressFromString("1.1.1.1"),
				Dest:      util.AddressFromString("1.1.1.1"),
				SPort:     123,
				DPort:     49612,
				Direction: INCOMING,
			},
				IntraHost: true,
			},
			direction: INCOMING,
		},
		{
			name: "incoming tcp non ephemeral to ephemeral",
			conn: ConnectionStats{ConnectionTuple: ConnectionTuple{
				Type:      TCP,
				Source:    util.AddressFromString("1.1.1.1"),
				Dest:      util.AddressFromString("1.1.1.1"),
				SPort:     49612,
				DPort:     123,
				Direction: INCOMING,
			},
				IntraHost: true,
			},
			direction: INCOMING,
		},
	}

	for _, te := range tests {
		t.Run(te.name, func(t *testing.T) {
			conns := []ConnectionStats{te.conn}

			state := newDefaultState()
			state.determineConnectionIntraHost(slice.NewChain(conns))

			assert.Equal(t, te.direction, conns[0].Direction)
		})
	}
}

func TestClosedMergingWithAddressCollision(t *testing.T) {
	const client = "foo"

	c1 := ConnectionStats{ConnectionTuple: ConnectionTuple{
		Pid:    123,
		Type:   TCP,
		Family: AFINET,
		Source: util.AddressFromString("127.0.0.1"),
		Dest:   util.AddressFromString("127.0.0.1"),
		SPort:  1000,
		DPort:  8080,
	},
		Monotonic: StatCounters{
			SentBytes: 100,
		},
		Cookie: 1,
		IPTranslation: &IPTranslation{
			ReplSrcIP:   util.AddressFromString("1.1.1.1"),
			ReplDstIP:   util.AddressFromString("2.2.2.2"),
			ReplSrcPort: 123,
			ReplDstPort: 456,
		},
	}
	c2 := ConnectionStats{ConnectionTuple: ConnectionTuple{
		Pid:    123,
		Type:   TCP,
		Family: AFINET,
		Source: util.AddressFromString("127.0.0.1"),
		Dest:   util.AddressFromString("127.0.0.1"),
		SPort:  1000,
		DPort:  8080,
	},
		Monotonic: StatCounters{
			SentBytes: 150,
		},
		Cookie: 2,
		IPTranslation: &IPTranslation{
			ReplSrcIP:   util.AddressFromString("3.3.3.3"),
			ReplDstIP:   util.AddressFromString("4.4.4.4"),
			ReplSrcPort: 123,
			ReplDstPort: 456,
		},
	}

	t.Run("ephemeral connections", func(t *testing.T) {
		// tests the state aggregation of *ephemeral* connections that share the
		// same source/destination addresses but that differ in their NAT
		// translations. this tends to happen in high-load scenarios with a lot
		// of connection churn.
		// note that by *ephemeral* we mean connections whose entire lifecycle
		// (eg. TCP_ESTABLISHED to TCP_CLOSE) happens whithin two consecutive
		// connection checks.

		state := newDefaultState()
		state.RegisterClient(client)

		state.StoreClosedConnection(&c1)
		state.StoreClosedConnection(&c2)

		active := ConnectionStats{ConnectionTuple: ConnectionTuple{
			Pid:    123,
			Type:   TCP,
			Family: AFINET,
			Source: util.AddressFromString("127.0.0.1"),
			Dest:   util.AddressFromString("127.0.0.1"),
			SPort:  1000,
			DPort:  8080,
		},
			Monotonic: StatCounters{
				SentBytes: 150,
			},
			Cookie: 1,
			IPTranslation: &IPTranslation{
				ReplSrcIP:   util.AddressFromString("5.5.5.5"),
				ReplDstIP:   util.AddressFromString("6.6.6.6"),
				ReplSrcPort: 123,
				ReplDstPort: 456,
			},
		}

		// these two connections will be treated as distinct and won't be aggregated.
		// also pass in an active connection with the same (non-nat) tuple; this
		// should aggregated into the first closed connection c1 only
		delta := state.GetDelta(client, latestEpochTime(), []ConnectionStats{active}, nil, nil)
		connections := delta.Conns

		assert.Len(t, delta.Conns, 2)
		assert.Condition(t, func() bool {
			// assert c1 is present
			for _, c := range connections {
				if c.IPTranslation != nil && c.IPTranslation.ReplSrcIP == util.AddressFromString("1.1.1.1") {
					return c.Last.SentBytes == 150 // max(c1, active)
				}
			}
			return false
		})

		assert.Condition(t, func() bool {
			// assert c2 is present
			for _, c := range connections {
				if c.IPTranslation != nil && c.IPTranslation.ReplSrcIP == util.AddressFromString("3.3.3.3") {
					return c.Last.SentBytes == 150 // only c2
				}
			}
			return false
		})
	})

	t.Run("long-lived connection", func(t *testing.T) {
		state := newDefaultState()
		state.RegisterClient(client)

		// despite having different NAT translations these 2 connections will be
		// interpreted as one. we do this because over the lifecycle of a long-lived
		// connection the conntrack entry is looked up multiple times and may change
		// (usually from a nil to a non-nil value). this behavior stems from a
		// *limitation* in our connection tracking code and should be revisited
		// once we find a way to reliably get the NAT translation the *first*
		// time a connection is seen
		_ = state.GetDelta(client, latestEpochTime(), []ConnectionStats{c1}, nil, nil)
		c2.Cookie = c1.Cookie
		state.StoreClosedConnection(&c2)

		// assert that the value returned by the second call to `GetDelta` represents c2 - c1
		delta := state.GetDelta(client, latestEpochTime(), nil, nil, nil)
		assert.Len(t, delta.Conns, 1)
		assert.Equal(t, uint64(50), delta.Conns[0].Last.SentBytes)
	})

}

func TestConnectionRollup(t *testing.T) {
	conns := []ConnectionStats{
		{ConnectionTuple: ConnectionTuple{
			Source:    util.AddressFromString("172.29.141.26"),
			SPort:     50010,
			Family:    AFINET,
			NetNS:     4026532341,
			Pid:       28385,
			Dest:      util.AddressFromString("10.100.0.10"),
			DPort:     53,
			Type:      UDP,
			Direction: OUTGOING,
		},
			// should be rolled up with next connection
			IntraHost: false,
			IPTranslation: &IPTranslation{
				ReplDstIP:   util.AddressFromString("172.29.141.26"),
				ReplDstPort: 50010,
				ReplSrcIP:   util.AddressFromString("172.29.177.127"),
				ReplSrcPort: 53,
			},
			SPortIsEphemeral: EphemeralTrue,
			ContainerID:      struct{ Source, Dest *intern.Value }{intern.GetByString("4c66f035f6855163dcb6a9e8755b5f81c5f90088cb3938aad617d9992024394f"), nil},
			Monotonic: StatCounters{
				RecvBytes:      342,
				SentBytes:      156,
				RecvPackets:    2,
				SentPackets:    0,
				Retransmits:    0,
				TCPClosed:      0,
				TCPEstablished: 0,
			},
			Cookie:   1,
			Duration: time.Second,
			IsClosed: true,
		},
		{ConnectionTuple: ConnectionTuple{
			Source:    util.AddressFromString("172.29.141.26"),
			SPort:     49155,
			Family:    AFINET,
			NetNS:     4026532341,
			Pid:       28385,
			Dest:      util.AddressFromString("10.100.0.10"),
			DPort:     53,
			Type:      UDP,
			Direction: OUTGOING,
		},
			// should be rolled up with previous connection
			IntraHost: false,
			IPTranslation: &IPTranslation{
				ReplDstIP:   util.AddressFromString("172.29.141.26"),
				ReplDstPort: 49155,
				ReplSrcIP:   util.AddressFromString("172.29.177.127"),
				ReplSrcPort: 53,
			},
			SPortIsEphemeral: EphemeralTrue,
			ContainerID:      struct{ Source, Dest *intern.Value }{Source: intern.GetByString("4c66f035f6855163dcb6a9e8755b5f81c5f90088cb3938aad617d9992024394f")},
			Monotonic: StatCounters{
				RecvBytes:      314,
				SentBytes:      128,
				RecvPackets:    2,
				SentPackets:    0,
				Retransmits:    0,
				TCPClosed:      0,
				TCPEstablished: 0,
			},
			Cookie:   2,
			Duration: time.Second,
			IsClosed: true,
		},
		{ConnectionTuple: ConnectionTuple{
			Family:    AFINET,
			Source:    util.AddressFromString("172.29.141.26"),
			SPort:     52907,
			NetNS:     4026532341,
			Pid:       28385,
			Dest:      util.AddressFromString("10.100.0.10"),
			DPort:     53,
			Type:      UDP,
			Direction: OUTGOING,
		},
			// should be rolled up with next connection
			IntraHost: false,
			IPTranslation: &IPTranslation{
				ReplDstIP:   util.AddressFromString("172.29.141.26"),
				ReplDstPort: 52907,
				ReplSrcIP:   util.AddressFromString("172.29.151.242"),
				ReplSrcPort: 53,
			},
			SPortIsEphemeral: EphemeralTrue,
			ContainerID:      struct{ Source, Dest *intern.Value }{Source: intern.GetByString("4c66f035f6855163dcb6a9e8755b5f81c5f90088cb3938aad617d9992024394f")},
			Monotonic: StatCounters{
				RecvBytes:      306,
				SentBytes:      120,
				RecvPackets:    2,
				SentPackets:    0,
				Retransmits:    0,
				TCPClosed:      0,
				TCPEstablished: 0,
			},
			Cookie:   3,
			Duration: time.Second,
			IsClosed: true,
		},
		{ConnectionTuple: ConnectionTuple{
			Family:    AFINET,
			Source:    util.AddressFromString("172.29.141.26"),
			SPort:     52904,
			NetNS:     4026532341,
			Pid:       28385,
			Dest:      util.AddressFromString("10.100.0.10"),
			DPort:     53,
			Type:      UDP,
			Direction: OUTGOING,
		},
			// should be rolled up with previous connection
			IntraHost: false,
			IPTranslation: &IPTranslation{
				ReplDstIP:   util.AddressFromString("172.29.141.26"),
				ReplDstPort: 52904,
				ReplSrcIP:   util.AddressFromString("172.29.151.242"),
				ReplSrcPort: 53,
			},
			SPortIsEphemeral: EphemeralTrue,
			ContainerID:      struct{ Source, Dest *intern.Value }{Source: intern.GetByString("4c66f035f6855163dcb6a9e8755b5f81c5f90088cb3938aad617d9992024394f")},
			Monotonic: StatCounters{
				RecvBytes:      288,
				SentBytes:      118,
				RecvPackets:    2,
				SentPackets:    0,
				Retransmits:    0,
				TCPClosed:      0,
				TCPEstablished: 0,
			},
			Cookie:   4,
			Duration: time.Second,
			IsClosed: true,
		},
		{ConnectionTuple: ConnectionTuple{
			Family:    AFINET,
			Source:    util.AddressFromString("172.29.141.26"),
			SPort:     37240,
			NetNS:     4026532341,
			Pid:       28385,
			Dest:      util.AddressFromString("10.100.0.10"),
			DPort:     53,
			Type:      UDP,
			Direction: OUTGOING,
		},
			// this should not be rolled up as the duration is > 2 mins
			IntraHost: false,
			IPTranslation: &IPTranslation{
				ReplDstIP:   util.AddressFromString("172.29.141.26"),
				ReplDstPort: 37240,
				ReplSrcIP:   util.AddressFromString("172.29.151.242"),
				ReplSrcPort: 53,
			},
			SPortIsEphemeral: EphemeralTrue,
			ContainerID:      struct{ Source, Dest *intern.Value }{Source: intern.GetByString("4c66f035f6855163dcb6a9e8755b5f81c5f90088cb3938aad617d9992024394f")},
			Monotonic: StatCounters{
				RecvBytes:      594,
				SentBytes:      92,
				RecvPackets:    2,
				SentPackets:    0,
				Retransmits:    0,
				TCPClosed:      0,
				TCPEstablished: 0,
			},
			Cookie:   5,
			Duration: 3 * time.Minute,
			IsClosed: true,
		},
		{ConnectionTuple: ConnectionTuple{
			Pid:       5652,
			Source:    util.AddressFromString("172.29.160.125"),
			SPort:     8443,
			Dest:      util.AddressFromString("172.29.166.243"),
			DPort:     38633,
			Family:    AFINET,
			Type:      TCP,
			NetNS:     4026531992,
			Direction: INCOMING,
		},
			ContainerID:      struct{ Source, Dest *intern.Value }{Source: intern.GetByString("403ca32ba9b1c3955ba79a84039c9de34d81c83aa3a27ece70b19b3df84c9460")},
			SPortIsEphemeral: EphemeralFalse,
			Monotonic: StatCounters{
				SentBytes:      0,
				RecvBytes:      306,
				Retransmits:    0,
				SentPackets:    1,
				RecvPackets:    3,
				TCPEstablished: 1,
			},
			RTT:       262,
			RTTVar:    131,
			IntraHost: false,
			Cookie:    6,
			Duration:  time.Second,
			IsClosed:  true,
		},
		{ConnectionTuple: ConnectionTuple{
			Pid:       5652,
			Source:    util.AddressFromString("172.29.160.125"),
			SPort:     8443,
			Dest:      util.AddressFromString("172.29.154.189"),
			DPort:     60509,
			Family:    AFINET,
			Type:      TCP,
			NetNS:     4026531992,
			Direction: INCOMING,
		},
			ContainerID:      struct{ Source, Dest *intern.Value }{Source: intern.GetByString("403ca32ba9b1c3955ba79a84039c9de34d81c83aa3a27ece70b19b3df84c9460")},
			SPortIsEphemeral: EphemeralFalse,
			Monotonic: StatCounters{
				SentBytes:      0,
				RecvBytes:      306,
				Retransmits:    0,
				SentPackets:    1,
				RecvPackets:    3,
				TCPEstablished: 1,
			},
			RTT:       254,
			RTTVar:    127,
			IntraHost: false,
			Cookie:    7,
			Duration:  time.Second,
			IsClosed:  true,
		},
		{ConnectionTuple: ConnectionTuple{
			Pid:       5652,
			Source:    util.AddressFromString("172.29.160.125"),
			SPort:     8443,
			Dest:      util.AddressFromString("172.29.166.243"),
			DPort:     34715,
			Family:    AFINET,
			Type:      TCP,
			NetNS:     4026531992,
			Direction: INCOMING,
		},
			ContainerID:      struct{ Source, Dest *intern.Value }{Source: intern.GetByString("403ca32ba9b1c3955ba79a84039c9de34d81c83aa3a27ece70b19b3df84c9460")},
			SPortIsEphemeral: EphemeralFalse,
			Monotonic: StatCounters{
				SentBytes:      2392,
				RecvBytes:      670,
				Retransmits:    0,
				SentPackets:    7,
				RecvPackets:    8,
				TCPEstablished: 1,
			},
			RTT:       250,
			RTTVar:    66,
			IntraHost: false,
			Cookie:    8,
			Duration:  time.Second,
			IsClosed:  true,
		},
	}

	ns := newDefaultState()
	ns.enableConnectionRollup = true
	ns.processEventConsumerEnabled = true
	ns.RegisterClient("foo")
	delta := ns.GetDelta("foo", 0, conns, nil, nil)
	// should have 5 connections
	assert.Len(t, delta.Conns, 5)

	findConnections := func(conns []ConnectionStats, _laddr, _raddr string) []ConnectionStats {
		laddr, err := netip.ParseAddrPort(_laddr)
		require.NoError(t, err, "could not parse laddr addr port")
		raddr, err := netip.ParseAddrPort(_raddr)
		require.NoError(t, err, "could not parse raddr addr port")
		var found []ConnectionStats
		for _, c := range conns {
			if c.Source.Addr == laddr.Addr() &&
				c.SPort == laddr.Port() &&
				c.Dest.Addr == raddr.Addr() &&
				c.DPort == raddr.Port() {
				found = append(found, c)
			}
		}

		return found
	}

	found := findConnections(conns, "172.29.141.26:37240", "10.100.0.10:53")
	require.Len(t, found, 1)
	c := found[0]
	assert.NotNil(t, c.IPTranslation, "ip translation was nil")
	assert.Equal(t, "172.29.141.26", c.IPTranslation.ReplDstIP.String())
	assert.Equal(t, uint16(37240), c.IPTranslation.ReplDstPort)
	assert.Equal(t, "172.29.151.242", c.IPTranslation.ReplSrcIP.String())
	assert.Equal(t, uint16(53), c.IPTranslation.ReplSrcPort)
	assert.Equal(t, StatCounters{
		RecvBytes:      594,
		SentBytes:      92,
		RecvPackets:    2,
		SentPackets:    0,
		Retransmits:    0,
		TCPClosed:      0,
		TCPEstablished: 0,
	}, c.Monotonic)
	assert.Equal(t, uint32(28385), c.Pid)

	found = findConnections(conns, "172.29.141.26:0", "10.100.0.10:53")
	require.Len(t, found, 2)
	c = found[0]
	assert.NotNil(t, c.IPTranslation, "ip translation was nil")
	assert.Equal(t, "172.29.141.26", c.IPTranslation.ReplDstIP.String())
	assert.Equal(t, uint16(0), c.IPTranslation.ReplDstPort)
	assert.Equal(t, "172.29.177.127", c.IPTranslation.ReplSrcIP.String())
	assert.Equal(t, uint16(53), c.IPTranslation.ReplSrcPort)
	assert.Equal(t, StatCounters{
		RecvBytes:      314 + 342,
		SentBytes:      156 + 128,
		RecvPackets:    2 + 2,
		SentPackets:    0,
		Retransmits:    0,
		TCPClosed:      0,
		TCPEstablished: 0,
	}, c.Monotonic)
	assert.Equal(t, uint32(28385), c.Pid)

	c = found[1]
	assert.NotNil(t, c.IPTranslation, "ip translation was nil")
	assert.Equal(t, "172.29.141.26", c.IPTranslation.ReplDstIP.String())
	assert.Equal(t, uint16(0), c.IPTranslation.ReplDstPort)
	assert.Equal(t, "172.29.151.242", c.IPTranslation.ReplSrcIP.String())
	assert.Equal(t, uint16(53), c.IPTranslation.ReplSrcPort)
	assert.Equal(t, StatCounters{
		RecvBytes:      306 + 288,
		SentBytes:      120 + 118,
		RecvPackets:    2 + 2,
		SentPackets:    0,
		Retransmits:    0,
		TCPClosed:      0,
		TCPEstablished: 0,
	}, c.Monotonic)
	assert.Equal(t, uint32(28385), c.Pid)

	found = findConnections(conns, "172.29.160.125:8443", "172.29.166.243:0")
	require.Len(t, found, 1)
	c = found[0]
	assert.Nil(t, c.IPTranslation, "ip translation was nil")
	assert.Equal(t, StatCounters{
		RecvBytes:      306 + 670,
		SentBytes:      0 + 2392,
		RecvPackets:    3 + 8,
		SentPackets:    1 + 7,
		Retransmits:    0,
		TCPClosed:      0,
		TCPEstablished: 1 + 1,
	}, c.Monotonic)
	assert.Equal(t, uint32(5652), c.Pid)

	found = findConnections(conns, "172.29.160.125:8443", "172.29.166.243:34715")
	require.Len(t, found, 1)
	c = found[0]
	assert.Nil(t, c.IPTranslation, "ip translation was nil")
	assert.Equal(t, StatCounters{
		SentBytes:      2392,
		RecvBytes:      670,
		Retransmits:    0,
		SentPackets:    7,
		RecvPackets:    8,
		TCPEstablished: 1,
	}, c.Monotonic)
	assert.Equal(t, uint32(5652), c.Pid)
}

func TestConnectionRollupTLSTags(t *testing.T) {
	tls13 := tls.Tags{ChosenVersion: 0x0304, CipherSuite: 0x1301, OfferedVersions: tls.OfferedTLSVersion12 | tls.OfferedTLSVersion13}
	tls12 := tls.Tags{ChosenVersion: 0x0303, CipherSuite: 0xC02F, OfferedVersions: tls.OfferedTLSVersion12}
	// Only the offered versions of the TLS 1.3 handshake
	tls13ClientHelloOnly := tls.Tags{OfferedVersions: tls13.OfferedVersions}

	conn := func(sport uint16, cookie StatCookie, tags tls.Tags) ConnectionStats {
		return ConnectionStats{
			ConnectionTuple: ConnectionTuple{
				Source:    util.AddressFromString("10.0.0.1"),
				SPort:     sport,
				Dest:      util.AddressFromString("10.0.0.2"),
				DPort:     443,
				Family:    AFINET,
				Type:      TCP,
				Direction: OUTGOING,
			},
			SPortIsEphemeral: EphemeralTrue,
			Monotonic:        StatCounters{SentBytes: 100, RecvBytes: 200},
			TLSTags:          tags,
			Cookie:           cookie,
			Duration:         time.Second,
			IsClosed:         true,
		}
	}

	conns := []ConnectionStats{
		conn(50000, 1, tls13),
		conn(50001, 2, tls12),
		conn(50002, 3, tls13),
		conn(50003, 4, tls.Tags{}),
		conn(50004, 5, tls13ClientHelloOnly),
		conn(50005, 6, tls12),
	}

	ns := newDefaultState()
	ns.enableConnectionRollup = true
	ns.RegisterClient("foo")
	delta := ns.GetDelta("foo", 0, conns, nil, nil)

	byTags := make(map[tls.Tags]ConnectionStats)
	for _, c := range delta.Conns {
		_, dup := byTags[c.TLSTags]
		require.False(t, dup, "two aggregated connections with tags %v", c.TLSTags)
		byTags[c.TLSTags] = c
	}
	require.Len(t, byTags, 3, "connections: %v", delta.Conns)

	// The connection without tags joins the first one it can
	assert.Equal(t, uint64(300), byTags[tls13].Monotonic.SentBytes)
	assert.Equal(t, uint16(0), byTags[tls13].SPort)
	assert.Equal(t, uint64(200), byTags[tls12].Monotonic.SentBytes)
	assert.Equal(t, uint16(0), byTags[tls12].SPort)
	assert.Equal(t, uint64(100), byTags[tls13ClientHelloOnly].Monotonic.SentBytes)
	assert.Equal(t, uint16(50004), byTags[tls13ClientHelloOnly].SPort)
}

func TestConnectionRollupCertInfo(t *testing.T) {
	certA := unique.Make(CertInfo{SerialNumber: "0a"})
	certB := unique.Make(CertInfo{SerialNumber: "0b"})
	peer := unique.Make(CertInfo{SerialNumber: "0c"})
	otherPeer := unique.Make(CertInfo{SerialNumber: "0d"})

	conn := func(sport uint16, cookie StatCookie, cert, peerCert unique.Handle[CertInfo]) ConnectionStats {
		return ConnectionStats{
			ConnectionTuple: ConnectionTuple{
				Source:    util.AddressFromString("10.0.0.1"),
				SPort:     sport,
				Dest:      util.AddressFromString("10.0.0.2"),
				DPort:     443,
				Family:    AFINET,
				Type:      TCP,
				Direction: OUTGOING,
			},
			SPortIsEphemeral: EphemeralTrue,
			Monotonic:        StatCounters{SentBytes: 100, RecvBytes: 200},
			CertInfo:         cert,
			PeerCertInfo:     peerCert,
			Cookie:           cookie,
			Duration:         time.Second,
			IsClosed:         true,
		}
	}

	none := unique.Handle[CertInfo]{}
	conns := []ConnectionStats{
		// the first connection has no certificate: it takes the ones of the connection merged into it
		conn(50000, 1, none, none),
		conn(50001, 2, certA, peer),
		conn(50002, 3, certB, none),
		conn(50003, 4, certA, none),
		// same local certificate, different peer certificate: kept apart
		conn(50004, 5, certA, otherPeer),
	}

	ns := newDefaultState()
	ns.enableConnectionRollup = true
	ns.RegisterClient("foo")
	delta := ns.GetDelta("foo", 0, conns, nil, nil)

	type certs struct{ local, peer unique.Handle[CertInfo] }
	byCerts := make(map[certs]ConnectionStats)
	for _, c := range delta.Conns {
		k := certs{c.CertInfo, c.PeerCertInfo}
		_, dup := byCerts[k]
		require.False(t, dup, "two aggregated connections with certificates %v", k)
		byCerts[k] = c
	}
	require.Len(t, byCerts, 3, "connections: %v", delta.Conns)

	merged := byCerts[certs{certA, peer}]
	assert.Equal(t, uint64(300), merged.Monotonic.SentBytes)
	assert.Equal(t, uint16(0), merged.SPort)
	alone := byCerts[certs{certB, none}]
	assert.Equal(t, uint64(100), alone.Monotonic.SentBytes)
	assert.Equal(t, uint16(50002), alone.SPort)
	otherPeerConn := byCerts[certs{certA, otherPeer}]
	assert.Equal(t, uint64(100), otherPeerConn.Monotonic.SentBytes)
	assert.Equal(t, uint16(50004), otherPeerConn.SPort)
}

func TestConnectionRollupPreexistingTLS(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("pre-existing TLS connections are not tagged on Windows")
	}
	tls12 := tls.Tags{ChosenVersion: 0x0303, CipherSuite: 0xC02F, OfferedVersions: tls.OfferedTLSVersion12}

	conn := func(sport uint16, cookie StatCookie, established uint16, encryption protocols.ProtocolType, tags tls.Tags) ConnectionStats {
		return ConnectionStats{
			ConnectionTuple: ConnectionTuple{
				Source:    util.AddressFromString("10.0.0.1"),
				SPort:     sport,
				Dest:      util.AddressFromString("10.0.0.2"),
				DPort:     443,
				Family:    AFINET,
				Type:      TCP,
				Direction: OUTGOING,
			},
			SPortIsEphemeral: EphemeralTrue,
			Monotonic:        StatCounters{SentBytes: 100, TCPEstablished: established},
			ProtocolStack:    protocols.Stack{Encryption: encryption},
			TLSTags:          tags,
			Cookie:           cookie,
			Duration:         time.Second,
			IsClosed:         true,
		}
	}

	rollup := func(conns ...ConnectionStats) []ConnectionStats {
		ns := newDefaultState()
		ns.enableConnectionRollup = true
		ns.RegisterClient("foo")
		return ns.GetDelta("foo", 0, conns, nil, nil).Conns
	}

	t.Run("pre-existing apart from observed", func(t *testing.T) {
		got := rollup(
			conn(50000, 1, 1, protocols.TLS, tls12),
			conn(50001, 2, 0, protocols.TLS, tls.Tags{}),
			conn(50002, 3, 0, protocols.TLS, tls.Tags{ChosenVersion: 0x0301}),
			// a new TLS connection whose handshake has not been parsed yet
			conn(50003, 4, 1, protocols.TLS, tls.Tags{}),
			// non-TLS connections are not pre-existing TLS, so they join the observed group
			conn(50004, 5, 1, protocols.Unknown, tls.Tags{}),
			conn(50005, 6, 0, protocols.Unknown, tls.Tags{}),
		)
		require.Len(t, got, 2, "connections: %v", got)
		for _, c := range got {
			require.Equal(t, protocols.TLS, c.ProtocolStack.Encryption)
			if c.IsPreexistingTLS(c.StaticTags) {
				assert.Equal(t, uint64(200), c.Monotonic.SentBytes, "pre-existing group")
				assert.Equal(t, tls.Tags{ChosenVersion: 0x0301}, c.TLSTags)
			} else {
				assert.Equal(t, uint64(400), c.Monotonic.SentBytes, "observed group")
				assert.Equal(t, tls12, c.TLSTags)
			}
		}
	})

	t.Run("handshake tags without established", func(t *testing.T) {
		// a connection first seen mid-handshake has handshake tags but no TCPEstablished;
		// merging it into a pre-existing one would drop the tag of the latter
		got := rollup(
			conn(50000, 1, 0, protocols.TLS, tls.Tags{}),
			conn(50001, 2, 0, protocols.TLS, tls12),
		)
		require.Len(t, got, 2, "connections: %v", got)
	})

	t.Run("resumed after eviction", func(t *testing.T) {
		resumed := conn(50001, 2, 0, protocols.TLS, tls.Tags{})
		resumed.HandshakeObserved = true
		got := rollup(conn(50000, 1, 0, protocols.TLS, tls.Tags{}), resumed)
		require.Len(t, got, 2, "connections: %v", got)

		// a non-TLS member first in the group must not make the resumed one pre-existing
		got = rollup(conn(50000, 1, 0, protocols.Unknown, tls.Tags{}), resumed)
		require.Len(t, got, 1, "connections: %v", got)
		assert.False(t, got[0].IsPreexistingTLS(got[0].StaticTags))
	})

	t.Run("unknown encryption", func(t *testing.T) {
		// USM TLS library tags are added at encoding time, after rollup, so two connections without
		// TLS encryption roll up even when only one was seen established; the aggregate is not tagged
		got := rollup(
			conn(50000, 1, 0, protocols.Unknown, tls.Tags{}),
			conn(50001, 2, 1, protocols.Unknown, tls.Tags{}),
		)
		require.Len(t, got, 1, "connections: %v", got)
		assert.NotZero(t, got[0].Monotonic.TCPEstablished)
	})
}

func TestFilterConnections(t *testing.T) {
	t.Run("filter", func(t *testing.T) {
		var conns []ConnectionStats
		for i := 0; i < 100; i++ {
			conns = append(conns, ConnectionStats{Monotonic: StatCounters{SentBytes: uint64(i)}})
		}

		var kept []ConnectionStats
		conns = filterConnections(conns, func(c *ConnectionStats) bool {
			if rand.Int()%2 == 0 {
				// keep
				kept = append(kept, *c)
				return true
			}

			return false
		})

		require.Len(t, kept, len(conns))
		for i := 0; i < len(kept); i++ {
			assert.Equal(t, kept[i], conns[i])
			assert.Equal(t, &kept[i], &conns[i])
		}
	})

	t.Run("stable pointer", func(t *testing.T) {
		var conns []ConnectionStats
		for i := 0; i < 100; i++ {
			conns = append(conns, ConnectionStats{Monotonic: StatCounters{SentBytes: uint64(i)}})
		}

		var kept []ConnectionStats
		var keptPtrs []*ConnectionStats
		conns = filterConnections(conns, func(c *ConnectionStats) bool {
			if rand.Int()%2 == 0 {
				// keep
				kept = append(kept, *c)
				keptPtrs = append(keptPtrs, c)
				return true
			}

			return false
		})

		for i := 0; i < len(keptPtrs); i++ {
			assert.Equal(t, *keptPtrs[i], kept[i])
			assert.Equal(t, keptPtrs[i], &conns[i])
			assert.Equal(t, kept[i], conns[i])
		}
	})
}

func TestDNSPIDCollision(t *testing.T) {
	conns := []ConnectionStats{
		{ConnectionTuple: ConnectionTuple{
			Source:    util.AddressFromString("10.1.1.1"),
			Dest:      util.AddressFromString("8.8.8.8"),
			Pid:       1,
			SPort:     1000,
			DPort:     53,
			Type:      UDP,
			Family:    AFINET,
			Direction: LOCAL,
		},
			Cookie: 1,
			Monotonic: StatCounters{
				RecvBytes: 2,
			},
		},
		{ConnectionTuple: ConnectionTuple{
			Source:    util.AddressFromString("10.1.1.1"),
			Dest:      util.AddressFromString("8.8.8.8"),
			Pid:       2,
			SPort:     1000,
			DPort:     53,
			Type:      UDP,
			Family:    AFINET,
			Direction: LOCAL,
		},
			Cookie: 2,
			Monotonic: StatCounters{
				RecvBytes: 2,
			},
		},
	}

	dnsStats := dns.StatsByKeyByNameByType{
		dns.Key{
			ClientIP:   util.AddressFromString("10.1.1.1"),
			ServerIP:   util.AddressFromString("8.8.8.8"),
			ClientPort: uint16(1000),
			Protocol:   syscall.IPPROTO_UDP,
		}: map[dns.Hostname]map[dns.QueryType]dns.Stats{
			dns.ToHostname("foo.com"): {
				dns.TypeA: {
					Timeouts:          0,
					SuccessLatencySum: 0,
					FailureLatencySum: 0,
					CountByRcode:      map[uint32]uint32{0: 1},
				},
			},
		},
	}

	pkgconfigsetup.SystemProbe().SetInTest("system_probe_config.collect_dns_domains", true)
	pkgconfigsetup.SystemProbe().SetInTest("network_config.enable_dns_by_querytype", false)

	state := newDefaultState()
	state.RegisterClient("foo")
	delta := state.GetDelta("foo", 0, conns, dnsStats, nil)

	// Only the first connection should be bound to DNS stats in the context of a PID collision
	assert.NotEmpty(t, delta.Conns[0].DNSStats, "dns stats should not be empty")
	assert.Empty(t, delta.Conns[1].DNSStats, "dns stats should not be empty")
}

func generateRandConnections(n int) []ConnectionStats {
	cs := make([]ConnectionStats, 0, n)
	for i := 0; i < n; i++ {
		cs = append(cs, ConnectionStats{ConnectionTuple: ConnectionTuple{
			Pid:    123,
			Type:   TCP,
			Family: AFINET,
			Source: util.AddressFromString("127.0.0.1"),
			Dest:   util.AddressFromString("127.0.0.1"),
			SPort:  uint16(rand.Intn(math.MaxUint16)),
			DPort:  uint16(rand.Intn(math.MaxUint16)),
		},
			Monotonic: StatCounters{
				RecvBytes:   rand.Uint64(),
				SentBytes:   rand.Uint64(),
				Retransmits: rand.Uint32(),
			},
		})
	}
	return cs
}

var latestTime atomic.Uint64

func latestEpochTime() uint64 {
	return latestTime.Inc()
}

func newDefaultState() *networkState {
	// Using values from ebpf.NewConfig()
	return NewState(nil, 2*time.Minute, 50000, 75000, 75000, 7500, 7500, 7500, 7500, false, false, []int{53}).(*networkState)
}

func getIPProtocol(nt ConnectionType) uint8 {
	switch nt {
	case TCP:
		return syscall.IPPROTO_TCP
	case UDP:
		return syscall.IPPROTO_UDP
	default:
		panic("unknown connection type")
	}
}

func TestResetEmptyStartInvariant(t *testing.T) {
	// This test protects against the removal of c.closed.emptyStart = 0 in the Reset() method.
	// Without this line, the closedConnections data structure would violate its invariant
	// that empty connections are stored at the end of the slice.

	clientID := "test-client"
	state := newDefaultState()
	state.maxClosedConns = 10
	state.RegisterClient(clientID)

	// Create a non-empty connection
	nonEmptyConn := ConnectionStats{
		ConnectionTuple: ConnectionTuple{
			Pid:    123,
			Type:   TCP,
			Family: AFINET,
			Source: util.AddressFromString("127.0.0.1"),
			Dest:   util.AddressFromString("127.0.0.1"),
			SPort:  31890,
			DPort:  80,
		},
		Monotonic: StatCounters{
			SentBytes:   100,
			RecvBytes:   50,
			Retransmits: 1,
		},
		Cookie: 1,
	}

	// Create an empty connection
	emptyConn := ConnectionStats{
		Cookie: 2,
	}

	// Store connections to establish the data structure with emptyStart > 0
	state.storeClosedConnection(&nonEmptyConn)
	state.storeClosedConnection(&emptyConn)

	// Verify initial state: non-empty connection should be at index 0, empty at index 1
	client := state.clients[clientID]
	require.Len(t, client.closed.conns, 2)
	assert.Equal(t, nonEmptyConn, client.closed.conns[0])
	assert.Equal(t, emptyConn, client.closed.conns[1])
	assert.Equal(t, 1, client.closed.emptyStart) // emptyStart should be 1

	// Call GetDelta which will trigger Reset() via defer
	state.GetDelta(clientID, latestEpochTime(), nil, nil, nil)

	// After Reset(), the slice should be empty and emptyStart should be 0
	assert.Len(t, client.closed.conns, 0)
	assert.Equal(t, 0, client.closed.emptyStart)

	// Now test the critical scenario: if emptyStart wasn't reset to 0,
	// the next operations would violate the data structure invariant

	// First, store an empty connection - this should go to index 0
	newEmptyConn := ConnectionStats{Cookie: 3}
	state.storeClosedConnection(&newEmptyConn)

	// Then store a non-empty connection - this should also go to index 0, moving empty to index 1
	newNonEmptyConn := ConnectionStats{
		ConnectionTuple: ConnectionTuple{
			Pid:    124,
			Type:   TCP,
			Family: AFINET,
			Source: util.AddressFromString("127.0.0.1"),
			Dest:   util.AddressFromString("127.0.0.1"),
			SPort:  31891,
			DPort:  80,
		},
		Monotonic: StatCounters{
			SentBytes: 200,
		},
		Cookie: 4,
	}
	state.storeClosedConnection(&newNonEmptyConn)

	// Verify the invariant is maintained: non-empty connections first, then empty connections
	require.Len(t, client.closed.conns, 2)
	assert.Equal(t, newNonEmptyConn, client.closed.conns[0], "Non-empty connection should be at index 0")
	assert.Equal(t, newEmptyConn, client.closed.conns[1], "Empty connection should be at index 1")
	assert.Equal(t, 1, client.closed.emptyStart, "emptyStart should be 1 after storing one non-empty connection")

	// Test that the byCookie map is consistent
	assert.Equal(t, 0, client.closed.byCookie[newNonEmptyConn.Cookie])
	assert.Equal(t, 1, client.closed.byCookie[newEmptyConn.Cookie])

	// Additional verification: store another non-empty connection and verify it doesn't break the invariant
	anotherNonEmptyConn := ConnectionStats{
		ConnectionTuple: ConnectionTuple{
			Pid:    125,
			Type:   TCP,
			Family: AFINET,
			Source: util.AddressFromString("127.0.0.1"),
			Dest:   util.AddressFromString("127.0.0.1"),
			SPort:  31892,
			DPort:  80,
		},
		Monotonic: StatCounters{
			SentBytes: 300,
		},
		Cookie: 5,
	}
	state.storeClosedConnection(&anotherNonEmptyConn)

	require.Len(t, client.closed.conns, 3)
	assert.Equal(t, newNonEmptyConn, client.closed.conns[0], "First non-empty connection should remain at index 0")
	assert.Equal(t, anotherNonEmptyConn, client.closed.conns[1], "Second non-empty connection should be at index 1")
	assert.Equal(t, newEmptyConn, client.closed.conns[2], "Empty connection should be moved to index 2")
	assert.Equal(t, 2, client.closed.emptyStart, "emptyStart should be 2 after storing two non-empty connections")
}

func TestClosedConnectionRetryBeforeLocalResolution(t *testing.T) {
	// rollups and process events on, so GetDelta resolves local destination containers
	ns := NewState(nil, 2*time.Minute, 50000, 75000, 75000, 7500, 7500, 7500, 7500, true, true, []int{53}).(*networkState)

	clientCID := intern.GetByString("client")
	var retried []uint32
	ns.SetClosedConnectionRetry(func(c *ConnectionStats) {
		retried = append(retried, c.Pid)
		if c.Pid == 1 {
			c.ContainerID.Source = clientCID
		}
	})
	ns.RegisterClient("foo")

	// the client's socket closed before its process was known
	ns.StoreClosedConnection(&ConnectionStats{
		ConnectionTuple: ConnectionTuple{
			Source:    util.AddressFromString("10.0.0.1"),
			Dest:      util.AddressFromString("10.0.0.2"),
			SPort:     40000,
			DPort:     8080,
			Pid:       1,
			Type:      TCP,
			Family:    AFINET,
			Direction: OUTGOING,
		},
		Monotonic: StatCounters{SentBytes: 1},
		Cookie:    1,
		IsClosed:  true,
	})
	// a closed connection that already has a container is not retried
	ns.StoreClosedConnection(&ConnectionStats{
		ConnectionTuple: ConnectionTuple{
			Source:    util.AddressFromString("10.0.0.3"),
			Dest:      util.AddressFromString("10.0.0.4"),
			SPort:     40001,
			DPort:     8080,
			Pid:       2,
			Type:      TCP,
			Family:    AFINET,
			Direction: OUTGOING,
		},
		ContainerID: struct{ Source, Dest *intern.Value }{Source: intern.GetByString("other")},
		Monotonic:   StatCounters{SentBytes: 1},
		Cookie:      2,
		IsClosed:    true,
	})
	server := ConnectionStats{
		ConnectionTuple: ConnectionTuple{
			Source:    util.AddressFromString("10.0.0.2"),
			Dest:      util.AddressFromString("10.0.0.1"),
			SPort:     8080,
			DPort:     40000,
			Pid:       3,
			Type:      TCP,
			Family:    AFINET,
			Direction: INCOMING,
		},
		ContainerID: struct{ Source, Dest *intern.Value }{Source: intern.GetByString("server")},
		Monotonic:   StatCounters{RecvBytes: 1},
		Cookie:      3,
	}

	delta := ns.GetDelta("foo", latestEpochTime(), []ConnectionStats{server}, nil, nil)

	assert.Equal(t, []uint32{1}, retried)
	var found bool
	for _, c := range delta.Conns {
		switch c.Pid {
		case 1:
			assert.Equal(t, clientCID, c.ContainerID.Source)
		case 3:
			found = true
			// local resolution saw the container the retry set on the client's connection
			assert.Equal(t, clientCID, c.ContainerID.Dest)
		}
	}
	assert.True(t, found, "server connection missing from the delta")
}
