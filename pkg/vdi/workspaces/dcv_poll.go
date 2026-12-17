// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package workspaces

import (
	"errors"
	"regexp"
	"slices"
	"strconv"

	"github.com/DataDog/datadog-agent/pkg/vdi/lifecycleevents"
)

// DCVLine is either an allowlisted record or a marker for unrecognized data.
type DCVLine struct {
	Record  *DCVRecord `json:"record,omitempty"`
	Invalid bool       `json:"invalid,omitempty"`
}

// DCVLogChunk contains sanitized records and byte counts from one bounded read.
// Consumed counts complete lines; Pending counts trailing bytes without a newline.
type DCVLogChunk struct {
	File     string    `json:"file"`
	Size     int64     `json:"size"`
	Consumed int64     `json:"consumed"`
	Pending  int       `json:"pending"`
	Lines    []DCVLine `json:"lines,omitempty"`
}

// DCVLog reads at most limit bytes at offset from the fixed DCV server.log.
type DCVLog interface {
	ReadFrom(offset, limit int64, skipLine bool) (DCVLogChunk, error)
}

// DCVPoll summarizes one poll without source values.
type DCVPoll struct {
	Gap     bool // records may be missing, so attribution stops for this boot
	Dropped int  // events whose enqueue failed; they are not retried
}

// ErrDCVRead marks a failed or inconsistent read; the offset is kept and nothing is inferred.
var ErrDCVRead = errors.New("could not read DCV server.log")

const (
	maxDCVRead        = 256 << 10
	maxDCVConnections = 64
	maxDCVFileID      = 128
)

type dcvState struct {
	Incarnation string                   `json:"incarnation,omitempty"`
	File        string                   `json:"file"`
	Offset      int64                    `json:"offset"`
	Seq         uint64                   `json:"seq"`
	SkipLine    bool                     `json:"skip_line,omitempty"`
	Untrusted   bool                     `json:"untrusted,omitempty"`
	Bindings    map[uint32]dcvBindingRef `json:"bindings,omitempty"`
	Connections map[string]dcvConnection `json:"connections,omitempty"`
}

type dcvBindingRef struct {
	DCVSessionID string `json:"dcv_session_id"`
	Seq          uint64 `json:"seq"`
}

type dcvConnection struct {
	SessionUID string `json:"session_uid"`
	Connected  bool   `json:"connected,omitempty"`
	Seq        uint64 `json:"seq"`
}

func (s *dcvState) valid() bool {
	return s.File != "" && len(s.File) <= maxDCVFileID && s.Offset >= 0 &&
		(s.Incarnation == "" || len(s.Incarnation) == 32) &&
		len(s.Bindings) <= maxSessions && len(s.Connections) <= maxDCVConnections
}

var dcvID = regexp.MustCompile("^" + dcvUUID + "$")

func validDCVRecord(r DCVRecord) bool {
	if !dcvID.MatchString(r.DCVSessionID) {
		return false
	}
	switch r.Kind {
	case DCVAgentBinding:
		return r.ConnectionID == 0 && r.ConnectionSuffix == ""
	case DCVConnected, DCVDisconnected:
		return r.WindowsSessionID == 0 && dcvID.MatchString(r.ConnectionSuffix)
	default:
		return false
	}
}

func validDCVChunk(c DCVLogChunk, limit int64) bool {
	if c.File == "" || len(c.File) > maxDCVFileID || c.Size < 0 || c.Consumed < 0 ||
		c.Consumed > limit || c.Pending < 0 || int64(c.Pending) > limit-c.Consumed ||
		int64(len(c.Lines)) > c.Consumed {
		return false
	}
	for _, line := range c.Lines {
		if (line.Record != nil) == line.Invalid || (line.Record != nil && !validDCVRecord(*line.Record)) {
			return false
		}
	}
	return true
}

// PollDCV applies complete server.log records after the saved offset. It never changes a Windows lifetime.
// The first poll of a boot starts at the end of the log, so earlier records are never replayed.
func (t *Tracker) PollDCV(log DCVLog, enqueue func(lifecycleevents.Event) error) (DCVPoll, error) {
	var poll DCVPoll
	st := t.state.DCV
	if st == nil {
		return poll, t.startDCV(log)
	}
	chunk, err := log.ReadFrom(st.Offset, maxDCVRead, st.SkipLine)
	if err != nil || !validDCVChunk(chunk, maxDCVRead) {
		return poll, ErrDCVRead
	}
	if chunk.File != st.File || chunk.Size < st.Offset {
		// Rotation or truncation: read the new file from its start, but trust no binding for this boot.
		st.File, st.Offset, st.SkipLine, st.Untrusted, poll.Gap = chunk.File, 0, false, true, true
		return poll, nil
	}
	if chunk.Consumed+int64(chunk.Pending) > chunk.Size-st.Offset {
		return poll, ErrDCVRead
	}
	st.Offset += chunk.Consumed
	if chunk.Consumed > 0 {
		st.SkipLine = false
	}
	for _, line := range chunk.Lines {
		t.applyDCVLine(st, line, enqueue, &poll)
	}
	if chunk.Pending > maxDCVLineLength+1 {
		st.Offset += int64(chunk.Pending)
		st.SkipLine, st.Untrusted, poll.Gap = true, true, true
	}
	return poll, nil
}

