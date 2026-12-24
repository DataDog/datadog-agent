// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build windows

package processmanager

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/DataDog/datadog-agent/pkg/fleet/installer/paths"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/util/winutil"
)

const (
	ddProcmgrServiceName = "dd-procmgr-service"
	// ddProcmgrReloadOrRestartTimeout bounds `dd-procmgr reload`, `dd-procmgr stop`, and SCM restart after processes.d changes.
	ddProcmgrReloadOrRestartTimeout = 120 * time.Second
	// ddProcmgrReloadRefusedExitCode is the exit code of `dd-procmgr reload` when the daemon refused
	// the reload. It must match RELOAD_REFUSED_EXIT_CODE in pkg/procmgr/rust/src/bins/dd-procmgr.rs.
	ddProcmgrReloadRefusedExitCode = 3
	// ddotProcmgrProcessName is the name dd-procmgr gives DDOT: the stem of its config file.
	ddotProcmgrProcessName = "datadog-agent-ddot"
)

// isReloadRefused reports whether a failed `dd-procmgr reload` was refused by the daemon, as
// opposed to failing to run or to reach it.
func isReloadRefused(err error) bool {
	var exitErr *exec.ExitError
	return errors.As(err, &exitErr) && exitErr.ExitCode() == ddProcmgrReloadRefusedExitCode
}

// isStopAlreadySatisfied reports whether `dd-procmgr stop` output indicates DDOT is already
// stopped, absent, or has invalid config (Status::failed_precondition / Status::not_found in
// pkg/procmgr/rust/src/manager.rs). Those outcomes are deterministic and mean DDOT is not running,
// so retrying would only emit duplicate warnings.
func isStopAlreadySatisfied(out []byte) bool {
	msg := strings.ToLower(string(out))
	prefix := fmt.Sprintf("process '%s' ", strings.ToLower(ddotProcmgrProcessName))
	return strings.Contains(msg, prefix+"is not running") ||
		strings.Contains(msg, prefix+"has invalid config, cannot stop") ||
		strings.Contains(msg, prefix+"not found")
}

// runDDProcmgrCLI runs dd-procmgr.exe with a fresh timeout per invocation so a slow reload cannot
// starve a follow-up stop.
func runDDProcmgrCLI(cli string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), ddProcmgrReloadOrRestartTimeout)
	defer cancel()
	// argv0 is constrained to <DatadogProgramFilesDir>\bin\agent\dd-procmgr.exe (validatedDDProcmgrCLI).
	// no-dd-sa:go-security/command-injection
	out, err := exec.CommandContext(ctx, cli, args...).CombinedOutput()
	if err != nil && ctx.Err() != nil {
		return out, fmt.Errorf("%w: %w", ctx.Err(), err)
	}
	return out, err
}

func reloadOrRestartWith(cli string, runCLI func(cli string, args ...string) ([]byte, error), restartService func() error) error {
	out, err := runCLI(cli, "reload")
	if err == nil {
		return nil
	}
	if isReloadRefused(err) {
		log.Warnf("DDOT: dd-procmgr refused the reload and kept its current processes (output: %s); stopping %s only", strings.TrimSpace(string(out)), ddotProcmgrProcessName)
		stopOut, stopErr := runCLI(cli, "stop", ddotProcmgrProcessName)
		if stopErr != nil && isStopAlreadySatisfied(stopOut) {
			log.Infof("DDOT: %s is already stopped or absent in dd-procmgr (output: %s)", ddotProcmgrProcessName, strings.TrimSpace(string(stopOut)))
			return nil
		}
		if stopErr != nil && !errors.Is(stopErr, context.DeadlineExceeded) {
			log.Warnf("DDOT: targeted stop of %s failed (%v); retrying once; output: %s", ddotProcmgrProcessName, stopErr, strings.TrimSpace(string(stopOut)))
			stopOut, stopErr = runCLI(cli, "stop", ddotProcmgrProcessName)
			if stopErr != nil && isStopAlreadySatisfied(stopOut) {
				log.Infof("DDOT: %s is already stopped or absent in dd-procmgr after retry (output: %s)", ddotProcmgrProcessName, strings.TrimSpace(string(stopOut)))
				return nil
			}
		}
		if stopErr != nil {
			log.Warnf("DDOT: dd-procmgr stop %s failed (%v); output: %s", ddotProcmgrProcessName, stopErr, strings.TrimSpace(string(stopOut)))
			return fmt.Errorf("dd-procmgr stop %s failed after refused reload: %w (output: %s)", ddotProcmgrProcessName, stopErr, strings.TrimSpace(string(stopOut)))
		}
		log.Infof("DDOT: stopped %s through dd-procmgr", ddotProcmgrProcessName)
		return nil
	}
	log.Warnf("DDOT: dd-procmgr reload failed (%v); output: %s; falling back to %s restart", err, strings.TrimSpace(string(out)), ddProcmgrServiceName)
	if err2 := restartService(); err2 != nil {
		log.Warnf("DDOT: failed to restart %s after removing DDOT process manager config: %v", ddProcmgrServiceName, err2)
	}
	return nil
}

