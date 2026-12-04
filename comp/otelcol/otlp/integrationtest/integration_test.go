// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

// Include the zlib tag so the config-driven metrics compressor
// resolves to a real compressor. Without it the selector links its noop
// variant and metrics ship uncompressed ("identity") instead of zstd.
// TODO(OASIS-79): fix data race then remove !race
//go:build otlp && zlib && test && !race && !aix

package integrationtest

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	delegatedauthnoopfx "github.com/DataDog/datadog-agent/comp/core/delegatedauth/fx-noop"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tinylib/msgp/msgp"
	"go.opentelemetry.io/collector/confmap"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	apitrace "go.opentelemetry.io/otel/trace"
	"go.uber.org/fx"
	"google.golang.org/protobuf/proto"

	ddgostatsd "github.com/DataDog/datadog-go/v5/statsd"
	zstd "github.com/DataDog/zstd"

	agentConfig "github.com/DataDog/datadog-agent/cmd/otel-agent/config"
	"github.com/DataDog/datadog-agent/cmd/otel-agent/subcommands"
	agenttelemetryfx "github.com/DataDog/datadog-agent/comp/core/agenttelemetry/fx"
	coreconfig "github.com/DataDog/datadog-agent/comp/core/config"
	hostnameinterface "github.com/DataDog/datadog-agent/comp/core/hostname/hostnameinterface/def"
	hostnamemock "github.com/DataDog/datadog-agent/comp/core/hostname/hostnameinterface/mock"
	ipcfx "github.com/DataDog/datadog-agent/comp/core/ipc/fx"
	logdef "github.com/DataDog/datadog-agent/comp/core/log/def"
	logtrace "github.com/DataDog/datadog-agent/comp/core/log/fx-trace"
	pid "github.com/DataDog/datadog-agent/comp/core/pid/def"
	pidfx "github.com/DataDog/datadog-agent/comp/core/pid/fx"
	pidimpl "github.com/DataDog/datadog-agent/comp/core/pid/impl"
	secretsnoopfx "github.com/DataDog/datadog-agent/comp/core/secrets/fx-noop"
	sysprobeconfig "github.com/DataDog/datadog-agent/comp/core/sysprobeconfig/def"
	taggerfx "github.com/DataDog/datadog-agent/comp/core/tagger/fx"
	fxnoop "github.com/DataDog/datadog-agent/comp/core/telemetry/fx-noop"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	workloadmetafx "github.com/DataDog/datadog-agent/comp/core/workloadmeta/fx"
	statsd "github.com/DataDog/datadog-agent/comp/dogstatsd/statsd/def"
	statsdotel "github.com/DataDog/datadog-agent/comp/dogstatsd/statsd/otel"
	"github.com/DataDog/datadog-agent/comp/forwarder"
	defaultforwarder "github.com/DataDog/datadog-agent/comp/forwarder/defaultforwarder/def"
	orchestratormock "github.com/DataDog/datadog-agent/comp/forwarder/orchestrator/mock"
	logconfig "github.com/DataDog/datadog-agent/comp/logs/agent/config"
	inventoryagentfx "github.com/DataDog/datadog-agent/comp/metadata/inventoryagent/fx"
	collectorcontribFx "github.com/DataDog/datadog-agent/comp/otelcol/collector-contrib/fx"
	collectordef "github.com/DataDog/datadog-agent/comp/otelcol/collector/def"
	collectorfx "github.com/DataDog/datadog-agent/comp/otelcol/collector/fx"
	collectorimpl "github.com/DataDog/datadog-agent/comp/otelcol/collector/impl"
	converter "github.com/DataDog/datadog-agent/comp/otelcol/converter/def"
	converterfx "github.com/DataDog/datadog-agent/comp/otelcol/converter/fx"
	logsagentpipeline "github.com/DataDog/datadog-agent/comp/otelcol/logsagentpipeline/def"
	logsagentpipelinefx "github.com/DataDog/datadog-agent/comp/otelcol/logsagentpipeline/fx"
	"github.com/DataDog/datadog-agent/comp/otelcol/otlp/components/exporter/serializerexporter"
	"github.com/DataDog/datadog-agent/comp/otelcol/otlp/components/metricsclient"
	"github.com/DataDog/datadog-agent/comp/otelcol/otlp/testutil"
	logscompressionfx "github.com/DataDog/datadog-agent/comp/serializer/logscompression/fx"
	metricscompression "github.com/DataDog/datadog-agent/comp/serializer/metricscompression/def"
	metricscompressionfx "github.com/DataDog/datadog-agent/comp/serializer/metricscompression/fx"
	tracecomp "github.com/DataDog/datadog-agent/comp/trace"
	traceagentcomp "github.com/DataDog/datadog-agent/comp/trace/agent/impl"
	zstdfx "github.com/DataDog/datadog-agent/comp/trace/compression/fx-zstd"
	traceconfigdef "github.com/DataDog/datadog-agent/comp/trace/config/def"
	payloadmodifierfx "github.com/DataDog/datadog-agent/comp/trace/payload-modifier/fx"
	pkgconfigenv "github.com/DataDog/datadog-agent/pkg/config/env"
	pkgconfigmodel "github.com/DataDog/datadog-agent/pkg/config/model"
	pb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/trace"
	"github.com/DataDog/datadog-agent/pkg/serializer"
	"github.com/DataDog/datadog-agent/pkg/trace/telemetry"
	"github.com/DataDog/datadog-agent/pkg/util/compression"
	"github.com/DataDog/datadog-agent/pkg/util/defaultpaths"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
	"github.com/DataDog/datadog-agent/pkg/util/option"
)

