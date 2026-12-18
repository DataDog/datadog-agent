// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build python

package integrations

import (
	"archive/zip"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	installertelemetry "github.com/DataDog/datadog-agent/pkg/fleet/installer/telemetry"
	"github.com/DataDog/datadog-agent/pkg/util/log/errortracking"
)

// fakeAgentTelemetry records the install events sent through it, after unblock is closed if set.
type fakeAgentTelemetry struct {
	events  [][]byte
	unblock chan struct{}
}

func (f *fakeAgentTelemetry) SendEvent(eventType string, eventPayload []byte) error {
	if f.unblock != nil {
		<-f.unblock
	}
	if eventType == installEventName {
		f.events = append(f.events, eventPayload)
	}
	return nil
}

func (f *fakeAgentTelemetry) SubmitErrorLog(errortracking.ErrorLog) {}

func (f *fakeAgentTelemetry) StartStartupSpan(string) (*installertelemetry.Span, context.Context) {
	return &installertelemetry.Span{}, context.Background()
}

// The payload's field names are the contract with the ddcoat dashboards and monitors.
func TestInstallEventPayload(t *testing.T) {
	full := installEvent{
		SchemaVersion: 1, IntegrationName: "datadog-acme", IntegrationVersion: "1.2.0", IntegrationSource: "extras",
		Result: "failure", Severity: "critical", FailedStep: "download", ErrorCategory: "integrity",
		InstallType: "upgrade", PreviousIntegrationVersion: "1.1.0", DurationMs: 5000,
		Download: &downloadSummary{
			ReportVersion: 1, DownloaderVersion: "9.5.0", WheelPath: "/wheels/datadog-acme/datadog_acme-1.2.0-py3-none-any.whl", DurationMs: 3000,
			V2: &repositoryAttempt{Result: "failure", ExceptionClass: "DigestMismatch", DurationMs: ptr(int64(0))},
			V1: &repositoryAttempt{Result: "skipped"},
		},
	}
	payload, err := json.Marshal(full)
	require.NoError(t, err)
	assert.JSONEq(t, `{"schema_version": 1, "integration_name": "datadog-acme", "integration_version": "1.2.0",
		"integration_source": "extras", "result": "failure", "severity": "critical", "failed_step": "download",
		"error_category": "integrity", "unsafe_disable_verification": false, "install_type": "upgrade",
		"previous_integration_version": "1.1.0", "duration_ms": 5000,
		"download": {"report_version": 1, "downloader_version": "9.5.0",
			"wheel_path": "/wheels/datadog-acme/datadog_acme-1.2.0-py3-none-any.whl", "duration_ms": 3000,
			"v2": {"result": "failure", "exception_class": "DigestMismatch", "duration_ms": 0}, "v1": {"result": "skipped"}}}`,
		string(payload))

	// The fields that are set only on failure or once known are left out of a bare success.
	payload, err = json.Marshal(installEvent{SchemaVersion: 1, IntegrationSource: "core", Result: "success"})
	require.NoError(t, err)
	assert.JSONEq(t, `{"schema_version": 1, "integration_source": "core", "result": "success",
		"unsafe_disable_verification": false, "duration_ms": 0}`, string(payload))
}

// Monitors alert on severity:critical and exclude severity:minor, so a category may only be minor
// when the cause is certainly the customer's, and critical when it is certainly ours. The downloader
// may only report the download categories it knows.
func TestErrorCategories(t *testing.T) {
	minor := []string{"invalid_arguments", "not_datadog_package", "base_package_refused", "user_not_allowed",
		"version_below_shipped", "local_wheel_unreadable", "config_move_failed"}
	critical := []string{"metadata", "verification", "integrity"}
	downloader := []string{"not_found", "network", "integrity", "metadata", "verification"}
	for category, info := range errorCategories {
		expected := "unknown"
		if slices.Contains(minor, category) {
			expected = "minor"
		} else if slices.Contains(critical, category) {
			expected = "critical"
		}
		assert.Equal(t, expected, info.severity, category)
		assert.Equal(t, slices.Contains(downloader, category), info.downloader, category)
	}
	assert.Len(t, errorCategories, 19)
}

