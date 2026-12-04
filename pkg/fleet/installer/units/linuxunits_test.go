// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package units_test

import (
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/fleet/installer/units"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/units/linuxunits"
)

// linuxRenderings are the package types and host capabilities a Linux unit is rendered for.
var linuxRenderings = []struct {
	pkg         units.PackageType
	ambientCaps bool
}{
	{units.PackageTypeOCI, true},
	{units.PackageTypeOCI, false},
	{units.PackageTypeDEB, true},
	{units.PackageTypeDEB, false},
	{units.PackageTypeRPM, true},
	{units.PackageTypeRPM, false},
}

func linuxContent(t *testing.T, u units.Unit, pkg units.PackageType, ambientCaps, exp bool) string {
	t.Helper()
	units.SetAmbientCapabilities(t, ambientCaps)
	content, err := u.Content(pkg, exp)
	require.NoError(t, err)
	require.NotEmpty(t, content)
	return string(content)
}

// TestEveryLinuxUnitHasContent checks the units package finds every file the generator renders.
func TestEveryLinuxUnitHasContent(t *testing.T) {
	for _, u := range units.Fields(linuxunits.Systemd, linuxunits.Procmgr) {
		for _, r := range linuxRenderings {
			for _, exp := range []bool{false, true} {
				linuxContent(t, u, r.pkg, r.ambientCaps, exp)
			}
		}
	}
}

func TestNocapRenderingDropsAmbientCapabilities(t *testing.T) {
	for _, pkg := range []units.PackageType{units.PackageTypeOCI, units.PackageTypeDEB} {
		assert.Contains(t, linuxContent(t, linuxunits.Systemd.Agent, pkg, true, false), "AmbientCapabilities=")
		assert.NotContains(t, linuxContent(t, linuxunits.Systemd.Agent, pkg, false, false), "AmbientCapabilities=")
	}
}

func TestProcmgrAgentUnitWantsProcmgrInsteadOfDDOT(t *testing.T) {
	s := linuxunits.Systemd
	assert.Contains(t, linuxContent(t, s.AgentProcmgr, units.PackageTypeOCI, true, false), s.Procmgr.ServiceName(false))
	assert.NotContains(t, linuxContent(t, s.AgentProcmgr, units.PackageTypeOCI, true, false), s.DDOT.ServiceName(false))
	assert.Contains(t, linuxContent(t, s.Agent, units.PackageTypeOCI, true, false), s.DDOT.ServiceName(false))
}

func TestStandaloneDDOTRunsFromItsOwnPackage(t *testing.T) {
	oci := linuxContent(t, linuxunits.Systemd.DDOTStandalone, units.PackageTypeOCI, true, false)
	assert.Contains(t, oci, "ExecStart=/opt/datadog-packages/datadog-agent-ddot/stable/embedded/bin/otel-agent")
	assert.NotContains(t, oci, "/ext/ddot")
	deb := linuxContent(t, linuxunits.Systemd.DDOTStandalone, units.PackageTypeDEB, true, true)
	assert.Contains(t, deb, "ExecStart=/opt/datadog-agent/embedded/bin/otel-agent")
}

func TestPrivilegedRshellUnitsUseProtectedPolicyAndConfiguredSocket(t *testing.T) {
	s := linuxunits.Systemd
	for _, exp := range []bool{false, true} {
		assert.Contains(t, linuxContent(t, s.RshellService, units.PackageTypeOCI, true, exp), "--policy=/etc/datadog-agent-rshell/policy.json")
	}
	stableSocket := linuxContent(t, s.RshellSocket, units.PackageTypeOCI, true, false)
	experimentSocket := linuxContent(t, s.RshellSocket, units.PackageTypeOCI, true, true)
	assert.Contains(t, stableSocket, "WantedBy=sockets.target datadog-agent-action.service")
	assert.Contains(t, experimentSocket, "WantedBy=sockets.target datadog-agent-action-exp.service")
	assert.Equal(t, 1, strings.Count(stableSocket, "ListenStream=/run/datadog/rshell-privileged.sock"))
	assert.Equal(t, 1, strings.Count(experimentSocket, "ListenStream=/run/datadog/rshell-privileged.sock"))
	assert.NotContains(t, experimentSocket, "rshell-privileged-exp.sock")
}

