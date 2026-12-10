// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package api

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/DataDog/datadog-agent/pkg/trace/transform"

	"github.com/DataDog/datadog-agent/pkg/opentelemetry-mapping-go/otlp/attributes"
	"github.com/DataDog/datadog-agent/pkg/opentelemetry-mapping-go/otlp/attributes/source"
	pb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/trace"
	"github.com/DataDog/datadog-agent/pkg/proto/pbgo/trace/idx"
	"github.com/DataDog/datadog-agent/pkg/trace/api/internal/header"
	"github.com/DataDog/datadog-agent/pkg/trace/config"
	"github.com/DataDog/datadog-agent/pkg/trace/sampler"
	"github.com/DataDog/datadog-agent/pkg/trace/teststatsd"
	"github.com/DataDog/datadog-agent/pkg/trace/testutil"
	"github.com/DataDog/datadog-agent/pkg/trace/timing"
	"github.com/DataDog/datadog-agent/pkg/trace/traceutil"

	"github.com/DataDog/datadog-go/v5/statsd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/component/componenttest"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"
	"go.opentelemetry.io/collector/pdata/ptrace/ptraceotlp"
	semconv127 "go.opentelemetry.io/otel/semconv/v1.27.0"
	semconv "go.opentelemetry.io/otel/semconv/v1.6.1"
)

var otlpTestSpanConfig = &testutil.OTLPSpan{
	TraceState: "state",
	Name:       "/path",
	Kind:       ptrace.SpanKindServer,
	Attributes: map[string]interface{}{
		"name":   "john",
		"approx": 1.2,
		"count":  2,
	},
	Events: []testutil.OTLPSpanEvent{
		{
			Timestamp: 123,
			Name:      "boom",
			Attributes: map[string]interface{}{
				"key":      "Out of memory",
				"accuracy": 2.4,
			},
			Dropped: 2,
		},
		{
			Timestamp: 456,
			Name:      "exception",
			Attributes: map[string]interface{}{
				"exception.message":    "Out of memory",
				"exception.type":       "mem",
				"exception.stacktrace": "1/2/3",
			},
			Dropped: 2,
		},
	},
	Links: []testutil.OTLPSpanLink{
		{
			TraceID:    "fedcba98765432100123456789abcdef",
			SpanID:     "abcdef0123456789",
			TraceState: "dd=asdf256,ee=jkl;128",
			Attributes: map[string]interface{}{
				"a1": "v1",
				"a2": "v2",
			},
			Dropped: 24,
		},
		{
			TraceID:    "abcdef0123456789abcdef0123456789",
			SpanID:     "fedcba9876543210",
			TraceState: "",
			Attributes: map[string]interface{}{
				"a3": "v2",
				"a4": "v4",
			},
			Dropped: 0,
		},
		{
			TraceID:    "abcdef0123456789abcdef0123456789",
			SpanID:     "fedcba9876543210",
			TraceState: "",
			Attributes: map[string]interface{}{},
			Dropped:    2,
		},
		{
			TraceID:    "abcdef0123456789abcdef0123456789",
			SpanID:     "fedcba9876543210",
			TraceState: "",
			Attributes: map[string]interface{}{},
			Dropped:    0,
		},
	},
	StatusMsg:  "Error",
	StatusCode: ptrace.StatusCodeError,
}

var otlpTestSpan = testutil.NewOTLPSpan(otlpTestSpanConfig)

// otlpTestDDSpanLinks are the Datadog span links expected from otlpTestSpanConfig's links.
var otlpTestDDSpanLinks = []*pb.SpanLink{
	{
		TraceID:     0x0123456789abcdef,
		TraceIDHigh: 0xfedcba9876543210,
		SpanID:      0xabcdef0123456789,
		Tracestate:  "dd=asdf256,ee=jkl;128",
		Attributes:  map[string]string{"a1": "v1", "a2": "v2"},
	},
	{
		TraceID:     0xabcdef0123456789,
		TraceIDHigh: 0xabcdef0123456789,
		SpanID:      0xfedcba9876543210,
		Attributes:  map[string]string{"a3": "v2", "a4": "v4"},
	},
	{TraceID: 0xabcdef0123456789, TraceIDHigh: 0xabcdef0123456789, SpanID: 0xfedcba9876543210},
	{TraceID: 0xabcdef0123456789, TraceIDHigh: 0xabcdef0123456789, SpanID: 0xfedcba9876543210},
}

// otlpTestDDSpanEvents returns the Datadog span events expected from the "boom" and
// "exception" span events of the test spans, whose "boom" message is set under boomKey.
func otlpTestDDSpanEvents(boomKey string) []*pb.SpanEvent {
	str := func(s string) *pb.AttributeAnyValue {
		return &pb.AttributeAnyValue{Type: pb.AttributeAnyValue_STRING_VALUE, StringValue: s}
	}
	return []*pb.SpanEvent{
		{
			TimeUnixNano: 123,
			Name:         "boom",
			Attributes: map[string]*pb.AttributeAnyValue{
				boomKey:    str("Out of memory"),
				"accuracy": {Type: pb.AttributeAnyValue_DOUBLE_VALUE, DoubleValue: 2.4},
			},
		},
		{
			TimeUnixNano: 456,
			Name:         "exception",
			Attributes: map[string]*pb.AttributeAnyValue{
				"exception.message":    str("Out of memory"),
				"exception.type":       str("mem"),
				"exception.stacktrace": str("1/2/3"),
			},
		},
	}
}

var otlpTestTracesRequest = testutil.NewOTLPTracesRequest([]testutil.OTLPResourceSpan{
	{
		LibName:    "libname",
		LibVersion: "v1.2.3",
		Attributes: map[string]interface{}{
			"service.name": "mongodb",
			"binary":       "rundb",
		},
		Spans: []*testutil.OTLPSpan{otlpTestSpanConfig},
	},
	{
		LibName:    "othername",
		LibVersion: "v1.2.0",
		Attributes: map[string]interface{}{
			"service.name": "pylons",
			"binary":       "runweb",
		},
		Spans: []*testutil.OTLPSpan{otlpTestSpanConfig},
	},
})

func NewTestConfig(t *testing.T) *config.AgentConfig {
	cfg := config.New()
	attributesTranslator, err := attributes.NewTranslator(componenttest.NewNopTelemetrySettings())
	require.NoError(t, err)
	cfg.OTLPReceiver.AttributesTranslator = attributesTranslator
	return cfg
}

func NewBenchmarkTestConfig(b *testing.B) *config.AgentConfig {
	cfg := config.New()
	attributesTranslator, err := attributes.NewTranslator(componenttest.NewNopTelemetrySettings())
	require.NoError(b, err)
	cfg.OTLPReceiver.AttributesTranslator = attributesTranslator
	return cfg
}

func TestOTLPMetrics(t *testing.T) {
	t.Run("ReceiveResourceSpansV1", func(t *testing.T) {
		testOTLPMetrics(false, t)
	})

	t.Run("ReceiveResourceSpansV2", func(t *testing.T) {
		testOTLPMetrics(true, t)
	})
}

// newOTLPTestReceiver returns an OTLPReceiver that sends V1 payloads down out. The deprecated
// disable_receive_resource_spans_v2 feature only applies to a receiver with a legacy channel, so
// when cfg sets it, the receiver gets one, and the legacy payloads it sends are converted with
// ConvertToIdx and forwarded to out. This lets the tests check the output of both the legacy and
// the V2 receivers in the V1 format.
func newOTLPTestReceiver(t testing.TB, out chan<- *PayloadV1, cfg *config.AgentConfig, statsd statsd.ClientInterface) *OTLPReceiver {
	t.Helper()
	if !cfg.HasFeature("disable_receive_resource_spans_v2") {
		return NewOTLPReceiverV1(out, cfg, statsd, &timing.NoopReporter{})
	}
	legacyOut := make(chan *Payload, cap(out))
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case p := <-legacyOut:
				v1 := &PayloadV1{
					Source:                 p.Source,
					ClientComputedTopLevel: p.ClientComputedTopLevel,
					ClientComputedStats:    p.ClientComputedStats,
					ClientDroppedP0s:       p.ClientDroppedP0s,
					ProcessTags:            p.ProcessTags,
					ContainerTags:          p.ContainerTags,
					TracerPayload:          ConvertToIdx(p.TracerPayload, ""),
				}
				select {
				case out <- v1:
				case <-stop:
					return
				}
			case <-stop:
				return
			}
		}
	}()
	t.Cleanup(func() {
		close(stop)
		<-done
	})
	return NewOTLPReceiverWithLegacyOut(out, legacyOut, cfg, statsd, &timing.NoopReporter{})
}

func testOTLPMetrics(enableReceiveResourceSpansV2 bool, t *testing.T) {
	t.Helper()
	assert := assert.New(t)
	cfg := NewTestConfig(t)
	cfg.AgentVersion = "v1.0.0"
	cfg.Hostname = "test-host"
	if !enableReceiveResourceSpansV2 {
		cfg.Features["disable_receive_resource_spans_v2"] = struct{}{}
	}
	stats := &teststatsd.Client{}

	out := make(chan *PayloadV1, 1)
	rcv := newOTLPTestReceiver(t, out, cfg, stats)
	req := testutil.NewOTLPTracesRequest([]testutil.OTLPResourceSpan{
		{
			LibName:    "libname",
			LibVersion: "1.2",
			Attributes: map[string]interface{}{},
			Spans: []*testutil.OTLPSpan{
				{Name: "1"},
				{Name: "2"},
				{Name: "3"},
			},
		},
		{
			LibName:    "other-libname",
			LibVersion: "2.1",
			Attributes: map[string]interface{}{},
			Spans: []*testutil.OTLPSpan{
				{Name: "4", TraceID: [16]byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1}},
				{Name: "5", TraceID: [16]byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 2}},
			},
		},
	})

	stop := make(chan struct{})
	go func() {
		for {
			select {
			case <-out:
			case <-stop:
				return
			}
		}
	}()
	defer close(stop)

	rcv.Export(context.Background(), req)

	calls := stats.CountCalls
	assert.Equal(5, len(calls))
	assert.Contains(calls, teststatsd.MetricsArgs{Name: "datadog.trace_agent.otlp.spans", Value: 3, Tags: []string{"tracer_version:otlp-", "endpoint_version:opentelemetry_grpc_v1"}, Rate: 1})
	assert.Contains(calls, teststatsd.MetricsArgs{Name: "datadog.trace_agent.otlp.spans", Value: 2, Tags: []string{"tracer_version:otlp-", "endpoint_version:opentelemetry_grpc_v1"}, Rate: 1})
	assert.Contains(calls, teststatsd.MetricsArgs{Name: "datadog.trace_agent.otlp.traces", Value: 1, Tags: []string{"tracer_version:otlp-", "endpoint_version:opentelemetry_grpc_v1"}, Rate: 1})
	assert.Contains(calls, teststatsd.MetricsArgs{Name: "datadog.trace_agent.otlp.traces", Value: 2, Tags: []string{"tracer_version:otlp-", "endpoint_version:opentelemetry_grpc_v1"}, Rate: 1})
	assert.Contains(calls, teststatsd.MetricsArgs{Name: "datadog.trace_agent.otlp.payload", Value: 1, Tags: []string{"endpoint_version:opentelemetry_grpc_v1"}, Rate: 1})
}

func TestOTLPNameRemapping(t *testing.T) {
	t.Run("ReceiveResourceSpansV1", func(t *testing.T) {
		testOTLPNameRemapping(false, t)
	})

	t.Run("ReceiveResourceSpansV2", func(t *testing.T) {
		testOTLPNameRemapping(true, t)
	})
}

func testOTLPNameRemapping(enableReceiveResourceSpansV2 bool, t *testing.T) {
	t.Helper()
	cfg := NewTestConfig(t)
	if !enableReceiveResourceSpansV2 {
		cfg.Features["disable_receive_resource_spans_v2"] = struct{}{}
	}
	cfg.OTLPReceiver.SpanNameRemappings = map[string]string{"libname.unspecified": "new"}
	out := make(chan *PayloadV1, 1)
	rcv := newOTLPTestReceiver(t, out, cfg, &statsd.NoOpClient{})
	rcv.ReceiveResourceSpans(context.Background(), testutil.NewOTLPTracesRequest([]testutil.OTLPResourceSpan{
		{
			LibName:    "libname",
			LibVersion: "1.2",
			Attributes: map[string]interface{}{},
			Spans: []*testutil.OTLPSpan{
				{Name: "asd"},
			},
		},
	}).Traces().ResourceSpans().At(0), http.Header{}, nil)
	timeout := time.After(500 * time.Millisecond)
	select {
	case <-timeout:
		t.Fatal("timed out")
	case p := <-out:
		assert.Equal(t, "new", p.TracerPayload.Chunks[0].Spans[0].Name())
	}
}

// TestOTLPSampleRateFromTracestate verifies that a head-based sampling
// probability encoded in the W3C tracestate (ot=th:8 → 50%) is decoded during
// OTLP ingestion and set as _sample_rate=0.5 on the emitted idx.InternalSpan,
// so the downstream Concentrator scales APM stats by the head-sampling weight.
// Covers the V2 (transform.OtelSpanToIdxSpanWithConvertedFields) receiver path.
func TestOTLPSampleRateFromTracestate(t *testing.T) {
	cfg := NewTestConfig(t)
	out := make(chan *PayloadV1, 1)
	rcv := NewOTLPReceiverV1(out, cfg, &statsd.NoOpClient{}, &timing.NoopReporter{})
	rcv.ReceiveResourceSpans(context.Background(), testutil.NewOTLPTracesRequest([]testutil.OTLPResourceSpan{
		{
			LibName:    "libname",
			LibVersion: "1.2",
			Attributes: map[string]interface{}{},
			Spans: []*testutil.OTLPSpan{
				{Name: "sampled", TraceState: "ot=th:8"},
			},
		},
	}).Traces().ResourceSpans().At(0), http.Header{}, nil)
	timeout := time.After(500 * time.Millisecond)
	select {
	case <-timeout:
		t.Fatal("timed out")
	case p := <-out:
		span := p.TracerPayload.Chunks[0].Spans[0]
		assert.Equal(t, "ot=th:8", idxSpanMeta(span, "w3c.tracestate"))
		rate, ok := idxDoubleAttribute(span, "_sample_rate")
		require.True(t, ok, "_sample_rate must be set from tracestate")
		assert.InDelta(t, 0.5, rate, 1e-9)
	}
}

func TestOTLPSpanNameV2(t *testing.T) {
	t.Run("ReceiveResourceSpansV1", func(t *testing.T) {
		testOTLPSpanNameV2(false, t)
	})

	t.Run("ReceiveResourceSpansV2", func(t *testing.T) {
		testOTLPSpanNameV2(true, t)
	})
}

