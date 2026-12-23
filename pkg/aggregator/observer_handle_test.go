// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build test

package aggregator

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	observer "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/def"
	severityeventsdef "github.com/DataDog/datadog-agent/comp/anomalydetection/severityevents/def"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	tagger "github.com/DataDog/datadog-agent/comp/core/tagger/def"
	nooptagger "github.com/DataDog/datadog-agent/comp/core/tagger/impl-noop"
	taggermock "github.com/DataDog/datadog-agent/comp/core/tagger/mock"
	coretaggertypes "github.com/DataDog/datadog-agent/comp/core/tagger/types"
	filterlist "github.com/DataDog/datadog-agent/comp/filterlist/impl"
	"github.com/DataDog/datadog-agent/pkg/aggregator/ckey"
	"github.com/DataDog/datadog-agent/pkg/aggregator/internal/tags"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/config/model"
	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup"
	"github.com/DataDog/datadog-agent/pkg/metrics"
	"github.com/DataDog/datadog-agent/pkg/metrics/metricname"
	taggertypes "github.com/DataDog/datadog-agent/pkg/tagger/types"
	"github.com/DataDog/datadog-agent/pkg/tagset"
)

// recordingHandle records every ObserveMetric call for test assertions.
type recordingHandle struct {
	calls []recordedCall
}

type recordedCall struct {
	name       string
	value      float64
	metricType metrics.MetricType
	tags       []string
	host       string
	timestamp  int64
	contextKey uint64
}

func (h *recordingHandle) ObserveMetric(v observer.MetricView, contextKey uint64) {
	h.observeMetric(v, contextKey)
}

func (h *recordingHandle) observeMetric(v observer.MetricView, contextKey uint64) {
	// copy values — the MetricView contract forbids retaining the view itself
	tags := v.GetTags().UnsafeToReadOnlySliceString()
	tagsCopy := make([]string, len(tags))
	copy(tagsCopy, tags)
	h.calls = append(h.calls, recordedCall{
		name:       v.GetName(),
		value:      v.GetValue(),
		metricType: v.GetMetricType(),
		tags:       tagsCopy,
		host:       v.GetHost(),
		timestamp:  v.GetTimestampUnix(),
		contextKey: contextKey,
	})
}

func assertObservedContextKey(t *testing.T, call recordedCall) {
	t.Helper()
	key := ckey.NewKeyGenerator().Generate(call.name, call.host, tagset.NewHashingTagsAccumulatorWithTags(call.tags))
	assert.Equal(t, uint64(key), call.contextKey)
}

func (h *recordingHandle) ObserveLog(_ observer.LogView) {}

// recordingComponent wraps a recordingHandle as an observer.Component.
type recordingComponent struct {
	handle  *recordingHandle
	sources []string
	handles []*recordingHandle
}

func (c *recordingComponent) GetHandle(name string) observer.Handle {
	c.sources = append(c.sources, name)
	if c.handle != nil {
		return c.handle
	}
	h := &recordingHandle{}
	c.handles = append(c.handles, h)
	return h
}

func (c *recordingComponent) DumpMetrics(_ string) error {
	return nil
}

func (c *recordingComponent) SubscribeSeverityEvents(_ severityeventsdef.SeverityEventsConfiguration, _ severityeventsdef.SeverityEventListener) (severityeventsdef.SeverityEventsSubscription, error) {
	return severityeventsdef.SeverityEventsSubscription{Unsubscribe: func() {}}, nil
}

func (c *recordingComponent) SubscribeSeverityEventsReader(_ severityeventsdef.SeverityEventsConfiguration) (severityeventsdef.SeverityEventsReaderSubscription, error) {
	return severityeventsdef.SeverityEventsReaderSubscription{Unsubscribe: func() {}}, nil
}

func (c *recordingComponent) SubscribeScopedSeverityEvents(_ severityeventsdef.SeverityEventsConfiguration, _ severityeventsdef.ScopedSeverityEventListener) (severityeventsdef.ScopedSeverityEventsSubscription, error) {
	return severityeventsdef.ScopedSeverityEventsSubscription{Unsubscribe: func() {}}, nil
}

