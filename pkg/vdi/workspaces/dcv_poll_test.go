// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package workspaces

import (
	"bytes"
	"encoding/json"
	"errors"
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

type fixtureDCVChunk DCVLogChunk

func (c fixtureDCVChunk) ReadFrom(int64, int64, bool) (DCVLogChunk, error) {
	return DCVLogChunk(c), nil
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

var privacyMarkers = []string{"PLACEHOLDER", "placeholder", "dcv-user-part", "192.0.2.10", "192.0.2.20", "wsp-fixture", "prod-placeholder", "no-error", "evicted", "1000:2000", "5168:2000", `"pid"`, `"3001"`, ":3001", dcvOldSuffix, dcvNewSuffix}

func dcvSubmit(fwd boundedForwarder) func(lifecycleevents.Event) error {
	return func(ev lifecycleevents.Event) error {
		return lifecycleevents.Submit(fwd, "fixture-host", lifecycleevents.ProductWorkSpaces, ev)
	}
}

func pollFixtureDCV(t *testing.T, tracker *Tracker, log *fixtureDCVLog, enqueue func(lifecycleevents.Event) error) DCVPoll {
	t.Helper()
	poll, err := tracker.PollDCV(log, enqueue)
	require.NoError(t, err)
	return poll
}

func TestDCVConnectionsDoNotChangeWindowsSession(t *testing.T) {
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
	log.add(dcvSystemBindingLine, dcvOldConnect, dcvOldDisconnect, dcvNewConnect)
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
		{"connection.connected", "connected", "3"},
		{"connection.disconnected", "disconnected", "3"},
		{"connection.connected", "connected", "7"},
		{"connection.disconnected", "disconnected", "7"},
		{"session.ended", "signed out", ""},
	}
	require.Len(t, fwd.queue, len(want))
	connectionUIDs := make(map[string]any)
	var dcvSessionUID any
	for _, item := range want {
		msg := <-fwd.queue
		attrs, vdi := decode(t, msg)
		summary := "DCV client " + item.action
		if item.clientID == "" {
			summary = `EXAMPLE\alice ` + item.action
		}
		require.Equal(t, "fixture-host", attrs["host"])
		require.Equal(t, "system-notable-events", attrs["integration_id"])
		require.Equal(t, "WorkSpaces: "+summary, attrs["title"])
		require.Equal(t, summary+" on fixture-host.", attrs["message"])
		require.Equal(t, float64(1), vdi["schema_version"])
		require.Equal(t, "aws", vdi["provider"])
		require.Equal(t, "workspaces", vdi["product"])
		require.Equal(t, item.kind, vdi["event_type"])
		for _, marker := range privacyMarkers {
			require.False(t, bytes.Contains(msg.GetContent(), []byte(marker)), "payload contains a private fixture marker")
		}
		if item.clientID == "" {
			require.Equal(t, open.UID, vdi["session_uid"])
			require.Equal(t, map[string]any{"name": "alice", "domain": "EXAMPLE"}, vdi["user"])
			require.Equal(t, "eventlog", vdi["source"])
			require.NotContains(t, vdi, "connection_uid")
			require.NotContains(t, vdi, "dcv")
			continue
		}
		require.NotContains(t, vdi, "user")
		require.NotEmpty(t, vdi["session_uid"])
		require.NotEqual(t, open.UID, vdi["session_uid"])
		if dcvSessionUID == nil {
			dcvSessionUID = vdi["session_uid"]
		}
		require.Equal(t, dcvSessionUID, vdi["session_uid"])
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

func TestDCVAheadOfEventLogReplay(t *testing.T) {
	tracker := newTracker(t, "", fixtureBoot)
	now := fixtureBoot.Add(4 * time.Minute)
	tracker.now = func() time.Time { return now }
	records := fixtures(t)
	oldSession := applyAll(t, tracker, records[0])[0]
	log := &fixtureDCVLog{file: "fixture-log"}
	var events []lifecycleevents.Event
	enqueue := func(ev lifecycleevents.Event) error {
		events = append(events, ev)
		return nil
	}
	require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))

	// The new user's DCV binding arrives before Event Log delivers the reuse.
	binding := strings.Replace(dcvBindingLine, dcvBindingTime, now.Add(-8*time.Second).In(time.Local).Format(dcvLogTimeLayout), 1)
	log.add(binding, dcvOldConnect)
	require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
	require.Len(t, events, 1)
	require.Nil(t, events[0].User, "must not send the prior user's identity")
	require.Empty(t, events[0].WindowsSessionUID)
	require.NotEqual(t, oldSession.SessionUID, events[0].SessionUID)

	newLogon := records[0]
	newLogon.RecordID = records[3].RecordID + 1
	newLogon.OccurredAt = now.Add(-10 * time.Second).UnixMilli()
	newLogon.Account = Account{Name: "fixture-next-user", Domain: "EXAMPLE"}
	windowsEvents := applyAll(t, tracker, records[3], newLogon)
	require.Len(t, windowsEvents, 2)
	require.Nil(t, windowsEvents[0].DCV)
	require.Equal(t, &lifecycleevents.DCV{SessionID: dcvSession}, windowsEvents[1].DCV)
	require.Equal(t, &lifecycleevents.User{Name: newLogon.Account.Name, Domain: newLogon.Account.Domain, Verified: true}, windowsEvents[1].User)

	log.add(dcvOldDisconnect)
	require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
	require.Len(t, events, 2)
	require.Nil(t, events[1].User)
	require.Empty(t, events[1].WindowsSessionUID)
	require.Equal(t, events[0].SessionUID, events[1].SessionUID)
	require.Equal(t, events[0].ConnectionUID, events[1].ConnectionUID)
}

func TestDCVLinksWindowsSession(t *testing.T) {
	t.Run("link after sign-in and replay", func(t *testing.T) {
		tracker := newTracker(t, "", fixtureBoot)
		log := &fixtureDCVLog{file: "fixture-log"}
		var events []lifecycleevents.Event
		enqueue := func(ev lifecycleevents.Event) error {
			events = append(events, ev)
			return nil
		}
		records := fixtures(t)
		started := applyAll(t, tracker, records[0])[0]
		require.Nil(t, started.DCV)
		require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
		log.add(dcvOldConnect)
		require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
		require.Len(t, events, 1)
		require.Empty(t, events[0].WindowsSessionUID)
		before := snapshot(t, tracker)

		log.add(dcvBindingLine)
		require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
		require.Len(t, events, 2)
		linked := events[1]
		require.Equal(t, "session.active", linked.EventType)
		require.Equal(t, started.SessionUID, linked.SessionUID)
		require.Equal(t, started.StartedAt, linked.StartedAt)
		require.Equal(t, "unknown", linked.TimeQuality)
		fwd := boundedForwarder{queue: make(chan *message.Message, 1)}
		require.NoError(t, dcvSubmit(fwd)(linked))
		msg := <-fwd.queue
		attrs, vdi := decode(t, msg)
		require.Equal(t, "WorkSpaces: Windows session linked to DCV session", attrs["title"])
		require.Equal(t, "Windows session linked to DCV session on fixture-host.", attrs["message"])
		require.Equal(t, map[string]any{"session_id": dcvSession}, vdi["dcv"])
		require.NotContains(t, vdi, "user")
		for _, marker := range privacyMarkers {
			require.NotContains(t, string(msg.GetContent()), marker)
		}

		crashReplay := newTracker(t, before, fixtureBoot)
		require.Empty(t, pollFixtureDCV(t, crashReplay, log, enqueue))
		require.Len(t, events, 3)
		require.Equal(t, linked, events[2], "a crash before checkpointing reuses the link event identity")
		tracker = newTracker(t, snapshot(t, tracker), fixtureBoot)
		log.add(dcvBindingLine)
		require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
		log.file, log.data = "rotated-fixture-log", nil
		log.add(dcvBindingLine)
		require.Equal(t, DCVPoll{Rotated: true}, pollFixtureDCV(t, tracker, log, enqueue))
		require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
		require.Len(t, events, 3)

		log.add(dcvOldDisconnect)
		require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
		require.Len(t, events, 4)
		require.Empty(t, events[3].WindowsSessionUID)
		log.add(strings.Replace(dcvNewConnect, "Client 7 ", "Client 9 ", 1))
		require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
		require.Len(t, events, 5)
		require.Equal(t, started.SessionUID, events[4].WindowsSessionUID)
		require.Equal(t, events[0].SessionUID, events[3].SessionUID)
		require.Nil(t, events[3].User)
		windowsEvents := applyAll(t, tracker, records[1], records[3])
		require.Len(t, windowsEvents, 2)
		for _, ev := range windowsEvents {
			require.Equal(t, &lifecycleevents.DCV{SessionID: dcvSession}, ev.DCV)
		}
		log.add(dcvNewConnect)
		require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
		require.Len(t, events, 6)
		require.Empty(t, events[5].WindowsSessionUID, "logoff closes the link")
	})

	for _, tc := range []struct {
		name string
		age  time.Duration
		want *lifecycleevents.DCV
	}{
		{"link before sign-in", dcvLinkWindow, &lifecycleevents.DCV{SessionID: dcvSession}},
		{"expired pending link", dcvLinkWindow + time.Millisecond, nil},
		{"link observed before logon time", -time.Millisecond, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tracker := newTracker(t, "", fixtureBoot)
			log := &fixtureDCVLog{file: "fixture-log"}
			var events []lifecycleevents.Event
			enqueue := func(ev lifecycleevents.Event) error {
				events = append(events, ev)
				return nil
			}
			logon := fixtures(t)[0]
			tracker.now = func() time.Time { return time.UnixMilli(logon.OccurredAt).Add(tc.age) }
			require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
			log.add(dcvBindingLine)
			require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
			tracker = newTracker(t, snapshot(t, tracker), fixtureBoot)
			started := applyAll(t, tracker, logon)[0]
			require.Equal(t, tc.want, started.DCV)
			require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
			require.Empty(t, events, "pending links must not emit a separate event")
		})
	}

	for _, tc := range []struct {
		name string
		line string
	}{
		{"system mode", dcvSystemBindingLine},
		{"SYSTEM account", strings.Replace(dcvBindingLine, "WINDOWS-USER-PLACEHOLDER", "SYSTEM", 1)},
		{"session zero", strings.Replace(dcvBindingLine, "windows-session-id: 2", "windows-session-id: 0", 1)},
		{"unknown Windows session", strings.Replace(dcvBindingLine, "windows-session-id: 2", "windows-session-id: 3", 1)},
		{"Partial lifetime", dcvBindingLine},
		{"already linked to a different DCV session", dcvBindingLine},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tracker := newTracker(t, "", fixtureBoot)
			applyAll(t, tracker, fixtures(t)[0])
			log := &fixtureDCVLog{file: "fixture-log"}
			var events []lifecycleevents.Event
			enqueue := func(ev lifecycleevents.Event) error {
				events = append(events, ev)
				return nil
			}
			require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
			switch tc.name {
			case "Partial lifetime":
				tracker.MarkGap()
			case "already linked to a different DCV session":
				log.add(strings.Replace(dcvBindingLine, dcvSession, "console", 1))
				require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
				require.Len(t, events, 1)
				events = nil
			}
			log.add(tc.line, dcvOldConnect)
			require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
			require.Len(t, events, 1)
			require.Equal(t, "connection.connected", events[0].EventType)
			require.Empty(t, events[0].WindowsSessionUID)
		})
	}

	t.Run("ambiguous Personal console", func(t *testing.T) {
		tracker := newTracker(t, "", fixtureBoot)
		start := fixtures(t)[0]
		applyAll(t, tracker, start)
		start.RecordID++
		start.WindowsSessionID++
		applyAll(t, tracker, start)
		log := &fixtureDCVLog{file: "fixture-log"}
		var events []lifecycleevents.Event
		enqueue := func(ev lifecycleevents.Event) error {
			events = append(events, ev)
			return nil
		}
		require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
		binding := strings.Replace(dcvBindingLine, dcvSession, "console", 1)
		log.add(binding, strings.Replace(binding, "windows-session-id: 2", "windows-session-id: 3", 1), dcvPersonalConnect)
		require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
		require.Len(t, events, 3)
		require.Equal(t, lifecycleevents.ActionDCVLinked, events[0].Action)
		require.Equal(t, lifecycleevents.ActionDCVLinked, events[1].Action)
		require.Empty(t, events[2].WindowsSessionUID)
	})
}