func testOTLPSpanNameV2(enableReceiveResourceSpansV2 bool, t *testing.T) {
	t.Helper()
	cfg := NewTestConfig(t)
	if !enableReceiveResourceSpansV2 {
		cfg.Features["disable_receive_resource_spans_v2"] = struct{}{}
	}
	out := make(chan *PayloadV1, 1)
	rcv := newOTLPTestReceiver(t, out, cfg, &statsd.NoOpClient{})
	require := require.New(t)
	for _, tt := range []struct {
		in []testutil.OTLPResourceSpan
		fn func(*idx.InternalTracerPayload)
	}{
		{
			in: []testutil.OTLPResourceSpan{
				{
					LibName:    "libname",
					LibVersion: "1.2",
					Attributes: map[string]interface{}{},
					Spans: []*testutil.OTLPSpan{{
						Attributes: map[string]interface{}{string(semconv.ContainerIDKey): "http.method"},
					}},
				},
			},
			fn: func(out *idx.InternalTracerPayload) {
				require.Equal("Internal", out.Chunks[0].Spans[0].Name())
			},
		},
		{
			in: []testutil.OTLPResourceSpan{
				{
					LibName:    "libname",
					LibVersion: "1.2",
					Attributes: map[string]interface{}{},
					Spans: []*testutil.OTLPSpan{
						{
							Kind:       ptrace.SpanKindServer,
							Attributes: map[string]interface{}{string(semconv.HTTPMethodKey): "GET"},
						},
					},
				},
			},
			fn: func(out *idx.InternalTracerPayload) {
				require.Equal("http.server.request", out.Chunks[0].Spans[0].Name())
			},
		},
		{
			in: []testutil.OTLPResourceSpan{
				{
					LibName:    "libname",
					LibVersion: "1.2",
					Attributes: map[string]interface{}{},
					Spans: []*testutil.OTLPSpan{
						{
							Kind:       ptrace.SpanKindClient,
							Attributes: map[string]interface{}{string(semconv.HTTPMethodKey): "GET"},
						},
					},
				},
			},
			fn: func(out *idx.InternalTracerPayload) {
				require.Equal("http.client.request", out.Chunks[0].Spans[0].Name())
			},
		},
		{
			in: []testutil.OTLPResourceSpan{
				{
					LibName:    "libname",
					LibVersion: "1.2",
					Attributes: map[string]interface{}{},
					Spans: []*testutil.OTLPSpan{
						{
							Kind:       ptrace.SpanKindClient,
							Attributes: map[string]interface{}{string(semconv.DBSystemKey): "mysql"},
						},
					},
				},
			},
			fn: func(out *idx.InternalTracerPayload) {
				require.Equal("mysql.query", out.Chunks[0].Spans[0].Name())
			},
		},
		{
			in: []testutil.OTLPResourceSpan{
				{
					LibName:    "libname",
					LibVersion: "1.2",
					Attributes: map[string]interface{}{},
					Spans: []*testutil.OTLPSpan{
						{
							Attributes: map[string]interface{}{string(semconv.DBSystemKey): "mysql"},
						},
					},
				},
			},
			fn: func(out *idx.InternalTracerPayload) {
				require.Equal("Internal", out.Chunks[0].Spans[0].Name())
			},
		},
		{
			in: []testutil.OTLPResourceSpan{
				{
					LibName:    "libname",
					LibVersion: "1.2",
					Attributes: map[string]interface{}{},
					Spans: []*testutil.OTLPSpan{
						{
							Attributes: map[string]interface{}{string(semconv.MessagingSystemKey): "kafka"},
						},
					},
				},
			},
			fn: func(out *idx.InternalTracerPayload) {
				require.Equal("Internal", out.Chunks[0].Spans[0].Name())
			},
		},
		{
			in: []testutil.OTLPResourceSpan{
				{
					LibName:    "libname",
					LibVersion: "1.2",
					Attributes: map[string]interface{}{},
					Spans: []*testutil.OTLPSpan{
						{
							Attributes: map[string]interface{}{
								string(semconv.MessagingSystemKey):    "kafka",
								string(semconv.MessagingOperationKey): "send",
							},
						},
					},
				},
			},
			fn: func(out *idx.InternalTracerPayload) {
				require.Equal("Internal", out.Chunks[0].Spans[0].Name())
			},
		},
		{
			in: []testutil.OTLPResourceSpan{
				{
					LibName:    "libname",
					LibVersion: "1.2",
					Attributes: map[string]interface{}{},
					Spans: []*testutil.OTLPSpan{
						{
							Kind: ptrace.SpanKindClient,
							Attributes: map[string]interface{}{
								string(semconv.MessagingSystemKey):    "kafka",
								string(semconv.MessagingOperationKey): "send",
							},
						},
					},
				},
			},
			fn: func(out *idx.InternalTracerPayload) {
				require.Equal("kafka.send", out.Chunks[0].Spans[0].Name())
			},
		},
		{
			in: []testutil.OTLPResourceSpan{
				{
					LibName:    "libname",
					LibVersion: "1.2",
					Attributes: map[string]interface{}{},
					Spans: []*testutil.OTLPSpan{
						{
							Kind: ptrace.SpanKindServer,
							Attributes: map[string]interface{}{
								string(semconv.RPCSystemKey): "aws-api",
							},
						},
					},
				},
			},
			fn: func(out *idx.InternalTracerPayload) {
				// V2 goes through transform.OtelSpanToIdxSpanWithConvertedFields, which
				// normalizes the name (dashes become underscores); V1 uses the legacy
				// convertSpan path, which does not.
				if enableReceiveResourceSpansV2 {
					require.Equal("aws_api.server.request", out.Chunks[0].Spans[0].Name())
				} else {
					require.Equal("aws-api.server.request", out.Chunks[0].Spans[0].Name())
				}
			},
		},
		{
			in: []testutil.OTLPResourceSpan{
				{
					LibName:    "libname",
					LibVersion: "1.2",
					Attributes: map[string]interface{}{},
					Spans: []*testutil.OTLPSpan{
						{
							Kind: ptrace.SpanKindClient,
							Attributes: map[string]interface{}{
								string(semconv.RPCSystemKey): "aws-api",
							},
						},
					},
				},
			},
			fn: func(out *idx.InternalTracerPayload) {
				require.Equal("aws.client.request", out.Chunks[0].Spans[0].Name())
			},
		},
		{
			in: []testutil.OTLPResourceSpan{
				{
					LibName:    "libname",
					LibVersion: "1.2",
					Attributes: map[string]interface{}{},
					Spans: []*testutil.OTLPSpan{
						{
							Kind: ptrace.SpanKindClient,
							Attributes: map[string]interface{}{
								string(semconv.RPCSystemKey): "aws-api",
							},
						},
					},
				},
			},
			fn: func(out *idx.InternalTracerPayload) {
				require.Equal("aws.client.request", out.Chunks[0].Spans[0].Name())
			},
		},
		{
			in: []testutil.OTLPResourceSpan{
				{
					LibName:    "libname",
					LibVersion: "1.2",
					Attributes: map[string]interface{}{},
					Spans: []*testutil.OTLPSpan{
						{
							Kind: ptrace.SpanKindClient,
							Attributes: map[string]interface{}{
								string(semconv.RPCSystemKey):  "aws-api",
								string(semconv.RPCServiceKey): "s3",
							},
						},
					},
				},
			},
			fn: func(out *idx.InternalTracerPayload) {
				require.Equal("aws.s3.request", out.Chunks[0].Spans[0].Name())
			},
		},
		{
			in: []testutil.OTLPResourceSpan{
				{
					LibName:    "libname",
					LibVersion: "1.2",
					Attributes: map[string]interface{}{},
					Spans: []*testutil.OTLPSpan{
						{
							Kind: ptrace.SpanKindClient,
							Attributes: map[string]interface{}{
								string(semconv.RPCSystemKey): "grpc",
							},
						},
					},
				},
			},
			fn: func(out *idx.InternalTracerPayload) {
				require.Equal("grpc.client.request", out.Chunks[0].Spans[0].Name())
			},
		},
		{
			in: []testutil.OTLPResourceSpan{
				{
					LibName:    "libname",
					LibVersion: "1.2",
					Attributes: map[string]interface{}{},
					Spans: []*testutil.OTLPSpan{
						{
							Kind: ptrace.SpanKindServer,
							Attributes: map[string]interface{}{
								string(semconv.RPCSystemKey): "grpc",
							},
						},
					},
				},
			},
			fn: func(out *idx.InternalTracerPayload) {
				require.Equal("grpc.server.request", out.Chunks[0].Spans[0].Name())
			},
		},
		{
			in: []testutil.OTLPResourceSpan{
				{
					LibName:    "libname",
					LibVersion: "1.2",
					Attributes: map[string]interface{}{},
					Spans: []*testutil.OTLPSpan{
						{
							Kind: ptrace.SpanKindClient,
							Attributes: map[string]interface{}{
								string(semconv.FaaSInvokedProviderKey): "gcp",
								string(semconv.FaaSInvokedNameKey):     "foo",
							},
						},
					},
				},
			},
			fn: func(out *idx.InternalTracerPayload) {
				require.Equal("gcp.foo.invoke", out.Chunks[0].Spans[0].Name())
			},
		},
		{
			in: []testutil.OTLPResourceSpan{
				{
					LibName:    "libname",
					LibVersion: "1.2",
					Attributes: map[string]interface{}{},
					Spans: []*testutil.OTLPSpan{
						{
							Attributes: map[string]interface{}{
								string(semconv.FaaSInvokedProviderKey): "gcp",
								string(semconv.FaaSInvokedNameKey):     "foo",
							},
						},
					},
				},
			},
			fn: func(out *idx.InternalTracerPayload) {
				require.Equal("Internal", out.Chunks[0].Spans[0].Name())
			},
		},
		{
			in: []testutil.OTLPResourceSpan{
				{
					LibName:    "libname",
					LibVersion: "1.2",
					Attributes: map[string]interface{}{},
					Spans: []*testutil.OTLPSpan{
						{
							Kind: ptrace.SpanKindServer,
							Attributes: map[string]interface{}{
								string(semconv.FaaSTriggerKey): "timer",
							},
						},
					},
				},
			},
			fn: func(out *idx.InternalTracerPayload) {
				require.Equal("timer.invoke", out.Chunks[0].Spans[0].Name())
			},
		},
		{
			in: []testutil.OTLPResourceSpan{
				{
					LibName:    "libname",
					LibVersion: "1.2",
					Attributes: map[string]interface{}{},
					Spans: []*testutil.OTLPSpan{
						{
							Attributes: map[string]interface{}{
								string(semconv.FaaSTriggerKey): "timer",
							},
						},
					},
				},
			},
			fn: func(out *idx.InternalTracerPayload) {
				require.Equal("Internal", out.Chunks[0].Spans[0].Name())
			},
		},
		{
			in: []testutil.OTLPResourceSpan{
				{
					LibName:    "libname",
					LibVersion: "1.2",
					Attributes: map[string]interface{}{},
					Spans: []*testutil.OTLPSpan{
						{
							Attributes: map[string]interface{}{
								"graphql.operation.type": "query",
							},
						},
					},
				},
			},
			fn: func(out *idx.InternalTracerPayload) {
				require.Equal("graphql.server.request", out.Chunks[0].Spans[0].Name())
			},
		},
		{
			in: []testutil.OTLPResourceSpan{
				{
					LibName:    "libname",
					LibVersion: "1.2",
					Attributes: map[string]interface{}{},
					Spans: []*testutil.OTLPSpan{
						{
							Kind: ptrace.SpanKindServer,
							Attributes: map[string]interface{}{
								"network.protocol.name": "tcp",
							},
						},
					},
				},
			},
			fn: func(out *idx.InternalTracerPayload) {
				require.Equal("tcp.server.request", out.Chunks[0].Spans[0].Name())
			},
		},
		{
			in: []testutil.OTLPResourceSpan{
				{
					LibName:    "libname",
					LibVersion: "1.2",
					Attributes: map[string]interface{}{},
					Spans: []*testutil.OTLPSpan{
						{
							Kind:       ptrace.SpanKindServer,
							Attributes: map[string]interface{}{},
						},
					},
				},
			},
			fn: func(out *idx.InternalTracerPayload) {
				require.Equal("server.request", out.Chunks[0].Spans[0].Name())
			},
		},
	} {
		t.Run("", func(t *testing.T) {
			rspans := testutil.NewOTLPTracesRequest(tt.in).Traces().ResourceSpans().At(0)
			rcv.ReceiveResourceSpans(context.Background(), rspans, http.Header{}, nil)
			timeout := time.After(500 * time.Millisecond)
			select {
			case <-timeout:
				t.Fatal("timed out")
			case p := <-out:
				tt.fn(p.TracerPayload)
			}
		})
	}
}

func TestCreateChunks(t *testing.T) {
	tests := []struct {
		enableReceiveResourceSpansV2 bool
		probabilisticSamplerEnabled  bool
	}{
		{
			enableReceiveResourceSpansV2: false,
			probabilisticSamplerEnabled:  false,
		},
		{
			enableReceiveResourceSpansV2: true,
			probabilisticSamplerEnabled:  false,
		},
		{
			enableReceiveResourceSpansV2: false,
			probabilisticSamplerEnabled:  true,
		},
		{
			enableReceiveResourceSpansV2: true,
			probabilisticSamplerEnabled:  true,
		},
	}
	for _, tt := range tests {
		var names []string
		if tt.enableReceiveResourceSpansV2 {
			names = append(names, "ReceiveResourceSpansV2")
		} else {
			names = append(names, "ReceiveResourceSpansV1")
		}
		if tt.probabilisticSamplerEnabled {
			names = append(names, "ProbabilisticSamplerEnabled")
		} else {
			names = append(names, "ProbabilisticSamplerDisabled")
		}
		t.Run(strings.Join(names, " "), func(t *testing.T) {
			cfg := NewTestConfig(t)
			if !tt.enableReceiveResourceSpansV2 {
				cfg.Features["disable_receive_resource_spans_v2"] = struct{}{}
			}
			cfg.OTLPReceiver.ProbabilisticSampling = 50
			cfg.ProbabilisticSamplerEnabled = tt.probabilisticSamplerEnabled
			o := NewOTLPReceiverV1(nil, cfg, &statsd.NoOpClient{}, &timing.NoopReporter{})
			const (
				traceID1 = 123           // sampled by 50% rate
				traceID2 = 1237892138897 // not sampled by 50% rate
				traceID3 = 1237892138898 // not sampled by 50% rate
				traceID4 = 1237892138899 // tracer-provided dm on a non-first span
				traceID5 = 1237892138900 // tracer-provided dm only in the W3C tracestate
				traceID6 = 1237892138901 // malformed tracer-provided dm
			)
			traces := map[uint64]pb.Trace{
				traceID1: {{TraceID: traceID1, SpanID: 1}, {TraceID: traceID1, SpanID: 2}},
				traceID2: {{TraceID: traceID2, SpanID: 1}, {TraceID: traceID2, SpanID: 2}},
				traceID3: {{TraceID: traceID3, SpanID: 1}, {TraceID: traceID3, SpanID: 2}},
				traceID4: {{TraceID: traceID4, SpanID: 1}, {TraceID: traceID4, SpanID: 2, Meta: map[string]string{"_dd.p.dm": "-12"}}},
				traceID5: {{TraceID: traceID5, SpanID: 1, Meta: map[string]string{"w3c.tracestate": "dd=s:2;t.dm:-11,foo=bar"}}, {TraceID: traceID5, SpanID: 2}},
				traceID6: {{TraceID: traceID6, SpanID: 1}, {TraceID: traceID6, SpanID: 2, Meta: map[string]string{"_dd.p.dm": "abc"}}},
			}
			priorities := map[uint64]sampler.SamplingPriority{
				traceID3: sampler.PriorityUserKeep,
				traceID4: sampler.PriorityUserKeep,
				traceID5: sampler.PriorityUserKeep,
				traceID6: sampler.PriorityUserKeep,
			}
			chunks := o.createChunks(traces, priorities)
			require.Len(t, chunks, len(traces))
			for _, c := range chunks {
				if tt.probabilisticSamplerEnabled {
					require.Emptyf(t, c.Spans[0].Meta["_dd.p.dm"], "decision maker must be empty")
					require.Equalf(t, int32(sampler.PriorityNone), c.Priority, "priority must be none")
				} else {
					id := c.Spans[0].TraceID
					require.ElementsMatch(t, c.Spans, traces[id])
					require.Equal(t, "0.50", c.Tags["_dd.otlp_sr"])
					switch id {
					case traceID1:
						require.Equal(t, "-9", c.Spans[0].Meta["_dd.p.dm"], "traceID1: dm must be -9")
						require.Equal(t, int32(1), c.Priority, "traceID1: priority must be 1")
					case traceID2:
						require.Empty(t, c.Spans[0].Meta["_dd.p.dm"], "traceID2: dm must be empty")
						require.Equal(t, int32(0), c.Priority, "traceID2: priority must be 0")
					case traceID3:
						require.Equal(t, "-4", c.Spans[0].Meta["_dd.p.dm"], "traceID3: dm must be -4")
						require.Equal(t, int32(2), c.Priority, "traceID3: priority must be 2")
					case traceID4:
						require.Equal(t, "-12", c.Spans[0].Meta["_dd.p.dm"], "traceID4: tracer dm must be preserved")
					case traceID5:
						require.Equal(t, "-11", c.Spans[0].Meta["_dd.p.dm"], "traceID5: tracestate dm must be preserved")
					case traceID6:
						require.Equal(t, "-4", c.Spans[0].Meta["_dd.p.dm"], "traceID6: malformed dm must fall back to -4")
					}
				}
			}
		})
	}
}

// TestCreateChunksDecisionMakerOnlyOnKeep checks that createChunks sets the `_dd.p.dm` decision
// maker only for the keep priorities (1 and 2): a user priority outside of them, such as 3, is kept
// on the chunk as is, without a decision maker.
func TestCreateChunksDecisionMakerOnlyOnKeep(t *testing.T) {
	cfg := NewTestConfig(t)
	cfg.ProbabilisticSamplerEnabled = false // otherwise no sampling decision is made here
	o := NewOTLPReceiver(nil, cfg, &statsd.NoOpClient{}, &timing.NoopReporter{})
	traces := map[uint64]pb.Trace{
		1: {{TraceID: 1, SpanID: 1}},
		2: {{TraceID: 2, SpanID: 1}},
		3: {{TraceID: 3, SpanID: 1}},
		4: {{TraceID: 4, SpanID: 1}},
	}
	priorities := map[uint64]sampler.SamplingPriority{
		1: sampler.PriorityAutoKeep,
		2: sampler.PriorityUserKeep,
		3: sampler.SamplingPriority(3),
		4: sampler.PriorityUserDrop,
	}
	chunks := o.createChunks(traces, priorities)
	require.Len(t, chunks, len(traces))
	for _, c := range chunks {
		id := c.Spans[0].TraceID
		require.Equal(t, int32(priorities[id]), c.Priority, "trace %d: priority", id)
		dm, ok := c.Spans[0].Meta["_dd.p.dm"]
		if id == 1 || id == 2 {
			require.Equal(t, "-4", dm, "trace %d: a keep priority must set the decision maker", id)
		} else {
			require.False(t, ok, "trace %d: a priority that isn't a keep priority must not set the decision maker, got %q", id, dm)
		}
	}
}

// TestReceiveResourceSpansV2ChunkGrouping checks that receiveResourceSpansV2 creates one chunk per
// trace, even when the spans of a trace aren't adjacent. The order of the chunks is unspecified.
func TestReceiveResourceSpansV2ChunkGrouping(t *testing.T) {
	traceID := func(n byte) [16]byte { return [16]byte{15: n} }
	var spans []*testutil.OTLPSpan
	for i, tid := range []byte{3, 1, 3, 2, 1, 3} {
		spans = append(spans, &testutil.OTLPSpan{TraceID: traceID(tid), SpanID: [8]byte{7: byte(i + 1)}, Name: "span"})
	}
	rspans := testutil.NewOTLPTracesRequest([]testutil.OTLPResourceSpan{
		{LibName: "libname", LibVersion: "1.2", Spans: spans},
	}).Traces().ResourceSpans().At(0)
	o := NewOTLPReceiver(nil, NewTestConfig(t), &statsd.NoOpClient{}, &timing.NoopReporter{})
	p, _ := o.receiveResourceSpansV2(context.Background(), rspans, false, nil)
	spansByTrace := map[uint64]int{}
	for _, c := range p.TracerPayload.Chunks {
		for _, sp := range c.Spans {
			assert.Equal(t, c.Spans[0].TraceID, sp.TraceID, "every span of a chunk must belong to its trace")
		}
		spansByTrace[c.Spans[0].TraceID] = len(c.Spans)
	}
	assert.Len(t, p.TracerPayload.Chunks, 3)
	assert.Equal(t, map[uint64]int{1: 2, 2: 1, 3: 3}, spansByTrace)
}

func TestOTLPReceiveResourceSpans(t *testing.T) {
	t.Run("ReceiveResourceSpansV1", func(t *testing.T) {
		testOTLPReceiveResourceSpans(false, t)
	})

	t.Run("ReceiveResourceSpansV2", func(t *testing.T) {
		testOTLPReceiveResourceSpans(true, t)
	})
}

func TestOTLPReceiveStructuredBytes(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		t.Run(fmt.Sprintf("legacy=%t", legacy), func(t *testing.T) {
			cfg := NewTestConfig(t)
			if legacy {
				cfg.Features["disable_receive_resource_spans_v2"] = struct{}{}
			}
			out := make(chan *Payload, 1)
			rcv := NewOTLPReceiver(out, cfg, &statsd.NoOpClient{}, &timing.NoopReporter{})
			report := []byte{0x81, 0xa8, 't', 'r', 'i', 'g', 'g', 'e', 'r', 's', 0x90}
			rspans := testutil.NewOTLPTracesRequest([]testutil.OTLPResourceSpan{{
				Attributes: map[string]interface{}{"telemetry.sdk.name": "opentelemetry", "appsec": "resource fallback"},
				Spans: []*testutil.OTLPSpan{{Attributes: map[string]interface{}{
					"appsec.event": "true", "_dd.appsec.enabled": 1,
				}}},
			}}).Traces().ResourceSpans().At(0)
			inputSpan := rspans.ScopeSpans().At(0).Spans().At(0)
			inputSpan.Attributes().PutEmptyBytes("appsec").FromRaw(report)
			inputSpan.Attributes().PutEmptyBytes("_dd.stack").FromRaw(report)
			inputSpan.Attributes().PutEmptyBytes("custom.report").FromRaw(report)
			if legacy {
				inputSpan.Attributes().PutStr("http.request.method", "GET")
				inputSpan.Attributes().PutEmptyBytes("http.method").FromRaw([]byte{1})
			}
			_, err := rcv.ReceiveResourceSpans(context.Background(), rspans, http.Header{}, nil)
			require.NoError(t, err)
			select {
			case p := <-out:
				require.Len(t, p.TracerPayload.Chunks, 1)
				require.Len(t, p.TracerPayload.Chunks[0].Spans, 1)
				span := p.TracerPayload.Chunks[0].Spans[0]
				assert.Equal(t, report, span.MetaStruct["appsec"])
				assert.Equal(t, report, span.MetaStruct["_dd.stack"])
				assert.NotContains(t, span.MetaStruct, "custom.report")
				assert.Equal(t, "gah0cmlnZ2Vyc5A=", span.Meta["custom.report"])
				assert.NotContains(t, span.Meta, "appsec")
				assert.Equal(t, "true", span.Meta["appsec.event"])
				assert.Equal(t, float64(1), span.Metrics["_dd.appsec.enabled"])
				if legacy {
					assert.Equal(t, "GET", span.Meta["http.method"])
				}
			default:
				t.Fatal("the OTLP receiver did not emit the converted trace")
			}
		})
	}
}

