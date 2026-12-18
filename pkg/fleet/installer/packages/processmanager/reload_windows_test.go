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
	"os/exec"
	"testing"

	"github.com/stretchr/testify/assert"
)

func exitWith(code int) error {
	return exec.Command("cmd", "/c", fmt.Sprintf("exit %d", code)).Run()
}

func TestReloadRefusedExitCodeIsTheCLIContract(t *testing.T) {
	assert.Equal(t, 3, ddProcmgrReloadRefusedExitCode)
}

func TestDDOTProcessNameMatchesConfigFileName(t *testing.T) {
	// dd-procmgr names a process after the stem of its config file, so `stop` needs this name.
	assert.Equal(t, ddotProcmgrProcessName+".yaml", ddotProcmgrConfigFileName)
}

func TestIsReloadRefused(t *testing.T) {
	assert.False(t, isReloadRefused(nil))
	assert.False(t, isReloadRefused(errors.New("not an exit error")))
	assert.False(t, isReloadRefused(exitWith(1)))
	assert.True(t, isReloadRefused(exitWith(ddProcmgrReloadRefusedExitCode)))
	assert.True(t, isReloadRefused(fmt.Errorf("wrapped: %w", exitWith(ddProcmgrReloadRefusedExitCode))))
}

func TestIsStopAlreadySatisfied(t *testing.T) {
	assert.True(t, isStopAlreadySatisfied([]byte("Error: Operation was rejected because the system is not in a state required for the operation's execution: process 'datadog-agent-ddot' is not running")))
	assert.True(t, isStopAlreadySatisfied([]byte("Error: Operation was rejected because the system is not in a state required for the operation's execution: process 'datadog-agent-ddot' has invalid config, cannot stop")))
	assert.True(t, isStopAlreadySatisfied([]byte("Error: Some requested entity was not found: process 'datadog-agent-ddot' not found")))
	assert.False(t, isStopAlreadySatisfied([]byte(`Error: failed to connect to \\.\pipe\datadog-procmgrd: pipe not found`)))
	assert.False(t, isStopAlreadySatisfied([]byte("Error: The service is currently unavailable: transport error")))
	assert.False(t, isStopAlreadySatisfied(nil))
}

