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

// Linux OCI install trees of the datadog-agent package. Each one ships its own dd-procmgr CLI.
const (
	LinuxStableInstallDir     = "/opt/datadog-packages/datadog-agent/stable"
	LinuxExperimentInstallDir = "/opt/datadog-packages/datadog-agent/experiment"
)

// Process states reported by dd-procmgrd.
const (
	StateRunning  = "Running"
	StateStarting = "Starting"
)

const (
	defaultStabilityWindow = 20 * time.Second
	defaultTimeout         = 3 * time.Minute
	pollInterval           = 5 * time.Second
)

// Process is the state of a process supervised by dd-procmgrd, as reported by its CLI.
type Process struct {
	Name         string
	UUID         string
	State        string
	PID          int
	Command      string
	Args         []string
	RestartCount int
	LastExitCode *int
	LastSignal   *int
	AutoStart    bool
}

// Option tunes how a procmgr helper reaches dd-procmgrd or how long an assertion waits.
type Option func(*options)

type options struct {
	installDir      string
	stabilityWindow time.Duration
	timeout         time.Duration
}

func newOptions(opts []Option) options {
	o := options{
		installDir:      LinuxStableInstallDir,
		stabilityWindow: defaultStabilityWindow,
		timeout:         defaultTimeout,
	}
	for _, opt := range opts {
		opt(&o)
	}
	return o
}

// WithInstallDir selects the Linux OCI install tree whose dd-procmgr CLI is used. Windows ignores
// it: the CLI is found from the install path recorded in the registry.
func WithInstallDir(dir string) Option {
	return func(o *options) { o.installDir = dir }
}

// WithStabilityWindow sets how long AssertProcessRunning requires the process to stay Running as
// one PID.
func WithStabilityWindow(window time.Duration) Option {
	return func(o *options) { o.stabilityWindow = window }
}

// WithTimeout bounds how long an assertion waits in total.
func WithTimeout(timeout time.Duration) Option {
	return func(o *options) { o.timeout = timeout }
}

type cli struct {
	family  e2eos.Family
	path    string
	execute func(command string) (string, error)
}

func newCLI(host *components.RemoteHost, o options) (cli, error) {
	cliPath, err := cliPath(host, o)
	if err != nil {
		return cli{}, err
	}
	return cli{
		family:  host.OSFamily,
		path:    cliPath,
		execute: func(command string) (string, error) { return host.Execute(command) },
	}, nil
}

func cliPath(host *components.RemoteHost, o options) (string, error) {
	switch host.OSFamily {
	case e2eos.LinuxFamily:
		return path.Join(o.installDir, "embedded", "bin", "dd-procmgr"), nil
	case e2eos.WindowsFamily:
		installRoot, err := windowsagent.GetInstallPathFromRegistry(host)
		if err != nil {
			return "", err
		}
		return windowsagent.ProcmgrCLIPath(installRoot), nil
	default:
		return "", fmt.Errorf("dd-procmgr is not supported on OS family %v", host.OSFamily)
	}
}

// command builds the invocation of the CLI with args. On Linux it runs as dd-agent, the only user
// dd-procmgrd accepts on its socket.
func (c cli) command(args string) string {
	if c.family == e2eos.WindowsFamily {
		return fmt.Sprintf(`& '%s' %s`, strings.ReplaceAll(c.path, `'`, `''`), args)
	}
	return "sudo -u dd-agent " + c.path + " " + args
}

func (c cli) describe(name string) (Process, error) {
	out, err := c.execute(c.command("describe --json " + processName(name)))
	if err != nil {
		return Process{}, fmt.Errorf("dd-procmgr describe %s failed: %w, output: %s", name, err, out)
	}
	return parseDescribe(out)
}

func (c cli) list() ([]Process, error) {
	out, err := c.execute(c.command("list --json"))
	if err != nil {
		return nil, fmt.Errorf("dd-procmgr list failed: %w, output: %s", err, out)
	}
	return parseList(out)
}

// processName accepts either a process name ("datadog-agent-ddot") or its processes.d config
// filename ("datadog-agent-ddot.yaml").
func processName(name string) string {
	return strings.TrimSuffix(name, ".yaml")
}

type processJSON struct {
	Name         string   `json:"name"`
	UUID         string   `json:"uuid"`
	State        string   `json:"state"`
	PID          int      `json:"pid"`
	Command      string   `json:"command"`
	Args         []string `json:"args"`
	RestartCount int      `json:"restart_count"`
	LastExitCode *int     `json:"last_exit_code"`
	LastSignal   *int     `json:"last_signal"`
	AutoStart    bool     `json:"auto_start"`
}

func (p processJSON) process() Process {
	return Process(p)
}

func parseDescribe(out string) (Process, error) {
	var detail processJSON
	if err := json.Unmarshal([]byte(out), &detail); err != nil {
		return Process{}, fmt.Errorf("failed to parse dd-procmgr describe output: %w, output: %s", err, out)
	}
	return detail.process(), nil
}

