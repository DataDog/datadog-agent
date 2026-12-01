// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build (test || functionaltests || stresstests) && !serverless

package telemetryimpl

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	telemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
)

func TestCounterInitializer(t *testing.T) {
	telemetry := fxutil.Test[telemetry.Mock](t, MockModule())

	counter := telemetry.NewCounter("subsystem", "test", []string{"check_name", "state"}, "help docs")

	// Set some values and ensure that we have those counters
	counter.InitializeToZero("mycheck", "mystate")

	startMetrics, err := telemetry.GetRegistry().Gather()
	require.NoError(t, err)

	require.Equal(t, len(startMetrics), 1)

	metrics, err := telemetry.GetCountMetric("subsystem", "test")
	assert.NoError(t, err)
	require.Len(t, metrics, 1)

	metricLabels := metrics[0].Tags()
	assert.Equal(t, metricLabels["check_name"], "mycheck")
	assert.Equal(t, metricLabels["state"], "mystate")

	assert.Equal(t, metrics[0].Value(), 0.0)
}

func TestGetCounterValue(t *testing.T) {
	telemetry := fxutil.Test[telemetry.Mock](t, MockModule())

	counter := telemetry.NewCounter("subsystem", "test", []string{"state"}, "help docs")
	assert.Equal(t, counter.WithValues("ok").Get(), 0.0)
	assert.Equal(t, counter.WithValues("error").Get(), 0.0)

	counter.Inc("ok")
	assert.Equal(t, counter.WithValues("ok").Get(), 1.0)
	assert.Equal(t, counter.WithValues("error").Get(), 0.0)

	counter.Add(123, "error")
	assert.Equal(t, counter.WithValues("error").Get(), 123.0)
}

func TestGetGaugeValue(t *testing.T) {
	telemetry := fxutil.Test[telemetry.Mock](t, MockModule())

	gauge := telemetry.NewGauge("subsystem", "test", []string{"state"}, "help docs")
	assert.Equal(t, gauge.WithValues("ok").Get(), 0.0)
	assert.Equal(t, gauge.WithValues("error").Get(), 0.0)

	gauge.Inc("ok")
	assert.Equal(t, gauge.WithValues("ok").Get(), 1.0)
	assert.Equal(t, gauge.WithValues("error").Get(), 0.0)

	gauge.Add(123, "error")
	assert.Equal(t, gauge.WithValues("error").Get(), 123.0)
}

func TestGetSimpleHistogramValue(t *testing.T) {
	telemetry := fxutil.Test[telemetry.Mock](t, MockModule())

	hist := telemetry.NewSimpleHistogram("subsystem", "test", "help docs", []float64{1, 2, 3, 4})

	assert.Equal(t, 4, len(hist.Get().Buckets))

	hist.Observe(1)
	hist.Observe(1)

	hist.Observe(3)
	hist.Observe(3)
	hist.Observe(3)

	assert.Equal(t, uint64(2), hist.Get().Buckets[0].Count)
	assert.Equal(t, uint64(2), hist.Get().Buckets[1].Count)
	assert.Equal(t, uint64(5), hist.Get().Buckets[2].Count)
	assert.Equal(t, uint64(5), hist.Get().Buckets[3].Count)

	assert.Equal(t, uint64(5), hist.Get().Count)
	assert.Equal(t, float64(11), hist.Get().Sum)
}

