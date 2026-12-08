// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package observerimpl

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/DataDog/datadog-agent/comp/anomalydetection/internal/servicefilter"
	observerdef "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/def"
	recorderdef "github.com/DataDog/datadog-agent/comp/anomalydetection/recorder/def"
	tagger "github.com/DataDog/datadog-agent/comp/core/tagger/def"
	taggertypes "github.com/DataDog/datadog-agent/comp/core/tagger/types"
	telemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	telemetryimpl "github.com/DataDog/datadog-agent/comp/core/telemetry/impl"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	compdef "github.com/DataDog/datadog-agent/comp/def"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/metrics"
	"github.com/DataDog/datadog-agent/pkg/tagset"
	"github.com/DataDog/datadog-agent/pkg/util/option"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"time"
)

type testLifecycle struct {
	hooks []compdef.Hook
}

func TestStorageConfigFromAgentConfigDerivesRetentionFromDetectorWindows(t *testing.T) {
	detectors := []detectorRegistration{{detector: NewBOCPDDetector(DefaultBOCPDConfig())}}

	for name, test := range map[string]struct {
		yaml string
		want int64
	}{
		"unset":      {want: 1816},
		"zero":       {yaml: "anomaly_detection:\n  storage:\n    point_retention: 0s\n", want: 1816},
		"short":      {yaml: "anomaly_detection:\n  storage:\n    point_retention: 30s\n", want: 1816},
		"sufficient": {yaml: "anomaly_detection:\n  storage:\n    point_retention: 3200s\n", want: 3200},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := configmock.NewFromYAML(t, test.yaml)
			storageCfg := storageConfigFromAgentConfig(cfg, detectors)
			require.Equal(t, test.want, storageCfg.PointRetentionSecs)
			require.Equal(t, 120, storageCfg.MaxPointsPerSeries)
		})
	}
}

func TestStorageConfigFromAgentConfigValidatesSeriesCapacity(t *testing.T) {
	defaults := DefaultStorageConfig()
	tests := []struct {
		name      string
		maxSeries int
		ratio     float64
		wantMax   int
		wantRatio float64
	}{
		{name: "valid lower bounds", maxSeries: 1, ratio: 0, wantMax: 1, wantRatio: 0},
		{name: "valid ratio below one", maxSeries: 123, ratio: 0.999, wantMax: 123, wantRatio: 0.999},
		{name: "zero max and ratio one use defaults", maxSeries: 0, ratio: 1, wantMax: defaults.MaxSeries, wantRatio: defaults.EvictionFloorRatio},
		{name: "negative values use defaults", maxSeries: -1, ratio: -0.1, wantMax: defaults.MaxSeries, wantRatio: defaults.EvictionFloorRatio},
		{name: "ratio above one uses default", maxSeries: 123, ratio: 1.1, wantMax: 123, wantRatio: defaults.EvictionFloorRatio},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := configmock.NewFromYAML(t, fmt.Sprintf(`
anomaly_detection:
  storage:
    max_series: %d
    eviction_floor_ratio: %g
`, tc.maxSeries, tc.ratio))

			got := storageConfigFromAgentConfig(cfg, nil)
			require.Equal(t, tc.wantMax, got.MaxSeries)
			require.Equal(t, tc.wantRatio, got.EvictionFloorRatio)
		})
	}
}

func TestMaxDetectorPoints(t *testing.T) {
	bocpdConfig := DefaultBOCPDConfig()
	bocpdConfig.WarmupPoints = 40
	detectors := []detectorRegistration{
		{detector: NewBOCPDDetector(bocpdConfig)},
		{detector: NewHoltResidualDetector(DefaultHoltResidualConfig())},
		{detector: NewTukeyBiweightDetector(DefaultTukeyBiweightConfig())},
		{detector: NewScanMWDetector(DefaultScanMWConfig())},
		{detector: NewScanWelchDetector(DefaultScanWelchConfig())},
	}
	require.Equal(t, 120, maxDetectorPoints(detectors))
}

func (l *testLifecycle) Append(h compdef.Hook) {
	l.hooks = append(l.hooks, h)
}

