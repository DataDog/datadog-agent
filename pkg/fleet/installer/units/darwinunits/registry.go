// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package darwinunits is the registry of the macOS service units.
package darwinunits

import (
	"embed"

	"github.com/DataDog/datadog-agent/pkg/fleet/installer/units"
)

//go:embed gen
var generated embed.FS

// Launchd holds the LaunchDaemons, named by label.
var Launchd = struct {
	Procmgr, Agent, Sysprobe, DataPlane, Installer units.Unit
	// Supervisor swaps the jobs of a configuration experiment.
	Supervisor units.Unit
}{
	Procmgr:   units.New(generated, units.Launchd, "com.datadoghq.procmgr", ""),
	Agent:     units.New(generated, units.Launchd, "com.datadoghq.agent", ""),
	Sysprobe:  units.New(generated, units.Launchd, "com.datadoghq.sysprobe", ""),
	DataPlane: units.New(generated, units.Launchd, "com.datadoghq.data-plane", ""),
	Installer: units.New(generated, units.Launchd, "com.datadoghq.installer", ""),

	Supervisor: units.New(generated, units.Launchd, "com.datadoghq.supervisor", ""),
}

// GUI holds the per-user LaunchAgents, installed from the .plist.example files of the Agent
// configuration directory.
var GUI = struct {
	GUI, Monitor, OldMonitor units.Unit
}{
	GUI:        units.New(nil, units.Launchd, "com.datadoghq.gui", ""),
	Monitor:    units.New(nil, units.Launchd, "com.datadoghq.ai-usage-agent.desktop-monitor", ""),
	OldMonitor: units.New(nil, units.Launchd, "com.datadoghq.ai-prompt-logger.desktop-monitor", ""),
}

// Procmgr holds the processes.d entries.
var Procmgr = struct {
	Sysprobe units.Unit
}{
	Sysprobe: units.New(generated, units.Procmgr, "datadog-agent-sysprobe.yaml", ""),
}

// All returns every macOS unit.
func All() []units.Unit {
	return units.Fields(Launchd, GUI, Procmgr)
}
