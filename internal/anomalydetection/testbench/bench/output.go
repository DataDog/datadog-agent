// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package bench

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"

	observerdef "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/def"
	observerimpl "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/impl"
	reporterimpl "github.com/DataDog/datadog-agent/comp/anomalydetection/reporter/impl"
	severityeventsdef "github.com/DataDog/datadog-agent/comp/anomalydetection/severityevents/def"
	"github.com/DataDog/datadog-agent/internal/anomalydetection/scorer/scoring"
	"github.com/DataDog/datadog-agent/pkg/version"
)

// MainBaseCommit is the merge-base commit with main stamped into the testbench
// binary at build time via -ldflags.
var MainBaseCommit string

// ObserverOutput is the top-level JSON structure produced by headless mode.
type ObserverOutput struct {
	Metadata          ObserverMetadata         `json:"metadata"`
	AnomalyPeriods    []ObserverCorrelation    `json:"anomaly_periods"`
	DetectorAnomalies *[]DetectorOutputAnomaly `json:"detector_anomalies,omitempty"`
	// AcceptedAnomalies preserves scorer inputs, including their evidence meaning.
	AcceptedAnomalies *[]ObserverAnomaly `json:"accepted_anomalies,omitempty"`
	ScopedEvaluation  *ScopedOutputData  `json:"scoped_output,omitempty"`
}

// ScopedOutputData holds the scenario service list and scoped severity transitions.
type ScopedOutputData struct {
	HostMaxSeverity        string                     `json:"host_max_severity"`
	HostAndWorkloadEnabled bool                       `json:"host_and_workload_enabled"`
	Services               []string                   `json:"services"`
	Transitions            []scoring.ScopedTransition `json:"transitions"`
}

// ObserverMetadata describes the scenario and pipeline configuration.
type ObserverMetadata struct {
	UseMetricPipeline   bool     `json:"use_metric_pipeline"`
	Scenario            string   `json:"scenario"`
	TimelineStart       int64    `json:"timeline_start"`
	TimelineEnd         int64    `json:"timeline_end"`
	DetectorsEnabled    []string `json:"detectors_enabled"`
	CorrelatorsEnabled  []string `json:"correlators_enabled"`
	TotalAnomalyPeriods int      `json:"total_anomaly_periods"`
	// TotalDetectorAnomalies is present when detector output recording was requested.
	TotalDetectorAnomalies *int `json:"total_detector_anomalies,omitempty"`
	// GitCommit is the Git commit SHA stamped into the testbench binary at build time
	// (suffixed with "-dirty" for local builds with uncommitted changes).
	GitCommit string `json:"git_commit,omitempty"`
	// MainBaseCommit is the merge-base commit with main stamped at build time.
	MainBaseCommit string `json:"main_base_commit,omitempty"`
	// EffectiveConfig is the complete, directly runnable --config snapshot
	// capturing every Observer and replay setting that produced this output.
	EffectiveConfig *EffectiveConfig `json:"effective_config,omitempty"`
	Stats           *ReplayStats     `json:"stats,omitempty"`
}

// DetectorOutputAnomaly is a detector return value captured before baseline
// gating, muting, deduplication, and correlation.
type DetectorOutputAnomaly struct {
	Detector  string `json:"detector"`
	Timestamp int64  `json:"timestamp"`
	Source    string `json:"source"`
	Title     string `json:"title"`
}

// ObserverCorrelation is one correlation cluster.
type ObserverCorrelation struct {
	Pattern     string `json:"pattern"`
	PeriodStart int64  `json:"period_start"`
	PeriodEnd   int64  `json:"period_end"`
	// TriggerTimestamp is the delivered episode start. It matches period_start;
	// both are kept for backward compatibility with existing consumers.
	TriggerTimestamp int64 `json:"trigger_timestamp,omitempty"`
	// HistoricalTimestamp is the corrected historical High crossing, when the
	// episode was delivered after the threshold crossing.
	HistoricalTimestamp int64             `json:"historical_timestamp,omitempty"`
	Title               string            `json:"title,omitempty"`
	Message             string            `json:"message,omitempty"`
	Tags                []string          `json:"tags,omitempty"`
	MemberSeries        []string          `json:"member_series,omitempty"`
	Anomalies           []ObserverAnomaly `json:"anomalies,omitempty"`
}

// ObserverAnomaly is a single anomaly nested inside a correlation (verbose only).
type ObserverAnomaly struct {
	Timestamp      int64                    `json:"timestamp"`
	Source         string                   `json:"source"`
	SourceSeriesID string                   `json:"source_series_id"`
	Detector       string                   `json:"detector"`
	Evidence       observerdef.EvidenceKind `json:"evidence,omitempty"`
}