func (c *recordingComponent) WatchScope(_ severityeventsdef.ScopeKey) {}

func (c *recordingComponent) UnwatchScope(_ severityeventsdef.ScopeKey) {}

// TestTimeSamplerObserverHandle verifies that ObserveMetric is called for each
// sample fed to the TimeSampler when an observerHandle is wired.
func TestTimeSamplerObserverHandle(t *testing.T) {
	store := tags.NewStore("test")
	sampler := NewTimeSampler(TimeSamplerID(0), 10, store, nooptagger.NewComponent(), "host")
	handle := &recordingHandle{}
	sampler.observerHandle = handle

	matcher := filterlist.NewNoopTagMatcher()

	samples := []metrics.MetricSample{
		{Name: "metric.a", Host: "host-a", Value: 1.0, Mtype: metrics.GaugeType, Tags: []string{"env:prod"}, SampleRate: 1, Timestamp: 1000},
		{Name: "metric.b", Value: 2.5, Mtype: metrics.CountType, Tags: []string{"service:web"}, SampleRate: 0.5, Timestamp: 2000},
	}

	for _, s := range samples {
		sampler.sample(&s, s.Timestamp, matcher)
	}

	require.Len(t, handle.calls, 2)
	assert.Equal(t, "metric.a", handle.calls[0].name)
	assert.Equal(t, 1.0, handle.calls[0].value)
	assert.Equal(t, metrics.GaugeType, handle.calls[0].metricType)
	assert.Equal(t, []string{"env:prod"}, handle.calls[0].tags)
	assert.Equal(t, "host-a", handle.calls[0].host)
	assert.Equal(t, int64(1000), handle.calls[0].timestamp)
	assertObservedContextKey(t, handle.calls[0])

	assert.Equal(t, "metric.b", handle.calls[1].name)
	assert.Equal(t, 2.5, handle.calls[1].value)
	assert.Equal(t, metrics.CountType, handle.calls[1].metricType)
	assertObservedContextKey(t, handle.calls[1])
}

func TestTimeSamplerObserverHandleUsesFilteredTags(t *testing.T) {
	configmock.New(t).SetInTest("metric_tag_filterlist_adp_only", false)
	store := tags.NewStore("test")
	sampler := NewTimeSampler(TimeSamplerID(0), 10, store, nooptagger.NewComponent(), "host")
	handle := &recordingHandle{}
	sampler.observerHandle = handle

	matcher := filterlist.NewTagMatcher(map[string]filterlist.MetricTagList{
		"metric.filtered": {Tags: []string{"env"}, Action: "exclude"},
	}, logmock.New(t))
	sampler.sample(&metrics.MetricSample{
		Name:       "metric.filtered",
		Host:       "host-a",
		Value:      1,
		Mtype:      metrics.CounterType,
		Tags:       []string{"env:prod", "service:web"},
		SampleRate: 1,
	}, 1000, matcher)

	require.Len(t, handle.calls, 1)
	assert.Equal(t, "host-a", handle.calls[0].host)
	assert.Equal(t, metrics.CounterType, handle.calls[0].metricType)
	assert.Equal(t, []string{"service:web"}, handle.calls[0].tags)
	assertObservedContextKey(t, handle.calls[0])
}