func testOTLPReceiveResourceSpans(enableReceiveResourceSpansV2 bool, t *testing.T) {
	t.Helper()
	cfg := NewTestConfig(t)
	if !enableReceiveResourceSpansV2 {
		cfg.Features["disable_receive_resource_spans_v2"] = struct{}{}
	}
	out := make(chan *PayloadV1, 1)
	rcv := newOTLPTestReceiver(t, out, cfg, &statsd.NoOpClient{})
	require := require.New(t)
	for _, tt := range []struct {
		enableReceiveResourceSpansV2 bool
		in                           []testutil.OTLPResourceSpan
		fn                           func(*idx.InternalTracerPayload)
	}{
		{
			in: []testutil.OTLPResourceSpan{
				{
					LibName:    "libname",
					LibVersion: "1.2",
					Attributes: map[string]interface{}{string(semconv.DeploymentEnvironmentKey): "depenv"},
				},
			},
			fn: func(out *idx.InternalTracerPayload) {
				require.Equal("depenv", out.Env())
			},
		},
		{
			in: []testutil.OTLPResourceSpan{
				{
					LibName:    "libname",
					LibVersion: "1.2",
					Attributes: map[string]interface{}{"deployment.environment.name": "staging"},
				},
			},
			fn: func(out *idx.InternalTracerPayload) {
				require.Equal("staging", out.Env())
			},
		},
		{
			in: []testutil.OTLPResourceSpan{
				{
					LibName:    "libname",
					LibVersion: "1.2",
					Attributes: map[string]interface{}{},
					Spans: []*testutil.OTLPSpan{
						{Attributes: map[string]interface{}{string(semconv.DeploymentEnvironmentKey): "spanenv"}},
					},
				},
			},
			fn: func(out *idx.InternalTracerPayload) {
				if !enableReceiveResourceSpansV2 {
					require.Equal("spanenv", out.Env())
				}
			},
		},
		{
			in: []testutil.OTLPResourceSpan{
				{
					LibName:    "libname",
					LibVersion: "1.2",
					Attributes: map[string]interface{}{},
					Spans: []*testutil.OTLPSpan{
						{Attributes: map[string]interface{}{"deployment.environment.name": "spanenv2"}},
					},
				},
			},
			fn: func(out *idx.InternalTracerPayload) {
				if !enableReceiveResourceSpansV2 {
					require.Equal("spanenv2", out.Env())
				}
			},
		},
		{
			in: []testutil.OTLPResourceSpan{
				{
					LibName:    "libname",
					LibVersion: "1.2",
					Attributes: map[string]interface{}{"_dd.hostname": "dd.host"},
				},
			},
			fn: func(out *idx.InternalTracerPayload) {
				if !enableReceiveResourceSpansV2 {
					require.Equal("dd.host", out.Hostname())
				}
			},
		},
		{
			in: []testutil.OTLPResourceSpan{
				{
					LibName:    "libname",
					LibVersion: "1.2",
					Attributes: map[string]interface{}{string(semconv.ContainerIDKey): "1234cid"},
				},
			},
			fn: func(out *idx.InternalTracerPayload) {
				require.Equal("1234cid", out.ContainerID())
			},
		},
		{
			in: []testutil.OTLPResourceSpan{
				{
					LibName:    "libname",
					LibVersion: "1.2",
					Attributes: map[string]interface{}{
						string(semconv.K8SPodUIDKey):          "1234cid",
						string(semconv.K8SJobNameKey):         "kubejob",
						string(semconv.ContainerImageNameKey): "lorem-ipsum",
						string(semconv.ContainerImageTagKey):  "v2.0",
						string("datadog.container.tag.team"):  "otel",
					},
					Spans: []*testutil.OTLPSpan{
						{
							TraceID: [16]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16},
							Name:    "first",
							Attributes: map[string]interface{}{
								// We should not fetch container tags from Span Attributes.
								string(semconv.K8SContainerNameKey): "lorem-ipsum",
							},
						},
						{
							TraceID: [16]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 17},
							SpanID:  [8]byte{10, 10, 11, 12, 13, 14, 15, 16},
							Name:    "second",
						},
					},
				},
			},
			fn: func(out *idx.InternalTracerPayload) {
				if !enableReceiveResourceSpansV2 {
					// V1 receiver uses k8s.pod.uid as a fallback for container ID.
					require.Equal("1234cid", out.ContainerID())
				} else {
					// V2 receiver with container tags v2 (default) does not.
					require.Empty(out.ContainerID())
				}
				require.Equal(map[string]string{
					"kube_job":   "kubejob",
					"image_name": "lorem-ipsum",
					"image_tag":  "v2.0",
					"team":       "otel",
				}, unflatten(idxPayloadTag(out, tagContainersTags)))
			},
		},
		{
			in: []testutil.OTLPResourceSpan{
				{
					LibName:    "libname",
					LibVersion: "1.2",
					Attributes: map[string]interface{}{},
					Spans: []*testutil.OTLPSpan{
						{Attributes: map[string]interface{}{string(semconv.K8SPodUIDKey): "123cid"}},
					},
				},
			},
			fn: func(out *idx.InternalTracerPayload) {
				if !enableReceiveResourceSpansV2 {
					require.Equal("123cid", out.ContainerID())
				} else {
					require.Empty(out.ContainerID())
				}
			},
		},
		{
			in: []testutil.OTLPResourceSpan{
				{
					LibName:    "libname",
					LibVersion: "1.2",
					Attributes: map[string]interface{}{},
					Spans: []*testutil.OTLPSpan{
						{Attributes: map[string]interface{}{string(semconv.ContainerIDKey): "23cid"}},
					},
				},
			},
			fn: func(out *idx.InternalTracerPayload) {
				if !enableReceiveResourceSpansV2 {
					require.Equal("23cid", out.ContainerID())
				} else {
					require.Empty(out.ContainerID())
				}
			},
		},
		{
			in: []testutil.OTLPResourceSpan{
				{
					Spans: []*testutil.OTLPSpan{
						{
							TraceID: [16]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16},
							Name:    "first",
						},
						{
							TraceID: [16]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 17},
							SpanID:  [8]byte{10, 10, 11, 12, 13, 14, 15, 16},
							Name:    "second",
						},
						{
							TraceID: [16]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 17},
							SpanID:  [8]byte{9, 10, 11, 12, 13, 14, 15, 16},
							Name:    "third",
						},
					},
				},
			},
			fn: func(out *idx.InternalTracerPayload) {
				require.Len(out.Chunks, 2)
				if len(out.Chunks[0].Spans) == 2 {
					// it seems the chunks ended up in the wrong order; that's fine
					// switch them to ensure assertions are correct
					out.Chunks[0], out.Chunks[1] = out.Chunks[1], out.Chunks[0]
				}
				require.Equal(uint64(0x90a0b0c0d0e0f10), out.Chunks[0].LegacyTraceID())
				require.Len(out.Chunks[1].Spans, 2)
			},
		},
		{
			in: []testutil.OTLPResourceSpan{
				{
					Spans: []*testutil.OTLPSpan{
						{
							TraceID:    [16]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16},
							Name:       "first",
							Attributes: map[string]interface{}{"_sampling_priority_v1": -1},
						},
						{
							TraceID:    [16]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 17},
							SpanID:     [8]byte{10, 10, 11, 12, 13, 14, 15, 16},
							Name:       "second",
							Attributes: map[string]interface{}{"_sampling_priority_v1": 2},
						},
						{
							TraceID:    [16]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 17},
							SpanID:     [8]byte{9, 10, 11, 12, 13, 14, 15, 16},
							Name:       "third",
							Attributes: map[string]interface{}{"_sampling_priority_v1": 3},
						},
						{
							TraceID:    [16]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 18},
							SpanID:     [8]byte{9, 10, 11, 12, 13, 14, 15, 16},
							Name:       "third",
							Attributes: map[string]interface{}{"_sampling_priority_v1": 0},
						},
						{
							TraceID: [16]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 19},
							SpanID:  [8]byte{9, 10, 11, 12, 13, 14, 15, 16},
							Name:    "third",
						},
					},
				},
			},
			fn: func(out *idx.InternalTracerPayload) {
				require.Len(out.Chunks, 4) // 4 traces total
				// expected priorities by TraceID
				traceIDPriority := map[uint64]int32{
					0x90a0b0c0d0e0f10: -1,
					0x90a0b0c0d0e0f11: 3,
					0x90a0b0c0d0e0f12: 0,
					0x90a0b0c0d0e0f13: 1,
				}
				for i := 0; i < 4; i++ {
					traceID := out.Chunks[i].LegacyTraceID()
					p, ok := traceIDPriority[traceID]
					require.True(ok, fmt.Sprintf("%v trace ID not found", traceID))
					require.Equal(p, out.Chunks[i].Priority)
				}
			},
		},
		{
			in: []testutil.OTLPResourceSpan{
				{
					Spans: []*testutil.OTLPSpan{
						{
							TraceID:    [16]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16},
							Name:       "first",
							Attributes: map[string]interface{}{"sampling.priority": -1},
						},
					},
				},
			},
			fn: func(out *idx.InternalTracerPayload) {
				require.Len(out.Chunks, 1)
				require.Equal(int32(-1), out.Chunks[0].Priority)
			},
		},
		{
			// a Datadog SDK exporting OTLP sends its own decision maker: it must be preserved
			in: []testutil.OTLPResourceSpan{
				{
					Spans: []*testutil.OTLPSpan{
						{
							TraceID:    [16]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16},
							Name:       "first",
							Attributes: map[string]interface{}{"_sampling_priority_v1": 2, "_dd.p.dm": "-12"},
						},
					},
				},
			},
			fn: func(out *idx.InternalTracerPayload) {
				require.Len(out.Chunks, 1)
				require.Equal(int32(2), out.Chunks[0].Priority)
				require.Equal("-12", idxSpanMeta(out.Chunks[0].Spans[0], "_dd.p.dm"))
				require.Equal(uint32(12), out.Chunks[0].SamplingMechanism())
			},
		},
		{
			// "-0", the tracer's startup fallback, loses to a real decision maker on another span
			in: []testutil.OTLPResourceSpan{
				{
					Spans: []*testutil.OTLPSpan{
						{
							TraceID:    [16]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16},
							Name:       "first",
							Attributes: map[string]interface{}{"_sampling_priority_v1": 2, "_dd.p.dm": "-0"},
						},
						{
							TraceID:    [16]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16},
							Name:       "second",
							Attributes: map[string]interface{}{"_dd.p.dm": "-3"},
						},
					},
				},
			},
			fn: func(out *idx.InternalTracerPayload) {
				require.Len(out.Chunks, 1)
				require.Equal(int32(2), out.Chunks[0].Priority)
				require.Equal("-3", idxSpanMeta(out.Chunks[0].Spans[0], "_dd.p.dm"))
				require.Equal(uint32(3), out.Chunks[0].SamplingMechanism())
			},
		},
	} {
		t.Run("", func(t *testing.T) {
			rspans := testutil.NewOTLPTracesRequest(tt.in).Traces().ResourceSpans().At(0)
			requireReceiverIdxParity(t, cfg, rspans, false)
			rcv.ReceiveResourceSpans(context.Background(), rspans, http.Header{}, nil)
			timeout := time.After(500 * time.Millisecond)
			select {
			case <-timeout:
				t.Fatal("timed out")
			case p := <-out:
				tt.fn(p.TracerPayload)
			}
		})
	}

	// testAndExpect tests the ReceiveResourceSpans method by feeding it the given spans and header and running
	// the fn function on the outputted payload. It waits for the payload up to 500ms after which it times out.
	testAndExpect := func(spans []testutil.OTLPResourceSpan, header http.Header, fn func(p *PayloadV1)) func(t *testing.T) {
		return func(t *testing.T) {
			rspans := testutil.NewOTLPTracesRequest(spans).Traces().ResourceSpans().At(0)
			rcv.ReceiveResourceSpans(context.Background(), rspans, header, nil)
			timeout := time.After(500 * time.Millisecond)
			select {
			case <-timeout:
				t.Fatal("timed out")
			case p := <-out:
				fn(p)
			}
		}
	}

	t.Run("ClientComputedStats", func(t *testing.T) {
		testSpans := [...][]testutil.OTLPResourceSpan{
			{
				{
					LibName:    "libname",
					LibVersion: "1.2",
					Attributes: map[string]interface{}{},
					Spans:      []*testutil.OTLPSpan{{Attributes: map[string]interface{}{string(semconv.K8SPodUIDKey): "123cid"}}},
				},
			},
			{
				{
					LibName:    "libname",
					LibVersion: "1.2",
					Attributes: map[string]interface{}{
						// these spans are marked as having had stats computed
						keyStatsComputed: "true",
					},
					Spans: []*testutil.OTLPSpan{{Attributes: map[string]interface{}{string(semconv.K8SPodUIDKey): "123cid"}}},
				},
			},
		}

		t.Run("default", testAndExpect(testSpans[0], http.Header{}, func(p *PayloadV1) {
			require.False(p.ClientComputedStats)
		}))

		t.Run("header", testAndExpect(testSpans[0], http.Header{
			header.ComputedStats: []string{"true"},
		}, func(p *PayloadV1) {
			require.True(p.ClientComputedStats)
		}))

		t.Run("resource", testAndExpect(testSpans[1], http.Header{}, func(p *PayloadV1) {
			require.True(p.ClientComputedStats)
		}))

		if enableReceiveResourceSpansV2 {
			// _dd.stats_computed = false (bool or string) overrides the header in V2 only.
			falseAttrSpans := []testutil.OTLPResourceSpan{{
				LibName:    "libname",
				LibVersion: "1.2",
				Attributes: map[string]interface{}{
					keyStatsComputed: false,
				},
				Spans: []*testutil.OTLPSpan{{Attributes: map[string]interface{}{string(semconv.K8SPodUIDKey): "123cid"}}},
			}}

			t.Run("resource_false_bool_no_header", testAndExpect(falseAttrSpans, http.Header{}, func(p *PayloadV1) {
				require.False(p.ClientComputedStats)
			}))

			t.Run("resource_false_bool_overrides_header", testAndExpect(falseAttrSpans, http.Header{
				header.ComputedStats: []string{"true"},
			}, func(p *PayloadV1) {
				require.False(p.ClientComputedStats)
			}))

			falseStringAttrSpans := []testutil.OTLPResourceSpan{{
				LibName:    "libname",
				LibVersion: "1.2",
				Attributes: map[string]interface{}{
					keyStatsComputed: "false",
				},
				Spans: []*testutil.OTLPSpan{{Attributes: map[string]interface{}{string(semconv.K8SPodUIDKey): "123cid"}}},
			}}

			t.Run("resource_false_string_overrides_header", testAndExpect(falseStringAttrSpans, http.Header{
				header.ComputedStats: []string{"true"},
			}, func(p *PayloadV1) {
				require.False(p.ClientComputedStats)
			}))
		}
	})

	t.Run("ClientComputedTopLevel", func(t *testing.T) {
		testSpans := []testutil.OTLPResourceSpan{{
			LibName:    "libname",
			LibVersion: "1.2",
			Attributes: map[string]interface{}{},
			Spans:      []*testutil.OTLPSpan{{Attributes: map[string]interface{}{string(semconv.K8SPodUIDKey): "123cid"}}},
		}}

		t.Run("default", testAndExpect(testSpans, http.Header{}, func(p *PayloadV1) {
			require.False(p.ClientComputedTopLevel)
		}))

		cfg.Features["enable_otlp_compute_top_level_by_span_kind"] = struct{}{}

		t.Run("withFeatureFlag", testAndExpect(testSpans, http.Header{}, func(p *PayloadV1) {
			require.True(p.ClientComputedTopLevel)
		}))

		t.Run("header", testAndExpect(testSpans, http.Header{
			header.ComputedTopLevel: []string{"true"},
		}, func(p *PayloadV1) {
			require.True(p.ClientComputedTopLevel)
		}))

		t.Run("headerWithFeatureFlag", testAndExpect(testSpans, http.Header{
			header.ComputedTopLevel: []string{"true"},
		}, func(p *PayloadV1) {
			require.True(p.ClientComputedTopLevel)
		}))
	})
}

// TestOTLPReceiveDoesNotHoistSDKOtlpExport guards the design invariant that the
// OTLP receiver never hoists "_dd.sdk.otlp_export" to TracerPayload.Tags. The
// OTLP receiver builds one payload from many resources, so hoisting one span's
// value would stamp it onto every chunk and mis-tag payloads mixing export
// modes. OTLP-origin spans carry the value in span meta only.
func TestOTLPReceiveDoesNotHoistSDKOtlpExport(t *testing.T) {
	cfg := NewTestConfig(t)
	out := make(chan *PayloadV1, 1)
	rcv := NewOTLPReceiverV1(out, cfg, &statsd.NoOpClient{}, &timing.NoopReporter{})

	rspans := testutil.NewOTLPTracesRequest([]testutil.OTLPResourceSpan{
		{
			LibName:    "libname",
			LibVersion: "1.2",
			// The value arrives the way an OTLP payload really carries it: as a
			// resource attribute and on the spans themselves.
			Attributes: map[string]interface{}{"_dd.sdk.otlp_export": "true"},
			Spans: []*testutil.OTLPSpan{
				{Name: "first", Attributes: map[string]interface{}{"_dd.sdk.otlp_export": "true"}},
				{Name: "second", Attributes: map[string]interface{}{"_dd.sdk.otlp_export": "true"}},
			},
		},
	}).Traces().ResourceSpans().At(0)
	rcv.ReceiveResourceSpans(context.Background(), rspans, http.Header{}, nil)

	select {
	case <-time.After(500 * time.Millisecond):
		t.Fatal("timed out")
	case p := <-out:
		tp := p.TracerPayload
		_, ok := tp.GetAttributeAsString("_dd.sdk.otlp_export")
		require.False(t, ok, "OTLP receiver must not populate the TracerPayload attribute _dd.sdk.otlp_export, got %#v", tp.Attributes)
		// The value is still reachable per-span, which is the OTLP carrier.
		require.NotEmpty(t, tp.Chunks)
		require.NotEmpty(t, tp.Chunks[0].Spans)
		require.Equal(t, "true", idxSpanMeta(tp.Chunks[0].Spans[0], "_dd.sdk.otlp_export"))
	}
}

// TestOTLPReceiveLegacyOut verifies that a receiver created with NewOTLPReceiverWithLegacyOut sends
// legacy payloads to legacyOut and nothing to out when the disable-convert-traces or the deprecated
// disable_receive_resource_spans_v2 feature is set, and V1 payloads to out otherwise. A receiver
// created with NewOTLPReceiverV1, without a legacy channel, ignores both features.
func TestOTLPReceiveLegacyOut(t *testing.T) {
	for _, receiver := range []struct {
		name         string
		features     []string
		alwaysLegacy bool // whether the receiver sends legacy payloads even without disable-convert-traces
	}{
		{name: "ReceiveResourceSpansV1", features: []string{"disable_receive_resource_spans_v2"}, alwaysLegacy: true},
		{name: "ReceiveResourceSpansV2"},
	} {
		for _, tt := range []struct {
			name         string
			convert      bool // whether disable-convert-traces is not set
			nilLegacyOut bool // whether the receiver is created with NewOTLPReceiverV1, without a legacy channel
		}{
			{name: "disable-convert-traces"},
			{name: "convert", convert: true},
			{name: "disable-convert-traces/nil-legacy-out", nilLegacyOut: true},
			{name: "convert/nil-legacy-out", convert: true, nilLegacyOut: true},
		} {
			wantLegacy := !tt.nilLegacyOut && (!tt.convert || receiver.alwaysLegacy)
			t.Run(receiver.name+"/"+tt.name, func(t *testing.T) {
				cfg := NewTestConfig(t)
				for _, f := range receiver.features {
					cfg.Features[f] = struct{}{}
				}
				if !tt.convert {
					cfg.Features["disable-convert-traces"] = struct{}{}
				}
				out := make(chan *PayloadV1, 1)
				legacyOut := make(chan *Payload, 1)
				var rcv *OTLPReceiver
				if tt.nilLegacyOut {
					rcv = NewOTLPReceiverV1(out, cfg, &statsd.NoOpClient{}, &timing.NoopReporter{})
				} else {
					rcv = NewOTLPReceiverWithLegacyOut(out, legacyOut, cfg, &statsd.NoOpClient{}, &timing.NoopReporter{})
				}
				rspans := testutil.NewOTLPTracesRequest([]testutil.OTLPResourceSpan{
					{
						LibName:    "libname",
						LibVersion: "1.2",
						Attributes: map[string]interface{}{string(semconv.DeploymentEnvironmentKey): "depenv"},
						Spans:      []*testutil.OTLPSpan{{Name: "first"}},
					},
				}).Traces().ResourceSpans().At(0)
				_, err := rcv.ReceiveResourceSpans(context.Background(), rspans, http.Header{}, nil)
				require.NoError(t, err)
				// ReceiveResourceSpans sends synchronously on the buffered channels, so the
				// payload, if any, is already there.
				if wantLegacy {
					require.Len(t, out, 0, "no V1 payload must be sent")
					require.Len(t, legacyOut, 1)
					p := <-legacyOut
					require.Equal(t, "depenv", p.TracerPayload.Env)
					require.Len(t, p.TracerPayload.Chunks, 1)
					require.Len(t, p.TracerPayload.Chunks[0].Spans, 1)
				} else {
					require.Len(t, legacyOut, 0, "no legacy payload must be sent")
					require.Len(t, out, 1)
					p := <-out
					require.Equal(t, "depenv", p.TracerPayload.Env())
					require.Len(t, p.TracerPayload.Chunks, 1)
					require.Len(t, p.TracerPayload.Chunks[0].Spans, 1)
				}
			})
		}
	}
}

// TestOTLPReceiveLegacyConstructor verifies that the deprecated NewOTLPReceiver constructor keeps
// its pre-V1 behavior: it always sends legacy (non-V1) payloads, whether or not the
// disable-convert-traces feature is set.
func TestOTLPReceiveLegacyConstructor(t *testing.T) {
	for _, convert := range []bool{false, true} {
		t.Run(fmt.Sprintf("convert=%v", convert), func(t *testing.T) {
			cfg := NewTestConfig(t)
			if !convert {
				cfg.Features["disable-convert-traces"] = struct{}{}
			}
			legacyOut := make(chan *Payload, 1)
			//nolint:staticcheck // SA1019: the deprecated constructor is the subject of this test
			rcv := NewOTLPReceiver(legacyOut, cfg, &statsd.NoOpClient{}, &timing.NoopReporter{})
			rspans := testutil.NewOTLPTracesRequest([]testutil.OTLPResourceSpan{
				{
					LibName:    "libname",
					LibVersion: "1.2",
					Attributes: map[string]interface{}{string(semconv.DeploymentEnvironmentKey): "depenv"},
					Spans:      []*testutil.OTLPSpan{{Name: "first"}},
				},
			}).Traces().ResourceSpans().At(0)
			_, err := rcv.ReceiveResourceSpans(context.Background(), rspans, http.Header{}, nil)
			require.NoError(t, err)
			require.Len(t, legacyOut, 1, "the deprecated constructor must send a legacy payload")
			p := <-legacyOut
			require.Equal(t, "depenv", p.TracerPayload.Env)
			require.Len(t, p.TracerPayload.Chunks, 1)
		})
	}
}

// idxSpanMeta returns the string attribute key of the span, the idx equivalent of the pb span
// Meta[key], or "" if the span has no such string attribute. The span fields promoted from Meta
// (env, version, component, span.kind) are not attributes: use the span getters for them.
func idxSpanMeta(span *idx.InternalSpan, key string) string {
	v, _ := idxStringAttribute(span, key)
	return v
}

