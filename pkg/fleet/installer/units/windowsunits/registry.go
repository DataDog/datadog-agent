// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package windowsunits is the registry of the Windows service units.
package windowsunits

import (
	"embed"

	"github.com/DataDog/datadog-agent/pkg/fleet/installer/units"
)

//go:embed gen
var generated embed.FS

// Procmgr holds the processes.d entries.
var Procmgr = struct {
	DataPlane, Action, ActionExecutor, ParControl, Process, Sysprobe, Trace, Security, DDOT units.Unit
}{
	DataPlane:      procmgr("datadog-agent-data-plane.yaml"),
	Action:         procmgr("datadog-agent-action.yaml"),
	ActionExecutor: procmgr("datadog-agent-action-executor.yaml"),
	ParControl:     procmgr("datadog-agent-par-control.yaml"),
	Process:        procmgr("datadog-agent-process.yaml"),
	Sysprobe:       procmgr("datadog-agent-sysprobe.yaml"),
	Trace:          procmgr("datadog-agent-trace.yaml"),
	Security:       procmgr("datadog-agent-security.yaml"),
	DDOT:           procmgr("datadog-agent-ddot.yaml"),
}

// SCM holds the Windows services, created by the MSI or the package hooks.
var SCM = struct {
	OTel, Procmgr, Trace, Process, Security, Sysprobe, Action, Installer, CoreAgent units.Unit
}{
	OTel:      scm("datadog-otel-agent"),
	Procmgr:   scm("dd-procmgr-service"),
	Trace:     scm("datadog-trace-agent"),
	Process:   scm("datadog-process-agent"),
	Security:  scm("datadog-security-agent"),
	Sysprobe:  scm("datadog-system-probe"),
	Action:    scm("datadog-agent-action"),
	Installer: scm("Datadog Installer"),
	CoreAgent: scm("datadogagent"),
}

// All returns every Windows unit.
func All() []units.Unit {
	return units.Fields(Procmgr, SCM)
}

func procmgr(name string) units.Unit {
	return units.New(generated, units.Procmgr, name, "")
}

func scm(name string) units.Unit {
	return units.New(nil, units.SCM, name, "")
}
