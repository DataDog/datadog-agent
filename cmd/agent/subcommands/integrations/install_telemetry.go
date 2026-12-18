// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build python

package integrations

import (
	"encoding/json"
	"os"
	"regexp"
	"time"

	agenttelemetry "github.com/DataDog/datadog-agent/comp/core/agenttelemetry/def"
)

// installEventName is registered in comp/core/agenttelemetry/impl/defaultProfiles.yaml.
const installEventName = "integration-install"

// errorCategories lists every error category with its severity: minor when the cause is
// certainly the customer's, critical when it is certainly ours, unknown otherwise. The downloader
// may report only the categories marked downloader; any other it reports is other.
var errorCategories = map[string]struct {
	severity   string
	downloader bool
}{
	"invalid_arguments":         {"minor", false},
	"not_datadog_package":       {"minor", false},
	"base_package_refused":      {"minor", false},
	"user_not_allowed":          {"minor", false},
	"version_below_shipped":     {"minor", false},
	"local_wheel_unreadable":    {"minor", false},
	"environment_error":         {"unknown", false},
	"not_found":                 {"unknown", true},
	"network":                   {"unknown", true},
	"integrity":                 {"critical", true},
	"metadata":                  {"critical", true},
	"verification":              {"critical", true},
	"downloader_no_result":      {"unknown", false},
	"not_agent_check":           {"unknown", false},
	"base_version_incompatible": {"unknown", false},
	"wheel_unreadable":          {"unknown", false},
	"pip_failed":                {"unknown", false},
	"config_move_failed":        {"minor", false},
	"other":                     {"unknown", false},
}

// The install arguments are only loosely validated, so the event reports a name or version only
// when it is in a form that can't carry anything else, such as a path.
var (
	reportableNameRe    = regexp.MustCompile(`^datadog-[a-z0-9]+(-[a-z0-9]+)*$`)
	reportableVersionRe = regexp.MustCompile(`^\d+\.\d+\.\d+((a|b|rc)\d+)?$`)
)

// installEvent is the payload of the integration-install Agent telemetry event. Every field is an
// integration name and version, a path within one of our repositories, a duration, or a value from
// a fixed set: it must never carry error messages, host paths, or command output, which can contain
// customer data. schema_version is increased only on breaking changes.
type installEvent struct {
	SchemaVersion              int    `json:"schema_version"`
	IntegrationName            string `json:"integration_name,omitempty"`
	IntegrationVersion         string `json:"integration_version,omitempty"`
	IntegrationSource          string `json:"integration_source"`
	Result                     string `json:"result"`
	Severity                   string `json:"severity,omitempty"`
	FailedStep                 string `json:"failed_step,omitempty"`
	ErrorCategory              string `json:"error_category,omitempty"`
	UnsafeDisableVerification  bool   `json:"unsafe_disable_verification"`
	InstallType                string `json:"install_type,omitempty"`
	PreviousIntegrationVersion string `json:"previous_integration_version,omitempty"`
	DurationMs                 int64  `json:"duration_ms"`
	// Download is set once the download step starts.
	Download *downloadSummary `json:"download,omitempty"`

	// step is the step that is running, reported as the failed step.
	step string
}

// downloadSummary is what happened in the download step, as reported by the downloader.
type downloadSummary struct {
	ReportVersion     int                `json:"report_version,omitempty"`
	DownloaderVersion string             `json:"downloader_version,omitempty"`
	WheelPath         string             `json:"wheel_path,omitempty"`
	DurationMs        int64              `json:"duration_ms"`
	V2                *repositoryAttempt `json:"v2,omitempty"`
	V1                *repositoryAttempt `json:"v1,omitempty"`
}

// repositoryAttempt is the result on one wheel repository: success, failure, or skipped.
type repositoryAttempt struct {
	Result         string `json:"result"`
	ExceptionClass string `json:"exception_class,omitempty"`
	DurationMs     *int64 `json:"duration_ms,omitempty"`
}

// downloaderReport is what the downloader writes to the file given with --result-file. Its zero
// value means that the downloader wrote no report.
type downloaderReport struct {
	downloadSummary
	ErrorCategory string `json:"error_category"`
}

// categorizedError is an install error with the category and severity that the event reports.
type categorizedError struct {
	error
	category, severity string
}

func withCategory(category string, err error) error {
	return &categorizedError{err, category, errorCategories[category].severity}
}

// sendInstallEvent sends the event best effort, waiting for at most 3 seconds so that a slow or
// unreachable intake never holds the command for longer.
func sendInstallEvent(atel agenttelemetry.Component, ev installEvent) {
	payload, _ := json.Marshal(ev)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = atel.SendEvent(installEventName, payload)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
	}
}

// readDownloaderReport returns the report written by the downloader, or the zero report if the file
// is missing, malformed, or not written by the downloader, such as {} or null.
func readDownloaderReport(path string) downloaderReport {
	var report downloaderReport
	data, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(data, &report) != nil || report.DownloaderVersion == "" {
		return downloaderReport{}
	}
	return report
}

// downloadCategory returns the category of a failed download. Only the download categories are
// accepted from the downloader, which can be upgraded separately.
func downloadCategory(report downloaderReport) string {
	switch {
	case report.DownloaderVersion == "":
		return "downloader_no_result"
	case errorCategories[report.ErrorCategory].downloader:
		return report.ErrorCategory
	default:
		return "other"
	}
}

// baseIncompatibilityCategory tells a wheel that doesn't depend on datadog-checks-base, and so isn't
// an Agent check, from one that requires another version of it.
func baseIncompatibilityCategory(wheelPath string) string {
	dependsOnBase, err := validateBaseDependency(wheelPath, nil)
	switch {
	case err != nil:
		return "wheel_unreadable"
	case !dependsOnBase:
		return "not_agent_check"
	default:
		return "base_version_incompatible"
	}
}
