// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package lifecycleevents builds and submits WorkSpaces lifecycle events.
package lifecycleevents

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Event is the allowlisted input to the VDI v1 payload. Timestamps are UTC epoch milliseconds.
type Event struct {
	EventUID           string `json:"event_uid"`
	EventType          string `json:"event_type"`
	Source             string `json:"source"`
	ObservedAt         int64  `json:"observed_at"`
	TimeQuality        string `json:"time_quality"`
	OccurredAt         *int64 `json:"occurred_at,omitempty"`
	OccurredLowerBound *int64 `json:"occurred_lower_bound,omitempty"`
	OccurredUpperBound *int64 `json:"occurred_upper_bound,omitempty"`
	SessionUID         string `json:"session_uid"`
	StartedAt          *int64 `json:"started_at,omitempty"`
	*SessionFields
	*ConnectionFields
	// Session events carry only session_id.
	DCV  *DCV  `json:"dcv,omitempty"`
	User *User `json:"user,omitempty"`
	// Action describes a confirmed transition for display only.
	Action string `json:"-"`
}

// Display actions describe confirmed Windows session transitions.
const (
	ActionSignedIn     = "signed_in"
	ActionDisconnected = "disconnected"
	ActionReconnected  = "reconnected"
	ActionSignedOut    = "signed_out"
	ActionDCVLinked    = "dcv_linked"
)

// Display actions describe confirmed DCV client transitions, never Windows session changes.
const (
	ActionClientConnected    = "client_connected"
	ActionClientDisconnected = "client_disconnected"
)

// SessionFields describes the Windows session, not an individual DCV attachment.
type SessionFields struct {
	ConnectionState     string  `json:"connection_state,omitempty"`
	ActivityState       string  `json:"activity_state,omitempty"`
	LockState           string  `json:"lock_state,omitempty"`
	EndedAt             *int64  `json:"ended_at,omitempty"`
	EndSource           string  `json:"end_source,omitempty"`
	ConnectionCount     *uint64 `json:"connection_count,omitempty"`
	ConnectedDurationMS *uint64 `json:"connected_duration_ms,omitempty"`
}

// ConnectionFields describes one DCV attachment within a Windows session.
type ConnectionFields struct {
	ConnectionUID     string  `json:"connection_uid"`
	WindowsSessionUID string  `json:"windows_session_uid,omitempty"`
	Transport         string  `json:"transport,omitempty"`
	NativeReasonCode  string  `json:"native_reason_code,omitempty"`
	DisconnectReason  string  `json:"disconnect_reason,omitempty"`
	Client            *Client `json:"client,omitempty"`
}

// Client contains only the normalized parts of DCV client attribution.
// Version must come from the parsed client version, never from an address field.
type Client struct {
	Application string `json:"application,omitempty"`
	Version     string `json:"version,omitempty"`
	OS          string `json:"os,omitempty"`
}

// DCV carries scoped native IDs for correlation with VDI metrics.
type DCV struct {
	SessionID        string `json:"session_id,omitempty"`
	SessionCreatedAt *int64 `json:"session_created_at,omitempty"`
	ConnectionID     string `json:"connection_id,omitempty"`
}

// ValidateSessionID checks a required DCV session ID before retaining a link.
func (d DCV) ValidateSessionID() error {
	return validateToken("dcv.session_id", d.SessionID, true)
}

// User is emitted only when the caller verifies it belongs to the interactive Windows session.
type User struct {
	Name     string `json:"name,omitempty"`
	Domain   string `json:"domain,omitempty"`
	Verified bool   `json:"-"`
}

// Validate checks account parts without including their values in errors.
func (u User) Validate() error {
	if strings.EqualFold(u.Name, "SYSTEM") || !validAccountPart(u.Name) {
		return errors.New("invalid user.name")
	}
	if !validAccountPart(u.Domain) {
		return errors.New("invalid user.domain")
	}
	return nil
}

func validAccountPart(value string) bool {
	if len(value) > maxTokenLength || !utf8.ValidString(value) || strings.TrimSpace(value) != value ||
		ipv4Token.MatchString(value) || sidToken.MatchString(value) || brokerToken.MatchString(value) {
		return false
	}
	for _, r := range value {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && !unicode.IsMark(r) && !strings.ContainsRune(" ._-'!#$%&()^{}~", r) {
			return false
		}
	}
	return true
}

const (
	maxTokenLength = 255
	ipv4Octet      = `(?:25[0-5]|2[0-4][0-9]|1[0-9]{2}|[1-9]?[0-9])`
)

var (
	allowedToken = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	// Require whole octets even when a dot separates the address from surrounding text.
	ipv4Token     = regexp.MustCompile(`(^|[^0-9])(?:` + ipv4Octet + `\.){3}` + ipv4Octet + `([^0-9]|$)`)
	sidToken      = regexp.MustCompile(`(?i)(^|[^a-z0-9])s-1-[0-9]+(?:-[0-9]+)+`)
	brokerToken   = regexp.MustCompile(`(?i)prod-[a-z0-9-]+-[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}`)
	clientVersion = regexp.MustCompile(`^[0-9]+(?:\.[0-9]+){1,3}$`)
)

