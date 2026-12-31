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

const fixtureAgentAccount = `.\ddagentuser`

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
		o, err := ParseLocalSessionManagerXML(fixture(t, kind), fixtureAgentAccount)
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
			Account:          Account{Name: "alice", Domain: "EXAMPLE"},
		}, o)
	}
	raw := string(fixture(t, Logon))
	parse := func(raw string) (Observation, error) {
		return ParseLocalSessionManagerXML([]byte(raw), fixtureAgentAccount)
	}
	for _, value := range []string{"SYSTEM", "NT AUTHORITY\\sYsTeM"} {
		_, err := parse(strings.Replace(raw, `EXAMPLE\alice`, value, 1))
		require.ErrorIs(t, err, ErrIgnoredEvent)
	}
	_, err := parse(strings.Replace(raw, "<EventID>21", "<EventID>99", 1))
	require.ErrorIs(t, err, ErrIgnoredEvent)
	_, err = parse(strings.Replace(raw, "2026-01-15T08:00:01.1250000Z", "malformed-fixture-marker", 1))
	require.EqualError(t, err, "invalid LocalSessionManager event")
	local, err := parse(strings.Replace(raw, "08:00:01.1250000Z", "03:00:01.1250000-05:00", 1))
	require.NoError(t, err)
	require.Equal(t, fixtures(t)[0].OccurredAt, local.OccurredAt)
}

func TestParseSessionAccount(t *testing.T) {
	raw := string(fixture(t, Logon))
	raw = strings.Replace(raw, "</System>", `<Security UserID="S-1-5-21-000-000-000-000"/></System>`, 1)
	for _, tc := range []struct {
		label, user, service string
		want                 Account
	}{
		{"trim the record", `  EXAMPLE\alice  `, fixtureAgentAccount, Account{Name: "alice", Domain: "EXAMPLE"}},
		{"no domain", "Alice Smith", fixtureAgentAccount, Account{Name: "Alice Smith"}},
		{"empty", "", fixtureAgentAccount, Account{}},
		{"well-known authority", `nt authority\Local Service`, fixtureAgentAccount, Account{}},
		{"service domain", `NT SERVICE\fixture`, fixtureAgentAccount, Account{}},
		{"window manager", `Window Manager\DWM-1`, fixtureAgentAccount, Account{}},
		{"font driver host", `Font Driver Host\UMFD-1`, fixtureAgentAccount, Account{}},
		{"machine account", `EXAMPLE\fixture$`, fixtureAgentAccount, Account{}},
		{"matches Agent account", `EXAMPLE\DDAgentUser`, fixtureAgentAccount, Account{}},
		{"Agent account unknown", `EXAMPLE\alice`, "", Account{}},
		{"multiple separators", `EXAMPLE\sub\alice`, fixtureAgentAccount, Account{}},
		{"UPN", "alice@example.invalid", fixtureAgentAccount, Account{}},
	} {
		t.Run(tc.label, func(t *testing.T) {
			input := strings.Replace(raw, `EXAMPLE\alice`, tc.user, 1)
			o, err := ParseLocalSessionManagerXML([]byte(input), tc.service)
			require.NoError(t, err)
			require.Equal(t, Observation{Kind: Logon, OccurredAt: fixtureBoot.UnixMilli() + 1125, WindowsSessionID: 2, RecordID: 1, Account: tc.want}, o)
		})
	}
}

