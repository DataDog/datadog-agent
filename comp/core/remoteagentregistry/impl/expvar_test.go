// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package remoteagentregistryimpl

import (
	"context"
	"encoding/json"
	"expvar"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/DataDog/datadog-agent/comp/core/remoteagentregistry/expvarcompat"
)

// compatibilityTelemetry mirrors Saluki's RAR telemetry, not its separate /compat/metrics endpoint.
const compatibilityTelemetry = `
# TYPE dogstatsd__udp_packets counter
dogstatsd__udp_packets{state="ok"} 10
dogstatsd__udp_packets{state="error"} 2
# TYPE dogstatsd__uds_packets counter
dogstatsd__uds_packets{transport="unix",state="ok"} 20
dogstatsd__uds_packets{transport="unixgram",state="ok"} 30
dogstatsd__uds_packets{transport="unix",state="error"} 4
dogstatsd__uds_packets{transport="tcp",state="ok"} 100
# TYPE dogstatsd__uds_origin_detection_error counter
dogstatsd__uds_origin_detection_error{reason="zero_pid"} 2
dogstatsd__uds_origin_detection_error{reason="invalid_credentials"} 1
# TYPE dogstatsd__processed counter
dogstatsd__processed{message_type="metrics",state="ok",origin="host"} 40
dogstatsd__processed{message_type="metrics",state="error",origin="host"} 5
dogstatsd__processed{message_type="events",state="ok",origin="host"} 50
dogstatsd__processed{message_type="events",state="error",origin="host"} 6
dogstatsd__processed{message_type="service_checks",state="ok",origin="host"} 60
dogstatsd__processed{message_type="service_checks",state="error",origin="host"} 7
dogstatsd__processed{message_type="logs",state="ok",origin="host"} 100
# TYPE transactions__retry_queue_size gauge
transactions__retry_queue_size{domain="metrics"} 4
# TYPE transactions__success counter
transactions__success{domain="https://app.datadoghq.com",endpoint="series_v2",proto_version="HTTP/2.0"} 9
transactions__success{domain="https://app.datadoghq.com",endpoint="/api/v1/validate",proto_version="HTTP/2.0"} 1000
# TYPE transactions__errors counter
transactions__errors{error_type="dns_error"} 1
transactions__errors{error_type="tls_error"} 2
transactions__errors{error_type="connection_error"} 3
transactions__errors{error_type="wrote_request_error"} 4
transactions__errors{error_type="sent_request_error"} 5
transactions__errors{error_type="cant_send"} 6
transactions__errors{error_type="gt_400"} 7
# TYPE transactions__http_errors counter
transactions__http_errors{domain="https://app.datadoghq.com",endpoint="series_v2",code="500"} 2
transactions__http_errors{domain="https://app.datadoghq.com",endpoint="/api/v1/validate",code="500"} 1000
# TYPE aggregator__dogstatsd_contexts gauge
aggregator__dogstatsd_contexts 11
# TYPE aggregator__processed counter
aggregator__processed{data_type="dogstatsd_metrics"} 12
aggregator__processed{data_type="events"} 13
aggregator__processed{data_type="service_checks"} 14
# TYPE aggregator__flush counter
aggregator__flush{data_type="series"} 15
aggregator__flush{data_type="events"} 16
aggregator__flush{data_type="service_checks"} 17
# TYPE aggregator__number_of_flush counter
aggregator__number_of_flush 18
# TYPE aggregator__flush_count gauge
aggregator__flush_count{flush_type="series"} 19
aggregator__flush_count{flush_type="sketches"} 20
aggregator__flush_count{flush_type="events"} 21
aggregator__flush_count{flush_type="service_checks"} 22
# TYPE aggregator__flush_time gauge
aggregator__flush_time{flush_type="main"} 23
aggregator__flush_time{flush_type="event"} 24
aggregator__flush_time{flush_type="service_check"} 25
`

