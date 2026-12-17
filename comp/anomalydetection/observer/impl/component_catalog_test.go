// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package observerimpl

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	observerdef "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/def"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/metrics"
	pkglog "github.com/DataDog/datadog-agent/pkg/util/log"
)

// TestDefaultCatalog_DetectorTeardownContract is the structural guard that
// every catalog detector implements observerdef.SeriesRemover. Without this, a new
// detector with per-series state can be added to the catalog and silently
// leak memory in production: storage eviction will free the series, but the
// detector's per-series map will never shrink.
func TestDefaultCatalog_DetectorTeardownContract(t *testing.T) {
	require.NoError(t, defaultCatalog().validateDetectorTeardownContract(),
		"every catalog detector must implement SeriesRemover")
}

func TestDefaultCatalog_EnabledDetectors(t *testing.T) {
	settings := ComponentSettings{UseMetricPipeline: true}
	detectors, _, _, _, _ := instantiateForTest(t, defaultCatalog(), settings)
	require.Equal(t, []string{"stable_pipeline:scanmw"}, detectorNames(detectors))
	pipeline := detectors[0].detector.(*MetricPipeline)
	stable := pipeline.registrations[0].detector.(*StablePipeline)
	require.NotNil(t, stable.gate, "default stable pipeline must gate at 5%")
	require.InDelta(t, 0.05, stable.gate.minChange, 1e-12)

	detectors, _, _, _, _ = instantiateForTest(t, defaultCatalog(), ComponentSettings{})
	require.Equal(t, []string{"bocpd"}, detectorNames(detectors))
}

func TestDetectorWorkflowSelection(t *testing.T) {
	for _, mode := range []struct {
		name          string
		pipeline      bool
		enabled       map[string]bool
		wantDetectors []string
	}{
		{
			name:          "pipeline defaults",
			pipeline:      true,
			wantDetectors: []string{"stable_pipeline:scanmw"},
		},
		{
			name:          "pipeline ignores enabled legacy detectors",
			pipeline:      true,
			enabled:       map[string]bool{"bocpd": true, "holt_residual": true, "tukey_biweight": true},
			wantDetectors: []string{"stable_pipeline:scanmw"},
		},
		{
			name:          "pipeline ignores scanmw disable",
			pipeline:      true,
			enabled:       map[string]bool{"scanmw": false},
			wantDetectors: []string{"stable_pipeline:scanmw"},
		},
		{
			name:          "legacy keeps catalog defaults",
			wantDetectors: []string{"bocpd"},
		},
		{
			name:          "legacy honors explicit selections",
			enabled:       map[string]bool{"scanmw": true, "scanwelch": true},
			wantDetectors: []string{"bocpd", "scanmw", "scanwelch"},
		},
	} {
		t.Run(mode.name, func(t *testing.T) {
			settings := ComponentSettings{
				Enabled:           mode.enabled,
				UseMetricPipeline: mode.pipeline,
			}
			detectors, _, _, _, components := instantiateForTest(t, defaultCatalog(), settings)
			require.Equal(t, mode.wantDetectors, detectorNames(detectors))
			if len(mode.wantDetectors) > 0 &&
				(slices.Contains(mode.wantDetectors, "scanmw") || slices.Contains(mode.wantDetectors, "stable_pipeline:scanmw")) {
				if !mode.pipeline {
					scanmw := components["scanmw"]
					require.True(t, scanmw.enabled)
					require.IsType(t, &ScanMWDetector{}, scanmw.instance)
				} else {
					require.IsType(t, &MetricPipeline{}, detectors[0].detector)
				}
			}
		})
	}
}

func TestMetricPipelineOwnsDefaultLinear(t *testing.T) {
	settings, err := ParseTestbenchSettingsFromJSON(map[string]json.RawMessage{
		"scanmw":        json.RawMessage(`{"enabled":false,"min_points":10,"max_points":40}`),
		"holt_residual": json.RawMessage(`{"enabled":false,"alpha":0.9,"warmup_points":6,"residual_window":18}`),
	})
	require.NoError(t, err)
	settings.UseMetricPipeline = true
	linearCfg := DefaultLinearPipelineConfig()
	linearCfg.Enabled = true
	settings.LinearPipeline = &linearCfg

	detectors, _, _, _, _ := instantiateForTest(t, defaultCatalog(), settings)
	pipeline := detectors[0].detector.(*MetricPipeline)
	require.Len(t, pipeline.registrations, 2)
	registration := pipeline.registrations[pipeline.byKind[observerdef.LINEAR]]
	linear, ok := registration.detector.(*LinearPipeline)
	require.True(t, ok)
	require.Equal(t, "linear_pipeline:scanmw", linear.Name())
	require.NotNil(t, linear.gate)
	require.InDelta(t, 0.25, linear.gate.minChange, 1e-12)
	scanmw, ok := linear.detector.(*ScanMWDetector)
	require.True(t, ok)
	require.True(t, scanmw.slopeMode)
	require.Equal(t, DefaultScanMWConfig(), scanmw.config,
		"legacy enablement and testbench overrides must not configure the linear route")
	require.Equal(t, map[metrics.MetricType]observerdef.Aggregate{
		metrics.GaugeType:          observerdef.AggregateAverage,
		metrics.RateType:           observerdef.AggregateAverage,
		metrics.CountType:          observerdef.AggregateSum,
		metrics.CounterType:        observerdef.AggregateSum,
		metrics.MonotonicCountType: observerdef.AggregateSum,
	}, registration.metricAggregations)

	other, _, _, _, _ := instantiateForTest(t, defaultCatalog(), settings)
	otherPipeline := other[0].detector.(*MetricPipeline)
	otherLinear := otherPipeline.registrations[otherPipeline.byKind[observerdef.LINEAR]].detector.(*LinearPipeline)
	require.NotSame(t, scanmw, otherLinear.detector,
		"each composition owns its detector state")
}

