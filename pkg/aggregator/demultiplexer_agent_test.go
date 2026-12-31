// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build test

package aggregator

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx"

	"github.com/DataDog/datadog-agent/comp/core"
	"github.com/DataDog/datadog-agent/comp/core/hostname/hostnameimpl"
	secrets "github.com/DataDog/datadog-agent/comp/core/secrets/def"
	secretsmock "github.com/DataDog/datadog-agent/comp/core/secrets/mock"
	tagger "github.com/DataDog/datadog-agent/comp/core/tagger/def"
	taggerfxmock "github.com/DataDog/datadog-agent/comp/core/tagger/fx-mock"
	"github.com/DataDog/datadog-agent/comp/core/tagger/types"
	telemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	filterlistmock "github.com/DataDog/datadog-agent/comp/filterlist/fx-mock"
	filterlistimpl "github.com/DataDog/datadog-agent/comp/filterlist/impl"
	defaultforwardermock "github.com/DataDog/datadog-agent/comp/forwarder/defaultforwarder/mock"
	eventplatform "github.com/DataDog/datadog-agent/comp/forwarder/eventplatform/def"
	eventplatformmock "github.com/DataDog/datadog-agent/comp/forwarder/eventplatform/mock"
	orchestratorforwarder "github.com/DataDog/datadog-agent/comp/forwarder/orchestrator/def"
	orchestratormock "github.com/DataDog/datadog-agent/comp/forwarder/orchestrator/mock"
	haagent "github.com/DataDog/datadog-agent/comp/haagent/def"
	haagentmock "github.com/DataDog/datadog-agent/comp/haagent/mock"
	compression "github.com/DataDog/datadog-agent/comp/serializer/metricscompression/def"
	metricscompression "github.com/DataDog/datadog-agent/comp/serializer/metricscompression/fx-mock"
	checkid "github.com/DataDog/datadog-agent/pkg/collector/check/id"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/metrics"
	"github.com/DataDog/datadog-agent/pkg/metrics/event"
	"github.com/DataDog/datadog-agent/pkg/serializer"
	taggertypes "github.com/DataDog/datadog-agent/pkg/tagger/types"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
)

func testDemuxSamples(_ *testing.T) metrics.MetricSampleBatch {
	batch := metrics.MetricSampleBatch{
		metrics.MetricSample{
			Name:      "first",
			Value:     1,
			Mtype:     metrics.GaugeType,
			Timestamp: 1657099120.0,
			Tags:      []string{"tag:1", "tag:2"},
		},
		metrics.MetricSample{
			Name:      "second",
			Value:     20,
			Mtype:     metrics.CounterType,
			Timestamp: 1657099125.0,
			Tags:      []string{"tag:3", "tag:4"},
		},
		metrics.MetricSample{
			Name:      "third",
			Value:     60,
			Mtype:     metrics.CounterType,
			Timestamp: 1657099125.0,
			Tags:      []string{"tag:5"},
		},
	}
	return batch
}

type recordingFinalSerieFlushObserver struct {
	series                  []string
	seriesCountAtCompletion []int
}

func (o *recordingFinalSerieFlushObserver) ObserveFinalDogStatsDSerie(serie *metrics.Serie) {
	o.series = append(o.series, serie.Name)
}

func (o *recordingFinalSerieFlushObserver) CompleteFinalDogStatsDSerieFlush() {
	o.seriesCountAtCompletion = append(o.seriesCountAtCompletion, len(o.series))
}

func TestFinalDogStatsDSerieObserverCompletesAfterAllWorkers(t *testing.T) {
	mockConfig := configmock.New(t)
	mockConfig.SetInTest("dogstatsd_pipeline_autoadjust", false)
	mockConfig.SetInTest("dogstatsd_pipeline_count", 2)

	observer := &recordingFinalSerieFlushObserver{}
	opts := demuxTestOptions()
	opts.FinalDogStatsDSerieObservers = []FinalDogStatsDSerieObserver{observer}
	opts.FinalDogStatsDSerieFlushListener = observer
	deps := createDemuxDeps(t, opts, eventplatform.NewDefaultParams())
	demux := deps.Demultiplexer
	t.Cleanup(demux.Stop)
	require.Len(t, demux.statsd.workers, 2)

	serializer := &MockSerializerIterableSerie{}
	serializer.On("AreSeriesEnabled").Return(true)
	serializer.On("AreSketchesEnabled").Return(true)
	serializer.On("SendServiceChecks", mock.Anything).Return(nil)
	demux.aggregator.serializer = serializer
	demux.sharedSerializer = serializer

	start := time.Now()
	for worker := range demux.statsd.workers {
		demux.AggregateSamples(TimeSamplerID(worker), metrics.MetricSampleBatch{{
			Name:      fmt.Sprintf("worker.%d.metric", worker),
			Value:     1,
			Mtype:     metrics.GaugeType,
			Timestamp: float64(start.Unix()),
		}})
	}
	for _, worker := range demux.statsd.workers {
		worker.waitForPendingSamples()
	}

	demux.ForceFlushToSerializer(start.Add(30*time.Second), true, false)

	require.Contains(t, observer.series, "worker.0.metric")
	require.Contains(t, observer.series, "worker.1.metric")
	require.Equal(t, []int{len(observer.series)}, observer.seriesCountAtCompletion)
}

// the option is NOT enabled, this metric should go into the first
// timesampler of the statsd stack.
type recordingDogStatsDNoAggLookback struct {
	calls  int
	stops  int
	series []*metrics.Serie
}

func (r *recordingDogStatsDNoAggLookback) WantsDogStatsDMetric(string) bool { return false }

func (r *recordingDogStatsDNoAggLookback) ObserveDogStatsDSample(*metrics.MetricSample, float64, DogStatsDLookbackContext) {
}

func (r *recordingDogStatsDNoAggLookback) FlushDogStatsDBuckets(float64, bool) {}

