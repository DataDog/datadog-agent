// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package main provides a standalone scorer for anomaly detection eval output.
// It has three mutually exclusive scoring modes:
//
//   - Default (F1 scoring): Reads high-severity anomaly_scorer episodes from headless output,
//     resolves ground truth timestamps from the scenario's episode.json, and computes
//     a Gaussian F1 score measuring whether the disruption was detected at the right time.
//
//   - --score-no-faults: Counts unique High episode starts inside an explicitly
//     labelled healthy evaluation window, excluding warmup.
//
//   - --score-tp (TP metric scoring): Reads a headless output JSON produced with the
//     passthrough correlator, loads metric ground truth from ground_truth.json, and
//     classifies each detected anomaly by metric name match. Measures whether the
//     right metrics were flagged. Requires passthrough output because it extracts
//     metric names from each anomaly's Source field.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
)

func main() {
	outputPath := flag.String("input", "", "Path to headless output JSON to score (required)")
	scenariosDir := flag.String("scenarios-dir", "./comp/anomalydetection/observer/scenarios", "Directory containing scenario subdirectories (for episode.json lookup)")
	groundTruthTS := flag.Int64("ground-truth-ts", 0, "Ground truth disruption onset timestamp in unix seconds (overrides episode.json)")
	sigma := flag.Float64("sigma", 30.0, "Gaussian width in seconds")
	timeMode := flag.String("time-mode", timeModeHistorical, "Episode timestamp used for scoring: historical (default) or trigger")
	jsonOutput := flag.Bool("json", false, "Output result as JSON")
	scoreTP := flag.Bool("score-tp", false, "Score true positive detection using metric ground truth from ground_truth.json. Requires passthrough correlator output.")
	scoreNoFault := flag.Bool("score-no-faults", false, "Count High-severity episode starts inside an explicitly healthy evaluation window")
	scoreScoped := flag.Bool("scoped", false, "Score effective per-service timelines from scoped_output")
	flag.Parse()
	if *scoreNoFault && (*scoreTP || *groundTruthTS != 0) {
		fmt.Fprintln(os.Stderr, "--score-no-faults cannot be combined with --score-tp or --ground-truth-ts")
		os.Exit(1)
	}
	if *scoreScoped && *scoreTP {
		fmt.Fprintln(os.Stderr, "--scoped cannot be combined with --score-tp")
		os.Exit(1)
	}

	if *outputPath == "" {
		fmt.Fprintf(os.Stderr, "Usage: anomalydetection-scorer --input <path> [--scenarios-dir <dir>] [--ground-truth-ts <unix>] [--sigma <seconds>] [--time-mode historical|trigger] [--scoped] [--score-tp | --score-no-faults] [--json]\n")
		os.Exit(1)
	}
	mode, err := normalizeTimeMode(*timeMode)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Invalid --time-mode: %v\n", err)
		os.Exit(1)
	}

	if *scoreScoped && *scoreNoFault {
		result, err := scoreScopedNoFaultsFile(*outputPath, *scenariosDir, mode)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Scoped no-fault scoring failed: %v\n", err)
			os.Exit(1)
		}
		if *jsonOutput {
			data, err := json.Marshal(result)
			if err != nil {
				fmt.Fprintf(os.Stderr, "JSON marshal failed: %v\n", err)
				os.Exit(1)
			}
			fmt.Println(string(data))
		} else {
			fmt.Printf("Scoped no-fault evaluation\n")
			fmt.Printf("  Services:            %d\n", result.ServiceCount)
			fmt.Printf("  Avg FP per service:  %.4f (%d total)\n", result.AvgFalsePositivesPerService, result.TotalServiceFalsePositives)
			fmt.Printf("  Elevated service %%:  %.2f%%\n", result.ElevatedServiceTimePct)
		}
		return
	}

	if *scoreScoped {
		result, err := scoreScopedFaultsFile(*outputPath, *groundTruthTS, *scenariosDir, *sigma, mode)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Scoped scoring failed: %v\n", err)
			os.Exit(1)
		}
		if *jsonOutput {
			data, err := json.Marshal(result)
			if err != nil {
				fmt.Fprintf(os.Stderr, "JSON marshal failed: %v\n", err)
				os.Exit(1)
			}
			fmt.Println(string(data))
			return
		}
		fmt.Printf("Scoped Gaussian F1 Score\n")
		fmt.Printf("  Input:       %s\n", *outputPath)
		fmt.Printf("  Time mode:   %s\n", result.TimeMode)
		fmt.Printf("  Sigma:       %.1fs\n", result.Sigma)
		fmt.Printf("  Services:    %d\n", result.ServiceCount)
		fmt.Printf("  Onset:       %s @ %d\n", result.OnsetService, result.OnsetTimestamp)
		fmt.Printf("  Service FPs: %d baseline (%.3f/svc), %d recovery (%.3f/svc)\n",
			result.BaselineServiceFPs, result.AvgBaselineFPPerService, result.RecoveryServiceFPs, result.AvgRecoveryFPPerService)
		fmt.Printf("  Elevated %%:  %.2f%% (baseline %.2f%%, recovery quiet %.2f%%)\n",
			result.ElevatedServiceTimePct, result.BaselineElevatedServiceTimePct, result.RecoveryQuietElevatedServiceTimePct)
		hasActiveService := false
		for _, svc := range result.PerService {
			if svc.BaselineFPs == 0 && svc.RecoveryFPs == 0 && svc.ElevatedSeconds == 0 && svc.OnsetTimestamp == 0 {
				continue
			}
			if !hasActiveService {
				fmt.Printf("  Per-service (active):\n")
				hasActiveService = true
			}
			fmt.Printf("    %-24s base_fp=%d rec_fp=%d elevated=%.1fs (%.2f%%)",
				svc.Service, svc.BaselineFPs, svc.RecoveryFPs, svc.ElevatedSeconds, svc.ElevatedTimePct)
			if svc.OnsetTimestamp > 0 {
				fmt.Printf(" onset=%d", svc.OnsetTimestamp)
			}
			fmt.Println()
		}
		fmt.Println()
		fmt.Printf("  F1:        %.4f\n", result.F1)
		fmt.Printf("  Precision: %.4f\n", result.Precision)
		fmt.Printf("  Recall:    %.4f\n", result.Recall)
		return
	}

	if *scoreNoFault {
		result, err := scoreNoFaults(*outputPath, *scenariosDir, mode)
		if err != nil {
			fmt.Fprintf(os.Stderr, "No-fault scoring failed: %v\n", err)
			os.Exit(1)
		}
		if *jsonOutput {
			data, _ := json.Marshal(result)
			fmt.Println(string(data))
		} else {
			fmt.Printf("No-fault evaluation\n  False positives: %d\n", result.FalsePositives)
		}
		return
	}

	var gtTimestamps []int64
	if *groundTruthTS != 0 {
		gtTimestamps = []int64{*groundTruthTS}
	}

	// When --score-tp is used, only run metric TP scoring (skip Gaussian F1).
	if *scoreTP {
		metricResult, err := scoreMetricTP(*outputPath, *scenariosDir)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Metric TP scoring failed: %v\n", err)
			os.Exit(1)
		}
		if *jsonOutput {
			data, err := json.Marshal(metricResult)
			if err != nil {
				fmt.Fprintf(os.Stderr, "JSON marshal failed: %v\n", err)
				os.Exit(1)
			}
			fmt.Println(string(data))
			return
		}
		printMetricTPScore(metricResult)
		return
	}

	result, err := ScoreOutputFile(*outputPath, gtTimestamps, *scenariosDir, *sigma, mode)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Scoring failed: %v\n", err)
		os.Exit(1)
	}

	if *jsonOutput {
		data, err := json.Marshal(result)
		if err != nil {
			fmt.Fprintf(os.Stderr, "JSON marshal failed: %v\n", err)
			os.Exit(1)
		}
		fmt.Println(string(data))
		return
	}

	// Text output: timestamp score
	fmt.Printf("Gaussian F1 Score\n")
	fmt.Printf("  Input:       %s\n", *outputPath)
	fmt.Printf("  Time mode:   %s\n", mode)
	fmt.Printf("  Sigma:       %.1fs\n", *sigma)
	fmt.Printf("  Predictions: %d high-severity after warmup, %d warmup filtered, %d subsequent incident starts ignored\n",
		result.NumPredictions, result.NumFilteredWarmup, result.NumFilteredCascading)
	fmt.Printf("  Ignored: %d non-high/correlator periods, %d early recovery starts, %d outside scenario\n",
		result.NumFilteredNonHigh, result.NumFilteredRecovery, result.NumFilteredOutsideScenario)
	fmt.Printf("  False positives: %d baseline, %d recovery tail\n", result.NumBaselineFPs, result.NumRecoveryFPs)
	if result.RecoveryEnd > result.RecoveryStart {
		fmt.Printf("  Recovery quiet window: [%d, %d), final %ds\n", result.RecoveryQuietStart, result.RecoveryEnd, result.RecoveryQuietDurationSeconds)
	} else {
		fmt.Println("  Recovery not scored: no scenario metadata (timestamp-only mode)")
	}
	fmt.Println()
	fmt.Printf("  F1:        %.4f\n", result.F1)
	fmt.Printf("  Precision: %.4f\n", result.Precision)
	fmt.Printf("  Recall:    %.4f\n", result.Recall)
	fmt.Printf("  TP: %.4f  FP: %.4f  FN: %.4f\n", result.TP, result.FP, result.FN)
}

