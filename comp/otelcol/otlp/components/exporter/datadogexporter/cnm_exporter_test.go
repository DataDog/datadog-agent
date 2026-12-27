// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package datadogexporter

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/component/componenttest"
	"go.opentelemetry.io/collector/consumer"
	"go.opentelemetry.io/collector/exporter/exportertest"
	"go.opentelemetry.io/collector/pdata/pmetric"

	datadogconfig "github.com/DataDog/datadog-agent/comp/otelcol/otlp/components/datadogconfig"
	"github.com/DataDog/datadog-agent/comp/otelcol/otlp/components/exporter/datadogexporter/internal/cnm"
)

type recordingSubmitter struct {
	calls    int
	payloads [][]byte
}

func (r *recordingSubmitter) SubmitConnections(payloads [][]byte, _ http.Header) error {
	r.calls++
	r.payloads = append(r.payloads, payloads...)
	return nil
}

// sinkExporter records the metrics that reach the regular metrics path.
type sinkExporter struct {
	component.StartFunc
	component.ShutdownFunc
	got []pmetric.Metrics
}

func (s *sinkExporter) Capabilities() consumer.Capabilities { return consumer.Capabilities{} }

func (s *sinkExporter) ConsumeMetrics(_ context.Context, md pmetric.Metrics) error {
	s.got = append(s.got, md)
	return nil
}

func newTestCNMExporter(t *testing.T, sub cnm.Submitter) (*cnmMetricsExporter, *sinkExporter) {
	t.Helper()
	sink := &sinkExporter{}
	exp, err := newCNMMetricsExporter(sink, cnm.Settings{
		Interval:           time.Hour,
		MaxConnsPerMessage: 600,
		Hostname:           func(context.Context) (string, error) { return "test-host", nil },
		Submitter:          sub,
	})
	require.NoError(t, err)
	return exp, sink
}

func addSum(ms pmetric.MetricSlice, name string, attrs map[string]any) {
	m := ms.AppendEmpty()
	m.SetName(name)
	s := m.SetEmptySum()
	s.SetAggregationTemporality(pmetric.AggregationTemporalityDelta)
	dp := s.DataPoints().AppendEmpty()
	dp.SetDoubleValue(100)
	_ = dp.Attributes().FromRaw(attrs)
}

func obiFlowAttrs() map[string]any {
	return map[string]any{
		"obi.ip": "10.0.0.1", "transport": "UDP", "direction": "request",
		"src.address": "10.0.0.1", "src.port": 40000, "dst.address": "10.0.0.2", "dst.port": 80,
	}
}

func TestCNMExporterDivertsOBIMetrics(t *testing.T) {
	sub := &recordingSubmitter{}
	exp, sink := newTestCNMExporter(t, sub)
	require.NoError(t, exp.Start(context.Background(), componenttest.NewNopHost()))

	md := pmetric.NewMetrics()
	ms := md.ResourceMetrics().AppendEmpty().ScopeMetrics().AppendEmpty().Metrics()
	addSum(ms, "obi.network.flow.bytes", obiFlowAttrs())
	addSum(ms, "http.server.request.duration", map[string]any{"http.route": "/"})
	require.NoError(t, exp.ConsumeMetrics(context.Background(), md))

	require.Len(t, sink.got, 1)
	rest := sink.got[0].ResourceMetrics().At(0).ScopeMetrics().At(0).Metrics()
	require.Equal(t, 1, rest.Len())
	assert.Equal(t, "http.server.request.duration", rest.At(0).Name())

	// Shutdown submits the diverted flow as a CNM snapshot.
	require.NoError(t, exp.Shutdown(context.Background()))
	assert.Equal(t, 1, sub.calls)
	assert.True(t, exp.Capabilities().MutatesData)
}

func TestCNMExporterSkipsRegularPathWhenOnlyOBIMetrics(t *testing.T) {
	exp, sink := newTestCNMExporter(t, &recordingSubmitter{})
	md := pmetric.NewMetrics()
	ms := md.ResourceMetrics().AppendEmpty().ScopeMetrics().AppendEmpty().Metrics()
	addSum(ms, "obi.stat.tcp.retransmits", obiFlowAttrs())
	require.NoError(t, exp.ConsumeMetrics(context.Background(), md))
	assert.Empty(t, sink.got)
}

func TestCNMExporterPassesThroughWithoutOBIMetrics(t *testing.T) {
	exp, sink := newTestCNMExporter(t, &recordingSubmitter{})
	md := pmetric.NewMetrics()
	addSum(md.ResourceMetrics().AppendEmpty().ScopeMetrics().AppendEmpty().Metrics(), "system.cpu.time", nil)
	require.NoError(t, exp.ConsumeMetrics(context.Background(), md))
	require.Len(t, sink.got, 1)
	assert.Equal(t, 1, sink.got[0].MetricCount())
}

func TestCreateMetricsExporterRequiresCNMSubmitter(t *testing.T) {
	cfg := CreateDefaultConfig().(*datadogconfig.Config)
	cfg.API.Key = "notnull"
	cfg.CNM.Enabled = true
	f := &factory{}
	_, err := f.createMetricsExporter(context.Background(), exportertest.NewNopSettings(Type), cfg)
	assert.ErrorIs(t, err, errCNMUnsupported)
}