func (r *recordingDogStatsDNoAggLookback) AppendDogStatsDNoAggSerie(serie *metrics.Serie) {
	r.calls++
	copySerie := *serie
	copySerie.Points = append([]metrics.Point(nil), serie.Points...)
	r.series = append(r.series, &copySerie)
}

func (r *recordingDogStatsDNoAggLookback) Stop() {
	r.stops++
}

func TestDemuxNoAggOptionDisabled(t *testing.T) {
	require := require.New(t)

	lookback := &recordingDogStatsDNoAggLookback{}
	opts := demuxTestOptions()
	opts.DogStatsDLookback = lookback
	deps := createDemultiplexerAgentTestDeps(t)

	demux := initAgentDemultiplexer(deps.Log, NewForwarderTest(deps.Log), deps.OrchestratorFwd, opts, deps.EventPlatform, deps.HaAgent, deps.Compressor, deps.Tagger, deps.FilterList, "")

	batch := testDemuxSamples(t)

	demux.SendSamplesWithoutAggregation(batch)
	require.Len(demux.statsd.workers[0].samplesChan, 1)
	read := <-demux.statsd.workers[0].samplesChan
	require.Len(read, 3)
	require.Equal(0, lookback.calls, "lookback should not receive samples when no-aggregation is disabled and samples are redirected to normal aggregation")
}

// the option is enabled, these metrics will go through the no aggregation pipeline.
func TestDemuxNoAggOptionEnabled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		require := require.New(t)

		noAggWorkerStreamCheckFrequency = 100 * time.Millisecond

		lookback := &recordingDogStatsDNoAggLookback{}
		opts := demuxTestOptions()
		opts.DogStatsDLookback = lookback
		mockSerializer := &MockSerializerIterableSerie{}
		mockSerializer.On("AreSeriesEnabled").Return(true)
		mockSerializer.On("AreSketchesEnabled").Return(true)
		opts.NoAggregationPipelineWorkersCount = 1
		deps := createDemultiplexerAgentTestDeps(t)
		demux := initAgentDemultiplexer(deps.Log, NewForwarderTest(deps.Log), deps.OrchestratorFwd, opts, deps.EventPlatform, deps.HaAgent, deps.Compressor, deps.Tagger, deps.FilterList, "")
		demux.statsd.noAggStreamWorkers[0].serializer = mockSerializer // the no agg pipeline will use our mocked serializer

		go demux.run()

		batch := testDemuxSamples(t)

		demux.SendSamplesWithoutAggregation(batch)
		time.Sleep(200 * time.Millisecond) // give some time for the automatic flush to trigger
		demux.Stop()

		// nothing should be in the time sampler
		require.Len(demux.statsd.workers[0].samplesChan, 0)
		require.Len(mockSerializer.series, 3)
		require.Equal(3, lookback.calls)
		require.Equal(1, lookback.stops)
		require.Len(lookback.series, 3)

		for i := range batch {
			require.Equal(batch[i].Name, mockSerializer.series[i].Name)
			require.Len(mockSerializer.series[i].Points, 1)
			require.Equal(batch[i].Timestamp, mockSerializer.series[i].Points[0].Ts)
			require.ElementsMatch(batch[i].Tags, mockSerializer.series[i].Tags.UnsafeToReadOnlySliceString())
			require.Equal(mockSerializer.series[i].Name, lookback.series[i].Name)
			require.Equal(mockSerializer.series[i].Points, lookback.series[i].Points)
			require.Equal(mockSerializer.series[i].Tags.UnsafeToReadOnlySliceString(), lookback.series[i].Tags.UnsafeToReadOnlySliceString())
			require.Equal(mockSerializer.series[i].MType, lookback.series[i].MType)
			require.Equal(mockSerializer.series[i].Interval, lookback.series[i].Interval)
		}
	})
}

func TestDemuxNoAggKeepsTaggerTagsSeparate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		noAggWorkerStreamCheckFrequency = 100 * time.Millisecond

		mockSerializer := &MockSerializerIterableSerie{}
		mockSerializer.On("AreSeriesEnabled").Return(true)
		mockSerializer.On("AreSketchesEnabled").Return(true)
		opts := demuxTestOptions()
		opts.NoAggregationPipelineWorkersCount = 1
		deps := createDemultiplexerAgentTestDeps(t)

		fakeTagger := taggerfxmock.SetupFakeTagger(t)
		containerID := types.NewEntityID(types.ContainerID, "container")
		fakeTagger.SetTags(containerID, "test", []string{"container:a", "image:b"}, nil, nil, nil)

		demux := initAgentDemultiplexer(deps.Log, NewForwarderTest(deps.Log), deps.OrchestratorFwd, opts, deps.EventPlatform, deps.HaAgent, deps.Compressor, fakeTagger, deps.FilterList, "")
		demux.statsd.noAggStreamWorkers[0].serializer = mockSerializer

		go demux.run()

		batch := testDemuxSamples(t)
		for i := range batch {
			batch[i].OriginInfo = taggertypes.OriginInfo{
				ContainerIDFromSocket: containerID.String(),
				Cardinality:           types.LowCardinalityString,
			}
		}

		demux.SendSamplesWithoutAggregation(batch)
		time.Sleep(200 * time.Millisecond)
		demux.Stop()

		require.Len(t, mockSerializer.series, len(batch))
		for i := range batch {
			taggerTags, metricTags := mockSerializer.series[i].Tags.UnsafeGet()
			require.ElementsMatch(t, []string{"container:a", "image:b"}, taggerTags)
			require.Equal(t, batch[i].Tags, metricTags)
		}
	})
}

func TestDemuxNoAggOptionIsDisabledByDefault(t *testing.T) {
	opts := demuxTestOptions()
	deps := fxutil.Test[TestDeps](t,
		fx.Provide(func() secrets.Component { return secretsmock.New(t) }),
		defaultforwardermock.MockModule(),
		core.MockBundle(),
		hostnameimpl.MockModule(),
		haagentmock.Module(),
		metricscompression.MockModule(),
		filterlistmock.MockModule(),
	)
	demux := InitAndStartAgentDemultiplexerForTest(deps, opts, "")

	require.Equal(t, 0, demux.Options().NoAggregationPipelineWorkersCount, "the no aggregation pipeline should be disabled by default")
	demux.Stop()
}

