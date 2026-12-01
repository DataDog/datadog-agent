// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build python

package integrations

import (
	"encoding/json"
	"errors"
	"os"
	"regexp"
	"slices"
	"time"

	"github.com/coreos/go-semver/semver"

	agenttelemetry "github.com/DataDog/datadog-agent/comp/core/agenttelemetry/def"
)

const (
	// installEventName is registered in comp/core/agenttelemetry/impl/defaultProfiles.yaml.
	installEventName = "integration-install"
	// installEventSchemaVersion is increased only on breaking changes: a field removed, renamed or
	// retyped, or a value whose meaning changes. New fields and new enum values don't increase it:
	// consumers read an unknown error_category as other and an unknown severity as unknown.
	installEventSchemaVersion = 1
	// installEventTimeout bounds how long the command waits for the event to be sent.
	installEventTimeout = 3 * time.Second
	// downloaderResultFileFlag asks the downloader to write a downloaderResult to the given path.
	downloaderResultFileFlag = "--result-file"
)

// Sources of the integration.
const (
	sourceCore   = "core"
	sourceExtras = "extras"
	sourceLocal  = "local"
)

// Results of an install: resultSuccess is exit code 0, resultFailure any other.
const (
	resultSuccess = "success"
	resultFailure = "failure"
)

// Severities of a failure, from its error category.
const (
	// severityMinor is reported when the cause is certainly the customer's.
	severityMinor = "minor"
	// severityCritical is reported when the cause is certainly ours.
	severityCritical = "critical"
	// severityUnknown is reported when the cause can be on either side.
	severityUnknown = "unknown"
)

// Steps of an install, reported as the step that failed.
const (
	stepValidate      = "validate"
	stepDownload      = "download"
	stepCompatibility = "compatibility"
	stepPipInstall    = "pip_install"
	stepConfigMove    = "config_move"
)

// Error categories, a fixed list per step.
const (
	categoryInvalidArguments     = "invalid_arguments"
	categoryNotDatadogPackage    = "not_datadog_package"
	categoryBasePackageRefused   = "base_package_refused"
	categoryUserNotAllowed       = "user_not_allowed"
	categoryVersionBelowShipped  = "version_below_shipped"
	categoryLocalWheelUnreadable = "local_wheel_unreadable"
	categoryEnvironmentError     = "environment_error"

	// The download categories other than categoryDownloaderNoResult are reported by the downloader,
	// in its download_error_category function.
	categoryNotFound           = "not_found"
	categoryNetwork            = "network"
	categoryIntegrity          = "integrity"
	categoryMetadata           = "metadata"
	categoryVerification       = "verification"
	categoryDownloaderNoResult = "downloader_no_result"

	categoryNotAgentCheck           = "not_agent_check"
	categoryBaseVersionIncompatible = "base_version_incompatible"
	categoryWheelUnreadable         = "wheel_unreadable"

	categoryPipFailed = "pip_failed"

	categoryConfigMoveFailed = "config_move_failed"

	// categoryOther is reported for any unexpected error, in the step that was running.
	categoryOther = "other"
)

// categoryInfo is what an error category determines in the event.
type categoryInfo struct {
	// steps are the steps the category belongs to. It is reported in the step that was running, or
	// else in the first one.
	steps    []string
	severity string
}

// errorCategories lists every error category but categoryOther, which has severityUnknown and is
// reported in the step that was running. severityFor makes categoryNotAgentCheck minor for a local
// wheel.
var errorCategories = map[string]categoryInfo{
	categoryInvalidArguments:        {[]string{stepValidate}, severityMinor},
	categoryNotDatadogPackage:       {[]string{stepValidate}, severityMinor},
	categoryBasePackageRefused:      {[]string{stepValidate}, severityMinor},
	categoryUserNotAllowed:          {[]string{stepValidate}, severityMinor},
	categoryVersionBelowShipped:     {[]string{stepValidate}, severityMinor},
	categoryLocalWheelUnreadable:    {[]string{stepValidate}, severityMinor},
	categoryEnvironmentError:        {[]string{stepValidate, stepCompatibility}, severityUnknown},
	categoryNotFound:                {[]string{stepDownload}, severityUnknown},
	categoryNetwork:                 {[]string{stepDownload}, severityUnknown},
	categoryIntegrity:               {[]string{stepDownload}, severityCritical},
	categoryMetadata:                {[]string{stepDownload}, severityCritical},
	categoryVerification:            {[]string{stepDownload}, severityCritical},
	categoryDownloaderNoResult:      {[]string{stepDownload}, severityUnknown},
	categoryNotAgentCheck:           {[]string{stepCompatibility}, severityUnknown},
	categoryBaseVersionIncompatible: {[]string{stepCompatibility}, severityUnknown},
	categoryWheelUnreadable:         {[]string{stepCompatibility}, severityUnknown},
	categoryPipFailed:               {[]string{stepPipInstall}, severityUnknown},
	categoryConfigMoveFailed:        {[]string{stepConfigMove}, severityMinor},
}

