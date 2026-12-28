// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2022-present Datadog, Inc.

//go:build test

package serializerexporter

import (
	"bytes"
	"compress/zlib"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/DataDog/agent-payload/v5/gogen"
	"github.com/open-telemetry/opentelemetry-collector-contrib/pkg/datadog"
	"github.com/open-telemetry/opentelemetry-collector-contrib/pkg/datadog/featuregates"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/component/componenttest"
	"go.opentelemetry.io/collector/config/configoptional"
	"go.opentelemetry.io/collector/consumer/consumererror"
	"go.opentelemetry.io/collector/exporter"
	"go.opentelemetry.io/collector/exporter/exporterhelper"
	"go.opentelemetry.io/collector/exporter/exportertest"
	"go.opentelemetry.io/collector/featuregate"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/pmetric"
	"go.uber.org/fx"
	"go.uber.org/fx/fxevent"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	coreconfig "github.com/DataDog/datadog-agent/comp/core/config"
	delegatedauthnoopfx "github.com/DataDog/datadog-agent/comp/core/delegatedauth/fx-noop"
	logdef "github.com/DataDog/datadog-agent/comp/core/log/def"
	secrets "github.com/DataDog/datadog-agent/comp/core/secrets/def"
	secretnooptypes "github.com/DataDog/datadog-agent/comp/core/secrets/noop-impl/types"
	telemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	mocktelemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/mock"
	defaultforwarder "github.com/DataDog/datadog-agent/comp/forwarder/defaultforwarder/def"
	"github.com/DataDog/datadog-agent/comp/forwarder/defaultforwarder/endpoints"
	defaultforwarderimpl "github.com/DataDog/datadog-agent/comp/forwarder/defaultforwarder/impl"
	"github.com/DataDog/datadog-agent/comp/forwarder/defaultforwarder/transaction"
	datadogconfig "github.com/DataDog/datadog-agent/comp/otelcol/otlp/components/datadogconfig"
	metricscompression "github.com/DataDog/datadog-agent/comp/serializer/metricscompression/def"
	metricscompressionfx "github.com/DataDog/datadog-agent/comp/serializer/metricscompression/fx-otel"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	pkgconfigmodel "github.com/DataDog/datadog-agent/pkg/config/model"
	configutils "github.com/DataDog/datadog-agent/pkg/config/utils"
	"github.com/DataDog/datadog-agent/pkg/metrics"
	"github.com/DataDog/datadog-agent/pkg/opentelemetry-mapping-go/otlp/attributes"
	source "github.com/DataDog/datadog-agent/pkg/opentelemetry-mapping-go/otlp/attributes/source"
	"github.com/DataDog/datadog-agent/pkg/serializer"
	"github.com/DataDog/datadog-agent/pkg/tagset"
	"github.com/DataDog/datadog-agent/pkg/util/compression"
	zstdimpl "github.com/DataDog/datadog-agent/pkg/util/compression/impl-zstd"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
	"github.com/DataDog/datadog-agent/pkg/util/otel"
)

var _ serializer.MetricSerializer = (*metricRecorder)(nil)

type metricRecorder struct {
	serializer.Serializer // embed for implementing serializer.MetricSerializer

	sketchSeriesList metrics.SketchSeriesList
	distributions    []metrics.Distribution // non-DDSketch distributions
	series           []*metrics.Serie
}

// SendSketch implements the MetricSerializer interface
func (r *metricRecorder) SendSketch(s metrics.SketchesSource) error {
	for s.MoveNext() {
		switch c := s.Current().(type) {
		case nil:
		case *metrics.SketchSeries:
			r.sketchSeriesList = append(r.sketchSeriesList, c)
		default:
			r.distributions = append(r.distributions, c)
		}
	}
	return nil
}

// SendIterableSeries implements the MetricSerializer interface
func (r *metricRecorder) SendIterableSeries(s metrics.SerieSource) error {
	for s.MoveNext() {
		c := s.Current()
		if c == nil {
			continue
		}
		r.series = append(r.series, c)
	}
	return nil
}

const (
	histogramMetricName        = "test.histogram"
	numberMetricName           = "test.gauge"
	histogramRuntimeMetricName = "process.runtime.dotnet.exceptions.count"
	numberRuntimeMetricName    = "process.runtime.go.goroutines"
)

func Test_ConsumeMetrics_Tags(t *testing.T) {
	// Two slices rather than one flat list: the consumer passes extra tags and per-point
	// tags to tagset.NewCompositeTags by reference, so which half a tag lands in is part of
	// what these cases pin. extraTags is nil, not empty, when metrics.tags is unset.
	tests := []struct {
		name                               string
		genMetrics                         func(t *testing.T) pmetric.Metrics
		wantSketchTags                     tagset.CompositeTags
		wantSerieTags                      tagset.CompositeTags
		extraTags                          []string
		instrumentationScopeMetadataAsTags bool
	}{
		{
			name: "no tags",
			genMetrics: func(_ *testing.T) pmetric.Metrics {
				h := pmetric.NewHistogramDataPoint()
				h.BucketCounts().FromRaw([]uint64{100})
				h.SetCount(100)
				h.SetSum(0)

				n := pmetric.NewNumberDataPoint()
				n.SetIntValue(777)
				return newMetrics(histogramMetricName, h, numberMetricName, n)
			},
			extraTags:      []string{},
			wantSketchTags: tagset.NewCompositeTags(nil, []string{}),
			wantSerieTags:  tagset.NewCompositeTags(nil, []string{}),
		},
		{
			name: "metric tags and extra tags",
			genMetrics: func(_ *testing.T) pmetric.Metrics {
				h := pmetric.NewHistogramDataPoint()
				h.BucketCounts().FromRaw([]uint64{100})
				h.SetCount(100)
				h.SetSum(0)
				hAttrs := h.Attributes()
				hAttrs.PutStr("histogram_1_id", "value1")
				hAttrs.PutStr("histogram_2_id", "value2")
				hAttrs.PutStr("histogram_3_id", "value3")

				n := pmetric.NewNumberDataPoint()
				n.SetIntValue(777)
				nAttrs := n.Attributes()
				nAttrs.PutStr("gauge_1_id", "value1")
				nAttrs.PutStr("gauge_2_id", "value2")
				nAttrs.PutStr("gauge_3_id", "value3")
				return newMetrics(histogramMetricName, h, numberMetricName, n)
			},
			extraTags: []string{"serverless_tag1:test1", "serverless_tag2:test2", "serverless_tag3:test3"},
			wantSketchTags: tagset.NewCompositeTags(
				[]string{"serverless_tag1:test1", "serverless_tag2:test2", "serverless_tag3:test3"},
				[]string{"histogram_1_id:value1", "histogram_2_id:value2", "histogram_3_id:value3"},
			),
			wantSerieTags: tagset.NewCompositeTags(
				[]string{"serverless_tag1:test1", "serverless_tag2:test2", "serverless_tag3:test3"},
				[]string{"gauge_1_id:value1", "gauge_2_id:value2", "gauge_3_id:value3"},
			),
		},
		{
			name: "runtime metrics, no tags",
			genMetrics: func(_ *testing.T) pmetric.Metrics {
				h := pmetric.NewHistogramDataPoint()
				h.BucketCounts().FromRaw([]uint64{100})
				h.SetCount(100)
				h.SetSum(0)

				n := pmetric.NewNumberDataPoint()
				n.SetIntValue(777)
				return newMetrics(histogramMetricName, h, numberMetricName, n)
			},
			wantSketchTags: tagset.NewCompositeTags(nil, []string{}),
			wantSerieTags:  tagset.NewCompositeTags(nil, []string{}),
		},
		{
			name: "runtime metrics, metric tags and extra tags",
			genMetrics: func(_ *testing.T) pmetric.Metrics {
				h := pmetric.NewHistogramDataPoint()
				h.BucketCounts().FromRaw([]uint64{100})
				h.SetCount(100)
				h.SetSum(0)
				hAttrs := h.Attributes()
				hAttrs.PutStr("histogram_1_id", "value1")
				hAttrs.PutStr("histogram_2_id", "value2")
				hAttrs.PutStr("histogram_3_id", "value3")

				n := pmetric.NewNumberDataPoint()
				n.SetIntValue(777)
				nAttrs := n.Attributes()
				nAttrs.PutStr("gauge_1_id", "value1")
				nAttrs.PutStr("gauge_2_id", "value2")
				nAttrs.PutStr("gauge_3_id", "value3")
				return newMetrics(histogramRuntimeMetricName, h, numberRuntimeMetricName, n)
			},
			extraTags: []string{"serverless_tag1:test1", "serverless_tag2:test2", "serverless_tag3:test3"},
			wantSketchTags: tagset.NewCompositeTags(
				[]string{"serverless_tag1:test1", "serverless_tag2:test2", "serverless_tag3:test3"},
				[]string{"histogram_1_id:value1", "histogram_2_id:value2", "histogram_3_id:value3"},
			),
			wantSerieTags: tagset.NewCompositeTags(
				[]string{"serverless_tag1:test1", "serverless_tag2:test2", "serverless_tag3:test3"},
				[]string{"gauge_1_id:value1", "gauge_2_id:value2", "gauge_3_id:value3"},
			),
		},
		{
			name: "instrumentation scope metadata as tags",
			genMetrics: func(_ *testing.T) pmetric.Metrics {
				h := pmetric.NewHistogramDataPoint()
				h.BucketCounts().FromRaw([]uint64{100})
				h.SetCount(100)
				h.SetSum(0)

				n := pmetric.NewNumberDataPoint()
				n.SetIntValue(777)
				md := newMetrics(histogramMetricName, h, numberMetricName, n)
				scope := md.ResourceMetrics().At(0).ScopeMetrics().At(0).Scope()
				scope.SetName("my_library")
				scope.SetVersion("v1.0.0")
				return md
			},
			extraTags: []string{},
			wantSketchTags: tagset.NewCompositeTags(nil, []string{
				"instrumentation_scope:my_library", "instrumentation_scope_version:v1.0.0",
			}),
			wantSerieTags: tagset.NewCompositeTags(nil, []string{
				"instrumentation_scope:my_library", "instrumentation_scope_version:v1.0.0",
			}),
			instrumentationScopeMetadataAsTags: true,
		},
		{
			name: "service.instance.id resource attribute becomes tag",
			genMetrics: func(_ *testing.T) pmetric.Metrics {
				h := pmetric.NewHistogramDataPoint()
				h.BucketCounts().FromRaw([]uint64{100})
				h.SetCount(100)
				h.SetSum(0)

				n := pmetric.NewNumberDataPoint()
				n.SetIntValue(777)
				md := newMetrics(histogramMetricName, h, numberMetricName, n)
				md.ResourceMetrics().At(0).Resource().Attributes().PutStr("service.instance.id", "my-instance-123")
				return md
			},
			extraTags: []string{},
			wantSketchTags: tagset.NewCompositeTags(nil, []string{
				"service.instance.id:my-instance-123",
			}),
			wantSerieTags: tagset.NewCompositeTags(nil, []string{
				"service.instance.id:my-instance-123",
			}),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := &metricRecorder{}
			ctx := context.Background()
			f := NewFactoryForOTelAgent(rec, func(context.Context) (string, error) {
				return "", nil
			}, nil, otel.NewDisabledGatewayUsage(), TelemetryStore{}, nil, false)
			cfg := f.CreateDefaultConfig().(*ExporterConfig)
			cfg.Metrics.Metrics.ExporterConfig.InstrumentationScopeMetadataAsTags = tt.instrumentationScopeMetadataAsTags
			cfg.Metrics.Tags = strings.Join(tt.extraTags, ",")
			exp, err := f.CreateMetrics(
				ctx,
				exportertest.NewNopSettings(component.MustNewType("datadog")),
				cfg,
			)
			require.NoError(t, err)
			require.NoError(t, exp.Start(ctx, componenttest.NewNopHost()))
			require.NoError(t, exp.ConsumeMetrics(ctx, tt.genMetrics(t)))
			require.NoError(t, exp.Shutdown(ctx))

			if tt.wantSketchTags.Len() > 0 {
				assert.Equal(t, tt.wantSketchTags, rec.sketchSeriesList[0].Tags)
			} else {
				assert.Equal(t, tagset.NewCompositeTags(nil, []string{}), rec.sketchSeriesList[0].Tags)
			}
			assert.True(t, len(rec.series) > 0)
			for _, s := range rec.series {
				if s.Name == "datadog.agent.otlp.metrics" {
					assert.Equal(t, tagset.NewCompositeTags([]string{}, nil), s.Tags)
				}
				if s.Name == "datadog.agent.otlp.runtime_metrics" {
					assert.True(t, s.Tags.Find(func(tag string) bool {
						return tag == "language:go" || tag == "language:dotnet"
					}))
				}
				if s.Name == numberMetricName {
					if tt.wantSerieTags.Len() > 0 {
						assert.Equal(t, tt.wantSerieTags, s.Tags)
					} else {
						assert.Equal(t, tagset.NewCompositeTags(nil, []string{}), s.Tags)
					}
				}
			}
		})
	}
}

