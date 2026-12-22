// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package api

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"math"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/DataDog/datadog-go/v5/statsd"

	"github.com/DataDog/datadog-agent/pkg/opentelemetry-mapping-go/otlp/attributes"
	"github.com/DataDog/datadog-agent/pkg/opentelemetry-mapping-go/otlp/attributes/source"
	pb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/trace"
	"github.com/DataDog/datadog-agent/pkg/trace/api/internal/header"
	"github.com/DataDog/datadog-agent/pkg/trace/api/loader"
	"github.com/DataDog/datadog-agent/pkg/trace/config"
	"github.com/DataDog/datadog-agent/pkg/trace/info"
	"github.com/DataDog/datadog-agent/pkg/trace/log"
	"github.com/DataDog/datadog-agent/pkg/trace/sampler"
	"github.com/DataDog/datadog-agent/pkg/trace/semantics"
	"github.com/DataDog/datadog-agent/pkg/trace/timing"
	"github.com/DataDog/datadog-agent/pkg/trace/traceutil"
	"github.com/DataDog/datadog-agent/pkg/trace/traceutil/normalize"
	"github.com/DataDog/datadog-agent/pkg/trace/transform"

	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"
	"go.opentelemetry.io/collector/pdata/ptrace/ptraceotlp"
	semconv117 "go.opentelemetry.io/otel/semconv/v1.17.0"
	semconv127 "go.opentelemetry.io/otel/semconv/v1.27.0"
	semconv "go.opentelemetry.io/otel/semconv/v1.6.1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

// keyStatsComputed specifies the resource attribute key which indicates if stats have been
// computed for the resource spans.
const keyStatsComputed = "_dd.stats_computed"

// resolveClientComputedStats determines whether APM stats have already been computed for
// the given resource spans. The _dd.stats_computed resource attribute takes precedence over
// the HTTP header when explicitly set:
//   - true / any non-empty, non-"false" value → stats already computed (concentrator skips them)
//   - false (bool or string "false")           → force stats computation via concentrator
//
// When the attribute is absent, fromHeader (derived from Datadog-Client-Computed-Stats) is used.
func resolveClientComputedStats(attrs pcommon.Map, fromHeader bool) bool {
	_, ok := attrs.Get(keyStatsComputed)
	if !ok {
		return fromHeader
	}
	s := transform.GetOTelAttrVal(attrs, true, keyStatsComputed)
	return s != "" && s != "false"
}

var _ (ptraceotlp.GRPCServer) = (*OTLPReceiver)(nil)

// OTLPReceiver implements an OpenTelemetry Collector receiver which accepts incoming
// data on two ports for both plain HTTP and gRPC.
type OTLPReceiver struct {
	ptraceotlp.UnimplementedGRPCServer
	wg                 sync.WaitGroup      // waits for a graceful shutdown
	grpcsrv            *grpc.Server        // the running GRPC server on a started receiver, if enabled
	out                chan<- *Payload     // the outgoing payload channel
	conf               *config.AgentConfig // receiver config
	cidProvider        IDProvider          // container ID provider
	statsd             statsd.ClientInterface
	timing             timing.Reporter
	grpcMaxRecvMsgSize int
	isStopped          atomic.Bool
	mu                 sync.RWMutex
}

// NewOTLPReceiver returns a new OTLPReceiver which sends any incoming traces down the out channel.
func NewOTLPReceiver(out chan<- *Payload, cfg *config.AgentConfig, statsd statsd.ClientInterface, timing timing.Reporter) *OTLPReceiver {
	operationAndResourceNamesV2GateEnabled := !cfg.HasFeature("disable_operation_and_resource_name_logic_v2")
	operationAndResourceNamesV2GateEnabledVal := 0.0
	if operationAndResourceNamesV2GateEnabled {
		operationAndResourceNamesV2GateEnabledVal = 1.0
	}
	_ = statsd.Gauge("datadog.trace_agent.otlp.operation_and_resource_names_v2_gate_enabled", operationAndResourceNamesV2GateEnabledVal, nil, 1)

	spanNameAsResourceNameEnabledVal := 0.0
	if cfg.OTLPReceiver.SpanNameAsResourceName {
		log.Warnf("Detected SpanNameAsResourceName in config - this feature will be deprecated in a future version. Please remove it and set \"operation.name\" attribute on your spans instead. See the migration guide at https://docs.datadoghq.com/opentelemetry/guide/migrate/migrate_operation_names/")
		spanNameAsResourceNameEnabledVal = 1.0
	}
	_ = statsd.Gauge("datadog.trace_agent.otlp.span_name_as_resource_name_enabled", spanNameAsResourceNameEnabledVal, nil, 1)
	spanNameRemappingsEnabledVal := 0.0
	if len(cfg.OTLPReceiver.SpanNameRemappings) > 0 {
		log.Warnf("Detected SpanNameRemappings in config - this feature will be deprecated in a future version. Please remove it to access new operation name functionality. See the migration guide at https://docs.datadoghq.com/opentelemetry/guide/migrate/migrate_operation_names/")
		spanNameRemappingsEnabledVal = 1.0
	}
	_ = statsd.Gauge("datadog.trace_agent.otlp.span_name_remappings_enabled", spanNameRemappingsEnabledVal, nil, 1)
	computeTopLevelBySpanKindVal := 0.0
	if cfg.HasFeature("enable_otlp_compute_top_level_by_span_kind") {
		computeTopLevelBySpanKindVal = 1.0
	}
	_ = statsd.Gauge("datadog.trace_agent.otlp.compute_top_level_by_span_kind", computeTopLevelBySpanKindVal, nil, 1)
	enableReceiveResourceSpansV2Val := 1.0
	if cfg.HasFeature("disable_receive_resource_spans_v2") {
		enableReceiveResourceSpansV2Val = 0.0
	}
	_ = statsd.Gauge("datadog.trace_agent.otlp.enable_receive_resource_spans_v2", enableReceiveResourceSpansV2Val, nil, 1)
	enableContainerTagsV2Val := 1.0
	if cfg.HasFeature("disable_otlp_container_tags_v2") {
		enableContainerTagsV2Val = 0.0
	}
	_ = statsd.Gauge("datadog.trace_agent.otlp.enable_container_tags_v2", enableContainerTagsV2Val, nil, 1)
	grpcMaxRecvMsgSize := 10 * 1024 * 1024
	if cfg.OTLPReceiver.GrpcMaxRecvMsgSizeMib > 0 {
		grpcMaxRecvMsgSize = cfg.OTLPReceiver.GrpcMaxRecvMsgSizeMib * 1024 * 1024
	}
	return &OTLPReceiver{out: out, conf: cfg, cidProvider: NewContainerIDProviderFromConfig(cfg), statsd: statsd, timing: timing, grpcMaxRecvMsgSize: grpcMaxRecvMsgSize}
}

