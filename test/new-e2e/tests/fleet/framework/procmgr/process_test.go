// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package procmgr

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	e2eos "github.com/DataDog/datadog-agent/test/e2e-framework/components/os"
)

type fakeExecutor struct {
	commands []string
	output   string
	err      error
}

func (f *fakeExecutor) execute(command string) (string, error) {
	f.commands = append(f.commands, command)
	return f.output, f.err
}

func fakeCLI(family e2eos.Family, cliPath string, exec *fakeExecutor) cli {
	return cli{family: family, path: cliPath, execute: exec.execute}
}

const describeRunningJSON = `{"name":"datadog-agent-ddot","uuid":"u-1","state":"Running","pid":4242,"command":"/opt/otel-agent","args":["run"],"restart_count":2,"last_exit_code":null,"last_signal":15,"auto_start":true}`

func TestDescribeLinuxRunsAsDDAgentAndParsesJSON(t *testing.T) {
	exec := &fakeExecutor{output: describeRunningJSON}
	c := fakeCLI(e2eos.LinuxFamily, "/opt/datadog-packages/datadog-agent/stable/embedded/bin/dd-procmgr", exec)

	proc, err := c.describe("datadog-agent-ddot.yaml")

	require.NoError(t, err)
	assert.Equal(t, []string{"sudo -u dd-agent /opt/datadog-packages/datadog-agent/stable/embedded/bin/dd-procmgr describe --json datadog-agent-ddot"}, exec.commands)
	signal := 15
	assert.Equal(t, Process{
		Name:         "datadog-agent-ddot",
		UUID:         "u-1",
		State:        StateRunning,
		PID:          4242,
		Command:      "/opt/otel-agent",
		Args:         []string{"run"},
		RestartCount: 2,
		LastSignal:   &signal,
		AutoStart:    true,
	}, proc)
}

func TestDescribeWindowsQuotesTheCLIPath(t *testing.T) {
	exec := &fakeExecutor{output: describeRunningJSON}
	c := fakeCLI(e2eos.WindowsFamily, `C:\Program Files\Data'dog\bin\agent\dd-procmgr.exe`, exec)

	_, err := c.describe("datadog-agent-ddot")

	require.NoError(t, err)
	assert.Equal(t, []string{`& 'C:\Program Files\Data''dog\bin\agent\dd-procmgr.exe' describe --json datadog-agent-ddot`}, exec.commands)
}

func TestDescribeReportsCLIFailure(t *testing.T) {
	exec := &fakeExecutor{output: "process not found", err: errors.New("exit status 1")}
	c := fakeCLI(e2eos.LinuxFamily, "dd-procmgr", exec)

	_, err := c.describe("missing")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "process not found")
}

func TestDescribeRejectsNonJSONOutput(t *testing.T) {
	exec := &fakeExecutor{output: "Name: datadog-agent-ddot\nState: Running"}
	c := fakeCLI(e2eos.LinuxFamily, "dd-procmgr", exec)

	_, err := c.describe("datadog-agent-ddot")

	require.Error(t, err)
}

func TestListParsesEveryEntry(t *testing.T) {
	exec := &fakeExecutor{output: `[{"name":"a","state":"Running","pid":1},{"name":"b","state":"Skipped","pid":0,"last_exit_code":3}]`}
	c := fakeCLI(e2eos.LinuxFamily, "dd-procmgr", exec)

	processes, err := c.list()

	require.NoError(t, err)
	assert.Equal(t, []string{"sudo -u dd-agent dd-procmgr list --json"}, exec.commands)
	exitCode := 3
	assert.Equal(t, []Process{
		{Name: "a", State: StateRunning, PID: 1},
		{Name: "b", State: "Skipped", LastExitCode: &exitCode},
	}, processes)
}

func TestRunningWindowPassesOnceTheSamePIDHasRunForTheWindow(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	w := runningWindow{name: "p", length: 20 * time.Second}
	running := Process{State: StateRunning, PID: 10}

	assert.Error(t, w.observe(start, running, nil))
	assert.Error(t, w.observe(start.Add(19*time.Second), running, nil))
	assert.NoError(t, w.observe(start.Add(20*time.Second), running, nil))
}

func TestRunningWindowRestartsWhenThePIDChanges(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	w := runningWindow{name: "p", length: 20 * time.Second}

	assert.Error(t, w.observe(start, Process{State: StateRunning, PID: 10}, nil))
	assert.Error(t, w.observe(start.Add(15*time.Second), Process{State: StateRunning, PID: 11}, nil))
	assert.Error(t, w.observe(start.Add(30*time.Second), Process{State: StateRunning, PID: 11}, nil))
	assert.NoError(t, w.observe(start.Add(35*time.Second), Process{State: StateRunning, PID: 11}, nil))
}

func TestRunningWindowRestartsWhenTheProcessLeavesRunning(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	running := Process{State: StateRunning, PID: 10}

	for name, interruption := range map[string]struct {
		proc Process
		err  error
	}{
		"stopped":        {proc: Process{State: "Stopped"}},
		"running no pid": {proc: Process{State: StateRunning}},
		"describe error": {err: errors.New("describe failed")},
	} {
		t.Run(name, func(t *testing.T) {
			w := runningWindow{name: "p", length: 20 * time.Second}

			assert.Error(t, w.observe(start, running, nil))
			assert.Error(t, w.observe(start.Add(10*time.Second), interruption.proc, interruption.err))
			assert.Error(t, w.observe(start.Add(25*time.Second), running, nil))
			assert.NoError(t, w.observe(start.Add(45*time.Second), running, nil))
		})
	}
}

func TestRunningWindowOfZeroPassesOnTheFirstRunningObservation(t *testing.T) {
	w := runningWindow{name: "p"}

	assert.NoError(t, w.observe(time.Now(), Process{State: StateRunning, PID: 1}, nil))
}

func TestCheckNotRunning(t *testing.T) {
	assert.Error(t, checkNotRunning("p", Process{State: StateRunning, PID: 1}, nil))
	assert.Error(t, checkNotRunning("p", Process{State: StateStarting}, nil))
	assert.NoError(t, checkNotRunning("p", Process{State: "Stopped"}, nil))
	assert.NoError(t, checkNotRunning("p", Process{State: "Skipped"}, nil))
	assert.NoError(t, checkNotRunning("p", Process{}, errors.New("process not registered")))
}
