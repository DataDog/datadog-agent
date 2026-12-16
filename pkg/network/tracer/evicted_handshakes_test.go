// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && bpf

package tracer

import (
	"runtime"
	"testing"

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

func TestEvictedHandshakes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("pre-existing TLS connections are not tagged on Windows")
	}
	tls12 := tls.Tags{ChosenVersion: 0x0303, CipherSuite: 0xC02F, OfferedVersions: tls.OfferedTLSVersion12}

	t.Run("evict then resume", func(t *testing.T) {
		e, err := newEvictedHandshakes(16)
		require.NoError(t, err)

		observed := evictionTestConn(50000, 1, tls12)
		observed.Direction = network.OUTGOING
		e.evicted(&observed)

		// the recreated stats have neither TCPEstablished nor handshake tags
		resumed := evictionTestConn(50000, 0, tls.Tags{})
		require.True(t, resumed.IsPreexistingTLS(0))
		e.mark(&resumed)
		assert.True(t, resumed.HandshakeSeenBeforeEviction)
		assert.False(t, resumed.IsPreexistingTLS(0))

		// it stays flagged in later intervals and after another eviction
		again := evictionTestConn(50000, 0, tls.Tags{})
		e.evicted(&again)
		e.mark(&again)
		assert.True(t, again.HandshakeSeenBeforeEviction)

		// its final stats are flagged, then the tuple is forgotten
		final := evictionTestConn(50000, 0, tls.Tags{})
		final.IsClosed = true
		e.closed(&final)
		assert.True(t, final.HandshakeSeenBeforeEviction)
		reused := evictionTestConn(50000, 0, tls.Tags{})
		e.mark(&reused)
		assert.False(t, reused.HandshakeSeenBeforeEviction)
	})

	t.Run("evicted by handshake tags only", func(t *testing.T) {
		e, err := newEvictedHandshakes(16)
		require.NoError(t, err)
		midHandshake := evictionTestConn(50000, 0, tls12)
		e.evicted(&midHandshake)
		resumed := evictionTestConn(50000, 0, tls.Tags{})
		e.mark(&resumed)
		assert.True(t, resumed.HandshakeSeenBeforeEviction)
	})

	t.Run("pre-existing stays pre-existing", func(t *testing.T) {
		e, err := newEvictedHandshakes(16)
		require.NoError(t, err)
		pre := evictionTestConn(50000, 0, tls.Tags{})
		e.evicted(&pre)
		resumed := evictionTestConn(50000, 0, tls.Tags{})
		e.mark(&resumed)
		assert.False(t, resumed.HandshakeSeenBeforeEviction)
		assert.True(t, resumed.IsPreexistingTLS(0))
	})

	t.Run("other tuple", func(t *testing.T) {
		e, err := newEvictedHandshakes(16)
		require.NoError(t, err)
		observed := evictionTestConn(50000, 1, tls12)
		e.evicted(&observed)
		other := evictionTestConn(50001, 0, tls.Tags{})
		e.mark(&other)
		assert.False(t, other.HandshakeSeenBeforeEviction)
	})
}
