// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package dcv collects Amazon DCV session and connection inventory.
package dcv

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"

	vdimodel "github.com/DataDog/datadog-agent/pkg/vdi/model"
)

const (
	// CollectionTimeout bounds the entire DCV collection, including all CLI calls.
	CollectionTimeout = 5 * time.Second
	maxOutputBytes    = 1 << 20
)

var sessionLinePattern = regexp.MustCompile(`^Session:\s+(.+?)\s+\(owner:.*?\s+type:(virtual|console)(?:\s+.*)?\)$`)

// Runner executes one fixed DCV command and returns bounded output.
type Runner interface {
	Run(ctx context.Context, args ...string) ([]byte, error)
}

// Collect reads Amazon DCV inventory for the WorkSpaces Personal console.
func Collect(ctx context.Context, runner Runner, readWindows func() vdimodel.WindowsInventory) vdimodel.ProviderInventory {
	result := vdimodel.ProviderInventory{SourceStatus: vdimodel.SourceStatus{Status: vdimodel.StatusOK}}
	ctx, cancel := context.WithTimeout(ctx, CollectionTimeout)
	defer cancel()

	windowsBefore := readWindows()
	before := consoleSession(windowsBefore)
	output, err := runner.Run(ctx, "list-sessions")
	if err != nil {
		result.Status = vdimodel.StatusError
		result.Error = boundedError("list DCV sessions", err)
		return result
	}
	if len(output) > maxOutputBytes {
		result.Status = vdimodel.StatusError
		result.Error = "list DCV sessions: output exceeded 1 MiB"
		return result
	}

	sessions, err := parseSessions(output)
	if err != nil {
		result.Status = vdimodel.StatusError
		result.Error = boundedError("parse DCV sessions", err)
		return result
	}

	if len(sessions) == 0 {
		// No DCV session counts as no session only when both complete WTS
		// enumerations show nobody who could be on the console.
		windowsAfter := readWindows()
		if windowsBefore.Status != vdimodel.StatusOK || windowsAfter.Status != vdimodel.StatusOK {
			result.Status = vdimodel.StatusPartial
			result.Error = "could not verify the Windows console user"
		} else if hasConsoleUser(windowsBefore) || hasConsoleUser(windowsAfter) {
			result.Status = vdimodel.StatusPartial
			result.Error = "DCV has no console session while Windows may have a console user"
		}
		return result
	}
	// Personal runs one console session. Never guess a WTS mapping for a
	// virtual or multi-session host.
	if len(sessions) != 1 || sessions[0].kind != "console" {
		return vdimodel.ProviderInventory{SourceStatus: vdimodel.SourceStatus{
			Status: vdimodel.StatusError, Error: "DCV inventory requires a single WorkSpaces Personal console session",
		}}
	}
	session := vdimodel.Session{ID: sessions[0].id, Protocol: vdimodel.ProtocolDCV}
	connectionOutput, err := runner.Run(ctx, "list-connections", session.ID, "--json")
	if err == nil {
		session.Connections, err = parseConnections(connectionOutput)
	}
	if err != nil {
		result.Status = vdimodel.StatusPartial
		result.Error = "could not collect DCV connections"
	}
	windowsAfter := readWindows()
	after := consoleSession(windowsAfter)
	if ctx.Err() != nil {
		return vdimodel.ProviderInventory{SourceStatus: vdimodel.SourceStatus{
			Status: vdimodel.StatusError, Error: "DCV collection exceeded its time limit",
		}}
	}
	// The DCV console session outlives Windows logons. With nobody signed in,
	// which two complete WTS enumerations can show, a client can still be
	// connected at the Windows sign-in screen: keep the DCV session and its
	// connections without a Windows logon.
	if HasNoConsoleUser(windowsBefore) && HasNoConsoleUser(windowsAfter) {
		result.Sessions = []vdimodel.Session{session}
		return result
	}
	if before == nil || after == nil || before.WindowsSessionID != after.WindowsSessionID ||
		before.User != after.User || before.Domain != after.Domain || !before.LogonAt.Equal(*after.LogonAt) {
		result.Status = vdimodel.StatusPartial
		result.Error = "could not verify the Windows console user"
	} else {
		session.WindowsSessionID = &after.WindowsSessionID
		session.State = after.State
		session.LogonAt = after.LogonAt
		session.User = consoleUser(after)
	}
	result.Sessions = []vdimodel.Session{session}
	return result
}