func printMetricTPScore(metricResult *MetricScoreResult) {
	if metricResult == nil {
		return
	}
	fmt.Printf("Metric TP Score\n")
	fmt.Printf("  Total anomaly periods: %d\n", metricResult.TotalCount)
	fmt.Printf("  TP: %d  Unknown: %d\n", metricResult.TPCount, metricResult.UnknownCount)
	fmt.Println()
	fmt.Printf("  Metric F1:        %.4f\n", metricResult.MetricF1)
	fmt.Printf("  Metric Precision: %.4f\n", metricResult.MetricPrecision)
	fmt.Printf("  Metric Recall:    %.4f\n", metricResult.MetricRecall)
	fmt.Println()
	if len(metricResult.TPMetricsFound) > 0 {
		fmt.Printf("  TP metrics found:  %v\n", metricResult.TPMetricsFound)
	}
	if len(metricResult.TPMetricsMissed) > 0 {
		fmt.Printf("  TP metrics missed: %v\n", metricResult.TPMetricsMissed)
	}
	if len(metricResult.Detections) > 0 {
		fmt.Println()
		fmt.Printf("  Detections:\n")
		for _, d := range metricResult.Detections {
			status := "MISS"
			if d.Detected {
				status = fmt.Sprintf("HIT (count=%d, first=%.0fs after disruption)", d.Count, d.DeltaFromDisruption)
			}
			fmt.Printf("    [%s] %s/%s: %s\n", d.Classification, d.Service, d.Metric, status)
		}
	}
}

// scoreMetricTP loads the output and ground truth, then runs metric-level TP scoring.
func scoreMetricTP(outputPath, scenariosDir string) (*MetricScoreResult, error) {
	data, err := os.ReadFile(outputPath)
	if err != nil {
		return nil, fmt.Errorf("reading output file: %w", err)
	}

	var output ObserverOutput
	if err := json.Unmarshal(data, &output); err != nil {
		return nil, fmt.Errorf("parsing output JSON: %w", err)
	}

	scenarioName := output.Metadata.Scenario
	if scenarioName == "" {
		return nil, errors.New("output file missing metadata.scenario")
	}

	gt, err := LoadMetricGroundTruth(scenariosDir, scenarioName)
	if err != nil {
		return nil, fmt.Errorf("loading metric ground truth: %w", err)
	}

	if len(gt.TruePositives) == 0 {
		return nil, fmt.Errorf("no true_positives in metadata for scenario %q", scenarioName)
	}

	disruptionStart := LoadDisruptionStartUnix(scenariosDir, scenarioName)

	return ScoreMetrics(&output, gt, disruptionStart), nil
}
