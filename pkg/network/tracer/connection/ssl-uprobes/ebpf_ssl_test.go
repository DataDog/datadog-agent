// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && bpf

package ssluprobes

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	netebpf "github.com/DataDog/datadog-agent/pkg/network/ebpf"
)

func TestHandshakeStateExpired(t *testing.T) {
	const (
		ttl         = time.Second
		reportedTTL = 3 * time.Second
	)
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
		// the call that sent the flight is still running: a connection points at it, so it must
		// survive until the flight is published
		{"reported, not published, within reportedTTL", state(2*time.Second, 1, 0), false},
		{"reported, not published, idle past reportedTTL", state(4*time.Second, 1, 0), true},
		{"no timestamp", netebpf.SSLHandshakeState{}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expired, handshakeStateExpired(now, tt.state, ttl, reportedTTL))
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