func TestExpvarSeriesFromPromTextSelectsExpectedSeries(t *testing.T) {
	series, parsed := expvarSeriesFromPromText(compatibilityTelemetry)
	require.True(t, parsed)

	values := make(map[string]int64)
	for _, value := range series {
		values[value.mappingID] += value.value
	}

	assert.Equal(t, int64(12), values["dogstatsd_udp_packets"])
	assert.Equal(t, int64(2), values["dogstatsd_udp_packet_reading_errors"])
	assert.Equal(t, int64(54), values["dogstatsd_uds_packets"])
	assert.Equal(t, int64(4), values["dogstatsd_uds_packet_reading_errors"])
	assert.Equal(t, int64(3), values["dogstatsd_uds_origin_detection_error"])
	assert.Equal(t, int64(40), values["dogstatsd_metric_packets"])
	assert.Equal(t, int64(5), values["dogstatsd_metric_parse_errors"])
	assert.Equal(t, int64(50), values["dogstatsd_event_packets"])
	assert.Equal(t, int64(6), values["dogstatsd_event_parse_errors"])
	assert.Equal(t, int64(60), values["dogstatsd_service_check_packets"])
	assert.Equal(t, int64(7), values["dogstatsd_service_check_parse_errors"])
	assert.Equal(t, int64(4), values["forwarder_retry_queue_size"])
	assert.Equal(t, int64(9), values["forwarder_success"])
	assert.Equal(t, int64(18), values["forwarder_errors"], "phase-scoped error types should not be counted as transaction errors")
	assert.Equal(t, int64(1), values["forwarder_dns_errors"])
	assert.Equal(t, int64(2), values["forwarder_tls_errors"])
	assert.Equal(t, int64(3), values["forwarder_connection_errors"])
	assert.Equal(t, int64(4), values["forwarder_wrote_request_errors"])
	assert.Equal(t, int64(5), values["forwarder_sent_request_errors"])
	assert.Equal(t, int64(2), values["forwarder_http_errors"])
	assert.Equal(t, int64(11), values["aggregator_dogstatsd_contexts"])
	assert.Equal(t, int64(12), values["aggregator_dogstatsd_metric_sample"])
	assert.Equal(t, int64(15), values["aggregator_series_flushed"])
	assert.Equal(t, int64(13), values["aggregator_event"])
	assert.Equal(t, int64(14), values["aggregator_service_check"])
	assert.Equal(t, int64(16), values["aggregator_events_flushed"])
	assert.Equal(t, int64(17), values["aggregator_service_check_flushed"])
	assert.Equal(t, int64(18), values["aggregator_number_of_flush"])
	assert.Equal(t, int64(19), values["aggregator_flush_count_series"])
	assert.Equal(t, int64(20), values["aggregator_flush_count_sketches"])
	assert.Equal(t, int64(21), values["aggregator_flush_count_events"])
	assert.Equal(t, int64(22), values["aggregator_flush_count_service_checks"])
	assert.Equal(t, int64(23), values["aggregator_main_flush_time"])
	assert.Equal(t, int64(24), values["aggregator_event_flush_time"])
	assert.Equal(t, int64(25), values["aggregator_service_check_flush_time"])
	assert.NotContains(t, values, "forwarder_dropped_on_input", "the broader ADP dropped counter is not equivalent to the legacy expvar")
	assert.Len(t, values, len(expvarMappings))
}

func TestExpvarSeriesDistinguishesNoMatchFromMatchedZero(t *testing.T) {
	noMatch, parsed := expvarSeriesFromPromText(`# TYPE dogstatsd__processed counter
dogstatsd__processed{message_type="logs",state="ok"} 0
`)
	require.True(t, parsed)
	assert.Empty(t, noMatch)

	matchedZero, parsed := expvarSeriesFromPromText(`# TYPE dogstatsd__processed counter
dogstatsd__processed{message_type="metrics",state="ok"} 0
`)
	require.True(t, parsed)
	require.Len(t, matchedZero, 1)
	assert.Equal(t, "dogstatsd_metric_packets", matchedZero[0].mappingID)
	assert.Zero(t, matchedZero[0].value)
}

