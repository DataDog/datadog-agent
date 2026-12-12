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

	"github.com/DataDog/datadog-agent/pkg/vdi/lifecycleevents"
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
func ParseLocalSessionManagerXML(raw []byte, serviceAccount string) (Observation, error) {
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
	if strings.EqualFold(accountName(user), "SYSTEM") {
		return Observation{}, ErrIgnoredEvent
	}
	occurred, err := time.Parse(time.RFC3339Nano, record.System.Time.Value)
	if err != nil || occurred.UnixMilli() <= 0 || record.System.Record == 0 || record.UserData.SessionID == nil {
		return Observation{}, errInvalidEvent
	}
	domain, name, split := strings.Cut(user, "\\")
	if !split {
		domain, name = "", user
	}
	return Observation{
		Kind:             record.System.Kind,
		OccurredAt:       occurred.UnixMilli(),
		WindowsSessionID: *record.UserData.SessionID,
		RecordID:         record.System.Record,
		Account:          eligibleAccount(lifecycleevents.User{Name: name, Domain: domain}, serviceAccount),
	}, nil
}

func accountName(value string) string {
	return value[strings.LastIndexByte(value, '\\')+1:]
}

func eligibleAccount(user lifecycleevents.User, serviceAccount string) Account {
	name, domain := user.Name, user.Domain
	serviceName := accountName(strings.TrimSpace(serviceAccount))
	if name == "" || serviceName == "" || strings.HasSuffix(name, "$") || strings.EqualFold(name, serviceName) {
		return Account{}
	}
	for _, excluded := range []string{"NT AUTHORITY", "NT SERVICE", "Window Manager", "Font Driver Host"} {
		if strings.EqualFold(domain, excluded) {
			return Account{}
		}
	}
	if user.Validate() != nil {
		return Account{}
	}
	return Account{Name: name, Domain: domain}
}