// Start starts the OTLPReceiver, if any of the servers were configured as active.
func (o *OTLPReceiver) Start() {
	cfg := o.conf.OTLPReceiver
	if cfg.GRPCPort == 0 {
		closeInheritedOTLPListener()
	} else {
		var ln net.Listener
		var err error
		// When using the trace-loader, the OTLP listener might be provided as an already opened file descriptor
		// so we try to get a listener from it, and fallback to listening on the given address if it fails
		if grpcFDStr, ok := os.LookupEnv("DD_OTLP_CONFIG_GRPC_FD"); ok {
			ln, err = loader.GetListenerFromFD(grpcFDStr, "otlp_conn")
			if err == nil {
				log.Debugf("Using OTLP listener from file descriptor %s", grpcFDStr)
			} else {
				log.Errorf("Error creating OTLP listener from file descriptor %s: %v", grpcFDStr, err)
			}
		}
		if ln == nil {
			// if the fd was not provided, or we failed to get a listener from it, listen on the given address
			ln, err = loader.GetTCPListener(net.JoinHostPort(cfg.BindHost, strconv.Itoa(cfg.GRPCPort)))
		}

		if err != nil {
			log.Criticalf("Error starting OpenTelemetry gRPC server: %v", err)
		} else {
			opts := []grpc.ServerOption{
				grpc.MaxRecvMsgSize(o.grpcMaxRecvMsgSize),
				grpc.MaxConcurrentStreams(1), // Each payload must be sent to processing stage before we decode the next.
			}

			// OTLP trace ingestion doesn't need generic gRPC metrics interceptors
			// since we collect business-specific metrics (spans, traces, payloads) via StatsD

			o.grpcsrv = grpc.NewServer(opts...)
			ptraceotlp.RegisterGRPCServer(o.grpcsrv, o)
			o.wg.Add(1)
			go func() {
				defer o.wg.Done()
				if err := o.grpcsrv.Serve(ln); err != nil {
					log.Criticalf("Error starting OpenTelemetry gRPC server: %v", err)
				}
			}()
			log.Debugf("Listening to core Agent for OTLP traces on internal gRPC port (http://%s:%d, internal use only). Check core Agent logs for information on the OTLP ingest status.", cfg.BindHost, cfg.GRPCPort)
		}
	}
}

// closeInheritedOTLPListener closes a listener inherited from the trace-loader so clients are refused rather than
// left waiting. The loader may read a different configuration and open the port when this receiver is disabled.
func closeInheritedOTLPListener() {
	grpcFDStr, ok := os.LookupEnv("DD_OTLP_CONFIG_GRPC_FD")
	if !ok {
		return
	}
	ln, err := loader.GetListenerFromFD(grpcFDStr, "otlp_conn")
	if err != nil {
		log.Errorf("Error closing unused OTLP listener from file descriptor %s: %v", grpcFDStr, err)
		return
	}
	ln.Close()
	log.Debugf("Closed unused OTLP listener from file descriptor %s", grpcFDStr)
}

// Stop stops any running server.
func (o *OTLPReceiver) Stop() {
	o.mu.Lock()
	defer o.mu.Unlock()

	if !o.isStopped.CompareAndSwap(false, true) {
		log.Warn("Stop called on already stopped OTLPReceiver")
		return
	}
	if o.grpcsrv != nil {
		go o.grpcsrv.Stop()
	}
	o.wg.Wait()
}

// Export implements ptraceotlp.Server
func (o *OTLPReceiver) Export(ctx context.Context, in ptraceotlp.ExportRequest) (ptraceotlp.ExportResponse, error) {
	defer o.timing.Since("datadog.trace_agent.otlp.process_grpc_request_ms", time.Now())
	md, _ := metadata.FromIncomingContext(ctx)
	_ = o.statsd.Count("datadog.trace_agent.otlp.payload", 1, tagsFromHeaders(http.Header(md)), 1)
	o.processRequest(ctx, http.Header(md), in)
	return ptraceotlp.NewExportResponse(), nil
}

func tagsFromHeaders(h http.Header) []string {
	tags := []string{"endpoint_version:opentelemetry_grpc_v1"}
	if v := fastHeaderGet(h, header.Lang); v != "" {
		tags = append(tags, "lang:"+v)
	}
	if v := fastHeaderGet(h, header.LangVersion); v != "" {
		tags = append(tags, "lang_version:"+v)
	}
	if v := fastHeaderGet(h, header.LangInterpreter); v != "" {
		tags = append(tags, "interpreter:"+v)
	}
	if v := fastHeaderGet(h, header.LangInterpreterVendor); v != "" {
		tags = append(tags, "lang_vendor:"+v)
	}
	return tags
}

// fastHeaderGet returns the given key from the header, avoiding the caonical transformation of key
// that is normally applied by http.Header.Get.
func fastHeaderGet(h http.Header, canonicalKey string) string {
	if h == nil {
		return ""
	}
	v, ok := h[canonicalKey]
	if !ok || len(v) == 0 {
		return ""
	}
	return v[0]
}

// processRequest processes the incoming request in.
func (o *OTLPReceiver) processRequest(ctx context.Context, header http.Header, in ptraceotlp.ExportRequest) {
	OTLPIngestAgentTracesRequests.Inc()
	OTLPIngestAgentTracesEvents.Add(float64(in.Traces().SpanCount()))
	for i := 0; i < in.Traces().ResourceSpans().Len(); i++ {
		rspans := in.Traces().ResourceSpans().At(i)
		_, err := o.ReceiveResourceSpans(ctx, rspans, header, nil)
		if err != nil {
			log.Warn(err)
		}
	}
}

