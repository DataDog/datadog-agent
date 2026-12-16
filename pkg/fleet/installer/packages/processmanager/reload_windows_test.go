// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build windows

package processmanager

import (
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

func TestReloadOrRestartWith(t *testing.T) {
	const testCLI = `C:\Program Files\Datadog\Datadog Agent\bin\agent\dd-procmgr.exe`

	// stopErrs holds the error returned by each successive `stop` call.
	tests := []struct {
		name             string
		reloadErr        error
		stopErrs         []error
		expectedCLICalls [][]string
		expectedRestarts int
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
			stopErrs:         []error{nil},
			expectedCLICalls: [][]string{{"reload"}, {"stop", ddotProcmgrProcessName}},
			expectedRestarts: 0,
		},
		{
			name:             "reload refused retries a failed stop once and does not restart service",
			reloadErr:        exitWith(ddProcmgrReloadRefusedExitCode),
			stopErrs:         []error{exitWith(1), nil},
			expectedCLICalls: [][]string{{"reload"}, {"stop", ddotProcmgrProcessName}, {"stop", ddotProcmgrProcessName}},
			expectedRestarts: 0,
		},
		{
			name:             "reload refused does not restart service when both stops fail",
			reloadErr:        exitWith(ddProcmgrReloadRefusedExitCode),
			stopErrs:         []error{exitWith(1), exitWith(1)},
			expectedCLICalls: [][]string{{"reload"}, {"stop", ddotProcmgrProcessName}, {"stop", ddotProcmgrProcessName}},
			expectedRestarts: 0,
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
				var stopErr error
				if stopCalls < len(tc.stopErrs) {
					stopErr = tc.stopErrs[stopCalls]
				}
				stopCalls++
				return []byte("stop output"), stopErr
			}
			restartService := func() error {
				restarts++
				return nil
			}

			reloadOrRestartWith(testCLI, runCLI, restartService)

			assert.Equal(t, tc.expectedCLICalls, cliCalls)
			assert.Equal(t, tc.expectedRestarts, restarts)
		})
	}
}