func requireNoObserverMetricFamilies(t *testing.T, telemetryComp telemetry.Component) {
	t.Helper()

	metricFamilies, err := telemetryComp.Gather(telemetry.NoFilter)
	require.NoError(t, err)

	for _, family := range metricFamilies {
		if strings.HasPrefix(family.GetName(), "observer__") {
			t.Fatalf("unexpected observer metric family initialized: %s", family.GetName())
		}
	}
}

func TestNewComponentReturnsErrorForInvalidMetricProcessingRulesConfig(t *testing.T) {
	testCases := []struct {
		name        string
		yaml        string
		errContains string
	}{
		{
			name: "invalid rule type",
			yaml: `
anomaly_detection:
  reporting:
    events:
      enabled: true
  metrics:
    enabled: true
    processing_rules:
      - type: invalid_type
        name: bad_rule
`,
			errContains: `anomaly_detection.metrics.processing_rules: rule "bad_rule": unsupported type "invalid_type"`,
		},
		{
			name: "invalid name pattern",
			yaml: `
anomaly_detection:
  reporting:
    events:
      enabled: true
  metrics:
    enabled: true
    processing_rules:
      - type: exclude_at_match
        name: bad_pattern
        name_pattern: kubernetes.*.cpu
`,
			errContains: "anomaly_detection.metrics.processing_rules: rule \"bad_pattern\": name_pattern must be a prefix with an optional trailing *",
		},
		{
			name: "invalid allowed metric type",
			yaml: `
anomaly_detection:
  reporting:
    events:
      enabled: true
  metrics:
    enabled: true
    allowed_types:
      - Gauge
      - bogus_type
`,
			errContains: `anomaly_detection.metrics.allowed_types: invalid metric type "bogus_type" (valid types: Unknown, Gauge, Rate, Count, MonotonicCount, Counter, Histogram, Historate, Set, Distribution, GaugeWithTimestamp, CountWithTimestamp, HistogramBucket)`,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := configmock.NewFromYAML(t, tc.yaml)
			lc := &testLifecycle{}
			telComp := telemetryimpl.NewMock(t)

			_, err := NewComponent(Requires{
				Lifecycle: lc,
				Config:    cfg,
				Telemetry: telComp,
			})
			require.Error(t, err)
			require.Contains(t, err.Error(), tc.errContains)
		})
	}
}

func TestNewComponentWithAnalysisDisabledUsesNoopHandleAndDoesNotInitializeObserverMetrics(t *testing.T) {
	cfg := configmock.NewFromYAML(t, `
anomaly_detection:
  metrics:
    enabled: true
    processing_rules:
      - type: exclude_at_match
        name: drop_dogstatsd
        source: dogstatsd
`)
	lc := &testLifecycle{}
	telComp := telemetryimpl.NewMock(t)

	provides, err := NewComponent(Requires{
		Lifecycle: lc,
		Config:    cfg,
		Telemetry: telComp,
	})
	require.NoError(t, err)

	handle := provides.Comp.GetHandle("dogstatsd")
	_, ok := handle.(*noopObserveHandle)
	require.Truef(t, ok, `GetHandle("dogstatsd") returned %T, want *noopObserveHandle`, handle)

	requireNoObserverMetricFamilies(t, telComp)
}

func TestNewComponentReadsInactiveSeriesEvictionStorageConfig(t *testing.T) {
	tt := []struct {
		name          string
		storageConfig string
		wantTTL       int64
		wantInterval  int64
	}{
		{
			name: "configured",
			storageConfig: `
    inactive_series_ttl: 30m
    inactive_series_check_interval: 10m`,
			wantTTL:      30 * 60,
			wantInterval: 10 * 60,
		},
		{
			name: "disabled with zero",
			storageConfig: `
    inactive_series_ttl: 0s
    inactive_series_check_interval: 0s`,
			wantTTL:      0,
			wantInterval: 0,
		},
		{
			name: "negative values retain defaults",
			storageConfig: `
    inactive_series_ttl: -1s
    inactive_series_check_interval: -1s`,
			wantTTL:      storageInactiveSeriesTTLSeconds,
			wantInterval: storageInactiveSeriesCheckIntervalSeconds,
		},
	}

	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			cfg := configmock.NewFromYAML(t, `
anomaly_detection:
  reporting:
    events:
      enabled: true
  storage:
`+tc.storageConfig)

			provides, err := NewComponent(Requires{
				Lifecycle: &testLifecycle{},
				Config:    cfg,
				Telemetry: telemetryimpl.NewMock(t),
			})
			require.NoError(t, err)
			obs, ok := provides.Comp.(*observerImpl)
			require.True(t, ok)
			require.Equal(t, tc.wantTTL, obs.engine.storage.cfg.InactiveSeriesTTLSeconds)
			require.Equal(t, tc.wantInterval, obs.engine.storage.cfg.InactiveSeriesCheckIntervalSeconds)
		})
	}
}

