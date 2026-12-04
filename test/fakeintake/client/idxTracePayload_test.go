// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package client

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/trace"
	"github.com/DataDog/datadog-agent/pkg/proto/pbgo/trace/idx"
	"github.com/DataDog/datadog-agent/test/fakeintake/aggregator"
)

func strRef(ref uint32) *idx.AnyValue {
	return &idx.AnyValue{Value: &idx.AnyValue_StringValueRef{StringValueRef: ref}}
}

func TestIdxStr(t *testing.T) {
	strings := []string{"", "service", "env"}
	assert.Equal(t, "service", IdxStr(strings, 1))
	// Reference 0 is the empty-string sentinel.
	assert.Equal(t, "", IdxStr(strings, 0))
	// An out-of-range reference must not panic.
	assert.Equal(t, "", IdxStr(strings, 42))
}

func TestIdxAttrs(t *testing.T) {
	strings := []string{"", "http.method", "GET", "_sampling_priority_v1", "retries"}
	attrs := map[uint32]*idx.AnyValue{
		1: strRef(2),
		3: {Value: &idx.AnyValue_DoubleValue{DoubleValue: 1}},
		4: {Value: &idx.AnyValue_IntValue{IntValue: 3}},
	}

	v, ok := IdxStrAttr(strings, attrs, "http.method")
	assert.True(t, ok)
	assert.Equal(t, "GET", v)

	_, ok = IdxStrAttr(strings, attrs, "missing")
	assert.False(t, ok)

	// A numeric attribute is not a string attribute.
	_, ok = IdxStrAttr(strings, attrs, "retries")
	assert.False(t, ok)

	n, ok := IdxNumAttr(strings, attrs, "_sampling_priority_v1")
	assert.True(t, ok)
	assert.Equal(t, float64(1), n)

	n, ok = IdxNumAttr(strings, attrs, "retries")
	assert.True(t, ok)
	assert.Equal(t, float64(3), n)

	_, ok = IdxNumAttr(strings, attrs, "http.method")
	assert.False(t, ok)

	assert.True(t, IdxHasAttr(strings, attrs, "http.method"))
	assert.True(t, IdxHasAttr(strings, attrs, "retries"))
	assert.False(t, IdxHasAttr(strings, attrs, "missing"))
}

func TestIdxChunkTraceID(t *testing.T) {
	full := []byte{
		0x00, 0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77,
		0x88, 0x99, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff,
	}
	assert.Equal(t, uint64(0x8899aabbccddeeff), IdxChunkTraceID(&idx.TraceChunk{TraceID: full}))

	// A trace ID may be serialized with its leading zero bytes trimmed; the
	// bytes present are the least-significant ones.
	assert.Equal(t, uint64(0xAF), IdxChunkTraceID(&idx.TraceChunk{TraceID: []byte{0xAF}}))
	assert.Equal(t, uint64(0x0102030405060708), IdxChunkTraceID(&idx.TraceChunk{
		TraceID: []byte{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08},
	}))
	assert.Equal(t, uint64(0), IdxChunkTraceID(&idx.TraceChunk{}))
}

func TestIdxPayloadHasService(t *testing.T) {
	payload := &aggregator.TracePayload{AgentPayload: &pb.AgentPayload{
		IdxTracerPayloads: []*idx.TracerPayload{{
			Strings: []string{"", "tracegen", "other"},
			Chunks: []*idx.TraceChunk{{
				Spans: []*idx.Span{{ServiceRef: 1}},
			}},
		}},
	}}

	assert.True(t, IdxPayloadHasService(payload, "tracegen"))
	assert.False(t, IdxPayloadHasService(payload, "other"))
	// A payload carrying only the legacy tracer payloads has no idx service.
	assert.False(t, IdxPayloadHasService(&aggregator.TracePayload{AgentPayload: &pb.AgentPayload{
		TracerPayloads: []*pb.TracerPayload{{Chunks: []*pb.TraceChunk{{
			Spans: []*pb.Span{{Service: "tracegen"}},
		}}}},
	}}, "tracegen"))
}

