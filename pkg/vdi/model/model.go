// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package model contains the provider-neutral desktop session inventory exchanged
// between system-probe and VDI core checks.
package model

import "time"

const (
	// ProviderAWSWorkSpaces identifies the Amazon WorkSpaces inventory provider.
	ProviderAWSWorkSpaces = "aws_workspaces"
	// ProviderAzureVirtualDesktop identifies an explicitly configured AVD host.
	ProviderAzureVirtualDesktop = "azure_virtual_desktop"
	// ProtocolRDP identifies Microsoft Remote Desktop sessions.
	ProtocolRDP = "rdp"
	// ProtocolDCV identifies Amazon DCV protocol sessions.
	ProtocolDCV = "dcv"

	// StatusOK indicates that a source was collected completely.
	StatusOK = "ok"
	// StatusPartial indicates that a source was collected incompletely.
	StatusPartial = "partial"
	// StatusError indicates that a source could not be collected.
	StatusError = "error"
)

// SourceStatus describes the result of collecting one independent inventory source.
type SourceStatus struct {
	Status string `json:"status"`
	Error  string `json:"error,omitempty"`
}

// WindowsSession describes a Windows desktop session discovered through WTS.
type WindowsSession struct {
	Name             string     `json:"name,omitempty"`
	Protocol         string     `json:"protocol,omitempty"`
	WindowsSessionID uint32     `json:"windows_session_id"`
	User             string     `json:"user,omitempty"`
	Domain           string     `json:"domain,omitempty"`
	State            string     `json:"state"`
	LogonAt          *time.Time `json:"logon_at,omitempty"`
	LastInputAt      *time.Time `json:"last_input_at,omitempty"`
}

// WindowsInventory contains sessions reported by the local Windows host.
type WindowsInventory struct {
	SourceStatus
	Sessions []WindowsSession `json:"sessions,omitempty"`
}

// Session describes a provider-scoped VDI session.
type Session struct {
	ID               string              `json:"id"`
	Protocol         string              `json:"protocol,omitempty"`
	User             string              `json:"user,omitempty"`
	State            string              `json:"state,omitempty"`
	LogonAt          *time.Time          `json:"logon_at,omitempty"`
	LastInputAt      *time.Time          `json:"last_input_at,omitempty"`
	WindowsSessionID *uint32             `json:"windows_session_id,omitempty"`
	Connections      []DesktopConnection `json:"connections,omitempty"`
}

// DesktopConnection describes one authenticated client attachment.
type DesktopConnection struct {
	ConnectionID      string     `json:"connection_id"`
	AuthenticatedUser string     `json:"authenticated_user,omitempty"`
	Transport         string     `json:"transport,omitempty"`
	ClientMode        string     `json:"client_mode,omitempty"`
	UserAgent         string     `json:"user_agent,omitempty"`
	ConnectedAt       *time.Time `json:"connected_at,omitempty"`
	LastInteractionAt *time.Time `json:"last_interaction_at,omitempty"`
	FirstFrameAt      *time.Time `json:"first_frame_at,omitempty"`
}

// ProviderInventory contains the sessions returned by one VDI provider.
type ProviderInventory struct {
	SourceStatus
	Sessions []Session `json:"sessions,omitempty"`
}

// InventoryResponse is returned by the local system-probe VDI endpoint.
type InventoryResponse struct {
	CollectedAt time.Time                    `json:"collected_at"`
	Windows     WindowsInventory             `json:"windows"`
	Providers   map[string]ProviderInventory `json:"providers"`
}

// DCVInventoryEndpoint returns AWS WorkSpaces inventory on the local VDI module.
const DCVInventoryEndpoint = "/aws_workspaces"