// newAgentExporter returns an Agent OTLP ingest exporter without a sending queue and with extra tag "extra:tag".
func newAgentExporter(t *testing.T, rec *metricRecorder, hostTags HostTagsFunc) exporter.Metrics {
	t.Helper()
	ctx := context.Background()
	f := NewFactoryForAgent(rec, func(context.Context) (string, error) {
		return "agent-host", nil
	}, hostTags, TelemetryStore{})
	cfg := f.CreateDefaultConfig().(*ExporterConfig)
	cfg.Metrics.Tags = "extra:tag"
	cfg.Metrics.Metrics.ExporterConfig.InstrumentationScopeMetadataAsTags = false
	cfg.QueueBatchConfig = configoptional.None[exporterhelper.QueueBatchConfig]()
	exp, err := f.CreateMetrics(ctx, exportertest.NewNopSettings(component.MustNewType("serializer")), cfg)
	require.NoError(t, err)
	require.NoError(t, exp.Start(ctx, componenttest.NewNopHost()))
	t.Cleanup(func() { require.NoError(t, exp.Shutdown(context.Background())) })
	return exp
}

func findSerie(t *testing.T, series []*metrics.Serie, name string) *metrics.Serie {
	t.Helper()
	for _, s := range series {
		if s.Name == name {
			return s
		}
	}
	require.Failf(t, "serie not found", "name: %s", name)
	return nil
}

func Test_ConsumeMetrics_HostTags(t *testing.T) {
	tests := []struct {
		name     string
		hostTags []string
		wantTags []string
	}{
		{
			name:     "expected tags window open",
			hostTags: []string{"env:prod", "datacenter:dc1"},
			wantTags: []string{"extra:tag", "env:prod", "datacenter:dc1"},
		},
		{
			name:     "expected tags window closed",
			wantTags: []string{"extra:tag"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := &metricRecorder{}
			exp := newAgentExporter(t, rec, func() []string { return tt.hostTags })

			h := pmetric.NewHistogramDataPoint()
			h.BucketCounts().FromRaw([]uint64{100})
			h.SetCount(100)
			n := pmetric.NewNumberDataPoint()
			n.SetIntValue(777)
			require.NoError(t, exp.ConsumeMetrics(context.Background(), newMetrics(histogramMetricName, h, numberMetricName, n)))

			// Second slice is the translator's per-point tags: empty, not nil, since
			// these points carry no attributes. CompositeTags treats both as len 0.
			want := tagset.NewCompositeTags(tt.wantTags, []string{})
			require.Len(t, rec.sketchSeriesList, 1)
			assert.Equal(t, want, rec.sketchSeriesList[0].Tags)
			assert.Equal(t, want, findSerie(t, rec.series, numberMetricName).Tags)
			// Internal series stay untagged, as before 7.60.
			assert.Equal(t, tagset.NewCompositeTags([]string{}, nil), findSerie(t, rec.series, "datadog.agent.otlp.metrics").Tags)
		})
	}
}

func Test_ConsumeMetrics_HostTagsExpiryKeepsCumulativeState(t *testing.T) {
	rec := &metricRecorder{}
	hostTags := []string{"env:prod"}
	exp := newAgentExporter(t, rec, func() []string { return hostTags })

	for i, v := range []int64{10, 20, 35} {
		if i == 2 {
			hostTags = nil // the expected tags window closes
		}
		md := pmetric.NewMetrics()
		m := md.ResourceMetrics().AppendEmpty().ScopeMetrics().AppendEmpty().Metrics().AppendEmpty()
		m.SetName("test.cumulative")
		sum := m.SetEmptySum()
		sum.SetIsMonotonic(true)
		sum.SetAggregationTemporality(pmetric.AggregationTemporalityCumulative)
		dp := sum.DataPoints().AppendEmpty()
		dp.SetTimestamp(pcommon.NewTimestampFromTime(time.Unix(int64(i+1), 0)))
		dp.SetIntValue(v)
		require.NoError(t, exp.ConsumeMetrics(context.Background(), md))
	}

	var got []string
	for _, s := range rec.series {
		if s.Name == "test.cumulative" {
			got = append(got, fmt.Sprintf("%v %v", s.Points[0].Value, s.Tags.UnsafeToReadOnlySliceString()))
		}
	}
	// The first point only seeds the delta; the window change must not reset the series.
	assert.Equal(t, []string{"10 [extra:tag env:prod]", "15 [extra:tag]"}, got)
}

func TestExporterMetricTagsCopiesExtraTags(t *testing.T) {
	hostTags := []string{"host:a"}
	e := &Exporter{
		extraTags: append(make([]string, 0, 4), "extra:tag"),
		hostTags:  func() []string { return hostTags },
	}
	first := e.metricTags()
	hostTags = []string{"host:b"}
	second := e.metricTags()

	assert.Equal(t, []string{"extra:tag", "host:a"}, first)
	assert.Equal(t, []string{"extra:tag", "host:b"}, second)
	assert.Equal(t, []string{"extra:tag"}, e.extraTags)
}

func TestParseMetricsTags(t *testing.T) {
	tests := []struct {
		name string
		tags string
		want []string
	}{
		{name: "empty", tags: "", want: nil},
		{name: "single tag", tags: "a:b", want: []string{"a:b"}},
		{name: "space after comma", tags: "a:b, c:d", want: []string{"a:b", "c:d"}},
		{
			name: "space after comma and empty entry",
			tags: "correctness:configured, spaced:after-comma,,after:empty-token",
			want: []string{"correctness:configured", "spaced:after-comma", "after:empty-token"},
		},
		{name: "whitespace at both ends", tags: " a:b ,\tc:d\n", want: []string{"a:b", "c:d"}},
		{name: "only separators", tags: ", ,", want: nil},
		{name: "inner whitespace kept", tags: "a:b c:d", want: []string{"a:b c:d"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, parseMetricsTags(tt.tags))
		})
	}
}

// capturingIntake keeps the decompressed body of every request, keyed by path.
type capturingIntake struct {
	*httptest.Server

	mu     sync.Mutex
	bodies map[string][][]byte
}

