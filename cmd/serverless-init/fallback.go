// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build !windows

package main

import (
	"fmt"

	"github.com/DataDog/datadog-agent/cmd/serverless-init/exitcode"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// applicationRun records the run of the customer's application by run().
type applicationRun struct {
	// started is true when run() starts.
	started bool
	// err is the error of the application. It is nil when the application
	// succeeded.
	err error
}

// agentApplicationRun is the record that run() writes.
var agentApplicationRun applicationRun

// exitCodeAfterAgentError returns the exit code of serverless-init for a
// non-nil error from fxutil.OneShot. When run() did not start, agentErr is a
// startup error, and startWithoutAgent handles it. When run() started, the
// exit code is the exit code of the application. When the application
// succeeded, agentErr comes from the agent shutdown, and the exit code reports
// a failure.
func exitCodeAfterAgentError(agentErr error, application applicationRun, startWithoutAgent func(startupErr error) int) int {
	if !application.started {
		return startWithoutAgent(agentErr)
	}

	log.Error(agentErr)
	if application.err == nil {
		return 1
	}
	exitCode := exitcode.From(application.err)
	log.Debugf("propagating exit code %v", exitCode)
	return exitCode
}

// agentlessStart runs serverless-init without the agent.
type agentlessStart struct {
	sidecarMode bool
	microVM     bool
	// reportError shows a message to the customer.
	reportError func(message string)
	// runInit runs the wrapped command and returns its exit error.
	runInit func() error
	// runSidecar blocks until the sidecar must stop.
	runSidecar func() error
}

// run reports startupErr and returns the exit code of serverless-init.
func (s agentlessStart) run(startupErr error) int {
	switch {
	case s.microVM:
		s.reportError(fmt.Sprintf("Datadog serverless-init failed to start: %v. MicroVM mode does not start the application without the agent.", startupErr))
		return exitcode.From(startupErr)
	case s.sidecarMode:
		s.reportError(fmt.Sprintf("Datadog serverless-init failed to start: %v. The sidecar runs without Datadog monitoring until it receives a termination signal.", startupErr))
		return exitcode.From(s.runSidecar())
	default:
		s.reportError(fmt.Sprintf("Datadog serverless-init failed to start: %v. The application starts without Datadog monitoring.", startupErr))
		return exitcode.From(s.runInit())
	}
}