func TestExpvarMappingsDeclareLabelPolicy(t *testing.T) {
	seen := make(map[string]struct{}, len(expvarMappings))
	for _, mapping := range expvarMappings {
		_, duplicate := seen[mapping.id]
		require.Falsef(t, duplicate, "duplicate mapping id %q", mapping.id)
		seen[mapping.id] = struct{}{}

		if len(mapping.selectors) == 0 {
			require.Truef(t, mapping.matchAllLabelSets, "mapping %q must opt into matching all label sets", mapping.id)
		} else {
			require.Falsef(t, mapping.matchAllLabelSets, "mapping %q has both selectors and match-all enabled", mapping.id)
		}
	}
}

func TestExpvarSeriesFromPromTextRejectsTypeMismatchAndMalformedText(t *testing.T) {
	series, parsed := expvarSeriesFromPromText("# TYPE dogstatsd__udp_packets gauge\ndogstatsd__udp_packets 1\n")
	assert.True(t, parsed)
	assert.Empty(t, series)

	series, parsed = expvarSeriesFromPromText("# TYPE dogstatsd__udp_packets counter\ndogstatsd__udp_packets{state=\"ok\"} 1.5\n")
	assert.True(t, parsed)
	assert.Empty(t, series)

	series, parsed = expvarSeriesFromPromText("# TYPE dogstatsd__udp_packets counter\ndogstatsd__udp_packets{state=\"ok\"} 1")
	assert.False(t, parsed)
	assert.Empty(t, series)

}

func TestRemoteExpvarValuesOnlyUseADP(t *testing.T) {
	provides, _, _, _, ipcComp := buildComponent(t)
	component := provides.Comp.(*remoteAgentRegistry)

	_ = buildAndRegisterRemoteAgent(t, ipcComp, component, adpAgentFlavor, "Agent Data Plane", "123",
		withTelemetryProvider(compatibilityTelemetry),
	)
	_ = buildAndRegisterRemoteAgent(t, ipcComp, component, "process_agent", "Process Agent", "456",
		withTelemetryProvider(strings.ReplaceAll(compatibilityTelemetry, "10", "1000")),
	)

	values := component.getRemoteExpvarValues(t.Context())
	require.Contains(t, values, "agent-data-plane")
	assert.NotContains(t, values, "process-agent")
	assert.Equal(t, int64(12), values["agent-data-plane"]["dogstatsd_udp_packets"])
}

func TestRemoteExpvarGaugeUsesLatestValueAndIsRemovedOnDeregistration(t *testing.T) {
	provides, _, _, _, ipcComp := buildComponent(t)
	component := provides.Comp.(*remoteAgentRegistry)
	agent := buildAndRegisterRemoteAgent(t, ipcComp, component, adpAgentFlavor, "Agent Data Plane", "123",
		withTelemetryProvider("# TYPE transactions__retry_queue_size gauge\ntransactions__retry_queue_size{domain=\"metrics\"} 4\n"),
	)

	values := component.getRemoteExpvarValues(t.Context())
	assert.Equal(t, int64(4), values["agent-data-plane"]["forwarder_retry_queue_size"])
	assert.Empty(t, component.expvarCache.counters)
	assert.Len(t, component.expvarCache.gauges, 1)

	agent.setPromText("# TYPE transactions__retry_queue_size gauge\ntransactions__retry_queue_size{domain=\"metrics\"} 2\n")
	component.expvarCache.values = nil
	values = component.getRemoteExpvarValues(t.Context())
	assert.Equal(t, int64(2), values["agent-data-plane"]["forwarder_retry_queue_size"], "gauges should use the latest value, not accumulate")

	agent.Stop()
	component.agentMapMu.Lock()
	clear(component.agentMap)
	component.agentMapMu.Unlock()
	component.expvarCache.values = nil
	values = component.getRemoteExpvarValues(t.Context())
	assert.NotContains(t, values, "agent-data-plane")
	assert.Empty(t, component.expvarCache.gauges)
}