func TestLegacyTracerPayloadsAndIdxConversion(t *testing.T) {
	assert.Equal(t, &pb.TracerPayload{Tags: map[string]string{}}, IdxToLegacyTracerPayload(nil))
	assert.Nil(t, LegacyTracerPayloads(nil))

	strs := []string{
		"", "svc", "op", "res", "web", "prod", "1.0.0", "http", "host-1", "cid-1",
		"go", "1.22", "dd-trace-go", "app-1", "origin-1",
		"custom.str", "val", "custom.int", "custom.dbl", "custom.bool", "custom.bytes",
		"env", "existing-env", "chunk.tag", "cval", "payload.tag", "pval",
	}
	ref := func(s string) uint32 {
		for i, v := range strs {
			if v == s {
				return uint32(i)
			}
		}
		t.Fatalf("missing string %q", s)
		return 0
	}

	// 12-byte trimmed trace ID (upper 4 bytes non-zero, leading 4 zero bytes trimmed).
	trimmedTID := []byte{0x01, 0x02, 0x03, 0x04, 0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x88}
	idxTP := &idx.TracerPayload{
		Strings:            strs,
		ContainerIDRef:     ref("cid-1"),
		LanguageNameRef:    ref("go"),
		LanguageVersionRef: ref("1.22"),
		TracerVersionRef:   ref("dd-trace-go"),
		HostnameRef:        ref("host-1"),
		EnvRef:             ref("prod"),
		AppVersionRef:      ref("app-1"),
		Attributes: map[uint32]*idx.AnyValue{
			ref("payload.tag"): strRef(ref("pval")),
		},
		Chunks: []*idx.TraceChunk{{
			Priority:          2,
			OriginRef:         ref("origin-1"),
			DroppedTrace:      true,
			TraceID:           trimmedTID,
			SamplingMechanism: 4,
			Attributes: map[uint32]*idx.AnyValue{
				ref("chunk.tag"): strRef(ref("cval")),
			},
			Spans: []*idx.Span{{
				ServiceRef:   ref("svc"),
				NameRef:      ref("op"),
				ResourceRef:  ref("res"),
				SpanID:       99,
				ParentID:     11,
				Start:        1000,
				Duration:     250,
				Error:        true,
				TypeRef:      ref("web"),
				EnvRef:       ref("prod"),
				VersionRef:   ref("1.0.0"),
				ComponentRef: ref("http"),
				Kind:         idx.SpanKind_SPAN_KIND_SERVER,
				Attributes: map[uint32]*idx.AnyValue{
					ref("custom.str"):   strRef(ref("val")),
					ref("custom.int"):   {Value: &idx.AnyValue_IntValue{IntValue: 7}},
					ref("custom.dbl"):   {Value: &idx.AnyValue_DoubleValue{DoubleValue: 2.5}},
					ref("custom.bool"):  {Value: &idx.AnyValue_BoolValue{BoolValue: true}},
					ref("custom.bytes"): {Value: &idx.AnyValue_BytesValue{BytesValue: []byte("raw")}},
					// Explicit env attribute takes precedence over promoted EnvRef via setIfAbsent.
					ref("env"): strRef(ref("existing-env")),
				},
			}},
		}},
	}

	ap := &pb.AgentPayload{
		TracerPayloads:    []*pb.TracerPayload{{Hostname: "legacy-host"}},
		IdxTracerPayloads: []*idx.TracerPayload{idxTP},
	}
	tps := LegacyTracerPayloads(ap)
	require.Len(t, tps, 2)
	assert.Equal(t, "legacy-host", tps[0].Hostname)

	got := tps[1]
	assert.Equal(t, "host-1", got.Hostname)
	assert.Equal(t, "prod", got.Env)
	assert.Equal(t, "cid-1", got.ContainerID)
	assert.Equal(t, "go", got.LanguageName)
	assert.Equal(t, "1.22", got.LanguageVersion)
	assert.Equal(t, "dd-trace-go", got.TracerVersion)
	assert.Equal(t, "app-1", got.AppVersion)
	assert.Equal(t, map[string]string{"payload.tag": "pval"}, got.Tags)

	require.Len(t, got.Chunks, 1)
	ch := got.Chunks[0]
	assert.Equal(t, int32(2), ch.Priority)
	assert.Equal(t, "origin-1", ch.Origin)
	assert.True(t, ch.DroppedTrace)
	assert.Equal(t, map[string]string{"chunk.tag": "cval", "_dd.p.dm": "-4"}, ch.Tags)

	require.Len(t, ch.Spans, 1)
	sp := ch.Spans[0]
	assert.Equal(t, uint64(0x1122334455667788), sp.TraceID)
	assert.Equal(t, uint64(99), sp.SpanID)
	assert.Equal(t, uint64(11), sp.ParentID)
	assert.Equal(t, "svc", sp.Service)
	assert.Equal(t, "op", sp.Name)
	assert.Equal(t, "res", sp.Resource)
	assert.Equal(t, "web", sp.Type)
	assert.Equal(t, int32(1), sp.Error)
	assert.Equal(t, "val", sp.Meta["custom.str"])
	assert.Equal(t, "true", sp.Meta["custom.bool"])
	assert.Equal(t, "existing-env", sp.Meta["env"])
	assert.Equal(t, "1.0.0", sp.Meta["version"])
	assert.Equal(t, "http", sp.Meta["component"])
	assert.Equal(t, "server", sp.Meta["span.kind"])
	assert.Equal(t, "0000000001020304", sp.Meta["_dd.p.tid"])
	assert.Equal(t, float64(7), sp.Metrics["custom.int"])
	assert.Equal(t, 2.5, sp.Metrics["custom.dbl"])
	assert.NotContains(t, sp.Meta, "custom.bytes")
}