// idxPayloadTag returns the string attribute key of the tracer payload, the idx equivalent of the pb
// tracer payload Tags[key], or "" if the payload has no such attribute.
func idxPayloadTag(tp *idx.InternalTracerPayload, key string) string {
	v, _ := tp.GetAttributeAsString(key)
	return v
}

func TestOTLPSetAttributes(t *testing.T) {
	t.Run("SetMetaOTLP", func(t *testing.T) {
		s := &pb.Span{Meta: make(map[string]string), Metrics: make(map[string]float64)}

		transform.SetMetaOTLP(s, "a", "b")
		require.Equal(t, "b", s.Meta["a"])

		transform.SetMetaOTLP(s, "operation.name", "on")
		require.Equal(t, "on", s.Name)

		transform.SetMetaOTLP(s, "service.name", "sn")
		require.Equal(t, "sn", s.Service)

		transform.SetMetaOTLP(s, "span.type", "st")
		require.Equal(t, "st", s.Type)

		transform.SetMetaOTLP(s, "analytics.event", "true")
		require.Equal(t, float64(1), s.Metrics[sampler.KeySamplingRateEventExtraction])

		transform.SetMetaOTLP(s, "analytics.event", "false")
		require.Equal(t, float64(0), s.Metrics[sampler.KeySamplingRateEventExtraction])
	})

	t.Run("SetMetricOTLP", func(t *testing.T) {
		s := &pb.Span{Meta: make(map[string]string), Metrics: make(map[string]float64)}

		transform.SetMetricOTLP(s, "a", 1)
		require.Equal(t, float64(1), s.Metrics["a"])

		transform.SetMetricOTLP(s, "sampling.priority", 2)
		require.Equal(t, float64(2), s.Metrics["_sampling_priority_v1"])

		transform.SetMetricOTLP(s, "_sampling_priority_v1", 3)
		require.Equal(t, float64(3), s.Metrics["_sampling_priority_v1"])
	})
}

func unflatten(str string) map[string]string {
	parts := strings.Split(str, ",")
	m := make(map[string]string, len(parts))
	if len(str) == 0 {
		return m
	}
	for _, p := range parts {
		parts2 := strings.SplitN(p, ":", 2)
		k := parts2[0]
		if k == "" {
			continue
		}
		if len(parts2) > 1 {
			m[k] = parts2[1]
		} else {
			m[k] = ""
		}
	}
	return m
}

func TestUnflatten(t *testing.T) {
	for in, out := range map[string]map[string]string{
		"a:b": {
			"a": "b",
		},
		"a:b,c:d": {
			"a": "b",
			"c": "d",
		},
		"a:b,c:d:e": {
			"a": "b",
			"c": "d:e",
		},
		"a:b,c": {
			"a": "b",
			"c": "",
		},
		"a:b,": {
			"a": "b",
		},
		"bogus": {
			"bogus": "",
		},
		"": {},
	} {
		t.Run("", func(t *testing.T) {
			assert.Equal(t, unflatten(in), out)
		})
	}
}

func TestOTLPHostname(t *testing.T) {
	t.Run("ReceiveResourceSpansV1", func(t *testing.T) {
		testOTLPHostname(false, t)
	})

	t.Run("ReceiveResourceSpansV2", func(t *testing.T) {
		testOTLPHostname(true, t)
	})
}

func testOTLPHostname(enableReceiveResourceSpansV2 bool, t *testing.T) {
	t.Helper()
	testcases := []struct {
		config, resource, span string
		out                    string
	}{
		{
			config:   "config-hostname",
			resource: "resource-hostname",
			span:     "span-hostname",
			out:      "resource-hostname",
		},
		{
			config: "config-hostname",
			out:    "config-hostname",
		},
	}

	if !enableReceiveResourceSpansV2 {
		testcases = append(testcases, struct {
			config, resource, span string
			out                    string
		}{
			config: "config-hostname",
			span:   "span-hostname",
			out:    "span-hostname",
		})
	}
	for _, tt := range testcases {
		cfg := NewTestConfig(t)
		if !enableReceiveResourceSpansV2 {
			cfg.Features["disable_receive_resource_spans_v2"] = struct{}{}
		}
		cfg.Hostname = tt.config
		out := make(chan *PayloadV1, 1)
		rcv := newOTLPTestReceiver(t, out, cfg, &statsd.NoOpClient{})
		rattr := map[string]interface{}{}
		if tt.resource != "" {
			rattr["datadog.host.name"] = tt.resource
		}
		sattr := map[string]interface{}{}
		if tt.span != "" {
			rattr["_dd.hostname"] = tt.span
		}
		src, _ := rcv.ReceiveResourceSpans(context.Background(), testutil.NewOTLPTracesRequest([]testutil.OTLPResourceSpan{
			{
				LibName:    "a",
				LibVersion: "1.2",
				Attributes: rattr,
				Spans:      []*testutil.OTLPSpan{{Attributes: sattr}},
			},
		}).Traces().ResourceSpans().At(0), http.Header{}, nil)
		assert.Equal(t, src.Kind, source.HostnameKind)
		assert.Equal(t, src.SourceIdentifier.Primary, tt.out)
		timeout := time.After(500 * time.Millisecond)
		select {
		case <-timeout:
			t.Fatal("timed out")
		case p := <-out:
			assert.Equal(t, tt.out, p.TracerPayload.Hostname())
		}
	}
}

func TestOTLPReceiver(t *testing.T) {
	t.Run("ReceiveResourceSpansV1", func(t *testing.T) {
		testOTLPReceiver(false, t)
	})

	t.Run("ReceiveResourceSpansV2", func(t *testing.T) {
		testOTLPReceiver(true, t)
	})
}

func testOTLPReceiver(enableReceiveResourceSpansV2 bool, t *testing.T) {
	t.Helper()
	t.Run("New", func(t *testing.T) {
		cfg := NewTestConfig(t)
		if !enableReceiveResourceSpansV2 {
			cfg.Features["disable_receive_resource_spans_v2"] = struct{}{}
		}
		assert.NotNil(t, NewOTLPReceiverV1(nil, cfg, &statsd.NoOpClient{}, &timing.NoopReporter{}).conf)
	})

	t.Run("Start/nil", func(t *testing.T) {
		cfg := NewTestConfig(t)
		if !enableReceiveResourceSpansV2 {
			cfg.Features["disable_receive_resource_spans_v2"] = struct{}{}
		}
		o := NewOTLPReceiverV1(nil, cfg, &statsd.NoOpClient{}, &timing.NoopReporter{})
		o.Start()
		defer o.Stop()
		assert.Nil(t, o.grpcsrv)
	})

	t.Run("Start/grpc", func(t *testing.T) {
		port := testutil.FreeTCPPort(t)
		cfg := NewTestConfig(t)
		if !enableReceiveResourceSpansV2 {
			cfg.Features["disable_receive_resource_spans_v2"] = struct{}{}
		}
		cfg.OTLPReceiver = &config.OTLP{
			BindHost: "localhost",
			GRPCPort: port,
		}
		o := NewOTLPReceiverV1(nil, cfg, &statsd.NoOpClient{}, &timing.NoopReporter{})
		o.Start()
		defer o.Stop()
		assert := assert.New(t)
		assert.NotNil(o.grpcsrv)
		svc, ok := o.grpcsrv.GetServiceInfo()["opentelemetry.proto.collector.trace.v1.TraceService"]
		assert.True(ok)
		assert.Equal("opentelemetry/proto/collector/trace/v1/trace_service.proto", svc.Metadata)
		assert.Equal("Export", svc.Methods[0].Name)
	})

	t.Run("processRequest", func(t *testing.T) {
		out := make(chan *PayloadV1, 5)
		cfg := NewTestConfig(t)
		if !enableReceiveResourceSpansV2 {
			cfg.Features["disable_receive_resource_spans_v2"] = struct{}{}
		}
		o := newOTLPTestReceiver(t, out, cfg, &statsd.NoOpClient{})
		o.processRequest(context.Background(), http.Header(map[string][]string{
			header.Lang:        {"go"},
			header.ContainerID: {"containerdID"},
		}), otlpTestTracesRequest)
		ps := make([]*PayloadV1, 2)
		timeout := time.After(time.Second / 2)
		for i := 0; i < 2; i++ {
			select {
			case p := <-out:
				if !enableReceiveResourceSpansV2 {
					assert.Equal(t, "go", p.Source.Lang)
				}
				assert.Equal(t, "opentelemetry_grpc_v1", p.Source.EndpointVersion)
				assert.Len(t, p.TracerPayload.Chunks, 1)
				ps[i] = p
			case <-timeout:
				t.Fatal("timed out")
			}
		}
	})
}

var (
	otlpTestSpanID  = pcommon.SpanID([8]byte{0x24, 0x0, 0x31, 0xea, 0xd7, 0x50, 0xe5, 0xf3})
	otlpTestTraceID = pcommon.TraceID([16]byte{0x72, 0xdf, 0x52, 0xa, 0xf2, 0xbd, 0xe7, 0xa5, 0x24, 0x0, 0x31, 0xea, 0xd7, 0x50, 0xe5, 0xf3})
)

func TestOTLPHelpers(t *testing.T) {
	t.Run("byteArrayToUint64", func(t *testing.T) {
		assert.Equal(t, uint64(0x240031ead750e5f3), transform.OTelTraceIDToUint64([16]byte(otlpTestTraceID)))
		assert.Equal(t, uint64(0x240031ead750e5f3), transform.OTelSpanIDToUint64([8]byte(otlpTestSpanID)))
	})

	t.Run("spanKindNames", func(t *testing.T) {
		for in, out := range map[ptrace.SpanKind]string{
			ptrace.SpanKindUnspecified: "unspecified",
			ptrace.SpanKindInternal:    "internal",
			ptrace.SpanKindServer:      "server",
			ptrace.SpanKindClient:      "client",
			ptrace.SpanKindProducer:    "producer",
			ptrace.SpanKindConsumer:    "consumer",
			99:                         "unspecified",
		} {
			assert.Equal(t, out, transform.OTelSpanKindName(in))
		}
	})

	t.Run("status2Error", func(t *testing.T) {
		for i, tt := range []*struct {
			status ptrace.StatusCode
			msg    string
			events ptrace.SpanEventSlice
			meta   map[string]string
			out    pb.Span
		}{
			{
				status: ptrace.StatusCodeOk,
				events: ptrace.NewSpanEventSlice(),
				out:    pb.Span{Error: 0},
			},
			{
				status: ptrace.StatusCodeError,
				events: ptrace.NewSpanEventSlice(),
				out:    pb.Span{Error: 1},
			},
			{
				status: ptrace.StatusCodeError,
				msg:    "Error number #24",
				events: ptrace.NewSpanEventSlice(),
				out: pb.Span{
					Error: 1,
					Meta:  map[string]string{"error.msg": "Error number #24"},
				},
			},
			{
				status: ptrace.StatusCodeError,
				msg:    "Error number #25",
				events: ptrace.NewSpanEventSlice(),
				meta: map[string]string{
					"http.response.status_code": "500",
				},
				out: pb.Span{
					Error: 1,
					Meta:  map[string]string{"error.msg": "Error number #25"},
				},
			},
			{
				status: ptrace.StatusCodeError,
				events: ptrace.NewSpanEventSlice(),
				meta: map[string]string{
					"http.response.status_code": "500",
				},
				out: pb.Span{
					Error: 1,
					Meta:  map[string]string{"error.msg": "500 Internal Server Error"},
				},
			},
			{
				// We no longer map `http.status_text` to the error message
				status: ptrace.StatusCodeError,
				events: ptrace.NewSpanEventSlice(),
				meta: map[string]string{
					"http.response.status_code": "500",
					"http.status_text":          "deprecated",
				},
				out: pb.Span{
					Error: 1,
					Meta:  map[string]string{"error.msg": "500 Internal Server Error"},
				},
			},
			{
				// We no longer map exception event attributes onto the span
				status: ptrace.StatusCodeError,
				events: makeEventsSlice("exception", map[string]any{
					"exception.message":    "Out of memory",
					"exception.type":       "mem",
					"exception.stacktrace": "1/2/3",
				}, 0, 0),
				out: pb.Span{
					Error: 1,
					Meta:  map[string]string{},
				},
			},
		} {
			t.Run(fmt.Sprintf("#%d", i), func(t *testing.T) {
				assert := assert.New(t)
				span := pb.Span{Meta: tt.meta}
				if span.Meta == nil {
					span.Meta = make(map[string]string)
				}
				status := ptrace.NewStatus()
				status.SetCode(tt.status)
				status.SetMessage(tt.msg)
				got := transform.Status2Error(status, tt.events, span.Meta)
				assert.Equal(tt.out.Error, got)
				for _, prop := range []string{"error.msg", "error.type", "error.stack"} {
					if v, ok := tt.out.Meta[prop]; ok {
						assert.Equal(v, span.Meta[prop])
					} else {
						_, ok := span.Meta[prop]
						assert.False(ok, prop)
					}
				}
			})
		}
	})

	t.Run("resourceFromTags", func(t *testing.T) {
		for _, tt := range []struct {
			meta map[string]string
			out  string
		}{
			{
				meta: nil,
				out:  "",
			},
			{
				meta: map[string]string{"http.method": "GET"},
				out:  "GET",
			},
			{
				meta: map[string]string{"http.method": "POST", "http.route": "/settings"},
				out:  "POST /settings",
			},
			{
				meta: map[string]string{"http.method": "POST", "grpc.path": "/settings"},
				out:  "POST /settings",
			},
			{
				meta: map[string]string{"messaging.operation": "DO"},
				out:  "DO",
			},
			{
				meta: map[string]string{"messaging.operation": "DO", "messaging.destination": "OP"},
				out:  "DO OP",
			},
			{
				meta: map[string]string{"messaging.operation": "DO", "messaging.destination.name": "OP"},
				out:  "DO OP",
			},
			{
				meta: map[string]string{"messaging.operation": "process", "messaging.destination.name": "Queue1", "messaging.destination": "Queue2"},
				out:  "process Queue2",
			},
			{
				meta: map[string]string{string(semconv.RPCServiceKey): "SVC", string(semconv.RPCMethodKey): "M"},
				out:  "M SVC",
			},
			{
				meta: map[string]string{string(semconv.RPCMethodKey): "M"},
				out:  "M",
			},
			{
				meta: map[string]string{"graphql.operation.name": "myQuery"},
				out:  "",
			},
			{
				meta: map[string]string{"graphql.operation.type": "query"},
				out:  "query",
			},
			{
				meta: map[string]string{"graphql.operation.type": "query", "graphql.operation.name": "myQuery"},
				out:  "query myQuery",
			},
		} {
			assert.Equal(t, tt.out, resourceFromTags(tt.meta))
		}
	})

	// test spanKind2Type moved to pkg/trace/traceutil/otel_util_test.go

	t.Run("tagsFromHeaders", func(t *testing.T) {
		out := tagsFromHeaders(http.Header(map[string][]string{
			header.Lang:                  {"go"},
			header.LangVersion:           {"1.14"},
			header.LangInterpreter:       {"x"},
			header.LangInterpreterVendor: {"y"},
		}))
		assert.Equal(t, []string{"endpoint_version:opentelemetry_grpc_v1", "lang:go", "lang_version:1.14", "interpreter:x", "lang_vendor:y"}, out)
	})
}

func TestOTLPConvertSpan(t *testing.T) {
	t.Run("OperationAndResourceNameV1", func(t *testing.T) {
		testOTLPConvertSpan(false, t)
	})

	t.Run("OperationAndResourceNameV2", func(t *testing.T) {
		testOTLPConvertSpan(true, t)
	})
}

func TestOTelSpanToDDSpan(t *testing.T) {
	t.Run("OperationAndResourceNameV1", func(t *testing.T) {
		testOTelSpanToDDSpan(false, t)
	})

	t.Run("OperationAndResourceNameV2", func(t *testing.T) {
		testOTelSpanToDDSpan(true, t)
	})
}

