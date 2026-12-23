// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package scoring

import (
	"fmt"
	"math"
	"reflect"
	"testing"
	"time"
)

func makeServices(count int) []string {
	out := make([]string, 0, count)
	for i := 0; i < count; i++ {
		out = append(out, fmt.Sprintf("svc-%02d", i))
	}
	return out
}

func TestScoreScopedFaults_BlastRadiusAndHostMaxSeverity(t *testing.T) {
	services := makeServices(10)
	baselineStart := int64(1000)
	disruptionStart := int64(1600)
	cooldownStart := int64(1900)
	cooldownEnd := int64(2500)

	// Single-service baseline FP across N=10 yields FP = 0.1.
	res, err := ScoreScopedFaults(ScopedInput{
		Services:        services,
		HostMaxSeverity: SeverityHigh,
		TimelineStart:   baselineStart,
		TimelineEnd:     cooldownEnd,
		Transitions: []ScopedTransition{
			{ScopeKind: ScopeKindService, Service: "svc-00", Timestamp: 1100, HistoricalTimestamp: 1100, FromLevel: SeverityLow, ToLevel: SeverityHigh},
			{ScopeKind: ScopeKindService, Service: "svc-00", Timestamp: 1160, FromLevel: SeverityHigh, ToLevel: SeverityLow},
			{ScopeKind: ScopeKindService, Service: "svc-01", Timestamp: 1600, HistoricalTimestamp: 1600, FromLevel: SeverityLow, ToLevel: SeverityHigh},
			{ScopeKind: ScopeKindService, Service: "svc-01", Timestamp: 1700, FromLevel: SeverityHigh, ToLevel: SeverityLow},
		},
	}, baselineStart, disruptionStart, disruptionStart, cooldownStart, cooldownEnd, 30.0, "historical")
	if err != nil {
		t.Fatalf("ScoreScopedFaults: %v", err)
	}
	if res.ServiceCount != 10 || res.BaselineServiceFPs != 1 {
		t.Fatalf("unexpected counts: %+v", res)
	}
	if math.Abs(res.FP-0.1) > 1e-9 || math.Abs(res.TP-1.0) > 1e-5 {
		t.Fatalf("unexpected TP/FP: %+v", res)
	}
	if res.OnsetService != "svc-01" {
		t.Fatalf("expected onset svc-01, got %q", res.OnsetService)
	}
	if len(res.PerService) != 10 {
		t.Fatalf("expected 10 per-service summaries, got %d", len(res.PerService))
	}
	if res.PerService[0].BaselineFPs != 1 || res.PerService[0].ElevatedSeconds != 60 || res.PerService[1].OnsetTimestamp != 1600 {
		t.Fatalf("unexpected per-service breakdown: svc-00=%+v svc-01=%+v", res.PerService[0], res.PerService[1])
	}

	// Host baseline FP with host_max_severity=high elevates all 10 services -> FP = 1.0.
	hostHighRes, err := ScoreScopedFaults(ScopedInput{
		Services:        services,
		HostMaxSeverity: SeverityHigh,
		TimelineStart:   baselineStart,
		TimelineEnd:     cooldownEnd,
		Transitions: []ScopedTransition{
			{ScopeKind: ScopeKindHost, Timestamp: 1100, HistoricalTimestamp: 1100, FromLevel: SeverityLow, ToLevel: SeverityHigh},
			{ScopeKind: ScopeKindHost, Timestamp: 1160, FromLevel: SeverityHigh, ToLevel: SeverityLow},
			{ScopeKind: ScopeKindService, Service: "svc-01", Timestamp: 1600, HistoricalTimestamp: 1600, FromLevel: SeverityLow, ToLevel: SeverityHigh},
		},
	}, baselineStart, disruptionStart, disruptionStart, cooldownStart, cooldownEnd, 30.0, "historical")
	if err != nil {
		t.Fatalf("hostHighRes: %v", err)
	}
	if hostHighRes.BaselineServiceFPs != 10 || math.Abs(hostHighRes.FP-1.0) > 1e-9 {
		t.Fatalf("expected 10 baseline FPs / FP=1.0, got %+v", hostHighRes)
	}

	// Host baseline FP with host_max_severity=medium never reaches High -> FP = 0.0.
	hostMedRes, err := ScoreScopedFaults(ScopedInput{
		Services:        services,
		HostMaxSeverity: SeverityMedium,
		TimelineStart:   baselineStart,
		TimelineEnd:     cooldownEnd,
		Transitions: []ScopedTransition{
			{ScopeKind: ScopeKindHost, Timestamp: 1100, HistoricalTimestamp: 1100, FromLevel: SeverityLow, ToLevel: SeverityHigh},
			{ScopeKind: ScopeKindHost, Timestamp: 1160, FromLevel: SeverityHigh, ToLevel: SeverityLow},
			{ScopeKind: ScopeKindService, Service: "svc-01", Timestamp: 1600, HistoricalTimestamp: 1600, FromLevel: SeverityLow, ToLevel: SeverityHigh},
		},
	}, baselineStart, disruptionStart, disruptionStart, cooldownStart, cooldownEnd, 30.0, "historical")
	if err != nil {
		t.Fatalf("hostMedRes: %v", err)
	}
	if hostMedRes.BaselineServiceFPs != 0 || math.Abs(hostMedRes.FP-0.0) > 1e-9 {
		t.Fatalf("expected 0 baseline FPs / FP=0.0, got %+v", hostMedRes)
	}
}

