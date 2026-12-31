// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package observerimpl

import (
	"encoding/json"
	"reflect"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	telemetryimpl "github.com/DataDog/datadog-agent/comp/core/telemetry/impl"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
)

func newTestObserverForEffectiveConfig(t *testing.T, yamlCfg string) *observerImpl {
	t.Helper()
	cfg := configmock.NewFromYAML(t, yamlCfg)
	provides, err := NewComponent(Requires{
		Config:    cfg,
		Telemetry: telemetryimpl.NewMock(t),
	})
	require.NoError(t, err)
	obs, ok := provides.Comp.(*observerImpl)
	require.True(t, ok, "expected *observerImpl")
	return obs
}

func mustEffectiveConfig(t *testing.T, obs *observerImpl) EffectiveObserverConfig {
	t.Helper()
	eff, err := obs.GetEffectiveConfig()
	require.NoError(t, err)
	return eff
}

func TestGetEffectiveConfig_DefaultsAndScorerHistory(t *testing.T) {
	obs := newTestObserverForEffectiveConfig(t, `
anomaly_detection:
  anomaly_scorer:
    dry_run:
      enabled: true
  logs:
    internal:
      enabled: false
  metrics:
    allowed_types:
      - count
      - GAUGE
      - count
`)

	settings := ApplyTestbenchDefaults(ComponentSettings{
		Baseline: DefaultBaselineConfig(),
	})
	storageCfg := StorageConfig{
		MaxSeries:          0,
		PointRetentionSecs: 0,
		TrackScorerHistory: true,
	}
	require.NoError(t, obs.Reset(settings, storageCfg))

	eff := mustEffectiveConfig(t, obs)
	require.True(t, eff.UseMetricPipeline)
	require.NotNil(t, eff.MetricPipelineAnomalyCutoff)
	require.True(t, *eff.MetricPipelineAnomalyCutoff)
	require.NotNil(t, eff.StablePipeline)
	require.NotNil(t, eff.LinearPipeline)
	require.Equal(t, []string{"Gauge", "Count"}, eff.AllowedMetricTypes)
	require.Equal(t, DefaultBaselineConfig(), eff.Baseline)
	require.Equal(t, DefaultLogCountBucketConfig(), eff.LogCountBuckets)
	require.Equal(t, storageCfg, eff.Storage)

	// Legacy metric detectors are removed; metric pipeline and non-metric components must be present.
	for _, legacy := range []string{"bocpd", "scanmw", "scanwelch", "holt_residual", "tukey_biweight"} {
		require.NotContains(t, eff.Components, legacy)
	}
	for _, name := range []string{LogFailureDetectorName, LogErrorCountExtractorName, "log_metrics_extractor", "log_pattern_extractor", "time_cluster", "anomaly_scorer"} {
		require.Contains(t, eff.Components, name)
	}
	require.Equal(t, true, eff.Components["anomaly_scorer"]["enabled"])

	// TrackScorerHistory forces MaxBuckets=math.MaxInt64 internally for UI charts,
	// but the effective config must not leak MaxInt64 into max_buckets.
	scorerMap := eff.Components["anomaly_scorer"]
	require.Equal(t, true, scorerMap["enabled"])
	require.Equal(t, true, scorerMap["correlation_events"])
	require.Equal(t, json.Number("600"), scorerMap["anomaly_reordering_window_secs"])
	_, hasMaxBuckets := scorerMap["max_buckets"]
	require.False(t, hasMaxBuckets, "TrackScorerHistory must not leak MaxInt64 into effective max_buckets")

	// The returned config shares no memory with the running components.
	eff.Components["anomaly_scorer"]["enabled"] = false
	eff.AllowedMetricTypes[0] = "Rate"
	again := mustEffectiveConfig(t, obs)
	require.Equal(t, true, again.Components["anomaly_scorer"]["enabled"])
	require.Equal(t, []string{"Gauge", "Count"}, again.AllowedMetricTypes)
}

