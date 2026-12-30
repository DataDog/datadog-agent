// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package lifecycleevents

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	eventplatform "github.com/DataDog/datadog-agent/comp/forwarder/eventplatform/def"
	eventplatformimpl "github.com/DataDog/datadog-agent/comp/forwarder/eventplatform/impl"
	"github.com/DataDog/datadog-agent/pkg/logs/message"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

const fixtureHost = "fixture-host"

type fixture struct {
	Event
	UserVerified bool `json:"user_verified"`
}

func loadFixtures(t *testing.T) ([]fixture, []byte) {
	t.Helper()
	raw, err := os.ReadFile("testdata/workspaces_personal_lifecycle.json")
	require.NoError(t, err)
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var fixtures []fixture
	require.NoError(t, dec.Decode(&fixtures))
	for _, f := range fixtures {
		if f.User != nil {
			f.User.Verified = f.UserVerified
		}
	}
	return fixtures, raw
}

func TestSubmitWorkSpacesFixtures(t *testing.T) {
	var logs bytes.Buffer
	logger, err := log.LoggerFromWriterWithMinLevelAndLvlMsgFormat(&logs, log.DebugLvl)
	require.NoError(t, err)
	log.SetupLogger(logger, "debug")
	t.Cleanup(func() { log.SetupLogger(log.Default(), "off") })

	fixtures, raw := loadFixtures(t)
	assertNoRawData(t, raw)
	fwd := eventplatformimpl.NewNoopEventPlatformForwarder(nil)
	for _, f := range fixtures {
		require.NoError(t, Submit(fwd, fixtureHost, ProductWorkSpaces, f.Event))
	}
	queues := fwd.Purge()
	for eventType, msgs := range queues {
		if eventType != eventplatform.EventTypeEventManagement {
			require.Empty(t, msgs, eventType)
		}
	}
	msgs := queues[eventplatform.EventTypeEventManagement]
	require.Len(t, msgs, 10)

	wantTypes := []string{"session.started", "connection.connected", "connection.disconnected", "connection.connected", "session.active", "connection.disconnected", "session.ended", "session.discovered", "session.ended", "session.ended"}
	wantSources := []string{"eventlog", "dcv_list_connections", "dcv_server_log", "dcv_list_connections", "wts", "dcv_server_log", "eventlog", "reconciliation", "reconciliation", "eventlog"}
	wantConnections := []string{"", "c-fixture-1", "c-fixture-1", "c-fixture-2", "", "c-fixture-2", "", "", "", ""}
	var payloads []map[string]any
	for i, msg := range msgs {
		body := msg.GetContent()
		assertNoRawData(t, body)
		attrs, vdi := decodePayload(t, body)
		require.NotContains(t, vdi, "coverage_status", fixtures[i].EventUID)
		payloads = append(payloads, vdi)
		require.Equal(t, wantTypes[i], vdi["event_type"])
		require.Equal(t, wantSources[i], vdi["source"])
		require.Equal(t, fixtures[i].EventUID, vdi["event_uid"])
		require.Equal(t, fixtures[i].SessionUID, vdi["session_uid"])
		if i < 7 {
			require.Equal(t, "s-fixture-1", vdi["session_uid"])
		}
		if i == 4 {
			require.Equal(t, "WorkSpaces: Session state updated", attrs["title"])
			require.Equal(t, "Session state updated on fixture-host.", attrs["message"])
		} else {
			detail := "Windows session " + fixtures[i].SessionUID
			if wantConnections[i] != "" {
				detail += ", DCV connection " + wantConnections[i]
			}
			require.Equal(t, "WorkSpaces: "+wantTypes[i], attrs["title"])
			require.Equal(t, wantTypes[i]+": "+detail, attrs["message"])
		}
		if wantConnections[i] == "" {
			for _, key := range strings.Fields("connection_uid transport native_reason_code disconnect_reason client dcv") {
				require.NotContains(t, vdi, key)
			}
		} else {
			require.Equal(t, wantConnections[i], vdi["connection_uid"])
			require.Equal(t, map[string]any{"name": "fixture-user", "domain": "FIXTUREDOMAIN"}, object(t, vdi, "user"))
			dcv := object(t, vdi, "dcv")
			require.Equal(t, "dcv-fixture-session", dcv["session_id"])
			require.Equal(t, float64(1759999999123), dcv["session_created_at"])
			require.Equal(t, fixtures[i].DCV.ConnectionID, dcv["connection_id"])
			require.Equal(t, map[string]any{"application": "fixture-dcv-client", "version": "1.2", "os": "fixture-os"}, object(t, vdi, "client"))
			for _, key := range strings.Fields("connection_state activity_state lock_state ended_at end_source connection_count connected_duration_ms") {
				require.NotContains(t, vdi, key)
			}
		}
	}
	require.Equal(t, "NO_ERROR", payloads[2]["native_reason_code"])
	require.Equal(t, "connected", payloads[4]["connection_state"])
	require.Equal(t, "active", payloads[4]["activity_state"])
	require.Equal(t, "unlocked", payloads[4]["lock_state"])
	require.Equal(t, float64(2), payloads[6]["connection_count"])
	require.Equal(t, float64(59000), payloads[6]["connected_duration_ms"])
	require.Equal(t, "eventlog", payloads[6]["end_source"])
	require.NotContains(t, payloads[7], "user")
	require.Equal(t, "reconciliation", payloads[8]["end_source"])
	log.Flush()
	assertNoRawData(t, logs.Bytes())
	for _, id := range []string{"fixture-user", fixtureHost, "s-fixture-1", "c-fixture-1", "e-fixture-1"} {
		require.NotContains(t, logs.String(), id)
	}
}

