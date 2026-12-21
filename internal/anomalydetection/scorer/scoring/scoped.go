// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package scoring

import (
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
)

const (
	// ScopeKindService identifies a service-scoped severity transition.
	ScopeKindService = "service"
	// ScopeKindHost identifies a host-scoped severity transition.
	ScopeKindHost = "host"
	// ScopeKindWorkload identifies a workload-scoped severity transition.
	ScopeKindWorkload = "workload"

	// SeverityLow represents low severity.
	SeverityLow = 0
	// SeverityMedium represents medium severity.
	SeverityMedium = 1
	// SeverityHigh represents high severity.
	SeverityHigh = 2
)

// ScopedTransition captures one scoped severity state-machine transition.
type ScopedTransition struct {
	ScopeKind           string `json:"scope_kind"`
	Service             string `json:"service,omitempty"`
	Timestamp           int64  `json:"timestamp"`
	HistoricalTimestamp int64  `json:"historical_timestamp,omitempty"`
	FromLevel           int    `json:"from_level"`
	ToLevel             int    `json:"to_level"`
}

// ScopedInput holds the scenario services and scoped transitions to evaluate.
type ScopedInput struct {
	Services        []string           `json:"services"`
	Transitions     []ScopedTransition `json:"transitions"`
	HostMaxSeverity int                `json:"host_max_severity"`
	TimelineStart   int64              `json:"timeline_start"`
	TimelineEnd     int64              `json:"timeline_end"`
}

// EffectiveEpisodeStart records a transition into effective High severity for one service.
type EffectiveEpisodeStart struct {
	TriggerTimestamp    int64 `json:"trigger_timestamp"`
	HistoricalTimestamp int64 `json:"historical_timestamp"`
}

// EffectiveInterval records a contiguous [Start, End) effective High interval in delivery time.
type EffectiveInterval struct {
	Start int64 `json:"start"`
	End   int64 `json:"end"`
}

// EffectiveServiceTimeline holds the replayed effective High starts and intervals for one service.
type EffectiveServiceTimeline struct {
	Service   string
	Starts    []EffectiveEpisodeStart
	Intervals []EffectiveInterval
}

// ScopedScoreResult contains the scoped Gaussian F1 evaluation for a faulted scenario.
type ScopedScoreResult struct {
	ScoringVersion                      string                      `json:"scoring_version"`
	TimeMode                            string                      `json:"time_mode"`
	F1                                  float64                     `json:"f1"`
	Precision                           float64                     `json:"precision"`
	Recall                              float64                     `json:"recall"`
	TP                                  float64                     `json:"tp"`
	FP                                  float64                     `json:"fp"`
	FN                                  float64                     `json:"fn"`
	Alpha                               float64                     `json:"alpha"`
	ServiceCount                        int                         `json:"service_count"`
	BaselineServiceFPs                  int                         `json:"baseline_service_fps"`
	RecoveryServiceFPs                  int                         `json:"recovery_service_fps"`
	AvgBaselineFPPerService             float64                     `json:"avg_baseline_fp_per_service"`
	AvgRecoveryFPPerService             float64                     `json:"avg_recovery_fp_per_service"`
	ElevatedServiceTimePct              float64                     `json:"elevated_service_time_pct"`
	BaselineElevatedServiceTimePct      float64                     `json:"baseline_elevated_service_time_pct"`
	RecoveryQuietElevatedServiceTimePct float64                     `json:"recovery_quiet_elevated_service_time_pct"`
	OnsetService                        string                      `json:"onset_service,omitempty"`
	OnsetTimestamp                      int64                       `json:"onset_timestamp,omitempty"`
	PerService                          []ScopedFaultServiceSummary `json:"per_service"`
	NumFilteredWarmup                   int                         `json:"num_filtered_warmup"`
	NumFilteredCascading                int                         `json:"num_filtered_cascading"`
	NumFilteredRecovery                 int                         `json:"num_filtered_recovery"`
	NumFilteredOutsideScenario          int                         `json:"num_filtered_outside_scenario"`
	RecoveryStart                       int64                       `json:"recovery_start"`
	RecoveryEnd                         int64                       `json:"recovery_end"`
	RecoveryQuietStart                  int64                       `json:"recovery_quiet_start"`
	RecoveryQuietDurationSeconds        int64                       `json:"recovery_quiet_duration_seconds"`
	BaselineDurationSeconds             int64                       `json:"baseline_duration_seconds"`
	Sigma                               float64                     `json:"sigma"`
}