func TestRemoteExpvarCounterRemainsMonotonicAfterResetAndFailure(t *testing.T) {
	provides, _, _, _, ipcComp := buildComponent(t)
	component := provides.Comp.(*remoteAgentRegistry)

	agent := buildAndRegisterRemoteAgent(t, ipcComp, component, adpAgentFlavor, "Agent Data Plane", "123",
		withTelemetryProvider("# TYPE dogstatsd__udp_packets counter\ndogstatsd__udp_packets{state=\"ok\"} 10\n"),
	)

	values := component.getRemoteExpvarValues(t.Context())
	assert.Equal(t, int64(10), values["agent-data-plane"]["dogstatsd_udp_packets"])
	assert.Len(t, component.expvarCache.counters, 1)
	for _, state := range component.expvarCache.counters {
		assert.False(t, state.hasOrigin, "origin tracking is only used when the origin label is present")
	}

	// A second read inside the cache window reuses the same remote snapshot.
	agent.setPromText("# TYPE dogstatsd__udp_packets counter\ndogstatsd__udp_packets{state=\"ok\"} 11\n")
	values = component.getRemoteExpvarValues(t.Context())
	assert.Equal(t, int64(10), values["agent-data-plane"]["dogstatsd_udp_packets"])

	agent.setPromText("# TYPE dogstatsd__udp_packets counter\ndogstatsd__udp_packets{state=\"ok\"} 3\n")
	component.expvarCache.values = nil
	values = component.getRemoteExpvarValues(t.Context())
	assert.Equal(t, int64(13), values["agent-data-plane"]["dogstatsd_udp_packets"])

	agent.Stop()
	// Explicitly remove the disconnected fixture from the registry so this assertion exercises
	// counter retirement on deregistration rather than the registry's idle-timeout sweep.
	component.agentMapMu.Lock()
	clear(component.agentMap)
	component.agentMapMu.Unlock()
	component.expvarCache.values = nil
	values = component.getRemoteExpvarValues(t.Context())
	assert.Equal(t, int64(13), values["agent-data-plane"]["dogstatsd_udp_packets"])
	assert.Empty(t, component.expvarCache.counters, "unregistered process series should be compacted")

	// A re-registered process gets a new identity, while the prior process's
	// accumulated value remains part of the monotonic remote total.
	_ = buildAndRegisterRemoteAgent(t, ipcComp, component, adpAgentFlavor, "Agent Data Plane", "456",
		withTelemetryProvider("# TYPE dogstatsd__udp_packets counter\ndogstatsd__udp_packets{state=\"ok\"} 4\n"),
	)
	component.expvarCache.values = nil
	values = component.getRemoteExpvarValues(t.Context())
	assert.Equal(t, int64(17), values["agent-data-plane"]["dogstatsd_udp_packets"])
}