func TestDCVDoesNotLinkStaleRotationRecords(t *testing.T) {
	tracker := newTracker(t, "", fixtureBoot)
	now := fixtureBoot.Add(5 * time.Minute)
	tracker.now = func() time.Time { return now }
	records := fixtures(t)
	applyAll(t, tracker, records[0], records[3])
	start := records[0]
	start.RecordID = records[3].RecordID + 1
	start.OccurredAt = now.Add(-time.Second).UnixMilli()
	start.Account.Name = "fixture-next-user"
	applyAll(t, tracker, start)
	log := &fixtureDCVLog{file: "fixture-log"}
	var events []lifecycleevents.Event
	enqueue := func(ev lifecycleevents.Event) error {
		events = append(events, ev)
		return nil
	}
	require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
	log.file = "rotated-fixture-log"
	log.add(dcvBindingLine, dcvOldConnect)
	require.Equal(t, DCVPoll{Rotated: true}, pollFixtureDCV(t, tracker, log, enqueue))
	require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
	require.Len(t, events, 1)
	require.Equal(t, "connection.connected", events[0].EventType)
	require.Empty(t, events[0].WindowsSessionUID)

	missingTime := dcvLinkRecord
	missingTime.BindingAt = 0
	chunk := fixtureDCVChunk{File: log.file, Size: int64(len(log.data)) + 1, Consumed: 1, Lines: []DCVLine{{Record: &missingTime}}}
	result, err := tracker.PollDCV(chunk, enqueue)
	require.NoError(t, err)
	require.Empty(t, result)
	require.Len(t, events, 1)
}