func validateToken(field, value string, required bool) error {
	if value == "" && !required {
		return nil
	}
	// The allowed alphabet already excludes the colons in any IPv6 address.
	if len(value) > maxTokenLength || !allowedToken.MatchString(value) || ipv4Token.MatchString(value) ||
		sidToken.MatchString(value) || brokerToken.MatchString(value) {
		return fmt.Errorf("invalid %s", field)
	}
	return nil
}

func validateOptionalEnum(field, value string, allowed ...string) error {
	if value != "" && !slices.Contains(allowed, value) {
		return fmt.Errorf("invalid %s", field)
	}
	return nil
}

// Validate rejects unsupported values without including event data in errors.
func (e Event) Validate() error {
	if err := validateToken("event_uid", e.EventUID, true); err != nil {
		return err
	}
	if err := validateToken("session_uid", e.SessionUID, true); err != nil {
		return err
	}
	switch e.EventType {
	case "session.started", "session.discovered", "session.active", "session.ended":
		if e.ConnectionFields != nil {
			return errors.New("session events cannot carry connection fields")
		}
	case "connection.connected", "connection.disconnected":
		if e.SessionFields != nil || e.ConnectionFields == nil {
			return errors.New("connection events require connection fields and cannot carry session-only fields")
		}
	default:
		return errors.New("invalid event_type")
	}
	switch e.Source {
	case "eventlog", "wts", "reconciliation", "dcv_list_connections", "dcv_server_log":
	default:
		return errors.New("invalid source")
	}
	if err := e.validateTimes(); err != nil {
		return err
	}
	if e.SessionFields != nil {
		if err := e.SessionFields.validate(); err != nil {
			return err
		}
	}
	if e.ConnectionFields != nil {
		if err := e.ConnectionFields.validate(); err != nil {
			return err
		}
	}
	if e.DCV != nil {
		if e.ConnectionFields == nil || e.DCV.SessionID != "" {
			if err := e.DCV.ValidateSessionID(); err != nil {
				return err
			}
		}
		if e.ConnectionFields == nil && (e.DCV.ConnectionID != "" || e.DCV.SessionCreatedAt != nil) {
			return errors.New("session events can only carry dcv.session_id")
		}
		if err := validateToken("dcv.connection_id", e.DCV.ConnectionID, false); err != nil {
			return err
		}
	}
	if e.User != nil {
		return e.User.Validate()
	}
	return nil
}

func (e Event) validateTimes() error {
	const lastDisplayMillis = 253402300799999 // 9999-12-31T23:59:59.999Z
	if e.ObservedAt <= 0 || e.ObservedAt > lastDisplayMillis {
		return errors.New("invalid observed_at")
	}
	switch e.TimeQuality {
	case "exact":
		if e.OccurredAt == nil || *e.OccurredAt < 0 || *e.OccurredAt > lastDisplayMillis ||
			e.OccurredLowerBound != nil || e.OccurredUpperBound != nil {
			return errors.New("exact time requires occurred_at without bounds")
		}
	case "bounded":
		if e.OccurredAt != nil || e.OccurredLowerBound == nil || e.OccurredUpperBound == nil ||
			*e.OccurredLowerBound > *e.OccurredUpperBound {
			return errors.New("bounded time requires ordered bounds without occurred_at")
		}
	case "unknown":
		if e.OccurredAt != nil || e.OccurredLowerBound != nil || e.OccurredUpperBound != nil {
			return errors.New("unknown time cannot carry occurrence timestamps")
		}
	default:
		return errors.New("invalid time_quality")
	}
	return nil
}

func (s SessionFields) validate() error {
	if err := validateOptionalEnum("connection_state", s.ConnectionState, "connected", "disconnected", "unknown"); err != nil {
		return err
	}
	if err := validateOptionalEnum("activity_state", s.ActivityState, "active", "idle", "unknown"); err != nil {
		return err
	}
	if err := validateOptionalEnum("lock_state", s.LockState, "locked", "unlocked", "unknown"); err != nil {
		return err
	}
	return validateOptionalEnum("end_source", s.EndSource, "eventlog", "wts", "reconciliation")
}

func (c ConnectionFields) validate() error {
	if err := validateToken("connection_uid", c.ConnectionUID, true); err != nil {
		return err
	}
	if err := validateOptionalEnum("transport", c.Transport, "quic", "websocket", "unknown"); err != nil {
		return err
	}
	if err := validateOptionalEnum("native_reason_code", c.NativeReasonCode, "NO_ERROR", "EVICTED", "other"); err != nil {
		return err
	}
	if err := validateOptionalEnum("disconnect_reason", c.DisconnectReason, "client_disconnect", "transport_lost", "unknown"); err != nil {
		return err
	}
	if c.Client != nil {
		if err := validateToken("client.application", c.Client.Application, false); err != nil {
			return err
		}
		if version := c.Client.Version; version != "" && (len(version) > maxTokenLength || !clientVersion.MatchString(version)) {
			return errors.New("invalid client.version")
		}
		if err := validateToken("client.os", c.Client.OS, false); err != nil {
			return err
		}
	}
	return validateToken("windows_session_uid", c.WindowsSessionUID, false)
}