func TestSettingsFromAgentConfigWorkflow(t *testing.T) {
	cfg := configmock.NewFromYAML(t, `
anomaly_detection:
  detectors:
    scanmw:
      min_points: 42
      max_points: 84
`)
	settings, err := settingsFromAgentConfig(defaultCatalog(), cfg)
	require.NoError(t, err)
	require.False(t, settings.UseMetricPipeline)

	cfg = configmock.NewFromYAML(t, `
anomaly_detection:
  detectors:
    scanmw:
      min_points: 42
      max_points: 84
  metric_pipeline:
    enabled: true
`)
	settings, err = settingsFromAgentConfig(defaultCatalog(), cfg)
	require.NoError(t, err)
	require.True(t, settings.UseMetricPipeline)
	require.Nil(t, settings.StablePipeline, "absent setting must select defaults")
	require.Nil(t, settings.LinearPipeline, "absent linear setting must select defaults")
	require.Nil(t, settings.MetricPipelineAnomalyCutoff)
	detectors, _, _, _, _ := instantiateForTest(t, defaultCatalog(), settings)
	require.Equal(t, []string{"stable_pipeline:scanmw"}, detectorNames(detectors))
	pipeline := detectors[0].detector.(*MetricPipeline)
	require.Len(t, pipeline.registrations, 1, "linear route must be disabled by default")
	stable := pipeline.registrations[0].detector.(*StablePipeline)
	require.Equal(t, observerdef.DetectorPointWindow{MinPoints: 30, MaxPoints: 120}, pipeline.DetectorPointWindow())
	require.NotNil(t, stable.gate, "absent stable config selects the default gate")
	require.True(t, pipeline.anomalyCutoff)
}

func TestSettingsFromAgentConfigLinearPipeline(t *testing.T) {
	// Default detector when enabled is slope ScanMW with a 25% slope gate.
	cfg := configmock.NewFromYAML(t, `
anomaly_detection:
  metric_pipeline:
    enabled: true
    linear:
      enabled: true
`)
	settings, err := settingsFromAgentConfig(defaultCatalog(), cfg)
	require.NoError(t, err)
	require.NotNil(t, settings.LinearPipeline)
	require.True(t, settings.LinearPipeline.Enabled)
	require.InDelta(t, 0.25, settings.LinearPipeline.MinRelativeChange, 1e-12)

	detectors, _, _, _, _ := instantiateForTest(t, defaultCatalog(), settings)
	pipeline := detectors[0].detector.(*MetricPipeline)
	require.Len(t, pipeline.registrations, 2)
	require.Equal(t, observerdef.DetectorPointWindow{MinPoints: 30, MaxPoints: 121}, pipeline.DetectorPointWindow())
	linear := pipeline.registrations[pipeline.byKind[observerdef.LINEAR]].detector.(*LinearPipeline)
	require.Equal(t, "linear_pipeline:scanmw", linear.Name())
	scanmw := linear.detector.(*ScanMWDetector)
	require.True(t, scanmw.slopeMode)
	require.Equal(t, DefaultScanMWConfig(), scanmw.config)

	// Explicit scanmw overrides + disabled relative gate.
	cfg = configmock.NewFromYAML(t, `
anomaly_detection:
  metric_pipeline:
    enabled: true
    linear:
      enabled: true
      min_relative_change: 0
      scanmw:
        min_points: 24
        max_points: 96
        min_segment: 10
`)
	settings, err = settingsFromAgentConfig(defaultCatalog(), cfg)
	require.NoError(t, err)
	detectors, _, _, _, _ = instantiateForTest(t, defaultCatalog(), settings)
	pipeline = detectors[0].detector.(*MetricPipeline)
	linear = pipeline.registrations[pipeline.byKind[observerdef.LINEAR]].detector.(*LinearPipeline)
	require.Equal(t, "linear_pipeline:scanmw", linear.Name())
	require.Nil(t, linear.gate)
	scanmw = linear.detector.(*ScanMWDetector)
	require.Equal(t, 24, scanmw.config.MinPoints)
	require.Equal(t, 96, scanmw.config.MaxPoints)
	require.Equal(t, 10, scanmw.config.MinSegment)

	// Explicit holt_residual opt-in.
	cfg = configmock.NewFromYAML(t, `
anomaly_detection:
  metric_pipeline:
    enabled: true
    linear:
      enabled: true
      holt_residual:
        warmup_points: 15
        residual_window: 25
`)
	settings, err = settingsFromAgentConfig(defaultCatalog(), cfg)
	require.NoError(t, err)
	detectors, _, _, _, _ = instantiateForTest(t, defaultCatalog(), settings)
	pipeline = detectors[0].detector.(*MetricPipeline)
	require.Len(t, pipeline.registrations, 2)
	require.Equal(t, observerdef.DetectorPointWindow{MinPoints: 15, MaxPoints: 120}, pipeline.DetectorPointWindow())
	linear = pipeline.registrations[pipeline.byKind[observerdef.LINEAR]].detector.(*LinearPipeline)
	require.Equal(t, "linear_pipeline:holt_residual", linear.Name())
	holt := linear.detector.(*HoltResidualDetector)
	require.Equal(t, 15, holt.config.WarmupPoints)
	require.Equal(t, 25, holt.config.ResidualWindow)

	// Explicitly disabled linear block must keep LINEAR unrouted.
	cfg = configmock.NewFromYAML(t, `
anomaly_detection:
  metric_pipeline:
    enabled: true
    linear:
      enabled: false
      scanmw:
        min_points: 24
`)
	settings, err = settingsFromAgentConfig(defaultCatalog(), cfg)
	require.NoError(t, err)
	detectors, _, _, _, _ = instantiateForTest(t, defaultCatalog(), settings)
	pipeline = detectors[0].detector.(*MetricPipeline)
	require.Len(t, pipeline.registrations, 1)
}

