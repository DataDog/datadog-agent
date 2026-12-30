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
	"time"

	"github.com/DataDog/datadog-agent/pkg/vdi/lifecycleevents"
)

// DCVLine is either an allowlisted record or a marker for unrecognized data.
type DCVLine struct {
	Record  *DCVRecord `json:"record,omitempty"`
	Skipped int        `json:"skipped,omitempty"`
	Build   string     `json:"build,omitempty"`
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
	Skipped int
	Build   string // last known build among skipped lines
	Rotated bool   // the file changed or shrank below the saved offset
	Evicted int    // open connections removed from tracking
	Dropped int    // events whose enqueue failed; they are not retried
}

var (
	// ErrDCVRead marks a failure to read server.log.
	ErrDCVRead = errors.New("could not read DCV server.log")
	// ErrDCVUnavailable marks a request that could not reach a working reader.
	ErrDCVUnavailable = errors.New("system-probe DCV reader unavailable")
	// ErrDCVResponse marks an invalid or inconsistent chunk.
	ErrDCVResponse = errors.New("invalid DCV read response")
)

const (
	maxDCVRead        = 256 << 10
	maxDCVConnections = 64
	maxDCVFileID      = 128
)

// Only recent logons can link, to reduce misattribution when Event Log lags session ID reuse.
const dcvLinkWindow = 2 * time.Minute

type dcvState struct {
	Incarnation string                   `json:"incarnation,omitempty"`
	File        string                   `json:"file"`
	Offset      int64                    `json:"offset"`
	Seq         uint64                   `json:"seq"`
	SkipLine    bool                     `json:"skip_line,omitempty"`
	Connections map[string]dcvConnection `json:"connections,omitempty"`
	Links       map[uint32]dcvLink       `json:"links,omitempty"`
}

type dcvLink struct {
	SessionID  string `json:"session_id"`
	ObservedAt int64  `json:"observed_at"`
	BindingAt  int64  `json:"binding_at,omitempty"`
}

func (l dcvLink) validFor(startedAt int64) bool {
	return l.BindingAt > 0 && freshDCVLink(l.BindingAt, l.ObservedAt) &&
		freshDCVLink(startedAt, l.BindingAt) && freshDCVLink(startedAt, l.ObservedAt) &&
		(lifecycleevents.DCV{SessionID: l.SessionID}).ValidateSessionID() == nil
}

type dcvConnection struct {
	Connected         bool   `json:"connected,omitempty"`
	Seq               uint64 `json:"seq"`
	WindowsSessionUID string `json:"windows_session_uid,omitempty"`
}

func (s *dcvState) valid() bool {
	if s.File == "" || len(s.File) > maxDCVFileID || s.Offset < 0 ||
		(s.Incarnation != "" && len(s.Incarnation) != 32) ||
		len(s.Connections) > maxDCVConnections || len(s.Links) > maxSessions {
		return false
	}
	for id, link := range s.Links {
		if id == 0 || !dcvSessionID.MatchString(link.SessionID) || link.ObservedAt <= 0 {
			return false
		}
	}
	return true
}

var (
	dcvSessionID     = regexp.MustCompile("^" + dcvToken + "$")
	dcvConnectionKey = regexp.MustCompile(`^[0-9a-f]{32}$`)
	dcvBuildID       = regexp.MustCompile("^" + dcvBuildPattern + "$")
)

func validDCVRecord(r DCVRecord) bool {
	if !dcvSessionID.MatchString(r.DCVSessionID) {
		return false
	}
	switch r.Kind {
	case DCVConnected, DCVDisconnected:
		return r.WindowsSessionID == 0 && r.BindingAt == 0 && dcvConnectionKey.MatchString(r.ConnectionKey)
	case DCVLinked:
		return r.WindowsSessionID != 0 && r.ConnectionID == 0 && r.ConnectionKey == "" &&
			(lifecycleevents.DCV{SessionID: r.DCVSessionID}).ValidateSessionID() == nil
	default:
		return false
	}
}

