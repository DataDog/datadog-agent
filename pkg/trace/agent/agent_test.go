// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package agent

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/golang/mock/gomock" //nolint:depguard // required by datadog-go/v5 statsd mocks compiled against golang/mock
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/component/componenttest"
	"google.golang.org/protobuf/proto"

	gzip "github.com/DataDog/datadog-agent/comp/trace/compression/impl-gzip"

	mockStatsd "github.com/DataDog/datadog-go/v5/statsd/mocks"

	"github.com/DataDog/datadog-agent/pkg/obfuscate"
	"github.com/DataDog/datadog-agent/pkg/opentelemetry-mapping-go/otlp/attributes"
	pb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/trace"
	"github.com/DataDog/datadog-agent/pkg/proto/pbgo/trace/idx"
	"github.com/DataDog/datadog-agent/pkg/trace/api"
	"github.com/DataDog/datadog-agent/pkg/trace/config"
	containertagsbuffer "github.com/DataDog/datadog-agent/pkg/trace/containertags"
	"github.com/DataDog/datadog-agent/pkg/trace/event"
	"github.com/DataDog/datadog-agent/pkg/trace/filters"
	"github.com/DataDog/datadog-agent/pkg/trace/info"
	"github.com/DataDog/datadog-agent/pkg/trace/log"
	"github.com/DataDog/datadog-agent/pkg/trace/sampler"
	"github.com/DataDog/datadog-agent/pkg/trace/stats"
	"github.com/DataDog/datadog-agent/pkg/trace/telemetry"
	"github.com/DataDog/datadog-agent/pkg/trace/testutil"
	"github.com/DataDog/datadog-agent/pkg/trace/timing"
	"github.com/DataDog/datadog-agent/pkg/trace/traceutil"
	"github.com/DataDog/datadog-agent/pkg/trace/writer"
	pkglog "github.com/DataDog/datadog-agent/pkg/util/log"

	"github.com/stretchr/testify/assert"

	"github.com/DataDog/datadog-go/v5/statsd"
)

func NewTestAgent(ctx context.Context, conf *config.AgentConfig, telemetryCollector telemetry.TelemetryCollector) *Agent {
	a := NewAgent(ctx, conf, telemetryCollector, &statsd.NoOpClient{}, gzip.NewComponent())
	a.Concentrator = &mockConcentrator{}
	a.TraceWriter = &mockTraceWriter{
		apiKey: conf.Endpoints[0].APIKey,
	}
	a.TraceWriterV1 = &mockTraceWriter{
		apiKey: conf.Endpoints[0].APIKey,
	}
	return a
}

type mockTraceWriter struct {
	mu         sync.Mutex
	payloads   []*writer.SampledChunks
	payloadsV1 []*writer.SampledChunksV1
	apiKey     string
	flushed    int
}

func (m *mockTraceWriter) Stop() {}

func (m *mockTraceWriter) WriteChunks(pkg *writer.SampledChunks) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.payloads = append(m.payloads, pkg)
}

func (m *mockTraceWriter) WriteChunksV1(pkg *writer.SampledChunksV1) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.payloadsV1 = append(m.payloadsV1, pkg)
}

func (m *mockTraceWriter) FlushSync() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.flushed++
	return nil
}

func (m *mockTraceWriter) UpdateAPIKey(_, newKey string) {
	m.apiKey = newKey
}

type mockConcentrator struct {
	stats   []stats.Input
	statsV1 []stats.InputV1
	mu      sync.Mutex
}

func (c *mockConcentrator) Start() {}
func (c *mockConcentrator) Stop()  {}
func (c *mockConcentrator) Add(t stats.Input) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stats = append(c.stats, t)
}
func (c *mockConcentrator) AddV1(t stats.InputV1) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.statsV1 = append(c.statsV1, t)
}
func (c *mockConcentrator) Reset() []stats.Input {
	c.mu.Lock()
	defer c.mu.Unlock()
	ret := c.stats
	c.stats = nil
	return ret
}

type mockTracerPayloadModifier struct {
	modifyCalled bool
	lastPayload  *pb.TracerPayload
}

func (m *mockTracerPayloadModifier) Modify(tp *pb.TracerPayload) {
	m.modifyCalled = true
	m.lastPayload = tp
}

type mockTracerPayloadModifierV1 struct {
	modifyCalled bool
	lastPayload  *idx.InternalTracerPayload
}

func (m *mockTracerPayloadModifierV1) ModifyV1(tp *idx.InternalTracerPayload) {
	m.modifyCalled = true
	m.lastPayload = tp
}

type mockSpanModifierV1 struct {
	modifiedSpans int
}

func (m *mockSpanModifierV1) ModifySpanV1(_ *idx.InternalTraceChunk, span *idx.InternalSpan) {
	m.modifiedSpans++
	span.SetStringAttribute("_dd.modified", "true")
}

type mockContainerTagsBuffer struct {
	containertagsbuffer.NoOpTagsBuffer
	enabled    bool
	returnTags []string
	returnErr  error
	pending    bool
}

func (m *mockContainerTagsBuffer) IsEnabled() bool {
	return m.enabled
}

func (m *mockContainerTagsBuffer) AsyncEnrichment(_ string, cb func([]string, error, *containertagsbuffer.DebugInfo), _ int64) bool {
	cb(m.returnTags, m.returnErr, nil)
	return m.pending
}

// Test to make sure that the joined effort of the quantizer and truncator, in that order, produce the
// desired string
func TestFormatTrace(t *testing.T) {
	assert := assert.New(t)
	resource := "SELECT name FROM people WHERE age = 42"
	rep := strings.Repeat(" AND age = 42", 25000)
	resource = resource + rep
	testTrace := pb.Trace{
		&pb.Span{
			Resource: resource,
			Type:     "sql",
			Meta:     map[string]string{"db.statement": resource},
		},
	}
	result := formatTrace(testTrace)[0]

	assert.Equal(5000, len(result.Resource))
	assert.NotEqual("Non-parsable SQL query", result.Resource)
	assert.NotContains(result.Resource, "42")
	assert.Contains(result.Resource, "SELECT name FROM people WHERE age = ?")

	assert.NotContains(result.Meta, "sql.query")
	assert.Equal(25003, len(result.Meta["db.statement"])) // Ellipsis added in quantizer
	assert.NotEqual("Non-parsable SQL query", result.Meta["db.statement"])
	assert.NotContains(result.Meta["db.statement"], "42")
	assert.Contains(result.Meta["db.statement"], "SELECT name FROM people WHERE age = ?")
}

func TestStopWaits(t *testing.T) {
	cfg := config.New()
	cfg.Endpoints[0].APIKey = "test"
	cfg.Obfuscation.Cache.Enabled = true
	cfg.Obfuscation.Cache.MaxSize = 1_000
	// Disable the HTTP server to avoid colliding with a real agent on CI machines
	cfg.ReceiverPort = 0
	// But keep a ReceiverSocket so that the Receiver can start and shutdown normally
	cfg.ReceiverSocket = t.TempDir() + "/trace-agent-test.sock"
	ctx, cancel := context.WithCancel(t.Context())
	agnt := NewTestAgent(ctx, cfg, telemetry.NewNoopCollector())

	wg := &sync.WaitGroup{}
	wg.Go(func() {
		agnt.Run()
	})

	now := time.Now()
	span := &pb.Span{
		TraceID:  1,
		SpanID:   1,
		Resource: "SELECT name FROM people WHERE age = 42 AND extra = 55",
		Type:     "sql",
		Start:    now.Add(-time.Second).UnixNano(),
		Duration: (500 * time.Millisecond).Nanoseconds(),
	}

	// Use select to avoid blocking if channel is closed
	payload := &api.Payload{
		TracerPayload: testutil.TracerPayloadWithChunk(testutil.TraceChunkWithSpan(span)),
		Source:        info.NewReceiverStats(true).GetTagStats(info.Tags{}),
	}

	select {
	case agnt.In <- payload:
		// Successfully sent payload
	case <-ctx.Done():
		// Context cancelled before we could send
		t.Fatal("Context cancelled before payload could be sent")
	case <-time.After(2000 * time.Millisecond):
		// Timeout - this shouldn't happen in normal operation.
		// 2000ms is used to allow worker goroutines to start and be ready
		t.Fatal("Timeout sending payload to agent")
	}

	cancel()
	wg.Wait() // Wait for agent to completely exit

	mtw, ok := agnt.TraceWriter.(*mockTraceWriter)
	if !ok {
		t.Fatal("Expected mockTraceWriter")
	}
	mtw.mu.Lock()
	defer mtw.mu.Unlock()

	assert := assert.New(t)
	assert.Len(mtw.payloads, 1)
	outSpan := mtw.payloads[0].TracerPayload.Chunks[0].Spans[0]
	assert.Equal("SELECT name FROM people WHERE age = ? AND extra = ?", outSpan.Resource)
	assert.NotContains(outSpan.Meta, "sql.query")
}