func TestSettingsFromAgentConfigLinearPipelineFallbackWarnings(t *testing.T) {
	level, err := pkglog.GetLogLevelSpec()
	require.NoError(t, err)
	var output bytes.Buffer
	logger, err := pkglog.LoggerFromWriterWithMinLevelAndMsgFormat(&output, pkglog.WarnLvl)
	require.NoError(t, err)
	pkglog.SetupLogger(logger, "warn")
	t.Cleanup(func() { pkglog.SetupLogger(pkglog.Default(), level) })

	tests := []struct {
		name        string
		yaml        string
		want        string
		wantEnabled bool
	}{
		{
			name: "unknown top setting",
			yaml: "      bogus: true\n",
			want: `unknown linear pipeline setting "bogus"`,
		},
		{
			name: "negative min_relative_change",
			yaml: "      min_relative_change: -0.1\n",
			want: "linear pipeline min_relative_change must be a non-negative finite number, got -0.1",
		},
		{
			name:        "both detectors with enabled true keeps linear active",
			yaml:        "      enabled: true\n      scanmw:\n        min_points: 24\n      holt_residual:\n        warmup_points: 15\n",
			want:        "linear pipeline accepts at most one detector block",
			wantEnabled: true,
		},
		{
			name: "unknown scanmw setting",
			yaml: "      scanmw:\n        bogus: 1\n",
			want: `unknown linear detector setting "bogus"`,
		},
		{
			name: "zero scanmw min_points",
			yaml: "      scanmw:\n        min_points: 0\n",
			want: "linear scanmw min_points must be > 0, got 0",
		},
		{
			name: "zero scanmw max_points",
			yaml: "      scanmw:\n        max_points: 0\n",
			want: "linear scanmw max_points must be > 0, got 0",
		},
		{
			name: "zero scanmw min_segment",
			yaml: "      scanmw:\n        min_segment: 0\n",
			want: "linear scanmw min_segment must be > 0, got 0",
		},
		{
			name: "unknown holt setting",
			yaml: "      holt_residual:\n        alpha: 0.1\n",
			want: `unknown linear detector setting "alpha"`,
		},
		{
			name: "zero warmup_points",
			yaml: "      holt_residual:\n        warmup_points: 0\n",
			want: "linear holt_residual warmup_points must be > 0, got 0",
		},
		{
			name: "zero residual_window",
			yaml: "      holt_residual:\n        residual_window: 0\n",
			want: "linear holt_residual residual_window must be > 0, got 0",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			output.Reset()
			cfg := configmock.NewFromYAML(t, "anomaly_detection:\n  metric_pipeline:\n    enabled: true\n    linear:\n"+tc.yaml)
			settings, err := settingsFromAgentConfig(defaultCatalog(), cfg)
			require.NoError(t, err)
			require.NotNil(t, settings.LinearPipeline)
			require.Equal(t, tc.wantEnabled, settings.LinearPipeline.Enabled)
			require.Nil(t, settings.LinearPipeline.ScanMW)
			require.Nil(t, settings.LinearPipeline.HoltResidual)
			require.InDelta(t, defaultLinearMinRelativeChange, settings.LinearPipeline.MinRelativeChange, 1e-12)

			detectors, _, _, _, _ := instantiateForTest(t, defaultCatalog(), settings)
			pipeline := detectors[0].detector.(*MetricPipeline)
			if tc.wantEnabled {
				require.Len(t, pipeline.registrations, 2)
				linear := pipeline.registrations[pipeline.byKind[observerdef.LINEAR]].detector.(*LinearPipeline)
				require.Equal(t, "linear_pipeline:scanmw", linear.Name())
			} else {
				require.Len(t, pipeline.registrations, 1)
			}

			pkglog.Flush()
			require.Contains(t, output.String(), tc.want)
		})
	}
}

