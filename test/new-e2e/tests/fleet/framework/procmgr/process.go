// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package procmgr

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	e2eos "github.com/DataDog/datadog-agent/test/e2e-framework/components/os"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/components"
	windowsagent "github.com/DataDog/datadog-agent/test/new-e2e/tests/windows/common/agent"
)

const (
	LinuxStableInstallDir     = "/opt/datadog-packages/datadog-agent/stable"
	LinuxExperimentInstallDir = "/opt/datadog-packages/datadog-agent/experiment"

	stabilityWindow = 20 * time.Second
	assertTimeout   = 3 * time.Minute
	pollInterval    = 5 * time.Second
)

// Process is a process supervised by dd-procmgrd.
type Process struct {
	Name  string `json:"name"`
	State string `json:"state"`
	PID   int    `json:"pid"`
}

// Describe returns the dd-procmgrd state of name, given as a process name or its processes.d file name.
func Describe(host *components.RemoteHost, name string) (Process, error) {
	return describe(host, LinuxStableInstallDir, name)
}

func describe(host *components.RemoteHost, linuxInstallDir, name string) (Process, error) {
	var process Process
	err := runCLI(host, linuxInstallDir, "describe --json "+strings.TrimSuffix(name, ".yaml"), &process)
	return process, err
}

// List returns every process registered with dd-procmgrd.
func List(host *components.RemoteHost) ([]Process, error) {
	var processes []Process
	err := runCLI(host, LinuxStableInstallDir, "list --json", &processes)
	return processes, err
}

// runCLI runs dd-procmgr and decodes its JSON output. On Linux it runs as dd-agent, the only user
// dd-procmgrd accepts on its socket; Windows ignores linuxInstallDir and reads the install path
// from the registry.
func runCLI(host *components.RemoteHost, linuxInstallDir, args string, out any) error {
	var command string
	switch host.OSFamily {
	case e2eos.LinuxFamily:
		command = "sudo -u dd-agent " + path.Join(linuxInstallDir, "embedded/bin/dd-procmgr") + " " + args
	case e2eos.WindowsFamily:
		installRoot, err := windowsagent.GetInstallPathFromRegistry(host)
		if err != nil {
			return err
		}
		command = fmt.Sprintf(`& '%s' %s`, strings.ReplaceAll(windowsagent.ProcmgrCLIPath(installRoot), `'`, `''`), args)
	default:
		return fmt.Errorf("dd-procmgr is not supported on OS family %v", host.OSFamily)
	}
	output, err := host.Execute(command)
	if err != nil {
		return fmt.Errorf("dd-procmgr %s failed: %w, output: %s", args, err, output)
	}
	if err := json.Unmarshal([]byte(output), out); err != nil {
		return fmt.Errorf("failed to parse dd-procmgr %s output: %w, output: %s", args, err, output)
	}
	return nil
}

// ProcmgrConfigured reports whether the stable Agent install has a processes.d directory.
func ProcmgrConfigured(t *testing.T, host *components.RemoteHost) bool {
	t.Helper()
	dir := path.Join(LinuxStableInstallDir, "processes.d")
	if host.OSFamily == e2eos.WindowsFamily {
		installRoot, err := windowsagent.GetInstallPathFromRegistry(host)
		if err != nil {
			return false
		}
		dir = filepath.Join(installRoot, "processes.d")
	}
	_, err := host.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return false
	}
	require.NoError(t, err)
	return true
}

// AssertProcessRunning fails the test unless dd-procmgrd reports name as Running as one unchanging
// PID for 20s.
//
// The window catches a workload that starts and exits soon after, such as system-probe, which
// sleeps 5s before exiting when no module is enabled. The PID catches a process crashing more slowly
// than its restart burst limit: it is respawned indefinitely and reads as Running on nearly every
// poll. A restart resets the window instead of failing, so one restart while an install settles
// still passes.
func AssertProcessRunning(t *testing.T, host *components.RemoteHost, name string) {
	t.Helper()
	AssertProcessRunningIn(t, host, LinuxStableInstallDir, name)
}

// AssertProcessRunningIn is AssertProcessRunning using the dd-procmgr of the Linux OCI tree at linuxInstallDir.
func AssertProcessRunningIn(t *testing.T, host *components.RemoteHost, linuxInstallDir, name string) {
	t.Helper()
	window := runningWindow{name: name, length: stabilityWindow}
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		process, err := describe(host, linuxInstallDir, name)
		assert.NoError(c, window.observe(time.Now(), process, err))
	}, assertTimeout, pollInterval)
}

// AssertProcessNotRunning fails the test unless dd-procmgrd reports name as neither Starting nor
// Running. A process dd-procmgr cannot describe counts as not running: on Windows the DDOT
// processes.d entry is deleted on extension removal, while on Linux it stays registered, gated by
// condition_path_exists.
func AssertProcessNotRunning(t *testing.T, host *components.RemoteHost, name string) {
	t.Helper()
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		process, err := Describe(host, name)
		assert.NoError(c, checkNotRunning(name, process, err))
	}, assertTimeout, pollInterval)
}

type runningWindow struct {
	name   string
	length time.Duration
	pid    int
	since  time.Time
}

func (w *runningWindow) observe(now time.Time, process Process, describeErr error) error {
	if describeErr != nil || process.State != "Running" || process.PID <= 0 {
		w.pid, w.since = 0, time.Time{}
		if describeErr != nil {
			return describeErr
		}
		return fmt.Errorf("process %s is %s with PID %d, not Running", w.name, process.State, process.PID)
	}
	if process.PID != w.pid {
		w.pid, w.since = process.PID, now
	}
	if runningFor := now.Sub(w.since); runningFor < w.length {
		return fmt.Errorf("process %s has been running as PID %d for %s, less than %s", w.name, process.PID, runningFor, w.length)
	}
	return nil
}

func checkNotRunning(name string, process Process, describeErr error) error {
	if describeErr == nil && (process.State == "Starting" || process.State == "Running") {
		return fmt.Errorf("process %s is still running (state %s, pid %d)", name, process.State, process.PID)
	}
	return nil
}
