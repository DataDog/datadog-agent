// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build aix

package packages

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/DataDog/datadog-agent/pkg/fleet/installer/env"
	iexec "github.com/DataDog/datadog-agent/pkg/fleet/installer/exec"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/paths"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/symlink"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/telemetry"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

const (
	srcAgentSubsystem     = "datadog-agent"
	srcTraceSubsystem     = "datadog-trace-agent"
	srcDataPlaneSubsystem = "datadog-agent-data-plane"

	// SRC control commands: always absolute paths, they live in /usr/bin.
	srcStopBin   = "/usr/bin/stopsrc"
	srcStartBin  = "/usr/bin/startsrc"
	srcStatusBin = "/usr/bin/lssrc"

	// activeConfigLink points at the config dir the agent subsystems read:
	// the stable config or, while a config experiment runs, the experiment one.
	activeConfigLink = "/etc/datadog-agent-active"

	watchdogStartTimeout = 2 * time.Minute
	// trace agent and data plane can be disabled by config, so they must not
	// fail the restart.
	secondaryStartTimeout        = 30 * time.Second
	defaultConfigWatchdogTimeout = 60 * time.Minute
	configWatchdogTimeoutEnv     = "DD_INSTALLER_CONFIG_EXPERIMENT_TIMEOUT"

	// Must not live inside either config dir: both are swapped on promote.
	runDataDir            = "/var/run/datadog"
	configWatchdogPidFile = runDataDir + "/installer-config-watchdog.pid"
)

// agentSrcSubsystems are restarted together when the active config changes.
var agentSrcSubsystems = []string{srcAgentSubsystem, srcTraceSubsystem, srcDataPlaneSubsystem}

var (
	// The agent is installed by the installp BFF, not the OCI installer, so
	// only the config experiment lifecycle is hooked.
	datadogAgentPackage = hooks{
		postInstall:                 postInstallDatadogAgent,
		postStartConfigExperiment:   postStartConfigExperimentDatadogAgent,
		preStopConfigExperiment:     preStopConfigExperimentDatadogAgent,
		postPromoteConfigExperiment: postPromoteConfigExperimentDatadogAgent,
	}
)

// getenv returns the installer environment.
func getenv() *env.Env {
	return env.FromEnv()
}

// newInstallerExec returns an installer executor running the current binary.
func newInstallerExec(env *env.Env) (*iexec.InstallerExec, error) {
	installerBin, err := iexec.GetExecutable()
	if err != nil {
		return nil, fmt.Errorf("could not get installer executable path: %w", err)
	}
	installerBin, err = filepath.EvalSymlinks(installerBin)
	if err != nil {
		return nil, fmt.Errorf("could not resolve installer executable path: %w", err)
	}
	return iexec.NewInstallerExec(env, installerBin), nil
}

// postInstallDatadogAgent makes sure the active config link exists.
func postInstallDatadogAgent(ctx HookContext) error {
	return ensureActiveConfigLink()
}

// ensureActiveConfigLink points the active config link at the stable config if
// it does not exist. It never overrides an existing link.
func ensureActiveConfigLink() error {
	if info, err := os.Lstat(activeConfigLink); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return nil
		}
		return fmt.Errorf("%s exists and is not a symlink", activeConfigLink)
	}
	if err := symlink.Set(activeConfigLink, paths.AgentConfigDir); err != nil {
		return fmt.Errorf("could not set active config link: %w", err)
	}
	return nil
}

// setActiveConfigDir flips the active config link to the given directory.
func setActiveConfigDir(dir string) error {
	if err := symlink.Set(activeConfigLink, dir); err != nil {
		return fmt.Errorf("could not set active config link to %s: %w", dir, err)
	}
	return nil
}

func srcCommand(ctx context.Context, name string, args ...string) *telemetry.TracedCmd {
	return telemetry.CommandContext(ctx, name, args...)
}

