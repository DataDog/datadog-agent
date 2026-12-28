// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package cilium

import (
	"strings"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/DataDog/datadog-agent/pkg/util/cilium/hubble"
)

// Hubble reports the events it lost on the drops stream, as notices that
// neither the stream's filters nor its since apply to. A notice counts every
// event lost, of whatever type, and most of those are traces of forwarded
// packets: the lost events bound the drops missed, they do not count them.
//
// Notices come in two kinds:
//   - those of events lost before Hubble stored them, in the BPF perf ring
//     buffer or Hubble's events queue, are stored in Hubble's ring buffer like
//     any event. Every stream reading over them delivers them again, so a
//     resumed stream repeats the ones an earlier stream already delivered;
//   - those of events this client could not read from Hubble's ring buffer
//     before they were overwritten are made for this stream only, when it
//     falls behind, and never repeat.

// lostEventWatermark tells apart the notices of lost events not yet counted,
// across the streams of one reader.
type lostEventWatermark struct {
	// latest is the time of the latest stored notice counted, or the start of
	// the reader: stored notices up to it are either counted already or
	// predate the reader.
	latest time.Time
}

// isNew reports whether a notice of lost events, observed by Hubble at ts, is
// not counted yet, and moves the watermark past it if so. A stored notice
// without a time cannot be told from a repeat, and is not counted.
func (w *lostEventWatermark) isNew(lost *hubble.LostEvent, ts *timestamppb.Timestamp) bool {
	if lost.GetSource() == hubble.LostEventSource_HUBBLE_RING_BUFFER {
		return true
	}
	if ts == nil {
		return false
	}
	t := ts.AsTime()
	if !t.After(w.latest) {
		return false
	}
	w.latest = t
	return true
}

// lostEventSourceString renders a source as a tag value, e.g.
// "perf_event_ring_buffer", or "unknown".
func lostEventSourceString(s hubble.LostEventSource) string {
	if s == hubble.LostEventSource_UNKNOWN_LOST_EVENT_SOURCE {
		return "unknown"
	}
	return strings.ToLower(s.String())
}