func parseList(out string) ([]Process, error) {
	var entries []processJSON
	if err := json.Unmarshal([]byte(out), &entries); err != nil {
		return nil, fmt.Errorf("failed to parse dd-procmgr list output: %w, output: %s", err, out)
	}
	processes := make([]Process, 0, len(entries))
	for _, entry := range entries {
		processes = append(processes, entry.process())
	}
	return processes, nil
}

// Describe returns the dd-procmgrd-reported state of the process name.
func Describe(host *components.RemoteHost, name string, opts ...Option) (Process, error) {
	c, err := newCLI(host, newOptions(opts))
	if err != nil {
		return Process{}, err
	}
	return c.describe(name)
}

// List returns every process registered with dd-procmgrd. The list output carries no AutoStart:
// call Describe for it.
func List(host *components.RemoteHost, opts ...Option) ([]Process, error) {
	c, err := newCLI(host, newOptions(opts))
	if err != nil {
		return nil, err
	}
	return c.list()
}

// ProcmgrInstalled reports whether the dd-procmgr CLI is present on the host.
func ProcmgrInstalled(t *testing.T, host *components.RemoteHost, opts ...Option) bool {
	t.Helper()
	cliPath, err := cliPath(host, newOptions(opts))
	if err != nil {
		return false
	}
	exists, err := host.FileExists(cliPath)
	require.NoError(t, err)
	return exists
}

// ProcmgrConfigured reports whether the stable Agent install has a processes.d directory, the
// directory dd-procmgrd reads its process definitions from.
func ProcmgrConfigured(t *testing.T, host *components.RemoteHost) bool {
	t.Helper()
	var dir string
	switch host.OSFamily {
	case e2eos.LinuxFamily:
		dir = path.Join(LinuxStableInstallDir, "processes.d")
	case e2eos.WindowsFamily:
		installRoot, err := windowsagent.GetInstallPathFromRegistry(host)
		if err != nil {
			return false
		}
		dir = filepath.Join(installRoot, "processes.d")
	default:
		return false
	}
	_, err := host.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return false
	}
	require.NoError(t, err)
	return true
}

// AssertProcessRunning fails the test unless dd-procmgrd reports name as Running as one unchanging
// PID for the stability window.
//
// Both halves are needed. A workload that starts and exits shortly after would satisfy a plain
// "is it Running" check, so the state has to hold for a window several times longer than the 5
// second sleep system-probe takes before exiting when it decides no module is enabled.
//
// The PID covers what the window alone cannot. A process crashing more slowly than its restart
// burst limit is respawned indefinitely rather than left in Failed, and reads as Running on nearly
// every poll, with a different PID each time. Restarting resets the window instead of failing
// outright, so a single restart while an install settles still passes.
func AssertProcessRunning(t *testing.T, host *components.RemoteHost, name string, opts ...Option) {
	t.Helper()
	o := newOptions(opts)
	window := runningWindow{name: processName(name), length: o.stabilityWindow}
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		proc, err := Describe(host, name, opts...)
		assert.NoError(c, window.observe(time.Now(), proc, err))
	}, o.timeout, pollInterval)
}

// AssertProcessNotRunning fails the test unless dd-procmgrd reports name as neither Starting nor
// Running. A process dd-procmgr cannot describe also counts as not running: on Windows the DDOT
// processes.d entry is deleted on extension removal, while on Linux that entry belongs to the agent
// package's static process set and stays registered, gated by condition_path_exists.
func AssertProcessNotRunning(t *testing.T, host *components.RemoteHost, name string, opts ...Option) {
	t.Helper()
	o := newOptions(opts)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		proc, err := Describe(host, name, opts...)
		assert.NoError(c, checkNotRunning(processName(name), proc, err))
	}, o.timeout, pollInterval)
}

// runningWindow tracks how long a process has been Running as the same PID across polls.
type runningWindow struct {
	name   string
	length time.Duration
	pid    int
	since  time.Time
}

// observe records one describe result taken at now. It returns nil once the process has been
// Running as one PID for the window length, and the reason it has not otherwise.
func (w *runningWindow) observe(now time.Time, proc Process, describeErr error) error {
	switch {
	case describeErr != nil:
		w.reset()
		return describeErr
	case proc.State != StateRunning:
		w.reset()
		return fmt.Errorf("process %s is %s, not %s", w.name, proc.State, StateRunning)
	case proc.PID <= 0:
		w.reset()
		return fmt.Errorf("process %s is %s but reports no PID", w.name, StateRunning)
	}
	if proc.PID != w.pid {
		w.pid, w.since = proc.PID, now
	}
	if runningFor := now.Sub(w.since); runningFor < w.length {
		return fmt.Errorf("process %s has been running as PID %d for %s, less than %s", w.name, proc.PID, runningFor, w.length)
	}
	return nil
}

func (w *runningWindow) reset() {
	w.pid, w.since = 0, time.Time{}
}

func checkNotRunning(name string, proc Process, describeErr error) error {
	if describeErr != nil {
		return nil
	}
	if proc.State == StateStarting || proc.State == StateRunning {
		return fmt.Errorf("process %s is still running (state %s, pid %d)", name, proc.State, proc.PID)
	}
	return nil
}
