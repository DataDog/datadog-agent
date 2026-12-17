// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package bench

import (
	"encoding/json"
	"fmt"
	"os"

	observerimpl "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/impl"
)

// TestbenchParamsFile is the top-level structure of a --config JSON file used
// for Bayesian optimization. Each component entry controls enabled state and
// hyperparameters for the named component.
//
// Example:
//
//	{
//	  "use_metric_pipeline": true,
//	  "components": {
//	    "bocpd": {
//	      "enabled": true,
//	      "warmup_points": 60,
//	      "hazard": 0.08,
//	      "cp_threshold": 0.55
//	    }
//	  }
//	}
//
// use_metric_pipeline is optional and selects the kind-routed metric workflow
// instead of the legacy detectors.
//
// anomaly_cutoff is optional and controls post-reactivation anomaly suppression;
// omitted fields inherit the enabled default.
type TestbenchParamsFile struct {
	UseMetricPipeline bool                       `json:"use_metric_pipeline"`
	AnomalyCutoff     *bool                      `json:"anomaly_cutoff"`
	Stable            json.RawMessage            `json:"stable,omitempty"`
	Baseline          json.RawMessage            `json:"baseline,omitempty"`
	Components        map[string]json.RawMessage `json:"components"`
	LogTimeBuckets    json.RawMessage            `json:"log_time_buckets,omitempty"`
}

type testbenchBaselineParams struct {
	Enabled          *bool  `json:"enabled"`
	DurationSec      *int64 `json:"duration_sec"`
	MuteNoisyMetrics *bool  `json:"mute_noisy_metrics"`
}

// LoadTestbenchParams reads a params JSON file and returns ComponentSettings
// suitable for passing to Config.ComponentSettings.
//
// For each component mentioned in the file:
//   - "enabled" (if present) overrides the catalog default enabled state.
//   - remaining fields are passed to the component's parseJSON function (if
//     registered), overlaying the testbench replay defaults.
//
// Returns an error if the file cannot be read, is invalid JSON, or references
// an unknown component name.
func LoadTestbenchParams(path string) (observerimpl.ComponentSettings, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return observerimpl.ComponentSettings{}, fmt.Errorf("reading params file %s: %w", path, err)
	}

	var file TestbenchParamsFile
	if err := json.Unmarshal(data, &file); err != nil {
		return observerimpl.ComponentSettings{}, fmt.Errorf("parsing params file: %w", err)
	}

	settings, err := observerimpl.ParseTestbenchSettingsFromJSON(file.Components)
	if err != nil {
		return observerimpl.ComponentSettings{}, err
	}
	settings.UseMetricPipeline = file.UseMetricPipeline
	settings.MetricPipelineAnomalyCutoff = file.AnomalyCutoff
	stablePipeline, err := observerimpl.ParseStablePipelineConfigJSON(file.Stable)
	if err != nil {
		return settings, err
	}
	if stablePipeline != nil {
		settings.StablePipeline = stablePipeline
	} else if file.UseMetricPipeline && settings.StablePipeline == nil {
		stable := observerimpl.DefaultStablePipelineConfig()
		settings.StablePipeline = &stable
	}
	if len(file.Baseline) > 0 && string(file.Baseline) != "null" {
		var bp testbenchBaselineParams
		if err := json.Unmarshal(file.Baseline, &bp); err != nil {
			return settings, fmt.Errorf("parsing baseline: %w", err)
		}
		cfg := observerimpl.BaselineConfig{
			Enabled:          true,
			DurationSec:      120,
			MuteNoisyMetrics: true,
		}
		if bp.Enabled != nil {
			cfg.Enabled = *bp.Enabled
		}
		if bp.DurationSec != nil {
			cfg.DurationSec = *bp.DurationSec
		}
		if bp.MuteNoisyMetrics != nil {
			cfg.MuteNoisyMetrics = *bp.MuteNoisyMetrics
		}
		settings.Baseline = cfg
		settings.BaselineConfigured = true
	}
	if len(file.LogTimeBuckets) > 0 && string(file.LogTimeBuckets) != "null" {
		buckets := observerimpl.DefaultLogCountBucketConfig()
		if err := json.Unmarshal(file.LogTimeBuckets, &buckets); err != nil {
			return settings, fmt.Errorf("parsing log_time_buckets: %w", err)
		}
		settings.LogCountBuckets = &buckets
	}
	return settings, nil
}
