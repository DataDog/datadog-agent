// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package procmgr

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/e2e"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/environments"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/utils/e2e/client/agentclient"
)

// platformConfig holds all platform-specific paths, commands, and config
// snippets so that the shared test methods in baseProcmgrSuite work on both
// Linux and Windows without branching.
type platformConfig struct {
	daemonBin    string // path to dd-procmgrd binary
	cliBin       string // path to dd-procmgr CLI binary
	configDir    string // processes.d directory for agent file provisioning
	sleepCommand string // expected COMMAND column value in "list" output

	testProcessYAML   string // YAML config that starts a long-running sleep process
	missingBinaryYAML string // YAML config whose condition_path_exists prevents start

	// checkBinCmd returns a shell command that succeeds (exit 0) when the
	// given binary path exists on the remote host.
	checkBinCmd func(path string) string

	// checkSvcRunning is a shell command whose trimmed stdout indicates the
	// service is running (compared against svcRunningOutput).
	checkSvcRunning  string
	svcRunningOutput string

	// cliCmd returns the full shell command to invoke the procmgr CLI with
	// the given arguments (handles quoting differences between bash and
	// PowerShell).
	cliCmd func(args string) string

	// killPIDCmd returns a shell command that force-kills the given PID
	// (simulates an external crash, not dd-procmgr stop).
	killPIDCmd func(pid uint32) string
}

type baseProcmgrSuite struct {
	e2e.BaseSuite[environments.Host]
	platform platformConfig
	hasCLI   bool
}

func (s *baseProcmgrSuite) SetupSuite() {
	s.BaseSuite.SetupSuite()
	defer s.CleanupOnSetupFailure()

	_, err := s.Env().RemoteHost.Execute(s.platform.checkBinCmd(s.platform.daemonBin))
	if err != nil {
		s.T().Skip("procmgr daemon not included in this agent package; skipping process manager tests")
	}

	_, err = s.Env().RemoteHost.Execute(s.platform.checkBinCmd(s.platform.cliBin))
	s.hasCLI = err == nil
}

func (s *baseProcmgrSuite) requireCLI() {
	s.T().Helper()
	if !s.hasCLI {
		s.T().Skip("dd-procmgr CLI not included in this agent package")
	}
}

// stopShouldTakeLessThan bounds a dd-procmgr stop of a test fixture. Linux's
// exits on the signal; Windows' ignores it and is pinned to a 10s stop_timeout,
// so this leaves room for that, the force kill after it, and a retry in
// between. A stop that runs past this is one the daemon never escalated.
const stopShouldTakeLessThan = 20 * time.Second

// retryCLIAction runs a mutating dd-procmgr command until it succeeds.
//
// A single attempt is not a fair test of the daemon: the CLI opens a fresh
// connection per invocation, so one transport fault fails the command outright
// and, with MustExecute, the whole test with it. alreadyDone is the daemon's
// refusal when a retry finds the work done, which is a success here.
//
// Returns how long the action took to settle across every attempt, so a caller
// can hold the daemon to a duration as well as an outcome. Timing the last
// attempt alone would let a retry report only the tail of the work: a transport
// fault halfway through a slow stop would leave the retry measuring what was
// left of it, which is the one case this helper exists to tolerate.
func (s *baseProcmgrSuite) retryCLIAction(action, procName, alreadyDone string) time.Duration {
	s.T().Helper()
	start := time.Now()
	require.EventuallyWithT(s.T(), func(ct *assert.CollectT) {
		out, err := s.Env().RemoteHost.Execute(s.platform.cliCmd(action + " " + procName))
		if err == nil || strings.Contains(err.Error(), alreadyDone) {
			return
		}
		assert.NoError(ct, err, "%s %s: %s", action, procName, out)
	}, 60*time.Second, 2*time.Second)
	return time.Since(start)
}

// ---------------------------------------------------------------------------
// Shared tests — run on both Linux and Windows
// ---------------------------------------------------------------------------

func (s *baseProcmgrSuite) TestBinariesExist() {
	s.Env().RemoteHost.MustExecute(s.platform.checkBinCmd(s.platform.daemonBin))

	if !s.hasCLI {
		s.T().Skip("dd-procmgr CLI not included in this agent package")
	}
	s.Env().RemoteHost.MustExecute(s.platform.checkBinCmd(s.platform.cliBin))
}

func (s *baseProcmgrSuite) TestServiceRunning() {
	require.EventuallyWithT(s.T(), func(ct *assert.CollectT) {
		out := s.Env().RemoteHost.MustExecuteOn(ct, s.platform.checkSvcRunning)
		assert.Equal(ct, s.platform.svcRunningOutput, strings.TrimSpace(out))
	}, 30*time.Second, 2*time.Second)
}