func decodePayload(t *testing.T, body []byte) (map[string]any, map[string]any) {
	t.Helper()
	var root map[string]any
	require.NoError(t, json.Unmarshal(body, &root))
	assertAllowedKeys(t, root, "data")
	data := object(t, root, "data")
	assertAllowedKeys(t, data, "type attributes")
	require.Equal(t, "event", data["type"])
	attrs := object(t, data, "attributes")
	assertAllowedKeys(t, attrs, "host title message timestamp category integration_id system-notable-events attributes")
	require.Equal(t, fixtureHost, attrs["host"])
	require.Equal(t, "alert", attrs["category"])
	require.Equal(t, "system-notable-events", attrs["integration_id"])
	require.Equal(t, map[string]any{"event_type": "vdi_lifecycle"}, object(t, attrs, "system-notable-events"))
	nested := object(t, attrs, "attributes")
	assertAllowedKeys(t, nested, "status priority custom")
	require.Equal(t, "ok", nested["status"])
	require.Equal(t, "5", nested["priority"])
	custom := object(t, nested, "custom")
	assertAllowedKeys(t, custom, "vdi")
	vdi := object(t, custom, "vdi")
	assertAllowedKeys(t, vdi, "schema_version provider product event_uid event_type source observed_at time_quality occurred_at occurred_lower_bound occurred_upper_bound session_uid started_at "+
		"connection_state activity_state lock_state ended_at end_source connection_count connected_duration_ms "+
		"connection_uid windows_session_uid transport native_reason_code disconnect_reason client dcv user")
	for key, allowed := range map[string]string{"user": "name domain", "client": "application version os", "dcv": "session_id session_created_at connection_id"} {
		if _, ok := vdi[key]; ok {
			assertAllowedKeys(t, object(t, vdi, key), allowed)
		}
	}
	require.Equal(t, float64(1), vdi["schema_version"])
	require.Equal(t, "aws", vdi["provider"])
	require.Equal(t, "workspaces", vdi["product"])
	return attrs, vdi
}

func object(t *testing.T, parent map[string]any, key string) map[string]any {
	t.Helper()
	v, ok := parent[key].(map[string]any)
	require.True(t, ok, "%s must be a JSON object", key)
	return v
}

