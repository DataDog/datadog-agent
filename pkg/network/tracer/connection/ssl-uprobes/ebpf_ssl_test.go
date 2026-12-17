// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && bpf

package ssluprobes

import (
	"errors"
	"testing"
	"time"
	"unsafe"

	manager "github.com/DataDog/ebpf-manager"
	"github.com/cilium/ebpf"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/network/config"
	netebpf "github.com/DataDog/datadog-agent/pkg/network/ebpf"
	"github.com/DataDog/datadog-agent/pkg/network/ebpf/probes"
)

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

// fakeStateMap is a handshake state map the test changes between the cleaner's pass and its cleanup
type fakeStateMap map[netebpf.SSLHandshakeKey]netebpf.SSLHandshakeState

func (m fakeStateMap) Lookup(key, valueOut any) error {
	v, ok := m[*key.(*netebpf.SSLHandshakeKey)]
	if !ok {
		return ebpf.ErrKeyNotExist
	}
	*valueOut.(*netebpf.SSLHandshakeState) = v
	return nil
}

func (m fakeStateMap) Delete(key any) error {
	k := *key.(*netebpf.SSLHandshakeKey)
	if _, ok := m[k]; !ok {
		return ebpf.ErrKeyNotExist
	}
	delete(m, k)
	return nil
}

type countingUpdater struct{ updates int }

func (u *countingUpdater) Update(_, _ any, _ ebpf.MapUpdateFlags) error {
	u.updates++
	return nil
}

func TestCleanExpiredHandshakeState(t *testing.T) {
	key := netebpf.SSLHandshakeKey{Ctx: 0x1000, Tgid: 42}
	var seen netebpf.SSLHandshakeState
	seen.Id = 7
	seen.Reported = 1
	seen.Item.Timestamp = 1

	tests := []struct {
		name string
		// the state at the key when the cleaner cleans up, absent if nil
		current     func() *netebpf.SSLHandshakeState
		wantCleaned bool
	}{
		{"unchanged", func() *netebpf.SSLHandshakeState { s := seen; return &s }, true},
		{"gone", func() *netebpf.SSLHandshakeState { return nil }, false},
		{"new flight at the same key", func() *netebpf.SSLHandshakeState {
			s := seen
			s.Id, s.Reported, s.Item.Timestamp = 8, 0, 5
			return &s
		}, false},
		{"published since", func() *netebpf.SSLHandshakeState {
			s := seen
			s.Published, s.Item.Timestamp = 1, 5
			return &s
		}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			states := fakeStateMap{}
			cur := tt.current()
			if cur != nil {
				states[key] = *cur
			}
			certInfo, lastSeen := &countingUpdater{}, &countingUpdater{}
			cleanExpiredHandshakeState(100, expiredHandshakeState{key: key, version: versionOf(seen)}, states, certInfo, lastSeen)

			_, kept := states[key]
			if tt.wantCleaned {
				assert.False(t, kept, "the expired state is deleted")
				assert.Equal(t, 1, certInfo.updates, "its flight is published")
				return
			}
			assert.Zero(t, certInfo.updates, "a state that changed or went away isn't published")
			if cur != nil {
				assert.True(t, kept, "a state that changed isn't deleted")
				assert.Equal(t, *cur, states[key])
			}
		})
	}
}