// Install types, set once the installed version is known.
const (
	installTypeNew       = "new"
	installTypeUpgrade   = "upgrade"
	installTypeDowngrade = "downgrade"
	installTypeUnchanged = "unchanged"
)

// installEvent is the payload of the integration-install Agent telemetry event. Every field is an
// integration name and version, a path within one of our repositories, a duration, or a value from
// a fixed set: it must never carry error messages, host paths, or command output, which can contain
// customer data.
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

	// step is the step that is running, reported as the failed step of an uncategorized error.
	step string
}

// downloadSummary is what happened in the download step.
type downloadSummary struct {
	// ReportVersion is the version of the downloader's result file format, increased only on
	// breaking changes.
	ReportVersion     int                `json:"report_version,omitempty"`
	DownloaderVersion string             `json:"downloader_version,omitempty"`
	WheelPath         string             `json:"wheel_path,omitempty"`
	DurationMs        int64              `json:"duration_ms"`
	V2                *repositoryAttempt `json:"v2,omitempty"`
	V1                *repositoryAttempt `json:"v1,omitempty"`
}

// repositoryAttempt is what happened on one wheel repository, as reported by the downloader.
type repositoryAttempt struct {
	// Result is success, failure, or skipped when the repository wasn't tried.
	Result string `json:"result"`
	// ExceptionClass is the class of the downloader's exception on failure.
	ExceptionClass string `json:"exception_class,omitempty"`
	// DurationMs is unset when the repository was skipped.
	DurationMs *int64 `json:"duration_ms,omitempty"`
}

// downloaderResult is the summary that the downloader writes to the path given with
// downloaderResultFileFlag.
type downloaderResult struct {
	// ReportVersion is the version of the downloader's result file format, increased only on
	// breaking changes.
	ReportVersion     int                `json:"report_version,omitempty"`
	DownloaderVersion string             `json:"downloader_version"`
	WheelPath         string             `json:"wheel_path"`
	ErrorCategory     string             `json:"error_category"`
	V2                *repositoryAttempt `json:"v2"`
	V1                *repositoryAttempt `json:"v1"`
}

func newInstallEvent(cliParams *cliParams) installEvent {
	source := sourceCore
	if cliParams.localWheel {
		source = sourceLocal
	} else if cliParams.thirdParty {
		source = sourceExtras
	}
	return installEvent{
		SchemaVersion:             installEventSchemaVersion,
		IntegrationSource:         source,
		UnsafeDisableVerification: cliParams.unsafeDisableVerification,
		step:                      stepValidate,
	}
}

// recordDownload records the download step, from the downloader's summary when it wrote one.
func (ev *installEvent) recordDownload(result *downloaderResult, duration time.Duration) {
	ev.Download = &downloadSummary{DurationMs: duration.Milliseconds()}
	if result != nil {
		ev.Download.ReportVersion = result.ReportVersion
		ev.Download.DownloaderVersion = result.DownloaderVersion
		ev.Download.WheelPath = result.WheelPath
		ev.Download.V2 = result.V2
		ev.Download.V1 = result.V1
	}
}

// finish records the outcome of the install, from the error returned by runInstall.
func (ev *installEvent) finish(err error, duration time.Duration) {
	ev.DurationMs = duration.Milliseconds()
	// A local wheel can be a customer's own check, so its name is never reported.
	if ev.IntegrationSource == sourceLocal {
		ev.IntegrationName, ev.IntegrationVersion = "", ""
	}
	if err == nil {
		ev.Result = resultSuccess
		return
	}
	ev.ErrorCategory = errorCategory(err)
	ev.FailedStep = ev.step
	if info, ok := errorCategories[ev.ErrorCategory]; ok && !slices.Contains(info.steps, ev.step) {
		ev.FailedStep = info.steps[0]
	}
	ev.Result = resultFailure
	ev.Severity = severityFor(ev.ErrorCategory, ev.IntegrationSource)
}

