// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build test

package serverimpl

import (
	"context"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx"

	demultiplexer "github.com/DataDog/datadog-agent/comp/aggregator/demultiplexer/def"
	demultiplexerimpl "github.com/DataDog/datadog-agent/comp/aggregator/demultiplexer/impl"
	configComponent "github.com/DataDog/datadog-agent/comp/core/config"
	"github.com/DataDog/datadog-agent/comp/core/hostname/hostnameimpl"
	"github.com/DataDog/datadog-agent/comp/core/hostname/hostnameinterface/def"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	taggernoop "github.com/DataDog/datadog-agent/comp/core/tagger/impl-noop"
	"github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	mocktelemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/mock"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	workloadmetafxmock "github.com/DataDog/datadog-agent/comp/core/workloadmeta/fx-mock"
	"github.com/DataDog/datadog-agent/comp/dogstatsd/listeners"
	pidmap "github.com/DataDog/datadog-agent/comp/dogstatsd/pidmap/def"
	pidmapfx "github.com/DataDog/datadog-agent/comp/dogstatsd/pidmap/fx"
	replay "github.com/DataDog/datadog-agent/comp/dogstatsd/replay/def"
	replaymock "github.com/DataDog/datadog-agent/comp/dogstatsd/replay/fx-mock"
	serverdebug "github.com/DataDog/datadog-agent/comp/dogstatsd/serverDebug/def"
	serverdebugmock "github.com/DataDog/datadog-agent/comp/dogstatsd/serverDebug/mock"
	filterlistimpl "github.com/DataDog/datadog-agent/comp/filterlist/impl"
	defaultforwarderdef "github.com/DataDog/datadog-agent/comp/forwarder/defaultforwarder/def"
	defaultforwardernoop "github.com/DataDog/datadog-agent/comp/forwarder/defaultforwarder/noop-impl"
	eventplatform "github.com/DataDog/datadog-agent/comp/forwarder/eventplatform/def"
	eventplatformimpl "github.com/DataDog/datadog-agent/comp/forwarder/eventplatform/impl"
	haagentmock "github.com/DataDog/datadog-agent/comp/haagent/mock"
	logscompression "github.com/DataDog/datadog-agent/comp/serializer/logscompression/fx-mock"
	metricscompressiondef "github.com/DataDog/datadog-agent/comp/serializer/metricscompression/def"
	metricscompression "github.com/DataDog/datadog-agent/comp/serializer/metricscompression/fx-mock"
	"github.com/DataDog/datadog-agent/pkg/aggregator"
	"github.com/DataDog/datadog-agent/pkg/metrics"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
	"github.com/DataDog/datadog-agent/pkg/util/option"
)

// depsWithoutFilterList is like depsWithoutServer but without the FilterList field,
// so we can inject a real filterlist implementation manually.
type depsWithoutFilterList struct {
	fx.In

	Config        configComponent.Component
	Log           log.Component
	Demultiplexer demultiplexer.FakeSamplerMock
	Replay        replay.Component
	PidMap        pidmap.Component
	Debug         serverdebug.Component
	WMeta         option.Option[workloadmeta.Component]
	Telemetry     telemetry.Component
	Hostname      hostnameinterface.Component
}

func TestWorkerFilterListInitializedFromLocalConfig(t *testing.T) {
	cfg := map[string]interface{}{
		"dogstatsd_port":    listeners.RandomPortName,
		"metric_filterlist": []string{"filtered.metric"},
		"metric_filterlist_prefix": []map[string]interface{}{
			{"prefix": "filtered.prefix."},
		},
	}

	deps := fxutil.Test[depsWithoutFilterList](t, fx.Options(
		fx.Provide(func() log.Component { return logmock.New(t) }),
		fx.Provide(func() configComponent.Component { return configComponent.NewMockWithOverrides(t, cfg) }),
		mocktelemetry.Module(),
		hostnameimpl.MockModule(),
		serverdebugmock.MockModule(),
		replaymock.MockModule(),
		pidmapfx.Module(),
		demultiplexerimpl.FakeSamplerMockModule(),
		workloadmetafxmock.MockModule(workloadmeta.NewParams()),
		metricscompression.MockModule(),
		logscompression.MockModule(),
	))

	fl := filterlistimpl.NewFilterList(deps.Log, deps.Config, deps.Telemetry)
	s := newServerCompat(deps.Config, deps.Log, deps.Hostname, deps.Replay, deps.Debug, false, deps.Demultiplexer, deps.WMeta, deps.PidMap, deps.Telemetry, fl)

	err := s.start(context.TODO())
	require.NoError(t, err)
	defer s.stop(context.TODO()) //nolint:errcheck

	require.NotEmpty(t, s.workers, "server should have workers")
	for i, worker := range s.workers {
		require.NotNil(t, worker.filterList, "worker %d filterList should not be nil", i)
		assert.True(t, worker.filterList.Test("filtered.metric"),
			"worker %d should filter 'filtered.metric' from local config", i)
		assert.False(t, worker.filterList.Test("unfiltered.metric"),
			"worker %d should not filter 'unfiltered.metric'", i)
		assert.True(t, worker.filterList.Test("filtered.prefix.anything"),
			"worker %d should filter the 'filtered.prefix.' metric_filterlist_prefix entry from local config", i)
		assert.False(t, worker.filterList.Test("filtered.prefix"),
			"worker %d should not filter a name shorter than the configured prefix", i)
	}
}