// validatedDDProcmgrCLI returns the absolute path to dd-procmgr.exe under DatadogProgramFilesDir
// only when it resolves structurally to <installRoot>\bin\agent\dd-procmgr.exe.
func validatedDDProcmgrCLI() (string, error) {
	raw := paths.DatadogProgramFilesDir
	if raw == "" {
		return "", errors.New("DatadogProgramFilesDir is empty")
	}
	root := filepath.Clean(raw)
	if root == "." {
		return "", errors.New("DatadogProgramFilesDir is invalid")
	}
	cli := filepath.Join(root, "bin", "agent", "dd-procmgr.exe")
	cli = filepath.Clean(cli)
	wantRel := filepath.Join("bin", "agent", "dd-procmgr.exe")
	rel, err := filepath.Rel(root, cli)
	if err != nil {
		return "", fmt.Errorf("dd-procmgr path layout: %w", err)
	}
	if !strings.EqualFold(filepath.ToSlash(rel), filepath.ToSlash(wantRel)) {
		return "", errors.New("unexpected dd-procmgr path layout")
	}
	return cli, nil
}

// ReloadOrRestartProcmgr tells dd-procmgrd to re-read processes.d from disk (e.g. after DDOT
// processes.d removal). Prefer `dd-procmgr reload` over an SCM service restart; fall back to
// restarting dd-procmgr-service when the CLI is absent or reload fails. No-op when the service
// is already stopped (e.g. MSI prerm runs after StopDDServices).
//
// A refused reload means the daemon kept its current processes. This function does not restart the
// service then, because startup loads leniently and could drop other managed processes; only DDOT
// is stopped. It returns an error when that targeted stop fails, so the caller can abort before
// deleting extension files while DDOT may still be running. (Callers such as RemoveExtensions may
// still restart services afterward.)
func ReloadOrRestartProcmgr() error {
	if paths.DatadogProgramFilesDir == "" {
		log.Warnf("DDOT: DatadogProgramFilesDir is empty; cannot reload or restart %s", ddProcmgrServiceName)
		return nil
	}
	running, err := winutil.IsServiceRunning(ddProcmgrServiceName)
	if err != nil {
		log.Warnf("DDOT: could not query %s state before reload: %v", ddProcmgrServiceName, err)
		return nil
	}
	if !running {
		log.Debugf("DDOT: skip reload/restart; %s is not running", ddProcmgrServiceName)
		return nil
	}
	cli, pathErr := validatedDDProcmgrCLI()
	if pathErr != nil {
		log.Warnf("DDOT: invalid dd-procmgr path (%v); falling back to %s restart", pathErr, ddProcmgrServiceName)
		if err := winutil.RestartServiceWithTimeout(ddProcmgrServiceName, ddProcmgrReloadOrRestartTimeout); err != nil {
			log.Warnf("DDOT: failed to restart %s after removing DDOT process manager config (invalid install path): %v", ddProcmgrServiceName, err)
		}
		return nil
	}
	if _, err := os.Stat(cli); err != nil {
		if err := winutil.RestartServiceWithTimeout(ddProcmgrServiceName, ddProcmgrReloadOrRestartTimeout); err != nil {
			log.Warnf("DDOT: failed to restart %s after removing DDOT process manager config (no dd-procmgr CLI): %v", ddProcmgrServiceName, err)
		}
		return nil
	}
	return reloadOrRestartWith(cli, runDDProcmgrCLI, func() error {
		return winutil.RestartServiceWithTimeout(ddProcmgrServiceName, ddProcmgrReloadOrRestartTimeout)
	})
}

// removeEmptyProcessesDir drops installPF\processes.d after fleet prerm removed the last YAML.
// MSI uninstall cleanup removes the empty directory before deleting the install root.
func removeEmptyProcessesDir(installPF string) {
	if installPF == "" {
		return
	}
	processesDir := filepath.Join(installPF, "processes.d")
	entries, err := os.ReadDir(processesDir)
	if err != nil {
		return
	}
	if len(entries) > 0 {
		return
	}
	if err := os.Remove(processesDir); err != nil && !os.IsNotExist(err) {
		log.Debugf("processes.d: remove empty dir %q: %v", processesDir, err)
	}
}
