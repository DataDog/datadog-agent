// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux || windows || darwin

package preflightmodeimpl

import (
	"strings"

	logcomp "github.com/DataDog/datadog-agent/comp/core/log/def"
	telemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
)

// finding is a bounded enum describing one thing that went wrong during a preflight mode run.
// Values are shipped as a telemetry label, so this set must stay small and must never
// contain anything derived from ADP's output.
type finding string

const (
	findingSpawnFailed   finding = "spawn_failed"    // ADP could not be started
	findingProbeFailed   finding = "probe_failed"    // the probe metric never made it into ADP
	findingExitedEarly   finding = "exited_early"    // ADP exited before we asked it to
	findingStopTimeout   finding = "stop_timeout"    // ADP had to be killed
	findingErrorsInLog   finding = "errors_in_log"   // ADP logged an error
	findingWarningsInLog finding = "warnings_in_log" // ADP logged a warning we did not cause
	findingOutputDropped finding = "output_dropped"  // the capture buffer overflowed
	findingInterrupted   finding = "interrupted"     // the Agent shut down mid-run

	// findingConfigAdvisory is an operator configuration choice or problem that ADP logged and that
	// the Core Agent handles the same way, or that ADP handles safely. It is reported on the
	// finding metric but never becomes the run's result, because it does not show that ADP would
	// behave worse than the Agent. See expectedAdvisories.
	findingConfigAdvisory finding = "config_advisory"
)

// resultClean is the result label used when a run produced no findings at all.
const resultClean = "clean"

// resultSkipped is the result label used when the pre-flight could not run in this environment
// for a known, expected reason. The reason is reported in labelSkipReason.
//
// A skip is not a finding: it says nothing about whether ADP would start, only that the pre-flight
// could not find out. It is reported rather than silently dropped so that the hosts the pre-flight
// cannot cover stay visible in fleet telemetry, and are not mistaken for clean ones.
const resultSkipped = "skipped"

// skipReason is a bounded enum describing why a run was skipped. Values are shipped as a
// telemetry label, so the set is closed and code-defined.
type skipReason string

const (
	// skipReasonNoWritableDir means no candidate directory could hold the working directory: run_path
	// and every fallback were read-only or denied access. See prepareWorkDir.
	skipReasonNoWritableDir skipReason = "no_writable_dir"
)

// allSkipReasons exists so a test can assert the set has not grown unnoticed.
var allSkipReasons = []skipReason{
	skipReasonNoWritableDir,
}

// allFindings exists so a test can assert the set has not grown without the agent telemetry
// profile being updated to match.
var allFindings = []finding{
	findingSpawnFailed,
	findingProbeFailed,
	findingExitedEarly,
	findingStopTimeout,
	findingErrorsInLog,
	findingWarningsInLog,
	findingOutputDropped,
	findingInterrupted,
	findingConfigAdvisory,
}

// Metric and label names. These are duplicated in the agent telemetry profile in
// comp/core/agenttelemetry/impl/defaultProfiles.yaml, where they must be allowlisted —
// including each label — or nothing is shipped. TestTelemetryNamesAreStable is the tripwire.
const (
	telemetrySubsystem = "data_plane"

	metricResult   = "preflight_mode_result"
	metricFinding  = "preflight_mode_finding"
	metricDuration = "preflight_mode_duration_seconds"

	labelResult  = "result"
	labelFinding = "finding"
	// labelSkipReason carries why a run was skipped, and is only populated when the result is
	// resultSkipped. See skipReason.
	labelSkipReason = "skip_reason"
	// labelSourceFile and labelSourceLine carry the log site a finding came from, and are only
	// populated for the findings that come from an ADP log record. See sourceLocation.
	labelSourceFile = "source_file"
	labelSourceLine = "source_line"
	// labelConfigKey and labelWorkerName carry what the record logged from that site is about,
	// and are only populated for the few log sites listed in subjectTargets. See normalizeSubject.
	labelConfigKey  = "config_key"
	labelWorkerName = "worker_name"
	// labelSpawnStage and labelSpawnError carry the step a spawn_failed run failed at and the
	// class of the error, and are only populated for that finding. See spawnFailure.
	labelSpawnStage = "spawn_stage"
	labelSpawnError = "spawn_error"
)

// maxReportedLocations bounds how many distinct log sites one finding is reported with.
//
// Each location is a separate timeseries on the finding metric, so this is a cardinality bound
// as much as a payload one: a run that logged from hundreds of distinct sites would otherwise
// turn a single finding into hundreds of points. A failing ADP startup logs from a handful of
// sites — the captured fixtures show two or three — so this is well clear of the normal case.
const maxReportedLocations = 10

