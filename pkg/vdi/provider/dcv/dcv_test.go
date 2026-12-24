// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package dcv

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	vdimodel "github.com/DataDog/datadog-agent/pkg/vdi/model"
)

func TestParseSessions(t *testing.T) {
	sessions, err := parseSessions([]byte("Session: 'console' (owner:Administrator type:console name:'Console')\r\nSession: graphics-1 (owner:CORP\\user type:virtual name:'Graphics')\r\n"))
	require.NoError(t, err)
	require.Equal(t, []listedSession{
		{id: "console", kind: "console"},
		{id: "graphics-1", kind: "virtual"},
	}, sessions)
}

func TestParseSessionsRejectsUnexpectedOutput(t *testing.T) {
	_, err := parseSessions([]byte("not a session"))
	require.ErrorContains(t, err, "unexpected DCV session output")

	_, err = parseSessions([]byte("Session: --help (owner:user type:console)"))
	require.ErrorContains(t, err, "unsupported DCV session ID")

	_, err = parseSessions([]byte("Session: bad\x00id (owner:user type:console)"))
	require.ErrorContains(t, err, "unsupported DCV session ID")

	_, err = parseSessions([]byte("Session: 'unterminated (owner:user type:console)"))
	require.ErrorContains(t, err, "invalid quoted DCV session ID")
}

func TestValidateCommandArgs(t *testing.T) {
	require.NoError(t, validateCommandArgs([]string{"list-sessions"}))
	require.NoError(t, validateCommandArgs([]string{"list-connections", "console:1", "--json"}))

	for _, args := range [][]string{
		{"delete-session", "console"},
		{"list-connections", "--help", "--json"},
		{"list-connections", "console&other", "--json"},
		{"list-connections", "console name", "--json"},
		{"list-connections", "console"},
		{"list-connections", "console", "--json", "--extra"},
	} {
		require.Error(t, validateCommandArgs(args))
	}
}

func TestParseConnections(t *testing.T) {
	connections, err := parseConnections([]byte(`[
  {
    "id": 1,
    "username": "test-user@corp.amazonworkspaces.com",
    "user-agent": "DCV Client (2026.0.11738), System: Darwin 24 arm64",
    "client-mode": "classic",
    "client-address": "10.16.93.145:35756",
    "connection-time": "2026-08-11T19:21:14.251957Z",
    "last-interaction-time": "2026-08-11T19:45:57.594810Z",
    "first-frame-time": "2026-08-11T19:21:14.785005Z",
    "transport": "quic",
    "future-field": true
  }
]`))
	require.NoError(t, err)
	require.Len(t, connections, 1)
	require.Equal(t, "1", connections[0].ConnectionID)
	require.Equal(t, "test-user@corp.amazonworkspaces.com", connections[0].AuthenticatedUser)
	require.Equal(t, "quic", connections[0].Transport)
	require.Equal(t, "classic", connections[0].ClientMode)
	require.NotNil(t, connections[0].ConnectedAt)
	require.NotNil(t, connections[0].LastInteractionAt)
	require.NotNil(t, connections[0].FirstFrameAt)
}

func TestParseConnectionsRejectsInvalidData(t *testing.T) {
	_, err := parseConnections([]byte(`[{"id":"one"}]`))
	require.Error(t, err)

	_, err = parseConnections([]byte(`[{"id":1,"connection-time":"not-a-time"}]`))
	require.ErrorContains(t, err, "connection-time")

	_, err = parseConnections([]byte(`[] {}`))
	require.ErrorContains(t, err, "trailing JSON value")
}

type fakeRunner struct {
	responses map[string][]byte
	errors    map[string]error
	calls     []string
}

func (r *fakeRunner) Run(_ context.Context, args ...string) ([]byte, error) {
	key := strings.Join(args, "|")
	r.calls = append(r.calls, key)
	return r.responses[key], r.errors[key]
}