func testOTelSpanToDDSpan(enableOperationAndResourceNameV2 bool, t *testing.T) {
	t.Helper()
	cfg := NewTestConfig(t)
	now := uint64(otlpTestSpan.StartTimestamp())
	if !enableOperationAndResourceNameV2 {
		cfg.Features["disable_operation_and_resource_name_logic_v2"] = struct{}{}
	}
	for i, tt := range []struct {
		rattr              map[string]string
		libname            string
		libver             string
		sattr              map[string]string
		in                 ptrace.Span
		operationNameV1    string
		operationNameV2    string
		resourceNameV1     string
		resourceNameV2     string
		out                *pb.Span
		outTags            map[string]string
		topLevelOutMetrics map[string]float64
	}{
		{
			rattr: map[string]string{
				"service.name":    "pylons",
				"service.version": "v1.2.3",
				"env":             "staging",
			},
			libname:         "ddtracer",
			libver:          "v2",
			in:              otlpTestSpan,
			operationNameV1: "ddtracer.server",
			operationNameV2: "server.request",
			resourceNameV1:  "/path",
			resourceNameV2:  "/path",
			out: &pb.Span{
				Service:    "pylons",
				TraceID:    2594128270069917171,
				SpanID:     2594128270069917171,
				ParentID:   0,
				Start:      int64(now),
				Duration:   200000000,
				Error:      1,
				SpanLinks:  otlpTestDDSpanLinks,
				SpanEvents: otlpTestDDSpanEvents("key"),
				Meta: map[string]string{
					"name":                          "john",
					"otel.trace_id":                 "72df520af2bde7a5240031ead750e5f3",
					"env":                           "staging",
					"otel.status_code":              "Error",
					"otel.status_description":       "Error",
					"otel.scope.name":               "ddtracer",
					"otel.scope.version":            "v2",
					"otel.library.name":             "ddtracer",
					"otel.library.version":          "v2",
					"service.version":               "v1.2.3",
					"w3c.tracestate":                "state",
					"version":                       "v1.2.3",
					"error.msg":                     "Error",
					"span.kind":                     "server",
					"_dd.span_events.has_exception": "true",
				},
				Metrics: map[string]float64{
					"approx": 1.2,
					"count":  2,
				},
				Type: "web",
			},
			topLevelOutMetrics: map[string]float64{
				"_top_level": 1,
				"approx":     1.2,
				"count":      2,
			},
		}, {
			rattr: map[string]string{
				"service.version": "v1.2.3",
				"service.name":    "myservice",
				"peer.service":    "mypeerservice",
			},
			libname: "ddtracer",
			libver:  "v2",
			in: testutil.NewOTLPSpan(&testutil.OTLPSpan{
				TraceID:    otlpTestTraceID,
				SpanID:     otlpTestSpanID,
				TraceState: "state",
				Name:       "/path",
				Kind:       ptrace.SpanKindServer,
				Start:      now,
				End:        now + 200000000,
				Attributes: map[string]interface{}{
					"name":         "john",
					"peer.service": "userbase",
					"http.method":  "GET",
					"http.route":   "/path",
					"approx":       1.2,
					"count":        2,
					"span.kind":    "server",
				},
				Events: []testutil.OTLPSpanEvent{
					{
						Timestamp: 123,
						Name:      "boom",
						Attributes: map[string]interface{}{
							"message":  "Out of memory",
							"accuracy": 2.4,
						},
						Dropped: 2,
					},
					{
						Timestamp: 456,
						Name:      "exception",
						Attributes: map[string]interface{}{
							"exception.message":    "Out of memory",
							"exception.type":       "mem",
							"exception.stacktrace": "1/2/3",
						},
						Dropped: 2,
					},
				},
				Links: []testutil.OTLPSpanLink{
					{
						TraceID:    "fedcba98765432100123456789abcdef",
						SpanID:     "abcdef0123456789",
						TraceState: "dd=asdf256,ee=jkl;128",
						Attributes: map[string]interface{}{
							"a1": "v1",
							"a2": "v2",
						},
						Dropped: 24,
					},
					{
						TraceID:    "abcdef0123456789abcdef0123456789",
						SpanID:     "fedcba9876543210",
						TraceState: "",
						Attributes: map[string]interface{}{
							"a3": "v2",
							"a4": "v4",
						},
						Dropped: 0,
					},
					{
						TraceID:    "abcdef0123456789abcdef0123456789",
						SpanID:     "fedcba9876543210",
						TraceState: "",
						Attributes: map[string]interface{}{},
						Dropped:    2,
					},
					{
						TraceID:    "abcdef0123456789abcdef0123456789",
						SpanID:     "fedcba9876543210",
						TraceState: "",
						Attributes: map[string]interface{}{},
						Dropped:    0,
					},
				},
				StatusMsg:  "Error",
				StatusCode: ptrace.StatusCodeError,
			}),
			operationNameV1: "ddtracer.server",
			operationNameV2: "http.server.request",
			resourceNameV1:  "GET /path",
			resourceNameV2:  "GET /path",
			out: &pb.Span{
				Service:    "myservice",
				TraceID:    2594128270069917171,
				SpanID:     2594128270069917171,
				ParentID:   0,
				Start:      int64(now),
				Duration:   200000000,
				Error:      1,
				SpanLinks:  otlpTestDDSpanLinks,
				SpanEvents: otlpTestDDSpanEvents("message"),
				Meta: map[string]string{
					"name":                          "john",
					"otel.trace_id":                 "72df520af2bde7a5240031ead750e5f3",
					"otel.status_code":              "Error",
					"otel.status_description":       "Error",
					"otel.scope.name":               "ddtracer",
					"otel.scope.version":            "v2",
					"otel.library.name":             "ddtracer",
					"otel.library.version":          "v2",
					"service.version":               "v1.2.3",
					"w3c.tracestate":                "state",
					"version":                       "v1.2.3",
					"error.msg":                     "Error",
					"http.method":                   "GET",
					"http.route":                    "/path",
					"peer.service":                  "userbase",
					"span.kind":                     "server",
					"_dd.span_events.has_exception": "true",
				},
				Metrics: map[string]float64{
					"approx": 1.2,
					"count":  2,
				},
				Type: "web",
			},
			topLevelOutMetrics: map[string]float64{
				"_top_level": 1,
				"approx":     1.2,
				"count":      2,
			},
		}, {
			rattr: map[string]string{
				"service.name":                      "myservice",
				"service.version":                   "v1.2.3",
				"env":                               "staging",
				string(semconv127.ClientAddressKey): "sample_client_address",
				string(semconv127.HTTPResponseBodySizeKey):   "sample_content_length",
				string(semconv127.HTTPResponseStatusCodeKey): "sample_status_code",
				string(semconv127.HTTPRequestBodySizeKey):    "sample_content_length",
				"http.request.header.referrer":               "sample_referrer",
				string(semconv127.NetworkProtocolVersionKey): "sample_version",
				string(semconv127.ServerAddressKey):          "sample_server_name",
				string(semconv127.URLFullKey):                "sample_url",
				string(semconv127.UserAgentOriginalKey):      "sample_useragent",
				"http.request.header.example":                "test",
			},
			libname: "ddtracer",
			libver:  "v2",
			in: testutil.NewOTLPSpan(&testutil.OTLPSpan{
				TraceID:    otlpTestTraceID,
				SpanID:     otlpTestSpanID,
				TraceState: "state",
				Name:       "/path",
				Kind:       ptrace.SpanKindServer,
				Start:      now,
				End:        now + 200000000,
				Attributes: map[string]interface{}{
					"name":            "john",
					"http.method":     "GET",
					"http.route":      "/path",
					"approx":          1.2,
					"count":           2,
					"analytics.event": "false",
					"service.name":    "pylons",
				},
				Events: []testutil.OTLPSpanEvent{
					{
						Timestamp: 123,
						Name:      "boom",
						Attributes: map[string]interface{}{
							"message":  "Out of memory",
							"accuracy": 2.4,
						},
						Dropped: 2,
					},
					{
						Timestamp: 456,
						Name:      "exception",
						Attributes: map[string]interface{}{
							"exception.message":    "Out of memory",
							"exception.type":       "mem",
							"exception.stacktrace": "1/2/3",
						},
						Dropped: 2,
					},
				},
				Links: []testutil.OTLPSpanLink{
					{
						TraceID:    "fedcba98765432100123456789abcdef",
						SpanID:     "abcdef0123456789",
						TraceState: "dd=asdf256,ee=jkl;128",
						Attributes: map[string]interface{}{
							"a1": "v1",
							"a2": "v2",
						},
						Dropped: 24,
					},
					{
						TraceID:    "abcdef0123456789abcdef0123456789",
						SpanID:     "fedcba9876543210",
						TraceState: "",
						Attributes: map[string]interface{}{
							"a3": "v2",
							"a4": "v4",
						},
						Dropped: 0,
					},
					{
						TraceID:    "abcdef0123456789abcdef0123456789",
						SpanID:     "fedcba9876543210",
						TraceState: "",
						Attributes: map[string]interface{}{},
						Dropped:    2,
					},
					{
						TraceID:    "abcdef0123456789abcdef0123456789",
						SpanID:     "fedcba9876543210",
						TraceState: "",
						Attributes: map[string]interface{}{},
						Dropped:    0,
					},
				},
				StatusMsg:  "Error",
				StatusCode: ptrace.StatusCodeError,
			}),
			operationNameV1: "ddtracer.server",
			operationNameV2: "http.server.request",
			resourceNameV1:  "GET /path",
			resourceNameV2:  "GET /path",
			out: &pb.Span{
				Service:    "pylons",
				TraceID:    2594128270069917171,
				SpanID:     2594128270069917171,
				ParentID:   0,
				Start:      int64(now),
				Duration:   200000000,
				Error:      1,
				SpanLinks:  otlpTestDDSpanLinks,
				SpanEvents: otlpTestDDSpanEvents("message"),
				Meta: map[string]string{
					"name":                          "john",
					"env":                           "staging",
					"otel.status_code":              "Error",
					"otel.status_description":       "Error",
					"otel.scope.name":               "ddtracer",
					"otel.scope.version":            "v2",
					"otel.library.name":             "ddtracer",
					"otel.library.version":          "v2",
					"service.version":               "v1.2.3",
					"w3c.tracestate":                "state",
					"version":                       "v1.2.3",
					"otel.trace_id":                 "72df520af2bde7a5240031ead750e5f3",
					"error.msg":                     "Error",
					"http.method":                   "GET",
					"http.route":                    "/path",
					"span.kind":                     "server",
					"_dd.span_events.has_exception": "true",
					"http.client_ip":                "sample_client_address",
					"http.response.content_length":  "sample_content_length",
					"http.status_code":              "sample_status_code",
					"http.request.content_length":   "sample_content_length",
					"http.referrer":                 "sample_referrer",
					"http.version":                  "sample_version",
					"http.server_name":              "sample_server_name",
					"http.url":                      "sample_url",
					"http.useragent":                "sample_useragent",
					"http.request.headers.example":  "test",
				},
				Metrics: map[string]float64{
					"approx":                               1.2,
					"count":                                2,
					sampler.KeySamplingRateEventExtraction: 0,
				},
				Type: "web",
			},
			topLevelOutMetrics: map[string]float64{
				"_top_level":                           1,
				"approx":                               1.2,
				"count":                                2,
				sampler.KeySamplingRateEventExtraction: 0,
			},
		}, {
			rattr: map[string]string{
				"env":          "staging",
				"service.name": "mongo",
			},
			libname: "ddtracer",
			libver:  "v2",
			in: testutil.NewOTLPSpan(&testutil.OTLPSpan{
				Name:  "/path",
				Start: now,
				End:   now + 200000000,
				Attributes: map[string]interface{}{
					"operation.name":                    "READ",
					"resource.name":                     "/path",
					"span.type":                         "db",
					"name":                              "john",
					string(semconv.ContainerIDKey):      "cid",
					string(semconv.K8SContainerNameKey): "k8s-container",
					"http.method":                       "GET",
					"http.route":                        "/path",
					"approx":                            1.2,
					"count":                             2,
					"analytics.event":                   true,
				},
			}),
			operationNameV1: "READ",
			operationNameV2: "read",
			resourceNameV1:  "/path",
			resourceNameV2:  "/path",
			out: &pb.Span{
				Service:  "mongo",
				TraceID:  2594128270069917171,
				SpanID:   2594128270069917171,
				ParentID: 0,
				Start:    int64(now),
				Duration: 200000000,
				Meta: map[string]string{
					"env":                               "staging",
					string(semconv.ContainerIDKey):      "cid",
					string(semconv.K8SContainerNameKey): "k8s-container",
					"http.method":                       "GET",
					"http.route":                        "/path",
					"otel.status_code":                  "Unset",
					"otel.scope.name":                   "ddtracer",
					"otel.scope.version":                "v2",
					"otel.library.name":                 "ddtracer",
					"otel.library.version":              "v2",
					"name":                              "john",
					"otel.trace_id":                     "72df520af2bde7a5240031ead750e5f3",
					"span.kind":                         "unspecified",
				},
				Metrics: map[string]float64{
					"approx":                               1.2,
					"count":                                2,
					sampler.KeySamplingRateEventExtraction: 1,
				},
				Type: "db",
			},
			topLevelOutMetrics: map[string]float64{
				"_top_level":                           1,
				"approx":                               1.2,
				"count":                                2,
				sampler.KeySamplingRateEventExtraction: 1,
			},
		},
		{
			rattr: map[string]string{
				"env":          "staging",
				"service.name": "document-uploader",
			},
			libname: "ddtracer",
			libver:  "v2",
			// Modified version of:
			// https://opentelemetry.io/docs/specs/semconv/http/http-spans/#http-server-call-connection-dropped-before-response-body-was-sent
			in: testutil.NewOTLPSpan(&testutil.OTLPSpan{
				Name:       "POST /uploads/:document_id",
				Start:      now,
				End:        now + 200000000,
				StatusCode: ptrace.StatusCodeError,
				Attributes: map[string]interface{}{
					"operation.name":            "ddtracer.server",
					"http.request.method":       "POST",
					"url.path":                  "/uploads/4",
					"url.scheme":                "https",
					"http.route":                "/uploads/:document_id",
					"http.response.status_code": "201",
					"error.type":                "WebSocketDisconnect",
				},
			}),
			operationNameV1: "ddtracer.server",
			operationNameV2: "ddtracer.server",
			resourceNameV1:  "POST /uploads/:document_id",
			resourceNameV2:  "POST",
			out: &pb.Span{
				Service:  "document-uploader",
				TraceID:  2594128270069917171,
				SpanID:   2594128270069917171,
				ParentID: 0,
				Start:    int64(now),
				Duration: 200000000,
				Error:    1,
				Meta: map[string]string{
					"env":                  "staging",
					"otel.scope.name":      "ddtracer",
					"otel.scope.version":   "v2",
					"otel.library.name":    "ddtracer",
					"otel.library.version": "v2",
					"otel.status_code":     "Error",
					"error.msg":            "201 Created",
					"http.method":          "POST",
					"url.path":             "/uploads/4",
					"url.scheme":           "https",
					"http.route":           "/uploads/:document_id",
					"http.status_code":     "201",
					"error.type":           "WebSocketDisconnect",
					"otel.trace_id":        "72df520af2bde7a5240031ead750e5f3",
					"span.kind":            "unspecified",
				},
				Metrics: map[string]float64{
					"http.status_code": 201,
				},
				Type: "custom",
			},
			topLevelOutMetrics: map[string]float64{
				"_top_level":       1,
				"http.status_code": 201,
			},
		},
		{
			rattr: map[string]string{
				"env":          "staging",
				"service.name": "document-uploader",
			},
			libname: "ddtracer",
			libver:  "v2",
			// Modified version of:
			// https://opentelemetry.io/docs/specs/semconv/http/http-spans/#http-server-call-connection-dropped-before-response-body-was-sent
			// Using old semantic conventions.
			in: testutil.NewOTLPSpan(&testutil.OTLPSpan{
				Name:       "POST /uploads/:document_id",
				Start:      now,
				End:        now + 200000000,
				StatusCode: ptrace.StatusCodeError,
				Attributes: map[string]interface{}{
					"operation.name":   "ddtracer.server",
					"http.method":      "POST",
					"url.path":         "/uploads/4",
					"url.scheme":       "https",
					"http.route":       "/uploads/:document_id",
					"http.status_code": "201",
					"error.type":       "WebSocketDisconnect",
				},
			}),
			operationNameV1: "ddtracer.server",
			operationNameV2: "ddtracer.server",
			resourceNameV1:  "POST /uploads/:document_id",
			resourceNameV2:  "POST",
			out: &pb.Span{
				Service:  "document-uploader",
				TraceID:  2594128270069917171,
				SpanID:   2594128270069917171,
				ParentID: 0,
				Start:    int64(now),
				Duration: 200000000,
				Error:    1,
				Meta: map[string]string{
					"env":                  "staging",
					"otel.scope.name":      "ddtracer",
					"otel.scope.version":   "v2",
					"otel.library.name":    "ddtracer",
					"otel.library.version": "v2",
					"otel.status_code":     "Error",
					"error.msg":            "201 Created",
					"http.method":          "POST",
					"url.path":             "/uploads/4",
					"url.scheme":           "https",
					"http.route":           "/uploads/:document_id",
					"http.status_code":     "201",
					"error.type":           "WebSocketDisconnect",
					"otel.trace_id":        "72df520af2bde7a5240031ead750e5f3",
					"span.kind":            "unspecified",
				},
				Metrics: map[string]float64{
					"http.status_code": 201,
				},
				Type: "custom",
			},
			topLevelOutMetrics: map[string]float64{
				"_top_level":       1,
				"http.status_code": 201,
			},
		},
		{
			rattr: map[string]string{
				"service.name":                      "myservice",
				"service.version":                   "v1.2.3",
				"env":                               "staging",
				string(semconv127.ClientAddressKey): "sample_client_address",
				string(semconv127.HTTPResponseBodySizeKey):   "sample_content_length",
				string(semconv127.HTTPResponseStatusCodeKey): "sample_status_code",
				string(semconv127.HTTPRequestBodySizeKey):    "sample_content_length",
				"http.request.header.referrer":               "sample_referrer",
				string(semconv127.NetworkProtocolVersionKey): "sample_version",
				string(semconv127.ServerAddressKey):          "sample_server_name",
				string(semconv127.URLFullKey):                "sample_url",
				string(semconv127.UserAgentOriginalKey):      "sample_useragent",
				"http.request.header.example":                "test",
			},
			libname: "ddtracer",
			libver:  "v2",
			in: testutil.NewOTLPSpan(&testutil.OTLPSpan{
				TraceID:    otlpTestTraceID,
				SpanID:     otlpTestSpanID,
				TraceState: "state",
				Name:       "/path",
				Kind:       ptrace.SpanKindServer,
				Start:      now,
				End:        now + 200000000,
				Attributes: map[string]interface{}{
					"name":            "john",
					"http.method":     "GET",
					"http.route":      "/path",
					"approx":          1.2,
					"count":           2,
					"analytics.event": "false",
					"service.name":    "pylons",
				},
				Events: []testutil.OTLPSpanEvent{
					{
						Timestamp: 123,
						Name:      "boom",
						Attributes: map[string]interface{}{
							"message":  "Out of memory",
							"accuracy": 2.4,
						},
						Dropped: 2,
					},
					{
						Timestamp: 456,
						Name:      "exception",
						Attributes: map[string]interface{}{
							"exception.message":    "Out of memory",
							"exception.type":       "mem",
							"exception.stacktrace": "1/2/3",
						},
						Dropped: 2,
					},
				},
				Links: []testutil.OTLPSpanLink{
					{
						TraceID:    "fedcba98765432100123456789abcdef",
						SpanID:     "abcdef0123456789",
						TraceState: "dd=asdf256,ee=jkl;128",
						Attributes: map[string]interface{}{
							"a1": "v1",
							"a2": "v2",
						},
						Dropped: 24,
					},
					{
						TraceID:    "abcdef0123456789abcdef0123456789",
						SpanID:     "fedcba9876543210",
						TraceState: "",
						Attributes: map[string]interface{}{
							"a3": "v2",
							"a4": "v4",
						},
						Dropped: 0,
					},
					{
						TraceID:    "abcdef0123456789abcdef0123456789",
						SpanID:     "fedcba9876543210",
						TraceState: "",
						Attributes: map[string]interface{}{},
						Dropped:    2,
					},
					{
						TraceID:    "abcdef0123456789abcdef0123456789",
						SpanID:     "fedcba9876543210",
						TraceState: "",
						Attributes: map[string]interface{}{},
						Dropped:    0,
					},
				},
				StatusMsg:  "Error",
				StatusCode: ptrace.StatusCodeError,
			}),
			operationNameV1: "ddtracer.server",
			operationNameV2: "http.server.request",
			resourceNameV1:  "GET /path",
			resourceNameV2:  "GET /path",
			out: &pb.Span{
				Service:    "pylons",
				TraceID:    2594128270069917171,
				SpanID:     2594128270069917171,
				ParentID:   0,
				Start:      int64(now),
				Duration:   200000000,
				Error:      1,
				SpanLinks:  otlpTestDDSpanLinks,
				SpanEvents: otlpTestDDSpanEvents("message"),
				Meta: map[string]string{
					"name":                          "john",
					"otel.status_code":              "Error",
					"otel.status_description":       "Error",
					"otel.scope.name":               "ddtracer",
					"otel.scope.version":            "v2",
					"otel.library.name":             "ddtracer",
					"otel.library.version":          "v2",
					"service.version":               "v1.2.3",
					"w3c.tracestate":                "state",
					"otel.trace_id":                 "72df520af2bde7a5240031ead750e5f3",
					"http.route":                    "/path",
					"_dd.span_events.has_exception": "true",
					"http.method":                   "GET",
					"http.client_ip":                "sample_client_address",
					"http.response.content_length":  "sample_content_length",
					"http.request.content_length":   "sample_content_length",
					"http.referrer":                 "sample_referrer",
					"http.version":                  "sample_version",
					"http.server_name":              "sample_server_name",
					"http.url":                      "sample_url",
					"http.useragent":                "sample_useragent",
					"http.request.headers.example":  "test",
					"http.status_code":              "sample_status_code",
					"env":                           "staging",
					"error.msg":                     "Error",
					"version":                       "v1.2.3",
					"span.kind":                     "server",
				},
				Metrics: map[string]float64{
					"approx":                               1.2,
					"count":                                2,
					sampler.KeySamplingRateEventExtraction: 0,
				},
				Type: "web",
			},
			topLevelOutMetrics: map[string]float64{
				"_top_level":                           1,
				"approx":                               1.2,
				"count":                                2,
				sampler.KeySamplingRateEventExtraction: 0,
			},
		},
		{
			rattr: map[string]string{
				"service.instance.id": "02aa8742-d8a2-46b3-87d1-1ccaeb48e0ab",
				"service.name":        "otelcol",
				"service.version":     "0.123.0",
			},
			libname: "go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc",
			libver:  "0.60.0",
			sattr: map[string]string{
				"otelcol.component.id":   "otlp",
				"otelcol.component.kind": "Receiver",
			},
			in: testutil.NewOTLPSpan(&testutil.OTLPSpan{
				TraceID: otlpTestTraceID,
				SpanID:  otlpTestSpanID,
				Name:    "opentelemetry.proto.collector.trace.v1.TraceService/Export",
				Kind:    ptrace.SpanKindServer,
				Start:   now,
				End:     now + 2000000,
				Attributes: map[string]any{
					"net.sock.peer.addr":   "127.0.0.1",
					"net.sock.peer.port":   63333,
					"rpc.grpc.status_code": 0,
					"rpc.method":           "Export",
					"rpc.service":          "opentelemetry.proto.collector.trace.v1.TraceService",
					"rpc.system":           "grpc",
				},
			}),
			out: &pb.Span{
				Service:  "otelcol",
				TraceID:  2594128270069917171,
				SpanID:   2594128270069917171,
				Start:    int64(now),
				Duration: 2000000,
				Meta: map[string]string{
					"service.instance.id": "02aa8742-d8a2-46b3-87d1-1ccaeb48e0ab",
					"service.version":     "0.123.0",
					"version":             "0.123.0",

					"otel.scope.name":        "go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc",
					"otel.scope.version":     "0.60.0",
					"otel.library.name":      "go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc",
					"otel.library.version":   "0.60.0",
					"otelcol.component.id":   "otlp",
					"otelcol.component.kind": "Receiver",

					"net.sock.peer.addr":   "127.0.0.1",
					"rpc.method":           "Export",
					"rpc.service":          "opentelemetry.proto.collector.trace.v1.TraceService",
					"rpc.system":           "grpc",
					"rpc.grpc.status_code": "0",

					"span.kind":        "server",
					"otel.status_code": "Unset",
					"otel.trace_id":    "72df520af2bde7a5240031ead750e5f3",
				},
				Metrics: map[string]float64{
					"net.sock.peer.port":   63333,
					"rpc.grpc.status_code": 0,
				},
				Type: "web",
			},
			operationNameV1: "go.opentelemetry.io_contrib_instrumentation_google.golang.org_grpc_otelgrpc.server",
			resourceNameV1:  "Export opentelemetry.proto.collector.trace.v1.TraceService",
			operationNameV2: "grpc.server.request",
			resourceNameV2:  "Export opentelemetry.proto.collector.trace.v1.TraceService",
			topLevelOutMetrics: map[string]float64{
				"_top_level":           1,
				"net.sock.peer.port":   63333,
				"rpc.grpc.status_code": 0,
			},
		},
		{
			rattr: map[string]string{
				"service.name":           "res-service",
				"deployment.environment": "res-env",
				"operation.name":         "res-op",
				"resource.name":          "res-res",
				"span.type":              "res-type",
				"http.status_code":       "res-status",
				"version":                "res-version",
			},
			libname: "ddtracer",
			libver:  "v2",
			in: testutil.NewOTLPSpan(&testutil.OTLPSpan{
				TraceID: otlpTestTraceID,
				SpanID:  otlpTestSpanID,
				Name:    "/path",
				Kind:    ptrace.SpanKindServer,
				Start:   now,
				End:     now + 200000000,
				Attributes: map[string]interface{}{
					"service.name":           "span-service",
					"deployment.environment": "span-env",
					"operation.name":         "span-op",
					"resource.name":          "span-res",
					"span.type":              "span-type",
					"http.status_code":       "span-status",
					"service.version":        "span-service-version",
				},
			}),
			operationNameV1: "res_op",
			operationNameV2: "span_op",
			resourceNameV1:  "res-res",
			resourceNameV2:  "span-res",
			out: &pb.Span{
				Name:     "span_op",
				Resource: "span-res",
				Service:  "span-service",
				TraceID:  2594128270069917171,
				SpanID:   2594128270069917171,
				ParentID: 0,
				Start:    int64(now),
				Duration: 200000000,
				Meta: map[string]string{
					"env":                    "span-env",
					"deployment.environment": "span-env",
					"otel.trace_id":          "72df520af2bde7a5240031ead750e5f3",
					"otel.status_code":       "Unset",
					"otel.scope.name":        "ddtracer",
					"otel.scope.version":     "v2",
					"otel.library.name":      "ddtracer",
					"otel.library.version":   "v2",
					"service.version":        "span-service-version",
					"version":                "span-service-version",
					"span.kind":              "server",
					"http.status_code":       "span-status",
				},
				Type:    "span-type",
				Metrics: map[string]float64{},
			},
			topLevelOutMetrics: map[string]float64{
				"_top_level": 1,
			},
		},
	} {
		t.Run("", func(t *testing.T) {
			o := NewOTLPReceiverV1(nil, cfg, &statsd.NoOpClient{}, &timing.NoopReporter{})
			lib := pcommon.NewInstrumentationScope()
			lib.SetName(tt.libname)
			lib.SetVersion(tt.libver)
			for k, v := range tt.sattr {
				lib.Attributes().PutStr(k, v)
			}
			assert := assert.New(t)
			want := tt.out
			res := pcommon.NewResource()
			for k, v := range tt.rattr {
				res.Attributes().PutStr(k, v)
			}
			got := transform.OtelSpanToDDSpan(tt.in, res, lib, o.conf)
			requireOTelSpanIdxParity(t, tt.in, res, lib, o.conf)
			if len(want.Meta) != len(got.Meta) {
				t.Fatalf("(%d) Meta count mismatch:\n%#v", i, got.Meta)
			}
			for k, v := range want.Meta {
				assert.Equal(v, got.Meta[k], fmt.Sprintf("(%d) Meta %v:%v", i, k, v))
			}
			for k, v := range got.Meta {
				assert.Equal(want.Meta[k], v, fmt.Sprintf("(%d) Meta %v:%v", i, k, v))
			}
			if len(want.Metrics) != len(got.Metrics) {
				t.Fatalf("(%d) Metrics count mismatch:\n\n%v\n\n%v", i, want.Metrics, got.Metrics)
			}
			for k, v := range want.Metrics {
				assert.Equal(v, got.Metrics[k], fmt.Sprintf("(%d) Metric %v:%v", i, k, v))
			}
			want.Meta = nil
			want.Metrics = nil
			got.Meta = nil
			got.Metrics = nil
			if enableOperationAndResourceNameV2 {
				want.Name = tt.operationNameV2
				want.Resource = tt.resourceNameV2
			} else {
				want.Name = tt.operationNameV1
				want.Resource = tt.resourceNameV1
			}
			assert.Equal(want, got, i)

			// test new top-level identification feature flag
			o.conf.Features["enable_otlp_compute_top_level_by_span_kind"] = struct{}{}
			got = transform.OtelSpanToDDSpan(tt.in, res, lib, o.conf)
			requireOTelSpanIdxParity(t, tt.in, res, lib, o.conf)
			wantMetrics := tt.topLevelOutMetrics
			if len(wantMetrics) != len(got.Metrics) {
				t.Fatalf("(%d) Metrics count mismatch:\n\n%v\n\n%v", i, wantMetrics, got.Metrics)
			}
			for k, v := range wantMetrics {
				assert.Equal(v, got.Metrics[k], fmt.Sprintf("(%d) Metric %v:%v", i, k, v))
			}
			delete(o.conf.Features, "enable_otlp_compute_top_level_by_span_kind")
		})
	}
}