// locationNone is the location reported for a finding that did not come from an ADP log record.
//
// The metric's label set is fixed, so every point carries all the location labels whether or not
// the finding has a location to put in them, and an empty value is how "not applicable" is
// expressed. Deliberately not a placeholder string, which could not be told apart from a
// location ADP actually reported.
var locationNone = sourceLocation{}

// locationOverflow stands in for every distinct location past maxReportedLocations, so the
// points reported for a finding still add up to the number of distinct locations observed
// rather than the surplus being silently dropped.
var locationOverflow = sourceLocation{file: "<other>", line: "<other>"}

// probeMetricName is the throwaway metric pushed through ADP.
//
// The n_o_i_n_d_e_x. prefix is what keeps the point out of the customer's indexed metrics. The
// DogStatsD text protocol has no no-index flag — MetricSample.NoIndex is only reachable
// in-process — so a name prefix is the only option. The prefix must stay leading, which is why
// the generated config clears statsd_metric_namespace.
const probeMetricName = "n_o_i_n_d_e_x.datadog.agent.data_plane.preflight_mode.probe"

// outcome is everything a single preflight mode run produced.
type outcome struct {
	findings        []finding
	records         []logRecord // parsed ADP output; local only
	spawn           spawnFailure
	skipped         skipReason // empty unless the run was skipped
	durationSeconds float64
}

// skip records that the run was skipped for the given reason.
func (o *outcome) skip(reason skipReason) {
	o.skipped = reason
}

// add records a finding, ignoring duplicates.
func (o *outcome) add(f finding) {
	for _, existing := range o.findings {
		if existing == f {
			return
		}
	}
	o.findings = append(o.findings, f)
}

// addSpawnFailure records findingSpawnFailed along with the stage and class of err.
func (o *outcome) addSpawnFailure(err error) {
	o.spawn = newSpawnFailure(err)
	o.add(findingSpawnFailed)
}

// spawnLabels returns the spawn stage and error class the finding is reported with. Both are
// empty for every finding but findingSpawnFailed, for the same reason locationNone is.
func (o *outcome) spawnLabels(f finding) (string, string) {
	if f != findingSpawnFailed {
		return "", ""
	}
	return string(o.spawn.stage), string(o.spawn.class)
}

// reportedLocations returns the log sites the finding is reported with, one point each.
//
// Only the log findings have a location at all: every other finding is something the
// pre-flight itself observed about the process, not something ADP logged from a known place in
// its source.
func (o *outcome) reportedLocations(f finding) []sourceLocation {
	var locations []sourceLocation
	switch f {
	case findingErrorsInLog:
		locations = locationsOf(o.records, isUnexpectedError)
	case findingWarningsInLog:
		locations = locationsOf(o.records, isUnexpectedWarning)
	case findingConfigAdvisory:
		locations = locationsOf(o.records, isAdvisory)
	default:
		return []sourceLocation{locationNone}
	}

	// A log finding is only recorded when a matching record exists, so an empty set here means
	// the two have fallen out of step. Report the finding without a location rather than not at
	// all: the finding is the signal, and the location only says where to look.
	if len(locations) == 0 {
		return []sourceLocation{locationNone}
	}
	if len(locations) <= maxReportedLocations {
		return locations
	}

	return capLocations(locations, maxReportedLocations)
}

// capLocations keeps at most limit of locations and replaces each of the others with
// locationOverflow, so the result still has one point per location observed.
//
// A log site comes before a subject: one compatibility check that rejects many keys logs them
// all from one site, and it must not push a different site out of the budget. So the first
// location seen at each distinct file and line is kept first, in first-seen order, and the budget
// left over goes to the other subjects at those sites, again in first-seen order. The kept
// locations stay in the order they were observed.
func capLocations(locations []sourceLocation, limit int) []sourceLocation {
	keep := make([]bool, len(locations))
	kept := 0
	sites := make(map[sourceLocation]struct{})
	for i, loc := range locations {
		site := sourceLocation{file: loc.file, line: loc.line}
		if _, seen := sites[site]; seen || kept == limit {
			continue
		}
		sites[site] = struct{}{}
		keep[i] = true
		kept++
	}
	for i := range locations {
		if kept == limit {
			break
		}
		if !keep[i] {
			keep[i] = true
			kept++
		}
	}

	capped := make([]sourceLocation, 0, len(locations))
	var overflow int
	for i, loc := range locations {
		if keep[i] {
			capped = append(capped, loc)
		} else {
			overflow++
		}
	}
	for range overflow {
		capped = append(capped, locationOverflow)
	}
	return capped
}