// srcStop stops a subsystem and waits for srcmstr to consider it down.
// stopsrc is asynchronous: it returns before the process exits.
func srcStop(ctx context.Context, subsystem string) error {
	cmd := srcCommand(ctx, srcStopBin, "-s", subsystem)
	out, err := cmd.CombinedOutput()
	if err != nil {
		// 0513-005: subsystem not on file, already stopped.
		if strings.Contains(string(out), "0513-005") || strings.Contains(string(out), "0513-004") {
			return nil
		}
		return fmt.Errorf("stopsrc -s %s failed: %w: %s", subsystem, err, strings.TrimSpace(string(out)))
	}
	return waitSubsystemNotActive(ctx, subsystem, watchdogStartTimeout)
}

// waitSubsystemNotActive waits until lssrc no longer reports the subsystem
// active: startsrc keeps refusing with "already active" until srcmstr has
// reaped the previous instance.
func waitSubsystemNotActive(ctx context.Context, subsystem string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		state, err := srcStatus(subsystem)
		if err != nil {
			return err
		}
		if state != "active" {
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

// srcStart starts a subsystem. startsrc exits 0 even when it refuses with
// "already active", so the refusal is detected in the output and retried.
func srcStart(ctx context.Context, subsystem string) error {
	deadline := time.Now().Add(watchdogStartTimeout)
	for {
		cmd := srcCommand(ctx, srcStartBin, "-s", subsystem)
		out, err := cmd.CombinedOutput()
		if err != nil {
			return fmt.Errorf("startsrc -s %s failed: %w: %s", subsystem, err, strings.TrimSpace(string(out)))
		}
		if !strings.Contains(string(out), "0513-029") {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("subsystem %s still active, could not start a new instance", subsystem)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// srcStatus returns the state reported by lssrc for a subsystem, e.g.
// "active", "stopped" or "inoperative".
func srcStatus(subsystem string) (string, error) {
	cmd := exec.Command(srcStatusBin, "-s", subsystem)
	out, err := cmd.Output()
	if err != nil {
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

// srcSubsystemPID returns the PID lssrc reports for a subsystem, 0 when it has
// none.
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
		pid, err := strconv.Atoi(fields[len(fields)-2])
		if err != nil {
			continue
		}
		return pid, nil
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

// restartAgentServices restarts the agent SRC subsystems and waits for the
// core agent to become active. Trace agent and data plane only warn: they can
// be disabled by configuration.
func restartAgentServices(ctx context.Context) error {
	for _, subsystem := range agentSrcSubsystems {
		if err := srcStop(ctx, subsystem); err != nil {
			// Stopping is best effort: a subsystem that is already down or
			// missing must not prevent the restart of the others.
			log.Warnf("failed to stop %s: %v", subsystem, err)
		}
	}
	for _, subsystem := range agentSrcSubsystems {
		if err := srcStart(ctx, subsystem); err != nil {
			return fmt.Errorf("failed to start %s: %w", subsystem, err)
		}
	}
	if err := waitSubsystemActive(ctx, srcAgentSubsystem, watchdogStartTimeout); err != nil {
		return fmt.Errorf("failed waiting for %s: %w", srcAgentSubsystem, err)
	}
	for _, subsystem := range agentSrcSubsystems[1:] {
		if err := waitSubsystemActive(ctx, subsystem, secondaryStartTimeout); err != nil {
			log.Warnf("subsystem %s did not become active: %v", subsystem, err)
		}
	}
	return nil
}

// getWatchdogTimeout returns how long the config experiment watchdog runs
// before rolling the experiment back.
func getWatchdogTimeout() time.Duration {
	if v := os.Getenv(configWatchdogTimeoutEnv); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			return d
		}
		log.Warnf("invalid %s value %q, using default %s", configWatchdogTimeoutEnv, v, defaultConfigWatchdogTimeout)
	}
	return defaultConfigWatchdogTimeout
}

// stopWatchdog terminates the running config experiment watchdog, if any, by
// signaling the PID it recorded, and waits for it to be gone. Waiting matters:
// the caller restarts the agent services right after, and a lingering
// watchdog would observe them as down and roll the experiment back
// concurrently.
func stopWatchdog() error {
	data, err := os.ReadFile(configWatchdogPidFile)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	_ = os.Remove(configWatchdogPidFile)
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		return fmt.Errorf("invalid watchdog PID %q", strings.TrimSpace(string(data)))
	}
	if err := killInstallerProcess(pid); err != nil {
		return err
	}
	deadline := time.Now().Add(10 * time.Second)
	for syscall.Kill(pid, 0) == nil {
		if time.Now().After(deadline) {
			return fmt.Errorf("watchdog process %d did not exit", pid)
		}
		time.Sleep(200 * time.Millisecond)
	}
	return nil
}

// killInstallerProcess sends SIGKILL to pid when it runs an installer binary.
// The watchdog is killed outright rather than terminated gracefully: the
// installer's SIGTERM handling delays cancellation for 10 seconds, which would
// let the watchdog race with the restart the caller is about to run.
func killInstallerProcess(pid int) error {
	cmd := exec.Command("/usr/bin/ps", "-p", strconv.Itoa(pid), "-o", "comm=")
	out, err := cmd.Output()
	if err != nil {
		// Process is gone: nothing to stop.
		return nil
	}
	comm := strings.TrimSpace(string(out))
	if comm != "installer" {
		return fmt.Errorf("refusing to stop PID %d: unexpected process %q", pid, comm)
	}
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return fmt.Errorf("could not stop watchdog process %d: %w", pid, err)
	}
	return nil
}

// startWatchdog monitors the agent subsystem until the deadline. It returns
// an error when the agent stopped running or the experiment timed out; the
// caller rolls the config experiment back.
// publishWatchdogPID records the PID of the running watchdog process. Called
// at the very start of the background process, before the services restart
// that precedes the watchdog loop: the restart can take minutes, during which
// stopWatchdog must already be able to terminate this process.
func publishWatchdogPID() error {
	if err := os.MkdirAll(runDataDir, 0755); err != nil {
		return fmt.Errorf("could not create %s: %w", runDataDir, err)
	}
	if err := os.WriteFile(configWatchdogPidFile, []byte(strconv.Itoa(os.Getpid())), 0644); err != nil {
		return fmt.Errorf("could not write watchdog PID file: %w", err)
	}
	return nil
}

func startWatchdog(ctx context.Context, deadline time.Time) error {
	defer func() {
		// Only remove the file when it is still ours: a newer watchdog may
		// have replaced it while we ran.
		data, err := os.ReadFile(configWatchdogPidFile)
		if err == nil && string(data) == strconv.Itoa(os.Getpid()) {
			_ = os.Remove(configWatchdogPidFile)
		}
	}()

	for time.Now().Before(deadline) {
		if err := ctx.Err(); err != nil {
			return err
		}
		active, err := srcSubsystemActive(srcAgentSubsystem)
		if err != nil {
			return err
		}
		if !active {
			return errors.New("datadog-agent subsystem is not running")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
	return errors.New("config experiment watchdog timeout")
}

// restoreStableConfigFromExperiment rolls the config experiment back with the
// remove-config-experiment command.
func restoreStableConfigFromExperiment(ctx context.Context) error {
	installer, err := newInstallerExec(getenv())
	if err != nil {
		return fmt.Errorf("could not create installer exec: %w", err)
	}
	if err := installer.RemoveConfigExperiment(ctx, agentPackage); err != nil {
		return fmt.Errorf("could not restore stable config: %w", err)
	}
	return nil
}

// postStartConfigExperimentDatadogAgent flips the active config link to the
// experiment config and starts a detached process that restarts the agent
// services and watches them.
func postStartConfigExperimentDatadogAgent(ctx HookContext) error {
	_ = stopWatchdog() // ignore failures: no watchdog running is valid

	if err := setActiveConfigDir(paths.AgentConfigDirExp); err != nil {
		return err
	}

	if err := launchPackageCommandInBackground(ctx.Context, getenv(), "postStartConfigExperimentBackground"); err != nil {
		// Nothing will restart the agent on the experiment config or watch
		// it: point the link back at the stable config so a later agent
		// restart does not pick up the experiment config.
		_ = setActiveConfigDir(paths.AgentConfigDir)
		return err
	}
	return nil
}

// postStartConfigExperimentDatadogAgentBackground restarts the agent services
// on the experiment config, then stays running as a watchdog. Must be its own
// detached process, not run within the daemon.
//
// If the agent fails to start, the watchdog fails, or the timeout elapses
// without a promote, this process restores the stable config.
func postStartConfigExperimentDatadogAgentBackground(ctx context.Context) error {
	if err := publishWatchdogPID(); err != nil {
		// No watchdog is watching: restore the stable config.
		if restoreErr := restoreStableConfigFromExperiment(ctx); restoreErr != nil {
			log.Errorf("could not restore stable config after watchdog setup failure: %v", restoreErr)
		}
		return err
	}
	if err := restartAgentServices(ctx); err != nil {
		// Agent failed to start, restore stable config
		if restoreErr := restoreStableConfigFromExperiment(ctx); restoreErr != nil {
			log.Error(restoreErr)
			return fmt.Errorf("%w, %w", err, restoreErr)
		}
		return fmt.Errorf("failed to start agent services: %w", err)
	}

	if err := startWatchdog(ctx, time.Now().Add(getWatchdogTimeout())); err != nil {
		log.Errorf("Config watchdog failed: %s", err)
		// If watchdog fails, restore stable config
		if restoreErr := restoreStableConfigFromExperiment(ctx); restoreErr != nil {
			log.Error(restoreErr)
			return fmt.Errorf("%w, %w", err, restoreErr)
		}
		return err
	}

	return nil
}

// preStopConfigExperimentDatadogAgent stops the watchdog, flips the active
// config link back to the stable config and restarts the agent services.
func preStopConfigExperimentDatadogAgent(ctx HookContext) error {
	ctx.Context = context.WithoutCancel(ctx.Context)
	_ = stopWatchdog() // ignore failures: no watchdog running is valid

	if err := setActiveConfigDir(paths.AgentConfigDir); err != nil {
		return err
	}

	if err := restartAgentServices(ctx.Context); err != nil {
		return fmt.Errorf("failed to restart agent services on stable config: %w", err)
	}
	return nil
}

// postPromoteConfigExperimentDatadogAgent stops the watchdog and restarts the
// agent services on the promoted (now stable) config.
func postPromoteConfigExperimentDatadogAgent(ctx HookContext) error {
	ctx.Context = context.WithoutCancel(ctx.Context)
	_ = stopWatchdog() // ignore failures: no watchdog running is valid

	if err := setActiveConfigDir(paths.AgentConfigDir); err != nil {
		return err
	}

	if err := restartAgentServices(ctx.Context); err != nil {
		return fmt.Errorf("failed to restart agent services on stable config: %w", err)
	}
	return nil
}

// RestartDatadogAgent restarts the Datadog Agent SRC subsystems.
func RestartDatadogAgent(ctx context.Context) error {
	return restartAgentServices(ctx)
}

// launchPackageCommandInBackground launches a package command in the background
// using the installer.
func launchPackageCommandInBackground(ctx context.Context, env *env.Env, command string) error {
	installer, err := newInstallerExec(env)
	if err != nil {
		return fmt.Errorf("could not create installer exec: %w", err)
	}

	err = installer.StartPackageCommandDetached(ctx, agentPackage, command)
	if err != nil {
		return fmt.Errorf("could not start background process: %w", err)
	}

	return nil
}

// runDatadogAgentPackageCommand maps package command names to functions.
func runDatadogAgentPackageCommand(ctx context.Context, command string) (err error) {
	span, ctx := telemetry.StartSpanFromContext(ctx, command)
	defer func() { span.Finish(err) }()

	switch command {
	case "postStartConfigExperimentBackground":
		return postStartConfigExperimentDatadogAgentBackground(ctx)
	default:
		return fmt.Errorf("unknown command: %s", command)
	}
}