// ScopedFaultServiceSummary summarizes faulted false positives, onset credit, and elevated time for one service.
type ScopedFaultServiceSummary struct {
	Service                      string  `json:"service"`
	BaselineFPs                  int     `json:"baseline_fps"`
	RecoveryFPs                  int     `json:"recovery_fps"`
	ElevatedSeconds              float64 `json:"elevated_seconds"`
	ElevatedTimePct              float64 `json:"elevated_time_pct"`
	BaselineElevatedTimePct      float64 `json:"baseline_elevated_time_pct"`
	RecoveryQuietElevatedTimePct float64 `json:"recovery_quiet_elevated_time_pct"`
	OnsetTimestamp               int64   `json:"onset_timestamp,omitempty"`
	EpisodeStarts                []int64 `json:"episode_starts,omitempty"`
}

// ScopedNoFaultServiceSummary summarizes no-fault false positives and elevated time for one service.
type ScopedNoFaultServiceSummary struct {
	Service         string  `json:"service"`
	FalsePositives  int     `json:"false_positives"`
	ElevatedSeconds float64 `json:"elevated_seconds"`
	ElevatedTimePct float64 `json:"elevated_time_pct"`
	EpisodeStarts   []int64 `json:"episode_starts,omitempty"`
}

// ScopedNoFaultResult contains the scoped no-fault evaluation for a healthy scenario.
type ScopedNoFaultResult struct {
	Mode                        string                        `json:"mode"`
	ScoringVersion              string                        `json:"scoring_version"`
	TimeMode                    string                        `json:"time_mode"`
	AvgFalsePositivesPerService float64                       `json:"avg_false_positives_per_service"`
	TotalServiceFalsePositives  int                           `json:"total_service_false_positives"`
	ServiceCount                int                           `json:"service_count"`
	ElevatedServiceTimePct      float64                       `json:"elevated_service_time_pct"`
	EvaluationDurationSeconds   float64                       `json:"evaluation_duration_seconds"`
	EvaluationWindow            *Window                       `json:"evaluation_window"`
	NumFilteredWarmup           int                           `json:"num_filtered_warmup"`
	NumFilteredOutsideScenario  int                           `json:"num_filtered_outside_scenario"`
	PerService                  []ScopedNoFaultServiceSummary `json:"per_service"`
}

// ParseSeverityLevel converts a severity name into its integer level.
func ParseSeverityLevel(raw string) (int, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "high":
		return SeverityHigh, nil
	case "medium":
		return SeverityMedium, nil
	case "low":
		return SeverityLow, nil
	default:
		return 0, fmt.Errorf("invalid severity level %q (want low, medium, or high)", raw)
	}
}

func clampSeverityLevel(level int) int {
	if level < SeverityLow {
		return SeverityLow
	}
	if level > SeverityHigh {
		return SeverityHigh
	}
	return level
}

func normalizeScopedTimeMode(mode string) (string, error) {
	switch mode {
	case "", "historical":
		return "historical", nil
	case "trigger":
		return "trigger", nil
	default:
		return "", fmt.Errorf("time_mode must be %q or %q, got %q", "historical", "trigger", mode)
	}
}

func selectEpisodeStartTimestamp(start EffectiveEpisodeStart, timeMode string) int64 {
	if timeMode == "historical" && start.HistoricalTimestamp > 0 {
		return start.HistoricalTimestamp
	}
	return start.TriggerTimestamp
}

type resolvedScope struct {
	name     string
	untagged bool
}

func resolveScopedScopes(input ScopedInput) []resolvedScope {
	set := make(map[string]struct{}, len(input.Services))
	for _, svc := range input.Services {
		svc = strings.TrimSpace(svc)
		if svc != "" {
			set[svc] = struct{}{}
		}
	}
	hasWorkload := false
	for _, tr := range input.Transitions {
		if tr.ScopeKind == ScopeKindService {
			svc := strings.TrimSpace(tr.Service)
			if svc != "" {
				set[svc] = struct{}{}
			}
		} else if tr.ScopeKind == ScopeKindWorkload {
			hasWorkload = true
		}
	}
	if len(set) == 0 {
		return []resolvedScope{{name: "_host", untagged: true}}
	}
	services := make([]string, 0, len(set))
	for svc := range set {
		services = append(services, svc)
	}
	sort.Strings(services)
	scopes := make([]resolvedScope, 0, len(services)+1)
	for _, svc := range services {
		scopes = append(scopes, resolvedScope{name: svc})
	}
	if hasWorkload {
		scopes = append(scopes, resolvedScope{name: "_untagged", untagged: true})
	}
	return scopes
}