func TestDemuxNoAggWorkersCount(t *testing.T) {
	tests := []struct {
		name          string
		configured    int
		expectedCount int
	}{
		{
			name:          "configured count",
			configured:    3,
			expectedCount: 3,
		},
		{
			name:          "zero disables no aggregation workers",
			configured:    0,
			expectedCount: 0,
		},
		{
			name:          "negative disables no aggregation workers",
			configured:    -2,
			expectedCount: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			opts := demuxTestOptions()
			opts.NoAggregationPipelineWorkersCount = tt.configured
			deps := createDemultiplexerAgentTestDeps(t)

			demux := initAgentDemultiplexer(deps.Log, NewForwarderTest(deps.Log), deps.OrchestratorFwd, opts, deps.EventPlatform, deps.HaAgent, deps.Compressor, deps.Tagger, deps.FilterList, "")

			require.Len(t, demux.statsd.noAggStreamWorkers, tt.expectedCount)
			require.Len(t, demux.noAggSerializers, tt.expectedCount)
			if tt.expectedCount == 0 {
				require.Nil(t, demux.statsd.noAggSamplesChan)
				return
			}
			require.NotNil(t, demux.statsd.noAggSamplesChan)
			for _, worker := range demux.statsd.noAggStreamWorkers {
				require.Equal(t, demux.statsd.noAggSamplesChan, worker.samplesChan)
			}
		})
	}
}

func TestDemuxNoAggWorkersUseSharedQueue(t *testing.T) {
	opts := demuxTestOptions()
	opts.NoAggregationPipelineWorkersCount = 3
	deps := createDemultiplexerAgentTestDeps(t)

	demux := initAgentDemultiplexer(deps.Log, NewForwarderTest(deps.Log), deps.OrchestratorFwd, opts, deps.EventPlatform, deps.HaAgent, deps.Compressor, deps.Tagger, deps.FilterList, "")

	for i := range 5 {
		demux.SendSamplesWithoutAggregation(metrics.MetricSampleBatch{
			{
				Name:      fmt.Sprintf("metric.%d", i),
				Value:     float64(i),
				Mtype:     metrics.GaugeType,
				Timestamp: 1657099120.0,
			},
		})
	}

	require.Len(t, demux.statsd.noAggSamplesChan, 5)

	for i := range 5 {
		batch := <-demux.statsd.noAggSamplesChan
		require.Len(t, batch, 1)
		require.Equal(t, fmt.Sprintf("metric.%d", i), batch[0].Name)
	}
}

func TestDemuxNoAggLookbackDoesNotReceiveNormalAggregationBatches(t *testing.T) {
	lookback := &recordingDogStatsDNoAggLookback{}
	opts := demuxTestOptions()
	opts.NoAggregationPipelineWorkersCount = 1
	opts.DogStatsDLookback = lookback
	deps := createDemultiplexerAgentTestDeps(t)

	demux := initAgentDemultiplexer(deps.Log, NewForwarderTest(deps.Log), deps.OrchestratorFwd, opts, deps.EventPlatform, deps.HaAgent, deps.Compressor, deps.Tagger, deps.FilterList, "")

	demux.AggregateSamples(TimeSamplerID(0), testDemuxSamples(t))

	require.Equal(t, 0, lookback.calls)
	require.Len(t, demux.statsd.workers[0].samplesChan, 1)
}

func TestDemuxNoAggLookbackFactoryReceivesSharedSerializer(t *testing.T) {
	lookback := &recordingDogStatsDNoAggLookback{}
	called := false
	opts := demuxTestOptions()
	opts.NoAggregationPipelineWorkersCount = 1
	opts.DogStatsDLookbackFactory = func(metricSerializer serializer.MetricSerializer) DogStatsDLookback {
		called = true
		require.NotNil(t, metricSerializer)
		return lookback
	}
	deps := createDemultiplexerAgentTestDeps(t)

	demux := initAgentDemultiplexer(deps.Log, NewForwarderTest(deps.Log), deps.OrchestratorFwd, opts, deps.EventPlatform, deps.HaAgent, deps.Compressor, deps.Tagger, deps.FilterList, "")

	require.True(t, called)
	require.Same(t, lookback, demux.options.DogStatsDLookback)
}

func TestSendSamplesWithoutAggregationDropsEmptyBatch(t *testing.T) {
	lookback := &recordingDogStatsDNoAggLookback{}
	opts := demuxTestOptions()
	opts.NoAggregationPipelineWorkersCount = 1
	opts.DogStatsDLookback = lookback
	deps := createDemultiplexerAgentTestDeps(t)

	demux := initAgentDemultiplexer(deps.Log, NewForwarderTest(deps.Log), deps.OrchestratorFwd, opts, deps.EventPlatform, deps.HaAgent, deps.Compressor, deps.Tagger, deps.FilterList, "")

	demux.SendSamplesWithoutAggregation(metrics.MetricSampleBatch{})

	require.Len(t, demux.statsd.noAggSamplesChan, 0)
	require.Equal(t, 0, lookback.calls)
}

func TestAddAgentStartupTelemetrySendsShutdownEventOnFinalStop(t *testing.T) {
	demux, s := newShutdownTelemetryTestDemux(t, "hostname")
	shutdownEventCh := make(chan *event.Event, 1)

	s.On("SendEvents", mock.Anything).Return(nil).Maybe()
	s.On("SendAgentShutdownEvent", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
		shutdownEventCh <- args.Get(1).(*event.Event)
	}).Return(nil).Once()

	demux.AddAgentStartupTelemetry("7.0.0")
	demux.Stop()

	var shutdownEvent *event.Event
	select {
	case shutdownEvent = <-shutdownEventCh:
	case <-time.After(time.Second):
		require.FailNow(t, "timed out waiting for Agent Shutdown event")
	}
	require.Equal(t, "Agent Shutdown", shutdownEvent.Title)
	require.Equal(t, "Version 7.0.0", shutdownEvent.Text)
	require.Equal(t, "System", shutdownEvent.SourceTypeName)
	require.Equal(t, "hostname", shutdownEvent.Host)
	require.Equal(t, "Agent Shutdown", shutdownEvent.EventType)

	s.AssertExpectations(t)
}