func newTracker(t *testing.T, cached string, boot time.Time) *Tracker {
	t.Helper()
	tracker, err := Restore(cached, boot, fixtureAgentAccount, func() time.Time { return fixtureBoot.Add(time.Minute) })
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
	const start = `{"incarnation":"0123456789abcdef0123456789abcdef","boot_times":[1768464000000]}`
	first := newTracker(t, start, fixtureBoot)
	want := applyAll(t, first, sequence...)
	require.Len(t, want, 4)
	for i, transition := range []struct{ eventType, action, eventUID string }{
		{"session.started", lifecycleevents.ActionSignedIn, "evt_6bab094ab53e4c9fc636d300b4217b14"},
		{"session.active", lifecycleevents.ActionDisconnected, "evt_3ecd4f70025038faf868dba2cf9c4309"},
		{"session.active", lifecycleevents.ActionReconnected, "evt_12928a48d11369e9f6e7e556b0b75a8f"},
		{"session.ended", lifecycleevents.ActionSignedOut, "evt_9a291e5e1877dbb3e2b42d1145fc1dc7"},
	} {
		require.Equal(t, transition.eventType, want[i].EventType)
		require.Equal(t, transition.action, want[i].Action)
		require.Equal(t, transition.eventUID, want[i].EventUID)
		require.Equal(t, "ses_43382e3659aa0d617cc2c9bf840ae968", want[i].SessionUID)
		require.Equal(t, "eventlog", want[i].Source)
		require.Equal(t, "exact", want[i].TimeQuality)
		require.Equal(t, &lifecycleevents.User{Name: "alice", Domain: "EXAMPLE", Verified: true}, want[i].User)
	}
	require.Equal(t, "disconnected", want[1].ConnectionState)
	require.Equal(t, "connected", want[2].ConnectionState)
	require.Equal(t, "eventlog", want[3].EndSource)
	require.Equal(t, records[3].OccurredAt, *want[3].EndedAt)
	require.Nil(t, want[3].ConnectionCount)
	require.Nil(t, want[3].ConnectedDurationMS)
	split := newTracker(t, start, fixtureBoot)
	applyAll(t, split, sequence[0])
	cached := snapshot(t, split)
	for _, withAccount := range []bool{true, false} {
		replay := append([]Observation(nil), sequence...)
		if !withAccount {
			for i := 1; i < len(replay); i++ {
				replay[i].Account = Account{}
			}
		} else {
			replay[1].Account = Account{Name: "ALICE", Domain: "example"}
		}
		restored := newTracker(t, cached, fixtureBoot.Add(15*time.Second))
		require.Equal(t, want[1:], applyAll(t, restored, replay...))
		require.NotContains(t, snapshot(t, restored), "alice")
	}
}