func assertAllowedKeys(t *testing.T, obj map[string]any, keys string) {
	t.Helper()
	allowed := strings.Fields(keys)
	for key := range obj {
		require.Contains(t, allowed, key, "unexpected JSON key")
	}
}

func assertNoRawData(t *testing.T, data []byte) {
	t.Helper()
	for _, pattern := range []string{
		`(?i)\bS-1-[0-9]+-`, `\b[0-9]{1,3}(?:\.[0-9]{1,3}){3}\b`, `(?i)\b(?:[0-9a-f]{1,4}:){4,}[0-9a-f]{1,4}\b|\b[0-9a-f]{1,4}::[0-9a-f:]+\b`,
		`[\w.+-]+@[\w.-]+\.[A-Za-z]+`, `(?i)prod-[a-z0-9-]+-[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}`,
		`(?i)Mozilla/|user-agent|client-address|server\.log\s|\[INFO\].*\bDCV\b`,
	} {
		require.NotRegexp(t, pattern, data)
	}
}

func TestSessionActionText(t *testing.T) {
	fixtures, _ := loadFixtures(t)
	for _, action := range []struct {
		id, eventType, state, verb, neutral string
	}{
		{ActionSignedIn, "session.started", "", "signed in", "started"},
		{ActionDisconnected, "session.active", "disconnected", "disconnected", "disconnected"},
		{ActionReconnected, "session.active", "connected", "reconnected", "reconnected"},
		{ActionSignedOut, "session.ended", "", "signed out", "ended"},
	} {
		t.Run(action.id, func(t *testing.T) {
			for _, tc := range []struct {
				name, display string
				user          *User
			}{
				{"verified domain account", `EXAMPLE\alice`, &User{Name: "alice", Domain: "EXAMPLE", Verified: true}},
				{"verified local account", "alice", &User{Name: "alice", Verified: true}},
				{"no account", "", nil},
				{"not verified", "", fixtures[7].User},
				{"domain only", "", &User{Domain: "EXAMPLE", Verified: true}},
				{"SYSTEM", "", &User{Name: "SYSTEM", Verified: true}},
				{"SID", "", &User{Name: embeddedFixtureSID, Verified: true}},
			} {
				t.Run(tc.name, func(t *testing.T) {
					ev := fixtures[0].Event
					ev.Action, ev.EventType, ev.User = action.id, action.eventType, tc.user
					ev.SessionFields = &SessionFields{ConnectionState: action.state}
					body, err := BuildPayload(fixtureHost, ProductWorkSpaces, ev)
					require.NoError(t, err)
					assertNoRawData(t, body)
					attrs, vdi := decodePayload(t, body)
					summary := "Windows session " + action.neutral
					if tc.display == "" {
						require.NotContains(t, vdi, "user")
						if tc.user != nil && tc.user.Name != "" {
							require.NotContains(t, string(body), tc.user.Name)
						}
					} else {
						summary = tc.display + " " + action.verb
						wantUser := map[string]any{"name": tc.user.Name}
						if tc.user.Domain != "" {
							wantUser["domain"] = tc.user.Domain
						}
						require.Equal(t, wantUser, object(t, vdi, "user"))
					}
					require.Equal(t, "WorkSpaces: "+summary, attrs["title"])
					require.Equal(t, summary+" on fixture-host.", attrs["message"])
					require.Equal(t, action.eventType, vdi["event_type"])
					require.Equal(t, ev.SessionUID, vdi["session_uid"])
					if action.state != "" {
						require.Equal(t, action.state, vdi["connection_state"])
					}
				})
			}
		})
	}
}