type filterListIntegrationObserver struct {
	mu          sync.Mutex
	seriesNames map[string]struct{}
	distNames   map[string]struct{}
	sentinelCh  chan struct{}
	sentinel    string
}

func newFilterListIntegrationObserver(sentinel string) *filterListIntegrationObserver {
	return &filterListIntegrationObserver{
		seriesNames: make(map[string]struct{}),
		distNames:   make(map[string]struct{}),
		sentinelCh:  make(chan struct{}, 1),
		sentinel:    sentinel,
	}
}

func (o *filterListIntegrationObserver) ObserveFinalDogStatsDSerie(serie *metrics.Serie) {
	o.mu.Lock()
	o.seriesNames[serie.Name] = struct{}{}
	o.mu.Unlock()
}

func (o *filterListIntegrationObserver) WantsDogStatsDMetric(string) bool { return true }

func (o *filterListIntegrationObserver) ObserveDogStatsDSample(sample *metrics.MetricSample, _ float64, ctx aggregator.DogStatsDLookbackContext) {
	o.mu.Lock()
	if sample.Mtype == metrics.DistributionType {
		o.distNames[ctx.Name] = struct{}{}
	}
	o.mu.Unlock()
	if ctx.Name == o.sentinel {
		select {
		case o.sentinelCh <- struct{}{}:
		default:
		}
	}
}

func (o *filterListIntegrationObserver) FlushDogStatsDBuckets(float64, bool) {}
func (o *filterListIntegrationObserver) AppendDogStatsDNoAggSerie(*metrics.Serie) {
}

