// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package workspaces

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
	_ "time/tzdata"

	"github.com/stretchr/testify/require"
)

const (
	dcvSession        = "00000000-0000-4000-8000-000000000001"
	dcvOldSuffix      = "00000000-0000-4000-8000-0000000000a1"
	dcvNewSuffix      = "00000000-0000-4000-8000-0000000000b2"
	dcvOldValue       = "wsp-fixture-0-test-placeholder-" + dcvOldSuffix
	dcvNewValue       = "wsp-fixture-0-test-placeholder-" + dcvNewSuffix
	dcvPersonalValue  = "prod-placeholder-0-00000000-0000-4000-8000-0000000000c3"
	dcvReconnectValue = "prod-placeholder-0-00000000-0000-4000-8000-0000000000d4"
)

// Synthetic DCV lines: reference literals and spacing, placeholder values only.
var (
	dcvBindingTime   = fixtureBoot.Add(2*time.Second + 125*time.Millisecond).In(time.Local).Format(dcvLogTimeLayout)
	dcvOldConnect    = "2026-01-15 08:00:01,125000 [  1000:2000  ] 25352 INFO  session-manager - Client 3 (user: DCV-USER-PLACEHOLDER) connected to session with ID " + dcvSession + " [connection: '" + dcvOldValue + "']"
	dcvBindingLine   = dcvBindingTime + " [  1000:2000  ] 25352 INFO  agentlauncher - Agent of session '" + dcvSession + "' launched (mode: 'user', user: 'WINDOWS-USER-PLACEHOLDER', windows-session-id: 2, pid: 3001)"
	dcvOldDisconnect = "2026-01-15 08:00:03,125000 [  1000:2000  ] 25352 INFO  session-manager - Client 3 (user: DCV-USER-PLACEHOLDER) disconnected from session with ID " + dcvSession + " with reason no-error [connection: '" + dcvOldValue + "']"
	dcvNewConnect    = "2026-01-15 08:00:04,125000 [  1000:2000  ] 25352 INFO  session-manager - Client 7 (user: dcv-user-part-a:192.0.2.10) connected to session with ID " + dcvSession + " [connection: '" + dcvNewValue + "']"
	dcvNewDisconnect = "2026-01-15 08:00:05,125000 [  1000:2000  ] 25352 INFO  session-manager - Client 7 (user: dcv-user-part-a:192.0.2.10) disconnected from session with ID " + dcvSession + " with reason no-error [connection: '" + dcvNewValue + "']"
)

var (
	dcvPersonalConnect    = "2026-01-15 08:00:06,125000 [  5168:2000  ] 25353 INFO  session-manager - Client 260 (user: DCV-USER-PLACEHOLDER) connected to session with ID console [connection: '" + dcvPersonalValue + "']"
	dcvPersonalDisconnect = "2026-01-15 08:00:07,125000 [  5168:2000  ] 25353 INFO  session-manager - Client 260 (user: DCV-USER-PLACEHOLDER) disconnected from session with ID console with reason evicted [connection: '" + dcvPersonalValue + "']"
	dcvPersonalReconnect  = "2026-01-15 08:00:08,125000 [  5168:2000  ] 25353 INFO  session-manager - Client 267 (user: dcv-user-part-b:192.0.2.20) connected to session with ID console [connection: '" + dcvReconnectValue + "']"
	dcvUnknownClient      = strings.Replace(dcvOldConnect, "connected to session", "authenticated for session", 1)

	dcvSystemBindingLine = strings.Replace(strings.Replace(dcvBindingLine, "mode: 'user'", "mode: 'system'", 1), "WINDOWS-USER-PLACEHOLDER", "SYSTEM", 1)
	dcvLinkRecord        = DCVRecord{Kind: DCVLinked, Time: dcvBindingTime, DCVSessionID: dcvSession, WindowsSessionID: 2, BindingAt: fixtureBoot.UnixMilli() + 2125}

	dcvPersonalConnectRecord    = DCVRecord{Kind: DCVConnected, Time: "2026-01-15 08:00:06,125000", DCVSessionID: "console", ConnectionID: 260, ConnectionKey: uid("", dcvPersonalValue)}
	dcvPersonalDisconnectRecord = DCVRecord{Kind: DCVDisconnected, Time: "2026-01-15 08:00:07,125000", DCVSessionID: "console", ConnectionID: 260, ConnectionKey: uid("", dcvPersonalValue)}
	dcvPersonalReconnectRecord  = DCVRecord{Kind: DCVConnected, Time: "2026-01-15 08:00:08,125000", DCVSessionID: "console", ConnectionID: 267, ConnectionKey: uid("", dcvReconnectValue)}
)

