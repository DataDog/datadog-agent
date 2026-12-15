// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build aix

package packages

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// SRC, the AIX System Resource Controller, is the AIX analogue of launchd. Every
// operation is idempotent: it may run on a host already in the desired state.
const (
	// The stable subsystems, in the order they are handed over.
	srcAgentSubsystem     = "datadog-agent"
	srcTraceSubsystem     = "datadog-trace-agent"
	srcDataPlaneSubsystem = "datadog-agent-data-plane"
	srcInstallerSubsystem = "datadog-installer"

	// srcSupervisorSubsystem is the unit supervisor's own subsystem.
	srcSupervisorSubsystem = "datadog-supervisor"

	// srcExperimentSuffix names the experiment variant of a subsystem, which reads
	// /etc/datadog-agent-exp and is registered only while an experiment runs.
	srcExperimentSuffix = "-exp"

	// srcExperimentGroup is the group of the experiment subsystems; nothing starts
	// it at boot.
	srcExperimentGroup = "datadog-agent-exp"

	// SRC control commands: absolute paths, they live in /usr/bin on AIX.
	srcStopBin   = "/usr/bin/stopsrc"
	srcStartBin  = "/usr/bin/startsrc"
	srcStatusBin = "/usr/bin/lssrc"
	srcMkssysBin = "/usr/bin/mkssys"
	srcRmssysBin = "/usr/bin/rmssys"

	srcStopNormalSignal = "15"
	srcStopForceSignal  = "9"
)

// agentSrcSubsystems are the subsystems a configuration experiment swaps between
// their stable and experiment variants.
var agentSrcSubsystems = []string{srcAgentSubsystem, srcTraceSubsystem, srcDataPlaneSubsystem}

// experimentSubsystem returns the experiment variant of a subsystem.
func experimentSubsystem(subsystem string) string {
	return subsystem + srcExperimentSuffix
}

// srcStop stops a subsystem and waits for lssrc to consider it down: stopsrc is
// asynchronous, and startsrc refuses a subsystem srcmstr still considers active.
func srcStop(ctx context.Context, subsystem string) error {
	return srcStopWithin(ctx, subsystem, unitsStopTimeout)
}

func srcStopWithin(ctx context.Context, subsystem string, timeout time.Duration) error {
	cmd := exec.CommandContext(ctx, srcStopBin, "-s", subsystem)
	out, err := cmd.CombinedOutput()
	if err != nil {
		// 0513-005 and 0513-085: not on file; 0513-004: already inoperative.
		// A subsystem that is already down is stopped.
		if strings.Contains(string(out), "0513-005") || strings.Contains(string(out), "0513-085") || strings.Contains(string(out), "0513-004") {
			return nil
		}
		return fmt.Errorf("stopsrc -s %s failed: %w: %s", subsystem, err, strings.TrimSpace(string(out)))
	}
	return waitSubsystemNotActive(ctx, subsystem, timeout)
}

// srcStart starts a subsystem. startsrc exits 0 even when it refuses with
// "already active" (0513-029), so that refusal is treated as success.
func srcStart(ctx context.Context, subsystem string) error {
	cmd := exec.CommandContext(ctx, srcStartBin, "-s", subsystem)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("startsrc -s %s failed: %w: %s", subsystem, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// srcStatus returns the state lssrc reports for a subsystem: "active",
// "inoperative", or "" when it is not registered.
func srcStatus(subsystem string) (string, error) {
	cmd := exec.Command(srcStatusBin, "-s", subsystem)
	out, err := cmd.Output()
	if err != nil {
		// 0513-085: the subsystem is not registered.
		if strings.Contains(string(out), "0513-085") {
			return "", nil
		}
		return "", fmt.Errorf("lssrc -s %s failed: %w: %s", subsystem, err, string(out))
	}
	return parseSRCStatus(string(out), subsystem)
}

func parseSRCStatus(out, subsystem string) (string, error) {
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 || fields[0] != subsystem {
			continue
		}
		return fields[len(fields)-1], nil
	}
	return "", fmt.Errorf("could not parse lssrc output for %s: %q", subsystem, out)
}

// srcSubsystemActive reports whether a subsystem is active: lssrc must report
// active and its PID must be alive, srcmstr can lag behind a dead process.
func srcSubsystemActive(subsystem string) (bool, error) {
	state, err := srcStatus(subsystem)
	if err != nil {
		return false, err
	}
	if state != "active" {
		return false, nil
	}
	pid, err := srcSubsystemPID(subsystem)
	if err != nil {
		return false, err
	}
	if pid <= 0 {
		return false, nil
	}
	return syscall.Kill(pid, 0) == nil, nil
}

// srcSubsystemRegistered reports whether the subsystem has a registration, even
// when it is not running.
func srcSubsystemRegistered(subsystem string) (bool, error) {
	state, err := srcStatus(subsystem)
	if err != nil {
		return false, err
	}
	return state != "", nil
}

func srcSubsystemPID(subsystem string) (int, error) {
	cmd := exec.Command(srcStatusBin, "-s", subsystem)
	out, err := cmd.Output()
	if err != nil {
		return 0, fmt.Errorf("lssrc -s %s failed: %w", subsystem, err)
	}
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 4 || fields[0] != subsystem {
			continue
		}
		if pid, err := strconv.Atoi(fields[len(fields)-2]); err == nil {
			return pid, nil
		}
	}
	return 0, nil
}

