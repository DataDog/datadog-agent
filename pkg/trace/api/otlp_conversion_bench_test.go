// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package api

import (
	"fmt"
	"testing"
	"time"

	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"

	pb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/trace"
	"github.com/DataDog/datadog-agent/pkg/proto/pbgo/trace/idx"
	"github.com/DataDog/datadog-agent/pkg/trace/config"
	"github.com/DataDog/datadog-agent/pkg/trace/timing"
	"github.com/DataDog/datadog-agent/pkg/trace/transform"
	"github.com/DataDog/datadog-go/v5/statsd"
)

// BenchmarkOTelSpanConversion compares, per span, the conversion of an OTel span
// into an idx span through a pb span (transform.OtelSpanToDDSpan, then
// ConvertToIdx of a one-span payload, as before the OTLP receiver emitted V1
// payloads) and directly (transform.OtelSpanToIdxSpanWithConvertedFields), over several span
// shapes.
func BenchmarkOTelSpanConversion(b *testing.B) {
	conf := config.New()
	res, lib := otelBenchResourceAndScope()
	for _, shape := range otelSpanBenchShapes() {
		b.Run(shape.name+"/pb+ConvertToIdx", func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				ddspan := transform.OtelSpanToDDSpan(shape.span, res, lib, conf)
				_ = ConvertToIdx(&pb.TracerPayload{Chunks: []*pb.TraceChunk{{Spans: []*pb.Span{ddspan}}}}, "")
			}
		})
		b.Run(shape.name+"/native", func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				_, _ = transform.OtelSpanToIdxSpanWithConvertedFields(shape.span, res, lib, conf, idx.NewStringTable(), nil, "")
			}
		})
	}
}

// BenchmarkOTLPReceiverConversion compares the conversion of the same ResourceSpans into a V1
// payload by the receiver: through a pb payload (receiveResourceSpansV2, then ConvertToIdx) and
// natively (receiveResourceSpansV2Idx). The "pb" arm, receiveResourceSpansV2 alone, measures the
// receiver's legacy pb output without converting it to V1. Unlike BenchmarkOTelSpanConversion, it includes chunk
// assembly, sampling decisions, field promotion and string sharing between spans. Each trace
// has one span of each of otelSpanBenchShapes.
func BenchmarkOTLPReceiverConversion(b *testing.B) {
	shapes := otelSpanBenchShapes()
	for _, traces := range []int{1, 10, 100} {
		rspans := ptrace.NewResourceSpans()
		res, lib := otelBenchResourceAndScope()
		res.CopyTo(rspans.Resource())
		ss := rspans.ScopeSpans().AppendEmpty()
		lib.CopyTo(ss.Scope())
		for t := range traces {
			for i, shape := range shapes {
				s := ss.Spans().AppendEmpty()
				shape.span.CopyTo(s)
				s.SetTraceID(pcommon.TraceID{0: byte(t >> 8), 1: byte(t), 13: byte(t >> 8), 14: byte(t), 15: 1})
				s.SetSpanID(pcommon.SpanID{0: byte(t >> 8), 1: byte(t), 7: byte(i + 1)})
				s.SetParentSpanID(pcommon.SpanID{})
				if i > 0 {
					s.SetParentSpanID(pcommon.SpanID{0: byte(t >> 8), 1: byte(t), 7: 1})
				}
			}
		}
		o := NewOTLPReceiver(nil, NewBenchmarkTestConfig(b), &statsd.NoOpClient{}, &timing.NoopReporter{})
		run := func(name string, convert func()) {
			b.Run(fmt.Sprintf("traces=%d/%s", traces, name), func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					convert()
				}
				b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*traces*len(shapes)), "ns/span")
			})
		}
		run("pb", func() {
			_, _ = o.receiveResourceSpansV2(b.Context(), rspans, false, nil)
		})
		run("pb+ConvertToIdx", func() {
			p, _ := o.receiveResourceSpansV2(b.Context(), rspans, false, nil)
			_ = ConvertToIdx(p.TracerPayload, "")
		})
		run("native", func() {
			_, _ = o.receiveResourceSpansV2Idx(b.Context(), rspans, false, nil)
		})
	}
}

// otelBenchResourceAndScope returns the resource and the instrumentation scope of the benchmarked spans.
func otelBenchResourceAndScope() (pcommon.Resource, pcommon.InstrumentationScope) {
	res := pcommon.NewResource()
	rattrs := res.Attributes()
	rattrs.PutStr("service.name", "bench-service")
	rattrs.PutStr("deployment.environment.name", "bench")
	rattrs.PutStr("service.version", "1.2.3")
	rattrs.PutStr("telemetry.sdk.language", "go")
	rattrs.PutStr("host.name", "bench-host")
	lib := pcommon.NewInstrumentationScope()
	lib.SetName("bench-scope")
	lib.SetVersion("1.0.0")
	return res, lib
}