func TestConnectionActionText(t *testing.T) {
	fixtures, _ := loadFixtures(t)
	for _, action := range []struct {
		index             int
		id, verb, neutral string
	}{
		{1, ActionClientConnected, "connected a DCV client", "connected"},
		{2, ActionClientDisconnected, "disconnected a DCV client", "disconnected"},
	} {
		t.Run(action.id, func(t *testing.T) {
			for _, tc := range []struct {
				name, display string
				user          *User
			}{
				{"verified domain account", "EXAMPLE\\alice", &User{Name: "alice", Domain: "EXAMPLE", Verified: true}},
				{"verified local account", "alice", &User{Name: "alice", Verified: true}},
				{"no account", "", nil},
				{"unverified", "", &User{Name: "alice"}},
				{"SYSTEM", "", &User{Name: "SYSTEM", Verified: true}},
				{"SID", "", &User{Name: embeddedFixtureSID, Verified: true}},
			} {
				t.Run(tc.name, func(t *testing.T) {
					ev := fixtures[action.index].Event
					ev.Action, ev.User = action.id, tc.user
					body, err := BuildPayload(fixtureHost, ProductWorkSpaces, ev)
					require.NoError(t, err)
					assertNoRawData(t, body)
					attrs, vdi := decodePayload(t, body)
					summary := "DCV client " + action.neutral
					if tc.display == "" {
						require.NotContains(t, vdi, "user")
						if tc.user != nil {
							require.NotContains(t, string(body), tc.user.Name)
						}
					} else {
						summary = tc.display + " " + action.verb
						wantUser := map[string]any{"name": tc.user.Name}
						if tc.user.Domain != "" {
							wantUser["domain"] = tc.user.Domain
						}
						require.Equal(t, wantUser, object(t, vdi, "user"))
					}
					require.Equal(t, "WorkSpaces: "+summary, attrs["title"])
					require.Equal(t, summary+" on fixture-host.", attrs["message"])
				})
			}
		})
	}

	for _, tc := range []struct {
		index  int
		action string
	}{
		{2, ActionClientConnected},
		{1, ActionSignedIn},
	} {
		ev := fixtures[tc.index].Event
		ev.Action = tc.action
		body, err := BuildPayload(fixtureHost, ProductWorkSpaces, ev)
		require.NoError(t, err)
		attrs, _ := decodePayload(t, body)
		require.Equal(t, "WorkSpaces: "+ev.EventType, attrs["title"])
		require.Equal(t, ev.EventType+": Windows session "+ev.SessionUID+", DCV connection "+ev.ConnectionUID, attrs["message"])
	}
}

func TestInconsistentSessionActionsDoNotChangeText(t *testing.T) {
	fixtures, _ := loadFixtures(t)
	for _, tc := range []struct {
		name           string
		index          int
		action         string
		title, message string
	}{
		{"wrong event type", 0, ActionReconnected, "WorkSpaces: session.started", "session.started: Windows session s-fixture-1"},
		{"wrong connection state", 4, ActionDisconnected, "WorkSpaces: Session state updated", "Session state updated on fixture-host."},
		{"inferred end", 8, ActionSignedOut, "WorkSpaces: session.ended", "session.ended: Windows session s-fixture-2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ev := fixtures[tc.index].Event
			ev.Action = tc.action
			body, err := BuildPayload(fixtureHost, ProductWorkSpaces, ev)
			require.NoError(t, err)
			attrs, _ := decodePayload(t, body)
			require.Equal(t, tc.title, attrs["title"])
			require.Equal(t, tc.message, attrs["message"])
		})
	}
}

func TestValidateAccount(t *testing.T) {
	for _, u := range []User{
		{Domain: "EXAMPLE", Name: "alice"}, {Domain: "AzureAD", Name: "AliceSmith"},
		{Name: "Alice Smith"}, {Name: "o'brien"}, {Name: "josé"}, {Name: "jose\u0301"}, {Name: "user.name-1_x"},
	} {
		require.NoError(t, u.Validate())
	}
	for label, value := range map[string]string{
		"SID": embeddedFixtureSID, "IPv4": fixtureIPv4, "IPv6": "2001:db8::42", "UPN": "alice@example.invalid",
		"control": "alice\x01", "newline": "ali\nce", "tab": "ali\tce", "invalid UTF-8": "alice\xff",
		"colon": "alice:123", "backslash": `EXAMPLE\alice`, "leading space": " alice", "trailing space": "alice ",
		"too long": strings.Repeat("a", 256), "byte limit": strings.Repeat("é", 128),
		"broker token": "prod-fixture-region-00000000-0000-0000-0000-000000000000",
	} {
		t.Run(label, func(t *testing.T) {
			require.EqualError(t, (User{Name: value, Domain: "EXAMPLE"}).Validate(), "invalid user.name")
			require.EqualError(t, (User{Name: "alice", Domain: value}).Validate(), "invalid user.domain")
		})
	}
}