func newShutdownTelemetryTestDemux(t *testing.T, hostname string) (*AgentDemultiplexer, *MockSerializerIterableSerie) {
	t.Helper()

	deps := createDemultiplexerAgentTestDeps(t)
	demux := InitAndStartAgentDemultiplexer(
		deps.Log,
		NewForwarderTest(deps.Log),
		deps.OrchestratorFwd,
		demuxTestOptions(),
		deps.EventPlatform,
		deps.HaAgent,
		deps.Compressor,
		deps.Tagger,
		deps.FilterList,
		hostname,
	)

	s := &MockSerializerIterableSerie{}
	s.On("AreSeriesEnabled").Return(true).Maybe()
	s.On("AreSketchesEnabled").Return(true).Maybe()
	s.On("SendServiceChecks", mock.Anything).Return(nil).Maybe()

	demux.aggregator.serializer = s
	demux.sharedSerializer = s

	return demux, s
}

func TestMetricSampleTypeConversion(t *testing.T) {
	require := require.New(t)

	tests := []struct {
		metricType    metrics.MetricType
		apiMetricType metrics.APIMetricType
		supported     bool
	}{
		{metrics.GaugeType, metrics.APIGaugeType, true},
		{metrics.CounterType, metrics.APIRateType, true},
		{metrics.RateType, metrics.APIRateType, true},
		{metrics.MonotonicCountType, metrics.APIGaugeType, false},
		{metrics.CountType, metrics.APIGaugeType, false},
		{metrics.HistogramType, metrics.APIGaugeType, false},
		{metrics.HistorateType, metrics.APIGaugeType, false},
		{metrics.SetType, metrics.APIGaugeType, false},
		{metrics.DistributionType, metrics.APIGaugeType, false},
	}

	for _, test := range tests {
		ms := metrics.MetricSample{Mtype: test.metricType}
		rv, supported := metricSampleAPIType(ms)

		if test.supported {
			require.True(supported, fmt.Sprintf("Metric type %s should be supported", test.metricType.String()))
		} else {
			require.False(supported, fmt.Sprintf("Metric type %s should be not supported", test.metricType.String()))
		}
		require.Equal(test.apiMetricType, rv, "Wrong conversion for "+test.metricType.String())
	}
}

func TestUpdateTagFilterList(t *testing.T) {
	// The process-wide health catalog can be running outside this test.
	// Keep its component channels outside synctest bubbles too.
	require := require.New(t)

	mockConfig := configmock.New(t)
	mockConfig.SetInTest("metric_tag_filterlist_adp_only", false)
	opts := demuxTestOptions()
	deps := createDemultiplexerAgentTestDeps(t)
	filterList := filterlistimpl.NewFilterList(deps.Log, mockConfig, deps.Telemetry)
	filterList.SetTagFilterList(map[string]filterlistimpl.MetricTagList{
		"dist.metric": {
			Action: "exclude",
			Tags:   []string{"tag1", "tag2"},
		}})

	demux := InitAndStartAgentDemultiplexer(
		deps.Log,
		NewForwarderTest(deps.Log),
		deps.OrchestratorFwd,
		opts,
		deps.EventPlatform,
		deps.HaAgent,
		deps.Compressor,
		deps.Tagger,
		filterList,
		"",
	)

	// Set up a mock serializer so we con examine the metrics sent to it.
	s := &MockSerializerSketch{}
	s.On("AreSeriesEnabled").Return(true)
	s.On("AreSketchesEnabled").Return(true)
	s.On("SendServiceChecks", mock.Anything).Return(nil)

	demux.aggregator.serializer = s
	demux.sharedSerializer = s

	testCountBlocked := func(expected []string, ts float64) {
		demux.AggregateSample(metrics.MetricSample{
			Name:      "dist.metric",
			Value:     42,
			Mtype:     metrics.DistributionType,
			Timestamp: ts,
			Tags:      []string{"tag1:one", "tag2:two", "tag3:three", "tag4:four"},
		})

		require.Eventually(func() bool {
			return len(demux.statsd.workers[0].samplesChan) == 0
		}, time.Second, time.Millisecond)
		demux.ForceFlushToSerializer(time.Unix(int64(ts+30), 0), true, false)

		metric := slices.IndexFunc(s.sketches, func(serie metrics.Distribution) bool {
			return serie.GetName() == "dist.metric"
		})

		require.NotEqualf(-1, metric, "dist.metric not found in %+v", s.sketches)
		tags := strings.Split(s.sketches[metric].(*metrics.SketchSeries).Tags.Join(","), ",")
		require.ElementsMatch(expected, tags)
	}

	// After initial setup, we have filterlist from the configuration file.
	// It may take a little time as it has to be sent to a separate routine.
	require.Eventually(func() bool {
		return len(demux.aggregator.tagFilterListChan) == 0
	}, time.Second, time.Millisecond, "aggregator should consume the tagfilterList update")

	// Tag 1 and 2 are excluded
	testCountBlocked([]string{"tag3:three", "tag4:four"}, 32.0)

	// Reset the mock
	s.sketches = []metrics.Distribution{}

	filterList.SetTagFilterList(map[string]filterlistimpl.MetricTagList{
		"dist.metric": {
			Action: "exclude",
			Tags:   []string{"tag4", "tag5"},
		}})

	// Ensure the new filter list has been sent.
	require.Eventually(func() bool {
		return len(demux.aggregator.tagFilterListChan) == 0
	}, time.Second, time.Millisecond, "aggregator should consume the tagfilterList update")

	testCountBlocked([]string{"tag1:one", "tag2:two", "tag3:three"}, 62.0)

	demux.Stop()

	// We no longer need to ensure the correct metrics are being blocked after stopping. Just make sure it doesn't deadlock.
	filterList.SetTagFilterList(map[string]filterlistimpl.MetricTagList{
		"dist.metric": {
			Action: "include",
			Tags:   []string{"thing"},
		}})

	// Wait until the aggregator has been removed whilst stopping demux.
	require.Eventually(func() bool {
		return demux.aggregator == nil
	}, time.Second, time.Millisecond)

	filterList.SetTagFilterList(map[string]filterlistimpl.MetricTagList{
		"dist.metric": {
			Action: "exclude",
			Tags:   []string{"thang"},
		}})
}