func TestSamplerObserverHandleUsesResolvedOriginTags(t *testing.T) {
	type samplerCase struct {
		name    string
		observe func(*testing.T, tagger.Component, *metrics.MetricSample, metricname.TagMatcher) recordedCall
		// filteredTags are the tags observed with a rule that excludes env and pod_name.
		filteredTags []string
	}
	cases := []samplerCase{
		{
			name: "time sampler",
			observe: func(t *testing.T, tagger tagger.Component, sample *metrics.MetricSample, matcher metricname.TagMatcher) recordedCall {
				t.Helper()
				sampler := NewTimeSampler(TimeSamplerID(0), 10, tags.NewStore("test"), tagger, "host")
				handle := &recordingHandle{}
				sampler.observerHandle = handle
				sampler.sample(sample, 1000, matcher)
				require.Len(t, handle.calls, 1)
				return handle.calls[0]
			},
			filteredTags: []string{"service:web", "image_name:image"},
		},
		{
			name: "check sampler",
			observe: func(t *testing.T, tagger tagger.Component, sample *metrics.MetricSample, matcher metricname.TagMatcher) recordedCall {
				t.Helper()
				sampler := newCheckSampler(10, false, false, 0, false, true, tags.NewStore("test"), "test-check", tagger, newFilteredIdentityTable())
				handle := &recordingHandle{}
				sampler.SetObserverHandle(handle)
				sampler.addSample(sample, matcher)
				require.Len(t, handle.calls, 1)
				return handle.calls[0]
			},
			// Check samplers filter tags only from their output.
			filteredTags: []string{"service:web", "env:prod", "image_name:image", "pod_name:thing1"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			configmock.New(t).SetInTest("metric_tag_filterlist_adp_only", false)
			sample := &metrics.MetricSample{
				Name:       "metric.origin",
				Host:       "host-a",
				Value:      1,
				Mtype:      metrics.CounterType,
				Tags:       []string{"service:web"},
				SampleRate: 1,
				OriginInfo: taggertypes.OriginInfo{ContainerIDFromSocket: "container_id://container1", Cardinality: "low"},
			}

			resolved := tc.observe(t, setupTagger(t), sample, filterlist.NewNoopTagMatcher())
			assert.Equal(t, "host-a", resolved.host)
			assert.ElementsMatch(t, []string{"service:web", "env:prod", "image_name:image", "pod_name:thing1"}, resolved.tags)
			assertObservedContextKey(t, resolved)

			filtered := tc.observe(t, setupTagger(t), sample, filterlist.NewTagMatcher(map[string]filterlist.MetricTagList{
				"metric.origin": {Tags: []string{"env", "pod_name"}, Action: "exclude"},
			}, logmock.New(t)))
			assert.Equal(t, "host-a", filtered.host)
			assert.ElementsMatch(t, tc.filteredTags, filtered.tags)
			assertObservedContextKey(t, filtered)
		})
	}
}

// TestNoAggStreamWorkerObserverHandleUsesSerializedTags verifies that the
// observer sees the final no-aggregation series tags, including origin tags.
func TestNoAggStreamWorkerObserverHandleUsesSerializedTags(t *testing.T) {
	require := require.New(t)

	opts := demuxTestOptions()
	opts.NoAggregationPipelineWorkersCount = 1
	mockSerializer := &MockSerializerIterableSerie{}
	mockSerializer.On("AreSeriesEnabled").Return(true)
	mockSerializer.On("AreSketchesEnabled").Return(true)
	serializer := &flushSignalingSerializer{
		MockSerializerIterableSerie: mockSerializer,
		flushed:                     make(chan struct{}, 1),
	}

	deps := createDemultiplexerAgentTestDeps(t)
	fakeTagger, ok := deps.Tagger.(taggermock.Mock)
	require.True(ok)
	fakeTagger.SetTags(coretaggertypes.NewEntityID(coretaggertypes.ContainerID, "container-a"), "test", []string{"env:prod"}, nil, nil, nil)
	demux := initAgentDemultiplexer(deps.Log, NewForwarderTest(deps.Log), deps.OrchestratorFwd, opts, deps.EventPlatform, deps.HaAgent, deps.Compressor, deps.Tagger, deps.FilterList, "")
	demux.statsd.noAggStreamWorkers[0].serializer = serializer
	demux.statsd.noAggStreamWorkers[0].maxMetricsPerPayload = 0
	handle := &recordingHandle{}
	demux.statsd.noAggStreamWorkers[0].observerHandle = handle

	go demux.run()
	demux.SendSamplesWithoutAggregation(metrics.MetricSampleBatch{{
		Name:       "gauge.metric",
		Host:       "host-gauge",
		Mtype:      metrics.GaugeType,
		Value:      42,
		Timestamp:  1657099120,
		Tags:       []string{"tag:1", "tag:2"},
		OriginInfo: taggertypes.OriginInfo{ContainerIDFromSocket: "container_id://container-a", Cardinality: "low"},
	}})

	select {
	case <-serializer.flushed:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for the no-aggregation worker to serialize the batch")
	}
	demux.Stop()

	require.Len(mockSerializer.series, 1)
	require.Len(handle.calls, 1)
	assert.Equal(t, "host-gauge", handle.calls[0].host)
	assert.ElementsMatch(t, []string{"tag:1", "tag:2", "env:prod"}, handle.calls[0].tags)
	assert.ElementsMatch(t, mockSerializer.series[0].Tags.UnsafeToReadOnlySliceString(), handle.calls[0].tags)
	assert.Zero(t, handle.calls[0].contextKey)
}