func TestAzureVirtualDesktopSessionLifecycle(t *testing.T) {
	parse := func(raw []byte) Observation {
		t.Helper()
		o, err := ParseLocalSessionManagerXML(raw, fixtureAgentAccount)
		require.NoError(t, err)
		return o
	}
	var records []Observation
	var logonXML string
	for _, tc := range []struct {
		kind Kind
		seq  uint64
	}{
		{Logon, 1}, {Disconnect, 3}, {Reconnect, 4}, {Logoff, 5},
	} {
		raw, err := os.ReadFile(fmt.Sprintf("testdata/avd-lsm-%d.xml", tc.kind))
		require.NoError(t, err)
		o := parse(raw)
		require.Equal(t, Observation{
			Kind:             tc.kind,
			OccurredAt:       fixtureBoot.Add(time.Duration(tc.seq)*time.Second + 125*time.Millisecond).UnixMilli(),
			WindowsSessionID: 2,
			RecordID:         tc.seq,
			Account:          Account{Name: "alice", Domain: "PILOT"},
		}, o)
		records = append(records, o)
		if tc.kind == Logon {
			logonXML = string(raw)
		}
	}
	second := parse([]byte(strings.NewReplacer(
		"PILOT\\alice", "PILOT\\bob", "<SessionID>2", "<SessionID>3",
		"<EventRecordID>1", "<EventRecordID>2", "08:00:01.125", "08:00:02.125",
	).Replace(logonXML)))
	reused := records[0]
	reused.RecordID, reused.OccurredAt, reused.Account.Name = 6, records[3].OccurredAt+1000, "carol"
	sequence := []Observation{records[0], second, records[1], records[2], records[3], reused}
	build := func(ev lifecycleevents.Event) []byte {
		t.Helper()
		body, err := lifecycleevents.BuildPayload("fixture-host", lifecycleevents.ProductAzureVirtualDesktop, ev)
		require.NoError(t, err)
		return body
	}

	tracker := newTracker(t, "", fixtureBoot)
	before := applyAll(t, tracker, sequence[:3]...)
	require.Len(t, before, 3)
	cached := snapshot(t, tracker)
	after := applyAll(t, tracker, sequence[3:]...)
	require.Len(t, after, 3)
	events := append(before, after...)
	var payloads []map[string]any
	for i, name := range []string{"alice", "bob", "alice", "alice", "alice", "carol"} {
		vdi := vdiPayloadFromBody(t, build(events[i]))
		require.Equal(t, "azure", vdi["provider"])
		require.Equal(t, "azure_virtual_desktop", vdi["product"])
		require.Equal(t, map[string]any{"name": name, "domain": "PILOT"}, vdi["user"])
		payloads = append(payloads, vdi)
	}
	aliceUID := payloads[0]["session_uid"]
	require.NotEqual(t, aliceUID, payloads[1]["session_uid"])
	for _, vdi := range payloads[2:5] {
		require.Equal(t, aliceUID, vdi["session_uid"])
	}
	require.Equal(t, "session.active", payloads[2]["event_type"])
	require.Equal(t, "disconnected", payloads[2]["connection_state"])
	require.NotContains(t, payloads[2], "ended_at")
	require.Equal(t, "session.active", payloads[3]["event_type"])
	require.Equal(t, "connected", payloads[3]["connection_state"])
	require.Equal(t, "session.ended", payloads[4]["event_type"])
	require.Equal(t, float64(records[3].OccurredAt), payloads[4]["ended_at"])
	require.Equal(t, "session.started", payloads[5]["event_type"])
	require.NotEqual(t, aliceUID, payloads[5]["session_uid"])

	restored := newTracker(t, cached, fixtureBoot)
	replay := applyAll(t, restored, sequence...)
	require.Len(t, replay, len(after))
	for i, ev := range replay {
		require.Equal(t, build(after[i]), build(ev))
	}
	require.Empty(t, applyAll(t, newTracker(t, snapshot(t, restored), fixtureBoot), sequence...))

	upn := parse([]byte(strings.Replace(logonXML, "PILOT\\alice", "alice@example.invalid", 1)))
	require.Empty(t, upn.Account)
	unattributed := applyAll(t, newTracker(t, "", fixtureBoot), upn)
	require.Len(t, unattributed, 1)
	body := build(unattributed[0])
	require.Contains(t, string(body), "Azure Virtual Desktop: Windows session started")
	require.NotContains(t, string(body), "alice@example.invalid")
	require.NotContains(t, vdiPayloadFromBody(t, body), "user")
}

func TestConflictingAccountClearsLifetimeAttribution(t *testing.T) {
	records := fixtures(t)
	records[1].Account = Account{Name: "bob", Domain: "EXAMPLE"}
	tracker := newTracker(t, "", fixtureBoot)
	require.NotNil(t, applyAll(t, tracker, records[0])[0].User)
	disconnected := applyAll(t, tracker, records[1])
	require.Len(t, disconnected, 1)
	require.Nil(t, disconnected[0].User)
	tracker = newTracker(t, snapshot(t, tracker), fixtureBoot)
	rest := applyAll(t, tracker, records[2:]...)
	require.Len(t, rest, 2)
	for _, ev := range rest {
		require.Nil(t, ev.User)
	}
}

