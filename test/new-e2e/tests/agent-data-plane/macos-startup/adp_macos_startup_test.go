// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package macosstartup contains an e2e test that checks the Agent Data Plane (ADP) starts and stays up on macOS.
//
// On macOS, launchd supervises ADP as its own job. The CI host comes from the shared macOS pool, which decides the
// macOS version and CPU architecture, so the test logs both to show what a run covered.
package macosstartup

import (
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	e2eos "github.com/DataDog/datadog-agent/test/e2e-framework/components/os"
	"github.com/DataDog/datadog-agent/test/e2e-framework/scenarios/aws/ec2"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/e2e"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/environments"
	awshost "github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioners/aws/host"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/runner"
	"github.com/DataDog/datadog-agent/test/new-e2e/tests/agent-platform/common"
	"github.com/DataDog/datadog-agent/test/new-e2e/tests/agent-platform/install"
	"github.com/DataDog/datadog-agent/test/new-e2e/tests/agent-platform/install/installparams"
)

const (
	// adpLaunchdJob is ADP's launchd job, from com.datadoghq.data-plane.plist.
	adpLaunchdJob = "system/com.datadoghq.data-plane"

	// agentLaunchdJob is the Core Agent's launchd job.
	agentLaunchdJob = "system/com.datadoghq.agent"

	datadogYAML = "/opt/datadog-agent/etc/datadog.yaml"
	logDir      = "/opt/datadog-agent/logs"

	// startTimeout is how long ADP has to reach running after the test starts it.
	startTimeout = 5 * time.Minute

	// holdFor is how long ADP must stay running as one process. ADP connects to the Core Agent over TLS IPC within
	// seconds of starting, so a startup failure shows well inside this window.
	holdFor = 3 * time.Minute

	// holdTimeout is the deadline to reach a complete hold, not the length of it.
	holdTimeout = holdFor + 2*time.Minute

	pollInterval = 5 * time.Second
)

// adpMacOSStartupSuite checks that ADP, enabled in datadog.yaml, reaches running under launchd and then stays running
// as one process with no relaunches.
type adpMacOSStartupSuite struct {
	e2e.BaseSuite[environments.Host]

	client *common.MacOSTestClient
}

// macosProvisioner returns a macOS host from the shared AWS pool, without an Agent: the suite installs the pipeline
// build with the install script, as the other macOS suites do.
func macosProvisioner() e2e.SuiteOption {
	extraConfigMap := runner.ConfigMap{}
	// Pulumi needs to pick a smaller subnet subset on macOS; only settable via the configmap.
	extraConfigMap.Set("ddinfra:aws/useMacosCompatibleSubnets", "true", false)
	return e2e.WithProvisioner(
		awshost.ProvisionerNoFakeIntake(
			awshost.WithRunOptions(ec2.WithEC2InstanceOptions(ec2.WithOS(e2eos.MacOSDefault), ec2.WithInternetAccess()), ec2.WithoutAgent()),
			awshost.WithExtraConfigParams(extraConfigMap),
		))
}

func TestADPStartupMacOSSuite(t *testing.T) {
	e2e.Run(t, &adpMacOSStartupSuite{}, macosProvisioner())
}

func (s *adpMacOSStartupSuite) SetupSuite() {
	s.BaseSuite.SetupSuite()
	defer s.CleanupOnSetupFailure()

	host := s.Env().RemoteHost
	s.client = common.NewMacOSTestClient(host)

	// The pool decides the macOS version and architecture, so record what this run covers.
	s.logCommand("macOS version", "sw_vers")
	s.logCommand("CPU architecture", "uname -m")

	install.MacOS(s.T(), s.client, installparams.WithUsername(host.Username), installparams.WithArch(pipelineArch(host.Architecture)))
	require.False(s.T(), s.T().Failed(), "agent install failed")

	// The install leaves ADP disabled, so ADP exits cleanly at load and launchd does not relaunch it. Enable it and
	// restart the Core Agent, so that it serves the new setting, and then ADP. This is what a customer does to turn
	// ADP on.
	s.client.MustExecuteOn(s.T(), fmt.Sprintf(`sudo sh -c 'printf "\ndata_plane.enabled: true\n" >> %s'`, datadogYAML))
	s.client.MustExecuteOn(s.T(), "sudo launchctl kickstart -k "+agentLaunchdJob)
	s.client.MustExecuteOn(s.T(), "sudo launchctl kickstart -k "+adpLaunchdJob)
}

// pipelineArch is the architecture suffix of the host's pipeline build in the macOS testing bucket: x64 for Intel,
// arm64 for Apple silicon.
func pipelineArch(arch e2eos.Architecture) string {
	if arch == e2eos.AMD64Arch {
		return "x64"
	}
	return string(arch)
}