// TestTimeSamplerObserverHandleNil verifies no panic when observerHandle is nil.
func TestTimeSamplerObserverHandleNil(t *testing.T) {
	store := tags.NewStore("test")
	sampler := NewTimeSampler(TimeSamplerID(0), 10, store, nooptagger.NewComponent(), "host")
	// observerHandle is nil by default — must not panic

	matcher := filterlist.NewNoopTagMatcher()
	s := metrics.MetricSample{Name: "m", Value: 1, Mtype: metrics.GaugeType, SampleRate: 1}
	assert.NotPanics(t, func() { sampler.sample(&s, 100, matcher) })
}

// TestSetObserverNilIsNoop verifies SetObserver(nil) leaves all handles unset.
func TestSetObserverNilIsNoop(t *testing.T) {
	opts := demuxTestOptions()
	deps := createDemultiplexerAgentTestDeps(t)
	// Use initAgentDemultiplexer (not started) — no goroutines, no Stop() needed.
	demux := initAgentDemultiplexer(deps.Log, NewForwarderTest(deps.Log), deps.OrchestratorFwd, opts, deps.EventPlatform, deps.HaAgent, deps.Compressor, deps.Tagger, deps.FilterList, "")

	demux.SetObserver(nil)

	for _, w := range demux.statsd.workers {
		assert.Nil(t, w.sampler.observerHandle, "worker handle should remain nil")
	}
}

// TestSetObserverConfigOff verifies that SetObserver does not wire the handle
// when no active observer gate is enabled or anomaly_detection.metrics.enabled is false.
// Covers both the DogStatsD TimeSampler path and the BufferedAggregator/CheckSampler path.
func TestSetObserverConfigOff(t *testing.T) {
	opts := demuxTestOptions()
	deps := createDemultiplexerAgentTestDeps(t)
	// Use initAgentDemultiplexer (not started) — no goroutines, no Stop() needed.
	demux := initAgentDemultiplexer(deps.Log, NewForwarderTest(deps.Log), deps.OrchestratorFwd, opts, deps.EventPlatform, deps.HaAgent, deps.Compressor, deps.Tagger, deps.FilterList, "")

	// Observer gates are off by default — handle must not be wired.
	comp := &recordingComponent{handle: &recordingHandle{}}
	demux.SetObserver(comp)

	for _, w := range demux.statsd.workers {
		assert.Nil(t, w.sampler.observerHandle, "DogStatsD worker handle should not be wired when config is off")
	}
	assert.Nil(t, demux.aggregator.observerHandle, "BufferedAggregator handle should not be wired when config is off")

	// Verify that a CheckSampler registered after the (no-op) SetObserver call also has no handle.
	demux.aggregator.handleRegisterSampler("check-config-off")
	demux.aggregator.mu.Lock()
	cs := demux.aggregator.checkSamplers["check-config-off"]
	demux.aggregator.mu.Unlock()
	require.NotNil(t, cs)
	assert.Nil(t, cs.observerHandle, "CheckSampler handle should not be wired when config is off")
}

