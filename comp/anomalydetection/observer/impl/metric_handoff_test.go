// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package observerimpl

import (
	"testing"

	"github.com/DataDog/datadog-agent/comp/anomalydetection/internal/servicefilter"
	observerdef "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/def"
	"github.com/DataDog/datadog-agent/pkg/metrics"
	"github.com/DataDog/datadog-agent/pkg/tagset"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type precheckOnlyMetricView struct {
	name       string
	host       string
	metricType metrics.MetricType
}

func (m *precheckOnlyMetricView) GetName() string { return m.name }
func (m *precheckOnlyMetricView) GetHost() string { return m.host }
func (*precheckOnlyMetricView) GetValue() float64 { panic("value must not be read") }
func (*precheckOnlyMetricView) GetTags() tagset.CompositeTags {
	panic("tags must not be read")
}
func (*precheckOnlyMetricView) GetTimestampUnix() int64 { panic("timestamp must not be read") }
func (*precheckOnlyMetricView) GetSampleRate() float64  { panic("sample rate must not be read") }
func (m *precheckOnlyMetricView) GetMetricType() metrics.MetricType {
	return m.metricType
}

func TestMetricHandoffSnapshotsReusableSampleFields(t *testing.T) {
	ch := make(chan observation, 1)
	h := &handle{metricsCh: ch, source: "dogstatsd"}
	sample := &metricObs{
		name:       "requests",
		value:      42,
		metricType: metrics.CountType,
		host:       "host-a",
		tags:       tagset.CompositeTagsFromSlice([]string{"service:web", "env:prod"}),
		timestamp:  123,
	}

	require.False(t, testObserveMetricAndReportDrop(h, sample))

	// Aggregator MetricSamples are reusable as soon as ObserveMetric returns.
	// Mutating the scalar fields here must not change the queued observation.
	sample.name = "reused"
	sample.value = -1
	sample.metricType = metrics.GaugeType
	sample.host = "host-b"
	sample.timestamp = 456

	queued := <-ch
	require.True(t, queued.hasMetric)
	assert.Equal(t, "requests", queued.metric.name)
	assert.Equal(t, 42.0, queued.metric.value)
	assert.Equal(t, metrics.CountType, queued.metric.metricType)
	assert.Equal(t, "host-a", queued.metric.host)
	assert.Equal(t, int64(123), queued.metric.timestamp)
	assert.Equal(t, []string{"service:web", "env:prod"}, queued.metric.tags.UnsafeToReadOnlySliceString())
}

func TestMetricHandoffRetainsImmutableCompositeTags(t *testing.T) {
	filter, err := newDefaultMetricsFilterRules()
	require.NoError(t, err)

	ch := make(chan observation, 1)
	h := &handle{metricsCh: ch, source: "check", filter: filter}
	sample := &metricObs{
		name:      "requests",
		tags:      tagset.CompositeTagsFromSlice([]string{"service:web", "env:prod", "service:web"}),
		timestamp: 123,
	}

	require.False(t, testObserveMetricAndReportDrop(h, sample))
	queued := <-ch

	// Both stages retain the immutable view without flattening or sorting it.
	assert.Equal(t, sample.tags, queued.metric.tags)
	decision := prepareMetricHandoff(queued.source, queued.metric, filter, nil)
	require.NotNil(t, decision.metric)
	assert.Equal(t, sample.tags, decision.metric.tags)
	assert.Equal(t, sample.metricType, decision.metric.GetMetricType())
	assert.Equal(t, storageKeyForContextKey(queued.source, queued.metric.contextKey), decision.metric.storageKey)
}

func TestMetricHandoffDerivesContextKeyFromResolvedIdentity(t *testing.T) {
	filter, err := newDefaultMetricsFilterRules()
	require.NoError(t, err)

	ch := make(chan observation, 1)
	h := &handle{metricsCh: ch, source: "dogstatsd", filter: filter}
	sample := &metricObs{
		name:      "requests",
		host:      "host-a",
		tags:      tagset.CompositeTagsFromSlice([]string{"service:web", "env:prod", "service:web"}),
		timestamp: 123,
	}

	require.False(t, h.observeMetricAndReportDrop(sample, 0))
	queued := <-ch
	require.Zero(t, queued.metric.contextKey)
	wantStorageKey := storageKeyForContextKey(queued.source, testContextKeyFor(sample))
	keyGenerator := NewSliceKeyGenerator()

	decision := prepareMetricHandoff(queued.source, queued.metric, filter, keyGenerator)
	require.NotNil(t, decision.metric)
	assert.Equal(t, wantStorageKey, decision.metric.storageKey)

	filter.publishMutedSnapshot(map[uint64]struct{}{wantStorageKey: {}})
	assert.Nil(t, prepareMetricHandoff(queued.source, queued.metric, filter, keyGenerator).metric)
}

func TestMetricHandoffRejectsNameOnlyRuleBeforeSnapshot(t *testing.T) {
	filter, err := newMetricsFilterRules([]metricsProcessingRule{{
		Type:        excludeAtMatch,
		Name:        "drop_system_cpu",
		NamePattern: "system.cpu.*",
	}})
	require.NoError(t, err)

	ch := make(chan observation, 1)
	h := &handle{metricsCh: ch, source: "dogstatsd", filter: filter}

	require.False(t, h.observeMetricAndReportDrop(&precheckOnlyMetricView{
		name: "system.cpu.user",
		host: "host-a",
	}, 0))
	assert.Len(t, ch, 0)
}

func TestMetricHandoffRejectsTagDependentRulePreQueue(t *testing.T) {
	filter, err := newMetricsFilterRules([]metricsProcessingRule{{
		Type:        excludeAtMatch,
		Name:        "drop_dev_requests",
		NamePattern: "requests",
		Tags:        []string{"env:dev"},
	}})
	require.NoError(t, err)

	ch := make(chan observation, 1)
	h := &handle{metricsCh: ch, source: "dogstatsd", filter: filter}
	sample := &metricObs{
		name:      "requests",
		tags:      tagset.CompositeTagsFromSlice([]string{"service:web", "env:dev"}),
		timestamp: 123,
	}

	// contextKey == 0 evaluates tag rules pre-queue without caching.
	require.False(t, h.observeMetricAndReportDrop(sample, 0))
	assert.Len(t, ch, 0)

	// contextKey != 0 caches the rejection so subsequent calls do not read tags.
	const key uint64 = 4242
	require.False(t, h.observeMetricAndReportDrop(sample, key))
	assert.Len(t, ch, 0)
	require.False(t, h.observeMetricAndReportDrop(&precheckOnlyMetricView{
		name: "requests",
	}, key))
	assert.Len(t, ch, 0)
}

func TestMetricHandoffUnifiedCacheInvalidationAndMixedTypes(t *testing.T) {
	filter, err := newDefaultMetricsFilterRules()
	require.NoError(t, err)
	filter.typeFilter = 1<<uint(metrics.GaugeType+1) | 1<<uint(metrics.CountType+1)

	ch := make(chan observation, 8)
	h := &handle{metricsCh: ch, source: "dogstatsd", sourceHash: fnv64aString("dogstatsd"), filter: filter}

	// Default config with no user rules, service filter, or muted series allocates no cache buckets.
	gaugeSample := &metricObs{
		name:       "http.requests",
		metricType: metrics.GaugeType,
		tags:       tagset.CompositeTagsFromSlice([]string{"service:web"}),
		timestamp:  100,
	}
	const key uint64 = 9001
	require.False(t, h.observeMetricAndReportDrop(gaugeSample, key))
	require.Len(t, ch, 1)
	<-ch
	assert.Nil(t, h.cache.buckets)

	// Enabling a service filter allocates the cache and rejects disallowed services.
	filter.setServiceFilter(servicefilter.NewFilter(servicefilter.PolicyBlock, servicefilter.UntaggedInherit, []string{"api"}))
	require.False(t, h.observeMetricAndReportDrop(gaugeSample, key))
	assert.Len(t, ch, 0)
	require.NotNil(t, h.cache.buckets)

	// Cache hit drops without reading tags.
	require.False(t, h.observeMetricAndReportDrop(&precheckOnlyMetricView{
		name:       "http.requests",
		metricType: metrics.GaugeType,
	}, key))
	assert.Len(t, ch, 0)

	// Updating the service filter invalidates the cache so the same key is now allowed.
	filter.setServiceFilter(servicefilter.NewFilter(servicefilter.PolicyBlock, servicefilter.UntaggedInherit, []string{"web"}))
	require.False(t, h.observeMetricAndReportDrop(gaugeSample, key))
	require.Len(t, ch, 1)
	<-ch

	// Baseline muting invalidates the cache and drops the muted series pre-queue.
	seriesKey := h.seriesKeyForSource("dogstatsd", key)
	filter.publishMutedSnapshot(map[uint64]struct{}{seriesKey: {}})
	require.False(t, h.observeMetricAndReportDrop(&precheckOnlyMetricView{
		name:       "http.requests",
		metricType: metrics.GaugeType,
	}, key))
	assert.Len(t, ch, 0)

	// Clearing muted entries invalidates the cache again.
	filter.clearMuted()
	require.False(t, h.observeMetricAndReportDrop(gaugeSample, key))
	require.Len(t, ch, 1)
	<-ch

	// Mixed metric types sharing the same contextKey are filtered independently by isMetricTypeAllowed.
	disallowedHist := &precheckOnlyMetricView{
		name:       "http.requests",
		metricType: metrics.HistogramType,
	}
	require.False(t, h.observeMetricAndReportDrop(disallowedHist, key))
	assert.Len(t, ch, 0)
}

func TestMetricTypesReachStorageThroughLiveAndReplayIngest(t *testing.T) {
	for _, source := range []string{"check", "dogstatsd", "parquet"} {
		t.Run(source, func(t *testing.T) {
			filter, err := newDefaultMetricsFilterRules()
			require.NoError(t, err)
			obs := &observerImpl{
				engine:    mustNewEngine(engineConfig{storage: newTimeSeriesStorageWith(StorageConfig{})}),
				metricsCh: make(chan observation, 32),
				logsCh:    make(chan observation, 32), metricFilter: filter, ingestMetricsEnabled: true,
			}
			done := make(chan struct{})
			go func() { obs.run(); close(done) }()
			t.Cleanup(func() { close(obs.metricsCh); close(obs.logsCh); <-done })
			handle := obs.innerHandle(source)
			types := []metrics.MetricType{observerdef.UnknownType, metrics.GaugeType, metrics.CountType, metrics.CounterType, metrics.MonotonicCountType, metrics.RateType, metrics.HistogramType, metrics.DistributionType}
			for _, typ := range types {
				sample := &metricObs{name: "metric." + typ.String(), metricType: typ, value: 1, timestamp: 100}
				if source == "parquet" {
					obs.IngestMetricSync(source, sample, testContextKeyFor(sample))
				} else {
					handle.ObserveMetric(sample, testContextKeyFor(sample))
				}
			}
			obs.Flush()
			metas := obs.engine.storage.ListSeries(observerdef.SeriesFilter{Namespace: source})
			require.Len(t, metas, len(types))
			for _, meta := range metas {
				assert.Equal(t, "metric."+meta.MetricType.String(), meta.Name)
				assert.Equal(t, meta.MetricType, obs.engine.storage.GetSeriesMeta(meta.Ref).MetricType)
			}
		})
	}
}