// knuthFactor represents a large, prime number ideal for Knuth's Multiplicative Hashing.
// Warning: do not change this number. It is shared with other probabilistic samplers
// in the agent, the Datadog libraries, and in OpenTelemetry. This ensures consistency
// in a distributed system.
const knuthFactor = uint64(1111111111111111111)

// samplingRate returns the rate as defined by the probabilistic sampler.
func (o *OTLPReceiver) samplingRate() float64 {
	rate := o.conf.OTLPReceiver.ProbabilisticSampling / 100
	if rate <= 0 || rate >= 1 {
		// assume that the user wants to keep the trace since he has sent it from
		// his SDK and introduced no sampling mechanisms anywhere else.
		return 1
	}
	return rate
}

// sample returns the sampling priority to apply to a trace with the trace ID tid.
func (o *OTLPReceiver) sample(tid uint64) sampler.SamplingPriority {
	rate := o.samplingRate()
	if rate == 1 {
		return sampler.PriorityAutoKeep
	}
	// the trace ID (tid) is hashed using Knuth's multiplicative hash
	hash := tid * knuthFactor
	if hash < uint64(rate*math.MaxUint64) {
		// if the hash result falls into the rate percentage of the entire distribution
		// of possibly trace IDs (uint64), we sample it.
		return sampler.PriorityAutoKeep
	}
	return sampler.PriorityAutoDrop
}

// SetOTelAttributeTranslator sets the attribute translator to be used by this OTLPReceiver
func (o *OTLPReceiver) SetOTelAttributeTranslator(attrstrans *attributes.Translator) {
	o.conf.OTLPReceiver.AttributesTranslator = attrstrans
}

// ReceiveResourceSpans processes the given rspans and returns the source that it identified from processing them.
func (o *OTLPReceiver) ReceiveResourceSpans(ctx context.Context, rspans ptrace.ResourceSpans, httpHeader http.Header, hostFromAttributesHandler attributes.HostFromAttributesHandler) (source.Source, error) {
	o.mu.RLock()
	defer o.mu.RUnlock()

	if o.isStopped.Load() {
		return source.Source{}, errors.New("OTLPReceiver in trace agent is already stopped")
	}
	batches := splitResourceSpans(rspans)
	if batches == nil {
		p, src := o.convertResourceSpans(ctx, rspans, httpHeader, hostFromAttributesHandler)
		o.out <- p
		return src, nil
	}
	var src source.Source
	for _, batch := range batches {
		var p *Payload
		p, src = o.convertResourceSpans(ctx, newResourceSpansBatch(rspans, batch), httpHeader, hostFromAttributesHandler)
		o.out <- p
	}
	return src, nil
}

func (o *OTLPReceiver) convertResourceSpans(ctx context.Context, rspans ptrace.ResourceSpans, httpHeader http.Header, hostFromAttributesHandler attributes.HostFromAttributesHandler) (*Payload, source.Source) {
	if o.conf.HasFeature("disable_receive_resource_spans_v2") {
		return o.receiveResourceSpansV1(ctx, rspans, httpHeader, hostFromAttributesHandler)
	}
	return o.receiveResourceSpansV2(ctx, rspans, isHeaderTrue(header.ComputedStats, httpHeader.Get(header.ComputedStats)), hostFromAttributesHandler)
}

// maxCopiedAttributeBytesPerPayload bounds the estimated size of the resource and scope attributes that the
// conversion repeats on every span of one payload, as computed by copiedAttributeBytes.
const maxCopiedAttributeBytesPerPayload = 32 << 20

// copiedAttributeBytes estimates the memory that copying the attributes in m into the tags of one span takes.
func copiedAttributeBytes(m pcommon.Map) int {
	// entryOverhead approximates the map slot and string headers of one span tag.
	const entryOverhead = 64
	n := 0
	for k, v := range m.All() {
		n += entryOverhead + len(k)
		switch v.Type() {
		case pcommon.ValueTypeStr:
			n += len(v.Str())
		case pcommon.ValueTypeBytes:
			n += base64.StdEncoding.EncodedLen(v.Bytes().Len())
		case pcommon.ValueTypeMap, pcommon.ValueTypeSlice:
			n += len(v.AsString())
		default:
			n += 32
		}
	}
	return n
}

// spanIndex locates a span in a ResourceSpans.
type spanIndex struct{ scope, span int }

// splitResourceSpans returns nil if the spans of rspans can be converted into one payload within
// maxCopiedAttributeBytesPerPayload. Otherwise, it returns the spans in batches that each stay within that limit
// or hold a single span. The spans of a trace stay in one batch unless they exceed the limit on their own.
func splitResourceSpans(rspans ptrace.ResourceSpans) [][]spanIndex {
	resourceBytes := copiedAttributeBytes(rspans.Resource().Attributes())
	scopes := rspans.ScopeSpans()
	total := 0
	for i := range scopes.Len() {
		ss := scopes.At(i)
		total += (resourceBytes + copiedAttributeBytes(ss.Scope().Attributes())) * ss.Spans().Len()
	}
	if total <= maxCopiedAttributeBytesPerPayload {
		return nil
	}

	spanBytes := make([]int, scopes.Len())
	traceByID := make(map[uint64]int)
	var traces [][]spanIndex
	for i := range scopes.Len() {
		ss := scopes.At(i)
		spanBytes[i] = resourceBytes + copiedAttributeBytes(ss.Scope().Attributes())
		for j := range ss.Spans().Len() {
			traceID := transform.OTelTraceIDToUint64(ss.Spans().At(j).TraceID())
			t, ok := traceByID[traceID]
			if !ok {
				t = len(traces)
				traceByID[traceID] = t
				traces = append(traces, nil)
			}
			traces[t] = append(traces[t], spanIndex{scope: i, span: j})
		}
	}

	var batches [][]spanIndex
	var batch []spanIndex
	var batchBytes int
	for _, trace := range traces {
		traceBytes := 0
		for _, s := range trace {
			traceBytes += spanBytes[s.scope]
		}
		for k, s := range trace {
			// Keep the whole trace with the batch if it fits; past its first span, only a trace
			// that exceeds the limit on its own needs a new batch.
			next := spanBytes[s.scope]
			if k == 0 {
				next = traceBytes
			}
			if len(batch) > 0 && batchBytes+next > maxCopiedAttributeBytesPerPayload {
				batches = append(batches, batch)
				batch, batchBytes = nil, 0
			}
			batch = append(batch, s)
			batchBytes += spanBytes[s.scope]
		}
	}
	return append(batches, batch)
}

