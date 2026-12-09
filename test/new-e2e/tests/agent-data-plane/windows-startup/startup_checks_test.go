// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package windowsstartup

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/components"
	windowsagent "github.com/DataDog/datadog-agent/test/new-e2e/tests/windows/common/agent"
)

const (
	// adpProcessName is the dd-procmgr name of ADP, from the datadog-agent-data-plane.yaml processes.d file.
	adpProcessName = "datadog-agent-data-plane"

	// procmgrServiceName is the Windows service that runs dd-procmgrd. It is DEMAND_START, and the Core Agent starts
	// it when process_manager.enabled is true, which is the default.
	procmgrServiceName = "dd-procmgr-service"

	// adpConfig enables ADP in datadog.yaml. dd-procmgr starts ADP only when data_plane.enabled is true.
	adpConfig = "data_plane.enabled: true"

	// startTimeout is how long ADP has to reach Running after dd-procmgr starts.
	startTimeout = 5 * time.Minute

	// holdFor is how long ADP must stay Running as one process. ADP connects to the Core Agent over TLS 1.3 IPC
	// within seconds of starting, so a TLS failure shows well inside this window. It is also longer than the
	// roughly 60 second restart loop reported on Windows Server 2016, so the loop cannot hide between two polls.
	holdFor = 3 * time.Minute

	// holdTimeout is the deadline to reach a complete hold, not the length of it.
	holdTimeout = holdFor + 2*time.Minute

	pollInterval = 5 * time.Second
)

// stackNameFor returns a Pulumi stack name for a parallel subtest. Parallel subtests share the parent test's name, so
// each needs its own stack.
func stackNameFor(t *testing.T) string {
	return regexp.MustCompile("[^a-zA-Z0-9]+").ReplaceAllString(t.Name(), "_")
}

// startupHost runs the ADP startup checks on one Windows host. The suites differ only in how they provision the host.
type startupHost struct {
	host *components.RemoteHost

	// procmgrCLI is the path to dd-procmgr.exe. newStartupHost resolves it on the test goroutine, so that polling
	// callbacks, which run on worker goroutines, never have to call require.
	procmgrCLI string
}