func TestDCVPersonalConnectionDoesNotUsePriorWindowsLifetime(t *testing.T) {
	tracker := newTracker(t, "", fixtureBoot)
	started := applyAll(t, tracker, fixtures(t)[0])[0]
	log := &fixtureDCVLog{file: "fixture-log"}
	var events []lifecycleevents.Event
	enqueue := func(ev lifecycleevents.Event) error {
		events = append(events, ev)
		return nil
	}
	require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
	log.add(strings.Replace(dcvBindingLine, dcvSession, "console", 1))
	require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
	require.Len(t, events, 1)
	require.Equal(t, started.SessionUID, events[0].SessionUID)
	require.Equal(t, lifecycleevents.ActionDCVLinked, events[0].Action)

	// The next user's connection arrives before Event Log and the new DCV binding.
	tracker.now = func() time.Time { return fixtureBoot.Add(5 * time.Minute) }
	log.add(dcvPersonalConnect)
	require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
	require.Len(t, events, 2)
	require.Equal(t, "connection.connected", events[1].EventType)
	require.Empty(t, events[1].WindowsSessionUID)

	connectionUID := events[1].ConnectionUID
	connection := tracker.state.DCV.Connections[connectionUID]
	connection.WindowsSessionUID = started.SessionUID
	tracker.state.DCV.Connections[connectionUID] = connection
	tracker = newTracker(t, snapshot(t, tracker), fixtureBoot)
	log.add(dcvPersonalDisconnect)
	require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
	require.Len(t, events, 3)
	require.Equal(t, "connection.disconnected", events[2].EventType)
	require.Equal(t, connectionUID, events[2].ConnectionUID)
	require.Empty(t, events[2].WindowsSessionUID)
}