func newCapturingIntake(t *testing.T) *capturingIntake {
	t.Helper()
	ci := &capturingIntake{bodies: map[string][][]byte{}}
	ci.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		_ = r.Body.Close()
		if err == nil && len(raw) > 0 {
			// The OTel serializer compresses with zlib.
			body := raw
			if zr, zerr := zlib.NewReader(bytes.NewReader(raw)); zerr == nil {
				if dec, derr := io.ReadAll(zr); derr == nil {
					body = dec
				}
				_ = zr.Close()
			}
			ci.mu.Lock()
			ci.bodies[r.URL.Path] = append(ci.bodies[r.URL.Path], body)
			ci.mu.Unlock()
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(ci.Close)
	return ci
}

func (ci *capturingIntake) payloads(path string) [][]byte {
	ci.mu.Lock()
	defer ci.mu.Unlock()
	return append([][]byte(nil), ci.bodies[path]...)
}

// Test_ConsumeMetrics_ExtraTags_Wire is the end-to-end counterpart of
// Test_ConsumeMetrics_Tags: it drives the real serializer and checks the bytes reaching the
// intake, on both the series and the sketch endpoint. Holding the two tag slices by
// reference must be indistinguishable on the wire from concatenating them.
func Test_ConsumeMetrics_ExtraTags_Wire(t *testing.T) {
	// Sync forwarder: the DDOT default, and it puts the payload on the wire before
	// ConsumeMetrics returns.
	restore := setSyncForwarderGate(t, true)
	defer restore()

	intake := newCapturingIntake(t)

	cfg := benchExporterConfig(t, intake.URL)
	cfg.Metrics.Tags = "extra1:a,extra2:b"

	exp := buildBenchExporter(t, cfg)
	defer func() { _ = exp.Shutdown(context.Background()) }()
	mc, ok := exp.(metricsConsumer)
	require.True(t, ok, "exporter does not implement ConsumeMetrics: %T", exp)

	h := pmetric.NewHistogramDataPoint()
	h.BucketCounts().FromRaw([]uint64{100})
	h.SetCount(100)
	h.SetSum(0)
	h.Attributes().PutStr("hist_1_id", "value1")
	h.Attributes().PutStr("hist_2_id", "value2")

	n := pmetric.NewNumberDataPoint()
	n.SetIntValue(777)
	n.Attributes().PutStr("gauge_1_id", "value1")
	n.Attributes().PutStr("gauge_2_id", "value2")

	md := newMetrics(histogramMetricName, h, numberMetricName, n)
	// Scope metadata becomes tags by default; naming the scope beats "n/a" below.
	scope := md.ResourceMetrics().At(0).ScopeMetrics().At(0).Scope()
	scope.SetName("my_library")
	scope.SetVersion("v1.0.0")

	require.NoError(t, mc.ConsumeMetrics(context.Background(), md))

	seriesPayloads := intake.payloads("/api/v2/series")
	require.NotEmpty(t, seriesPayloads, "no series payload reached the intake")
	var gaugeTags []string
	for _, raw := range seriesPayloads {
		pl := new(gogen.MetricPayload)
		require.NoError(t, pl.Unmarshal(raw))
		for _, serie := range pl.Series {
			if serie.Metric == numberMetricName {
				gaugeTags = serie.Tags
			}
		}
	}
	// Order matters: extra tags first, then per-point tags (data point attributes ahead of
	// scope metadata, as Dimensions.AddTags produces them).
	assert.Equal(t, []string{
		"extra1:a", "extra2:b",
		"gauge_1_id:value1", "gauge_2_id:value2",
		"instrumentation_scope:my_library", "instrumentation_scope_version:v1.0.0",
	}, gaugeTags, "series tags on the wire")

	sketchPayloads := intake.payloads("/api/beta/sketches")
	require.NotEmpty(t, sketchPayloads, "no sketch payload reached the intake")
	var sketchTags []string
	for _, raw := range sketchPayloads {
		pl := new(gogen.SketchPayload)
		require.NoError(t, pl.Unmarshal(raw))
		for _, sketch := range pl.Sketches {
			if sketch.Metric == histogramMetricName {
				sketchTags = sketch.Tags
			}
		}
	}
	assert.Equal(t, []string{
		"extra1:a", "extra2:b",
		"hist_1_id:value1", "hist_2_id:value2",
		"instrumentation_scope:my_library", "instrumentation_scope_version:v1.0.0",
	}, sketchTags, "sketch tags on the wire")
}

func Test_ConsumeMetrics_MetricOrigins(t *testing.T) {
	tests := []struct {
		name       string
		genMetrics func(t *testing.T) pmetric.Metrics
		msrc       metrics.MetricSource
	}{
		{
			name: "metric origin in sketches",
			genMetrics: func(_ *testing.T) pmetric.Metrics {
				md := pmetric.NewMetrics()
				rms := md.ResourceMetrics()
				rm := rms.AppendEmpty()
				ilms := rm.ScopeMetrics()
				ilm := ilms.AppendEmpty()
				ilm.Scope().SetName("github.com/open-telemetry/opentelemetry-collector-contrib/receiver/hostmetricsreceiver/memory")
				metricsArray := ilm.Metrics()
				met := metricsArray.AppendEmpty()
				met.SetName(histogramMetricName)
				met.SetEmptyHistogram()
				met.Histogram().SetAggregationTemporality(pmetric.AggregationTemporalityDelta)
				hdps := met.Histogram().DataPoints()
				hdp := hdps.AppendEmpty()
				hdp.BucketCounts().FromRaw([]uint64{100})
				hdp.SetCount(100)
				hdp.SetSum(0)
				return md
			},
			msrc: metrics.MetricSourceOpenTelemetryCollectorHostmetricsReceiver,
		},
		{
			name: "metric origin in timeseries",
			genMetrics: func(_ *testing.T) pmetric.Metrics {
				md := pmetric.NewMetrics()
				rms := md.ResourceMetrics()
				rm := rms.AppendEmpty()
				ilms := rm.ScopeMetrics()
				ilm := ilms.AppendEmpty()
				ilm.Scope().SetName("github.com/open-telemetry/opentelemetry-collector-contrib/receiver/kubeletstatsreceiver")
				metricsArray := ilm.Metrics()
				met := metricsArray.AppendEmpty()
				met.SetName(numberMetricName)
				met.SetEmptyGauge()
				gdps := met.Gauge().DataPoints()
				gdp := gdps.AppendEmpty()
				gdp.SetIntValue(100)
				return md
			},
			msrc: metrics.MetricSourceOpenTelemetryCollectorKubeletstatsReceiver,
		},
		{
			name: "unknown metric origin",
			genMetrics: func(_ *testing.T) pmetric.Metrics {
				md := pmetric.NewMetrics()
				rms := md.ResourceMetrics()
				rm := rms.AppendEmpty()
				ilms := rm.ScopeMetrics()
				ilm := ilms.AppendEmpty()
				ilm.Scope().SetName("github.com/open-telemetry/opentelemetry-collector-contrib/receiver/myreceiver")
				metricsArray := ilm.Metrics()
				met := metricsArray.AppendEmpty()
				met.SetName(numberMetricName)
				met.SetEmptyGauge()
				gdps := met.Gauge().DataPoints()
				gdp := gdps.AppendEmpty()
				gdp.SetIntValue(100)
				return md
			},
			msrc: metrics.MetricSourceOpenTelemetryCollectorUnknown,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := &metricRecorder{}
			ctx := context.Background()
			f := NewFactoryForOTelAgent(rec, func(context.Context) (string, error) {
				return "", nil
			}, nil, otel.NewDisabledGatewayUsage(), TelemetryStore{}, nil, false)
			cfg := f.CreateDefaultConfig().(*ExporterConfig)
			exp, err := f.CreateMetrics(
				ctx,
				exportertest.NewNopSettings(component.MustNewType("datadog")),
				cfg,
			)
			require.NoError(t, err)
			require.NoError(t, exp.Start(ctx, componenttest.NewNopHost()))
			require.NoError(t, exp.ConsumeMetrics(ctx, tt.genMetrics(t)))
			require.NoError(t, exp.Shutdown(ctx))

			for _, serie := range rec.series {
				if serie.Name != numberMetricName {
					continue
				}
				assert.Equal(t, serie.Source, tt.msrc)
			}
			for _, sketch := range rec.sketchSeriesList {
				if sketch.Name != histogramMetricName {
					continue
				}
				assert.Equal(t, sketch.Source, tt.msrc)
			}
		})
	}
}

func TestGaugeIntervalOptionFromFeatureGate(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		for _, lossless := range []bool{false, true} {
			t.Run(fmt.Sprintf("enabled=%t/lossless=%t", enabled, lossless), func(t *testing.T) {
				previous := gaugeIntervalGate.IsEnabled()
				require.NoError(t, featuregate.GlobalRegistry().Set(gaugeIntervalGate.ID(), enabled))
				t.Cleanup(func() {
					require.NoError(t, featuregate.GlobalRegistry().Set(gaugeIntervalGate.ID(), previous))
				})

				cfg := newDefaultConfig().(*ExporterConfig)
				set := componenttest.NewNopTelemetrySettings()
				attributesTranslator, err := attributes.NewTranslator(set)
				require.NoError(t, err)
				hostGetter := SourceProviderFunc(func(context.Context) (string, error) { return "test-host", nil })
				buildTranslator := translatorFromConfig
				if lossless {
					buildTranslator = minimalTranslatorFromConfig
				}
				tr, err := buildTranslator(set, attributesTranslator, cfg.Metrics.Metrics, hostGetter, nil)
				require.NoError(t, err)

				// The gate is read at construction, not on each translated point.
				require.NoError(t, featuregate.GlobalRegistry().Set(gaugeIntervalGate.ID(), !enabled))
				md := pmetric.NewMetrics()
				m := md.ResourceMetrics().AppendEmpty().ScopeMetrics().AppendEmpty().Metrics().AppendEmpty()
				m.SetName("test.gauge_interval")
				dp := m.SetEmptyGauge().DataPoints().AppendEmpty()
				dp.SetDoubleValue(42)
				dp.SetTimestamp(pcommon.Timestamp(121e9))
				dp.Attributes().PutInt("datadog.gauge.interval", 15)
				consumer := &serializerConsumer{hosts: make(map[string]struct{})}
				_, err = tr.MapMetrics(t.Context(), md, consumer, nil)
				require.NoError(t, err)
				require.Len(t, consumer.series, 1)
				wantInterval := int64(0)
				if enabled {
					wantInterval = 15
				}
				assert.Equal(t, wantInterval, consumer.series[0].Interval)
				assert.Equal(t, metrics.APIGaugeType, consumer.series[0].MType)
				require.Len(t, consumer.series[0].Points, 1)
				assert.Equal(t, float64(42), consumer.series[0].Points[0].Value)
			})
		}
	}
}

func TestSummaryCountSumAreDeltas(t *testing.T) {
	newSummary := func(count uint64, sum float64, ts pcommon.Timestamp) pmetric.Metrics {
		md := pmetric.NewMetrics()
		m := md.ResourceMetrics().AppendEmpty().ScopeMetrics().AppendEmpty().Metrics().AppendEmpty()
		m.SetName("test.summary")
		dp := m.SetEmptySummary().DataPoints().AppendEmpty()
		dp.SetStartTimestamp(pcommon.Timestamp(1e9))
		dp.SetTimestamp(ts)
		dp.SetCount(count)
		dp.SetSum(sum)
		return md
	}
	for _, lossless := range []bool{false, true} {
		t.Run(fmt.Sprintf("lossless=%t", lossless), func(t *testing.T) {
			cfg := newDefaultConfig().(*ExporterConfig)
			set := componenttest.NewNopTelemetrySettings()
			attributesTranslator, err := attributes.NewTranslator(set)
			require.NoError(t, err)
			hostGetter := SourceProviderFunc(func(context.Context) (string, error) { return "test-host", nil })
			buildTranslator := translatorFromConfig
			if lossless {
				buildTranslator = minimalTranslatorFromConfig
			}
			tr, err := buildTranslator(set, attributesTranslator, cfg.Metrics.Metrics, hostGetter, nil)
			require.NoError(t, err)

			// The first point only primes the cache.
			_, err = tr.MapMetrics(t.Context(), newSummary(10, 100, pcommon.Timestamp(60e9)), &serializerConsumer{hosts: make(map[string]struct{})}, nil)
			require.NoError(t, err)
			consumer := &serializerConsumer{hosts: make(map[string]struct{})}
			_, err = tr.MapMetrics(t.Context(), newSummary(15, 150, pcommon.Timestamp(120e9)), consumer, nil)
			require.NoError(t, err)

			got := map[string]float64{}
			for _, s := range consumer.series {
				assert.Equal(t, metrics.APICountType, s.MType, s.Name)
				require.Len(t, s.Points, 1)
				got[s.Name] = s.Points[0].Value
			}
			assert.Equal(t, map[string]float64{"test.summary.count": 5, "test.summary.sum": 50}, got)
		})
	}
}

func TestMetricPrefix(t *testing.T) {
	testMetricPrefixWithFeatureGates(t, false, "datadog_trace_agent_retries", "otelcol_datadog_trace_agent_retries")
	testMetricPrefixWithFeatureGates(t, false, "system.memory.usage", "otel.system.memory.usage")
	testMetricPrefixWithFeatureGates(t, false, "process.cpu.utilization", "otel.process.cpu.utilization")
	testMetricPrefixWithFeatureGates(t, false, "kafka.producer.request-rate", "otel.kafka.producer.request-rate")

	testMetricPrefixWithFeatureGates(t, true, "datadog_trace_agent_retries", "datadog_trace_agent_retries")
	testMetricPrefixWithFeatureGates(t, true, "system.memory.usage", "system.memory.usage")
	testMetricPrefixWithFeatureGates(t, true, "process.cpu.utilization", "process.cpu.utilization")
	testMetricPrefixWithFeatureGates(t, true, "kafka.producer.request-rate", "kafka.producer.request-rate")
}

func testMetricPrefixWithFeatureGates(t *testing.T, disablePrefix bool, inName string, outName string) {
	prevNew := featuregates.DisableMetricRemappingFeatureGate.IsEnabled()
	require.NoError(t, featuregate.GlobalRegistry().Set(featuregates.DisableMetricRemappingFeatureGate.ID(), disablePrefix))
	defer func() {
		require.NoError(t, featuregate.GlobalRegistry().Set(featuregates.DisableMetricRemappingFeatureGate.ID(), prevNew))
	}()

	rec := &metricRecorder{}
	ctx := context.Background()
	f := NewFactoryForOTelAgent(rec, func(context.Context) (string, error) {
		return "", nil
	}, nil, otel.NewDisabledGatewayUsage(), TelemetryStore{}, nil, false)
	cfg := f.CreateDefaultConfig().(*ExporterConfig)
	exp, err := f.CreateMetrics(
		ctx,
		exportertest.NewNopSettings(component.MustNewType("datadog")),
		cfg,
	)
	require.NoError(t, err)
	require.NoError(t, exp.Start(ctx, componenttest.NewNopHost()))

	md := pmetric.NewMetrics()
	rms := md.ResourceMetrics()
	rm := rms.AppendEmpty()
	ilms := rm.ScopeMetrics()
	ilm := ilms.AppendEmpty()
	metricsArray := ilm.Metrics()
	met := metricsArray.AppendEmpty()
	met.SetName(inName)
	met.SetEmptySum()
	met.Sum().SetAggregationTemporality(pmetric.AggregationTemporalityDelta)
	dp := met.Sum().DataPoints().AppendEmpty()
	dp.SetIntValue(100)

	require.NoError(t, exp.ConsumeMetrics(ctx, md))
	require.NoError(t, exp.Shutdown(ctx))

	for _, serie := range rec.series {
		if serie.Name == outName {
			return
		}
	}
	t.Errorf("%s not found in metrics", outName)
}