var dcvAccepted = []struct {
	name string
	line string
	want DCVRecord
}{
	{"old connect", dcvOldConnect, DCVRecord{Kind: DCVConnected, Time: "2026-01-15 08:00:01,125000", DCVSessionID: dcvSession, ConnectionID: 3, ConnectionKey: uid("", dcvOldValue)}},
	{"old disconnect", dcvOldDisconnect, DCVRecord{Kind: DCVDisconnected, Time: "2026-01-15 08:00:03,125000", DCVSessionID: dcvSession, ConnectionID: 3, ConnectionKey: uid("", dcvOldValue)}},
	{"new connect", dcvNewConnect, DCVRecord{Kind: DCVConnected, Time: "2026-01-15 08:00:04,125000", DCVSessionID: dcvSession, ConnectionID: 7, ConnectionKey: uid("", dcvNewValue)}},
	{"new disconnect", dcvNewDisconnect, DCVRecord{Kind: DCVDisconnected, Time: "2026-01-15 08:00:05,125000", DCVSessionID: dcvSession, ConnectionID: 7, ConnectionKey: uid("", dcvNewValue)}},
	{"uneven padding", strings.Replace(dcvOldConnect, "[  1000:2000  ]", "[  1000:200   ]", 1), DCVRecord{Kind: DCVConnected, Time: "2026-01-15 08:00:01,125000", DCVSessionID: dcvSession, ConnectionID: 3, ConnectionKey: uid("", dcvOldValue)}},
	{"future build", strings.Replace(dcvOldConnect, " 25352 ", " 99999 ", 1), DCVRecord{Kind: DCVConnected, Time: "2026-01-15 08:00:01,125000", DCVSessionID: dcvSession, ConnectionID: 3, ConnectionKey: uid("", dcvOldValue)}},
	{"uppercase session UUID", strings.Replace(dcvOldConnect, dcvSession, "A"+dcvSession[1:], 1), DCVRecord{Kind: DCVConnected, Time: "2026-01-15 08:00:01,125000", DCVSessionID: "A" + dcvSession[1:], ConnectionID: 3, ConnectionKey: uid("", dcvOldValue)}},
	{"opaque connection", strings.Replace(dcvOldConnect, dcvOldValue, "Synthetic_Connection.1", 1), DCVRecord{Kind: DCVConnected, Time: "2026-01-15 08:00:01,125000", DCVSessionID: dcvSession, ConnectionID: 3, ConnectionKey: uid("", "Synthetic_Connection.1")}},
	{"maximum length IDs", strings.Replace(strings.Replace(dcvOldConnect, dcvSession, strings.Repeat("s", 128), 1), dcvOldValue, strings.Repeat("c", 128), 1), DCVRecord{Kind: DCVConnected, Time: "2026-01-15 08:00:01,125000", DCVSessionID: strings.Repeat("s", 128), ConnectionID: 3, ConnectionKey: uid("", strings.Repeat("c", 128))}},
	{"Personal connect", dcvPersonalConnect, dcvPersonalConnectRecord},
	{"Personal disconnect", dcvPersonalDisconnect, dcvPersonalDisconnectRecord},
	{"Personal reconnect", dcvPersonalReconnect, dcvPersonalReconnectRecord},
	{"interactive binding", dcvBindingLine, dcvLinkRecord},
	{"Personal binding", strings.Replace(strings.Replace(dcvBindingLine, dcvSession, "console", 1), "25352", "25353", 1), DCVRecord{Kind: DCVLinked, Time: dcvBindingTime, DCVSessionID: "console", WindowsSessionID: 2, BindingAt: fixtureBoot.UnixMilli() + 2125}},
}