func TestDCVDisconnectKeepsOriginalWindowsLifetime(t *testing.T) {
	tracker := newTracker(t, "", fixtureBoot)
	now := fixtureBoot.Add(time.Minute)
	tracker.now = func() time.Time { return now }
	records := fixtures(t)
	first := applyAll(t, tracker, records[0])[0]
	log := &fixtureDCVLog{file: "fixture-log"}
	var events []lifecycleevents.Event
	enqueue := func(ev lifecycleevents.Event) error {
		events = append(events, ev)
		return nil
	}
	require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
	log.add(dcvBindingLine, dcvOldConnect)
	require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
	require.Len(t, events, 2)
	require.Equal(t, first.SessionUID, events[1].WindowsSessionUID)
	applyAll(t, tracker, records[3])

	now = fixtureBoot.Add(5 * time.Minute)
	start := records[0]
	start.RecordID = records[3].RecordID + 1
	start.OccurredAt = now.Add(-10 * time.Second).UnixMilli()
	start.Account.Name = "fixture-next-user"
	second := applyAll(t, tracker, start)[0]
	log.add(strings.Replace(dcvBindingLine, dcvBindingTime, now.Add(-time.Second).In(time.Local).Format(dcvLogTimeLayout), 1), dcvNewConnect)
	require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
	require.Len(t, events, 4)
	require.Equal(t, second.SessionUID, events[3].WindowsSessionUID)

	tracker = newTracker(t, snapshot(t, tracker), fixtureBoot)
	tracker.now = func() time.Time { return now }
	log.add(dcvOldDisconnect, strings.Replace(dcvOldDisconnect, "Client 3 ", "Client 4 ", 1))
	require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
	require.Len(t, events, 6)
	require.Equal(t, events[1].ConnectionUID, events[4].ConnectionUID)
	require.Equal(t, first.SessionUID, events[4].WindowsSessionUID)
	require.Empty(t, events[5].WindowsSessionUID)
}