func TestRunningMetricForPayloadContents(t *testing.T) {
	tests := []struct {
		name        string
		setup       func(m pmetric.Metric)
		wantRunning bool
	}{
		{
			name: "apm stats only",
			setup: func(m pmetric.Metric) {
				m.SetName("dd.internal.stats.payload")
				m.SetEmptySum()
			},
			wantRunning: false,
		},
		{
			name: "real metric",
			setup: func(m pmetric.Metric) {
				m.SetName("my.metric")
				m.SetEmptyGauge().DataPoints().AppendEmpty().SetDoubleValue(1)
			},
			wantRunning: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := newDefaultConfig().(*ExporterConfig)

			set := exportertest.NewNopSettings(component.MustNewType("datadog"))
			attributesTranslator, err := attributes.NewTranslator(set.TelemetrySettings)
			require.NoError(t, err)
			hostGetter := SourceProviderFunc(func(context.Context) (string, error) { return "test-hostname", nil })
			tr, err := translatorFromConfig(set.TelemetrySettings, attributesTranslator, cfg.Metrics.Metrics, hostGetter, nil)
			require.NoError(t, err)

			createConsumer := func([]string, string, component.BuildInfo) SerializerConsumer {
				return &collectorConsumer{
					serializerConsumer: &serializerConsumer{},
					seenHosts:          make(map[string]struct{}),
					seenTagSets:        make(map[tagSetKey][]string),
					getPushTime:        func() uint64 { return 0 },
				}
			}

			rec := &metricRecorder{}
			exp, err := NewExporter(rec, cfg, hostGetter, createConsumer, tr, set, nil, otel.NewDisabledGatewayUsage(), nil, nil, ossCollector, false)
			require.NoError(t, err)

			md := pmetric.NewMetrics()
			m := md.ResourceMetrics().AppendEmpty().ScopeMetrics().AppendEmpty().Metrics().AppendEmpty()
			tt.setup(m)

			require.NoError(t, exp.ConsumeMetrics(t.Context(), md))

			var names []string
			for _, serie := range rec.series {
				names = append(names, serie.Name)
			}
			if tt.wantRunning {
				assert.Contains(t, names, "otel.datadog_exporter.metrics.running")
			} else {
				assert.NotContains(t, names, "otel.datadog_exporter.metrics.running")
				assert.NotContains(t, names, "otel.datadog_exporter.metrics.running.fargate")
			}
		})
	}
}

func TestDDOTRunningMetricForPayloadContents(t *testing.T) {
	tests := []struct {
		name        string
		setup       func(m pmetric.Metric)
		wantRunning bool
	}{
		{
			name: "apm stats only",
			setup: func(m pmetric.Metric) {
				m.SetName("dd.internal.stats.payload")
				m.SetEmptySum()
			},
			wantRunning: false,
		},
		{
			name: "real metric",
			setup: func(m pmetric.Metric) {
				m.SetName("my.metric")
				m.SetEmptyGauge().DataPoints().AppendEmpty().SetDoubleValue(1)
			},
			wantRunning: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := newDefaultConfig().(*ExporterConfig)

			set := exportertest.NewNopSettings(component.MustNewType("datadog"))
			attributesTranslator, err := attributes.NewTranslator(set.TelemetrySettings)
			require.NoError(t, err)
			hostGetter := SourceProviderFunc(func(context.Context) (string, error) { return "test-hostname", nil })
			tr, err := translatorFromConfig(set.TelemetrySettings, attributesTranslator, cfg.Metrics.Metrics, hostGetter, nil)
			require.NoError(t, err)

			createConsumer := func(extraTags []string, apmReceiverAddr string, buildInfo component.BuildInfo) SerializerConsumer {
				return &serializerConsumer{
					extraTags:       extraTags,
					apmReceiverAddr: apmReceiverAddr,
					ipath:           ddot,
					hosts:           make(map[string]struct{}),
					buildInfo:       buildInfo,
					standalone:      true,
				}
			}

			rec := &metricRecorder{}
			exp, err := NewExporter(rec, cfg, hostGetter, createConsumer, tr, set, nil, otel.NewDisabledGatewayUsage(), nil, nil, ddot, true)
			require.NoError(t, err)

			md := pmetric.NewMetrics()
			m := md.ResourceMetrics().AppendEmpty().ScopeMetrics().AppendEmpty().Metrics().AppendEmpty()
			tt.setup(m)

			require.NoError(t, exp.ConsumeMetrics(t.Context(), md))

			var names []string
			for _, serie := range rec.series {
				names = append(names, serie.Name)
			}
			if tt.wantRunning {
				assert.Contains(t, names, "otel.ddot_collector.metrics.running")
			} else {
				assert.NotContains(t, names, "otel.ddot_collector.metrics.running")
			}
		})
	}
}

// TestDDOTContainerRunningMetric runs a container resource through the real
// translator: standalone DDOT reports the container, connected DDOT doesn't.
func TestDDOTContainerRunningMetric(t *testing.T) {
	for _, standalone := range []bool{true, false} {
		t.Run(fmt.Sprintf("standalone=%t", standalone), func(t *testing.T) {
			cfg := newDefaultConfig().(*ExporterConfig)

			set := exportertest.NewNopSettings(component.MustNewType("datadog"))
			attributesTranslator, err := attributes.NewTranslator(set.TelemetrySettings)
			require.NoError(t, err)
			hostGetter := SourceProviderFunc(func(context.Context) (string, error) { return "agent-hostname", nil })
			tr, err := translatorFromConfig(set.TelemetrySettings, attributesTranslator, cfg.Metrics.Metrics, hostGetter, nil)
			require.NoError(t, err)

			createConsumer := func(extraTags []string, apmReceiverAddr string, buildInfo component.BuildInfo) SerializerConsumer {
				return &serializerConsumer{
					extraTags:       extraTags,
					apmReceiverAddr: apmReceiverAddr,
					ipath:           ddot,
					hosts:           make(map[string]struct{}),
					fargateTagSets:  make(map[tagSetKey][]string),
					buildInfo:       buildInfo,
					standalone:      standalone,
				}
			}

			rec := &metricRecorder{}
			exp, err := NewExporter(rec, cfg, hostGetter, createConsumer, tr, set, nil, otel.NewDisabledGatewayUsage(), nil, nil, ddot, standalone)
			require.NoError(t, err)

			md := pmetric.NewMetrics()
			rm := md.ResourceMetrics().AppendEmpty()
			rm.Resource().Attributes().PutStr("host.name", "node-1")
			rm.Resource().Attributes().PutStr("container.id", "abc123")
			m := rm.ScopeMetrics().AppendEmpty().Metrics().AppendEmpty()
			m.SetName("container.cpu.usage")
			m.SetEmptyGauge().DataPoints().AppendEmpty().SetDoubleValue(1)

			require.NoError(t, exp.ConsumeMetrics(t.Context(), md))

			var containerSeries []*metrics.Serie
			for _, serie := range rec.series {
				if serie.Name == "otel.ddot_collector.metrics.running.container" {
					containerSeries = append(containerSeries, serie)
				}
			}
			if !standalone {
				assert.Empty(t, containerSeries)
				return
			}
			require.Len(t, containerSeries, 1)
			assert.Empty(t, containerSeries[0].Host)
			tags := containerSeries[0].Tags.UnsafeToReadOnlySliceString()
			assert.Contains(t, tags, "container_id:abc123")
			assert.Contains(t, tags, "host:node-1")
		})
	}
}

func TestAzureAppServiceRunningMetric(t *testing.T) {
	cfg := newDefaultConfig().(*ExporterConfig)
	set := exportertest.NewNopSettings(component.MustNewType("datadog"))
	attributesTranslator, err := attributes.NewTranslator(set.TelemetrySettings)
	require.NoError(t, err)
	hostGetter := SourceProviderFunc(func(context.Context) (string, error) { return "test-hostname", nil })
	tr, err := translatorFromConfig(set.TelemetrySettings, attributesTranslator, cfg.Metrics.Metrics, hostGetter, nil)
	require.NoError(t, err)

	createConsumer := func([]string, string, component.BuildInfo) SerializerConsumer {
		return &collectorConsumer{
			serializerConsumer: &serializerConsumer{},
			seenHosts:          make(map[string]struct{}),
			seenTagSets:        make(map[tagSetKey][]string),
			getPushTime:        func() uint64 { return 0 },
		}
	}

	rec := &metricRecorder{}
	exp, err := NewExporter(rec, cfg, hostGetter, createConsumer, tr, set, nil, otel.NewDisabledGatewayUsage(), nil, nil, ossCollector, false)
	require.NoError(t, err)

	md := pmetric.NewMetrics()
	rm := md.ResourceMetrics().AppendEmpty()
	require.NoError(t, rm.Resource().Attributes().FromRaw(map[string]any{
		"cloud.platform":    "azure.app_service",
		"service.name":      "my-app",
		"cloud.resource_id": "/subscriptions/sub-123/resourceGroups/my-rg/providers/Microsoft.Web/sites/my-app",
	}))
	metric := rm.ScopeMetrics().AppendEmpty().Metrics().AppendEmpty()
	metric.SetName("my.metric")
	metric.SetEmptyGauge().DataPoints().AppendEmpty().SetDoubleValue(1)

	require.NoError(t, exp.ConsumeMetrics(t.Context(), md))

	var running *metrics.Serie
	for _, serie := range rec.series {
		if serie.Name == "otel.datadog_exporter.metrics.running.azureappservices" {
			running = serie
			break
		}
	}
	require.NotNil(t, running)
	assert.Empty(t, running.Host)
	assert.ElementsMatch(t, []string{
		"name:my-app",
		"subscription_id:sub-123",
		"resource_group:my-rg",
	}, running.Tags.UnsafeToReadOnlySliceString())
}

func newCollectorRunningMetricTestExporter(t *testing.T) (*Exporter, *metricRecorder) {
	t.Helper()
	cfg := newDefaultConfig().(*ExporterConfig)
	set := exportertest.NewNopSettings(component.MustNewType("datadog"))
	attributesTranslator, err := attributes.NewTranslator(set.TelemetrySettings)
	require.NoError(t, err)
	hostGetter := SourceProviderFunc(func(context.Context) (string, error) { return "collector-fallback-host", nil })
	tr, err := translatorFromConfig(set.TelemetrySettings, attributesTranslator, cfg.Metrics.Metrics, hostGetter, nil)
	require.NoError(t, err)
	createConsumer := func([]string, string, component.BuildInfo) SerializerConsumer {
		return &collectorConsumer{
			serializerConsumer: &serializerConsumer{},
			seenHosts:          make(map[string]struct{}),
			seenTagSets:        make(map[tagSetKey][]string),
			getPushTime:        func() uint64 { return 0 },
		}
	}
	rec := &metricRecorder{}
	exp, err := NewExporter(rec, cfg, hostGetter, createConsumer, tr, set, nil, otel.NewDisabledGatewayUsage(), nil, nil, ossCollector, false)
	require.NoError(t, err)
	return exp, rec
}

