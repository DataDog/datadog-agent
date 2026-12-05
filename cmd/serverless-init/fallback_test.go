// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build !windows

package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx"

	serverlessInitLog "github.com/DataDog/datadog-agent/cmd/serverless-init/log"
	"github.com/DataDog/datadog-agent/cmd/serverless-init/mode"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
)

func failIfStarted(t *testing.T) func(error) int {
	return func(error) int {
		t.Fatal("the application must not start without the agent")
		return 0
	}
}

func exitError(t *testing.T, exitCode int) error {
	err := exec.Command("sh", "-c", fmt.Sprintf("exit %d", exitCode)).Run()
	require.Error(t, err)
	return err
}

func TestExitCodeAfterAgentErrorReturnsApplicationExitCode(t *testing.T) {
	applicationErr := exitError(t, 3)
	agentErr := errors.Join(applicationErr, errors.New("stop error"))

	exitCode := exitCodeAfterAgentError(agentErr, applicationRun{started: true, err: applicationErr}, failIfStarted(t))

	assert.Equal(t, 3, exitCode)
}

func TestExitCodeAfterAgentErrorIgnoresExitErrorOfStop(t *testing.T) {
	applicationErr := exitError(t, 3)
	agentErr := errors.Join(exitError(t, 5), applicationErr)

	exitCode := exitCodeAfterAgentError(agentErr, applicationRun{started: true, err: applicationErr}, failIfStarted(t))

	assert.Equal(t, 3, exitCode)
}

func TestExitCodeAfterAgentErrorReportsStopErrorAfterApplicationSuccess(t *testing.T) {
	exitCode := exitCodeAfterAgentError(errors.New("stop error"), applicationRun{started: true}, failIfStarted(t))

	assert.Equal(t, 1, exitCode)
}

func TestExitCodeAfterAgentErrorStartsWithoutAgentOnStartupError(t *testing.T) {
	startupErr := errors.New("constructor error")
	var received error

	exitCode := exitCodeAfterAgentError(startupErr, applicationRun{}, func(err error) int {
		received = err
		return 7
	})

	assert.Equal(t, 7, exitCode)
	assert.Equal(t, startupErr, received)
}

func TestOneShotStartupErrorDoesNotStartRun(t *testing.T) {
	agentApplicationRun = applicationRun{}

	err := fxutil.OneShot(run, fx.Error(errors.New("constructor error")))

	require.ErrorContains(t, err, "constructor error")
	assert.False(t, agentApplicationRun.started)
}

func TestAgentlessStartRunsWrappedCommand(t *testing.T) {
	saved := os.Args
	defer func() { os.Args = saved }()
	os.Args = []string{"datadog-init", "sh", "-c", "exit 3"}

	var reported []string
	start := agentlessStart{
		reportError: func(message string) { reported = append(reported, message) },
		runInit:     func() error { return mode.RunInit(&serverlessInitLog.Config{}, nil) },
		runSidecar:  func() error { t.Fatal("init mode must not run the sidecar"); return nil },
	}

	assert.Equal(t, 3, start.run(errors.New("constructor error")))
	require.Len(t, reported, 1)
	assert.Contains(t, reported[0], "constructor error")
	assert.Contains(t, reported[0], "The application starts without Datadog monitoring.")
}

func TestAgentlessStartSidecarWaitsForTermination(t *testing.T) {
	var reported []string
	sidecarRan := false
	start := agentlessStart{
		sidecarMode: true,
		reportError: func(message string) { reported = append(reported, message) },
		runInit:     func() error { t.Fatal("sidecar mode must not run a wrapped command"); return nil },
		runSidecar: func() error {
			sidecarRan = true
			return nil
		},
	}

	assert.Equal(t, 0, start.run(errors.New("constructor error")))
	assert.True(t, sidecarRan)
	require.Len(t, reported, 1)
	assert.Contains(t, reported[0], "constructor error")
	assert.Contains(t, reported[0], "The sidecar runs without Datadog monitoring until it receives a termination signal.")
}

func TestAgentlessStartMicroVMExits(t *testing.T) {
	var reported []string
	start := agentlessStart{
		microVM:     true,
		reportError: func(message string) { reported = append(reported, message) },
		runInit:     func() error { t.Fatal("MicroVM mode must not run a wrapped command"); return nil },
		runSidecar:  func() error { t.Fatal("MicroVM mode must not run the sidecar"); return nil },
	}

	assert.Equal(t, 1, start.run(errors.New("constructor error")))
	require.Len(t, reported, 1)
	assert.Contains(t, reported[0], "MicroVM mode does not start the application without the agent.")
}