func TestClearDCVDiscardsAttachedAndPendingLinks(t *testing.T) {
	tracker := newTracker(t, "", fixtureBoot)
	records := fixtures(t)
	applyAll(t, tracker, records[0])
	log := &fixtureDCVLog{file: "fixture-log"}
	enqueue := func(lifecycleevents.Event) error { return nil }
	require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
	log.add(dcvBindingLine, strings.Replace(dcvBindingLine, "windows-session-id: 2", "windows-session-id: 3", 1))
	require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
	tracker = newTracker(t, snapshot(t, tracker), fixtureBoot)
	require.NotNil(t, tracker.state.Open[2].DCVLink)
	require.Contains(t, tracker.state.DCV.Links, uint32(3))
	tracker.ClearDCV()

	start := records[0]
	start.WindowsSessionID = 3
	start.RecordID = records[1].RecordID + 1
	events := applyAll(t, tracker, records[1], start)
	require.Len(t, events, 2)
	for _, ev := range events {
		require.Nil(t, ev.DCV)
	}
	require.Nil(t, tracker.state.DCV)
}

func TestDCVInvalidLinkDoesNotDropWindowsEvents(t *testing.T) {
	tracker := newTracker(t, "", fixtureBoot)
	records := fixtures(t)
	log := &fixtureDCVLog{file: "fixture-log"}
	fwd := boundedForwarder{queue: make(chan *message.Message, 3)}
	enqueue := dcvSubmit(fwd)
	_, err := tracker.Process(records[0], enqueue)
	require.NoError(t, err)
	require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
	log.add(strings.Replace(dcvBindingLine, dcvSession, "192.0.2.42", 1))
	require.Equal(t, DCVPoll{Skipped: 1, Build: "25352"}, pollFixtureDCV(t, tracker, log, enqueue))
	_, err = tracker.Process(records[1], enqueue)
	require.NoError(t, err)
	require.Len(t, fwd.queue, 2)
	<-fwd.queue
	_, vdi := decode(t, <-fwd.queue)
	require.Equal(t, "session.active", vdi["event_type"])
	require.NotContains(t, vdi, "dcv")
}

func TestDCVUnrecognizedLinesAreCounted(t *testing.T) {
	for _, tc := range []struct{ name, line, build string }{
		{"unknown client shape", dcvUnknownClient, "25352"},
		{"unsafe session ID", strings.Replace(dcvOldConnect, dcvSession, "unsafe/session", 1), "25352"},
		{"invalid line", "invalid fixture record", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tracker := newTracker(t, "", fixtureBoot)
			log := &fixtureDCVLog{file: "fixture-log"}
			fwd := boundedForwarder{queue: make(chan *message.Message, 1)}
			enqueue := dcvSubmit(fwd)
			require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
			log.add(tc.line, strings.Replace(dcvOldConnect, " 25352 ", " 99999 ", 1))
			require.Equal(t, DCVPoll{Skipped: 1, Build: tc.build}, pollFixtureDCV(t, tracker, log, enqueue))
			require.Len(t, fwd.queue, 1)
			_, vdi := decode(t, <-fwd.queue)
			require.Equal(t, "connection.connected", vdi["event_type"])
		})
	}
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
	log.add(dcvSystemBindingLine, dcvOldConnect, dcvOldConnect)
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

	connections := make(map[string]dcvConnection)
	for i := range maxDCVConnections + 1 {
		connections[time.Unix(int64(i), 0).String()] = dcvConnection{}
	}
	links := make(map[uint32]dcvLink)
	for i := range maxSessions + 1 {
		links[uint32(i+1)] = dcvLink{SessionID: dcvSession, ObservedAt: fixtureBoot.UnixMilli()}
	}
	for _, tc := range []struct {
		name  string
		state dcvState
	}{
		{"empty file", dcvState{}},
		{"negative offset", dcvState{File: "fixture-log", Offset: -1}},
		{"too many connections", dcvState{File: "fixture-log", Connections: connections}},
		{"too many pending links", dcvState{File: "fixture-log", Links: links}},
		{"zero session in pending link", dcvState{File: "fixture-log", Links: map[uint32]dcvLink{0: {SessionID: dcvSession, ObservedAt: fixtureBoot.UnixMilli()}}}},
		{"invalid pending link ID", dcvState{File: "fixture-log", Links: map[uint32]dcvLink{2: {SessionID: "unsafe/session", ObservedAt: fixtureBoot.UnixMilli()}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tracker.state.DCV = &tc.state
			_, err := Restore(snapshot(t, tracker), fixtureBoot, fixtureAgentAccount, func() time.Time { return fixtureBoot })
			require.Error(t, err)
		})
	}
}