// newResourceSpansBatch returns a copy of rspans that holds only the spans in batch.
func newResourceSpansBatch(rspans ptrace.ResourceSpans, batch []spanIndex) ptrace.ResourceSpans {
	out := ptrace.NewResourceSpans()
	rspans.Resource().CopyTo(out.Resource())
	out.SetSchemaUrl(rspans.SchemaUrl())
	scope := -1
	var spans ptrace.SpanSlice
	for _, s := range batch {
		in := rspans.ScopeSpans().At(s.scope)
		if s.scope != scope {
			scope = s.scope
			ss := out.ScopeSpans().AppendEmpty()
			in.Scope().CopyTo(ss.Scope())
			ss.SetSchemaUrl(in.SchemaUrl())
			spans = ss.Spans()
		}
		in.Spans().At(s.span).CopyTo(spans.AppendEmpty())
	}
	return out
}

// otlpResourceV2 holds the resource-level values that receiveResourceSpansV2 computes from the
// resource of the received spans.
type otlpResourceV2 struct {
	src           source.Source
	otelres       pcommon.Resource // the resource, with its container attributes removed (in a copy if it is read-only), unless disable_otlp_container_tags_v2 is set
	hostname      string
	containerID   string
	env           string
	containerTags string
	tagstats      *info.TagStats
}

// resourceV2 computes the resource-level values of rspans for receiveResourceSpansV2.
func (o *OTLPReceiver) resourceV2(ctx context.Context, rspans ptrace.ResourceSpans, hostFromAttributesHandler attributes.HostFromAttributesHandler) otlpResourceV2 {
	otelres := rspans.Resource()

	// Get the hostname or set to empty if source is empty
	var hostname string
	src, srcok := o.conf.OTLPReceiver.AttributesTranslator.ResourceToSource(ctx, rspans.Resource(), transform.SignalTypeSet, hostFromAttributesHandler)
	if srcok {
		switch src.Kind {
		case source.HostnameKind:
			hostname = src.SourceIdentifier.Primary
		default:
			// We are not on a hostname (serverless), hence the hostname is empty
			hostname = ""
		}
	} else {
		// fallback hostname
		hostname = o.conf.Hostname
		src = source.Source{
			Kind:             source.HostnameKind,
			SourceIdentifier: source.SourceIdentifier{Primary: hostname},
		}
	}

	// Create a single accessor for all resource-level semantic lookups below, avoiding
	// repeated allocation of accessor objects for the same attribute map.
	resAccessor := semantics.NewPDataMapAccessor(otelres.Attributes())

	// Get container ID from OTel semantic conventions
	containerID := transform.LookupSemanticStringWithAccessor(resAccessor, semantics.ConceptContainerID, true)
	if containerID == "" && o.conf.HasFeature("disable_otlp_container_tags_v2") {
		containerID = transform.LookupSemanticStringWithAccessor(resAccessor, semantics.ConceptK8sPodUID, true)
	}

	// Get env from OTel semantic conventions
	env := transform.LookupSemanticStringWithAccessor(resAccessor, semantics.ConceptDeploymentEnv, true)

	// Get container tags from OTel semantic conventions
	var builder *strings.Builder
	if !o.conf.HasFeature("disable_otlp_container_tags_v2") {
		// As part of extracting container tags, we remove some of the corresponding resource attributes
		// from otelres so that OtelSpanToDDSpan does not duplicate them as span attributes.
		// Because otelres is immutable when this function is called from the Datadog exporter,
		// ConsumeContainerTagsFromResource will make a copy instead of modifying it in-place.
		var containerTagsMap map[string]string
		containerTagsMap, otelres = attributes.ConsumeContainerTagsFromResource(otelres)
		builder = flatten(containerTagsMap)
	} else {
		builder = flatten(attributes.ContainerTagsFromResourceAttributes(otelres.Attributes()))

		// Populate container tags by calling ContainerTags tagger from configuration
		if tags := getContainerTags(o.conf.ContainerTags, containerID); tags != "" {
			appendTags(builder, tags)
		} else {
			// we couldn't obtain any container tags
			if src.Kind == source.AWSECSFargateKind {
				// but we have some information from the source provider that we can add
				appendTags(builder, src.Tag())
			}
		}
	}

	lang := transform.GetOTelAttrVal(otelres.Attributes(), true, string(semconv.TelemetrySDKLanguageKey))
	tagstats := &info.TagStats{
		Tags: info.Tags{
			Lang:            lang,
			TracerVersion:   "otlp-" + transform.GetOTelAttrVal(otelres.Attributes(), true, string(semconv.TelemetrySDKVersionKey)),
			EndpointVersion: "opentelemetry_grpc_v1",
		},
		Stats: info.NewStats(),
	}
	return otlpResourceV2{
		src:           src,
		otelres:       otelres,
		hostname:      hostname,
		containerID:   containerID,
		env:           env,
		containerTags: builder.String(),
		tagstats:      tagstats,
	}
}

// countSpansAndTraces reports the number of received spans and traces.
func (o *OTLPReceiver) countSpansAndTraces(tagstats *info.TagStats, spancount int64, tracecount int) {
	tags := tagstats.AsTags()
	_ = o.statsd.Count("datadog.trace_agent.otlp.spans", spancount, tags, 1)
	_ = o.statsd.Count("datadog.trace_agent.otlp.traces", int64(tracecount), tags, 1)
}