type otelSpanBenchShape struct {
	name string
	span ptrace.Span
}

func otelSpanBenchShapes() []otelSpanBenchShape {
	now := time.Now().UnixNano()
	newSpan := func(kind ptrace.SpanKind, name string) ptrace.Span {
		s := ptrace.NewSpan()
		s.SetTraceID(pcommon.TraceID{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16})
		s.SetSpanID(pcommon.SpanID{1, 2, 3, 4, 5, 6, 7, 8})
		s.SetParentSpanID(pcommon.SpanID{8, 7, 6, 5, 4, 3, 2, 1})
		s.SetKind(kind)
		s.SetName(name)
		s.SetStartTimestamp(pcommon.Timestamp(now - 1e6))
		s.SetEndTimestamp(pcommon.Timestamp(now))
		return s
	}

	fewAttrs := newSpan(ptrace.SpanKindInternal, "work")
	fewAttrs.Attributes().PutStr("component", "worker")
	fewAttrs.Attributes().PutInt("items", 3)

	manyAttrs := newSpan(ptrace.SpanKindInternal, "work")
	for i := 0; i < 40; i++ {
		manyAttrs.Attributes().PutStr(fmt.Sprintf("custom.string.%d", i), fmt.Sprintf("value-%d", i))
	}
	for i := 0; i < 10; i++ {
		manyAttrs.Attributes().PutDouble(fmt.Sprintf("custom.number.%d", i), float64(i))
	}

	eventsLinks := newSpan(ptrace.SpanKindServer, "handle")
	for i := 0; i < 3; i++ {
		e := eventsLinks.Events().AppendEmpty()
		e.SetName(fmt.Sprintf("event-%d", i))
		e.SetTimestamp(pcommon.Timestamp(now - 5e5))
		e.Attributes().PutStr("message", "something happened")
		e.Attributes().PutInt("attempt", int64(i))
		arr := e.Attributes().PutEmptySlice("tags")
		arr.AppendEmpty().SetStr("a")
		arr.AppendEmpty().SetStr("b")
		l := eventsLinks.Links().AppendEmpty()
		l.SetTraceID(pcommon.TraceID{16, 15, 14, 13, 12, 11, 10, 9, 8, 7, 6, 5, 4, 3, 2, 1})
		l.SetSpanID(pcommon.SpanID{byte(i), 2, 3, 4, 5, 6, 7, 8})
		l.TraceState().FromRaw("dd=s:1")
		l.Attributes().PutStr("link.reason", "follows")
	}
	exc := eventsLinks.Events().AppendEmpty()
	exc.SetName("exception")
	exc.Attributes().PutStr("exception.message", "boom")
	exc.Attributes().PutStr("exception.type", "Error")

	httpServer := newSpan(ptrace.SpanKindServer, "GET /users/:id")
	httpServer.Attributes().PutStr("http.request.method", "GET")
	httpServer.Attributes().PutStr("http.route", "/users/:id")
	httpServer.Attributes().PutStr("url.path", "/users/42")
	httpServer.Attributes().PutStr("url.scheme", "https")
	httpServer.Attributes().PutInt("http.response.status_code", 200)
	httpServer.Attributes().PutStr("user_agent.original", "bench/1.0")
	httpServer.Attributes().PutStr("client.address", "10.0.0.1")
	httpServer.Attributes().PutStr("network.protocol.version", "1.1")

	db := newSpan(ptrace.SpanKindClient, "SELECT users")
	db.Attributes().PutStr("db.system", "postgresql")
	db.Attributes().PutStr("db.namespace", "bench")
	db.Attributes().PutStr("db.query.text", "SELECT * FROM users WHERE id = 42")
	db.Attributes().PutStr("db.operation.name", "SELECT")
	db.Attributes().PutStr("server.address", "db.local")
	db.Attributes().PutInt("server.port", 5432)

	messaging := newSpan(ptrace.SpanKindProducer, "publish orders")
	messaging.Attributes().PutStr("messaging.system", "kafka")
	messaging.Attributes().PutStr("messaging.operation", "publish")
	messaging.Attributes().PutStr("messaging.destination.name", "orders")
	messaging.Attributes().PutStr("messaging.kafka.message.key", "order-42")
	messaging.Attributes().PutInt("messaging.kafka.destination.partition", 3)
	messaging.Attributes().PutStr("server.address", "kafka.local")

	return []otelSpanBenchShape{
		{"few-attributes", fewAttrs},
		{"many-attributes", manyAttrs},
		{"events-links", eventsLinks},
		{"http-server", httpServer},
		{"db-client", db},
		{"messaging-producer", messaging},
	}
}

