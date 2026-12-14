// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package observerimpl

import (
	"sync"
	"testing"
	"time"

	"github.com/DataDog/datadog-agent/comp/anomalydetection/internal/servicefilter"
	observerdef "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/def"
	recorderdef "github.com/DataDog/datadog-agent/comp/anomalydetection/recorder/def"
	telemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	telemetryimpl "github.com/DataDog/datadog-agent/comp/core/telemetry/impl"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/metrics"
	"github.com/DataDog/datadog-agent/pkg/tagset"
	"github.com/DataDog/datadog-agent/pkg/util/option"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func requireCounterMetricValueBySource(t testing.TB, source string, want float64, telemetryComp telemetry.Component) {
	t.Helper()

	metricFamilies, err := telemetryComp.Gather(telemetry.NoFilter)
	require.NoError(t, err)

	metricName := "observer__" + telemetryFilteredMetrics
	for _, family := range metricFamilies {
		if family.GetName() != metricName {
			continue
		}

		for _, metric := range family.GetMetric() {
			labels := map[string]string{}
			for _, label := range metric.GetLabel() {
				labels[label.GetName()] = label.GetValue()
			}
			if labels["source"] == source {
				assert.Equal(t, want, metric.GetCounter().GetValue())
				return
			}
		}
	}

	// Some variants create unused series only on use; absent is equivalent to zero.
	if want == 0 {
		return
	}

	t.Fatalf("counter %q with source=%q not found", metricName, source)
}

func requireNoCounterMetricForNameBySource(t testing.TB, metricName, source string, telemetryComp telemetry.Component) {
	t.Helper()

	metricFamilies, err := telemetryComp.Gather(telemetry.NoFilter)
	require.NoError(t, err)

	fullMetricName := "observer__" + metricName
	for _, family := range metricFamilies {
		if family.GetName() != fullMetricName {
			continue
		}

		for _, metric := range family.GetMetric() {
			labels := map[string]string{}
			for _, label := range metric.GetLabel() {
				labels[label.GetName()] = label.GetValue()
			}
			if labels["source"] == source {
				t.Fatalf("unexpected counter %q with source=%q found", fullMetricName, source)
			}
		}
	}
}

type tagsTrackingMetric struct {
	name      string
	value     float64
	tags      []string
	timestamp int64
	tagsRead  int
}

func (m *tagsTrackingMetric) GetName() string                   { return m.name }
func (m *tagsTrackingMetric) GetValue() float64                 { return m.value }
func (m *tagsTrackingMetric) GetHost() string                   { return "" }
func (m *tagsTrackingMetric) GetTimestampUnix() int64           { return m.timestamp }
func (m *tagsTrackingMetric) GetSampleRate() float64            { return 1.0 }
func (m *tagsTrackingMetric) GetMetricType() metrics.MetricType { return observerdef.UnknownType }
func (m *tagsTrackingMetric) GetTags() tagset.CompositeTags {
	m.tagsRead++
	return tagset.CompositeTagsFromSlice(m.tags)
}

func TestMetricsFilterRulesMuteSetBlocksMatchingMetric(t *testing.T) {
	filter, err := newDefaultMetricsFilterRules()
	require.NoError(t, err)

	tags := []string{"env:prod"}
	h := testStorageKeyForIdentity("check", "system.cpu.user", "", tags)
	filter.publishMutedSnapshot(map[uint64]struct{}{h: {}})

	assert.False(t, filter.isAllowed("system.cpu.user", "check", tags))
	assert.True(t, filter.isAllowed("system.mem.used", "check", tags))
	assert.True(t, filter.isAllowed("system.cpu.user", "dogstatsd", tags))
	// LogMetricsExtractorName bypasses the mute check entirely
	assert.True(t, filter.isAllowed("system.cpu.user", LogMetricsExtractorName, tags))
}

func TestPrepareMetricIngestStoresCanonicalSeriesKey(t *testing.T) {
	filter, err := newDefaultMetricsFilterRules()
	require.NoError(t, err)

	decision := prepareTestMetricIngest("dogstatsd", &metricObs{
		name: "system.cpu.user",
		host: "host-a",
		tags: testCompositeTags([]string{"service:api", "env:prod"}),
	}, filter)

	require.NotNil(t, decision.metric)
	assert.Equal(t,
		testStorageKeyForIdentity("dogstatsd", "system.cpu.user", "host-a", []string{"env:prod", "service:api"}),
		decision.metric.storageKey,
	)
}

func TestPrepareMetricIngestRetainsCompositeTagViews(t *testing.T) {
	filter, err := newDefaultMetricsFilterRules()
	require.NoError(t, err)
	first := []string{"service:api"}
	second := []string{"env:prod"}
	sample := &metricObs{
		name: "system.cpu.user",
		tags: tagset.NewCompositeTags(first, second),
	}

	decision := prepareTestMetricIngest("dogstatsd", sample, filter)

	require.NotNil(t, decision.metric)
	gotFirst, gotSecond := decision.metric.tags.UnsafeGet()
	require.Len(t, gotFirst, 1)
	require.Len(t, gotSecond, 1)
	assert.Same(t, &first[0], &gotFirst[0])
	assert.Same(t, &second[0], &gotSecond[0])
}

func TestMetricsFilterRulesAllowWithoutRules(t *testing.T) {
	filter, err := newMetricsFilterRules(nil)
	require.NoError(t, err)

	assert.True(t, filter.isAllowed("system.cpu.user", "dogstatsd", []string{"env:dev"}))
	assert.True(t, filter.isAllowed("kubernetes.cpu.usage", "check", nil))
}

func TestMetricsFilterRulesExcludeAtMatchByNamePattern(t *testing.T) {
	filter, err := newMetricsFilterRules([]metricsProcessingRule{{
		Type:        excludeAtMatch,
		Name:        "drop_kubernetes",
		NamePattern: "kubernetes.*",
	}})
	require.NoError(t, err)

	assert.False(t, filter.isAllowed("kubernetes.cpu.usage", "check", nil))
	assert.True(t, filter.isAllowed("system.cpu.user", "check", nil))
}

func TestMetricsFilterRulesIncludeAtMatchShortCircuitsButFallthroughAllows(t *testing.T) {
	filter, err := newMetricsFilterRules([]metricsProcessingRule{{
		Type:        includeAtMatch,
		Name:        "keep_kubernetes",
		NamePattern: "kubernetes.*",
	}})
	require.NoError(t, err)

	assert.True(t, filter.isAllowed("kubernetes.cpu.usage", "check", nil))
	assert.True(t, filter.isAllowed("system.cpu.user", "check", nil))
}

func TestMetricsFilterRulesTagAndSemantics(t *testing.T) {
	filter, err := newMetricsFilterRules([]metricsProcessingRule{{
		Type: excludeAtMatch,
		Name: "drop_dev_web",
		Tags: []string{"env:dev", "service:web"},
	}})
	require.NoError(t, err)

	assert.False(t, filter.isAllowed("system.cpu.user", "dogstatsd", []string{"env:dev", "service:web"}))
	assert.True(t, filter.isAllowed("system.cpu.user", "dogstatsd", []string{"env:dev"}))
	assert.True(t, filter.isAllowed("system.cpu.user", "dogstatsd", []string{"service:web"}))
}

func TestMetricsFilterRulesSourceFilter(t *testing.T) {
	filter, err := newMetricsFilterRules([]metricsProcessingRule{{
		Type:   excludeAtMatch,
		Name:   "drop_dogstatsd_dev",
		Source: "dogstatsd",
		Tags:   []string{"env:dev"},
	}})
	require.NoError(t, err)

	assert.False(t, filter.isAllowed("system.cpu.user", "dogstatsd", []string{"env:dev"}))
	assert.True(t, filter.isAllowed("system.cpu.user", "check", []string{"env:dev"}))
}

func TestMetricsFilterRulesHostFilter(t *testing.T) {
	filter, err := newMetricsFilterRules([]metricsProcessingRule{{
		Type: excludeAtMatch,
		Name: "drop_noisy_host",
		Host: "noisy-host",
	}})
	require.NoError(t, err)

	assert.False(t, filter.isAllowedWithHost("system.cpu.user", "dogstatsd", "noisy-host", []string{"env:prod"}))
	assert.True(t, filter.isAllowedWithHost("system.cpu.user", "dogstatsd", "other-host", []string{"env:prod"}))
	assert.True(t, filter.isAllowed("system.cpu.user", "dogstatsd", []string{"host:noisy-host"}))
}

func TestMetricsFilterRulesOrderedEvaluationFirstMatchWins(t *testing.T) {
	filter, err := newMetricsFilterRules([]metricsProcessingRule{
		{
			Type:        excludeAtMatch,
			Name:        "drop_kubernetes",
			NamePattern: "kubernetes.*",
		},
		{
			Type:        includeAtMatch,
			Name:        "keep_prod_kubernetes",
			NamePattern: "kubernetes.*",
			Tags:        []string{"env:prod"},
		},
	})
	require.NoError(t, err)

	assert.False(t, filter.isAllowed("kubernetes.cpu.usage", "check", []string{"env:prod"}))
}

func TestMetricsFilterRulesLogMetricsExtractorBypass(t *testing.T) {
	filter, err := newMetricsFilterRules([]metricsProcessingRule{{
		Type: excludeAtMatch,
		Name: "drop_everything",
	}})
	require.NoError(t, err)

	assert.True(t, filter.isAllowed("log.pattern.error.count", LogMetricsExtractorName, []string{"service:web"}))
	assert.False(t, filter.isAllowed("system.cpu.user", "dogstatsd", nil))
}

func TestImplicitMetricsProcessingRulesExcludeObserverTelemetry(t *testing.T) {
	filter, err := newMetricsFilterRules(implicitMetricsProcessingRules())
	require.NoError(t, err)

	assert.False(t, filter.isAllowed(observerTelemetryMetricPrefix+"metrics.filtered", observerdef.AgentNamespace, nil))
	assert.True(t, filter.isAllowed(observerTelemetryMetricPrefix+"metrics.filtered", "dogstatsd", nil))
	assert.True(t, filter.isAllowed("datadog.agent.running", observerdef.AgentNamespace, nil))
	assert.True(t, filter.isAllowed("system.cpu.user", "dogstatsd", nil))
}

func TestImplicitObserverTelemetryRuleCannotBeOverridden(t *testing.T) {
	cfg := configmock.NewFromYAML(t, `
anomaly_detection:
  metrics:
    processing_rules:
      - type: include_at_match
        name: keep_observer_telemetry
        name_pattern: datadog.agent.observer.*
`)
	filter, err := loadMetricFilter(cfg)
	require.NoError(t, err)

	assert.False(t, filter.isAllowed(observerTelemetryMetricPrefix+"metrics.filtered", observerdef.AgentNamespace, nil))
}

func TestLoadMetricFilterWithoutConfigUsesDefaultRules(t *testing.T) {
	filter, err := loadMetricFilter(nil)
	require.NoError(t, err)
	require.NotNil(t, filter)

	assert.False(t, filter.isAllowed(observerTelemetryMetricPrefix+"metrics.filtered", observerdef.AgentNamespace, nil))
	assert.True(t, filter.isAllowed("datadog.agent.running", observerdef.AgentNamespace, nil))
	assert.True(t, filter.isAllowed("system.cpu.user", "dogstatsd", nil))
}

func TestMetricsFilterRulesValidationErrors(t *testing.T) {
	_, err := newMetricsFilterRules([]metricsProcessingRule{{
		Type: excludeAtMatch,
	}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "name is required")

	_, err = newMetricsFilterRules([]metricsProcessingRule{{
		Type: "drop",
		Name: "bad_type",
	}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unsupported type")
}

func TestMetricsFilterRulesEmptyNamePatternMatchesAllNames(t *testing.T) {
	filter, err := newMetricsFilterRules([]metricsProcessingRule{{
		Type: excludeAtMatch,
		Name: "drop_prod_everywhere",
		Tags: []string{"env:prod"},
	}})
	require.NoError(t, err)

	assert.False(t, filter.isAllowed("system.cpu.user", "dogstatsd", []string{"env:prod"}))
	assert.False(t, filter.isAllowed("kubernetes.cpu.usage", "check", []string{"env:prod"}))
}

func TestMetricsFilterRulesExactPrefixNamePatternWithoutWildcard(t *testing.T) {
	filter, err := newMetricsFilterRules([]metricsProcessingRule{{
		Type:        excludeAtMatch,
		Name:        "drop_flaky_counter",
		NamePattern: "flaky.counter",
	}})
	require.NoError(t, err)

	assert.False(t, filter.isAllowed("flaky.counter", "dogstatsd", nil))
	assert.False(t, filter.isAllowed("flaky.counter.rate", "dogstatsd", nil))
	assert.True(t, filter.isAllowed("flaky.count", "dogstatsd", nil))
}

func TestPrepareMetricIngestDropsMatchingMetrics(t *testing.T) {
	filter, err := newMetricsFilterRules([]metricsProcessingRule{{
		Type:   excludeAtMatch,
		Name:   "drop_dev_dogstatsd",
		Source: "dogstatsd",
		Tags:   []string{"env:dev"},
	}})
	require.NoError(t, err)

	dropped := prepareTestMetricIngest("dogstatsd", &metricObs{name: "system.cpu.user", tags: testCompositeTags([]string{"env:dev"})}, filter)
	assert.Nil(t, dropped.metric)

	kept := prepareTestMetricIngest("dogstatsd", &metricObs{name: "system.cpu.user", value: 1, tags: testCompositeTags([]string{"env:prod"})}, filter)
	require.NotNil(t, kept.metric)
	assert.Equal(t, "dogstatsd", kept.source)
	assert.Equal(t, "system.cpu.user", kept.metric.name)
}

func TestPrepareMetricIngestRejectsNameAndSourceMatchWithoutReadingTags(t *testing.T) {
	filter, err := newMetricsFilterRules([]metricsProcessingRule{
		{
			Type:   excludeAtMatch,
			Name:   "drop_dogstatsd",
			Source: "dogstatsd",
		},
	})
	require.NoError(t, err)

	sample := &tagsTrackingMetric{
		name: "system.cpu.user",
		tags: []string{"service:web", "env:prod"},
	}

	decision := prepareTestMetricIngest("dogstatsd", sample, filter)
	assert.Nil(t, decision.metric)
	assert.Equal(t, "dogstatsd", decision.source)
	assert.Zero(t, sample.tagsRead)
}

func TestPrepareMetricIngestReadsTagsWhenEarlierRuleNeedsThem(t *testing.T) {
	filter, err := newMetricsFilterRules([]metricsProcessingRule{
		{
			Type:        includeAtMatch,
			Name:        "keep_prod_system_cpu",
			NamePattern: "system.cpu.",
			Source:      "dogstatsd",
			Tags:        []string{"env:prod"},
		},
		{
			Type:        excludeAtMatch,
			Name:        "drop_other_system_cpu",
			NamePattern: "system.cpu.",
			Source:      "dogstatsd",
		},
	})
	require.NoError(t, err)

	sample := &tagsTrackingMetric{
		name:      "system.cpu.user",
		value:     1,
		tags:      []string{"service:web", "env:prod"},
		timestamp: 1000,
	}

	decision := prepareTestMetricIngest("dogstatsd", sample, filter)
	require.NotNil(t, decision.metric)
	assert.Equal(t, []string{"service:web", "env:prod"}, decision.metric.tags.UnsafeToReadOnlySliceString())
	assert.Equal(t, 1, sample.tagsRead)

	rejectedSample := &tagsTrackingMetric{
		name: "system.cpu.user",
		tags: []string{"service:web", "env:dev"},
	}
	decision = prepareTestMetricIngest("dogstatsd", rejectedSample, filter)
	assert.Nil(t, decision.metric)
	assert.Equal(t, 1, rejectedSample.tagsRead)
}

func TestPrepareMetricIngestTaglessIncludeHonorsMuteSetWithoutReadingTags(t *testing.T) {
	filter, err := newMetricsFilterRules([]metricsProcessingRule{{
		Type:        includeAtMatch,
		Name:        "keep_system_cpu",
		NamePattern: "system.cpu.",
	}})
	require.NoError(t, err)

	tags := []string{"env:prod", "service:web"}
	filter.publishMutedSnapshot(map[uint64]struct{}{
		testStorageKeyForIdentity("dogstatsd", "system.cpu.user", "", tags): {},
	})
	sample := &tagsTrackingMetric{
		name: "system.cpu.user",
		tags: []string{"service:web", "env:prod"},
	}

	decision := prepareTestMetricIngest("dogstatsd", sample, filter)
	assert.Nil(t, decision.metric)
	assert.Equal(t, 0, sample.tagsRead)
}

func TestPrepareMetricIngestAllowsInternalAgentMetricsAndDropsObserverTelemetry(t *testing.T) {
	filter, err := newDefaultMetricsFilterRules()
	require.NoError(t, err)
	allowed := prepareTestMetricIngest("dogstatsd", &metricObs{
		name:  "datadog.agent.running",
		value: 1,
	}, filter)
	require.NotNil(t, allowed.metric)
	assert.Equal(t, observerdef.AgentNamespace, allowed.source)

	dropped := prepareTestMetricIngest("dogstatsd", &metricObs{
		name:  observerTelemetryMetricPrefix + "metrics.filtered",
		value: 1,
	}, filter)
	assert.Nil(t, dropped.metric)
}

func TestPrepareMetricIngestAllowsNormalizedAgentMetricsWhenIncludedEarlier(t *testing.T) {
	filter, err := newMetricsFilterRules(append([]metricsProcessingRule{
		{
			Type:   includeAtMatch,
			Name:   "keep_agent_metrics",
			Source: observerdef.AgentNamespace,
		},
	}, implicitMetricsProcessingRules()...))
	require.NoError(t, err)

	decision := prepareTestMetricIngest("dogstatsd", &metricObs{
		name:      "datadog.agent.running",
		value:     1,
		timestamp: 1000,
	}, filter)
	require.NotNil(t, decision.metric)
	assert.Equal(t, observerdef.AgentNamespace, decision.source)
}

func TestPrepareMetricIngestMixedAgentRulesKeepIncludedMetricAndDropOthers(t *testing.T) {
	filter, err := newMetricsFilterRules(append([]metricsProcessingRule{
		{
			Type:        includeAtMatch,
			Name:        "keep_agent_running",
			NamePattern: "datadog.agent.running",
			Source:      observerdef.AgentNamespace,
		},
		{
			Type:   excludeAtMatch,
			Name:   "drop_other_agent_metrics",
			Source: observerdef.AgentNamespace,
		},
	}, implicitMetricsProcessingRules()...))
	require.NoError(t, err)

	kept := prepareTestMetricIngest("dogstatsd", &metricObs{
		name:      "datadog.agent.running",
		value:     1,
		timestamp: 1000,
	}, filter)
	require.NotNil(t, kept.metric)
	assert.Equal(t, observerdef.AgentNamespace, kept.source)

	dropped := prepareTestMetricIngest("dogstatsd", &metricObs{
		name:      "datadog.agent.uptime",
		value:     1,
		timestamp: 1000,
	}, filter)
	assert.Nil(t, dropped.metric)
	assert.Equal(t, observerdef.AgentNamespace, dropped.source)
}

func TestObserverAppliesMetricFilterBySource(t *testing.T) {
	filter, err := newMetricsFilterRules([]metricsProcessingRule{{
		Type:   excludeAtMatch,
		Name:   "drop_dogstatsd",
		Source: "dogstatsd",
	}})
	require.NoError(t, err)

	storage := newTimeSeriesStorage()
	eng := mustNewEngine(engineConfig{storage: storage})
	obs := &observerImpl{
		engine:               eng,
		metricsCh:            make(chan observation, 16),
		logsCh:               make(chan observation, 16),
		ingestMetricsEnabled: true,
		metricFilter:         filter,
	}
	obs.handleFunc = obs.innerHandle

	var (
		wg        sync.WaitGroup
		closeOnce sync.Once
	)
	stopFn := func() {
		closeOnce.Do(func() { close(obs.metricsCh); close(obs.logsCh) })
		wg.Wait()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		obs.run()
	}()
	t.Cleanup(stopFn)

	testObserveMetric(obs.GetHandle("dogstatsd"), &metricObs{
		name:      "system.cpu.user",
		value:     50,
		tags:      testCompositeTags([]string{"env:prod"}),
		timestamp: 1000,
	})
	testObserveMetric(obs.GetHandle("check"), &metricObs{
		name:      "system.cpu.user",
		value:     75,
		timestamp: 1000,
	})

	stopFn()

	assert.Empty(t, storage.ListSeries(observerdef.SeriesFilter{Namespace: "dogstatsd"}))

	checkSeries := storage.ListSeries(observerdef.SeriesFilter{Namespace: "check"})
	require.Len(t, checkSeries, 1)
	assert.Equal(t, "system.cpu.user", checkSeries[0].Name)
}

func TestIngestMetricSyncAppliesMetricFilterBySource(t *testing.T) {
	filter, err := newMetricsFilterRules([]metricsProcessingRule{{
		Type:   excludeAtMatch,
		Name:   "drop_dogstatsd",
		Source: "dogstatsd",
	}})
	require.NoError(t, err)

	storage := newTimeSeriesStorage()
	obs := &observerImpl{
		engine:       mustNewEngine(engineConfig{storage: storage}),
		metricFilter: filter,
	}

	obs.ingestTestMetricSync("dogstatsd", &metricObs{
		name:      "system.cpu.user",
		value:     50,
		timestamp: 1000,
	})
	obs.ingestTestMetricSync("check", &metricObs{
		name:      "system.cpu.user",
		value:     75,
		timestamp: 1000,
	})

	assert.Empty(t, storage.ListSeries(observerdef.SeriesFilter{Namespace: "dogstatsd"}))

	checkSeries := storage.ListSeries(observerdef.SeriesFilter{Namespace: "check"})
	require.Len(t, checkSeries, 1)
	assert.Equal(t, "system.cpu.user", checkSeries[0].Name)
}

func TestFilteredMetricTelemetryAsyncPath(t *testing.T) {
	filter, err := newMetricsFilterRules([]metricsProcessingRule{{
		Type:   excludeAtMatch,
		Name:   "drop_dogstatsd",
		Source: "dogstatsd",
	}})
	require.NoError(t, err)

	telComp := telemetryimpl.NewMock(t)

	obs := &observerImpl{
		engine:               mustNewEngine(engineConfig{storage: newTimeSeriesStorage()}),
		metricsCh:            make(chan observation, 1),
		logsCh:               make(chan observation, 1),
		telemetry:            newObserverTelemetry(telComp),
		ingestMetricsEnabled: true,
		metricFilter:         filter,
	}
	obs.handleFunc = obs.innerHandle
	done := make(chan struct{})
	go func() {
		obs.run()
		close(done)
	}()
	t.Cleanup(func() {
		close(obs.metricsCh)
		close(obs.logsCh)
		<-done
	})

	testObserveMetric(obs.GetHandle("dogstatsd"), &metricObs{
		name:      "system.cpu.user",
		value:     50,
		timestamp: 1000,
	})
	obs.Flush()

	requireCounterMetricValueBySource(t, "dogstatsd", 1.0, telComp)
}

func TestAsyncFilteredMetricTelemetryPreservesNormalizedSourceLabels(t *testing.T) {
	filter, err := newMetricsFilterRules([]metricsProcessingRule{{
		Type:        excludeAtMatch,
		Name:        "drop_everything",
		NamePattern: "*",
	}})
	require.NoError(t, err)

	for _, tc := range []struct {
		name        string
		metricNames []string
	}{
		{
			name:        "handle_source_cached_first",
			metricNames: []string{"system.cpu.user", "datadog.agent.running"},
		},
		{
			name:        "normalized_agent_source_cached_first",
			metricNames: []string{"datadog.agent.running", "system.cpu.user"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			telComp := telemetryimpl.NewMock(t)

			obs := &observerImpl{
				engine:               mustNewEngine(engineConfig{storage: newTimeSeriesStorage()}),
				metricsCh:            make(chan observation, len(tc.metricNames)),
				logsCh:               make(chan observation, len(tc.metricNames)),
				telemetry:            newObserverTelemetry(telComp),
				ingestMetricsEnabled: true,
				metricFilter:         filter,
			}
			obs.handleFunc = obs.innerHandle
			done := make(chan struct{})
			go func() {
				obs.run()
				close(done)
			}()
			t.Cleanup(func() {
				close(obs.metricsCh)
				close(obs.logsCh)
				<-done
			})

			h := obs.GetHandle("check")
			for _, metricName := range tc.metricNames {
				testObserveMetric(h, &metricObs{name: metricName})
			}
			obs.Flush()
			publishFilteredMetricsForTest(h)

			requireCounterMetricValueBySource(t, "check", 1.0, telComp)
			requireCounterMetricValueBySource(t, observerdef.AgentNamespace, 1.0, telComp)
		})
	}
}

func TestFilteredMetricTelemetrySyncPath(t *testing.T) {
	filter, err := newMetricsFilterRules([]metricsProcessingRule{{
		Type:   excludeAtMatch,
		Name:   "drop_check",
		Source: "check",
	}})
	require.NoError(t, err)

	telComp := telemetryimpl.NewMock(t)

	obs := &observerImpl{
		engine:       mustNewEngine(engineConfig{storage: newTimeSeriesStorage()}),
		telemetry:    newObserverTelemetry(telComp),
		metricFilter: filter,
	}

	obs.ingestTestMetricSync("check", &metricObs{
		name:      "system.cpu.user",
		value:     75,
		timestamp: 1000,
	})

	requireCounterMetricValueBySource(t, "check", 1.0, telComp)
}

func TestDefaultFilterAsyncPathIngestsAgentMetricsAndFiltersObserverTelemetry(t *testing.T) {
	telComp := telemetryimpl.NewMock(t)

	defaultFilter, err := newDefaultMetricsFilterRules()
	require.NoError(t, err)

	storage := newTimeSeriesStorage()
	obs := &observerImpl{
		engine:               mustNewEngine(engineConfig{storage: storage}),
		metricsCh:            make(chan observation, 16),
		logsCh:               make(chan observation, 16),
		telemetry:            newObserverTelemetry(telComp),
		ingestMetricsEnabled: true,
		metricFilter:         defaultFilter,
	}
	obs.handleFunc = obs.innerHandle

	var (
		wg        sync.WaitGroup
		closeOnce sync.Once
	)
	stopFn := func() {
		closeOnce.Do(func() { close(obs.metricsCh); close(obs.logsCh) })
		wg.Wait()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		obs.run()
	}()
	t.Cleanup(stopFn)

	testObserveMetric(obs.GetHandle("dogstatsd"), &metricObs{
		name:      "system.cpu.user",
		value:     50,
		timestamp: 1000,
	})
	testObserveMetric(obs.GetHandle("check"), &metricObs{
		name:      "system.mem.used",
		value:     1024,
		timestamp: 1000,
	})
	testObserveMetric(obs.GetHandle("check"), &metricObs{
		name:      "datadog.agent.running",
		value:     1,
		timestamp: 1000,
	})
	testObserveMetric(obs.GetHandle("check"), &metricObs{
		name:      observerTelemetryMetricPrefix + "metrics.filtered",
		value:     1,
		timestamp: 1000,
	})

	stopFn()

	dogstatsdSeries := storage.ListSeries(observerdef.SeriesFilter{Namespace: "dogstatsd"})
	require.Len(t, dogstatsdSeries, 1)
	assert.Equal(t, "system.cpu.user", dogstatsdSeries[0].Name)

	checkSeries := storage.ListSeries(observerdef.SeriesFilter{Namespace: "check"})
	require.Len(t, checkSeries, 1)
	assert.Equal(t, "system.mem.used", checkSeries[0].Name)

	agentSeries := storage.ListSeries(observerdef.SeriesFilter{Namespace: observerdef.AgentNamespace})
	require.Len(t, agentSeries, 1)
	assert.Equal(t, "datadog.agent.running", agentSeries[0].Name)

	requireCounterMetricValueBySource(t, observerdef.AgentNamespace, 1.0, telComp)
	requireNoCounterMetricForNameBySource(t, telemetryObservationsDropped, "check", telComp)
}

func TestTagBasedFilterCountsOnlyFullyMatchingSamples(t *testing.T) {
	filter, err := newMetricsFilterRules([]metricsProcessingRule{{
		Type: excludeAtMatch,
		Name: "drop_dev_web",
		Tags: []string{"env:dev", "service:web"},
	}})
	require.NoError(t, err)

	telComp := telemetryimpl.NewMock(t)

	storage := newTimeSeriesStorage()
	obs := &observerImpl{
		engine:       mustNewEngine(engineConfig{storage: storage}),
		telemetry:    newObserverTelemetry(telComp),
		metricFilter: filter,
	}

	obs.ingestTestMetricSync("dogstatsd", &metricObs{
		name:      "system.cpu.user",
		value:     1,
		tags:      testCompositeTags([]string{"env:dev", "service:web"}),
		timestamp: 1000,
	})
	obs.ingestTestMetricSync("dogstatsd", &metricObs{
		name:      "system.cpu.user",
		value:     2,
		tags:      testCompositeTags([]string{"env:dev"}),
		timestamp: 1000,
	})
	obs.ingestTestMetricSync("dogstatsd", &metricObs{
		name:      "system.cpu.user",
		value:     3,
		tags:      testCompositeTags([]string{"service:web"}),
		timestamp: 1000,
	})

	dogstatsdSeries := storage.ListSeries(observerdef.SeriesFilter{Namespace: "dogstatsd"})
	require.Len(t, dogstatsdSeries, 2)

	requireCounterMetricValueBySource(t, "dogstatsd", 1.0, telComp)
}

func TestNamePrefixFilterCountsFilteredMetrics(t *testing.T) {
	filter, err := newMetricsFilterRules([]metricsProcessingRule{{
		Type:        excludeAtMatch,
		Name:        "drop_kubernetes",
		NamePattern: "kubernetes.*",
	}})
	require.NoError(t, err)

	telComp := telemetryimpl.NewMock(t)

	storage := newTimeSeriesStorage()
	obs := &observerImpl{
		engine:       mustNewEngine(engineConfig{storage: storage}),
		telemetry:    newObserverTelemetry(telComp),
		metricFilter: filter,
	}

	obs.ingestTestMetricSync("check", &metricObs{
		name:      "kubernetes.cpu.usage",
		value:     1,
		timestamp: 1000,
	})
	obs.ingestTestMetricSync("check", &metricObs{
		name:      "system.cpu.user",
		value:     2,
		timestamp: 1000,
	})

	checkSeries := storage.ListSeries(observerdef.SeriesFilter{Namespace: "check"})
	require.Len(t, checkSeries, 1)
	assert.Equal(t, "system.cpu.user", checkSeries[0].Name)

	requireCounterMetricValueBySource(t, "check", 1.0, telComp)
}

func TestMixedAgentRulesAsyncPathKeepsIncludedMetricAndCountsDroppedMetric(t *testing.T) {
	filter, err := newMetricsFilterRules(append([]metricsProcessingRule{
		{
			Type:        includeAtMatch,
			Name:        "keep_agent_running",
			NamePattern: "datadog.agent.running",
			Source:      observerdef.AgentNamespace,
		},
		{
			Type:   excludeAtMatch,
			Name:   "drop_other_agent_metrics",
			Source: observerdef.AgentNamespace,
		},
	}, implicitMetricsProcessingRules()...))
	require.NoError(t, err)

	telComp := telemetryimpl.NewMock(t)

	storage := newTimeSeriesStorage()
	obs := &observerImpl{
		engine:               mustNewEngine(engineConfig{storage: storage}),
		metricsCh:            make(chan observation, 16),
		logsCh:               make(chan observation, 16),
		telemetry:            newObserverTelemetry(telComp),
		ingestMetricsEnabled: true,
		metricFilter:         filter,
	}
	obs.handleFunc = obs.innerHandle

	var (
		wg        sync.WaitGroup
		closeOnce sync.Once
	)
	stopFn := func() {
		closeOnce.Do(func() { close(obs.metricsCh); close(obs.logsCh) })
		wg.Wait()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		obs.run()
	}()
	t.Cleanup(stopFn)

	h := obs.GetHandle("dogstatsd")
	testObserveMetric(h, &metricObs{
		name:      "datadog.agent.running",
		value:     1,
		timestamp: 1000,
	})
	testObserveMetric(h, &metricObs{
		name:      "datadog.agent.uptime",
		value:     1,
		timestamp: 1000,
	})

	stopFn()

	agentSeries := storage.ListSeries(observerdef.SeriesFilter{Namespace: observerdef.AgentNamespace})
	require.Len(t, agentSeries, 1)
	assert.Equal(t, "datadog.agent.running", agentSeries[0].Name)

	requireCounterMetricValueBySource(t, observerdef.AgentNamespace, 1.0, telComp)
}

func TestAsyncAndSyncFilteringForCheckSourceRemainConsistent(t *testing.T) {
	filter, err := newMetricsFilterRules([]metricsProcessingRule{{
		Type:   excludeAtMatch,
		Name:   "drop_check",
		Source: "check",
	}})
	require.NoError(t, err)

	telComp := telemetryimpl.NewMock(t)

	storage := newTimeSeriesStorage()
	obs := &observerImpl{
		engine:               mustNewEngine(engineConfig{storage: storage}),
		metricsCh:            make(chan observation, 16),
		logsCh:               make(chan observation, 16),
		telemetry:            newObserverTelemetry(telComp),
		ingestMetricsEnabled: true,
		metricFilter:         filter,
	}
	obs.handleFunc = obs.innerHandle

	var (
		wg        sync.WaitGroup
		closeOnce sync.Once
	)
	stopFn := func() {
		closeOnce.Do(func() { close(obs.metricsCh); close(obs.logsCh) })
		wg.Wait()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		obs.run()
	}()
	t.Cleanup(stopFn)

	testObserveMetric(obs.GetHandle("check"), &metricObs{
		name:      "system.cpu.user",
		value:     1,
		timestamp: 1000,
	})
	obs.ingestTestMetricSync("check", &metricObs{
		name:      "system.mem.used",
		value:     2,
		timestamp: 1000,
	})

	stopFn()

	assert.Empty(t, storage.ListSeries(observerdef.SeriesFilter{Namespace: "check"}))
	requireCounterMetricValueBySource(t, "check", 2.0, telComp)
}

// --- containsAllTagsSorted ---

func TestContainsAllTagsSorted_EmptyRuleTags(t *testing.T) {
	assert.True(t, containsAllTagsSorted(nil, nil))
	assert.True(t, containsAllTagsSorted([]string{"env:prod"}, nil))
}

func TestContainsAllTagsSorted_EmptySampleTags(t *testing.T) {
	assert.False(t, containsAllTagsSorted(nil, []string{"env:prod"}))
}

func TestContainsAllTagsSorted_AllMatch(t *testing.T) {
	sample := []string{"env:prod", "service:web", "team:foo"}
	rule := []string{"env:prod", "service:web"}
	assert.True(t, containsAllTagsSorted(sample, rule))
}

func TestContainsAllTagsSorted_PartialMatch(t *testing.T) {
	sample := []string{"env:prod", "service:web"}
	rule := []string{"env:prod", "team:foo"}
	assert.False(t, containsAllTagsSorted(sample, rule))
}

func TestContainsAllTagsSorted_SampleExhaustedBeforeAllRuleTags(t *testing.T) {
	sample := []string{"a:1"}
	rule := []string{"a:1", "z:9"}
	assert.False(t, containsAllTagsSorted(sample, rule))
}

func TestContainsAllTagsSorted_ExactMatch(t *testing.T) {
	tags := []string{"env:dev", "service:api"}
	assert.True(t, containsAllTagsSorted(tags, tags))
}

// --- compileRuleTags deduplication ---

func TestCompileRuleTagsDeduplicate(t *testing.T) {
	compiled, err := compileRuleTags([]string{"env:prod", "env:prod", "service:web"})
	require.NoError(t, err)
	assert.Equal(t, []string{"env:prod", "service:web"}, compiled)
}

func TestMetricsFilterRulesDuplicateRuleTagsBehaveAsIfUnique(t *testing.T) {
	filter, err := newMetricsFilterRules([]metricsProcessingRule{{
		Type: excludeAtMatch,
		Name: "drop_prod",
		Tags: []string{"env:prod", "env:prod"},
	}})
	require.NoError(t, err)

	// Should match the same as a rule with a single "env:prod".
	assert.False(t, filter.isAllowed("system.cpu.user", "dogstatsd", []string{"env:prod"}))
	assert.True(t, filter.isAllowed("system.cpu.user", "dogstatsd", []string{"env:dev"}))
}

func TestNameOnlyFilteredMetricDoesNotConsumeFullChannel(t *testing.T) {
	filter, err := newMetricsFilterRules([]metricsProcessingRule{{
		Type:        excludeAtMatch,
		Name:        "drop_system_cpu",
		NamePattern: "system.cpu.",
	}})
	require.NoError(t, err)

	telComp := telemetryimpl.GetCompatComponent()
	telComp.Reset()
	t.Cleanup(telComp.Reset)

	obs := &observerImpl{
		engine:               mustNewEngine(engineConfig{storage: newTimeSeriesStorage()}),
		metricsCh:            make(chan observation, 1),
		logsCh:               make(chan observation, 1),
		telemetry:            newObserverTelemetry(telComp),
		ingestMetricsEnabled: true,
		metricFilter:         filter,
	}
	obs.handleFunc = obs.innerHandle

	h, ok := obs.GetHandle("dogstatsd").(*handle)
	require.True(t, ok)
	require.False(t, testObserveMetricAndReportDrop(h, &metricObs{
		name:      "system.mem.used",
		value:     1,
		timestamp: 1000,
	}))
	require.False(t, testObserveMetricAndReportDrop(h, &metricObs{
		name:      "system.cpu.user",
		value:     2,
		timestamp: 1000,
	}))

	requireNoCounterMetricForNameBySource(t, telemetryObservationsDropped, "dogstatsd", telComp)
	requireCounterMetricValueBySource(t, "dogstatsd", 1.0, telComp)
}

func TestFilteredMetricsAndChannelDropsIncrementSeparateCounters(t *testing.T) {
	filter, err := newMetricsFilterRules([]metricsProcessingRule{{
		Type:        excludeAtMatch,
		Name:        "drop_system_cpu",
		NamePattern: "system.cpu.",
	}})
	require.NoError(t, err)

	telComp := telemetryimpl.NewMock(t)

	obs := &observerImpl{
		engine:               mustNewEngine(engineConfig{storage: newTimeSeriesStorage()}),
		metricsCh:            make(chan observation, 1),
		logsCh:               make(chan observation, 1),
		telemetry:            newObserverTelemetry(telComp),
		ingestMetricsEnabled: true,
		metricFilter:         filter,
	}
	obs.handleFunc = obs.innerHandle

	h, ok := obs.GetHandle("dogstatsd").(*handle)
	require.True(t, ok)
	assert.False(t, testObserveMetricAndReportDrop(h, &metricObs{
		name:      "system.mem.used",
		value:     1,
		timestamp: 1000,
	}))
	assert.True(t, testObserveMetricAndReportDrop(h, &metricObs{
		name:      "kubernetes.cpu.usage",
		value:     2,
		timestamp: 1000,
	}))

	done := make(chan struct{})
	go func() {
		obs.run()
		close(done)
	}()
	t.Cleanup(func() {
		close(obs.metricsCh)
		close(obs.logsCh)
		<-done
	})
	obs.Flush()

	assert.False(t, testObserveMetricAndReportDrop(h, &metricObs{
		name:      "system.cpu.user",
		value:     3,
		timestamp: 1000,
	}))
	obs.Flush()

	assert.Equal(t, 1.0, observerMetric(t, telComp, telemetryObservationsAccepted, map[string]string{"kind": "metrics", "source": "dogstatsd"}).GetCounter().GetValue())
	assert.Equal(t, 1.0, observerMetric(t, telComp, telemetryObservationsDropped, map[string]string{"kind": "metrics", "source": "dogstatsd"}).GetCounter().GetValue())
	requireCounterMetricValueBySource(t, "dogstatsd", 1.0, telComp)
}

func TestFilteredMetricTelemetryFlushDrainsIdleTail(t *testing.T) {
	telComp := telemetryimpl.NewMock(t)
	obs := &observerImpl{
		engine:               mustNewEngine(engineConfig{storage: newTimeSeriesStorage()}),
		metricsCh:            make(chan observation, 1),
		logsCh:               make(chan observation, 1),
		telemetry:            newObserverTelemetry(telComp),
		ingestMetricsEnabled: true,
		metricFilter:         &metricsFilterRules{},
	}
	obs.handleFunc = obs.innerHandle

	done := make(chan struct{})
	go func() {
		obs.run()
		close(done)
	}()
	t.Cleanup(func() {
		close(obs.metricsCh)
		close(obs.logsCh)
		<-done
	})

	h, ok := obs.GetHandle("dogstatsd").(*handle)
	require.True(t, ok)
	h.recordFilteredMetric("dogstatsd", 0)
	requireCounterMetricValueBySource(t, "dogstatsd", 1.0, telComp)

	// A second rejection inside the interval stays pending until flush.
	h.recordFilteredMetric("dogstatsd", 0)
	requireCounterMetricValueBySource(t, "dogstatsd", 1.0, telComp)

	obs.Flush()
	requireCounterMetricValueBySource(t, "dogstatsd", 2.0, telComp)
}

func TestParseAllowedMetricTypes(t *testing.T) {
	t.Run("empty list allows all types including unknown", func(t *testing.T) {
		filter, err := parseAllowedMetricTypes(nil)
		require.NoError(t, err)
		require.NoError(t, ValidateAllowedMetricTypes(nil))
		assert.True(t, filter.isTypeAllowed(observerdef.UnknownType))
		for mt := metrics.MetricType(0); mt < metrics.NumMetricTypes; mt++ {
			assert.True(t, filter.isTypeAllowed(mt), "expected %s to be allowed", mt)
		}
	})

	t.Run("configured list allows only specified types and rejects unknown when omitted", func(t *testing.T) {
		filter, err := parseAllowedMetricTypes([]string{"gauge", "Count", "monotonic_count", "GaugeWithTimestamp"})
		require.NoError(t, err)
		require.NoError(t, ValidateAllowedMetricTypes([]string{"gauge", "Count", "monotonic_count", "GaugeWithTimestamp"}))

		assert.True(t, filter.isTypeAllowed(metrics.GaugeType))
		assert.True(t, filter.isTypeAllowed(metrics.CountType))
		assert.True(t, filter.isTypeAllowed(metrics.MonotonicCountType))
		assert.True(t, filter.isTypeAllowed(metrics.GaugeWithTimestampType))

		assert.False(t, filter.isTypeAllowed(observerdef.UnknownType))
		assert.False(t, filter.isTypeAllowed(metrics.RateType))
		assert.False(t, filter.isTypeAllowed(metrics.CounterType))
		assert.False(t, filter.isTypeAllowed(metrics.HistogramType))
		assert.False(t, filter.isTypeAllowed(metrics.DistributionType))
		assert.False(t, filter.isTypeAllowed(metrics.MetricType(-2)))
		assert.False(t, filter.isTypeAllowed(metrics.NumMetricTypes))
	})

	t.Run("unknown can be explicitly allowed", func(t *testing.T) {
		filter, err := parseAllowedMetricTypes([]string{"unknown", "Count"})
		require.NoError(t, err)

		assert.True(t, filter.isTypeAllowed(observerdef.UnknownType))
		assert.True(t, filter.isTypeAllowed(metrics.CountType))
		assert.False(t, filter.isTypeAllowed(metrics.GaugeType))
	})

	t.Run("invalid type returns error with all valid types", func(t *testing.T) {
		err := ValidateAllowedMetricTypes([]string{"Gauge", "not_a_type"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), `invalid metric type "not_a_type"`)
		assert.Contains(t, err.Error(), "valid types: Unknown, Gauge, Rate, Count, MonotonicCount, Counter, Histogram, Historate, Set, Distribution, GaugeWithTimestamp, CountWithTimestamp")
	})

	t.Run("empty string entry returns error with all valid types", func(t *testing.T) {
		err := ValidateAllowedMetricTypes([]string{"  "})
		require.Error(t, err)
		assert.Contains(t, err.Error(), `invalid metric type ""`)
		for _, name := range ValidMetricTypeNames() {
			assert.Contains(t, err.Error(), name)
		}
	})
}

func TestAllowedMetricTypesFiltersLiveReplayAndLogDerivedMetrics(t *testing.T) {
	cfg := configmock.NewFromYAML(t, `
anomaly_detection:
  metrics:
    allowed_types:
      - Gauge
      - Unknown
    processing_rules:
      - type: include_at_match
        name: allow_all_names
`)
	filter, err := loadMetricFilter(cfg)
	require.NoError(t, err)

	telComp := telemetryimpl.NewMock(t)
	storage := newTimeSeriesStorage()
	connErrExtractor := &ConnectionErrorExtractor{}
	lmeCfg := DefaultLogMetricsExtractorConfig()
	lmeCfg.MinClusterSizeBeforeEmit = 1
	eng := mustNewEngine(engineConfig{
		storage:      storage,
		metricFilter: filter,
		extractors: []observerdef.LogMetricsExtractor{
			NewLogMetricsExtractor(lmeCfg),
			NewLogPatternExtractor(DefaultLogPatternExtractorConfig()),
			connErrExtractor,
		},
	})

	obs := &observerImpl{
		engine:               eng,
		metricsCh:            make(chan observation, 32),
		logsCh:               make(chan observation, 32),
		telemetry:            newObserverTelemetry(telComp),
		ingestMetricsEnabled: true,
		metricFilter:         filter,
	}
	obs.handleFunc = obs.innerHandle

	done := make(chan struct{})
	go func() {
		obs.run()
		close(done)
	}()
	t.Cleanup(func() {
		close(obs.metricsCh)
		close(obs.logsCh)
		<-done
	})

	h := obs.GetHandle("dogstatsd")
	// Disallowed Count metric must be rejected before rule evaluation or tag access.
	h.ObserveMetric(&precheckOnlyMetricView{
		name:       "requests.count",
		host:       "host-a",
		metricType: metrics.CountType,
	}, 0)

	// Allowed Gauge and Unknown metrics should be ingested.
	testObserveMetric(h, &metricObs{
		name:       "cpu.gauge",
		value:      42,
		metricType: metrics.GaugeType,
		host:       "host-a",
		timestamp:  1000,
	})
	testObserveMetric(h, &metricObs{
		name:       "legacy.unknown",
		value:      7,
		metricType: observerdef.UnknownType,
		host:       "host-a",
		timestamp:  1000,
	})
	obs.Flush()

	// Replay path: Count is rejected, Gauge is accepted.
	obs.IngestMetricSync("parquet", &metricObs{
		name:       "replay.count",
		value:      10,
		metricType: metrics.CountType,
		host:       "host-a",
		timestamp:  1000,
	}, 111)
	obs.IngestMetricSync("parquet", &metricObs{
		name:       "replay.gauge",
		value:      20,
		metricType: metrics.GaugeType,
		host:       "host-a",
		timestamp:  1000,
	}, 222)

	// Log ingestion: JSON numeric field produces GaugeType (allowed), while
	// pattern and connection error extractors produce CountType (filtered out).
	eng.IngestLog("logs", &logObs{
		content:     `{"latency_ms": 12.5, "msg": "connection refused"}`,
		status:      "error",
		hostname:    "host-a",
		timestampMs: 1_000_000,
	})

	dogstatsdSeries := storage.ListSeriesMetadata("dogstatsd")
	require.Len(t, dogstatsdSeries, 2)

	parquetSeries := storage.ListSeriesMetadata("parquet")
	require.Len(t, parquetSeries, 1)
	assert.Equal(t, "replay.gauge", parquetSeries[0].Name)

	// Gauge metric from JSON log field is stored, while Count metrics from log pattern
	// and connection error extractors are filtered out.
	assert.NotEmpty(t, storage.ListSeriesMetadata(LogMetricsExtractorName))
	assert.Empty(t, storage.ListSeriesMetadata(LogPatternExtractorName))
	assert.Empty(t, storage.ListSeriesMetadata(connErrExtractor.Name()))

	requireCounterMetricValueBySource(t, "dogstatsd", 1.0, telComp)
}

func newFilteredMetricHandle(t *testing.T, source string, telemetryComp telemetry.Component) *handle {
	t.Helper()

	return &handle{
		source:    source,
		telemetry: newObserverTelemetry(telemetryComp),
	}
}

func publishFilteredMetricsForTest(h observerdef.Handle) {
	if producer, ok := h.(*handle); ok {
		producer.publishFilteredMetricsIfDue(
			time.Since(filteredMetricEpoch).Nanoseconds() +
				int64(filteredMetricPublishInterval) + 1,
		)
	}
}

func TestHandleFilteredMetricPublishesFirstRejectionImmediately(t *testing.T) {
	telComp := telemetryimpl.NewMock(t)
	h := newFilteredMetricHandle(t, "kubelet", telComp)

	h.recordFilteredMetric("kubelet", 0)

	requireCounterMetricValueBySource(t, "kubelet", 1.0, telComp)
}

func TestHandleFilteredMetricPublicationAtIntervalBoundary(t *testing.T) {
	telComp := telemetryimpl.NewMock(t)
	h := newFilteredMetricHandle(t, "kubelet", telComp)

	h.pendingFilteredShards[0].source.Store(1)
	h.pendingFilteredShards[0].agent.Store(1)
	h.publishFilteredMetricsIfDue(1)
	requireCounterMetricValueBySource(t, "kubelet", 1.0, telComp)
	requireCounterMetricValueBySource(t, observerdef.AgentNamespace, 1.0, telComp)

	// The interval is half-open: one second after the first claim is due.
	h.pendingFilteredShards[0].source.Store(2)
	h.publishFilteredMetricsIfDue(1 + int64(filteredMetricPublishInterval))
	requireCounterMetricValueBySource(t, "kubelet", 3.0, telComp)
	requireCounterMetricValueBySource(t, observerdef.AgentNamespace, 1.0, telComp)
}

func TestHandleFilteredMetricRepeatedPublicationDoesNotDoubleCount(t *testing.T) {
	telComp := telemetryimpl.NewMock(t)
	h := newFilteredMetricHandle(t, "kubelet", telComp)

	h.pendingFilteredShards[0].source.Store(1)
	h.pendingFilteredShards[0].agent.Store(2)
	h.publishFilteredMetricsIfDue(1)
	publishFilteredMetricsForTest(h)

	requireCounterMetricValueBySource(t, "kubelet", 1.0, telComp)
	requireCounterMetricValueBySource(t, observerdef.AgentNamespace, 2.0, telComp)
}

func TestHandleFilteredMetricArbitrarySourceAndAgentSourceRemainSeparate(t *testing.T) {
	telComp := telemetryimpl.NewMock(t)
	h := newFilteredMetricHandle(t, "kubelet", telComp)

	for i := 0; i < 5; i++ {
		h.recordFilteredMetric("kubelet", 0)
	}
	for i := 0; i < 3; i++ {
		h.recordFilteredMetric(observerdef.AgentNamespace, 0)
	}
	publishFilteredMetricsForTest(h)

	requireCounterMetricValueBySource(t, "kubelet", 5.0, telComp)
	requireCounterMetricValueBySource(t, observerdef.AgentNamespace, 3.0, telComp)
}

func TestHandleFilteredMetricIdleTailRemainsPending(t *testing.T) {
	telComp := telemetryimpl.NewMock(t)
	h := newFilteredMetricHandle(t, "check", telComp)

	h.recordFilteredMetric("check", 0)
	requireCounterMetricValueBySource(t, "check", 1.0, telComp)

	// Simulate an idle producer tail that remains pending until the next call.
	h.pendingFilteredShards[0].source.Store(2)
	requireCounterMetricValueBySource(t, "check", 1.0, telComp)
	publishFilteredMetricsForTest(h)
	requireCounterMetricValueBySource(t, "check", 3.0, telComp)
}

func TestHandleFilteredMetricFirstAgentRejectionLeavesSourceAtZero(t *testing.T) {
	telComp := telemetryimpl.NewMock(t)
	h := newFilteredMetricHandle(t, "check", telComp)
	h.recordFilteredMetric(observerdef.AgentNamespace, 0)

	requireCounterMetricValueBySource(t, observerdef.AgentNamespace, 1.0, telComp)
	requireCounterMetricValueBySource(t, "check", 0.0, telComp)
}

func TestHandleFilteredMetricWithoutRejectionCreatesNoCounters(t *testing.T) {
	telComp := telemetryimpl.NewMock(t)
	newFilteredMetricHandle(t, "check", telComp)

	requireNoCounterMetricForNameBySource(t, telemetryFilteredMetrics, "check", telComp)
	requireNoCounterMetricForNameBySource(t, telemetryFilteredMetrics, observerdef.AgentNamespace, telComp)
}

func TestHandleFilteredMetricAgentNamespaceHandleUsesOneSeries(t *testing.T) {
	telComp := telemetryimpl.NewMock(t)
	h := newFilteredMetricHandle(t, observerdef.AgentNamespace, telComp)

	h.recordFilteredMetric(observerdef.AgentNamespace, 0)
	h.recordFilteredMetric(observerdef.AgentNamespace, 0)
	publishFilteredMetricsForTest(h)

	metricFamilies, err := telComp.Gather(telemetry.NoFilter)
	require.NoError(t, err)

	metricName := "observer__" + telemetryFilteredMetrics
	var sources []string
	for _, family := range metricFamilies {
		if family.GetName() != metricName {
			continue
		}
		for _, metric := range family.GetMetric() {
			for _, label := range metric.GetLabel() {
				if label.GetName() == "source" {
					sources = append(sources, label.GetValue())
				}
			}
		}
	}
	require.Equal(t, []string{observerdef.AgentNamespace}, sources)
	requireCounterMetricValueBySource(t, observerdef.AgentNamespace, 2.0, telComp)
}

func TestHandleFilteredMetricConcurrentMixedSourcesLosesNoIncrements(t *testing.T) {
	telComp := telemetryimpl.NewMock(t)
	h := newFilteredMetricHandle(t, "check", telComp)

	const goroutines = 8
	const perGoroutine = 100
	publishAt := time.Since(filteredMetricEpoch).Nanoseconds() + 1
	var wg sync.WaitGroup
	wg.Add(goroutines)
	for i := 0; i < goroutines; i++ {
		go func() {
			defer wg.Done()
			for j := 0; j < perGoroutine; j++ {
				key := uint64(i*perGoroutine + j)
				h.recordFilteredMetric("check", key)
				h.recordFilteredMetric(observerdef.AgentNamespace, key)
				// Concurrent publication may claim counts; forced publication retains the rest.
				h.publishFilteredMetricsIfDue(
					publishAt + int64(i)*int64(filteredMetricPublishInterval),
				)
			}
		}()
	}
	wg.Wait()
	h.lastFilteredPublish.Store(0)
	publishFilteredMetricsForTest(h)

	requireCounterMetricValueBySource(t, "check", goroutines*perGoroutine, telComp)
	requireCounterMetricValueBySource(t, observerdef.AgentNamespace, goroutines*perGoroutine, telComp)
}

func TestServiceFilterRunsBeforeRulesAndChannel(t *testing.T) {
	filter, err := newMetricsFilterRules([]metricsProcessingRule{
		{Type: includeAtMatch, Name: "include_cpu", NamePattern: "system.cpu.*", Tags: []string{"service:other"}},
	})
	require.NoError(t, err)
	filter.setServiceFilter(servicefilter.NewFilter(servicefilter.PolicyBlock, servicefilter.UntaggedInherit, []string{"api"}))

	telComp := telemetryimpl.NewMock(t)
	obsTel := newObserverTelemetry(telComp)
	metricsCh := make(chan observation, 1)
	h := &handle{
		metricsCh: metricsCh,
		source:    "dogstatsd",
		telemetry: obsTel,
		filter:    filter,
	}

	// Non-allowed service is rejected before rules and metricsCh, and is counted in filteredMetrics telemetry.
	for idx := uint64(1); idx <= 10; idx++ {
		dropped := h.ObserveMetricAndReportDrop(&metricObs{
			name:       "system.cpu.user",
			metricType: metrics.GaugeType,
			tags:       tagset.CompositeTagsFromSlice([]string{"service:other"}),
		}, idx)
		assert.False(t, dropped)
	}
	assert.Empty(t, metricsCh)
	h.forcePublishFilteredMetrics()
	assert.Zero(t, h.dropCount.Load())
	requireCounterMetricValueBySource(t, "dogstatsd", 10.0, telComp)

	// Allowed service metric is admitted into metricsCh without backpressure drop.
	dropped := h.ObserveMetricAndReportDrop(&metricObs{
		name:       "system.cpu.user",
		metricType: metrics.GaugeType,
		tags:       tagset.CompositeTagsFromSlice([]string{"service:api"}),
	}, 100)
	assert.False(t, dropped)
	assert.Len(t, metricsCh, 1)

	// Allowed service is still subject to allowed_types filtering.
	filter.typeFilter = metricTypeFilter(1 << uint(metrics.CountType+1))
	h.ObserveMetric(&metricObs{
		name:       "system.cpu.user",
		metricType: metrics.GaugeType,
		tags:       tagset.CompositeTagsFromSlice([]string{"service:api"}),
	}, 101)
	assert.Len(t, metricsCh, 1)
}

func TestServiceFilterBypassForLogMetricsAndSyncReplay(t *testing.T) {
	filter, err := newDefaultMetricsFilterRules()
	require.NoError(t, err)
	filter.setServiceFilter(servicefilter.NewFilter(servicefilter.PolicyBlock, servicefilter.UntaggedInherit, []string{"api"}))

	// Log-derived virtual metrics bypass the service allowlist.
	logMetric := &metricObs{
		name: "log.pattern.count",
		tags: tagset.CompositeTagsFromSlice([]string{"service:other"}),
	}
	decision := prepareMetricIngest(LogMetricsExtractorName, 55, logMetric, filter)
	assert.NotNil(t, decision.metric)

	// External metrics in synchronous replay respect the service allowlist.
	rejected := prepareMetricIngest("check", 56, logMetric, filter)
	assert.Nil(t, rejected.metric)
	assert.Equal(t, "check", rejected.source)

	allowedMetric := &metricObs{
		name: "http.requests",
		tags: tagset.CompositeTagsFromSlice([]string{"service:api"}),
	}
	accepted := prepareMetricIngest("check", 57, allowedMetric, filter)
	assert.NotNil(t, accepted.metric)

	// Live filter swap invalidates cached decisions.
	filter.setServiceFilter(servicefilter.NewFilter(servicefilter.PolicyBlock, servicefilter.UntaggedInherit, []string{"other"}))
	assert.NotNil(t, prepareMetricIngest("check", 56, logMetric, filter).metric)
	assert.Nil(t, prepareMetricIngest("check", 57, allowedMetric, filter).metric)
}

func TestLoadMetricFilterIngestPolicies(t *testing.T) {
	cfg := configmock.NewFromYAML(t, `
anomaly_detection:
  ingest:
    default_service_policy: block
    allowed_services:
      - api
      - web
`)
	filter, err := loadMetricFilter(cfg)
	require.NoError(t, err)

	assert.True(t, filter.isServiceAllowed("dogstatsd", &metricObs{tags: tagset.CompositeTagsFromSlice([]string{"service:api"})}, 1))
	assert.True(t, filter.isServiceAllowed("check", &metricObs{tags: tagset.CompositeTagsFromSlice([]string{"service:web"})}, 2))
	assert.False(t, filter.isServiceAllowed("dogstatsd", &metricObs{tags: tagset.CompositeTagsFromSlice([]string{"service:other"})}, 3))
	assert.False(t, filter.isServiceAllowed("dogstatsd", &metricObs{tags: tagset.CompositeTagsFromSlice([]string{"env:prod"})}, 5))
	assert.True(t, filter.isServiceAllowed(LogMetricsExtractorName, &metricObs{tags: tagset.CompositeTagsFromSlice([]string{"service:other"})}, 4))

	t.Setenv("DD_ANOMALY_DETECTION_INGEST_DEFAULT_SERVICE_POLICY", "block")
	t.Setenv("DD_ANOMALY_DETECTION_INGEST_ALLOWED_SERVICES", `["worker"]`)
	t.Setenv("DD_ANOMALY_DETECTION_INGEST_UNTAGGED_POLICY", "allow")
	envCfg := configmock.NewFromYAML(t, "")
	envFilter, err := loadMetricFilter(envCfg)
	require.NoError(t, err)
	assert.True(t, envFilter.isServiceAllowed("dogstatsd", &metricObs{tags: tagset.CompositeTagsFromSlice([]string{"service:worker"})}, 1))
	assert.True(t, envFilter.isServiceAllowed("dogstatsd", &metricObs{tags: tagset.CompositeTagsFromSlice([]string{"env:prod"})}, 3))
	assert.False(t, envFilter.isServiceAllowed("dogstatsd", &metricObs{tags: tagset.CompositeTagsFromSlice([]string{"service:api"})}, 2))
}

func TestLoadMetricFilterIngestAllowAndBlockAll(t *testing.T) {
	allowCfg := configmock.NewFromYAML(t, `
anomaly_detection:
  ingest:
    default_service_policy: allow
    blocked_services:
      - db
    untagged_policy: block
`)
	allowFilter, err := loadMetricFilter(allowCfg)
	require.NoError(t, err)
	assert.True(t, allowFilter.isServiceAllowed("dogstatsd", &metricObs{tags: tagset.CompositeTagsFromSlice([]string{"service:api"})}, 1))
	assert.False(t, allowFilter.isServiceAllowed("dogstatsd", &metricObs{tags: tagset.CompositeTagsFromSlice([]string{"service:db"})}, 2))
	assert.False(t, allowFilter.isServiceAllowed("dogstatsd", &metricObs{tags: tagset.CompositeTagsFromSlice([]string{"env:prod"})}, 3))

	blockAllCfg := configmock.NewFromYAML(t, `
anomaly_detection:
  ingest:
    default_service_policy: block
`)
	blockAllFilter, err := loadMetricFilter(blockAllCfg)
	require.NoError(t, err)

	telComp := telemetryimpl.NewMock(t)
	obsTel := newObserverTelemetry(telComp)
	metricsCh := make(chan observation, 1)
	h := &handle{metricsCh: metricsCh, source: "dogstatsd", telemetry: obsTel, filter: blockAllFilter}
	h.ObserveMetric(&metricObs{name: "m1", metricType: metrics.GaugeType, tags: tagset.CompositeTagsFromSlice([]string{"service:api"})}, 10)
	h.ObserveMetric(&metricObs{name: "m2", metricType: metrics.GaugeType, tags: tagset.CompositeTagsFromSlice([]string{"env:prod"})}, 11)
	assert.Empty(t, metricsCh)
	h.forcePublishFilteredMetrics()
	requireCounterMetricValueBySource(t, "dogstatsd", 2.0, telComp)

	invalidCfg := configmock.NewFromYAML(t, `
anomaly_detection:
  ingest:
    default_service_policy: invalid
    untagged_policy: bogus
    allowed_services:
      - api
`)
	fallbackFilter, err := loadMetricFilter(invalidCfg)
	require.NoError(t, err)
	assert.True(t, fallbackFilter.isServiceAllowed("dogstatsd", &metricObs{tags: tagset.CompositeTagsFromSlice([]string{"service:other"})}, 1))
	assert.True(t, fallbackFilter.isServiceAllowed("dogstatsd", &metricObs{tags: tagset.CompositeTagsFromSlice([]string{"env:prod"})}, 2))
}

func TestMetricPipelineTypeFilterAndIntersection(t *testing.T) {
	pipeline, err := newDefaultMetricPipeline(nil, nil, true)
	require.NoError(t, err)
	pipelineMask := pipeline.supportedMetricTypes()

	t.Run("default pipeline with empty allowed_types drops unsupported types", func(t *testing.T) {
		filter, err := newDefaultMetricsFilterRules()
		require.NoError(t, err)
		filter.setPipelineTypeFilter(pipelineMask)

		for _, mt := range []metrics.MetricType{
			metrics.GaugeType,
			metrics.CountType,
			metrics.CounterType,
			metrics.MonotonicCountType,
		} {
			assert.True(t, filter.isMetricTypeAllowed(mt), "expected %s to be allowed", mt)
		}
		for _, mt := range []metrics.MetricType{
			observerdef.UnknownType,
			metrics.RateType,
			metrics.HistogramType,
			metrics.HistorateType,
			metrics.SetType,
			metrics.DistributionType,
			metrics.GaugeWithTimestampType,
			metrics.CountWithTimestampType,
			metrics.HistogramBucketType,
		} {
			assert.False(t, filter.isMetricTypeAllowed(mt), "expected %s to be dropped", mt)
		}
	})

	t.Run("intersects explicit allowed_types with pipeline mask", func(t *testing.T) {
		cfg := configmock.NewFromYAML(t, `
anomaly_detection:
  metrics:
    allowed_types:
      - Gauge
      - Histogram
`)
		filter, err := loadMetricFilter(cfg)
		require.NoError(t, err)
		filter.setPipelineTypeFilter(pipelineMask)

		assert.True(t, filter.isMetricTypeAllowed(metrics.GaugeType))
		assert.False(t, filter.isMetricTypeAllowed(metrics.CountType))
		assert.False(t, filter.isMetricTypeAllowed(metrics.HistogramType))
	})

	t.Run("disjoint allowed_types and pipeline mask drops all types", func(t *testing.T) {
		cfg := configmock.NewFromYAML(t, `
anomaly_detection:
  metrics:
    allowed_types:
      - Histogram
`)
		filter, err := loadMetricFilter(cfg)
		require.NoError(t, err)
		filter.setPipelineTypeFilter(pipelineMask)

		assert.False(t, filter.isMetricTypeAllowed(observerdef.UnknownType))
		for mt := metrics.MetricType(0); mt < metrics.NumMetricTypes; mt++ {
			assert.False(t, filter.isMetricTypeAllowed(mt), "expected %s to be dropped", mt)
		}
	})
}

type typedTagsTrackingMetric struct {
	tagsTrackingMetric
	metricType metrics.MetricType
}

func (m *typedTagsTrackingMetric) GetMetricType() metrics.MetricType { return m.metricType }

func TestMetricTypeFilterRunsBeforeServiceFilter(t *testing.T) {
	filter, err := newDefaultMetricsFilterRules()
	require.NoError(t, err)
	filter.setServiceFilter(servicefilter.NewFilter(servicefilter.PolicyBlock, servicefilter.UntaggedInherit, []string{"api"}))
	pipeline, err := newDefaultMetricPipeline(nil, nil, true)
	require.NoError(t, err)
	filter.setPipelineTypeFilter(pipeline.supportedMetricTypes())

	telComp := telemetryimpl.NewMock(t)
	obsTel := newObserverTelemetry(telComp)
	metricsCh := make(chan observation, 2)
	h := &handle{metricsCh: metricsCh, source: "dogstatsd", telemetry: obsTel, filter: filter}

	sample := &typedTagsTrackingMetric{
		tagsTrackingMetric: tagsTrackingMetric{
			name:      "http.request.duration",
			value:     12.5,
			tags:      []string{"service:api"},
			timestamp: 1000,
		},
		metricType: metrics.HistogramType,
	}
	assert.False(t, h.ObserveMetricAndReportDrop(sample, 42))
	assert.Empty(t, metricsCh)
	assert.Zero(t, sample.tagsRead, "rejected metric type must drop before reading tags for service filtering")
	h.forcePublishFilteredMetrics()
	requireCounterMetricValueBySource(t, "dogstatsd", 1.0, telComp)

	decision := prepareMetricIngest("dogstatsd", 42, sample, filter)
	assert.Nil(t, decision.metric)
	assert.Zero(t, sample.tagsRead, "sync ingest must drop rejected metric type before service filtering")
}

func TestMetricPipelineRecorderStillRecordsDroppedTypes(t *testing.T) {
	cfg := configmock.NewFromYAML(t, `
anomaly_detection:
  metric_pipeline:
    enabled: true
  recording:
    enabled: true
    only: false
    output_dir: ""
  reporting:
    events:
      enabled: true
  logs:
    internal:
      enabled: false
`)
	rec := &recordingOnlyTestRecorder{}
	provides, err := NewComponent(Requires{
		Lifecycle: &testLifecycle{},
		Config:    cfg,
		Telemetry: telemetryimpl.NewMock(t),
		Recorder:  option.New[recorderdef.Component](rec),
	})
	require.NoError(t, err)
	obs := provides.Comp.(*observerImpl)
	t.Cleanup(func() { close(obs.metricsCh); close(obs.logsCh) })

	h := obs.GetHandle("dogstatsd")
	h.ObserveMetric(&metricObs{name: "cpu.user", value: 10, metricType: metrics.GaugeType, timestamp: 1000}, 1)
	h.ObserveMetric(&metricObs{name: "req.latency", value: 25, metricType: metrics.HistogramType, timestamp: 1000}, 2)
	obs.Flush()

	assert.Equal(t, 2, rec.metrics, "recorder must receive both supported and dropped metric types")
	series := obs.engine.Storage().ListSeries(observerdef.SeriesFilter{})
	require.Len(t, series, 1)
	assert.Equal(t, "cpu.user", series[0].Name)
}

func TestObserverImplSetServiceFilterLogsAndTap(t *testing.T) {
	tap := installAgentLogTapWithQueueSize(&captureHandle{}, "info", nil, 4)
	defer tap.stop()

	logsCh := make(chan observation, 2)
	obs := &observerImpl{
		metricFilter: &metricsFilterRules{},
		logFilter:    &logAdmissionFilter{containers: newLogSourceRateState("trace", -1, -1, -1)},
		agentLogTap:  tap,
		logsCh:       logsCh,
	}
	obs.setServiceFilter(servicefilter.NewFilter(servicefilter.PolicyBlock, servicefilter.UntaggedInherit, []string{"api"}))
	assert.True(t, tap.suppressed.Load())

	h := &handle{logsCh: logsCh, source: "logs", logFilter: obs.logFilter}
	h.ObserveLog(&countingTagsLogView{source: "docker", service: "other", status: "info", content: "drop"})
	assert.Empty(t, logsCh)
	h.ObserveLog(&countingTagsLogView{source: "docker", service: "api", status: "info", content: "keep"})
	assert.Len(t, logsCh, 1)
	<-logsCh

	obs.setServiceFilter(servicefilter.NewFilter(servicefilter.PolicyAllow, servicefilter.UntaggedInherit, []string{"api"}))
	assert.False(t, tap.suppressed.Load())

	obs.setServiceFilter(nil)
	assert.False(t, tap.suppressed.Load())
}