// TestUpdateTagFilterListCheckSamplerCacheInvalidation verifies that when the
// tag filter list is updated, the strip cache on check samplers is cleared so
// that the new include/exclude rules are applied immediately rather than
// returning stale cached contexts until natural expiry.
func TestUpdateTagFilterListCheckSamplerCacheInvalidation(t *testing.T) {
	require := require.New(t)

	mockConfig := configmock.New(t)
	mockConfig.SetInTest("metric_tag_filterlist_adp_only", false)
	opts := demuxTestOptions()
	deps := createDemultiplexerAgentTestDeps(t)
	filterList := filterlistimpl.NewFilterList(deps.Log, mockConfig, deps.Telemetry)
	filterList.SetTagFilterList(map[string]filterlistimpl.MetricTagList{
		"dist.metric": {
			Action: "exclude",
			Tags:   []string{"tag1", "tag2"},
		}})

	demux := InitAndStartAgentDemultiplexer(
		deps.Log,
		NewForwarderTest(deps.Log),
		deps.OrchestratorFwd,
		opts,
		deps.EventPlatform,
		deps.HaAgent,
		deps.Compressor,
		deps.Tagger,
		filterList,
		"",
	)

	s := &MockSerializerSketch{}
	s.On("AreSeriesEnabled").Return(true)
	s.On("AreSketchesEnabled").Return(true)
	s.On("SendServiceChecks", mock.Anything).Return(nil)

	demux.aggregator.serializer = s
	demux.sharedSerializer = s

	// Register a check sampler and wait for it to be processed.
	checkID := checkid.ID("test:check:0")
	demux.aggregator.registerSender(checkID)
	require.Eventually(func() bool {
		return len(demux.aggregator.checkItems) == 0
	}, time.Second, time.Millisecond)

	// sendAndFlush submits a distribution sample with the given timestamp via
	// the check sampler path (not DogStatsD), commits it, then flushes.
	// Sketches of tag-filtered metrics are stamped at commit, and a flush holds
	// those from its own second for the next flush: flushing at a later time
	// ensures the sketch is sent.
	sendAndFlush := func(ts float64) {
		demux.aggregator.checkItems <- &senderMetricSample{
			id: checkID,
			metricSample: &metrics.MetricSample{
				Name:       "dist.metric",
				Value:      42,
				Mtype:      metrics.DistributionType,
				Tags:       []string{"tag1:one", "tag2:two", "tag3:three"},
				SampleRate: 1,
				Timestamp:  ts,
			},
		}
		demux.aggregator.checkItems <- &senderMetricSample{
			id:           checkID,
			metricSample: &metrics.MetricSample{},
			commit:       true,
		}
		require.Eventually(func() bool {
			return len(demux.aggregator.checkItems) == 0
		}, time.Second, time.Millisecond)
		demux.ForceFlushToSerializer(time.Now().Add(5*time.Second), true, false)
	}

	// First send: tag1 and tag2 are excluded. This is a cache miss so the
	// result (only tag3:three) is stored in the strip cache.
	sendAndFlush(1.0)

	idx := slices.IndexFunc(s.sketches, func(ss metrics.Distribution) bool {
		return ss.GetName() == "dist.metric"
	})
	require.NotEqualf(-1, idx, "dist.metric not found in %+v", s.sketches)
	require.ElementsMatch([]string{"tag3:three"}, strings.Split(s.sketches[idx].(*metrics.SketchSeries).Tags.Join(","), ","))

	s.sketches = []metrics.Distribution{}

	// Update the filter list to exclude tag3 instead. SetTagFilterList calls
	// SetAggregatorTagFilterList synchronously, which blocks until the
	// aggregator goroutine has received the new matcher and cleared the caches.
	filterList.SetTagFilterList(map[string]filterlistimpl.MetricTagList{
		"dist.metric": {
			Action: "exclude",
			Tags:   []string{"tag3"},
		}})

	// Second send: the pre-strip key is identical to the first send, so
	// without the fix the stale cache entry would be reused and the sketch
	// would still carry only tag3:three. With the fix the cache was cleared
	// and the new rule is applied, keeping tag1 and tag2.
	sendAndFlush(2.0)

	idx = slices.IndexFunc(s.sketches, func(ss metrics.Distribution) bool {
		return ss.GetName() == "dist.metric"
	})
	require.NotEqualf(-1, idx, "dist.metric not found in %+v", s.sketches)
	require.ElementsMatch([]string{"tag1:one", "tag2:two"}, strings.Split(s.sketches[idx].(*metrics.SketchSeries).Tags.Join(","), ","))

	demux.Stop()
}