func TestAccountAlphabetDoesNotApplyToOtherFields(t *testing.T) {
	fixtures, _ := loadFixtures(t)
	ev := fixtures[1].Event
	_, err := BuildPayload("Alice Smith", ProductWorkSpaces, ev)
	require.EqualError(t, err, "invalid host")
	original := ev.SessionUID
	ev.SessionUID = "Alice Smith"
	require.EqualError(t, ev.Validate(), "invalid session_uid")
	ev.SessionUID = original
	ev.Client.Application = "Alice Smith"
	require.EqualError(t, ev.Validate(), "invalid client.application")
}

func TestDisplayTimeQuality(t *testing.T) {
	fixtures, _ := loadFixtures(t)
	for _, tc := range []struct {
		fixture   int
		timestamp string
	}{
		{0, "2025-10-09T08:53:20.123000Z"},
		{7, "2025-10-09T08:54:23.123000Z"},
		{8, "2025-10-09T08:54:30.123000Z"},
	} {
		ev := fixtures[tc.fixture].Event
		t.Run(ev.TimeQuality, func(t *testing.T) {
			body, err := BuildPayload(fixtureHost, ProductWorkSpaces, ev)
			require.NoError(t, err)
			attrs, vdi := decodePayload(t, body)
			require.Equal(t, tc.timestamp, attrs["timestamp"])
			require.Equal(t, ev.TimeQuality, vdi["time_quality"])
			require.Equal(t, float64(ev.ObservedAt), vdi["observed_at"])
			for key, want := range map[string]*int64{
				"occurred_at": ev.OccurredAt, "occurred_lower_bound": ev.OccurredLowerBound, "occurred_upper_bound": ev.OccurredUpperBound,
			} {
				if want == nil {
					require.NotContains(t, vdi, key)
				} else {
					require.Equal(t, float64(*want), vdi[key])
				}
			}
		})
	}
}

func TestRejectInvalidProduct(t *testing.T) {
	fixtures, _ := loadFixtures(t)
	const product = "workspaces_personal"
	ev := fixtures[0].Event
	t.Run("BuildPayload", func(t *testing.T) {
		body, err := BuildPayload(fixtureHost, product, ev)
		require.EqualError(t, err, "invalid product")
		require.NotContains(t, err.Error(), product)
		require.Nil(t, body)
	})
	t.Run("Submit", func(t *testing.T) {
		fwd := &recordingForwarder{}
		err := Submit(fwd, fixtureHost, product, ev)
		require.EqualError(t, err, "build VDI lifecycle event: invalid product")
		require.NotContains(t, err.Error(), product)
		require.Zero(t, fwd.calls)
		require.Zero(t, fwd.blockingCalls)
	})
}