func severityFor(category, source string) string {
	// A local wheel that isn't a check is the customer's own. A published one can be our mistake, or
	// the customer naming a Datadog package that isn't a check, such as datadog-checks-dev.
	if category == categoryNotAgentCheck && source == sourceLocal {
		return severityMinor
	}
	if info, ok := errorCategories[category]; ok {
		return info.severity
	}
	return severityUnknown
}

func installTypeFor(toInstall, current *semver.Version, found bool) string {
	switch {
	case !found:
		return installTypeNew
	case toInstall.Equal(*current):
		return installTypeUnchanged
	case toInstall.LessThan(*current):
		return installTypeDowngrade
	default:
		return installTypeUpgrade
	}
}

// categorizedError is an install error with the category that the event reports. Its message is
// that of the wrapped error, which the command prints.
type categorizedError struct {
	category string
	err      error
}

func (e *categorizedError) Error() string { return e.err.Error() }

func (e *categorizedError) Unwrap() error { return e.err }

func withCategory(category string, err error) error {
	return &categorizedError{category: category, err: err}
}

func errorCategory(err error) string {
	var categorized *categorizedError
	if errors.As(err, &categorized) {
		return categorized.category
	}
	return categoryOther
}

// downloadCategory returns the category of a failed download from the downloader's summary. Only
// the download categories are accepted from the downloader, which can be upgraded separately.
func downloadCategory(result *downloaderResult) string {
	if result == nil {
		return categoryDownloaderNoResult
	}
	if slices.Contains(errorCategories[result.ErrorCategory].steps, stepDownload) {
		return result.ErrorCategory
	}
	return categoryOther
}

// baseIncompatibilityCategory tells a wheel that doesn't depend on datadog-checks-base, and so isn't
// an Agent check, from one that requires another version of it.
func baseIncompatibilityCategory(wheelPath string) string {
	dependsOnBase, err := validateBaseDependency(wheelPath, nil)
	switch {
	case err != nil:
		return categoryWheelUnreadable
	case !dependsOnBase:
		return categoryNotAgentCheck
	default:
		return categoryBaseVersionIncompatible
	}
}

// readDownloaderResult returns the summary written by the downloader, or nil if the file is
// missing or malformed, for example when the downloader failed before writing it.
func readDownloaderResult(path string) *downloaderResult {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var result downloaderResult
	// A report without downloader_version, such as {} or null, isn't one the downloader wrote.
	if err := json.Unmarshal(data, &result); err != nil || result.DownloaderVersion == "" {
		return nil
	}
	return &result
}

// sendInstallEvent sends the event and waits for it for at most timeout, so that a slow or
// unreachable intake never holds the command for longer. An event still in flight is dropped when
// the process exits. Errors are ignored: telemetry must never fail an install.
func sendInstallEvent(atel agenttelemetry.Component, ev installEvent, timeout time.Duration) {
	payload, err := json.Marshal(ev)
	if err != nil {
		return
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = atel.SendEvent(installEventName, payload)
	}()
	select {
	case <-done:
	case <-time.After(timeout):
	}
}

// The install arguments are only loosely validated, so the event reports a name or version only
// when it is in a form that can't carry anything else, such as a path.
var (
	reportableNameRe    = regexp.MustCompile(`^datadog-[a-z0-9]+(-[a-z0-9]+)*$`)
	reportableVersionRe = regexp.MustCompile(`^\d+\.\d+\.\d+((a|b|rc)\d+)?$`)
)

// reportableName returns the normalized package name, or "" if it isn't the name of a Datadog package.
func reportableName(name string) string {
	if !reportableNameRe.MatchString(name) {
		return ""
	}
	return name
}

// reportableVersion returns the version in canonical PEP 440 form, or "" if it has none.
func reportableVersion(version *semver.Version) string {
	pep440 := semverToPEP440(version)
	if !reportableVersionRe.MatchString(pep440) {
		return ""
	}
	return pep440
}
