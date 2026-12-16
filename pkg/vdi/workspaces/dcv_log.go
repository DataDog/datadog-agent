// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package workspaces

import (
	"errors"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

// DCVRecordKind is a supported Amazon DCV server.log record.
type DCVRecordKind uint8

const (
	DCVConnected DCVRecordKind = iota + 1
	DCVDisconnected
	DCVAgentBinding
)

// DCVRecord holds only allowlisted fields from one DCV 2026.0 server.log line.
// Time is the header token as written; it makes no zone or clock claim.
type DCVRecord struct {
	Kind             DCVRecordKind
	Time             string `json:"-"`
	DCVSessionID     string
	ConnectionID     uint64 // numeric client ID; zero for bindings
	ConnectionSuffix string // trailing UUID of the opaque connection value
	WindowsSessionID uint32 // bindings only
}

var (
	// ErrIgnoredDCVRecord marks a well-formed line that is not a supported record.
	ErrIgnoredDCVRecord = errors.New("ignored DCV server.log record")
	// ErrUnsupportedDCVBuild marks a well-formed line from an unverified DCV build.
	ErrUnsupportedDCVBuild = errors.New("unsupported DCV server.log build")
	errInvalidDCVRecord    = errors.New("invalid DCV server.log record")
)

const (
	dcvReferenceBuild = "25352" // DCV 2026.0 (r25352)
	maxDCVLineLength  = 4096
	dcvUUID           = `[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`
	dcvClientPart     = `^Client ([0-9]+) \(user: [^()\r\n]+\) `
	dcvConnectionPart = ` \[connection: '[A-Za-z0-9]+(?:-[A-Za-z0-9]+)*-(` + dcvUUID + `)'\]$`
)

var (
	dcvHeader       = regexp.MustCompile(`^([0-9]{4}-[0-9]{2}-[0-9]{2} [0-9]{2}:[0-9]{2}:[0-9]{2},[0-9]{6}) \[ +[0-9]+:[0-9]+ +\] ([0-9]+) ([A-Za-z]+) +([A-Za-z-]+) - (.+)$`)
	dcvClientPrefix = regexp.MustCompile(`^Client [0-9]+ `)
	dcvConnect      = regexp.MustCompile(dcvClientPart + `connected to session with ID (` + dcvUUID + `)` + dcvConnectionPart)
	dcvDisconnect   = regexp.MustCompile(dcvClientPart + `disconnected from session with ID (` + dcvUUID + `) with reason [A-Za-z0-9_-]+` + dcvConnectionPart)
	dcvBinding      = regexp.MustCompile(`^Agent of session '(` + dcvUUID + `)' launched \(mode: '([a-z]+)', user: '([^'\r\n]+)', windows-session-id: ([0-9]+), pid: [0-9]+\)$`)
)

// ParseDCVServerLogLine normalizes one complete line and never returns source data in errors.
// Only one trailing LF or CRLF is accepted; the caller owns reading and line framing.
func ParseDCVServerLogLine(line []byte) (DCVRecord, error) {
	s := strings.TrimSuffix(strings.TrimSuffix(string(line), "\n"), "\r")
	if len(s) > maxDCVLineLength || !utf8.ValidString(s) || strings.ContainsAny(s, "\r\n") {
		return DCVRecord{}, errInvalidDCVRecord
	}
	h := dcvHeader.FindStringSubmatch(s)
	if h == nil {
		return DCVRecord{}, errInvalidDCVRecord
	}
	if h[2] != dcvReferenceBuild {
		return DCVRecord{}, ErrUnsupportedDCVBuild
	}
	at, level, logger, msg := h[1], h[3], h[4], h[5]
	switch {
	case level == "INFO" && logger == "session-manager" && dcvClientPrefix.MatchString(msg):
		return parseDCVClient(at, msg)
	case level == "INFO" && logger == "agentlauncher" && strings.HasPrefix(msg, "Agent of session '"):
		return parseDCVBinding(at, msg)
	}
	return DCVRecord{}, ErrIgnoredDCVRecord
}

func parseDCVClient(at, msg string) (DCVRecord, error) {
	kind, m := DCVConnected, dcvConnect.FindStringSubmatch(msg)
	if m == nil {
		kind, m = DCVDisconnected, dcvDisconnect.FindStringSubmatch(msg)
	}
	if m == nil {
		return DCVRecord{}, errInvalidDCVRecord
	}
	id, err := strconv.ParseUint(m[1], 10, 64)
	if err != nil {
		return DCVRecord{}, errInvalidDCVRecord
	}
	return DCVRecord{Kind: kind, Time: at, DCVSessionID: m[2], ConnectionID: id, ConnectionSuffix: m[3]}, nil
}

// parseDCVBinding keeps only interactive user-agent bindings; SYSTEM and other roles are ignored.
func parseDCVBinding(at, msg string) (DCVRecord, error) {
	m := dcvBinding.FindStringSubmatch(msg)
	if m == nil {
		return DCVRecord{}, errInvalidDCVRecord
	}
	if m[2] != "user" || strings.EqualFold(accountName(m[3]), "SYSTEM") {
		return DCVRecord{}, ErrIgnoredDCVRecord
	}
	id, err := strconv.ParseUint(m[4], 10, 32)
	if err != nil {
		return DCVRecord{}, errInvalidDCVRecord
	}
	return DCVRecord{Kind: DCVAgentBinding, Time: at, DCVSessionID: m[1], WindowsSessionID: uint32(id)}, nil
}