// MatchesWindowsConsole checks whether a collected DCV session still belongs
// to the same Windows console logon, or, for a session collected with nobody
// signed in, whether nobody is signed in yet.
func MatchesWindowsConsole(session vdimodel.Session, inventory vdimodel.WindowsInventory) bool {
	if session.WindowsSessionID == nil {
		return HasNoConsoleUser(inventory)
	}
	console := consoleSession(inventory)
	return console != nil && session.WindowsSessionID != nil && session.LogonAt != nil &&
		*session.WindowsSessionID == console.WindowsSessionID && session.LogonAt.Equal(*console.LogonAt) &&
		session.User == consoleUser(console)
}

// HasNoConsoleUser reports whether a complete WTS enumeration shows nobody
// who could be on the console, the only case where an empty DCV list means no
// session.
func HasNoConsoleUser(inventory vdimodel.WindowsInventory) bool {
	return inventory.Status == vdimodel.StatusOK && !hasConsoleUser(inventory)
}

func consoleUser(console *vdimodel.WindowsSession) string {
	if console.Domain != "" {
		return console.Domain + `\` + console.User
	}
	return console.User
}

func isConsole(candidate vdimodel.WindowsSession) bool {
	return strings.EqualFold(candidate.Name, "console") && candidate.Protocol == "console" && candidate.WindowsSessionID != 0
}

// hasConsoleUser reports whether a signed-in session could hold the console.
// WTS keeps a session whose protocol query failed with no protocol, so only a
// known non-console protocol rules a signed-in session out.
func hasConsoleUser(inventory vdimodel.WindowsInventory) bool {
	for _, candidate := range inventory.Sessions {
		if candidate.WindowsSessionID != 0 && candidate.User != "" &&
			(candidate.Protocol == "console" || candidate.Protocol == "") {
			return true
		}
	}
	return false
}

func consoleSession(inventory vdimodel.WindowsInventory) *vdimodel.WindowsSession {
	if inventory.Status != vdimodel.StatusOK {
		return nil
	}
	var console *vdimodel.WindowsSession
	for i := range inventory.Sessions {
		candidate := &inventory.Sessions[i]
		if !isConsole(*candidate) {
			continue
		}
		if console != nil {
			return nil
		}
		console = candidate
	}
	if console == nil || console.User == "" || console.LogonAt == nil {
		return nil
	}
	return console
}

type listedSession struct {
	id   string
	kind string
}

func parseSessions(output []byte) ([]listedSession, error) {
	var sessions []listedSession
	for _, rawLine := range strings.Split(strings.ReplaceAll(string(output), "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		match := sessionLinePattern.FindStringSubmatch(line)
		if match == nil {
			return nil, errors.New("unexpected DCV session output")
		}
		sessionID, err := parseListedSessionID(match[1])
		if err != nil {
			return nil, err
		}
		sessions = append(sessions, listedSession{id: sessionID, kind: match[2]})
	}
	return sessions, nil
}

// DCV 2026 encloses session IDs in single quotes in list-sessions output,
// while older versions emit the ID without quotes. Quotes are presentation
// syntax and must not be passed literally to list-connections.
func parseListedSessionID(value string) (string, error) {
	if strings.HasPrefix(value, "'") || strings.HasSuffix(value, "'") {
		if len(value) < 2 || value[0] != '\'' || value[len(value)-1] != '\'' {
			return "", errors.New("invalid quoted DCV session ID")
		}
		value = value[1 : len(value)-1]
	}
	if err := validateSessionID(value); err != nil {
		return "", err
	}
	return value, nil
}

type connectionJSON struct {
	ID                  json.Number `json:"id"`
	Username            string      `json:"username"`
	UserAgent           string      `json:"user-agent"`
	ClientMode          string      `json:"client-mode"`
	ConnectionTime      string      `json:"connection-time"`
	LastInteractionTime string      `json:"last-interaction-time"`
	FirstFrameTime      string      `json:"first-frame-time"`
	Transport           string      `json:"transport"`
}

func parseConnections(output []byte) ([]vdimodel.DesktopConnection, error) {
	if len(output) > maxOutputBytes {
		return nil, errors.New("DCV connection output exceeded 1 MiB")
	}
	decoder := json.NewDecoder(bytes.NewReader(output))
	decoder.UseNumber()
	var raw []connectionJSON
	if err := decoder.Decode(&raw); err != nil {
		return nil, fmt.Errorf("decode connections: %w", err)
	}
	var trailing any
	if err := decoder.Decode(&trailing); err == nil {
		return nil, errors.New("decode connections: trailing JSON value")
	} else if !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("decode connections: trailing data: %w", err)
	}

	if raw == nil || len(raw) > 128 {
		return nil, errors.New("invalid DCV connection list")
	}
	connections := make([]vdimodel.DesktopConnection, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for _, item := range raw {
		id, err := parseConnectionID(item.ID)
		if err != nil {
			return nil, err
		}
		if _, duplicate := seen[id]; duplicate {
			return nil, errors.New("duplicate DCV connection ID")
		}
		seen[id] = struct{}{}
		connectedAt, err := parseOptionalTime("connection-time", item.ConnectionTime)
		if err != nil {
			return nil, err
		}
		lastInteractionAt, err := parseOptionalTime("last-interaction-time", item.LastInteractionTime)
		if err != nil {
			return nil, err
		}
		firstFrameAt, err := parseOptionalTime("first-frame-time", item.FirstFrameTime)
		if err != nil {
			return nil, err
		}
		connections = append(connections, vdimodel.DesktopConnection{
			ConnectionID:      id,
			AuthenticatedUser: item.Username,
			Transport:         strings.ToLower(item.Transport),
			ClientMode:        strings.ToLower(item.ClientMode),
			UserAgent:         item.UserAgent,
			ConnectedAt:       connectedAt,
			LastInteractionAt: lastInteractionAt,
			FirstFrameAt:      firstFrameAt,
		})
	}
	return connections, nil
}

func parseConnectionID(id json.Number) (string, error) {
	if id == "" {
		return "", errors.New("connection has no id")
	}
	parsed, err := strconv.ParseUint(string(id), 10, 64)
	if err != nil {
		return "", fmt.Errorf("invalid connection id %q", id)
	}
	return strconv.FormatUint(parsed, 10), nil
}

func parseOptionalTime(field, value string) (*time.Time, error) {
	if value == "" {
		return nil, nil
	}
	parsed, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return nil, fmt.Errorf("invalid %s %q: %w", field, value, err)
	}
	return &parsed, nil
}

var sessionIDPattern = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_:.-]{0,255}$`)

func validateSessionID(id string) error {
	if !sessionIDPattern.MatchString(id) {
		return errors.New("unsupported DCV session ID")
	}
	return nil
}

func validateCommandArgs(args []string) error {
	if len(args) == 1 && args[0] == "list-sessions" {
		return nil
	}
	if len(args) == 3 && args[0] == "list-connections" && args[2] == "--json" {
		return validateSessionID(args[1])
	}
	return errors.New("unsupported DCV command")
}

func boundedError(operation string, err error) string {
	return truncate(operation+": "+err.Error(), 1024)
}

func truncate(value string, max int) string {
	if len(value) <= max {
		return value
	}
	return value[:max]
}