func TestRemoteExpvarProcessInstanceSurvivesReregistrationAndPIDReuse(t *testing.T) {
	provides, _, _, _, ipcComp := buildComponent(t)
	component := provides.Comp.(*remoteAgentRegistry)
	register := func(processID, raw string) *testRemoteAgentServer {
		agent := buildRemoteAgent(t, ipcComp, adpAgentFlavor, "Agent Data Plane", "1",
			withTelemetryProvider("# TYPE dogstatsd__udp_packets counter\ndogstatsd__udp_packets{state=\"ok\"} "+raw+"\n"),
		)
		agent.ProcessInstanceID = processID
		sessionID, _, err := component.RegisterRemoteAgent(&agent.RegistrationData)
		require.NoError(t, err)
		agent.setRegisteredSessionID(sessionID)
		return agent
	}
	read := func() int64 {
		component.expvarCache.values = nil
		return component.getRemoteExpvarValues(t.Context())["agent-data-plane"]["dogstatsd_udp_packets"]
	}

	first := register("process-a", "10")
	assert.Equal(t, int64(10), read())
	registered := component.GetRegisteredAgents()
	require.Len(t, registered, 1)
	firstIdentity := remoteAgentIdentity(registered[0])

	// The same process re-registers after Core read expvars during an absence.
	first.Stop()
	component.agentMapMu.Lock()
	clear(component.agentMap)
	component.agentMapMu.Unlock()
	assert.Equal(t, int64(10), read())
	assert.Len(t, component.expvarCache.counters, 1, "retain the last raw baseline while the process is absent")

	second := register("process-a", "10")
	assert.Equal(t, int64(10), read(), "do not count an unchanged raw value twice")
	second.setPromText("# TYPE dogstatsd__udp_packets counter\ndogstatsd__udp_packets{state=\"ok\"} 12\n")
	assert.Equal(t, int64(12), read())

	// PID 1 is reused before the old registration disappears. The new process's
	// first value exceeds the old raw value, so a decrease cannot signal a reset.
	// The old process answers with an error, since a stopped server would make
	// reads wait for the query timeout.
	second.setTelemetryErr(status.Error(codes.Unavailable, "process exited"))
	third := register("process-b", "20")
	assert.Equal(t, int64(32), read(), "both process lifetimes contribute independently")

	component.agentMapMu.Lock()
	delete(component.agentMap, second.registeredSessionID)
	component.agentMapMu.Unlock()
	assert.Equal(t, int64(32), read(), "keep the old process baseline while a replacement is active")
	assert.Len(t, component.expvarCache.counters, 2)

	// A briefly absent old process can still return while the new one is active.
	returning := register("process-a", "12")
	assert.Equal(t, int64(32), read(), "do not count the returning process twice")
	returning.Stop()
	component.agentMapMu.Lock()
	delete(component.agentMap, returning.registeredSessionID)
	component.agentMapMu.Unlock()
	for key, state := range component.expvarCache.counters {
		if key.agentIdentity == firstIdentity {
			state.lastSeen = time.Now().Add(-remoteExpvarReplacedIdleTTL - time.Second)
		}
	}
	assert.Equal(t, int64(32), read(), "retire the old generation exactly once after the grace period")
	assert.Len(t, component.expvarCache.counters, 1)
	assert.Equal(t, int64(12), component.expvarCache.retiredTotals["agent-data-plane"]["dogstatsd_udp_packets"])
	third.setPromText("# TYPE dogstatsd__udp_packets counter\ndogstatsd__udp_packets{state=\"ok\"} 21\n")
	assert.Equal(t, int64(33), read())
}

func TestRemoteExpvarPrefersNewestSessionForOneProcess(t *testing.T) {
	provides, _, _, _, ipcComp := buildComponent(t)
	component := provides.Comp.(*remoteAgentRegistry)
	register := func(raw string) *testRemoteAgentServer {
		agent := buildRemoteAgent(t, ipcComp, adpAgentFlavor, "Agent Data Plane", "1",
			withTelemetryProvider("# TYPE dogstatsd__udp_packets counter\ndogstatsd__udp_packets{state=\"ok\"} "+raw+"\n"),
		)
		agent.ProcessInstanceID = "same-process"
		sessionID, _, err := component.RegisterRemoteAgent(&agent.RegistrationData)
		require.NoError(t, err)
		agent.setRegisteredSessionID(sessionID)
		return agent
	}
	oldSession := register("10")
	assert.Equal(t, int64(10), component.getRemoteExpvarValues(t.Context())["agent-data-plane"]["dogstatsd_udp_packets"])

	// Both sessions are still valid for the same process. A stale response from
	// the older session must not be mistaken for a counter reset.
	oldSession.setPromText("# TYPE dogstatsd__udp_packets counter\ndogstatsd__udp_packets{state=\"ok\"} 20\n")
	newSession := register("12")
	component.expvarCache.values = nil
	assert.Equal(t, int64(12), component.getRemoteExpvarValues(t.Context())["agent-data-plane"]["dogstatsd_udp_packets"])
	assert.Len(t, component.expvarCache.counters, 1)
	newSession.setPromText("# TYPE dogstatsd__udp_packets counter\ndogstatsd__udp_packets{state=\"ok\"} 13\n")
	component.expvarCache.values = nil
	assert.Equal(t, int64(13), component.getRemoteExpvarValues(t.Context())["agent-data-plane"]["dogstatsd_udp_packets"])
}