func TestProcess(t *testing.T) {
	t.Run("Replacer", func(t *testing.T) {
		// Ensures that for "sql" type spans:
		// • obfuscator runs before replacer
		// • obfuscator obfuscates both resource and "db.statement" tag
		// • resulting resource is obfuscated with replacements applied
		// • resulting "db.statement" tag is obfuscated with no replacements applied
		// • no "sql.query" tag is added
		cfg := config.New()
		cfg.Endpoints[0].APIKey = "test"
		cfg.ReplaceTags = []*config.ReplaceRule{{
			Name: "resource.name",
			Re:   regexp.MustCompile("AND.*"),
			Repl: "...",
		}}
		ctx, cancel := context.WithCancel(t.Context())
		agnt := NewTestAgent(ctx, cfg, telemetry.NewNoopCollector())
		defer cancel()

		now := time.Now()
		span := &pb.Span{
			TraceID:  1,
			SpanID:   1,
			Resource: "SELECT name FROM people WHERE age = 42 AND extra = 55",
			Type:     "sql",
			Start:    now.Add(-time.Second).UnixNano(),
			Duration: (500 * time.Millisecond).Nanoseconds(),
			Meta:     map[string]string{"db.statement": "SELECT name FROM people WHERE age = 42 AND extra = 55"},
		}

		agnt.Process(&api.Payload{
			TracerPayload: testutil.TracerPayloadWithChunk(testutil.TraceChunkWithSpan(span)),
			Source:        info.NewReceiverStats(true).GetTagStats(info.Tags{}),
		})

		assert := assert.New(t)
		assert.Equal("SELECT name FROM people WHERE age = ? ...", span.Resource)
		assert.Equal("SELECT name FROM people WHERE age = ? AND extra = ?", span.Meta["db.statement"])
		assert.NotContains(span.Meta, "sql.query")
	})

	t.Run("TracerPayloadModifier", func(t *testing.T) {
		cfg := config.New()
		cfg.Endpoints[0].APIKey = "test"
		ctx, cancel := context.WithCancel(t.Context())
		agnt := NewTestAgent(ctx, cfg, telemetry.NewNoopCollector())
		defer cancel()

		// Create a mock TracerPayloadModifier that tracks calls
		mockModifier := &mockTracerPayloadModifier{}
		agnt.TracerPayloadModifier = mockModifier

		now := time.Now()
		span := &pb.Span{
			TraceID:  1,
			SpanID:   1,
			Resource: "test-resource",
			Start:    now.Add(-time.Second).UnixNano(),
			Duration: (500 * time.Millisecond).Nanoseconds(),
		}

		agnt.Process(&api.Payload{
			TracerPayload: testutil.TracerPayloadWithChunk(testutil.TraceChunkWithSpan(span)),
			Source:        info.NewReceiverStats(true).GetTagStats(info.Tags{}),
		})

		assert := assert.New(t)
		assert.True(mockModifier.modifyCalled, "TracerPayloadModifier.Modify should have been called")
		assert.NotNil(mockModifier.lastPayload, "TracerPayloadModifier should have received a payload")
	})

	t.Run("ReplacerMetrics", func(t *testing.T) {
		cfg := config.New()
		cfg.Endpoints[0].APIKey = "test"
		cfg.ReplaceTags = []*config.ReplaceRule{
			{
				Name: "request.zipcode",
				Re:   regexp.MustCompile(".*"),
				Repl: "...",
			},
			{
				Name: "*",
				Re:   regexp.MustCompile("1337"),
				Repl: "5555",
			},
		}
		ctx, cancel := context.WithCancel(t.Context())
		agnt := NewTestAgent(ctx, cfg, telemetry.NewNoopCollector())
		defer cancel()

		now := time.Now()
		span := &pb.Span{
			TraceID:  1,
			SpanID:   1,
			Resource: "resource",
			Type:     "web",
			Start:    now.Add(-time.Second).UnixNano(),
			Duration: (500 * time.Millisecond).Nanoseconds(),
			Metrics:  map[string]float64{"request.zipcode": 12345, "request.secret": 1337, "safe.data": 42},
			Meta:     map[string]string{"keep.me": "very-normal-not-sensitive-data"},
		}
		agnt.Process(&api.Payload{
			TracerPayload: testutil.TracerPayloadWithChunk(testutil.TraceChunkWithSpan(span)),
			Source:        info.NewReceiverStats(true).GetTagStats(info.Tags{}),
		})

		assert.Equal(t, 5555.0, span.Metrics["request.secret"])
		assert.Equal(t, "...", span.Meta["request.zipcode"])
		assert.Equal(t, "very-normal-not-sensitive-data", span.Meta["keep.me"])
		assert.Equal(t, 42.0, span.Metrics["safe.data"])
	})

	// Replace rules must not change the env used for sampling and stats (see issue
	// #21253). Rules named "env" are dropped when the configuration is loaded, so
	// only "*" rules can reach the span env here.
	envReplaceRules := []*config.ReplaceRule{{Name: "*", Re: regexp.MustCompile("tracer"), Repl: "redacted"}}

	t.Run("ReplacerDoesNotChangeEnv", func(t *testing.T) {
		// Payloads without an env take it from the span env tag, after replace
		// rules ran (setPayloadAttributes).
		cfg := config.New()
		cfg.Endpoints[0].APIKey = "test"
		cfg.ReplaceTags = envReplaceRules
		ctx, cancel := context.WithCancel(t.Context())
		agnt := NewTestAgent(ctx, cfg, telemetry.NewNoopCollector())
		defer cancel()

		now := time.Now()
		span := &pb.Span{
			TraceID:  1,
			SpanID:   1,
			Resource: "resource",
			Start:    now.Add(-time.Second).UnixNano(),
			Duration: (500 * time.Millisecond).Nanoseconds(),
			Meta:     map[string]string{"env": "tracer-env", "custom.tag": "tracer-value"},
		}
		agnt.Process(&api.Payload{
			TracerPayload: testutil.TracerPayloadWithChunk(testutil.TraceChunkWithSpan(span)),
			Source:        info.NewReceiverStats(true).GetTagStats(info.Tags{}),
		})

		assert.Equal(t, "tracer-env", span.Meta["env"])
		assert.Equal(t, "redacted-value", span.Meta["custom.tag"], "other tags are still replaced")
		mco := agnt.Concentrator.(*mockConcentrator)
		require.Len(t, mco.stats, 1)
		require.Len(t, mco.stats[0].Traces, 1)
		assert.Equal(t, "tracer-env", mco.stats[0].Traces[0].TracerEnv, "sampling and stats env is unchanged")
	})

	t.Run("ReplacerDoesNotChangeEnvOTLP", func(t *testing.T) {
		// The OTLP receiver only takes the payload env from resource attributes,
		// but spans can set it in their own attributes. The conversion to V1 then
		// promotes it from the span. (The legacy receiver, disable_receive_resource_spans_v2,
		// takes the payload env from the first span itself.)
		cfg := config.New()
		cfg.Endpoints[0].APIKey = "test"
		cfg.ReplaceTags = envReplaceRules
		translator, err := attributes.NewTranslator(componenttest.NewNopTelemetrySettings())
		require.NoError(t, err)
		cfg.OTLPReceiver.AttributesTranslator = translator
		ctx, cancel := context.WithCancel(t.Context())
		agnt := NewTestAgent(ctx, cfg, telemetry.NewNoopCollector())
		defer cancel()

		out := make(chan *api.PayloadV1, 1)
		rcv := api.NewOTLPReceiverV1(out, cfg, &statsd.NoOpClient{}, &timing.NoopReporter{})
		now := uint64(time.Now().UnixNano())
		req := testutil.NewOTLPTracesRequest([]testutil.OTLPResourceSpan{{
			LibName:    "lib",
			LibVersion: "1.0",
			Attributes: map[string]interface{}{"service.name": "svc"},
			Spans: []*testutil.OTLPSpan{{
				Name:       "op",
				Start:      now - uint64(time.Second),
				End:        now,
				Attributes: map[string]interface{}{"deployment.environment": "tracer-env", "custom.tag": "tracer-value"},
			}},
		}})
		_, err = rcv.ReceiveResourceSpans(ctx, req.Traces().ResourceSpans().At(0), http.Header{}, nil)
		require.NoError(t, err)
		p := <-out
		// The resource has no env: the V1 payload env is promoted from the span at conversion,
		// before replace rules run.
		require.Equal(t, "tracer-env", p.TracerPayload.Env(), "the payload env must come from the span for this test")
		agnt.ProcessV1(p)

		mco := agnt.Concentrator.(*mockConcentrator)
		require.Len(t, mco.statsV1, 1)
		require.Len(t, mco.statsV1[0].Traces, 1)
		trace := mco.statsV1[0].Traces[0]
		assert.Equal(t, "tracer-env", trace.TracerEnv, "sampling and stats env is unchanged")
		assert.Equal(t, "tracer-env", trace.Root.Env())
		custom, _ := trace.Root.GetAttributeAsString("custom.tag")
		assert.Equal(t, "redacted-value", custom, "other tags are still replaced")
	})

	t.Run("ReplacerDoesNotChangeEnvV1", func(t *testing.T) {
		// Default intake path for msgpack v0.4 payloads: they are converted to V1
		// (UnmarshalMsgConverted), and converted spans keep env both in the
		// dedicated env field and in their attributes. The payload env is set at
		// decode time, before replace rules run, so only the span env is at risk.
		cfg := config.New()
		cfg.Endpoints[0].APIKey = "test"
		cfg.ReplaceTags = envReplaceRules
		ctx, cancel := context.WithCancel(t.Context())
		agnt := NewTestAgent(ctx, cfg, telemetry.NewNoopCollector())
		defer cancel()

		now := time.Now()
		bts, err := pb.Traces{{{
			TraceID:  1,
			SpanID:   1,
			Service:  "service",
			Name:     "name",
			Resource: "resource",
			Start:    now.Add(-time.Second).UnixNano(),
			Duration: (500 * time.Millisecond).Nanoseconds(),
			Meta:     map[string]string{"env": "tracer-env", "custom.tag": "tracer-value"},
		}}}.MarshalMsg(nil)
		require.NoError(t, err)
		tp := &idx.InternalTracerPayload{}
		_, err = tp.UnmarshalMsgConverted(bts)
		require.NoError(t, err)
		agnt.ProcessV1(&api.PayloadV1{
			TracerPayload: tp,
			Source:        info.NewReceiverStats(true).GetTagStats(info.Tags{}),
		})

		mco := agnt.Concentrator.(*mockConcentrator)
		require.Len(t, mco.statsV1, 1)
		require.Len(t, mco.statsV1[0].Traces, 1)
		trace := mco.statsV1[0].Traces[0]
		assert.Equal(t, "tracer-env", trace.TracerEnv, "sampling and stats env is unchanged")
		assert.Equal(t, "tracer-env", trace.Root.Env(), "span env is unchanged")
		envAttr, ok := trace.Root.Attributes()[trace.Root.Strings.Lookup("env")]
		require.True(t, ok, "converted spans keep env in their attributes")
		assert.Equal(t, "tracer-env", envAttr.AsString(trace.Root.Strings), "span env attribute is unchanged")
		custom, _ := trace.Root.GetAttributeAsString("custom.tag")
		assert.Equal(t, "redacted-value", custom, "other tags are still replaced")
	})

	t.Run("Blacklister", func(t *testing.T) {
		cfg := config.New()
		cfg.Endpoints[0].APIKey = "test"
		cfg.Ignore["resource"] = []string{"^INSERT.*"}
		ctx, cancel := context.WithCancel(t.Context())
		agnt := NewTestAgent(ctx, cfg, telemetry.NewNoopCollector())
		defer cancel()

		now := time.Now()
		spanValid := &pb.Span{
			TraceID:  1,
			SpanID:   1,
			Resource: "SELECT name FROM people WHERE age = 42 AND extra = 55",
			Type:     "sql",
			Start:    now.Add(-time.Second).UnixNano(),
			Duration: (500 * time.Millisecond).Nanoseconds(),
		}
		spanInvalid := &pb.Span{
			TraceID:  1,
			SpanID:   1,
			Resource: "INSERT INTO db VALUES (1, 2, 3)",
			Type:     "sql",
			Start:    now.Add(-time.Second).UnixNano(),
			Duration: (500 * time.Millisecond).Nanoseconds(),
		}

		want := agnt.Receiver.Stats.GetTagStats(info.Tags{})
		assert := assert.New(t)

		agnt.Process(&api.Payload{
			TracerPayload: testutil.TracerPayloadWithChunk(testutil.TraceChunkWithSpan(spanValid)),
			Source:        want,
		})
		assert.EqualValues(0, want.TracesFiltered.Load())
		assert.EqualValues(0, want.SpansFiltered.Load())

		agnt.Process(&api.Payload{
			TracerPayload: testutil.TracerPayloadWithChunk(testutil.TraceChunkWithSpans([]*pb.Span{
				spanInvalid,
				spanInvalid,
			})),
			Source: want,
		})
		assert.EqualValues(1, want.TracesFiltered.Load())
		assert.EqualValues(2, want.SpansFiltered.Load())
	})

	t.Run("Block-all", func(t *testing.T) {
		cfg := config.New()
		cfg.Endpoints[0].APIKey = "test"
		cfg.Ignore["resource"] = []string{".*"}
		ctx, cancel := context.WithCancel(t.Context())
		agnt := NewTestAgent(ctx, cfg, telemetry.NewNoopCollector())
		defer cancel()

		now := time.Now()
		span1 := &pb.Span{
			TraceID:  1,
			SpanID:   1,
			Resource: "SELECT name FROM people WHERE age = 42 AND extra = 55",
			Type:     "sql",
			Start:    now.Add(-time.Second).UnixNano(),
			Duration: (500 * time.Millisecond).Nanoseconds(),
		}
		span2 := &pb.Span{
			TraceID:  1,
			SpanID:   1,
			Resource: "INSERT INTO db VALUES (1, 2, 3)",
			Type:     "sql",
			Start:    now.Add(-time.Second).UnixNano(),
			Duration: (500 * time.Millisecond).Nanoseconds(),
		}

		want := agnt.Receiver.Stats.GetTagStats(info.Tags{})
		assert := assert.New(t)

		agnt.Process(&api.Payload{
			TracerPayload: testutil.TracerPayloadWithChunk(testutil.TraceChunkWithSpan(span1)),
			Source:        want,
		})
		agnt.Process(&api.Payload{
			TracerPayload: testutil.TracerPayloadWithChunk(testutil.TraceChunkWithSpans([]*pb.Span{
				span2,
				span2,
			})),
			Source: want,
		})
		assert.EqualValues(2, want.TracesFiltered.Load())
		assert.EqualValues(3, want.SpansFiltered.Load())
	})

	t.Run("Block-all-V1-does-not-write-empty-payload", func(t *testing.T) {
		cfg := config.New()
		cfg.Endpoints[0].APIKey = "test"
		cfg.Ignore["resource"] = []string{".*"}
		ctx, cancel := context.WithCancel(t.Context())
		agnt := NewTestAgent(ctx, cfg, telemetry.NewNoopCollector())
		defer cancel()

		strings := idx.NewStringTable()
		span := testutil.GetTestSpanV1(strings)
		span.SetResource("blocked resource")
		chunk := testutil.TraceChunkV1WithSpanAndPriority(span, int32(sampler.PriorityUserKeep))
		want := agnt.Receiver.Stats.GetTagStats(info.Tags{})

		agnt.ProcessV1(&api.PayloadV1{
			TracerPayload: testutil.TracerPayloadV1WithChunk(chunk),
			Source:        want,
		})

		assert.EqualValues(t, 1, want.TracesFiltered.Load())
		assert.EqualValues(t, 1, want.SpansFiltered.Load())
		assert.Empty(t, agnt.TraceWriterV1.(*mockTraceWriter).payloadsV1)
	})

	t.Run("BlacklistPayload", func(t *testing.T) {
		// Regression test for DataDog/datadog-agent#6500
		cfg := config.New()
		cfg.Endpoints[0].APIKey = "test"
		cfg.Ignore["resource"] = []string{"^INSERT.*"}
		ctx, cancel := context.WithCancel(t.Context())
		agnt := NewTestAgent(ctx, cfg, telemetry.NewNoopCollector())
		defer cancel()

		now := time.Now()
		spanValid := &pb.Span{
			TraceID:  1,
			SpanID:   1,
			Resource: "SELECT name FROM people WHERE age = 42 AND extra = 55",
			Type:     "sql",
			Start:    now.Add(-time.Second).UnixNano(),
			Duration: (500 * time.Millisecond).Nanoseconds(),
		}
		spanInvalid := &pb.Span{
			TraceID:  1,
			SpanID:   1,
			Resource: "INSERT INTO db VALUES (1, 2, 3)",
			Type:     "sql",
			Start:    now.Add(-time.Second).UnixNano(),
			Duration: (500 * time.Millisecond).Nanoseconds(),
		}

		want := agnt.Receiver.Stats.GetTagStats(info.Tags{})
		assert := assert.New(t)

		agnt.Process(&api.Payload{
			TracerPayload: testutil.TracerPayloadWithChunks([]*pb.TraceChunk{
				testutil.TraceChunkWithSpans([]*pb.Span{
					spanInvalid,
					spanInvalid,
				}),
				testutil.TraceChunkWithSpan(spanValid),
			}),
			Source: want,
		})
		assert.EqualValues(1, want.TracesFiltered.Load())
		assert.EqualValues(2, want.SpansFiltered.Load())
		payloads := agnt.TraceWriter.(*mockTraceWriter).payloads
		assert.NotEmpty(payloads, "no payloads were written")
		span := payloads[0].TracerPayload.Chunks[0].Spans[0]
		assert.Equal("unnamed_operation", span.Name)
	})

	t.Run("Stats/Priority", func(t *testing.T) {
		cfg := config.New()
		cfg.Endpoints[0].APIKey = "test"
		ctx, cancel := context.WithCancel(t.Context())
		agnt := NewTestAgent(ctx, cfg, telemetry.NewNoopCollector())
		defer cancel()

		want := agnt.Receiver.Stats.GetTagStats(info.Tags{})
		now := time.Now()
		for _, key := range []sampler.SamplingPriority{
			sampler.PriorityNone,
			sampler.PriorityUserDrop,
			sampler.PriorityUserDrop,
			sampler.PriorityAutoDrop,
			sampler.PriorityAutoDrop,
			sampler.PriorityAutoDrop,
			sampler.PriorityAutoKeep,
			sampler.PriorityAutoKeep,
			sampler.PriorityAutoKeep,
			sampler.PriorityAutoKeep,
			sampler.PriorityUserKeep,
			sampler.PriorityUserKeep,
			sampler.PriorityUserKeep,
			sampler.PriorityUserKeep,
			sampler.PriorityUserKeep,
		} {
			span := &pb.Span{
				TraceID:  1,
				SpanID:   1,
				Resource: "SELECT name FROM people WHERE age = 42 AND extra = 55",
				Type:     "sql",
				Start:    now.Add(-time.Second).UnixNano(),
				Duration: (500 * time.Millisecond).Nanoseconds(),
				Metrics:  map[string]float64{},
			}
			chunk := testutil.TraceChunkWithSpan(span)
			chunk.Priority = int32(key)
			agnt.Process(&api.Payload{
				TracerPayload: testutil.TracerPayloadWithChunk(chunk),
				Source:        want,
			})
		}

		samplingPriorityTagValues := want.TracesPerSamplingPriority.TagValues()
		assert.EqualValues(t, 1, want.TracesPriorityNone.Load())
		assert.EqualValues(t, 2, samplingPriorityTagValues["-1"])
		assert.EqualValues(t, 3, samplingPriorityTagValues["0"])
		assert.EqualValues(t, 4, samplingPriorityTagValues["1"])
		assert.EqualValues(t, 5, samplingPriorityTagValues["2"])
	})

	t.Run("normalizing", func(t *testing.T) {
		cfg := config.New()
		cfg.Endpoints[0].APIKey = "test"
		ctx, cancel := context.WithCancel(t.Context())
		agnt := NewTestAgent(ctx, cfg, telemetry.NewNoopCollector())
		defer cancel()

		tp := testutil.TracerPayloadWithChunk(testutil.TraceChunkWithSpanAndPriority(&pb.Span{
			Service:  "something &&<@# that should be a metric!",
			TraceID:  1,
			SpanID:   1,
			Resource: "SELECT name FROM people WHERE age = 42 AND extra = 55",
			Type:     "sql",
			Start:    time.Now().Add(-time.Second).UnixNano(),
			Duration: (500 * time.Millisecond).Nanoseconds(),
		}, 2))
		agnt.Process(&api.Payload{
			TracerPayload: tp,
			Source:        agnt.Receiver.Stats.GetTagStats(info.Tags{}),
		})
		payloads := agnt.TraceWriter.(*mockTraceWriter).payloads
		assert.NotEmpty(t, payloads, "no payloads were written")
		span := payloads[0].TracerPayload.Chunks[0].Spans[0]
		assert.Equal(t, "unnamed_operation", span.Name)
		assert.Equal(t, "something_that_should_be_a_metric", span.Service)
	})

	t.Run("normalizingV1", func(t *testing.T) {
		cfg := config.New()
		cfg.Endpoints[0].APIKey = "test"
		ctx, cancel := context.WithCancel(t.Context())
		agnt := NewTestAgent(ctx, cfg, telemetry.NewNoopCollector())
		defer cancel()

		strings := idx.NewStringTable()
		span := idx.NewInternalSpan(strings, &idx.Span{
			ServiceRef:  strings.Add("something &&<@# that should be a metric!"),
			SpanID:      1,
			ResourceRef: strings.Add("SELECT name FROM people WHERE age = 42 AND extra = 55"),
			TypeRef:     strings.Add("sql"),
			Start:       uint64(time.Now().Add(-time.Second).UnixNano()),
			Duration:    uint64((500 * time.Millisecond).Nanoseconds()),
		})
		chunk := testutil.TraceChunkV1WithSpanAndPriority(span, 2)
		agnt.ProcessV1(&api.PayloadV1{
			TracerPayload: testutil.TracerPayloadV1WithChunk(chunk),
			Source:        agnt.Receiver.Stats.GetTagStats(info.Tags{}),
		})
		payloads := agnt.TraceWriterV1.(*mockTraceWriter).payloadsV1
		assert.NotEmpty(t, payloads, "no payloads were written")
		resultSpan := payloads[0].TracerPayload.Chunks[0].Spans[0]
		assert.Equal(t, "unnamed_operation", resultSpan.Name())
		assert.Equal(t, "something_that_should_be_a_metric", resultSpan.Service())
	})

	t.Run("TraceIDZeroV1", func(t *testing.T) {
		// A zero trace ID drops the chunk, counted as in the legacy pipeline.
		cfg := config.New()
		cfg.Endpoints[0].APIKey = "test"
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		agnt := NewTestAgent(ctx, cfg, telemetry.NewNoopCollector())
		ts := agnt.Receiver.Stats.GetTagStats(info.Tags{})
		chunk := testutil.TraceChunkV1WithSpanAndPriority(testutil.GetTestSpanV1(idx.NewStringTable()), 2)
		chunk.TraceID = make([]byte, 16)
		agnt.ProcessV1(&api.PayloadV1{
			TracerPayload: testutil.TracerPayloadV1WithChunk(chunk),
			Source:        ts,
		})
		assert.Empty(t, agnt.TraceWriterV1.(*mockTraceWriter).payloadsV1)
		assert.EqualValues(t, 1, ts.TracesDropped.TraceIDZero.Load())
		assert.EqualValues(t, 1, ts.SpansDropped.Load())
	})

	t.Run("normalizingV1-NamesAreKept", func(t *testing.T) {
		cfg := config.New()
		cfg.Endpoints[0].APIKey = "test"
		ctx, cancel := context.WithCancel(t.Context())
		agnt := NewTestAgent(ctx, cfg, telemetry.NewNoopCollector())
		defer cancel()

		p := testutil.GeneratePayloadV1(3, &testutil.TraceConfig{
			MinSpans: 2,
			Keep:     true,
		}, nil)
		agnt.ProcessV1(&api.PayloadV1{
			TracerPayload: p,
			Source:        agnt.Receiver.Stats.GetTagStats(info.Tags{}),
		})
		payloads := agnt.TraceWriterV1.(*mockTraceWriter).payloadsV1
		assert.NotEmpty(t, payloads, "no payloads were written")
		assert.Len(t, payloads, 1)
		for _, chunk := range payloads[0].TracerPayload.Chunks {
			for _, span := range chunk.Spans {
				assert.NotEqual(t, "unnamed_operation", span.Name())
				assert.NotEqual(t, "unnamed-service", span.Service())
			}
		}
	})

	t.Run("_dd.hostname", func(t *testing.T) {
		cfg := config.New()
		cfg.Endpoints[0].APIKey = "test"
		ctx, cancel := context.WithCancel(t.Context())
		agnt := NewTestAgent(ctx, cfg, telemetry.NewNoopCollector())
		defer cancel()

		tp := testutil.TracerPayloadWithChunk(testutil.RandomTraceChunk(1, 1))
		tp.Chunks[0].Priority = int32(sampler.PriorityUserKeep)
		tp.Chunks[0].Spans[0].Meta["_dd.hostname"] = "tracer-hostname"
		agnt.Process(&api.Payload{
			TracerPayload: tp,
			Source:        agnt.Receiver.Stats.GetTagStats(info.Tags{}),
		})
		payloads := agnt.TraceWriter.(*mockTraceWriter).payloads
		assert.NotEmpty(t, payloads, "no payloads were written")
		tp = payloads[0].TracerPayload
		assert.Equal(t, "tracer-hostname", tp.Hostname)
	})

	t.Run("APMMode-unset", func(t *testing.T) {
		cfg := config.New()
		cfg.Endpoints[0].APIKey = "test"
		ctx, cancel := context.WithCancel(t.Context())
		agnt := NewTestAgent(ctx, cfg, telemetry.NewNoopCollector())
		defer cancel()

		tp := testutil.TracerPayloadWithChunk(testutil.RandomTraceChunk(1, 1))
		tp.Chunks[0].Priority = int32(sampler.PriorityUserKeep)
		agnt.Process(&api.Payload{
			TracerPayload: tp,
			Source:        agnt.Receiver.Stats.GetTagStats(info.Tags{}),
		})

		payloads := agnt.TraceWriter.(*mockTraceWriter).payloads
		assert.NotEmpty(t, payloads, "no payloads were written")
		tp = payloads[0].TracerPayload
		v, ok := tp.Tags[tagAPMMode]
		assert.False(t, ok)
		assert.Empty(t, v)
	})

	t.Run("APMMode-edge", func(t *testing.T) {
		cfg := config.New()
		cfg.Endpoints[0].APIKey = "test"
		ctx, cancel := context.WithCancel(t.Context())
		agnt := NewTestAgent(ctx, cfg, telemetry.NewNoopCollector())
		defer cancel()

		tp := testutil.TracerPayloadWithChunk(testutil.RandomTraceChunk(1, 1))
		tp.Chunks[0].Priority = int32(sampler.PriorityUserKeep)
		tp.Chunks[0].Spans[0].Meta[tagAPMMode] = "edge"
		agnt.Process(&api.Payload{
			TracerPayload: tp,
			Source:        agnt.Receiver.Stats.GetTagStats(info.Tags{}),
		})

		payloads := agnt.TraceWriter.(*mockTraceWriter).payloads
		assert.NotEmpty(t, payloads, "no payloads were written")
		tp = payloads[0].TracerPayload
		assert.Equal(t, "edge", tp.Tags[tagAPMMode])
	})

	t.Run("APMMode-empty string", func(t *testing.T) {
		cfg := config.New()
		cfg.Endpoints[0].APIKey = "test"
		ctx, cancel := context.WithCancel(t.Context())
		agnt := NewTestAgent(ctx, cfg, telemetry.NewNoopCollector())
		defer cancel()

		var b bytes.Buffer
		oldLogger := log.SetLogger(log.NewBufferLogger(&b))
		defer func() { log.SetLogger(oldLogger) }()

		tp := testutil.TracerPayloadWithChunk(testutil.RandomTraceChunk(1, 1))
		tp.Chunks[0].Priority = int32(sampler.PriorityUserKeep)
		tp.Chunks[0].Spans[0].Meta[tagAPMMode] = ""
		agnt.Process(&api.Payload{
			TracerPayload: tp,
			Source:        agnt.Receiver.Stats.GetTagStats(info.Tags{}),
		})

		payloads := agnt.TraceWriter.(*mockTraceWriter).payloads
		assert.NotEmpty(t, payloads, "no payloads were written")
		tp = payloads[0].TracerPayload
		v, ok := tp.Tags[tagAPMMode]
		assert.False(t, ok)
		assert.Empty(t, v)
		assert.Contains(t, b.String(), "[DEBUG] empty value for '_dd.apm_mode' span tag")
	})

	t.Run("APMMode-invalid value", func(t *testing.T) {
		cfg := config.New()
		cfg.Endpoints[0].APIKey = "test"
		ctx, cancel := context.WithCancel(t.Context())
		agnt := NewTestAgent(ctx, cfg, telemetry.NewNoopCollector())
		defer cancel()

		var b bytes.Buffer
		oldLogger := log.SetLogger(log.NewBufferLogger(&b))
		defer func() { log.SetLogger(oldLogger) }()

		tp := testutil.TracerPayloadWithChunk(testutil.RandomTraceChunk(1, 1))
		tp.Chunks[0].Priority = int32(sampler.PriorityUserKeep)
		tp.Chunks[0].Spans[0].Meta[tagAPMMode] = "invalid"
		agnt.Process(&api.Payload{
			TracerPayload: tp,
			Source:        agnt.Receiver.Stats.GetTagStats(info.Tags{}),
		})

		payloads := agnt.TraceWriter.(*mockTraceWriter).payloads
		assert.NotEmpty(t, payloads, "no payloads were written")
		tp = payloads[0].TracerPayload
		v, ok := tp.Tags[tagAPMMode]
		assert.False(t, ok)
		assert.Empty(t, v)
		assert.Contains(t, b.String(), "[DEBUG] invalid value for '_dd.apm_mode' span tag: 'invalid'")
	})

	t.Run("aas", func(t *testing.T) {
		t.Setenv("WEBSITE_STACK", "true")
		t.Setenv("WEBSITE_APPSERVICEAPPLOGS_TRACE_ENABLED", "false")
		cfg := config.New()
		cfg.Endpoints[0].APIKey = "test"
		ctx, cancel := context.WithCancel(t.Context())
		agnt := NewAgent(ctx, cfg, telemetry.NewNoopCollector(), &statsd.NoOpClient{}, gzip.NewComponent())
		agnt.TraceWriter = &mockTraceWriter{}
		defer cancel()

		tp := testutil.TracerPayloadWithChunk(testutil.RandomTraceChunk(1, 1))
		tp.Chunks[0].Priority = int32(sampler.PriorityUserKeep)
		agnt.Process(&api.Payload{
			TracerPayload: tp,
			Source:        agnt.Receiver.Stats.GetTagStats(info.Tags{}),
		})
		payloads := agnt.TraceWriter.(*mockTraceWriter).payloads
		assert.NotEmpty(t, payloads, "no payloads were written")
		tp = payloads[0].TracerPayload

		for _, chunk := range tp.Chunks {
			for _, span := range chunk.Spans {
				assert.Contains(t, span.Meta, "aas.resource.id")
				assert.Contains(t, span.Meta, "aas.site.name")
				assert.Contains(t, span.Meta, "aas.site.type")
			}
		}
	})

	t.Run("DiscardSpans", func(t *testing.T) {
		cfg := config.New()
		cfg.Endpoints[0].APIKey = "test"
		ctx, cancel := context.WithCancel(t.Context())
		agnt := NewTestAgent(ctx, cfg, telemetry.NewNoopCollector())
		defer cancel()

		testDiscardFunction := func(span *pb.Span) bool {
			return span.Meta["irrelevant"] == "true"
		}
		agnt.DiscardSpan = testDiscardFunction

		span1 := &pb.Span{
			TraceID: 1,
			SpanID:  1,
			Service: "a",
			Meta: map[string]string{
				"irrelevant": "true",
			},
		}
		span2 := &pb.Span{TraceID: 1, SpanID: 2, Service: "a"}
		span3 := &pb.Span{TraceID: 1, SpanID: 3, Service: "a"}

		c := spansToChunk(span1, span2, span3)
		c.Priority = 1
		tp := testutil.TracerPayloadWithChunk(c)

		agnt.Process(&api.Payload{
			TracerPayload: tp,
			Source:        agnt.Receiver.Stats.GetTagStats(info.Tags{}),
		})
		payloads := agnt.TraceWriter.(*mockTraceWriter).payloads
		assert.NotEmpty(t, payloads, "no payloads were written")
		payload := payloads[0]
		assert.Equal(t, 2, int(payload.SpanCount))
		assert.NotContains(t, payload.TracerPayload.Chunks[0].Spans[0].Meta, "irrelevant")
		assert.NotContains(t, payload.TracerPayload.Chunks[0].Spans[1].Meta, "irrelevant")
	})

	t.Run("TracerPayloadModifierV1", func(t *testing.T) {
		cfg := config.New()
		cfg.Endpoints[0].APIKey = "test"
		ctx, cancel := context.WithCancel(t.Context())
		agnt := NewTestAgent(ctx, cfg, telemetry.NewNoopCollector())
		defer cancel()

		mockModifier := &mockTracerPayloadModifierV1{}
		agnt.TracerPayloadModifierV1 = mockModifier

		strings := idx.NewStringTable()
		chunk := testutil.TraceChunkV1WithSpanAndPriority(testutil.GetTestSpanV1(strings), 2)
		agnt.ProcessV1(&api.PayloadV1{
			TracerPayload: testutil.TracerPayloadV1WithChunk(chunk),
			Source:        agnt.Receiver.Stats.GetTagStats(info.Tags{}),
		})

		assert.True(t, mockModifier.modifyCalled, "TracerPayloadModifierV1.ModifyV1 should have been called")
		assert.NotNil(t, mockModifier.lastPayload, "TracerPayloadModifierV1 should have received a payload")
	})

	t.Run("SpanModifierV1", func(t *testing.T) {
		cfg := config.New()
		cfg.Endpoints[0].APIKey = "test"
		ctx, cancel := context.WithCancel(t.Context())
		agnt := NewTestAgent(ctx, cfg, telemetry.NewNoopCollector())
		defer cancel()

		mockModifier := &mockSpanModifierV1{}
		agnt.SpanModifierV1 = mockModifier

		strings := idx.NewStringTable()
		chunk := testutil.TraceChunkV1WithSpanAndPriority(testutil.GetTestSpanV1(strings), 2)
		agnt.ProcessV1(&api.PayloadV1{
			TracerPayload: testutil.TracerPayloadV1WithChunk(chunk),
			Source:        agnt.Receiver.Stats.GetTagStats(info.Tags{}),
		})

		assert.Positive(t, mockModifier.modifiedSpans, "SpanModifierV1.ModifySpanV1 should have been called")
		payloads := agnt.TraceWriterV1.(*mockTraceWriter).payloadsV1
		assert.NotEmpty(t, payloads, "no payloads were written")
		got, ok := payloads[0].TracerPayload.Chunks[0].Spans[0].GetAttributeAsString("_dd.modified")
		assert.True(t, ok)
		assert.Equal(t, "true", got)
	})

	t.Run("DiscardSpansV1", func(t *testing.T) {
		cfg := config.New()
		cfg.Endpoints[0].APIKey = "test"
		ctx, cancel := context.WithCancel(t.Context())
		agnt := NewTestAgent(ctx, cfg, telemetry.NewNoopCollector())
		defer cancel()

		agnt.DiscardSpanV1 = func(span *idx.InternalSpan) bool {
			v, _ := span.GetAttributeAsString("irrelevant")
			return v == "true"
		}

		strings := idx.NewStringTable()
		span1 := idx.NewInternalSpan(strings, &idx.Span{SpanID: 1, ServiceRef: strings.Add("a")})
		span1.SetStringAttribute("irrelevant", "true")
		span2 := idx.NewInternalSpan(strings, &idx.Span{SpanID: 2, ServiceRef: strings.Add("a")})
		span3 := idx.NewInternalSpan(strings, &idx.Span{SpanID: 3, ServiceRef: strings.Add("a")})

		c := spansToChunkV1(span1, span2, span3)
		c.Priority = 1
		tp := testutil.TracerPayloadV1WithChunk(c)

		agnt.ProcessV1(&api.PayloadV1{
			TracerPayload: tp,
			Source:        agnt.Receiver.Stats.GetTagStats(info.Tags{}),
		})

		payloads := agnt.TraceWriterV1.(*mockTraceWriter).payloadsV1
		assert.NotEmpty(t, payloads, "no payloads were written")
		payload := payloads[0]
		assert.Equal(t, 2, int(payload.SpanCount))
		for _, span := range payload.TracerPayload.Chunks[0].Spans {
			_, ok := span.GetAttributeAsString("irrelevant")
			assert.False(t, ok, "discarded span attribute should not be present")
		}
	})

	t.Run("nilChunkV1", func(t *testing.T) {
		// A converted v0.x payload (or a malformed native idx payload) can carry
		// nil chunk entries. ProcessV1 must drop them instead of panicking.
		cfg := config.New()
		cfg.Endpoints[0].APIKey = "test"
		ctx, cancel := context.WithCancel(t.Context())
		agnt := NewTestAgent(ctx, cfg, telemetry.NewNoopCollector())
		defer cancel()

		strings := idx.NewStringTable()
		chunk := testutil.TraceChunkV1WithSpanAndPriority(testutil.GetTestSpanV1(strings), 2)
		tp := &idx.InternalTracerPayload{
			Strings: strings,
			Chunks:  []*idx.InternalTraceChunk{nil, chunk, nil},
		}

		assert.NotPanics(t, func() {
			agnt.ProcessV1(&api.PayloadV1{
				TracerPayload: tp,
				Source:        agnt.Receiver.Stats.GetTagStats(info.Tags{}),
			})
		})

		payloads := agnt.TraceWriterV1.(*mockTraceWriter).payloadsV1
		assert.NotEmpty(t, payloads, "no payloads were written")
		for _, c := range payloads[0].TracerPayload.Chunks {
			assert.NotNil(t, c, "nil chunks should have been dropped")
		}
	})

	t.Run("nilChunkV1WithDiscardSpan", func(t *testing.T) {
		// discardSpansV1 runs before the chunk loop, so it must also tolerate nil chunks.
		cfg := config.New()
		cfg.Endpoints[0].APIKey = "test"
		ctx, cancel := context.WithCancel(t.Context())
		agnt := NewTestAgent(ctx, cfg, telemetry.NewNoopCollector())
		defer cancel()

		agnt.DiscardSpanV1 = func(*idx.InternalSpan) bool { return false }

		strings := idx.NewStringTable()
		chunk := testutil.TraceChunkV1WithSpanAndPriority(testutil.GetTestSpanV1(strings), 2)
		tp := &idx.InternalTracerPayload{
			Strings: strings,
			Chunks:  []*idx.InternalTraceChunk{nil, chunk},
		}

		assert.NotPanics(t, func() {
			agnt.ProcessV1(&api.PayloadV1{
				TracerPayload: tp,
				Source:        agnt.Receiver.Stats.GetTagStats(info.Tags{}),
			})
		})
	})

	t.Run("chunking", func(t *testing.T) {
		cfg := config.New()
		cfg.Endpoints[0].APIKey = "test"
		ctx, cancel := context.WithCancel(t.Context())
		agnt := NewTestAgent(ctx, cfg, telemetry.NewNoopCollector())
		defer cancel()

		chunk1 := testutil.TraceChunkWithSpan(testutil.RandomSpan())
		chunk1.Priority = 2
		chunk2 := testutil.TraceChunkWithSpan(testutil.RandomSpan())
		chunk2.Priority = 2
		chunk3 := testutil.TraceChunkWithSpan(testutil.RandomSpan())
		chunk3.Priority = 2
		// we are sending 3 traces
		tp := testutil.TracerPayloadWithChunks([]*pb.TraceChunk{
			chunk1,
			chunk2,
			chunk3,
		})
		// setting writer.MaxPayloadSize to the size of 1 trace (+1 byte)
		defer func(oldSize int) { writer.MaxPayloadSize = oldSize }(writer.MaxPayloadSize)
		//minChunkSize := int(math.Min(math.Min(float64(tp.Chunks[0].Msgsize()), float64(tp.Chunks[1].Msgsize())), float64(tp.Chunks[2].Msgsize())))
		writer.MaxPayloadSize = 1
		agnt.Process(&api.Payload{
			TracerPayload: tp,
			Source:        agnt.Receiver.Stats.GetTagStats(info.Tags{}),
		})

		payloads := agnt.TraceWriter.(*mockTraceWriter).payloads
		// and expecting it to result in 3 payloads
		assert.Len(t, payloads, 3)
	})

	t.Run("someV1ChunksKept-NoRaceWritingAndStats", func(t *testing.T) {
		cfg := config.New()
		cfg.Endpoints[0].APIKey = "test"
		ctx, cancel := context.WithCancel(t.Context())
		agnt := NewTestAgent(ctx, cfg, telemetry.NewNoopCollector())
		defer cancel()

		strings := idx.NewStringTable() // strings shared across whole payload
		chunk1 := testutil.TraceChunkV1WithSpanAndPriority(testutil.GetTestSpanV1(strings), 2)
		chunk2 := testutil.TraceChunkV1WithSpanAndPriority(testutil.GetTestSpanV1(strings), -1)
		chunk3 := testutil.TraceChunkV1WithSpanAndPriority(testutil.GetTestSpanV1(strings), 2)
		// we are sending 3 traces
		tp := testutil.TracerPayloadV1WithChunks([]*idx.InternalTraceChunk{
			chunk1,
			chunk2,
			chunk3,
		})
		// We expect the middle chunk to go to the concentrator and no race conditions
		agnt.ProcessV1(&api.PayloadV1{
			TracerPayload: tp,
			Source:        agnt.Receiver.Stats.GetTagStats(info.Tags{}),
		})

		payloads := agnt.TraceWriterV1.(*mockTraceWriter).payloadsV1
		assert.Len(t, payloads, 1)
		statsPayloads := agnt.Concentrator.(*mockConcentrator).statsV1
		assert.Len(t, statsPayloads, 1)
	})
}

func spansToChunk(spans ...*pb.Span) *pb.TraceChunk {
	return &pb.TraceChunk{Spans: spans, Tags: make(map[string]string)}
}

func spansToChunkV1(spans ...*idx.InternalSpan) *idx.InternalTraceChunk {
	return idx.NewInternalTraceChunk(
		spans[0].Strings,
		int32(sampler.PriorityAutoDrop),
		"",
		nil,
		spans,
		false,
		[]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16},
		0,
	)
}

func dropped(c *pb.TraceChunk) *pb.TraceChunk {
	c.DroppedTrace = true
	return c
}

func TestConcentratorInput(t *testing.T) {
	rootSpan := &pb.Span{SpanID: 3, TraceID: 5, Service: "a"}
	rootSpanWithTracerTags := &pb.Span{SpanID: 3, TraceID: 5, Service: "a", Meta: map[string]string{"_dd.hostname": "host", "env": "env", "version": "version"}}
	rootSpanEvent := &pb.Span{SpanID: 3, TraceID: 5, Service: "a", Metrics: map[string]float64{"_dd1.sr.eausr": 1.00}}
	span := &pb.Span{SpanID: 3, TraceID: 5, ParentID: 27, Service: "a"}
	tts := []struct {
		name            string
		in              *api.Payload
		expected        stats.Input
		expectedSampled *pb.TracerPayload
		withFargate     bool
		features        string
	}{
		{
			name: "tracer payload tags in payload",
			in: &api.Payload{
				TracerPayload: &pb.TracerPayload{
					Hostname:   "banana",
					AppVersion: "camembert",
					Env:        "apple",
					Chunks:     []*pb.TraceChunk{spansToChunk(rootSpan)},
				},
			},
			expected: stats.Input{
				Traces: []traceutil.ProcessedTrace{
					{
						Root:           rootSpan,
						TracerHostname: "banana",
						AppVersion:     "camembert",
						TracerEnv:      "apple",
						TraceChunk:     spansToChunk(rootSpan),
					},
				},
			},
		},
		{
			name: "tracer payload tags in span",
			in: &api.Payload{
				TracerPayload: &pb.TracerPayload{
					Chunks: []*pb.TraceChunk{spansToChunk(rootSpanWithTracerTags)},
				},
			},
			expected: stats.Input{
				Traces: []traceutil.ProcessedTrace{
					{
						Root:           rootSpanWithTracerTags,
						TracerHostname: "host",
						AppVersion:     "version",
						TracerEnv:      "env",
						TraceChunk:     spansToChunk(rootSpanWithTracerTags),
					},
				},
			},
		},
		{
			name: "no tracer tags",
			in: &api.Payload{
				TracerPayload: &pb.TracerPayload{
					Chunks: []*pb.TraceChunk{spansToChunk(rootSpan)},
				},
			},
			expected: stats.Input{
				Traces: []traceutil.ProcessedTrace{
					{
						Root:       rootSpan,
						TraceChunk: spansToChunk(rootSpan),
					},
				},
			},
		},
		{
			name: "containerID with fargate orchestrator",
			in: &api.Payload{
				TracerPayload: &pb.TracerPayload{
					Chunks:      []*pb.TraceChunk{spansToChunk(rootSpan)},
					ContainerID: "aaah",
				},
			},
			withFargate: true,
			expected: stats.Input{
				Traces: []traceutil.ProcessedTrace{
					{
						Root:       rootSpan,
						TraceChunk: spansToChunk(rootSpan),
					},
				},
				ContainerID: "aaah",
			},
		},
		{
			name: "client computed stats",
			in: &api.Payload{
				TracerPayload: &pb.TracerPayload{
					Chunks:      []*pb.TraceChunk{spansToChunk(rootSpan)},
					ContainerID: "feature_disabled",
				},
				ClientComputedStats: true,
			},
			expected: stats.Input{},
		},
		{
			name: "many chunks",
			in: &api.Payload{
				TracerPayload: &pb.TracerPayload{
					Chunks: []*pb.TraceChunk{
						spansToChunk(rootSpanWithTracerTags, span),
						spansToChunk(rootSpan),
						spansToChunk(rootSpanEvent, span),
					},
				},
			},
			expected: stats.Input{
				Traces: []traceutil.ProcessedTrace{
					{
						Root:           rootSpanWithTracerTags,
						TraceChunk:     spansToChunk(rootSpanWithTracerTags, span),
						TracerHostname: "host",
						AppVersion:     "version",
						TracerEnv:      "env",
					},
					{
						Root:           rootSpan,
						TraceChunk:     spansToChunk(rootSpan),
						TracerHostname: "host",
						AppVersion:     "version",
						TracerEnv:      "env",
					},
					{
						Root:           rootSpanEvent,
						TraceChunk:     spansToChunk(rootSpanEvent, span),
						TracerHostname: "host",
						AppVersion:     "version",
						TracerEnv:      "env",
					},
				},
			},
			expectedSampled: &pb.TracerPayload{
				Chunks:     []*pb.TraceChunk{spansToChunk(rootSpanWithTracerTags, span), dropped(spansToChunk(rootSpanEvent))},
				Env:        "env",
				Hostname:   "host",
				AppVersion: "version",
			},
		},
	}

	for _, tc := range tts {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.New()
			cfg.Features[tc.features] = struct{}{}
			cfg.Endpoints[0].APIKey = "test"
			if tc.withFargate {
				cfg.FargateOrchestrator = config.OrchestratorECS
			}
			cfg.RareSamplerEnabled = true
			agent := NewTestAgent(t.Context(), cfg, telemetry.NewNoopCollector())
			tc.in.Source = agent.Receiver.Stats.GetTagStats(info.Tags{})
			agent.Process(tc.in)
			mco := agent.Concentrator.(*mockConcentrator)

			if len(tc.expected.Traces) == 0 {
				assert.Len(t, mco.stats, 0)
				return
			}
			require.Len(t, mco.stats, 1)
			assert.Equal(t, tc.expected, mco.stats[0])

			if tc.expectedSampled != nil && len(tc.expectedSampled.Chunks) > 0 {
				payloads := agent.TraceWriter.(*mockTraceWriter).payloads
				assert.NotEmpty(t, payloads, "no payloads were written")
				assert.Equal(t, tc.expectedSampled, payloads[0].TracerPayload)
			}
		})
	}
}

func TestConcentratorInputKubeNamespace(t *testing.T) {
	for _, tc := range []struct {
		name           string
		kubeClusterUID func() string
		expected       string
	}{
		// The namespace is set as soon as KubeClusterUID is set, even before it returns the cluster UID.
		{name: "in Kubernetes", kubeClusterUID: func() string { return "" }, expected: "shop"},
		{name: "not in Kubernetes", kubeClusterUID: nil, expected: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.New()
			cfg.Endpoints[0].APIKey = "test"
			cfg.KubeClusterUID = tc.kubeClusterUID
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			agnt := NewTestAgent(ctx, cfg, telemetry.NewNoopCollector())
			containerTags := []string{"kube_namespace:shop", "pod_name:orders-0"}

			agnt.Process(&api.Payload{
				TracerPayload: testutil.TracerPayloadWithChunk(testutil.TraceChunkWithSpan(testutil.RandomSpan())),
				Source:        info.NewReceiverStats(true).GetTagStats(info.Tags{}),
				ContainerTags: containerTags,
			})
			strs := idx.NewStringTable()
			agnt.ProcessV1(&api.PayloadV1{
				TracerPayload: testutil.TracerPayloadV1WithChunk(spansToChunkV1(idx.NewInternalSpan(strs, &idx.Span{SpanID: 1, ServiceRef: strs.Add("a")}))),
				Source:        info.NewReceiverStats(true).GetTagStats(info.Tags{}),
				ContainerTags: containerTags,
			})

			mco := agnt.Concentrator.(*mockConcentrator)
			require.Len(t, mco.stats, 1)
			assert.Equal(t, tc.expected, mco.stats[0].KubeNamespace)
			require.Len(t, mco.statsV1, 1)
			assert.Equal(t, tc.expected, mco.statsV1[0].KubeNamespace)
		})
	}
}