func TestLogPatternLimitFromAgentConfig(t *testing.T) {
	for _, test := range []struct {
		value string
		want  int
	}{
		{"7", 7}, {"0", 3000}, {"-1", 3000},
	} {
		t.Run(test.value, func(t *testing.T) {
			cfg := configmock.NewFromYAML(t, "anomaly_detection:\n  detectors:\n    log_pattern_extractor:\n      max_patterns: "+test.value+"\n")
			settings, err := settingsFromAgentConfig(defaultCatalog(), cfg)
			require.NoError(t, err)
			actual := settings.configs[LogPatternExtractorName].(LogPatternExtractorConfig)
			require.Equal(t, test.want, actual.MaxPatterns)
			require.Equal(t, test.want, NewLogPatternExtractor(actual).taggedClusterer.MaxPatterns)
		})
	}
}

func TestLogMetricsMatchingFromAgentConfig(t *testing.T) {
	for _, test := range []struct {
		value string
		want  float64
	}{
		{"0.6", 0.6}, {"0.9", 0.9}, {"0", 0.6}, {"1.1", 0.6},
	} {
		t.Run(test.value, func(t *testing.T) {
			cfg := configmock.NewFromYAML(t, "anomaly_detection:\n  detectors:\n    log_metrics_extractor:\n      min_token_match_ratio: "+test.value+"\n")
			settings, err := settingsFromAgentConfig(defaultCatalog(), cfg)
			require.NoError(t, err)
			actual := settings.configs[LogMetricsExtractorName].(LogMetricsExtractorConfig)
			require.Equal(t, test.want, actual.MinTokenMatchRatio)
			require.Equal(t, test.want, NewLogMetricsExtractor(actual).config.MinTokenMatchRatio)
			defaults := DefaultLogMetricsExtractorConfig()
			require.Equal(t, defaults.maxPatterns, actual.maxPatterns)
			require.Equal(t, defaults.maxPatternsPerGroup, actual.maxPatternsPerGroup)
			require.Equal(t, defaults.maxTagGroups, actual.maxTagGroups)
			require.Equal(t, defaults.patternIdleTTLSeconds, actual.patternIdleTTLSeconds)
		})
	}
}