func TestRestoreWithoutValidAccount(t *testing.T) {
	records := fixtures(t)
	records[0].Account = Account{}
	tracker := newTracker(t, "", fixtureBoot)
	applyAll(t, tracker, records[0])
	old := snapshot(t, tracker)
	require.NotContains(t, old, "user_name")
	valid := strings.Replace(old, `"started_at":`, `"user_name":"alice","user_domain":"EXAMPLE","started_at":`, 1)
	invalid := strings.Replace(valid, `"user_name":"alice"`, `"user_name":"S-1-5-21-000-000-000-000"`, 1)
	require.NotEqual(t, old, valid)
	for _, tc := range []struct{ cached, serviceAccount string }{
		{old, fixtureAgentAccount},
		{invalid, fixtureAgentAccount},
		{valid, `.\ALICE`},
	} {
		restored, err := Restore(tc.cached, fixtureBoot, tc.serviceAccount, func() time.Time { return fixtureBoot.Add(time.Minute) })
		require.NoError(t, err)
		require.NotContains(t, snapshot(t, restored), "user_name")
		require.NotContains(t, snapshot(t, restored), "user_domain")
		ev := applyAll(t, restored, records[1])[0]
		require.Nil(t, ev.User)
		body, err := lifecycleevents.BuildPayload("fixture-host", lifecycleevents.ProductWorkSpaces, ev)
		require.NoError(t, err)
		require.Contains(t, string(body), `"title":"WorkSpaces: Windows session disconnected"`)
	}
}

func TestReusedSessionIDHasNewAccount(t *testing.T) {
	for _, tcase := range []string{"after logoff", "after a gap"} {
		t.Run(tcase, func(t *testing.T) {
			records := fixtures(t)
			tracker := newTracker(t, "", fixtureBoot)
			alice := applyAll(t, tracker, records[0])[0]
			if tcase == "after logoff" {
				ended := applyAll(t, tracker, records[3])[0]
				require.Equal(t, alice.User, ended.User)
				late := records[1]
				late.RecordID = 5
				late.OccurredAt = records[3].OccurredAt + 1
				require.Empty(t, applyAll(t, tracker, late))
			} else {
				tracker.MarkGap()
			}
			start, disconnect := records[0], records[1]
			start.RecordID, disconnect.RecordID = 6, 7
			start.OccurredAt += time.Minute.Milliseconds()
			disconnect.OccurredAt += time.Minute.Milliseconds()
			start.Account, disconnect.Account = Account{Name: "bob", Domain: "EXAMPLE"}, Account{}
			bob := applyAll(t, tracker, start, disconnect)
			require.Len(t, bob, 2)
			require.NotEqual(t, alice.SessionUID, bob[0].SessionUID)
			require.Equal(t, bob[0].SessionUID, bob[1].SessionUID)
			for _, ev := range bob {
				require.Equal(t, &lifecycleevents.User{Name: "bob", Domain: "EXAMPLE", Verified: true}, ev.User)
			}
		})
	}
}