func TestGCPServerlessRunningMetric(t *testing.T) {
	tests := []struct {
		name       string
		platform   string
		metricName string
		wantName   string
	}{
		{
			name:       "Cloud Run service",
			platform:   "gcp_cloud_run",
			metricName: "my.metric",
			wantName:   "otel.datadog_exporter.metrics.running.cloudrun",
		},
		{
			name:       "Cloud Functions v2",
			platform:   "gcp_cloud_functions",
			metricName: "my.metric",
			wantName:   "otel.datadog_exporter.metrics.running.cloudrunfunctions",
		},
		{
			name:       "APM stats only",
			platform:   "gcp_cloud_run",
			metricName: "dd.internal.stats.payload",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			exp, rec := newCollectorRunningMetricTestExporter(t)
			md := pmetric.NewMetrics()
			rm := md.ResourceMetrics().AppendEmpty()
			require.NoError(t, rm.Resource().Attributes().FromRaw(map[string]any{
				"cloud.provider":   "gcp",
				"cloud.platform":   tt.platform,
				"cloud.account.id": "project-1",
				"cloud.region":     "us-central1",
				"faas.name":        "my-service",
				"faas.instance":    "instance-1",
				"faas.version":     "revision-1",
				"host.name":        "resource-host",
			}))
			metric := rm.ScopeMetrics().AppendEmpty().Metrics().AppendEmpty()
			metric.SetName(tt.metricName)
			if tt.metricName == "dd.internal.stats.payload" {
				metric.SetEmptySum()
			} else {
				metric.SetEmptyGauge().DataPoints().AppendEmpty().SetDoubleValue(1)
			}

			require.NoError(t, exp.ConsumeMetrics(t.Context(), md))

			var running []*metrics.Serie
			for _, serie := range rec.series {
				if serie.Name == tt.wantName && tt.wantName != "" {
					running = append(running, serie)
				}
				assert.NotEqual(t, "otel.datadog_exporter.metrics.running", serie.Name)
			}
			if tt.wantName == "" {
				for _, serie := range rec.series {
					assert.False(t, strings.HasPrefix(serie.Name, "otel.datadog_exporter.metrics.running."))
				}
				return
			}

			require.Len(t, running, 1)
			assert.Empty(t, running[0].Host)
			assert.ElementsMatch(t, []string{
				"instance:instance-1",
				"service_name:my-service",
				"project_id:project-1",
				"location:us-central1",
			}, running[0].Tags.UnsafeToReadOnlySliceString())

			var applicationMetric *metrics.Serie
			for _, serie := range rec.series {
				if serie.Name == "my.metric" {
					applicationMetric = serie
					break
				}
			}
			require.NotNil(t, applicationMetric)
			assert.Empty(t, applicationMetric.Host)
			for _, tag := range []string{
				"instance:instance-1",
				"service_name:my-service",
				"project_id:project-1",
				"location:us-central1",
				"revision_name:revision-1",
			} {
				assert.Contains(t, applicationMetric.Tags.UnsafeToReadOnlySliceString(), tag)
			}
		})
	}
}

func TestGCPServerlessRunningMetricIdentityDedup(t *testing.T) {
	exp, rec := newCollectorRunningMetricTestExporter(t)
	md := pmetric.NewMetrics()
	identities := []struct {
		project  string
		location string
		service  string
		instance string
		revision string
	}{
		{project: "project-1", location: "location-1", service: "service-1", instance: "instance-1", revision: "revision-1"},
		// A revision change does not change the approved four-tag running identity.
		{project: "project-1", location: "location-1", service: "service-1", instance: "instance-1", revision: "revision-2"},
		{project: "project-2", location: "location-1", service: "service-1", instance: "instance-1", revision: "revision-1"},
		{project: "project-1", location: "location-2", service: "service-1", instance: "instance-1", revision: "revision-1"},
		{project: "project-1", location: "location-1", service: "service-2", instance: "instance-1", revision: "revision-1"},
		{project: "project-1", location: "location-1", service: "service-1", instance: "instance-2", revision: "revision-1"},
	}
	for _, identity := range identities {
		rm := md.ResourceMetrics().AppendEmpty()
		require.NoError(t, rm.Resource().Attributes().FromRaw(map[string]any{
			"cloud.provider":   "gcp",
			"cloud.platform":   "gcp_cloud_run",
			"cloud.account.id": identity.project,
			"cloud.region":     identity.location,
			"faas.name":        identity.service,
			"faas.instance":    identity.instance,
			"faas.version":     identity.revision,
		}))
		metric := rm.ScopeMetrics().AppendEmpty().Metrics().AppendEmpty()
		metric.SetName("my.metric")
		metric.SetEmptyGauge().DataPoints().AppendEmpty().SetDoubleValue(1)
	}

	require.NoError(t, exp.ConsumeMetrics(t.Context(), md))

	var running []*metrics.Serie
	for _, serie := range rec.series {
		if serie.Name == "otel.datadog_exporter.metrics.running.cloudrun" {
			running = append(running, serie)
		}
	}
	require.Len(t, running, 5, "only resources with all four identity tags equal should deduplicate")
	for _, serie := range running {
		assert.Empty(t, serie.Host)
		assert.Len(t, serie.Tags.UnsafeToReadOnlySliceString(), 4)
		for _, tag := range serie.Tags.UnsafeToReadOnlySliceString() {
			assert.False(t, strings.HasPrefix(tag, "revision_name:"))
		}
	}
}

func newMetrics(
	histogramMetricName string,
	histogramDataPoint pmetric.HistogramDataPoint,
	numberMetricName string,
	numberDataPoint pmetric.NumberDataPoint,
) pmetric.Metrics {
	md := pmetric.NewMetrics()
	rms := md.ResourceMetrics()
	rm := rms.AppendEmpty()
	ilms := rm.ScopeMetrics()
	ilm := ilms.AppendEmpty()
	metricsArray := ilm.Metrics()
	metricsArray.AppendEmpty() // first one is TypeNone to test that it's ignored

	// Histgram
	met := metricsArray.AppendEmpty()
	met.SetName(histogramMetricName)
	met.SetEmptyHistogram()
	met.Histogram().SetAggregationTemporality(pmetric.AggregationTemporalityDelta)
	hdps := met.Histogram().DataPoints()
	hdp := hdps.AppendEmpty()
	hdp.SetCount(histogramDataPoint.Count())
	hdp.SetSum(histogramDataPoint.Sum())
	histogramDataPoint.BucketCounts().CopyTo(hdp.BucketCounts())
	histogramDataPoint.ExplicitBounds().CopyTo(hdp.ExplicitBounds())
	hdp.SetTimestamp(histogramDataPoint.Timestamp())
	hdpAttrs := hdp.Attributes()
	histogramDataPoint.Attributes().CopyTo(hdpAttrs)

	// Gauge
	met = metricsArray.AppendEmpty()
	met.SetName(numberMetricName)
	met.SetEmptyGauge()
	gdps := met.Gauge().DataPoints()
	gdp := gdps.AppendEmpty()
	gdp.SetTimestamp(numberDataPoint.Timestamp())
	gdp.SetIntValue(numberDataPoint.IntValue())
	gdpAttrs := gdp.Attributes()
	numberDataPoint.Attributes().CopyTo(gdpAttrs)

	return md
}

func TestUsageMetric_AgentOTLPIngest(t *testing.T) {
	rec := &metricRecorder{}
	ctx := context.Background()
	telemetryComp := fxutil.Test[telemetry.Mock](t, mocktelemetry.Module())
	store := TelemetryStore{
		OTLPIngestMetrics: telemetryComp.NewGauge(
			"runtime",
			"datadog_agent_otlp_ingest_metrics",
			[]string{"version", "command", "host"},
			"Usage metric of OTLP metrics in OTLP ingestion",
		),
	}
	f := NewFactoryForAgent(rec, func(context.Context) (string, error) {
		return "agent-host", nil
	}, nil, store)
	cfg := f.CreateDefaultConfig().(*ExporterConfig)
	exp, err := f.CreateMetrics(
		ctx,
		exportertest.NewNopSettings(component.MustNewType("serializer")),
		cfg,
	)
	require.NoError(t, err)
	require.NoError(t, exp.Start(ctx, componenttest.NewNopHost()))

	h := pmetric.NewHistogramDataPoint()
	h.BucketCounts().FromRaw([]uint64{100})
	h.SetCount(100)
	h.SetSum(0)
	n := pmetric.NewNumberDataPoint()
	n.SetIntValue(777)
	md := newMetrics("test-histogram", h, "test-gauge", n)
	require.NoError(t, exp.ConsumeMetrics(ctx, md))
	require.NoError(t, exp.Shutdown(ctx))

	usageMetric, err := telemetryComp.GetGaugeMetric("runtime", "datadog_agent_otlp_ingest_metrics")
	require.NoError(t, err)
	require.Len(t, usageMetric, 1)
	assert.Equal(t, map[string]string{"host": "agent-host", "command": "otelcol", "version": "latest"}, usageMetric[0].Tags())
	assert.Equal(t, 1.0, usageMetric[0].Value())

	_, err = telemetryComp.GetGaugeMetric("runtime", "datadog_agent_ddot_metrics")
	assert.ErrorContains(t, err, "runtime__datadog_agent_ddot_metrics not found")
}

func TestUsageMetric_DDOT(t *testing.T) {
	rec := &metricRecorder{}
	ctx := context.Background()
	telemetryComp := fxutil.Test[telemetry.Mock](t, mocktelemetry.Module())
	store := TelemetryStore{
		DDOTMetrics: telemetryComp.NewGauge(
			"runtime",
			"datadog_agent_ddot_metrics",
			[]string{"version", "command", "host", "task_arn"},
			"Usage metric of OTLP metrics in DDOT",
		),
		DDOTGWUsage: telemetryComp.NewGauge(
			"runtime",
			"datadog_agent_ddot_gateway_usage",
			[]string{"version", "command"},
			"Usage metric for GW deployments with DDOT",
		),
	}

	f := NewFactoryForOTelAgent(rec, func(context.Context) (string, error) {
		return "agent-host", nil
	}, nil, otel.NewDisabledGatewayUsage(), store, nil, false)
	cfg := f.CreateDefaultConfig().(*ExporterConfig)
	exp, err := f.CreateMetrics(
		ctx,
		exportertest.NewNopSettings(component.MustNewType("datadog")),
		cfg,
	)
	require.NoError(t, err)
	require.NoError(t, exp.Start(ctx, componenttest.NewNopHost()))

	md := pmetric.NewMetrics()
	rms := md.ResourceMetrics()
	rm := rms.AppendEmpty()
	rm.Resource().Attributes().PutStr("datadog.host.name", "test-host")
	ilms := rm.ScopeMetrics()
	ilm := ilms.AppendEmpty()
	metricsArray := ilm.Metrics()
	met := metricsArray.AppendEmpty()
	met.SetName("test-metric")
	met.SetEmptySum()
	met.Sum().SetAggregationTemporality(pmetric.AggregationTemporalityDelta)
	dp := met.Sum().DataPoints().AppendEmpty()
	dp.SetIntValue(100)

	require.NoError(t, exp.ConsumeMetrics(ctx, md))
	require.NoError(t, exp.Shutdown(ctx))

	// DDOT usage metric should be 1
	usageMetric, err := telemetryComp.GetGaugeMetric("runtime", "datadog_agent_ddot_metrics")
	require.NoError(t, err)
	require.Len(t, usageMetric, 1)
	assert.Equal(t, map[string]string{"host": "test-host", "command": "otelcol", "version": "latest", "task_arn": ""}, usageMetric[0].Tags())
	assert.Equal(t, 1.0, usageMetric[0].Value())

	// GW usage metric should be zero
	usageMetric, err = telemetryComp.GetGaugeMetric("runtime", "datadog_agent_ddot_gateway_usage")
	require.NoError(t, err)
	require.Len(t, usageMetric, 1)
	assert.Equal(t, map[string]string{"command": "otelcol", "version": "latest"}, usageMetric[0].Tags())
	assert.Equal(t, float64(0), usageMetric[0].Value())

	_, err = telemetryComp.GetGaugeMetric("runtime", "datadog_agent_otlp_ingest_metrics")
	assert.ErrorContains(t, err, "runtime__datadog_agent_otlp_ingest_metrics not found")
}