func TestNewComponentIngestLogServiceFilterStartup(t *testing.T) {
	startObserver := func(t *testing.T, yamlCfg string) (*observerImpl, telemetry.Component) {
		t.Helper()
		cfg := configmock.NewFromYAML(t, yamlCfg)
		lc := &testLifecycle{}
		telComp := telemetryimpl.NewMock(t)
		provides, err := NewComponent(Requires{
			Config:    cfg,
			Telemetry: telComp,
			Recorder:  option.None[recorderdef.Component](),
			Lifecycle: lc,
		})
		require.NoError(t, err)
		obs := provides.Comp.(*observerImpl)
		t.Cleanup(func() {
			for idx := len(lc.hooks) - 1; idx >= 0; idx-- {
				if lc.hooks[idx].OnStop != nil {
					_ = lc.hooks[idx].OnStop(context.Background())
				}
			}
		})
		return obs, telComp
	}

	t.Run("block policy with empty allowed_services blocks logs and suppresses agentLogTap", func(t *testing.T) {
		obs, telComp := startObserver(t, `
logs_config:
  experimental_adaptive_sampling:
    smart_severity_profiles:
      enabled: true
anomaly_detection:
  ingest:
    default_service_policy: block
`)
		require.NotNil(t, obs.agentLogTap)
		assert.True(t, obs.agentLogTap.suppressed.Load())
		h := obs.GetHandle("logs")
		h.ObserveLog(&countingTagsLogView{source: "docker", service: "checkout", status: "error", content: "drop"})
		obs.Flush()
		assert.Equal(t, 1.0, observerMetric(t, telComp, telemetryFilteredLogs, nil).GetCounter().GetValue())

		// Switching to an allow-untagged filter re-enables agentLogTap.
		obs.setServiceFilter(nil)
		assert.False(t, obs.agentLogTap.suppressed.Load())
	})

	t.Run("allow policy with untagged_policy=block suppresses agentLogTap and blocks untagged logs", func(t *testing.T) {
		obs, telComp := startObserver(t, `
logs_config:
  experimental_adaptive_sampling:
    smart_severity_profiles:
      enabled: true
anomaly_detection:
  ingest:
    default_service_policy: allow
    untagged_policy: block
`)
		require.NotNil(t, obs.agentLogTap)
		assert.True(t, obs.agentLogTap.suppressed.Load())
		h := obs.GetHandle("logs")
		h.ObserveLog(&countingTagsLogView{source: "docker", status: "error", tags: []string{"env:prod"}, content: "drop"})
		obs.Flush()
		assert.Equal(t, 1.0, observerMetric(t, telComp, telemetryFilteredLogs, nil).GetCounter().GetValue())
	})

	t.Run("block policy with allowed_services admits allowed logs and keeps untagged_policy=allow tap active", func(t *testing.T) {
		obs, telComp := startObserver(t, `
logs_config:
  experimental_adaptive_sampling:
    smart_severity_profiles:
      enabled: true
anomaly_detection:
  ingest:
    default_service_policy: block
    untagged_policy: allow
    allowed_services:
      - checkout
`)
		require.NotNil(t, obs.agentLogTap)
		assert.False(t, obs.agentLogTap.suppressed.Load())
		h := obs.GetHandle("logs")
		h.ObserveLog(&countingTagsLogView{source: "docker", service: "billing", status: "error", content: "drop"})
		h.ObserveLog(&countingTagsLogView{source: "docker", service: "checkout", status: "error", content: "accept"})
		obs.Flush()
		assert.Equal(t, 1.0, observerMetric(t, telComp, telemetryFilteredLogs, nil).GetCounter().GetValue())
		assert.Greater(t, observerMetric(t, telComp, telemetryLogsAcceptedBytes, map[string]string{"source": "containers"}).GetCounter().GetValue(), 0.0)
	})
}

type componentFakeWmeta struct {
	workloadmeta.Component
	*fakePodWmeta
}

func (w *componentFakeWmeta) Subscribe(name string, priority workloadmeta.SubscriberPriority, filter *workloadmeta.Filter) chan workloadmeta.EventBundle {
	return w.fakePodWmeta.Subscribe(name, priority, filter)
}

func (w *componentFakeWmeta) Unsubscribe(ch chan workloadmeta.EventBundle) {
	w.fakePodWmeta.Unsubscribe(ch)
}

type componentFakeTagger struct {
	tagger.Component
	*fakePodTagger
}

func (t *componentFakeTagger) Tag(entityID taggertypes.EntityID, card taggertypes.TagCardinality) ([]string, error) {
	return t.fakePodTagger.Tag(entityID, card)
}

func (t *componentFakeTagger) Subscribe(id string, filter *taggertypes.Filter) (taggertypes.Subscription, error) {
	return t.fakePodTagger.Subscribe(id, filter)
}

type componentMetricView struct {
	observerdef.MetricView
	name       string
	metricType metrics.MetricType
	tags       tagset.CompositeTags
}

func (m *componentMetricView) GetName() string                   { return m.name }
func (m *componentMetricView) GetValue() float64                 { return 1 }
func (m *componentMetricView) GetTags() tagset.CompositeTags     { return m.tags }
func (m *componentMetricView) GetHost() string                   { return "" }
func (m *componentMetricView) GetTimestampUnix() int64           { return 0 }
func (m *componentMetricView) GetSampleRate() float64            { return 1 }
func (m *componentMetricView) GetMetricType() metrics.MetricType { return m.metricType }

