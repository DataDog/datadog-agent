// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package workspaces

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	eventplatform "github.com/DataDog/datadog-agent/comp/forwarder/eventplatform/def"
	"github.com/DataDog/datadog-agent/pkg/logs/message"
	"github.com/DataDog/datadog-agent/pkg/vdi/lifecycleevents"
)

var fixtureBoot = time.Date(2026, 1, 15, 8, 0, 0, 0, time.UTC)

func fixture(t *testing.T, kind Kind) []byte {
	t.Helper()
	data, err := os.ReadFile(fmt.Sprintf("testdata/lsm-%d.xml", kind))
	require.NoError(t, err)
	return data
}

func fixtures(t *testing.T) []Observation {
	t.Helper()
	var out []Observation
	for _, kind := range []Kind{Logon, Disconnect, Reconnect, Logoff} {
		o, err := ParseLocalSessionManagerXML(fixture(t, kind))
		require.NoError(t, err)
		out = append(out, o)
	}
	return out
}

func TestParseLocalSessionManagerXML(t *testing.T) {
	for i, o := range fixtures(t) {
		require.Equal(t, Observation{
			Kind:             []Kind{Logon, Disconnect, Reconnect, Logoff}[i],
			OccurredAt:       fixtureBoot.Add(time.Duration(i+1)*time.Second + 125*time.Millisecond).UnixMilli(),
			WindowsSessionID: 2,
			RecordID:         uint64(i + 1),
		}, o)
	}
	raw := string(fixture(t, Logon))
	for _, value := range []string{"SYSTEM", "NT AUTHORITY\\sYsTeM"} {
		_, err := ParseLocalSessionManagerXML([]byte(strings.Replace(raw, "<SessionID>", "<User>"+value+"</User><SessionID>", 1)))
		require.ErrorIs(t, err, ErrIgnoredEvent)
	}
	_, err := ParseLocalSessionManagerXML([]byte(strings.Replace(raw, "<EventID>21", "<EventID>99", 1)))
	require.ErrorIs(t, err, ErrIgnoredEvent)
	_, err = ParseLocalSessionManagerXML([]byte(strings.Replace(raw, "2026-01-15T08:00:01.1250000Z", "malformed-fixture-marker", 1)))
	require.EqualError(t, err, "invalid LocalSessionManager event")
	local, err := ParseLocalSessionManagerXML([]byte(strings.Replace(raw, "08:00:01.1250000Z", "03:00:01.1250000-05:00", 1)))
	require.NoError(t, err)
	require.Equal(t, fixtures(t)[0].OccurredAt, local.OccurredAt)
}

func newTracker(t *testing.T, cached string, boot time.Time) *Tracker {
	t.Helper()
	tracker, err := Restore(cached, boot, func() time.Time { return fixtureBoot.Add(time.Minute) })
	require.NoError(t, err)
	return tracker
}

func snapshot(t *testing.T, tracker *Tracker) string {
	t.Helper()
	data, err := tracker.Checkpoint()
	require.NoError(t, err)
	return data
}

func applyAll(t *testing.T, tracker *Tracker, records ...Observation) []lifecycleevents.Event {
	t.Helper()
	var events []lifecycleevents.Event
	for _, record := range records {
		_, err := tracker.Process(record, func(ev lifecycleevents.Event) error {
			require.NoError(t, ev.Validate())
			events = append(events, ev)
			return nil
		})
		require.NoError(t, err)
	}
	return events
}

func TestSessionLifecycleAndReplay(t *testing.T) {
	records := fixtures(t)
	repeatReconnect, lateLogon := records[2], records[0]
	repeatReconnect.RecordID, records[3].RecordID, lateLogon.RecordID = 4, 5, 6
	sequence := append(append(records[:3:3], repeatReconnect, records[3]), lateLogon)
	first := newTracker(t, "", fixtureBoot)
	start := snapshot(t, first)
	want := applyAll(t, first, sequence...)
	require.Len(t, want, 4)
	for i, eventType := range []string{"session.started", "session.active", "session.active", "session.ended"} {
		require.Equal(t, eventType, want[i].EventType)
		require.Equal(t, want[0].SessionUID, want[i].SessionUID)
		require.Equal(t, "eventlog", want[i].Source)
		require.Equal(t, "exact", want[i].TimeQuality)
		require.Nil(t, want[i].ConnectionFields)
	}
	require.Equal(t, "disconnected", want[1].ConnectionState)
	require.Equal(t, "connected", want[2].ConnectionState)
	require.Equal(t, "eventlog", want[3].EndSource)
	require.Equal(t, records[3].OccurredAt, *want[3].EndedAt)
	require.Nil(t, want[3].ConnectionCount)
	require.Nil(t, want[3].ConnectedDurationMS)
	split := newTracker(t, start, fixtureBoot)
	before := applyAll(t, split, sequence[:2]...)
	after := applyAll(t, newTracker(t, snapshot(t, split), fixtureBoot.Add(15*time.Second)), sequence...)
	require.Equal(t, want, append(before, after...))
}