// waitSubsystemActive waits for a subsystem to become active.
func waitSubsystemActive(ctx context.Context, subsystem string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		active, err := srcSubsystemActive(subsystem)
		if err != nil {
			return err
		}
		if active {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("subsystem %s did not become active within %s", subsystem, timeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

func waitSubsystemNotActive(ctx context.Context, subsystem string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		active, err := srcSubsystemActive(subsystem)
		if err != nil {
			return err
		}
		if !active {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("subsystem %s did not stop within %s", subsystem, timeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// srcExperimentConfig describes how to register an experiment subsystem: the same
// mkssys attributes as the stable one, in the experiment group. The Agent
// subsystems carry no -R so a crash ends the experiment; the daemon does.
type srcExperimentConfig struct {
	subsystem string
	path      string
	args      string
	user      string
	stderr    string
	restart   bool
}

var agentExperimentConfigs = []srcExperimentConfig{
	{experimentSubsystem(srcAgentSubsystem), "/opt/datadog-agent/bin/agent/agent-exp", "run -c /etc/datadog-agent-exp/datadog.yaml", "dd-agent", "/var/log/datadog/agent-exp-stderr.log", false},
	{experimentSubsystem(srcTraceSubsystem), "/opt/datadog-agent/embedded/bin/trace-agent-exp", "run --config /etc/datadog-agent-exp/datadog.yaml", "dd-agent", "/var/log/datadog/trace-agent-exp-stderr.log", false},
	{experimentSubsystem(srcDataPlaneSubsystem), "/opt/datadog-agent/embedded/bin/agent-data-plane-exp", "--config /etc/datadog-agent-exp/datadog.yaml run --pidfile /opt/datadog-agent/run/agent-data-plane.pid", "dd-agent", "/var/log/datadog/agent-data-plane-exp-stderr.log", false},
	{experimentSubsystem(srcInstallerSubsystem), "/opt/datadog-agent/bin/installer/installer-daemon-exp", "run -c /etc/datadog-agent-exp -p /opt/datadog-packages/run/installer.pid", "0", "/var/log/datadog/installer-exp-stderr.log", true},
}

// registerExperimentSubsystems registers the experiment subsystems, removing any
// leftover registration first.
func registerExperimentSubsystems() error {
	for _, cfg := range agentExperimentConfigs {
		whileSrcRmssys(cfg.subsystem)
		if err := precreateSRCStderr(cfg); err != nil {
			return err
		}
		args := []string{"-s", cfg.subsystem, "-G", srcExperimentGroup,
			"-p", cfg.path, "-a", cfg.args, "-u", cfg.user, "-e", cfg.stderr,
			"-S", "-n", srcStopNormalSignal, "-f", srcStopForceSignal}
		if cfg.restart {
			args = append(args, "-R")
		}
		out, err := exec.Command(srcMkssysBin, args...).CombinedOutput()
		if err != nil {
			return fmt.Errorf("mkssys -s %s failed: %w: %s", cfg.subsystem, err, strings.TrimSpace(string(out)))
		}
	}
	return nil
}

// unregisterExperimentAgentSubsystems removes the experiment Agent registrations.
// The installer daemon's is left to the supervisor, which removes it last.
func unregisterExperimentAgentSubsystems() {
	for _, subsystem := range agentSrcSubsystems {
		whileSrcRmssys(experimentSubsystem(subsystem))
	}
}

// unregisterExperimentSubsystems removes every experiment registration, whether
// the subsystems ran or not. A leftover is never started at boot.
func unregisterExperimentSubsystems() {
	for _, cfg := range agentExperimentConfigs {
		whileSrcRmssys(cfg.subsystem)
	}
}

// whileSrcRmssys removes a subsystem registration, retrying while one exists.
func whileSrcRmssys(subsystem string) {
	for {
		cmd := exec.Command(srcRmssysBin, "-s", subsystem)
		if err := cmd.Run(); err != nil {
			return
		}
	}
}

// precreateSRCStderr creates a subsystem's stderr file, owned by the account the
// subsystem runs as: srcmstr would create it root-owned with its own umask.
func precreateSRCStderr(cfg srcExperimentConfig) error {
	if err := os.WriteFile(cfg.stderr, nil, 0o640); err != nil {
		return err
	}
	if cfg.user == "0" {
		return nil
	}
	uid, err := srcUserID(cfg.user)
	if err != nil {
		return err
	}
	gid, err := srcGroupID(cfg.user)
	if err != nil {
		return err
	}
	return os.Chown(cfg.stderr, uid, gid)
}
