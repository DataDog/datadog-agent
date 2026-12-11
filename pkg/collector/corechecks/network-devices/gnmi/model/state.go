// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package model

import "time"

// CacheEntry holds the latest decoded value for a subscribed path.
type CacheEntry struct {
	Value any
	// Timestamp is the sample time reported by the device. It is only
	// meaningful relative to other samples from the same device: device
	// clocks can be wrong or unsynchronized.
	Timestamp time.Time
	// ReceivedAt is when the agent received the sample, on the agent clock.
	// Use it for freshness checks.
	ReceivedAt time.Time
	Keys       map[string]string
}

// StreamState describes the current gNMI subscribe stream lifecycle.
type StreamState int

const (
	// StreamStateNotReady means the client has not yet established a subscribe stream.
	StreamStateNotReady StreamState = iota
	// StreamStateConnected means the client is actively receiving updates.
	StreamStateConnected
	// StreamStateReconnecting means the client lost its stream and is reconnecting.
	StreamStateReconnecting
)

// String returns a stable string representation of the stream state.
func (s StreamState) String() string {
	switch s {
	case StreamStateNotReady:
		return "not_ready"
	case StreamStateConnected:
		return "connected"
	case StreamStateReconnecting:
		return "reconnecting"
	default:
		return "unknown"
	}
}

// CachedValue pairs a cache key with its latest entry.
type CachedValue struct {
	Key   CacheKey
	Entry CacheEntry
}