func TestGetEffectiveConfig_MetricPipelineAndNormalization(t *testing.T) {
	obs := newTestObserverForEffectiveConfig(t, `
anomaly_detection:
  anomaly_scorer:
    dry_run:
      enabled: true
  logs:
    internal:
      enabled: false
`)

	t.Run("default stable scanmw and log_failure coupling", func(t *testing.T) {
		settings := ApplyTestbenchDefaults(ComponentSettings{
			UseMetricPipeline: true,
			Enabled: map[string]bool{
				LogFailureDetectorName: true,
			},
			LogCountBuckets: &LogCountBucketConfig{
				Enabled:          true,
				BucketSeconds:    0, // normalized to 5
				IdleTTLSeconds:   -1,
				RetentionSeconds: 120,
			},
			Baseline: BaselineConfig{
				Enabled:          false,
				DurationSec:      999, // ignored when disabled
				MuteNoisyMetrics: true,
			},
		})
		require.NoError(t, obs.Reset(settings, DefaultStorageConfig()))

		eff := mustEffectiveConfig(t, obs)
		require.True(t, eff.UseMetricPipeline)
		require.NotNil(t, eff.MetricPipelineAnomalyCutoff)
		require.True(t, *eff.MetricPipelineAnomalyCutoff)
		require.NotNil(t, eff.StablePipeline)
		require.InDelta(t, 0.05, eff.StablePipeline.MinRelativeChange, 1e-12)
		require.Equal(t, &StableScanMWConfig{MinPoints: 30, MaxPoints: 120, MinSegment: 12}, eff.StablePipeline.ScanMW)
		require.Nil(t, eff.StablePipeline.ScanWelch)
		require.Nil(t, eff.StablePipeline.BOCPD)
		defaultLinear := DefaultLinearPipelineConfig()
		defaultLinear.ScanMW = &LinearScanMWConfig{MinPoints: 30, MaxPoints: 120, MinSegment: 12}
		require.Equal(t, &defaultLinear, eff.LinearPipeline)

		// Legacy metric detectors are omitted in metric pipeline mode, while log_failure stays.
		for _, legacy := range []string{"bocpd", "scanmw", "scanwelch", "holt_residual", "tukey_biweight"} {
			require.NotContains(t, eff.Components, legacy)
		}
		require.Equal(t, true, eff.Components[LogFailureDetectorName]["enabled"])
		require.Equal(t, true, eff.Components[LogErrorCountExtractorName]["enabled"])

		// Normalized log time buckets and canonicalized disabled baseline.
		require.Equal(t, LogCountBucketConfig{
			Enabled:          true,
			BucketSeconds:    5,
			IdleTTLSeconds:   300,
			RetentionSeconds: 120,
		}, eff.LogCountBuckets)
		require.Equal(t, BaselineConfig{Enabled: false}, eff.Baseline)
	})

	t.Run("explicit stable bocpd and zero relative change gate", func(t *testing.T) {
		cutoff := false
		settings := ApplyTestbenchDefaults(ComponentSettings{
			UseMetricPipeline:           true,
			MetricPipelineAnomalyCutoff: &cutoff,
			StablePipeline: &StablePipelineConfig{
				MinRelativeChange: 0,
				BOCPD:             &StableBOCPDConfig{WarmupPoints: 25, MaxRunLength: 10}, // MaxRunLength clamped to WarmupPoints
			},
		})
		require.NoError(t, obs.Reset(settings, DefaultStorageConfig()))

		eff := mustEffectiveConfig(t, obs)
		require.NotNil(t, eff.MetricPipelineAnomalyCutoff)
		require.False(t, *eff.MetricPipelineAnomalyCutoff)
		require.NotNil(t, eff.StablePipeline)
		require.Zero(t, eff.StablePipeline.MinRelativeChange)
		require.Nil(t, eff.StablePipeline.ScanMW)
		require.Equal(t, &StableBOCPDConfig{WarmupPoints: 25, MaxRunLength: 25}, eff.StablePipeline.BOCPD)
		defaultLinear := DefaultLinearPipelineConfig()
		defaultLinear.ScanMW = &LinearScanMWConfig{MinPoints: 30, MaxPoints: 120, MinSegment: 12}
		require.Equal(t, &defaultLinear, eff.LinearPipeline)
	})

	t.Run("explicit linear slope scanmw enabled", func(t *testing.T) {
		linearCfg := DefaultLinearPipelineConfig()
		linearCfg.Enabled = true
		linearCfg.ScanMW = &LinearScanMWConfig{MinPoints: 36, MaxPoints: 0, MinSegment: 10}
		settings := ApplyTestbenchDefaults(ComponentSettings{
			UseMetricPipeline: true,
			LinearPipeline:    &linearCfg,
		})
		require.NoError(t, obs.Reset(settings, DefaultStorageConfig()))

		eff := mustEffectiveConfig(t, obs)
		require.Equal(t, &LinearPipelineConfig{
			Enabled:           true,
			MinRelativeChange: defaultLinearMinRelativeChange,
			ScanMW:            &LinearScanMWConfig{MinPoints: 36, MaxPoints: 120, MinSegment: 10},
		}, eff.LinearPipeline)
	})

	t.Run("explicit linear holt_residual enabled", func(t *testing.T) {
		settings := ApplyTestbenchDefaults(ComponentSettings{
			UseMetricPipeline: true,
			LinearPipeline: &LinearPipelineConfig{
				Enabled:      true,
				HoltResidual: &LinearHoltResidualConfig{WarmupPoints: 32, ResidualWindow: 0}, // ResidualWindow normalized to default 60
			},
		})
		require.NoError(t, obs.Reset(settings, DefaultStorageConfig()))

		eff := mustEffectiveConfig(t, obs)
		require.Equal(t, &LinearPipelineConfig{
			Enabled:      true,
			HoltResidual: &LinearHoltResidualConfig{WarmupPoints: 32, ResidualWindow: 60},
		}, eff.LinearPipeline)
	})

	t.Run("explicit linear disabled reports enabled false", func(t *testing.T) {
		settings := ApplyTestbenchDefaults(ComponentSettings{
			UseMetricPipeline: true,
			LinearPipeline: &LinearPipelineConfig{
				Enabled: false,
			},
		})
		require.NoError(t, obs.Reset(settings, DefaultStorageConfig()))

		eff := mustEffectiveConfig(t, obs)
		require.NotNil(t, eff.LinearPipeline)
		require.False(t, eff.LinearPipeline.Enabled)
	})
}

