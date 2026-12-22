// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package remoteagentregistryimpl

import (
	"context"
	"math"
	"sort"
	"strings"
	"sync"
	"time"

	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
	"google.golang.org/grpc"

	remoteagentregistry "github.com/DataDog/datadog-agent/comp/core/remoteagentregistry/def"
	pb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/core"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

const (
	adpAgentFlavor       = remoteagentregistry.AgentDataPlaneFlavor
	remoteExpvarCacheTTL = time.Second
	// Retire origin-labeled series after this long without appearing in a successful telemetry scrape.
	remoteExpvarOriginIdleTTL = 10 * time.Minute
	// Keep an absent process's baseline briefly when a different process of the
	// same name is also registered; the old process may still re-register.
	remoteExpvarReplacedIdleTTL = 10 * time.Minute
)

// expvarMapping describes one compatibility mapping from a RAR Prometheus metric family to a legacy expvar path.
// The metric names are the names emitted by ADP's RAR remapping, not the names from ADP's direct /compat/metrics
// endpoint.
type expvarMapping struct {
	id                string
	metricName        string
	expvarPath        []string
	selectors         []labelSelector
	matchAllLabelSets bool
	metricType        dto.MetricType
}

type labelSelector struct {
	name           string
	values         map[string]struct{}
	excludedValues map[string]struct{}
}

var expvarMappings = []expvarMapping{
	{
		id:                "dogstatsd_udp_packets",
		metricName:        "dogstatsd__udp_packets",
		expvarPath:        []string{"dogstatsd-udp", "Packets"},
		matchAllLabelSets: true,
		metricType:        dto.MetricType_COUNTER,
	},
	{
		id:         "dogstatsd_udp_packet_reading_errors",
		metricName: "dogstatsd__udp_packets",
		expvarPath: []string{"dogstatsd-udp", "PacketReadingErrors"},
		selectors:  selectors(labelSelectorValues("state", "error")),
		metricType: dto.MetricType_COUNTER,
	},
	{
		id:         "dogstatsd_uds_packets",
		metricName: "dogstatsd__uds_packets",
		expvarPath: []string{"dogstatsd-uds", "Packets"},
		selectors:  selectors(labelSelectorValues("transport", "unix", "unixgram")),
		metricType: dto.MetricType_COUNTER,
	},
	{
		id:         "dogstatsd_uds_packet_reading_errors",
		metricName: "dogstatsd__uds_packets",
		expvarPath: []string{"dogstatsd-uds", "PacketReadingErrors"},
		selectors: selectors(
			labelSelectorValues("transport", "unix", "unixgram"),
			labelSelectorValues("state", "error"),
		),
		metricType: dto.MetricType_COUNTER,
	},
	{
		id:                "dogstatsd_uds_origin_detection_error",
		metricName:        "dogstatsd__uds_origin_detection_error",
		expvarPath:        []string{"dogstatsd-uds", "OriginDetectionErrors"},
		matchAllLabelSets: true,
		metricType:        dto.MetricType_COUNTER,
	},
	{
		id:         "dogstatsd_metric_packets",
		metricName: "dogstatsd__processed",
		expvarPath: []string{"dogstatsd", "MetricPackets"},
		selectors: selectors(
			labelSelectorValues("message_type", "metrics"),
			labelSelectorValues("state", "ok"),
		),
		metricType: dto.MetricType_COUNTER,
	},
	{
		id:         "dogstatsd_metric_parse_errors",
		metricName: "dogstatsd__processed",
		expvarPath: []string{"dogstatsd", "MetricParseErrors"},
		selectors: selectors(
			labelSelectorValues("message_type", "metrics"),
			labelSelectorValues("state", "error"),
		),
		metricType: dto.MetricType_COUNTER,
	},
	{
		id:         "dogstatsd_event_packets",
		metricName: "dogstatsd__processed",
		expvarPath: []string{"dogstatsd", "EventPackets"},
		selectors: selectors(
			labelSelectorValues("message_type", "events"),
			labelSelectorValues("state", "ok"),
		),
		metricType: dto.MetricType_COUNTER,
	},
	{
		id:         "dogstatsd_event_parse_errors",
		metricName: "dogstatsd__processed",
		expvarPath: []string{"dogstatsd", "EventParseErrors"},
		selectors: selectors(
			labelSelectorValues("message_type", "events"),
			labelSelectorValues("state", "error"),
		),
		metricType: dto.MetricType_COUNTER,
	},
	{
		id:         "dogstatsd_service_check_packets",
		metricName: "dogstatsd__processed",
		expvarPath: []string{"dogstatsd", "ServiceCheckPackets"},
		selectors: selectors(
			labelSelectorValues("message_type", "service_checks"),
			labelSelectorValues("state", "ok"),
		),
		metricType: dto.MetricType_COUNTER,
	},
	{
		id:         "dogstatsd_service_check_parse_errors",
		metricName: "dogstatsd__processed",
		expvarPath: []string{"dogstatsd", "ServiceCheckParseErrors"},
		selectors: selectors(
			labelSelectorValues("message_type", "service_checks"),
			labelSelectorValues("state", "error"),
		),
		metricType: dto.MetricType_COUNTER,
	},
	{
		id:                "forwarder_retry_queue_size",
		metricName:        "transactions__retry_queue_size",
		expvarPath:        []string{"forwarder", "Transactions", "RetryQueueSize"},
		matchAllLabelSets: true,
		metricType:        dto.MetricType_GAUGE,
	},
	// Exclude API-key validation requests: ADP counts them as transactions, while the Core Agent's
	// legacy Forwarder expvars do not.
	{
		id:         "forwarder_success",
		metricName: "transactions__success",
		expvarPath: []string{"forwarder", "Transactions", "Success"},
		selectors:  selectors(labelSelectorExcludingValues("endpoint", "/api/v1/validate")),
		metricType: dto.MetricType_COUNTER,
	},
	{
		// ADP records lifecycle failures (DNS, connection, TLS, write) as phase-scoped errors in addition to the
		// transaction-scoped error for the same request, and RAR drops the scope label. Like the Core Agent's Errors
		// expvar, only count the transaction-scoped error types.
		id:         "forwarder_errors",
		metricName: "transactions__errors",
		expvarPath: []string{"forwarder", "Transactions", "Errors"},
		selectors: selectors(
			labelSelectorValues("error_type", "cant_send", "gt_400", "sent_request_error"),
			labelSelectorExcludingValues("endpoint", "/api/v1/validate"),
		),
		metricType: dto.MetricType_COUNTER,
	},
	{
		id:         "forwarder_dns_errors",
		metricName: "transactions__errors",
		expvarPath: []string{"forwarder", "Transactions", "ErrorsByType", "DNSErrors"},
		selectors: selectors(
			labelSelectorValues("error_type", "dns_error"),
			labelSelectorExcludingValues("endpoint", "/api/v1/validate"),
		),
		metricType: dto.MetricType_COUNTER,
	},
	{
		id:         "forwarder_tls_errors",
		metricName: "transactions__errors",
		expvarPath: []string{"forwarder", "Transactions", "ErrorsByType", "TLSErrors"},
		selectors: selectors(
			labelSelectorValues("error_type", "tls_error"),
			labelSelectorExcludingValues("endpoint", "/api/v1/validate"),
		),
		metricType: dto.MetricType_COUNTER,
	},
	{
		id:         "forwarder_connection_errors",
		metricName: "transactions__errors",
		expvarPath: []string{"forwarder", "Transactions", "ErrorsByType", "ConnectionErrors"},
		selectors: selectors(
			labelSelectorValues("error_type", "connection_error"),
			labelSelectorExcludingValues("endpoint", "/api/v1/validate"),
		),
		metricType: dto.MetricType_COUNTER,
	},
	{
		id:         "forwarder_wrote_request_errors",
		metricName: "transactions__errors",
		expvarPath: []string{"forwarder", "Transactions", "ErrorsByType", "WroteRequestErrors"},
		selectors: selectors(
			labelSelectorValues("error_type", "wrote_request_error"),
			labelSelectorExcludingValues("endpoint", "/api/v1/validate"),
		),
		metricType: dto.MetricType_COUNTER,
	},
	{
		id:         "forwarder_sent_request_errors",
		metricName: "transactions__errors",
		expvarPath: []string{"forwarder", "Transactions", "ErrorsByType", "SentRequestErrors"},
		selectors: selectors(
			labelSelectorValues("error_type", "sent_request_error"),
			labelSelectorExcludingValues("endpoint", "/api/v1/validate"),
		),
		metricType: dto.MetricType_COUNTER,
	},
	{
		id:         "forwarder_http_errors",
		metricName: "transactions__http_errors",
		expvarPath: []string{"forwarder", "Transactions", "HTTPErrors"},
		selectors:  selectors(labelSelectorExcludingValues("endpoint", "/api/v1/validate")),
		metricType: dto.MetricType_COUNTER,
	},
	{
		id:                "aggregator_dogstatsd_contexts",
		metricName:        "aggregator__dogstatsd_contexts",
		expvarPath:        []string{"aggregator", "DogstatsdContexts"},
		matchAllLabelSets: true,
		metricType:        dto.MetricType_GAUGE,
	},
	{
		id:         "aggregator_dogstatsd_metric_sample",
		metricName: "aggregator__processed",
		expvarPath: []string{"aggregator", "DogstatsdMetricSample"},
		selectors:  selectors(labelSelectorValues("data_type", "dogstatsd_metrics")),
		metricType: dto.MetricType_COUNTER,
	},
	{
		id:         "aggregator_series_flushed",
		metricName: "aggregator__flush",
		expvarPath: []string{"aggregator", "SeriesFlushed"},
		selectors:  selectors(labelSelectorValues("data_type", "series")),
		metricType: dto.MetricType_COUNTER,
	},
	{
		id:         "aggregator_event",
		metricName: "aggregator__processed",
		expvarPath: []string{"aggregator", "Event"},
		selectors:  selectors(labelSelectorValues("data_type", "events")),
		metricType: dto.MetricType_COUNTER,
	},
	{
		id:         "aggregator_service_check",
		metricName: "aggregator__processed",
		expvarPath: []string{"aggregator", "ServiceCheck"},
		selectors:  selectors(labelSelectorValues("data_type", "service_checks")),
		metricType: dto.MetricType_COUNTER,
	},
	{
		id:         "aggregator_events_flushed",
		metricName: "aggregator__flush",
		expvarPath: []string{"aggregator", "EventsFlushed"},
		selectors:  selectors(labelSelectorValues("data_type", "events")),
		metricType: dto.MetricType_COUNTER,
	},
	{
		id:         "aggregator_service_check_flushed",
		metricName: "aggregator__flush",
		expvarPath: []string{"aggregator", "ServiceCheckFlushed"},
		selectors:  selectors(labelSelectorValues("data_type", "service_checks")),
		metricType: dto.MetricType_COUNTER,
	},
	{
		id:                "aggregator_number_of_flush",
		metricName:        "aggregator__number_of_flush",
		expvarPath:        []string{"aggregator", "NumberOfFlush"},
		matchAllLabelSets: true,
		metricType:        dto.MetricType_COUNTER,
	},
	{
		id:         "aggregator_flush_count_series",
		metricName: "aggregator__flush_count",
		expvarPath: []string{"aggregator", "FlushCount", "Series", "LastFlush"},
		selectors:  selectors(labelSelectorValues("flush_type", "series")),
		metricType: dto.MetricType_GAUGE,
	},
	{
		id:         "aggregator_flush_count_sketches",
		metricName: "aggregator__flush_count",
		expvarPath: []string{"aggregator", "FlushCount", "Sketches", "LastFlush"},
		selectors:  selectors(labelSelectorValues("flush_type", "sketches")),
		metricType: dto.MetricType_GAUGE,
	},
	{
		id:         "aggregator_flush_count_events",
		metricName: "aggregator__flush_count",
		expvarPath: []string{"aggregator", "FlushCount", "Events", "LastFlush"},
		selectors:  selectors(labelSelectorValues("flush_type", "events")),
		metricType: dto.MetricType_GAUGE,
	},
	{
		id:         "aggregator_flush_count_service_checks",
		metricName: "aggregator__flush_count",
		expvarPath: []string{"aggregator", "FlushCount", "ServiceChecks", "LastFlush"},
		selectors:  selectors(labelSelectorValues("flush_type", "service_checks")),
		metricType: dto.MetricType_GAUGE,
	},
	{
		id:         "aggregator_main_flush_time",
		metricName: "aggregator__flush_time",
		expvarPath: []string{"aggregator", "Flush", "MainFlushTime", "LastFlush"},
		selectors:  selectors(labelSelectorValues("flush_type", "main")),
		metricType: dto.MetricType_GAUGE,
	},
	{
		id:         "aggregator_event_flush_time",
		metricName: "aggregator__flush_time",
		expvarPath: []string{"aggregator", "Flush", "EventFlushTime", "LastFlush"},
		selectors:  selectors(labelSelectorValues("flush_type", "event")),
		metricType: dto.MetricType_GAUGE,
	},
	{
		id:         "aggregator_service_check_flush_time",
		metricName: "aggregator__flush_time",
		expvarPath: []string{"aggregator", "Flush", "ServiceCheckFlushTime", "LastFlush"},
		selectors:  selectors(labelSelectorValues("flush_type", "service_check")),
		metricType: dto.MetricType_GAUGE,
	},
}

func labelSelectorValues(name string, values ...string) labelSelector {
	allowed := make(map[string]struct{}, len(values))
	for _, value := range values {
		allowed[value] = struct{}{}
	}
	return labelSelector{name: name, values: allowed}
}

func labelSelectorExcludingValues(name string, values ...string) labelSelector {
	excluded := make(map[string]struct{}, len(values))
	for _, value := range values {
		excluded[value] = struct{}{}
	}
	return labelSelector{name: name, excludedValues: excluded}
}

func selectors(values ...labelSelector) []labelSelector {
	return values
}

type remoteExpvarCache struct {
	mu        sync.Mutex
	fetchedAt time.Time
	values    map[string]map[string]int64
	counters  map[remoteSeriesKey]*remoteCounterState
	gauges    map[remoteSeriesKey]int64
	// retiredTotals preserves cumulative expvar values after their per-series counter state is deleted.
	// Its keys are the reporting dimensions (agent name and fixed mapping ID), not series labels.
	retiredTotals map[string]map[string]int64
}

type remoteSeriesKey struct {
	agentIdentity string
	agentName     string
	mappingID     string
	labels        string
}

type remoteCounterState struct {
	initialized       bool
	lastRaw           int64
	total             int64
	lastSeen          time.Time
	hasOrigin         bool
	processIdentified bool
}

// getRemoteAgentExpvars builds a fresh snapshot of mapped ADP values grouped by agent.
// The underlying counter cache is synchronized; this snapshot is not an expvar.
func (ra *remoteAgentRegistry) getRemoteAgentExpvars(ctx context.Context) map[string]any {
	values := make(map[string]any)
	for agentName, agentValues := range ra.getRemoteExpvarValues(ctx) {
		agentVars := make(map[string]any)
		for _, mapping := range expvarMappings {
			if value, ok := agentValues[mapping.id]; ok {
				setNested(agentVars, mapping.expvarPath, value)
			}
		}
		if len(agentVars) > 0 {
			values[agentName] = agentVars
		}
	}
	return values
}

// Retrieves Expvar values from cache
func (ra *remoteAgentRegistry) getRemoteExpvarValues(ctx context.Context) map[string]map[string]int64 {
	cache := &ra.expvarCache
	cache.mu.Lock()
	defer cache.mu.Unlock()

	// Return early to avoid unnecessary updates and allocations
	if cache.values != nil && time.Since(cache.fetchedAt) < remoteExpvarCacheTTL {
		return cache.values
	}

	// Instantiate counters if they're not currently present
	if cache.counters == nil {
		cache.counters = make(map[remoteSeriesKey]*remoteCounterState)
	}
	if cache.gauges == nil {
		cache.gauges = make(map[remoteSeriesKey]int64)
	}
	if cache.retiredTotals == nil {
		cache.retiredTotals = make(map[string]map[string]int64)
	}

	// Update values since, presumably, more time has elapsed than we'd feel comfortable caching for
	values := collectRemoteExpvarValuesAt(ctx, ra, cache, time.Now())
	// A caller that gave up mid-fetch may have cut the remote queries short, so don't let its
	// snapshot satisfy other callers for the rest of the cache window.
	if !callerDone(ctx) {
		cache.values = values
		cache.fetchedAt = time.Now()
	}
	return values
}

// callerDone reports whether the caller's context has ended. The remote queries inherit the caller's deadline,
// and gRPC can fail them with DeadlineExceeded as soon as the deadline passes, before the context's own timer
// fires and sets ctx.Err(), so the deadline is checked directly as well.
func callerDone(ctx context.Context) bool {
	if ctx.Err() != nil {
		return true
	}
	deadline, ok := ctx.Deadline()
	return ok && !time.Now().Before(deadline)
}

// Collect Prometheus endpoint response from RAR for ADP and convert to Expvar.
func collectRemoteExpvarValuesAt(ctx context.Context, ra *remoteAgentRegistry, cache *remoteExpvarCache, now time.Time) map[string]map[string]int64 {
	client := func(ctx context.Context, remoteAgent *remoteAgentClient, opts ...grpc.CallOption) (*pb.GetTelemetryResponse, error) {
		return remoteAgent.GetTelemetry(ctx, &pb.GetTelemetryRequest{}, opts...)
	}
	processor := func(details remoteagentregistry.RegisteredAgent, resp *pb.GetTelemetryResponse, err error) remoteExpvarAgentResponse {
		if err != nil {
			// Failures caused by the caller giving up (e.g. a /debug/vars client disconnecting) are not worth a warning.
			if !callerDone(ctx) {
				log.Warnf("Failed to collect expvars from remoteAgent %v: %v", details.SanitizedDisplayName, err)
			}
			return remoteExpvarAgentResponse{}
		}
		payload, ok := resp.Payload.(*pb.GetTelemetryResponse_PromText)
		if !ok {
			return remoteExpvarAgentResponse{}
		}
		series, parsed := expvarSeriesFromPromText(payload.PromText)
		if !parsed {
			return remoteExpvarAgentResponse{}
		}
		return remoteExpvarAgentResponse{
			agent:   details,
			series:  series,
			success: true,
		}
	}

	// A process can briefly have two RAR sessions after re-registration. Both
	// sessions query the same counters, and their responses can arrive out of order.
	// Read only the most recently registered session for each process identity.
	preferredSessions := make(map[string]string)
	preferredOrders := make(map[string]uint64)
	ra.agentMapMu.Lock()
	for _, agent := range ra.agentMap {
		if !isADPAgent(agent.RegisteredAgent) {
			continue
		}
		identity := remoteAgentIdentity(agent.RegisteredAgent)
		if agent.registrationOrder >= preferredOrders[identity] {
			preferredSessions[identity] = agent.SessionID
			preferredOrders[identity] = agent.registrationOrder
		}
	}
	ra.agentMapMu.Unlock()
	filter := func(agent remoteagentregistry.RegisteredAgent) bool {
		return isADPAgent(agent) && preferredSessions[remoteAgentIdentity(agent)] == agent.SessionID
	}
	responses := callAgentsForServiceFiltered(ctx, ra, TelemetryServiceName, filter, ra.conf.GetDuration("remote_agent.registry.query_timeout"), client, processor)
	successfulAgents := make(map[string]struct{})
	activeAgents := make(map[string]struct{})
	activeByName := make(map[string]bool)
	for _, agent := range ra.GetRegisteredAgents() {
		if isADPAgent(agent) {
			activeAgents[remoteAgentIdentity(agent)] = struct{}{}
			activeByName[agent.SanitizedDisplayName] = true
		}
	}
	for _, response := range responses {
		// Failed scrapes leave existing counter and gauge state untouched.
		if !response.success {
			continue
		}
		identity := remoteAgentIdentity(response.agent)
		successfulAgents[identity] = struct{}{}
		// Gauges are the latest successful snapshot, unlike counters which are accumulated.
		for key := range cache.gauges {
			if key.agentIdentity == identity {
				delete(cache.gauges, key)
			}
		}
		for _, series := range response.series {
			key := remoteSeriesKey{
				agentIdentity: identity,
				agentName:     response.agent.SanitizedDisplayName,
				mappingID:     series.mappingID,
				labels:        series.labels,
			}
			if series.metricType == dto.MetricType_GAUGE {
				cache.gauges[key] = series.value
				continue
			}
			state := cache.counters[key]
			if state == nil {
				state = &remoteCounterState{processIdentified: response.agent.ProcessInstanceID != ""}
				cache.counters[key] = state
			}
			state.observe(series.value)
			state.lastSeen = now
			// The origin label is optional and is emitted when dogstatsd_origin is enabled.
			// Only origin-labeled series use time-based expiry; other series are
			// retired when their identified process is replaced or a legacy agent deregisters.
			state.hasOrigin = series.hasOrigin
		}
	}

	values := make(map[string]map[string]int64)
	addValue := func(agentName, mappingID string, value int64) {
		if values[agentName] == nil {
			values[agentName] = make(map[string]int64)
		}
		values[agentName][mappingID] = saturatingAdd(values[agentName][mappingID], value)
	}
	for agentName, totals := range cache.retiredTotals {
		for mappingID, total := range totals {
			addValue(agentName, mappingID, total)
		}
	}
	for key, state := range cache.counters {
		_, registered := activeAgents[key.agentIdentity]
		_, scrapeSucceeded := successfulAgents[key.agentIdentity]
		// An absent origin can expire after a successful scrape omits it, or after
		// the agent itself has been absent long enough. Failed scrapes of an active
		// agent must not expire otherwise healthy series.
		originSeriesExpired := state.hasOrigin && (scrapeSucceeded || !registered) && now.Sub(state.lastSeen) >= remoteExpvarOriginIdleTTL
		// Keep an absent process's last baseline across re-registration. After a
		// replacement registers, give the old process a grace period to return;
		// otherwise retire its state into the cumulative total.
		replacementExpired := activeByName[key.agentName] && now.Sub(state.lastSeen) >= remoteExpvarReplacedIdleTTL
		if originSeriesExpired || (!registered && (!state.processIdentified || replacementExpired)) {
			addRetiredExpvarTotal(cache.retiredTotals, key.agentName, key.mappingID, state.total)
			addValue(key.agentName, key.mappingID, state.total)
			delete(cache.counters, key)
			continue
		}
		addValue(key.agentName, key.mappingID, state.total)
	}
	for key, value := range cache.gauges {
		if _, registered := activeAgents[key.agentIdentity]; !registered {
			delete(cache.gauges, key)
			continue
		}
		addValue(key.agentName, key.mappingID, value)
	}
	return values
}

type remoteExpvarAgentResponse struct {
	agent   remoteagentregistry.RegisteredAgent
	series  []remoteExpvarSeries
	success bool
}

type remoteExpvarSeries struct {
	mappingID  string
	metricType dto.MetricType
	labels     string
	hasOrigin  bool
	value      int64
}

func isADPAgent(agent remoteagentregistry.RegisteredAgent) bool {
	return agent.Flavor == adpAgentFlavor
}

// The process ID remains stable across RAR sessions and changes on an ADP restart,
// even when the OS reuses the PID. Older remote agents fall back to PID identity.
func remoteAgentIdentity(agent remoteagentregistry.RegisteredAgent) string {
	identity := agent.Flavor + "\x00" + agent.SanitizedDisplayName
	if agent.ProcessInstanceID != "" {
		return identity + "\x00id:" + agent.ProcessInstanceID
	}
	return identity + "\x00pid:" + agent.PID
}

func (s *remoteCounterState) observe(raw int64) {
	if !s.initialized {
		s.initialized = true
		s.lastRaw = raw
		s.total = raw
		return
	}

	if raw >= s.lastRaw {
		s.total = saturatingAdd(s.total, raw-s.lastRaw)
	} else {
		// A decrease means the remote process or its counter was reset. Preserve the
		// accumulated value and add the post-reset counter value.
		s.total = saturatingAdd(s.total, raw)
	}
	s.lastRaw = raw
}

func addRetiredExpvarTotal(totals map[string]map[string]int64, agentName, mappingID string, value int64) {
	if totals[agentName] == nil {
		totals[agentName] = make(map[string]int64)
	}
	totals[agentName][mappingID] = saturatingAdd(totals[agentName][mappingID], value)
}

// Map Prometheus metrics to ExpVar format
func expvarSeriesFromPromText(promText string) ([]remoteExpvarSeries, bool) {
	parser := expfmt.NewTextParser(model.LegacyValidation)
	metricFamilies, err := parser.TextToMetricFamilies(strings.NewReader(promText))
	if err != nil {
		log.Warnf("Failed to parse Prometheus text for expvar compatibility: %v", err)
		return nil, false
	}

	var series []remoteExpvarSeries
	for _, mapping := range expvarMappings {
		family, ok := metricFamilies[mapping.metricName]
		if !ok || family.GetType() != mapping.metricType {
			continue
		}
		for _, metric := range family.GetMetric() {
			if metric == nil || !matchesMappingLabels(metric.GetLabel(), mapping) {
				continue
			}
			value, ok := metricValue(metric, mapping.metricType)
			if !ok {
				continue
			}
			series = append(series, remoteExpvarSeries{
				mappingID:  mapping.id,
				metricType: mapping.metricType,
				labels:     canonicalLabels(metric.GetLabel()),
				hasOrigin:  hasLabel(metric.GetLabel(), "origin"),
				value:      value,
			})
		}
	}
	return series, true
}

func metricValue(metric *dto.Metric, metricType dto.MetricType) (int64, bool) {
	switch metricType {
	case dto.MetricType_COUNTER:
		return counterValue(metric)
	case dto.MetricType_GAUGE:
		return gaugeValue(metric)
	default:
		return 0, false
	}
}

func counterValue(metric *dto.Metric) (int64, bool) {
	if metric == nil || metric.Counter == nil {
		return 0, false
	}
	value := metric.Counter.GetValue()
	if math.IsNaN(value) || math.IsInf(value, 0) || value < 0 || value != math.Trunc(value) || value >= float64(math.MaxInt64) {
		return 0, false
	}
	return int64(value), true
}

func gaugeValue(metric *dto.Metric) (int64, bool) {
	if metric == nil || metric.Gauge == nil {
		return 0, false
	}
	value := metric.Gauge.GetValue()
	if math.IsNaN(value) || math.IsInf(value, 0) || value != math.Trunc(value) || value >= float64(math.MaxInt64) || value < -float64(math.MaxInt64)-1 {
		return 0, false
	}
	return int64(value), true
}

func matchesMappingLabels(labels []*dto.LabelPair, mapping expvarMapping) bool {
	if len(mapping.selectors) == 0 {
		return mapping.matchAllLabelSets
	}
	if mapping.matchAllLabelSets {
		return false
	}
	return matchesSelectors(labels, mapping.selectors)
}

func matchesSelectors(labels []*dto.LabelPair, selectors []labelSelector) bool {
	values := make(map[string]string, len(labels))
	for _, label := range labels {
		if label != nil {
			values[label.GetName()] = label.GetValue()
		}
	}
	for _, selector := range selectors {
		value, ok := values[selector.name]
		if !ok {
			// A selector that only excludes values doesn't require the label: ADP's forwarder error series, for
			// example, have no endpoint label at all, and must still match an endpoint exclusion.
			if len(selector.values) == 0 {
				continue
			}
			return false
		}
		if len(selector.values) > 0 {
			if _, ok := selector.values[value]; !ok {
				return false
			}
		}
		if _, excluded := selector.excludedValues[value]; excluded {
			return false
		}
	}
	return true
}

func hasLabel(labels []*dto.LabelPair, name string) bool {
	for _, label := range labels {
		if label != nil && label.GetName() == name {
			return true
		}
	}
	return false
}

func canonicalLabels(labels []*dto.LabelPair) string {
	pairs := make([]string, 0, len(labels))
	for _, label := range labels {
		if label != nil {
			pairs = append(pairs, label.GetName()+"="+label.GetValue())
		}
	}
	sort.Strings(pairs)
	return strings.Join(pairs, "\x00")
}

func saturatingAdd(left, right int64) int64 {
	if right > 0 && left > math.MaxInt64-right {
		return math.MaxInt64
	}
	if right < 0 && left < math.MinInt64-right {
		return math.MinInt64
	}
	return left + right
}

func setNested(root map[string]any, path []string, value any) {
	node := root
	for _, key := range path[:len(path)-1] {
		child, ok := node[key].(map[string]any)
		if !ok {
			child = make(map[string]any)
			node[key] = child
		}
		node = child
	}
	node[path[len(path)-1]] = value
}