func TestReusedSessionIDWithoutBoundariesAfterGap(t *testing.T) {
	records := fixtures(t)
	tracker := newTracker(t, "", fixtureBoot)
	alice := applyAll(t, tracker, records[0])[0]
	cached := snapshot(t, tracker)
	tracker.MarkGap()
	tracker = newTracker(t, snapshot(t, tracker), fixtureBoot)

	// The gap hides Alice's logoff and Bob's logon on the same session ID.
	disconnect := records[1]
	disconnect.RecordID = records[0].RecordID + 3
	disconnect.OccurredAt = records[3].OccurredAt + time.Second.Milliseconds()
	disconnect.Account = Account{}
	events := applyAll(t, tracker, disconnect)
	require.Len(t, events, 1)
	require.Equal(t, alice.SessionUID, events[0].SessionUID)
	withoutGap := applyAll(t, newTracker(t, cached, fixtureBoot), disconnect)
	require.Equal(t, withoutGap[0].EventUID, events[0].EventUID)
	body, err := lifecycleevents.BuildPayload("fixture-host", lifecycleevents.ProductWorkSpaces, events[0])
	require.NoError(t, err)
	require.Contains(t, string(body), "WorkSpaces: Windows session disconnected")
	require.Nil(t, events[0].User)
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
	body, err := lifecycleevents.BuildPayload("fixture-host", lifecycleevents.ProductWorkSpaces, unmatched)
	require.NoError(t, err)
	require.NotContains(t, string(body), `"coverage_status"`)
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
	later.Account = Account{Name: "bob", Domain: "EXAMPLE"}
	ended := applyAll(t, tracker, later)
	require.Len(t, ended, 1)
	require.Equal(t, "session.ended", ended[0].EventType)
	body, err := lifecycleevents.BuildPayload("fixture-host", lifecycleevents.ProductWorkSpaces, ended[0])
	require.NoError(t, err)
	require.NotContains(t, string(body), `"coverage_status"`)
	require.Nil(t, ended[0].StartedAt)
	require.Equal(t, later.OccurredAt, *ended[0].EndedAt)
	require.NotEqual(t, first[1].SessionUID, ended[0].SessionUID)
	require.Equal(t, &lifecycleevents.User{Name: "bob", Domain: "EXAMPLE", Verified: true}, ended[0].User)
	require.NotContains(t, snapshot(t, tracker), "bob")
	require.Equal(t, ended, applyAll(t, newTracker(t, cached, fixtureBoot), later))
	require.Empty(t, applyAll(t, newTracker(t, snapshot(t, tracker), fixtureBoot), later))
}

func TestGapPayloadsOmitCoverageStatus(t *testing.T) {
	records := fixtures(t)
	tracker := newTracker(t, "", fixtureBoot)
	require.Len(t, applyAll(t, tracker, records[0]), 1)
	tracker.MarkGap()
	tracker = newTracker(t, snapshot(t, tracker), fixtureBoot)
	overlapping := applyAll(t, tracker, records[3])
	require.Len(t, overlapping, 1)
	require.Equal(t, "session.ended", overlapping[0].EventType)

	start, end := records[0], records[3]
	start.RecordID, end.RecordID = 5, 6
	start.OccurredAt += time.Minute.Milliseconds()
	end.OccurredAt += time.Minute.Milliseconds()
	later := applyAll(t, tracker, start, end)
	require.Len(t, later, 2)
	require.Equal(t, "session.started", later[0].EventType)
	require.Equal(t, "session.ended", later[1].EventType)
	for _, ev := range append(overlapping, later...) {
		body, err := lifecycleevents.BuildPayload("fixture-host", lifecycleevents.ProductWorkSpaces, ev)
		require.NoError(t, err)
		require.NotContains(t, string(body), `"coverage_status"`)
	}
}

func TestRestoreRejectsOpenLifetimeWithoutStart(t *testing.T) {
	start := fixtures(t)[0]
	tracker := newTracker(t, "", fixtureBoot)
	require.Len(t, applyAll(t, tracker, start), 1)
	s := tracker.state.Open[start.WindowsSessionID]
	s.StartedAt = nil
	tracker.state.Open[start.WindowsSessionID] = s
	missing := snapshot(t, tracker)
	for _, tc := range []struct{ name, data string }{
		{"missing", missing},
		{"null", strings.Replace(missing, `"uid":`, `"started_at":null,"uid":`, 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			restored, err := Restore(tc.data, fixtureBoot, fixtureAgentAccount, time.Now)
			if restored != nil {
				next := start
				next.RecordID++
				require.NotPanics(t, func() { applyAll(t, restored, next) })
			}
			require.EqualError(t, err, "invalid WorkSpaces lifecycle checkpoint")
			require.Nil(t, restored)
		})
	}
}

func logons(n int) []Observation {
	records := make([]Observation, n)
	for i := range records {
		records[i] = Observation{
			Kind:             Logon,
			WindowsSessionID: uint32(i + 2),
			RecordID:         uint64(i + 1),
			OccurredAt:       fixtureBoot.Add(time.Duration(i+1) * time.Second).UnixMilli(),
			Account:          Account{Name: fmt.Sprintf("user%03d", i+1), Domain: "EXAMPLE"},
		}
	}
	return records
}