func TestBuildEffectiveServiceTimelines_NoDoubleCountOnOverlap(t *testing.T) {
	timelines := BuildEffectiveServiceTimelines(ScopedInput{
		Services:        []string{"svc-a", "svc-b"},
		HostMaxSeverity: SeverityHigh,
		TimelineStart:   1000,
		TimelineEnd:     1500,
		Transitions: []ScopedTransition{
			{ScopeKind: ScopeKindService, Service: "svc-a", Timestamp: 1100, HistoricalTimestamp: 1090, FromLevel: SeverityLow, ToLevel: SeverityHigh},
			{ScopeKind: ScopeKindHost, Timestamp: 1120, HistoricalTimestamp: 1110, FromLevel: SeverityLow, ToLevel: SeverityHigh},
			{ScopeKind: ScopeKindService, Service: "svc-a", Timestamp: 1150, FromLevel: SeverityHigh, ToLevel: SeverityLow},
			{ScopeKind: ScopeKindHost, Timestamp: 1200, FromLevel: SeverityHigh, ToLevel: SeverityLow},
		},
	})
	if len(timelines) != 2 {
		t.Fatalf("expected 2 timelines, got %d", len(timelines))
	}
	// svc-a stays High continuously from 1100 to 1200 with a single start.
	if timelines[0].Service != "svc-a" || len(timelines[0].Starts) != 1 {
		t.Fatalf("unexpected svc-a timeline: %+v", timelines[0])
	}
	if timelines[0].Starts[0] != (EffectiveEpisodeStart{TriggerTimestamp: 1100, HistoricalTimestamp: 1090}) {
		t.Fatalf("unexpected svc-a start: %+v", timelines[0].Starts[0])
	}
	if !reflect.DeepEqual(timelines[0].Intervals, []EffectiveInterval{{Start: 1100, End: 1200}}) {
		t.Fatalf("unexpected svc-a intervals: %+v", timelines[0].Intervals)
	}

	// Quiet svc-b is included and inherits host High from 1120 to 1200.
	if timelines[1].Service != "svc-b" || len(timelines[1].Starts) != 1 {
		t.Fatalf("unexpected svc-b timeline: %+v", timelines[1])
	}
	if timelines[1].Starts[0] != (EffectiveEpisodeStart{TriggerTimestamp: 1120, HistoricalTimestamp: 1110}) {
		t.Fatalf("unexpected svc-b start: %+v", timelines[1].Starts[0])
	}
	if !reflect.DeepEqual(timelines[1].Intervals, []EffectiveInterval{{Start: 1120, End: 1200}}) {
		t.Fatalf("unexpected svc-b intervals: %+v", timelines[1].Intervals)
	}
}