func TestParseSettingsFromJSON_MapReplacementRoundTrip(t *testing.T) {
	obs := newTestObserverForEffectiveConfig(t, `
anomaly_detection:
  anomaly_scorer:
    dry_run:
      enabled: true
  logs:
    internal:
      enabled: false
`)

	overrides := map[string]json.RawMessage{
		"log_metrics_extractor": json.RawMessage(`{"enabled":true,"Exclude_Fields":{},"include_fields":{"latency":{}}}`),
		"anomaly_scorer":        json.RawMessage(`{"enabled":true,"Detector_Thresholds":{}}`),
		"log_pattern_extractor": json.RawMessage(`{"enabled":true,"min_token_match_ratio":1.5}`),
	}
	settings, err := ParseTestbenchSettingsFromJSON(overrides)
	require.NoError(t, err)
	require.NoError(t, obs.Reset(settings, DefaultStorageConfig()))

	eff1 := mustEffectiveConfig(t, obs)
	require.Equal(t, map[string]any{}, eff1.Components["log_metrics_extractor"]["exclude_fields"])
	require.Equal(t, map[string]any{"latency": map[string]any{}}, eff1.Components["log_metrics_extractor"]["include_fields"])
	require.Equal(t, map[string]any{}, eff1.Components["anomaly_scorer"]["detector_thresholds"])
	require.Equal(t, json.Number("1"), eff1.Components["log_pattern_extractor"]["min_token_match_ratio"])
	require.Equal(t, false, eff1.Components["log_pattern_extractor"]["disable_optimizations"])

	// Re-parse the emitted effective components JSON and verify exact idempotence.
	rawComps := make(map[string]json.RawMessage, len(eff1.Components))
	for name, cfgMap := range eff1.Components {
		b, err := json.Marshal(cfgMap)
		require.NoError(t, err)
		rawComps[name] = b
	}
	settings2, err := ParseTestbenchSettingsFromJSON(rawComps)
	require.NoError(t, err)
	require.NoError(t, obs.Reset(settings2, DefaultStorageConfig()))

	eff2 := mustEffectiveConfig(t, obs)
	b1, err := json.Marshal(eff1)
	require.NoError(t, err)
	b2, err := json.Marshal(eff2)
	require.NoError(t, err)
	require.JSONEq(t, string(b1), string(b2))
}