func TestSetObserverReportingEventsGateOn(t *testing.T) {
	opts := demuxTestOptions()
	deps := createDemultiplexerAgentTestDeps(t)
	demux := initAgentDemultiplexer(deps.Log, NewForwarderTest(deps.Log), deps.OrchestratorFwd, opts, deps.EventPlatform, deps.HaAgent, deps.Compressor, deps.Tagger, deps.FilterList, "")

	cfg := pkgconfigsetup.Datadog()
	cfg.Set("anomaly_detection.reporting.events.enabled", true, model.SourceAgentRuntime)
	t.Cleanup(func() {
		cfg.Set("anomaly_detection.reporting.events.enabled", false, model.SourceAgentRuntime)
	})

	comp := &recordingComponent{handle: &recordingHandle{}}
	demux.SetObserver(comp)

	for _, w := range demux.statsd.workers {
		assert.Same(t, comp.handle, w.sampler.observerHandle, "DogStatsD worker handle should be wired when an observer gate is on")
	}
	assert.Same(t, comp.handle, demux.aggregator.observerHandle, "BufferedAggregator handle should be wired when an observer gate is on")

	demux.aggregator.handleRegisterSampler("check-reporting-events-on")
	demux.aggregator.mu.Lock()
	cs := demux.aggregator.checkSamplers["check-reporting-events-on"]
	demux.aggregator.mu.Unlock()
	require.NotNil(t, cs)
	assert.Same(t, comp.handle, cs.observerHandle, "CheckSampler handle should be wired when an observer gate is on")
}

func TestSetObserverAllocatesPerWorkerDogStatsDHandles(t *testing.T) {
	opts := demuxTestOptions()
	deps := createDemultiplexerAgentTestDeps(t)
	demux := initAgentDemultiplexer(deps.Log, NewForwarderTest(deps.Log), deps.OrchestratorFwd, opts, deps.EventPlatform, deps.HaAgent, deps.Compressor, deps.Tagger, deps.FilterList, "")

	cfg := pkgconfigsetup.Datadog()
	cfg.Set("anomaly_detection.reporting.events.enabled", true, model.SourceAgentRuntime)
	t.Cleanup(func() {
		cfg.Set("anomaly_detection.reporting.events.enabled", false, model.SourceAgentRuntime)
	})

	comp := &recordingComponent{}
	demux.SetObserver(comp)

	expectedWorkers := len(demux.statsd.workers) + len(demux.statsd.noAggStreamWorkers)
	require.Len(t, comp.handles, expectedWorkers+1)
	seen := make(map[observer.Handle]struct{}, len(comp.handles))
	for _, w := range demux.statsd.workers {
		require.NotNil(t, w.sampler.observerHandle)
		_, dup := seen[w.sampler.observerHandle]
		assert.False(t, dup, "each DogStatsD worker must receive its own handle")
		seen[w.sampler.observerHandle] = struct{}{}
	}
	for _, w := range demux.statsd.noAggStreamWorkers {
		require.NotNil(t, w.observerHandle)
		_, dup := seen[w.observerHandle]
		assert.False(t, dup, "each no-aggregation worker must receive its own handle")
		seen[w.observerHandle] = struct{}{}
	}
}