// daemonServiceStateMetric is the COAT gauge reporting the dd-procmgrd unit or SCM state. It is
// one-hot: the reporter emits one series per state and sets exactly one of them to 1.
const daemonServiceStateMetric = "runtime__procmgr_daemon_service_state"

// daemonServiceStates are the states that gauge can report, in the same order the reporter emits
// them.
var daemonServiceStates = []string{
	"running", "starting", "stopping", "stopped", "failed", "unknown", "not_installed",
}

// The gauge reports the OS unit or SCM state rather than gRPC readiness, so it has to agree with
// TestServiceRunning above: on a host where the service is up, "running" is the state that is set.
//
// The rest are asserted to be 0 because the one-hot is what makes the metric readable downstream.
// COAT drops zero series, so a payload carries only the state that is set, and a second series at 1
// would be indistinguishable from a host genuinely in two states.
func (s *baseProcmgrSuite) TestDaemonServiceStateTelemetry() {
	// The COAT reporter refreshes on its own cadence rather than per diagnose call, so the first
	// snapshot after install can predate the running service.
	require.EventuallyWithT(s.T(), func(ct *assert.CollectT) {
		output := s.Env().Agent.Client.Diagnose(agentclient.WithArgs([]string{"show-metadata", "agent-full-telemetry"}))
		assert.True(ct, telemetryGaugeIsTrue(output, daemonServiceStateMetric, map[string]string{
			"state": "running",
		}), "daemon service state should be running while the service is up: %s", output)

		for _, state := range daemonServiceStates[1:] {
			assert.False(ct, telemetryGaugeIsTrue(output, daemonServiceStateMetric, map[string]string{
				"state": state,
			}), "only one state may be set, but %q is also 1: %s", state, output)
		}
	}, 7*time.Minute, 10*time.Second)
}

// processStateMetric is the COAT one-hot for each catalog process supervised by
// dd-procmgrd. Tags are process (processes.d name) and state (lowercase procmgr state).
const processStateMetric = "runtime__procmgr_process_state"

// skippedCatalogProcessName is a migratable catalog entry the smoke suites pin in
// Skipped via a missing condition_path_exists. Arbitrary processes.d names never
// appear on this gauge.
const skippedCatalogProcessName = "datadog-agent-par-control"

func skippedCatalogProcessYAML(command, conditionPath string) string {
	return fmt.Sprintf(`command: %s
condition_path_exists: %s
auto_start: true
restart: never
description: catalog process held in Skipped for COAT process_state
`, command, conditionPath)
}

// TestSkippedProcessStateTelemetry checks that a catalog process in Skipped is
// reported on runtime.procmgr_process_state with state=skipped.
//
// COAT gauges are dumped by diagnose show-metadata agent-full-telemetry, which
// is the same path TestDaemonServiceStateTelemetry and the fleet installer
// assertions use. They are not in the telemetry-check allowlist, so they never
// show up as fakeintake metric payloads.
func (s *baseProcmgrSuite) TestSkippedProcessStateTelemetry() {
	s.requireCLI()
	require.EventuallyWithT(s.T(), func(ct *assert.CollectT) {
		out := s.Env().RemoteHost.MustExecuteOn(ct, s.platform.cliCmd("list"))
		assertTableRow(ct, out, skippedCatalogProcessName, map[string]string{
			"STATE": "Skipped",
			"PID":   "-",
		})
	}, 30*time.Second, 2*time.Second)

	require.EventuallyWithT(s.T(), func(ct *assert.CollectT) {
		output := s.Env().Agent.Client.Diagnose(agentclient.WithArgs([]string{"show-metadata", "agent-full-telemetry"}))
		assert.True(ct, telemetryGaugeIsTrue(output, processStateMetric, map[string]string{
			"process": skippedCatalogProcessName,
			"state":   "skipped",
		}), "catalog process in Skipped should set process_state skipped=1: %s", output)
		assert.False(ct, telemetryGaugeIsTrue(output, processStateMetric, map[string]string{
			"process": skippedCatalogProcessName,
			"state":   "running",
		}), "skipped catalog process must not also report running=1: %s", output)
	}, 7*time.Minute, 10*time.Second)
}

func (s *baseProcmgrSuite) TestCLIStatus() {
	s.requireCLI()
	require.EventuallyWithT(s.T(), func(ct *assert.CollectT) {
		out := s.Env().RemoteHost.MustExecuteOn(ct, s.platform.cliCmd("status"))
		assertHasField(ct, out, "Version")
		assertHasField(ct, out, "Uptime")
	}, 30*time.Second, 2*time.Second)
}

