// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package lifecycleevents

import (
	"encoding/json"
	"errors"
	"time"
)

// ProductWorkSpaces is the product reported for AWS WorkSpaces session events.
const ProductWorkSpaces = "workspaces"

type payload struct {
	Data eventData `json:"data"`
}

type eventData struct {
	Type       string             `json:"type"`
	Attributes envelopeAttributes `json:"attributes"`
}

type envelopeAttributes struct {
	Host          string          `json:"host"`
	Title         string          `json:"title"`
	Message       string          `json:"message"`
	Timestamp     string          `json:"timestamp"`
	Category      string          `json:"category"`
	IntegrationID string          `json:"integration_id"`
	Integration   integration     `json:"system-notable-events"`
	Attributes    eventAttributes `json:"attributes"`
}

type integration struct {
	EventType string `json:"event_type"`
}

type eventAttributes struct {
	Status   string           `json:"status"`
	Priority string           `json:"priority"`
	Custom   customAttributes `json:"custom"`
}

type customAttributes struct {
	VDI vdiPayload `json:"vdi"`
}

type vdiPayload struct {
	SchemaVersion int    `json:"schema_version"`
	Provider      string `json:"provider"`
	Product       string `json:"product"`
	Event
}

// BuildPayload wraps a validated VDI v1 event in an Event Management v2 envelope.
func BuildPayload(host, product string, ev Event) ([]byte, error) {
	if err := validateToken("host", host, true); err != nil {
		return nil, err
	}
	if product != ProductWorkSpaces {
		return nil, errors.New("invalid product")
	}
	if ev.User != nil && (!ev.User.Verified || ev.User.Name == "" || ev.User.Validate() != nil) {
		ev.User = nil
	}
	if err := ev.Validate(); err != nil {
		return nil, err
	}

	displayTime := ev.ObservedAt
	if ev.TimeQuality == "exact" {
		displayTime = *ev.OccurredAt
	}

	title, message := eventText(host, ev)
	return json.Marshal(payload{Data: eventData{
		Type: "event",
		Attributes: envelopeAttributes{
			Host:          host,
			Title:         title,
			Message:       message,
			Timestamp:     time.UnixMilli(displayTime).UTC().Format("2006-01-02T15:04:05.000000Z"),
			Category:      "alert",
			IntegrationID: "system-notable-events",
			Integration:   integration{EventType: "vdi_lifecycle"},
			Attributes: eventAttributes{
				Status:   "ok",
				Priority: "5",
				Custom: customAttributes{VDI: vdiPayload{
					SchemaVersion: 1,
					Provider:      "aws",
					Product:       product,
					Event:         ev,
				}},
			},
		},
	}})
}

func eventText(host string, ev Event) (string, string) {
	const prefix = "WorkSpaces: "
	var action, neutral string
	subject := "Windows session "
	switch {
	case ev.Action == ActionSignedIn && ev.EventType == "session.started":
		action, neutral = "signed in", "started"
	case ev.Action == ActionSignedOut && ev.EventType == "session.ended" && ev.Source != "reconciliation" &&
		(ev.SessionFields == nil || ev.EndSource != "reconciliation"):
		action, neutral = "signed out", "ended"
	case ev.Action == ActionDisconnected && ev.EventType == "session.active" && ev.SessionFields != nil && ev.ConnectionState == "disconnected":
		action, neutral = "disconnected", "disconnected"
	case ev.Action == ActionReconnected && ev.EventType == "session.active" && ev.SessionFields != nil && ev.ConnectionState == "connected":
		action, neutral = "reconnected", "reconnected"
	case ev.Action == ActionDCVLinked && ev.EventType == "session.active" && ev.DCV != nil:
		const summary = "Windows session linked to DCV session"
		return prefix + summary, summary + " on " + host + "."
	case ev.Action == ActionClientConnected && ev.EventType == "connection.connected":
		subject, action, neutral = "DCV client ", "connected a DCV client", "connected"
	case ev.Action == ActionClientDisconnected && ev.EventType == "connection.disconnected":
		subject, action, neutral = "DCV client ", "disconnected a DCV client", "disconnected"
	}

	var summary string
	switch {
	case action != "" && ev.User != nil:
		account := ev.User.Name
		if ev.User.Domain != "" {
			account = ev.User.Domain + "\\" + account
		}
		summary = account + " " + action
	case action != "":
		summary = subject + neutral
	case ev.EventType == "session.active":
		summary = "Session state updated"
	default:
		detail := "Windows session " + ev.SessionUID
		if ev.ConnectionFields != nil {
			detail += ", DCV connection " + ev.ConnectionUID
		}
		return prefix + ev.EventType, ev.EventType + ": " + detail
	}
	return prefix + summary, summary + " on " + host + "."
}
