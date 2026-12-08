// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package lifecycleevents

import (
	"encoding/json"
	"time"
)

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
func BuildPayload(host string, ev Event) ([]byte, error) {
	if err := validateToken("host", host, true); err != nil {
		return nil, err
	}
	if err := ev.Validate(); err != nil {
		return nil, err
	}
	if ev.User != nil && (!ev.User.Verified || (ev.User.Name == "" && ev.User.Domain == "")) {
		ev.User = nil
	}

	displayTime := ev.ObservedAt
	if ev.TimeQuality == "exact" {
		displayTime = *ev.OccurredAt
	}

	detail := "Windows session " + ev.SessionUID
	if ev.ConnectionFields != nil {
		detail += ", DCV connection " + ev.ConnectionUID
	}
	return json.Marshal(payload{Data: eventData{
		Type: "event",
		Attributes: envelopeAttributes{
			Host:          host,
			Title:         "WorkSpaces Personal " + ev.EventType,
			Message:       ev.EventType + ": " + detail,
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
					Product:       "workspaces_personal",
					Event:         ev,
				}},
			},
		},
	}})
}