// receiveResourceSpansV2 converts rspans into a payload.
func (o *OTLPReceiver) receiveResourceSpansV2(ctx context.Context, rspans ptrace.ResourceSpans, clientComputedStats bool, hostFromAttributesHandler attributes.HostFromAttributesHandler) (*Payload, source.Source) {
	res := o.resourceV2(ctx, rspans, hostFromAttributesHandler)
	otelres := res.otelres

	tracesByID := make(map[uint64]pb.Trace)
	priorityByID := make(map[uint64]sampler.SamplingPriority)
	var spancount int64
	for i := 0; i < rspans.ScopeSpans().Len(); i++ {
		libspans := rspans.ScopeSpans().At(i)
		for j := 0; j < libspans.Spans().Len(); j++ {
			otelspan := libspans.Spans().At(j)
			spancount++
			traceID := transform.OTelTraceIDToUint64(otelspan.TraceID())
			if tracesByID[traceID] == nil {
				tracesByID[traceID] = pb.Trace{}
			}
			ddspan := transform.OtelSpanToDDSpan(otelspan, otelres, libspans.Scope(), o.conf)

			if p, ok := semantics.LookupFloat64(semantics.DefaultRegistry(), semantics.NewMetricsMapAccessor(ddspan.Metrics), semantics.ConceptSamplingPriority); ok {
				priorityByID[traceID] = sampler.SamplingPriority(p)
			}
			tracesByID[traceID] = append(tracesByID[traceID], ddspan)
		}
	}

	o.countSpansAndTraces(res.tagstats, spancount, len(tracesByID))
	p := Payload{
		Source:                 res.tagstats,
		ClientComputedStats:    resolveClientComputedStats(otelres.Attributes(), clientComputedStats),
		ClientComputedTopLevel: o.conf.HasFeature("enable_otlp_compute_top_level_by_span_kind"),
		TracerPayload: &pb.TracerPayload{
			Hostname:      res.hostname,
			Chunks:        o.createChunks(tracesByID, priorityByID),
			Env:           res.env,
			ContainerID:   res.containerID,
			LanguageName:  res.tagstats.Lang,
			TracerVersion: res.tagstats.TracerVersion,
		},
	}

	if len(res.containerTags) > 0 {
		p.TracerPayload.Tags = map[string]string{
			tagContainersTags: res.containerTags,
		}
	}
	return &p, res.src
}

// receiveResourceSpansV1 converts rspans into a payload with the legacy OTLP receiver, which is used
// when the disable_receive_resource_spans_v2 feature is set.
func (o *OTLPReceiver) receiveResourceSpansV1(ctx context.Context, rspans ptrace.ResourceSpans, httpHeader http.Header, hostFromAttributesHandler attributes.HostFromAttributesHandler) (*Payload, source.Source) {
	// each rspans is coming from a different resource and should be considered
	// a separate payload; typically there is only one item in this slice
	src, srcok := o.conf.OTLPReceiver.AttributesTranslator.ResourceToSource(ctx, rspans.Resource(), transform.SignalTypeSet, hostFromAttributesHandler)
	hostFromMap := func(m map[string]string, key string) {
		// hostFromMap sets the hostname to m[key] if it is set.
		if v, ok := m[key]; ok {
			src = source.Source{
				Kind:             source.HostnameKind,
				SourceIdentifier: source.SourceIdentifier{Primary: v},
			}
			srcok = true
		}
	}

	attr := rspans.Resource().Attributes()
	rattr := make(map[string]string, attr.Len())
	attr.Range(func(k string, v pcommon.Value) bool {
		rattr[k] = v.AsString()
		return true
	})
	if !srcok {
		hostFromMap(rattr, "_dd.hostname")
	}
	_, env := transform.GetFirstFromMap(rattr, string(semconv127.DeploymentEnvironmentNameKey), string(semconv.DeploymentEnvironmentKey))
	lang := rattr[string(semconv.TelemetrySDKLanguageKey)]
	if lang == "" {
		lang = fastHeaderGet(httpHeader, header.Lang)
	}
	_, containerID := transform.GetFirstFromMap(rattr, string(semconv.ContainerIDKey), string(semconv.K8SPodUIDKey))
	if containerID == "" {
		containerID = o.cidProvider.GetContainerID(ctx, httpHeader)
	}
	tagstats := &info.TagStats{
		Tags: info.Tags{
			Lang:            lang,
			LangVersion:     fastHeaderGet(httpHeader, header.LangVersion),
			Interpreter:     fastHeaderGet(httpHeader, header.LangInterpreter),
			LangVendor:      fastHeaderGet(httpHeader, header.LangInterpreterVendor),
			TracerVersion:   "otlp-" + rattr[string(semconv.TelemetrySDKVersionKey)],
			EndpointVersion: "opentelemetry_grpc_v1",
		},
		Stats: info.NewStats(),
	}
	tracesByID := make(map[uint64]pb.Trace)
	priorityByID := make(map[uint64]sampler.SamplingPriority)
	var spancount int64
	for i := 0; i < rspans.ScopeSpans().Len(); i++ {
		libspans := rspans.ScopeSpans().At(i)
		lib := libspans.Scope()
		for j := 0; j < libspans.Spans().Len(); j++ {
			spancount++
			span := libspans.Spans().At(j)
			traceID := transform.OTelTraceIDToUint64(span.TraceID())
			if tracesByID[traceID] == nil {
				tracesByID[traceID] = pb.Trace{}
			}
			ddspan := o.convertSpan(rspans.Resource(), lib, span)
			if !srcok {
				// if we didn't find a hostname at the resource level
				// try and see if the span has a hostname set
				hostFromMap(ddspan.Meta, "_dd.hostname")
			}
			if env == "" {
				// no env at resource level, try the first span
				if v := ddspan.Meta["env"]; v != "" {
					env = v
				}
			}
			if containerID == "" {
				// no cid at resource level, grab what we can
				_, containerID = transform.GetFirstFromMap(ddspan.Meta, string(semconv.ContainerIDKey), string(semconv.K8SPodUIDKey))
			}
			if p, ok := ddspan.Metrics["_sampling_priority_v1"]; ok {
				priorityByID[traceID] = sampler.SamplingPriority(p)
			}
			tracesByID[traceID] = append(tracesByID[traceID], ddspan)
		}
	}
	tags := tagstats.AsTags()
	_ = o.statsd.Count("datadog.trace_agent.otlp.spans", spancount, tags, 1)
	_ = o.statsd.Count("datadog.trace_agent.otlp.traces", int64(len(tracesByID)), tags, 1)
	p := Payload{
		Source:                 tagstats,
		ClientComputedStats:    rattr[keyStatsComputed] != "" || isHeaderTrue(header.ComputedStats, httpHeader.Get(header.ComputedStats)),
		ClientComputedTopLevel: o.conf.HasFeature("enable_otlp_compute_top_level_by_span_kind") || isHeaderTrue(header.ComputedTopLevel, httpHeader.Get(header.ComputedTopLevel)),
	}
	if env == "" {
		env = o.conf.DefaultEnv
	}

	// Get the hostname or set to empty if source is empty
	var hostname string
	if srcok {
		switch src.Kind {
		case source.HostnameKind:
			hostname = src.SourceIdentifier.Primary
		default:
			// We are not on a hostname (serverless), hence the hostname is empty
			hostname = ""
		}
	} else {
		// fallback hostname
		hostname = o.conf.Hostname
		src = source.Source{
			Kind:             source.HostnameKind,
			SourceIdentifier: source.SourceIdentifier{Primary: hostname},
		}
	}
	p.TracerPayload = &pb.TracerPayload{
		Hostname:        hostname,
		Chunks:          o.createChunks(tracesByID, priorityByID),
		Env:             normalize.NormalizeTagValue(env),
		ContainerID:     containerID,
		LanguageName:    tagstats.Lang,
		LanguageVersion: tagstats.LangVersion,
		TracerVersion:   tagstats.TracerVersion,
	}
	ctags := attributes.ContainerTagsFromResourceAttributes(attr)
	payloadTags := flatten(ctags)
	if tags := getContainerTags(o.conf.ContainerTags, containerID); tags != "" {
		appendTags(payloadTags, tags)
	} else {
		// we couldn't obtain any container tags
		if src.Kind == source.AWSECSFargateKind {
			// but we have some information from the source provider that we can add
			appendTags(payloadTags, src.Tag())
		}
	}
	if payloadTags.Len() > 0 {
		p.TracerPayload.Tags = map[string]string{
			tagContainersTags: payloadTags.String(),
		}
	}

	return &p, src
}

