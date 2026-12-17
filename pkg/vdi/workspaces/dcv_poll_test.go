// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package workspaces

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/logs/message"
	"github.com/DataDog/datadog-agent/pkg/vdi/lifecycleevents"
)

type fixtureDCVLog struct {
	file  string
	data  []byte
	err   error
	limit int64 // largest limit requested
}

func (l *fixtureDCVLog) ReadFrom(offset, limit int64, skipLine bool) (DCVLogChunk, error) {
	l.limit = max(l.limit, limit)
	if l.err != nil {
		return DCVLogChunk{}, l.err
	}
	chunk, err := ReadDCVChunk(bytes.NewReader(l.data), l.file, int64(len(l.data)), DCVReadRequest{Offset: offset, Limit: limit, SkipLine: skipLine})
	if err != nil {
		return DCVLogChunk{}, err
	}
	data, err := json.Marshal(chunk)
	if err != nil {
		return DCVLogChunk{}, err
	}
	var decoded DCVLogChunk
	err = json.Unmarshal(data, &decoded)
	return decoded, err
}

func (l *fixtureDCVLog) add(lines ...string) {
	for _, line := range lines {
		l.data = append(l.data, line+"\r\n"...)
	}
}

func decode(t *testing.T, msg *message.Message) (attrs, vdi map[string]any) {
	t.Helper()
	var root struct {
		Data struct {
			Type       string         `json:"type"`
			Attributes map[string]any `json:"attributes"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(msg.GetContent(), &root))
	require.Equal(t, "event", root.Data.Type)
	attrs = root.Data.Attributes
	object := func(parent map[string]any, key string) map[string]any {
		value, ok := parent[key].(map[string]any)
		require.True(t, ok, "%s must be a JSON object", key)
		return value
	}
	return attrs, object(object(object(attrs, "attributes"), "custom"), "vdi")
}

var privacyMarkers = []string{"PLACEHOLDER", "placeholder", "dcv-user-part", "192.0.2.10", "wsp-fixture", "no-error", "1000:2000", `"pid"`, `"3001"`, ":3001", dcvOldSuffix, dcvNewSuffix}

func dcvSubmit(fwd boundedForwarder) func(lifecycleevents.Event) error {
	return func(ev lifecycleevents.Event) error { return lifecycleevents.Submit(fwd, "fixture-host", ev) }
}

func pollFixtureDCV(t *testing.T, tracker *Tracker, log *fixtureDCVLog, enqueue func(lifecycleevents.Event) error) DCVPoll {
	t.Helper()
	poll, err := tracker.PollDCV(log, enqueue)
	require.NoError(t, err)
	return poll
}

func TestDCVConnectionsWithinWindowsSession(t *testing.T) {
	tracker := newTracker(t, "", fixtureBoot)
	log := &fixtureDCVLog{file: "fixture-log"}
	fwd := boundedForwarder{queue: make(chan *message.Message, 16)}
	enqueue := dcvSubmit(fwd)
	require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))

	records := fixtures(t)
	_, err := tracker.Process(records[0], enqueue)
	require.NoError(t, err)
	open := tracker.state.Open[2]
	require.NotEmpty(t, open.UID)
	log.add(dcvBindingLine, dcvOldConnect, dcvOldDisconnect, dcvNewConnect)
	require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
	require.Equal(t, open, tracker.state.Open[2])
	log.add(dcvNewDisconnect)
	require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
	require.Equal(t, open, tracker.state.Open[2])
	_, err = tracker.Process(records[3], enqueue)
	require.NoError(t, err)
	require.NotContains(t, tracker.state.Open, uint32(2))

	want := []struct{ kind, action, clientID string }{
		{"session.started", "signed in", ""},
		{"connection.connected", "connected a DCV client", "3"},
		{"connection.disconnected", "disconnected a DCV client", "3"},
		{"connection.connected", "connected a DCV client", "7"},
		{"connection.disconnected", "disconnected a DCV client", "7"},
		{"session.ended", "signed out", ""},
	}
	require.Len(t, fwd.queue, len(want))
	connectionUIDs := make(map[string]any)
	for _, item := range want {
		msg := <-fwd.queue
		attrs, vdi := decode(t, msg)
		summary := "EXAMPLE\\alice " + item.action
		require.Equal(t, "fixture-host", attrs["host"])
		require.Equal(t, "system-notable-events", attrs["integration_id"])
		require.Equal(t, "WorkSpaces Personal: "+summary, attrs["title"])
		require.Equal(t, summary+" on fixture-host.", attrs["message"])
		require.Equal(t, float64(1), vdi["schema_version"])
		require.Equal(t, "aws", vdi["provider"])
		require.Equal(t, "workspaces_personal", vdi["product"])
		require.Equal(t, item.kind, vdi["event_type"])
		require.Equal(t, open.UID, vdi["session_uid"])
		require.Equal(t, map[string]any{"name": "alice", "domain": "EXAMPLE"}, vdi["user"])
		for _, marker := range privacyMarkers {
			require.False(t, bytes.Contains(msg.GetContent(), []byte(marker)), "payload contains a private fixture marker")
		}
		if item.clientID == "" {
			require.Equal(t, "eventlog", vdi["source"])
			require.NotContains(t, vdi, "connection_uid")
			require.NotContains(t, vdi, "dcv")
			continue
		}
		require.Equal(t, "dcv_server_log", vdi["source"])
		require.Equal(t, "unknown", vdi["time_quality"])
		for _, key := range []string{"occurred_at", "started_at", "ended_at", "end_source", "connection_state", "activity_state", "lock_state", "connection_count", "connected_duration_ms"} {
			require.NotContains(t, vdi, key)
		}
		observedAt := fixtureBoot.Add(time.Minute)
		require.Equal(t, float64(observedAt.UnixMilli()), vdi["observed_at"])
		require.Equal(t, "2026-01-15T08:01:00.000000Z", attrs["timestamp"])
		require.Equal(t, map[string]any{"session_id": dcvSession, "connection_id": item.clientID}, vdi["dcv"])
		require.NotEmpty(t, vdi["connection_uid"])
		if prior, ok := connectionUIDs[item.clientID]; ok {
			require.Equal(t, prior, vdi["connection_uid"])
		} else {
			connectionUIDs[item.clientID] = vdi["connection_uid"]
		}
	}
	require.NotEqual(t, connectionUIDs["3"], connectionUIDs["7"])
}

func TestDCVAttributionIsNeutral(t *testing.T) {
	otherBinding := strings.Replace(dcvBindingLine, "windows-session-id: 2", "windows-session-id: 3", 1)
	replacementBinding := strings.Replace(otherBinding, dcvSession, "00000000-0000-4000-8000-000000000002", 1)
	for _, tc := range []struct {
		name       string
		lines      []string
		withoutLSM bool
		markGap    bool
		reuse      bool
		replace    bool
		wantGap    bool
	}{
		{name: "no binding"},
		{name: "no logon yet", lines: []string{dcvBindingLine}, withoutLSM: true},
		{name: "wrong Windows session", lines: []string{otherBinding}},
		{name: "LSM gap", lines: []string{dcvBindingLine}, markGap: true},
		{name: "reused Windows session ID", lines: []string{dcvBindingLine}, reuse: true},
		{name: "replacement logon", lines: []string{dcvBindingLine}, replace: true},
		{name: "repeated binding", lines: []string{dcvBindingLine, dcvBindingLine}},
		{name: "ambiguous binding", lines: []string{dcvBindingLine, otherBinding}},
		{name: "ambiguity persists after overwrite", lines: []string{dcvBindingLine, otherBinding, replacementBinding}},
		{name: "system mode", lines: []string{strings.Replace(dcvBindingLine, "mode: 'user'", "mode: 'system'", 1)}},
		{name: "SYSTEM user", lines: []string{strings.Replace(dcvBindingLine, "WINDOWS-USER-PLACEHOLDER", "SYSTEM", 1)}},
		{name: "unsupported build", lines: []string{dcvBindingLine, strings.Replace(dcvOldConnect, " 25352 ", " 99999 ", 1)}, wantGap: true},
		{name: "invalid line", lines: []string{dcvBindingLine, "invalid fixture record"}, wantGap: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tracker := newTracker(t, "", fixtureBoot)
			log := &fixtureDCVLog{file: "fixture-log"}
			fwd := boundedForwarder{queue: make(chan *message.Message, 16)}
			enqueue := dcvSubmit(fwd)
			require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
			records := fixtures(t)
			if !tc.withoutLSM {
				applyAll(t, tracker, records[0])
			}
			alice := tracker.state.Open[2].UID
			log.add(tc.lines...)
			if tc.markGap {
				tracker.MarkGap()
			}
			if tc.reuse || tc.replace {
				require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
				if tc.reuse {
					applyAll(t, tracker, records[3])
				}
				logon := records[0]
				logon.RecordID = records[3].RecordID + 1
				logon.OccurredAt = records[3].OccurredAt + 1
				logon.Account = Account{Name: "bob", Domain: "EXAMPLE"}
				started := applyAll(t, tracker, logon)
				require.Len(t, started, 1)
				require.Equal(t, "session.started", started[0].EventType)
				require.NotEqual(t, alice, started[0].SessionUID)
				require.Equal(t, &lifecycleevents.User{Name: "bob", Domain: "EXAMPLE", Verified: true}, started[0].User)
			}
			log.add(dcvOldConnect)
			require.Equal(t, DCVPoll{Gap: tc.wantGap}, pollFixtureDCV(t, tracker, log, enqueue))
			require.Len(t, fwd.queue, 1)
			msg := <-fwd.queue
			attrs, vdi := decode(t, msg)
			require.NotContains(t, vdi, "user")
			require.NotContains(t, string(msg.GetContent()), "alice")
			require.NotContains(t, string(msg.GetContent()), "bob")
			require.NotEqual(t, alice, vdi["session_uid"])
			require.Equal(t, "WorkSpaces Personal: DCV client connected", attrs["title"])
		})
	}

	for _, scenario := range []string{"LSM gap", "reused Windows session ID", "replacement logon"} {
		t.Run(scenario+" before DCV starts survives restore", func(t *testing.T) {
			tracker := newTracker(t, "", fixtureBoot)
			records := fixtures(t)
			logon := records[0]
			if scenario == "LSM gap" {
				tracker.MarkGap()
			} else {
				applyAll(t, tracker, logon)
				if scenario == "reused Windows session ID" {
					applyAll(t, tracker, records[3])
				}
				logon.RecordID = records[3].RecordID + 1
				logon.OccurredAt = records[3].OccurredAt + 1
				logon.Account = Account{Name: "bob", Domain: "EXAMPLE"}
			}
			session := applyAll(t, tracker, logon)[0]
			require.Equal(t, "session.started", session.EventType)
			require.Equal(t, &lifecycleevents.User{Name: logon.Account.Name, Domain: logon.Account.Domain, Verified: true}, session.User)
			state := tracker.state
			legacy, err := json.Marshal(struct {
				Incarnation    string              `json:"incarnation"`
				BootTimes      []int64             `json:"boot_times"`
				LastRecord     uint64              `json:"last_record"`
				LastRecordTime int64               `json:"last_record_time,omitempty"`
				Open           map[uint32]lifetime `json:"open"`
				Closed         map[uint32]lifetime `json:"closed"`
				Seen           []string            `json:"seen"`
			}{state.Incarnation, state.BootTimes, state.LastRecord, state.LastRecordTime, state.Open, state.Closed, state.Seen})
			require.NoError(t, err)
			cached := snapshot(t, tracker)
			require.Equal(t, string(legacy), cached)
			tracker = newTracker(t, cached, fixtureBoot)
			log := &fixtureDCVLog{file: "fixture-log"}
			fwd := boundedForwarder{queue: make(chan *message.Message, 16)}
			enqueue := dcvSubmit(fwd)
			require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
			log.add(dcvBindingLine, dcvOldConnect)
			require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
			require.Len(t, fwd.queue, 1)
			attrs, vdi := decode(t, <-fwd.queue)
			require.NotContains(t, vdi, "user")
			require.NotEqual(t, session.SessionUID, vdi["session_uid"])
			require.Equal(t, "WorkSpaces Personal: DCV client connected", attrs["title"])
		})
	}

	t.Run("binding eviction prevents attribution after rebinding", func(t *testing.T) {
		tracker := newTracker(t, "", fixtureBoot)
		logon := fixtures(t)[0]
		logon.WindowsSessionID = 3
		session := applyAll(t, tracker, logon)[0]
		log := &fixtureDCVLog{file: "fixture-log"}
		fwd := boundedForwarder{queue: make(chan *message.Message, 16)}
		enqueue := dcvSubmit(fwd)
		require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
		log.add(dcvBindingLine)
		for i := range maxSessions {
			line := strings.Replace(dcvBindingLine, dcvSession, fmt.Sprintf("00000000-0000-4000-8000-%012x", 100+i), 1)
			log.add(strings.Replace(line, "windows-session-id: 2", "windows-session-id: "+strconv.Itoa(100+i), 1))
		}
		require.Equal(t, DCVPoll{Gap: true}, pollFixtureDCV(t, tracker, log, enqueue))
		require.Empty(t, fwd.queue)
		require.Len(t, tracker.state.DCV.Bindings, maxSessions)
		require.NotContains(t, tracker.state.DCV.Bindings, uint32(2))
		log.add(otherBinding, dcvOldConnect)
		require.Equal(t, DCVPoll{Gap: true}, pollFixtureDCV(t, tracker, log, enqueue))
		require.Len(t, fwd.queue, 1)
		attrs, vdi := decode(t, <-fwd.queue)
		require.NotContains(t, vdi, "user")
		require.NotEqual(t, session.SessionUID, vdi["session_uid"])
		require.Equal(t, "WorkSpaces Personal: DCV client connected", attrs["title"])
	})

	t.Run("lifetime without a verified account", func(t *testing.T) {
		tracker := newTracker(t, "", fixtureBoot)
		log := &fixtureDCVLog{file: "fixture-log"}
		fwd := boundedForwarder{queue: make(chan *message.Message, 16)}
		enqueue := dcvSubmit(fwd)
		require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
		logon := fixtures(t)[0]
		logon.Account = Account{}
		session := applyAll(t, tracker, logon)[0]
		log.add(dcvBindingLine, dcvOldConnect)
		require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
		require.Len(t, fwd.queue, 1)
		attrs, vdi := decode(t, <-fwd.queue)
		require.NotContains(t, vdi, "user")
		require.Equal(t, session.SessionUID, vdi["session_uid"])
		require.Equal(t, "WorkSpaces Personal: DCV client connected", attrs["title"])
	})
}

func TestDCVDuplicatesRestartAndReplay(t *testing.T) {
	tracker := newTracker(t, "", fixtureBoot)
	log := &fixtureDCVLog{file: "fixture-log"}
	var got []lifecycleevents.Event
	enqueue := func(ev lifecycleevents.Event) error {
		got = append(got, ev)
		return nil
	}
	require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
	before := snapshot(t, tracker)
	log.add(dcvBindingLine, dcvOldConnect, dcvOldConnect)
	require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
	require.Len(t, got, 1)
	restored := newTracker(t, snapshot(t, tracker), fixtureBoot)
	require.Empty(t, pollFixtureDCV(t, restored, log, enqueue))
	require.Len(t, got, 1)
	log.add(dcvOldDisconnect, dcvOldDisconnect, dcvOldConnect)
	require.Empty(t, pollFixtureDCV(t, restored, log, enqueue))
	require.Len(t, got, 2)
	require.Equal(t, "connection.connected", got[0].EventType)
	require.Equal(t, "connection.disconnected", got[1].EventType)
	require.Equal(t, got[0].ConnectionUID, got[1].ConnectionUID)
	require.NotEqual(t, got[0].EventUID, got[1].EventUID)

	uninterrupted := newTracker(t, before, fixtureBoot)
	require.Empty(t, pollFixtureDCV(t, uninterrupted, log, enqueue))
	require.Len(t, got, 4)
	require.Equal(t, got[:2], got[2:], "crash replay must resend the same identities")

	rebooted := newTracker(t, snapshot(t, restored), fixtureBoot.Add(time.Hour))
	require.Empty(t, pollFixtureDCV(t, rebooted, log, enqueue))
	require.Len(t, got, 4)
	log.add(dcvOldConnect)
	require.Empty(t, pollFixtureDCV(t, rebooted, log, enqueue))
	require.Len(t, got, 5)
	require.NotEqual(t, got[0].ConnectionUID, got[4].ConnectionUID)
	require.NotEqual(t, got[0].EventUID, got[4].EventUID)

	bindings := make(map[uint32]dcvBindingRef)
	connections := make(map[string]dcvConnection)
	for i := range maxDCVConnections + 1 {
		bindings[uint32(i)] = dcvBindingRef{}
		connections[time.Unix(int64(i), 0).String()] = dcvConnection{}
	}
	for _, tc := range []struct {
		name  string
		state dcvState
	}{
		{"empty file", dcvState{}},
		{"negative offset", dcvState{File: "fixture-log", Offset: -1}},
		{"too many bindings", dcvState{File: "fixture-log", Bindings: bindings}},
		{"too many connections", dcvState{File: "fixture-log", Connections: connections}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tracker.state.DCV = &tc.state
			_, err := Restore(snapshot(t, tracker), fixtureBoot, fixtureAgentAccount, func() time.Time { return fixtureBoot })
			require.Error(t, err)
		})
	}
}

func TestDCVContinuesAcrossEventLogReset(t *testing.T) {
	tracker := newTracker(t, "", fixtureBoot)
	log := &fixtureDCVLog{file: "fixture-log"}
	var events []lifecycleevents.Event
	enqueue := func(ev lifecycleevents.Event) error {
		events = append(events, ev)
		return nil
	}
	require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
	logon := fixtures(t)[0]
	_, err := tracker.Process(logon, enqueue)
	require.NoError(t, err)
	log.add(dcvBindingLine, dcvOldConnect)
	require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
	require.Len(t, events, 2)
	started, connected := events[0], events[1]
	require.Equal(t, started.SessionUID, connected.SessionUID)
	require.NotNil(t, connected.User)

	// A checkpoint written before DCV had its own incarnation uses the Event Log one.
	tracker.state.DCV.Incarnation = ""
	tracker = newTracker(t, snapshot(t, tracker), fixtureBoot)
	tracker.MarkGap()
	tracker.ResetStream()
	tracker = newTracker(t, snapshot(t, tracker), fixtureBoot)
	_, err = tracker.Process(logon, enqueue)
	require.NoError(t, err)
	require.Len(t, events, 3)
	require.NotEqual(t, started.SessionUID, events[2].SessionUID)
	log.add(dcvOldConnect, dcvOldDisconnect, dcvNewConnect)
	require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
	require.Len(t, events, 5, "resume at the saved cursor without replaying the connect")
	disconnected, next := events[3], events[4]
	require.Equal(t, "connection.disconnected", disconnected.EventType)
	require.Equal(t, connected.ConnectionUID, disconnected.ConnectionUID)
	require.Equal(t, connected.SessionUID, disconnected.SessionUID)
	require.Nil(t, disconnected.User)
	require.Equal(t, "connection.connected", next.EventType)
	require.NotEqual(t, events[2].SessionUID, next.SessionUID)
	require.Nil(t, next.User)
}

func TestDCVGapsRotationAndBounds(t *testing.T) {
	t.Run("read failure, partial line, rotation and truncation", func(t *testing.T) {
		tracker := newTracker(t, "", fixtureBoot)
		applyAll(t, tracker, fixtures(t)[0])
		open := tracker.state.Open[2]
		log := &fixtureDCVLog{file: "fixture-log"}
		var got []lifecycleevents.Event
		enqueue := func(ev lifecycleevents.Event) error {
			got = append(got, ev)
			return nil
		}
		require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
		log.add(dcvBindingLine)
		require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
		before := snapshot(t, tracker)
		log.data = append(log.data, dcvOldConnect...)
		log.err = errors.New("private fixture error marker")
		poll, err := tracker.PollDCV(log, enqueue)
		require.Equal(t, ErrDCVRead, err)
		require.Empty(t, poll)
		require.Equal(t, before, snapshot(t, tracker))
		log.err = nil
		require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
		require.Equal(t, before, snapshot(t, tracker))
		require.Empty(t, got)
		log.data = append(log.data, '\r', '\n')
		require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
		require.Len(t, got, 1)
		require.Equal(t, &lifecycleevents.User{Name: "alice", Domain: "EXAMPLE", Verified: true}, got[0].User)

		log.file, log.data = "rotated-fixture-log", nil
		log.add(dcvNewConnect)
		require.Equal(t, DCVPoll{Gap: true}, pollFixtureDCV(t, tracker, log, enqueue))
		require.Len(t, got, 1)
		require.Equal(t, open, tracker.state.Open[2])
		require.Zero(t, tracker.state.DCV.Offset)
		require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
		require.Len(t, got, 2)
		require.Equal(t, "connection.connected", got[1].EventType)
		require.Nil(t, got[1].User)
		log.data = nil
		require.Equal(t, DCVPoll{Gap: true}, pollFixtureDCV(t, tracker, log, enqueue))
		require.Zero(t, tracker.state.DCV.Offset)
		require.Len(t, got, 2)
		require.Equal(t, open, tracker.state.Open[2])
	})

	t.Run("oversized or preexisting partial line", func(t *testing.T) {
		for _, oversized := range []bool{false, true} {
			tracker := newTracker(t, "", fixtureBoot)
			applyAll(t, tracker, fixtures(t)[0])
			log := &fixtureDCVLog{file: "fixture-log"}
			var got []lifecycleevents.Event
			enqueue := func(ev lifecycleevents.Event) error {
				got = append(got, ev)
				return nil
			}
			if oversized {
				require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
				log.data = bytes.Repeat([]byte{'x'}, maxDCVLineLength+2)
				require.Equal(t, DCVPoll{Gap: true}, pollFixtureDCV(t, tracker, log, enqueue))
			} else {
				log.add(dcvOldConnect)
				log.data = append(log.data, "old partial fixture line"...)
				require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
			}
			require.Empty(t, got)
			log.add("fragment", dcvBindingLine, dcvNewConnect)
			require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
			require.Len(t, got, 1)
			require.Equal(t, "7", got[0].DCV.ConnectionID)
			if oversized {
				require.Nil(t, got[0].User)
			} else {
				require.Equal(t, &lifecycleevents.User{Name: "alice", Domain: "EXAMPLE", Verified: true}, got[0].User)
			}
		}
	})

	t.Run("closed entries are evicted before an open connection", func(t *testing.T) {
		tracker := newTracker(t, "", fixtureBoot)
		session := applyAll(t, tracker, fixtures(t)[0])[0]
		log := &fixtureDCVLog{file: "fixture-log"}
		var got []lifecycleevents.Event
		enqueue := func(ev lifecycleevents.Event) error {
			got = append(got, ev)
			return nil
		}
		require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
		log.add(dcvBindingLine, dcvOldConnect)
		require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
		require.Len(t, got, 1)
		opened := got[0]
		require.Equal(t, session.SessionUID, opened.SessionUID)
		for i := range maxDCVConnections {
			client := "Client " + strconv.Itoa(100+i) + " "
			log.add(strings.Replace(dcvNewDisconnect, "Client 7 ", client, 1))
		}
		require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
		require.Len(t, got, maxDCVConnections+1)
		require.Len(t, tracker.state.DCV.Connections, maxDCVConnections)
		tracker.MarkGap()
		log.add(dcvOldDisconnect)
		require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
		require.Len(t, got, maxDCVConnections+2)
		closed := got[len(got)-1]
		require.Equal(t, "connection.disconnected", closed.EventType)
		require.Equal(t, opened.ConnectionUID, closed.ConnectionUID)
		require.Equal(t, opened.SessionUID, closed.SessionUID)
		require.Nil(t, closed.User)
	})

	t.Run("evicting an open connection reports a gap", func(t *testing.T) {
		tracker := newTracker(t, "", fixtureBoot)
		session := applyAll(t, tracker, fixtures(t)[0])[0]
		log := &fixtureDCVLog{file: "fixture-log"}
		var got []lifecycleevents.Event
		enqueue := func(ev lifecycleevents.Event) error {
			got = append(got, ev)
			return nil
		}
		require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
		log.add(dcvBindingLine)
		for i := range maxDCVConnections {
			client := "Client " + strconv.Itoa(100+i) + " "
			log.add(strings.Replace(dcvNewConnect, "Client 7 ", client, 1))
		}
		require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
		require.Len(t, got, maxDCVConnections)
		require.Equal(t, session.User, got[0].User)
		log.add(dcvOldConnect)
		require.Equal(t, DCVPoll{Gap: true}, pollFixtureDCV(t, tracker, log, enqueue))
		require.Len(t, got, maxDCVConnections+1)
		require.Len(t, tracker.state.DCV.Connections, maxDCVConnections)
		require.NotContains(t, tracker.state.DCV.Connections, got[0].ConnectionUID)
		trigger := got[len(got)-1]
		require.Equal(t, "connection.connected", trigger.EventType)
		require.Nil(t, trigger.User)
		require.NotEqual(t, session.SessionUID, trigger.SessionUID)
		require.True(t, strings.HasPrefix(trigger.SessionUID, "ses_"))
		require.Equal(t, trigger.SessionUID, tracker.state.DCV.Connections[trigger.ConnectionUID].SessionUID)
		log.add(dcvNewDisconnect)
		require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
		require.Len(t, got, maxDCVConnections+2)
		later := got[len(got)-1]
		require.Equal(t, "connection.disconnected", later.EventType)
		require.NotEqual(t, session.SessionUID, later.SessionUID)
		require.Nil(t, later.User)
	})

	t.Run("bounded reads", func(t *testing.T) {
		tracker := newTracker(t, "", fixtureBoot)
		log := &fixtureDCVLog{file: "fixture-log"}
		fwd := boundedForwarder{queue: make(chan *message.Message, 16)}
		enqueue := dcvSubmit(fwd)
		require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
		ignored := strings.Replace(dcvOldConnect, "session-manager", "ipc", 1) + "\r\n"
		log.data = []byte(strings.Repeat(ignored, 2*maxDCVRead/len(ignored)+1))
		log.add(dcvOldConnect)
		for range 2 {
			before := tracker.state.DCV.Offset
			require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
			require.Greater(t, tracker.state.DCV.Offset, before)
			require.LessOrEqual(t, tracker.state.DCV.Offset-before, int64(maxDCVRead))
			require.Empty(t, fwd.queue)
		}
		require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
		require.Len(t, fwd.queue, 1)
		require.EqualValues(t, maxDCVRead, log.limit)
		require.Equal(t, int64(len(log.data)), tracker.state.DCV.Offset)
	})
}

func TestDCVEnqueueFailureIsSurfaced(t *testing.T) {
	tracker := newTracker(t, "", fixtureBoot)
	log := &fixtureDCVLog{file: "fixture-log"}
	fwd := boundedForwarder{queue: make(chan *message.Message, 1)}
	fwd.queue <- nil
	submit := dcvSubmit(fwd)
	var droppedUID string
	enqueue := func(ev lifecycleevents.Event) error {
		droppedUID = ev.EventUID
		return submit(ev)
	}
	require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
	log.add(dcvOldConnect)
	require.Equal(t, DCVPoll{Dropped: 1}, pollFixtureDCV(t, tracker, log, enqueue))
	require.NotEmpty(t, droppedUID)
	require.NotContains(t, tracker.state.Seen, droppedUID)
	require.Equal(t, int64(len(log.data)), tracker.state.DCV.Offset)
	<-fwd.queue
	require.Empty(t, pollFixtureDCV(t, tracker, log, submit))
	require.Empty(t, fwd.queue)
	log.add(dcvOldDisconnect)
	require.Empty(t, pollFixtureDCV(t, tracker, log, submit))
	require.Len(t, fwd.queue, 1)
	_, vdi := decode(t, <-fwd.queue)
	require.Equal(t, "connection.disconnected", vdi["event_type"])
	require.NotEqual(t, droppedUID, vdi["event_uid"])
}