func TestRemoteExpvarOriginStateExpiresAfterIdle(t *testing.T) {
	provides, _, _, _, ipcComp := buildComponent(t)
	component := provides.Comp.(*remoteAgentRegistry)
	agent := buildAndRegisterRemoteAgent(t, ipcComp, component, adpAgentFlavor, "Agent Data Plane", "123",
		withTelemetryProvider("# TYPE dogstatsd__processed counter\ndogstatsd__processed{message_type=\"metrics\",state=\"ok\",origin=\"container_id://worker-1\"} 10\n"),
	)

	values := component.getRemoteExpvarValues(t.Context())
	assert.Equal(t, int64(10), values["agent-data-plane"]["dogstatsd_metric_packets"])

	registeredAgents := component.GetRegisteredAgents()
	require.Len(t, registeredAgents, 1)
	series, parsed := expvarSeriesFromPromText(agent.getPromText())
	require.True(t, parsed)
	require.Len(t, series, 1)
	counterKey := remoteSeriesKey{
		agentIdentity: remoteAgentIdentity(registeredAgents[0]),
		agentName:     registeredAgents[0].SanitizedDisplayName,
		mappingID:     series[0].mappingID,
		labels:        series[0].labels,
	}
	state := component.expvarCache.counters[counterKey]
	require.NotNil(t, state)
	initialLastSeen := state.lastSeen

	// Presence refreshes last-seen even when the absolute counter does not change.
	state.lastSeen = time.Now().Add(-remoteExpvarOriginIdleTTL - time.Second)
	component.expvarCache.values = nil
	values = component.getRemoteExpvarValues(t.Context())
	assert.Equal(t, int64(10), values["agent-data-plane"]["dogstatsd_metric_packets"])
	assert.GreaterOrEqual(t, state.lastSeen, initialLastSeen)
	assert.Contains(t, component.expvarCache.counters, counterKey)

	// Once the origin-labeled series disappears, its completed total is compacted and the
	// per-series state is evicted.
	agent.setPromText("")
	state.lastSeen = time.Now().Add(-remoteExpvarOriginIdleTTL - time.Second)
	component.expvarCache.values = nil
	values = component.getRemoteExpvarValues(t.Context())
	assert.Equal(t, int64(10), values["agent-data-plane"]["dogstatsd_metric_packets"])
	assert.NotContains(t, component.expvarCache.counters, counterKey)
	assert.Equal(t, int64(10), component.expvarCache.retiredTotals["agent-data-plane"]["dogstatsd_metric_packets"])
}

func TestRemoteExpvarValuesHonorCallerContext(t *testing.T) {
	provides, _, cfg, _, ipcComp := buildComponent(t)
	cfg.SetInTest("remote_agent.registry.query_timeout", 10*time.Second)
	component := provides.Comp.(*remoteAgentRegistry)
	_ = buildAndRegisterRemoteAgent(t, ipcComp, component, adpAgentFlavor, "Agent Data Plane", "123",
		withTelemetryProvider("# TYPE dogstatsd__udp_packets counter\ndogstatsd__udp_packets{state=\"ok\"} 10\n"),
		withDelay(2*time.Second),
	)

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	values := provides.ExpvarSource(ctx)
	assert.Less(t, time.Since(start), time.Second, "the caller's deadline should bound the remote queries, not the query timeout")
	assert.Empty(t, values)
	assert.Nil(t, component.expvarCache.values, "a snapshot cut short by the caller should not be cached for other callers")
}