func validDCVChunk(c DCVLogChunk, limit int64) bool {
	if c.File == "" || len(c.File) > maxDCVFileID || c.Size < 0 || c.Consumed < 0 ||
		c.Consumed > limit || c.Pending < 0 || int64(c.Pending) > limit-c.Consumed {
		return false
	}
	remaining := c.Consumed
	for _, line := range c.Lines {
		if line.Record != nil {
			if line.Skipped != 0 || line.Build != "" || !validDCVRecord(*line.Record) {
				return false
			}
			remaining--
		} else {
			if line.Skipped <= 0 || (line.Build != "" && !dcvBuildID.MatchString(line.Build)) {
				return false
			}
			remaining -= int64(line.Skipped)
		}
		if remaining < 0 {
			return false
		}
	}
	return true
}

func dcvReadError(err error) error {
	if errors.Is(err, ErrDCVUnavailable) {
		return ErrDCVUnavailable
	}
	return ErrDCVRead
}

// PollDCV applies complete server.log records after the saved offset and links recent Windows lifetimes.
// The first poll of a boot starts at the end of the log, so earlier records are never replayed.
func (t *Tracker) PollDCV(log DCVLog, enqueue func(lifecycleevents.Event) error) (DCVPoll, error) {
	var poll DCVPoll
	st := t.state.DCV
	if st == nil {
		return poll, t.startDCV(log)
	}
	chunk, err := log.ReadFrom(st.Offset, maxDCVRead, st.SkipLine)
	if err != nil {
		return poll, dcvReadError(err)
	}
	if !validDCVChunk(chunk, maxDCVRead) {
		return poll, ErrDCVResponse
	}
	if chunk.File != st.File || chunk.Size < st.Offset {
		// Rotation or truncation: read the new file from its start.
		st.File, st.Offset, st.SkipLine = chunk.File, 0, false
		poll.Rotated = true
		return poll, nil
	}
	if chunk.Consumed+int64(chunk.Pending) > chunk.Size-st.Offset {
		return poll, ErrDCVResponse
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
		if !st.SkipLine {
			st.SkipLine = true
			poll.Skipped++
		}
	}
	return poll, nil
}

// startDCV tails the log; a partial last line is skipped so a fragment is never parsed.
func (t *Tracker) startDCV(log DCVLog) error {
	head, err := log.ReadFrom(0, 0, false)
	if err != nil {
		return dcvReadError(err)
	}
	if !validDCVChunk(head, 0) {
		return ErrDCVResponse
	}
	st := &dcvState{Incarnation: t.state.Incarnation, File: head.File, Offset: head.Size}
	if head.Size > 0 {
		last, err := log.ReadFrom(head.Size-1, 1, true)
		if err != nil {
			return dcvReadError(err)
		}
		if !validDCVChunk(last, 1) || last.File != head.File || last.Size < head.Size ||
			last.Consumed+int64(last.Pending) != 1 || len(last.Lines) != 0 {
			return ErrDCVResponse
		}
		st.SkipLine = last.Pending == 1
	}
	t.state.DCV = st
	return nil
}

func (t *Tracker) applyDCVLine(st *dcvState, line DCVLine, enqueue func(lifecycleevents.Event) error, poll *DCVPoll) {
	if line.Skipped > 0 {
		poll.Skipped += line.Skipped
		if line.Build != "" {
			poll.Build = line.Build
		}
		return
	}
	var ev lifecycleevents.Event
	var ok bool
	if line.Record.Kind == DCVLinked {
		ev, ok = t.linkDCV(st, *line.Record)
	} else {
		ev, ok = t.dcvEvent(st, *line.Record, poll)
	}
	if !ok || slices.Contains(t.state.Seen, ev.EventUID) {
		return
	}
	if err := enqueue(ev); err != nil {
		poll.Dropped++
		return
	}
	t.remember(ev.EventUID)
}

