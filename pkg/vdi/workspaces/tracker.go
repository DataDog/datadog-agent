// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package workspaces

import (
	"slices"
	"strconv"
	"time"

	"github.com/DataDog/datadog-agent/pkg/vdi/lifecycleevents"
)

// Tracker owns one ordered LocalSessionManager stream and its checkpoint.
// Its methods must be called from the same goroutine.
type Tracker struct {
	state   checkpoint
	bootUID string
	now     func() time.Time
}

// MarkGap records incomplete source coverage without implying any session transition.
func (t *Tracker) MarkGap() {
	t.state.Partial = true
}

// Process applies an observation and attempts to enqueue its event, if any.
// It returns the event type and error for a dropped enqueue, without retrying it.
func (t *Tracker) Process(o Observation, enqueue func(lifecycleevents.Event) error) (string, error) {
	event, ok := t.apply(o)
	if !ok || slices.Contains(t.state.Seen, event.EventUID) {
		return "", nil
	}
	if err := enqueue(event); err != nil {
		if s, ok := t.state.Open[o.WindowsSessionID]; ok {
			s.Partial = true
			t.state.Open[o.WindowsSessionID] = s
		}
		return event.EventType, err
	}
	if len(t.state.Seen) == maxSeen {
		copy(t.state.Seen, t.state.Seen[1:])
		t.state.Seen = t.state.Seen[:maxSeen-1]
	}
	t.state.Seen = append(t.state.Seen, event.EventUID)
	return "", nil
}

func (t *Tracker) apply(o Observation) (lifecycleevents.Event, bool) {
	if o.OccurredAt < t.state.BootTimes[0] || o.RecordID <= t.state.LastRecord {
		return lifecycleevents.Event{}, false
	}
	t.state.LastRecord = o.RecordID
	id := o.WindowsSessionID
	s, open := t.state.Open[id]
	closed, ended := t.state.Closed[id]
	if (open && o.OccurredAt < s.LastTime) || (ended && o.OccurredAt <= closed.LastTime) {
		return lifecycleevents.Event{}, false
	}

	var eventType string
	var fields lifecycleevents.SessionFields
	var key string
	switch o.Kind {
	case Logon:
		if open && *s.StartedAt == o.OccurredAt {
			return lifecycleevents.Event{}, false
		}
		delete(t.state.Closed, id)
		s = lifetime{UID: t.sessionUID(o), StartedAt: &o.OccurredAt, State: "unknown"}
		eventType = "session.started"
	case Disconnect, Reconnect:
		if !open {
			return lifecycleevents.Event{}, false
		}
		fields.ConnectionState = "disconnected"
		if o.Kind == Reconnect {
			fields.ConnectionState = "connected"
		}
		if s.State == fields.ConnectionState {
			s.LastTime, s.Record = o.OccurredAt, o.RecordID
			t.state.Open[id] = s
			return lifecycleevents.Event{}, false
		}
		s.State = fields.ConnectionState
		eventType = "session.active"
		key = strconv.FormatUint(o.RecordID, 10)
	case Logoff:
		if !open {
			if ended {
				return lifecycleevents.Event{}, false
			}
			s = lifetime{
				UID:     uid("ses_", t.state.Incarnation, t.bootUID, strconv.FormatUint(uint64(id), 10), "unmatched", strconv.FormatUint(o.RecordID, 10)),
				Partial: true,
			}
		}
		fields.EndedAt = &o.OccurredAt
		fields.EndSource = "eventlog"
		eventType = "session.ended"
	default:
		return lifecycleevents.Event{}, false
	}

	s.LastTime = o.OccurredAt
	s.Record = o.RecordID
	if o.Kind == Logoff {
		delete(t.state.Open, id)
		keepNewest(t.state.Closed, id, s)
	} else if keepNewest(t.state.Open, id, s) {
		t.MarkGap()
	}
	fields.CoverageStatus = "unavailable"
	if s.Partial || t.state.Partial {
		fields.CoverageStatus = "partial"
	}
	observed := t.now().UnixMilli()
	return lifecycleevents.Event{
		EventUID:      uid("evt_", t.state.Incarnation, t.bootUID, s.UID, eventType, key),
		EventType:     eventType,
		Source:        "eventlog",
		ObservedAt:    observed,
		TimeQuality:   "exact",
		OccurredAt:    &o.OccurredAt,
		SessionUID:    s.UID,
		StartedAt:     s.StartedAt,
		SessionFields: &fields,
	}, true
}