func TestConcentratorInputKubeNamespaceFromPayloadTags(t *testing.T) {
	for _, tc := range []struct {
		name          string
		containerTags []string
		payloadTags   string
		expected      string
	}{
		{name: "payload tags only", payloadTags: "pod_name:orders-0,kube_namespace:shop", expected: "shop"},
		{name: "container tags win", containerTags: []string{"kube_namespace:shop"}, payloadTags: "kube_namespace:other", expected: "shop"},
		{name: "container tags without namespace", containerTags: []string{"pod_name:orders-0"}, payloadTags: "kube_namespace:shop", expected: "shop"},
		{name: "no namespace", payloadTags: "pod_name:orders-0", expected: ""},
		{name: "no tags", expected: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.New()
			cfg.Endpoints[0].APIKey = "test"
			cfg.KubeClusterUID = func() string { return "" }
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			agnt := NewTestAgent(ctx, cfg, telemetry.NewNoopCollector())

			tp := testutil.TracerPayloadWithChunk(testutil.TraceChunkWithSpan(testutil.RandomSpan()))
			if tc.payloadTags != "" {
				tp.Tags = map[string]string{tagContainersTags: tc.payloadTags}
			}
			agnt.Process(&api.Payload{
				TracerPayload: tp,
				Source:        info.NewReceiverStats(true).GetTagStats(info.Tags{}),
				ContainerTags: tc.containerTags,
			})
			strs := idx.NewStringTable()
			tpV1 := testutil.TracerPayloadV1WithChunk(spansToChunkV1(idx.NewInternalSpan(strs, &idx.Span{SpanID: 1, ServiceRef: strs.Add("a")})))
			if tc.payloadTags != "" {
				tpV1.SetStringAttribute(tagContainersTags, tc.payloadTags)
			}
			agnt.ProcessV1(&api.PayloadV1{
				TracerPayload: tpV1,
				Source:        info.NewReceiverStats(true).GetTagStats(info.Tags{}),
				ContainerTags: tc.containerTags,
			})

			mco := agnt.Concentrator.(*mockConcentrator)
			require.Len(t, mco.stats, 1)
			assert.Equal(t, tc.expected, mco.stats[0].KubeNamespace)
			require.Len(t, mco.statsV1, 1)
			assert.Equal(t, tc.expected, mco.statsV1[0].KubeNamespace)
		})
	}
}

func TestConcentratorInputV1(t *testing.T) {
	rootSpan := func(strs *idx.StringTable) *idx.InternalSpan {
		return idx.NewInternalSpan(strs, &idx.Span{SpanID: 3, ServiceRef: strs.Add("a"), NameRef: strs.Add("name"), ResourceRef: strs.Add("resource"), Attributes: map[uint32]*idx.AnyValue{
			strs.Add("_top_level"): {
				Value: &idx.AnyValue_DoubleValue{
					DoubleValue: 1.0,
				},
			},
		}})
	}
	tts := []struct {
		name            string
		in              *api.PayloadV1
		expected        stats.InputV1
		expectedSampled *idx.InternalTracerPayload
		withFargate     bool
		features        string
	}{
		{
			name: "tracer payload tags in payload",
			in: func() *api.PayloadV1 {
				strings := idx.NewStringTable()
				payload := &api.PayloadV1{
					TracerPayload: &idx.InternalTracerPayload{
						Strings: strings,
						Chunks:  []*idx.InternalTraceChunk{spansToChunkV1(rootSpan(strings))},
					},
				}
				payload.TracerPayload.SetHostname("banana")
				payload.TracerPayload.SetAppVersion("camembert")
				payload.TracerPayload.SetEnv("apple")
				return payload
			}(),
			expected: func() stats.InputV1 {
				strings := idx.NewStringTable()
				return stats.InputV1{
					Traces: []traceutil.ProcessedTraceV1{
						{
							Root:           rootSpan(strings),
							TracerHostname: "banana",
							AppVersion:     "camembert",
							TracerEnv:      "apple",
							TraceChunk:     spansToChunkV1(rootSpan(strings)),
						},
					},
				}
			}(),
		},
		{
			name: "lang propagated from tracer payload",
			in: func() *api.PayloadV1 {
				strings := idx.NewStringTable()
				payload := &api.PayloadV1{
					TracerPayload: &idx.InternalTracerPayload{
						Strings: strings,
						Chunks:  []*idx.InternalTraceChunk{spansToChunkV1(rootSpan(strings))},
					},
				}
				payload.TracerPayload.SetLanguageName("python")
				return payload
			}(),
			expected: func() stats.InputV1 {
				strings := idx.NewStringTable()
				return stats.InputV1{
					Traces: []traceutil.ProcessedTraceV1{
						{
							Root:       rootSpan(strings),
							TraceChunk: spansToChunkV1(rootSpan(strings)),
							Lang:       "python",
						},
					},
				}
			}(),
		},
		{
			name: "no tracer tags",
			in: func() *api.PayloadV1 {
				strings := idx.NewStringTable()
				payload := &api.PayloadV1{
					TracerPayload: &idx.InternalTracerPayload{
						Strings: strings,
						Chunks:  []*idx.InternalTraceChunk{spansToChunkV1(rootSpan(strings))},
					},
				}
				return payload
			}(),
			expected: func() stats.InputV1 {
				strings := idx.NewStringTable()
				return stats.InputV1{
					Traces: []traceutil.ProcessedTraceV1{
						{
							Root:       rootSpan(strings),
							TraceChunk: spansToChunkV1(rootSpan(strings)),
						},
					},
				}
			}(),
		},
		{
			name: "containerID with fargate orchestrator",
			in: func() *api.PayloadV1 {
				strings := idx.NewStringTable()
				payload := &api.PayloadV1{
					TracerPayload: &idx.InternalTracerPayload{
						Strings: strings,
						Chunks:  []*idx.InternalTraceChunk{spansToChunkV1(rootSpan(strings))},
					},
				}
				payload.TracerPayload.SetContainerID("aaah")
				return payload
			}(),
			withFargate: true,
			expected: func() stats.InputV1 {
				strings := idx.NewStringTable()
				return stats.InputV1{
					Traces: []traceutil.ProcessedTraceV1{
						{
							Root:       rootSpan(strings),
							TraceChunk: spansToChunkV1(rootSpan(strings)),
						},
					},
					ContainerID: "aaah",
				}
			}(),
		},
		{
			name: "client computed stats",
			in: func() *api.PayloadV1 {
				strings := idx.NewStringTable()
				payload := &api.PayloadV1{
					ClientComputedStats: true,
					TracerPayload: &idx.InternalTracerPayload{
						Strings: strings,
						Chunks:  []*idx.InternalTraceChunk{spansToChunkV1(rootSpan(strings))},
					},
				}
				payload.TracerPayload.SetContainerID("feature_disabled")
				return payload
			}(),
			expected: stats.InputV1{},
		},
	}

	for _, tc := range tts {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.New()
			cfg.Features[tc.features] = struct{}{}
			cfg.Endpoints[0].APIKey = "test"
			if tc.withFargate {
				cfg.FargateOrchestrator = config.OrchestratorECS
			}
			cfg.RareSamplerEnabled = false
			agent := NewTestAgent(t.Context(), cfg, telemetry.NewNoopCollector())
			tc.in.Source = agent.Receiver.Stats.GetTagStats(info.Tags{})
			agent.ProcessV1(tc.in)
			mco := agent.Concentrator.(*mockConcentrator)

			if len(tc.expected.Traces) == 0 {
				assert.Len(t, mco.statsV1, 0)
				return
			}
			require.Len(t, mco.statsV1, 1)
			assertStatsInputsV1Equal(t, tc.expected, mco.statsV1[0])
			if tc.expectedSampled != nil && len(tc.expectedSampled.Chunks) > 0 {
				payloads := agent.TraceWriterV1.(*mockTraceWriter).payloadsV1
				assert.NotEmpty(t, payloads, "no payloads were written")
				for i, expectedSampledChunk := range tc.expectedSampled.Chunks {
					assertInternalTraceChunkEqual(t, expectedSampledChunk, payloads[0].TracerPayload.Chunks[i])
				}
			}
		})
	}
}

func assertStatsInputsV1Equal(t *testing.T, expected stats.InputV1, actual stats.InputV1) {
	assert.Equal(t, expected.ContainerID, actual.ContainerID)
	assert.Equal(t, expected.ContainerTags, actual.ContainerTags)
	assert.Equal(t, expected.ProcessTags, actual.ProcessTags)
	assert.Equal(t, len(expected.Traces), len(actual.Traces))
	for i, expectedTrace := range expected.Traces {
		actualTrace := actual.Traces[i]
		assert.Equal(t, expectedTrace.TracerHostname, actualTrace.TracerHostname)
		assert.Equal(t, expectedTrace.AppVersion, actualTrace.AppVersion)
		assert.Equal(t, expectedTrace.TracerEnv, actualTrace.TracerEnv)
		assert.Equal(t, expectedTrace.ClientDroppedP0sWeight, actualTrace.ClientDroppedP0sWeight)
		assert.Equal(t, expectedTrace.GitCommitSha, actualTrace.GitCommitSha)
		assert.Equal(t, expectedTrace.ImageTag, actualTrace.ImageTag)
		assert.Equal(t, expectedTrace.Lang, actualTrace.Lang)
		assertInternalSpanEqual(t, expectedTrace.Root, actualTrace.Root)
		assertInternalTraceChunkEqual(t, expectedTrace.TraceChunk, actualTrace.TraceChunk)
	}
}

func assertInternalTraceChunkEqual(t *testing.T, expected *idx.InternalTraceChunk, actual *idx.InternalTraceChunk) {
	assert.Equal(t, expected.Priority, actual.Priority)
	assert.Equal(t, expected.Origin(), actual.Origin())
	assert.Equal(t, expected.SamplingMechanism(), actual.SamplingMechanism())
	assert.Equal(t, expected.TraceID, actual.TraceID)
	assert.Equal(t, expected.DroppedTrace, actual.DroppedTrace)
	assertAttributesEqual(t, expected.Strings, expected.Attributes, actual.Strings, actual.Attributes)
	require.Equal(t, len(expected.Spans), len(actual.Spans))
	for i, span := range expected.Spans {
		assertInternalSpanEqual(t, span, actual.Spans[i])
	}
}

func assertInternalSpanEqual(t *testing.T, expected *idx.InternalSpan, actual *idx.InternalSpan) {
	assert.Equal(t, expected.SpanID(), actual.SpanID())
	assert.Equal(t, expected.ParentID(), actual.ParentID())
	assert.Equal(t, expected.Name(), actual.Name())
	assert.Equal(t, expected.Resource(), actual.Resource())
	assert.Equal(t, expected.Type(), actual.Type())
	assert.Equal(t, expected.Env(), actual.Env())
	assert.Equal(t, expected.Version(), actual.Version())
	assert.Equal(t, expected.Component(), actual.Component())
	assert.Equal(t, expected.Duration(), actual.Duration())
	assert.Equal(t, expected.Error(), actual.Error())
	assert.Equal(t, expected.Kind(), actual.Kind())

	expectedAttrs := expected.Attributes()
	actualAttrs := actual.Attributes()
	if len(expectedAttrs) != len(actualAttrs) {
		t.Logf("Expected span %s", expected.DebugString())
		t.Logf("Actual span %s", actual.DebugString())
	}
	require.Equal(t, len(expectedAttrs), len(actualAttrs))

	assertAttributesEqual(t, expected.Strings, expectedAttrs, actual.Strings, actualAttrs)

	require.Equal(t, len(expected.Events()), len(actual.Events()))
	for i, expectedEvent := range expected.Events() {
		assert.Equal(t, expectedEvent.Name(), actual.Events()[i].Name())
		assertAttributesEqual(t, expected.Strings, expectedEvent.Attributes(), actual.Strings, actual.Events()[i].Attributes())
	}

	require.Equal(t, len(expected.Links()), len(actual.Links()))
	for i, expectedLink := range expected.Links() {
		assert.Equal(t, expectedLink.SpanID(), actual.Links()[i].SpanID())
		assert.Equal(t, expectedLink.TraceID(), actual.Links()[i].TraceID())
		assert.Equal(t, expectedLink.Flags(), actual.Links()[i].Flags())
		assertAttributesEqual(t, expected.Strings, expectedLink.Attributes(), actual.Strings, actual.Links()[i].Attributes())
		assert.Equal(t, expectedLink.Tracestate(), actual.Links()[i].Tracestate())
	}
}

func assertAttributesEqual(t *testing.T, expetedStrings *idx.StringTable, expected map[uint32]*idx.AnyValue, actualStrings *idx.StringTable, actual map[uint32]*idx.AnyValue) {
	assert.Equal(t, len(expected), len(actual))
	expectedAttributes := make(map[string]string)
	for key, value := range expected {
		expectedAttributes[expetedStrings.Get(key)] = value.AsString(expetedStrings)
	}
	for actualKeyIdx, actualValue := range actual {
		key := actualStrings.Get(actualKeyIdx)
		value := actualValue.AsString(actualStrings)
		expectedValue, ok := expectedAttributes[key]
		assert.True(t, ok, "key %s not found in expected attributes", key)
		assert.Equal(t, expectedValue, value)
	}
}

func TestClientComputedTopLevel(t *testing.T) {
	cfg := config.New()
	cfg.Endpoints[0].APIKey = "test"
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	t.Run("onNotTop", func(t *testing.T) {
		agnt := NewTestAgent(ctx, cfg, telemetry.NewNoopCollector())
		chunk := testutil.TraceChunkWithSpan(testutil.RandomSpan())
		chunk.Priority = 2
		tp := testutil.TracerPayloadWithChunk(chunk)
		agnt.Process(&api.Payload{
			TracerPayload:          tp,
			Source:                 agnt.Receiver.Stats.GetTagStats(info.Tags{}),
			ClientComputedTopLevel: true,
		})
		payloads := agnt.TraceWriter.(*mockTraceWriter).payloads
		assert.NotEmpty(t, payloads, "no payloads were written")
		_, ok := payloads[0].TracerPayload.Chunks[0].Spans[0].Metrics["_top_level"]
		assert.False(t, ok)
	})

	t.Run("off", func(t *testing.T) {
		agnt := NewTestAgent(ctx, cfg, telemetry.NewNoopCollector())
		chunk := testutil.TraceChunkWithSpan(testutil.RandomSpan())
		chunk.Priority = 2
		tp := testutil.TracerPayloadWithChunk(chunk)
		agnt.Process(&api.Payload{
			TracerPayload:          tp,
			Source:                 agnt.Receiver.Stats.GetTagStats(info.Tags{}),
			ClientComputedTopLevel: false,
		})
		payloads := agnt.TraceWriter.(*mockTraceWriter).payloads
		assert.NotEmpty(t, payloads, "no payloads were written")
		_, ok := payloads[0].TracerPayload.Chunks[0].Spans[0].Metrics["_top_level"]
		assert.True(t, ok)
	})

	t.Run("onTop", func(t *testing.T) {
		agnt := NewTestAgent(ctx, cfg, telemetry.NewNoopCollector())
		span := testutil.RandomSpan()
		span.Metrics = map[string]float64{
			"_dd.top_level": 1,
		}
		chunk := testutil.TraceChunkWithSpan(span)
		chunk.Priority = 2
		tp := testutil.TracerPayloadWithChunk(chunk)
		agnt.Process(&api.Payload{
			TracerPayload:          tp,
			Source:                 agnt.Receiver.Stats.GetTagStats(info.Tags{}),
			ClientComputedTopLevel: true,
		})
		payloads := agnt.TraceWriter.(*mockTraceWriter).payloads
		assert.NotEmpty(t, payloads, "no payloads were written")
		_, ok := payloads[0].TracerPayload.Chunks[0].Spans[0].Metrics["_top_level"]
		assert.True(t, ok)
		_, ok = payloads[0].TracerPayload.Chunks[0].Spans[0].Metrics["_dd.top_level"]
		assert.True(t, ok)
	})
}

func TestClientComputedTopLevelV1(t *testing.T) {
	cfg := config.New()
	cfg.Endpoints[0].APIKey = "test"
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	t.Run("computeTopLevel when ClientComputedTopLevel is false", func(t *testing.T) {
		agnt := NewTestAgent(ctx, cfg, telemetry.NewNoopCollector())
		p := testutil.GeneratePayloadV1(1, &testutil.TraceConfig{
			MinSpans: 2,
			Keep:     true,
		}, nil)
		agnt.ProcessV1(&api.PayloadV1{
			TracerPayload:          p,
			Source:                 agnt.Receiver.Stats.GetTagStats(info.Tags{}),
			ClientComputedTopLevel: false,
		})
		payloads := agnt.TraceWriterV1.(*mockTraceWriter).payloadsV1
		assert.NotEmpty(t, payloads, "no payloads were written")
		// Root span should have _top_level set when ComputeTopLevelV1 is called
		root := traceutil.GetRootV1(payloads[0].TracerPayload.Chunks[0])
		_, ok := root.GetAttributeAsFloat64("_top_level")
		assert.True(t, ok, "_top_level should be set when ClientComputedTopLevel is false")
	})

	t.Run("skip computeTopLevel when ClientComputedTopLevel is true", func(t *testing.T) {
		agnt := NewTestAgent(ctx, cfg, telemetry.NewNoopCollector())
		p := testutil.GeneratePayloadV1(1, &testutil.TraceConfig{
			MinSpans: 2,
			Keep:     true,
		}, nil)
		agnt.ProcessV1(&api.PayloadV1{
			TracerPayload:          p,
			Source:                 agnt.Receiver.Stats.GetTagStats(info.Tags{}),
			ClientComputedTopLevel: true,
		})
		payloads := agnt.TraceWriterV1.(*mockTraceWriter).payloadsV1
		assert.NotEmpty(t, payloads, "no payloads were written")
		// Root span should not have _top_level set when ComputeTopLevelV1 is skipped
		// (unless UpdateTracerTopLevelV1 was called on individual spans)
		root := traceutil.GetRootV1(payloads[0].TracerPayload.Chunks[0])
		_, ok := root.GetAttributeAsFloat64("_top_level")
		// When ClientComputedTopLevel is true, ComputeTopLevelV1 is not called,
		// so _top_level should not be set unless UpdateTracerTopLevelV1 was called
		// on the span (which requires _dd.top_level to be set by the tracer)
		assert.False(t, ok, "_top_level should not be set by ComputeTopLevelV1 when ClientComputedTopLevel is true")
	})
}

func TestFilteredByTags(t *testing.T) {
	for name, tt := range map[string]*struct {
		require      []*config.Tag
		reject       []*config.Tag
		requireRegex []*config.TagRegex
		rejectRegex  []*config.TagRegex
		span         pb.Span
		drop         bool
	}{
		"keep-span-with-tag-from-required-list": {
			require: []*config.Tag{{K: "key", V: "val"}},
			span:    pb.Span{Meta: map[string]string{"key": "val"}},
			drop:    false,
		},
		"keep-span-with-tag-value-diff-rejected-list": {
			reject: []*config.Tag{{K: "key", V: "val"}},
			span:   pb.Span{Meta: map[string]string{"key": "val4"}},
			drop:   false,
		},
		"keep-span-with-tag-diff-rejected-list": {
			reject: []*config.Tag{{K: "something", V: "else"}},
			span:   pb.Span{Meta: map[string]string{"key": "val"}},
			drop:   false,
		},
		"keep-span-with-tag-from-required-list-and-tag-value-diff-rejected-list": {
			require: []*config.Tag{{K: "something", V: "else"}},
			reject:  []*config.Tag{{K: "bad-key", V: "bad-value"}},
			span:    pb.Span{Meta: map[string]string{"something": "else", "bad-key": "other-value"}},
			drop:    false,
		},
		"keep-span-with-tag-from-required-list-whithout-value-and-tag-value-diff-rejected-list": {
			require: []*config.Tag{{K: "key", V: "value"}, {K: "key-only"}},
			reject:  []*config.Tag{{K: "bad-key", V: "bad-value"}},
			span:    pb.Span{Meta: map[string]string{"key": "value", "key-only": "but-also-value", "bad-key": "not-bad-value"}},
			drop:    false,
		},
		"drop-span-with-tag-value-diff-required-list": {
			require: []*config.Tag{{K: "key", V: "val"}},
			span:    pb.Span{Meta: map[string]string{"key": "val2"}},
			drop:    true,
		},
		"drop-span-with-tag-key-diff-required-list": {
			require: []*config.Tag{{K: "something", V: "else"}},
			span:    pb.Span{Meta: map[string]string{"key": "val"}},
			drop:    true,
		},
		"drop-span-with-tag-from-rejected-list-without-value": {
			require: []*config.Tag{{K: "valid"}, {K: "test"}},
			reject:  []*config.Tag{{K: "test"}},
			span:    pb.Span{Meta: map[string]string{"test": "random", "valid": "random"}},
			drop:    true,
		},
		"drop-span-with-tag-value-diff-required-list-and-tag-from-rejected-list": {
			require: []*config.Tag{{K: "valid-key", V: "valid-value"}, {K: "test"}},
			reject:  []*config.Tag{{K: "test"}},
			span:    pb.Span{Meta: map[string]string{"test": "random", "valid-key": "wrong-value"}},
			drop:    true,
		},
		"drop-span-with-tag-value-from-rejected-list": {
			reject: []*config.Tag{{K: "key", V: "val"}},
			span:   pb.Span{Meta: map[string]string{"key": "val"}},
			drop:   true,
		},
		"drop-span-with-tag-from-required-list-but-with-tag-from-rejected-list-without-value": {
			require: []*config.Tag{{K: "something", V: "else"}, {K: "key-only"}},
			reject:  []*config.Tag{{K: "bad-key", V: "bad-value"}, {K: "bad-key-only"}},
			span:    pb.Span{Meta: map[string]string{"something": "else", "key-only": "but-also-value", "bad-key-only": "random"}},
			drop:    true,
		},
		"drop-span-with-tag-from-rejected-regexp-list": {
			require:      []*config.Tag{{K: "key", V: "valid"}},
			requireRegex: []*config.TagRegex{{K: "something", V: regexp.MustCompile("^else[0-9]{1}$")}},
			span:         pb.Span{Meta: map[string]string{"key": "valid", "something": "else11"}},
			drop:         true,
		},
		"drop-span-with-tag-from-rejected-regexp-list-but-without-tag-from-rejected-list": {
			reject:      []*config.Tag{{K: "test", V: "bad"}},
			rejectRegex: []*config.TagRegex{{K: "bad-key", V: regexp.MustCompile("^bad-value$")}},
			span:        pb.Span{Meta: map[string]string{"bad-key": "bad-value"}},
			drop:        true,
		},
		"keep-span-with-tag-from-required-regexp-list": {
			requireRegex: []*config.TagRegex{{K: "key", V: regexp.MustCompile("^val[0-9]{1}$")}},
			span:         pb.Span{Meta: map[string]string{"key": "val1"}},
			drop:         false,
		},
		"keep-span-with-tag-value-diff-rejected-regexp-list": {
			rejectRegex: []*config.TagRegex{{K: "key", V: regexp.MustCompile("^val$")}},
			span:        pb.Span{Meta: map[string]string{"key": "val4"}},
			drop:        false,
		},
		"keep-span-with-tag-key-value-diff-rejected-regexp-list": {
			rejectRegex: []*config.TagRegex{{K: "something", V: regexp.MustCompile("^else$")}},
			span:        pb.Span{Meta: map[string]string{"key": "val"}},
			drop:        false,
		},
		"keep-span-with-tag-from-required-regexp-list-and-tag-value-diff-rejected-regexp-list": {
			requireRegex: []*config.TagRegex{{K: "something", V: regexp.MustCompile("^else$")}},
			rejectRegex:  []*config.TagRegex{{K: "bad-key", V: regexp.MustCompile("^bad-value$")}},
			span:         pb.Span{Meta: map[string]string{"something": "else", "bad-key": "other-value"}},
			drop:         false,
		},
		"keep-span-with-tag-from-required-regexp-list-without-value-and-tag-value-diff-rejected-regexp-list": {
			requireRegex: []*config.TagRegex{{K: "key", V: regexp.MustCompile("^value$")}, {K: "key-only"}},
			rejectRegex:  []*config.TagRegex{{K: "bad-key", V: regexp.MustCompile("^bad-value$")}},
			span:         pb.Span{Meta: map[string]string{"key": "value", "key-only": "but-also-value", "bad-key": "not-bad-value"}},
			drop:         false,
		},
		"drop-span-with-tag-value-diff-required-regexp-list": {
			requireRegex: []*config.TagRegex{{K: "key", V: regexp.MustCompile("^val$")}},
			span:         pb.Span{Meta: map[string]string{"key": "val2"}},
			drop:         true,
		},
		"drop-span-with-tag-key-diff-required-regexp-list": {
			requireRegex: []*config.TagRegex{{K: "something", V: regexp.MustCompile("^else$")}},
			span:         pb.Span{Meta: map[string]string{"key": "val"}},
			drop:         true,
		},
		"drop-span-with-tag-from-rejected-regexp-list-without-value": {
			requireRegex: []*config.TagRegex{{K: "valid"}, {K: "test"}},
			rejectRegex:  []*config.TagRegex{{K: "test"}},
			span:         pb.Span{Meta: map[string]string{"test": "random", "valid": "random"}},
			drop:         true,
		},
		"drop-span-with-tag-value-diff-required-regexp-list-and-tag-from-required-regexp-list-without-value": {
			requireRegex: []*config.TagRegex{{K: "valid-key", V: regexp.MustCompile("^valid-value$")}, {K: "test"}},
			rejectRegex:  []*config.TagRegex{{K: "test"}},
			span:         pb.Span{Meta: map[string]string{"test": "random", "valid-key": "wrong-value"}},
			drop:         true,
		},
		"drop-span-with-tag-from-rejected-regexp-list-and-without-required-regexp-list": {
			rejectRegex: []*config.TagRegex{{K: "key", V: regexp.MustCompile("^val$")}},
			span:        pb.Span{Meta: map[string]string{"key": "val"}},
			drop:        true,
		},
		"drop-span-with-tag-from-required-regexp-list-but-with-tag-from-rejected-regexp-list-without-value": {
			requireRegex: []*config.TagRegex{{K: "something", V: regexp.MustCompile("^else$")}, {K: "key-only"}},
			rejectRegex:  []*config.TagRegex{{K: "bad-key", V: regexp.MustCompile("^bad-value$")}, {K: "bad-key-only"}},
			span:         pb.Span{Meta: map[string]string{"something": "else", "key-only": "but-also-value", "bad-key-only": "random"}},
			drop:         true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			if filters.FilteredByTags(&tt.span, tt.require, tt.reject, tt.requireRegex, tt.rejectRegex) != tt.drop {
				t.Fatal()
			}
		})
	}
}

func TestFilteredByTagsV1(t *testing.T) {
	newSpanWithTags := func(tags map[string]string) *idx.InternalSpan {
		s := idx.NewInternalSpan(idx.NewStringTable(), &idx.Span{
			Attributes: make(map[uint32]*idx.AnyValue),
		})
		for k, v := range tags {
			s.SetStringAttribute(k, v)
		}
		return s
	}

	for name, tt := range map[string]*struct {
		require      []*config.Tag
		reject       []*config.Tag
		requireRegex []*config.TagRegex
		rejectRegex  []*config.TagRegex
		span         *idx.InternalSpan
		drop         bool
	}{
		"keep-span-with-tag-from-required-list": {
			require: []*config.Tag{{K: "key", V: "val"}},
			span:    newSpanWithTags(map[string]string{"key": "val"}),
			drop:    false,
		},
		"drop-span-without-tag-from-required-list": {
			require: []*config.Tag{{K: "key", V: "val"}},
			span:    newSpanWithTags(map[string]string{"otherKey": "otherVal"}),
			drop:    true,
		},
		"keep-span-with-tag-value-diff-rejected-list": {
			reject: []*config.Tag{{K: "key", V: "val"}},
			span:   newSpanWithTags(map[string]string{"key": "val4"}),
			drop:   false,
		},
		"drop-span-with-wrong-env": {
			reject: []*config.Tag{{K: "env", V: "dev"}},
			span:   newSpanWithTags(map[string]string{"env": "dev"}),
			drop:   true,
		},
		"drop-span-with-wrong-version": {
			reject: []*config.Tag{{K: "version", V: "1.0"}},
			span:   newSpanWithTags(map[string]string{"version": "1.0"}),
			drop:   true,
		},
		"drop-span-with-wrong-component": {
			reject: []*config.Tag{{K: "component", V: "cool-component"}},
			span:   newSpanWithTags(map[string]string{"component": "cool-component"}),
			drop:   true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tt.drop, filteredByTagsV1(tt.span, tt.require, tt.reject, tt.requireRegex, tt.rejectRegex))
		})
	}
}

func BenchmarkFilteredByTags(b *testing.B) {
	type FilteredByTagTestData struct {
		require      []*config.Tag
		reject       []*config.Tag
		requireRegex []*config.TagRegex
		rejectRegex  []*config.TagRegex
		span         pb.Span
	}

	b.Run("FilteredByTags", func(b *testing.B) {
		tt := FilteredByTagTestData{
			require: []*config.Tag{{K: "key1", V: "val1"}, {K: "key2", V: "val2"}},
			reject:  []*config.Tag{{K: "key3", V: "val3"}},
			span:    pb.Span{Meta: map[string]string{"key1": "val1", "key2": "val2"}},
		}

		runTraceFilteringBenchmark(b, &tt.span, tt.require, tt.reject, tt.requireRegex, tt.rejectRegex)
	})

	b.Run("FilteredByRegexTags", func(b *testing.B) {
		tt := FilteredByTagTestData{
			requireRegex: []*config.TagRegex{{K: "key1", V: regexp.MustCompile("^val1$")}, {K: "key2", V: regexp.MustCompile("^val2$")}},
			rejectRegex:  []*config.TagRegex{{K: "key3", V: regexp.MustCompile("^val3$")}},
			span:         pb.Span{Meta: map[string]string{"key1": "val1", "key2": "val2"}},
		}

		runTraceFilteringBenchmark(b, &tt.span, tt.require, tt.reject, tt.requireRegex, tt.rejectRegex)
	})
}