// BuildEffectiveServiceTimelines replays service, host, and workload transitions into
// per-service effective High starts and contiguous intervals.
func BuildEffectiveServiceTimelines(input ScopedInput) []EffectiveServiceTimeline {
	scopes := resolveScopedScopes(input)
	hostMax := clampSeverityLevel(input.HostMaxSeverity)

	sorted := make([]ScopedTransition, len(input.Transitions))
	copy(sorted, input.Transitions)
	sort.SliceStable(sorted, func(i, j int) bool {
		return sorted[i].Timestamp < sorted[j].Timestamp
	})

	maxTS := input.TimelineEnd
	for _, tr := range sorted {
		if tr.Timestamp > maxTS {
			maxTS = tr.Timestamp
		}
	}

	timelines := make([]EffectiveServiceTimeline, 0, len(scopes))
	for _, scope := range scopes {
		var (
			svcLevel      int
			hostLevel     int
			workloadLevel int
			isOpen        bool
			openStart     int64
			starts        []EffectiveEpisodeStart
			intervals     []EffectiveInterval
		)

		effectiveAt := func() int {
			if scope.untagged {
				return max(hostLevel, workloadLevel)
			}
			hostEff := hostLevel
			if hostEff > hostMax {
				hostEff = hostMax
			}
			return max(svcLevel, hostEff)
		}

		for i := 0; i < len(sorted); {
			ts := sorted[i].Timestamp
			prevEffective := effectiveAt()

			var minHistTS int64
			j := i
			for j < len(sorted) && sorted[j].Timestamp == ts {
				tr := sorted[j]
				toLevel := clampSeverityLevel(tr.ToLevel)
				contributesHigh := false
				switch tr.ScopeKind {
				case ScopeKindHost:
					hostLevel = toLevel
					contributesHigh = toLevel >= SeverityHigh && (scope.untagged || hostMax >= SeverityHigh)
				case ScopeKindWorkload:
					workloadLevel = toLevel
					contributesHigh = scope.untagged && toLevel >= SeverityHigh
				case ScopeKindService:
					if !scope.untagged && strings.TrimSpace(tr.Service) == scope.name {
						svcLevel = toLevel
						contributesHigh = toLevel >= SeverityHigh
					}
				}
				if contributesHigh {
					hist := tr.HistoricalTimestamp
					if hist <= 0 {
						hist = tr.Timestamp
					}
					if minHistTS == 0 || hist < minHistTS {
						minHistTS = hist
					}
				}
				j++
			}

			newEffective := effectiveAt()

			if prevEffective < SeverityHigh && newEffective == SeverityHigh {
				if minHistTS <= 0 {
					minHistTS = ts
				}
				starts = append(starts, EffectiveEpisodeStart{
					TriggerTimestamp:    ts,
					HistoricalTimestamp: minHistTS,
				})
				openStart = ts
				isOpen = true
			} else if prevEffective == SeverityHigh && newEffective < SeverityHigh && isOpen {
				if ts > openStart {
					intervals = append(intervals, EffectiveInterval{Start: openStart, End: ts})
				}
				isOpen = false
			}
			i = j
		}

		if isOpen {
			endTS := maxTS
			if endTS < openStart {
				endTS = openStart
			}
			if endTS > openStart {
				intervals = append(intervals, EffectiveInterval{Start: openStart, End: endTS})
			}
		}

		timelines = append(timelines, EffectiveServiceTimeline{
			Service:   scope.name,
			Starts:    starts,
			Intervals: intervals,
		})
	}

	return timelines
}

func clipIntervalsSeconds(intervals []EffectiveInterval, windowStart, windowEnd float64) float64 {
	if windowEnd <= windowStart {
		return 0
	}
	var total float64
	for _, iv := range intervals {
		s := math.Max(float64(iv.Start), windowStart)
		e := math.Min(float64(iv.End), windowEnd)
		if e > s {
			total += e - s
		}
	}
	return total
}