func TestEarliestOpenSessionKeepsUIDPast64(t *testing.T) {
	tracker := newTracker(t, "", fixtureBoot)
	records := logons(65)
	started := applyAll(t, tracker, records...)
	require.Len(t, started, 65)
	tracker = newTracker(t, snapshot(t, tracker), fixtureBoot)
	require.Len(t, tracker.state.Open, 65)

	for _, transition := range []struct {
		kind      Kind
		eventType string
		state     string
	}{
		{Disconnect, "session.active", "disconnected"},
		{Reconnect, "session.active", "connected"},
		{Logoff, "session.ended", ""},
	} {
		record := Observation{
			Kind:             transition.kind,
			WindowsSessionID: records[0].WindowsSessionID,
			RecordID:         uint64(len(records) + 1),
			OccurredAt:       fixtureBoot.Add(time.Duration(len(records)+1) * time.Second).UnixMilli(),
		}
		records = append(records, record)
		events := applyAll(t, tracker, record)
		require.Len(t, events, 1)
		require.Equal(t, transition.eventType, events[0].EventType)
		require.Equal(t, transition.state, events[0].ConnectionState)
		require.Equal(t, started[0].SessionUID, events[0].SessionUID)
		require.Equal(t, started[0].StartedAt, events[0].StartedAt)
		require.Equal(t, &lifecycleevents.User{Name: "user001", Domain: "EXAMPLE", Verified: true}, events[0].User)
		tracker = newTracker(t, snapshot(t, tracker), fixtureBoot)
	}
	require.Empty(t, applyAll(t, tracker, records...))
}

func TestSessionRetentionBounds(t *testing.T) {
	t.Run("open", func(t *testing.T) {
		tracker := newTracker(t, "", fixtureBoot)
		records := logons(257)
		applyAll(t, tracker, records[:64]...)
		t.Logf("checkpoint with 64 open sessions: %d bytes", len(snapshot(t, tracker)))
		applyAll(t, tracker, records[64:256]...)
		cached := snapshot(t, tracker)
		t.Logf("checkpoint with 256 open sessions: %d bytes", len(cached))
		tracker = newTracker(t, cached, fixtureBoot)
		require.Len(t, tracker.state.Open, 256)

		oldestID := records[0].WindowsSessionID
		require.Contains(t, tracker.state.Open, oldestID)
		oldest := tracker.state.Open[oldestID]
		require.Len(t, applyAll(t, tracker, records[256]), 1)
		require.Len(t, tracker.state.Open, 256)
		require.NotContains(t, tracker.state.Open, oldestID)

		var oversized checkpoint
		require.NoError(t, json.Unmarshal([]byte(snapshot(t, tracker)), &oversized))
		oversized.Open[oldestID] = oldest
		data, err := json.Marshal(oversized)
		require.NoError(t, err)
		_, err = Restore(string(data), fixtureBoot, fixtureAgentAccount, time.Now)
		require.ErrorIs(t, err, errInvalidCheckpoint)

		transition := Observation{
			Kind: Disconnect, WindowsSessionID: oldestID, RecordID: 258,
			OccurredAt: fixtureBoot.Add(258 * time.Second).UnixMilli(),
		}
		require.Empty(t, applyAll(t, tracker, transition))
		transition.Kind, transition.RecordID, transition.OccurredAt = Logoff, 259, fixtureBoot.Add(259*time.Second).UnixMilli()
		ended := applyAll(t, tracker, transition)
		require.Len(t, ended, 1)
		require.Equal(t, "session.ended", ended[0].EventType)
		require.NotEqual(t, oldest.UID, ended[0].SessionUID)
	})

	t.Run("closed", func(t *testing.T) {
		tracker := newTracker(t, "", fixtureBoot)
		records := logons(65)
		applyAll(t, tracker, records...)
		for i := range records {
			records[i].Kind = Logoff
			records[i].RecordID += 65
			records[i].OccurredAt += (65 * time.Second).Milliseconds()
		}
		require.Len(t, applyAll(t, tracker, records[:64]...), 64)
		tracker = newTracker(t, snapshot(t, tracker), fixtureBoot)
		require.Len(t, tracker.state.Closed, 64)

		oldestID := records[0].WindowsSessionID
		require.Contains(t, tracker.state.Closed, oldestID)
		oldest := tracker.state.Closed[oldestID]
		require.Len(t, applyAll(t, tracker, records[64]), 1)
		require.Len(t, tracker.state.Closed, 64)
		require.NotContains(t, tracker.state.Closed, oldestID)

		var oversized checkpoint
		require.NoError(t, json.Unmarshal([]byte(snapshot(t, tracker)), &oversized))
		oversized.Closed[oldestID] = oldest
		data, err := json.Marshal(oversized)
		require.NoError(t, err)
		_, err = Restore(string(data), fixtureBoot, fixtureAgentAccount, time.Now)
		require.ErrorIs(t, err, errInvalidCheckpoint)
	})
}