func TestGetHistogramValue(t *testing.T) {
	telemetry := fxutil.Test[telemetry.Mock](t, MockModule())

	hist := telemetry.NewHistogram("subsystem", "test", []string{"state"}, "help docs", []float64{1, 2, 3, 4})

	assert.Equal(t, uint64(0), hist.WithValues("ok").Get().Buckets[0].Count)
	assert.Equal(t, uint64(0), hist.WithValues("ok").Get().Buckets[1].Count)
	hist.Observe(1, "ok")

	assert.Equal(t, uint64(1), hist.WithValues("ok").Get().Buckets[0].Count)
	assert.Equal(t, uint64(1), hist.WithValues("ok").Get().Buckets[1].Count)

	hist.Observe(2, "ok")
	assert.Equal(t, uint64(1), hist.WithValues("ok").Get().Buckets[0].Count)
	assert.Equal(t, uint64(2), hist.WithValues("ok").Get().Buckets[1].Count)

	assert.Equal(t, uint64(1), hist.WithTags(map[string]string{"state": "ok"}).Get().Buckets[0].Count)
	assert.Equal(t, uint64(2), hist.WithTags(map[string]string{"state": "ok"}).Get().Buckets[1].Count)
}

func TestLeadershipCounterSeries(t *testing.T) {
	tel := NewMock(t).(*telemetryImplMock)
	isLeader := false
	tel.isLeader = func() bool { return isLeader }

	counter := tel.NewCounter("test", "requests", []string{"status"}, "requests")
	tags := map[string]string{"status": "ok"}
	bound := counter.WithTags(tags)
	simple := tel.NewSimpleCounter("test", "simple_requests", "simple requests")
	check := func(want ...string) {
		t.Helper()
		text, err := tel.GatherText(telemetry.NoFilter)
		require.NoError(t, err)
		for _, line := range want {
			assert.Contains(t, text, line+"\n")
		}
	}

	counter.IncWithTags(tags)
	bound.Add(2)
	simple.Add(2)
	check(`test__requests{is_leader="false",status="ok"} 3`, `test__simple_requests{is_leader="false"} 2`)

	isLeader = true
	counter.AddWithTags(4, tags)
	bound.Inc()
	simple.Inc()
	check(`test__requests{is_leader="false",status="ok"} 3`, `test__requests{is_leader="true",status="ok"} 5`,
		`test__simple_requests{is_leader="false"} 2`, `test__simple_requests{is_leader="true"} 1`)
	assert.Equal(t, 5.0, bound.Get())
	assert.Equal(t, map[string]string{"status": "ok"}, tags)

	isLeader = false
	counter.Inc("ok")
	counter.Add(3, "ok")
	bound.Inc()
	simple.Inc()
	check(`test__requests{is_leader="false",status="ok"} 8`, `test__requests{is_leader="true",status="ok"} 5`,
		`test__simple_requests{is_leader="false"} 3`, `test__simple_requests{is_leader="true"} 1`)
	assert.Equal(t, 8.0, bound.Get())

	counter.DeleteWithTags(tags)
	text, err := tel.GatherText(telemetry.StaticMetricFilter("test__requests"))
	require.NoError(t, err)
	assert.Empty(t, text)
}

func TestLeadershipHistogramSeries(t *testing.T) {
	tel := NewMock(t).(*telemetryImplMock)
	isLeader := false
	tel.isLeader = func() bool { return isLeader }

	hist := tel.NewHistogram("test", "latency", []string{"status"}, "latency", []float64{2})
	bound := hist.WithValues("ok")
	simple := tel.NewSimpleHistogram("test", "simple_latency", "simple latency", []float64{2})

	bound.Observe(1)
	simple.Observe(1)
	isLeader = true
	hist.Observe(4, "ok")
	bound.Observe(2)
	simple.Observe(4)
	isLeader = false
	bound.Observe(5)
	simple.Observe(5)

	text, err := tel.GatherText(telemetry.NoFilter)
	require.NoError(t, err)
	for _, line := range []string{
		`test__latency_bucket{is_leader="false",status="ok",le="2"} 1`,
		`test__latency_bucket{is_leader="true",status="ok",le="2"} 1`,
		`test__latency_sum{is_leader="false",status="ok"} 6`,
		`test__latency_sum{is_leader="true",status="ok"} 6`,
		`test__latency_count{is_leader="false",status="ok"} 2`,
		`test__latency_count{is_leader="true",status="ok"} 2`,
		`test__simple_latency_bucket{is_leader="false",le="2"} 1`,
		`test__simple_latency_bucket{is_leader="true",le="2"} 0`,
		`test__simple_latency_sum{is_leader="false"} 6`,
		`test__simple_latency_sum{is_leader="true"} 4`,
		`test__simple_latency_count{is_leader="false"} 2`,
		`test__simple_latency_count{is_leader="true"} 1`,
	} {
		assert.Contains(t, text, line+"\n")
	}
	assert.Equal(t, 6.0, bound.Get().Sum)

	hist.Delete("ok")
	text, err = tel.GatherText(telemetry.StaticMetricFilter("test__latency"))
	require.NoError(t, err)
	assert.Empty(t, text)
}