// ScoreScopedFaults computes fixed-N effective-service F1 and elevated service-time % for a faulted scenario.
func ScoreScopedFaults(input ScopedInput, baselineStart, baselineEnd, disruptionStart, cooldownStart, cooldownEnd int64, sigma float64, timeMode string) (*ScopedScoreResult, error) {
	if sigma <= 0 || math.IsNaN(sigma) || math.IsInf(sigma, 0) {
		return nil, fmt.Errorf("sigma must be positive, got %f", sigma)
	}
	if disruptionStart <= 0 {
		return nil, fmt.Errorf("disruptionStart must be positive, got %d", disruptionStart)
	}
	if cooldownStart <= disruptionStart || cooldownEnd <= cooldownStart {
		return nil, errors.New("requires disruptionStart < cooldownStart < cooldownEnd")
	}
	mode, err := normalizeScopedTimeMode(timeMode)
	if err != nil {
		return nil, err
	}

	if input.TimelineEnd < cooldownEnd {
		input.TimelineEnd = cooldownEnd
	}
	timelines := BuildEffectiveServiceTimelines(input)
	n := len(timelines)
	recoveryQuietStart := cooldownEnd - (cooldownEnd-cooldownStart)/2
	recoveryQuietDuration := cooldownEnd - recoveryQuietStart

	var baselineDuration int64
	effectiveBaselineEnd := baselineEnd
	if effectiveBaselineEnd <= baselineStart {
		effectiveBaselineEnd = disruptionStart
	}
	if baselineStart > 0 && effectiveBaselineEnd > baselineStart {
		baselineDuration = effectiveBaselineEnd - baselineStart
	}

	result := &ScopedScoreResult{
		ScoringVersion:               "scoped-high-severity-onset-recovery-v1",
		TimeMode:                     mode,
		Alpha:                        -1,
		ServiceCount:                 n,
		RecoveryStart:                cooldownStart,
		RecoveryEnd:                  cooldownEnd,
		RecoveryQuietStart:           recoveryQuietStart,
		RecoveryQuietDurationSeconds: recoveryQuietDuration,
		BaselineDurationSeconds:      baselineDuration,
		Sigma:                        sigma,
	}

	type candidateStart struct {
		svcIdx int
		start  int64
	}
	var nonWarmup []candidateStart
	onsetIdx := -1
	var onsetTS int64
	perService := make([]ScopedFaultServiceSummary, n)

	for svcIdx, tl := range timelines {
		perService[svcIdx].Service = tl.Service
		for _, ep := range tl.Starts {
			if baselineStart > 0 && ep.TriggerTimestamp < baselineStart {
				result.NumFilteredWarmup++
				continue
			}
			ts := selectEpisodeStartTimestamp(ep, mode)
			perService[svcIdx].EpisodeStarts = append(perService[svcIdx].EpisodeStarts, ts)
			idx := len(nonWarmup)
			nonWarmup = append(nonWarmup, candidateStart{svcIdx: svcIdx, start: ts})
			if ts >= disruptionStart && ts < cooldownStart {
				if onsetIdx == -1 || ts < onsetTS {
					onsetIdx = idx
					onsetTS = ts
				}
			}
		}
	}

	if onsetIdx >= 0 {
		overlap := HalfGaussianOverlap(onsetTS, disruptionStart, sigma)
		result.TP = overlap
		result.FN = 1.0 - overlap
		result.OnsetService = timelines[nonWarmup[onsetIdx].svcIdx].Service
		result.OnsetTimestamp = onsetTS
		perService[nonWarmup[onsetIdx].svcIdx].OnsetTimestamp = onsetTS
	} else {
		result.TP = 0
		result.FN = 1.0
	}

	for i, c := range nonWarmup {
		if i == onsetIdx {
			continue
		}
		p := c.start
		if p >= cooldownEnd {
			result.NumFilteredOutsideScenario++
		} else if p >= recoveryQuietStart {
			result.RecoveryServiceFPs++
			perService[c.svcIdx].RecoveryFPs++
		} else if p >= cooldownStart {
			result.NumFilteredRecovery++
		} else if p < disruptionStart {
			result.BaselineServiceFPs++
			perService[c.svcIdx].BaselineFPs++
		} else {
			result.NumFilteredCascading++
		}
	}

	nf := float64(n)
	result.AvgBaselineFPPerService = float64(result.BaselineServiceFPs) / nf
	result.AvgRecoveryFPPerService = float64(result.RecoveryServiceFPs) / nf
	result.FP = result.AvgBaselineFPPerService + result.AvgRecoveryFPPerService

	if result.TP+result.FP > 0 {
		result.Precision = result.TP / (result.TP + result.FP)
	}
	if result.TP+result.FN > 0 {
		result.Recall = result.TP / (result.TP + result.FN)
	}
	if result.Precision+result.Recall > 0 {
		result.F1 = 2 * result.Precision * result.Recall / (result.Precision + result.Recall)
	}
	if baselineDuration > 0 {
		result.Alpha = result.AvgBaselineFPPerService / float64(baselineDuration)
	}

	totalQuietDuration := float64(baselineDuration + recoveryQuietDuration)
	var baselineOverlap, recoveryOverlap float64
	for svcIdx, tl := range timelines {
		var svcBaseOverlap, svcRecOverlap float64
		if baselineDuration > 0 {
			svcBaseOverlap = clipIntervalsSeconds(tl.Intervals, float64(baselineStart), float64(effectiveBaselineEnd))
			baselineOverlap += svcBaseOverlap
			perService[svcIdx].BaselineElevatedTimePct = 100 * svcBaseOverlap / float64(baselineDuration)
		}
		svcRecOverlap = clipIntervalsSeconds(tl.Intervals, float64(recoveryQuietStart), float64(cooldownEnd))
		recoveryOverlap += svcRecOverlap
		perService[svcIdx].ElevatedSeconds = svcBaseOverlap + svcRecOverlap
		if recoveryQuietDuration > 0 {
			perService[svcIdx].RecoveryQuietElevatedTimePct = 100 * svcRecOverlap / float64(recoveryQuietDuration)
		}
		if totalQuietDuration > 0 {
			perService[svcIdx].ElevatedTimePct = 100 * (svcBaseOverlap + svcRecOverlap) / totalQuietDuration
		}
	}
	result.PerService = perService
	if baselineDuration > 0 {
		result.BaselineElevatedServiceTimePct = 100 * baselineOverlap / (nf * float64(baselineDuration))
	}
	if recoveryQuietDuration > 0 {
		result.RecoveryQuietElevatedServiceTimePct = 100 * recoveryOverlap / (nf * float64(recoveryQuietDuration))
	}
	if totalQuietDuration > 0 {
		result.ElevatedServiceTimePct = 100 * (baselineOverlap + recoveryOverlap) / (nf * totalQuietDuration)
	}

	return result, nil
}