func TestGapClearsCachedConnectionState(t *testing.T) {
	for _, tc := range []struct {
		name  string
		index int
	}{
		{"disconnected", 1},
		{"connected", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			records := fixtures(t)
			tracker := newTracker(t, "", fixtureBoot)
			first := applyAll(t, tracker, records[:tc.index+1]...)
			require.Len(t, first, tc.index+1)
			tracker.MarkGap()
			tracker = newTracker(t, snapshot(t, tracker), fixtureBoot)
			next := records[tc.index]
			next.RecordID++
			next.OccurredAt++
			got := applyAll(t, tracker, next)
			require.Len(t, got, 1)
			require.Equal(t, "session.active", got[0].EventType)
			require.Equal(t, tc.name, got[0].ConnectionState)
			require.Equal(t, first[0].SessionUID, got[0].SessionUID)
			require.Nil(t, got[0].User)
		})
	}
}

func TestIncreasingRecordIDsWinOverBackwardClock(t *testing.T) {
	records := fixtures(t)
	tracker := newTracker(t, "", fixtureBoot)
	require.Len(t, applyAll(t, tracker, records[0]), 1)
	for i := 1; i < len(records); i++ {
		records[i].OccurredAt = records[0].OccurredAt - int64(i)*time.Second.Milliseconds()
	}
	got := applyAll(t, tracker, records[1:]...)
	require.Len(t, got, 3)
	require.Equal(t, "disconnected", got[0].ConnectionState)
	require.Equal(t, "connected", got[1].ConnectionState)
	require.Equal(t, "session.ended", got[2].EventType)
	require.Equal(t, &records[3].OccurredAt, got[2].EndedAt)
	require.Equal(t, got[0].SessionUID, got[2].SessionUID)
	require.Empty(t, tracker.state.Open)
	require.Empty(t, applyAll(t, tracker, records...))
}

