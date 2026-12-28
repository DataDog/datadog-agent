// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package cilium

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/DataDog/datadog-agent/pkg/util/cilium/hubble"
)

func lostEvent(source hubble.LostEventSource, n uint64) *hubble.LostEvent {
	return &hubble.LostEvent{Source: source, NumEventsLost: n}
}

// TestLostEventWatermark verifies that a stored notice of lost events is
// counted once, however many streams deliver it, and not at all if it
// predates the reader, while a notice of this client's own lag always is.
func TestLostEventWatermark(t *testing.T) {
	start := time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)
	perf := lostEvent(hubble.LostEventSource_PERF_EVENT_RING_BUFFER, 3)
	queue := lostEvent(hubble.LostEventSource_OBSERVER_EVENTS_QUEUE, 2)
	ring := lostEvent(hubble.LostEventSource_HUBBLE_RING_BUFFER, 5)
	at := func(d time.Duration) *timestamppb.Timestamp { return timestamppb.New(start.Add(d)) }

	w := lostEventWatermark{latest: start}
	assert.False(t, w.isNew(perf, at(-time.Second)), "a notice from before the reader")
	assert.False(t, w.isNew(perf, at(0)), "a notice at the reader's start")
	assert.True(t, w.isNew(perf, at(time.Second)))
	assert.False(t, w.isNew(perf, at(time.Second)), "the same notice, delivered again by a resumed stream")
	assert.False(t, w.isNew(queue, at(time.Second/2)), "an earlier stored notice, delivered again")
	assert.True(t, w.isNew(queue, at(2*time.Second)))
	assert.False(t, w.isNew(perf, nil), "a stored notice without a time cannot be told from a repeat")

	assert.True(t, w.isNew(ring, at(-time.Second)), "a notice of this client's lag is never a repeat")
	assert.True(t, w.isNew(ring, nil))
	assert.True(t, w.isNew(ring, at(2*time.Second)))
}

func TestLostEventSourceString(t *testing.T) {
	assert.Equal(t, "perf_event_ring_buffer", lostEventSourceString(hubble.LostEventSource_PERF_EVENT_RING_BUFFER))
	assert.Equal(t, "hubble_ring_buffer", lostEventSourceString(hubble.LostEventSource_HUBBLE_RING_BUFFER))
	assert.Equal(t, "unknown", lostEventSourceString(hubble.LostEventSource_UNKNOWN_LOST_EVENT_SOURCE))
}
