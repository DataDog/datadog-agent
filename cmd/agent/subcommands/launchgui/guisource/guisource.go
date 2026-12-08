// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package guisource lists what can open the Agent GUI. Clients send it as the source
// query parameter of the GUI intent request, and it is reported in the API telemetry.
//
// The package has no dependencies, so that the API telemetry middleware, which every
// agent process links, can read SourcesLaunchGUI without importing the launch-gui command.
package guisource

// What opened the Agent GUI. The Windows installer passes Installer and AppDrawer to
// ddtray's --launch-gui-source as literal strings
// (tools/windows/DatadogAgentInstaller/WixSetup/Datadog Agent/AgentInstaller.cs).
const (
	// Installer is the Windows installer, at the end of the installation.
	Installer = "installer"
	// LaunchGUI is the agent's launch-gui subcommand.
	LaunchGUI = "launch-gui"
	// TrayIcon is the Windows tray icon's menu.
	TrayIcon = "tray-icon"
	// AppDrawer is the Windows Start menu shortcut.
	AppDrawer = "app-drawer"
)

// SourcesLaunchGUI lists every value above.
var SourcesLaunchGUI = []string{Installer, LaunchGUI, TrayIcon, AppDrawer}
