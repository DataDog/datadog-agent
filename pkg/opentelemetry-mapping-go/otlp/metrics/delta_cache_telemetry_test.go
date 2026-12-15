// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package metrics

import (
	"context"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/component/componenttest"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/pmetric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.uber.org/zap"

	"github.com/DataDog/datadog-agent/pkg/opentelemetry-mapping-go/otlp/attributes"
)

var (
	deltaCacheStart = pcommon.Timestamp(1_000_000_000)
	deltaCacheStep  = pcommon.Timestamp(10_000_000_000)
)

// cumulativeSums returns one cumulative monotonic sum per value, tagged series:<index>.
func cumulativeSums(ts pcommon.Timestamp, values ...int64) pmetric.Metrics {
	md := pmetric.NewMetrics()
	ms := md.ResourceMetrics().AppendEmpty().ScopeMetrics().AppendEmpty().Metrics()
	for i, v := range values {
		m := ms.AppendEmpty()
		m.SetName("test.cumulative")
		sum := m.SetEmptySum()
		sum.SetIsMonotonic(true)
		sum.SetAggregationTemporality(pmetric.AggregationTemporalityCumulative)
		dp := sum.DataPoints().AppendEmpty()
		dp.Attributes().PutInt("series", int64(i))
		dp.SetStartTimestamp(deltaCacheStart)
		dp.SetTimestamp(ts)
		dp.SetIntValue(v)
	}
	return md
}

func newTelemetry(t *testing.T) *componenttest.Telemetry {
	t.Helper()
	tel := componenttest.NewTelemetry()
	t.Cleanup(func() { require.NoError(t, tel.Shutdown(context.Background())) })
	return tel
}

// newTelemetryTranslator returns a translator reporting its telemetry to tel.
func newTelemetryTranslator(t *testing.T, tel *componenttest.Telemetry) Provider {
	t.Helper()
	set := tel.NewTelemetrySettings()
	attributesTranslator, err := attributes.NewTranslator(set)
	require.NoError(t, err)
	tr, err := NewDefaultTranslator(set, attributesTranslator)
	require.NoError(t, err)
	return tr
}

// entriesValue reads the entries metric, keeping trs alive: its callback holds their caches weakly.
func entriesValue(t *testing.T, tel *componenttest.Telemetry, trs ...Provider) int64 {
	t.Helper()
	m, err := tel.GetMetric(deltaCacheEntriesMetricName)
	require.NoError(t, err)
	assert.Equal(t, "{entry}", m.Unit)
	sum, ok := m.Data.(metricdata.Sum[int64])
	require.True(t, ok, "%s is a %T", deltaCacheEntriesMetricName, m.Data)
	assert.False(t, sum.IsMonotonic)
	require.Len(t, sum.DataPoints, 1)
	runtime.KeepAlive(trs)
	return sum.DataPoints[0].Value
}

func TestDeltaCacheEntries(t *testing.T) {
	tel := newTelemetry(t)
	tr := newTelemetryTranslator(t, tel)
	for round := 0; round < 2; round++ {
		ts := deltaCacheStart + pcommon.Timestamp(round+1)*deltaCacheStep
		_, err := tr.MapMetrics(context.Background(), cumulativeSums(ts, 1, 2, 3), &mockFullConsumer{}, nil)
		require.NoError(t, err)
	}

	// One entry per series: the second round updates them in place.
	assert.EqualValues(t, 3, entriesValue(t, tel, tr))
}

func TestDeltaCacheEntriesAddUpAcrossTranslators(t *testing.T) {
	// Two translators on one MeterProvider, as two exporters can share one in a Collector.
	tel := newTelemetry(t)
	var trs []Provider
	for _, values := range [][]int64{{1, 2, 3}, {4, 5}} {
		tr := newTelemetryTranslator(t, tel)
		_, err := tr.MapMetrics(context.Background(), cumulativeSums(deltaCacheStart+deltaCacheStep, values...), &mockFullConsumer{}, nil)
		require.NoError(t, err)
		trs = append(trs, tr)
	}

	assert.EqualValues(t, 5, entriesValue(t, tel, trs...))
}

func TestDeltaCacheEntriesStopWhenTranslatorDropped(t *testing.T) {
	tel := newTelemetry(t)
	func() {
		tr := newTelemetryTranslator(t, tel)
		_, err := tr.MapMetrics(context.Background(), cumulativeSums(deltaCacheStart+deltaCacheStep, 1, 2, 3), &mockFullConsumer{}, nil)
		require.NoError(t, err)
		require.EqualValues(t, 3, entriesValue(t, tel, tr))
	}()

	// The callback holds the cache weakly, so collecting the dropped translator ends its series.
	runtime.GC()
	_, err := tel.GetMetric(deltaCacheEntriesMetricName)
	assert.Error(t, err, "a dropped translator's entries are still reported")
}

func TestNewDefaultTranslatorWithoutMeterProvider(t *testing.T) {
	attributesTranslator, err := attributes.NewTranslator(componenttest.NewNopTelemetrySettings())
	require.NoError(t, err)
	_, err = NewDefaultTranslator(component.TelemetrySettings{Logger: zap.NewNop()}, attributesTranslator)
	assert.NoError(t, err)
}