func TestRemoteExpvarOriginStateExpiresWhenIdentifiedAgentIsAbsent(t *testing.T) {
	provides, _, _, _, ipcComp := buildComponent(t)
	component := provides.Comp.(*remoteAgentRegistry)
	agent := buildRemoteAgent(t, ipcComp, adpAgentFlavor, "Agent Data Plane", "1",
		withTelemetryProvider("# TYPE dogstatsd__processed counter\ndogstatsd__processed{message_type=\"metrics\",state=\"ok\",origin=\"worker\"} 5\n"),
	)
	agent.ProcessInstanceID = "process-a"
	sessionID, _, err := component.RegisterRemoteAgent(&agent.RegistrationData)
	require.NoError(t, err)
	agent.setRegisteredSessionID(sessionID)
	assert.Equal(t, int64(5), component.getRemoteExpvarValues(t.Context())["agent-data-plane"]["dogstatsd_metric_packets"])

	agent.Stop()
	component.agentMapMu.Lock()
	clear(component.agentMap)
	component.agentMapMu.Unlock()
	component.expvarCache.values = nil
	assert.Equal(t, int64(5), component.getRemoteExpvarValues(t.Context())["agent-data-plane"]["dogstatsd_metric_packets"])
	assert.Len(t, component.expvarCache.counters, 1, "retain the origin baseline for a short registration gap")

	for _, state := range component.expvarCache.counters {
		state.lastSeen = time.Now().Add(-remoteExpvarOriginIdleTTL - time.Second)
	}
	component.expvarCache.values = nil
	assert.Equal(t, int64(5), component.getRemoteExpvarValues(t.Context())["agent-data-plane"]["dogstatsd_metric_packets"])
	assert.Empty(t, component.expvarCache.counters, "absent origins must not be retained indefinitely")
	assert.Equal(t, int64(5), component.expvarCache.retiredTotals["agent-data-plane"]["dogstatsd_metric_packets"])
}

func TestMappedRemoteValuesMergeWithoutPublishingNewExpvars(t *testing.T) {
	local := ensureExpvarInt(t, []string{"dogstatsd-udp", "Packets"})
	local.Set(8)

	provides, lc, _, _, ipcComp := buildComponent(t)
	component := provides.Comp.(*remoteAgentRegistry)
	require.NoError(t, lc.Start(t.Context()))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second) //nolint:usetesting
		defer cancel()
		_ = lc.Stop(ctx)
	})

	_ = buildAndRegisterRemoteAgent(t, ipcComp, component, adpAgentFlavor, "Agent Data Plane", "123",
		withTelemetryProvider("# TYPE dogstatsd__udp_packets counter\ndogstatsd__udp_packets{state=\"ok\"} 5\n"),
	)
	component.expvarCache.values = nil

	var got map[string]any
	require.NoError(t, json.Unmarshal([]byte(expvar.Get("dogstatsd-udp").String()), &got))
	assert.Equal(t, float64(8), got["Packets"], "the legacy root is combined when rendered, not mutated at registration")

	response := httptest.NewRecorder()
	expvarcompat.Handler(expvar.Handler(), provides.ExpvarSource).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/debug/vars", nil))
	require.Equal(t, http.StatusOK, response.Code)
	var snapshot map[string]any
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &snapshot))
	assert.Equal(t, float64(13), snapshot["dogstatsd-udp"].(map[string]any)["Packets"])

	assert.NotContains(t, snapshot, "remote_agents")
	assert.Nil(t, expvar.Get("remote_agents"), "do not register ADP telemetry as expvars")
	remote := provides.ExpvarSource(t.Context())
	assert.Equal(t, int64(5), remote["agent-data-plane"].(map[string]any)["dogstatsd-udp"].(map[string]any)["Packets"])
}

func ensureExpvarInt(t *testing.T, path []string) *expvar.Int {
	t.Helper()
	require.NotEmpty(t, path)

	root, ok := expvar.Get(path[0]).(*expvar.Map)
	if !ok {
		root = expvar.NewMap(path[0])
	}
	parent := root
	for _, key := range path[1 : len(path)-1] {
		child, ok := parent.Get(key).(*expvar.Map)
		if !ok {
			child = new(expvar.Map).Init()
			parent.Set(key, child)
		}
		parent = child
	}

	leaf := path[len(path)-1]
	if value, ok := parent.Get(leaf).(*expvar.Int); ok {
		return value
	}
	value := new(expvar.Int)
	parent.Set(leaf, value)
	return value
}
