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

	"github.com/stretchr/testify/require"
)

const (
	dcvSession   = "00000000-0000-4000-8000-000000000001"
	dcvOldSuffix = "00000000-0000-4000-8000-0000000000a1"
	dcvNewSuffix = "00000000-0000-4000-8000-0000000000b2"
)

// Synthetic DCV 2026.0 lines: reference literals and spacing, placeholder values only.
var (
	dcvOldConnect    = "2026-01-15 08:00:01,125000 [  1000:2000  ] 25352 INFO  session-manager - Client 3 (user: DCV-USER-PLACEHOLDER) connected to session with ID " + dcvSession + " [connection: 'wsp-fixture-0-test-placeholder-" + dcvOldSuffix + "']"
	dcvBindingLine   = "2026-01-15 08:00:02,125000 [  1000:2000  ] 25352 INFO  agentlauncher - Agent of session '" + dcvSession + "' launched (mode: 'user', user: 'WINDOWS-USER-PLACEHOLDER', windows-session-id: 2, pid: 3001)"
	dcvOldDisconnect = "2026-01-15 08:00:03,125000 [  1000:2000  ] 25352 INFO  session-manager - Client 3 (user: DCV-USER-PLACEHOLDER) disconnected from session with ID " + dcvSession + " with reason no-error [connection: 'wsp-fixture-0-test-placeholder-" + dcvOldSuffix + "']"
	dcvNewConnect    = "2026-01-15 08:00:04,125000 [  1000:2000  ] 25352 INFO  session-manager - Client 7 (user: dcv-user-part-a:192.0.2.10) connected to session with ID " + dcvSession + " [connection: 'wsp-fixture-0-test-placeholder-" + dcvNewSuffix + "']"
	dcvNewDisconnect = "2026-01-15 08:00:05,125000 [  1000:2000  ] 25352 INFO  session-manager - Client 7 (user: dcv-user-part-a:192.0.2.10) disconnected from session with ID " + dcvSession + " with reason no-error [connection: 'wsp-fixture-0-test-placeholder-" + dcvNewSuffix + "']"
)

var dcvAccepted = []struct {
	name string
	line string
	want DCVRecord
}{
	{"old connect", dcvOldConnect, DCVRecord{Kind: DCVConnected, Time: "2026-01-15 08:00:01,125000", DCVSessionID: dcvSession, ConnectionID: 3, ConnectionSuffix: dcvOldSuffix}},
	{"binding", dcvBindingLine, DCVRecord{Kind: DCVAgentBinding, Time: "2026-01-15 08:00:02,125000", DCVSessionID: dcvSession, WindowsSessionID: 2}},
	{"old disconnect", dcvOldDisconnect, DCVRecord{Kind: DCVDisconnected, Time: "2026-01-15 08:00:03,125000", DCVSessionID: dcvSession, ConnectionID: 3, ConnectionSuffix: dcvOldSuffix}},
	{"new connect", dcvNewConnect, DCVRecord{Kind: DCVConnected, Time: "2026-01-15 08:00:04,125000", DCVSessionID: dcvSession, ConnectionID: 7, ConnectionSuffix: dcvNewSuffix}},
	{"new disconnect", dcvNewDisconnect, DCVRecord{Kind: DCVDisconnected, Time: "2026-01-15 08:00:05,125000", DCVSessionID: dcvSession, ConnectionID: 7, ConnectionSuffix: dcvNewSuffix}},
	{"uneven padding", strings.Replace(dcvOldConnect, "[  1000:2000  ]", "[  1000:200   ]", 1), DCVRecord{Kind: DCVConnected, Time: "2026-01-15 08:00:01,125000", DCVSessionID: dcvSession, ConnectionID: 3, ConnectionSuffix: dcvOldSuffix}},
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
	{"missing suffix UUID", strings.Replace(dcvOldConnect, "-"+dcvOldSuffix, "", 1), errInvalidDCVRecord},
	{"uppercase session UUID", strings.Replace(dcvOldConnect, dcvSession, "A"+dcvSession[1:], 1), errInvalidDCVRecord},
	{"client ID overflow", strings.Replace(dcvOldConnect, "Client 3 ", "Client 18446744073709551616 ", 1), errInvalidDCVRecord},
	{"closing parenthesis in user", strings.Replace(dcvOldConnect, "DCV-USER-PLACEHOLDER", "DCV)-USER-PLACEHOLDER", 1), errInvalidDCVRecord},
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
	{"system binding mode", strings.Replace(dcvBindingLine, "mode: 'user'", "mode: 'system'", 1), ErrIgnoredDCVRecord},
	{"SYSTEM binding user", strings.Replace(dcvBindingLine, "WINDOWS-USER-PLACEHOLDER", "SYSTEM", 1), ErrIgnoredDCVRecord},
	{"qualified SYSTEM binding user", strings.Replace(dcvBindingLine, "WINDOWS-USER-PLACEHOLDER", "NT AUTHORITY\\sYsTeM", 1), ErrIgnoredDCVRecord},
	{"unverified build", strings.Replace(dcvOldConnect, " 25352 ", " 99999 ", 1), ErrUnsupportedDCVBuild},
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
			case errors.Is(err, ErrUnsupportedDCVBuild):
				require.EqualError(t, err, "unsupported DCV server.log build")
			default:
				t.Fatal("unexpected DCV error")
			}
			output += err.Error()
		}
		for _, token := range []string{"PLACEHOLDER", "placeholder", "dcv-user-part", "192.0.2.10", "wsp-fixture", "no-error", "1000:2000", "3001"} {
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