func runTestOTelAgent(ctx context.Context, params *subcommands.GlobalParams, pidfilePath string) (*fx.App, error) {
	return fxutil.TestRunWithApp(
		forwarder.Bundle(defaultforwarder.NewParams()),
		delegatedauthnoopfx.Module(),
		logtrace.Module(),
		inventoryagentfx.Module(),
		workloadmetafx.Module(workloadmeta.NewParams()),
		fx.Supply(metricsclient.NewStatsdClientWrapper(&ddgostatsd.NoOpClient{})),
		fx.Provide(func(client *metricsclient.StatsdClientWrapper) statsd.Component {
			return statsdotel.NewOTelStatsd(client)
		}),
		sysprobeconfig.NoneModule(),
		ipcfx.ModuleReadWrite(),
		collectorfx.Module(collectorimpl.NewParams(false)),
		collectorcontribFx.Module(),
		converterfx.Module(),
		fx.Provide(func(cp converter.Component) confmap.Converter {
			return cp
		}),
		fx.Provide(func() (coreconfig.Component, error) {
			c, err := agentConfig.NewConfigComponent(context.Background(), "", params.ConfPaths)
			if err != nil {
				return nil, err
			}
			c.Set("otelcollector.enabled", true, pkgconfigmodel.SourceFile)
			c.Set("hostname", "otel-integration-test", pkgconfigmodel.SourceFile)
			pkgconfigenv.DetectFeatures(c)
			return c, nil
		}),
		fxutil.ProvideOptional[coreconfig.Component](),
		fx.Provide(func() []string {
			return append(params.ConfPaths, params.Sets...)
		}),
		fx.Provide(func(h hostnameinterface.Component) serializerexporter.SourceProviderFunc {
			return h.Get
		}),
		hostnamemock.MockModule(),
		secretsnoopfx.Module(),

		fx.Provide(func(_ coreconfig.Component) logdef.Params {
			return logdef.ForDaemon(params.LoggerName, "log_file", defaultpaths.GetDefaultOTelAgentLogFile())
		}),
		fx.Provide(func() logconfig.IntakeOrigin {
			return logconfig.DDOTIntakeOrigin
		}),
		logsagentpipelinefx.Module(),
		logscompressionfx.Module(),
		// Use the config-driven metrics compressor (comp/serializer/metricscompression/fx),
		// exactly as production DDOT wires it in cmd/otel-agent/subcommands/run/command.go.
		// The harness config comes from agentConfig.NewConfigComponent, which sets
		// serializer_compressor_kind=zstd, so metrics are compressed with zstd here too —
		// keeping the in-process metrics path faithful to production and exercising the
		// /api/v2/series zstd path per-PR (asserted below), not just in the e2e suite.
		metricscompressionfx.Module(),
		// For FX to provide the compression.Compressor interface (used by serializer.NewSerializer)
		// implemented by the metricsCompression.Component
		fx.Provide(func(c metricscompression.Component) compression.Compressor {
			return c
		}),
		fx.Provide(serializer.NewSerializer),
		// For FX to provide the serializer.MetricSerializer from the serializer.Serializer
		fx.Provide(func(s *serializer.Serializer) serializer.MetricSerializer {
			return s
		}),
		fx.Supply("test-host"),
		fx.Provide(func(c defaultforwarder.Component) (defaultforwarder.Forwarder, error) {
			return c, nil
		}),
		orchestratormock.MockModule(),
		pidfx.Module(),
		fx.Supply(pidimpl.NewParams(pidfilePath)),
		fx.Invoke(func(_ collectordef.Component, _ defaultforwarder.Forwarder, _ option.Option[logsagentpipeline.Component], _ pid.Component) {
		}),
		taggerfx.Module(),
		fxnoop.Module(),
		fx.Provide(func(cfg traceconfigdef.Component) telemetry.TelemetryCollector {
			return telemetry.NewCollector(cfg.Object())
		}),
		zstdfx.Module(),

		// ctx is required to be supplied from here, as Windows needs to inject its own context
		// to allow the agent to work as a service.
		fx.Provide(func() context.Context { return ctx }), // fx.Supply(ctx) fails with a missing type error.
		fx.Supply(&traceagentcomp.Params{
			CPUProfile:  "",
			MemProfile:  "",
			PIDFilePath: "",
		}),
		payloadmodifierfx.NilModule(),
		tracecomp.Bundle(),
		agenttelemetryfx.Module(),
	)
}

