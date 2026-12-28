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
)

// DCVRecord holds only allowlisted fields from one DCV server.log line.
// Time is the header token as written; it makes no zone or clock claim.
type DCVRecord struct {
	Kind          DCVRecordKind
	Time          string `json:"-"`
	DCVSessionID  string
	ConnectionID  uint64 // numeric client ID
	ConnectionKey string // digest of the opaque connection value, which never leaves system-probe
}

var (
	// ErrIgnoredDCVRecord marks a well-formed line that is not a supported record.
	ErrIgnoredDCVRecord = errors.New("ignored DCV server.log record")
	errInvalidDCVRecord = errors.New("invalid DCV server.log record")
)

const (
	maxDCVLineLength = 4096
	maxDCVIDLength   = 128
	dcvBuildPattern  = `[0-9]{1,10}`
	dcvClientPart    = `^Client ([0-9]+) \(user: [^()\r\n]+\) `
)

var (
	dcvToken          = `[A-Za-z0-9._-]{1,` + strconv.Itoa(maxDCVIDLength) + `}`
	dcvConnectionPart = ` \[connection: '(` + dcvToken + `)'\]$`
	dcvHeader         = regexp.MustCompile(`^([0-9]{4}-[0-9]{2}-[0-9]{2} [0-9]{2}:[0-9]{2}:[0-9]{2},[0-9]{6}) \[ +[0-9]+:[0-9]+ +\] (` + dcvBuildPattern + `) ([A-Za-z]+) +([A-Za-z-]+) - (.+)$`)
	dcvClientPrefix   = regexp.MustCompile(`^Client [0-9]+ `)
	dcvConnect        = regexp.MustCompile(dcvClientPart + `connected to session with ID (` + dcvToken + `)` + dcvConnectionPart)
	dcvDisconnect     = regexp.MustCompile(dcvClientPart + `disconnected from session with ID (` + dcvToken + `) with reason [A-Za-z0-9_-]+` + dcvConnectionPart)
	dcvBinding        = regexp.MustCompile(`^Agent of session '` + dcvToken + `' launched \(mode: '([a-z]+)', user: '([^'\r\n]+)', windows-session-id: ([0-9]+), pid: [0-9]+\)$`)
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
	at, level, logger, msg := h[1], h[3], h[4], h[5]
	switch {
	case level == "INFO" && logger == "session-manager" && dcvClientPrefix.MatchString(msg):
		return parseDCVClient(at, msg)
	case level == "INFO" && logger == "agentlauncher" && strings.HasPrefix(msg, "Agent of session '"):
		return DCVRecord{}, ignoreDCVBinding(msg)
	}
	return DCVRecord{}, ErrIgnoredDCVRecord
}

func dcvBuild(line []byte) string {
	s := strings.TrimSuffix(strings.TrimSuffix(string(line), "\n"), "\r")
	if len(s) <= maxDCVLineLength {
		if h := dcvHeader.FindStringSubmatch(s); h != nil {
			return h[2]
		}
	}
	return ""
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
	return DCVRecord{Kind: kind, Time: at, DCVSessionID: m[2], ConnectionID: id, ConnectionKey: uid("", m[3])}, nil
}

// ignoreDCVBinding preserves gap detection for malformed binding lines without retaining the mapping.
func ignoreDCVBinding(msg string) error {
	m := dcvBinding.FindStringSubmatch(msg)
	if m == nil {
		return errInvalidDCVRecord
	}
	if m[1] == "user" && !strings.EqualFold(accountName(m[2]), "SYSTEM") {
		if _, err := strconv.ParseUint(m[3], 10, 32); err != nil {
			return errInvalidDCVRecord
		}
	}
	return ErrIgnoredDCVRecord
}