func TestGetEffectiveConfig_NonFiniteFloatReturnsError(t *testing.T) {
	// Live Agent YAML can contain non-finite floats like .inf on scorer
	// thresholds. Startup must succeed, and the effective config, which JSON
	// cannot represent, must report an error instead of an empty result.
	obs := newTestObserverForEffectiveConfig(t, `
anomaly_detection:
  anomaly_scorer:
    dry_run:
      enabled: true
    high_threshold: .inf
  logs:
    internal:
      enabled: false
`)
	_, err := obs.GetEffectiveConfig()
	require.ErrorContains(t, err, `component "anomaly_scorer"`)
}

// effectiveConfigExcludedFields lists, per catalog component, the config fields
// that the testbench cannot set and the effective config does not report.
// Replays run with their defaults, so changing one of those defaults changes
// replay results without changing the emitted config.
var effectiveConfigExcludedFields = map[string][]string{
	"scanmw":    {"MinSegment", "SignificanceThreshold", "MinEffectSize", "MinDeviationMAD"},
	"scanwelch": {"MinSegment", "MinTStatistic", "SignificanceThreshold", "MinEffectSize", "MinDeviationMAD"},
}

// effectiveConfigStringValues gives a valid non-default value for each string
// config field, since strings are usually enums that cannot be changed blindly.
var effectiveConfigStringValues = map[string]string{
	"CorrelationEventThreshold": "medium",
	"LateAnomalyBehavior":       lateAnomalyIgnore,
	"ScoringAlgorithm":          ScoringAlgorithmMeanSaturation,
}

// TestCatalogEffectiveConfigRoundTrips checks that every tunable catalog
// component reports a config that recreates itself: parsing the reported JSON
// and building the component again must report the same config. Running it on
// non-default values catches fields the effective config drops, because a
// dropped field parses back to its default.
func TestCatalogEffectiveConfigRoundTrips(t *testing.T) {
	for _, entry := range defaultCatalog().entries {
		if entry.parseJSON == nil {
			continue
		}
		t.Run(entry.name, func(t *testing.T) {
			inputs := map[string]any{
				"defaults":  entry.defaultConfig,
				"perturbed": perturbConfig(t, entry.defaultConfig, effectiveConfigExcludedFields[entry.name]),
			}
			for inputName, input := range inputs {
				t.Run(inputName, func(t *testing.T) {
					first := componentEffectiveConfig(t, entry, input)
					raw, err := json.Marshal(first)
					require.NoError(t, err)

					parsed, err := entry.parseJSON(entry.defaultConfig, raw)
					require.NoError(t, err)
					require.Equal(t, first, componentEffectiveConfig(t, entry, parsed),
						"effective config of %q does not recreate itself from %s", entry.name, raw)
				})
			}
		})
	}
}

func componentEffectiveConfig(t *testing.T, entry componentEntry, cfg any) any {
	t.Helper()
	provider, ok := entry.factory(cfg).(effectiveConfigProvider)
	require.True(t, ok, "tunable catalog component %q must implement effectiveConfigProvider", entry.name)
	return provider.effectiveConfig()
}

// perturbConfig returns a copy of cfg with every exported field, except those
// named in skip, moved off its current value.
func perturbConfig(t *testing.T, cfg any, skip []string) any {
	t.Helper()
	out := reflect.New(reflect.TypeOf(cfg)).Elem()
	out.Set(reflect.ValueOf(cfg))
	perturbFields(t, out, skip)
	return out.Interface()
}