func TestDCVLinkPayload(t *testing.T) {
	const windowsUID = "s-windows-fixture"
	const dcvID = "dcv-fixture-1"
	ev := Event{
		EventUID:    "e-fixture-1",
		EventType:   "session.started",
		Source:      "eventlog",
		ObservedAt:  1000,
		TimeQuality: "unknown",
		SessionUID:  windowsUID,
		DCV:         &DCV{SessionID: dcvID},
	}
	body, err := BuildPayload(fixtureHost, ProductWorkSpaces, ev)
	require.NoError(t, err)
	_, vdi := decodePayload(t, body)
	require.Equal(t, map[string]any{"session_id": dcvID}, vdi["dcv"])

	ev.EventType, ev.Source, ev.Action = "session.active", "dcv_server_log", ActionDCVLinked
	body, err = BuildPayload(fixtureHost, ProductWorkSpaces, ev)
	require.NoError(t, err)
	attrs, vdi := decodePayload(t, body)
	require.Equal(t, "WorkSpaces: Windows session linked to DCV session", attrs["title"])
	require.Equal(t, "Windows session linked to DCV session on fixture-host.", attrs["message"])
	require.Equal(t, map[string]any{"session_id": dcvID}, vdi["dcv"])

	ev.EventType, ev.Action, ev.SessionUID = "connection.connected", ActionClientConnected, "s-dcv-fixture"
	ev.ConnectionFields = &ConnectionFields{ConnectionUID: "c-fixture-1", WindowsSessionUID: windowsUID}
	body, err = BuildPayload(fixtureHost, ProductWorkSpaces, ev)
	require.NoError(t, err)
	_, vdi = decodePayload(t, body)
	require.Equal(t, windowsUID, vdi["windows_session_uid"])
}

func TestRejectInvalidEvents(t *testing.T) {
	fixtures, _ := loadFixtures(t)
	for _, tc := range []struct {
		name   string
		mutate func(*Event)
	}{
		{"exact missing time", func(e *Event) { e.OccurredAt = nil }},
		{"exact with bound", func(e *Event) { e.OccurredLowerBound = e.OccurredAt }},
		{"bounded missing upper", func(e *Event) { e.TimeQuality, e.OccurredLowerBound, e.OccurredAt = "bounded", e.OccurredAt, nil }},
		{"bounded with time", func(e *Event) {
			e.TimeQuality, e.OccurredLowerBound, e.OccurredUpperBound = "bounded", e.OccurredAt, e.OccurredAt
		}},
		{"bounded reversed", func(e *Event) {
			e.TimeQuality, e.OccurredLowerBound, e.OccurredUpperBound, e.OccurredAt = "bounded", &e.ObservedAt, e.OccurredAt, nil
		}},
		{"unknown with time", func(e *Event) { e.TimeQuality = "unknown" }},
		{"unknown with bound", func(e *Event) { e.TimeQuality, e.OccurredUpperBound, e.OccurredAt = "unknown", e.OccurredAt, nil }},
		{"invalid quality", func(e *Event) { e.TimeQuality = "guessed" }},
		{"missing observation", func(e *Event) { e.ObservedAt = 0 }},
		{"missing event ID", func(e *Event) { e.EventUID = "" }},
		{"missing session ID", func(e *Event) { e.SessionUID = "" }},
		{"invalid source", func(e *Event) { e.Source = "fixture-source" }},
		{"invalid type", func(e *Event) { e.EventType = "session.closed" }},
		{"session with connection fields", func(e *Event) { e.ConnectionFields = fixtures[1].ConnectionFields }},
		{"session with empty dcv", func(e *Event) { e.DCV = &DCV{} }},
		{"session with dcv connection ID", func(e *Event) { e.DCV = &DCV{SessionID: "dcv-fixture-1", ConnectionID: "1"} }},
		{"session with dcv creation time", func(e *Event) { e.DCV = &DCV{SessionID: "dcv-fixture-1", SessionCreatedAt: e.OccurredAt} }},
		{"connection with session fields", func(e *Event) {
			e.EventType, e.ConnectionFields, e.SessionFields = "connection.connected", fixtures[1].ConnectionFields, &SessionFields{LockState: "unlocked"}
		}},
		{"connection without connection ID", func(e *Event) { e.EventType, e.ConnectionFields = "connection.connected", &ConnectionFields{} }},
		{"invalid session enum", func(e *Event) { e.SessionFields = &SessionFields{LockState: "fixture-status"} }},
		{"invalid connection enum", func(e *Event) {
			e.EventType, e.ConnectionFields = "connection.connected", &ConnectionFields{ConnectionUID: "c-fixture-1", Transport: "fixture-transport"}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ev := fixtures[0].Event
			tc.mutate(&ev)
			fwd := &recordingForwarder{}
			require.Error(t, Submit(fwd, fixtureHost, ProductWorkSpaces, ev))
			require.Zero(t, fwd.calls)
			require.Zero(t, fwd.blockingCalls)
		})
	}
}