// newStartupHost finds dd-procmgr.exe on host and waits for the Core Agent to start dd-procmgr-service.
func newStartupHost(t *testing.T, host *components.RemoteHost) *startupHost {
	installPath, err := windowsagent.GetInstallPathFromRegistry(host)
	require.NoError(t, err)
	h := &startupHost{
		host:       host,
		procmgrCLI: strings.TrimRight(installPath, `\`) + `\bin\agent\dd-procmgr.exe`,
	}

	// The test must not skip when dd-procmgr is missing: a skip reports as a pass, which would hide a crash loop.
	exists, err := host.FileExists(h.procmgrCLI)
	require.NoError(t, err)
	require.True(t, exists, "dd-procmgr CLI should be installed at %s", h.procmgrCLI)

	// The Core Agent starts dd-procmgr-service. The test must not start it: that would hide a Core Agent that
	// fails to, and ADP would then pass here but never start on a customer host.
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		out, err := host.Execute(fmt.Sprintf(`(Get-Service '%s').Status`, procmgrServiceName))
		if !assert.NoError(ct, err) {
			return
		}
		assert.Equal(ct, "Running", strings.TrimSpace(out), "the Core Agent should start %s", procmgrServiceName)
	}, time.Minute, 2*time.Second)

	return h
}

// requireADPStaysUp requires ADP to reach Running and then to hold one PID, with an unchanged restart count, for
// holdFor. On failure it logs diagnostics, because the host is destroyed when the suite ends.
func (h *startupHost) requireADPStaysUp(t *testing.T) {
	defer func() {
		if t.Failed() {
			h.dumpDiagnostics(t)
		}
	}()

	// Phase 1: ADP reaches Running.
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		detail, ok := h.describeADP(ct)
		if !ok {
			return
		}
		assert.Equal(ct, "Running", detail.state(), "%s should be Running", adpProcessName)
	}, startTimeout, pollInterval, "%s never reached Running", adpProcessName)

	// Phase 2: ADP stays Running as the same process with no new restarts. Any change resets the hold. A crash
	// loop changes the PID or the restart count, or shows a state other than Running, at least once per restart.
	var (
		held      *procmgrDetail
		heldSince time.Time
	)
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		detail, ok := h.describeADP(ct)
		if !ok ||
			!assert.Equal(ct, "Running", detail.state(), "%s should stay Running", adpProcessName) ||
			!assert.NotZero(ct, *detail.PID, "a Running process should have a PID") {
			held, heldSince = nil, time.Time{}
			return
		}

		now := time.Now()
		if held == nil || *detail.PID != *held.PID || *detail.RestartCount != *held.RestartCount {
			if held != nil {
				t.Logf("%s changed from PID %d (restarts %d) to PID %d (restarts %d)",
					adpProcessName, *held.PID, *held.RestartCount, *detail.PID, *detail.RestartCount)
			}
			held, heldSince = &detail, now
		}

		// A tick that records no failure ends the wait, so the hold has to be an assertion.
		assert.GreaterOrEqual(ct, now.Sub(heldSince), holdFor,
			"%s has held PID %d for %s, needs %s", adpProcessName, *held.PID, now.Sub(heldSince).Round(time.Second), holdFor)
	}, holdTimeout, pollInterval, "%s did not stay up as one process for %s", adpProcessName, holdFor)
}

// procmgrDetail holds the fields of `dd-procmgr describe --json` that the test reads. The fields are pointers so
// that a missing field is an error rather than a zero value, which would look stable on every poll.
type procmgrDetail struct {
	State        *string `json:"state"`
	PID          *uint32 `json:"pid"`
	RestartCount *uint64 `json:"restart_count"`
}

func (d procmgrDetail) state() string {
	if d.State == nil {
		return ""
	}
	return *d.State
}

// describeADP returns ADP's dd-procmgr detail. It records a failure on ct, and returns false, when the command
// fails, its output is not JSON, or a field the test reads is missing.
func (h *startupHost) describeADP(ct *assert.CollectT) (procmgrDetail, bool) {
	var detail procmgrDetail
	out, err := h.host.Execute(fmt.Sprintf(`& '%s' describe --json %s`, h.procmgrCLI, adpProcessName))
	if !assert.NoError(ct, err, "dd-procmgr describe %s", adpProcessName) ||
		!assert.NoError(ct, json.Unmarshal([]byte(out), &detail), "dd-procmgr describe output should be JSON: %s", out) {
		return detail, false
	}
	ok := assert.NotNil(ct, detail.State, "describe output should have state: %s", out)
	ok = assert.NotNil(ct, detail.PID, "describe output should have pid: %s", out) && ok
	ok = assert.NotNil(ct, detail.RestartCount, "describe output should have restart_count: %s", out) && ok
	return detail, ok
}

// dumpDiagnostics logs what is needed to tell a crash loop from other failures. Best-effort: each step logs its own
// error.
func (h *startupHost) dumpDiagnostics(t *testing.T) {
	h.logCommand(t, "dd-procmgr describe", fmt.Sprintf(`& '%s' describe %s`, h.procmgrCLI, adpProcessName))
	h.logCommand(t, "OS version", `(Get-CimInstance Win32_OperatingSystem | Select-Object Caption, Version | Format-List | Out-String).Trim()`)

	configRoot, err := windowsagent.GetConfigRootFromRegistry(h.host)
	if err != nil {
		t.Logf("could not read ConfigRoot from the registry: %v", err)
		return
	}
	logDir := strings.TrimRight(configRoot, `\`) + `\logs`

	// The panic message goes to stderr, not to the ADP log, so also print the dd-procmgr logs that capture
	// child output.
	h.logCommand(t, "log files", fmt.Sprintf(`Get-ChildItem -LiteralPath '%s' -Filter *.log | Format-Table Name, Length, LastWriteTime | Out-String`, logDir))
	h.logCommand(t, "panic lines", fmt.Sprintf(`Select-String -Path '%s\*.log' -Pattern 'panicked' | Select-Object -Last 20 | Out-String`, logDir))
	h.logCommand(t, "agent-data-plane.log", fmt.Sprintf(`Get-Content -LiteralPath '%s\agent-data-plane.log' -Tail 50 -ErrorAction SilentlyContinue | Out-String`, logDir))
	h.logCommand(t, "procmgr logs", fmt.Sprintf(`Get-ChildItem -LiteralPath '%s' -Filter '*procmgr*.log' | ForEach-Object { "== $($_.Name)"; Get-Content -LiteralPath $_.FullName -Tail 50 } | Out-String`, logDir))
}

func (h *startupHost) logCommand(t *testing.T, label, command string) {
	out, err := h.host.Execute(command)
	if err != nil {
		t.Logf("%s: %v", label, err)
		return
	}
	t.Logf("%s:\n%s", label, strings.TrimSpace(out))
}