func TestSettingsFromAgentConfigStablePipeline(t *testing.T) {
	cfg := configmock.NewFromYAML(t, `
anomaly_detection:
  metric_pipeline:
    enabled: true
    stable:
      min_relative_change: 0
`)
	settings, err := settingsFromAgentConfig(defaultCatalog(), cfg)
	require.NoError(t, err)
	require.NotNil(t, settings.StablePipeline)
	require.Zero(t, settings.StablePipeline.MinRelativeChange)
	detectors, _, _, _, _ := instantiateForTest(t, defaultCatalog(), settings)
	pipeline := detectors[0].detector.(*MetricPipeline)
	stable := pipeline.registrations[0].detector.(*StablePipeline)
	require.Nil(t, stable.gate, "explicit zero must construct no gate")
	require.True(t, pipeline.anomalyCutoff)

	cfg = configmock.NewFromYAML(t, `
anomaly_detection:
  metric_pipeline:
    enabled: true
    stable:
      min_relative_change: 0.2
`)
	settings, err = settingsFromAgentConfig(defaultCatalog(), cfg)
	require.NoError(t, err)
	require.NotNil(t, settings.StablePipeline)
	require.InDelta(t, 0.2, settings.StablePipeline.MinRelativeChange, 1e-12)
	detectors, _, _, _, _ = instantiateForTest(t, defaultCatalog(), settings)
	pipeline = detectors[0].detector.(*MetricPipeline)
	stable = pipeline.registrations[0].detector.(*StablePipeline)
	require.NotNil(t, stable.gate)
	require.InDelta(t, 0.2, stable.gate.minChange, 1e-12)
}

func TestScanDetectors_CatalogConfiguration(t *testing.T) {
	for _, name := range []string{"scanmw", "scanwelch"} {
		for _, source := range []string{"agent", "json"} {
			for _, enabled := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/enabled=%t", name, source, enabled), func(t *testing.T) {
					var settings ComponentSettings
					var err error
					if source == "agent" {
						cfg := configmock.NewFromYAML(t, fmt.Sprintf(`
anomaly_detection:
  detectors:
    %s:
      enabled: %t
      min_points: 42
      max_points: 84
`, name, enabled))
						settings, err = settingsFromAgentConfig(defaultCatalog(), cfg)
					} else {
						settings, err = ParseSettingsFromJSON(map[string]json.RawMessage{
							name: json.RawMessage(fmt.Sprintf(
								`{"enabled":%t,"min_points":42,"max_points":84}`,
								enabled)),
						})
					}
					require.NoError(t, err)
					detectors, _, _, _, components := instantiateForTest(t, defaultCatalog(), settings)
					var want, got any
					switch d := components[name].instance.(type) {
					case *ScanMWDetector:
						cfg := DefaultScanMWConfig()
						cfg.MinPoints, cfg.MaxPoints = 42, 84
						want, got = cfg, d.config
					case *ScanWelchDetector:
						cfg := DefaultScanWelchConfig()
						cfg.MinPoints, cfg.MaxPoints = 42, 84
						want, got = cfg, d.config
					default:
						t.Fatalf("unexpected detector: %T", d)
					}
					require.Equal(t, want, components[name].activeConfig)
					require.Equal(t, want, got)
					require.Equal(t, enabled, components[name].enabled)
					if enabled {
						require.Contains(t, detectorNames(detectors), name)
					} else {
						require.NotContains(t, detectorNames(detectors), name)
					}
				})
			}
		}
	}
}

