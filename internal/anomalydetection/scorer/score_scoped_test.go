// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package main

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/DataDog/datadog-agent/internal/anomalydetection/scorer/scoring"
)

func TestScoreScopedFaultsFile_MissingScopedOutputFailsClosed(t *testing.T) {
	dir := t.TempDir()
	outPath := filepath.Join(dir, "out.json")
	payload := ObserverOutput{
		Metadata: ObserverMetadata{
			Scenario:      "demo",
			TimelineStart: 1000,
			TimelineEnd:   2500,
		},
		AnomalyPeriods: []ObserverCorrelation{},
	}
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if err := os.WriteFile(outPath, data, 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := scoreScopedFaultsFile(outPath, 0, dir, 30.0, "historical"); err == nil {
		t.Fatal("expected error when scoped_output is missing")
	}

	// Null transitions must also fail closed in both fault and no-fault modes.
	nullTransitionsPath := filepath.Join(dir, "null_transitions.json")
	nullPayload := `{"metadata":{"scenario":"demo","timeline_start":1000,"timeline_end":2500,"stats":{"input_metrics_count":10}},"anomaly_periods":[],"scoped_output":{"host_max_severity":"high","host_and_workload_enabled":true,"services":["svc-a"],"transitions":null}}`
	if err := os.WriteFile(nullTransitionsPath, []byte(nullPayload), 0o600); err != nil {
		t.Fatalf("write nullTransitions: %v", err)
	}
	if _, err := scoreScopedFaultsFile(nullTransitionsPath, 0, dir, 30.0, "historical"); err == nil {
		t.Fatal("expected error when scoped_output.transitions is null in fault mode")
	}
	if _, err := scoreScopedNoFaultsFile(nullTransitionsPath, dir, "historical"); err == nil {
		t.Fatal("expected error when scoped_output.transitions is null in no-fault mode")
	}
}

func TestScoreScopedFaultsFile_AndNoFaultsFile(t *testing.T) {
	dir := t.TempDir()
	faultDir := filepath.Join(dir, "faulted")
	if err := os.MkdirAll(faultDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	epJSON := fmtTimeEpisode(1000, 1600, 1900, 2500)
	if err := os.WriteFile(filepath.Join(faultDir, "episode.json"), []byte(epJSON), 0o600); err != nil {
		t.Fatalf("write episode: %v", err)
	}
	faultOut := ObserverOutput{
		Metadata: ObserverMetadata{
			Scenario:      "faulted",
			TimelineStart: 1000,
			TimelineEnd:   2500,
		},
		AnomalyPeriods: []ObserverCorrelation{},
		ScopedOutput: &ScopedOutputData{
			HostMaxSeverity:        "high",
			HostAndWorkloadEnabled: true,
			Services:               []string{"svc-a", "svc-b"},
			Transitions: []scoring.ScopedTransition{
				{ScopeKind: "service", Service: "svc-a", Timestamp: 1600, HistoricalTimestamp: 1600, FromLevel: 0, ToLevel: 2},
			},
		},
	}
	faultBytes, _ := json.Marshal(faultOut)
	faultPath := filepath.Join(dir, "faulted_out.json")
	if err := os.WriteFile(faultPath, faultBytes, 0o600); err != nil {
		t.Fatalf("write faultOut: %v", err)
	}
	res, err := scoreScopedFaultsFile(faultPath, 0, dir, 30.0, "historical")
	if err != nil {
		t.Fatalf("scoreScopedFaultsFile: %v", err)
	}
	if res.ServiceCount != 2 || res.OnsetService != "svc-a" || math.Abs(res.F1-1.0) > 1e-5 {
		t.Fatalf("unexpected scoped fault result: %+v", res)
	}

	healthyDir := filepath.Join(dir, "healthy")
	if err := os.MkdirAll(healthyDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	healthyEP := map[string]any{
		"mode":        "healthy-control",
		"expectation": "healthy",
		"evaluation_window": map[string]string{
			"start": time.Unix(1000, 0).UTC().Format(time.RFC3339),
			"end":   time.Unix(1600, 0).UTC().Format(time.RFC3339),
		},
	}
	healthyBytes, _ := json.Marshal(healthyEP)
	if err := os.WriteFile(filepath.Join(healthyDir, "episode.json"), healthyBytes, 0o600); err != nil {
		t.Fatalf("write healthy episode: %v", err)
	}
	healthyOut := ObserverOutput{
		Metadata: ObserverMetadata{
			Scenario:      "healthy",
			TimelineStart: 900,
			TimelineEnd:   1600,
			Stats:         json.RawMessage(`{"input_metrics_count": 100}`),
		},
		AnomalyPeriods: []ObserverCorrelation{},
		ScopedOutput: &ScopedOutputData{
			HostMaxSeverity:        "high",
			HostAndWorkloadEnabled: true,
			Services:               []string{"svc-a", "svc-b"},
			Transitions: []scoring.ScopedTransition{
				{ScopeKind: "service", Service: "svc-a", Timestamp: 1200, HistoricalTimestamp: 1200, FromLevel: 0, ToLevel: 2},
				{ScopeKind: "service", Service: "svc-a", Timestamp: 1260, FromLevel: 2, ToLevel: 0},
			},
		},
	}
	healthyOutBytes, _ := json.Marshal(healthyOut)
	healthyOutPath := filepath.Join(dir, "healthy_out.json")
	if err := os.WriteFile(healthyOutPath, healthyOutBytes, 0o600); err != nil {
		t.Fatalf("write healthyOut: %v", err)
	}
	nfRes, err := scoreScopedNoFaultsFile(healthyOutPath, dir, "historical")
	if err != nil {
		t.Fatalf("scoreScopedNoFaultsFile: %v", err)
	}
	if nfRes.ServiceCount != 2 || nfRes.TotalServiceFalsePositives != 1 || math.Abs(nfRes.AvgFalsePositivesPerService-0.5) > 1e-9 {
		t.Fatalf("unexpected scoped no-fault result: %+v", nfRes)
	}
}

func fmtTimeEpisode(baseStart, disStart, coolStart, coolEnd int64) string {
	ep := map[string]any{
		"baseline": map[string]string{
			"start": time.Unix(baseStart, 0).UTC().Format(time.RFC3339),
			"end":   time.Unix(disStart, 0).UTC().Format(time.RFC3339),
		},
		"disruption": map[string]string{
			"start": time.Unix(disStart, 0).UTC().Format(time.RFC3339),
		},
		"cooldown": map[string]string{
			"start": time.Unix(coolStart, 0).UTC().Format(time.RFC3339),
			"end":   time.Unix(coolEnd, 0).UTC().Format(time.RFC3339),
		},
	}
	b, _ := json.Marshal(ep)
	return string(b)
}