func TestConfigureMapSizes(t *testing.T) {
	tests := []struct {
		name                               string
		settings                           map[string]any
		handshakeState, certInfo, lastSeen uint32
	}{
		{"defaults", nil, 8192, 4096, 8192},
		{
			"max_tracked_connections scales the unset cert setting",
			map[string]any{"system_probe_config.max_tracked_connections": 524288},
			16384, 16384, 32768,
		},
		{
			"the cert setting doesn't size the handshake state map",
			map[string]any{"network_config.cert_collection_max_tracked_certs": 65536},
			8192, 65536, 131072,
		},
		{
			"large max_tracked_connections",
			map[string]any{"system_probe_config.max_tracked_connections": 4194304},
			131072, 131072, 262144,
		},
		{
			"explicit cert setting",
			map[string]any{"system_probe_config.max_tracked_connections": 524288, "network_config.cert_collection_max_tracked_certs": 1024},
			16384, 1024, 2048,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sp := mock.NewSystemProbe(t)
			sp.SetInTest("network_config.enable_cert_collection", true)
			for k, v := range tt.settings {
				sp.SetInTest(k, v)
			}
			cfg := config.New()
			options := &manager.Options{MapSpecEditors: map[string]manager.MapSpecEditor{}}
			configureMapSizes(options, cfg)

			assert.Equal(t, tt.handshakeState, options.MapSpecEditors[probes.SSLHandshakeStateMap].MaxEntries, "handshake state")
			assert.Equal(t, tt.certInfo, options.MapSpecEditors[probes.SSLCertInfoMap].MaxEntries, "cert info")
			assert.Equal(t, tt.lastSeen, options.MapSpecEditors[probes.SSLCertLastSeenMap].MaxEntries, "last seen")
		})
	}
}

func TestShrinkMaps(t *testing.T) {
	sp := mock.NewSystemProbe(t)
	sp.SetInTest("network_config.enable_cert_collection", true)
	options := &manager.Options{MapSpecEditors: map[string]manager.MapSpecEditor{}}
	configureMapSizes(options, config.New())
	ShrinkMaps(options)

	for _, name := range []string{
		probes.SSLCertsStatemArgsMap,
		probes.SSLCertsI2DX509ArgsMap,
		probes.SSLHandshakeStateMap,
		probes.SSLCertInfoMap,
		probes.SSLCertLastSeenMap,
	} {
		assert.Equal(t, uint32(1), options.MapSpecEditors[name].MaxEntries, name)
	}
}

// fakeLastSeenIterator yields its entries, then err
type fakeLastSeenIterator struct {
	keys, values []uint64
	err          error
}

func (it *fakeLastSeenIterator) Next(key, value *uint64) bool {
	if len(it.keys) == 0 {
		return false
	}
	*key, *value = it.keys[0], it.values[0]
	it.keys, it.values = it.keys[1:], it.values[1:]
	return true
}

func (it *fakeLastSeenIterator) Err() error { return it.err }

func TestSnapshotLastSeen(t *testing.T) {
	snapshot := map[uint64]uint64{7: 70}
	require.NoError(t, snapshotLastSeen(&fakeLastSeenIterator{keys: []uint64{1, 2}, values: []uint64{10, 20}}, snapshot))
	// the previous pass's entries are gone
	assert.Equal(t, map[uint64]uint64{1: 10, 2: 20}, snapshot)

	errIter := errors.New("iteration failed")
	assert.ErrorIs(t, snapshotLastSeen(&fakeLastSeenIterator{keys: []uint64{3}, values: []uint64{30}, err: errIter}, snapshot), errIter)
}

func TestHandshakeStateVersion(t *testing.T) {
	var seen netebpf.SSLHandshakeState
	seen.Id, seen.Item.Timestamp = 7, 1
	same := seen
	same.Item.Chain_depth = 2 // a field the cleaner doesn't compare
	assert.Equal(t, versionOf(seen), versionOf(same))

	for name, change := range map[string]func(*netebpf.SSLHandshakeState){
		"timestamp": func(s *netebpf.SSLHandshakeState) { s.Item.Timestamp = 2 },
		"id":        func(s *netebpf.SSLHandshakeState) { s.Id = 8 },
		"reported":  func(s *netebpf.SSLHandshakeState) { s.Reported = 1 },
		"published": func(s *netebpf.SSLHandshakeState) { s.Published = 1 },
	} {
		cur := seen
		change(&cur)
		assert.NotEqual(t, versionOf(seen), versionOf(cur), name)
	}
}