func TestSettingsFromAgentConfigStableDetectorSelection(t *testing.T) {
	tests := []struct {
		name           string
		block          string
		wantDetector   string
		wantMinPoints  int
		wantMaxPoints  int
		wantMinSegment int
		wantWarmup     int
		wantMaxRun     int
	}{
		{name: "scanmw", block: "scanmw:\n        min_points: 42\n        max_points: 84\n        min_segment: 6", wantDetector: "scanmw", wantMinPoints: 42, wantMaxPoints: 84, wantMinSegment: 6},
		{name: "scanmw_default_min_segment", block: "scanmw:\n        min_points: 15", wantDetector: "scanmw", wantMinPoints: 15, wantMaxPoints: 120, wantMinSegment: 12},
		{name: "scanwelch", block: "scanwelch:\n        min_points: 43\n        max_points: 85\n        min_segment: 7", wantDetector: "scanwelch", wantMinPoints: 43, wantMaxPoints: 85, wantMinSegment: 7},
		{name: "bocpd", block: "bocpd:\n        warmup_points: 44\n        max_run_length: 86", wantDetector: "bocpd", wantWarmup: 44, wantMaxRun: 86},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cfg := configmock.NewFromYAML(t, fmt.Sprintf(`
anomaly_detection:
  metric_pipeline:
    enabled: true
    stable:
      %s
`, test.block))
			settings, err := settingsFromAgentConfig(defaultCatalog(), cfg)
			require.NoError(t, err)
			require.NotNil(t, settings.StablePipeline)
			detectors, _, _, _, _ := instantiateForTest(t, defaultCatalog(), settings)
			require.Len(t, detectors, 1)
			pipeline := detectors[0].detector.(*MetricPipeline)
			stable := pipeline.registrations[0].detector.(*StablePipeline)
			require.Equal(t, "stable_pipeline:"+test.wantDetector, stable.Name())
			switch detector := stable.detector.(type) {
			case *ScanMWDetector:
				require.Equal(t, test.wantMinPoints, detector.config.MinPoints)
				require.Equal(t, test.wantMaxPoints, detector.config.MaxPoints)
				require.Equal(t, test.wantMinSegment, detector.config.MinSegment)
			case *ScanWelchDetector:
				require.Equal(t, test.wantMinPoints, detector.config.MinPoints)
				require.Equal(t, test.wantMaxPoints, detector.config.MaxPoints)
				require.Equal(t, test.wantMinSegment, detector.config.MinSegment)
			case *BOCPDDetector:
				require.Equal(t, test.wantWarmup, detector.config.WarmupPoints)
				require.Equal(t, test.wantMaxRun, detector.config.MaxRunLength)
				require.True(t, detector.stablePipelineEnabled)
			default:
				t.Fatalf("unexpected detector type %T", detector)
			}
		})
	}
}

func TestSettingsFromAgentConfigStableDetectorFallbackWarnings(t *testing.T) {
	level, err := pkglog.GetLogLevelSpec()
	require.NoError(t, err)
	var output bytes.Buffer
	logger, err := pkglog.LoggerFromWriterWithMinLevelAndMsgFormat(&output, pkglog.WarnLvl)
	require.NoError(t, err)
	pkglog.SetupLogger(logger, "warn")
	t.Cleanup(func() { pkglog.SetupLogger(pkglog.Default(), level) })

	tests := []struct {
		name string
		yaml string
		want string
	}{
		{
			name: "multiple blocks",
			yaml: `
      scanmw:
        min_points: 42
      bocpd:
        warmup_points: 42
`,
			want: "stable pipeline accepts at most one detector block",
		},
		{
			name: "unknown detector",
			yaml: `
      holt_residual:
        warmup_points: 42
`,
			want: "unknown stable pipeline detector \"holt_residual\"",
		},
		{
			name: "unknown field",
			yaml: `
      scanmw:
        min_points: 42
        enabled: true
`,
			want: "unknown stable detector setting \"enabled\"",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			output.Reset()
			cfg := configmock.NewFromYAML(t, "anomaly_detection:\n  metric_pipeline:\n    enabled: true\n    stable:\n"+test.yaml)
			settings, err := settingsFromAgentConfig(defaultCatalog(), cfg)
			require.NoError(t, err)
			require.Nil(t, settings.StablePipeline)
			detectors, _, _, _, _ := instantiateForTest(t, defaultCatalog(), settings)
			require.Len(t, detectors, 1)
			pipeline := detectors[0].detector.(*MetricPipeline)
			stable := pipeline.registrations[0].detector.(*StablePipeline)
			require.IsType(t, &ScanMWDetector{}, stable.detector)

			pkglog.Flush()
			require.Contains(t, output.String(), test.want)
		})
	}
}