func perturbFields(t *testing.T, v reflect.Value, skip []string) {
	t.Helper()
	for i := 0; i < v.NumField(); i++ {
		field := v.Type().Field(i)
		if !field.IsExported() || slices.Contains(skip, field.Name) {
			continue
		}
		fv := v.Field(i)
		switch fv.Kind() {
		case reflect.Struct:
			perturbFields(t, fv, skip)
		case reflect.Bool:
			fv.SetBool(!fv.Bool())
		case reflect.Int, reflect.Int64:
			fv.SetInt(fv.Int() + 1)
		case reflect.Float64:
			// Halving keeps ratios and probabilities inside (0, 1).
			if f := fv.Float(); f > 0 && f < 1 {
				fv.SetFloat(f / 2)
			} else {
				fv.SetFloat(f + 1)
			}
		case reflect.String:
			value, ok := effectiveConfigStringValues[field.Name]
			require.True(t, ok, "add a valid non-default value for string field %s to effectiveConfigStringValues", field.Name)
			fv.SetString(value)
		case reflect.Pointer:
			require.Equal(t, reflect.Bool, field.Type.Elem().Kind(), "perturbFields cannot change pointer field %s", field.Name)
			flipped := fv.IsNil() || !fv.Elem().Bool()
			fv.Set(reflect.ValueOf(&flipped))
		case reflect.Map:
			grown := reflect.MakeMap(fv.Type())
			for _, key := range fv.MapKeys() {
				grown.SetMapIndex(key, fv.MapIndex(key))
			}
			value := reflect.New(fv.Type().Elem()).Elem()
			if value.Kind() == reflect.Array {
				for j := 0; j < value.Len(); j++ {
					value.Index(j).SetFloat(float64(j + 1))
				}
			}
			grown.SetMapIndex(reflect.ValueOf("effective_config_test"), value)
			fv.Set(grown)
		default:
			require.Failf(t, "unsupported config field", "perturbFields cannot change %s of kind %s", field.Name, fv.Kind())
		}
	}
}

func TestStablePipelineEffectiveConfigRoundTrip(t *testing.T) {
	scanMW := perturbConfig(t, StableScanMWConfig{MinPoints: 40, MaxPoints: 90, MinSegment: 8}, nil).(StableScanMWConfig)
	scanWelch := perturbConfig(t, StableScanWelchConfig{MinPoints: 20, MaxPoints: 70, MinSegment: 6}, nil).(StableScanWelchConfig)
	bocpd := perturbConfig(t, StableBOCPDConfig{WarmupPoints: 25, MaxRunLength: 100}, nil).(StableBOCPDConfig)
	calmEnabled := true
	calmDisabled := false
	calmCfg := CalmSeriesGateConfig{Enabled: &calmEnabled, TTL: 25, MADMultiplier: 2.5, MaxCalmZ: 4.0, TailLen: 8}
	calmOffCfg := CalmSeriesGateConfig{Enabled: &calmDisabled, TTL: 40, MADMultiplier: 2.0, MaxCalmZ: 3.5, TailLen: 8}

	cases := []struct {
		name        string
		field       string
		cfg         StablePipelineConfig
		expectExact bool
	}{
		{name: "default", cfg: DefaultStablePipelineConfig()},
		{name: "scanmw", field: "ScanMW", cfg: StablePipelineConfig{MinRelativeChange: 0.1, CalmSeriesGate: &calmCfg, ScanMW: &scanMW}, expectExact: true},
		{name: "calm_gate_disabled", field: "CalmSeriesGate", cfg: StablePipelineConfig{MinRelativeChange: 0.1, CalmSeriesGate: &calmOffCfg, ScanMW: &scanMW}, expectExact: true},
		{name: "scanwelch", field: "ScanWelch", cfg: StablePipelineConfig{MinRelativeChange: 0, ScanWelch: &scanWelch}, expectExact: true},
		{name: "bocpd", field: "BOCPD", cfg: StablePipelineConfig{MinRelativeChange: 0.2, BOCPD: &bocpd}, expectExact: true},
	}

	covered := map[string]bool{}
	for _, tc := range cases {
		if tc.field != "" {
			covered[tc.field] = true
		}
		t.Run(tc.name, func(t *testing.T) {
			det, err := newStableDetector(tc.cfg)
			require.NoError(t, err)
			p, err := newStablePipeline(det, tc.cfg)
			require.NoError(t, err)

			got := p.effectiveConfig()
			if tc.expectExact {
				require.Equal(t, tc.cfg, got, "StablePipeline.effectiveConfig() dropped or altered a configured field")
			}

			raw, err := json.Marshal(got)
			require.NoError(t, err)

			parsed, err := ParseStablePipelineConfigJSON(raw)
			require.NoError(t, err)
			require.NotNil(t, parsed)

			det2, err := newStableDetector(*parsed)
			require.NoError(t, err)
			p2, err := newStablePipeline(det2, *parsed)
			require.NoError(t, err)
			require.Equal(t, got, p2.effectiveConfig())
		})
	}
	assertDetectorBlocksCovered(t, reflect.TypeFor[StablePipelineConfig](), covered)
}