func TestReloadOrRestartWith(t *testing.T) {
	const testCLI = `C:\Program Files\Datadog\Datadog Agent\bin\agent\dd-procmgr.exe`

	type stopOutcome struct {
		out string
		err error
	}

	// stopOutcomes holds the output and error returned by each successive `stop` call.
	tests := []struct {
		name             string
		reloadErr        error
		stopOutcomes     []stopOutcome
		expectedCLICalls [][]string
		expectedRestarts int
		wantErr          bool
	}{
		{
			name:             "reload succeeds",
			reloadErr:        nil,
			expectedCLICalls: [][]string{{"reload"}},
			expectedRestarts: 0,
		},
		{
			name:             "reload refused stops DDOT without restarting service",
			reloadErr:        exitWith(ddProcmgrReloadRefusedExitCode),
			stopOutcomes:     []stopOutcome{{out: "stop output", err: nil}},
			expectedCLICalls: [][]string{{"reload"}, {"stop", ddotProcmgrProcessName}},
			expectedRestarts: 0,
		},
		{
			name:      "reload refused does not retry when DDOT is already not running",
			reloadErr: exitWith(ddProcmgrReloadRefusedExitCode),
			stopOutcomes: []stopOutcome{
				{out: "Error: Operation was rejected because the system is not in a state required for the operation's execution: process 'datadog-agent-ddot' is not running", err: exitWith(1)},
			},
			expectedCLICalls: [][]string{{"reload"}, {"stop", ddotProcmgrProcessName}},
			expectedRestarts: 0,
		},
		{
			name:      "reload refused does not retry when DDOT is not found",
			reloadErr: exitWith(ddProcmgrReloadRefusedExitCode),
			stopOutcomes: []stopOutcome{
				{out: "Error: Some requested entity was not found: process 'datadog-agent-ddot' not found", err: exitWith(1)},
			},
			expectedCLICalls: [][]string{{"reload"}, {"stop", ddotProcmgrProcessName}},
			expectedRestarts: 0,
		},
		{
			name:      "reload refused does not retry and returns error when stop times out",
			reloadErr: exitWith(ddProcmgrReloadRefusedExitCode),
			stopOutcomes: []stopOutcome{
				{out: "", err: fmt.Errorf("%w: %w", context.DeadlineExceeded, exitWith(1))},
			},
			expectedCLICalls: [][]string{{"reload"}, {"stop", ddotProcmgrProcessName}},
			expectedRestarts: 0,
			wantErr:          true,
		},
		{
			name:      "reload refused retries a failed stop once and does not restart service",
			reloadErr: exitWith(ddProcmgrReloadRefusedExitCode),
			stopOutcomes: []stopOutcome{
				{out: "Error: The service is currently unavailable: broken pipe", err: exitWith(1)},
				{out: "stop output", err: nil},
			},
			expectedCLICalls: [][]string{{"reload"}, {"stop", ddotProcmgrProcessName}, {"stop", ddotProcmgrProcessName}},
			expectedRestarts: 0,
		},
		{
			name:      "reload refused treats already-stopped retry as satisfied",
			reloadErr: exitWith(ddProcmgrReloadRefusedExitCode),
			stopOutcomes: []stopOutcome{
				{out: "Error: The service is currently unavailable: broken pipe", err: exitWith(1)},
				{out: "Error: Operation was rejected because the system is not in a state required for the operation's execution: process 'datadog-agent-ddot' is not running", err: exitWith(1)},
			},
			expectedCLICalls: [][]string{{"reload"}, {"stop", ddotProcmgrProcessName}, {"stop", ddotProcmgrProcessName}},
			expectedRestarts: 0,
		},
		{
			name:      "reload refused returns error and does not restart service when both stops fail",
			reloadErr: exitWith(ddProcmgrReloadRefusedExitCode),
			stopOutcomes: []stopOutcome{
				{out: "Error: The service is currently unavailable: broken pipe", err: exitWith(1)},
				{out: "Error: The service is currently unavailable: broken pipe", err: exitWith(1)},
			},
			expectedCLICalls: [][]string{{"reload"}, {"stop", ddotProcmgrProcessName}, {"stop", ddotProcmgrProcessName}},
			expectedRestarts: 0,
			wantErr:          true,
		},
		{
			name:             "reload exit 1 falls back to service restart",
			reloadErr:        exitWith(1),
			expectedCLICalls: [][]string{{"reload"}},
			expectedRestarts: 1,
		},
		{
			name:             "reload non-exit error falls back to service restart",
			reloadErr:        errors.New("exec failed"),
			expectedCLICalls: [][]string{{"reload"}},
			expectedRestarts: 1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var cliCalls [][]string
			restarts := 0
			stopCalls := 0

			runCLI := func(cli string, args ...string) ([]byte, error) {
				assert.Equal(t, testCLI, cli)
				cliCalls = append(cliCalls, append([]string(nil), args...))
				if len(args) > 0 && args[0] == "reload" {
					return []byte("reload output"), tc.reloadErr
				}
				var outcome stopOutcome
				if stopCalls < len(tc.stopOutcomes) {
					outcome = tc.stopOutcomes[stopCalls]
				}
				stopCalls++
				return []byte(outcome.out), outcome.err
			}
			restartService := func() error {
				restarts++
				return nil
			}

			err := reloadOrRestartWith(testCLI, runCLI, restartService)

			if tc.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
			assert.Equal(t, tc.expectedCLICalls, cliCalls)
			assert.Equal(t, tc.expectedRestarts, restarts)
		})
	}
}