var dcvRejected = []struct {
	name string
	line string
	want error
}{
	{"empty line", "", errInvalidDCVRecord},
	{"truncated header", dcvOldConnect[:15], errInvalidDCVRecord},
	{"truncated connection", dcvOldConnect[:len(dcvOldConnect)-2], errInvalidDCVRecord},
	{"missing user", strings.Replace(dcvOldConnect, " (user: DCV-USER-PLACEHOLDER)", "", 1), errInvalidDCVRecord},
	{"missing disconnect reason", strings.Replace(dcvOldDisconnect, " with reason no-error", "", 1), errInvalidDCVRecord},
	{"unexpected connect reason", strings.Replace(dcvOldConnect, " [connection:", " with reason no-error [connection:", 1), errInvalidDCVRecord},
	{"trailing text", dcvOldConnect + " DCV-USER-PLACEHOLDER", errInvalidDCVRecord},
	{"client ID overflow", strings.Replace(dcvOldConnect, "Client 3 ", "Client 18446744073709551616 ", 1), errInvalidDCVRecord},
	{"closing parenthesis in user", strings.Replace(dcvOldConnect, "DCV-USER-PLACEHOLDER", "DCV)-USER-PLACEHOLDER", 1), errInvalidDCVRecord},
	{"invalid binding time", strings.Replace(dcvBindingLine, dcvBindingTime, "2026-02-31 08:00:02,125000", 1), errInvalidDCVRecord},
	{"private-shaped binding ID", strings.Replace(dcvBindingLine, dcvSession, "192.0.2.42", 1), errInvalidDCVRecord},
	{"missing binding PID", strings.Replace(dcvBindingLine, ", pid: 3001", "", 1), errInvalidDCVRecord},
	{"Windows session ID overflow", strings.Replace(dcvBindingLine, "windows-session-id: 2", "windows-session-id: 4294967296", 1), errInvalidDCVRecord},
	{"carriage return inside line", strings.Replace(dcvOldConnect, "DCV-USER", "DCV-\rUSER", 1), errInvalidDCVRecord},
	{"invalid UTF-8", strings.Replace(dcvOldConnect, "DCV-USER", "DCV-\xffUSER", 1), errInvalidDCVRecord},
	{"oversized line", strings.Replace(dcvOldConnect, "DCV-USER-PLACEHOLDER", strings.Repeat("x", maxDCVLineLength+1), 1), errInvalidDCVRecord},
	{"inventory record", "{\"id\": \"" + dcvSession + "\", \"win-session-id\": 2}", errInvalidDCVRecord},
	{"lowercase client", strings.Replace(dcvOldConnect, "Client ", "client ", 1), ErrIgnoredDCVRecord},
	{"client message under agentlauncher", strings.Replace(dcvOldConnect, "session-manager", "agentlauncher", 1), ErrIgnoredDCVRecord},
	{"binding message under session-manager", strings.Replace(dcvBindingLine, "agentlauncher", "session-manager", 1), ErrIgnoredDCVRecord},
	{"non-INFO client message", strings.Replace(dcvOldConnect, "INFO ", "WARN ", 1), ErrIgnoredDCVRecord},
	{"IPC channel open", "2026-01-15 08:00:01,125000 [  1000:2000  ] 25352 INFO  ipc - Client 5 connected to channel 'display'", ErrIgnoredDCVRecord},
	{"IPC channel closed", "2026-01-15 08:00:01,125000 [  1000:2000  ] 25352 INFO  ipc - Client 5 disconnected from channel 'display'", ErrIgnoredDCVRecord},
	{"system binding mode", dcvSystemBindingLine, ErrIgnoredDCVRecord},
	{"SYSTEM binding user", strings.Replace(dcvBindingLine, "WINDOWS-USER-PLACEHOLDER", "SYSTEM", 1), ErrIgnoredDCVRecord},
	{"qualified SYSTEM binding user", strings.Replace(dcvBindingLine, "WINDOWS-USER-PLACEHOLDER", "NT AUTHORITY\\sYsTeM", 1), ErrIgnoredDCVRecord},
	{"zero Windows session ID", strings.Replace(dcvBindingLine, "windows-session-id: 2", "windows-session-id: 0", 1), ErrIgnoredDCVRecord},
	{"unsafe binding session ID", strings.Replace(dcvBindingLine, dcvSession, "unsafe/session", 1), errInvalidDCVRecord},
	{"oversized build", strings.Replace(dcvOldConnect, " 25352 ", " 12345678901 ", 1), errInvalidDCVRecord},
	{"reason with a space", strings.Replace(dcvPersonalDisconnect, "evicted", "fixture reason", 1), errInvalidDCVRecord},
	{"unknown client shape", dcvUnknownClient, errInvalidDCVRecord},
}

