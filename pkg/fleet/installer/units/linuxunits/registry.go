// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package linuxunits is the registry of the Linux service units.
package linuxunits

import (
	"embed"

	"github.com/DataDog/datadog-agent/pkg/fleet/installer/units"
)

//go:embed gen
var generated embed.FS

// Systemd holds the systemd units the installer writes.
var Systemd = struct {
	Agent, Installer, Trace, Process, Sysprobe, Security, DataPlane, Action, DDOT units.Unit
	RshellService, RshellSocket                                                   units.Unit
	// AgentProcmgr and InstallerProcmgr are the units when procmgr supervises the children, and
	// Procmgr the unit running procmgr.
	AgentProcmgr, InstallerProcmgr, Procmgr units.Unit
	// DDOTStandalone is the unit of the standalone datadog-agent-ddot package.
	DDOTStandalone units.Unit
}{
	Agent:            systemd("datadog-agent.service", ""),
	Installer:        systemd("datadog-agent-installer.service", ""),
	Trace:            systemd("datadog-agent-trace.service", ""),
	Process:          systemd("datadog-agent-process.service", ""),
	Sysprobe:         systemd("datadog-agent-sysprobe.service", ""),
	Security:         systemd("datadog-agent-security.service", ""),
	DataPlane:        systemd("datadog-agent-data-plane.service", ""),
	Action:           systemd("datadog-agent-action.service", ""),
	DDOT:             systemd("datadog-agent-ddot.service", ""),
	RshellService:    systemd("datadog-agent-rshell-privileged.service", ""),
	RshellSocket:     systemd("datadog-agent-rshell-privileged.socket", ""),
	AgentProcmgr:     systemd("datadog-agent.service", "procmgr"),
	InstallerProcmgr: systemd("datadog-agent-installer.service", "procmgr"),
	Procmgr:          systemd("datadog-agent-procmgr.service", ""),
	DDOTStandalone:   systemd("datadog-agent-ddot.service", "ddot"),
}

// Procmgr holds the processes.d entries.
var Procmgr = struct {
	DDOT, ActionExecutor, ParControl units.Unit
}{
	DDOT:           units.New(generated, units.Procmgr, "datadog-agent-ddot.yaml", ""),
	ActionExecutor: units.New(generated, units.Procmgr, "datadog-agent-action-executor.yaml", ""),
	ParControl:     units.New(generated, units.Procmgr, "datadog-agent-par-control.yaml", ""),
}

// Legacy holds the systemd units older installers wrote.
var Legacy = struct {
	Installer, Procmgrd units.Unit
}{
	Installer: units.New(nil, units.Systemd, "datadog-installer.service", ""),
	Procmgrd:  units.New(nil, units.Systemd, "datadog-agent-procmgrd.service", ""),
}

// Upstart holds the upstart jobs, shipped by the deb/rpm packages.
var Upstart = struct {
	Agent, Trace, Process, Sysprobe, Security, DataPlane, Procmgr, Action, DDOT units.Unit
}{
	Agent:     script(units.Upstart, "datadog-agent"),
	Trace:     script(units.Upstart, "datadog-agent-trace"),
	Process:   script(units.Upstart, "datadog-agent-process"),
	Sysprobe:  script(units.Upstart, "datadog-agent-sysprobe"),
	Security:  script(units.Upstart, "datadog-agent-security"),
	DataPlane: script(units.Upstart, "datadog-agent-data-plane"),
	Procmgr:   script(units.Upstart, "datadog-agent-procmgr"),
	Action:    script(units.Upstart, "datadog-agent-action"),
	DDOT:      script(units.Upstart, "datadog-agent-ddot"),
}

// Sysvinit holds the sysvinit scripts, shipped by the deb package.
var Sysvinit = struct {
	Agent, Trace, Process, Security, DataPlane, Procmgr, Action, DDOT units.Unit
}{
	Agent:     script(units.Sysvinit, "datadog-agent"),
	Trace:     script(units.Sysvinit, "datadog-agent-trace"),
	Process:   script(units.Sysvinit, "datadog-agent-process"),
	Security:  script(units.Sysvinit, "datadog-agent-security"),
	DataPlane: script(units.Sysvinit, "datadog-agent-data-plane"),
	Procmgr:   script(units.Sysvinit, "datadog-agent-procmgr"),
	Action:    script(units.Sysvinit, "datadog-agent-action"),
	DDOT:      script(units.Sysvinit, "datadog-agent-ddot"),
}

// All returns every Linux unit.
func All() []units.Unit {
	return units.Fields(Systemd, Procmgr, Legacy, Upstart, Sysvinit)
}

func systemd(name, variant string) units.Unit {
	return units.New(generated, units.Systemd, name, variant)
}

func script(manager units.Manager, name string) units.Unit {
	return units.New(nil, manager, name, "")
}
