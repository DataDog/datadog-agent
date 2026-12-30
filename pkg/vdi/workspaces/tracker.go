// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package workspaces

import (
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/DataDog/datadog-agent/pkg/vdi/lifecycleevents"
)

// Tracker owns one ordered LocalSessionManager stream and its checkpoint.
// Its methods must not be called concurrently.
type Tracker struct {
	state   checkpoint
	bootUID string
	now     func() time.Time
}

// ClearDCV discards cached DCV state before processing observations with DCV disabled.
func (t *Tracker) ClearDCV() {
	t.state.DCV = nil
	for id, s := range t.state.Open {
		s.DCVLink = nil
		t.state.Open[id] = s
	}
}

// MarkGap clears cached connection state, accounts, and links because a gap can hide session ID reuse.
func (t *Tracker) MarkGap() {
	for id, s := range t.state.Open {
		s.Partial = true
		s.State = "unknown"
		s.UserName, s.UserDomain, s.DCVLink = "", "", nil
		t.state.Open[id] = s
	}
}

// LastRecord returns the watermark ID and occurrence time for the current Event Log stream.
func (t *Tracker) LastRecord() (uint64, int64) {
	return t.state.LastRecord, t.state.LastRecordTime
}

// ResetStream rotates identity after a confirmed Event Log reset without inferring any logoff.
func (t *Tracker) ResetStream() {
	previous := t.state
	t.state = checkpoint{
		Incarnation: newIncarnation(),
		BootTimes:   t.state.BootTimes,
		Open:        make(map[uint32]lifetime),
		Closed:      make(map[uint32]lifetime),
	}
	if previous.DCV != nil {
		t.state.DCV = previous.DCV
		t.state.Seen = previous.Seen
	}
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
			s.DCVLink = nil
			t.state.Open[o.WindowsSessionID] = s
		}
		return event.EventType, err
	}
	t.remember(event.EventUID)
	return "", nil
}

func (t *Tracker) remember(eventUID string) {
	if len(t.state.Seen) == maxSeen {
		copy(t.state.Seen, t.state.Seen[1:])
		t.state.Seen = t.state.Seen[:maxSeen-1]
	}
	t.state.Seen = append(t.state.Seen, eventUID)
}

func (t *Tracker) apply(o Observation) (lifecycleevents.Event, bool) {
	if o.RecordID <= t.state.LastRecord {
		return lifecycleevents.Event{}, false
	}
	id := o.WindowsSessionID
	s, open := t.state.Open[id]
	// Only an already-open lifetime can accept a transition dated before boot.
	if o.OccurredAt < t.state.BootTimes[0] && (!open || o.Kind == Logon) {
		return lifecycleevents.Event{}, false
	}
	t.state.LastRecord, t.state.LastRecordTime = o.RecordID, o.OccurredAt
	if o.Kind == Logon && open && o.OccurredAt < s.LastTime {
		return lifecycleevents.Event{}, false
	}
	if closed, ended := t.state.Closed[id]; !open && ended {
		if o.Kind == Logon && closed.EndClockRewound {
			// A new logon can still have an earlier timestamp after a clock change.
			if closed.StartedAt != nil && o.OccurredAt == *closed.StartedAt {
				return lifecycleevents.Event{}, false
			}
		} else if o.OccurredAt <= closed.LastTime {
			return lifecycleevents.Event{}, false
		}
	}

	var eventType, action, key string
	var fields lifecycleevents.SessionFields
	if open && (o.Kind == Disconnect || o.Kind == Reconnect || o.Kind == Logoff) && o.Account.Name != "" &&
		(!strings.EqualFold(s.UserName, o.Account.Name) || !strings.EqualFold(s.UserDomain, o.Account.Domain)) {
		s.UserName, s.UserDomain, s.DCVLink = "", "", nil
	}
	switch o.Kind {
	case Logon:
		if open && *s.StartedAt == o.OccurredAt {
			return lifecycleevents.Event{}, false
		}
		delete(t.state.Closed, id)
		s = lifetime{UID: t.sessionUID(o), StartedAt: &o.OccurredAt, State: "unknown"}
		s.UserName, s.UserDomain = o.Account.Name, o.Account.Domain
		s.DCVLink = t.takeDCVLink(id, o.OccurredAt)
		eventType, action = "session.started", lifecycleevents.ActionSignedIn
	case Disconnect, Reconnect:
		if !open {
			return lifecycleevents.Event{}, false
		}
		fields.ConnectionState, action = "disconnected", lifecycleevents.ActionDisconnected
		if o.Kind == Reconnect {
			fields.ConnectionState, action = "connected", lifecycleevents.ActionReconnected
		}
		if s.State == fields.ConnectionState {
			s.LastTime, s.Record = max(s.LastTime, o.OccurredAt), o.RecordID
			t.state.Open[id] = s
			return lifecycleevents.Event{}, false
		}
		s.State = fields.ConnectionState
		eventType = "session.active"
		key = strconv.FormatUint(o.RecordID, 10)
	case Logoff:
		if !open {
			s = lifetime{
				UID:        uid("ses_", t.state.Incarnation, t.bootUID, strconv.FormatUint(uint64(id), 10), "unmatched", strconv.FormatUint(o.RecordID, 10)),
				Partial:    true,
				UserName:   o.Account.Name,
				UserDomain: o.Account.Domain,
			}
		}
		s.EndClockRewound = o.OccurredAt < s.LastTime
		fields.EndedAt = &o.OccurredAt
		fields.EndSource = "eventlog"
		eventType, action = "session.ended", lifecycleevents.ActionSignedOut
	default:
		return lifecycleevents.Event{}, false
	}

	var user *lifecycleevents.User
	if s.UserName != "" {
		user = &lifecycleevents.User{Name: s.UserName, Domain: s.UserDomain, Verified: true}
	}
	var dcv *lifecycleevents.DCV
	if s.DCVLink != nil {
		dcv = &lifecycleevents.DCV{SessionID: s.DCVLink.SessionID}
	}
	s.LastTime = max(s.LastTime, o.OccurredAt)
	s.Record = o.RecordID
	if o.Kind == Logoff {
		delete(t.state.Open, id)
		s.UserName, s.UserDomain, s.DCVLink = "", "", nil
		keepNewest(t.state.Closed, id, s)
	} else {
		keepNewest(t.state.Open, id, s)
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
		DCV:           dcv,
		User:          user,
		Action:        action,
	}, true
}