func testOTLPConvertSpan(enableOperationAndResourceNameV2 bool, t *testing.T) {
	t.Helper()
	cfg := NewTestConfig(t)
	now := uint64(otlpTestSpan.StartTimestamp())
	if !enableOperationAndResourceNameV2 {
		cfg.Features["disable_operation_and_resource_name_logic_v2"] = struct{}{}
	}
	o := NewOTLPReceiverV1(nil, cfg, &statsd.NoOpClient{}, &timing.NoopReporter{})
	for i, tt := range []struct {
		rattr              map[string]string
		libname            string
		libver             string
		in                 ptrace.Span
		operationNameV1    string
		operationNameV2    string
		resourceNameV1     string
		resourceNameV2     string
		out                *pb.Span
		outTags            map[string]string
		topLevelOutMetrics map[string]float64
	}{
		{
			rattr: map[string]string{
				"service.name":    "pylons",
				"service.version": "v1.2.3",
				"env":             "staging",
			},
			libname:         "ddtracer",
			libver:          "v2",
			in:              otlpTestSpan,
			operationNameV1: "ddtracer.server",
			operationNameV2: "server.request",
			resourceNameV1:  "/path",
			resourceNameV2:  "/path",
			out: &pb.Span{
				Service:    "pylons",
				TraceID:    2594128270069917171,
				SpanID:     2594128270069917171,
				ParentID:   0,
				Start:      int64(now),
				Duration:   200000000,
				Error:      1,
				SpanLinks:  otlpTestDDSpanLinks,
				SpanEvents: otlpTestDDSpanEvents("key"),
				Meta: map[string]string{
					"name":                          "john",
					"otel.trace_id":                 "72df520af2bde7a5240031ead750e5f3",
					"env":                           "staging",
					"otel.status_code":              "Error",
					"otel.status_description":       "Error",
					"otel.library.name":             "ddtracer",
					"otel.library.version":          "v2",
					"service.version":               "v1.2.3",
					"w3c.tracestate":                "state",
					"version":                       "v1.2.3",
					"error.msg":                     "Error",
					"span.kind":                     "server",
					"_dd.span_events.has_exception": "true",
				},
				Metrics: map[string]float64{
					"approx": 1.2,
					"count":  2,
				},
				Type: "web",
			},
			topLevelOutMetrics: map[string]float64{
				"_top_level": 1,
				"approx":     1.2,
				"count":      2,
			},
		}, {
			rattr: map[string]string{
				"service.version": "v1.2.3",
				"service.name":    "myservice",
				"peer.service":    "mypeerservice",
			},
			libname: "ddtracer",
			libver:  "v2",
			in: testutil.NewOTLPSpan(&testutil.OTLPSpan{
				TraceID:    otlpTestTraceID,
				SpanID:     otlpTestSpanID,
				TraceState: "state",
				Name:       "/path",
				Kind:       ptrace.SpanKindServer,
				Start:      now,
				End:        now + 200000000,
				Attributes: map[string]interface{}{
					"name":                   "john",
					"peer.service":           "userbase",
					"deployment.environment": "prod",
					"http.method":            "GET",
					"http.route":             "/path",
					"approx":                 1.2,
					"count":                  2,
					"span.kind":              "server",
				},
				Events: []testutil.OTLPSpanEvent{
					{
						Timestamp: 123,
						Name:      "boom",
						Attributes: map[string]interface{}{
							"message":  "Out of memory",
							"accuracy": 2.4,
						},
						Dropped: 2,
					},
					{
						Timestamp: 456,
						Name:      "exception",
						Attributes: map[string]interface{}{
							"exception.message":    "Out of memory",
							"exception.type":       "mem",
							"exception.stacktrace": "1/2/3",
						},
						Dropped: 2,
					},
				},
				Links: []testutil.OTLPSpanLink{
					{
						TraceID:    "fedcba98765432100123456789abcdef",
						SpanID:     "abcdef0123456789",
						TraceState: "dd=asdf256,ee=jkl;128",
						Attributes: map[string]interface{}{
							"a1": "v1",
							"a2": "v2",
						},
						Dropped: 24,
					},
					{
						TraceID:    "abcdef0123456789abcdef0123456789",
						SpanID:     "fedcba9876543210",
						TraceState: "",
						Attributes: map[string]interface{}{
							"a3": "v2",
							"a4": "v4",
						},
						Dropped: 0,
					},
					{
						TraceID:    "abcdef0123456789abcdef0123456789",
						SpanID:     "fedcba9876543210",
						TraceState: "",
						Attributes: map[string]interface{}{},
						Dropped:    2,
					},
					{
						TraceID:    "abcdef0123456789abcdef0123456789",
						SpanID:     "fedcba9876543210",
						TraceState: "",
						Attributes: map[string]interface{}{},
						Dropped:    0,
					},
				},
				StatusMsg:  "Error",
				StatusCode: ptrace.StatusCodeError,
			}),
			operationNameV1: "ddtracer.server",
			operationNameV2: "http.server.request",
			resourceNameV1:  "GET /path",
			resourceNameV2:  "GET /path",
			out: &pb.Span{
				Service:    "myservice",
				TraceID:    2594128270069917171,
				SpanID:     2594128270069917171,
				ParentID:   0,
				Start:      int64(now),
				Duration:   200000000,
				Error:      1,
				SpanLinks:  otlpTestDDSpanLinks,
				SpanEvents: otlpTestDDSpanEvents("message"),
				Meta: map[string]string{
					"name":                          "john",
					"env":                           "prod",
					"deployment.environment":        "prod",
					"otel.trace_id":                 "72df520af2bde7a5240031ead750e5f3",
					"otel.status_code":              "Error",
					"otel.status_description":       "Error",
					"otel.library.name":             "ddtracer",
					"otel.library.version":          "v2",
					"service.version":               "v1.2.3",
					"w3c.tracestate":                "state",
					"version":                       "v1.2.3",
					"error.msg":                     "Error",
					"http.method":                   "GET",
					"http.route":                    "/path",
					"peer.service":                  "userbase",
					"span.kind":                     "server",
					"_dd.span_events.has_exception": "true",
				},
				Metrics: map[string]float64{
					"approx": 1.2,
					"count":  2,
				},
				Type: "web",
			},
			topLevelOutMetrics: map[string]float64{
				"_top_level": 1,
				"approx":     1.2,
				"count":      2,
			},
		}, {
			rattr: map[string]string{
				"service.name":    "myservice",
				"service.version": "v1.2.3",
				"env":             "staging",
			},
			libname: "ddtracer",
			libver:  "v2",
			in: testutil.NewOTLPSpan(&testutil.OTLPSpan{
				TraceID:    otlpTestTraceID,
				SpanID:     otlpTestSpanID,
				TraceState: "state",
				Name:       "/path",
				Kind:       ptrace.SpanKindServer,
				Start:      now,
				End:        now + 200000000,
				Attributes: map[string]interface{}{
					"name":            "john",
					"http.method":     "GET",
					"http.route":      "/path",
					"approx":          1.2,
					"count":           2,
					"analytics.event": "false",
					"service.name":    "pylons",
				},
				Events: []testutil.OTLPSpanEvent{
					{
						Timestamp: 123,
						Name:      "boom",
						Attributes: map[string]interface{}{
							"message":  "Out of memory",
							"accuracy": 2.4,
						},
						Dropped: 2,
					},
					{
						Timestamp: 456,
						Name:      "exception",
						Attributes: map[string]interface{}{
							"exception.message":    "Out of memory",
							"exception.type":       "mem",
							"exception.stacktrace": "1/2/3",
						},
						Dropped: 2,
					},
				},
				Links: []testutil.OTLPSpanLink{
					{
						TraceID:    "fedcba98765432100123456789abcdef",
						SpanID:     "abcdef0123456789",
						TraceState: "dd=asdf256,ee=jkl;128",
						Attributes: map[string]interface{}{
							"a1": "v1",
							"a2": "v2",
						},
						Dropped: 24,
					},
					{
						TraceID:    "abcdef0123456789abcdef0123456789",
						SpanID:     "fedcba9876543210",
						TraceState: "",
						Attributes: map[string]interface{}{
							"a3": "v2",
							"a4": "v4",
						},
						Dropped: 0,
					},
					{
						TraceID:    "abcdef0123456789abcdef0123456789",
						SpanID:     "fedcba9876543210",
						TraceState: "",
						Attributes: map[string]interface{}{},
						Dropped:    2,
					},
					{
						TraceID:    "abcdef0123456789abcdef0123456789",
						SpanID:     "fedcba9876543210",
						TraceState: "",
						Attributes: map[string]interface{}{},
						Dropped:    0,
					},
				},
				StatusMsg:  "Error",
				StatusCode: ptrace.StatusCodeError,
			}),
			operationNameV1: "ddtracer.server",
			operationNameV2: "http.server.request",
			resourceNameV1:  "GET /path",
			resourceNameV2:  "GET /path",
			out: &pb.Span{
				Service:    "pylons",
				TraceID:    2594128270069917171,
				SpanID:     2594128270069917171,
				ParentID:   0,
				Start:      int64(now),
				Duration:   200000000,
				Error:      1,
				SpanLinks:  otlpTestDDSpanLinks,
				SpanEvents: otlpTestDDSpanEvents("message"),
				Meta: map[string]string{
					"name":                          "john",
					"env":                           "staging",
					"otel.status_code":              "Error",
					"otel.status_description":       "Error",
					"otel.library.name":             "ddtracer",
					"otel.library.version":          "v2",
					"service.version":               "v1.2.3",
					"w3c.tracestate":                "state",
					"version":                       "v1.2.3",
					"otel.trace_id":                 "72df520af2bde7a5240031ead750e5f3",
					"error.msg":                     "Error",
					"http.method":                   "GET",
					"http.route":                    "/path",
					"span.kind":                     "server",
					"_dd.span_events.has_exception": "true",
				},
				Metrics: map[string]float64{
					"approx":                               1.2,
					"count":                                2,
					sampler.KeySamplingRateEventExtraction: 0,
				},
				Type: "web",
			},
			topLevelOutMetrics: map[string]float64{
				"_top_level":                           1,
				"approx":                               1.2,
				"count":                                2,
				sampler.KeySamplingRateEventExtraction: 0,
			},
		}, {
			rattr: map[string]string{
				"env": "staging",
			},
			libname: "ddtracer",
			libver:  "v2",
			in: testutil.NewOTLPSpan(&testutil.OTLPSpan{
				Name:  "/path",
				Start: now,
				End:   now + 200000000,
				Attributes: map[string]interface{}{
					"service.name":                      "mongo",
					"operation.name":                    "READ",
					"resource.name":                     "/path",
					"span.type":                         "db",
					"name":                              "john",
					string(semconv.ContainerIDKey):      "cid",
					string(semconv.K8SContainerNameKey): "k8s-container",
					"http.method":                       "GET",
					"http.route":                        "/path",
					"approx":                            1.2,
					"count":                             2,
					"analytics.event":                   true,
				},
			}),
			operationNameV1: "READ",
			operationNameV2: "read",
			resourceNameV1:  "/path",
			resourceNameV2:  "/path",
			out: &pb.Span{
				Service:  "mongo",
				TraceID:  2594128270069917171,
				SpanID:   2594128270069917171,
				ParentID: 0,
				Start:    int64(now),
				Duration: 200000000,
				Meta: map[string]string{
					"env":                               "staging",
					string(semconv.ContainerIDKey):      "cid",
					string(semconv.K8SContainerNameKey): "k8s-container",
					"http.method":                       "GET",
					"http.route":                        "/path",
					"otel.status_code":                  "Unset",
					"otel.library.name":                 "ddtracer",
					"otel.library.version":              "v2",
					"name":                              "john",
					"otel.trace_id":                     "72df520af2bde7a5240031ead750e5f3",
					"span.kind":                         "unspecified",
				},
				Metrics: map[string]float64{
					"approx":                               1.2,
					"count":                                2,
					sampler.KeySamplingRateEventExtraction: 1,
				},
				Type: "db",
			},
			topLevelOutMetrics: map[string]float64{
				"_top_level":                           1,
				"approx":                               1.2,
				"count":                                2,
				sampler.KeySamplingRateEventExtraction: 1,
			},
		},
		{
			rattr: map[string]string{
				"env":          "staging",
				"service.name": "document-uploader",
			},
			libname: "ddtracer",
			libver:  "v2",
			// Modified version of:
			// https://opentelemetry.io/docs/specs/semconv/http/http-spans/#http-server-call-connection-dropped-before-response-body-was-sent
			in: testutil.NewOTLPSpan(&testutil.OTLPSpan{
				Name:       "POST /uploads/:document_id",
				Start:      now,
				End:        now + 200000000,
				StatusCode: ptrace.StatusCodeError,
				Attributes: map[string]interface{}{
					"operation.name":            "ddtracer.server",
					"http.request.method":       "POST",
					"url.path":                  "/uploads/4",
					"url.scheme":                "https",
					"http.route":                "/uploads/:document_id",
					"http.response.status_code": "201",
					"error.type":                "WebSocketDisconnect",
				},
			}),
			operationNameV1: "ddtracer.server",
			operationNameV2: "ddtracer.server",
			resourceNameV1:  "POST /uploads/:document_id",
			resourceNameV2:  "POST",
			out: &pb.Span{
				Service:  "document-uploader",
				TraceID:  2594128270069917171,
				SpanID:   2594128270069917171,
				ParentID: 0,
				Start:    int64(now),
				Duration: 200000000,
				Error:    1,
				Meta: map[string]string{
					"env":                       "staging",
					"otel.library.name":         "ddtracer",
					"otel.library.version":      "v2",
					"otel.status_code":          "Error",
					"error.msg":                 "201 Created",
					"http.request.method":       "POST",
					"http.method":               "POST",
					"url.path":                  "/uploads/4",
					"url.scheme":                "https",
					"http.route":                "/uploads/:document_id",
					"http.response.status_code": "201",
					"http.status_code":          "201",
					"error.type":                "WebSocketDisconnect",
					"otel.trace_id":             "72df520af2bde7a5240031ead750e5f3",
					"span.kind":                 "unspecified",
				},
				Type: "custom",
			},
			topLevelOutMetrics: map[string]float64{
				"_top_level": 1,
			},
		},
		{
			rattr: map[string]string{
				"env":          "staging",
				"service.name": "document-uploader",
			},
			libname: "ddtracer",
			libver:  "v2",
			// Modified version of:
			// https://opentelemetry.io/docs/specs/semconv/http/http-spans/#http-server-call-connection-dropped-before-response-body-was-sent
			// Using old semantic conventions.
			in: testutil.NewOTLPSpan(&testutil.OTLPSpan{
				Name:       "POST /uploads/:document_id",
				Start:      now,
				End:        now + 200000000,
				StatusCode: ptrace.StatusCodeError,
				Attributes: map[string]interface{}{
					"operation.name":   "ddtracer.server",
					"http.method":      "POST",
					"url.path":         "/uploads/4",
					"url.scheme":       "https",
					"http.route":       "/uploads/:document_id",
					"http.status_code": "201",
					"error.type":       "WebSocketDisconnect",
				},
			}),
			operationNameV1: "ddtracer.server",
			operationNameV2: "ddtracer.server",
			resourceNameV1:  "POST /uploads/:document_id",
			resourceNameV2:  "POST",
			out: &pb.Span{
				Service:  "document-uploader",
				TraceID:  2594128270069917171,
				SpanID:   2594128270069917171,
				ParentID: 0,
				Start:    int64(now),
				Duration: 200000000,
				Error:    1,
				Meta: map[string]string{
					"env":                  "staging",
					"otel.library.name":    "ddtracer",
					"otel.library.version": "v2",
					"otel.status_code":     "Error",
					"error.msg":            "201 Created",
					"http.method":          "POST",
					"url.path":             "/uploads/4",
					"url.scheme":           "https",
					"http.route":           "/uploads/:document_id",
					"http.status_code":     "201",
					"error.type":           "WebSocketDisconnect",
					"otel.trace_id":        "72df520af2bde7a5240031ead750e5f3",
					"span.kind":            "unspecified",
				},
				Type: "custom",
			},
			topLevelOutMetrics: map[string]float64{
				"_top_level": 1,
			},
		},
	} {
		t.Run("", func(t *testing.T) {
			lib := pcommon.NewInstrumentationScope()
			lib.SetName(tt.libname)
			lib.SetVersion(tt.libver)
			assert := assert.New(t)
			want := tt.out
			res := pcommon.NewResource()
			for k, v := range tt.rattr {
				res.Attributes().PutStr(k, v)
			}
			got := o.convertSpan(res, lib, tt.in)
			if len(want.Meta) != len(got.Meta) {
				t.Fatalf("(%d) Meta count mismatch:\n%#v", i, got.Meta)
			}
			for k, v := range want.Meta {
				assert.Equal(v, got.Meta[k], fmt.Sprintf("(%d) Meta %v:%v", i, k, v))
			}
			if len(want.Metrics) != len(got.Metrics) {
				t.Fatalf("(%d) Metrics count mismatch:\n\n%v\n\n%v", i, want.Metrics, got.Metrics)
			}
			for k, v := range want.Metrics {
				assert.Equal(v, got.Metrics[k], fmt.Sprintf("(%d) Metric %v:%v", i, k, v))
			}
			want.Meta = nil
			want.Metrics = nil
			got.Meta = nil
			got.Metrics = nil
			if enableOperationAndResourceNameV2 {
				want.Name = tt.operationNameV2
				want.Resource = tt.resourceNameV2
			} else {
				want.Name = tt.operationNameV1
				want.Resource = tt.resourceNameV1
			}
			assert.Equal(want, got, i)

			// test new top-level identification feature flag
			o.conf.Features["enable_otlp_compute_top_level_by_span_kind"] = struct{}{}
			got = o.convertSpan(res, lib, tt.in)
			wantMetrics := tt.topLevelOutMetrics
			if len(wantMetrics) != len(got.Metrics) {
				t.Fatalf("(%d) Metrics count mismatch:\n\n%v\n\n%v", i, wantMetrics, got.Metrics)
			}
			for k, v := range wantMetrics {
				assert.Equal(v, got.Metrics[k], fmt.Sprintf("(%d) Metric %v:%v", i, k, v))
			}
			delete(o.conf.Features, "enable_otlp_compute_top_level_by_span_kind")
		})
	}
}