func appendTags(str *strings.Builder, tags string) {
	if str.Len() > 0 {
		str.WriteByte(',')
	}
	str.WriteString(tags)
}

func flatten(m map[string]string) *strings.Builder {
	var str strings.Builder
	for k, v := range m {
		if str.Len() > 0 {
			str.WriteByte(',')
		}
		str.WriteString(k)
		str.WriteString(":")
		str.WriteString(v)
	}
	return &str
}

// createChunks creates a set of pb.TraceChunk's based on two maps:
// - a map from trace ID to the spans sharing that trace ID
// - a map of user-set sampling priorities by trace ID, if set
func (o *OTLPReceiver) createChunks(tracesByID map[uint64]pb.Trace, prioritiesByID map[uint64]sampler.SamplingPriority) []*pb.TraceChunk {
	traceChunks := make([]*pb.TraceChunk, 0, len(tracesByID))
	for k, spans := range tracesByID {
		if len(spans) == 0 {
			continue
		}
		rate := strconv.FormatFloat(o.samplingRate(), 'f', 2, 64)
		chunk := &pb.TraceChunk{
			Tags:  map[string]string{"_dd.otlp_sr": rate},
			Spans: spans,
		}
		if o.conf.ProbabilisticSamplerEnabled {
			// SamplingPriority is not related to the decision of ProbabilisticSampler and ErrorsSampler.
			chunk.Priority = int32(sampler.PriorityNone)
			// Skip making a sampling decision at this point.
			// Either ProbabilisticSampler enabled by this config or ErrorsSampler will decide.
			traceChunks = append(traceChunks, chunk)
			continue
		}
		p, hasPriority := prioritiesByID[k]
		decided, decisionMaker := o.decideChunkSampling(k, hasPriority, int32(p), func() (string, bool) {
			return tracerDecisionMaker(spans)
		})
		// `_dd.p.dm` must not be set even if a drop decision is applied to the trace here.
		// Traces with a drop decision by the OTLPReceiver's probabilistic sampler are re-evaluated by ErrorsSampler later.
		if isKeepPriority(decided) {
			traceutil.SetMeta(spans[0], string(semantics.ConceptDDDecisionMaker), decisionMaker)
		}
		chunk.Priority = decided
		traceChunks = append(traceChunks, chunk)
	}
	return traceChunks
}

// isKeepPriority reports whether the sampling priority p keeps the trace, like
// sampler.SamplingPriority.IsKeep, without truncating a priority that doesn't fit in it.
func isKeepPriority(p int32) bool {
	return p >= math.MinInt8 && p <= math.MaxInt8 && sampler.SamplingPriority(p).IsKeep()
}

// decideChunkSampling determines the sampling priority and decision maker for an OTLP trace chunk
// when ProbabilisticSamplerEnabled is false.
func (o *OTLPReceiver) decideChunkSampling(traceID uint64, hasPriority bool, priority int32, tracerDM func() (string, bool)) (int32, string) {
	if hasPriority {
		if dm, ok := tracerDM(); ok {
			// the sampling decision was made upstream by a Datadog SDK exporting OTLP
			// (e.g. remote or adaptive sampling rules); preserve its decision maker.
			return priority, dm
		}
		// a manual decision has been made by the user
		return priority, "-4"
	}
	// we use the probabilistic sampler to decide
	return int32(o.sample(traceID)), "-9"
}