const (
	fixtureIPv4         = "192.0.2.42"
	embeddedFixtureIPv4 = "gateway-192.0.2.42"
	embeddedFixtureSID  = "s-S-1-5-21-000-000-000-000"
)

func TestRejectRawValuesInTextFields(t *testing.T) {
	fixtures, _ := loadFixtures(t)
	for _, tc := range []struct{ name, value string }{
		{"SID", "S-1-5-21-000-000-000-000"},
		{"user agent", "Mozilla/5.0 (fixture-client)"},
		{"IPv4", fixtureIPv4},
		{"IPv6", "2001:db8::42"},
		{"embedded IPv4", embeddedFixtureIPv4},
		{"embedded IPv4 without separators", "gateway192.0.2.42suffix"},
		{"IPv4 with DNS suffix", "gateway-192.0.2.42.local"},
		{"IPv4 in wildcard DNS name", "192.0.2.42.nip.io"},
		{"IPv4 between DNS labels", "ip.10.0.0.5.example"},
		{"IPv4 after a numeric DNS label", "rack.2026.192.0.2.42.example"},
		{"IPv4 after repeated dots", "edge..192.0.2.42"},
		{"IPv4 with trailing dot", "192.0.2.42."},
		{"IPv4 with numeric suffix", "build-192.0.2.42.1"},
		{"embedded IPv6", "gateway-2001:db8::42-suffix"},
		{"embedded SID", embeddedFixtureSID},
		{"embedded lowercase SID", "session-s-1-5-21-000-000-000-000"},
		{"host and port", "fixture-host:123"},
		{"email", "fixture-user@example.invalid"},
		{"broker token", "prod-fixture-region-00000000-0000-0000-0000-000000000000"},
		{"raw log line", "[INFO] DCV fixture connection opened"},
		{"over limit", strings.Repeat("a", 256)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for name, field := range map[string]func(*Event) *string{
				"event_uid": func(e *Event) *string { return &e.EventUID }, "session_uid": func(e *Event) *string { return &e.SessionUID },
				"connection_uid":      func(e *Event) *string { return &e.ConnectionUID },
				"windows_session_uid": func(e *Event) *string { return &e.WindowsSessionUID },
				"client.application":  func(e *Event) *string { return &e.Client.Application },
				"client.version":      func(e *Event) *string { return &e.Client.Version },
				"client.os":           func(e *Event) *string { return &e.Client.OS },
				"dcv.session_id":      func(e *Event) *string { return &e.DCV.SessionID },
				"dcv.connection_id":   func(e *Event) *string { return &e.DCV.ConnectionID },
				"user.name":           func(e *Event) *string { return &e.User.Name },
				"user.domain":         func(e *Event) *string { return &e.User.Domain },
			} {
				// A bare dotted quad is also a valid normalized client version.
				if name == "client.version" && tc.value == fixtureIPv4 {
					continue
				}
				ev := fixtures[1].Event
				value := field(&ev)
				original := *value
				*value = tc.value
				err := ev.Validate()
				*value = original
				require.ErrorContains(t, err, "invalid "+name)
				require.NotContains(t, err.Error(), tc.value)
			}
			_, err := BuildPayload(tc.value, ProductWorkSpaces, fixtures[1].Event)
			require.ErrorContains(t, err, "invalid host")
			require.NotContains(t, err.Error(), tc.value)
		})
	}
}