func TestUpdateMetricFilterList(t *testing.T) {
	require := require.New(t)

	mockConfig := configmock.New(t)
	opts := demuxTestOptions()
	deps := createDemultiplexerAgentTestDeps(t)
	filterList := filterlistimpl.NewFilterList(deps.Log, mockConfig, deps.Telemetry)
	filterList.SetMetricFilterList([]string{"original.blocked.count"}, false, nil)

	demux := InitAndStartAgentDemultiplexer(
		deps.Log,
		NewForwarderTest(deps.Log),
		deps.OrchestratorFwd,
		opts,
		deps.EventPlatform,
		deps.HaAgent,
		deps.Compressor,
		deps.Tagger,
		filterList,
		"",
	)

	// Set up a mock serializer so we con examine the metrics sent to it.
	s := &MockSerializerIterableSerie{}
	s.On("AreSeriesEnabled").Return(true)
	s.On("AreSketchesEnabled").Return(true)
	s.On("SendServiceChecks", mock.Anything).Return(nil)

	demux.aggregator.serializer = s
	demux.sharedSerializer = s

	testCountBlocked := func(blockCount bool, ts float64) {
		// Send a histogram, flush it and test the output
		// If blockedCount is true we test count is blocked and not avg.
		// If blockedCount is false we test avg is blocked and not count.
		demux.AggregateSample(metrics.MetricSample{
			Name: "original.blocked", Value: 42, Mtype: metrics.HistogramType, Timestamp: ts,
		})

		require.Eventually(func() bool {
			return len(demux.statsd.workers[0].samplesChan) == 0
		}, time.Second, time.Millisecond)
		demux.ForceFlushToSerializer(time.Unix(int64(ts+30), 0), true, false)

		// We should always contain the average of the histogram.
		require.Equal(blockCount, slices.ContainsFunc(s.series, func(serie *metrics.Serie) bool {
			return serie.Name == "original.blocked.avg"
		}))

		// Test if the count is filtered out.
		require.Equal(!blockCount, slices.ContainsFunc(s.series, func(serie *metrics.Serie) bool {
			return serie.Name == "original.blocked.count"
		}))
	}

	// After initial setup, we have filterlist from the configuration file.
	// It may take a little time as it has to be sent to a separate routine.
	require.Eventually(func() bool {
		return len(demux.aggregator.filterListChan) == 0
	}, time.Second, time.Millisecond, "aggregator should consume the filterlist update")

	testCountBlocked(true, 32.0)

	// Reset the mock
	s.series = []*metrics.Serie{}

	filterList.SetMetricFilterList([]string{"original.blocked.avg"}, false, nil)

	// Ensure the new filter list has been sent.
	require.Eventually(func() bool {
		return len(demux.aggregator.filterListChan) == 0
	}, time.Second, time.Millisecond, "aggregator should consume the filterlist update")

	testCountBlocked(false, 62.0)

	demux.Stop()

	// We no longer need to ensure the correct metrics are being blocked after stopping. Just make sure it doesn't deadlock.
	filterList.SetMetricFilterList([]string{"another.metric"}, false, nil)

	// Wait until the aggregator has been removed whilst stopping demux.
	require.Eventually(func() bool {
		return demux.aggregator == nil
	}, time.Second, time.Millisecond)

	filterList.SetMetricFilterList([]string{"more.metric"}, false, nil)
}

func TestMetricFilterListPrefixHistogramAggregates(t *testing.T) {
	require := require.New(t)

	mockConfig := configmock.New(t)
	mockConfig.SetInTest("metric_filterlist_prefix", []map[string]interface{}{
		{
			"prefix":        "custom.",
			"except_prefix": []string{"custom.histogram."},
			"except_exact":  []string{"custom.partial.avg"},
		},
		{
			"prefix": "dan.histogram.",
		},
	})
	opts := demuxTestOptions()
	deps := createDemultiplexerAgentTestDeps(t)
	filterList := filterlistimpl.NewFilterList(deps.Log, mockConfig, deps.Telemetry)

	demux := InitAndStartAgentDemultiplexer(
		deps.Log,
		NewForwarderTest(deps.Log),
		deps.OrchestratorFwd,
		opts,
		deps.EventPlatform,
		deps.HaAgent,
		deps.Compressor,
		deps.Tagger,
		filterList,
		"",
	)
	defer demux.Stop()

	s := &MockSerializerIterableSerie{}
	s.On("AreSeriesEnabled").Return(true)
	s.On("AreSketchesEnabled").Return(true)
	s.On("SendServiceChecks", mock.Anything).Return(nil)
	demux.aggregator.serializer = s
	demux.sharedSerializer = s

	ts := 32.0
	for _, name := range []string{"custom.histogram", "custom.partial", "dan.histogram"} {
		demux.AggregateSample(metrics.MetricSample{
			Name: name, Value: 42, Mtype: metrics.HistogramType, Timestamp: ts,
		})
	}

	require.Eventually(func() bool {
		return len(demux.statsd.workers[0].samplesChan) == 0
	}, time.Second, time.Millisecond)
	demux.ForceFlushToSerializer(time.Unix(int64(ts+30), 0), true, false)

	gotNames := make([]string, 0, len(s.series))
	for _, serie := range s.series {
		gotNames = append(gotNames, serie.Name)
	}

	// custom.histogram.* is excepted by except_prefix.
	require.Contains(gotNames, "custom.histogram.avg")
	require.Contains(gotNames, "custom.histogram.count")
	require.Contains(gotNames, "custom.histogram.max")
	// custom.partial.avg is excepted by except_exact; other aggregates are dropped.
	require.Contains(gotNames, "custom.partial.avg")
	require.NotContains(gotNames, "custom.partial.count")
	require.NotContains(gotNames, "custom.partial.max")
	// dan.histogram.* is dropped by prefix.
	require.NotContains(gotNames, "dan.histogram.avg")
	require.NotContains(gotNames, "dan.histogram.count")
	require.NotContains(gotNames, "dan.histogram.max")
}

type DemultiplexerAgentTestDeps struct {
	TestDeps
	OrchestratorFwd orchestratorforwarder.Component
	EventPlatform   eventplatform.Component
	Compressor      compression.Component
	Tagger          tagger.Component
	HaAgent         haagent.Component
	Telemetry       telemetry.Component
}