func TestParseDCVServerLogLine(t *testing.T) {
	for _, tc := range dcvAccepted {
		t.Run(tc.name, func(t *testing.T) {
			for _, ending := range []string{"", "\n", "\r\n"} {
				rec, err := ParseDCVServerLogLine([]byte(tc.line + ending))
				require.NoError(t, err)
				require.Equal(t, tc.want, rec, "line ending %q", ending)
			}
		})
	}
}

func TestParseDCVServerLogLineRejects(t *testing.T) {
	for _, tc := range dcvRejected {
		t.Run(tc.name, func(t *testing.T) {
			rec, err := ParseDCVServerLogLine([]byte(tc.line))
			require.ErrorIs(t, err, tc.want)
			require.Equal(t, DCVRecord{}, rec)
		})
	}
}

func TestParseDCVLinkRejectsDSTGapAndOverlap(t *testing.T) {
	location, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)
	_, msg, found := strings.Cut(dcvBindingLine, "agentlauncher - ")
	require.True(t, found)
	for _, tc := range []struct {
		name string
		wall string
		utc  string
	}{
		{"spring gap", "2026-03-08 02:30:00,125000", ""},
		{"fall overlap", "2026-11-01 01:30:00,125000", ""},
		{"before overlap", "2026-11-01 00:59:59,125000", "2026-11-01T04:59:59.125Z"},
		{"after overlap", "2026-11-01 02:00:00,125000", "2026-11-01T07:00:00.125Z"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec, err := parseDCVLink(tc.wall, msg, location)
			if tc.utc == "" {
				require.ErrorIs(t, err, errInvalidDCVRecord)
				require.Zero(t, rec)
				return
			}
			require.NoError(t, err)
			want, err := time.Parse(time.RFC3339Nano, tc.utc)
			require.NoError(t, err)
			require.Equal(t, want.UnixMilli(), rec.BindingAt)
		})
	}
}

func TestDCVRejectsUnsafeIDs(t *testing.T) {
	for _, tc := range []struct{ name, token string }{
		{"quote", "bad'id"},
		{"dollar", "bad$id"},
		{"slash", "bad/id"},
		{"space", "bad id"},
		{"empty", ""},
		{"oversized", strings.Repeat("x", 129)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, id := range []string{dcvSession, dcvOldValue} {
				rec, err := ParseDCVServerLogLine([]byte(strings.Replace(dcvOldConnect, id, tc.token, 1)))
				require.ErrorIs(t, err, errInvalidDCVRecord)
				require.Zero(t, rec)
			}
		})
	}
}

func TestDCVParseKeepsSourceValuesOut(t *testing.T) {
	check := func(t *testing.T, line string) {
		t.Helper()
		rec, err := ParseDCVServerLogLine([]byte(line))
		output := fmt.Sprintf("%#v", rec)
		if err != nil {
			switch {
			case errors.Is(err, errInvalidDCVRecord):
				require.EqualError(t, err, "invalid DCV server.log record")
			case errors.Is(err, ErrIgnoredDCVRecord):
				require.EqualError(t, err, "ignored DCV server.log record")
			default:
				t.Fatal("unexpected DCV error")
			}
			output += err.Error()
		}
		for _, token := range []string{"PLACEHOLDER", "placeholder", "dcv-user-part", "192.0.2.10", "192.0.2.20", "wsp-fixture", "prod-placeholder", "no-error", "evicted", "1000:2000", "5168:2000", "3001", dcvOldSuffix, dcvNewSuffix, dcvPersonalValue, dcvReconnectValue, "Synthetic_Connection.1"} {
			require.NotContains(t, output, token)
		}
	}
	for _, tc := range dcvAccepted {
		t.Run(tc.name, func(t *testing.T) {
			for _, ending := range []string{"", "\n", "\r\n"} {
				check(t, tc.line+ending)
			}
		})
	}
	for _, tc := range dcvRejected {
		t.Run(tc.name, func(t *testing.T) { check(t, tc.line) })
	}
}