func TestScoreScopedFaults_ZeroServicesFallbackAndTimeModes(t *testing.T) {
	res, err := ScoreScopedFaults(ScopedInput{
		Services:        nil,
		HostMaxSeverity: SeverityHigh,
		TimelineStart:   1000,
		TimelineEnd:     2500,
		Transitions: []ScopedTransition{
			{ScopeKind: ScopeKindHost, Timestamp: 1630, HistoricalTimestamp: 1600, FromLevel: SeverityLow, ToLevel: SeverityHigh},
			{ScopeKind: ScopeKindHost, Timestamp: 1700, FromLevel: SeverityHigh, ToLevel: SeverityLow},
		},
	}, 1000, 1600, 1600, 1900, 2500, 30.0, "historical")
	if err != nil {
		t.Fatalf("ScoreScopedFaults: %v", err)
	}
	if res.ServiceCount != 1 || res.OnsetService != "_host" || res.OnsetTimestamp != 1600 || math.Abs(res.TP-1.0) > 1e-5 {
		t.Fatalf("unexpected historical result: %+v", res)
	}
	if len(res.PerService) != 1 || res.PerService[0].Service != "_host" || res.PerService[0].OnsetTimestamp != 1600 {
		t.Fatalf("unexpected _host per-service summary: %+v", res.PerService)
	}

	trigRes, err := ScoreScopedFaults(ScopedInput{
		Services:        nil,
		HostMaxSeverity: SeverityHigh,
		TimelineStart:   1000,
		TimelineEnd:     2500,
		Transitions: []ScopedTransition{
			{ScopeKind: ScopeKindHost, Timestamp: 1630, HistoricalTimestamp: 1600, FromLevel: SeverityLow, ToLevel: SeverityHigh},
			{ScopeKind: ScopeKindHost, Timestamp: 1700, FromLevel: SeverityHigh, ToLevel: SeverityLow},
		},
	}, 1000, 1600, 1600, 1900, 2500, 30.0, "trigger")
	if err != nil {
		t.Fatalf("ScoreScopedFaults trigger: %v", err)
	}
	if trigRes.OnsetTimestamp != 1630 || trigRes.TP >= 1.0 {
		t.Fatalf("unexpected trigger result: %+v", trigRes)
	}
}