func TestBaseIncompatibilityCategory(t *testing.T) {
	tests := map[string]string{
		"Name: datadog-acme\nRequires-Dist: requests\n":                    "not_agent_check",
		"Name: datadog-acme\nRequires-Dist: datadog-checks-base>=99.0.0\n": "base_version_incompatible",
		"": "wheel_unreadable",
	}
	for metadata, expected := range tests {
		wheel := filepath.Join(t.TempDir(), "datadog_acme-1.0.0-py3-none-any.whl")
		if metadata != "" {
			writeWheel(t, wheel, metadata)
		} else {
			require.NoError(t, os.WriteFile(wheel, []byte("not a zip"), 0o600))
		}
		assert.Equal(t, expected, baseIncompatibilityCategory(wheel))
	}
}

// Pins the contract with the downloader's --result-file, including a downloader older than the
// Agent, possible with --use-sys-python, that rejects the option the way argparse does.
func TestDownloadWheelReport(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake downloader is a shell script")
	}
	tests := []struct {
		name string
		// onResultFile runs when the downloader is given --result-file, with the path in $2.
		onResultFile string
		expected     downloaderReport
		fails        bool
		// category is the one of a failed download.
		category string
	}{
		{
			name: "report",
			onResultFile: `echo '{"report_version": 1, "downloader_version": "9.5.0", "wheel_path": "/w.whl",
				"v2": {"result": "failure", "exception_class": "TargetNotFoundError", "duration_ms": 120},
				"v1": {"result": "success", "duration_ms": 900}}' > "$2"`,
			expected: downloaderReport{downloadSummary{ReportVersion: 1, DownloaderVersion: "9.5.0", WheelPath: "/w.whl",
				V2: &repositoryAttempt{Result: "failure", ExceptionClass: "TargetNotFoundError", DurationMs: ptr(int64(120))},
				V1: &repositoryAttempt{Result: "success", DurationMs: ptr(int64(900))},
			}, ""},
			category: "other",
		},
		{name: "no report", onResultFile: ":", category: "downloader_no_result"},
		{name: "malformed report", onResultFile: `echo '{"v2": ' > "$2"`, category: "downloader_no_result"},
		{name: "empty object", onResultFile: `echo '{}' > "$2"`, category: "downloader_no_result"},
		{name: "null", onResultFile: `echo null > "$2"`, category: "downloader_no_result"},
		{name: "report without a version", onResultFile: `echo '{"v2": {"result": "success"}}' > "$2"`, category: "downloader_no_result"},
		{name: "option rejected", onResultFile: `echo "error: unrecognized arguments: --result-file" >&2; exit 2`, category: "downloader_no_result"},
		{
			name:         "exit code 2 after a report",
			onResultFile: `echo '{"downloader_version": "9.5.0", "error_category": "network"}' > "$2"; exit 2`,
			expected:     downloaderReport{downloadSummary{DownloaderVersion: "9.5.0"}, "network"},
			fails:        true,
			category:     "network",
		},
		{
			name:         "category of another step",
			onResultFile: `echo '{"downloader_version": "9.5.0", "error_category": "invalid_arguments"}' > "$2"; exit 1`,
			expected:     downloaderReport{downloadSummary{DownloaderVersion: "9.5.0"}, "invalid_arguments"},
			fails:        true,
			category:     "other",
		},
		{name: "another exit code", onResultFile: "exit 1", fails: true, category: "downloader_no_result"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			wheel := installFakePython(t, `
while [ $# -gt 0 ]; do
  if [ "$1" = "--result-file" ]; then
    `+tt.onResultFile+`
  fi
  shift
done
echo "$WHEEL"
`)

			path, report, err := downloadWheel(&cliParams{}, "datadog-postgres", "18.0.0", "core")

			if tt.fails {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				assert.Equal(t, wheel, path)
			}
			assert.Equal(t, tt.expected, report)
			assert.Equal(t, tt.category, downloadCategory(report))
			assert.NotEmpty(t, errorCategories[tt.category].severity, "the event must report a severity")
		})
	}
}

// installFakePython makes the Agent's Python a shell script with the given body, run with WHEEL set
// to the path of an existing wheel, which it returns.
func installFakePython(t *testing.T, body string) string {
	oldLocateAgent, oldRootDir := locateAgent, rootDir
	t.Cleanup(func() { locateAgent, rootDir = oldLocateAgent, oldRootDir })
	dir := t.TempDir()
	rootDir = dir
	locateAgent = func() error { return nil }
	wheel := filepath.Join(dir, "datadog_postgres-18.0.0-py3-none-any.whl")
	require.NoError(t, os.WriteFile(wheel, nil, 0o600))
	fakePython := filepath.Join(dir, getRelPyPath())
	require.NoError(t, os.MkdirAll(filepath.Dir(fakePython), 0o755))
	require.NoError(t, os.WriteFile(fakePython, []byte("#!/bin/sh\nWHEEL='"+wheel+"'\n"+body), 0o755))
	return wheel
}