func usageMetricGW(t *testing.T, gwUsage otel.GatewayUsage, expGwUsage float64, expGwEnvVar float64) {
	rec := &metricRecorder{}
	ctx := context.Background()
	telemetryComp := fxutil.Test[telemetry.Mock](t, mocktelemetry.Module())
	store := TelemetryStore{
		DDOTGWUsage: telemetryComp.NewGauge(
			"runtime",
			"datadog_agent_ddot_gateway_usage",
			[]string{"version", "command"},
			"Usage metric for GW deployments with DDOT",
		),
	}

	DDOTGWEnvValue := telemetryComp.NewGauge(
		"runtime",
		"datadog_agent_ddot_gateway_configured",
		[]string{"version", "command"},
		"The value of DD_OTELCOLLECTOR_GATEWAY_MODE env. var set by Helm Chart or Operator",
	)

	if DDOTGWEnvValue != nil {
		DDOTGWEnvValue.Set(expGwEnvVar, "latest", "otelcol")
	}

	f := NewFactoryForOTelAgent(rec, func(context.Context) (string, error) {
		return "agent-host", nil
	}, nil, gwUsage, store, nil, false)

	cfg := f.CreateDefaultConfig().(*ExporterConfig)
	exp, err := f.CreateMetrics(
		ctx,
		exportertest.NewNopSettings(component.MustNewType("datadog")),
		cfg,
	)
	require.NoError(t, err)
	require.NoError(t, exp.Start(ctx, componenttest.NewNopHost()))

	md := pmetric.NewMetrics()
	rms := md.ResourceMetrics()
	rm := rms.AppendEmpty()
	rm.Resource().Attributes().PutStr("datadog.host.name", "test-host")
	ilms := rm.ScopeMetrics()
	ilm := ilms.AppendEmpty()
	metricsArray := ilm.Metrics()
	met := metricsArray.AppendEmpty()
	met.SetName("test-metric")
	met.SetEmptySum()
	met.Sum().SetAggregationTemporality(pmetric.AggregationTemporalityDelta)
	dp := met.Sum().DataPoints().AppendEmpty()
	dp.SetIntValue(100)

	require.NoError(t, exp.ConsumeMetrics(ctx, md))
	require.NoError(t, exp.Shutdown(ctx))

	usageMetric, err := telemetryComp.GetGaugeMetric("runtime", "datadog_agent_ddot_gateway_usage")
	require.NoError(t, err)
	require.Len(t, usageMetric, 1)
	assert.Equal(t, map[string]string{"command": "otelcol", "version": "latest"}, usageMetric[0].Tags())
	assert.Equal(t, expGwUsage, usageMetric[0].Value())

	usageGwEnvVar, err := telemetryComp.GetGaugeMetric("runtime", "datadog_agent_ddot_gateway_configured")
	require.NoError(t, err)
	require.Len(t, usageGwEnvVar, 1)
	assert.Equal(t, map[string]string{"command": "otelcol", "version": "latest"}, usageGwEnvVar[0].Tags())
	assert.Equal(t, expGwEnvVar, usageGwEnvVar[0].Value())

	_, err = telemetryComp.GetGaugeMetric("runtime", "datadog_agent_otlp_ingest_metrics")
	assert.ErrorContains(t, err, "runtime__datadog_agent_otlp_ingest_metrics not found")
}

func TestUsageMetric_GW(t *testing.T) {
	gwUsage := otel.NewGatewayUsage(false)
	// Force gw usage attribute to detect GW; two different host attributes will trigger that.
	attr := gwUsage.GetHostFromAttributesHandler()
	attr.OnHost("foo")
	attr.OnHost("bar")
	usageMetricGW(t, gwUsage, float64(1.0), float64(0.0))

	gwUsage = otel.NewGatewayUsage(false)
	usageMetricGW(t, gwUsage, float64(0.0), float64(0.0))

	gwUsage = otel.NewGatewayUsage(true)
	usageMetricGW(t, gwUsage, float64(1.0), float64(1.0))
}

func createTestMetricsWithRuntimeMetrics() pmetric.Metrics {
	md := pmetric.NewMetrics()
	rm := md.ResourceMetrics().AppendEmpty()
	ilm := rm.ScopeMetrics().AppendEmpty()
	metricsArray := ilm.Metrics()

	runtimeMetrics := []string{
		"system.filesystem.utilization",
		"process.runtime.go.goroutines",
		"process.runtime.dotnet.exceptions.count",
		"process.runtime.jvm.threads.count",
	}

	for _, metricName := range runtimeMetrics {
		met := metricsArray.AppendEmpty()
		met.SetName(metricName)
		dps := met.SetEmptyGauge().DataPoints()
		dp := dps.AppendEmpty()
		dp.SetTimestamp(0)
		dp.SetIntValue(42)
	}

	return md
}

func TestMetricRemapping(t *testing.T) {
	tests := []struct {
		isEnabledGate   bool
		expectedMetrics []string
	}{
		{
			isEnabledGate: false,
			expectedMetrics: []string{
				"otel.system.filesystem.utilization",
				"otel.process.runtime.go.goroutines",
				"otel.process.runtime.dotnet.exceptions.count",
				"otel.process.runtime.jvm.threads.count",
				"runtime.go.num_goroutine",
				"runtime.dotnet.exceptions.count",
				"jvm.thread_count",
				"datadog.agent.otlp.metrics",
				"datadog.agent.otlp.runtime_metrics",
				"datadog.agent.otlp.runtime_metrics",
				"datadog.agent.otlp.runtime_metrics",
				"datadog.otel.gateway.configured",
			},
		},
		{
			isEnabledGate: true,
			expectedMetrics: []string{
				"system.filesystem.utilization",
				"process.runtime.go.goroutines",
				"process.runtime.dotnet.exceptions.count",
				"process.runtime.jvm.threads.count",
				"datadog.agent.otlp.metrics",
				"datadog.otel.gateway.configured",
			},
		},
	}

	for _, tt := range tests {
		t.Run(fmt.Sprintf("isEnabledGate=%v", tt.isEnabledGate), func(t *testing.T) {
			reg := featuregate.GlobalRegistry()
			prevNewVal := featuregates.DisableMetricRemappingFeatureGate.IsEnabled()
			require.NoError(t, reg.Set(featuregates.DisableMetricRemappingFeatureGate.ID(), tt.isEnabledGate))
			defer func() {
				require.NoError(t, reg.Set(featuregates.DisableMetricRemappingFeatureGate.ID(), prevNewVal))
			}()

			rec := &metricRecorder{}
			f := NewFactoryForOTelAgent(rec, func(context.Context) (string, error) {
				return "", nil
			}, nil, otel.NewDisabledGatewayUsage(), TelemetryStore{}, nil, false)
			cfg := f.CreateDefaultConfig().(*ExporterConfig)
			exp, err := f.CreateMetrics(
				t.Context(),
				exportertest.NewNopSettings(component.MustNewType("datadog")),
				cfg,
			)
			require.NoError(t, err)
			require.NoError(t, exp.Start(t.Context(), componenttest.NewNopHost()))
			testMetrics := createTestMetricsWithRuntimeMetrics()
			err = exp.ConsumeMetrics(t.Context(), testMetrics)
			require.NoError(t, err)
			require.NoError(t, exp.Shutdown(t.Context()))

			actualMetrics := make([]string, 0, len(rec.series))
			for _, s := range rec.series {
				actualMetrics = append(actualMetrics, s.Name)
			}
			assert.ElementsMatch(t, tt.expectedMetrics, actualMetrics)
		})
	}
}

func TestDeltaSumAsRateAttribute(t *testing.T) {
	tests := []struct {
		name          string
		genMetrics    func() pmetric.Metrics
		wantType      metrics.APIMetricType
		wantName      string
		checkHasAsTag bool
	}{
		{
			name: "delta sum with as_type=rate becomes rate",
			genMetrics: func() pmetric.Metrics {
				md := pmetric.NewMetrics()
				rm := md.ResourceMetrics().AppendEmpty()
				ilm := rm.ScopeMetrics().AppendEmpty()
				met := ilm.Metrics().AppendEmpty()
				met.SetName("test.delta.sum")
				met.SetEmptySum()
				met.Sum().SetIsMonotonic(false)
				met.Sum().SetAggregationTemporality(pmetric.AggregationTemporalityDelta)
				dp := met.Sum().DataPoints().AppendEmpty()
				dp.SetIntValue(100)
				dp.Attributes().PutStr("datadog.metric.as_type", "rate")
				dp.Attributes().PutStr("env", "test")
				return md
			},
			wantType:      metrics.APIRateType,
			wantName:      "test.delta.sum",
			checkHasAsTag: true,
		},
		{
			name: "delta sum without attribute stays count",
			genMetrics: func() pmetric.Metrics {
				md := pmetric.NewMetrics()
				rm := md.ResourceMetrics().AppendEmpty()
				ilm := rm.ScopeMetrics().AppendEmpty()
				met := ilm.Metrics().AppendEmpty()
				met.SetName("test.delta.sum")
				met.SetEmptySum()
				met.Sum().SetIsMonotonic(false)
				met.Sum().SetAggregationTemporality(pmetric.AggregationTemporalityDelta)
				dp := met.Sum().DataPoints().AppendEmpty()
				dp.SetIntValue(100)
				return md
			},
			wantType: metrics.APICountType,
			wantName: "test.delta.sum",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := &metricRecorder{}
			f := NewFactoryForOTelAgent(rec, func(context.Context) (string, error) {
				return "", nil
			}, nil, otel.NewDisabledGatewayUsage(), TelemetryStore{}, nil, false)
			cfg := f.CreateDefaultConfig().(*ExporterConfig)
			exp, err := f.CreateMetrics(
				t.Context(),
				exportertest.NewNopSettings(component.MustNewType("datadog")),
				cfg,
			)
			require.NoError(t, err)
			require.NoError(t, exp.Start(t.Context(), componenttest.NewNopHost()))
			require.NoError(t, exp.ConsumeMetrics(t.Context(), tt.genMetrics()))
			require.NoError(t, exp.Shutdown(t.Context()))

			found := false
			for _, s := range rec.series {
				if s.Name == tt.wantName {
					found = true
					assert.Equal(t, tt.wantType, s.MType, "metric type mismatch for %s", s.Name)
					if tt.checkHasAsTag {
						hasAsTag := false
						s.Tags.ForEach(func(tag string) {
							if tag == "datadog.metric.as_type:rate" {
								hasAsTag = true
							}
						})
						assert.True(t, hasAsTag,
							"control attribute should be present as a tag for debugging")
					}
					break
				}
			}
			assert.True(t, found, "metric %s not found in recorded series", tt.wantName)
		})
	}
}