func TestScoreScopedFaults_PerServiceSummary(t *testing.T) {
	baselineStart := int64(1000)
	disruptionStart := int64(1600)
	cooldownStart := int64(1900)
	cooldownEnd := int64(2500)
	// baselineDuration = 600, recoveryQuietStart = 2200, recoveryQuietDuration = 300, totalQuietDuration = 900.
	res, err := ScoreScopedFaults(ScopedInput{
		Services:        []string{"svc-b", "svc-a"},
		HostMaxSeverity: SeverityHigh,
		TimelineStart:   800,
		TimelineEnd:     2600,
		Transitions: []ScopedTransition{
			// Warmup start on svc-a filtered, but interval stays open into baseline for 30s.
			{ScopeKind: ScopeKindService, Service: "svc-a", Timestamp: 900, HistoricalTimestamp: 900, FromLevel: SeverityLow, ToLevel: SeverityHigh},
			{ScopeKind: ScopeKindService, Service: "svc-a", Timestamp: 1030, FromLevel: SeverityHigh, ToLevel: SeverityLow},
			// Onset on svc-a during disruption, plus a recovery-quiet FP.
			{ScopeKind: ScopeKindService, Service: "svc-a", Timestamp: 1610, HistoricalTimestamp: 1605, FromLevel: SeverityLow, ToLevel: SeverityHigh},
			{ScopeKind: ScopeKindService, Service: "svc-a", Timestamp: 1700, FromLevel: SeverityHigh, ToLevel: SeverityLow},
			{ScopeKind: ScopeKindService, Service: "svc-a", Timestamp: 2250, HistoricalTimestamp: 2250, FromLevel: SeverityLow, ToLevel: SeverityHigh},
			{ScopeKind: ScopeKindService, Service: "svc-a", Timestamp: 2340, FromLevel: SeverityHigh, ToLevel: SeverityLow},
			// Untagged workload timeline adds _untagged at the end with 1 baseline FP and 60s elevated.
			{ScopeKind: ScopeKindWorkload, Timestamp: 1200, HistoricalTimestamp: 1200, FromLevel: SeverityLow, ToLevel: SeverityHigh},
			{ScopeKind: ScopeKindWorkload, Timestamp: 1260, FromLevel: SeverityHigh, ToLevel: SeverityLow},
		},
	}, baselineStart, disruptionStart, disruptionStart, cooldownStart, cooldownEnd, 30.0, "historical")
	if err != nil {
		t.Fatalf("ScoreScopedFaults: %v", err)
	}

	if len(res.PerService) != 3 || res.ServiceCount != 3 {
		t.Fatalf("expected 3 per-service entries, got len=%d ServiceCount=%d", len(res.PerService), res.ServiceCount)
	}
	if res.PerService[0].Service != "svc-a" || res.PerService[1].Service != "svc-b" || res.PerService[2].Service != "_untagged" {
		t.Fatalf("unexpected service order: %+v", res.PerService)
	}

	svcA := res.PerService[0]
	if svcA.BaselineFPs != 0 || svcA.RecoveryFPs != 1 || svcA.OnsetTimestamp != 1605 {
		t.Fatalf("unexpected svc-a counts: %+v", svcA)
	}
	if !reflect.DeepEqual(svcA.EpisodeStarts, []int64{1605, 2250}) {
		t.Fatalf("unexpected svc-a episode starts: %+v", svcA.EpisodeStarts)
	}
	if math.Abs(svcA.ElevatedSeconds-120) > 1e-9 ||
		math.Abs(svcA.BaselineElevatedTimePct-5.0) > 1e-9 ||
		math.Abs(svcA.RecoveryQuietElevatedTimePct-30.0) > 1e-9 ||
		math.Abs(svcA.ElevatedTimePct-(120.0/900.0*100.0)) > 1e-9 {
		t.Fatalf("unexpected svc-a elevated metrics: %+v", svcA)
	}

	// Quiet svc-b must appear with zeroed stats.
	svcB := res.PerService[1]
	if svcB.BaselineFPs != 0 || svcB.RecoveryFPs != 0 || svcB.ElevatedSeconds != 0 ||
		svcB.ElevatedTimePct != 0 || svcB.OnsetTimestamp != 0 || len(svcB.EpisodeStarts) != 0 {
		t.Fatalf("expected quiet svc-b to be zeroed, got %+v", svcB)
	}

	untagged := res.PerService[2]
	if untagged.BaselineFPs != 1 || untagged.RecoveryFPs != 0 || untagged.OnsetTimestamp != 0 ||
		!reflect.DeepEqual(untagged.EpisodeStarts, []int64{1200}) ||
		math.Abs(untagged.ElevatedSeconds-60) > 1e-9 ||
		math.Abs(untagged.BaselineElevatedTimePct-10.0) > 1e-9 ||
		math.Abs(untagged.ElevatedTimePct-(60.0/900.0*100.0)) > 1e-9 {
		t.Fatalf("unexpected _untagged summary: %+v", untagged)
	}

	// Verify per-service sums match scenario aggregates.
	var sumBaseFP, sumRecFP int
	var sumElevatedPct, sumBasePct, sumRecPct float64
	for _, svc := range res.PerService {
		sumBaseFP += svc.BaselineFPs
		sumRecFP += svc.RecoveryFPs
		sumElevatedPct += svc.ElevatedTimePct
		sumBasePct += svc.BaselineElevatedTimePct
		sumRecPct += svc.RecoveryQuietElevatedTimePct
	}
	if sumBaseFP != res.BaselineServiceFPs || sumRecFP != res.RecoveryServiceFPs {
		t.Fatalf("FP sum mismatch: base=%d/%d rec=%d/%d", sumBaseFP, res.BaselineServiceFPs, sumRecFP, res.RecoveryServiceFPs)
	}
	n := float64(res.ServiceCount)
	if math.Abs(sumElevatedPct/n-res.ElevatedServiceTimePct) > 1e-9 ||
		math.Abs(sumBasePct/n-res.BaselineElevatedServiceTimePct) > 1e-9 ||
		math.Abs(sumRecPct/n-res.RecoveryQuietElevatedServiceTimePct) > 1e-9 {
		t.Fatalf("elevated pct average mismatch: avg=(%.6f, %.6f, %.6f) res=(%.6f, %.6f, %.6f)",
			sumElevatedPct/n, sumBasePct/n, sumRecPct/n,
			res.ElevatedServiceTimePct, res.BaselineElevatedServiceTimePct, res.RecoveryQuietElevatedServiceTimePct)
	}
}

