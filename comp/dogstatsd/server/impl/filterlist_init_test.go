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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx"

	demultiplexer "github.com/DataDog/datadog-agent/comp/aggregator/demultiplexer/def"
	demultiplexerimpl "github.com/DataDog/datadog-agent/comp/aggregator/demultiplexer/impl"
	configComponent "github.com/DataDog/datadog-agent/comp/core/config"
	"github.com/DataDog/datadog-agent/comp/core/hostname/hostnameimpl"
	hostnameinterface "github.com/DataDog/datadog-agent/comp/core/hostname/hostnameinterface/def"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	telemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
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
	logscompression "github.com/DataDog/datadog-agent/comp/serializer/logscompression/fx-mock"
	metricscompression "github.com/DataDog/datadog-agent/comp/serializer/metricscompression/fx-mock"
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

	err := s.start(t.Context())
	require.NoError(t, err)
	defer s.stop(t.Context()) //nolint:errcheck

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

// TestDogStatsDListenerFilterListWithPrefixExceptions verifies that the real
// DogStatsD UDP listener + FilterList defers histograms/timings whose prefix
// rules have matching aggregate exceptions while still early-dropping exact
// base-name entries, unexcepted prefixes, and blocked gauges/distributions.
func TestDogStatsDListenerFilterListWithPrefixExceptions(t *testing.T) {
	cfg := map[string]interface{}{
		"dogstatsd_port":    listeners.RandomPortName,
		"metric_filterlist": []string{"exact.blocked_histo"},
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
	require.NoError(t, s.start(context.Background()))
	defer s.stop(context.Background()) //nolint:errcheck

	conn, err := net.Dial("udp", s.UDPLocalAddr())
	require.NoError(t, err)
	defer conn.Close()

	// Send everything in one datagram so a single worker parses and flushes
	// the entire batch before the sentinel reaches the demultiplexer.
	payload := strings.Join([]string{
		// Deferred to TimeSampler (except_prefix / except_exact / shorter than prefix):
		"custom.histogram:21|h",
		"custom.timing:21|ms",
		"custom.partial:21|h",
		"dan.histogram:21|h",
		// Early-dropped in listener (exact base name / unexcepted prefix):
		"exact.blocked_histo:21|h",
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

	// Exactly 7 samples should pass the listener (4 deferred histograms/timings + 2 excepted + 1 sentinel).
	samples, _ := deps.Demultiplexer.WaitForNumberOfSamples(7, 0, 5*time.Second)
	gotNames := make([]string, 0, len(samples))
	for _, sample := range samples {
		gotNames = append(gotNames, sample.Name)
	}
	assert.ElementsMatch(t, []string{
		"custom.histogram",
		"custom.timing",
		"custom.partial",
		"dan.histogram",
		"custom.histogram.gauge",
		"custom.histogram.dist",
		"other.sentinel",
	}, gotNames)
}
