// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build windows

// Package systray provides a component for the system tray application
package systray

// team: windows-products

// Params for ddtray component
type Params struct {
	LaunchGuiFlag bool
	// LaunchGuiSource says what launched the GUI with LaunchGuiFlag (e.g. the installer or the
	// Start menu shortcut), and is reported in the agent's API telemetry.
	LaunchGuiSource    string
	LaunchElevatedFlag bool
	LaunchCommand      string
}

// Component for ddtray
type Component interface {
}