// tracerDecisionMaker returns the sampling decision maker set upstream by the tracer on
// any span of the chunk, either as a `_dd.p.dm` attribute or, failing that, as the `t.dm`
// field of the `dd` member of the W3C tracestate. Only well-formed values are returned.
// Any decision maker is preferred over "-0", the tracer's startup fallback, which is returned
// only when no other decision maker is present.
func tracerDecisionMaker(spans pb.Trace) (string, bool) {
	fallback, hasFallback := "", false
	// consider reports whether dm is a real decision, remembering the first mechanism 0 one as the fallback.
	consider := func(dm string, mechanism uint64) bool {
		if mechanism != 0 {
			return true
		}
		if !hasFallback {
			fallback, hasFallback = dm, true
		}
		return false
	}
	for _, s := range spans {
		if dm, ok := s.Meta[string(semantics.ConceptDDDecisionMaker)]; ok {
			if mechanism, ok := decisionMakerMechanism(dm); ok && consider(dm, mechanism) {
				return dm, true
			}
		}
	}
	for _, s := range spans {
		if dm, mechanism, ok := decisionMakerFromTracestate(s.Meta["w3c.tracestate"]); ok && consider(dm, mechanism) {
			return dm, true
		}
	}
	return fallback, hasFallback
}

// decisionMakerFromTracestate extracts `t.dm` and its sampling mechanism from the `dd` member of a
// W3C tracestate, e.g. "dd=s:2;t.dm:-12,other=value" yields "-12" and 12.
func decisionMakerFromTracestate(ts string) (string, uint64, bool) {
	for ts != "" {
		var member string
		member, ts, _ = strings.Cut(ts, ",")
		key, value, ok := strings.Cut(strings.TrimSpace(member), "=")
		if !ok || key != "dd" {
			continue
		}
		for value != "" {
			var field string
			field, value, _ = strings.Cut(value, ";")
			if dm, ok := strings.CutPrefix(field, "t.dm:"); ok {
				if mechanism, ok := decisionMakerMechanism(dm); ok {
					return dm, mechanism, true
				}
			}
		}
		return "", 0, false
	}
	return "", 0, false
}

// decisionMakerMechanism parses a sampling decision maker, "-" followed by digits, into its sampling
// mechanism. It reports false when dm isn't well-formed or its mechanism doesn't fit in a uint32, as
// the V1 conversion paths require. Mechanism 0 ("-0") is the tracer's startup fallback.
func decisionMakerMechanism(dm string) (uint64, bool) {
	digits, ok := strings.CutPrefix(dm, "-")
	if !ok {
		return 0, false
	}
	mechanism, err := strconv.ParseUint(digits, 10, 32)
	return mechanism, err == nil
}

// convertSpan converts the span in to a Datadog span, and uses the res resource and the lib instrumentation
// library attributes to further augment it.
func (o *OTLPReceiver) convertSpan(res pcommon.Resource, lib pcommon.InstrumentationScope, in ptrace.Span) *pb.Span {
	traceID := [16]byte(in.TraceID())
	span := &pb.Span{
		TraceID:  transform.OTelTraceIDToUint64(traceID),
		SpanID:   transform.OTelSpanIDToUint64(in.SpanID()),
		ParentID: transform.OTelSpanIDToUint64(in.ParentSpanID()),
		Start:    int64(in.StartTimestamp()),
		Duration: int64(in.EndTimestamp()) - int64(in.StartTimestamp()),
		Meta:     make(map[string]string, res.Attributes().Len()),
		Metrics:  map[string]float64{},
	}
	res.Attributes().Range(func(k string, v pcommon.Value) bool {
		transform.SetMetaOTLP(span, k, v.AsString())
		return true
	})

	spanKind := in.Kind()
	if o.conf.HasFeature("enable_otlp_compute_top_level_by_span_kind") {
		computeTopLevelAndMeasured(span, spanKind)
	}

	transform.SetMetaOTLP(span, "otel.trace_id", hex.EncodeToString(traceID[:]))
	transform.SetMetaOTLP(span, "span.kind", transform.OTelSpanKindName(spanKind))
	if _, ok := span.Meta["version"]; !ok {
		if ver, ok := res.Attributes().Get(string(semconv.ServiceVersionKey)); ok && ver.AsString() != "" {
			transform.SetMetaOTLP(span, "version", ver.AsString())
		}
	}
	if in.Events().Len() > 0 {
		span.SpanEvents = transform.OTelSpanEventsToDD(in.Events())
	}
	transform.TagSpanIfContainsExceptionEvent(in, span)
	if in.Links().Len() > 0 {
		span.SpanLinks = transform.OTelSpanLinksToDD(in.Links())
	}

	var gotMethodFromNewConv bool
	var gotStatusCodeFromNewConv bool

	in.Attributes().Range(func(k string, v pcommon.Value) bool {
		switch v.Type() {
		case pcommon.ValueTypeDouble:
			transform.SetMetricOTLP(span, k, v.Double())
			dropResourceMetaOverriddenBySpanMetric(span, res, k)
		case pcommon.ValueTypeInt:
			transform.SetMetricOTLP(span, k, float64(v.Int()))
			dropResourceMetaOverriddenBySpanMetric(span, res, k)
		default:
			if v.Type() == pcommon.ValueTypeBytes && transform.SetMetaStructOTLP(span, k, v) {
				break
			}
			// Exclude Datadog APM conventions.
			// These are handled below explicitly.
			if k != "http.method" && k != "http.status_code" {
				transform.SetMetaOTLP(span, k, v.AsString())
			}
		}

		// `http.method` was renamed to `http.request.method` in the HTTP stabilization from v1.23.
		// See https://opentelemetry.io/docs/specs/semconv/http/migration-guide/#summary-of-changes
		// `http.method` is also the Datadog APM convention for the HTTP method.
		// We check both conventions and use the new one if it is present.
		// See https://datadoghq.atlassian.net/wiki/spaces/APM/pages/2357395856/Span+attributes#[inlineExtension]HTTP
		if k == "http.request.method" {
			gotMethodFromNewConv = true
			transform.SetMetaOTLP(span, "http.method", v.AsString())
		} else if k == "http.method" && !gotMethodFromNewConv {
			transform.SetMetaOTLP(span, "http.method", v.AsString())
		}

		// `http.status_code` was renamed to `http.response.status_code` in the HTTP stabilization from v1.23.
		// See https://opentelemetry.io/docs/specs/semconv/http/migration-guide/#summary-of-changes
		// `http.status_code` is also the Datadog APM convention for the HTTP status code.
		// We check both conventions and use the new one if it is present.
		// See https://datadoghq.atlassian.net/wiki/spaces/APM/pages/2357395856/Span+attributes#[inlineExtension]HTTP
		if k == "http.response.status_code" {
			gotStatusCodeFromNewConv = true
			transform.SetMetaOTLP(span, "http.status_code", v.AsString())
		} else if k == "http.status_code" && !gotStatusCodeFromNewConv {
			transform.SetMetaOTLP(span, "http.status_code", v.AsString())
		}

		return true
	})
	if _, ok := span.Meta["env"]; !ok {
		if _, env := transform.GetFirstFromMap(span.Meta, string(semconv127.DeploymentEnvironmentNameKey), string(semconv.DeploymentEnvironmentKey)); env != "" {
			transform.SetMetaOTLP(span, "env", normalize.NormalizeTag(env))
		}
	}

	// Check for db.namespace and conditionally set db.name
	if _, ok := span.Meta["db.name"]; !ok {
		if dbNamespace := transform.GetOTelAttrValInResAndSpanAttrs(in, res, false, string(semconv127.DBNamespaceKey)); dbNamespace != "" {
			transform.SetMetaOTLP(span, "db.name", dbNamespace)
		}
	}

	if in.TraceState().AsRaw() != "" {
		transform.SetMetaOTLP(span, "w3c.tracestate", in.TraceState().AsRaw())
	}
	if lib.Name() != "" {
		transform.SetMetaOTLP(span, string(semconv117.OtelLibraryNameKey), lib.Name())
	}
	if lib.Version() != "" {
		transform.SetMetaOTLP(span, string(semconv117.OtelLibraryVersionKey), lib.Version())
	}
	transform.SetMetaOTLP(span, string(semconv117.OtelStatusCodeKey), in.Status().Code().String())
	if msg := in.Status().Message(); msg != "" {
		transform.SetMetaOTLP(span, string(semconv117.OtelStatusDescriptionKey), msg)
	}
	span.Error = transform.Status2Error(in.Status(), in.Events(), span.Meta)
	if transform.OperationAndResourceNameV2Enabled(o.conf) {
		span.Name = transform.GetOTelOperationNameV2(in, res)
	} else {
		if span.Name == "" {
			name := in.Name()
			if !o.conf.OTLPReceiver.SpanNameAsResourceName {
				name = transform.OTelSpanKindName(in.Kind())
				if lib.Name() != "" {
					name = lib.Name() + "." + name
				} else {
					name = "opentelemetry." + name
				}
			}
			if v, ok := o.conf.OTLPReceiver.SpanNameRemappings[name]; ok {
				name = v
			}
			span.Name = name
		}
	}
	if span.Service == "" {
		span.Service = "OTLPResourceNoServiceName"
	}
	if span.Resource == "" {
		if transform.OperationAndResourceNameV2Enabled(o.conf) {
			span.Resource = transform.GetOTelResourceV2(in, res)
		} else {
			if r := resourceFromTags(span.Meta); r != "" {
				span.Resource = r
			} else {
				span.Resource = in.Name()
			}
		}
	}
	if span.Type == "" {
		span.Type = transform.SpanKind2Type(in, res)
	}
	return span
}