func runTraceFilteringBenchmark(b *testing.B, root *pb.Span, require []*config.Tag, reject []*config.Tag, requireRegex []*config.TagRegex, rejectRegex []*config.TagRegex) {
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		filters.FilteredByTags(root, require, reject, requireRegex, rejectRegex)
	}
}

func TestClientComputedStats(t *testing.T) {
	cfg := config.New()
	cfg.Endpoints[0].APIKey = "test"
	ctx, cancel := context.WithCancel(t.Context())
	agnt := NewTestAgent(ctx, cfg, telemetry.NewNoopCollector())
	defer cancel()
	tp := testutil.TracerPayloadWithChunk(testutil.TraceChunkWithSpanAndPriority(&pb.Span{
		Service:  "something &&<@# that should be a metric!",
		TraceID:  1,
		SpanID:   1,
		Resource: "SELECT name FROM people WHERE age = 42 AND extra = 55",
		Type:     "sql",
		Start:    time.Now().Add(-time.Second).UnixNano(),
		Duration: (500 * time.Millisecond).Nanoseconds(),
	}, 2))

	t.Run("on", func(t *testing.T) {
		agnt.Process(&api.Payload{
			TracerPayload:       tp,
			Source:              agnt.Receiver.Stats.GetTagStats(info.Tags{}),
			ClientComputedStats: true,
		})
		mco := agnt.Concentrator.(*mockConcentrator)
		assert.Len(t, mco.stats, 0)
	})

	t.Run("off", func(t *testing.T) {
		agnt.Process(&api.Payload{
			TracerPayload:       tp,
			Source:              agnt.Receiver.Stats.GetTagStats(info.Tags{}),
			ClientComputedStats: false,
		})
		mco := agnt.Concentrator.(*mockConcentrator)
		assert.Len(t, mco.stats, 1)
	})
}