// TestSyncForwarder_PropagatesErrors is the headline test for OTAGENT-1024:
// when the sync forwarder is on, a 5xx response from intake must surface back
// through ConsumeMetrics rather than be silently swallowed.
// Simulates DDOT: OTelSyncForwarder is injected via initSyncSerializerForTest,
// mirroring cmd/otel-agent/subcommands/run/command.go.
func TestSyncForwarder_PropagatesErrors(t *testing.T) {
	restore := setSyncForwarderGate(t, true)
	defer restore()

	intake := newFakeIntake(http.StatusInternalServerError)
	defer intake.Close()

	cfg := benchExporterConfig(t, intake.URL)
	exp := buildBenchExporter(t, cfg)
	defer func() { _ = exp.Shutdown(context.Background()) }()

	mc, ok := exp.(metricsConsumer)
	require.True(t, ok)

	err := mc.ConsumeMetrics(context.Background(), makeGaugeMetrics(50))
	require.Error(t, err, "5xx from intake must surface back through ConsumeMetrics")
	require.GreaterOrEqual(t, intake.requests.Load(), int64(1), "intake should have received at least one request")
}

// TestSyncForwarder_PermanentError verifies that a non-retryable intake
// response (400/403/413) is wrapped in consumererror.NewPermanent so the
// exporterhelper queue does not retry it. Exercises the allSendsPermanent
// true-branch in ConsumeMetrics, which TestSyncForwarder_PropagatesErrors
// (5xx, transient) never reaches.
func TestSyncForwarder_PermanentError(t *testing.T) {
	restore := setSyncForwarderGate(t, true)
	defer restore()

	intake := newFakeIntake(http.StatusBadRequest)
	defer intake.Close()

	cfg := benchExporterConfig(t, intake.URL)
	exp := buildBenchExporter(t, cfg)
	defer func() { _ = exp.Shutdown(context.Background()) }()

	mc, ok := exp.(metricsConsumer)
	require.True(t, ok)

	err := mc.ConsumeMetrics(context.Background(), makeGaugeMetrics(50))
	require.Error(t, err, "400 from intake must surface back through ConsumeMetrics")
	require.True(t, consumererror.IsPermanent(err), "400 is non-retryable and must be wrapped as a permanent error")
	requestsAfterFirstAttempt := intake.requests.Load()

	err = mc.ConsumeMetrics(context.Background(), makeGaugeMetrics(50))
	require.Error(t, err, "400 from intake must surface back through ConsumeMetrics")
	require.True(t, consumererror.IsPermanent(err))
	require.Equal(t, requestsAfterFirstAttempt*2, intake.requests.Load(),
		"a second ConsumeMetrics call should issue the same number of requests as the first, with no exporterhelper retries in between")
}

// TestSyncForwarder_RetryOnTransientError verifies that the OTel
// exporterhelper retry layer retries on transient 5xx responses and that
// ConsumeMetrics ultimately returns nil once the intake starts succeeding.
func TestSyncForwarder_RetryOnTransientError(t *testing.T) {
	restore := setSyncForwarderGate(t, true)
	defer restore()

	const failFirst = 2
	intake := newFakeIntakeWithHandler(func(n int64, w http.ResponseWriter, _ *http.Request) {
		if n <= failFirst {
			w.WriteHeader(http.StatusInternalServerError)
		} else {
			w.WriteHeader(http.StatusOK)
		}
	})
	defer intake.Close()

	cfg := retryExporterConfig(t, intake.URL)
	exp := buildBenchExporter(t, cfg)
	defer func() { _ = exp.Shutdown(context.Background()) }()

	mc, ok := exp.(metricsConsumer)
	require.True(t, ok)

	err := mc.ConsumeMetrics(context.Background(), makeGaugeMetrics(10))
	require.NoError(t, err, "ConsumeMetrics should succeed after retries")
	require.GreaterOrEqual(t, intake.requests.Load(), int64(failFirst+1),
		"intake should have received at least %d requests (failures + success)", failFirst+1)
}

// TestSyncForwarder_RetryBudgetExhausted verifies that when the sync
// forwarder is on and the intake consistently fails, the error surfaces
// through ConsumeMetrics once the retry budget is exhausted.
func TestSyncForwarder_RetryBudgetExhausted(t *testing.T) {
	restore := setSyncForwarderGate(t, true)
	defer restore()

	intake := newFakeIntake(http.StatusInternalServerError)
	defer intake.Close()

	cfg := retryExporterConfig(t, intake.URL)
	cfg.RetryConfig.MaxElapsedTime = 200 * time.Millisecond
	exp := buildBenchExporter(t, cfg)
	defer func() { _ = exp.Shutdown(context.Background()) }()

	mc, ok := exp.(metricsConsumer)
	require.True(t, ok)

	err := mc.ConsumeMetrics(context.Background(), makeGaugeMetrics(10))
	require.Error(t, err, "ConsumeMetrics should return error after retry budget is exhausted")
	require.GreaterOrEqual(t, intake.requests.Load(), int64(1),
		"intake should have received at least one request before budget was exhausted")
}

// TestSyncForwarder_RetryConfig_Respected verifies that a RetryConfig with a
// short MaxElapsedTime is honoured: the exporter gives up faster than one with
// a longer budget.
func TestSyncForwarder_RetryConfig_Respected(t *testing.T) {
	restore := setSyncForwarderGate(t, true)
	defer restore()

	intake := newFakeIntake(http.StatusInternalServerError)
	defer intake.Close()

	cfgShort := retryExporterConfig(t, intake.URL)
	cfgShort.RetryConfig.MaxElapsedTime = 50 * time.Millisecond

	cfgLong := retryExporterConfig(t, intake.URL)
	cfgLong.RetryConfig.MaxElapsedTime = 300 * time.Millisecond

	expShort := buildBenchExporter(t, cfgShort)
	defer func() { _ = expShort.Shutdown(context.Background()) }()

	mcShort, ok := expShort.(metricsConsumer)
	require.True(t, ok)
	require.Error(t, mcShort.ConsumeMetrics(context.Background(), makeGaugeMetrics(10)))
	reqsAfterShort := intake.requests.Load()

	expLong := buildBenchExporter(t, cfgLong)
	defer func() { _ = expLong.Shutdown(context.Background()) }()

	mcLong, ok := expLong.(metricsConsumer)
	require.True(t, ok)
	require.Error(t, mcLong.ConsumeMetrics(context.Background(), makeGaugeMetrics(10)))
	reqsAfterLong := intake.requests.Load()

	require.Greater(t, reqsAfterLong, reqsAfterShort,
		"longer retry budget should produce more intake requests (short=%d, long=%d)",
		reqsAfterShort, reqsAfterLong-reqsAfterShort)
}

// TestDefaultForwarder_SwallowsErrors documents the legacy behavior the
// feature gate exists to fix: with the gate off, intake 5xx is hidden from
// ConsumeMetrics. If this test ever starts failing, the legacy path has
// converged with the sync path and the feature gate can be retired.
func TestDefaultForwarder_SwallowsErrors(t *testing.T) {
	restore := setSyncForwarderGate(t, false)
	defer restore()

	intake := newFakeIntake(http.StatusInternalServerError)
	defer intake.Close()

	cfg := benchExporterConfig(t, intake.URL)
	exp := buildBenchExporter(t, cfg)
	defer func() { _ = exp.Shutdown(context.Background()) }()

	mc, ok := exp.(metricsConsumer)
	require.True(t, ok)

	// Default async forwarder enqueues the payload and returns nil immediately.
	require.NoError(t, mc.ConsumeMetrics(context.Background(), makeGaugeMetrics(50)))
}

// TestOSSSyncForwarder_PropagatesErrors verifies that the OSS Datadog exporter
// path (NewFactoryForOSSExporter, f.s == nil) also uses OTelSyncForwarder when
// the UseSyncForwarder gate is on, and propagates intake errors back to the caller.
func TestOSSSyncForwarder_PropagatesErrors(t *testing.T) {
	os.Unsetenv("HTTP_PROXY")
	os.Unsetenv("http_proxy")
	os.Unsetenv("HTTPS_PROXY")
	os.Unsetenv("https_proxy")
	os.Unsetenv("NO_PROXY")
	os.Unsetenv("no_proxy")
	os.Unsetenv("DD_PROXY_HTTP")
	os.Unsetenv("DD_PROXY_HTTPS")
	os.Unsetenv("DD_PROXY_NO_PROXY")

	restore := setSyncForwarderGate(t, true)
	defer restore()

	intake := newFakeIntake(http.StatusInternalServerError)
	defer intake.Close()

	cfg := benchExporterConfig(t, intake.URL)
	f := NewFactoryForOSSExporter(component.MustNewType("datadog"), nil)
	exp, err := f.CreateMetrics(
		context.Background(),
		exportertest.NewNopSettings(component.MustNewType("datadog")),
		cfg,
	)
	require.NoError(t, err)
	require.NoError(t, exp.Start(context.Background(), componenttest.NewNopHost()))
	defer func() { _ = exp.Shutdown(context.Background()) }()

	mc, ok := exp.(metricsConsumer)
	require.True(t, ok)

	err = mc.ConsumeMetrics(context.Background(), makeGaugeMetrics(50))
	require.Error(t, err, "5xx from intake must surface back through ConsumeMetrics on the OSS exporter path")
	require.GreaterOrEqual(t, intake.requests.Load(), int64(1), "intake should have received at least one request")
}

// initSyncSerializerForTest creates a serializer backed by OTelSyncForwarder
// via a mini-Fx app. This simulates the DDOT production path where
// cmd/otel-agent/subcommands/run/command.go injects OTelSyncForwarder into the
// shared serializer (OTAGENT-1024). Not for use outside of tests.
func initSyncSerializerForTest(t testing.TB, logger *zap.Logger, cfg *ExporterConfig, sourceProvider source.Provider, httpClient *http.Client) (*serializer.Serializer, *defaultforwarderimpl.OTelSyncForwarder, error) {
	var f defaultforwarder.Forwarder
	var s *serializer.Serializer

	opts := []fx.Option{
		fx.WithLogger(func(log *zap.Logger) fxevent.Logger {
			return &fxevent.ZapLogger{Logger: log}
		}),
		fx.Supply(logger),
		fxutil.FxAgentBase(),
		fx.Provide(func() coreconfig.Component {
			pkgconfig := configmock.New(t)
			pkgconfig.Set("api_key", string(cfg.API.Key), pkgconfigmodel.SourceFile)
			pkgconfig.Set("site", cfg.API.Site, pkgconfigmodel.SourceFile)
			if cfg.Metrics.Metrics.TCPAddrConfig.Endpoint != "" {
				pkgconfig.Set("dd_url", cfg.Metrics.Metrics.TCPAddrConfig.Endpoint, pkgconfigmodel.SourceFile)
			}
			setupSerializer(pkgconfig, cfg)
			setupForwarder(pkgconfig)
			pkgconfig.Set("skip_ssl_validation", cfg.ClientConfig.InsecureSkipVerify, pkgconfigmodel.SourceFile)
			pkgconfig.Set("logging_frequency", int64(0), pkgconfigmodel.SourceAgentRuntime)
			return pkgconfig
		}),
		fx.Provide(func(log *zap.Logger) (logdef.Component, error) {
			zp := &datadog.Zaplogger{Logger: log}
			return zp, nil
		}),
		fx.Provide(func() string {
			s, err := sourceProvider.Source(context.TODO())
			if err != nil {
				return ""
			}
			return s.SourceIdentifier.Primary
		}),
		fx.Provide(newOrchestratorinterfaceimpl),
		fx.Provide(serializer.NewSerializer),
		metricscompressionfx.Module(),
		fx.Provide(func(c metricscompression.Component) compression.Compressor {
			return c
		}),
		fx.Provide(func() secrets.Component { return &secretnooptypes.SecretNoop{} }),
		delegatedauthnoopfx.Module(),
		fx.Populate(&f),
		fx.Populate(&s),
		fx.Provide(func(c coreconfig.Component, l logdef.Component, sec secrets.Component) (defaultforwarder.Forwarder, error) {
			eds, err := configutils.GetMultipleEndpoints(c)
			if err != nil {
				return nil, err
			}
			return defaultforwarderimpl.NewOTelSyncForwarder(c, l, sec, eds, httpClient)
		}),
	}

	app := fx.New(opts...)
	if err := app.Err(); err != nil {
		return nil, nil, err
	}

	sf, ok := f.(*defaultforwarderimpl.OTelSyncForwarder)
	if !ok {
		return nil, nil, errors.New("failed to cast forwarder to *defaultforwarderimpl.OTelSyncForwarder")
	}
	return s, sf, nil
}