func TestAcceptNormalizedTextFields(t *testing.T) {
	fixtures, _ := loadFixtures(t)
	for _, tc := range []struct {
		name, value   string
		clientVersion bool
	}{
		{"four-part version with long build number", "2.2.0.2580", true},
		{"four-part version shaped like IPv4", "1.2.3.4", true},
		{"three-part client version", "2026.0.11738", true},
		{"workspaces hostname", "workspaces-1-west", false},
		{"SID-like text without boundary", "workspaces-1-5-21", false},
		{"session token", "ws-1a2b3c4d5", false},
		{"long first octet is not IPv4", "build-9192.0.2.42", false},
		{"long last octet is not IPv4", "build-2.2.0.2580", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ev := fixtures[1].Event
			host := fixtureHost
			if tc.clientVersion {
				connection := *ev.ConnectionFields
				client := *connection.Client
				client.Version = tc.value
				connection.Client = &client
				ev.ConnectionFields = &connection
			} else {
				host, ev.SessionUID = tc.value, tc.value
			}
			_, err := BuildPayload(host, ProductWorkSpaces, ev)
			require.NoError(t, err)
		})
	}
}

func TestSubmitRejectsEmbeddedIdentifiers(t *testing.T) {
	fixtures, _ := loadFixtures(t)
	for _, tc := range []struct{ name, value string }{
		{"IPv4", embeddedFixtureIPv4},
		{"SID", embeddedFixtureSID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ev := fixtures[0].Event
			ev.SessionUID = tc.value
			fwd := &recordingForwarder{}
			err := Submit(fwd, fixtureHost, ProductWorkSpaces, ev)
			require.Zero(t, fwd.calls)
			require.Zero(t, fwd.blockingCalls)
			require.EqualError(t, err, "build VDI lifecycle event: invalid session_uid")
		})
	}
}

func TestSubmitFullChannelAndResubmission(t *testing.T) {
	fixtures, _ := loadFixtures(t)
	ev := fixtures[0].Event
	body, err := BuildPayload(fixtureHost, ProductWorkSpaces, ev)
	require.NoError(t, err)
	repeated, err := BuildPayload(fixtureHost, ProductWorkSpaces, ev)
	require.NoError(t, err)
	require.Equal(t, body, repeated)

	fwd := eventplatformimpl.NewNoopEventPlatformForwarder(nil)
	const limit = 10000
	accepted := 0
	for ; accepted < limit; accepted++ {
		err = Submit(fwd, fixtureHost, ProductWorkSpaces, ev)
		if err != nil {
			break
		}
	}
	require.Positive(t, accepted)
	require.Less(t, accepted, limit)
	require.ErrorContains(t, err, "channel is full")
	before := fwd.Purge()[eventplatform.EventTypeEventManagement]
	require.Len(t, before, accepted)
	require.NoError(t, Submit(fwd, fixtureHost, ProductWorkSpaces, ev))
	after := fwd.Purge()[eventplatform.EventTypeEventManagement]
	require.Len(t, after, 1)
	require.Equal(t, before[0].GetContent(), after[0].GetContent())
	require.Equal(t, body, after[0].GetContent())
	_, vdi := decodePayload(t, after[0].GetContent())
	require.Equal(t, ev.EventUID, vdi["event_uid"])
}

type recordingForwarder struct {
	calls         int
	blockingCalls int
	eventType     string
	err           error
}

func (f *recordingForwarder) SendEventPlatformEvent(_ *message.Message, eventType string) error {
	f.calls++
	f.eventType = eventType
	return f.err
}

func (f *recordingForwarder) SendEventPlatformEventBlocking(_ *message.Message, _ string) error {
	f.blockingCalls++
	return f.err
}

func (*recordingForwarder) Purge() map[string][]*message.Message { return nil }

func TestSubmitSurfacesForwarderErrorViaNonBlockingEnqueue(t *testing.T) {
	fixtures, _ := loadFixtures(t)
	fwd := &recordingForwarder{err: errors.New("fixture send failure")}
	require.ErrorIs(t, Submit(fwd, fixtureHost, ProductWorkSpaces, fixtures[0].Event), fwd.err)
	require.Equal(t, 1, fwd.calls)
	require.Equal(t, eventplatform.EventTypeEventManagement, fwd.eventType)
	require.Zero(t, fwd.blockingCalls)
}