func TestScoreScopedNoFaults_WarmupOpenIntervalAndAvgFP(t *testing.T) {
	start := time.Unix(1000, 0).UTC()
	end := time.Unix(1600, 0).UTC()
	episode := HealthyEpisode{
		Mode:        "healthy-control",
		Expectation: "healthy",
		EvaluationWindow: &Window{
			Start: start.Format(time.RFC3339),
			End:   end.Format(time.RFC3339),
		},
	}

	res, err := ScoreScopedNoFaults(ScopedInput{
		Services:        []string{"svc-a", "svc-b", "svc-c", "svc-d"},
		HostMaxSeverity: SeverityHigh,
		TimelineStart:   800,
		TimelineEnd:     1700,
		Transitions: []ScopedTransition{
			// Warmup start before 1000, stays open until 1150 -> 150s elevated in window, 0 FP starts.
			{ScopeKind: ScopeKindService, Service: "svc-a", Timestamp: 900, HistoricalTimestamp: 900, FromLevel: SeverityLow, ToLevel: SeverityHigh},
			{ScopeKind: ScopeKindService, Service: "svc-a", Timestamp: 1150, FromLevel: SeverityHigh, ToLevel: SeverityLow},
			// In-window FP on svc-b for 60s.
			{ScopeKind: ScopeKindService, Service: "svc-b", Timestamp: 1200, HistoricalTimestamp: 1200, FromLevel: SeverityLow, ToLevel: SeverityHigh},
			{ScopeKind: ScopeKindService, Service: "svc-b", Timestamp: 1260, FromLevel: SeverityHigh, ToLevel: SeverityLow},
			// Post-window start filtered.
			{ScopeKind: ScopeKindService, Service: "svc-c", Timestamp: 1600, HistoricalTimestamp: 1600, FromLevel: SeverityLow, ToLevel: SeverityHigh},
		},
	}, episode, "historical")
	if err != nil {
		t.Fatalf("ScoreScopedNoFaults: %v", err)
	}
	if res.ServiceCount != 4 || res.TotalServiceFalsePositives != 1 || math.Abs(res.AvgFalsePositivesPerService-0.25) > 1e-9 {
		t.Fatalf("unexpected no-fault counts: %+v", res)
	}
	if res.NumFilteredWarmup != 1 || res.NumFilteredOutsideScenario != 1 {
		t.Fatalf("unexpected filter counts: %+v", res)
	}
	// Total elevated seconds = 150 + 60 = 210 across 4 * 600 = 2400 service-seconds -> 8.75%.
	if math.Abs(res.ElevatedServiceTimePct-8.75) > 1e-9 {
		t.Fatalf("expected 8.75%% elevated, got %.4f", res.ElevatedServiceTimePct)
	}
}