func TestSettingsFromAgentConfigStableDetectorMinSegmentFallbackWarning(t *testing.T) {
	level, err := pkglog.GetLogLevelSpec()
	require.NoError(t, err)
	var output bytes.Buffer
	logger, err := pkglog.LoggerFromWriterWithMinLevelAndMsgFormat(&output, pkglog.WarnLvl)
	require.NoError(t, err)
	pkglog.SetupLogger(logger, "warn")
	t.Cleanup(func() { pkglog.SetupLogger(pkglog.Default(), level) })

	tests := []struct {
		name           string
		yaml           string
		wantMinSegment int
		wantWarn       string
	}{
		{
			name: "scanmw non-positive min_segment",
			yaml: `
      scanmw:
        min_segment: 0
`,
			wantMinSegment: 12,
			wantWarn:       "anomaly_detection.metric_pipeline.stable.scanmw.min_segment=0 must be > 0; using 12",
		},
		{
			name: "scanmw min_segment exceeds half max_points",
			yaml: `
      scanmw:
        min_segment: 61
`,
			wantMinSegment: 12,
			wantWarn:       "ScanMW min_segment=61 exceeds half of max_points=120; using 12",
		},
		{
			name: "scanwelch non-positive min_segment",
			yaml: `
      scanwelch:
        min_segment: -1
`,
			wantMinSegment: 12,
			wantWarn:       "anomaly_detection.metric_pipeline.stable.scanwelch.min_segment=-1 must be > 0; using 12",
		},
		{
			name: "scanwelch min_segment exceeds half max_points",
			yaml: `
      scanwelch:
        max_points: 40
        min_segment: 21
`,
			wantMinSegment: 12,
			wantWarn:       "ScanWelch min_segment=21 exceeds half of max_points=40; using 12",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			output.Reset()
			cfg := configmock.NewFromYAML(t, "anomaly_detection:\n  metric_pipeline:\n    enabled: true\n    stable:\n"+test.yaml)
			settings, err := settingsFromAgentConfig(defaultCatalog(), cfg)
			require.NoError(t, err)
			detectors, _, _, _, _ := instantiateForTest(t, defaultCatalog(), settings)
			require.Len(t, detectors, 1)
			pipeline := detectors[0].detector.(*MetricPipeline)
			stable := pipeline.registrations[0].detector.(*StablePipeline)
			switch d := stable.detector.(type) {
			case *ScanMWDetector:
				require.Equal(t, test.wantMinSegment, d.config.MinSegment)
			case *ScanWelchDetector:
				require.Equal(t, test.wantMinSegment, d.config.MinSegment)
			default:
				t.Fatalf("unexpected detector type %T", d)
			}
			pkglog.Flush()
			require.Contains(t, output.String(), test.wantWarn)
		})
	}
}

// Every catalog detector can be enabled through anomaly_detection.detectors.*.
// Check all of them, including those disabled by default, so a new detector
// cannot silently use FormatAnomaly's generic fallback when it starts emitting.
func TestDefaultCatalog_EmittingDetectorsHaveAnomalyFormatter(t *testing.T) {
	for _, entry := range defaultCatalog().Entries() {
		if entry.kind != componentDetector {
			continue
		}
		t.Run(entry.name, func(t *testing.T) {
			detector, ok := entry.factory(entry.defaultConfig).(interface{ Name() string })
			require.True(t, ok, "catalog detector must expose its runtime name")
			require.Equal(t, entry.name, detector.Name())

			anomaly := observerdef.Anomaly{
				Source:       observerdef.SeriesDescriptor{Name: "metric", Aggregate: observerdef.AggregateAverage},
				DetectorName: detector.Name(),
				DebugInfo: &observerdef.AnomalyDebugInfo{
					BOCPDTrigger: observerdef.BOCPDTriggerChangePointProbability,
				},
			}
			title, description := observerdef.FormatAnomaly(anomaly)
			require.NotEqual(t, "Anomaly detected: "+detector.Name()+": metric:avg", title,
				"configurable detector is missing an anomaly formatter")
			require.NotEmpty(t, description, "configurable detector is missing an anomaly description")
		})
	}
}

func TestTestbenchCatalogAndSettingsIncludePassthrough(t *testing.T) {
	found := false
	for _, entry := range TestbenchCatalogEntries() {
		if entry.Name == TestbenchPassthroughComponentName {
			found = true
			require.Equal(t, "correlator", entry.Kind)
			require.False(t, entry.DefaultEnabled)
		}
	}
	require.True(t, found)

	settings, err := ParseSettingsFromJSON(map[string]json.RawMessage{
		TestbenchPassthroughComponentName: json.RawMessage(`{"enabled":true}`),
	})
	require.NoError(t, err)
	require.True(t, settings.Enabled[TestbenchPassthroughComponentName])
}

// TestValidateDetectorTeardownContract_FlagsBareDetector confirms the
// validator rejects a Detector that doesn't implement SeriesRemover.
func TestValidateDetectorTeardownContract_FlagsBareDetector(t *testing.T) {
	cat := &componentCatalog{
		entries: []componentEntry{
			{
				name:           "bare-detector",
				kind:           componentDetector,
				factory:        func(any) any { return &bareDetectorForValidator{} },
				defaultEnabled: true,
			},
		},
	}
	err := cat.validateDetectorTeardownContract()
	require.Error(t, err)
	var contractErr *detectorTeardownContractError
	require.True(t, errors.As(err, &contractErr), "error must be detectorTeardownContractError")
	require.Equal(t, "bare-detector", contractErr.name)
}

func TestApplyTestbenchDefaults(t *testing.T) {
	settings := ApplyTestbenchDefaults(ComponentSettings{})

	require.Equal(t, 20, settings.configs["bocpd"].(BOCPDConfig).WarmupPoints)
	holt := settings.configs["holt_residual"].(HoltResidualConfig)
	require.Equal(t, 15, holt.WarmupPoints)
	require.Equal(t, 25, holt.ResidualWindow)
	tukey := settings.configs["tukey_biweight"].(TukeyBiweightConfig)
	require.Equal(t, 40, tukey.WindowSize)
	require.Equal(t, 20, tukey.MinPoints)
	require.True(t, settings.Enabled["anomaly_scorer"])
	require.NotContains(t, settings.Enabled, "time_cluster")
	scorer := settings.configs["anomaly_scorer"].(AnomalyScorerConfig)
	require.True(t, scorer.CorrelationEvents)
	require.Equal(t, DefaultAnomalyScorerConfig().CooldownSecs, scorer.CooldownSecs)
	require.NotNil(t, settings.StablePipeline)
	require.InDelta(t, defaultStableMinRelativeChange, settings.StablePipeline.MinRelativeChange, 1e-12)
	require.NotNil(t, settings.LinearPipeline)
	require.False(t, settings.LinearPipeline.Enabled)
}