// result is the single value reported for the run. A skipped run reports resultSkipped. Otherwise
// the first finding wins, since findings are recorded in the order they occur and the earliest is
// the most explanatory. An advisory is passed over, so a run whose only finding is an advisory is
// clean.
func (o *outcome) result() string {
	if o.skipped != "" {
		return resultSkipped
	}
	for _, f := range o.findings {
		if f != findingConfigAdvisory {
			return string(f)
		}
	}
	return resultClean
}

// reporter ships the outcome of a preflight mode run.
//
// What reaches Datadog stays bounded: the result, skip reason, finding, spawn stage and spawn
// error labels come from constants, and the only values read out of ADP's output are the log
// site a finding came from — a file path and a line number, which ADP's logger fills in from file!() and
// line!(), so they are compile-time constants of its build rather than anything
// operator-controlled — and, for a few known log sites, the config key or worker name the record
// names. Those come from closed, code-determined sets; see subjectTargets. All of them are
// validated and the number of distinct locations per finding is capped, because cardinality here
// is a cost paid by every Agent in the fleet. Nothing derived from a log *message* is shipped,
// and no configuration value is.
type reporter struct {
	log      logcomp.Component
	result   telemetry.Counter
	finding  telemetry.Counter
	duration telemetry.Gauge
}

func newReporter(log logcomp.Component, tlm telemetry.Component) *reporter {
	return &reporter{
		log: log,
		result: tlm.NewCounter(telemetrySubsystem, metricResult, []string{labelResult, labelSkipReason},
			"Outcome of the most recent Agent Data Plane preflight-mode run, tagged with the reason when the run was skipped"),
		finding: tlm.NewCounter(telemetrySubsystem, metricFinding,
			[]string{labelFinding, labelSourceFile, labelSourceLine, labelConfigKey, labelWorkerName, labelSpawnStage, labelSpawnError},
			"Individual problems observed during an Agent Data Plane preflight-mode run, tagged with the Agent Data Plane source location that logged the problem and the config key or worker name it names where it has them, and with the stage and error class of a failure to start Agent Data Plane"),
		duration: tlm.NewGauge(telemetrySubsystem, metricDuration, nil,
			"Wall-clock seconds the most recent Agent Data Plane preflight-mode run took"),
	}
}

// report ships the outcome.
//
// The log site of an error or warning is shipped as a tag on the finding metric; its text is
// not. ADP's actual error text is not shipped anywhere yet: the agent telemetry error tracking
// pipeline intentionally carries no message field, because a message may contain
// operator-controlled text. Sending it needs a new event type in defaultProfiles.yaml plus a
// matching backend schema, agreed with the team that owns the pipeline. Until then the
// messages are logged locally — reachable in a flare — while the bounded counters carry the
// signal that reaches Datadog.
//
// TODO(DADP-xxx): ship o.records via agenttelemetry SendEvent once the event type is agreed.
func (r *reporter) report(o *outcome) {
	r.duration.Set(o.durationSeconds)
	r.result.Inc(o.result(), string(o.skipped))
	if o.skipped != "" {
		// A skip has no findings and no records: the run never started ADP.
		r.log.Infof("Agent Data Plane preflight mode skipped after %.1fs: %s", o.durationSeconds, o.skipped)
		return
	}
	for _, f := range o.findings {
		// One point per log site for the findings that have one, so that the same failure can be
		// counted across the fleet by where in ADP it was logged from. A finding with several
		// sites is therefore several points: the per-site count is what identifies the failure,
		// while the count of runs that hit the finding at all comes from the result metric.
		stage, class := o.spawnLabels(f)
		for _, loc := range o.reportedLocations(f) {
			r.finding.Inc(string(f), loc.file, loc.line, loc.configKey, loc.workerName, stage, class)
		}
	}

	if len(o.findings) == 0 {
		r.log.Infof("Agent Data Plane preflight mode completed cleanly in %.1fs", o.durationSeconds)
	} else {
		names := make([]string, 0, len(o.findings))
		for _, f := range o.findings {
			names = append(names, string(f))
		}
		r.log.Warnf("Agent Data Plane preflight mode completed in %.1fs with %d finding(s): %s",
			o.durationSeconds, len(o.findings), strings.Join(names, ", "))
	}

	// Only the notable records are surfaced at this level. The rest were retained as context
	// for them and are already in the Agent log at debug, where the capture mirrored them.
	for _, rec := range o.records {
		if !rec.notable() {
			continue
		}
		r.log.Warnf("Agent Data Plane preflight mode observed %s from %s (%s:%s): %s",
			rec.Level, rec.Target, rec.SourceFile, rec.SourceLine, rec.Signature)
	}
}