// ScoreScopedNoFaults computes fixed-N effective-service false positives and elevated service-time % for a healthy scenario.
func ScoreScopedNoFaults(input ScopedInput, episode HealthyEpisode, timeMode string) (*ScopedNoFaultResult, error) {
	start, end, err := HealthyWindow(episode)
	if err != nil {
		return nil, err
	}
	mode, err := normalizeScopedTimeMode(timeMode)
	if err != nil {
		return nil, err
	}

	ceilEnd := int64(math.Ceil(end))
	if ceilEnd > input.TimelineEnd {
		input.TimelineEnd = ceilEnd
	}
	timelines := BuildEffectiveServiceTimelines(input)
	n := len(timelines)
	duration := end - start

	result := &ScopedNoFaultResult{
		Mode:                      "no_faults",
		ScoringVersion:            "scoped-high-severity-nofault-v1",
		TimeMode:                  mode,
		ServiceCount:              n,
		EvaluationDurationSeconds: duration,
		EvaluationWindow:          episode.EvaluationWindow,
		PerService:                make([]ScopedNoFaultServiceSummary, 0, n),
	}

	var totalElevated float64
	for _, tl := range timelines {
		summary := ScopedNoFaultServiceSummary{
			Service: tl.Service,
		}
		for _, ep := range tl.Starts {
			ts := selectEpisodeStartTimestamp(ep, mode)
			if float64(ts) < start {
				result.NumFilteredWarmup++
			} else if float64(ts) >= end {
				result.NumFilteredOutsideScenario++
			} else {
				summary.FalsePositives++
				summary.EpisodeStarts = append(summary.EpisodeStarts, ts)
				result.TotalServiceFalsePositives++
			}
		}
		overlap := clipIntervalsSeconds(tl.Intervals, start, end)
		summary.ElevatedSeconds = overlap
		if duration > 0 {
			summary.ElevatedTimePct = 100 * overlap / duration
		}
		totalElevated += overlap
		result.PerService = append(result.PerService, summary)
	}

	nf := float64(n)
	result.AvgFalsePositivesPerService = float64(result.TotalServiceFalsePositives) / nf
	if duration > 0 {
		result.ElevatedServiceTimePct = 100 * totalElevated / (nf * duration)
	}
	return result, nil
}