// dropResourceMetaOverriddenBySpanMetric removes the Meta entry copied from the resource attribute k
// when a numeric span attribute with the same key has been stored in Metrics. Span attributes take
// precedence over resource attributes, so the resource value must not linger as a duplicate tag.
func dropResourceMetaOverriddenBySpanMetric(span *pb.Span, res pcommon.Resource, k string) {
	if _, ok := res.Attributes().Get(k); ok {
		delete(span.Meta, k)
	}
}

// resourceFromTags attempts to deduce a more accurate span resource from the given list of tags meta.
// If this is not possible, it returns an empty string.
func resourceFromTags(meta map[string]string) string {
	// `http.method` was renamed to `http.request.method` in the HTTP stabilization from v1.23.
	// See https://opentelemetry.io/docs/specs/semconv/http/migration-guide/#summary-of-changes
	if _, m := transform.GetFirstFromMap(meta, "http.request.method", "http.method"); m != "" {
		// use the HTTP method + route (if available)
		if _, route := transform.GetFirstFromMap(meta, string(semconv.HTTPRouteKey), "grpc.path"); route != "" {
			return m + " " + route
		}
		return m
	} else if m := meta[string(semconv.MessagingOperationKey)]; m != "" {
		// use the messaging operation
		if _, dest := transform.GetFirstFromMap(meta, string(semconv.MessagingDestinationKey), string(semconv117.MessagingDestinationNameKey)); dest != "" {
			return m + " " + dest
		}
		return m
	} else if m := meta[string(semconv.RPCMethodKey)]; m != "" {
		// use the RPC method
		if svc := meta[string(semconv.RPCServiceKey)]; svc != "" {
			// ...and service if available
			return m + " " + svc
		}
		return m
	} else if typ := meta[string(semconv117.GraphqlOperationTypeKey)]; typ != "" {
		// Enrich GraphQL query resource names.
		// See https://github.com/open-telemetry/semantic-conventions/blob/v1.29.0/docs/graphql/graphql-spans.md
		if name := meta[string(semconv117.GraphqlOperationNameKey)]; name != "" {
			return typ + " " + name
		}
		return typ
	}
	return ""
}

// computeTopLevelAndMeasured updates the span's top-level and measured attributes.
//
// An OTLP span is considered top-level if it is a root span or has a span kind of server or consumer.
// An OTLP span is marked as measured if it has a span kind of client or producer.
func computeTopLevelAndMeasured(span *pb.Span, spanKind ptrace.SpanKind) {
	if span.ParentID == 0 {
		// span is a root span
		traceutil.SetTopLevel(span, true)
	}
	if spanKind == ptrace.SpanKindServer || spanKind == ptrace.SpanKindConsumer {
		// span is a server-side span
		traceutil.SetTopLevel(span, true)
	}
	if spanKind == ptrace.SpanKindClient || spanKind == ptrace.SpanKindProducer {
		// span is a client-side span, not top-level but we still want stats
		traceutil.SetMeasured(span, true)
	}
}