// WriteObserverOutput collects correlations and metadata from the Bench
// and writes a structured JSON results file.
// When verbose is true, correlations include title, member series, and nested anomalies.
// When verbose is false, correlations include only the time span (pattern, period_start, period_end).
func (tb *Bench) WriteObserverOutput(path string, verbose bool) error {
	tb.mu.RLock()
	sv := tb.debug.StateView()
	correlations := tb.correlationsLocked(sv)

	scenario := tb.loadedScenario
	timelineStart, timelineEnd, hasBounds := sv.ScenarioBounds()
	if tb.hasStreamScenarioBounds {
		if !hasBounds || tb.streamScenarioStartSec < timelineStart {
			timelineStart = tb.streamScenarioStartSec
		}
		if !hasBounds || tb.streamScenarioEndSec > timelineEnd {
			timelineEnd = tb.streamScenarioEndSec
		}
		hasBounds = true
	}

	// Collect enabled detector / correlator names from StateView.
	var detectorNames []string
	var correlatorNames []string
	for _, d := range sv.ListDetectors() {
		if d.Enabled {
			detectorNames = append(detectorNames, d.Name)
		}
	}
	for _, c := range sv.ListCorrelators() {
		if c.Enabled {
			correlatorNames = append(correlatorNames, c.Name)
		}
	}
	if tb.isComponentEnabled(observerimpl.TestbenchPassthroughComponentName) {
		correlatorNames = append(correlatorNames, observerimpl.TestbenchPassthroughComponentName)
	}

	// Read effective config from the immutable run-scoped snapshot captured when
	// this replay executed.
	useMetricPipeline := tb.settings.UseMetricPipeline
	effectiveConfig := tb.runEffectiveConfig
	if effectiveConfig != nil {
		useMetricPipeline = effectiveConfig.UseMetricPipeline
	}

	replayStats := tb.replayStats
	var detectorAnomalies []DetectorOutputAnomaly
	if tb.config.IncludeDetectorAnomalies {
		detectorAnomalies = make([]DetectorOutputAnomaly, 0)
		for _, anomaly := range sv.DetectorOutputAnomalies() {
			title, _ := observerdef.FormatAnomaly(anomaly)
			detectorAnomalies = append(detectorAnomalies, DetectorOutputAnomaly{
				Detector:  anomaly.DetectorName,
				Timestamp: anomaly.Timestamp,
				Source:    anomaly.Source.Key(),
				Title:     title,
			})
		}
		sort.Slice(detectorAnomalies, func(i, j int) bool {
			left, right := detectorAnomalies[i], detectorAnomalies[j]
			if left.Detector != right.Detector {
				return left.Detector < right.Detector
			}
			if left.Timestamp != right.Timestamp {
				return left.Timestamp < right.Timestamp
			}
			if left.Source != right.Source {
				return left.Source < right.Source
			}
			return left.Title < right.Title
		})
	}
	var scopedData *ScopedOutputData
	if tb.settings.ScopedScorer != nil {
		scenarioServices := tb.collectScenarioServicesLocked(sv)
		keyToService := make(map[severityeventsdef.ScopeKey]string, len(scenarioServices))
		for _, svc := range scenarioServices {
			keyToService[severityeventsdef.ScopeKeyForService(svc)] = svc
		}
		for _, a := range sv.Anomalies() {
			kind, svc := observerimpl.ClassifyAnomalyScope(a, tb.settings.ScopedScorer.HostScoringEnabled || tb.settings.ScopedScorer.WorkloadScoringEnabled)
			if kind == severityeventsdef.ScopeKindService && svc != "" {
				k := severityeventsdef.ScopeKeyForService(svc)
				if _, exists := keyToService[k]; !exists {
					keyToService[k] = svc
					scenarioServices = append(scenarioServices, svc)
				}
			}
		}
		sort.Strings(scenarioServices)

		tb.scopedMu.Lock()
		rawEvents := append([]severityeventsdef.ScopedSeverityEvent(nil), tb.scopedEvents...)
		tb.scopedMu.Unlock()

		transitions := make([]scoring.ScopedTransition, 0, len(rawEvents))
		for _, evt := range rawEvents {
			tr := scoring.ScopedTransition{
				ScopeKind:           evt.ScopeKind.String(),
				Timestamp:           evt.Event.Timestamp,
				HistoricalTimestamp: evt.Event.HistoricalTimestamp,
				FromLevel:           int(evt.Event.FromLevel),
				ToLevel:             int(evt.Event.ToLevel),
			}
			if evt.ScopeKind == severityeventsdef.ScopeKindService {
				if svc, ok := keyToService[evt.ScopeKey]; ok {
					tr.Service = svc
				} else {
					tr.Service = fmt.Sprintf("unknown:%d", evt.ScopeKey)
				}
			}
			transitions = append(transitions, tr)
		}
		hostMax := strings.TrimSpace(tb.config.ScopedHostMaxSeverity)
		if hostMax == "" {
			hostMax = "high"
		}
		scopedData = &ScopedOutputData{
			HostMaxSeverity:        hostMax,
			HostAndWorkloadEnabled: tb.settings.ScopedScorer.HostScoringEnabled || tb.settings.ScopedScorer.WorkloadScoringEnabled,
			Services:               scenarioServices,
			Transitions:            transitions,
		}
	}
	tb.mu.RUnlock()

	sort.Strings(detectorNames)
	sort.Strings(correlatorNames)

	if !hasBounds {
		timelineStart = 0
		timelineEnd = 0
	}

	outCorrelations := make([]ObserverCorrelation, len(correlations))
	for i, corr := range correlations {
		oc := ObserverCorrelation{
			Pattern:             corr.Pattern,
			PeriodStart:         corr.FirstSeen,
			PeriodEnd:           corr.LastUpdated,
			TriggerTimestamp:    corr.FirstSeen,
			HistoricalTimestamp: corr.HistoricalFirstSeen,
		}

		if verbose {
			oc.Title = corr.Title
			oc.Message = reporterimpl.BuildChangeMessage(corr, nil)
			oc.Tags = []string{"source:agent-q-branch-observer", "pattern:" + corr.Pattern}
			oc.MemberSeries = make([]string, len(corr.Members))
			for j, m := range corr.Members {
				oc.MemberSeries[j] = m.DisplayName()
			}
			oc.Anomalies = make([]ObserverAnomaly, len(corr.Anomalies))
			for j, a := range corr.Anomalies {
				sourceSeriesID := ""
				if a.SourceRef != nil {
					sourceSeriesID = strconv.FormatUint(uint64(*a.SourceRef), 10)
				}
				oc.Anomalies[j] = ObserverAnomaly{
					Timestamp:      a.Timestamp,
					Source:         a.Source.String(),
					SourceSeriesID: sourceSeriesID,
					Detector:       a.DetectorName,
					Evidence:       a.Evidence,
				}
			}
		}

		outCorrelations[i] = oc
	}

	metadata := ObserverMetadata{
		UseMetricPipeline:   useMetricPipeline,
		Scenario:            scenario,
		TimelineStart:       timelineStart,
		TimelineEnd:         timelineEnd,
		DetectorsEnabled:    detectorNames,
		CorrelatorsEnabled:  correlatorNames,
		TotalAnomalyPeriods: len(outCorrelations),
		GitCommit:           resolvedGitCommit(),
		MainBaseCommit:      MainBaseCommit,
		EffectiveConfig:     effectiveConfig,
		Stats:               replayStats,
	}
	output := ObserverOutput{
		Metadata:         metadata,
		AnomalyPeriods:   outCorrelations,
		ScopedEvaluation: scopedData,
	}
	if tb.config.IncludeDetectorAnomalies {
		accepted := make([]ObserverAnomaly, 0)
		for _, a := range sv.Anomalies() {
			if a.SourceRef == nil {
				continue
			}
			accepted = append(accepted, ObserverAnomaly{Timestamp: a.Timestamp, Source: a.Source.Key(), SourceSeriesID: strconv.FormatUint(uint64(*a.SourceRef), 10), Detector: a.DetectorName, Evidence: a.Evidence})
		}
		sort.Slice(accepted, func(i, j int) bool {
			if accepted[i].Timestamp != accepted[j].Timestamp {
				return accepted[i].Timestamp < accepted[j].Timestamp
			}
			return accepted[i].Source < accepted[j].Source
		})
		output.AcceptedAnomalies = &accepted
		output.DetectorAnomalies = &detectorAnomalies
		totalDetectorAnomalies := len(detectorAnomalies)
		output.Metadata.TotalDetectorAnomalies = &totalDetectorAnomalies
	}

	data, err := json.MarshalIndent(output, "", "  ")
	if err != nil {
		return fmt.Errorf("marshaling observer output: %w", err)
	}

	if err := os.WriteFile(path, data, 0644); err != nil {
		return fmt.Errorf("writing observer output to %s: %w", path, err)
	}

	return nil
}

func resolvedGitCommit() string {
	if version.FullCommit != "" {
		return version.FullCommit
	}
	return version.Commit
}