func newHistogramsMetrics() pmetric.Metrics {
	md := pmetric.NewMetrics()
	rm := md.ResourceMetrics().AppendEmpty()
	rm.Resource().Attributes().PutStr("host.name", "test-host")
	ms := rm.ScopeMetrics().AppendEmpty().Metrics()

	m := ms.AppendEmpty()
	m.SetName("delta.explicit")
	m.SetEmptyHistogram().SetAggregationTemporality(pmetric.AggregationTemporalityDelta)
	dp := m.Histogram().DataPoints().AppendEmpty()
	dp.SetTimestamp(pcommon.Timestamp(42 * time.Second))
	dp.Attributes().PutStr("k", "v")
	dp.SetCount(3)
	dp.SetSum(3)
	dp.ExplicitBounds().FromRaw([]float64{1})
	dp.BucketCounts().FromRaw([]uint64{1, 2})

	m = ms.AppendEmpty()
	m.SetName("cumulative.explicit")
	m.SetEmptyHistogram().SetAggregationTemporality(pmetric.AggregationTemporalityCumulative)
	dp = m.Histogram().DataPoints().AppendEmpty()
	dp.SetCount(3)
	dp.ExplicitBounds().FromRaw([]float64{1})
	dp.BucketCounts().FromRaw([]uint64{1, 2})

	m = ms.AppendEmpty()
	m.SetName("delta.exponential")
	m.SetEmptyExponentialHistogram().SetAggregationTemporality(pmetric.AggregationTemporalityDelta)
	edp := m.ExponentialHistogram().DataPoints().AppendEmpty()
	edp.SetTimestamp(pcommon.Timestamp(42 * time.Second))
	edp.SetCount(2)
	edp.Positive().BucketCounts().FromRaw([]uint64{2})

	m = ms.AppendEmpty()
	m.SetName("test.gauge")
	m.SetEmptyGauge().DataPoints().AppendEmpty().SetDoubleValue(1)
	return md
}

func setNativeHistogramsGate(t *testing.T, enabled bool) {
	reg := featuregate.GlobalRegistry()
	prev := nativeOTelHistogramsGate.IsEnabled()
	require.NoError(t, reg.Set(nativeOTelHistogramsGate.ID(), enabled))
	t.Cleanup(func() { require.NoError(t, reg.Set(nativeOTelHistogramsGate.ID(), prev)) })
}

// capturingForwarder records the transactions instead of sending them.
type capturingForwarder struct {
	defaultforwarder.Forwarder
	mu   sync.Mutex
	txns []*transaction.HTTPTransaction
}

func (f *capturingForwarder) SubmitTransaction(t *transaction.HTTPTransaction) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.txns = append(f.txns, t)
	return nil
}

// pointsTo returns the number of points sent to the endpoint.
func (f *capturingForwarder) pointsTo(endpoint transaction.Endpoint) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	var n int
	for _, t := range f.txns {
		if t.Endpoint == endpoint {
			n += t.Payload.GetPointCount()
		}
	}
	return n
}

// newTestAgentSerializer returns an agent serializer for dd_url http://intake.example.test,
// with zstd compression and the given settings, sending through a capturing forwarder.
func newTestAgentSerializer(t *testing.T, settings map[string]any) (*serializer.Serializer, *capturingForwarder) {
	config := configmock.New(t)
	config.SetInTest("dd_url", "http://intake.example.test")
	config.SetInTest("api_key", "test_key")
	for k, v := range settings {
		config.SetInTest(k, v)
	}
	logger := &datadog.Zaplogger{Logger: zap.NewNop()}
	f, err := defaultforwarderimpl.NewTestForwarder(defaultforwarder.Params{}, config, logger, &secretnooptypes.SecretNoop{})
	require.NoError(t, err)
	fwd := &capturingForwarder{Forwarder: f}
	s := serializer.NewSerializer(fwd, nil, zstdimpl.New(zstdimpl.Requires{Level: 1}), config, logger, "")
	return s, fwd
}

func createDDOTMetricsExporter(s serializer.MetricSerializer, histogramsMode datadogconfig.HistogramMode) (exporter.Metrics, error) {
	f := NewFactoryForOTelAgent(s, func(context.Context) (string, error) {
		return "", nil
	}, nil, otel.NewDisabledGatewayUsage(), TelemetryStore{}, nil, false)
	cfg := f.CreateDefaultConfig().(*ExporterConfig)
	if histogramsMode != "" {
		cfg.Metrics.Metrics.HistConfig.Mode = histogramsMode
	}
	return f.CreateMetrics(context.Background(), exportertest.NewNopSettings(component.MustNewType("datadog")), cfg)
}

// v3SketchPointsWithGate sends newHistogramsMetrics through DDOT, with histograms in counters
// mode, and returns the number of points sent to the v3 sketches intake.
func v3SketchPointsWithGate(t *testing.T, enabled bool) int {
	setNativeHistogramsGate(t, enabled)
	s, fwd := newTestAgentSerializer(t, map[string]any{
		"use_v3_api.distributions.endpoints": map[string]string{"http://intake.example.test": "true"},
	})
	ctx := context.Background()
	exp, err := createDDOTMetricsExporter(s, datadogconfig.HistogramModeCounters)
	require.NoError(t, err)
	require.NoError(t, exp.Start(ctx, componenttest.NewNopHost()))
	require.NoError(t, exp.ConsumeMetrics(ctx, newHistogramsMetrics()))
	require.NoError(t, exp.Shutdown(ctx))
	return fwd.pointsTo(endpoints.V3SketchSeriesEndpoint)
}

func TestNativeOTelHistogramsGate(t *testing.T) {
	// Without the gate, counters mode turns the explicit histogram into .bucket series and
	// only the exponential one becomes a sketch. With the gate, both delta histograms are
	// sent as is and the cumulative one is dropped.
	assert.Equal(t, 1, v3SketchPointsWithGate(t, false))
	assert.Equal(t, 2, v3SketchPointsWithGate(t, true))
}

func TestNativeOTelHistogramsGateRequiresV3Sketches(t *testing.T) {
	setNativeHistogramsGate(t, true)

	t.Run("v2 destinations", func(t *testing.T) {
		s, _ := newTestAgentSerializer(t, map[string]any{
			"use_v3_api.distributions.endpoints": map[string]string{"http://intake.example.test": "true"},
			"additional_endpoints":               map[string][]string{"http://proxy.example.test": {"alt_key"}},
		})
		_, err := createDDOTMetricsExporter(s, "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "these use v2: http://proxy.example.test;")
		assert.Contains(t, err.Error(), "use_v3_api.distributions.enabled")
		assert.Contains(t, err.Error(), "use_v3_api.distributions.endpoints")
	})

	t.Run("global v3 opt-in", func(t *testing.T) {
		s, _ := newTestAgentSerializer(t, map[string]any{
			"use_v3_api.distributions.enabled": "true",
			"additional_endpoints":             map[string][]string{"http://proxy.example.test": {"alt_key"}},
		})
		_, err := createDDOTMetricsExporter(s, "")
		require.NoError(t, err)
	})

	t.Run("per-URL v3 opt-in", func(t *testing.T) {
		s, _ := newTestAgentSerializer(t, map[string]any{
			"use_v3_api.distributions.endpoints": map[string]string{
				"http://intake.example.test": "true",
				"http://proxy.example.test":  "true",
			},
			"additional_endpoints": map[string][]string{"http://proxy.example.test": {"alt_key"}},
		})
		_, err := createDDOTMetricsExporter(s, "")
		require.NoError(t, err)
	})

	t.Run("not the agent serializer", func(t *testing.T) {
		_, err := createDDOTMetricsExporter(&MockSerializer{}, "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "needs the agent serializer")
	})

	t.Run("agent OTLP ingest is not checked", func(t *testing.T) {
		f := NewFactoryForAgent(&MockSerializer{}, func(context.Context) (string, error) { return "", nil }, nil, TelemetryStore{})
		cfg := f.CreateDefaultConfig().(*ExporterConfig)
		_, err := f.CreateMetrics(context.Background(), exportertest.NewNopSettings(component.MustNewType("serializer")), cfg)
		require.NoError(t, err)
	})
}

// ignoredHistogramOptionsWarnings creates a DDOT metrics exporter with the given histogram
// settings and returns the warnings it logged about ignored histogram settings.
func ignoredHistogramOptionsWarnings(t *testing.T, mode datadogconfig.HistogramMode, aggregations bool) []string {
	s, _ := newTestAgentSerializer(t, map[string]any{
		"use_v3_api.distributions.endpoints": map[string]string{"http://intake.example.test": "true"},
	})
	f := NewFactoryForOTelAgent(s, func(context.Context) (string, error) {
		return "", nil
	}, nil, otel.NewDisabledGatewayUsage(), TelemetryStore{}, nil, false)
	cfg := f.CreateDefaultConfig().(*ExporterConfig)
	cfg.Metrics.Metrics.HistConfig.Mode = mode
	cfg.Metrics.Metrics.HistConfig.SendAggregations = aggregations
	core, logs := observer.New(zap.WarnLevel)
	set := exportertest.NewNopSettings(component.MustNewType("datadog"))
	set.Logger = zap.New(core)
	_, err := f.CreateMetrics(context.Background(), set, cfg)
	require.NoError(t, err)
	var warnings []string
	for _, e := range logs.FilterMessageSnippet("OTel histograms are sent as native histograms").All() {
		warnings = append(warnings, e.Message)
	}
	return warnings
}

func TestNativeOTelHistogramsGateWarnsIgnoredHistogramOptions(t *testing.T) {
	const (
		mode         = "metrics::histograms::mode="
		aggregations = "metrics::histograms::send_aggregation_metrics"
	)
	for _, tc := range []struct {
		name         string
		mode         datadogconfig.HistogramMode
		aggregations bool
		ignored      []string
	}{
		{name: "defaults", mode: datadogconfig.HistogramModeDistributions},
		{name: "counters", mode: datadogconfig.HistogramModeCounters, ignored: []string{mode + "counters"}},
		{name: "nobuckets", mode: datadogconfig.HistogramModeNoBuckets, aggregations: true, ignored: []string{mode + "nobuckets", aggregations}},
		{name: "aggregations", mode: datadogconfig.HistogramModeDistributions, aggregations: true, ignored: []string{aggregations}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setNativeHistogramsGate(t, true)
			warnings := ignoredHistogramOptionsWarnings(t, tc.mode, tc.aggregations)
			if len(tc.ignored) == 0 {
				assert.Empty(t, warnings)
				return
			}
			require.Len(t, warnings, 1)
			assert.Contains(t, warnings[0], "Ignoring "+strings.Join(tc.ignored, ", ")+": ")
			assert.Contains(t, warnings[0], nativeOTelHistogramsGate.ID())
		})
	}

	t.Run("gate off", func(t *testing.T) {
		setNativeHistogramsGate(t, false)
		assert.Empty(t, ignoredHistogramOptionsWarnings(t, datadogconfig.HistogramModeCounters, true))
	})
}