// An unreachable intake must never hold the install for longer than the send budget.
func TestSendInstallEventGivesUpAfterTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		atel := &fakeAgentTelemetry{unblock: make(chan struct{})}
		defer close(atel.unblock)

		start := time.Now()
		sendInstallEvent(atel, installEvent{})

		assert.Equal(t, 3*time.Second, time.Since(start))
	})
}

// Each install sends one event, which reports only the names and versions that can't carry what
// the customer typed, such as a path, and never the name of a local wheel.
func TestInstallSendsOneEvent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake Python is a shell script")
	}
	if runtime.GOOS == "darwin" && os.Geteuid() != 0 {
		t.Skip("on macOS, the command only runs as root")
	}
	notACheck := filepath.Join(t.TempDir(), "datadog_acme-1.0.0-py3-none-any.whl")
	writeWheel(t, notACheck, "Name: datadog-acme\nRequires-Dist: requests\n")
	// Outside an Agent installation, the install stops at validate when it looks up the installed
	// version with the Agent's Python or, once found, the versions shipped with the Agent.
	stopped := func(ev installEvent) installEvent {
		ev.SchemaVersion, ev.Result, ev.FailedStep, ev.ErrorCategory, ev.Severity = 1, "failure", "validate", "environment_error", "unknown"
		return ev
	}
	tests := []struct {
		params   cliParams
		python   string
		expected installEvent
	}{
		{cliParams{args: []string{"/home/alice/datadog-private==1.2.3"}}, "exit 1",
			stopped(installEvent{IntegrationSource: "core", IntegrationVersion: "1.2.3"})},
		{cliParams{args: []string{"datadog-acme==1.2.3-rc.foo"}, thirdParty: true}, ":",
			stopped(installEvent{IntegrationSource: "extras", IntegrationName: "datadog-acme", InstallType: "new"})},
		{cliParams{args: []string{"datadog-acme==1.2.3-beta.2"}}, "echo 1.0.0",
			stopped(installEvent{IntegrationSource: "core", IntegrationName: "datadog-acme", IntegrationVersion: "1.2.3b2", InstallType: "upgrade", PreviousIntegrationVersion: "1.0.0"})},
		{cliParams{args: []string{"datadog-acme==1.2.3"}}, "echo 2.0.0",
			stopped(installEvent{IntegrationSource: "core", IntegrationName: "datadog-acme", IntegrationVersion: "1.2.3", InstallType: "downgrade", PreviousIntegrationVersion: "2.0.0"})},
		{cliParams{args: []string{"datadog-acme==1.2.3"}}, "echo 1.2.3",
			installEvent{SchemaVersion: 1, IntegrationSource: "core", Result: "success", IntegrationName: "datadog-acme", IntegrationVersion: "1.2.3", InstallType: "unchanged", PreviousIntegrationVersion: "1.2.3"}},
		{cliParams{args: []string{notACheck}, localWheel: true}, "",
			installEvent{SchemaVersion: 1, IntegrationSource: "local", Result: "failure", FailedStep: "compatibility", ErrorCategory: "not_agent_check", Severity: "minor"}},
	}
	for _, tt := range tests {
		t.Run(tt.params.args[0]+" "+tt.python, func(t *testing.T) {
			installFakePython(t, tt.python)
			atel := &fakeAgentTelemetry{}
			tt.params.allowRoot = true

			err := install(&tt.params, nil, atel)

			assert.Equal(t, tt.expected.Result == "failure", err != nil)
			require.Len(t, atel.events, 1)
			var ev installEvent
			require.NoError(t, json.Unmarshal(atel.events[0], &ev))
			ev.DurationMs = 0
			assert.Equal(t, tt.expected, ev)
		})
	}
}

func writeWheel(t *testing.T, path, metadata string) {
	f, err := os.Create(path)
	require.NoError(t, err)
	defer f.Close()
	w := zip.NewWriter(f)
	m, err := w.Create("datadog_acme-1.0.0.dist-info/METADATA")
	require.NoError(t, err)
	_, err = m.Write([]byte(metadata))
	require.NoError(t, err)
	require.NoError(t, w.Close())
}

func ptr[T any](v T) *T {
	return &v
}