func TestIdentityIsolationAndUnmatchedEnd(t *testing.T) {
	start := fixtures(t)[0]
	tracker := newTracker(t, "", fixtureBoot)
	initial := snapshot(t, tracker)
	first := applyAll(t, tracker, start)[0]
	otherHost := applyAll(t, newTracker(t, "", fixtureBoot), start)[0]
	require.NotEqual(t, first.SessionUID, otherHost.SessionUID)
	otherBoot := newTracker(t, initial, fixtureBoot.Add(-time.Hour))
	require.NotEqual(t, first.SessionUID, applyAll(t, otherBoot, start)[0].SessionUID)
	start.RecordID++
	start.OccurredAt++
	reused := applyAll(t, tracker, start)
	require.Len(t, reused, 1)
	require.Equal(t, "session.started", reused[0].EventType)
	require.NotEqual(t, first.SessionUID, reused[0].SessionUID)

	logoff := fixtures(t)[3]
	unmatched := applyAll(t, newTracker(t, initial, fixtureBoot), logoff)[0]
	require.Equal(t, "session.ended", unmatched.EventType)
	require.Nil(t, unmatched.StartedAt)
	require.Equal(t, "partial", unmatched.CoverageStatus)
	require.Equal(t, unmatched, applyAll(t, newTracker(t, initial, fixtureBoot), logoff)[0])
}

func TestUnmatchedLogoffAfterCachedClosure(t *testing.T) {
	records := fixtures(t)
	tracker := newTracker(t, "", fixtureBoot)
	first := applyAll(t, tracker, records[0], records[3])
	require.Len(t, first, 2)
	cached := snapshot(t, tracker)
	tracker = newTracker(t, cached, fixtureBoot)
	require.Empty(t, applyAll(t, tracker, records[3]))
	stale := records[3]
	stale.RecordID++
	require.Empty(t, applyAll(t, tracker, stale))

	later := stale
	later.RecordID++
	later.OccurredAt += time.Second.Milliseconds()
	ended := applyAll(t, tracker, later)
	require.Len(t, ended, 1)
	require.Equal(t, "session.ended", ended[0].EventType)
	require.Equal(t, "partial", ended[0].CoverageStatus)
	require.Nil(t, ended[0].StartedAt)
	require.Equal(t, later.OccurredAt, *ended[0].EndedAt)
	require.NotEqual(t, first[1].SessionUID, ended[0].SessionUID)
	require.Equal(t, ended, applyAll(t, newTracker(t, cached, fixtureBoot), later))
	require.Empty(t, applyAll(t, newTracker(t, snapshot(t, tracker), fixtureBoot), later))
}

func TestGapCoverageDoesNotCarryIntoLaterSession(t *testing.T) {
	records := fixtures(t)
	tracker := newTracker(t, "", fixtureBoot)
	require.Len(t, applyAll(t, tracker, records[0]), 1)
	tracker.MarkGap()
	tracker = newTracker(t, snapshot(t, tracker), fixtureBoot)
	overlapping := applyAll(t, tracker, records[3])
	require.Len(t, overlapping, 1)
	require.Equal(t, "partial", overlapping[0].CoverageStatus)

	start, end := records[0], records[3]
	start.RecordID, end.RecordID = 5, 6
	start.OccurredAt += time.Minute.Milliseconds()
	end.OccurredAt += time.Minute.Milliseconds()
	later := applyAll(t, tracker, start, end)
	require.Len(t, later, 2)
	require.Equal(t, "session.started", later[0].EventType)
	require.Equal(t, "session.ended", later[1].EventType)
	require.Equal(t, "unavailable", later[0].CoverageStatus)
	require.Equal(t, "unavailable", later[1].CoverageStatus)
}

type boundedForwarder struct {
	eventplatform.Forwarder
	queue chan *message.Message
}

var errFull = errors.New("fixture forwarder full")

func (f boundedForwarder) SendEventPlatformEvent(msg *message.Message, kind string) error {
	if kind != eventplatform.EventTypeEventManagement {
		return errors.New("wrong forwarder route")
	}
	select {
	case f.queue <- msg:
		return nil
	default:
		return errFull
	}
}

func TestSubmissionDropAndPrivacy(t *testing.T) {
	tracker := newTracker(t, "", fixtureBoot)
	forwarder := boundedForwarder{queue: make(chan *message.Message, 1)}
	enqueue := func(ev lifecycleevents.Event) error { return lifecycleevents.Submit(forwarder, "fixture-host", ev) }
	records := fixtures(t)
	_, err := tracker.Process(records[0], enqueue)
	require.NoError(t, err)
	eventType, err := tracker.Process(records[1], enqueue)
	require.ErrorIs(t, err, errFull)
	require.Equal(t, "session.active", eventType)
	started := vdiPayload(t, <-forwarder.queue)
	for i, wantType := range []string{"session.active", "session.ended"} {
		_, err := tracker.Process(records[i+2], enqueue)
		require.NoError(t, err)
		vdi := vdiPayload(t, <-forwarder.queue)
		require.Equal(t, wantType, vdi["event_type"])
		require.Equal(t, "partial", vdi["coverage_status"])
		require.Equal(t, started["session_uid"], vdi["session_uid"])
	}
}

func vdiPayload(t *testing.T, msg *message.Message) map[string]any {
	t.Helper()
	var payload struct {
		Data struct {
			Attributes struct {
				Attributes struct {
					Custom struct {
						VDI map[string]any `json:"vdi"`
					} `json:"custom"`
				} `json:"attributes"`
			} `json:"attributes"`
		} `json:"data"`
	}
	body := msg.GetContent()
	require.NoError(t, json.Unmarshal(body, &payload))
	vdi := payload.Data.Attributes.Attributes.Custom.VDI
	require.NotEmpty(t, vdi)
	for _, excluded := range []string{`"user"`, "user.name", "user.domain", "upn", "Address", "EventXML", "LOCAL"} {
		require.NotContains(t, string(body), excluded)
	}
	return vdi
}