// TestADPStaysUp requires ADP to reach running and then to hold one PID, with an unchanged launch count, for holdFor.
func (s *adpMacOSStartupSuite) TestADPStaysUp() {
	defer func() {
		if s.T().Failed() {
			s.dumpDiagnostics()
		}
	}()

	// Phase 1: ADP reaches running.
	require.EventuallyWithT(s.T(), func(ct *assert.CollectT) {
		job, ok := s.printADPJob(ct)
		if !ok {
			return
		}
		assert.Equal(ct, "running", job.state, "ADP's launchd job should be running")
	}, startTimeout, pollInterval, "ADP never reached running")

	// Phase 2: ADP stays running as the same process with no new launches. Any change resets the hold. A crash loop
	// changes the PID or the launch count, or shows another state, at least once per relaunch.
	var (
		held      *launchdJob
		heldSince time.Time
	)
	require.EventuallyWithT(s.T(), func(ct *assert.CollectT) {
		job, ok := s.printADPJob(ct)
		if !ok ||
			!assert.Equal(ct, "running", job.state, "ADP's launchd job should stay running") ||
			!assert.NotZero(ct, job.pid, "a running job should have a PID") {
			held, heldSince = nil, time.Time{}
			return
		}

		now := time.Now()
		if held == nil || job.pid != held.pid || job.runs != held.runs {
			if held != nil {
				s.T().Logf("ADP changed from PID %d (runs %d) to PID %d (runs %d)", held.pid, held.runs, job.pid, job.runs)
			}
			held, heldSince = &job, now
		}

		// A tick that records no failure ends the wait, so the hold has to be an assertion.
		assert.GreaterOrEqual(ct, now.Sub(heldSince), holdFor,
			"ADP has held PID %d for %s, needs %s", held.pid, now.Sub(heldSince).Round(time.Second), holdFor)
	}, holdTimeout, pollInterval, "ADP did not stay up as one process for %s", holdFor)
}

// printADPJob returns ADP's launchd job. It records a failure on ct, and returns false, when the command fails or a
// field the test reads is missing.
func (s *adpMacOSStartupSuite) printADPJob(ct *assert.CollectT) (launchdJob, bool) {
	out, err := s.client.Execute("sudo launchctl print " + adpLaunchdJob)
	if !assert.NoError(ct, err, "launchctl print %s", adpLaunchdJob) {
		return launchdJob{}, false
	}
	job, err := parseLaunchdPrint(out)
	return job, assert.NoError(ct, err, "launchctl print output:\n%s", out)
}

// launchdJob holds the fields of `launchctl print` that the test reads.
type launchdJob struct {
	state string
	// pid is 0 when the job is not running: launchctl print then has no pid line.
	pid int
	// runs counts the job's launches. A crash loop raises it on every relaunch.
	runs int
}

// parseLaunchdPrint reads the job's own state, pid, and runs from `launchctl print` output. Only the top-level
// properties count: nested sections, such as a job's endpoints, have their own state lines. It fails when state or
// runs is missing, so that a format change cannot look stable on every poll.
func parseLaunchdPrint(out string) (launchdJob, error) {
	var (
		job               launchdJob
		hasState, hasRuns bool
	)
	for _, line := range strings.Split(out, "\n") {
		// Top-level properties are indented with exactly one tab.
		if !strings.HasPrefix(line, "\t") || strings.HasPrefix(line, "\t\t") {
			continue
		}
		key, value, ok := strings.Cut(strings.TrimSpace(line), " = ")
		if !ok {
			continue
		}
		switch key {
		case "state":
			job.state, hasState = value, true
		case "pid":
			pid, err := strconv.Atoi(value)
			if err != nil {
				return job, fmt.Errorf("parse pid %q: %w", value, err)
			}
			job.pid = pid
		case "runs":
			runs, err := strconv.Atoi(value)
			if err != nil {
				return job, fmt.Errorf("parse runs %q: %w", value, err)
			}
			job.runs, hasRuns = runs, true
		}
	}
	if !hasState {
		return job, fmt.Errorf("no top-level state")
	}
	if !hasRuns {
		return job, fmt.Errorf("no top-level runs")
	}
	return job, nil
}

// dumpDiagnostics logs what is needed to tell a crash loop from other failures. The pool reverts the host when the
// suite ends, so a CI failure cannot be investigated afterwards. Best-effort: each step logs its own error.
func (s *adpMacOSStartupSuite) dumpDiagnostics() {
	s.logCommand("launchctl print", "sudo launchctl print "+adpLaunchdJob)
	s.logCommand("macOS version", "sw_vers")
	s.logCommand("CPU architecture", "uname -m")
	s.logCommand("data_plane settings", fmt.Sprintf("sudo grep -n data_plane %s", datadogYAML))
	// A panic message goes to stderr, which launchd sends to launchd_data_plane.log, not to the ADP log.
	s.logCommand("panic lines", fmt.Sprintf("sudo grep -h panicked %s/*.log | tail -n 20", logDir))
	s.logCommand("launchd_data_plane.log", fmt.Sprintf("sudo tail -n 50 %s/launchd_data_plane.log", logDir))
	s.logCommand("agent-data-plane.log", fmt.Sprintf("sudo tail -n 50 %s/agent-data-plane.log", logDir))
}

func (s *adpMacOSStartupSuite) logCommand(label, command string) {
	out, err := s.client.Execute(command)
	if err != nil {
		s.T().Logf("%s: %v", label, err)
		return
	}
	s.T().Logf("%s:\n%s", label, strings.TrimSpace(out))
}