func createDemultiplexerAgentTestDeps(t *testing.T) DemultiplexerAgentTestDeps {
	taggerComponent := taggerfxmock.SetupFakeTagger(t)

	return fxutil.Test[DemultiplexerAgentTestDeps](
		t,
		fx.Provide(func() secrets.Component { return secretsmock.New(t) }),
		defaultforwardermock.MockModule(),
		core.MockBundle(),
		hostnameimpl.MockModule(),
		orchestratormock.MockModule(),
		eventplatformmock.MockModule(),
		metricscompression.MockModule(),
		haagentmock.Module(),
		filterlistmock.MockModule(),
		fx.Provide(func() tagger.Component { return taggerComponent }),
	)
}

// startTagFilterDemux starts a demultiplexer with a rule filtering the pod tag from dist.metric and count.metric,
// and registers check samplers.
func startTagFilterDemux(t *testing.T, checks ...checkid.ID) (*AgentDemultiplexer, *MockSerializerSketch) {
	return startTagFilterDemuxWithSettings(t, map[string]any{"metric_tag_filterlist_adp_only": false}, checks...)
}

// startTagFilterDemuxWithSettings starts the demultiplexer with the given settings, which decide whether rules
// apply.
func startTagFilterDemuxWithSettings(t *testing.T, settings map[string]any, checks ...checkid.ID) (*AgentDemultiplexer, *MockSerializerSketch) {
	mockConfig := configmock.New(t)
	for key, value := range settings {
		mockConfig.SetInTest(key, value)
	}
	deps := createDemultiplexerAgentTestDeps(t)
	filterList := filterlistimpl.NewFilterList(deps.Log, mockConfig, deps.Telemetry)
	filterList.SetTagFilterList(map[string]filterlistimpl.MetricTagList{
		"dist.metric":   {Action: "exclude", Tags: []string{"pod"}},
		"count.metric":  {Action: "exclude", Tags: []string{"pod"}},
		"countc.metric": {Action: "exclude", Tags: []string{"pod"}},
		"mono.metric":   {Action: "exclude", Tags: []string{"pod"}},
	})
	demux := InitAndStartAgentDemultiplexer(deps.Log, NewForwarderTest(deps.Log), deps.OrchestratorFwd, demuxTestOptions(),
		deps.EventPlatform, deps.HaAgent, deps.Compressor, deps.Tagger, filterList, "")

	s := &MockSerializerSketch{}
	s.On("AreSeriesEnabled").Return(true)
	s.On("AreSketchesEnabled").Return(true)
	s.On("SendServiceChecks", mock.Anything).Return(nil)
	demux.aggregator.serializer = s
	demux.sharedSerializer = s

	require.Eventually(t, func() bool { return len(demux.aggregator.tagFilterListChan) == 0 }, time.Second, time.Millisecond)
	for _, id := range checks {
		demux.aggregator.registerSender(id)
	}
	waitForCheckItems(t, demux)
	return demux, s
}

// checkItemsBarrier is handled by the aggregator's run loop once every item queued before it has been handled.
type checkItemsBarrier chan struct{}

func (b checkItemsBarrier) handle(*BufferedAggregator) { close(b) }

// waitForCheckItems waits until the aggregator has handled every check item queued so far: an empty queue isn't
// enough, as the last item can be dequeued but not handled yet.
func waitForCheckItems(t *testing.T, demux *AgentDemultiplexer) {
	barrier := make(checkItemsBarrier)
	demux.aggregator.checkItems <- barrier
	select {
	case <-barrier:
	case <-time.After(10 * time.Second):
		t.Fatal("the aggregator didn't handle check items")
	}
}

// submitPodMetrics submits, from a check instance for a pod, a distribution and a counter that the rule filters
// to one series across pods, and a gauge it doesn't filter, then commits.
func submitPodMetrics(demux *AgentDemultiplexer, id checkid.ID, pod string, count float64) {
	tags := []string{"env:prod", "pod:" + pod}
	if pod == "" {
		tags = []string{"env:prod"}
	}
	for _, sample := range []*metrics.MetricSample{
		{Name: "dist.metric", Value: 1, Mtype: metrics.DistributionType},
		{Name: "count.metric", Value: count, Mtype: metrics.CounterType},
		{Name: "countc.metric", Value: count, Mtype: metrics.CountType},
		{Name: "other.metric", Value: 1, Mtype: metrics.GaugeType},
	} {
		sample.Tags = tags
		sample.SampleRate = 1
		sample.Timestamp = timeNowNano()
		demux.aggregator.checkItems <- &senderMetricSample{id: id, metricSample: sample}
	}
	demux.aggregator.checkItems <- &senderMetricSample{id: id, metricSample: &metrics.MetricSample{}, commit: true}
}

func seriesNamed(series []*metrics.Serie, name string) []*metrics.Serie {
	var out []*metrics.Serie
	for _, s := range series {
		if s.Name == name {
			out = append(out, s)
		}
	}
	return out
}

func sketchesNamed(sketches []metrics.Distribution, name string) []*metrics.SketchSeries {
	var out []*metrics.SketchSeries
	for _, s := range sketches {
		if s.GetName() == name {
			out = append(out, s.(*metrics.SketchSeries))
		}
	}
	return out
}

// mergedSeriesTotal checks that the series sent for a metric have the filtered tags, its type and each second once,
// and sums their points.
func mergedSeriesTotal(t *testing.T, series []*metrics.Serie, name string, mtype metrics.APIMetricType) float64 {
	t.Helper()
	var sum float64
	seconds := map[int64]bool{}
	for _, serie := range seriesNamed(series, name) {
		assert.ElementsMatch(t, []string{"env:prod"}, strings.Split(serie.Tags.Join(","), ","), name)
		assert.Equal(t, mtype, serie.MType, name)
		for _, p := range serie.Points {
			assert.False(t, seconds[int64(p.Ts)], "%s: second %d sent twice", name, int64(p.Ts))
			seconds[int64(p.Ts)] = true
			sum += p.Value
		}
	}
	return sum
}