func TestApplyTestbenchDefaults_PreservesExplicitConfig(t *testing.T) {
	settings, err := ParseSettingsFromJSON(map[string]json.RawMessage{
		"bocpd":          json.RawMessage(`{"warmup_points": 42}`),
		"scanmw":         json.RawMessage(`{"min_points": 42, "max_points": 84}`),
		"scanwelch":      json.RawMessage(`{"min_points": 42, "max_points": 84}`),
		"anomaly_scorer": json.RawMessage(`{"enabled":false,"cooldown_secs":0}`),
		"time_cluster":   json.RawMessage(`{"enabled":true}`),
	})
	require.NoError(t, err)

	settings = ApplyTestbenchDefaults(settings)
	require.Equal(t, 42, settings.configs["bocpd"].(BOCPDConfig).WarmupPoints)
	scanMW := settings.configs["scanmw"].(ScanMWConfig)
	require.Equal(t, 42, scanMW.MinPoints)
	require.Equal(t, 84, scanMW.MaxPoints)
	scanWelch := settings.configs["scanwelch"].(ScanWelchConfig)
	require.Equal(t, 42, scanWelch.MinPoints)
	require.Equal(t, 84, scanWelch.MaxPoints)
	require.False(t, settings.Enabled["anomaly_scorer"])
	require.Zero(t, settings.configs["anomaly_scorer"].(AnomalyScorerConfig).CooldownSecs)
	require.True(t, settings.Enabled["time_cluster"])
}

// bareDetectorForValidator is a minimal observerdef.Detector that
// intentionally does NOT implement SeriesRemover — used to drive the
// negative cases of validateDetectorTeardownContract.
type bareDetectorForValidator struct{}

func (*bareDetectorForValidator) Name() string { return "bare-detector" }
func (*bareDetectorForValidator) Ready() bool  { return true }
func (*bareDetectorForValidator) Detect(_ observerdef.StorageReader, _ int64, _ observerdef.DetectionFilter) observerdef.DetectionResult {
	return observerdef.DetectionResult{}
}

// JSON toggles and partial hyperparameter overrides must use the same warmup
// as --only, while explicit values and the generic parser remain authoritative.
func TestParseTestbenchSettingsFromJSON(t *testing.T) {
	overrides := map[string]json.RawMessage{
		"bocpd":          json.RawMessage(`{"enabled":true,"hazard":0.08}`),
		"holt_residual":  json.RawMessage(`{"enabled":true,"alpha":0.4}`),
		"tukey_biweight": json.RawMessage(`{"enabled":true,"z_threshold":6}`),
		"scanmw":         json.RawMessage(`{"enabled":true,"max_points":96}`),
		"scanwelch":      json.RawMessage(`{"enabled":true}`),
		"anomaly_scorer": json.RawMessage(`{"enabled":true}`),
	}
	settings, err := ParseTestbenchSettingsFromJSON(overrides)
	require.NoError(t, err)
	bocpd := settings.configs["bocpd"].(BOCPDConfig)
	require.Equal(t, 20, bocpd.WarmupPoints)
	require.Equal(t, 0.08, bocpd.Hazard)
	holt := settings.configs["holt_residual"].(HoltResidualConfig)
	require.Equal(t, 15, holt.WarmupPoints)
	require.Equal(t, 25, holt.ResidualWindow)
	require.Equal(t, 0.4, holt.Alpha)
	tukey := settings.configs["tukey_biweight"].(TukeyBiweightConfig)
	require.Equal(t, 20, tukey.MinPoints)
	require.Equal(t, 40, tukey.WindowSize)
	require.Equal(t, 6.0, tukey.ZThreshold)
	require.Equal(t, 30, settings.configs["scanmw"].(ScanMWConfig).MinPoints)
	require.Equal(t, 96, settings.configs["scanmw"].(ScanMWConfig).MaxPoints)
	require.Equal(t, 30, settings.configs["scanwelch"].(ScanWelchConfig).MinPoints)
	scorer := settings.configs["anomaly_scorer"].(AnomalyScorerConfig)
	require.True(t, scorer.CorrelationEvents)
	require.Equal(t, DefaultAnomalyScorerConfig().CooldownSecs, scorer.CooldownSecs)

	production, err := ParseSettingsFromJSON(overrides)
	require.NoError(t, err)
	require.Equal(t, 60, production.configs["bocpd"].(BOCPDConfig).WarmupPoints)
	require.Equal(t, 24, production.configs["holt_residual"].(HoltResidualConfig).WarmupPoints)
	require.Equal(t, 60, production.configs["holt_residual"].(HoltResidualConfig).ResidualWindow)
	require.Equal(t, 80, production.configs["tukey_biweight"].(TukeyBiweightConfig).MinPoints)
	require.Equal(t, 30, production.configs["scanmw"].(ScanMWConfig).MinPoints)

	explicit, err := ParseTestbenchSettingsFromJSON(map[string]json.RawMessage{
		"bocpd":          json.RawMessage(`{"warmup_points":42}`),
		"holt_residual":  json.RawMessage(`{"warmup_points":6,"residual_window":18}`),
		"tukey_biweight": json.RawMessage(`{"min_points":20,"window_size":60}`),
		"scanmw":         json.RawMessage(`{"min_points":42}`),
		"scanwelch":      json.RawMessage(`{"min_points":36}`),
		"anomaly_scorer": json.RawMessage(`{"enabled":false,"cooldown_secs":0,"correlation_events":false}`),
	})
	require.NoError(t, err)
	require.Equal(t, 42, explicit.configs["bocpd"].(BOCPDConfig).WarmupPoints)
	require.Equal(t, 6, explicit.configs["holt_residual"].(HoltResidualConfig).WarmupPoints)
	require.Equal(t, 18, explicit.configs["holt_residual"].(HoltResidualConfig).ResidualWindow)
	require.Equal(t, 20, explicit.configs["tukey_biweight"].(TukeyBiweightConfig).MinPoints)
	require.Equal(t, 60, explicit.configs["tukey_biweight"].(TukeyBiweightConfig).WindowSize)
	require.Equal(t, 42, explicit.configs["scanmw"].(ScanMWConfig).MinPoints)
	require.Equal(t, 36, explicit.configs["scanwelch"].(ScanWelchConfig).MinPoints)
	require.False(t, explicit.Enabled["anomaly_scorer"])
	require.Zero(t, explicit.configs["anomaly_scorer"].(AnomalyScorerConfig).CooldownSecs)
	require.False(t, explicit.configs["anomaly_scorer"].(AnomalyScorerConfig).CorrelationEvents)
}