func TestCollectUsesOnlyFixedReadOnlyArguments(t *testing.T) {
	runner := &fakeRunner{responses: map[string][]byte{
		"list-sessions":                     []byte("Session: 'console:1' (owner:SYSTEM type:console)\n"),
		"list-connections|console:1|--json": []byte(`[{"id":1,"username":"dcv-user"}]`),
	}}
	windows := windowsConsole("desktop-user", time.Unix(100, 0))
	result := Collect(context.Background(), runner, func() vdimodel.WindowsInventory { return windows })
	require.Equal(t, vdimodel.StatusOK, result.Status)
	require.Equal(t, []string{"list-sessions", "list-connections|console:1|--json"}, runner.calls)
	require.Equal(t, `CORP\desktop-user`, result.Sessions[0].User)
	require.Equal(t, uint32(2), *result.Sessions[0].WindowsSessionID)
	require.Equal(t, "dcv-user", result.Sessions[0].Connections[0].AuthenticatedUser)
}

func TestCollectRejectsReusedWindowsSessionIdentity(t *testing.T) {
	runner := &fakeRunner{responses: map[string][]byte{
		"list-sessions":                   []byte("Session: 'console' (owner:SYSTEM type:console)\n"),
		"list-connections|console|--json": []byte(`[]`),
	}}
	now := time.Unix(100, 0)
	result := Collect(context.Background(), runner, func() vdimodel.WindowsInventory {
		now = now.Add(time.Second)
		return windowsConsole("desktop-user", now)
	})
	require.Equal(t, vdimodel.StatusPartial, result.Status)
	require.Empty(t, result.Sessions[0].User)
	require.Nil(t, result.Sessions[0].WindowsSessionID)
}

func TestCollectReportsUnavailableConnections(t *testing.T) {
	runner := &fakeRunner{responses: map[string][]byte{
		"list-sessions": []byte("Session: 'console' (owner:SYSTEM type:console)\n"),
	}, errors: map[string]error{"list-connections|console|--json": errors.New("access denied")}}
	windows := windowsConsole("desktop-user", time.Unix(100, 0))
	result := Collect(context.Background(), runner, func() vdimodel.WindowsInventory { return windows })
	require.Equal(t, vdimodel.StatusPartial, result.Status)
	require.Empty(t, result.Sessions[0].Connections)
	require.Equal(t, "could not collect DCV connections", result.Error)
}

func TestCollectSignedOutConsoleKeepsConnectionsWithoutWindowsLogon(t *testing.T) {
	runner := &fakeRunner{responses: map[string][]byte{
		"list-sessions":                   []byte("Session: 'console' (owner:SYSTEM type:console)\n"),
		"list-connections|console|--json": []byte(`[{"id":1,"username":"dcv-user"}]`),
	}}
	signedOut := windowsConsole("", time.Unix(100, 0))
	signedOut.Sessions[0].LogonAt = nil
	result := Collect(context.Background(), runner, func() vdimodel.WindowsInventory { return signedOut })
	require.Equal(t, vdimodel.StatusOK, result.Status)
	// A client connected at the Windows sign-in screen.
	require.Len(t, result.Sessions, 1)
	require.Equal(t, "console", result.Sessions[0].ID)
	require.Nil(t, result.Sessions[0].WindowsSessionID)
	require.Empty(t, result.Sessions[0].User)
	require.Equal(t, "dcv-user", result.Sessions[0].Connections[0].AuthenticatedUser)
	require.True(t, MatchesWindowsConsole(result.Sessions[0], signedOut))
	require.False(t, MatchesWindowsConsole(result.Sessions[0], windowsConsole("desktop-user", time.Unix(100, 0))))

	// With no connection either, the DCV session stays without a Windows logon.
	runner.responses["list-connections|console|--json"] = []byte(`[]`)
	result = Collect(context.Background(), runner, func() vdimodel.WindowsInventory { return signedOut })
	require.Equal(t, vdimodel.StatusOK, result.Status)
	require.Len(t, result.Sessions, 1)
	require.Nil(t, result.Sessions[0].WindowsSessionID)
	require.Empty(t, result.Sessions[0].Connections)

	// Unreadable connections stay partial while nobody is signed in.
	runner.errors = map[string]error{"list-connections|console|--json": errors.New("access denied")}
	result = Collect(context.Background(), runner, func() vdimodel.WindowsInventory { return signedOut })
	require.Equal(t, vdimodel.StatusPartial, result.Status)
	require.Equal(t, "could not collect DCV connections", result.Error)

	// A sign-in during collection leaves the console user unverified.
	runner.errors = nil
	reads := []vdimodel.WindowsInventory{signedOut, windowsConsole("desktop-user", time.Unix(100, 0))}
	result = Collect(context.Background(), runner, func() vdimodel.WindowsInventory {
		read := reads[0]
		reads = reads[1:]
		return read
	})
	require.Equal(t, vdimodel.StatusPartial, result.Status)
	require.Equal(t, "could not verify the Windows console user", result.Error)
}