// mergedSketchCount checks that sketches have the filtered tags and each second once, and counts their samples.
func mergedSketchCount(t *testing.T, sketches []*metrics.SketchSeries) int64 {
	t.Helper()
	var count int64
	seconds := map[int64]bool{}
	for _, sketch := range sketches {
		assert.ElementsMatch(t, []string{"env:prod"}, strings.Split(sketch.Tags.Join(","), ","), sketch.Name)
		for _, p := range sketch.Points {
			assert.False(t, seconds[p.Ts], "%s: second %d sent twice", sketch.Name, p.Ts)
			seconds[p.Ts] = true
			count += p.Sketch.Basic.Cnt
		}
	}
	return count
}

func TestTagFilterListMergesAcrossCheckInstances(t *testing.T) {
	for name, settings := range map[string]map[string]any{
		"rules apply everywhere": {"metric_tag_filterlist_adp_only": false},
		"rules apply with ADP":   {"data_plane.enabled": true},
	} {
		t.Run(name, func(t *testing.T) {
			demux, s := startTagFilterDemuxWithSettings(t, settings, "openmetrics:pod-a", "openmetrics:pod-b")
			defer demux.Stop()

			submitPodMetrics(demux, "openmetrics:pod-a", "a", 1)
			submitPodMetrics(demux, "openmetrics:pod-b", "b", 2)
			waitForCheckItems(t, demux)
			demux.ForceFlushToSerializer(time.Now().Add(5*time.Second), true, false)

			assert.Equal(t, int64(2), mergedSketchCount(t, sketchesNamed(s.sketches, "dist.metric")), "one series for both pods")

			for name, mtype := range map[string]metrics.APIMetricType{"count.metric": metrics.APIRateType, "countc.metric": metrics.APICountType} {
				assert.Equal(t, 3.0, mergedSeriesTotal(t, s.series, name, mtype), name)
			}

			assert.Len(t, seriesNamed(s.series, "other.metric"), 2, "metrics without a rule keep one series per pod")
		})
	}
}

func TestTagFilterListStopSendsHeldPoints(t *testing.T) {
	// The stop flush is forced with dogstatsd_flush_incomplete_buckets, and isn't by default: both send what's held.
	for _, flushIncompleteBuckets := range []bool{false, true} {
		t.Run(fmt.Sprintf("dogstatsd_flush_incomplete_buckets=%v", flushIncompleteBuckets), func(t *testing.T) {
			demux, s := startTagFilterDemux(t, "openmetrics:pod-a")
			configmock.New(t).SetInTest("dogstatsd_flush_incomplete_buckets", flushIncompleteBuckets)

			beforeCommit := time.Now()
			submitPodMetrics(demux, "openmetrics:pod-a", "a", 1)
			waitForCheckItems(t, demux)
			// A flush with a cutoff before the commit holds the filtered points.
			demux.ForceFlushToSerializer(beforeCommit, true, false)
			require.Empty(t, sketchesNamed(s.sketches, "dist.metric"))
			require.Empty(t, seriesNamed(s.series, "count.metric"))

			demux.Stop()
			assert.Len(t, sketchesNamed(s.sketches, "dist.metric"), 1)
			assert.Len(t, seriesNamed(s.series, "count.metric"), 1)
		})
	}
}

func TestTagFilterListAgentCheckSendsHeldPoints(t *testing.T) {
	demux, _ := startTagFilterDemux(t, "openmetrics:pod-a", "openmetrics:pod-b")
	defer demux.Stop()

	// agent check reads the aggregator right after the check runs: what the merger holds is included.
	submitPodMetrics(demux, "openmetrics:pod-a", "a", 1)
	submitPodMetrics(demux, "openmetrics:pod-b", "b", 2)
	waitForCheckItems(t, demux)
	series, sketches := demux.aggregator.GetSeriesAndSketches(time.Now())

	assert.Equal(t, 3.0, mergedSeriesTotal(t, series, "count.metric", metrics.APIRateType))
	var dists []*metrics.SketchSeries
	for _, sketch := range sketches {
		if sketch.Name == "dist.metric" {
			dists = append(dists, sketch)
		}
	}
	assert.Equal(t, int64(2), mergedSketchCount(t, dists))
}

// TestTagFilterListMergesThroughCheckSenders submits as checks do, through their senders, from two check instances
// whose metrics filter to the same series.
func TestTagFilterListMergesThroughCheckSenders(t *testing.T) {
	demux, s := startTagFilterDemux(t)
	defer demux.Stop()

	type sent struct{ count, mono float64 }
	runs := map[checkid.ID][]sent{
		"openmetrics:pod-a": {{count: 1, mono: 10}, {count: 2, mono: 15}},
		"openmetrics:pod-b": {{count: 3, mono: 1000}, {count: 4, mono: 1002}},
	}
	for id, checkRuns := range runs {
		sender, err := demux.GetSender(id)
		require.NoError(t, err)
		tags := []string{"env:prod", "pod:" + string(id)}
		for _, run := range checkRuns {
			sender.Distribution("dist.metric", run.count, "", tags)
			sender.Counter("count.metric", run.count, "", tags)
			sender.Count("countc.metric", run.count, "", tags)
			sender.MonotonicCount("mono.metric", run.mono, "", tags)
			sender.Gauge("other.metric", 1, "", tags)
			sender.Commit()
		}
	}
	waitForCheckItems(t, demux)
	demux.ForceFlushToSerializer(time.Now().Add(5*time.Second), true, false)

	assert.Equal(t, 1+2+3+4.0, mergedSeriesTotal(t, s.series, "count.metric", metrics.APIRateType))
	assert.Equal(t, 1+2+3+4.0, mergedSeriesTotal(t, s.series, "countc.metric", metrics.APICountType))
	assert.Equal(t, (15-10)+(1002-1000.0), mergedSeriesTotal(t, s.series, "mono.metric", metrics.APICountType), "each instance's own increase, summed")

	assert.Equal(t, int64(4), mergedSketchCount(t, sketchesNamed(s.sketches, "dist.metric")))

	others := map[string]bool{}
	for _, serie := range seriesNamed(s.series, "other.metric") {
		others[serie.Tags.Join(",")] = true
	}
	assert.Len(t, others, 2, "metrics without a rule keep one series per instance")
}