func TestGoMetrics(t *testing.T) {
	// Read the default global registry
	metrics, err := registry.Gather()
	assert.NoError(t, err)

	metricNames := make(map[string]bool)
	for _, m := range metrics {
		metricNames[m.GetName()] = true
	}
	// Make sure we have one for each category at least.
	assert.Contains(t, metricNames, "go_goroutines")
	assert.Contains(t, metricNames, "go_memstats_alloc_bytes")
	assert.Contains(t, metricNames, "go_sched_goroutines_goroutines")
	assert.Contains(t, metricNames, "go_threads")
	assert.Contains(t, metricNames, "go_gc_duration_seconds")
	assert.Contains(t, metricNames, "go_cgo_go_to_c_calls_calls_total")
	assert.Contains(t, metricNames, "go_cpu_classes_gc_mark_assist_cpu_seconds_total")
	assert.Contains(t, metricNames, "go_sync_mutex_wait_total_seconds_total")
	assert.NotContains(t, metricNames, "go_godebug_non_default_behavior_execerrdot_events_total")
}

func TestCanonicalMetricHelp(t *testing.T) {
	tel := fxutil.Test[telemetry.Mock](t, MockModule())

	tests := []struct {
		name       string
		metricName string
		help       string
		create     func()
	}{
		{
			name:       "counter vec",
			metricName: "counter_vec__requests",
			help:       "counter vec help",
			create: func() {
				tel.NewCounterWithOpts("counter_vec", "requests", []string{"state"}, "counter vec help", telemetry.DefaultOptions)
			},
		},
		{
			name:       "simple counter",
			metricName: "dogstatsd_client__bytes_sent",
			help:       "simple counter help",
			create: func() {
				tel.NewSimpleCounterWithOpts("dogstatsd_client", "bytes_sent", "simple counter help", telemetry.DefaultOptions)
			},
		},
		{
			name:       "gauge vec",
			metricName: "gauge_vec_connections",
			help:       "gauge vec help",
			create: func() {
				tel.NewGaugeWithOpts("gauge_vec", "connections", []string{"state"}, "gauge vec help", telemetry.Options{NoDoubleUnderscoreSep: true})
			},
		},
		{
			name:       "simple gauge",
			metricName: "simple_gauge__queue_depth",
			help:       "simple gauge help",
			create: func() {
				tel.NewSimpleGaugeWithOpts("simple_gauge", "queue_depth", "simple gauge help", telemetry.DefaultOptions)
			},
		},
		{
			name:       "histogram vec",
			metricName: "histogram_vec__duration_seconds",
			help:       "histogram vec help",
			create: func() {
				tel.NewHistogramWithOpts("histogram_vec", "duration_seconds", []string{"state"}, "histogram vec help", []float64{1}, telemetry.DefaultOptions)
			},
		},
		{
			name:       "simple histogram",
			metricName: "simple_histogram__size_bytes",
			help:       "simple histogram help",
			create: func() {
				tel.NewSimpleHistogramWithOpts("simple_histogram", "size_bytes", "simple histogram help", []float64{1}, telemetry.DefaultOptions)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.create()

			help, found := tel.CanonicalMetricHelp(tt.metricName)
			assert.True(t, found)
			assert.Equal(t, tt.help, help)
		})
	}

	_, found := tel.CanonicalMetricHelp("missing_metric")
	assert.False(t, found)

	tel.Reset()
	_, found = tel.CanonicalMetricHelp("dogstatsd_client__bytes_sent")
	assert.False(t, found)
}