func TestFlatten(t *testing.T) {
	for _, tt := range []map[string]string{
		{"a": "b", "c": "d"},
		{"x": "y"},
	} {
		assert.Equal(t, unflatten(flatten(tt).String()), tt)
	}
	assert.Equal(t, flatten(map[string]string{}).String(), "")
	assert.Equal(t, flatten(nil).String(), "")
}

func TestAppendTags(t *testing.T) {
	var str strings.Builder
	appendTags(&str, "a:b,c:d")
	assert.Equal(t, str.String(), "a:b,c:d")
	appendTags(&str, "e:f,g:h")
	assert.Equal(t, str.String(), "a:b,c:d,e:f,g:h")
	appendTags(&str, "i:j")
	assert.Equal(t, str.String(), "a:b,c:d,e:f,g:h,i:j")
}

func TestOTLPConvertSpanSetPeerService(t *testing.T) {
	t.Run("OperationAndResourceNameV1", func(t *testing.T) {
		testOTLPConvertSpanSetPeerService(false, t)
	})

	t.Run("OperationAndResourceNameV2", func(t *testing.T) {
		testOTLPConvertSpanSetPeerService(true, t)
	})
}

func TestOTelSpanToDDSpanSetPeerService(t *testing.T) {
	t.Run("OperationAndResourceNameV1", func(t *testing.T) {
		testOTelSpanToDDSpanSetPeerService(false, t)
	})

	t.Run("OperationAndResourceNameV2", func(t *testing.T) {
		testOTelSpanToDDSpanSetPeerService(true, t)
	})
}
func testOTLPConvertSpanSetPeerService(enableOperationAndResourceNameV2 bool, t *testing.T) {
	t.Helper()
	now := uint64(otlpTestSpan.StartTimestamp())
	cfg := NewTestConfig(t)
	if !enableOperationAndResourceNameV2 {
		cfg.Features["disable_operation_and_resource_name_logic_v2"] = struct{}{}
	}
	o := NewOTLPReceiverV1(nil, cfg, &statsd.NoOpClient{}, &timing.NoopReporter{})
	for i, tt := range []struct {
		rattr           map[string]string
		libname         string
		libver          string
		in              ptrace.Span
		out             *pb.Span
		operationNameV1 string
		operationNameV2 string
		resourceNameV1  string
		resourceNameV2  string
	}{
		{
			rattr: map[string]string{
				"service.version": "v1.2.3",
				"service.name":    "myservice",
			},
			libname: "ddtracer",
			libver:  "v2",
			in: testutil.NewOTLPSpan(&testutil.OTLPSpan{
				TraceID: otlpTestTraceID,
				SpanID:  otlpTestSpanID,
				Name:    "/path",
				Kind:    ptrace.SpanKindServer,
				Start:   now,
				End:     now + 200000000,
				Attributes: map[string]interface{}{
					"peer.service":           "userbase",
					"deployment.environment": "prod",
				},
			}),
			operationNameV1: "ddtracer.server",
			operationNameV2: "server.request",
			resourceNameV1:  "/path",
			resourceNameV2:  "/path",
			out: &pb.Span{
				Service:  "myservice",
				TraceID:  2594128270069917171,
				SpanID:   2594128270069917171,
				ParentID: 0,
				Start:    int64(now),
				Duration: 200000000,
				Meta: map[string]string{
					"env":                    "prod",
					"deployment.environment": "prod",
					"otel.trace_id":          "72df520af2bde7a5240031ead750e5f3",
					"otel.status_code":       "Unset",
					"otel.library.name":      "ddtracer",
					"otel.library.version":   "v2",
					"service.version":        "v1.2.3",
					"version":                "v1.2.3",
					"peer.service":           "userbase",
					"span.kind":              "server",
				},
				Type:    "web",
				Metrics: map[string]float64{},
			},
		},
		{
			rattr: map[string]string{
				"service.version": "v1.2.3",
				"service.name":    "myservice",
			},
			libname: "ddtracer",
			libver:  "v2",
			in: testutil.NewOTLPSpan(&testutil.OTLPSpan{
				TraceID: otlpTestTraceID,
				SpanID:  otlpTestSpanID,
				Name:    "/path",
				Kind:    ptrace.SpanKindServer,
				Start:   now,
				End:     now + 200000000,
				Attributes: map[string]interface{}{
					"db.instance":            "postgres",
					"peer.service":           "userbase",
					"deployment.environment": "prod",
				},
			}),
			operationNameV1: "ddtracer.server",
			operationNameV2: "server.request",
			resourceNameV1:  "/path",
			resourceNameV2:  "/path",
			out: &pb.Span{
				Service:  "myservice",
				TraceID:  2594128270069917171,
				SpanID:   2594128270069917171,
				ParentID: 0,
				Start:    int64(now),
				Duration: 200000000,
				Meta: map[string]string{
					"db.instance":            "postgres",
					"env":                    "prod",
					"deployment.environment": "prod",
					"otel.trace_id":          "72df520af2bde7a5240031ead750e5f3",
					"otel.status_code":       "Unset",
					"otel.library.name":      "ddtracer",
					"otel.library.version":   "v2",
					"service.version":        "v1.2.3",
					"version":                "v1.2.3",
					"peer.service":           "userbase",
					"span.kind":              "server",
				},
				Type:    "web",
				Metrics: map[string]float64{},
			},
		},
		{
			rattr: map[string]string{
				"service.version": "v1.2.3",
				"service.name":    "myservice",
			},
			libname: "ddtracer",
			libver:  "v2",
			in: testutil.NewOTLPSpan(&testutil.OTLPSpan{
				TraceID: otlpTestTraceID,
				SpanID:  otlpTestSpanID,
				Name:    "/path",
				Kind:    ptrace.SpanKindClient,
				Start:   now,
				End:     now + 200000000,
				Attributes: map[string]interface{}{
					"db.system":              "postgres",
					"net.peer.name":          "remotehost",
					"deployment.environment": "prod",
				},
			}),
			operationNameV1: "ddtracer.client",
			operationNameV2: "postgres.query",
			resourceNameV1:  "/path",
			resourceNameV2:  "/path",
			out: &pb.Span{
				Service:  "myservice",
				TraceID:  2594128270069917171,
				SpanID:   2594128270069917171,
				ParentID: 0,
				Start:    int64(now),
				Duration: 200000000,
				Meta: map[string]string{
					"env":                    "prod",
					"deployment.environment": "prod",
					"otel.trace_id":          "72df520af2bde7a5240031ead750e5f3",
					"otel.status_code":       "Unset",
					"otel.library.name":      "ddtracer",
					"otel.library.version":   "v2",
					"service.version":        "v1.2.3",
					"version":                "v1.2.3",
					"db.system":              "postgres",
					"net.peer.name":          "remotehost",
					"span.kind":              "client",
				},
				Type:    "db",
				Metrics: map[string]float64{},
			},
		},
		{
			rattr: map[string]string{
				"service.version": "v1.2.3",
				"service.name":    "myservice",
			},
			libname: "ddtracer",
			libver:  "v2",
			in: testutil.NewOTLPSpan(&testutil.OTLPSpan{
				TraceID: otlpTestTraceID,
				SpanID:  otlpTestSpanID,
				Name:    "/path",
				Kind:    ptrace.SpanKindClient,
				Start:   now,
				End:     now + 200000000,
				Attributes: map[string]interface{}{
					"rpc.service":            "GetInstance",
					"net.peer.name":          "remotehost",
					"deployment.environment": "prod",
				},
			}),
			operationNameV1: "ddtracer.client",
			operationNameV2: "client.request",
			resourceNameV1:  "/path",
			resourceNameV2:  "/path",
			out: &pb.Span{
				Service:  "myservice",
				TraceID:  2594128270069917171,
				SpanID:   2594128270069917171,
				ParentID: 0,
				Start:    int64(now),
				Duration: 200000000,
				Meta: map[string]string{
					"env":                    "prod",
					"deployment.environment": "prod",
					"otel.trace_id":          "72df520af2bde7a5240031ead750e5f3",
					"otel.status_code":       "Unset",
					"otel.library.name":      "ddtracer",
					"otel.library.version":   "v2",
					"service.version":        "v1.2.3",
					"version":                "v1.2.3",
					"rpc.service":            "GetInstance",
					"net.peer.name":          "remotehost",
					"span.kind":              "client",
				},
				Type:    "http",
				Metrics: map[string]float64{},
			},
		},
		{
			rattr: map[string]string{
				"service.version": "v1.2.3",
				"service.name":    "myservice",
			},
			libname: "ddtracer",
			libver:  "v2",
			in: testutil.NewOTLPSpan(&testutil.OTLPSpan{
				TraceID: otlpTestTraceID,
				SpanID:  otlpTestSpanID,
				Name:    "/path",
				Kind:    ptrace.SpanKindServer,
				Start:   now,
				End:     now + 200000000,
				Attributes: map[string]interface{}{
					"net.peer.name":          "remotehost",
					"deployment.environment": "prod",
				},
			}),
			operationNameV1: "ddtracer.server",
			operationNameV2: "server.request",
			resourceNameV1:  "/path",
			resourceNameV2:  "/path",
			out: &pb.Span{
				Service:  "myservice",
				TraceID:  2594128270069917171,
				SpanID:   2594128270069917171,
				ParentID: 0,
				Start:    int64(now),
				Duration: 200000000,
				Meta: map[string]string{
					"env":                    "prod",
					"deployment.environment": "prod",
					"otel.trace_id":          "72df520af2bde7a5240031ead750e5f3",
					"otel.status_code":       "Unset",
					"otel.library.name":      "ddtracer",
					"otel.library.version":   "v2",
					"service.version":        "v1.2.3",
					"version":                "v1.2.3",
					"net.peer.name":          "remotehost",
					"span.kind":              "server",
				},
				Type:    "web",
				Metrics: map[string]float64{},
			},
		},
		{
			rattr: map[string]string{
				"service.version": "v1.2.3",
				"service.name":    "myservice",
			},
			libname: "ddtracer",
			libver:  "v2",
			in: testutil.NewOTLPSpan(&testutil.OTLPSpan{
				TraceID: otlpTestTraceID,
				SpanID:  otlpTestSpanID,
				Name:    "/path",
				Kind:    ptrace.SpanKindServer,
				Start:   now,
				End:     now + 200000000,
				Attributes: map[string]interface{}{
					"aws.dynamodb.table_names": "my-table",
					"deployment.environment":   "prod",
				},
			}),
			operationNameV1: "ddtracer.server",
			operationNameV2: "server.request",
			resourceNameV1:  "/path",
			resourceNameV2:  "/path",
			out: &pb.Span{
				Service:  "myservice",
				TraceID:  2594128270069917171,
				SpanID:   2594128270069917171,
				ParentID: 0,
				Start:    int64(now),
				Duration: 200000000,
				Meta: map[string]string{
					"env":                      "prod",
					"deployment.environment":   "prod",
					"otel.trace_id":            "72df520af2bde7a5240031ead750e5f3",
					"otel.status_code":         "Unset",
					"otel.library.name":        "ddtracer",
					"otel.library.version":     "v2",
					"service.version":          "v1.2.3",
					"version":                  "v1.2.3",
					"aws.dynamodb.table_names": "my-table",
					"span.kind":                "server",
				},
				Type:    "web",
				Metrics: map[string]float64{},
			},
		},
		{
			rattr: map[string]string{
				"service.version": "v1.2.3",
				"service.name":    "myservice",
			},
			libname: "ddtracer",
			libver:  "v2",
			in: testutil.NewOTLPSpan(&testutil.OTLPSpan{
				TraceID: otlpTestTraceID,
				SpanID:  otlpTestSpanID,
				Name:    "/path",
				Kind:    ptrace.SpanKindServer,
				Start:   now,
				End:     now + 200000000,
				Attributes: map[string]interface{}{
					"faas.document.collection": "my-s3-bucket",
					"deployment.environment":   "prod",
				},
			}),
			operationNameV1: "ddtracer.server",
			operationNameV2: "server.request",
			resourceNameV1:  "/path",
			resourceNameV2:  "/path",
			out: &pb.Span{
				Service:  "myservice",
				TraceID:  2594128270069917171,
				SpanID:   2594128270069917171,
				ParentID: 0,
				Start:    int64(now),
				Duration: 200000000,
				Meta: map[string]string{
					"env":                      "prod",
					"deployment.environment":   "prod",
					"otel.trace_id":            "72df520af2bde7a5240031ead750e5f3",
					"otel.status_code":         "Unset",
					"otel.library.name":        "ddtracer",
					"otel.library.version":     "v2",
					"service.version":          "v1.2.3",
					"version":                  "v1.2.3",
					"faas.document.collection": "my-s3-bucket",
					"span.kind":                "server",
				},
				Type:    "web",
				Metrics: map[string]float64{},
			},
		},
	} {
		t.Run("", func(t *testing.T) {
			lib := pcommon.NewInstrumentationScope()
			lib.SetName(tt.libname)
			lib.SetVersion(tt.libver)
			assert := assert.New(t)
			res := pcommon.NewResource()
			for k, v := range tt.rattr {
				res.Attributes().PutStr(k, v)
			}
			got := o.convertSpan(res, lib, tt.in)
			want := tt.out
			if enableOperationAndResourceNameV2 {
				want.Name = tt.operationNameV2
				want.Resource = tt.resourceNameV2
			} else {
				want.Name = tt.operationNameV1
				want.Resource = tt.resourceNameV1
			}
			assert.Equal(want, got, i)
		})
	}
}