func TestRestoreClearsInvalidDCVLifetimeLink(t *testing.T) {
	tracker := newTracker(t, "", fixtureBoot)
	logon := fixtures(t)[0]
	applyAll(t, tracker, logon)
	s := tracker.state.Open[logon.WindowsSessionID]
	s.DCVLink = &dcvLink{SessionID: "192.0.2.42", ObservedAt: fixtureBoot.UnixMilli() + 3000, BindingAt: fixtureBoot.UnixMilli() + 2125}
	tracker.state.Open[logon.WindowsSessionID] = s
	restored := newTracker(t, snapshot(t, tracker), fixtureBoot)
	require.Nil(t, restored.state.Open[logon.WindowsSessionID].DCVLink)
}

func TestDCVPersonalDuplicatesRestartAndReplay(t *testing.T) {
	tracker := newTracker(t, "", fixtureBoot)
	log := &fixtureDCVLog{file: "fixture-log"}
	var got []lifecycleevents.Event
	enqueue := func(ev lifecycleevents.Event) error {
		got = append(got, ev)
		return nil
	}
	require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
	before := snapshot(t, tracker)
	log.add(dcvPersonalConnect, dcvPersonalConnect)
	require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
	require.Len(t, got, 1)
	restored := newTracker(t, snapshot(t, tracker), fixtureBoot)
	require.Empty(t, pollFixtureDCV(t, restored, log, enqueue))
	require.Len(t, got, 1)
	log.add(dcvPersonalDisconnect, dcvPersonalReconnect)
	require.Empty(t, pollFixtureDCV(t, restored, log, enqueue))
	require.Len(t, got, 3)
	require.Equal(t, "connection.connected", got[0].EventType)
	require.Equal(t, "connection.disconnected", got[1].EventType)
	require.Equal(t, "connection.connected", got[2].EventType)
	require.Equal(t, got[0].ConnectionUID, got[1].ConnectionUID)
	require.NotEqual(t, got[0].ConnectionUID, got[2].ConnectionUID)
	for _, ev := range got {
		require.Equal(t, got[0].SessionUID, ev.SessionUID)
		require.Nil(t, ev.User)
	}

	replayed := newTracker(t, before, fixtureBoot)
	require.Empty(t, pollFixtureDCV(t, replayed, log, enqueue))
	require.Len(t, got, 6)
	require.Equal(t, got[:3], got[3:], "crash replay must resend the same identities")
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
	log.add(dcvSystemBindingLine, dcvOldConnect)
	require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
	require.Len(t, events, 2)
	started, connected := events[0], events[1]
	require.NotEqual(t, started.SessionUID, connected.SessionUID)
	require.Nil(t, connected.User)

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
	require.Equal(t, connected.SessionUID, next.SessionUID)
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
		log.add(dcvSystemBindingLine)
		require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
		before := snapshot(t, tracker)
		log.data = append(log.data, dcvOldConnect...)
		log.err = errors.New("private fixture error marker")
		poll, err := tracker.PollDCV(log, enqueue)
		require.ErrorIs(t, err, ErrDCVRead)
		require.Empty(t, poll)
		require.Equal(t, before, snapshot(t, tracker))
		log.err = ErrDCVUnavailable
		poll, err = tracker.PollDCV(log, enqueue)
		require.ErrorIs(t, err, ErrDCVUnavailable)
		require.Empty(t, poll)
		require.Equal(t, before, snapshot(t, tracker))
		for _, chunk := range []fixtureDCVChunk{
			{File: log.file, Size: int64(len(log.data)), Consumed: -1},
			{File: log.file, Size: int64(len(log.data)), Consumed: int64(len(log.data))},
		} {
			poll, err = tracker.PollDCV(chunk, enqueue)
			require.ErrorIs(t, err, ErrDCVResponse)
			require.Empty(t, poll)
			require.Equal(t, before, snapshot(t, tracker))
		}
		log.err = nil
		require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
		require.Equal(t, before, snapshot(t, tracker))
		require.Empty(t, got)
		log.data = append(log.data, '\r', '\n')
		require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
		require.Len(t, got, 1)
		require.Nil(t, got[0].User)

		log.file, log.data = "rotated-fixture-log", nil
		log.add(dcvPersonalConnect)
		require.Equal(t, DCVPoll{Rotated: true}, pollFixtureDCV(t, tracker, log, enqueue))
		require.Len(t, got, 1)
		require.Equal(t, open, tracker.state.Open[2])
		require.Zero(t, tracker.state.DCV.Offset)
		require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
		require.Len(t, got, 2)
		require.Equal(t, "connection.connected", got[1].EventType)
		require.Nil(t, got[1].User)
		log.data = nil
		require.Equal(t, DCVPoll{Rotated: true}, pollFixtureDCV(t, tracker, log, enqueue))
		require.Zero(t, tracker.state.DCV.Offset)
		require.Len(t, got, 2)
		log.add(dcvPersonalDisconnect)
		require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
		require.Len(t, got, 3)
		require.Equal(t, "connection.disconnected", got[2].EventType)
		require.Equal(t, got[1].ConnectionUID, got[2].ConnectionUID)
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
				log.data = bytes.Repeat([]byte{'x'}, 2*maxDCVRead+maxDCVLineLength+2)
				require.Equal(t, DCVPoll{Skipped: 1}, pollFixtureDCV(t, tracker, log, enqueue))
				require.Equal(t, int64(maxDCVRead), tracker.state.DCV.Offset)
				require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue), "the same line still has no newline")
				require.Equal(t, int64(2*maxDCVRead), tracker.state.DCV.Offset)
				require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue), "the tail is still part of the same line")
				require.Equal(t, int64(len(log.data)), tracker.state.DCV.Offset)
			} else {
				log.add(dcvOldConnect)
				log.data = append(log.data, "old partial fixture line"...)
				require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
			}
			require.Empty(t, got)
			log.add("fragment", dcvSystemBindingLine, dcvNewConnect)
			require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
			require.Len(t, got, 1)
			require.Equal(t, "7", got[0].DCV.ConnectionID)
			require.Nil(t, got[0].User)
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
		log.add(dcvSystemBindingLine, dcvOldConnect)
		require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
		require.Len(t, got, 1)
		opened := got[0]
		require.NotEqual(t, session.SessionUID, opened.SessionUID)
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
		log.add(dcvSystemBindingLine)
		for i := range maxDCVConnections {
			client := "Client " + strconv.Itoa(100+i) + " "
			log.add(strings.Replace(dcvNewConnect, "Client 7 ", client, 1))
		}
		require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
		require.Len(t, got, maxDCVConnections)
		require.Nil(t, got[0].User)
		log.add(dcvOldConnect)
		require.Equal(t, DCVPoll{Evicted: 1}, pollFixtureDCV(t, tracker, log, enqueue))
		require.Len(t, got, maxDCVConnections+1)
		require.Len(t, tracker.state.DCV.Connections, maxDCVConnections)
		require.NotContains(t, tracker.state.DCV.Connections, got[0].ConnectionUID)
		trigger := got[len(got)-1]
		require.Equal(t, "connection.connected", trigger.EventType)
		require.Nil(t, trigger.User)
		require.NotEqual(t, session.SessionUID, trigger.SessionUID)
		require.True(t, strings.HasPrefix(trigger.SessionUID, "ses_"))
		log.add(dcvNewDisconnect)
		require.Empty(t, pollFixtureDCV(t, tracker, log, enqueue))
		require.Len(t, got, maxDCVConnections+2)
		later := got[len(got)-1]
		require.Equal(t, "connection.disconnected", later.EventType)
		require.Equal(t, trigger.SessionUID, later.SessionUID)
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
