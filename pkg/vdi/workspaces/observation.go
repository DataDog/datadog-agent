// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package workspaces maps Windows Event Log observations to WorkSpaces Personal lifecycle events.
// Local identity and checkpoints are a stand-in for WINA-3087 and must be reconciled when it lands.
package workspaces

// Kind is a supported LocalSessionManager event ID.
type Kind uint16

const (
	Logon      Kind = 21
	Logoff     Kind = 23
	Disconnect Kind = 24
	Reconnect  Kind = 25
)

// Observation carries no attribution fields from the source record.
type Observation struct {
	Kind             Kind
	OccurredAt       int64
	WindowsSessionID uint32
	RecordID         uint64
}
