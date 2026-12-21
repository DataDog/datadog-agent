// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"

	"github.com/DataDog/datadog-agent/internal/anomalydetection/scorer/scoring"
)

func scoreScopedFaultsFile(outputPath string, groundTruthTS int64, scenariosDir string, sigma float64, timeMode string) (*scoring.ScopedScoreResult, error) {
	if sigma <= 0 || math.IsNaN(sigma) || math.IsInf(sigma, 0) {
		return nil, fmt.Errorf("sigma must be positive, got %f", sigma)
	}
	data, err := os.ReadFile(outputPath)
	if err != nil {
		return nil, fmt.Errorf("reading output file: %w", err)
	}
	var output ObserverOutput
	if err := json.Unmarshal(data, &output); err != nil {
		return nil, fmt.Errorf("parsing output JSON: %w", err)
	}
	if output.ScopedOutput == nil {
		return nil, errors.New("output file missing scoped_output (re-run testbench with --scoped-scorer)")
	}
	if output.ScopedOutput.Transitions == nil {
		return nil, errors.New("output file missing scoped_output.transitions")
	}

	scenario := output.Metadata.Scenario
	if scenario == "" || filepath.Base(scenario) != scenario || scenario == "." || scenario == ".." {
		return nil, errors.New("output file missing valid metadata.scenario")
	}
	if scenariosDir == "" {
		return nil, errors.New("--scenarios-dir is required for --scoped scoring")
	}
	sm, err := loadScoringMetadata(scenariosDir, scenario)
	if err != nil {
		return nil, fmt.Errorf("loading scoring metadata: %w", err)
	}
	disruptionStart := sm.groundTruthTimestamps[0]
	if groundTruthTS != 0 {
		disruptionStart = groundTruthTS
	}
	if sm.recovery == nil {
		return nil, errors.New("episode.json missing cooldown metadata")
	}
	if disruptionStart >= sm.recovery.Start {
		return nil, errors.New("ground truth onset must be before cooldown.start")
	}

	hostMax, err := scoring.ParseSeverityLevel(output.ScopedOutput.HostMaxSeverity)
	if err != nil {
		return nil, err
	}
	input := scoring.ScopedInput{
		Services:        output.ScopedOutput.Services,
		Transitions:     output.ScopedOutput.Transitions,
		HostMaxSeverity: hostMax,
		TimelineStart:   output.Metadata.TimelineStart,
		TimelineEnd:     output.Metadata.TimelineEnd,
	}
	return scoring.ScoreScopedFaults(
		input,
		sm.baselineStart,
		sm.baselineEnd,
		disruptionStart,
		sm.recovery.Start,
		sm.recovery.End,
		sigma,
		timeMode,
	)
}

func scoreScopedNoFaultsFile(outputPath, scenariosDir, timeMode string) (*scoring.ScopedNoFaultResult, error) {
	data, err := os.ReadFile(outputPath)
	if err != nil {
		return nil, fmt.Errorf("reading output file: %w", err)
	}
	var output ObserverOutput
	if err := json.Unmarshal(data, &output); err != nil {
		return nil, fmt.Errorf("parsing output JSON: %w", err)
	}
	if output.ScopedOutput == nil {
		return nil, errors.New("output file missing scoped_output (re-run testbench with --scoped-scorer)")
	}
	if output.ScopedOutput.Transitions == nil {
		return nil, errors.New("output file missing scoped_output.transitions")
	}
	var stats struct {
		InputMetricsCount int64 `json:"input_metrics_count"`
		InputLogsCount    int64 `json:"input_logs_count"`
	}
	if err := json.Unmarshal(output.Metadata.Stats, &stats); err != nil {
		return nil, fmt.Errorf("invalid replay input statistics: %w", err)
	}
	if stats.InputMetricsCount <= 0 && stats.InputLogsCount <= 0 {
		return nil, errors.New("replay consumed no input")
	}
	scenario := output.Metadata.Scenario
	if scenario == "" || filepath.Base(scenario) != scenario || scenario == "." || scenario == ".." {
		return nil, errors.New("invalid metadata.scenario")
	}
	if scenariosDir == "" {
		return nil, errors.New("--scenarios-dir is required for --scoped scoring")
	}
	epData, err := os.ReadFile(filepath.Join(scenariosDir, scenario, "episode.json"))
	if err != nil {
		return nil, err
	}
	var episode scoring.HealthyEpisode
	if err := json.Unmarshal(epData, &episode); err != nil {
		return nil, err
	}
	hostMax, err := scoring.ParseSeverityLevel(output.ScopedOutput.HostMaxSeverity)
	if err != nil {
		return nil, err
	}
	input := scoring.ScopedInput{
		Services:        output.ScopedOutput.Services,
		Transitions:     output.ScopedOutput.Transitions,
		HostMaxSeverity: hostMax,
		TimelineStart:   output.Metadata.TimelineStart,
		TimelineEnd:     output.Metadata.TimelineEnd,
	}
	return scoring.ScoreScopedNoFaults(input, episode, timeMode)
}