func (s *baseProcmgrSuite) TestCLIListShowsConfiguredProcess() {
	s.requireCLI()
	require.EventuallyWithT(s.T(), func(ct *assert.CollectT) {
		out := s.Env().RemoteHost.MustExecuteOn(ct, s.platform.cliCmd("list"))
		assertTableRow(ct, out, "test-sleep", map[string]string{
			"STATE":   "Running",
			"COMMAND": s.platform.sleepCommand,
		})
	}, 30*time.Second, 2*time.Second)
}

func (s *baseProcmgrSuite) TestCLIDescribe() {
	s.requireCLI()
	require.EventuallyWithT(s.T(), func(ct *assert.CollectT) {
		out := s.Env().RemoteHost.MustExecuteOn(ct, s.platform.cliCmd("describe test-sleep"))
		assertField(ct, out, "Name", "test-sleep")
		assertField(ct, out, "State", "Running")
		assertField(ct, out, "Command", s.platform.sleepCommand)
	}, 30*time.Second, 2*time.Second)
}

func (s *baseProcmgrSuite) TestConditionPathExistsSkipsMissingBinary() {
	s.requireCLI()
	require.EventuallyWithT(s.T(), func(ct *assert.CollectT) {
		out := s.Env().RemoteHost.MustExecuteOn(ct, s.platform.cliCmd("list"))
		assertTableRow(ct, out, "missing-binary", map[string]string{
			"STATE": "Skipped",
			"PID":   "-",
		})
	}, 30*time.Second, 2*time.Second)
}

// TestCLIStopStartThenKillRestarts verifies that after an explicit stop/start
// cycle, an external kill still triggers the configured restart policy. A bug
// in dd-procmgrd left stop_requested set after handle_stop, so the next crash
// was treated as intentional and on-failure/always restart did not run.
func (s *baseProcmgrSuite) TestCLIStopStartThenKillRestarts() {
	s.requireCLI()
	const procName = "test-sleep"

	require.EventuallyWithT(s.T(), func(ct *assert.CollectT) {
		out := s.Env().RemoteHost.MustExecuteOn(ct, s.platform.cliCmd("list"))
		assertTableRow(ct, out, procName, map[string]string{"STATE": "Running"})
	}, 30*time.Second, 2*time.Second)

	// Held to a duration, not just an outcome. On Windows the fixture ignores
	// the graceful stop, so this exercises the escalation: the daemon has to
	// give up after stop_timeout and force-kill. A daemon that waits forever
	// on a child that will never exit on its own fails here.
	stopTook := s.retryCLIAction("stop", procName, "is not running")
	assert.Less(s.T(), stopTook, stopShouldTakeLessThan,
		"stop took %s: the daemon did not escalate to a force kill after stop_timeout", stopTook)

	s.retryCLIAction("start", procName, "is already running")

	var pidBeforeKill uint64
	require.EventuallyWithT(s.T(), func(ct *assert.CollectT) {
		out := s.Env().RemoteHost.MustExecuteOn(ct, s.platform.cliCmd("describe "+procName))
		assertField(ct, out, "State", "Running")
		pidStr := fieldValue(out, "PID")
		require.NotEmpty(ct, pidStr)
		require.NotEqual(ct, "-", pidStr)
		var err error
		pidBeforeKill, err = strconv.ParseUint(pidStr, 10, 32)
		require.NoError(ct, err)
	}, 30*time.Second, 2*time.Second)

	s.Env().RemoteHost.MustExecute(s.platform.killPIDCmd(uint32(pidBeforeKill)))

	require.EventuallyWithT(s.T(), func(ct *assert.CollectT) {
		out := s.Env().RemoteHost.MustExecuteOn(ct, s.platform.cliCmd("list"))
		assertTableRow(ct, out, procName, map[string]string{"STATE": "Running"})
		desc := s.Env().RemoteHost.MustExecuteOn(ct, s.platform.cliCmd("describe "+procName))
		pidAfter := fieldValue(desc, "PID")
		require.NotEmpty(ct, pidAfter)
		require.NotEqual(ct, "-", pidAfter)
		assert.NotEqual(ct, strconv.FormatUint(pidBeforeKill, 10), pidAfter, "PID should change after crash restart")
		restarts := fieldValue(desc, "Restarts")
		require.NotEmpty(ct, restarts)
		restartCount, err := strconv.ParseUint(restarts, 10, 32)
		require.NoError(ct, err)
		assert.GreaterOrEqual(ct, restartCount, uint64(1), "restart count should reflect crash restart")
	}, 30*time.Second, 2*time.Second)
}

const agentServiceRunningMetric = "runtime__agent_service_running"

// agentServiceSupervisors are the supervisor tags on agent_service_running. The gauge is one-hot:
// exactly one supervisor series is set to 1 for a given service.
var agentServiceSupervisors = []string{"procmgr", "systemd", "windows_service", "s6"}

