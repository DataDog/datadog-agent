// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package collectorcontribimpl

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/component/componenttest"
	"go.opentelemetry.io/collector/connector/connectortest"
	"go.opentelemetry.io/collector/consumer"
	"go.opentelemetry.io/collector/consumer/consumertest"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/pmetric"
	"go.opentelemetry.io/collector/processor/processortest"
)

// TestForwardToDeltaAndCumulativeBackends exercises the configuration that
// sends the same metrics to Datadog (delta) and to a cumulative backend such as
// Prometheus:
//
//	metrics:            receivers -> shared processors -> forward/metrics
//	metrics/datadog:    forward/metrics -> datadog exporter
//	metrics/prometheus: forward/metrics -> delta_to_cumulative -> otlp_http exporter
//
// It uses the factories that DDOT registers, so it fails if either component
// is removed from the manifest.
func TestForwardToDeltaAndCumulativeBackends(t *testing.T) {
	ctx := context.Background()
	factories, err := components()
	require.NoError(t, err)

	forwardType := component.MustNewType("forward")
	forwardFactory, ok := factories.Connectors[forwardType]
	require.True(t, ok, "forward connector is not registered")
	d2cType := component.MustNewType("delta_to_cumulative")
	d2cFactory, ok := factories.Processors[d2cType]
	require.True(t, ok, "delta_to_cumulative processor is not registered")

	datadogSink := new(consumertest.MetricsSink)
	prometheusSink := new(consumertest.MetricsSink)

	d2c, err := d2cFactory.CreateMetrics(ctx, processortest.NewNopSettings(d2cType), d2cFactory.CreateDefaultConfig(), prometheusSink)
	require.NoError(t, err)
	require.NoError(t, d2c.Start(ctx, componenttest.NewNopHost()))
	t.Cleanup(func() { assert.NoError(t, d2c.Shutdown(ctx)) })

	// The pipeline graph fans out a connector's output to every pipeline that
	// lists it as a receiver, cloning the data for each one.
	fanout, err := consumer.NewMetrics(func(ctx context.Context, md pmetric.Metrics) error {
		ddCopy := pmetric.NewMetrics()
		md.CopyTo(ddCopy)
		if err := datadogSink.ConsumeMetrics(ctx, ddCopy); err != nil {
			return err
		}
		promCopy := pmetric.NewMetrics()
		md.CopyTo(promCopy)
		return d2c.ConsumeMetrics(ctx, promCopy)
	})
	require.NoError(t, err)

	forward, err := forwardFactory.CreateMetricsToMetrics(ctx, connectortest.NewNopSettings(forwardType), forwardFactory.CreateDefaultConfig(), fanout)
	require.NoError(t, err)
	require.NoError(t, forward.Start(ctx, componenttest.NewNopHost()))
	t.Cleanup(func() { assert.NoError(t, forward.Shutdown(ctx)) })

	// An SDK exporting delta temporality sends three consecutive deltas.
	start := time.Unix(1_700_000_000, 0)
	deltas := []int64{3, 4, 5}
	for i, v := range deltas {
		require.NoError(t, forward.ConsumeMetrics(ctx, deltaSum(start.Add(time.Duration(i)*10*time.Second), 10*time.Second, v)))
	}

	// Datadog branch: untouched delta points.
	ddPoints := sumPoints(t, datadogSink.AllMetrics())
	require.Len(t, ddPoints, len(deltas))
	for i, p := range ddPoints {
		assert.Equal(t, pmetric.AggregationTemporalityDelta, p.temporality)
		assert.Equal(t, deltas[i], p.value)
	}

	// Prometheus branch: running totals with cumulative temporality.
	promPoints := sumPoints(t, prometheusSink.AllMetrics())
	require.Len(t, promPoints, len(deltas))
	var total int64
	for i, p := range promPoints {
		total += deltas[i]
		assert.Equal(t, pmetric.AggregationTemporalityCumulative, p.temporality)
		assert.Equal(t, total, p.value)
	}
}

func deltaSum(start time.Time, interval time.Duration, value int64) pmetric.Metrics {
	md := pmetric.NewMetrics()
	rm := md.ResourceMetrics().AppendEmpty()
	rm.Resource().Attributes().PutStr("service.name", "checkout")
	m := rm.ScopeMetrics().AppendEmpty().Metrics().AppendEmpty()
	m.SetName("http.server.request.count")
	sum := m.SetEmptySum()
	sum.SetIsMonotonic(true)
	sum.SetAggregationTemporality(pmetric.AggregationTemporalityDelta)
	dp := sum.DataPoints().AppendEmpty()
	dp.SetStartTimestamp(pcommon.NewTimestampFromTime(start))
	dp.SetTimestamp(pcommon.NewTimestampFromTime(start.Add(interval)))
	dp.SetIntValue(value)
	return md
}

type sumPoint struct {
	temporality pmetric.AggregationTemporality
	value       int64
}

func sumPoints(t *testing.T, batches []pmetric.Metrics) []sumPoint {
	t.Helper()
	var points []sumPoint
	for _, md := range batches {
		rms := md.ResourceMetrics()
		for i := 0; i < rms.Len(); i++ {
			sms := rms.At(i).ScopeMetrics()
			for j := 0; j < sms.Len(); j++ {
				ms := sms.At(j).Metrics()
				for k := 0; k < ms.Len(); k++ {
					m := ms.At(k)
					require.Equal(t, pmetric.MetricTypeSum, m.Type())
					dps := m.Sum().DataPoints()
					for l := 0; l < dps.Len(); l++ {
						points = append(points, sumPoint{temporality: m.Sum().AggregationTemporality(), value: dps.At(l).IntValue()})
					}
				}
			}
		}
	}
	return points
}
