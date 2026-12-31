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

// ProductAzureVirtualDesktop is the product reported for Azure Virtual Desktop session events.
const ProductAzureVirtualDesktop = "azure_virtual_desktop"

var products = map[string]struct{ provider, titlePrefix string }{
	ProductWorkSpaces:          {"aws", "WorkSpaces: "},
	ProductAzureVirtualDesktop: {"azure", "Azure Virtual Desktop: "},
}

// SupportedProduct reports whether session events can be collected for the product.
func SupportedProduct(product string) bool {
	_, ok := products[product]
	return ok
}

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
	label, ok := products[product]
	if !ok {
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

	title, message := eventText(host, label.titlePrefix, ev)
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
					Provider:      label.provider,
					Product:       product,
					Event:         ev,
				}},
			},
		},
	}})
}

func eventText(host, prefix string, ev Event) (string, string) {
	var action, neutral string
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
		summary = "Windows session " + neutral
	case ev.EventType == "session.active":
		summary = "Session state updated"
	default:
		detail := "Windows session " + ev.SessionUID
		return prefix + ev.EventType, ev.EventType + ": " + detail
	}
	return prefix + summary, summary + " on " + host + "."
}