// assertAgentServiceRunningExclusive checks the service is up under wantSupervisor and that no
// other supervisor series is 1 for that service (exclusive one-hot; COAT drops zeros).
func assertAgentServiceRunningExclusive(ct *assert.CollectT, output, serviceID, wantSupervisor string) {
	assert.True(ct, telemetryGaugeIsTrue(output, agentServiceRunningMetric, map[string]string{
		"service": serviceID, "supervisor": wantSupervisor,
	}), "agent_service_running should be 1 for service=%s supervisor=%s: %s", serviceID, wantSupervisor, output)
	for _, supervisor := range agentServiceSupervisors {
		if supervisor == wantSupervisor {
			continue
		}
		assert.False(ct, telemetryGaugeIsTrue(output, agentServiceRunningMetric, map[string]string{
			"service": serviceID, "supervisor": supervisor,
		}), "only one supervisor may be set for %s, but %q is also 1: %s", serviceID, supervisor, output)
	}
}

// ---------------------------------------------------------------------------
// CLI output parsing helpers
// ---------------------------------------------------------------------------

func fieldValue(output, label string) string {
	needle := label + ":"
	for line := range strings.SplitSeq(output, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, needle) {
			return strings.TrimSpace(trimmed[len(needle):])
		}
	}
	return ""
}

func assertField(t assert.TestingT, output, label, expected string) {
	needle := label + ":"
	for line := range strings.SplitSeq(output, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, needle) {
			actual := strings.TrimSpace(trimmed[len(needle):])
			assert.Equal(t, expected, actual, "field %q", label)
			return
		}
	}
	assert.Fail(t, fmt.Sprintf("field %q not found in output:\n%s", label, output))
}

func assertHasField(t assert.TestingT, output, label string) {
	needle := label + ":"
	for line := range strings.SplitSeq(output, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), needle) {
			return
		}
	}
	assert.Fail(t, fmt.Sprintf("field %q not found in output:\n%s", label, output))
}

func assertTableRow(t assert.TestingT, output, rowName string, expected map[string]string) {
	lines := strings.Split(strings.TrimRight(output, "\n"), "\n")
	if !assert.GreaterOrEqual(t, len(lines), 2, "list output should have header + at least one row") {
		return
	}
	header := lines[0]
	columns := parseTableColumns(header)

	for _, line := range lines[1:] {
		name := extractColumn(line, 0, columns)
		if name != rowName {
			continue
		}
		for col, want := range expected {
			idx := -1
			for i, c := range columns {
				if c.name == col {
					idx = i
					break
				}
			}
			if !assert.NotEqual(t, -1, idx, "column %q not in header: %s", col, header) {
				continue
			}
			got := extractColumn(line, idx, columns)
			assert.Equal(t, want, got, "row %q column %q", rowName, col)
		}
		return
	}
	assert.Fail(t, fmt.Sprintf("row %q not found in table output:\n%s", rowName, output))
}

type tableColumn struct {
	name  string
	start int
}

func parseTableColumns(header string) []tableColumn {
	var cols []tableColumn
	i := 0
	for i < len(header) {
		for i < len(header) && header[i] == ' ' {
			i++
		}
		if i >= len(header) {
			break
		}
		start := i
		for i < len(header) {
			if header[i] == ' ' {
				j := i
				for j < len(header) && header[j] == ' ' {
					j++
				}
				if j >= len(header) || (j-i >= 2) {
					break
				}
				i = j
			} else {
				i++
			}
		}
		cols = append(cols, tableColumn{name: header[start:i], start: start})
	}
	return cols
}

func extractColumn(line string, idx int, columns []tableColumn) string {
	if idx >= len(columns) {
		return ""
	}
	start := columns[idx].start
	end := len(line)
	if idx+1 < len(columns) {
		end = columns[idx+1].start
	}
	if start >= len(line) {
		return ""
	}
	if end > len(line) {
		end = len(line)
	}
	return strings.TrimSpace(line[start:end])
}

// telemetryGaugeIsTrue reports whether "show-metadata agent-full-telemetry" carries metric set to 1
// with every label in labels. That payload is unfiltered, so a gauge the reporter emitted at 0 is
// present as a line valued 0 and is correctly reported as not set here.
func telemetryGaugeIsTrue(output, metric string, labels map[string]string) bool {
	for line := range strings.SplitSeq(output, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, metric) {
			continue
		}

		fields := strings.Fields(line)
		if len(fields) < 2 || (fields[len(fields)-1] != "1" && fields[len(fields)-1] != "1.0") {
			continue
		}

		allLabelsMatch := true
		for key, value := range labels {
			if !strings.Contains(line, key+`="`+value+`"`) {
				allLabelsMatch = false
				break
			}
		}
		if allLabelsMatch {
			return true
		}
	}
	return false
}
