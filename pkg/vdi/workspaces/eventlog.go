// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package workspaces

import (
	"encoding/xml"
	"errors"
	"strings"
	"time"
)

// LocalSessionManager is the Windows provider for session lifecycle observations.
const LocalSessionManager = "Microsoft-Windows-TerminalServices-LocalSessionManager"

// ErrIgnoredEvent indicates an observation outside the session lifecycle scope.
var ErrIgnoredEvent = errors.New("ignored LocalSessionManager event")

var errInvalidEvent = errors.New("invalid LocalSessionManager event")

type eventXML struct {
	XMLName xml.Name `xml:"Event"`
	System  struct {
		Provider struct {
			Name string `xml:"Name,attr"`
		} `xml:"Provider"`
		Kind   Kind   `xml:"EventID"`
		Record uint64 `xml:"EventRecordID"`
		Time   struct {
			Value string `xml:"SystemTime,attr"`
		} `xml:"TimeCreated"`
	} `xml:"System"`
	UserData struct {
		User      string  `xml:"User"`
		SessionID *uint32 `xml:"SessionID"`
	} `xml:"UserData>EventXML"`
}

// ParseLocalSessionManagerXML normalizes one event and never returns raw source data in errors.
func ParseLocalSessionManagerXML(raw []byte) (Observation, error) {
	var record eventXML
	if err := xml.Unmarshal(raw, &record); err != nil {
		return Observation{}, errInvalidEvent
	}
	if record.System.Provider.Name != LocalSessionManager {
		return Observation{}, ErrIgnoredEvent
	}
	switch record.System.Kind {
	case Logon, Logoff, Disconnect, Reconnect:
	default:
		return Observation{}, ErrIgnoredEvent
	}
	user := strings.TrimSpace(record.UserData.User)
	if i := strings.LastIndexByte(user, '\\'); i >= 0 {
		user = user[i+1:]
	}
	if strings.EqualFold(user, "SYSTEM") {
		return Observation{}, ErrIgnoredEvent
	}
	occurred, err := time.Parse(time.RFC3339Nano, record.System.Time.Value)
	if err != nil || occurred.UnixMilli() <= 0 || record.System.Record == 0 || record.UserData.SessionID == nil {
		return Observation{}, errInvalidEvent
	}
	return Observation{
		Kind:             record.System.Kind,
		OccurredAt:       occurred.UnixMilli(),
		WindowsSessionID: *record.UserData.SessionID,
		RecordID:         record.System.Record,
	}, nil
}
