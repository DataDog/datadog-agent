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
	"time"
	"unicode/utf8"

	"github.com/DataDog/datadog-agent/pkg/vdi/lifecycleevents"
)

// DCVRecordKind is a supported Amazon DCV server.log record.
type DCVRecordKind uint8

const (
	DCVConnected DCVRecordKind = iota + 1
	DCVDisconnected
	DCVLinked
)

// DCVRecord holds only allowlisted fields from one DCV server.log line.
// Time is the header token as written; it makes no zone or clock claim.
type DCVRecord struct {
	Kind          DCVRecordKind
	Time          string `json:"-"`
	DCVSessionID  string
	ConnectionID  uint64 // numeric client ID
	ConnectionKey string // digest of the opaque connection value, which never leaves system-probe
	// WindowsSessionID is set only on a link record; no account is retained.
	WindowsSessionID uint32 `json:",omitempty"`
	BindingAt        int64  `json:"binding_at,omitempty"`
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
	dcvLogTimeLayout = "2006-01-02 15:04:05,000000"
	dcvClientPart    = `^Client ([0-9]+) \(user: [^()\r\n]+\) `
)

var (
	dcvToken          = `[A-Za-z0-9._-]{1,` + strconv.Itoa(maxDCVIDLength) + `}`
	dcvConnectionPart = ` \[connection: '(` + dcvToken + `)'\]$`
	dcvHeader         = regexp.MustCompile(`^([0-9]{4}-[0-9]{2}-[0-9]{2} [0-9]{2}:[0-9]{2}:[0-9]{2},[0-9]{6}) \[ +[0-9]+:[0-9]+ +\] (` + dcvBuildPattern + `) ([A-Za-z]+) +([A-Za-z-]+) - (.+)$`)
	dcvClientPrefix   = regexp.MustCompile(`^Client [0-9]+ `)
	dcvConnect        = regexp.MustCompile(dcvClientPart + `connected to session with ID (` + dcvToken + `)` + dcvConnectionPart)
	dcvDisconnect     = regexp.MustCompile(dcvClientPart + `disconnected from session with ID (` + dcvToken + `) with reason [A-Za-z0-9_-]+` + dcvConnectionPart)
	dcvBinding        = regexp.MustCompile(`^Agent of session '(` + dcvToken + `)' launched \(mode: '([a-z]+)', user: '([^'\r\n]+)', windows-session-id: ([0-9]+), pid: [0-9]+\)$`)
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
		return parseDCVLink(at, msg, time.Local)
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

func parseDCVLink(at, msg string, loc *time.Location) (DCVRecord, error) {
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
	if id == 0 {
		return DCVRecord{}, ErrIgnoredDCVRecord
	}
	// DCV and the Agent share the host's local clock. Pilot log clock format is unverified.
	binding, err := time.ParseInLocation(dcvLogTimeLayout, at, loc)
	if err != nil || binding.Format(dcvLogTimeLayout) != at || (lifecycleevents.DCV{SessionID: m[1]}).ValidateSessionID() != nil {
		return DCVRecord{}, errInvalidDCVRecord
	}
	// An offset decrease repeats wall times on both sides of the transition.
	start, end := binding.ZoneBounds()
	_, offset := binding.Zone()
	if !start.IsZero() {
		_, before := start.Add(-time.Second).Zone()
		if binding.Sub(start) < time.Duration(before-offset)*time.Second {
			return DCVRecord{}, errInvalidDCVRecord
		}
	}
	if !end.IsZero() {
		_, after := end.Zone()
		if end.Sub(binding) <= time.Duration(offset-after)*time.Second {
			return DCVRecord{}, errInvalidDCVRecord
		}
	}
	return DCVRecord{Kind: DCVLinked, Time: at, DCVSessionID: m[1], WindowsSessionID: uint32(id), BindingAt: binding.UnixMilli()}, nil
}