func TestTestbenchScorerReorderProfileAndValidation(t *testing.T) {
	settings := ApplyTestbenchDefaults(ComponentSettings{})
	scorer := settings.configs["anomaly_scorer"].(AnomalyScorerConfig)
	require.Equal(t, int64(600), scorer.ReorderingWindowSecs)
	require.Equal(t, "clamp", scorer.LateAnomalyBehavior)

	explicit, err := ParseTestbenchSettingsFromJSON(map[string]json.RawMessage{
		"anomaly_scorer": json.RawMessage(`{"anomaly_reordering_window_secs":0}`),
	})
	require.NoError(t, err)
	require.Equal(t, int64(0), explicit.configs["anomaly_scorer"].(AnomalyScorerConfig).ReorderingWindowSecs)

	for _, raw := range []json.RawMessage{
		json.RawMessage(`{"anomaly_reordering_window_secs":3601}`),
		json.RawMessage(`{"anomaly_reordering_window_secs":-1}`),
		json.RawMessage(`{"late_anomaly_behavior":"backfill"}`),
		json.RawMessage(`{"scoring_algorithm":"invalid_algo"}`),
	} {
		_, err := ParseTestbenchSettingsFromJSON(map[string]json.RawMessage{"anomaly_scorer": raw})
		require.Error(t, err)
	}

	algoParsed, err := ParseTestbenchSettingsFromJSON(map[string]json.RawMessage{
		"anomaly_scorer": json.RawMessage(`{"scoring_algorithm":"mean_saturation"}`),
	})
	require.NoError(t, err)
	require.Equal(t, ScoringAlgorithmMeanSaturation, algoParsed.configs["anomaly_scorer"].(AnomalyScorerConfig).ScoringAlgorithm)
}

func instantiateForTest(t testing.TB, catalog *componentCatalog, settings ComponentSettings) (
	[]detectorRegistration,
	[]observerdef.Correlator,
	*anomalyScorer,
	[]observerdef.LogMetricsExtractor,
	map[string]*componentInstance,
) {
	detectors, correlators, scorer, extractors, components, err := catalog.Instantiate(settings)
	require.NoError(t, err)
	return detectors, correlators, scorer, extractors, components
}

func TestDefaultCatalogPreservesBothLogExtractors(t *testing.T) {
	_, _, _, extractors, components := instantiateForTest(t, defaultCatalog(), ComponentSettings{})
	require.Len(t, extractors, 2)
	require.Equal(t, LogMetricsExtractorName, extractors[0].Name())
	require.Equal(t, LogPatternExtractorName, extractors[1].Name())
	require.Contains(t, components, LogPatternExtractorName)
	require.Equal(t, 0.6, extractors[0].(*LogMetricsExtractor).config.MinTokenMatchRatio)
	require.Equal(t, DefaultLogPatternExtractorConfig(), extractors[1].(*LogPatternExtractor).config)
}