func TestIntegration(t *testing.T) {
	var app *fx.App
	var err error

	// 1. Set up mock Datadog server
	// See also https://github.com/DataDog/datadog-agent/blob/49c16e0d4deab396626238fa1d572b684475a53f/cmd/trace-agent/test/backend.go
	apmstatsRec := &testutil.HTTPRequestRecorderWithChan{Pattern: testutil.APMStatsEndpoint, ReqChan: make(chan []byte)}
	tracesRec := &testutil.HTTPRequestRecorderWithChan{Pattern: testutil.TraceEndpoint, ReqChan: make(chan []byte)}
	// Metrics from the datadog/connector flow through the serializer's compressor to
	// /api/v2/series and /api/beta/sketches; capture their Content-Encoding. These
	// handlers respond 200 immediately (unlike the blocking channel recorder used
	// for traces/stats) so the metrics forwarder doesn't pile up retries or stall
	// server.Close() while the traces/stats loop below is running.
	metricEncodings := make(chan string, 16)
	metricHandler := func(pattern string) testutil.OverwriteHandleFunc {
		return func() (string, http.HandlerFunc) {
			return pattern, func(w http.ResponseWriter, r *http.Request) {
				select {
				case metricEncodings <- r.Header.Get("Content-Encoding"):
				default:
				}
				w.WriteHeader(http.StatusOK)
			}
		}
	}
	server := testutil.DatadogServerMock(
		apmstatsRec.HandlerFunc,
		tracesRec.HandlerFunc,
		metricHandler(testutil.MetricV2Endpoint),
		metricHandler(testutil.SketchesMetricEndpoint),
	)
	defer server.Close()
	t.Setenv("SERVER_URL", server.URL)
	// TestSpan0 and TestSpan1 are sampled trace roots: both the trace-agent and the datadog connector must drop them,
	// through ignore_resources and filter_tags respectively.
	t.Setenv("DD_APM_IGNORE_RESOURCES", "^TestSpan0$")
	t.Setenv("DD_APM_FILTER_TAGS_REJECT", "filter.me:true")

	// 2. Start in-process collector
	params := &subcommands.GlobalParams{
		ConfPaths:  []string{"testdata/integration_test_config.yaml"},
		ConfigName: "datadog-otel",
		LoggerName: "OTELCOL",
	}
	pidfilePath := "test_pid"
	go func() {
		if app, err = runTestOTelAgent(context.Background(), params, pidfilePath); err != nil {
			log.Fatal("failed to start otel agent ", err)
		}
	}()
	waitForReadiness(t)

	// 3. Validate that pid file was created
	_, err = os.Stat(pidfilePath)
	require.NoError(t, err)

	// 3. Generate and send traces
	sendTraces(t)

	// 4. Validate traces and APM stats from the mock server
	// spans holds the resource name of every received span. The trace-agent
	// emits OTLP traffic as v1 (idx) tracer payloads by default and as legacy
	// tracer payloads when convert-traces is disabled, so both are read.
	var spans []string
	var stats []*pb.ClientGroupedStats

	// 3 sampled spans + APM stats on 8 spans are sent to datadog exporter (TestSpan0 and TestSpan1 are dropped).
	// Bail out rather than block forever: without a deadline a missing payload
	// turns a test failure into a CI job timeout.
	deadline := time.After(3 * time.Minute)
	for len(spans) < 3 || len(stats) < 8 {
		select {
		case <-deadline:
			t.Fatalf("timed out waiting for payloads: got %d/3 spans and %d/8 stats", len(spans), len(stats))
		case tracesBytes := <-tracesRec.ReqChan:
			// Traces are compressed with zstd (DDOT wires comp/trace/compression/fx-zstd).
			zr := getZstdReader(tracesBytes)
			slurp, err := io.ReadAll(zr)
			require.NoError(t, err)
			// Close immediately (not via defer): this runs once per loop iteration and
			// the reader is cgo-backed — deferring would pile up C allocations.
			require.NoError(t, zr.Close())
			var traces pb.AgentPayload
			require.NoError(t, proto.Unmarshal(slurp, &traces))
			assert.Empty(t, traces.TracerPayloads, "expected OTLP traces to be emitted as v1 (idx) payloads by default")
			assert.NotEmpty(t, traces.IdxTracerPayloads, "expected OTLP traces to be emitted as v1 (idx) payloads by default")
			for _, tps := range traces.IdxTracerPayloads {
				for _, chunks := range tps.Chunks {
					for _, span := range chunks.Spans {
						var resource string
						if ref := span.ResourceRef; int(ref) < len(tps.Strings) {
							resource = tps.Strings[ref]
						}
						spans = append(spans, resource)
					}
				}
			}

		case apmstatsBytes := <-apmstatsRec.ReqChan:
			gz := getGzipReader(t, apmstatsBytes)
			var spl pb.StatsPayload
			require.NoError(t, msgp.Decode(gz, &spl))
			for _, csps := range spl.Stats {
				for _, csbs := range csps.Stats {
					stats = append(stats, csbs.Stats...)
					for _, stat := range csbs.Stats {
						assert.True(t, strings.HasPrefix(stat.Resource, "TestSpan"))
						assert.NotEqual(t, "TestSpan0", stat.Resource)
						assert.NotEqual(t, "TestSpan1", stat.Resource)
						assert.Equal(t, uint64(1), stat.Hits)
						assert.Equal(t, uint64(1), stat.TopLevelHits)
						assert.Equal(t, "client", stat.SpanKind)
						assert.Equal(t, []string{"extra_peer_tag:tag_val", "peer.service:svc"}, stat.PeerTags)
					}
				}
			}
		}
	}

	// Verify we don't receive more than the expected numbers
	assert.Len(t, spans, 3)
	for _, resource := range spans {
		assert.NotEqual(t, "TestSpan0", resource)
		assert.NotEqual(t, "TestSpan1", resource)
	}
	assert.Len(t, stats, 8)

	// Validate metrics ship zstd on the wire too. The datadog/connector turns the
	// received spans into metrics that flow through the serializer's config-driven
	// compressor (zstd, wired via metricscompression/fx above, mirroring production)
	// to /api/v2/series or /api/beta/sketches. Both endpoints share the one
	// serializer compressor, so the Content-Encoding of whichever arrives first
	// proves it — it would be "deflate" (zlib) under the previous hardcoded default,
	// which is the regression this guards.
	select {
	case enc := <-metricEncodings:
		assert.Equal(t, "zstd", enc, "metric payloads (series/sketches) must be zstd-compressed on the wire")
	case <-time.After(90 * time.Second):
		t.Fatal("timed out waiting for a metric payload (series or sketches) from the datadog connector")
	}

	// Verify that DDOT stops gracefully
	stopCtx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	require.NoError(t, app.Stop(stopCtx))
}