func TestLogonAfterBackwardClockOnReusedSessionID(t *testing.T) {
	for _, tc := range []struct {
		name  string
		start time.Duration
	}{
		{"after logoff time", 20 * time.Second},
		{"before logoff time", 5 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			records := fixtures(t)
			oldStart, oldEnd := records[0], records[3]
			oldStart.OccurredAt = fixtureBoot.Add(30 * time.Second).UnixMilli()
			oldEnd.RecordID = 2
			oldEnd.OccurredAt = fixtureBoot.Add(10 * time.Second).UnixMilli()
			tracker := newTracker(t, "", fixtureBoot)
			old := applyAll(t, tracker, oldStart, oldEnd)
			require.Len(t, old, 2)
			require.Equal(t, "session.ended", old[1].EventType)
			tracker = newTracker(t, snapshot(t, tracker), fixtureBoot)
			for i := range records {
				records[i].RecordID += 2
				records[i].OccurredAt = fixtureBoot.Add(tc.start + time.Duration(i)*time.Second).UnixMilli()
			}
			started := applyAll(t, tracker, records[0])
			require.Len(t, started, 1, "a new logon must survive the clock change")
			require.Equal(t, "session.started", started[0].EventType)
			require.NotEqual(t, old[0].SessionUID, started[0].SessionUID)
			transitions := applyAll(t, tracker, records[1:]...)
			require.Len(t, transitions, 3)
			require.Equal(t, lifecycleevents.ActionDisconnected, transitions[0].Action)
			require.Equal(t, lifecycleevents.ActionReconnected, transitions[1].Action)
			require.Equal(t, "session.ended", transitions[2].EventType)
			for _, event := range transitions {
				require.Equal(t, started[0].SessionUID, event.SessionUID)
			}
			tracker = newTracker(t, snapshot(t, tracker), fixtureBoot)
			require.Empty(t, applyAll(t, tracker, oldStart, oldEnd))
			require.Empty(t, applyAll(t, tracker, records...))
		})
	}
}

func TestEventLogResetChangesStreamIdentity(t *testing.T) {
	records := fixtures(t)[:2]
	tracker := newTracker(t, "", fixtureBoot)
	first := applyAll(t, tracker, records...)
	require.Len(t, first, 2)
	tracker = newTracker(t, snapshot(t, tracker), fixtureBoot)
	id, occurredAt := tracker.LastRecord()
	require.Equal(t, records[1].RecordID, id)
	require.Equal(t, records[1].OccurredAt, occurredAt)
	tracker.MarkGap()
	require.Empty(t, applyAll(t, tracker, records...), "ordinary replay must deduplicate")

	tracker.ResetStream()
	cached := snapshot(t, tracker)
	id, occurredAt = tracker.LastRecord()
	require.Zero(t, id)
	require.Zero(t, occurredAt)
	require.Empty(t, tracker.state.Open)
	second := applyAll(t, tracker, records...)
	require.Len(t, second, 2)
	id, occurredAt = tracker.LastRecord()
	require.Equal(t, records[1].RecordID, id)
	require.Equal(t, records[1].OccurredAt, occurredAt)
	require.NotEqual(t, first[0].SessionUID, second[0].SessionUID)
	require.Equal(t, second[0].SessionUID, second[1].SessionUID)
	for i := range first {
		require.NotEqual(t, first[i].EventUID, second[i].EventUID)
	}
	require.Equal(t, second, applyAll(t, newTracker(t, cached, fixtureBoot), records...))
	require.Empty(t, applyAll(t, newTracker(t, snapshot(t, tracker), fixtureBoot), records...))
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
	enqueue := func(ev lifecycleevents.Event) error {
		return lifecycleevents.Submit(forwarder, "fixture-host", lifecycleevents.ProductWorkSpaces, ev)
	}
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
		require.NotContains(t, vdi, "coverage_status")
		require.Equal(t, started["session_uid"], vdi["session_uid"])
	}
}

func vdiPayload(t *testing.T, msg *message.Message) map[string]any {
	t.Helper()
	vdi := vdiPayloadFromBody(t, msg.GetContent())
	require.Equal(t, map[string]any{"name": "alice", "domain": "EXAMPLE"}, vdi["user"])
	return vdi
}

func vdiPayloadFromBody(t *testing.T, body []byte) map[string]any {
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
	require.NoError(t, json.Unmarshal(body, &payload))
	vdi := payload.Data.Attributes.Attributes.Custom.VDI
	require.NotEmpty(t, vdi)
	require.NotRegexp(t, `(?i)\bS-1-[0-9]+-|\b[0-9]{1,3}(?:\.[0-9]{1,3}){3}\b`, body)
	for _, excluded := range []string{"upn", "Address", "EventXML", "LOCAL"} {
		require.NotContains(t, string(body), excluded)
	}
	return vdi
}