func TestCollectEmptyDCVNeedsAnEmptyWindowsConsole(t *testing.T) {
	runner := &fakeRunner{responses: map[string][]byte{"list-sessions": nil}}
	collect := func(windows vdimodel.WindowsInventory) vdimodel.ProviderInventory {
		return Collect(context.Background(), runner, func() vdimodel.WindowsInventory { return windows })
	}

	signedIn := collect(windowsConsole("desktop-user", time.Unix(100, 0)))
	require.Equal(t, vdimodel.StatusPartial, signedIn.Status)
	require.Equal(t, "DCV has no console session while Windows may have a console user", signedIn.Error)
	require.Empty(t, signedIn.Sessions)

	// A failed WTS protocol query leaves the protocol empty. That session
	// may be the console, so it can't confirm an empty DCV list.
	unknownProtocol := windowsConsole("desktop-user", time.Unix(100, 0))
	unknownProtocol.Sessions[0].Protocol = ""
	require.Equal(t, vdimodel.StatusPartial, collect(unknownProtocol).Status)
	require.False(t, HasNoConsoleUser(unknownProtocol))

	// A console session can lose its station name, for example when it is
	// disconnected, but it keeps its user.
	unnamedConsole := windowsConsole("desktop-user", time.Unix(100, 0))
	unnamedConsole.Sessions[0].Name = ""
	require.Equal(t, vdimodel.StatusPartial, collect(unnamedConsole).Status)

	// A user on a known remote protocol isn't on the console.
	rdpOnly := windowsConsole("", time.Unix(100, 0))
	rdpOnly.Sessions[0].LogonAt = nil
	rdpOnly.Sessions = append(rdpOnly.Sessions, vdimodel.WindowsSession{WindowsSessionID: 3, Name: "RDP-Tcp#0", Protocol: vdimodel.ProtocolRDP, User: "remote-user"})
	require.Equal(t, vdimodel.StatusOK, collect(rdpOnly).Status)
	require.True(t, HasNoConsoleUser(rdpOnly))

	failed := collect(vdimodel.WindowsInventory{SourceStatus: vdimodel.SourceStatus{Status: vdimodel.StatusError}})
	require.Equal(t, vdimodel.StatusPartial, failed.Status)

	signedOut := windowsConsole("", time.Unix(100, 0))
	signedOut.Sessions[0].LogonAt = nil
	empty := collect(signedOut)
	require.Equal(t, vdimodel.StatusOK, empty.Status)
	require.Empty(t, empty.Sessions)
}

func windowsConsole(user string, logon time.Time) vdimodel.WindowsInventory {
	return vdimodel.WindowsInventory{
		SourceStatus: vdimodel.SourceStatus{Status: vdimodel.StatusOK},
		Sessions: []vdimodel.WindowsSession{
			{WindowsSessionID: 2, Name: "Console", Protocol: "console", User: user, Domain: "CORP", LogonAt: &logon},
		},
	}
}