func TestReadStablePipelineConfig_CalmSeriesGate(t *testing.T) {
	cfg := configmock.NewFromYAML(t, `
anomaly_detection:
  metric_pipeline:
    stable:
      calm_series_gate:
        enabled: false
        ttl: 25
        mad_multiplier: 2.5
        max_calm_z: 4.0
        tail_len: 8
`)

	stable, err := readStablePipelineConfig(cfg)
	require.NoError(t, err)
	require.NotNil(t, stable)
	require.NotNil(t, stable.CalmSeriesGate)
	require.NotNil(t, stable.CalmSeriesGate.Enabled)
	require.False(t, *stable.CalmSeriesGate.Enabled)
	require.Equal(t, 25, stable.CalmSeriesGate.TTL)
	require.Equal(t, 2.5, stable.CalmSeriesGate.MADMultiplier)
	require.Equal(t, 4.0, stable.CalmSeriesGate.MaxCalmZ)
	require.Equal(t, 8, stable.CalmSeriesGate.TailLen)

	badCfg := configmock.NewFromYAML(t, `
anomaly_detection:
  metric_pipeline:
    stable:
      calm_series_gate:
        unknown_key: 1
`)
	_, err = readStablePipelineConfig(badCfg)
	require.Error(t, err)

	zeroTTLCfg := configmock.NewFromYAML(t, `
anomaly_detection:
  metric_pipeline:
    stable:
      calm_series_gate:
        ttl: 0
`)
	_, err = readStablePipelineConfig(zeroTTLCfg)
	require.Error(t, err)
}

func TestLinearPipelineEffectiveConfigRoundTrip(t *testing.T) {
	scanMW := perturbConfig(t, LinearScanMWConfig{MinPoints: 40, MaxPoints: 90, MinSegment: 8}, nil).(LinearScanMWConfig)
	holt := perturbConfig(t, LinearHoltResidualConfig{WarmupPoints: 18, ResidualWindow: 45}, nil).(LinearHoltResidualConfig)

	defaultEnabled := DefaultLinearPipelineConfig()
	defaultEnabled.Enabled = true

	cases := []struct {
		name        string
		field       string
		cfg         LinearPipelineConfig
		expectExact bool
	}{
		{name: "enabled default slope scanmw", cfg: defaultEnabled},
		{name: "enabled custom slope scanmw", field: "ScanMW", cfg: LinearPipelineConfig{Enabled: true, MinRelativeChange: 0.4, ScanMW: &scanMW}, expectExact: true},
		{name: "enabled slope scanmw gate disabled", cfg: LinearPipelineConfig{Enabled: true, MinRelativeChange: 0, ScanMW: &scanMW}, expectExact: true},
		{name: "enabled custom holt_residual", field: "HoltResidual", cfg: LinearPipelineConfig{Enabled: true, HoltResidual: &holt}, expectExact: true},
	}

	covered := map[string]bool{}
	for _, tc := range cases {
		if tc.field != "" {
			covered[tc.field] = true
		}
		t.Run(tc.name, func(t *testing.T) {
			det, err := newLinearDetector(tc.cfg)
			require.NoError(t, err)
			p, err := newLinearPipeline(det, tc.cfg)
			require.NoError(t, err)

			got := p.effectiveConfig()
			if tc.expectExact {
				require.Equal(t, tc.cfg, got, "LinearPipeline.effectiveConfig() dropped or altered a configured field")
			}

			raw, err := json.Marshal(got)
			require.NoError(t, err)

			parsed, err := ParseLinearPipelineConfigJSON(raw)
			require.NoError(t, err)
			require.NotNil(t, parsed)

			det2, err := newLinearDetector(*parsed)
			require.NoError(t, err)
			p2, err := newLinearPipeline(det2, *parsed)
			require.NoError(t, err)
			require.Equal(t, got, p2.effectiveConfig())
		})
	}
	assertDetectorBlocksCovered(t, reflect.TypeFor[LinearPipelineConfig](), covered)
}

func assertDetectorBlocksCovered(t *testing.T, cfgType reflect.Type, covered map[string]bool) {
	t.Helper()
	for field := range cfgType.Fields() {
		if field.IsExported() && field.Type.Kind() == reflect.Pointer && field.Type.Elem().Kind() == reflect.Struct {
			require.True(t, covered[field.Name], "add %s.%s to effectiveConfig() and its round-trip test", cfgType.Name(), field.Name)
		}
	}
}