func TestSampling(t *testing.T) {
	// agentConfig allows the test to customize how the agent is configured.
	type agentConfig struct {
		rareSamplerDisabled, errorsSampled, noPrioritySampled, probabilisticSampler bool
		probabilisticSamplerSamplingPercentage                                      float32
	}
	// configureAgent creates a new agent using the provided configuration.
	configureAgent := func(ac agentConfig, statsd statsd.ClientInterface) *Agent {
		cfg := &config.AgentConfig{
			RareSamplerEnabled:                     !ac.rareSamplerDisabled,
			RareSamplerCardinality:                 200,
			RareSamplerTPS:                         5,
			RareSamplerCooldownPeriod:              5 * time.Minute,
			ProbabilisticSamplerEnabled:            ac.probabilisticSampler,
			ProbabilisticSamplerSamplingPercentage: ac.probabilisticSamplerSamplingPercentage,
		}
		sampledCfg := &config.AgentConfig{
			ExtraSampleRate:    1,
			TargetTPS:          5,
			ErrorTPS:           10,
			RareSamplerEnabled: !ac.rareSamplerDisabled,
		}

		a := &Agent{
			NoPrioritySampler:    sampler.NewNoPrioritySampler(cfg),
			ErrorsSampler:        sampler.NewErrorsSampler(cfg),
			PrioritySampler:      sampler.NewPrioritySampler(cfg, &sampler.DynamicConfig{}),
			RareSampler:          sampler.NewRareSampler(cfg),
			ProbabilisticSampler: sampler.NewProbabilisticSampler(cfg),
			SamplerMetrics:       sampler.NewMetrics(statsd),
			conf:                 cfg,
		}
		a.SamplerMetrics.Add(a.NoPrioritySampler, a.ErrorsSampler, a.PrioritySampler, a.RareSampler)
		if ac.errorsSampled {
			a.ErrorsSampler = sampler.NewErrorsSampler(sampledCfg)
		}
		if ac.noPrioritySampled {
			a.NoPrioritySampler = sampler.NewNoPrioritySampler(sampledCfg)
		}
		return a
	}
	// sampledTrace holds the same dummy trace for the legacy and V1 pipelines, which must make the
	// same sampling decisions.
	type sampledTrace struct {
		legacy traceutil.ProcessedTrace
		v1     traceutil.ProcessedTraceV1
	}
	// generateProcessedTrace creates a new dummy trace to send to the samplers.
	generateProcessedTrace := func(p sampler.SamplingPriority, hasErrors bool) sampledTrace {
		now := time.Now()
		root := &pb.Span{
			Service:  "serv1",
			Start:    now.UnixNano(),
			Duration: (100 * time.Millisecond).Nanoseconds(),
			Metrics:  map[string]float64{"_top_level": 1},
		}
		if hasErrors {
			root.Error = 1
		}
		pt := traceutil.ProcessedTrace{TraceChunk: testutil.TraceChunkWithSpan(root), Root: root, TracerEnv: "test-env"}
		pt.TraceChunk.Priority = int32(p)

		strs := idx.NewStringTable()
		rootV1 := idx.NewInternalSpan(strs, &idx.Span{
			ServiceRef: strs.Add("serv1"),
			Start:      uint64(now.UnixNano()),
			Duration:   uint64((100 * time.Millisecond).Nanoseconds()),
			Error:      hasErrors,
			Attributes: map[uint32]*idx.AnyValue{},
		})
		rootV1.SetFloat64Attribute("_top_level", 1)
		ptV1 := traceutil.ProcessedTraceV1{TraceChunk: spansToChunkV1(rootV1), Root: rootV1, TracerEnv: "test-env"}
		ptV1.TraceChunk.Priority = int32(p)
		return sampledTrace{legacy: pt, v1: ptV1}
	}
	type samplingTestCase struct {
		trace         sampledTrace
		wantSampled   bool
		wantProbMarks bool // the probabilistic sampler set the decision maker on the chunk.
		expectStatsd  func(statsdClient *mockStatsd.MockClientInterface)
	}

	for name, tt := range map[string]struct {
		agentConfig agentConfig
		testCases   []samplingTestCase
	}{
		"nopriority-unsampled": {
			agentConfig: agentConfig{noPrioritySampled: false, rareSamplerDisabled: true},
			testCases: []samplingTestCase{
				{
					trace:       generateProcessedTrace(sampler.PriorityNone, false),
					wantSampled: false,
					expectStatsd: func(statsdClient *mockStatsd.MockClientInterface) {
						statsdClient.EXPECT().Count(sampler.MetricSamplerKept, gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
						statsdClient.EXPECT().Count(sampler.MetricSamplerSeen, int64(1), []string{"sampler:no_priority", "target_service:serv1", "target_env:test-env"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(1), []string{"sampler:no_priority"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:error"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:priority"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricsRareHits, int64(0), nil, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricsRareMisses, int64(0), nil, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricsRareShrinks, float64(0), nil, gomock.Any()).Times(1)
					},
				},
			},
		},
		"nopriority-sampled": {
			agentConfig: agentConfig{noPrioritySampled: true},
			testCases: []samplingTestCase{
				{
					trace:       generateProcessedTrace(sampler.PriorityNone, false),
					wantSampled: true,
					expectStatsd: func(statsdClient *mockStatsd.MockClientInterface) {
						statsdClient.EXPECT().Count(sampler.MetricSamplerKept, int64(1), []string{"sampler:rare", "target_service:serv1", "target_env:test-env"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricSamplerSeen, int64(1), []string{"sampler:rare", "target_service:serv1", "target_env:test-env"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:no_priority"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:error"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:priority"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricsRareHits, int64(1), nil, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricsRareMisses, int64(0), nil, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricsRareShrinks, float64(0), nil, gomock.Any()).Times(1)
					},
				},
			},
		},
		"prio-unsampled": {
			agentConfig: agentConfig{rareSamplerDisabled: true},
			testCases: []samplingTestCase{
				{
					trace:       generateProcessedTrace(sampler.PriorityAutoDrop, false),
					wantSampled: false,
					expectStatsd: func(statsdClient *mockStatsd.MockClientInterface) {
						statsdClient.EXPECT().Count(sampler.MetricSamplerKept, gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
						statsdClient.EXPECT().Count(sampler.MetricSamplerSeen, int64(1), []string{"sampler:priority", "sampling_priority:auto_drop", "target_service:serv1", "target_env:test-env"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:no_priority"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:error"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(1), []string{"sampler:priority"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricsRareHits, int64(0), nil, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricsRareMisses, int64(0), nil, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricsRareShrinks, float64(0), nil, gomock.Any()).Times(1)
					},
				},
			},
		},
		"prio-sampled": {
			agentConfig: agentConfig{},
			testCases: []samplingTestCase{
				{
					trace:       generateProcessedTrace(sampler.PriorityAutoKeep, false),
					wantSampled: true,
					expectStatsd: func(statsdClient *mockStatsd.MockClientInterface) {
						statsdClient.EXPECT().Count(sampler.MetricSamplerKept, int64(1), []string{"sampler:rare", "target_service:serv1", "target_env:test-env"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricSamplerSeen, int64(1), []string{"sampler:rare", "target_service:serv1", "target_env:test-env"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:no_priority"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:error"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:priority"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricsRareHits, int64(1), nil, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricsRareMisses, int64(0), nil, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricsRareShrinks, float64(0), nil, gomock.Any()).Times(1)
					},
				},
			},
		},
		"error-unsampled": {
			agentConfig: agentConfig{errorsSampled: false, rareSamplerDisabled: true},
			testCases: []samplingTestCase{
				{
					trace:       generateProcessedTrace(sampler.PriorityNone, true),
					wantSampled: false,
					expectStatsd: func(statsdClient *mockStatsd.MockClientInterface) {
						statsdClient.EXPECT().Count(sampler.MetricSamplerKept, gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
						statsdClient.EXPECT().Count(sampler.MetricSamplerSeen, int64(1), []string{"sampler:error", "target_service:serv1", "target_env:test-env"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(1), []string{"sampler:no_priority"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:error"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:priority"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricsRareHits, int64(0), nil, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricsRareMisses, int64(0), nil, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricsRareShrinks, float64(0), nil, gomock.Any()).Times(1)
					},
				},
			},
		},
		"error-sampled": {
			agentConfig: agentConfig{errorsSampled: true},
			testCases: []samplingTestCase{
				{
					trace:       generateProcessedTrace(sampler.PriorityNone, true),
					wantSampled: true,
					expectStatsd: func(statsdClient *mockStatsd.MockClientInterface) {
						statsdClient.EXPECT().Count(sampler.MetricSamplerKept, int64(1), []string{"sampler:rare", "target_service:serv1", "target_env:test-env"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricSamplerSeen, int64(1), []string{"sampler:rare", "target_service:serv1", "target_env:test-env"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:no_priority"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:error"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:priority"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricsRareHits, int64(1), nil, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricsRareMisses, int64(0), nil, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricsRareShrinks, float64(0), nil, gomock.Any()).Times(1)
					},
				},
			},
		},
		"error-sampled-prio-unsampled": {
			agentConfig: agentConfig{errorsSampled: true},
			testCases: []samplingTestCase{
				{
					trace:       generateProcessedTrace(sampler.PriorityAutoDrop, true),
					wantSampled: true,
					expectStatsd: func(statsdClient *mockStatsd.MockClientInterface) {
						statsdClient.EXPECT().Count(sampler.MetricSamplerKept, int64(1), []string{"sampler:rare", "target_service:serv1", "target_env:test-env"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricSamplerSeen, int64(1), []string{"sampler:rare", "target_service:serv1", "target_env:test-env"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:no_priority"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:error"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:priority"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricsRareHits, int64(1), nil, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricsRareMisses, int64(0), nil, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricsRareShrinks, float64(0), nil, gomock.Any()).Times(1)
					},
				},
			},
		},
		"error-sampled-prio-sampled": {
			agentConfig: agentConfig{errorsSampled: false},
			testCases: []samplingTestCase{
				{
					trace:       generateProcessedTrace(sampler.PriorityAutoKeep, true),
					wantSampled: true,
					expectStatsd: func(statsdClient *mockStatsd.MockClientInterface) {
						statsdClient.EXPECT().Count(sampler.MetricSamplerKept, int64(1), []string{"sampler:rare", "target_service:serv1", "target_env:test-env"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricSamplerSeen, int64(1), []string{"sampler:rare", "target_service:serv1", "target_env:test-env"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:no_priority"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:error"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:priority"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricsRareHits, int64(1), nil, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricsRareMisses, int64(0), nil, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricsRareShrinks, float64(0), nil, gomock.Any()).Times(1)
					},
				},
			},
		},
		"error-prio-sampled": {
			agentConfig: agentConfig{errorsSampled: true},
			testCases: []samplingTestCase{
				{
					trace:       generateProcessedTrace(sampler.PriorityAutoKeep, true),
					wantSampled: true,
					expectStatsd: func(statsdClient *mockStatsd.MockClientInterface) {
						statsdClient.EXPECT().Count(sampler.MetricSamplerKept, int64(1), []string{"sampler:rare", "target_service:serv1", "target_env:test-env"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricSamplerSeen, int64(1), []string{"sampler:rare", "target_service:serv1", "target_env:test-env"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:no_priority"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:error"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:priority"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricsRareHits, int64(1), nil, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricsRareMisses, int64(0), nil, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricsRareShrinks, float64(0), nil, gomock.Any()).Times(1)
					},
				},
			},
		},
		"error-prio-unsampled": {
			agentConfig: agentConfig{errorsSampled: false, rareSamplerDisabled: true},
			testCases: []samplingTestCase{
				{
					trace:       generateProcessedTrace(sampler.PriorityAutoDrop, true),
					wantSampled: false,
					expectStatsd: func(statsdClient *mockStatsd.MockClientInterface) {
						statsdClient.EXPECT().Count(sampler.MetricSamplerKept, gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
						statsdClient.EXPECT().Count(sampler.MetricSamplerSeen, int64(1), []string{"sampler:error", "target_service:serv1", "target_env:test-env"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:no_priority"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:error"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(1), []string{"sampler:priority"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricsRareHits, int64(0), nil, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricsRareMisses, int64(0), nil, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricsRareShrinks, float64(0), nil, gomock.Any()).Times(1)
					},
				},
			},
		},
		"rare-sampler-catch-unsampled": {
			agentConfig: agentConfig{},
			testCases: []samplingTestCase{
				{
					trace:       generateProcessedTrace(sampler.PriorityAutoDrop, false),
					wantSampled: true,
					expectStatsd: func(statsdClient *mockStatsd.MockClientInterface) {
						statsdClient.EXPECT().Count(sampler.MetricSamplerKept, int64(1), []string{"sampler:rare", "target_service:serv1", "target_env:test-env"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricSamplerSeen, int64(1), []string{"sampler:rare", "target_service:serv1", "target_env:test-env"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:no_priority"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:error"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:priority"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricsRareHits, int64(1), nil, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricsRareMisses, int64(0), nil, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricsRareShrinks, float64(0), nil, gomock.Any()).Times(1)
					},
				},
			},
		},
		"rare-sampler-catch-sampled": {
			agentConfig: agentConfig{},
			testCases: []samplingTestCase{
				{
					trace:       generateProcessedTrace(sampler.PriorityAutoKeep, false),
					wantSampled: true,
					expectStatsd: func(statsdClient *mockStatsd.MockClientInterface) {
						statsdClient.EXPECT().Count(sampler.MetricSamplerKept, int64(1), []string{"sampler:rare", "target_service:serv1", "target_env:test-env"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricSamplerSeen, int64(1), []string{"sampler:rare", "target_service:serv1", "target_env:test-env"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:no_priority"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:error"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:priority"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricsRareHits, int64(1), nil, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricsRareMisses, int64(0), nil, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricsRareShrinks, float64(0), nil, gomock.Any()).Times(1)
					},
				},
				{
					trace:       generateProcessedTrace(sampler.PriorityAutoDrop, false),
					wantSampled: false,
					expectStatsd: func(statsdClient *mockStatsd.MockClientInterface) {
						statsdClient.EXPECT().Count(sampler.MetricSamplerKept, gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
						statsdClient.EXPECT().Count(sampler.MetricSamplerSeen, int64(1), []string{"sampler:priority", "sampling_priority:auto_drop", "target_service:serv1", "target_env:test-env"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:no_priority"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:error"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(1), []string{"sampler:priority"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricsRareHits, int64(0), nil, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricsRareMisses, int64(0), nil, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricsRareShrinks, float64(0), nil, gomock.Any()).Times(1)
					},
				},
			},
		},
		"rare-sampler-disabled": {
			agentConfig: agentConfig{rareSamplerDisabled: true},
			testCases: []samplingTestCase{
				{
					trace:       generateProcessedTrace(sampler.PriorityAutoDrop, false),
					wantSampled: false,
					expectStatsd: func(statsdClient *mockStatsd.MockClientInterface) {
						statsdClient.EXPECT().Count(sampler.MetricSamplerKept, gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
						statsdClient.EXPECT().Count(sampler.MetricSamplerSeen, int64(1), []string{"sampler:priority", "sampling_priority:auto_drop", "target_service:serv1", "target_env:test-env"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:no_priority"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:error"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(1), []string{"sampler:priority"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricsRareHits, int64(0), nil, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricsRareMisses, int64(0), nil, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricsRareShrinks, float64(0), nil, gomock.Any()).Times(1)
					},
				},
			},
		},
		// These tests use 0% and 100% to ensure traces are sampled or not by the sampler. They are
		// intended to test the sampling logic of the agent under various configurations. The exact
		// behavior of the probabilistic sampler is tested in pkg/trace/sampler.
		"probabilistic-no-prio-100": {
			agentConfig: agentConfig{noPrioritySampled: false, rareSamplerDisabled: true, probabilisticSampler: true, probabilisticSamplerSamplingPercentage: 100},
			testCases: []samplingTestCase{
				{
					trace:         generateProcessedTrace(sampler.PriorityNone, false),
					wantSampled:   true,
					wantProbMarks: true,
					expectStatsd: func(statsdClient *mockStatsd.MockClientInterface) {
						statsdClient.EXPECT().Count(sampler.MetricSamplerKept, int64(1), []string{"sampler:probabilistic", "target_service:serv1"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricSamplerSeen, int64(1), []string{"sampler:probabilistic", "target_service:serv1"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:no_priority"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:error"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:priority"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricsRareHits, int64(0), nil, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricsRareMisses, int64(0), nil, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricsRareShrinks, float64(0), nil, gomock.Any()).Times(1)
					},
				},
			},
		},
		"probabilistic-no-prio-0": {
			agentConfig: agentConfig{noPrioritySampled: false, rareSamplerDisabled: true, probabilisticSampler: true, probabilisticSamplerSamplingPercentage: 0},
			testCases: []samplingTestCase{
				{
					trace:       generateProcessedTrace(sampler.PriorityNone, false),
					wantSampled: false,
					expectStatsd: func(statsdClient *mockStatsd.MockClientInterface) {
						statsdClient.EXPECT().Count(sampler.MetricSamplerKept, gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
						statsdClient.EXPECT().Count(sampler.MetricSamplerSeen, int64(1), []string{"sampler:probabilistic", "target_service:serv1"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:no_priority"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:error"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:priority"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricsRareHits, int64(0), nil, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricsRareMisses, int64(0), nil, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricsRareShrinks, float64(0), nil, gomock.Any()).Times(1)
					},
				},
			},
		},
		"probabilistic-prio-drop-100": {
			agentConfig: agentConfig{noPrioritySampled: false, rareSamplerDisabled: true, probabilisticSampler: true, probabilisticSamplerSamplingPercentage: 100},
			testCases: []samplingTestCase{
				{
					trace:         generateProcessedTrace(sampler.PriorityUserDrop, false),
					wantSampled:   true,
					wantProbMarks: true,
					expectStatsd: func(statsdClient *mockStatsd.MockClientInterface) {
						statsdClient.EXPECT().Count(sampler.MetricSamplerKept, int64(1), []string{"sampler:probabilistic", "target_service:serv1"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricSamplerSeen, int64(1), []string{"sampler:probabilistic", "target_service:serv1"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:no_priority"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:error"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:priority"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricsRareHits, int64(0), nil, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricsRareMisses, int64(0), nil, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricsRareShrinks, float64(0), nil, gomock.Any()).Times(1)
					},
				},
			},
		},
		"probabilistic-prio-drop-0": {
			agentConfig: agentConfig{noPrioritySampled: false, rareSamplerDisabled: true, probabilisticSampler: true, probabilisticSamplerSamplingPercentage: 0},
			testCases: []samplingTestCase{
				{
					trace:       generateProcessedTrace(sampler.PriorityUserDrop, false),
					wantSampled: false,
					expectStatsd: func(statsdClient *mockStatsd.MockClientInterface) {
						statsdClient.EXPECT().Count(sampler.MetricSamplerKept, gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
						statsdClient.EXPECT().Count(sampler.MetricSamplerSeen, int64(1), []string{"sampler:probabilistic", "target_service:serv1"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:no_priority"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:error"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:priority"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricsRareHits, int64(0), nil, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricsRareMisses, int64(0), nil, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricsRareShrinks, float64(0), nil, gomock.Any()).Times(1)
					},
				},
			},
		},
		"probabilistic-prio-keep-100": {
			agentConfig: agentConfig{noPrioritySampled: false, rareSamplerDisabled: true, probabilisticSampler: true, probabilisticSamplerSamplingPercentage: 100},
			testCases: []samplingTestCase{
				{
					trace:         generateProcessedTrace(sampler.PriorityUserKeep, false),
					wantSampled:   true,
					wantProbMarks: true,
					expectStatsd: func(statsdClient *mockStatsd.MockClientInterface) {
						statsdClient.EXPECT().Count(sampler.MetricSamplerKept, int64(1), []string{"sampler:probabilistic", "target_service:serv1"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricSamplerSeen, int64(1), []string{"sampler:probabilistic", "target_service:serv1"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:no_priority"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:error"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:priority"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricsRareHits, int64(0), nil, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricsRareMisses, int64(0), nil, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricsRareShrinks, float64(0), nil, gomock.Any()).Times(1)
					},
				},
			},
		},
		"probabilistic-prio-keep-0": {
			agentConfig: agentConfig{noPrioritySampled: false, rareSamplerDisabled: true, probabilisticSampler: true, probabilisticSamplerSamplingPercentage: 0},
			testCases: []samplingTestCase{
				{
					trace:       generateProcessedTrace(sampler.PriorityUserKeep, false),
					wantSampled: false,
					expectStatsd: func(statsdClient *mockStatsd.MockClientInterface) {
						statsdClient.EXPECT().Count(sampler.MetricSamplerKept, gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
						statsdClient.EXPECT().Count(sampler.MetricSamplerSeen, int64(1), []string{"sampler:probabilistic", "target_service:serv1"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:no_priority"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:error"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:priority"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricsRareHits, int64(0), nil, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricsRareMisses, int64(0), nil, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricsRareShrinks, float64(0), nil, gomock.Any()).Times(1)
					},
				},
			},
		},
		"probabilistic-rare-100": {
			agentConfig: agentConfig{noPrioritySampled: false, rareSamplerDisabled: false, probabilisticSampler: true, probabilisticSamplerSamplingPercentage: 100},
			testCases: []samplingTestCase{
				{
					trace:       generateProcessedTrace(sampler.PriorityNone, false),
					wantSampled: true,
					expectStatsd: func(statsdClient *mockStatsd.MockClientInterface) {
						statsdClient.EXPECT().Count(sampler.MetricSamplerKept, int64(1), []string{"sampler:rare", "target_service:serv1", "target_env:test-env"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricSamplerSeen, int64(1), []string{"sampler:rare", "target_service:serv1", "target_env:test-env"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:no_priority"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:error"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:priority"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricsRareHits, int64(1), nil, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricsRareMisses, int64(0), nil, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricsRareShrinks, float64(0), nil, gomock.Any()).Times(1)
					},
				},
			},
		},
		"probabilistic-rare-0": {
			agentConfig: agentConfig{noPrioritySampled: false, rareSamplerDisabled: false, probabilisticSampler: true, probabilisticSamplerSamplingPercentage: 0},
			testCases: []samplingTestCase{
				{
					trace:       generateProcessedTrace(sampler.PriorityNone, false),
					wantSampled: true,
					expectStatsd: func(statsdClient *mockStatsd.MockClientInterface) {
						statsdClient.EXPECT().Count(sampler.MetricSamplerKept, int64(1), []string{"sampler:rare", "target_service:serv1", "target_env:test-env"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricSamplerSeen, int64(1), []string{"sampler:rare", "target_service:serv1", "target_env:test-env"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:no_priority"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:error"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:priority"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricsRareHits, int64(1), nil, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricsRareMisses, int64(0), nil, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricsRareShrinks, float64(0), nil, gomock.Any()).Times(1)
					},
				},
			},
		},
		"probabilistic-rare-prio-0": {
			agentConfig: agentConfig{noPrioritySampled: false, rareSamplerDisabled: false, probabilisticSampler: true, probabilisticSamplerSamplingPercentage: 0},
			testCases: []samplingTestCase{
				{
					trace:       generateProcessedTrace(sampler.PriorityUserKeep, false),
					wantSampled: true,
					expectStatsd: func(statsdClient *mockStatsd.MockClientInterface) {
						statsdClient.EXPECT().Count(sampler.MetricSamplerKept, int64(1), []string{"sampler:rare", "target_service:serv1", "target_env:test-env"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricSamplerSeen, int64(1), []string{"sampler:rare", "target_service:serv1", "target_env:test-env"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:no_priority"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:error"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:priority"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricsRareHits, int64(1), nil, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricsRareMisses, int64(0), nil, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricsRareShrinks, float64(0), nil, gomock.Any()).Times(1)
					},
				},
			},
		},
		"probabilistic-error-100": {
			agentConfig: agentConfig{noPrioritySampled: false, rareSamplerDisabled: true, probabilisticSampler: true, errorsSampled: true, probabilisticSamplerSamplingPercentage: 100},
			testCases: []samplingTestCase{
				{
					trace:         generateProcessedTrace(sampler.PriorityAutoDrop, true),
					wantSampled:   true,
					wantProbMarks: true,
					expectStatsd: func(statsdClient *mockStatsd.MockClientInterface) {
						statsdClient.EXPECT().Count(sampler.MetricSamplerKept, int64(1), []string{"sampler:probabilistic", "target_service:serv1"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricSamplerSeen, int64(1), []string{"sampler:probabilistic", "target_service:serv1"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:no_priority"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:error"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:priority"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricsRareHits, int64(0), nil, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricsRareMisses, int64(0), nil, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricsRareShrinks, float64(0), nil, gomock.Any()).Times(1)
					},
				},
			},
		},
		"probabilistic-error-0": {
			agentConfig: agentConfig{noPrioritySampled: false, rareSamplerDisabled: true, probabilisticSampler: true, errorsSampled: true, probabilisticSamplerSamplingPercentage: 0},
			testCases: []samplingTestCase{
				{
					trace:       generateProcessedTrace(sampler.PriorityAutoDrop, true),
					wantSampled: true,
					expectStatsd: func(statsdClient *mockStatsd.MockClientInterface) {
						statsdClient.EXPECT().Count(sampler.MetricSamplerKept, int64(1), []string{"sampler:error", "target_service:serv1", "target_env:test-env"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricSamplerSeen, int64(1), []string{"sampler:error", "target_service:serv1", "target_env:test-env"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:no_priority"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:error"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:priority"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricsRareHits, int64(0), nil, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricsRareMisses, int64(0), nil, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricsRareShrinks, float64(0), nil, gomock.Any()).Times(1)
					},
				},
			},
		},
		// With the probabilistic sampler enabled, rare, probabilistic and errors samplers form a "first
		// one that keeps wins" chain: the errors sampler (dropping everything here) must not veto a
		// trace the rare or probabilistic sampler kept.
		"probabilistic-error-100-errors-unsampled": {
			agentConfig: agentConfig{rareSamplerDisabled: true, probabilisticSampler: true, probabilisticSamplerSamplingPercentage: 100},
			testCases: []samplingTestCase{
				{
					trace:         generateProcessedTrace(sampler.PriorityAutoDrop, true),
					wantSampled:   true,
					wantProbMarks: true,
					expectStatsd: func(statsdClient *mockStatsd.MockClientInterface) {
						statsdClient.EXPECT().Count(sampler.MetricSamplerKept, int64(1), []string{"sampler:probabilistic", "target_service:serv1"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricSamplerSeen, int64(1), []string{"sampler:probabilistic", "target_service:serv1"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:no_priority"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:error"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:priority"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricsRareHits, int64(0), nil, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricsRareMisses, int64(0), nil, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricsRareShrinks, float64(0), nil, gomock.Any()).Times(1)
					},
				},
			},
		},
		// The rare sampler keeps the trace first, so the probabilistic sampler does not run.
		"probabilistic-rare-error-100-errors-unsampled": {
			agentConfig: agentConfig{probabilisticSampler: true, probabilisticSamplerSamplingPercentage: 100},
			testCases: []samplingTestCase{
				{
					trace:       generateProcessedTrace(sampler.PriorityAutoDrop, true),
					wantSampled: true,
					expectStatsd: func(statsdClient *mockStatsd.MockClientInterface) {
						statsdClient.EXPECT().Count(sampler.MetricSamplerKept, int64(1), []string{"sampler:rare", "target_service:serv1", "target_env:test-env"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricSamplerSeen, int64(1), []string{"sampler:rare", "target_service:serv1", "target_env:test-env"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:no_priority"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:error"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:priority"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricsRareHits, int64(1), nil, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricsRareMisses, int64(0), nil, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricsRareShrinks, float64(0), nil, gomock.Any()).Times(1)
					},
				},
			},
		},
		"probabilistic-error-0-errors-unsampled": {
			agentConfig: agentConfig{rareSamplerDisabled: true, probabilisticSampler: true, probabilisticSamplerSamplingPercentage: 0},
			testCases: []samplingTestCase{
				{
					trace:       generateProcessedTrace(sampler.PriorityAutoDrop, true),
					wantSampled: false,
					expectStatsd: func(statsdClient *mockStatsd.MockClientInterface) {
						statsdClient.EXPECT().Count(sampler.MetricSamplerKept, gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
						statsdClient.EXPECT().Count(sampler.MetricSamplerSeen, int64(1), []string{"sampler:error", "target_service:serv1", "target_env:test-env"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:no_priority"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:error"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:priority"}, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricsRareHits, int64(0), nil, gomock.Any()).Times(1)
						statsdClient.EXPECT().Count(sampler.MetricsRareMisses, int64(0), nil, gomock.Any()).Times(1)
						statsdClient.EXPECT().Gauge(sampler.MetricsRareShrinks, float64(0), nil, gomock.Any()).Times(1)
					},
				},
			},
		},
	} {
		for _, pipeline := range []string{"legacy", "v1"} {
			t.Run(name+"/"+pipeline, func(t *testing.T) {
				ctrl := gomock.NewController(t)
				defer ctrl.Finish()
				statsdClient := mockStatsd.NewMockClientInterface(ctrl)
				a := configureAgent(tt.agentConfig, statsdClient)
				for _, tc := range tt.testCases {
					var sampled, probMarks bool
					if pipeline == "legacy" {
						sampled, _ = a.traceSampling(time.Now(), &info.TagStats{}, &tc.trace.legacy)
						probMarks = traceChunkContainsProbabilitySampling(tc.trace.legacy.TraceChunk)
					} else {
						sampled, _ = a.traceSamplingV1(time.Now(), &info.TagStats{}, &tc.trace.v1)
						probMarks = traceChunkContainsProbabilitySamplingV1(tc.trace.v1.TraceChunk)
					}
					assert.EqualValues(t, tc.wantSampled, sampled)
					assert.Equal(t, tc.wantProbMarks, probMarks)
					require.NotNil(t, tc.expectStatsd)
					tc.expectStatsd(statsdClient)
					a.SamplerMetrics.Report()
				}
			})
		}
	}
}

func TestProbSamplerSetsChunkPriority(t *testing.T) {
	now := time.Now()
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	statsd := mockStatsd.NewMockClientInterface(ctrl)
	cfg := &config.AgentConfig{TargetTPS: 5, ErrorTPS: 1000, Features: make(map[string]struct{}), ProbabilisticSamplerEnabled: true, ProbabilisticSamplerSamplingPercentage: 100}
	root := &pb.Span{
		Service:  "serv1",
		Start:    now.UnixNano(),
		Duration: (100 * time.Millisecond).Nanoseconds(),
		Metrics:  map[string]float64{"_top_level": 1},
		Meta:     map[string]string{},
	}
	chunk := testutil.TraceChunkWithSpan(root)
	pt := traceutil.ProcessedTrace{TraceChunk: chunk, Root: root}
	pt.TraceChunk.Priority = int32(-128)

	a := &Agent{
		NoPrioritySampler:    sampler.NewNoPrioritySampler(cfg),
		ErrorsSampler:        sampler.NewErrorsSampler(cfg),
		PrioritySampler:      sampler.NewPrioritySampler(cfg, &sampler.DynamicConfig{}),
		RareSampler:          sampler.NewRareSampler(config.New()),
		ProbabilisticSampler: sampler.NewProbabilisticSampler(cfg),
		EventProcessor:       newEventProcessor(cfg, statsd),
		SamplerMetrics:       sampler.NewMetrics(statsd),
		conf:                 cfg,
	}

	keep, _ := a.traceSampling(now, info.NewReceiverStats(true).GetTagStats(info.Tags{}), &pt)
	assert.True(t, keep)
	// In order to ensure intake keeps this chunk we must override whatever priority was previously set on this chunk
	// This is especially an issue for incoming OTLP spans where the chunk priority may have the "unset" value of -128
	assert.Equal(t, int32(1), pt.TraceChunk.Priority)
}

func TestSampleTrace(t *testing.T) {
	now := time.Now()
	cfg := &config.AgentConfig{TargetTPS: 5, ErrorTPS: 1000, Features: make(map[string]struct{})}
	genSpan := func(decisionMaker string, priority sampler.SamplingPriority, err int32) traceutil.ProcessedTrace {
		root := &pb.Span{
			Service:  "serv1",
			Start:    now.UnixNano(),
			Duration: (100 * time.Millisecond).Nanoseconds(),
			Metrics:  map[string]float64{"_top_level": 1},
			Error:    err, // If 1, the Error Sampler will keep the trace, if 0, it will not be sampled
			Meta:     map[string]string{},
		}
		chunk := testutil.TraceChunkWithSpan(root)
		if decisionMaker != "" {
			chunk.Tags["_dd.p.dm"] = decisionMaker
			chunk.GetSpans()[0].Meta["_dd.p.dm"] = decisionMaker
		}
		pt := traceutil.ProcessedTrace{TraceChunk: chunk, Root: root}
		pt.TraceChunk.Priority = int32(priority)
		return pt
	}
	tests := map[string]struct {
		trace                   traceutil.ProcessedTrace
		keep                    bool
		keepWithFeature         bool
		expectStatsd            func(statsdClient *mockStatsd.MockClientInterface)
		expectStatsdWithFeature func(statsdClient *mockStatsd.MockClientInterface)
	}{
		"userdrop-error-no-dm-sampled": {
			trace:           genSpan("", sampler.PriorityUserDrop, 1),
			keep:            false,
			keepWithFeature: true,
			expectStatsd: func(statsdClient *mockStatsd.MockClientInterface) {
				statsdClient.EXPECT().Count(sampler.MetricSamplerKept, gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
				statsdClient.EXPECT().Count(sampler.MetricSamplerSeen, int64(1), []string{"sampler:priority", "sampling_priority:manual_drop", "target_service:serv1"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:no_priority"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:error"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:priority"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Count(sampler.MetricsRareHits, int64(0), nil, gomock.Any()).Times(1)
				statsdClient.EXPECT().Count(sampler.MetricsRareMisses, int64(0), nil, gomock.Any()).Times(1)
				statsdClient.EXPECT().Gauge(sampler.MetricsRareShrinks, float64(0), nil, gomock.Any()).Times(1)
			},
			expectStatsdWithFeature: func(statsdClient *mockStatsd.MockClientInterface) {
				statsdClient.EXPECT().Count(sampler.MetricSamplerKept, int64(1), []string{"sampler:error", "target_service:serv1"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Count(sampler.MetricSamplerSeen, int64(1), []string{"sampler:error", "target_service:serv1"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:no_priority"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(1), []string{"sampler:error"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:priority"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Count(sampler.MetricsRareHits, int64(0), nil, gomock.Any()).Times(1)
				statsdClient.EXPECT().Count(sampler.MetricsRareMisses, int64(0), nil, gomock.Any()).Times(1)
				statsdClient.EXPECT().Gauge(sampler.MetricsRareShrinks, float64(0), nil, gomock.Any()).Times(1)
			},
		},
		"userdrop-error-manual-dm-unsampled": {
			trace:           genSpan("-4", sampler.PriorityUserDrop, 1),
			keep:            false,
			keepWithFeature: false,
			expectStatsd: func(statsdClient *mockStatsd.MockClientInterface) {
				statsdClient.EXPECT().Count(sampler.MetricSamplerKept, gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
				statsdClient.EXPECT().Count(sampler.MetricSamplerSeen, int64(1), []string{"sampler:priority", "sampling_priority:manual_drop", "target_service:serv1"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:no_priority"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:error"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:priority"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Count(sampler.MetricsRareHits, int64(0), nil, gomock.Any()).Times(1)
				statsdClient.EXPECT().Count(sampler.MetricsRareMisses, int64(0), nil, gomock.Any()).Times(1)
				statsdClient.EXPECT().Gauge(sampler.MetricsRareShrinks, float64(0), nil, gomock.Any()).Times(1)
			},
			expectStatsdWithFeature: func(statsdClient *mockStatsd.MockClientInterface) {
				statsdClient.EXPECT().Count(sampler.MetricSamplerKept, gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
				statsdClient.EXPECT().Count(sampler.MetricSamplerSeen, int64(1), []string{"sampler:priority", "sampling_priority:manual_drop", "target_service:serv1"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:no_priority"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:error"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:priority"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Count(sampler.MetricsRareHits, int64(0), nil, gomock.Any()).Times(1)
				statsdClient.EXPECT().Count(sampler.MetricsRareMisses, int64(0), nil, gomock.Any()).Times(1)
				statsdClient.EXPECT().Gauge(sampler.MetricsRareShrinks, float64(0), nil, gomock.Any()).Times(1)
			},
		},
		"userdrop-error-agent-dm-sampled": {
			trace:           genSpan("-1", sampler.PriorityUserDrop, 1),
			keep:            false,
			keepWithFeature: true,
			expectStatsd: func(statsdClient *mockStatsd.MockClientInterface) {
				statsdClient.EXPECT().Count(sampler.MetricSamplerKept, gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
				statsdClient.EXPECT().Count(sampler.MetricSamplerSeen, int64(1), []string{"sampler:priority", "sampling_priority:manual_drop", "target_service:serv1"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:no_priority"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:error"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:priority"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Count(sampler.MetricsRareHits, int64(0), nil, gomock.Any()).Times(1)
				statsdClient.EXPECT().Count(sampler.MetricsRareMisses, int64(0), nil, gomock.Any()).Times(1)
				statsdClient.EXPECT().Gauge(sampler.MetricsRareShrinks, float64(0), nil, gomock.Any()).Times(1)
			},
			expectStatsdWithFeature: func(statsdClient *mockStatsd.MockClientInterface) {
				statsdClient.EXPECT().Count(sampler.MetricSamplerKept, int64(1), []string{"sampler:error", "target_service:serv1"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Count(sampler.MetricSamplerSeen, int64(1), []string{"sampler:error", "target_service:serv1"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:no_priority"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(1), []string{"sampler:error"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:priority"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Count(sampler.MetricsRareHits, int64(0), nil, gomock.Any()).Times(1)
				statsdClient.EXPECT().Count(sampler.MetricsRareMisses, int64(0), nil, gomock.Any()).Times(1)
				statsdClient.EXPECT().Gauge(sampler.MetricsRareShrinks, float64(0), nil, gomock.Any()).Times(1)
			},
		},
		"userkeep-error-no-dm-sampled": {
			trace:           genSpan("", sampler.PriorityUserKeep, 1),
			keep:            true,
			keepWithFeature: true,
			expectStatsd: func(statsdClient *mockStatsd.MockClientInterface) {
				statsdClient.EXPECT().Count(sampler.MetricSamplerKept, int64(1), []string{"sampler:priority", "sampling_priority:manual_keep", "target_service:serv1"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Count(sampler.MetricSamplerSeen, int64(1), []string{"sampler:priority", "sampling_priority:manual_keep", "target_service:serv1"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:no_priority"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:error"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:priority"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Count(sampler.MetricsRareHits, int64(0), nil, gomock.Any()).Times(1)
				statsdClient.EXPECT().Count(sampler.MetricsRareMisses, int64(0), nil, gomock.Any()).Times(1)
				statsdClient.EXPECT().Gauge(sampler.MetricsRareShrinks, float64(0), nil, gomock.Any()).Times(1)
			},
			expectStatsdWithFeature: func(statsdClient *mockStatsd.MockClientInterface) {
				statsdClient.EXPECT().Count(sampler.MetricSamplerKept, int64(1), []string{"sampler:priority", "sampling_priority:manual_keep", "target_service:serv1"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Count(sampler.MetricSamplerSeen, int64(1), []string{"sampler:priority", "sampling_priority:manual_keep", "target_service:serv1"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:no_priority"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:error"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:priority"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Count(sampler.MetricsRareHits, int64(0), nil, gomock.Any()).Times(1)
				statsdClient.EXPECT().Count(sampler.MetricsRareMisses, int64(0), nil, gomock.Any()).Times(1)
				statsdClient.EXPECT().Gauge(sampler.MetricsRareShrinks, float64(0), nil, gomock.Any()).Times(1)
			},
		},
		"userkeep-error-agent-dm-sampled": {
			trace:           genSpan("-1", sampler.PriorityUserKeep, 1),
			keep:            true,
			keepWithFeature: true,
			expectStatsd: func(statsdClient *mockStatsd.MockClientInterface) {
				statsdClient.EXPECT().Count(sampler.MetricSamplerKept, int64(1), []string{"sampler:priority", "sampling_priority:manual_keep", "target_service:serv1"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Count(sampler.MetricSamplerSeen, int64(1), []string{"sampler:priority", "sampling_priority:manual_keep", "target_service:serv1"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:no_priority"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:error"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:priority"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Count(sampler.MetricsRareHits, int64(0), nil, gomock.Any()).Times(1)
				statsdClient.EXPECT().Count(sampler.MetricsRareMisses, int64(0), nil, gomock.Any()).Times(1)
				statsdClient.EXPECT().Gauge(sampler.MetricsRareShrinks, float64(0), nil, gomock.Any()).Times(1)
			},
			expectStatsdWithFeature: func(statsdClient *mockStatsd.MockClientInterface) {
				statsdClient.EXPECT().Count(sampler.MetricSamplerKept, int64(1), []string{"sampler:priority", "sampling_priority:manual_keep", "target_service:serv1"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Count(sampler.MetricSamplerSeen, int64(1), []string{"sampler:priority", "sampling_priority:manual_keep", "target_service:serv1"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:no_priority"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:error"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:priority"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Count(sampler.MetricsRareHits, int64(0), nil, gomock.Any()).Times(1)
				statsdClient.EXPECT().Count(sampler.MetricsRareMisses, int64(0), nil, gomock.Any()).Times(1)
				statsdClient.EXPECT().Gauge(sampler.MetricsRareShrinks, float64(0), nil, gomock.Any()).Times(1)
			},
		},
		"autodrop-error-sampled": {
			trace:           genSpan("", sampler.PriorityAutoDrop, 1),
			keep:            true,
			keepWithFeature: true,
			expectStatsd: func(statsdClient *mockStatsd.MockClientInterface) {
				statsdClient.EXPECT().Count(sampler.MetricSamplerKept, int64(1), []string{"sampler:error", "target_service:serv1"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Count(sampler.MetricSamplerSeen, int64(1), []string{"sampler:error", "target_service:serv1"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:no_priority"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(1), []string{"sampler:error"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(1), []string{"sampler:priority"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Count(sampler.MetricsRareHits, int64(0), nil, gomock.Any()).Times(1)
				statsdClient.EXPECT().Count(sampler.MetricsRareMisses, int64(0), nil, gomock.Any()).Times(1)
				statsdClient.EXPECT().Gauge(sampler.MetricsRareShrinks, float64(0), nil, gomock.Any()).Times(1)
			},
			expectStatsdWithFeature: func(statsdClient *mockStatsd.MockClientInterface) {
				statsdClient.EXPECT().Count(sampler.MetricSamplerKept, int64(1), []string{"sampler:error", "target_service:serv1"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Count(sampler.MetricSamplerSeen, int64(1), []string{"sampler:error", "target_service:serv1"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:no_priority"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(1), []string{"sampler:error"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(1), []string{"sampler:priority"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Count(sampler.MetricsRareHits, int64(0), nil, gomock.Any()).Times(1)
				statsdClient.EXPECT().Count(sampler.MetricsRareMisses, int64(0), nil, gomock.Any()).Times(1)
				statsdClient.EXPECT().Gauge(sampler.MetricsRareShrinks, float64(0), nil, gomock.Any()).Times(1)
			},
		},
		"autodrop-not-sampled": {
			trace:           genSpan("", sampler.PriorityAutoDrop, 0),
			keep:            false,
			keepWithFeature: false,
			expectStatsd: func(statsdClient *mockStatsd.MockClientInterface) {
				statsdClient.EXPECT().Count(sampler.MetricSamplerKept, gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
				statsdClient.EXPECT().Count(sampler.MetricSamplerSeen, int64(1), []string{"sampler:priority", "sampling_priority:auto_drop", "target_service:serv1"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:no_priority"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:error"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(1), []string{"sampler:priority"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Count(sampler.MetricsRareHits, int64(0), nil, gomock.Any()).Times(1)
				statsdClient.EXPECT().Count(sampler.MetricsRareMisses, int64(0), nil, gomock.Any()).Times(1)
				statsdClient.EXPECT().Gauge(sampler.MetricsRareShrinks, float64(0), nil, gomock.Any()).Times(1)
			},
			expectStatsdWithFeature: func(statsdClient *mockStatsd.MockClientInterface) {
				statsdClient.EXPECT().Count(sampler.MetricSamplerKept, gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
				statsdClient.EXPECT().Count(sampler.MetricSamplerSeen, int64(1), []string{"sampler:priority", "sampling_priority:auto_drop", "target_service:serv1"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:no_priority"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:error"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(1), []string{"sampler:priority"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Count(sampler.MetricsRareHits, int64(0), nil, gomock.Any()).Times(1)
				statsdClient.EXPECT().Count(sampler.MetricsRareMisses, int64(0), nil, gomock.Any()).Times(1)
				statsdClient.EXPECT().Gauge(sampler.MetricsRareShrinks, float64(0), nil, gomock.Any()).Times(1)
			},
		},
		"autokeep-dm-sampled": {
			trace:           genSpan("-9", sampler.PriorityAutoKeep, 0),
			keep:            true,
			keepWithFeature: true,
			expectStatsd: func(statsdClient *mockStatsd.MockClientInterface) {
				statsdClient.EXPECT().Count(sampler.MetricSamplerKept, int64(1), []string{"sampler:probabilistic", "target_service:serv1"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Count(sampler.MetricSamplerSeen, int64(1), []string{"sampler:probabilistic", "target_service:serv1"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:no_priority"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:error"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(1), []string{"sampler:priority"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Count(sampler.MetricsRareHits, int64(0), nil, gomock.Any()).Times(1)
				statsdClient.EXPECT().Count(sampler.MetricsRareMisses, int64(0), nil, gomock.Any()).Times(1)
				statsdClient.EXPECT().Gauge(sampler.MetricsRareShrinks, float64(0), nil, gomock.Any()).Times(1)
			},
			expectStatsdWithFeature: func(statsdClient *mockStatsd.MockClientInterface) {
				statsdClient.EXPECT().Count(sampler.MetricSamplerKept, int64(1), []string{"sampler:probabilistic", "target_service:serv1"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Count(sampler.MetricSamplerSeen, int64(1), []string{"sampler:probabilistic", "target_service:serv1"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:no_priority"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(0), []string{"sampler:error"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Gauge(sampler.MetricSamplerSize, float64(1), []string{"sampler:priority"}, gomock.Any()).Times(1)
				statsdClient.EXPECT().Count(sampler.MetricsRareHits, int64(0), nil, gomock.Any()).Times(1)
				statsdClient.EXPECT().Count(sampler.MetricsRareMisses, int64(0), nil, gomock.Any()).Times(1)
				statsdClient.EXPECT().Gauge(sampler.MetricsRareShrinks, float64(0), nil, gomock.Any()).Times(1)
			},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()
			statsd := mockStatsd.NewMockClientInterface(ctrl)
			metrics := sampler.NewMetrics(statsd)
			a := &Agent{
				NoPrioritySampler: sampler.NewNoPrioritySampler(cfg),
				ErrorsSampler:     sampler.NewErrorsSampler(cfg),
				PrioritySampler:   sampler.NewPrioritySampler(cfg, &sampler.DynamicConfig{}),
				RareSampler:       sampler.NewRareSampler(config.New()),
				EventProcessor:    newEventProcessor(cfg, statsd),
				SamplerMetrics:    metrics,
				conf:              cfg,
			}
			a.SamplerMetrics.Add(a.NoPrioritySampler, a.ErrorsSampler, a.PrioritySampler, a.RareSampler)
			tt.expectStatsd(statsd)
			keep, _ := a.traceSampling(now, info.NewReceiverStats(true).GetTagStats(info.Tags{}), &tt.trace)
			metrics.Report()
			assert.Equal(t, tt.keep, keep)
			assert.Equal(t, !tt.keep, tt.trace.TraceChunk.DroppedTrace)
			cfg.Features["error_rare_sample_tracer_drop"] = struct{}{}
			defer delete(cfg.Features, "error_rare_sample_tracer_drop")
			tt.expectStatsdWithFeature(statsd)
			keep, _ = a.traceSampling(now, info.NewReceiverStats(true).GetTagStats(info.Tags{}), &tt.trace)
			metrics.Report()
			assert.Equal(t, tt.keepWithFeature, keep)
			assert.Equal(t, !tt.keepWithFeature, tt.trace.TraceChunk.DroppedTrace)
		})
	}
}

func TestSample(t *testing.T) {
	now := time.Now()
	cfg := &config.AgentConfig{TargetTPS: 5, ErrorTPS: 1000, Features: make(map[string]struct{})}
	genSpan := func(decisionMaker string, priority sampler.SamplingPriority, err int32, exceptionInSpanEvent bool) traceutil.ProcessedTrace {
		root := &pb.Span{
			Service:  "serv1",
			Start:    now.UnixNano(),
			Duration: (100 * time.Millisecond).Nanoseconds(),
			Metrics:  map[string]float64{"_top_level": 1},
			Error:    err, // If 1, the Error Sampler will keep the trace, if 0, it will not be sampled
			Meta:     map[string]string{},
		}
		if exceptionInSpanEvent {
			root.Meta["_dd.span_events.has_exception"] = "true" // the Error Sampler will keep the trace
		}
		chunk := testutil.TraceChunkWithSpan(root)
		if decisionMaker != "" {
			chunk.Tags["_dd.p.dm"] = decisionMaker
			chunk.GetSpans()[0].Meta["_dd.p.dm"] = decisionMaker
		}
		pt := traceutil.ProcessedTrace{TraceChunk: chunk, Root: root}
		pt.TraceChunk.Priority = int32(priority)
		return pt
	}
	statsd := &statsd.NoOpClient{}
	tests := map[string]struct {
		trace           traceutil.ProcessedTrace
		etsEnabled      bool
		keep            bool
		keepWithFeature bool
	}{
		"userdrop-error-manual-dm-unsampled": {
			trace:           genSpan("-4", sampler.PriorityUserDrop, 1, false),
			keep:            false,
			keepWithFeature: false,
		},
		"userkeep-error-no-dm-sampled": {
			trace:           genSpan("", sampler.PriorityUserKeep, 1, false),
			keep:            true,
			keepWithFeature: true,
		},
		"userkeep-error-agent-dm-sampled": {
			trace:           genSpan("-1", sampler.PriorityUserKeep, 1, false),
			keep:            true,
			keepWithFeature: true,
		},
		"autodrop-error-sampled": {
			trace:           genSpan("", sampler.PriorityAutoDrop, 1, false),
			keep:            true,
			keepWithFeature: true,
		},
		"autodrop-not-sampled": {
			trace:           genSpan("", sampler.PriorityAutoDrop, 0, false),
			keep:            false,
			keepWithFeature: false,
		},
		"ets-userdrop-error-manual-dm-unsampled": {
			trace:           genSpan("-4", sampler.PriorityUserDrop, 1, false),
			etsEnabled:      true,
			keep:            true,
			keepWithFeature: true,
		},
		"ets-userdrop-errorspanevent-manual-dm-unsampled": {
			trace:           genSpan("-4", sampler.PriorityUserDrop, 1, false),
			etsEnabled:      true,
			keep:            true,
			keepWithFeature: true,
		},
		"ets-userdrop-manual-dm-unsampled": {
			trace:           genSpan("-4", sampler.PriorityUserDrop, 0, false),
			etsEnabled:      true,
			keep:            false,
			keepWithFeature: false,
		},
		"ets-userkeep-error-no-dm-sampled": {
			trace:           genSpan("", sampler.PriorityUserKeep, 1, false),
			etsEnabled:      true,
			keep:            true,
			keepWithFeature: true,
		},
		"ets-userkeep-error-agent-dm-sampled": {
			trace:           genSpan("-1", sampler.PriorityUserKeep, 1, false),
			etsEnabled:      true,
			keep:            true,
			keepWithFeature: true,
		},
		"ets-autodrop-error-sampled": {
			trace:           genSpan("", sampler.PriorityAutoDrop, 1, false),
			etsEnabled:      true,
			keep:            true,
			keepWithFeature: true,
		},
		"ets-autodrop-errorspanevent-sampled": {
			trace:           genSpan("", sampler.PriorityAutoDrop, 0, true),
			etsEnabled:      true,
			keep:            true,
			keepWithFeature: true,
		},
		"ets-autodrop-not-sampled": {
			trace:           genSpan("", sampler.PriorityAutoDrop, 0, false),
			etsEnabled:      true,
			keep:            false,
			keepWithFeature: false,
		},
	}
	for name, tt := range tests {
		cfg.ErrorTrackingStandalone = tt.etsEnabled
		a := &Agent{
			NoPrioritySampler: sampler.NewNoPrioritySampler(cfg),
			ErrorsSampler:     sampler.NewErrorsSampler(cfg),
			PrioritySampler:   sampler.NewPrioritySampler(cfg, &sampler.DynamicConfig{}),
			RareSampler:       sampler.NewRareSampler(config.New()),
			EventProcessor:    newEventProcessor(cfg, statsd),
			SamplerMetrics:    sampler.NewMetrics(statsd),
			conf:              cfg,
		}
		t.Run(name, func(t *testing.T) {
			keep, _ := a.sample(now, info.NewReceiverStats(true).GetTagStats(info.Tags{}), &tt.trace)
			assert.Equal(t, tt.keep, keep)
			assert.Equal(t, !tt.keep, tt.trace.TraceChunk.DroppedTrace)
			cfg.Features["error_rare_sample_tracer_drop"] = struct{}{}
			defer delete(cfg.Features, "error_rare_sample_tracer_drop")
			keep, _ = a.sample(now, info.NewReceiverStats(true).GetTagStats(info.Tags{}), &tt.trace)
			assert.Equal(t, tt.keepWithFeature, keep)
			assert.Equal(t, !tt.keepWithFeature, tt.trace.TraceChunk.DroppedTrace)
		})
	}
}

func TestSampleManualUserDropNoAnalyticsEvents(t *testing.T) {
	// This test exists to confirm previous behavior where we did not extract nor tag analytics events on
	// user manual drop traces
	now := time.Now()
	cfg := &config.AgentConfig{TargetTPS: 5, ErrorTPS: 1000, Features: make(map[string]struct{}), MaxEPS: 1000}
	root := &pb.Span{
		Service:  "serv1",
		Start:    now.UnixNano(),
		Duration: (100 * time.Millisecond).Nanoseconds(),
		Metrics:  map[string]float64{"_top_level": 1, "_dd1.sr.eausr": 1},
		Error:    0, // If 1, the Error Sampler will keep the trace, if 0, it will not be sampled
		Meta:     map[string]string{},
	}
	pt := traceutil.ProcessedTrace{TraceChunk: testutil.TraceChunkWithSpan(root), Root: root}
	pt.TraceChunk.Priority = -1
	statsd := &statsd.NoOpClient{}
	a := &Agent{
		NoPrioritySampler: sampler.NewNoPrioritySampler(cfg),
		ErrorsSampler:     sampler.NewErrorsSampler(cfg),
		PrioritySampler:   sampler.NewPrioritySampler(cfg, &sampler.DynamicConfig{}),
		RareSampler:       sampler.NewRareSampler(config.New()),
		EventProcessor:    newEventProcessor(cfg, statsd),
		SamplerMetrics:    sampler.NewMetrics(statsd),
		conf:              cfg,
	}
	keep, _ := a.sample(now, info.NewReceiverStats(true).GetTagStats(info.Tags{}), &pt)
	assert.False(t, keep)
	assert.Empty(t, pt.Root.Metrics["_dd.analyzed"])
}

func TestPartialSamplingFree(t *testing.T) {
	cfg := &config.AgentConfig{RareSamplerEnabled: false, BucketInterval: 10 * time.Second}
	dynConf := sampler.NewDynamicConfig()
	in := make(chan *api.Payload, 1000)
	statsd := &statsd.NoOpClient{}
	agnt := &Agent{
		Concentrator:      &mockConcentrator{},
		Blacklister:       filters.NewBlacklister(cfg.Ignore["resource"]),
		Replacer:          filters.NewReplacer(cfg.ReplaceTags),
		NoPrioritySampler: sampler.NewNoPrioritySampler(cfg),
		ErrorsSampler:     sampler.NewErrorsSampler(cfg),
		PrioritySampler:   sampler.NewPrioritySampler(cfg, &sampler.DynamicConfig{}),
		EventProcessor:    newEventProcessor(cfg, statsd),
		RareSampler:       sampler.NewRareSampler(config.New()),
		SamplerMetrics:    sampler.NewMetrics(statsd),
		TraceWriter:       &mockTraceWriter{},
		conf:              cfg,
		Timing:            &timing.NoopReporter{},
	}
	agnt.Receiver = api.NewHTTPReceiver(cfg, dynConf, in, nil, agnt, telemetry.NewNoopCollector(), statsd, &timing.NoopReporter{})
	now := time.Now()
	smallKeptSpan := &pb.Span{
		TraceID:  1,
		SpanID:   1,
		Service:  "s",
		Name:     "n",
		Resource: "aaaa",
		Type:     "web",
		Start:    now.Add(-time.Second).UnixNano(),
		Duration: (500 * time.Millisecond).Nanoseconds(),
		Metrics:  map[string]float64{"_sampling_priority_v1": 1.0},
	}

	tracerPayload := testutil.TracerPayloadWithChunk(testutil.TraceChunkWithSpan(smallKeptSpan))

	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	assert.Less(t, m.HeapInuse, uint64(50*1e6))

	droppedSpan := &pb.Span{
		TraceID:  1,
		SpanID:   1,
		Service:  "s",
		Name:     "n",
		Resource: "bbb",
		Type:     "web",
		Start:    now.Add(-time.Second).UnixNano(),
		Duration: (500 * time.Millisecond).Nanoseconds(),
		Metrics:  map[string]float64{"_sampling_priority_v1": 0.0},
		Meta:     map[string]string{},
	}
	for i := range int(5 * 1e3) {
		droppedSpan.Meta[strconv.Itoa(i)] = strings.Repeat("0123456789", 1e3)
	}
	bigChunk := testutil.TraceChunkWithSpan(droppedSpan)
	bigChunk.Origin = strings.Repeat("0123456789", 50*1e6)
	tracerPayload.Chunks = append(tracerPayload.Chunks, bigChunk)
	runtime.GC()
	runtime.ReadMemStats(&m)
	assert.Greater(t, m.HeapInuse, uint64(50*1e6))
	agnt.Process(&api.Payload{
		TracerPayload: tracerPayload,
		Source:        info.NewReceiverStats(true).GetTagStats(info.Tags{}),
	})
	runtime.GC()
	runtime.ReadMemStats(&m)
	assert.Greater(t, m.HeapInuse, uint64(50*1e6))

	agnt.Concentrator.(*mockConcentrator).Reset()
	// big chunk should be cleaned as unsampled and passed through stats
	runtime.GC()
	runtime.ReadMemStats(&m)
	assert.Less(t, m.HeapInuse, uint64(50*1e6))

	assert.Len(t, agnt.TraceWriter.(*mockTraceWriter).payloads, 1)
}

func TestEventProcessorFromConf(t *testing.T) {
	if _, ok := os.LookupEnv("INTEGRATION"); !ok {
		t.Skip("set INTEGRATION environment variable to run")
	}
	if testing.Short() {
		return
	}
	testMaxEPS := 100.
	rateByServiceAndName := map[string]map[string]float64{
		"serviceA": {
			"opA": 0,
			"opC": 1,
		},
		"serviceB": {
			"opB": 0.5,
		},
	}
	rateByService := map[string]float64{
		"serviceA": 1,
		"serviceC": 0.5,
		"serviceD": 1,
	}

	for _, testCase := range []eventProcessorTestCase{
		// Name: <extractor>/<maxeps situation>/priority
		{name: "none/below/none", intakeSPS: 100, serviceName: "serviceE", opName: "opA", extractionRate: -1, priority: sampler.PriorityNone, expectedEPS: 0, deltaPct: 0, duration: 10 * time.Second},
		{name: "metric/below/none", intakeSPS: 100, serviceName: "serviceD", opName: "opA", extractionRate: 0.5, priority: sampler.PriorityNone, expectedEPS: 50, deltaPct: 0.1, duration: 10 * time.Second},
		{name: "metric/above/none", intakeSPS: 200, serviceName: "serviceD", opName: "opA", extractionRate: 1, priority: sampler.PriorityNone, expectedEPS: 100, deltaPct: 0.5, duration: 60 * time.Second},
		{name: "fixed/below/none", intakeSPS: 100, serviceName: "serviceB", opName: "opB", extractionRate: -1, priority: sampler.PriorityNone, expectedEPS: 50, deltaPct: 0.1, duration: 10 * time.Second},
		{name: "fixed/above/none", intakeSPS: 200, serviceName: "serviceA", opName: "opC", extractionRate: -1, priority: sampler.PriorityNone, expectedEPS: 100, deltaPct: 0.5, duration: 60 * time.Second},
		{name: "fixed/above/autokeep", intakeSPS: 200, serviceName: "serviceA", opName: "opC", extractionRate: -1, priority: sampler.PriorityAutoKeep, expectedEPS: 100, deltaPct: 0.5, duration: 60 * time.Second},
		{name: "metric/above/autokeep", intakeSPS: 200, serviceName: "serviceD", opName: "opA", extractionRate: 1, priority: sampler.PriorityAutoKeep, expectedEPS: 100, deltaPct: 0.5, duration: 60 * time.Second},
		// UserKeep traces allows overflow of EPS
		{name: "metric/above/userkeep", intakeSPS: 200, serviceName: "serviceD", opName: "opA", extractionRate: 1, priority: sampler.PriorityUserKeep, expectedEPS: 200, deltaPct: 0.1, duration: 10 * time.Second},
		{name: "agent/above/userkeep", intakeSPS: 200, serviceName: "serviceA", opName: "opC", extractionRate: -1, priority: sampler.PriorityUserKeep, expectedEPS: 200, deltaPct: 0.1, duration: 10 * time.Second},

		// Overrides (Name: <extractor1>/override/<extractor2>)
		{name: "metric/override/fixed", intakeSPS: 100, serviceName: "serviceA", opName: "opA", extractionRate: 1, priority: sampler.PriorityNone, expectedEPS: 100, deltaPct: 0.1, duration: 10 * time.Second},
		// Legacy should never be considered if fixed rate is being used.
		{name: "fixed/override/legacy", intakeSPS: 100, serviceName: "serviceA", opName: "opD", extractionRate: -1, priority: sampler.PriorityNone, expectedEPS: 0, deltaPct: 0, duration: 10 * time.Second},
	} {
		testEventProcessorFromConf(t, &config.AgentConfig{
			MaxEPS:                      testMaxEPS,
			AnalyzedSpansByService:      rateByServiceAndName,
			AnalyzedRateByServiceLegacy: rateByService,
		}, testCase)
	}
}

func TestEventProcessorFromConfLegacy(t *testing.T) {
	if _, ok := os.LookupEnv("INTEGRATION"); !ok {
		t.Skip("set INTEGRATION environment variable to run")
	}

	testMaxEPS := 100.

	rateByService := map[string]float64{
		"serviceA": 1,
		"serviceC": 0.5,
		"serviceD": 1,
	}

	for _, testCase := range []eventProcessorTestCase{
		// Name: <extractor>/<maxeps situation>/priority
		{name: "none/below/none", intakeSPS: 100, serviceName: "serviceE", opName: "opA", extractionRate: -1, priority: sampler.PriorityNone, expectedEPS: 0, deltaPct: 0, duration: 10 * time.Second},
		{name: "legacy/below/none", intakeSPS: 100, serviceName: "serviceC", opName: "opB", extractionRate: -1, priority: sampler.PriorityNone, expectedEPS: 50, deltaPct: 0.1, duration: 10 * time.Second},
		{name: "legacy/above/none", intakeSPS: 200, serviceName: "serviceD", opName: "opC", extractionRate: -1, priority: sampler.PriorityNone, expectedEPS: 100, deltaPct: 0.5, duration: 60 * time.Second},
		{name: "legacy/above/autokeep", intakeSPS: 200, serviceName: "serviceD", opName: "opC", extractionRate: -1, priority: sampler.PriorityAutoKeep, expectedEPS: 100, deltaPct: 0.5, duration: 60 * time.Second},
		// UserKeep traces allows overflow of EPS
		{name: "legacy/above/userkeep", intakeSPS: 200, serviceName: "serviceD", opName: "opC", extractionRate: -1, priority: sampler.PriorityUserKeep, expectedEPS: 200, deltaPct: 0.1, duration: 10 * time.Second},

		// Overrides (Name: <extractor1>/override/<extractor2>)
		{name: "metrics/overrides/legacy", intakeSPS: 100, serviceName: "serviceC", opName: "opC", extractionRate: 1, priority: sampler.PriorityNone, expectedEPS: 100, deltaPct: 0.1, duration: 10 * time.Second},
	} {
		testEventProcessorFromConf(t, &config.AgentConfig{
			MaxEPS:                      testMaxEPS,
			AnalyzedRateByServiceLegacy: rateByService,
		}, testCase)
	}
}

type eventProcessorTestCase struct {
	name           string
	intakeSPS      float64
	serviceName    string
	opName         string
	extractionRate float64
	priority       sampler.SamplingPriority
	expectedEPS    float64
	deltaPct       float64
	duration       time.Duration
}

func testEventProcessorFromConf(t *testing.T, conf *config.AgentConfig, testCase eventProcessorTestCase) {
	t.Run(testCase.name, func(t *testing.T) {
		processor := newEventProcessor(conf, &statsd.NoOpClient{})
		processor.Start()

		actualEPS := generateTraffic(processor, testCase.serviceName, testCase.opName, testCase.extractionRate,
			testCase.duration, testCase.intakeSPS, testCase.priority)

		processor.Stop()

		assert.InDelta(t, testCase.expectedEPS, actualEPS, testCase.expectedEPS*testCase.deltaPct)
	})
}

// generateTraffic generates traces every 100ms with enough spans to meet the desired `intakeSPS` (intake spans per
// second). These spans will all have the provided service and operation names and be set as extractable/sampled
// based on the associated rate/%. This traffic generation will run for the specified `duration`.
func generateTraffic(processor *event.Processor, serviceName string, operationName string, extractionRate float64,

	duration time.Duration, intakeSPS float64, priority sampler.SamplingPriority) float64 {
	tickerInterval := 100 * time.Millisecond
	totalSampled := 0
	timer := time.NewTimer(duration)
	eventTicker := time.NewTicker(tickerInterval)
	defer eventTicker.Stop()
	numTicksInSecond := float64(time.Second) / float64(tickerInterval)
	spansPerTick := int(math.Round(intakeSPS / numTicksInSecond))

Loop:

	for {
		spans := make([]*pb.Span, spansPerTick)
		for i := range spans {
			span := testutil.RandomSpan()
			span.Service = serviceName
			span.Name = operationName
			if extractionRate >= 0 {
				span.Metrics[sampler.KeySamplingRateEventExtraction] = extractionRate
			}
			traceutil.SetTopLevel(span, true)
			spans[i] = span
		}
		root := spans[0]
		chunk := testutil.TraceChunkWithSpans(spans)
		chunk.Priority = int32(priority)
		pt := &traceutil.ProcessedTrace{
			TraceChunk: chunk,
			Root:       root,
		}
		_, numEvents, _ := processor.Process(pt)
		totalSampled += int(numEvents)

		<-eventTicker.C
		select {
		case <-timer.C:
			// If timer ran out, break out of loop and stop generation
			break Loop
		default:
			// Otherwise, lets generate another
		}
	}
	return float64(totalSampled) / duration.Seconds()
}

func BenchmarkAgentTraceProcessing(b *testing.B) {
	c := config.New()
	c.Endpoints[0].APIKey = "test"

	runTraceProcessingBenchmark(b, c)
}

func BenchmarkAgentTraceProcessingWithFiltering(b *testing.B) {
	c := config.New()
	c.Endpoints[0].APIKey = "test"
	c.Ignore["resource"] = []string{"[0-9]{3}", "foobar", "G.T [a-z]+", "[^123]+_baz"}

	runTraceProcessingBenchmark(b, c)
}

// worst case scenario: spans are tested against multiple rules without any match.
// this means we won't compesate the overhead of TestFilteredByTagsing by dropping traces

func BenchmarkAgentTraceProcessingWithWorstCaseFiltering(b *testing.B) {
	c := config.New()
	c.Endpoints[0].APIKey = "test"
	c.Ignore["resource"] = []string{"[0-9]{3}", "foobar", "aaaaa?aaaa", "[^123]+_baz"}

	runTraceProcessingBenchmark(b, c)
}

func runTraceProcessingBenchmark(b *testing.B, c *config.AgentConfig) {
	// The `test` build tag makes pkg/util/log write debug output to *stdout* (see
	// pkg/util/log/log_test_init.go). That interleaves with the `go test -bench`
	// result lines and makes the output unparseable by the benchmarking platform's
	// GoBench parser, so silence it for the duration of the benchmark.
	pkglog.SetupLogger(pkglog.Default(), "off")

	// Disable the HTTP server to avoid colliding with a real agent on dev/CI machines.
	c.ReceiverPort = 0

	ctx, cancelFunc := context.WithCancel(b.Context())
	wg := sync.WaitGroup{}
	defer wg.Wait()
	defer cancelFunc()

	ta := NewTestAgent(ctx, c, telemetry.NewNoopCollector())
	wg.Go(func() {
		ta.Run()
	})

	b.ResetTimer()
	b.ReportAllocs()

	for i := 0; i < b.N; i++ {
		ta.Process(&api.Payload{
			TracerPayload: testutil.TracerPayloadWithChunk(testutil.RandomTraceChunk(10, 8)),
			Source:        info.NewReceiverStats(true).GetTagStats(info.Tags{}),
		})
	}
}

// Mimics behaviour of agent Process function
func formatTrace(t pb.Trace) pb.Trace {
	for _, span := range t {
		a := &Agent{obfuscatorConf: &obfuscate.Config{}, conf: config.New()}
		a.ObfuscateSpan(span)
		a.Truncate(span)
	}
	return t
}

func BenchmarkThroughput(b *testing.B) {
	env, ok := os.LookupEnv("DD_TRACE_TEST_FOLDER")
	if !ok {
		b.SkipNow()
	}

	log.SetLogger(log.NoopLogger) // disable logging

	folder := filepath.Join(env, "benchmarks")
	filepath.WalkDir(folder, func(path string, d os.DirEntry, _ error) error {
		ext := filepath.Ext(path)
		if ext != ".msgp" {
			return nil
		}
		b.Run(d.Name(), benchThroughput(path))
		return nil
	})
}

type noopTraceWriter struct {
	count int
}

func (n *noopTraceWriter) Run() {}

func (n *noopTraceWriter) Stop() {}

func (n *noopTraceWriter) WriteChunks(_ *writer.SampledChunks) {
	n.count++
}

func (n *noopTraceWriter) WriteChunksV1(_ *writer.SampledChunksV1) {
	n.count++
}

func (n *noopTraceWriter) FlushSync() error { return nil }

func (n *noopTraceWriter) UpdateAPIKey(_, _ string) {}

func benchThroughput(file string) func(*testing.B) {
	return func(b *testing.B) {
		data, count, err := tracesFromFile(file)
		if err != nil {
			b.Fatal(err)
		}
		cfg := config.New()
		cfg.Endpoints[0].APIKey = "irrelevant"

		ctx, cancelFunc := context.WithCancel(b.Context())
		http.DefaultServeMux = &http.ServeMux{}
		agnt := NewTestAgent(ctx, cfg, telemetry.NewNoopCollector())
		defer cancelFunc()

		// start the agent without the trace and stats writers; we will be draining
		// these channels ourselves in the benchmarks, plus we don't want the writers
		// resource usage to show up in the results.
		noopWriter := &noopTraceWriter{}
		agnt.TraceWriter = noopWriter
		go agnt.Run()

		// wait for receiver to start:
		for {
			resp, err := http.Get("http://localhost:8126/v0.4/traces")
			if err != nil {
				time.Sleep(time.Millisecond)
				continue
			}
			resp.Body.Close()
			if resp.StatusCode == 400 {
				break
			}
		}

		b.ResetTimer()
		b.SetBytes(int64(len(data)))

		for i := 0; i < b.N; i++ {
			req, err := http.NewRequest("PUT", "http://localhost:8126/v0.4/traces", bytes.NewReader(data))
			if err != nil {
				b.Fatal(err)
			}
			req.Header.Set("Content-Type", "application/msgpack")
			w := httptest.NewRecorder()

			// create the request by calling directly into the Handler;
			// we are not interested in benchmarking HTTP latency. This
			// also ensures we avoid potential connection failures that
			// would make the benchmarks inconsistent.
			http.DefaultServeMux.ServeHTTP(w, req)
			if w.Code != 200 {
				b.Fatalf("%d: %v", i, w.Body.String())
			}

			var got int
			timeout := time.After(1 * time.Second)
		loop:
			for {
				select {
				default:
					if noopWriter.count == count {
						// processed everything!
						break loop
					}
				case <-timeout:
					// taking too long...
					b.Fatalf("time out at %d/%d", got, count)
				}
			}
		}
	}
}

// tracesFromFile extracts raw msgpack data from the given file, modifying each trace
// to have sampling.priority=2 to guarantee consistency. It also returns the amount of
// traces found and any error in obtaining the information.
func tracesFromFile(file string) (raw []byte, count int, err error) {
	if file[0] != '/' {
		file = filepath.Join(os.Getenv("GOPATH"), file)
	}
	in, err := os.Open(file)
	if err != nil {
		return nil, 0, err
	}
	defer in.Close()
	// prepare the traces in this file by adding sampling.priority=2
	// everywhere to ensure consistent sampling assumptions and results.
	var traces pb.Traces
	bts, err := io.ReadAll(in)
	if _, err = traces.UnmarshalMsg(bts); err != nil {
		return nil, 0, err
	}
	for _, t := range traces {
		count++
		for _, s := range t {
			if s.Metrics == nil {
				s.Metrics = map[string]float64{"_sampling_priority_v1": 2}
			} else {
				s.Metrics["_sampling_priority_v1"] = 2
			}
		}
	}
	// re-encode the modified payload
	var data []byte
	if data, err = traces.MarshalMsg(nil); err != nil {
		return nil, 0, err
	}
	return data, count, nil
}

func TestConvertStats(t *testing.T) {
	testCases := []struct {
		name          string
		features      string
		withFargate   bool
		in            *pb.ClientStatsPayload
		lang          string
		tracerVersion string
		containerID   string
		obfVersion    string
		out           *pb.ClientStatsPayload
	}{
		{
			name:     "containerID feature enabled, no fargate",
			features: "enable_cid_stats",
			in: &pb.ClientStatsPayload{
				Hostname:        "tracer_hots",
				Env:             "tracer_env",
				Version:         "code_version",
				ProcessTags:     "binary_name:bin",
				ProcessTagsHash: 123456789,
				Stats: []*pb.ClientStatsBucket{
					{
						Start:    1,
						Duration: 2,
						Stats: []*pb.ClientGroupedStats{
							{
								Service:        "service",
								Name:           "name------",
								Resource:       "resource",
								HTTPStatusCode: 400,
								Type:           "web",
							},
							{
								Service:        "service",
								Name:           "name",
								Resource:       "blocked_resource",
								HTTPStatusCode: 400,
								Type:           "web",
							},
							{
								Service:        "redis_service",
								Name:           "name-2",
								Resource:       "SET k v",
								HTTPStatusCode: 400,
								Type:           "redis",
							},
						},
					},
				},
			},
			lang:          "java",
			tracerVersion: "v1",
			containerID:   "abc123",
			out: &pb.ClientStatsPayload{
				Hostname:        "tracer_hots",
				Env:             "tracer_env",
				Version:         "code_version",
				Lang:            "java",
				TracerVersion:   "v1",
				ContainerID:     "abc123",
				ProcessTags:     "binary_name:bin",
				ProcessTagsHash: 123456789,
				Stats: []*pb.ClientStatsBucket{
					{
						Start:    1,
						Duration: 2,
						Stats: []*pb.ClientGroupedStats{
							{
								Service:        "service",
								Name:           "name",
								Resource:       "resource",
								HTTPStatusCode: 200,
								Type:           "web",
							},
							{
								Service:        "redis_service",
								Name:           "name_2",
								Resource:       "SET",
								HTTPStatusCode: 200,
								Type:           "redis",
							},
						},
					},
				},
			},
		},
		{
			name:       "pre-obfuscated",
			obfVersion: strconv.Itoa(obfuscate.Version + 1),
			in: &pb.ClientStatsPayload{
				Hostname: "tracer_hots",
				Env:      "tracer_env",
				Version:  "code_version",
				Stats: []*pb.ClientStatsBucket{
					{
						Start:    1,
						Duration: 2,
						Stats: []*pb.ClientGroupedStats{
							{
								Service:        "redis_service",
								Name:           "name-2",
								Resource:       "SET k v",
								HTTPStatusCode: 400,
								Type:           "redis",
							},
						},
					},
				},
			},
			lang:          "java",
			tracerVersion: "v1",
			containerID:   "abc123",
			out: &pb.ClientStatsPayload{
				Hostname:      "tracer_hots",
				Env:           "tracer_env",
				Version:       "code_version",
				Lang:          "java",
				TracerVersion: "v1",
				ContainerID:   "abc123",
				Stats: []*pb.ClientStatsBucket{
					{
						Start:    1,
						Duration: 2,
						Stats: []*pb.ClientGroupedStats{
							{
								Service:        "redis_service",
								Name:           "name_2",
								Resource:       "SET k v",
								HTTPStatusCode: 200,
								Type:           "redis",
							},
						},
					},
				},
			},
		},
		{
			name:     "containerID feature disabled, no fargate",
			features: "disable_cid_stats",
			in: &pb.ClientStatsPayload{
				Hostname: "tracer_hots",
				Env:      "tracer_env",
				Version:  "code_version",
				Stats: []*pb.ClientStatsBucket{
					{
						Start:    1,
						Duration: 2,
						Stats: []*pb.ClientGroupedStats{
							{
								Service:        "service",
								Name:           "name------",
								Resource:       "resource",
								HTTPStatusCode: 400,
								Type:           "web",
							},
							{
								Service:        "service",
								Name:           "name",
								Resource:       "blocked_resource",
								HTTPStatusCode: 400,
								Type:           "web",
							},
							{
								Service:        "redis_service",
								Name:           "name-2",
								Resource:       "SET k v",
								HTTPStatusCode: 400,
								Type:           "redis",
							},
						},
					},
				},
			},
			lang:          "java",
			tracerVersion: "v1",
			containerID:   "abc123",
			out: &pb.ClientStatsPayload{
				Hostname:      "tracer_hots",
				Env:           "tracer_env",
				Version:       "code_version",
				Lang:          "java",
				TracerVersion: "v1",
				ContainerID:   "",
				Stats: []*pb.ClientStatsBucket{
					{
						Start:    1,
						Duration: 2,
						Stats: []*pb.ClientGroupedStats{
							{
								Service:        "service",
								Name:           "name",
								Resource:       "resource",
								HTTPStatusCode: 200,
								Type:           "web",
							},
							{
								Service:        "redis_service",
								Name:           "name_2",
								Resource:       "SET",
								HTTPStatusCode: 200,
								Type:           "redis",
							},
						},
					},
				},
			},
		},
		{
			name:        "containerID feature not configured, with fargate",
			features:    "",
			withFargate: true,
			in: &pb.ClientStatsPayload{
				Hostname: "tracer_hots",
				Env:      "tracer_env",
				Version:  "code_version",
				Stats: []*pb.ClientStatsBucket{
					{
						Start:    1,
						Duration: 2,
						Stats: []*pb.ClientGroupedStats{
							{
								Service:        "service",
								Name:           "name------",
								Resource:       "resource",
								HTTPStatusCode: 400,
								Type:           "web",
							},
							{
								Service:        "service",
								Name:           "name",
								Resource:       "blocked_resource",
								HTTPStatusCode: 400,
								Type:           "web",
							},
							{
								Service:        "redis_service",
								Name:           "name-2",
								Resource:       "SET k v",
								HTTPStatusCode: 400,
								Type:           "redis",
							},
						},
					},
				},
			},
			lang:          "java",
			tracerVersion: "v1",
			containerID:   "abc123",
			out: &pb.ClientStatsPayload{
				Hostname:      "tracer_hots",
				Env:           "tracer_env",
				Version:       "code_version",
				Lang:          "java",
				TracerVersion: "v1",
				ContainerID:   "abc123",
				Stats: []*pb.ClientStatsBucket{
					{
						Start:    1,
						Duration: 2,
						Stats: []*pb.ClientGroupedStats{
							{
								Service:        "service",
								Name:           "name",
								Resource:       "resource",
								HTTPStatusCode: 200,
								Type:           "web",
							},
							{
								Service:        "redis_service",
								Name:           "name_2",
								Resource:       "SET",
								HTTPStatusCode: 200,
								Type:           "redis",
							},
						},
					},
				},
			},
		},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			cfg := config.New()
			cfg.DefaultEnv = "agent_env"
			cfg.Hostname = "agent_hostname"
			cfg.MaxResourceLen = 5000
			cfg.Features[testCase.features] = struct{}{}
			if testCase.withFargate {
				cfg.FargateOrchestrator = config.OrchestratorECS
			}

			a := Agent{
				Blacklister:    filters.NewBlacklister([]string{"blocked_resource"}),
				obfuscatorConf: &obfuscate.Config{},
				Replacer:       filters.NewReplacer([]*config.ReplaceRule{{Name: "http.status_code", Pattern: "400", Re: regexp.MustCompile("400"), Repl: "200"}}),
				conf:           cfg,
			}

			out := a.processStats(testCase.in, testCase.lang, testCase.tracerVersion, testCase.containerID, testCase.obfVersion)
			assert.Equal(t, testCase.out, out)
		})
	}
}

func TestProcessStatsLongSQLResource(t *testing.T) {
	// A valid SQL resource longer than MaxResourceLen (5000). Using backtick-quoted
	// identifiers ensures the obfuscator must see the full string to tokenize it
	// correctly — truncating before obfuscation would leave a mid-token fragment and
	// produce textNonParsable.
	longResource := "INSERT INTO `table` (`col1`) VALUES " + strings.Repeat("(?),", 2000)

	cfg := config.New()
	cfg.DefaultEnv = "agent_env"
	cfg.Hostname = "agent_hostname"
	cfg.MaxResourceLen = 5000

	a := Agent{
		Blacklister:    filters.NewBlacklister([]string{}),
		obfuscatorConf: &obfuscate.Config{},
		Replacer:       filters.NewReplacer([]*config.ReplaceRule{}),
		conf:           cfg,
	}

	in := &pb.ClientStatsPayload{
		Stats: []*pb.ClientStatsBucket{{
			Stats: []*pb.ClientGroupedStats{{
				Type:     "sql",
				Resource: longResource,
			}},
		}},
	}

	out := a.processStats(in, "java", "v1", "", "")
	require.Len(t, out.Stats, 1)
	require.Len(t, out.Stats[0].Stats, 1)
	got := out.Stats[0].Stats[0].Resource
	assert.NotEqual(t, textNonParsable, got, "long SQL resource should be obfuscated, not treated as non-parsable")
	assert.LessOrEqual(t, len(got), cfg.MaxResourceLen, "obfuscated resource should be truncated to MaxResourceLen")
	assert.True(t, strings.HasPrefix(got, "INSERT INTO"), "obfuscated resource should start with INSERT INTO, got: %q", got)
}

func TestProcessStatsObfuscationVersion(t *testing.T) {
	const rawSQL = "SELECT * FROM users WHERE password = 'hunter2'"
	const obfuscatedSQL = "SELECT * FROM users WHERE password = ?"
	for _, tc := range []struct {
		name       string
		obfVersion string
		want       string
	}{
		{name: "no header", obfVersion: "", want: obfuscatedSQL},
		{name: "current version", obfVersion: strconv.Itoa(obfuscate.Version), want: rawSQL},
		{name: "newer version", obfVersion: strconv.Itoa(obfuscate.Version + 1), want: rawSQL},
		{name: "older version", obfVersion: strconv.Itoa(obfuscate.Version - 1), want: rawSQL},
		{name: "not a number", obfVersion: "junk", want: obfuscatedSQL},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.New()
			cfg.MaxResourceLen = 5000
			a := Agent{
				Blacklister:    filters.NewBlacklister(nil),
				obfuscatorConf: &obfuscate.Config{},
				Replacer:       filters.NewReplacer(nil),
				conf:           cfg,
			}
			in := &pb.ClientStatsPayload{
				Stats: []*pb.ClientStatsBucket{{
					Stats: []*pb.ClientGroupedStats{{Type: "sql", Resource: rawSQL}},
				}},
			}
			out := a.processStats(in, "go", "v1", "", tc.obfVersion)
			assert.Equal(t, tc.want, out.Stats[0].Stats[0].Resource)
		})
	}
}

func TestMergeDuplicates(t *testing.T) {
	in := &pb.ClientStatsBucket{
		Stats: []*pb.ClientGroupedStats{
			{
				Service:      "s1",
				Resource:     "r1",
				Name:         "n1",
				Hits:         2,
				TopLevelHits: 2,
				Errors:       1,
				Duration:     123,
			},
			{
				Service:      "s2",
				Resource:     "r1",
				Name:         "n1",
				Hits:         2,
				TopLevelHits: 2,
				Errors:       0,
				Duration:     123,
			},
			{
				Service:      "s1",
				Resource:     "r1",
				Name:         "n1",
				Hits:         2,
				TopLevelHits: 2,
				Errors:       1,
				Duration:     123,
			},
			{
				Service:      "s2",
				Resource:     "r1",
				Name:         "n1",
				Hits:         2,
				TopLevelHits: 2,
				Errors:       0,
				Duration:     123,
			},
		},
	}
	expected := &pb.ClientStatsBucket{
		Stats: []*pb.ClientGroupedStats{
			{
				Service:      "s1",
				Resource:     "r1",
				Name:         "n1",
				Hits:         4,
				TopLevelHits: 2,
				Errors:       2,
				Duration:     246,
			},
			{
				Service:      "s2",
				Resource:     "r1",
				Name:         "n1",
				Hits:         4,
				TopLevelHits: 2,
				Errors:       0,
				Duration:     246,
			},
			{
				Service:      "s1",
				Resource:     "r1",
				Name:         "n1",
				Hits:         0,
				TopLevelHits: 2,
				Errors:       0,
				Duration:     0,
			},
			{
				Service:      "s2",
				Resource:     "r1",
				Name:         "n1",
				Hits:         0,
				TopLevelHits: 2,
				Errors:       0,
				Duration:     0,
			},
		},
	}
	mergeDuplicates(in)
	assert.Equal(t, expected, in)
}

func TestProcessStatsTimeout(t *testing.T) {
	cfg := config.New()
	cfg.Endpoints[0].APIKey = "test"
	ctx, cancel := context.WithCancel(t.Context())
	agnt := NewTestAgent(ctx, cfg, telemetry.NewNoopCollector())
	defer cancel()

	statsPayload := testutil.StatsPayloadSample()

	syncTestContextTimeout := func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()

		agnt.ClientStatsAggregator.In = make(chan *pb.ClientStatsPayload) // unbuffered channel, will block

		start := time.Now()
		err := agnt.ProcessStats(ctx, statsPayload, "go", "v1.2.3", "test-container", "v1")
		elapsed := time.Since(start)

		assert.Error(t, err)
		assert.Equal(t, context.DeadlineExceeded, err)

		// Should timeout around 50ms, not hang indefinitely
		assert.Equal(t, 50*time.Millisecond, elapsed, "ProcessStats should respect context timeout")
	}
	t.Run("context_timeout", func(t *testing.T) { synctest.Test(t, syncTestContextTimeout) })

	syncTestContextCancelled := func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())

		agnt.ClientStatsAggregator.In = make(chan *pb.ClientStatsPayload) // unbuffered channel, will block

		// Cancel the context after a short delay
		go func() {
			time.Sleep(30 * time.Millisecond)
			cancel()
		}()

		start := time.Now()
		err := agnt.ProcessStats(ctx, statsPayload, "go", "v1.2.3", "test-container", "v1")
		elapsed := time.Since(start)

		assert.Error(t, err)
		assert.Equal(t, context.Canceled, err)

		// Should be cancelled around 30ms
		assert.Equal(t, 30*time.Millisecond, elapsed, "ProcessStats should respect context cancellation")
	}
	t.Run("context_cancelled", func(t *testing.T) { synctest.Test(t, syncTestContextCancelled) })

	t.Run("successful_processing", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 1*time.Second)
		defer cancel()

		agnt.ClientStatsAggregator.In = make(chan *pb.ClientStatsPayload, 10)

		err := agnt.ProcessStats(ctx, statsPayload, "go", "v1.2.3", "test-container", "v1")

		// Should succeed without error
		assert.NoError(t, err)

		// Verify stats were actually processed
		select {
		case stats := <-agnt.ClientStatsAggregator.In:
			assert.NotNil(t, stats)
			assert.Equal(t, "go", stats.Lang)
			assert.Equal(t, "test-container", stats.ContainerID)
		case <-time.After(100 * time.Millisecond):
			t.Fatal("Expected stats to be sent to ClientStatsAggregator.In channel")
		}
	})
}

func TestSampleWithPriorityNone(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cfg := config.New()
	cfg.Endpoints[0].APIKey = "test"
	agnt := NewTestAgent(ctx, cfg, telemetry.NewNoopCollector())
	defer cancel()

	span := testutil.RandomSpan()
	pt := traceutil.ProcessedTrace{
		TraceChunk: testutil.TraceChunkWithSpan(span),
		Root:       span,
	}
	// before := traceutil.CopyTraceChunk(pt.TraceChunk)
	before := pt.TraceChunk.ShallowCopy()
	keep, numEvents := agnt.sample(time.Now(), info.NewReceiverStats(true).GetTagStats(info.Tags{}), &pt)
	assert.True(t, keep) // Score Sampler should keep the trace.
	assert.False(t, pt.TraceChunk.DroppedTrace)
	assert.Equal(t, before, pt.TraceChunk)
	assert.EqualValues(t, numEvents, 0)
}

// TestSpanSampling verifies that an incoming trace chunk that contains spans
// with "span sampling" tags results in those spans being sent to the trace
// writer in a sampled (kept) chunk. In other words, if a tracer marks spans as
// "span sampled," then the trace agent will not discard those spans.
//
// There are multiple cases to consider:
//
//  1. When the chunk would have been kept anyway (sampling priority > 0). In
//     this case, the tracer should not have added the span sampling tag.
//     Regardless, verify that the chunk is kept as expected.
//  2. When the chunk is dropped by the user, i.e. PriorityUserDrop sampling
//     priority. In this case, other samplers do not run at all, but the span
//     sampler still runs. The resulting trace chunk, if any, contains only
//     the spans that were tagged for span sampling, and the sampling priority
//     of the resulting chunk overall is PriorityUserKeep.
//     2a. Same as (2), except that only the local root span specifically is tagged
//     for span sampling. Verify that only the local root span is kept.
//     2b. Same as (2), except that only a non-local-root span specifically is
//     tagged for span sampling. Verify that only one span is kept.
//  3. When the chunk is dropped due to an agent-provided sample rate, i.e. with
//     PriorityAutoDrop priority. In this case, other samplers will run. Only if the
//     resulting decision is to drop the chunk, expect that the span sampler
//     will run and yield the same result as in case (2).
//  4. When the chunk is dropped due to an agent-provided sample rate, i.e. with
//     PriorityAutoDrop priority, but then the error sampler decides the keep
//     the chunk anyway. In this case, expect that the span sampler will _not_
//     run, and so the resulting chunk will contain all of its spans, even if
//     only some of them are tagged for span sampling.
func TestSpanSampling(t *testing.T) {
	// spanSamplingMetrics returns a map of numeric tags that contains the span
	// sampling metric (numeric tag) that tracers use to indicate that the span
	// should be kept by the span sampler.
	spanSamplingMetrics := func() map[string]float64 {
		metrics := make(map[string]float64, 1)
		// The value of this metric does not matter to the trace agent, but per
		// the single span ingestion control RFC it will be 8.
		metrics[sampler.KeySpanSamplingMechanism] = 8
		return metrics
	}

	tests := []struct {
		name    string
		payload *pb.TracerPayload
		// The payload is the input, the trace chunks are the output.
		checks func(*testing.T, *pb.TracerPayload, []*pb.TraceChunk)
	}{
		{
			name: "case 1: would have been kept anyway",
			payload: &pb.TracerPayload{
				Chunks: []*pb.TraceChunk{
					{
						Spans: []*pb.Span{
							{
								Service:  "testsvc",
								Name:     "parent",
								TraceID:  1,
								SpanID:   1,
								Start:    time.Now().Add(-time.Second).UnixNano(),
								Duration: time.Millisecond.Nanoseconds(),
							},
							{
								Service:  "testsvc",
								Name:     "child",
								TraceID:  1,
								SpanID:   2,
								Metrics:  spanSamplingMetrics(),
								Start:    time.Now().Add(-time.Second).UnixNano(),
								Duration: time.Millisecond.Nanoseconds(),
							},
						},
						// Span sampling metrics are included above, but it
						// doesn't matter because we're keeping this trace
						// anyway.
						Priority: int32(sampler.PriorityUserKeep),
					},
				},
			},
			checks: func(t *testing.T, payload *pb.TracerPayload, chunks []*pb.TraceChunk) {
				assert.Len(t, chunks, 1)
				chunk := chunks[0]
				assert.Equal(t, chunk.Priority, payload.Chunks[0].Priority)
				assert.Len(t, chunk.Spans, len(payload.Chunks[0].Spans))
				for i, after := range chunk.Spans {
					before := payload.Chunks[0].Spans[i]
					assert.Equal(t, before.TraceID, after.TraceID)
					assert.Equal(t, before.SpanID, after.SpanID)
					assert.Equal(t, before.Name, after.Name)
				}
			},
		},
		{
			name: "case 2a: keep one span: local root",
			payload: &pb.TracerPayload{
				Chunks: []*pb.TraceChunk{
					{
						Spans: []*pb.Span{
							{
								Service:  "testsvc",
								Name:     "parent",
								TraceID:  1,
								SpanID:   1,
								Metrics:  spanSamplingMetrics(),
								Start:    time.Now().Add(-time.Second).UnixNano(),
								Duration: time.Millisecond.Nanoseconds(),
							},
							{
								Service:  "testsvc",
								Name:     "child",
								TraceID:  1,
								SpanID:   2,
								ParentID: 1,
								Start:    time.Now().Add(-time.Second).UnixNano(),
								Duration: time.Millisecond.Nanoseconds(),
							},
						},
						// The tracer wants to drop the trace, but keep the parent span.
						Priority: int32(sampler.PriorityUserDrop),
					},
				},
			},
			checks: func(t *testing.T, _ *pb.TracerPayload, chunks []*pb.TraceChunk) {
				assert.Len(t, chunks, 1)
				chunk := chunks[0]
				// The span sampler kept the chunk.
				assert.False(t, chunk.DroppedTrace)
				assert.Equal(t, int32(sampler.PriorityUserKeep), chunk.Priority)
				// The span sampler discarded all but the sampled spans.
				assert.Len(t, chunk.Spans, 1)
				span := chunk.Spans[0]
				assert.Equal(t, uint64(1), span.TraceID)
				assert.Equal(t, uint64(1), span.SpanID)
				assert.Equal(t, "parent", span.Name)
			},
		},
		{
			name: "case 2b: keep one span: not local root",
			payload: &pb.TracerPayload{
				Chunks: []*pb.TraceChunk{
					{
						Spans: []*pb.Span{
							{
								Service:  "testsvc",
								Name:     "parent",
								TraceID:  1,
								SpanID:   1,
								Start:    time.Now().Add(-time.Second).UnixNano(),
								Duration: time.Millisecond.Nanoseconds(),
							},
							{
								Service:  "testsvc",
								Name:     "child",
								TraceID:  1,
								SpanID:   2,
								ParentID: 1,
								Metrics:  spanSamplingMetrics(),
								Start:    time.Now().Add(-time.Second).UnixNano(),
								Duration: time.Millisecond.Nanoseconds(),
							},
						},
						// The tracer wants to drop the trace, but keep the child span.
						Priority: int32(sampler.PriorityUserDrop),
					},
				},
			},
			checks: func(t *testing.T, _ *pb.TracerPayload, chunks []*pb.TraceChunk) {
				assert.Len(t, chunks, 1)
				chunk := chunks[0]
				// The span sampler kept the chunk.
				assert.False(t, chunk.DroppedTrace)
				assert.Equal(t, int32(sampler.PriorityUserKeep), chunk.Priority)
				// The span sampler discarded all but the sampled spans.
				assert.Len(t, chunk.Spans, 1)
				span := chunk.Spans[0]
				assert.Equal(t, uint64(1), span.TraceID)
				assert.Equal(t, uint64(2), span.SpanID)
				assert.Equal(t, "child", span.Name)
			},
		},
		{
			name: "case 3: keep spans from auto dropped trace",
			payload: &pb.TracerPayload{
				Chunks: []*pb.TraceChunk{
					{
						Spans: []*pb.Span{
							{
								Service:  "testsvc",
								Name:     "parent",
								TraceID:  1,
								SpanID:   1,
								Start:    time.Now().Add(-time.Second).UnixNano(),
								Duration: time.Millisecond.Nanoseconds(),
							},
							{
								Service:  "testsvc",
								Name:     "child",
								TraceID:  1,
								SpanID:   2,
								ParentID: 1,
								Metrics:  spanSamplingMetrics(),
								Start:    time.Now().Add(-time.Second).UnixNano(),
								Duration: time.Millisecond.Nanoseconds(),
							},
						},
						// The tracer wants to drop the trace, but keep the child span.
						Priority: int32(sampler.PriorityAutoDrop),
					},
				},
			},
			checks: func(t *testing.T, _ *pb.TracerPayload, chunks []*pb.TraceChunk) {
				assert.Len(t, chunks, 1)
				chunk := chunks[0]
				// The span sampler kept the chunk.
				assert.False(t, chunk.DroppedTrace)
				assert.Equal(t, int32(sampler.PriorityUserKeep), chunk.Priority)
				// The span sampler discarded all but the sampled spans.
				assert.Len(t, chunk.Spans, 1)
				span := chunk.Spans[0]
				assert.Equal(t, uint64(1), span.TraceID)
				assert.Equal(t, uint64(2), span.SpanID)
				assert.Equal(t, "child", span.Name)
			},
		},
		{
			name: "case 4: keep all spans from error sampler kept trace",
			payload: &pb.TracerPayload{
				Chunks: []*pb.TraceChunk{
					{
						Spans: []*pb.Span{
							{
								Service:  "testsvc",
								Name:     "parent",
								TraceID:  1,
								SpanID:   1,
								Start:    time.Now().Add(-time.Second).UnixNano(),
								Duration: time.Millisecond.Nanoseconds(),
							},
							{
								Service:  "testsvc",
								Name:     "child",
								TraceID:  1,
								SpanID:   2,
								ParentID: 1,
								Metrics:  spanSamplingMetrics(),
								// The error sampler will keep this trace because
								// this span has an error.
								Error:    1,
								Start:    time.Now().Add(-time.Second).UnixNano(),
								Duration: time.Millisecond.Nanoseconds(),
							},
						},
						// The tracer wants to drop the trace, but keep the child span.
						// However, there's an error in one of the spans ("child"), and
						// so all of the spans will be kept anyway.
						Priority: int32(sampler.PriorityAutoDrop),
					},
				},
			},
			checks: func(t *testing.T, payload *pb.TracerPayload, chunks []*pb.TraceChunk) {
				assert.Len(t, chunks, 1)
				chunk := chunks[0]
				// The error sampler kept the chunk.
				assert.False(t, chunk.DroppedTrace)
				// The span sampler did not discard any spans.
				assert.Len(t, chunk.Spans, len(payload.Chunks[0].Spans))
				for i, after := range chunk.Spans {
					before := payload.Chunks[0].Spans[i]
					assert.Equal(t, before.TraceID, after.TraceID)
					assert.Equal(t, before.SpanID, after.SpanID)
					assert.Equal(t, before.Name, after.Name)
				}
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.New()
			cfg.Endpoints[0].APIKey = "test"
			// Disable the rare sampler. Otherwise, it would consider every first
			// priority==0 chunk as rare. Instead, we use the error sampler to
			// cover the case where non-span samplers decide to keep a priority==0
			// chunk.
			cfg.RareSamplerEnabled = false
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			traceAgent := NewTestAgent(ctx, cfg, telemetry.NewNoopCollector())
			traceAgent.Process(&api.Payload{
				// The payload might get modified in-place, so first deep copy it so
				// that we have the original for comparison later.
				TracerPayload: proto.Clone(tc.payload).(*pb.TracerPayload),
				// a nil Source would trigger a panic
				Source: traceAgent.Receiver.Stats.GetTagStats(info.Tags{}),
			})
			assert.Len(t, traceAgent.TraceWriter.(*mockTraceWriter).payloads, 1)
			sampledChunks := traceAgent.TraceWriter.(*mockTraceWriter).payloads[0]
			tc.checks(t, tc.payload, sampledChunks.TracerPayload.Chunks)
			mco := traceAgent.Concentrator.(*mockConcentrator)
			require.Len(t, mco.stats, 1)
			stats := mco.stats[0]
			assert.Equal(t, len(tc.payload.Chunks[0].Spans), len(stats.Traces[0].TraceChunk.Spans))
		})
	}
}

func TestSingleSpanPlusAnalyticsEvents(t *testing.T) {
	cfg := config.New()
	cfg.Endpoints[0].APIKey = "test"
	// Disable the rare sampler. Otherwise, it would consider every first
	// priority==0 chunk as rare.
	cfg.RareSamplerEnabled = false
	cfg.TargetTPS = 0
	cfg.AnalyzedRateByServiceLegacy = map[string]float64{
		"testsvc": 1.0,
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	traceAgent := NewTestAgent(ctx, cfg, telemetry.NewNoopCollector())
	singleSpanMetrics := map[string]float64{
		sampler.KeySpanSamplingMechanism:       8,
		sampler.KeySamplingRateEventExtraction: 1.0,
	}
	root := &pb.Span{
		Service:  "testsvc",
		Name:     "parent",
		TraceID:  1,
		SpanID:   1,
		Start:    time.Now().Add(-time.Second).UnixNano(),
		Duration: time.Millisecond.Nanoseconds(),
	}
	payload := &traceutil.ProcessedTrace{
		Root: root,
		TraceChunk: &pb.TraceChunk{
			Spans: []*pb.Span{
				root,
				{
					Service:  "testsvc",
					Name:     "child",
					TraceID:  1,
					SpanID:   2,
					ParentID: 1,
					Metrics:  singleSpanMetrics,
					Error:    0,
					Start:    time.Now().Add(-time.Second).UnixNano(),
					Duration: time.Millisecond.Nanoseconds(),
				},
			},
			Priority: int32(sampler.PriorityAutoDrop),
		},
	}
	var b bytes.Buffer
	oldLogger := log.SetLogger(log.NewBufferLogger(&b))
	defer func() { log.SetLogger(oldLogger) }()
	keep, numEvents := traceAgent.sample(time.Now(), info.NewReceiverStats(true).GetTagStats(info.Tags{}), payload)
	assert.Equal(t, "[WARN] Detected both analytics events AND single span sampling in the same trace. Single span sampling wins because App Analytics is deprecated.", b.String())
	assert.False(t, keep) //The sampling decision was FALSE but the trace itself is marked as not dropped
	assert.False(t, payload.TraceChunk.DroppedTrace)
	assert.Equal(t, 1, numEvents)
}

func TestSetFirstTraceTags(t *testing.T) {
	cfg := config.New()
	cfg.Endpoints[0].APIKey = "test"
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	traceAgent := NewTestAgent(ctx, cfg, telemetry.NewNoopCollector())
	root := &pb.Span{
		Service:  "testsvc",
		Name:     "parent",
		TraceID:  1,
		SpanID:   1,
		Start:    time.Now().Add(-time.Second).UnixNano(),
		Duration: time.Millisecond.Nanoseconds(),
	}

	t.Run("NoConfigNoAction", func(t *testing.T) {
		traceAgent.setFirstTraceTags(root)
		_, ok := root.Meta[tagInstallID]
		assert.False(t, ok)
		_, ok = root.Meta[tagInstallType]
		assert.False(t, ok)
		_, ok = root.Meta[tagInstallTime]
		assert.False(t, ok)
	})

	cfg.InstallSignature.InstallID = "be7b577b-00d9-50a4-aa8d-345df57fd6f5"
	cfg.InstallSignature.InstallType = "manual"
	cfg.InstallSignature.InstallTime = time.Now().Unix()
	traceAgent = NewTestAgent(ctx, cfg, telemetry.NewNoopCollector())
	t.Run("SettingTagsFromInstallSignature", func(t *testing.T) {
		traceAgent.setFirstTraceTags(root)
		assert.Equal(t, cfg.InstallSignature.InstallID, root.Meta[tagInstallID])
		assert.Equal(t, cfg.InstallSignature.InstallType, root.Meta[tagInstallType])
		assert.Equal(t, strconv.FormatInt(cfg.InstallSignature.InstallTime, 10), root.Meta[tagInstallTime])

		// Also make sure the tags are only set once per agent instance,
		// calling setFirstTraceTags on another span by the same agent should have no effect
		anotherRoot := &pb.Span{
			Service:  "testsvc",
			Name:     "parent",
			TraceID:  1,
			SpanID:   1,
			Start:    time.Now().Add(-time.Second).UnixNano(),
			Duration: time.Millisecond.Nanoseconds(),
		}
		traceAgent.setFirstTraceTags(anotherRoot)
		_, ok := anotherRoot.Meta[tagInstallID]
		assert.False(t, ok)
		_, ok = anotherRoot.Meta[tagInstallType]
		assert.False(t, ok)
		_, ok = anotherRoot.Meta[tagInstallTime]
		assert.False(t, ok)

		// However, calling setFirstTraceTags on another span from a different service should set the tags again
		differentServiceRoot := &pb.Span{
			Service:  "discombobulator",
			Name:     "parent",
			TraceID:  2,
			SpanID:   2,
			Start:    time.Now().Add(-time.Second).UnixNano(),
			Duration: time.Millisecond.Nanoseconds(),
		}
		traceAgent.setFirstTraceTags(differentServiceRoot)
		assert.Equal(t, cfg.InstallSignature.InstallID, differentServiceRoot.Meta[tagInstallID])
		assert.Equal(t, cfg.InstallSignature.InstallType, differentServiceRoot.Meta[tagInstallType])
		assert.Equal(t, strconv.FormatInt(cfg.InstallSignature.InstallTime, 10), differentServiceRoot.Meta[tagInstallTime])
	})

	traceAgent = NewTestAgent(ctx, cfg, telemetry.NewNoopCollector())
	t.Run("NotClobberingExistingTags", func(t *testing.T) {
		timestamp := cfg.InstallSignature.InstallTime - 3600
		// Make the root span contain some tag values that conflict with what the agent has on record
		root = &pb.Span{
			Service:  "testsvc",
			Name:     "parent",
			TraceID:  1,
			SpanID:   1,
			Start:    time.Now().Add(-time.Second).UnixNano(),
			Duration: time.Millisecond.Nanoseconds(),
			Meta: map[string]string{
				tagInstallType: "k8s_single_step",
				tagInstallTime: strconv.FormatInt(timestamp, 10),
			},
		}

		traceAgent.setFirstTraceTags(root)
		assert.Equal(t, cfg.InstallSignature.InstallID, root.Meta[tagInstallID])
		assert.Equal(t, "k8s_single_step", root.Meta[tagInstallType])
		assert.Equal(t, strconv.FormatInt(timestamp, 10), root.Meta[tagInstallTime])
	})
}

func TestProcessedTrace(t *testing.T) {
	t.Run("all version tags set", func(t *testing.T) {
		root := &pb.Span{
			Service:  "testsvc",
			Name:     "parent",
			TraceID:  1,
			SpanID:   1,
			Start:    time.Now().Add(-time.Second).UnixNano(),
			Duration: time.Millisecond.Nanoseconds(),
			Meta:     map[string]string{"env": "test", "version": "v1.0.1"},
		}
		chunk := testutil.TraceChunkWithSpan(root)
		// Only fill out the relevant fields for processedTrace().
		apiPayload := &api.Payload{
			TracerPayload: &pb.TracerPayload{
				Env:         "test",
				Hostname:    "test-host",
				ContainerID: "1",
				Chunks:      []*pb.TraceChunk{chunk},
				AppVersion:  "v1.0.1",
			},
			ClientDroppedP0s: 1,
		}
		pt := processedTrace(apiPayload, chunk, root, "abc", "abc123", "")
		expectedPt := &traceutil.ProcessedTrace{
			TraceChunk:             chunk,
			Root:                   root,
			TracerEnv:              "test",
			TracerHostname:         "test-host",
			AppVersion:             "v1.0.1",
			GitCommitSha:           "abc123",
			ImageTag:               "abc",
			ClientDroppedP0sWeight: 1,
		}
		assert.Equal(t, expectedPt, pt)
	})

	t.Run("git commit sha from trace overrides container tag", func(t *testing.T) {
		root := &pb.Span{
			Service:  "testsvc",
			Name:     "parent",
			TraceID:  1,
			SpanID:   1,
			Start:    time.Now().Add(-time.Second).UnixNano(),
			Duration: time.Millisecond.Nanoseconds(),
			Meta:     map[string]string{"env": "test", "version": "v1.0.1", "_dd.git.commit.sha": "abc123"},
		}
		chunk := testutil.TraceChunkWithSpan(root)
		// Only fill out the relevant fields for processedTrace().
		apiPayload := &api.Payload{
			TracerPayload: &pb.TracerPayload{
				Env:         "test",
				Hostname:    "test-host",
				ContainerID: "1",
				Chunks:      []*pb.TraceChunk{chunk},
				AppVersion:  "v1.0.1",
			},
			ClientDroppedP0s: 1,
		}
		pt := processedTrace(apiPayload, chunk, root, "abc", "def456", "")
		expectedPt := &traceutil.ProcessedTrace{
			TraceChunk:             chunk,
			Root:                   root,
			TracerEnv:              "test",
			TracerHostname:         "test-host",
			AppVersion:             "v1.0.1",
			GitCommitSha:           "abc123",
			ImageTag:               "abc",
			ClientDroppedP0sWeight: 1,
		}
		assert.Equal(t, expectedPt, pt)
	})

	t.Run("app version comes from container tag when not set in payload or span", func(t *testing.T) {
		root := &pb.Span{
			Service:  "testsvc",
			Name:     "parent",
			TraceID:  1,
			SpanID:   1,
			Start:    time.Now().Add(-time.Second).UnixNano(),
			Duration: time.Millisecond.Nanoseconds(),
		}
		chunk := testutil.TraceChunkWithSpan(root)
		apiPayload := &api.Payload{
			TracerPayload: &pb.TracerPayload{
				Env:         "test",
				Hostname:    "test-host",
				ContainerID: "1",
				Chunks:      []*pb.TraceChunk{chunk},
			},
			ClientDroppedP0s: 1,
		}
		pt := processedTrace(apiPayload, chunk, root, "img-from-ctag", "sha-from-ctag", "ver-from-ctag")
		assert.Equal(t, "ver-from-ctag", pt.AppVersion)
		assert.Equal(t, "sha-from-ctag", pt.GitCommitSha)
		assert.Equal(t, "img-from-ctag", pt.ImageTag)
	})

	t.Run("payload app version overrides container tag", func(t *testing.T) {
		root := &pb.Span{
			Service:  "testsvc",
			Name:     "parent",
			TraceID:  1,
			SpanID:   1,
			Start:    time.Now().Add(-time.Second).UnixNano(),
			Duration: time.Millisecond.Nanoseconds(),
		}
		chunk := testutil.TraceChunkWithSpan(root)
		apiPayload := &api.Payload{
			TracerPayload: &pb.TracerPayload{
				Env:         "test",
				Hostname:    "test-host",
				ContainerID: "1",
				Chunks:      []*pb.TraceChunk{chunk},
				AppVersion:  "payload-version",
			},
			ClientDroppedP0s: 1,
		}
		pt := processedTrace(apiPayload, chunk, root, "", "", "ctag-version")
		assert.Equal(t, "payload-version", pt.AppVersion)
	})

	t.Run("no results from container lookup", func(t *testing.T) {
		root := &pb.Span{
			Service:  "testsvc",
			Name:     "parent",
			TraceID:  1,
			SpanID:   1,
			Start:    time.Now().Add(-time.Second).UnixNano(),
			Duration: time.Millisecond.Nanoseconds(),
			Meta:     map[string]string{"env": "test", "version": "v1.0.1", "_dd.git.commit.sha": "abc123"},
		}
		chunk := testutil.TraceChunkWithSpan(root)
		cfg := config.New()
		cfg.ContainerTags = func(_ string) ([]string, error) {
			return nil, nil
		}
		// Only fill out the relevant fields for processedTrace().
		apiPayload := &api.Payload{
			TracerPayload: &pb.TracerPayload{
				Env:         "test",
				Hostname:    "test-host",
				ContainerID: "1",
				Chunks:      []*pb.TraceChunk{chunk},
				AppVersion:  "v1.0.1",
			},
			ClientDroppedP0s: 1,
		}
		pt := processedTrace(apiPayload, chunk, root, "", "", "")
		expectedPt := &traceutil.ProcessedTrace{
			TraceChunk:             chunk,
			Root:                   root,
			TracerEnv:              "test",
			TracerHostname:         "test-host",
			AppVersion:             "v1.0.1",
			GitCommitSha:           "abc123",
			ImageTag:               "",
			ClientDroppedP0sWeight: 1,
		}
		assert.Equal(t, expectedPt, pt)
	})
}

func TestUpdateAPIKey(t *testing.T) {
	cfg := config.New()
	cfg.Endpoints[0].APIKey = "test"
	ctx, cancel := context.WithCancel(t.Context())
	agnt := NewTestAgent(ctx, cfg, telemetry.NewNoopCollector())
	defer cancel()

	agnt.UpdateAPIKey("test", "foo")
	tw := agnt.TraceWriter.(*mockTraceWriter)
	assert.Equal(t, "foo", tw.apiKey)
}

func TestAgentWriteTagsBufferedChunks(t *testing.T) {
	tests := []struct {
		name             string
		containerID      string
		bufferEnabled    bool
		inputTags        map[string]string
		bufferReturnTags []string
		bufferReturnErr  error
		expectAsyncCall  bool
		verifyTags       func(t *testing.T, writtenTags map[string]string)
	}{
		{
			name:            "fast path no containerID",
			containerID:     "",
			bufferEnabled:   true,
			expectAsyncCall: false,
			verifyTags: func(t *testing.T, tags map[string]string) {
				assert.NotContains(t, tags, tagContainersTags)
			},
		},
		{
			name:            "fast path buffer disabled",
			containerID:     "cid-123",
			bufferEnabled:   false,
			expectAsyncCall: false,
			verifyTags: func(t *testing.T, tags map[string]string) {
				assert.NotContains(t, tags, tagContainersTags)
			},
		},
		{
			name:             "async enrichment success",
			containerID:      "cid-123",
			bufferEnabled:    true,
			bufferReturnTags: []string{"image:nginx", "env:prod"},
			expectAsyncCall:  true,
			verifyTags: func(t *testing.T, tags map[string]string) {
				assert.Contains(t, tags, tagContainersTags)
				assert.Equal(t, "image:nginx,env:prod", tags[tagContainersTags])
			},
		},
		{
			name:            "enrichment error",
			containerID:     "cid-123",
			bufferEnabled:   true,
			bufferReturnErr: errors.New("timeout"),
			expectAsyncCall: true,
			verifyTags: func(t *testing.T, tags map[string]string) {
				assert.NotContains(t, tags, tagContainersTags)
			},
		},
		{
			name:             "empty tags",
			containerID:      "cid-123",
			bufferEnabled:    true,
			bufferReturnTags: []string{},
			expectAsyncCall:  true,
			verifyTags: func(t *testing.T, tags map[string]string) {
				assert.NotContains(t, tags, tagContainersTags)
			},
		},
		{
			name:             "keeps other existing non containertags",
			containerID:      "cid-123",
			bufferEnabled:    true,
			inputTags:        map[string]string{"existing": "value"},
			bufferReturnTags: []string{"new:tag"},
			expectAsyncCall:  true,
			verifyTags: func(t *testing.T, tags map[string]string) {
				assert.Equal(t, "value", tags["existing"])
				assert.Equal(t, "new:tag", tags[tagContainersTags])
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockWriter := &mockTraceWriter{}
			mockBuffer := &mockContainerTagsBuffer{
				enabled:    tt.bufferEnabled,
				returnTags: tt.bufferReturnTags,
				pending:    tt.expectAsyncCall,
			}

			agent := &Agent{
				TraceWriter:         mockWriter,
				ContainerTagsBuffer: mockBuffer,
			}

			payload := &writer.SampledChunks{
				Size: 1024,
				TracerPayload: &pb.TracerPayload{
					ContainerID: tt.containerID,
					Tags:        tt.inputTags,
				},
			}

			agent.writeChunks(payload)

			assert.Len(t, mockWriter.payloads, 1, "should have written exactly 1 chunk")
			tt.verifyTags(t, mockWriter.payloads[0].TracerPayload.Tags)
			assert.Equal(t, tt.expectAsyncCall, mockBuffer.pending)
		})
	}
}

func TestAgentWriteTagsBufferedChunksV1(t *testing.T) {
	tests := []struct {
		name                  string
		containerID           string
		bufferEnabled         bool
		inputTags             map[string]string
		bufferReturnTags      []string
		bufferReturnErr       error
		expectAsyncCall       bool
		expectedContainerTags string
	}{
		{
			name:            "fast path no containerID",
			containerID:     "",
			bufferEnabled:   true,
			expectAsyncCall: false,
		},
		{
			name:            "fast path buffer disabled",
			containerID:     "cid-123",
			bufferEnabled:   false,
			expectAsyncCall: false,
		},
		{
			name:                  "async enrichment success",
			containerID:           "cid-123",
			bufferEnabled:         true,
			bufferReturnTags:      []string{"image:nginx", "env:prod"},
			expectAsyncCall:       true,
			expectedContainerTags: "image:nginx,env:prod",
		},
		{
			name:            "enrichment error",
			containerID:     "cid-123",
			bufferEnabled:   true,
			bufferReturnErr: errors.New("timeout"),
			expectAsyncCall: true,
		},
		{
			name:             "empty tags",
			containerID:      "cid-123",
			bufferEnabled:    true,
			bufferReturnTags: []string{},
			expectAsyncCall:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockWriter := &mockTraceWriter{}
			mockBuffer := &mockContainerTagsBuffer{
				enabled:    tt.bufferEnabled,
				returnTags: tt.bufferReturnTags,
				pending:    tt.expectAsyncCall,
			}

			agent := &Agent{
				TraceWriterV1:       mockWriter,
				ContainerTagsBuffer: mockBuffer,
			}

			payload := &writer.SampledChunksV1{
				TracerPayload: &idx.InternalTracerPayload{
					Strings:    idx.NewStringTable(),
					Attributes: make(map[uint32]*idx.AnyValue),
				},
			}
			for k, v := range tt.inputTags {
				payload.TracerPayload.SetStringAttribute(k, v)
			}
			if tt.containerID != "" {
				payload.TracerPayload.SetContainerID(tt.containerID)
			}
			agent.writeChunksV1(payload)

			assert.Len(t, mockWriter.payloadsV1, 1, "should have written exactly 1 chunk")
			tp := mockWriter.payloadsV1[0].TracerPayload
			containerTags, hasContainerTags := tp.GetAttributeAsString(tagContainersTags)
			if tt.expectedContainerTags == "" {
				assert.False(t, hasContainerTags)
			} else {
				assert.Equal(t, tt.expectedContainerTags, containerTags)
			}
			assert.Equal(t, tt.expectAsyncCall, mockBuffer.pending)
		})
	}
}

func TestTraceChunkContainsProbabilitySamplingV1(t *testing.T) {
	tests := map[string]struct {
		chunk    *idx.InternalTraceChunk
		expected bool
	}{
		"nil chunk": {
			chunk:    nil,
			expected: false,
		},
		"chunk with probability sampling mechanism": {
			chunk: func() *idx.InternalTraceChunk {
				strs := idx.NewStringTable()
				span := idx.NewInternalSpan(strs, &idx.Span{
					SpanID:      1,
					ServiceRef:  strs.Add("test-service"),
					NameRef:     strs.Add("test-name"),
					ResourceRef: strs.Add("test-resource"),
				})
				chunk := idx.NewInternalTraceChunk(
					strs,
					int32(sampler.PriorityAutoDrop),
					"",
					nil,
					[]*idx.InternalSpan{span},
					false,
					[]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16},
					0,
				)
				chunk.SetSamplingMechanism(probabilitySamplingV1)
				return chunk
			}(),
			expected: true,
		},
		"chunk without probability sampling mechanism": {
			chunk: func() *idx.InternalTraceChunk {
				strs := idx.NewStringTable()
				span := idx.NewInternalSpan(strs, &idx.Span{
					SpanID:      1,
					ServiceRef:  strs.Add("test-service"),
					NameRef:     strs.Add("test-name"),
					ResourceRef: strs.Add("test-resource"),
				})
				return idx.NewInternalTraceChunk(
					strs,
					int32(sampler.PriorityAutoDrop),
					"",
					nil,
					[]*idx.InternalSpan{span},
					false,
					[]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16},
					0,
				)
			}(),
			expected: false,
		},
		"chunk with different sampling mechanism": {
			chunk: func() *idx.InternalTraceChunk {
				strs := idx.NewStringTable()
				span := idx.NewInternalSpan(strs, &idx.Span{
					SpanID:      1,
					ServiceRef:  strs.Add("test-service"),
					NameRef:     strs.Add("test-name"),
					ResourceRef: strs.Add("test-resource"),
				})
				chunk := idx.NewInternalTraceChunk(
					strs,
					int32(sampler.PriorityAutoDrop),
					"",
					nil,
					[]*idx.InternalSpan{span},
					false,
					[]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16},
					0,
				)
				chunk.SetSamplingMechanism(8) // Different mechanism
				return chunk
			}(),
			expected: false,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			result := traceChunkContainsProbabilitySamplingV1(tt.chunk)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestWaitForStopped(t *testing.T) {
	cfg := config.New()
	cfg.Endpoints[0].APIKey = "test"
	cfg.ReceiverPort = 0
	cfg.ReceiverSocket = filepath.Join(t.TempDir(), "trace.sock")

	ctx, cancel := context.WithCancel(t.Context())
	agnt := NewTestAgent(ctx, cfg, telemetry.NewNoopCollector())

	go agnt.Run()

	// WaitForStopped should not return until we cancel the context.
	done := make(chan struct{})
	go func() {
		agnt.WaitForStopped(t.Context())
		close(done)
	}()

	select {
	case <-done:
		t.Fatal("WaitForStopped returned before context was cancelled")
	case <-time.After(50 * time.Millisecond):
		// expected: still blocked
	}

	cancel()

	select {
	case <-done:
		// expected: returned after cancel
	case <-time.After(5 * time.Second):
		t.Fatal("WaitForStopped did not return after context cancellation")
	}
}

func TestShutdownFlushSyncInSyncMode(t *testing.T) {
	// Verify that in sync mode, stats produced by the concentrator during
	// shutdown are flushed to the network. This is the bug that was fixed
	// by adding the FlushSync call in loop() between stopping stats
	// producers and stopping writers.

	received := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		select {
		case received <- struct{}{}:
		default:
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	cfg := config.New()
	cfg.Endpoints[0].APIKey = "test"
	cfg.Endpoints[0].Host = srv.URL
	cfg.ReceiverPort = 0
	cfg.ReceiverSocket = filepath.Join(t.TempDir(), "trace.sock")
	cfg.SynchronousFlushing = true
	cfg.StatsWriter = &config.WriterConfig{ConnectionLimit: 20, QueueSize: 20}
	cfg.BucketInterval = 2 * time.Second
	cfg.DefaultEnv = "test"
	cfg.Hostname = "testhost"

	ctx, cancel := context.WithCancel(t.Context())
	agnt := NewAgent(ctx, cfg, telemetry.NewNoopCollector(), &statsd.NoOpClient{}, gzip.NewComponent())

	// Use real Concentrator (backed by real StatsWriter) but mock trace writers.
	agnt.TraceWriter = &mockTraceWriter{apiKey: "test"}
	agnt.TraceWriterV1 = &mockTraceWriter{apiKey: "test"}

	go agnt.Run()

	// Send a trace payload so the concentrator has stats to flush.
	now := time.Now()
	span := &pb.Span{
		TraceID:  1,
		SpanID:   1,
		Service:  "test-service",
		Name:     "test-op",
		Resource: "/test",
		Start:    now.Add(-time.Second).UnixNano(),
		Duration: (500 * time.Millisecond).Nanoseconds(),
	}
	payload := &api.Payload{
		TracerPayload: testutil.TracerPayloadWithChunk(testutil.TraceChunkWithSpan(span)),
		Source:        info.NewReceiverStats(true).GetTagStats(info.Tags{}),
	}

	select {
	case agnt.In <- payload:
	case <-time.After(2 * time.Second):
		t.Fatal("Timeout sending payload to agent")
	}

	// Give the worker time to process the payload and feed the concentrator.
	time.Sleep(100 * time.Millisecond)

	// Trigger shutdown. The loop() shutdown sequence should:
	// 1. Drain workers
	// 2. Stop concentrator (flushes stats to StatsWriter buffer)
	// 3. FlushSync (sends buffer to our test server)
	// 4. Stop writers
	cancel()
	agnt.WaitForStopped(t.Context())

	select {
	case <-received:
		// Stats were flushed to the test server during shutdown.
	case <-time.After(5 * time.Second):
		t.Fatal("Stats were not flushed to the server during shutdown")
	}
}

// newForceFlushTestAgent returns a sync-flushing agent with a real concentrator
// and stats writer, pointed at an intake that counts stats requests. Trace
// writers are mocks.
func newForceFlushTestAgent(t *testing.T) (*Agent, *atomic.Int32) {
	var statsRequests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if r.URL.Path == "/api/v0.2/stats" {
			statsRequests.Add(1)
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	cfg := config.New()
	cfg.Endpoints[0].APIKey = "test"
	cfg.Endpoints[0].Host = srv.URL
	cfg.SynchronousFlushing = true
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	agnt := NewAgent(ctx, cfg, telemetry.NewNoopCollector(), &statsd.NoOpClient{}, gzip.NewComponent())
	agnt.TraceWriter = &mockTraceWriter{apiKey: "test"}
	agnt.TraceWriterV1 = &mockTraceWriter{apiKey: "test"}
	go agnt.StatsWriter.Run()
	t.Cleanup(agnt.StatsWriter.Stop)
	return agnt, &statsRequests
}

// TestForceFlushSyncSendsOpenStatsBuckets pins that ForceFlushSync sends the
// concentrator's open bucket, which FlushSync holds back, before returning.
func TestForceFlushSyncSendsOpenStatsBuckets(t *testing.T) {
	agnt, statsRequests := newForceFlushTestAgent(t)
	span := &pb.Span{
		Service: "svc", Name: "op", Resource: "res", TraceID: 1, SpanID: 1,
		Start: time.Now().UnixNano(), Duration: int64(time.Millisecond),
		Metrics: map[string]float64{"_top_level": 1},
	}
	agnt.Concentrator.Add(stats.Input{Traces: []traceutil.ProcessedTrace{{
		TraceChunk: &pb.TraceChunk{Spans: []*pb.Span{span}},
		Root:       span,
	}}})

	agnt.FlushSync()
	require.Zero(t, statsRequests.Load(), "precondition: FlushSync holds back the open bucket")

	agnt.ForceFlushSync()

	assert.Equal(t, int32(1), statsRequests.Load(), "ForceFlushSync must send the open bucket")
	assert.Equal(t, 2, agnt.TraceWriter.(*mockTraceWriter).flushed, "ForceFlushSync must flush the trace writer")
	assert.Equal(t, 2, agnt.TraceWriterV1.(*mockTraceWriter).flushed, "ForceFlushSync must flush the v1 trace writer")
}

// TestForceFlushSyncWithOtherConcentrator pins that ForceFlushSync still
// flushes the writers when the concentrator isn't a *stats.Concentrator, as
// when a caller disables stats computation.
func TestForceFlushSyncWithOtherConcentrator(t *testing.T) {
	agnt, statsRequests := newForceFlushTestAgent(t)
	agnt.Concentrator = &mockConcentrator{}

	agnt.ForceFlushSync()

	assert.Zero(t, statsRequests.Load())
	assert.Equal(t, 1, agnt.TraceWriter.(*mockTraceWriter).flushed)
	assert.Equal(t, 1, agnt.TraceWriterV1.(*mockTraceWriter).flushed)
}

// TestForceFlushSyncSendsOpenClientStatsBuckets pins that ForceFlushSync also
// sends the ClientStatsAggregator's open bucket (tracer-computed stats), which
// FlushSync holds back.
func TestForceFlushSyncSendsOpenClientStatsBuckets(t *testing.T) {
	agnt, statsRequests := newForceFlushTestAgent(t)
	agnt.Concentrator = &mockConcentrator{}
	agnt.ClientStatsAggregator.Start()
	t.Cleanup(agnt.ClientStatsAggregator.Stop)

	agnt.ClientStatsAggregator.In <- &pb.ClientStatsPayload{
		Hostname: "host", Env: "env", Version: "v1", Lang: "go",
		Stats: []*pb.ClientStatsBucket{{
			Start:    uint64(time.Now().UnixNano()),
			Duration: uint64(2 * time.Second),
			Stats:    []*pb.ClientGroupedStats{{Service: "svc", Name: "op", Resource: "res", Hits: 1}},
		}},
	}
	require.Never(t, func() bool {
		agnt.FlushSync()
		return statsRequests.Load() > 0
	}, 300*time.Millisecond, 20*time.Millisecond, "precondition: FlushSync holds back the open client stats bucket")

	agnt.ForceFlushSync()

	assert.Equal(t, int32(1), statsRequests.Load(), "ForceFlushSync must send the open client stats bucket")
}

func TestWaitForStoppedTimeout(t *testing.T) {
	cfg := config.New()
	cfg.Endpoints[0].APIKey = "test"
	cfg.ReceiverPort = 0
	cfg.ReceiverSocket = filepath.Join(t.TempDir(), "trace.sock")

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	agnt := NewTestAgent(ctx, cfg, telemetry.NewNoopCollector())

	go agnt.Run()

	// WaitForStopped with a short timeout should return context.DeadlineExceeded
	// while the agent is still running.
	waitCtx, waitCancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer waitCancel()
	err := agnt.WaitForStopped(waitCtx)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestEnrichTracesWithCtags(t *testing.T) {
	t.Run("sets_container_debug_when_debug_has_data", func(t *testing.T) {
		p := &writer.SampledChunks{
			TracerPayload: &pb.TracerPayload{ContainerID: "abc123"},
		}
		debug := &containertagsbuffer.DebugInfo{
			Error:                "timed out",
			LatencyMs:            150,
			WasBuffered:          true,
			BufferMs:             200,
			BufferEvictionReason: "timeout",
		}
		enrichTracesWithCtags(p, []string{"env:prod"}, nil, debug)
		require.NotNil(t, p.TracerPayload.ContainerDebug)
		assert.Equal(t, "timed out", p.TracerPayload.ContainerDebug.Error)
		assert.Equal(t, int64(150), p.TracerPayload.ContainerDebug.LatencyMs)
		assert.True(t, p.TracerPayload.ContainerDebug.WasBuffered)
		assert.Equal(t, int64(200), p.TracerPayload.ContainerDebug.BufferMs)
		assert.Equal(t, "timeout", p.TracerPayload.ContainerDebug.BufferEvictionReason)
		assert.Equal(t, "env:prod", p.TracerPayload.Tags[tagContainersTags])
	})

	t.Run("no_debug_when_nil", func(t *testing.T) {
		p := &writer.SampledChunks{
			TracerPayload: &pb.TracerPayload{ContainerID: "abc123"},
		}
		enrichTracesWithCtags(p, []string{"env:prod"}, nil, nil)
		assert.Nil(t, p.TracerPayload.ContainerDebug)
		assert.Equal(t, "env:prod", p.TracerPayload.Tags[tagContainersTags])
	})

	t.Run("no_debug_when_empty", func(t *testing.T) {
		p := &writer.SampledChunks{
			TracerPayload: &pb.TracerPayload{ContainerID: "abc123"},
		}
		enrichTracesWithCtags(p, []string{"env:prod"}, nil, &containertagsbuffer.DebugInfo{})
		assert.Nil(t, p.TracerPayload.ContainerDebug)
	})

	t.Run("debug_set_even_on_error", func(t *testing.T) {
		p := &writer.SampledChunks{
			TracerPayload: &pb.TracerPayload{ContainerID: "abc123"},
		}
		debug := &containertagsbuffer.DebugInfo{
			Error:       "resolution failed",
			WasBuffered: true,
		}
		enrichTracesWithCtags(p, nil, errors.New("resolution failed"), debug)
		require.NotNil(t, p.TracerPayload.ContainerDebug)
		assert.Equal(t, "resolution failed", p.TracerPayload.ContainerDebug.Error)
		// tags should not be set on error
		assert.Empty(t, p.TracerPayload.Tags)
	})
}

func TestEnrichTracesWithCtagsV1(t *testing.T) {
	t.Run("sets_container_debug_when_debug_has_data", func(t *testing.T) {
		strings := idx.NewStringTable()
		tp := &idx.InternalTracerPayload{Strings: strings}
		p := &writer.SampledChunksV1{TracerPayload: tp}
		debug := &containertagsbuffer.DebugInfo{
			Error:                "timed out",
			LatencyMs:            150,
			WasBuffered:          true,
			BufferMs:             200,
			BufferEvictionReason: "timeout",
		}
		enrichTracesWithCtagsV1(p, []string{"env:prod"}, nil, debug)
		require.NotNil(t, p.TracerPayload.ContainerDebug)
		assert.Equal(t, "timed out", strings.Get(p.TracerPayload.ContainerDebug.ErrorRef))
		assert.Equal(t, int64(150), p.TracerPayload.ContainerDebug.LatencyMs)
		assert.True(t, p.TracerPayload.ContainerDebug.WasBuffered)
		assert.Equal(t, int64(200), p.TracerPayload.ContainerDebug.BufferMs)
		assert.Equal(t, "timeout", strings.Get(p.TracerPayload.ContainerDebug.BufferEvictionReasonRef))
		val, ok := p.TracerPayload.GetAttributeAsString(tagContainersTags)
		require.True(t, ok)
		assert.Equal(t, "env:prod", val)
	})

	t.Run("no_debug_when_nil", func(t *testing.T) {
		strings := idx.NewStringTable()
		tp := &idx.InternalTracerPayload{Strings: strings}
		p := &writer.SampledChunksV1{TracerPayload: tp}
		enrichTracesWithCtagsV1(p, []string{"env:prod"}, nil, nil)
		assert.Nil(t, p.TracerPayload.ContainerDebug)
	})

	t.Run("no_debug_when_empty", func(t *testing.T) {
		strings := idx.NewStringTable()
		tp := &idx.InternalTracerPayload{Strings: strings}
		p := &writer.SampledChunksV1{TracerPayload: tp}
		enrichTracesWithCtagsV1(p, []string{"env:prod"}, nil, &containertagsbuffer.DebugInfo{})
		assert.Nil(t, p.TracerPayload.ContainerDebug)
	})

	t.Run("debug_set_even_on_error", func(t *testing.T) {
		strings := idx.NewStringTable()
		tp := &idx.InternalTracerPayload{Strings: strings}
		p := &writer.SampledChunksV1{TracerPayload: tp}
		debug := &containertagsbuffer.DebugInfo{
			Error:       "resolution failed",
			WasBuffered: true,
		}
		enrichTracesWithCtagsV1(p, nil, errors.New("resolution failed"), debug)
		require.NotNil(t, p.TracerPayload.ContainerDebug)
		assert.Equal(t, "resolution failed", strings.Get(p.TracerPayload.ContainerDebug.ErrorRef))
		// tags should not be set on error
		_, ok := p.TracerPayload.GetAttributeAsString(tagContainersTags)
		assert.False(t, ok)
	})
}

func TestProcessV1ChunkEnvAppVersionOverride(t *testing.T) {
	cfg := config.New()
	cfg.Endpoints[0].APIKey = "test"
	cfg.RareSamplerEnabled = false
	agent := NewTestAgent(t.Context(), cfg, telemetry.NewNoopCollector())

	strs := idx.NewStringTable()
	newChunk := func(id uint64, env, version string) *idx.InternalTraceChunk {
		c := spansToChunkV1(idx.NewInternalSpan(strs, &idx.Span{SpanID: id, ServiceRef: strs.Add("a"), NameRef: strs.Add("name"), ResourceRef: strs.Add("resource")}))
		c.Priority = 2 // user keep, so every chunk is forwarded
		if env != "" {
			c.SetEnv(env)
		}
		if version != "" {
			c.SetAppVersion(version)
		}
		return c
	}
	payload := &api.PayloadV1{Source: info.NewReceiverStats(true).GetTagStats(info.Tags{}), TracerPayload: &idx.InternalTracerPayload{
		Strings: strs,
		Chunks:  []*idx.InternalTraceChunk{newChunk(1, "PROD", "v2"), newChunk(2, "staging", ""), newChunk(3, "", "")},
	}}
	payload.TracerPayload.SetEnv("payload-env")
	payload.TracerPayload.SetAppVersion("v1")
	payload.TracerPayload.SetChunkEnvVersionOverridesEnabled(true)

	agent.ProcessV1(payload)
	mco := agent.Concentrator.(*mockConcentrator)
	require.Len(t, mco.statsV1, 1)
	traces := mco.statsV1[0].Traces
	require.Len(t, traces, 3)
	got := [][2]string{}
	for _, pt := range traces {
		got = append(got, [2]string{pt.TracerEnv, pt.AppVersion})
	}
	assert.ElementsMatch(t, [][2]string{{"prod", "v2"}, {"staging", "v1"}, {"payload-env", "v1"}}, got)

	// The forwarded payload keeps its payload-level env/version and the chunk attributes.
	payloads := agent.TraceWriterV1.(*mockTraceWriter).payloadsV1
	require.Len(t, payloads, 1)
	out := payloads[0].TracerPayload
	assert.Equal(t, "payload-env", out.Env())
	assert.Equal(t, "v1", out.AppVersion())
	envs := []string{}
	for _, c := range out.Chunks {
		envs = append(envs, c.Env())
	}
	assert.ElementsMatch(t, []string{"prod", "staging", ""}, envs)
}

// TestProcessV1ConvertedPayloadIgnoresChunkEnvVersionTags checks that legacy chunk tags
// carried as attributes on a converted payload do not override the payload env/version.
func TestProcessV1ConvertedPayloadIgnoresChunkEnvVersionTags(t *testing.T) {
	cfg := config.New()
	cfg.Endpoints[0].APIKey = "test"
	cfg.RareSamplerEnabled = false
	agent := NewTestAgent(t.Context(), cfg, telemetry.NewNoopCollector())

	legacy := &pb.TracerPayload{
		Env:        "prod",
		AppVersion: "v1",
		Chunks: []*pb.TraceChunk{{
			Priority: 2,
			Tags:     map[string]string{"env": "staging", "version": "v2"},
			Spans:    []*pb.Span{{TraceID: 1, SpanID: 1, Service: "svc", Name: "op", Resource: "res", Duration: 1}},
		}},
	}
	tp := api.ConvertToIdx(legacy, "v07-pb")
	require.False(t, tp.ChunkEnvVersionOverridesEnabled())
	require.Equal(t, "staging", tp.Chunks[0].Env(), "legacy chunk tags are kept as attributes")

	agent.ProcessV1(&api.PayloadV1{Source: info.NewReceiverStats(true).GetTagStats(info.Tags{}), TracerPayload: tp})

	mco := agent.Concentrator.(*mockConcentrator)
	require.Len(t, mco.statsV1, 1)
	require.Len(t, mco.statsV1[0].Traces, 1)
	pt := mco.statsV1[0].Traces[0]
	assert.Equal(t, "prod", pt.TracerEnv)
	assert.Equal(t, "v1", pt.AppVersion)

	payloads := agent.TraceWriterV1.(*mockTraceWriter).payloadsV1
	require.NotEmpty(t, payloads)
	assert.Equal(t, "prod", payloads[0].TracerPayload.Env())
	assert.Equal(t, "v1", payloads[0].TracerPayload.AppVersion())
	assert.Equal(t, "staging", payloads[0].TracerPayload.Chunks[0].Env(), "chunk env tag is not normalized or rewritten")
}

// TestProcessV1CanonicalizesChunkEnvVersion checks that a forwarded native v1 chunk drops an
// empty env override and carries the version used in stats through serialization.
func TestProcessV1CanonicalizesChunkEnvVersion(t *testing.T) {
	cfg := config.New()
	cfg.Endpoints[0].APIKey = "test"
	cfg.RareSamplerEnabled = false
	agent := NewTestAgent(t.Context(), cfg, telemetry.NewNoopCollector())

	strs := idx.NewStringTable()
	chunk := spansToChunkV1(idx.NewInternalSpan(strs, &idx.Span{SpanID: 1, ServiceRef: strs.Add("a"), NameRef: strs.Add("name"), ResourceRef: strs.Add("resource")}))
	chunk.Priority = 2
	chunk.SetEnv("") // empty: no override, dropped before forwarding
	chunk.SetAppVersion("v2")
	payload := &api.PayloadV1{Source: info.NewReceiverStats(true).GetTagStats(info.Tags{}), TracerPayload: &idx.InternalTracerPayload{
		Strings: strs,
		Chunks:  []*idx.InternalTraceChunk{chunk},
	}}
	payload.TracerPayload.SetEnv("payload-env")
	payload.TracerPayload.SetAppVersion("v1")
	payload.TracerPayload.SetChunkEnvVersionOverridesEnabled(true)

	agent.ProcessV1(payload)

	mco := agent.Concentrator.(*mockConcentrator)
	require.Len(t, mco.statsV1, 1)
	require.Len(t, mco.statsV1[0].Traces, 1)
	pt := mco.statsV1[0].Traces[0]
	assert.Equal(t, "payload-env", pt.TracerEnv, "an empty env attribute is no override")
	assert.Equal(t, "v2", pt.AppVersion)

	payloads := agent.TraceWriterV1.(*mockTraceWriter).payloadsV1
	require.Len(t, payloads, 1)
	out := payloads[0].TracerPayload

	// The forwarded chunk, once serialized, carries exactly the values used in stats.
	bts, err := pb.MarshalAgentPayload(&pb.AgentPayload{IdxTracerPayloads: []*idx.TracerPayload{out.ToProto()}})
	require.NoError(t, err)
	var decoded pb.AgentPayload
	require.NoError(t, proto.Unmarshal(bts, &decoded))
	require.Len(t, decoded.IdxTracerPayloads, 1)
	dtp := decoded.IdxTracerPayloads[0]
	require.Len(t, dtp.Chunks, 1)
	decodedValues := map[string][]string{}
	for k, v := range dtp.Chunks[0].Attributes {
		if name := dtp.Strings[k]; name == "env" || name == "version" {
			decodedValues[name] = append(decodedValues[name], dtp.Strings[v.GetStringValueRef()])
		}
	}
	assert.Equal(t, map[string][]string{"version": {"v2"}}, decodedValues)
}

// TestProcessV1ChunkEnvNormalizedToEmpty checks that a chunk env that normalizes to empty is
// no override: stats use the payload env and the forwarded chunk has no env attribute.
func TestProcessV1ChunkEnvNormalizedToEmpty(t *testing.T) {
	cfg := config.New()
	cfg.Endpoints[0].APIKey = "test"
	cfg.RareSamplerEnabled = false
	agent := NewTestAgent(t.Context(), cfg, telemetry.NewNoopCollector())

	strs := idx.NewStringTable()
	chunk := spansToChunkV1(idx.NewInternalSpan(strs, &idx.Span{SpanID: 1, ServiceRef: strs.Add("a"), NameRef: strs.Add("name"), ResourceRef: strs.Add("resource")}))
	chunk.Priority = 2
	chunk.SetEnv("!!!")
	payload := &api.PayloadV1{Source: info.NewReceiverStats(true).GetTagStats(info.Tags{}), TracerPayload: &idx.InternalTracerPayload{
		Strings: strs,
		Chunks:  []*idx.InternalTraceChunk{chunk},
	}}
	payload.TracerPayload.SetEnv("prod")
	payload.TracerPayload.SetChunkEnvVersionOverridesEnabled(true)

	agent.ProcessV1(payload)

	mco := agent.Concentrator.(*mockConcentrator)
	require.Len(t, mco.statsV1, 1)
	require.Len(t, mco.statsV1[0].Traces, 1)
	assert.Equal(t, "prod", mco.statsV1[0].Traces[0].TracerEnv)

	payloads := agent.TraceWriterV1.(*mockTraceWriter).payloadsV1
	require.Len(t, payloads, 1)
	bts, err := pb.MarshalAgentPayload(&pb.AgentPayload{IdxTracerPayloads: []*idx.TracerPayload{payloads[0].TracerPayload.ToProto()}})
	require.NoError(t, err)
	var decoded pb.AgentPayload
	require.NoError(t, proto.Unmarshal(bts, &decoded))
	require.Len(t, decoded.IdxTracerPayloads, 1)
	dtp := decoded.IdxTracerPayloads[0]
	require.Len(t, dtp.Chunks, 1)
	for k := range dtp.Chunks[0].Attributes {
		assert.NotEqual(t, "env", dtp.Strings[k], "the forwarded chunk has no env attribute")
	}
}