// startDCV tails the log; a partial last line is skipped so a fragment is never parsed.
func (t *Tracker) startDCV(log DCVLog) error {
	head, err := log.ReadFrom(0, 0, false)
	if err != nil || !validDCVChunk(head, 0) {
		return ErrDCVRead
	}
	st := &dcvState{Incarnation: t.state.Incarnation, File: head.File, Offset: head.Size, Untrusted: t.dcvStartUntrusted}
	if head.Size > 0 {
		last, err := log.ReadFrom(head.Size-1, 1, true)
		if err != nil || !validDCVChunk(last, 1) || last.File != head.File || last.Size < head.Size ||
			last.Consumed+int64(last.Pending) != 1 || len(last.Lines) != 0 {
			return ErrDCVRead
		}
		st.SkipLine = last.Pending == 1
	}
	t.state.DCV = st
	t.dcvStartUntrusted = false
	return nil
}

func (t *Tracker) applyDCVLine(st *dcvState, line DCVLine, enqueue func(lifecycleevents.Event) error, poll *DCVPoll) {
	if line.Invalid {
		st.Untrusted, poll.Gap = true, true
		return
	}
	rec := *line.Record
	if rec.Kind == DCVAgentBinding {
		if st.bind(rec) {
			poll.Gap = true
		}
		return
	}
	ev, ok := t.dcvEvent(st, rec, poll)
	if !ok || slices.Contains(t.state.Seen, ev.EventUID) {
		return
	}
	if err := enqueue(ev); err != nil {
		poll.Dropped++
		return
	}
	t.remember(ev.EventUID)
}

// bind keeps one binding per Windows session and disables attribution for this boot on conflict or eviction.
func (s *dcvState) bind(rec DCVRecord) (evicted bool) {
	if s.Bindings == nil {
		s.Bindings = make(map[uint32]dcvBindingRef)
	}
	for id, binding := range s.Bindings {
		if id == rec.WindowsSessionID || binding.DCVSessionID == rec.DCVSessionID {
			s.Untrusted = true
			break
		}
	}
	s.Seq++
	s.Bindings[rec.WindowsSessionID] = dcvBindingRef{DCVSessionID: rec.DCVSessionID, Seq: s.Seq}
	if len(s.Bindings) > maxSessions {
		oldest := rec.WindowsSessionID
		for id, b := range s.Bindings {
			if b.Seq < s.Bindings[oldest].Seq {
				oldest = id
			}
		}
		delete(s.Bindings, oldest)
		s.Untrusted = true
		return true
	}
	return false
}

func (t *Tracker) dcvEvent(st *dcvState, rec DCVRecord, poll *DCVPoll) (lifecycleevents.Event, bool) {
	connectionID := strconv.FormatUint(rec.ConnectionID, 10)
	connectionUID := uid("con_", st.Incarnation, t.bootUID, rec.DCVSessionID, connectionID, rec.ConnectionSuffix)
	connected := rec.Kind == DCVConnected
	c, known := st.Connections[connectionUID]
	if known && (connected || !c.Connected) {
		return lifecycleevents.Event{}, false // duplicate, or a connect after this connection ended
	}
	if st.Connections == nil {
		st.Connections = make(map[string]dcvConnection)
	}
	st.Seq++
	st.Connections[connectionUID] = dcvConnection{Connected: connected, Seq: st.Seq}
	if len(st.Connections) > maxDCVConnections {
		oldest := connectionUID
		for key, entry := range st.Connections {
			candidate := st.Connections[oldest]
			if (candidate.Connected && !entry.Connected) || (candidate.Connected == entry.Connected && entry.Seq < candidate.Seq) {
				oldest = key
			}
		}
		if st.Connections[oldest].Connected {
			st.Untrusted, poll.Gap = true, true
		}
		delete(st.Connections, oldest)
	}
	sessionUID, user := t.dcvLifetime(st, rec.DCVSessionID)
	if known && sessionUID != c.SessionUID {
		sessionUID, user = c.SessionUID, nil
	}
	if entry, retained := st.Connections[connectionUID]; retained {
		entry.SessionUID = sessionUID
		st.Connections[connectionUID] = entry
	}
	eventType, action := "connection.disconnected", lifecycleevents.ActionClientDisconnected
	if connected {
		eventType, action = "connection.connected", lifecycleevents.ActionClientConnected
	}
	return lifecycleevents.Event{
		EventUID:    uid("evt_", st.Incarnation, t.bootUID, connectionUID, eventType),
		EventType:   eventType,
		Source:      "dcv_server_log",
		ObservedAt:  t.now().UnixMilli(),
		TimeQuality: "unknown",
		SessionUID:  sessionUID,
		ConnectionFields: &lifecycleevents.ConnectionFields{
			ConnectionUID: connectionUID,
			DCV:           &lifecycleevents.DCV{SessionID: rec.DCVSessionID, ConnectionID: connectionID},
		},
		User:   user,
		Action: action,
	}, true
}

// dcvLifetime names the open Windows lifetime and its verified user for a DCV session, or a neutral session.
// A gap, a repeated or ambiguous binding, or a reused Windows session ID keeps the event neutral.
func (t *Tracker) dcvLifetime(st *dcvState, dcvSession string) (string, *lifecycleevents.User) {
	neutral := uid("ses_", st.Incarnation, t.bootUID, "dcv", dcvSession)
	var id uint32
	found := false
	for windowsID, b := range st.Bindings {
		if b.DCVSessionID != dcvSession {
			continue
		}
		id, found = windowsID, true
	}
	s, open := t.state.Open[id]
	_, reused := t.state.Closed[id]
	if !found || st.Untrusted || !open || s.Partial || reused {
		return neutral, nil
	}
	if s.UserName == "" {
		return s.UID, nil
	}
	return s.UID, &lifecycleevents.User{Name: s.UserName, Domain: s.UserDomain, Verified: true}
}
