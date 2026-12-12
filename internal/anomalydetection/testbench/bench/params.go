// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package bench

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	observerimpl "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/impl"
)

// DefaultTestbenchBaselineDurationSec is the default baseline qualification window
// used by the offline testbench when not overridden by --config or CLI flags.
const DefaultTestbenchBaselineDurationSec int64 = 120

// DefaultTestbenchBaselineConfig returns the default testbench baseline settings.
func DefaultTestbenchBaselineConfig() observerimpl.BaselineConfig {
	return observerimpl.BaselineConfig{
		Enabled:          true,
		DurationSec:      DefaultTestbenchBaselineDurationSec,
		MuteNoisyMetrics: true,
	}
}

// ApplyStorageOverride overlays an optional JSON storage override object onto
// cfg, leaving omitted fields and harness-only flags untouched.
func ApplyStorageOverride(raw json.RawMessage, cfg *observerimpl.StorageConfig) error {
	if len(raw) == 0 || cfg == nil {
		return nil
	}
	return decodeStrictJSON(raw, cfg)
}

// EffectiveReplayConfig holds the resolved replay-harness knobs that affect
// which observations are ingested and how parquet replay executes.
type EffectiveReplayConfig struct {
	LogsOnly           bool          `json:"logs_only"`
	SkipDroppedMetrics bool          `json:"skip_dropped_metrics"`
	AllowedTypes       []string      `json:"allowed_types,omitempty"`
	ParquetFormat      ParquetFormat `json:"parquet_format,omitempty"`
	RetainParquet      bool          `json:"retain_parquet"`
}

// ReplayParams holds optional replay-harness overrides parsed from --config.
type ReplayParams struct {
	LogsOnly           *bool          `json:"logs_only,omitempty"`
	SkipDroppedMetrics *bool          `json:"skip_dropped_metrics,omitempty"`
	AllowedTypes       *[]string      `json:"allowed_types,omitempty"`
	ParquetFormat      *ParquetFormat `json:"parquet_format,omitempty"`
	RetainParquet      *bool          `json:"retain_parquet,omitempty"`
}

// ValidateParquetFormat checks that format is empty (auto), "v1", or "v2".
func ValidateParquetFormat(format ParquetFormat) error {
	switch format {
	case FormatAuto, FormatV1, FormatV2:
		return nil
	default:
		return fmt.Errorf("invalid parquet_format %q (valid values: \"\", %q, %q)", format, FormatV1, FormatV2)
	}
}

// EffectiveConfig is the complete, self-contained, directly runnable --config
// snapshot capturing every Observer and replay setting that affects replay output.
type EffectiveConfig struct {
	UseMetricPipeline bool                               `json:"use_metric_pipeline"`
	AnomalyCutoff     *bool                              `json:"anomaly_cutoff,omitempty"`
	Stable            *observerimpl.StablePipelineConfig `json:"stable,omitempty"`
	Linear            *observerimpl.LinearPipelineConfig `json:"linear,omitempty"`
	Components        map[string]map[string]any          `json:"components"`
	LogTimeBuckets    observerimpl.LogCountBucketConfig  `json:"log_time_buckets"`
	Baseline          observerimpl.BaselineConfig        `json:"baseline"`
	Storage           observerimpl.StorageConfig         `json:"storage"`
	Replay            EffectiveReplayConfig              `json:"replay"`
}

// SHA256 returns the lowercase hex SHA-256 digest of c's compact JSON encoding.
// Go's encoding/json sorts map keys lexicographically and encodes struct fields
// in declaration order, so equal resolved configs produce identical digests.
func (c EffectiveConfig) SHA256() (string, error) {
	data, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

// TestbenchParamsFile is the top-level structure of a --config JSON payload used
// for replay reproduction and hyperparameter sweeps. Every exported
// effective_config JSON conforms to this schema and can be passed directly back
// to --config (as a file path, inline JSON object, or via stdin '-').
type TestbenchParamsFile struct {
	UseMetricPipeline *bool                      `json:"use_metric_pipeline,omitempty"`
	AnomalyCutoff     *bool                      `json:"anomaly_cutoff,omitempty"`
	Stable            json.RawMessage            `json:"stable,omitempty"`
	Linear            json.RawMessage            `json:"linear,omitempty"`
	Components        map[string]json.RawMessage `json:"components"`
	LogTimeBuckets    json.RawMessage            `json:"log_time_buckets,omitempty"`
	Baseline          json.RawMessage            `json:"baseline,omitempty"`
	Storage           json.RawMessage            `json:"storage,omitempty"`
	Replay            json.RawMessage            `json:"replay,omitempty"`
}

// LoadedTestbenchParams holds all Observer and replay-harness overrides parsed
// from --config, together with presence flags for CLI precedence.
type LoadedTestbenchParams struct {
	ComponentSettings observerimpl.ComponentSettings
	HasBaseline       bool
	Storage           json.RawMessage
	Replay            *ReplayParams
}

func isJSONPresent(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null"))
}

func decodeStrictJSON(raw []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		if err == nil {
			return errors.New("unexpected trailing JSON data")
		}
		return err
	}
	return nil
}