// TestMetricFilterListTwoStageDogStatsDPipeline exercises the full in-process
// DogStatsD UDP listener -> enrichMetricSample -> AgentDemultiplexer/TimeSampler
// -> post-aggregation filter pipeline with a real FilterList.
func TestMetricFilterListTwoStageDogStatsDPipeline(t *testing.T) {
	cfg := map[string]interface{}{
		"dogstatsd_port":        listeners.RandomPortName,
		"histogram_aggregates":  []string{"avg", "max", "count"},
		"histogram_percentiles": []string{"0.95"},
		"metric_filterlist":     []string{"exact.blocked_histo"},
		"metric_filterlist_prefix": []map[string]interface{}{
			{
				"prefix":        "custom.",
				"except_prefix": []string{"custom.histogram.", "custom.timing."},
				"except_exact":  []string{"custom.partial.avg"},
			},
			{
				"prefix": "dan.histogram.",
			},
		},
	}

	type integrationDeps struct {
		fx.In

		Config             configComponent.Component
		Log                log.Component
		Replay             replay.Component
		PidMap             pidmap.Component
		Debug              serverdebug.Component
		WMeta              option.Option[workloadmeta.Component]
		Telemetry          telemetry.Component
		Hostname           hostnameinterface.Component
		MetricsCompression metricscompressiondef.Component
	}

	deps := fxutil.Test[integrationDeps](t, fx.Options(
		fx.Provide(func() log.Component { return logmock.New(t) }),
		fx.Provide(func() configComponent.Component { return configComponent.NewMockWithOverrides(t, cfg) }),
		mocktelemetry.Module(),
		hostnameimpl.MockModule(),
		serverdebugmock.MockModule(),
		replaymock.MockModule(),
		pidmapfx.Module(),
		workloadmetafxmock.MockModule(workloadmeta.NewParams()),
		metricscompression.MockModule(),
		logscompression.MockModule(),
	))

	fl := filterlistimpl.NewFilterList(deps.Log, deps.Config, deps.Telemetry)
	obs := newFilterListIntegrationObserver("other.sentinel")

	opts := aggregator.DefaultAgentDemultiplexerOptions()
	opts.FlushInterval = time.Hour
	opts.DontStartForwarders = true
	opts.FinalDogStatsDSerieObservers = []aggregator.FinalDogStatsDSerieObserver{obs}
	opts.DogStatsDLookback = obs

	sharedForwarder := defaultforwardernoop.NewComponent()
	orchestratorForwarder := option.New[defaultforwarderdef.Forwarder](defaultforwardernoop.NewComponent())
	eventPlatformForwarder := option.NewPtr[eventplatform.Forwarder](eventplatformimpl.NewNoopEventPlatformForwarder(deps.Hostname))
	demux := aggregator.InitAndStartAgentDemultiplexer(
		deps.Log,
		sharedForwarder,
		&orchestratorForwarder,
		opts,
		eventPlatformForwarder,
		haagentmock.NewMockHaAgent(),
		deps.MetricsCompression,
		taggernoop.NewComponent(),
		fl,
		"test-host",
	)
	defer demux.Stop()

	s := newServerCompat(deps.Config, deps.Log, deps.Hostname, deps.Replay, deps.Debug, false, demux, deps.WMeta, deps.PidMap, deps.Telemetry, fl)
	require.NoError(t, s.start(context.Background()))
	defer s.stop(context.Background()) //nolint:errcheck

	conn, err := net.Dial("udp", s.UDPLocalAddr())
	require.NoError(t, err)
	defer conn.Close()

	// Send everything in one datagram so a single worker parses and enqueues
	// the entire batch before the sentinel reaches TimeSampler.
	payload := strings.Join([]string{
		// Excepted by except_prefix ("custom.histogram.", "custom.timing."):
		"custom.histogram:21|h",
		"custom.timing:21|ms",
		// Only .avg excepted by except_exact ("custom.partial.avg"):
		"custom.partial:21|h",
		// Blocked by prefix ("dan.histogram.") post-aggregation:
		"dan.histogram:21|h",
		// Blocked by exact base-name entry in metric_filterlist:
		"exact.blocked_histo:21|h",
		// Blocked by prefix ("custom.") with no exception:
		"custom.blocked_histo:21|h",
		// Stored under their own name; do not match "custom.histogram." so blocked in listener:
		"custom.histogram:21|g",
		"custom.histogram:21|d",
		// Stored under excepted names; allowed through listener:
		"custom.histogram.gauge:21|g",
		"custom.histogram.dist:21|d",
		// Sentinel (last in datagram):
		"other.sentinel:1|g",
	}, "\n")

	_, err = conn.Write([]byte(payload))
	require.NoError(t, err)

	select {
	case <-obs.sentinelCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for DogStatsD metrics to reach TimeSampler")
	}

	demux.ForceFlushToSerializer(time.Now().Add(time.Minute), true, false)

	obs.mu.Lock()
	defer obs.mu.Unlock()

	expectedSeries := []string{
		"custom.histogram.avg",
		"custom.histogram.max",
		"custom.histogram.count",
		"custom.histogram.95percentile",
		"custom.timing.avg",
		"custom.timing.max",
		"custom.timing.count",
		"custom.timing.95percentile",
		"custom.partial.avg",
		"custom.histogram.gauge",
		"other.sentinel",
	}
	for _, name := range expectedSeries {
		assert.Contains(t, obs.seriesNames, name, "expected series %q to be emitted", name)
	}

	blockedSeries := []string{
		"custom.partial.max",
		"custom.partial.count",
		"custom.partial.95percentile",
		"dan.histogram.avg",
		"dan.histogram.max",
		"dan.histogram.count",
		"dan.histogram.95percentile",
		"exact.blocked_histo.avg",
		"exact.blocked_histo.max",
		"exact.blocked_histo.count",
		"exact.blocked_histo.95percentile",
		"custom.blocked_histo.avg",
		"custom.blocked_histo.max",
		"custom.blocked_histo.count",
		"custom.blocked_histo.95percentile",
		"custom.histogram",
	}
	for _, name := range blockedSeries {
		assert.NotContains(t, obs.seriesNames, name, "expected series %q to be filtered out", name)
	}

	assert.Contains(t, obs.distNames, "custom.histogram.dist", "excepted distribution should pass")
	assert.NotContains(t, obs.distNames, "custom.histogram", "blocked distribution should be dropped by listener")
}