// TestCheckSamplerObserverHandle verifies that ObserveMetric is called for each
// sample fed to CheckSampler.addSample when an observerHandle is wired.
func TestCheckSamplerObserverHandle(t *testing.T) {
	store := tags.NewStore("test")
	cs := newCheckSampler(10, false, false, 0, false, true, store, "test-check", nooptagger.NewComponent(), newFilteredIdentityTable())
	handle := &recordingHandle{}
	cs.SetObserverHandle(handle)

	matcher := filterlist.NewNoopTagMatcher()

	samples := []metrics.MetricSample{
		{Name: "system.cpu.user", Value: 42.0, Mtype: metrics.GaugeType, Tags: []string{"host:myhost"}, SampleRate: 1, Timestamp: 1000},
		{Name: "system.mem.used", Value: 8192.0, Mtype: metrics.GaugeType, Tags: []string{}, SampleRate: 1, Timestamp: 2000},
	}

	for i := range samples {
		cs.addSample(&samples[i], matcher)
	}

	require.Len(t, handle.calls, 2)
	assert.Equal(t, "system.cpu.user", handle.calls[0].name)
	assert.Equal(t, 42.0, handle.calls[0].value)
	assert.Equal(t, []string{"host:myhost"}, handle.calls[0].tags)
	assert.Equal(t, int64(1000), handle.calls[0].timestamp)
	assertObservedContextKey(t, handle.calls[0])

	assert.Equal(t, "system.mem.used", handle.calls[1].name)
	assert.Equal(t, 8192.0, handle.calls[1].value)
	assertObservedContextKey(t, handle.calls[1])
}

func TestCheckSamplerObserverHandleUsesFullTags(t *testing.T) {
	configmock.New(t).SetInTest("metric_tag_filterlist_adp_only", false)
	store := tags.NewStore("test")
	cs := newCheckSampler(10, false, false, 0, false, true, store, "test-check", nooptagger.NewComponent(), newFilteredIdentityTable())
	handle := &recordingHandle{}
	cs.SetObserverHandle(handle)

	matcher := filterlist.NewTagMatcher(map[string]filterlist.MetricTagList{
		"metric.filtered": {Tags: []string{"env"}, Action: "exclude"},
	}, logmock.New(t))
	cs.addSample(&metrics.MetricSample{
		Name:       "metric.filtered",
		Host:       "host-a",
		Value:      1,
		Mtype:      metrics.CounterType,
		Tags:       []string{"env:prod", "service:web"},
		SampleRate: 1,
	}, matcher)

	require.Len(t, handle.calls, 1)
	assert.Equal(t, "host-a", handle.calls[0].host)
	assert.ElementsMatch(t, []string{"env:prod", "service:web"}, handle.calls[0].tags, "check samplers filter tags only from their output")
	assertObservedContextKey(t, handle.calls[0])
}

// TestCheckSamplerObserverHandleNil verifies no panic when observerHandle is nil.
func TestCheckSamplerObserverHandleNil(t *testing.T) {
	store := tags.NewStore("test")
	cs := newCheckSampler(10, false, false, 0, false, true, store, "test-check", nooptagger.NewComponent(), newFilteredIdentityTable())
	// observerHandle is nil by default

	matcher := filterlist.NewNoopTagMatcher()
	s := metrics.MetricSample{Name: "m", Value: 1, Mtype: metrics.GaugeType, SampleRate: 1}
	assert.NotPanics(t, func() { cs.addSample(&s, matcher) })
}

// TestBufferedAggregatorObserverHandlePropagation verifies that SetObserverHandle
// on BufferedAggregator is propagated to CheckSamplers created afterwards.
func TestBufferedAggregatorObserverHandlePropagation(t *testing.T) {
	opts := demuxTestOptions()
	deps := createDemultiplexerAgentTestDeps(t)
	demux := initAgentDemultiplexer(deps.Log, NewForwarderTest(deps.Log), deps.OrchestratorFwd, opts, deps.EventPlatform, deps.HaAgent, deps.Compressor, deps.Tagger, deps.FilterList, "")

	handle := &recordingHandle{}
	demux.aggregator.SetObserverHandle(handle)

	// Simulate a check registering its sampler
	demux.aggregator.handleRegisterSampler("test-check-id")

	demux.aggregator.mu.Lock()
	cs, ok := demux.aggregator.checkSamplers["test-check-id"]
	demux.aggregator.mu.Unlock()

	require.True(t, ok, "sampler should have been created")
	assert.Equal(t, handle, cs.observerHandle, "observer handle should have been propagated to CheckSampler")
}
