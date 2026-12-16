// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && bpf

package ssluprobes

import (
	"testing"
	"time"
	"unsafe"

	"github.com/cilium/ebpf"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	netebpf "github.com/DataDog/datadog-agent/pkg/network/ebpf"
)

// SSL addresses are only unique per process, so the handshake key carries the TGID, packed into
// the 16 bytes the key had without it.
func TestHandshakeKeyIncludesTGID(t *testing.T) {
	var key netebpf.SSLHandshakeKey
	assert.EqualValues(t, 16, unsafe.Sizeof(key))
	assert.EqualValues(t, 0, unsafe.Offsetof(key.Ctx))
	assert.EqualValues(t, 8, unsafe.Offsetof(key.Tgid))
	assert.EqualValues(t, 12, unsafe.Offsetof(key.Side))

	a := netebpf.SSLHandshakeKey{Ctx: 0x7f0000001000, Tgid: 100, Side: 0}
	b := a
	b.Tgid = 101
	assert.NotEqual(t, a, b, "workers with an SSL at the same address must not share a key")
}

func TestHandshakeStateExpired(t *testing.T) {
	const ttl = time.Second
	now := int64(100 * time.Second)
	state := func(age time.Duration, reported, published uint8) netebpf.SSLHandshakeState {
		var s netebpf.SSLHandshakeState
		s.Item.Timestamp = uint64(now - age.Nanoseconds())
		s.Reported = reported
		s.Published = published
		return s
	}

	tests := []struct {
		name    string
		state   netebpf.SSLHandshakeState
		expired bool
	}{
		{"new", state(500*time.Millisecond, 0, 0), false},
		{"idle past ttl", state(2*time.Second, 0, 0), true},
		{"published, not reported, idle past ttl", state(2*time.Second, 0, 1), true},
		// the call that sent the flight still blocks: the cleaner publishes the flight as it removes it
		{"reported, not published, within ttl", state(500*time.Millisecond, 1, 0), false},
		{"reported, not published, idle past ttl", state(2*time.Second, 1, 0), true},
		{"no timestamp", netebpf.SSLHandshakeState{}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expired, handshakeStateExpired(now, tt.state, ttl))
		})
	}
}

func TestPublishExpiredHandshakeState(t *testing.T) {
	const now = int64(100 * time.Second)
	newMaps := func(t *testing.T) (*ebpf.Map, *ebpf.Map) {
		certInfo, err := ebpf.NewMap(&ebpf.MapSpec{Type: ebpf.Hash, KeySize: 8, ValueSize: uint32(unsafe.Sizeof(netebpf.CertItem{})), MaxEntries: 4})
		require.NoError(t, err)
		t.Cleanup(func() { certInfo.Close() })
		lastSeen, err := ebpf.NewMap(&ebpf.MapSpec{Type: ebpf.Hash, KeySize: 8, ValueSize: 8, MaxEntries: 4})
		require.NoError(t, err)
		t.Cleanup(func() { lastSeen.Close() })
		return certInfo, lastSeen
	}
	// state is a reported, unpublished flight of id with the given chain depth
	state := func(depth uint8) netebpf.SSLHandshakeState {
		var s netebpf.SSLHandshakeState
		s.Id = 7
		s.Reported = 1
		s.Item.Timestamp = 1
		s.Item.Chain_depth = depth
		return s
	}
	stored := netebpf.CertItem{Timestamp: 2, Chain_depth: 2}

	tests := []struct {
		name      string
		state     func() netebpf.SSLHandshakeState
		existing  *netebpf.CertItem
		wantDepth uint8
		// the flight isn't written, and no last-seen entry is either
		wantNothing bool
	}{
		{"new handshake, empty entry", func() netebpf.SSLHandshakeState { return state(1) }, nil, 1, false},
		{"new handshake replaces the entry", func() netebpf.SSLHandshakeState { return state(1) }, &stored, 1, false},
		{"successor keeps another flight's entry", func() netebpf.SSLHandshakeState {
			s := state(0)
			s.Successor = 1
			return s
		}, &stored, 2, false},
		{"successor replaces the entry its leaf created", func() netebpf.SSLHandshakeState {
			s := state(1)
			s.Successor, s.Stored = 1, 1
			return s
		}, &netebpf.CertItem{Timestamp: 2}, 1, false},
		{"not reported", func() netebpf.SSLHandshakeState {
			s := state(1)
			s.Reported = 0
			return s
		}, nil, 0, true},
		{"already published", func() netebpf.SSLHandshakeState {
			s := state(1)
			s.Published = 1
			return s
		}, nil, 0, true},
		{"unparseable leaf", func() netebpf.SSLHandshakeState {
			s := state(1)
			s.Id = 0
			return s
		}, nil, 0, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			certInfo, lastSeen := newMaps(t)
			s := tt.state()
			certID := s.Id
			if tt.existing != nil {
				require.NoError(t, certInfo.Put(&certID, tt.existing))
			}
			require.NoError(t, publishExpiredHandshakeState(now, &s, certInfo, lastSeen))

			var item netebpf.CertItem
			var seen uint64
			if tt.wantNothing {
				assert.ErrorIs(t, certInfo.Lookup(&certID, &item), ebpf.ErrKeyNotExist)
				assert.ErrorIs(t, lastSeen.Lookup(&certID, &seen), ebpf.ErrKeyNotExist)
				return
			}
			require.NoError(t, certInfo.Lookup(&certID, &item))
			assert.Equal(t, tt.wantDepth, item.Chain_depth)
			require.NoError(t, lastSeen.Lookup(&certID, &seen))
			assert.Equal(t, uint64(now), seen)
		})
	}
}

func TestCertExpired(t *testing.T) {
	ttl := certItemTTL.Nanoseconds()
	now := 10 * ttl
	recent := uint64(now - ttl/2)
	old := uint64(now - 2*ttl)

	tests := []struct {
		name        string
		publishedAt uint64
		lastSeen    uint64
		expired     bool
	}{
		{"recently published, never seen", recent, 0, false},
		{"published long ago, never seen", old, 0, true},
		{"published long ago, seen recently", old, recent, false},
		{"published recently, seen long ago", recent, old, false},
		{"both long ago", old, old, true},
		{"no timestamps", 0, 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expired, certExpired(now, tt.publishedAt, tt.lastSeen))
		})
	}
}

func TestCertInfoExpiredUsesLastSeen(t *testing.T) {
	ttl := certItemTTL.Nanoseconds()
	now := 10 * ttl
	lastSeen := map[uint64]uint64{1: uint64(now - ttl/2)}
	expired := certInfoExpired(func(certID uint64) uint64 { return lastSeen[certID] })

	item := netebpf.CertItem{Timestamp: uint64(now - 2*ttl)}
	// a connections check saw cert 1 recently, nothing saw cert 2
	assert.False(t, expired(now, 1, item))
	assert.True(t, expired(now, 2, item))
}