func TestNewComponentPodAnnotationDynamicServiceFilter(t *testing.T) {
	cfg := configmock.NewFromYAML(t, `
logs_config:
  experimental_adaptive_sampling:
    smart_severity_profiles:
      enabled: true
anomaly_detection:
  ingest:
    default_service_policy: block
`)
	lc := &testLifecycle{}
	telComp := telemetryimpl.NewMock(t)
	wmeta := &componentFakeWmeta{fakePodWmeta: newFakePodWmeta()}
	taggerComp := &componentFakeTagger{fakePodTagger: newFakePodTagger()}

	provides, err := NewComponent(Requires{
		Config:    cfg,
		Telemetry: telComp,
		WMeta:     option.New[workloadmeta.Component](wmeta),
		Tagger:    option.New[tagger.Component](taggerComp),
		Recorder:  option.None[recorderdef.Component](),
		Lifecycle: lc,
	})
	require.NoError(t, err)
	for _, h := range lc.hooks {
		if h.OnStart != nil {
			require.NoError(t, h.OnStart(context.Background()))
		}
	}
	t.Cleanup(func() {
		for idx := len(lc.hooks) - 1; idx >= 0; idx-- {
			if lc.hooks[idx].OnStop != nil {
				_ = lc.hooks[idx].OnStop(context.Background())
			}
		}
	})

	obs := provides.Comp.(*observerImpl)
	metricsHandle := obs.GetHandle("dogstatsd")
	logsHandle := obs.GetHandle("logs")

	sample := &componentMetricView{
		name:       "req.count",
		metricType: metrics.GaugeType,
		tags:       tagset.CompositeTagsFromSlice([]string{"service:payments"}),
	}
	acceptedMetricTags := map[string]string{"kind": "metrics", "source": "dogstatsd"}

	// Initially blocked by default_service_policy=block.
	require.False(t, obs.metricFilter.isServiceAllowed("dogstatsd", sample, 101))
	metricsHandle.ObserveMetric(sample, 101)
	logsHandle.ObserveLog(&countingTagsLogView{source: "docker", service: "payments", status: "error", content: "before"})
	obs.Flush()
	assert.Equal(t, 1.0, observerMetric(t, telComp, telemetryFilteredLogs, nil).GetCounter().GetValue())

	// Annotated pod enables payments dynamically.
	taggerComp.setTags(taggertypes.NewEntityID(taggertypes.KubernetesPodUID, "pod-1"), []string{"service:payments"}, false)
	wmeta.sendSet(makeTestPod("pod-1", "pay-1", map[string]string{
		servicefilter.PodAnnotationKey: `{"ingest": {"policy": "allow"}}`,
	}, nil, "ctr-1"))
	require.Eventually(t, func() bool {
		f := obs.logFilter.activeServiceFilter()
		return f != nil && f.AllowsService("payments")
	}, 2*time.Second, 10*time.Millisecond)

	metricsHandle.ObserveMetric(sample, 101)
	logsHandle.ObserveLog(&countingTagsLogView{source: "docker", service: "payments", status: "error", content: "during"})
	obs.Flush()
	assert.Equal(t, 1.0, observerMetric(t, telComp, telemetryObservationsAccepted, acceptedMetricTags).GetCounter().GetValue())
	assert.Greater(t, observerMetric(t, telComp, telemetryLogsAcceptedBytes, map[string]string{"source": "containers"}).GetCounter().GetValue(), 0.0)

	// Removing pod blocks payments again.
	wmeta.sendUnset("pod-1")
	require.Eventually(t, func() bool {
		f := obs.logFilter.activeServiceFilter()
		return f != nil && f.BlocksAll()
	}, 2*time.Second, 10*time.Millisecond)

	metricsHandle.ObserveMetric(sample, 101)
	logsHandle.ObserveLog(&countingTagsLogView{source: "docker", service: "payments", status: "error", content: "after"})
	obs.Flush()
	assert.Equal(t, 1.0, observerMetric(t, telComp, telemetryObservationsAccepted, acceptedMetricTags).GetCounter().GetValue())
	assert.Equal(t, 2.0, observerMetric(t, telComp, telemetryFilteredLogs, nil).GetCounter().GetValue())
}