func testOTelSpanToDDSpanSetPeerService(enableOperationAndResourceNameV2 bool, t *testing.T) {
	now := uint64(otlpTestSpan.StartTimestamp())
	cfg := NewTestConfig(t)
	if !enableOperationAndResourceNameV2 {
		cfg.Features["disable_operation_and_resource_name_logic_v2"] = struct{}{}
	}
	o := NewOTLPReceiverV1(nil, cfg, &statsd.NoOpClient{}, &timing.NoopReporter{})
	for i, tt := range []struct {
		rattr           map[string]string
		libname         string
		libver          string
		in              ptrace.Span
		out             *pb.Span
		operationNameV1 string
		operationNameV2 string
		resourceNameV1  string
		resourceNameV2  string
	}{
		{
			rattr: map[string]string{
				"service.version":        "v1.2.3",
				"service.name":           "myservice",
				"deployment.environment": "prod",
			},
			libname: "ddtracer",
			libver:  "v2",
			in: testutil.NewOTLPSpan(&testutil.OTLPSpan{
				TraceID: otlpTestTraceID,
				SpanID:  otlpTestSpanID,
				Name:    "/path",
				Kind:    ptrace.SpanKindServer,
				Start:   now,
				End:     now + 200000000,
				Attributes: map[string]interface{}{
					"peer.service": "userbase",
				},
			}),
			operationNameV1: "ddtracer.server",
			operationNameV2: "server.request",
			resourceNameV1:  "/path",
			resourceNameV2:  "/path",
			out: &pb.Span{
				Service:  "myservice",
				TraceID:  2594128270069917171,
				SpanID:   2594128270069917171,
				ParentID: 0,
				Start:    int64(now),
				Duration: 200000000,
				Meta: map[string]string{
					"env":                    "prod",
					"deployment.environment": "prod",
					"otel.trace_id":          "72df520af2bde7a5240031ead750e5f3",
					"otel.status_code":       "Unset",
					"otel.scope.name":        "ddtracer",
					"otel.scope.version":     "v2",
					"otel.library.name":      "ddtracer",
					"otel.library.version":   "v2",
					"service.version":        "v1.2.3",
					"version":                "v1.2.3",
					"peer.service":           "userbase",
					"span.kind":              "server",
				},
				Type:    "web",
				Metrics: map[string]float64{},
			},
		},
		{
			rattr: map[string]string{
				"service.version":        "v1.2.3",
				"service.name":           "myservice",
				"deployment.environment": "prod",
			},
			libname: "ddtracer",
			libver:  "v2",
			in: testutil.NewOTLPSpan(&testutil.OTLPSpan{
				TraceID: otlpTestTraceID,
				SpanID:  otlpTestSpanID,
				Name:    "/path",
				Kind:    ptrace.SpanKindServer,
				Start:   now,
				End:     now + 200000000,
				Attributes: map[string]interface{}{
					"db.instance":  "postgres",
					"peer.service": "userbase",
				},
			}),
			operationNameV1: "ddtracer.server",
			operationNameV2: "server.request",
			resourceNameV1:  "/path",
			resourceNameV2:  "/path",
			out: &pb.Span{
				Service:  "myservice",
				TraceID:  2594128270069917171,
				SpanID:   2594128270069917171,
				ParentID: 0,
				Start:    int64(now),
				Duration: 200000000,
				Meta: map[string]string{
					"db.instance":            "postgres",
					"env":                    "prod",
					"deployment.environment": "prod",
					"otel.trace_id":          "72df520af2bde7a5240031ead750e5f3",
					"otel.status_code":       "Unset",
					"otel.scope.name":        "ddtracer",
					"otel.scope.version":     "v2",
					"otel.library.name":      "ddtracer",
					"otel.library.version":   "v2",
					"service.version":        "v1.2.3",
					"version":                "v1.2.3",
					"peer.service":           "userbase",
					"span.kind":              "server",
				},
				Type:    "web",
				Metrics: map[string]float64{},
			},
		},
		{
			rattr: map[string]string{
				"service.version":        "v1.2.3",
				"service.name":           "myservice",
				"deployment.environment": "prod",
			},
			libname: "ddtracer",
			libver:  "v2",
			in: testutil.NewOTLPSpan(&testutil.OTLPSpan{
				TraceID: otlpTestTraceID,
				SpanID:  otlpTestSpanID,
				Name:    "/path",
				Kind:    ptrace.SpanKindClient,
				Start:   now,
				End:     now + 200000000,
				Attributes: map[string]interface{}{
					"db.system":     "postgres",
					"net.peer.name": "remotehost",
				},
			}),
			operationNameV1: "ddtracer.client",
			operationNameV2: "postgres.query",
			resourceNameV1:  "/path",
			resourceNameV2:  "/path",
			out: &pb.Span{
				Service:  "myservice",
				TraceID:  2594128270069917171,
				SpanID:   2594128270069917171,
				ParentID: 0,
				Start:    int64(now),
				Duration: 200000000,
				Meta: map[string]string{
					"env":                    "prod",
					"deployment.environment": "prod",
					"otel.trace_id":          "72df520af2bde7a5240031ead750e5f3",
					"otel.status_code":       "Unset",
					"otel.scope.name":        "ddtracer",
					"otel.scope.version":     "v2",
					"otel.library.name":      "ddtracer",
					"otel.library.version":   "v2",
					"service.version":        "v1.2.3",
					"version":                "v1.2.3",
					"db.system":              "postgres",
					"net.peer.name":          "remotehost",
					"span.kind":              "client",
				},
				Type:    "db",
				Metrics: map[string]float64{},
			},
		},
		{
			rattr: map[string]string{
				"service.version":        "v1.2.3",
				"service.name":           "myservice",
				"deployment.environment": "prod",
			},
			libname: "ddtracer",
			libver:  "v2",
			in: testutil.NewOTLPSpan(&testutil.OTLPSpan{
				TraceID: otlpTestTraceID,
				SpanID:  otlpTestSpanID,
				Name:    "/path",
				Kind:    ptrace.SpanKindClient,
				Start:   now,
				End:     now + 200000000,
				Attributes: map[string]interface{}{
					"rpc.service":   "GetInstance",
					"net.peer.name": "remotehost",
				},
			}),
			operationNameV1: "ddtracer.client",
			operationNameV2: "client.request",
			resourceNameV1:  "/path",
			resourceNameV2:  "/path",
			out: &pb.Span{
				Service:  "myservice",
				TraceID:  2594128270069917171,
				SpanID:   2594128270069917171,
				ParentID: 0,
				Start:    int64(now),
				Duration: 200000000,
				Meta: map[string]string{
					"env":                    "prod",
					"deployment.environment": "prod",
					"otel.trace_id":          "72df520af2bde7a5240031ead750e5f3",
					"otel.status_code":       "Unset",
					"otel.scope.name":        "ddtracer",
					"otel.scope.version":     "v2",
					"otel.library.name":      "ddtracer",
					"otel.library.version":   "v2",
					"service.version":        "v1.2.3",
					"version":                "v1.2.3",
					"rpc.service":            "GetInstance",
					"net.peer.name":          "remotehost",
					"span.kind":              "client",
				},
				Type:    "http",
				Metrics: map[string]float64{},
			},
		},
		{
			rattr: map[string]string{
				"service.version":        "v1.2.3",
				"service.name":           "myservice",
				"deployment.environment": "prod",
			},
			libname: "ddtracer",
			libver:  "v2",
			in: testutil.NewOTLPSpan(&testutil.OTLPSpan{
				TraceID: otlpTestTraceID,
				SpanID:  otlpTestSpanID,
				Name:    "/path",
				Kind:    ptrace.SpanKindServer,
				Start:   now,
				End:     now + 200000000,
				Attributes: map[string]interface{}{
					"net.peer.name": "remotehost",
				},
			}),
			operationNameV1: "ddtracer.server",
			operationNameV2: "server.request",
			resourceNameV1:  "/path",
			resourceNameV2:  "/path",
			out: &pb.Span{
				Service:  "myservice",
				TraceID:  2594128270069917171,
				SpanID:   2594128270069917171,
				ParentID: 0,
				Start:    int64(now),
				Duration: 200000000,
				Meta: map[string]string{
					"env":                    "prod",
					"deployment.environment": "prod",
					"otel.trace_id":          "72df520af2bde7a5240031ead750e5f3",
					"otel.status_code":       "Unset",
					"otel.scope.name":        "ddtracer",
					"otel.scope.version":     "v2",
					"otel.library.name":      "ddtracer",
					"otel.library.version":   "v2",
					"service.version":        "v1.2.3",
					"version":                "v1.2.3",
					"net.peer.name":          "remotehost",
					"span.kind":              "server",
				},
				Type:    "web",
				Metrics: map[string]float64{},
			},
		},
		{
			rattr: map[string]string{
				"service.version":        "v1.2.3",
				"service.name":           "myservice",
				"deployment.environment": "prod",
			},
			libname: "ddtracer",
			libver:  "v2",
			in: testutil.NewOTLPSpan(&testutil.OTLPSpan{
				TraceID: otlpTestTraceID,
				SpanID:  otlpTestSpanID,
				Name:    "/path",
				Kind:    ptrace.SpanKindServer,
				Start:   now,
				End:     now + 200000000,
				Attributes: map[string]interface{}{
					"aws.dynamodb.table_names": "my-table",
				},
			}),
			operationNameV1: "ddtracer.server",
			operationNameV2: "server.request",
			resourceNameV1:  "/path",
			resourceNameV2:  "/path",
			out: &pb.Span{
				Service:  "myservice",
				TraceID:  2594128270069917171,
				SpanID:   2594128270069917171,
				ParentID: 0,
				Start:    int64(now),
				Duration: 200000000,
				Meta: map[string]string{
					"env":                      "prod",
					"deployment.environment":   "prod",
					"otel.trace_id":            "72df520af2bde7a5240031ead750e5f3",
					"otel.status_code":         "Unset",
					"otel.scope.name":          "ddtracer",
					"otel.scope.version":       "v2",
					"otel.library.name":        "ddtracer",
					"otel.library.version":     "v2",
					"service.version":          "v1.2.3",
					"version":                  "v1.2.3",
					"aws.dynamodb.table_names": "my-table",
					"span.kind":                "server",
				},
				Type:    "web",
				Metrics: map[string]float64{},
			},
		},
		{
			rattr: map[string]string{
				"service.version":        "v1.2.3",
				"service.name":           "myservice",
				"deployment.environment": "prod",
			},
			libname: "ddtracer",
			libver:  "v2",
			in: testutil.NewOTLPSpan(&testutil.OTLPSpan{
				TraceID: otlpTestTraceID,
				SpanID:  otlpTestSpanID,
				Name:    "/path",
				Kind:    ptrace.SpanKindServer,
				Start:   now,
				End:     now + 200000000,
				Attributes: map[string]interface{}{
					"faas.document.collection": "my-s3-bucket",
				},
			}),
			operationNameV1: "ddtracer.server",
			operationNameV2: "server.request",
			resourceNameV1:  "/path",
			resourceNameV2:  "/path",
			out: &pb.Span{
				Service:  "myservice",
				TraceID:  2594128270069917171,
				SpanID:   2594128270069917171,
				ParentID: 0,
				Start:    int64(now),
				Duration: 200000000,
				Meta: map[string]string{
					"env":                      "prod",
					"deployment.environment":   "prod",
					"otel.trace_id":            "72df520af2bde7a5240031ead750e5f3",
					"otel.status_code":         "Unset",
					"otel.scope.name":          "ddtracer",
					"otel.scope.version":       "v2",
					"otel.library.name":        "ddtracer",
					"otel.library.version":     "v2",
					"service.version":          "v1.2.3",
					"version":                  "v1.2.3",
					"faas.document.collection": "my-s3-bucket",
					"span.kind":                "server",
				},
				Type:    "web",
				Metrics: map[string]float64{},
			},
		},
	} {
		t.Run("", func(t *testing.T) {
			lib := pcommon.NewInstrumentationScope()
			lib.SetName(tt.libname)
			lib.SetVersion(tt.libver)
			assert := assert.New(t)
			res := pcommon.NewResource()
			for k, v := range tt.rattr {
				res.Attributes().PutStr(k, v)
			}
			got := transform.OtelSpanToDDSpan(tt.in, res, lib, o.conf)
			want := tt.out
			if enableOperationAndResourceNameV2 {
				want.Name = tt.operationNameV2
				want.Resource = tt.resourceNameV2
			} else {
				want.Name = tt.operationNameV1
				want.Resource = tt.resourceNameV1
			}
			assert.Equal(want, got, i)
		})
	}
}

func makeEventsSlice(name string, attrs map[string]any, timestamp int, dropped uint32) ptrace.SpanEventSlice {
	s := ptrace.NewSpanEventSlice()
	e := s.AppendEmpty()
	e.SetName(name)
	keys := make([]string, 0, len(attrs))
	for k := range attrs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		_, ok := e.Attributes().Get(k)
		if !ok {
			switch attrs[k].(type) {
			case []any:
				s := e.Attributes().PutEmptySlice(k)
				if v, ok := attrs[k].([]any); ok {
					s.FromRaw(v)
				}
			default:
				if v, ok := attrs[k].(string); ok {
					e.Attributes().PutStr(k, v)
				}
			}
		}
	}
	e.SetTimestamp(pcommon.Timestamp(timestamp))
	e.SetDroppedAttributesCount(dropped)
	return s
}

func TestComputeTopLevelAndMeasured(t *testing.T) {
	testCases := []struct {
		span        *pb.Span
		spanKind    ptrace.SpanKind
		hasTopLevel bool
		hasMeasured bool
	}{
		{
			&pb.Span{TraceID: 1, SpanID: 1, ParentID: 0, Service: "mcnulty", Type: "web"},
			ptrace.SpanKindServer,
			true,
			false,
		},
		{
			&pb.Span{TraceID: 1, SpanID: 2, ParentID: 1, Service: "mcnulty", Type: "sql"},
			ptrace.SpanKindClient,
			false,
			true,
		},
		{
			&pb.Span{TraceID: 1, SpanID: 3, ParentID: 2, Service: "master-db", Type: "sql"},
			ptrace.SpanKindConsumer,
			true,
			false,
		},
		{
			&pb.Span{TraceID: 1, SpanID: 4, ParentID: 1, Service: "redis", Type: "redis"},
			ptrace.SpanKindProducer,
			false,
			true,
		},
		{
			&pb.Span{TraceID: 1, SpanID: 1, ParentID: 0, Service: "mcnulty", Type: ""},
			ptrace.SpanKindClient,
			true,
			true,
		},
		{
			&pb.Span{TraceID: 1, SpanID: 1, ParentID: 0, Service: "mcnulty", Type: ""},
			ptrace.SpanKindInternal,
			true,
			false,
		},
		{
			&pb.Span{TraceID: 1, SpanID: 4, ParentID: 1, Service: "mcnulty", Type: ""},
			ptrace.SpanKindInternal,
			false,
			false,
		},
	}

	assert := assert.New(t)
	for _, tc := range testCases {
		computeTopLevelAndMeasured(tc.span, tc.spanKind)
		assert.Equal(tc.hasTopLevel, traceutil.HasTopLevel(tc.span))
		assert.Equal(tc.hasMeasured, traceutil.IsMeasured(tc.span))
	}
}

func generateTraceRequest(traceCount int, spanCount int, attrCount int, attrLength int) ptraceotlp.ExportRequest {
	traces := make([]testutil.OTLPResourceSpan, traceCount)
	for k := 0; k < traceCount; k++ {
		spans := make([]*testutil.OTLPSpan, spanCount)
		for i := 0; i < spanCount; i++ {
			attributes := make(map[string]interface{})
			for j := 0; j < attrCount; j++ {
				attributes["key_"+strconv.Itoa(j)] = strings.Repeat("x", attrLength)
			}

			spans[i] = &testutil.OTLPSpan{
				Name:       "/path",
				TraceState: "state",
				Kind:       ptrace.SpanKindServer,
				Attributes: attributes,
				StatusCode: ptrace.StatusCodeOk,
			}
		}
		rattributes := make(map[string]interface{})
		for j := 0; j < attrCount; j++ {
			rattributes["key_"+strconv.Itoa(j)] = strings.Repeat("x", attrLength)
		}
		rattributes["service.name"] = "test-service"
		rattributes["deployment.environment"] = "test-env"
		rspans := testutil.OTLPResourceSpan{
			Spans:      spans,
			LibName:    "stats-agent-test",
			LibVersion: "0.0.1",
			Attributes: rattributes,
		}
		traces[k] = rspans
	}
	return testutil.NewOTLPTracesRequest(traces)
}

func BenchmarkProcessRequestV1(b *testing.B) {
	benchmarkProcessRequest(false, b)
}

func BenchmarkProcessRequestV2(b *testing.B) {
	benchmarkProcessRequest(true, b)
}

func benchmarkProcessRequest(enableReceiveResourceSpansV2 bool, b *testing.B) {
	largeTraces := generateTraceRequest(10, 100, 100, 100)
	metadata := http.Header(map[string][]string{
		header.Lang:        {"go"},
		header.ContainerID: {"containerdID"},
	})
	out := make(chan *PayloadV1, 100)
	legacyOut := make(chan *Payload, 100) // used by the legacy receiver (disable_receive_resource_spans_v2)
	end := make(chan struct{})
	go func() {
		defer close(end)
		for {
			select {
			case <-out:
				// drain
			case <-legacyOut:
				// drain
			case <-end:
				return
			}
		}
	}()

	cfg := NewBenchmarkTestConfig(b)
	if !enableReceiveResourceSpansV2 {
		cfg.Features["disable_receive_resource_spans_v2"] = struct{}{}
	}
	r := NewOTLPReceiverWithLegacyOut(out, legacyOut, cfg, &statsd.NoOpClient{}, &timing.NoopReporter{})
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		r.processRequest(context.Background(), metadata, largeTraces)
	}
	b.StopTimer()
	end <- struct{}{}
	<-end
}

func BenchmarkProcessRequestTopLevelV1(b *testing.B) {
	benchmarkProcessRequestTopLevel(false, b)
}

func BenchmarkProcessRequestTopLevelV2(b *testing.B) {
	benchmarkProcessRequestTopLevel(true, b)
}

func benchmarkProcessRequestTopLevel(enableReceiveResourceSpansV2 bool, b *testing.B) {
	largeTraces := generateTraceRequest(10, 100, 100, 100)
	metadata := http.Header(map[string][]string{
		header.Lang:        {"go"},
		header.ContainerID: {"containerdID"},
	})
	out := make(chan *PayloadV1, 100)
	legacyOut := make(chan *Payload, 100) // used by the legacy receiver (disable_receive_resource_spans_v2)
	end := make(chan struct{})
	go func() {
		defer close(end)
		for {
			select {
			case <-out:
				// drain
			case <-legacyOut:
				// drain
			case <-end:
				return
			}
		}
	}()

	cfg := NewBenchmarkTestConfig(b)
	if !enableReceiveResourceSpansV2 {
		cfg.Features["disable_receive_resource_spans_v2"] = struct{}{}
	}
	cfg.Features["enable_otlp_compute_top_level_by_span_kind"] = struct{}{}
	r := NewOTLPReceiverWithLegacyOut(out, legacyOut, cfg, &statsd.NoOpClient{}, &timing.NoopReporter{})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		r.processRequest(context.Background(), metadata, largeTraces)
	}
	b.StopTimer()
	end <- struct{}{}
	<-end
}

func TestConvertSpanDBNameMapping(t *testing.T) {
	tests := []struct {
		name         string
		sattrs       map[string]string
		rattrs       map[string]string
		expectedName string
		shouldMap    bool
	}{
		{
			name:         "db.namespace in span attributes, no db.name",
			sattrs:       map[string]string{string(semconv127.DBNamespaceKey): "testdb"},
			expectedName: "testdb",
			shouldMap:    true,
		},
		{
			name:         "db.namespace in resource attributes, no db.name",
			rattrs:       map[string]string{string(semconv127.DBNamespaceKey): "testdb"},
			expectedName: "testdb",
			shouldMap:    true,
		},
		{
			name:         "db.namespace in both, resource takes precedence",
			sattrs:       map[string]string{string(semconv127.DBNamespaceKey): "span-db"},
			rattrs:       map[string]string{string(semconv127.DBNamespaceKey): "resource-db"},
			expectedName: "resource-db",
			shouldMap:    true,
		},
		{
			name:         "db.name already exists, should not map",
			sattrs:       map[string]string{"db.name": "existing-db", string(semconv127.DBNamespaceKey): "testdb"},
			expectedName: "existing-db",
			shouldMap:    false,
		},
		{
			name:      "no db.namespace, should not map",
			sattrs:    map[string]string{},
			shouldMap: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := NewTestConfig(t)
			rcv := NewOTLPReceiverV1(nil, cfg, &statsd.NoOpClient{}, &timing.NoopReporter{})

			span := ptrace.NewSpan()
			span.SetName("test-span")
			span.SetSpanID(pcommon.SpanID([8]byte{1, 2, 3, 4, 5, 6, 7, 8}))
			span.SetTraceID(pcommon.TraceID([16]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}))

			for k, v := range tt.sattrs {
				span.Attributes().PutStr(k, v)
			}

			res := pcommon.NewResource()
			for k, v := range tt.rattrs {
				res.Attributes().PutStr(k, v)
			}

			lib := pcommon.NewInstrumentationScope()
			lib.SetName("test-lib")

			ddspan := rcv.convertSpan(res, lib, span)

			if tt.shouldMap {
				assert.Equal(t, tt.expectedName, ddspan.Meta["db.name"])
			} else {
				if tt.expectedName != "" {
					assert.Equal(t, tt.expectedName, ddspan.Meta["db.name"])
				} else {
					assert.Empty(t, ddspan.Meta["db.name"])
				}
			}
		})
	}
}

// TestConvertSpanSpanAttributePrecedence verifies that, in the V1 convertSpan path, a span attribute
// wins over a resource attribute with the same key, including when the span value is numeric.
func TestConvertSpanSpanAttributePrecedence(t *testing.T) {
	for _, tt := range []struct {
		name        string
		setSpanAttr func(pcommon.Map)
		wantMeta    string
		wantMetric  float64
	}{
		{name: "string", setSpanAttr: func(m pcommon.Map) { m.PutStr("team", "infra") }, wantMeta: "infra"},
		{name: "int", setSpanAttr: func(m pcommon.Map) { m.PutInt("team", 7) }, wantMetric: 7},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rcv := NewOTLPReceiverV1(nil, NewTestConfig(t), &statsd.NoOpClient{}, &timing.NoopReporter{})
			span := ptrace.NewSpan()
			span.SetName("test-span")
			tt.setSpanAttr(span.Attributes())
			res := pcommon.NewResource()
			res.Attributes().PutStr("team", "core")

			ddspan := rcv.convertSpan(res, pcommon.NewInstrumentationScope(), span)

			if tt.wantMeta != "" {
				assert.Equal(t, tt.wantMeta, ddspan.Meta["team"])
			} else {
				assert.NotContains(t, ddspan.Meta, "team")
			}
			if tt.wantMetric != 0 {
				assert.Equal(t, tt.wantMetric, ddspan.Metrics["team"])
			} else {
				assert.NotContains(t, ddspan.Metrics, "team")
			}
		})
	}
}

// idxStringAttribute returns the value of the string attribute key of the span, the idx
// equivalent of the pb span Meta[key].
func idxStringAttribute(span *idx.InternalSpan, key string) (string, bool) {
	v, ok := span.GetAttribute(key)
	if !ok || v == nil {
		return "", false
	}
	ref, ok := v.Value.(*idx.AnyValue_StringValueRef)
	if !ok {
		return "", false
	}
	return span.Strings.Get(ref.StringValueRef), true
}

// TestTracerDecisionMakerPrefersRealDecision checks that "-0", the tracer's startup fallback, is returned
// only when no other decision maker is present on the chunk, from either `_dd.p.dm` or the tracestate.
func TestTracerDecisionMakerPrefersRealDecision(t *testing.T) {
	dm := func(v string) *pb.Span { return &pb.Span{Meta: map[string]string{"_dd.p.dm": v}} }
	ts := func(v string) *pb.Span { return &pb.Span{Meta: map[string]string{"w3c.tracestate": v}} }
	tests := []struct {
		name     string
		spans    pb.Trace
		expected string
		ok       bool
	}{
		{"default then rule", pb.Trace{dm("-0"), dm("-3")}, "-3", true},
		{"rule then default", pb.Trace{dm("-3"), dm("-0")}, "-3", true},
		{"first real decision wins", pb.Trace{dm("-0"), dm("-3"), dm("-8")}, "-3", true},
		{"tracestate beats default attribute", pb.Trace{dm("-0"), ts("dd=s:2;t.dm:-11")}, "-11", true},
		{"attribute beats tracestate", pb.Trace{ts("dd=s:2;t.dm:-11"), dm("-3")}, "-3", true},
		{"only default", pb.Trace{dm("-0"), ts("dd=s:1;t.dm:-0")}, "-0", true},
		{"out of range attribute skipped", pb.Trace{dm("-0"), dm("-99999999999")}, "-0", true},
		{"out of range tracestate skipped", pb.Trace{dm("-0"), ts("dd=s:2;t.dm:-99999999999")}, "-0", true},
		{"no decision maker", pb.Trace{{}, dm("abc")}, "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := tracerDecisionMaker(tt.spans)
			assert.Equal(t, tt.ok, ok)
			assert.Equal(t, tt.expected, got)
		})
	}
}