// BenchmarkOTLPReceiverWorstCases benchmarks payload shapes that stress specific
// optimization boundaries (single-span payloads with heavy resources, 0% string-intern
// hit rate, heavy events/links, many single-span traces, attribute collisions, and
// K8s-style heavy resource attributes across many spans).
func BenchmarkOTLPReceiverWorstCases(b *testing.B) {
	now := time.Now().UnixNano()
	newSpan := func(ss ptrace.ScopeSpans, traceIdx, spanIdx int) ptrace.Span {
		s := ss.Spans().AppendEmpty()
		s.SetTraceID(pcommon.TraceID{0: byte(traceIdx >> 8), 1: byte(traceIdx), 13: byte(traceIdx >> 8), 14: byte(traceIdx), 15: 1})
		s.SetSpanID(pcommon.SpanID{0: byte(traceIdx >> 8), 1: byte(traceIdx), 6: byte(spanIdx >> 8), 7: byte(spanIdx + 1)})
		if spanIdx > 0 {
			s.SetParentSpanID(pcommon.SpanID{0: byte(traceIdx >> 8), 1: byte(traceIdx), 7: 1})
		}
		s.SetKind(ptrace.SpanKindInternal)
		s.SetName("op")
		s.SetStartTimestamp(pcommon.Timestamp(now - 1e6))
		s.SetEndTimestamp(pcommon.Timestamp(now))
		return s
	}

	type worstCase struct {
		name      string
		numSpans  int
		buildFunc func() ptrace.ResourceSpans
	}

	cases := []worstCase{
		{
			// Worst case for resource pre-interning and shared slab oversizing:
			// only 1 span, but 80 resource attributes.
			name:     "1-span-80-res-attrs",
			numSpans: 1,
			buildFunc: func() ptrace.ResourceSpans {
				rs := ptrace.NewResourceSpans()
				res, lib := otelBenchResourceAndScope()
				res.CopyTo(rs.Resource())
				for i := range 75 {
					rs.Resource().Attributes().PutStr(fmt.Sprintf("k8s.label.key_%d", i), fmt.Sprintf("label-val-%d", i))
				}
				ss := rs.ScopeSpans().AppendEmpty()
				lib.CopyTo(ss.Scope())
				s := newSpan(ss, 0, 0)
				s.Attributes().PutStr("component", "worker")
				return rs
			},
		},
		{
			// Worst case for string-table lookups and lastKey cache:
			// 60 unique high-cardinality keys & values per span (0% intern hit rate).
			name:     "unique-keys-high-card",
			numSpans: 60,
			buildFunc: func() ptrace.ResourceSpans {
				rs := ptrace.NewResourceSpans()
				res, lib := otelBenchResourceAndScope()
				res.CopyTo(rs.Resource())
				ss := rs.ScopeSpans().AppendEmpty()
				lib.CopyTo(ss.Scope())
				for t := range 20 {
					for i := range 3 {
						s := newSpan(ss, t, i)
						for k := range 60 {
							s.Attributes().PutStr(
								fmt.Sprintf("custom.t%d.s%d.k%d", t, i, k),
								fmt.Sprintf("val-%d-%d-%d", t, i, k),
							)
						}
					}
				}
				return rs
			},
		},
		{
			// Worst case for event/link slab allocation and growth:
			// 20 events (scalar, array, map attrs) + 10 links (nested attrs) per span.
			name:     "heavy-events-links",
			numSpans: 20,
			buildFunc: func() ptrace.ResourceSpans {
				rs := ptrace.NewResourceSpans()
				res, lib := otelBenchResourceAndScope()
				res.CopyTo(rs.Resource())
				ss := rs.ScopeSpans().AppendEmpty()
				lib.CopyTo(ss.Scope())
				for t := range 10 {
					for i := range 2 {
						s := newSpan(ss, t, i)
						for e := range 20 {
							ev := s.Events().AppendEmpty()
							ev.SetName(fmt.Sprintf("ev-%d", e))
							ev.SetTimestamp(pcommon.Timestamp(now - 5e5))
							ev.Attributes().PutStr("msg", "event happened")
							ev.Attributes().PutInt("idx", int64(e))
							ev.Attributes().PutBool("ok", e%2 == 0)
							ev.Attributes().PutDouble("ratio", 0.5)
							arr := ev.Attributes().PutEmptySlice("tags")
							arr.AppendEmpty().SetStr("a")
							arr.AppendEmpty().SetStr("b")
							arr.AppendEmpty().SetStr("c")
						}
						for l := range 10 {
							lk := s.Links().AppendEmpty()
							lk.SetTraceID(pcommon.TraceID{16, 15, 14, 13, 12, 11, 10, 9, 8, 7, 6, 5, 4, 3, byte(t), byte(l)})
							lk.SetSpanID(pcommon.SpanID{byte(l), 2, 3, 4, 5, 6, 7, 8})
							lk.TraceState().FromRaw("dd=s:1")
							lk.Attributes().PutStr("reason", "follows")
							lk.Attributes().PutInt("seq", int64(l))
						}
					}
				}
				return rs
			},
		},
		{
			// Worst case for per-trace / per-span fixed overhead and chunk creation:
			// 200 single-span traces with minimal attributes and sampling metadata.
			name:     "200-single-span-traces",
			numSpans: 200,
			buildFunc: func() ptrace.ResourceSpans {
				rs := ptrace.NewResourceSpans()
				res, lib := otelBenchResourceAndScope()
				res.CopyTo(rs.Resource())
				ss := rs.ScopeSpans().AppendEmpty()
				lib.CopyTo(ss.Scope())
				for t := range 200 {
					s := newSpan(ss, t, 0)
					s.TraceState().FromRaw("dd=s:1;t.dm:-4")
					s.Attributes().PutInt("_sampling_priority_v1", 2)
				}
				return rs
			},
		},
		{
			// Realistic K8s/cloud payload: 200 spans sharing 50 resource attributes.
			name:     "200-spans-50-res-attrs",
			numSpans: 200,
			buildFunc: func() ptrace.ResourceSpans {
				rs := ptrace.NewResourceSpans()
				res, lib := otelBenchResourceAndScope()
				res.CopyTo(rs.Resource())
				for i := range 45 {
					rs.Resource().Attributes().PutStr(fmt.Sprintf("k8s.pod.label.%d", i), fmt.Sprintf("pod-val-%d", i))
				}
				ss := rs.ScopeSpans().AppendEmpty()
				lib.CopyTo(ss.Scope())
				for t := range 50 {
					for i := range 4 {
						s := newSpan(ss, t, i)
						s.Attributes().PutStr("http.request.method", "GET")
						s.Attributes().PutInt("http.response.status_code", 200)
					}
				}
				return rs
			},
		},
		{
			// Worst case for attribute precedence/collision checks:
			// span numeric & string attributes collide with 30 resource attributes.
			name:     "attribute-collisions",
			numSpans: 60,
			buildFunc: func() ptrace.ResourceSpans {
				rs := ptrace.NewResourceSpans()
				res, lib := otelBenchResourceAndScope()
				res.CopyTo(rs.Resource())
				for i := range 30 {
					rs.Resource().Attributes().PutStr(fmt.Sprintf("shared.attr.%d", i), fmt.Sprintf("res-%d", i))
				}
				ss := rs.ScopeSpans().AppendEmpty()
				lib.CopyTo(ss.Scope())
				for t := range 20 {
					for i := range 3 {
						s := newSpan(ss, t, i)
						for k := range 15 {
							s.Attributes().PutInt(fmt.Sprintf("shared.attr.%d", k), int64(k))
						}
						for k := 15; k < 30; k++ {
							s.Attributes().PutStr(fmt.Sprintf("shared.attr.%d", k), fmt.Sprintf("span-%d", k))
						}
					}
				}
				return rs
			},
		},
	}

	for _, tc := range cases {
		rspans := tc.buildFunc()
		o := NewOTLPReceiver(nil, NewBenchmarkTestConfig(b), &statsd.NoOpClient{}, &timing.NoopReporter{})
		run := func(arm string, convert func()) {
			b.Run(tc.name+"/"+arm, func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					convert()
				}
				b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*tc.numSpans), "ns/span")
			})
		}
		run("pb+ConvertToIdx", func() {
			p, _ := o.receiveResourceSpansV2(b.Context(), rspans, false, nil)
			_ = ConvertToIdx(p.TracerPayload, "")
		})
		run("native", func() {
			_, _ = o.receiveResourceSpansV2Idx(b.Context(), rspans, false, nil)
		})
	}
}