func TestCanonicalMetricHelpDoesNotLeakAcrossReset(t *testing.T) {
	stale := newTelemetry()
	live := newTelemetry()
	live.Reset()
	t.Cleanup(live.Reset)

	stale.NewSimpleCounter("stale", "metric", "stale help")
	_, found := live.CanonicalMetricHelp("stale__metric")
	require.False(t, found)
}

func TestGatherText(t *testing.T) {
	tel := fxutil.Test[telemetry.Mock](t, MockModule())

	// Create test metrics
	counter := tel.NewSimpleCounter("test_subsystem", "test_counter", "test counter help")
	counter.Inc()

	gauge := tel.NewSimpleGauge("test_subsystem", "test_gauge", "test gauge help")
	gauge.Set(42.0)

	tests := []struct {
		name           string
		filter         telemetry.MetricFilter
		expectInOutput []string
		expectNotIn    []string
		expectEmpty    bool
	}{
		{
			name:           "NoFilter includes all metrics",
			filter:         telemetry.NoFilter,
			expectInOutput: []string{"test_subsystem__test_counter", "test_subsystem__test_gauge"},
		},
		{
			name:           "StaticMetricFilter includes only specified metrics",
			filter:         telemetry.StaticMetricFilter("test_subsystem__test_counter"),
			expectInOutput: []string{"test_subsystem__test_counter"},
			expectNotIn:    []string{"test_subsystem__test_gauge"},
		},
		{
			name:           "StaticMetricFilter with multiple metrics",
			filter:         telemetry.StaticMetricFilter("test_subsystem__test_counter", "test_subsystem__test_gauge"),
			expectInOutput: []string{"test_subsystem__test_counter", "test_subsystem__test_gauge"},
		},
		{
			name:        "Filter returns empty when no metrics match",
			filter:      telemetry.StaticMetricFilter("nonexistent_metric"),
			expectEmpty: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			output, err := tel.GatherText(tt.filter)
			require.NoError(t, err)

			if tt.expectEmpty {
				assert.Empty(t, output)
				return
			}

			require.NotEmpty(t, output)

			for _, expected := range tt.expectInOutput {
				assert.Contains(t, output, expected)
			}

			for _, notExpected := range tt.expectNotIn {
				assert.NotContains(t, output, notExpected)
			}
		})
	}
}

func TestGatherFilters(t *testing.T) {
	tel := fxutil.Test[telemetry.Mock](t, MockModule())

	counter := tel.NewSimpleCounter("test_subsystem", "test_counter", "test counter help")
	counter.Inc()

	gauge := tel.NewSimpleGauge("test_subsystem", "test_gauge", "test gauge help")
	gauge.Set(42.0)

	names := func(mfs []*telemetry.MetricFamily) []string {
		out := make([]string, 0, len(mfs))
		for _, mf := range mfs {
			out = append(out, mf.GetName())
		}
		return out
	}

	mfs, err := tel.Gather(telemetry.StaticMetricFilter("test_subsystem__test_counter"))
	require.NoError(t, err)
	assert.Equal(t, []string{"test_subsystem__test_counter"}, names(mfs))

	mfs, err = tel.Gather(telemetry.StaticMetricFilter("nonexistent_metric"))
	require.NoError(t, err)
	assert.Empty(t, mfs)

	mfs, err = tel.Gather(telemetry.NoFilter)
	require.NoError(t, err)
	assert.Subset(t, names(mfs), []string{"test_subsystem__test_counter", "test_subsystem__test_gauge"})
}