func TestBuildEffectiveServiceTimelines_WorkloadOnlyUntaggedAndHostFallbackUncapped(t *testing.T) {
	// When tagged services exist, workload transitions create an _untagged timeline
	// without broadcasting to tagged services, and _untagged does not cap host.
	timelines := BuildEffectiveServiceTimelines(ScopedInput{
		Services:        []string{"svc-a", "svc-b"},
		HostMaxSeverity: SeverityMedium,
		TimelineStart:   1000,
		TimelineEnd:     1500,
		Transitions: []ScopedTransition{
			{ScopeKind: ScopeKindWorkload, Timestamp: 1100, HistoricalTimestamp: 1095, FromLevel: SeverityLow, ToLevel: SeverityHigh},
			{ScopeKind: ScopeKindWorkload, Timestamp: 1200, FromLevel: SeverityHigh, ToLevel: SeverityLow},
			{ScopeKind: ScopeKindHost, Timestamp: 1300, HistoricalTimestamp: 1300, FromLevel: SeverityLow, ToLevel: SeverityHigh},
		},
	})
	if len(timelines) != 3 {
		t.Fatalf("expected 3 timelines (svc-a, svc-b, _untagged), got %d", len(timelines))
	}
	if len(timelines[0].Starts) != 0 || len(timelines[1].Starts) != 0 {
		t.Fatalf("expected tagged services not to inherit workload or capped host, got %+v %+v", timelines[0], timelines[1])
	}
	untagged := timelines[2]
	if untagged.Service != "_untagged" || len(untagged.Starts) != 2 {
		t.Fatalf("expected _untagged with 2 starts (workload + uncapped host), got %+v", untagged)
	}

	// Zero-service fallback _host is also uncapped by host_max_severity.
	hostOnly := BuildEffectiveServiceTimelines(ScopedInput{
		Services:        nil,
		HostMaxSeverity: SeverityMedium,
		TimelineStart:   1000,
		TimelineEnd:     1500,
		Transitions: []ScopedTransition{
			{ScopeKind: ScopeKindHost, Timestamp: 1200, HistoricalTimestamp: 1200, FromLevel: SeverityLow, ToLevel: SeverityHigh},
		},
	})
	if len(hostOnly) != 1 || hostOnly[0].Service != "_host" || len(hostOnly[0].Starts) != 1 {
		t.Fatalf("expected uncapped _host fallback with 1 start, got %+v", hostOnly)
	}
}
func TestScoreScopedFaults_ExplicitBaselineEnd(t *testing.T) {
	// baseline.end (1500) precedes disruption.start (1600); duration and clipping must use 1500.
	res, err := ScoreScopedFaults(ScopedInput{
		Services:        []string{"svc-a"},
		HostMaxSeverity: SeverityHigh,
		TimelineStart:   1000,
		TimelineEnd:     2500,
		Transitions: []ScopedTransition{
			{ScopeKind: ScopeKindService, Service: "svc-a", Timestamp: 1450, HistoricalTimestamp: 1450, FromLevel: SeverityLow, ToLevel: SeverityHigh},
			{ScopeKind: ScopeKindService, Service: "svc-a", Timestamp: 1550, FromLevel: SeverityHigh, ToLevel: SeverityLow},
		},
	}, 1000, 1500, 1600, 1900, 2500, 30.0, "historical")
	if err != nil {
		t.Fatalf("ScoreScopedFaults: %v", err)
	}
	if res.BaselineDurationSeconds != 500 {
		t.Fatalf("expected BaselineDurationSeconds=500, got %d", res.BaselineDurationSeconds)
	}
	// Elevated in [1000, 1500) is 50s out of 500s -> 10%.
	if math.Abs(res.BaselineElevatedServiceTimePct-10.0) > 1e-9 {
		t.Fatalf("expected 10%% baseline elevated time, got %.4f", res.BaselineElevatedServiceTimePct)
	}
}

func TestScoreScopedNoFaults_FractionalEndPreserved(t *testing.T) {
	start := time.Unix(1000, 0).UTC()
	end := time.Unix(1200, 750_000_000).UTC()
	episode := HealthyEpisode{
		Mode:        "healthy-control",
		Expectation: "healthy",
		EvaluationWindow: &Window{
			Start: start.Format(time.RFC3339Nano),
			End:   end.Format(time.RFC3339Nano),
		},
	}
	res, err := ScoreScopedNoFaults(ScopedInput{
		Services:        []string{"svc-a"},
		HostMaxSeverity: SeverityHigh,
		TimelineStart:   900,
		TimelineEnd:     1200,
		Transitions: []ScopedTransition{
			{ScopeKind: ScopeKindService, Service: "svc-a", Timestamp: 1100, HistoricalTimestamp: 1100, FromLevel: SeverityLow, ToLevel: SeverityHigh},
		},
	}, episode, "historical")
	if err != nil {
		t.Fatalf("ScoreScopedNoFaults: %v", err)
	}
	if math.Abs(res.PerService[0].ElevatedSeconds-100.75) > 1e-6 {
		t.Fatalf("expected 100.75s elevated, got %.6f", res.PerService[0].ElevatedSeconds)
	}
}
