// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux

package coat

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// linuxDaemonServiceUnits are the systemd units that may run dd-procmgrd, in
// selection preference order (stable → exp → legacy → legacy-exp).
var linuxDaemonServiceUnits = []struct {
	unit string
	kind daemonServiceCandidateKind
}{
	{"datadog-agent-procmgr.service", daemonCandidateStable},
	{"datadog-agent-procmgr-exp.service", daemonCandidateExp},
	{"datadog-agent-procmgrd.service", daemonCandidateLegacy},
	{"datadog-agent-procmgrd-exp.service", daemonCandidateLegacyExp},
}

// s6ServicesDir is the scan directory s6 uses in the all-in-one container.
const s6ServicesDir = "/var/run/s6/services"

// parSplitEnabledEnv makes the s6 privateactionrunner service run a nested dd-procmgrd for par-control
// and action-executor instead of the combined runner (Dockerfiles/agent/entrypoint.d/privateactionrunner).
const parSplitEnabledEnv = "DD_PRIVATE_ACTION_RUNNER_SPLIT_ENABLED"

func detectLegacySupervisor(ctx context.Context, service MigratableService) ManagementMode {
	if s6RunsService(service) && isS6ServiceUp(ctx, filepath.Join(s6ServicesDir, service.S6Service)) {
		return ManagementModeS6
	}
	for _, unit := range service.LegacySystemdUnits {
		if isSystemdUnitActive(ctx, unit) {
			return ManagementModeSystemd
		}
	}
	return ManagementModeNone
}

// s6RunsService reports whether the s6 service mapped to service, when up, runs that service.
func s6RunsService(service MigratableService) bool {
	if service.S6Service == "" {
		return false
	}
	return service.ID != privateActionRunnerServiceID || os.Getenv(parSplitEnabledEnv) != "true"
}

func isSystemdUnitActive(parent context.Context, unit string) bool {
	ctx, cancel := clientContext(parent)
	defer cancel()

	out, err := exec.CommandContext(ctx, "systemctl", "is-active", unit).CombinedOutput()
	if err != nil {
		return false
	}
	return strings.TrimSpace(string(out)) == "active"
}

// isS6ServiceUp reports whether s6 currently keeps the service in serviceDir up. The image declares
// /var/run/s6 as a volume, so the directory alone proves nothing: s6-svstat fails when no s6-supervise
// is running on it. The directory check only avoids an exec on hosts that do not use s6.
func isS6ServiceUp(parent context.Context, serviceDir string) bool {
	if _, err := os.Stat(serviceDir); err != nil {
		return false
	}
	ctx, cancel := clientContext(parent)
	defer cancel()

	out, err := exec.CommandContext(ctx, "s6-svstat", serviceDir).Output()
	return err == nil && s6SvstatReportsUp(string(out))
}

func detectDaemonServiceState(parent context.Context) string {
	results := make([]daemonServiceCandidateResult, 0, len(linuxDaemonServiceUnits))
	for _, candidate := range linuxDaemonServiceUnits {
		results = append(results, daemonServiceCandidateResult{
			kind:  candidate.kind,
			state: querySystemdUnitMappedState(parent, candidate.unit),
		})
	}
	return selectDaemonServiceState(results)
}

func querySystemdUnitMappedState(parent context.Context, unit string) string {
	ctx, cancel := clientContext(parent)
	defer cancel()

	out, err := exec.CommandContext(ctx, "systemctl", "show",
		"-p", "LoadState", "-p", "ActiveState", "--", unit,
	).CombinedOutput()
	if err != nil && len(out) == 0 {
		return ProcessStateUnknown
	}
	return mapSystemdShowOutput(string(out))
}