func waitForReadiness(t *testing.T) {
	// Cap both the per-attempt backoff and the total wait: the exponential
	// backoff alone reaches 34 minutes by attempt 11, which burns a CI runner
	// instead of failing the test.
	deadline := time.Now().Add(2 * time.Minute)
	for i := 0; ; i++ {
		resp, err := http.Get("http://localhost:13133") // default addr of the OTel collector health check extension
		if resp != nil && resp.Body != nil {
			resp.Body.Close()
		}
		if err == nil && resp.StatusCode == 200 {
			return
		}
		log.Print("health check failed, retrying ", i, err, resp)
		if time.Now().After(deadline) {
			t.Fatalf("collector never became ready: %v", err)
		}
		backoff := time.Duration(math.Min(math.Pow(2, float64(i)), 10)) * time.Second
		time.Sleep(backoff)
	}
}

func sendTraces(t *testing.T) {
	ctx := context.Background()

	// Set up OTel-Go SDK and exporter
	traceExporter, err := otlptracegrpc.New(ctx, otlptracegrpc.WithInsecure())
	require.NoError(t, err)
	bsp := sdktrace.NewBatchSpanProcessor(traceExporter)
	r1, _ := resource.New(ctx, resource.WithAttributes(attribute.String("k8s.node.name", "aaaa")))
	r2, _ := resource.New(ctx, resource.WithAttributes(attribute.String("k8s.node.name", "bbbb")))
	tracerProvider := sdktrace.NewTracerProvider(
		sdktrace.WithSampler(sdktrace.AlwaysSample()),
		sdktrace.WithSpanProcessor(bsp),
		sdktrace.WithResource(r1),
	)
	tracerProvider2 := sdktrace.NewTracerProvider(
		sdktrace.WithSampler(sdktrace.AlwaysSample()),
		sdktrace.WithSpanProcessor(bsp),
		sdktrace.WithResource(r2),
	)
	otel.SetTracerProvider(tracerProvider)
	defer func() {
		require.NoError(t, tracerProvider.Shutdown(ctx))
		require.NoError(t, tracerProvider2.Shutdown(ctx))
	}()

	tracer := otel.Tracer("test-tracer")
	for i := 0; i < 10; i++ {
		_, span := tracer.Start(ctx, fmt.Sprintf("TestSpan%d", i), apitrace.WithSpanKind(apitrace.SpanKindClient))

		if i == 3 {
			// Send some traces from a different resource
			// This verifies that stats from different hosts don't accidentally create extraneous empty stats buckets
			otel.SetTracerProvider(tracerProvider2)
			tracer = otel.Tracer("test-tracer2")
		}
		// Only sample 5 out of the 10 spans
		if i < 5 {
			span.SetAttributes(attribute.Bool("sampled", true))
		}
		if i == 1 {
			span.SetAttributes(attribute.Bool("filter.me", true))
		}
		span.SetAttributes(attribute.String("peer.service", "svc"))
		span.SetAttributes(attribute.String("extra_peer_tag", "tag_val"))
		span.End()
	}
	time.Sleep(1 * time.Second)
}

func getGzipReader(t *testing.T, reqBytes []byte) io.Reader {
	buf := bytes.NewBuffer(reqBytes)
	reader, err := gzip.NewReader(buf)
	require.NoError(t, err)
	return reader
}

// getZstdReader decodes a zstd-compressed payload. DDOT compresses traces with
// zstd (comp/trace/compression/fx-zstd), so trace payloads must be read with this
// reader rather than getGzipReader. APM stats remain gzip-compressed.
//
// The returned io.ReadCloser is cgo-backed (a ZSTD_DStream* plus a buffer borrowed
// from a package-level sync.Pool); callers MUST Close() it once done reading, or
// each call leaks the C allocation and permanently drains a pooled buffer (the GC
// does not see the C memory, and the finalizer fallback does not return the buffer).
func getZstdReader(reqBytes []byte) io.ReadCloser {
	return zstd.NewReader(bytes.NewBuffer(reqBytes))
}