func TestPARInitialStartupIsCoreOwned(t *testing.T) {
	p := linuxunits.Procmgr
	for _, tc := range []struct {
		process units.Unit
		restart string
	}{
		{p.ParControl, "on-failure"},
		{p.ActionExecutor, "never"},
	} {
		process := linuxContent(t, tc.process, units.PackageTypeOCI, true, false)
		assert.Contains(t, process, "\nauto_start: false\n")
		assert.Contains(t, process, "\nrestart: "+tc.restart+"\n")
	}
	control := linuxContent(t, p.ParControl, units.PackageTypeOCI, true, false)
	assert.Contains(t, control, "\nrestart_sec: 2\n")
	assert.Contains(t, control, "\nruntime_success_sec: 60\n")
	assert.Contains(t, control, "\nrestart_max_delay_sec: 300\n")
	assert.Contains(t, control, "DD_FLEET_POLICIES_DIR: ${DD_CONF_DIR}/managed/datadog-agent/stable")
}

// TestProcessesEnvVarsDefinedInProcmgrService tests that every environment variable referenced by
// a processes.d entry is defined by every datadog-agent-procmgr.service starting it.
func TestProcessesEnvVarsDefinedInProcmgrService(t *testing.T) {
	for _, process := range units.Fields(linuxunits.Procmgr) {
		processContent := linuxContent(t, process, units.PackageTypeOCI, true, false)
		selfDefined := map[string]bool{}
		for _, match := range regexp.MustCompile(`(?m)^  (\w+):`).FindAllStringSubmatch(processContent, -1) {
			selfDefined[match[1]] = true
		}
		for _, r := range linuxRenderings {
			for _, exp := range []bool{false, true} {
				service := linuxContent(t, linuxunits.Systemd.Procmgr, r.pkg, r.ambientCaps, exp)
				for _, match := range regexp.MustCompile(`\$\{(\w+)}`).FindAllStringSubmatch(processContent, -1) {
					if !selfDefined[match[1]] {
						assert.Contains(t, service, `Environment="`+match[1]+"=", "%s uses %s", process.ServiceName(false), match[1])
					}
				}
			}
		}
	}
}

// TestInstallerUnitsCarryProcessManagerValue pins the value the installer daemon passes to the
// upgrades it runs, so a process manager opt-out survives Fleet Automation remote upgrades.
func TestInstallerUnitsCarryProcessManagerValue(t *testing.T) {
	for _, r := range linuxRenderings {
		for _, exp := range []bool{false, true} {
			systemd := linuxContent(t, linuxunits.Systemd.Installer, r.pkg, r.ambientCaps, exp)
			assert.Equal(t, 1, strings.Count(systemd, `Environment="DD_PROCESS_MANAGER_ENABLED=false"`))
			procmgr := linuxContent(t, linuxunits.Systemd.InstallerProcmgr, r.pkg, r.ambientCaps, exp)
			assert.Equal(t, 1, strings.Count(procmgr, `Environment="DD_PROCESS_MANAGER_ENABLED=true"`))
			assert.Equal(t, strings.Replace(systemd, "DD_PROCESS_MANAGER_ENABLED=false", "DD_PROCESS_MANAGER_ENABLED=true", 1), procmgr)
		}
	}
}

func TestProcmgrUnitsStopOnlyTheDaemon(t *testing.T) {
	for _, r := range linuxRenderings {
		for _, exp := range []bool{false, true} {
			assert.Contains(t, linuxContent(t, linuxunits.Systemd.Procmgr, r.pkg, r.ambientCaps, exp), "\nKillMode=mixed\n")
		}
	}
}