func (t *Tracker) linkDCV(st *dcvState, rec DCVRecord) (lifecycleevents.Event, bool) {
	id := rec.WindowsSessionID
	s, open := t.state.Open[id]
	if s.DCVLink != nil && s.DCVLink.SessionID == rec.DCVSessionID {
		return lifecycleevents.Event{}, false
	}
	observedAt := t.now().UnixMilli()
	if rec.BindingAt <= 0 || !freshDCVLink(rec.BindingAt, observedAt) {
		return lifecycleevents.Event{}, false
	}
	link := dcvLink{SessionID: rec.DCVSessionID, ObservedAt: observedAt, BindingAt: rec.BindingAt}
	if !open || s.Partial || s.DCVLink != nil || !link.validFor(*s.StartedAt) {
		st.holdDCVLink(id, link)
		return lifecycleevents.Event{}, false
	}
	delete(st.Links, id)
	s.DCVLink = &link
	t.state.Open[id] = s
	const eventType = "session.active"
	return lifecycleevents.Event{
		EventUID:    uid("evt_", t.state.Incarnation, t.bootUID, s.UID, eventType, "dcv_link"),
		EventType:   eventType,
		Source:      "dcv_server_log",
		ObservedAt:  observedAt,
		TimeQuality: "unknown",
		SessionUID:  s.UID,
		StartedAt:   s.StartedAt,
		DCV:         &lifecycleevents.DCV{SessionID: rec.DCVSessionID},
		Action:      lifecycleevents.ActionDCVLinked,
	}, true
}

func freshDCVLink(startedAt, observedAt int64) bool {
	age := time.UnixMilli(observedAt).Sub(time.UnixMilli(startedAt))
	return age >= 0 && age <= dcvLinkWindow
}

func (st *dcvState) holdDCVLink(id uint32, link dcvLink) {
	if st.Links == nil {
		st.Links = make(map[uint32]dcvLink)
	}
	if _, exists := st.Links[id]; !exists && len(st.Links) == maxSessions {
		var oldest uint32
		for candidate, entry := range st.Links {
			prior := st.Links[oldest]
			if oldest == 0 || entry.ObservedAt < prior.ObservedAt || (entry.ObservedAt == prior.ObservedAt && candidate < oldest) {
				oldest = candidate
			}
		}
		delete(st.Links, oldest)
	}
	st.Links[id] = link
}

func (t *Tracker) takeDCVLink(id uint32, startedAt int64) *dcvLink {
	if st := t.state.DCV; st != nil {
		link, found := st.Links[id]
		delete(st.Links, id)
		if found && link.validFor(startedAt) {
			return &link
		}
	}
	return nil
}

func (t *Tracker) linkedWindowsSession(dcvID string) string {
	var uid string
	for _, s := range t.state.Open {
		if !s.Partial && s.DCVLink != nil && s.DCVLink.SessionID == dcvID {
			if uid != "" {
				return ""
			}
			uid = s.UID
		}
	}
	return uid
}

func (t *Tracker) dcvEvent(st *dcvState, rec DCVRecord, poll *DCVPoll) (lifecycleevents.Event, bool) {
	connectionID := strconv.FormatUint(rec.ConnectionID, 10)
	connectionUID := uid("con_", st.Incarnation, t.bootUID, rec.DCVSessionID, connectionID, rec.ConnectionKey)
	connected := rec.Kind == DCVConnected
	c, known := st.Connections[connectionUID]
	if known && (connected || !c.Connected) {
		return lifecycleevents.Event{}, false // duplicate, or a connect after this connection ended
	}
	if st.Connections == nil {
		st.Connections = make(map[string]dcvConnection)
	}
	var windowsSessionUID string
	// Personal reuses console, and its binding does not identify individual connections.
	if rec.DCVSessionID != "console" {
		windowsSessionUID = c.WindowsSessionUID
		if connected {
			windowsSessionUID = t.linkedWindowsSession(rec.DCVSessionID)
		}
	}
	st.Seq++
	st.Connections[connectionUID] = dcvConnection{Connected: connected, Seq: st.Seq, WindowsSessionUID: windowsSessionUID}
	if len(st.Connections) > maxDCVConnections {
		oldest := connectionUID
		for key, entry := range st.Connections {
			candidate := st.Connections[oldest]
			if (candidate.Connected && !entry.Connected) || (candidate.Connected == entry.Connected && entry.Seq < candidate.Seq) {
				oldest = key
			}
		}
		if st.Connections[oldest].Connected {
			poll.Evicted++
		}
		delete(st.Connections, oldest)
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
		SessionUID:  uid("ses_", st.Incarnation, t.bootUID, "dcv", rec.DCVSessionID),
		ConnectionFields: &lifecycleevents.ConnectionFields{
			ConnectionUID:     connectionUID,
			WindowsSessionUID: windowsSessionUID,
		},
		DCV:    &lifecycleevents.DCV{SessionID: rec.DCVSessionID, ConnectionID: connectionID},
		Action: action,
	}, true
}