// LoadTestbenchParamsSpec loads --config from one of three sources:
//   - "-": reads JSON from stdin
//   - a string starting with "{" (after trimming whitespace): parses inline JSON directly
//   - anything else: reads the JSON file at that path
func LoadTestbenchParamsSpec(spec string, stdin io.Reader) (LoadedTestbenchParams, error) {
	trimmed := strings.TrimSpace(spec)
	if trimmed == "-" {
		if stdin == nil {
			return LoadedTestbenchParams{}, errors.New("reading params from stdin: nil reader")
		}
		data, err := io.ReadAll(stdin)
		if err != nil {
			return LoadedTestbenchParams{}, fmt.Errorf("reading params from stdin: %w", err)
		}
		return ParseTestbenchParamsBytes(data)
	}
	if strings.HasPrefix(trimmed, "{") {
		return ParseTestbenchParamsBytes([]byte(trimmed))
	}
	return LoadTestbenchParamsFile(spec)
}

// LoadTestbenchParamsFile reads a params JSON file and returns both Observer
// ComponentSettings and optional storage/replay overrides.
func LoadTestbenchParamsFile(path string) (LoadedTestbenchParams, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return LoadedTestbenchParams{}, fmt.Errorf("reading params file %s: %w", path, err)
	}
	return ParseTestbenchParamsBytes(data)
}

// ParseTestbenchParamsBytes parses a --config JSON payload into LoadedTestbenchParams.
func ParseTestbenchParamsBytes(data []byte) (LoadedTestbenchParams, error) {
	var file TestbenchParamsFile
	if err := decodeStrictJSON(data, &file); err != nil {
		return LoadedTestbenchParams{}, fmt.Errorf("parsing params file: %w", err)
	}

	settings, err := observerimpl.ParseTestbenchSettingsFromJSON(file.Components)
	if err != nil {
		return LoadedTestbenchParams{}, err
	}

	var result LoadedTestbenchParams
	if file.UseMetricPipeline != nil {
		settings.UseMetricPipeline = *file.UseMetricPipeline
	}
	settings.MetricPipelineAnomalyCutoff = file.AnomalyCutoff
	if isJSONPresent(file.Stable) {
		stablePipeline, err := observerimpl.ParseStablePipelineConfigJSON(file.Stable)
		if err != nil {
			return LoadedTestbenchParams{}, err
		}
		settings.StablePipeline = stablePipeline
	} else if settings.UseMetricPipeline && settings.StablePipeline == nil {
		stable := observerimpl.DefaultStablePipelineConfig()
		settings.StablePipeline = &stable
	}
	if isJSONPresent(file.Linear) {
		linearPipeline, err := observerimpl.ParseLinearPipelineConfigJSON(file.Linear)
		if err != nil {
			return LoadedTestbenchParams{}, err
		}
		settings.LinearPipeline = linearPipeline
	} else if settings.UseMetricPipeline && settings.LinearPipeline == nil {
		linear := observerimpl.DefaultLinearPipelineConfig()
		settings.LinearPipeline = &linear
	}
	if isJSONPresent(file.LogTimeBuckets) {
		buckets := observerimpl.DefaultLogCountBucketConfig()
		if err := decodeStrictJSON(file.LogTimeBuckets, &buckets); err != nil {
			return LoadedTestbenchParams{}, fmt.Errorf("parsing log_time_buckets: %w", err)
		}
		settings.LogCountBuckets = &buckets
	}
	if isJSONPresent(file.Baseline) {
		baseline := DefaultTestbenchBaselineConfig()
		if err := decodeStrictJSON(file.Baseline, &baseline); err != nil {
			return LoadedTestbenchParams{}, fmt.Errorf("parsing baseline: %w", err)
		}
		settings.Baseline = baseline
		result.HasBaseline = true
	}
	if isJSONPresent(file.Storage) {
		var storage observerimpl.StorageConfig
		if err := decodeStrictJSON(file.Storage, &storage); err != nil {
			return LoadedTestbenchParams{}, fmt.Errorf("parsing storage: %w", err)
		}
		result.Storage = bytes.Clone(file.Storage)
	}
	if isJSONPresent(file.Replay) {
		var replay ReplayParams
		if err := decodeStrictJSON(file.Replay, &replay); err != nil {
			return LoadedTestbenchParams{}, fmt.Errorf("parsing replay: %w", err)
		}
		if replay.AllowedTypes != nil {
			canonical, err := observerimpl.CanonicalAllowedMetricTypes(*replay.AllowedTypes)
			if err != nil {
				return LoadedTestbenchParams{}, fmt.Errorf("parsing replay.allowed_types: %w", err)
			}
			replay.AllowedTypes = &canonical
		}
		if replay.ParquetFormat != nil {
			if err := ValidateParquetFormat(*replay.ParquetFormat); err != nil {
				return LoadedTestbenchParams{}, fmt.Errorf("parsing replay.parquet_format: %w", err)
			}
		}
		result.Replay = &replay
	}

	result.ComponentSettings = settings
	return result, nil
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
	loaded, err := LoadTestbenchParamsFile(path)
	if err != nil {
		return observerimpl.ComponentSettings{}, err
	}
	return loaded.ComponentSettings, nil
}
