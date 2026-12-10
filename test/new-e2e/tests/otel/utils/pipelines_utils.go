// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package utils contains util functions for OTel e2e tests
package utils

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/DataDog/datadog-agent/comp/core/tagger/types"
	"github.com/DataDog/datadog-agent/pkg/proto/pbgo/trace/idx"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/apps"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/environments"
	"github.com/DataDog/datadog-agent/test/fakeintake/aggregator"
	fakeintake "github.com/DataDog/datadog-agent/test/fakeintake/client"
)

const (
	// CalendarService is the default service value for the calendar app
	CalendarService          = "calendar-rest-go"
	calendarTopLevelResource = "GET"

	env                  = "e2e"
	version              = "1.0"
	customAttribute      = "custom.attribute"
	customAttributeValue = "true"
	log1Body             = "getting random date"
	log2Body             = "random date"

	// customLabelKey is a pod label on the calendar app that the base Helm
	// values (see kubernetesResourcesLabelsAsTags in buildLinuxHelmValues) map
	// to the "domain" tag via labels-as-tags -- i.e. a tag that is NOT part of
	// the curated OTel resource attribute conventions the infraattributes
	// processor always keeps as resource attributes. This is used to validate
	// the logs_tags_as_ddtags option, which only affects tags like this one.
	customLabelKey   = "x-parent-type"
	customLabelValue = "e2e-test"
	customLabelTag   = "domain"
)

// OTelTestSuite is an interface for the OTel e2e test suite.
type OTelTestSuite interface {
	T() *testing.T
	Env() *environments.Kubernetes
}

// IAParams contains options for different infra attribute testing scenarios
type IAParams struct {
	// InfraAttributes indicates whether this test should check for infra attributes
	InfraAttributes bool

	// EKS indicates if this test should check for EKS specific properties
	EKS bool

	// Cardinality represents the tag cardinality used by this test
	Cardinality types.TagCardinality

	// LogsTagsAsDDTags indicates whether the infraattributes processor's
	// logs_tags_as_ddtags option is enabled for this test, i.e. whether
	// custom tagger-derived tags (e.g. customLabelTag) are expected as real
	// log tags instead of log attributes.
	LogsTagsAsDDTags bool

	// SkipCustomLabelTag skips testCustomLabelAsTag. Set this for deployments
	// that don't configure kubernetesResourcesLabelsAsTags (e.g. the
	// standalone otel-agent DaemonSet, which has no Helm chart / Cluster
	// Agent backing the tagger's labels-as-tags mapping), where customLabelTag
	// is never produced regardless of LogsTagsAsDDTags.
	SkipCustomLabelTag bool
}

// TestTraces tests that OTLP traces are received through OTel pipelines as expected
func TestTraces(s OTelTestSuite, iaParams IAParams) {
	err := s.Env().FakeIntake.Client().FlushServerAndResetAggregators()
	require.NoError(s.T(), err)

	var traces []*aggregator.TracePayload
	var own []*idx.TracerPayload
	var ownPods map[string]bool
	var foreignHosts []string
	s.T().Log("Waiting for traces")
	require.EventuallyWithT(s.T(), func(c *assert.CollectT) {
		traces, err = s.Env().FakeIntake.Client().GetTraces()
		if !assert.NoError(c, err) {
			return
		}
		ownPods = calendarAppPodUIDs(c, s)
		own, foreignHosts = ownTracerPayloads(traces, ownPods)
		if !assert.NotEmpty(c, own, "no traces besides other pods'") {
			return
		}
		tp := own[0]
		if !assert.NotEmpty(c, tp.Chunks) || !assert.NotEmpty(c, tp.Chunks[0].Spans) {
			return
		}
		assert.Equal(c, CalendarService, fakeintake.IdxStr(tp.Strings, tp.Chunks[0].Spans[0].ServiceRef))
		if iaParams.InfraAttributes {
			ctags, ok := getContainerTags(c, tp)
			assert.True(c, ok)
			assert.NotNil(c, ctags["kube_ownerref_kind"])
		}
	}, 5*time.Minute, 10*time.Second)
	logForeignHosts(s, "traces", foreignHosts)
	s.T().Log("Got traces", s.T().Name(), traces)
	requireNoOwnLegacyTracerPayloads(s.T(), traces, ownPods)

	// Verify tags on traces and spans
	tp := own[0]
	strs := tp.Strings
	assert.Equal(s.T(), env, fakeintake.IdxStr(strs, tp.EnvRef))
	assert.Equal(s.T(), version, fakeintake.IdxStr(strs, tp.AppVersionRef))
	require.NotEmpty(s.T(), tp.Chunks)
	require.NotEmpty(s.T(), tp.Chunks[0].Spans)
	spans := tp.Chunks[0].Spans
	for _, sp := range spans {
		assert.Equal(s.T(), CalendarService, fakeintake.IdxStr(strs, sp.ServiceRef))
		assert.Equal(s.T(), env, fakeintake.IdxStr(strs, sp.EnvRef))
		assert.Equal(s.T(), version, fakeintake.IdxStr(strs, sp.VersionRef))
		assert.Equal(s.T(), customAttributeValue, idxStrAttr(strs, sp.Attributes, customAttribute))
		assert.Equal(s.T(), idxStrAttr(strs, sp.Attributes, "k8s.node.name"), fakeintake.IdxStr(strs, tp.HostnameRef))
		if sp.Kind == idx.SpanKind_SPAN_KIND_CLIENT {
			assert.Equal(s.T(), "calendar-rest-go", idxStrAttr(strs, sp.Attributes, "otel.library.name"))
		} else {
			assert.Equal(s.T(), "go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp", idxStrAttr(strs, sp.Attributes, "otel.library.name"))
		}
		ctags, ok := getContainerTags(s.T(), tp)
		assert.True(s.T(), ok)
		assert.Equal(s.T(), idxStrAttr(strs, sp.Attributes, "k8s.container.name"), ctags["kube_container_name"])
		assert.Equal(s.T(), idxStrAttr(strs, sp.Attributes, "k8s.namespace.name"), ctags["kube_namespace"])
		assert.Equal(s.T(), idxStrAttr(strs, sp.Attributes, "k8s.pod.name"), ctags["pod_name"])

		// Verify container tags from infraattributes processor
		if iaParams.InfraAttributes {
			maps.Copy(ctags, idxStrAttrs(strs, sp.Attributes))
			testInfraTags(s.T(), ctags, iaParams)
		}
	}
}

// TestTracesWithSpanReceiverV2 tests that OTLP traces are received through OTel pipelines as expected with updated OTLP span receiver
func TestTracesWithSpanReceiverV2(s OTelTestSuite) {
	var err error
	var traces []*aggregator.TracePayload
	var own []*idx.TracerPayload
	var ownPods map[string]bool
	var foreignHosts []string
	s.T().Log("Waiting for traces")
	require.EventuallyWithT(s.T(), func(c *assert.CollectT) {
		traces, err = s.Env().FakeIntake.Client().GetTraces()
		if !assert.NoError(c, err) {
			s.T().Log("Error getting traces", s.T().Name(), err)
			return
		}
		ownPods = calendarAppPodUIDs(c, s)
		own, foreignHosts = ownTracerPayloads(traces, ownPods)
		if !assert.NotEmpty(c, own, "no traces besides other pods'") {
			s.T().Log("No traces besides other pods'", s.T().Name())
			return
		}
		tp := own[0]
		if !assert.NotEmpty(c, tp.Chunks) || !assert.NotEmpty(c, tp.Chunks[0].Spans) {
			return
		}
		assert.Equal(c, CalendarService, fakeintake.IdxStr(tp.Strings, tp.Chunks[0].Spans[0].ServiceRef))
	}, 5*time.Minute, 10*time.Second)
	logForeignHosts(s, "traces", foreignHosts)
	s.T().Log("Got traces", s.T().Name(), traces)
	requireNoOwnLegacyTracerPayloads(s.T(), traces, ownPods)

	// Verify tags on traces and spans
	tp := own[0]
	strs := tp.Strings
	assert.Equal(s.T(), env, fakeintake.IdxStr(strs, tp.EnvRef))
	assert.Equal(s.T(), version, fakeintake.IdxStr(strs, tp.AppVersionRef))
	require.NotEmpty(s.T(), tp.Chunks)
	require.NotEmpty(s.T(), tp.Chunks[0].Spans)
	chunk := tp.Chunks[0]
	// The trace ID is carried once per chunk in the indexed format, instead of on every span.
	assert.NotZero(s.T(), fakeintake.IdxChunkTraceID(chunk))
	spans := chunk.Spans
	ctags, ok := getContainerTags(s.T(), tp)

	for _, sp := range spans {
		assert.Equal(s.T(), CalendarService, fakeintake.IdxStr(strs, sp.ServiceRef))
		assert.Equal(s.T(), env, fakeintake.IdxStr(strs, sp.EnvRef))
		assert.Equal(s.T(), version, fakeintake.IdxStr(strs, sp.VersionRef))
		assert.Equal(s.T(), customAttributeValue, idxStrAttr(strs, sp.Attributes, customAttribute))
		if sp.Kind == idx.SpanKind_SPAN_KIND_CLIENT {
			assert.Equal(s.T(), "client.request", fakeintake.IdxStr(strs, sp.NameRef))
			assert.Equal(s.T(), "getDate", fakeintake.IdxStr(strs, sp.ResourceRef))
			assert.Equal(s.T(), "http", fakeintake.IdxStr(strs, sp.TypeRef))
			assert.NotZero(s.T(), sp.ParentID)
			assert.Equal(s.T(), "calendar-rest-go", idxStrAttr(strs, sp.Attributes, "otel.library.name"))
		} else {
			assert.Equal(s.T(), idx.SpanKind_SPAN_KIND_SERVER, sp.Kind)
			assert.Equal(s.T(), "http.server.request", fakeintake.IdxStr(strs, sp.NameRef))
			assert.Equal(s.T(), "GET", fakeintake.IdxStr(strs, sp.ResourceRef))
			assert.Equal(s.T(), "web", fakeintake.IdxStr(strs, sp.TypeRef))
			assert.Zero(s.T(), sp.ParentID)
			assert.Equal(s.T(), "go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp", idxStrAttr(strs, sp.Attributes, "otel.library.name"))
		}
		assert.NotZero(s.T(), sp.SpanID)
		assert.Equal(s.T(), idxStrAttr(strs, sp.Attributes, "k8s.node.name"), fakeintake.IdxStr(strs, tp.HostnameRef))
		assert.True(s.T(), ok)
		assert.Equal(s.T(), idxStrAttr(strs, sp.Attributes, "k8s.container.name"), ctags["kube_container_name"])
		assert.Equal(s.T(), idxStrAttr(strs, sp.Attributes, "k8s.namespace.name"), ctags["kube_namespace"])
		assert.Equal(s.T(), idxStrAttr(strs, sp.Attributes, "k8s.pod.name"), ctags["pod_name"])
	}
}

// TestTracesWithOperationAndResourceName tests that OTLP traces are received through OTel pipelines as expected with updated operation and resource name logic
func TestTracesWithOperationAndResourceName(
	s OTelTestSuite,
	clientOperationName string,
	clientResourceName string,
	serverOperationName string,
	serverResourceName string,
) {
	var err error
	var traces []*aggregator.TracePayload
	var own []*idx.TracerPayload
	var ownPods map[string]bool
	var foreignHosts []string
	s.T().Log("Waiting for traces")
	require.EventuallyWithT(s.T(), func(c *assert.CollectT) {
		traces, err = s.Env().FakeIntake.Client().GetTraces()
		if !assert.NoError(c, err) {
			s.T().Log("Error getting traces", s.T().Name(), err)
			return
		}
		ownPods = calendarAppPodUIDs(c, s)
		own, foreignHosts = ownTracerPayloads(traces, ownPods)
		if !assert.NotEmpty(c, own, "no traces besides other pods'") {
			s.T().Log("No traces besides other pods'", s.T().Name())
			return
		}
		tp := own[0]
		if !assert.NotEmpty(c, tp.Chunks) || !assert.NotEmpty(c, tp.Chunks[0].Spans) {
			return
		}
		assert.Equal(c, CalendarService, fakeintake.IdxStr(tp.Strings, tp.Chunks[0].Spans[0].ServiceRef))
	}, 5*time.Minute, 10*time.Second)
	logForeignHosts(s, "traces", foreignHosts)
	s.T().Log("Got traces", s.T().Name(), traces)
	requireNoOwnLegacyTracerPayloads(s.T(), traces, ownPods)

	tp := own[0]
	require.NotEmpty(s.T(), tp.Chunks)
	require.NotEmpty(s.T(), tp.Chunks[0].Spans)
	strs := tp.Strings
	spans := tp.Chunks[0].Spans

	for _, sp := range spans {
		if sp.Kind == idx.SpanKind_SPAN_KIND_CLIENT {
			assert.Equal(s.T(), clientOperationName, fakeintake.IdxStr(strs, sp.NameRef))
			assert.Equal(s.T(), clientResourceName, fakeintake.IdxStr(strs, sp.ResourceRef))
		} else {
			assert.Equal(s.T(), idx.SpanKind_SPAN_KIND_SERVER, sp.Kind)
			assert.Equal(s.T(), serverOperationName, fakeintake.IdxStr(strs, sp.NameRef))
			assert.Equal(s.T(), serverResourceName, fakeintake.IdxStr(strs, sp.ResourceRef))
		}
	}
}

// TestMetrics tests that OTLP metrics are received through OTel pipelines as expected
func TestMetrics(s OTelTestSuite, iaParams IAParams) {
	err := s.Env().FakeIntake.Client().FlushServerAndResetAggregators()
	require.NoError(s.T(), err)

	var metrics []*aggregator.MetricSeries
	var foreignHosts []string
	s.T().Log("Waiting for metrics")
	require.EventuallyWithT(s.T(), func(c *assert.CollectT) {
		tags := []string{fmt.Sprintf("service:%v", CalendarService)}
		if iaParams.InfraAttributes {
			tags = append(tags, "kube_ownerref_kind:replicaset")
		}
		metrics, err = s.Env().FakeIntake.Client().FilterMetrics("calendar-rest-go.api.counter", fakeintake.WithTags[*aggregator.MetricSeries](tags))
		assert.NoError(c, err)
		ownPods := calendarAppPodUIDs(c, s)
		metrics, foreignHosts = ownMetrics(metrics, ownPods)
		assert.NotEmpty(c, metrics, "no metrics besides other pods'")
	}, 5*time.Minute, 10*time.Second)
	logForeignHosts(s, "metrics", foreignHosts)
	s.T().Log("Got metrics", s.T().Name(), metrics)

	for _, metricSeries := range metrics {
		tags := getTagMapFromSlice(s.T(), metricSeries.Tags)
		assert.Equal(s.T(), CalendarService, tags["service"])
		assert.Equal(s.T(), env, tags["env"])
		assert.Equal(s.T(), version, tags["version"])
		assert.Equal(s.T(), customAttributeValue, tags[customAttribute])
		assert.Equal(s.T(), tags["k8s.container.name"], tags["kube_container_name"])
		assert.Equal(s.T(), tags["k8s.namespace.name"], tags["kube_namespace"])
		assert.Equal(s.T(), tags["k8s.pod.name"], tags["pod_name"])
		hasHostResource := false
		for _, resource := range metricSeries.Resources {
			if resource.Type == "host" {
				assert.Equal(s.T(), tags["k8s.node.name"], resource.Name)
				hasHostResource = true
			}
		}
		assert.True(s.T(), hasHostResource)

		// Verify container tags from infraattributes processor
		if iaParams.InfraAttributes {
			testInfraTags(s.T(), tags, iaParams)
		}
	}
}

// TestMetricsAttributesAsTags verifies that when the infraattributes processor's
// metrics_attributes_as_tags option is enabled, a custom tagger-derived tag
// (customLabelTag) is promoted onto metrics as a real Datadog tag -- surviving
// the metrics translator's allowlist -- WITHOUT enabling resource_attributes_as_tags.
//
// This is intentionally a separate helper from TestMetrics: TestMetrics asserts
// against OTel resource-attribute conventions (custom.attribute, k8s.pod.name,
// k8s.namespace.name, ...) that only surface as metric tags when
// resource_attributes_as_tags is enabled. metrics_attributes_as_tags is the
// targeted alternative to that broad, high-cardinality lever, so its suites do
// not enable it -- and enabling it would make the promotion assertion below
// meaningless, since customLabelTag would then appear regardless of this option.
func TestMetricsAttributesAsTags(s OTelTestSuite) {
	err := s.Env().FakeIntake.Client().FlushServerAndResetAggregators()
	require.NoError(s.T(), err)

	var metrics []*aggregator.MetricSeries
	s.T().Log("Waiting for metrics")
	require.EventuallyWithT(s.T(), func(c *assert.CollectT) {
		metrics, err = s.Env().FakeIntake.Client().FilterMetrics("calendar-rest-go.api.counter",
			fakeintake.WithTags[*aggregator.MetricSeries]([]string{
				fmt.Sprintf("service:%v", CalendarService),
				"kube_ownerref_kind:replicaset",
			}))
		assert.NoError(c, err)
		assert.NotEmpty(c, metrics)
	}, 5*time.Minute, 10*time.Second)
	s.T().Log("Got metrics", s.T().Name(), metrics)

	for _, metricSeries := range metrics {
		tags := getTagMapFromSlice(s.T(), metricSeries.Tags)
		assert.Equal(s.T(), CalendarService, tags["service"])
		// The custom tagger-derived tag is promoted under the
		// `datadog.container.tag.` prefix by the processor and surfaced as a real
		// metric tag by the translator only when metrics_attributes_as_tags is on.
		assert.Equal(s.T(), customLabelValue, tags[customLabelTag],
			"expected %q to be promoted to a metric tag when metrics_attributes_as_tags is enabled", customLabelTag)
	}
}

// TestLogs tests that OTLP logs are received through OTel pipelines as expected
func TestLogs(s OTelTestSuite, iaParams IAParams) {
	err := s.Env().FakeIntake.Client().FlushServerAndResetAggregators()
	require.NoError(s.T(), err)

	var logs []*aggregator.Log
	var foreignHosts []string
	s.T().Log("Waiting for logs")
	require.EventuallyWithT(s.T(), func(c *assert.CollectT) {
		if iaParams.InfraAttributes {
			logs, err = s.Env().FakeIntake.Client().FilterLogs(CalendarService, fakeintake.WithMessageContaining(log2Body), fakeintake.WithTags[*aggregator.Log]([]string{"kube_ownerref_kind:replicaset"}))
		} else {
			logs, err = s.Env().FakeIntake.Client().FilterLogs(CalendarService, fakeintake.WithMessageContaining(log2Body))
		}
		assert.NoError(c, err)
		ownPods := calendarAppPodUIDs(c, s)
		logs, foreignHosts = ownLogs(logs, ownPods)
		assert.NotEmpty(c, logs, "no logs besides other pods'")
	}, 5*time.Minute, 10*time.Second)
	logForeignHosts(s, "logs", foreignHosts)
	for _, l := range logs {
		s.T().Log("Got log", l)
	}

	require.NotEmpty(s.T(), logs)
	for _, log := range logs {
		tags := getLogTagsAndAttrs(s.T(), log)
		assert.Contains(s.T(), log.Message, log2Body)
		assert.Equal(s.T(), CalendarService, tags["service"])
		assert.Equal(s.T(), env, tags["env"])
		assert.Equal(s.T(), version, tags["version"])
		assert.Equal(s.T(), customAttributeValue, tags[customAttribute])
		assert.Equal(s.T(), tags["k8s.node.name"], log.HostName)
		assert.Equal(s.T(), tags["k8s.container.name"], tags["kube_container_name"])
		assert.Equal(s.T(), tags["k8s.namespace.name"], tags["kube_namespace"])
		assert.Equal(s.T(), tags["k8s.pod.name"], tags["pod_name"])

		// Verify container tags from infraattributes processor
		if iaParams.InfraAttributes {
			testInfraTags(s.T(), tags, iaParams)
			if !iaParams.SkipCustomLabelTag {
				testCustomLabelAsTag(s.T(), log, iaParams.LogsTagsAsDDTags)
			}
		}
	}
}

// TestHosts verifies that OTLP traces, metrics, and logs have consistent hostnames
func TestHosts(s OTelTestSuite) {
	err := s.Env().FakeIntake.Client().FlushServerAndResetAggregators()
	require.NoError(s.T(), err)

	var traces []*aggregator.TracePayload
	var ownPods map[string]bool
	var tracerPayloads []*idx.TracerPayload
	var metrics []*aggregator.MetricSeries
	var logs []*aggregator.Log
	var foreignTraceHosts, foreignMetricHosts, foreignLogHosts []string
	s.T().Log("Waiting for telemetry")
	require.EventuallyWithT(s.T(), func(c *assert.CollectT) {
		ownPods = calendarAppPodUIDs(c, s)
		var err error
		traces, err = s.Env().FakeIntake.Client().GetTraces()
		assert.NoError(c, err)
		tracerPayloads, foreignTraceHosts = ownTracerPayloads(traces, ownPods)
		assert.NotEmpty(c, tracerPayloads, "no traces besides other pods'")

		metrics, err = s.Env().FakeIntake.Client().FilterMetrics("calendar-rest-go.api.counter", fakeintake.WithTags[*aggregator.MetricSeries]([]string{fmt.Sprintf("service:%v", CalendarService)}))
		assert.NoError(c, err)
		metrics, foreignMetricHosts = ownMetrics(metrics, ownPods)
		assert.NotEmpty(c, metrics, "no metrics besides other pods'")

		logs, err = s.Env().FakeIntake.Client().FilterLogs(CalendarService, fakeintake.WithMessageContaining(log2Body))
		assert.NoError(c, err)
		logs, foreignLogHosts = ownLogs(logs, ownPods)
		assert.NotEmpty(c, logs, "no logs besides other pods'")
	}, 2*time.Minute, 10*time.Second)
	logForeignHosts(s, "traces", foreignTraceHosts)
	logForeignHosts(s, "metrics", foreignMetricHosts)
	logForeignHosts(s, "logs", foreignLogHosts)
	s.T().Log("Got telemetry")
	requireNoOwnLegacyTracerPayloads(s.T(), traces, ownPods)
	traceHostname := fakeintake.IdxStr(tracerPayloads[0].Strings, tracerPayloads[0].HostnameRef)

	var metricHostname string
	metric := metrics[0]
	for _, resource := range metric.Resources {
		if resource.Type == "host" {
			metricHostname = resource.Name
		}
	}

	logHostname := logs[0].HostName

	assert.Equal(s.T(), traceHostname, metricHostname)
	assert.Equal(s.T(), traceHostname, logHostname)
	assert.Equal(s.T(), logHostname, metricHostname)
}

// SignalCompression describes an intake endpoint and the compression algorithm
// its payloads are expected to use on the wire.
type SignalCompression struct {
	// Name is a human-readable signal label used in assertion messages.
	Name string
	// Endpoint is the intake route the signal is submitted to.
	Endpoint string
	// Encoding is the expected Content-Encoding recorded by fakeintake for
	// every payload on Endpoint (e.g. "zstd", "gzip").
	Encoding string
	// Required indicates the standard e2e workload reliably produces this
	// signal, so the test waits until at least one payload is observed. When
	// false, any observed payload is still asserted, but the signal need not be
	// present — e.g. sketches depend on the workload emitting histograms, and
	// APM stats may be absent depending on the deployed config.
	Required bool
}

// DefaultDDOTCompression returns the expected on-the-wire compression for a DDOT
// deployment running its default configuration: zstd for metrics (series and
// sketches), traces, and logs; gzip for APM stats — the deliberate exception,
// hardcoded in the trace stats writer (pkg/trace/writer/stats.go).
//
// Compression is configurable per signal type, so a suite that deploys a
// non-default config must build its own []SignalCompression (see TestCompression)
// rather than reuse this — the assertion tracks the configured compressor, it
// does not assume zstd.
func DefaultDDOTCompression() []SignalCompression {
	return []SignalCompression{
		{Name: "metrics", Endpoint: "/api/v2/series", Encoding: "zstd", Required: true},
		{Name: "sketches", Endpoint: "/api/beta/sketches", Encoding: "zstd", Required: false},
		{Name: "traces", Endpoint: "/api/v0.2/traces", Encoding: "zstd", Required: true},
		{Name: "logs", Endpoint: "/api/v2/logs", Encoding: "zstd", Required: true},
		{Name: "apm stats", Endpoint: "/api/v0.2/stats", Encoding: "gzip", Required: false},
	}
}

// TestCompression verifies that DDOT ships each signal to the intake using the
// expected compression algorithm, guarding against per-signal divergence on the
// wire (and, for the default zstd config, confirming the v2 series intake
// accepts zstd). The expected compressor is passed in per signal rather than
// assumed, so the assertion tracks the deployed configuration — compression is
// configurable per signal type. Pass DefaultDDOTCompression() for a default
// deployment, or a custom slice when a suite configures a non-default compressor.
//
// Signals flagged Required must produce at least one payload within the poll
// window; others are asserted only if present (their emission depends on the
// workload/config). The set of observed payloads is logged at the end so an
// absent optional signal is visible rather than silently "passing".
func TestCompression(s OTelTestSuite, signals []SignalCompression) {
	err := s.Env().FakeIntake.Client().FlushServerAndResetAggregators()
	require.NoError(s.T(), err)

	s.T().Log("Waiting for correctly-compressed payloads on all signal endpoints")
	require.EventuallyWithT(s.T(), func(c *assert.CollectT) {
		for _, sig := range signals {
			payloads, err := s.Env().FakeIntake.Client().GetRawPayloads(sig.Endpoint)
			if !assert.NoErrorf(c, err, "getting raw payloads for %s (%s)", sig.Name, sig.Endpoint) {
				continue
			}
			if sig.Required && !assert.NotEmptyf(c, payloads, "no %s payloads received on %s yet", sig.Name, sig.Endpoint) {
				continue
			}
			for _, p := range payloads {
				assert.Equalf(c, sig.Encoding, p.Encoding, "%s payloads must be %s-compressed (endpoint %s)", sig.Name, sig.Encoding, sig.Endpoint)
			}
		}
	}, 5*time.Minute, 10*time.Second)

	// Report what was actually observed so optional signals that produced no
	// payloads (e.g. sketches when the workload emits no histograms) are not
	// mistaken for validated coverage.
	for _, sig := range signals {
		payloads, err := s.Env().FakeIntake.Client().GetRawPayloads(sig.Endpoint)
		if err != nil {
			continue
		}
		s.T().Logf("compression: %s (%s) — %d payload(s) observed, expected %q", sig.Name, sig.Endpoint, len(payloads), sig.Encoding)
	}
}

// TestSampling tests that APM stats are correct when using probabilistic sampling
func TestSampling(s OTelTestSuite, computeTopLevelBySpanKind bool) {
	s.T().Log("Waiting for APM stats")
	var stats []*aggregator.APMStatsPayload
	var err error
	require.EventuallyWithT(s.T(), func(c *assert.CollectT) {
		stats, err = s.Env().FakeIntake.Client().GetAPMStats()
		require.NoError(c, err)
		require.NotEmpty(c, stats)
		hasStatsForService := false
		for _, payload := range stats {
			for _, csp := range payload.StatsPayload.Stats {
				for _, bucket := range csp.Stats {
					for _, cgs := range bucket.Stats {
						if cgs.Service == CalendarService {
							hasStatsForService = true
							// TODO: Add functionality in example app to verify exact number of hits
							require.True(c, cgs.Hits > 0)
							if computeTopLevelBySpanKind && cgs.SpanKind == "client" {
								require.EqualValues(c, cgs.TopLevelHits, 0)
							}
							if (computeTopLevelBySpanKind && cgs.SpanKind == "server") || cgs.Resource == calendarTopLevelResource {
								require.EqualValues(c, cgs.Hits, cgs.TopLevelHits)
							}
						}
					}
				}
			}
		}
		require.True(c, hasStatsForService)
	}, 5*time.Minute, 10*time.Second)
	s.T().Log("Got APM stats", stats)
}

// TestSpanDerivedPrimaryTags validates that keys listed under the Datadog
// connector's traces.span_derived_primary_tags are resolved off each span (or,
// failing that, its resource) and attached to the emitted APM stats as
// ClientGroupedStats.AdditionalMetricTags.
//
// The accompanying config (config/span-derived-primary-tags.yml) configures two
// keys, one per lookup path:
//   - "team" is stamped as a SPAN attribute by an attributes processor upstream
//     of the connector, covering the span-attribute path.
//   - "custom.attribute" is a RESOURCE attribute set by the calendar app,
//     covering the resource-attribute fallback path.
//
// "k8s.pod.name" is present on the spans but deliberately not configured, so it
// serves as a negative control: an unlisted key must not leak into the stats.
func TestSpanDerivedPrimaryTags(s OTelTestSuite) {
	const (
		wantSpanAttrTag = "team:checkout"
		wantResAttrTag  = customAttribute + ":" + customAttributeValue
		unlistedKey     = "k8s.pod.name"
	)

	s.T().Log("Waiting for APM stats with span-derived primary tags")
	require.EventuallyWithT(s.T(), func(c *assert.CollectT) {
		stats, err := s.Env().FakeIntake.Client().GetAPMStats()
		require.NoError(c, err)
		require.NotEmpty(c, stats)

		hasTaggedStats := false
		for _, payload := range stats {
			for _, csp := range payload.StatsPayload.Stats {
				for _, bucket := range csp.Stats {
					for _, cgs := range bucket.Stats {
						if cgs.Service != CalendarService {
							continue
						}
						if assert.ObjectsAreEqual([]string{wantSpanAttrTag, wantResAttrTag}, cgs.AdditionalMetricTags) ||
							assert.ObjectsAreEqual([]string{wantResAttrTag, wantSpanAttrTag}, cgs.AdditionalMetricTags) {
							hasTaggedStats = true
						}
						// Negative control: an unconfigured key must never be
						// aggregated, on any bucket.
						for _, tag := range cgs.AdditionalMetricTags {
							assert.NotEqual(c, unlistedKey, strings.SplitN(tag, ":", 2)[0],
								"unconfigured key %v must not be aggregated as a primary tag", unlistedKey)
						}
					}
				}
			}
		}
		require.True(c, hasTaggedStats,
			"no APM stats for service %v carrying both %v and %v in AdditionalMetricTags", CalendarService, wantSpanAttrTag, wantResAttrTag)
	}, 5*time.Minute, 10*time.Second)
}

// TestHeadBasedSamplingScaling validates that the Datadog connector scales APM
// stats up by the W3C tracestate head-sampling weight.
//
// The accompanying config (config/sampling-head-based.yml) runs two connectors
// over the same OTLP stream:
//   - datadog/unsampled sees 100% of traffic (service "calendar-rest-go"), so
//     its Hits are the ground-truth volume.
//   - datadog/sampled sits behind a 50% proportional probabilistic_sampler that
//     stamps an "ot=th:" tracestate; its service is renamed to
//     "calendar-rest-go-sampled". It observes only the sampled subset and must
//     recover the sampling weight from the tracestate to scale its Hits back up.
//
// With correct scaling the sampled connector's Hits approximate the unsampled
// baseline (ratio ~1.0). Without scaling they would be roughly half (~0.5), so
// the ratio band below both requires the fix and tolerates 50% sampling variance.
func TestHeadBasedSamplingScaling(s OTelTestSuite) {
	const sampledService = CalendarService + "-sampled"
	s.T().Log("Waiting for head-based-sampling APM stats")
	require.EventuallyWithT(s.T(), func(c *assert.CollectT) {
		stats, err := s.Env().FakeIntake.Client().GetAPMStats()
		require.NoError(c, err)
		require.NotEmpty(c, stats)

		var unsampledHits, sampledHits uint64
		for _, payload := range stats {
			for _, csp := range payload.StatsPayload.Stats {
				for _, bucket := range csp.Stats {
					for _, cgs := range bucket.Stats {
						switch cgs.Service {
						case CalendarService:
							unsampledHits += cgs.Hits
						case sampledService:
							sampledHits += cgs.Hits
						}
					}
				}
			}
		}
		s.T().Logf("head-based sampling hits: unsampled=%d sampled=%d", unsampledHits, sampledHits)

		// Require enough volume on both branches before comparing, so the ratio
		// is not dominated by sampling variance at low counts.
		require.Greater(c, unsampledHits, uint64(20), "not enough baseline volume yet")
		require.Greater(c, sampledHits, uint64(20), "not enough sampled volume yet")

		ratio := float64(sampledHits) / float64(unsampledHits)
		assert.Greater(c, ratio, 0.65,
			"sampled connector Hits should be scaled up to ~unsampled baseline (ratio %.2f); a ratio near 0.5 means the tracestate head-sampling weight was not applied", ratio)
		assert.Less(c, ratio, 1.5,
			"sampled connector Hits unexpectedly high (ratio %.2f)", ratio)
	}, 5*time.Minute, 10*time.Second)
}

const (
	originProductDatadogExporter     = 19
	originServicePrometheusReceiver  = 238
	originServiceHostmetricsReceiver = 224
)

// TestPrometheusMetrics tests that expected prometheus metrics are scraped
func TestPrometheusMetrics(s OTelTestSuite) {
	err := s.Env().FakeIntake.Client().FlushServerAndResetAggregators()
	require.NoError(s.T(), err)

	var otelcolMetrics []*aggregator.MetricSeries
	var traceAgentMetrics []*aggregator.MetricSeries
	s.T().Log("Waiting for metrics")
	require.EventuallyWithT(s.T(), func(c *assert.CollectT) {
		otelcolMetrics, err = s.Env().FakeIntake.Client().FilterMetrics("otelcol_process_uptime")
		assert.NoError(c, err)
		assert.NotEmpty(c, otelcolMetrics)
		for _, m := range otelcolMetrics {
			origin := m.Metadata.Origin
			assert.Equal(c, originProductDatadogExporter, int(origin.OriginProduct))
			assert.Equal(c, originServicePrometheusReceiver, int(origin.OriginService))
		}

		traceAgentMetrics, err = s.Env().FakeIntake.Client().FilterMetrics("datadog_trace_agent_trace_writer_spans")
		assert.NoError(c, err)
		assert.NotEmpty(c, traceAgentMetrics)
		for _, m := range traceAgentMetrics {
			origin := m.Metadata.Origin
			assert.Equal(c, originProductDatadogExporter, int(origin.OriginProduct))
			assert.Equal(c, originServicePrometheusReceiver, int(origin.OriginService))
		}
	}, 2*time.Minute, 10*time.Second)
	s.T().Log("Got otelcol_process_uptime", otelcolMetrics)
	s.T().Log("Got datadog_trace_agent_trace_writer_spans", traceAgentMetrics)
}

// TestHostMetrics tests that expected host metrics are scraped
func TestHostMetrics(s OTelTestSuite) {
	err := s.Env().FakeIntake.Client().FlushServerAndResetAggregators()
	require.NoError(s.T(), err)
	s.T().Log("Waiting for metrics")
	expectedMetrics := []string{
		"system.cpu.load_average.15m",
		"system.cpu.load_average.5m",
		"system.memory.usage",
	}
	require.EventuallyWithT(s.T(), func(c *assert.CollectT) {
		for _, m := range expectedMetrics {
			metrics, err := s.Env().FakeIntake.Client().FilterMetrics(m)
			assert.NoError(c, err)
			s.T().Log("Got host metric", metrics)
			assert.NotEmpty(c, metrics)
			for _, metric := range metrics {
				origin := metric.Metadata.Origin
				assert.Equal(c, originProductDatadogExporter, int(origin.OriginProduct))
				assert.Equal(c, originServiceHostmetricsReceiver, int(origin.OriginService))
			}
		}
	}, 1*time.Minute, 10*time.Second)
}

// getLoadBalancingSpans returns, for up to 3 spans of each of 4 services, the value of the
// span's "backend" attribute, which identifies the backend pipeline that exported it.
func getLoadBalancingSpans(t require.TestingT, traces []*aggregator.TracePayload) map[string][]string {
	requireIdxTracePayloads(t, traces)
	spanMap := make(map[string][]string)
	spans := 0
	for _, tracePayload := range traces {
		for _, tracerPayload := range tracePayload.IdxTracerPayloads {
			strs := tracerPayload.Strings
			for _, chunk := range tracerPayload.Chunks {
				for _, span := range chunk.Spans {
					service := fakeintake.IdxStr(strs, span.ServiceRef)
					if len(spanMap[service]) < 3 {
						spanMap[service] = append(spanMap[service], idxStrAttr(strs, span.Attributes, "backend"))
						spans++
					}
					if spans == 12 {
						return spanMap
					}
				}
			}
		}
	}
	require.Equal(t, 12, spans)
	return spanMap
}

func getLoadBalancingLogs(c require.TestingT, s OTelTestSuite, service string) {
	logs1, err := s.Env().FakeIntake.Client().FilterLogs(service, fakeintake.WithMessageMatching(log1Body))
	require.NoError(c, err)
	require.NotEmpty(c, logs1)
	log1 := logs1[0]
	log1Tags := getLogTagsAndAttrs(c, log1)

	logs2, err := s.Env().FakeIntake.Client().FilterLogs(service, fakeintake.WithMessageMatching(log2Body))
	require.NoError(c, err)
	require.NotEmpty(c, logs2)
	matchedLog := false
	for _, log2 := range logs2 {
		// Find second log with the same trace id
		log2Tags := getLogTagsAndAttrs(c, log2)
		if log1Tags["message"] != log2Tags["message"] && log1Tags["dd.trace_id"] == log2Tags["dd.trace_id"] {
			// Verify that logs with the same trace id are sent to the same backend
			s.T().Log("Log service", service+",", "Log trace_id", log1Tags["dd.trace_id"]+",", "Log1 Backend", log1Tags["backend"]+",", "Log2 Backend", log2Tags["backend"])
			require.Equal(c, log1Tags["backend"], log2Tags["backend"])
			matchedLog = true
			break
		}
	}
	require.True(c, matchedLog)
}

func getLoadBalancingMetrics(t require.TestingT, metrics []*aggregator.MetricSeries) map[string][]map[string]string {
	metricTagsMap := make(map[string][]map[string]string)
	ms := 0
	for _, metricSeries := range metrics {
		tags := getTagMapFromSlice(t, metricSeries.Tags)
		service := tags["service"]
		if len(metricTagsMap[service]) < 3 {
			metricTagsMap[service] = append(metricTagsMap[service], tags)
			ms++
		}
		if ms == 12 {
			return metricTagsMap
		}
	}
	require.Equal(t, 12, ms)
	return metricTagsMap
}

// TestLoadBalancing verifies that the loadbalancingexporter correctly routes traces and metrics by service
func TestLoadBalancing(s OTelTestSuite) {
	err := s.Env().FakeIntake.Client().FlushServerAndResetAggregators()
	require.NoError(s.T(), err)
	var spanMap map[string][]string
	var metricTagsMap map[string][]map[string]string

	s.T().Log("Waiting for telemetry")
	require.EventuallyWithT(s.T(), func(c *assert.CollectT) {
		traces, err := s.Env().FakeIntake.Client().GetTraces()
		require.NoError(c, err)
		require.NotEmpty(c, traces)
		spanMap = getLoadBalancingSpans(c, traces)

		metrics, err := s.Env().FakeIntake.Client().FilterMetrics("calendar-rest-go.api.counter")
		require.NoError(c, err)
		require.NotEmpty(c, metrics)
		metricTagsMap = getLoadBalancingMetrics(c, metrics)

		for service := range spanMap {
			getLoadBalancingLogs(c, s, service)
		}
	}, 5*time.Minute, 10*time.Second)
	s.T().Log("Got telemetry", s.T().Name())
	for service, spanBackends := range spanMap {
		backend := ""
		for _, spanBackend := range spanBackends {
			s.T().Log("Span service:", service+",", "Backend:", spanBackend)
			if backend == "" {
				backend = spanBackend
				continue
			}
			assert.Equal(s.T(), backend, spanBackend)
		}
	}
	for service, metricTags := range metricTagsMap {
		backend := ""
		for _, tags := range metricTags {
			s.T().Log("Metric service:", service+",", "Backend:", tags["backend"])
			if backend == "" {
				backend = tags["backend"]
				continue
			}
			assert.Equal(s.T(), backend, tags["backend"])
		}
	}
}

// TestCalendarApp starts the calendar app to send telemetry for e2e tests
func TestCalendarApp(s OTelTestSuite, ust bool, service string) {
	ctx := context.Background()
	err := s.Env().FakeIntake.Client().FlushServerAndResetAggregators()
	require.NoError(s.T(), err)

	s.T().Log("Starting calendar app:", service)
	createCalendarApp(ctx, s, ust, service)

	// Wait for calendar app to start
	require.EventuallyWithT(s.T(), func(c *assert.CollectT) {
		logs, err := s.Env().FakeIntake.Client().FilterLogs(service, fakeintake.WithMessageContaining(log2Body))
		assert.NoError(c, err)
		assert.NotEmpty(c, logs)
	}, 30*time.Minute, 10*time.Second)
}

func createCalendarApp(ctx context.Context, s OTelTestSuite, ust bool, service string) {
	var replicas int32 = 1
	name := calendarAppName(s, service)

	otlpEndpoint := fmt.Sprintf("http://%v:4317", s.Env().Agent.LinuxNodeAgent.LabelSelectors["app"])
	serviceSpec := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
			Labels: map[string]string{
				"helm.sh/chart":                "calendar-rest-go-0.1.0",
				"app.kubernetes.io/name":       name,
				"app.kubernetes.io/instance":   name,
				"app.kubernetes.io/version":    "0.15",
				"app.kubernetes.io/managed-by": "Helm",
			},
			Annotations: map[string]string{
				"openshift.io/deployment.name": "openshift",
			},
		},
		Spec: corev1.ServiceSpec{
			Type: corev1.ServiceTypeClusterIP,
			Ports: []corev1.ServicePort{
				{
					Port:       9090,
					TargetPort: intstr.FromString("http"),
					Protocol:   "TCP",
					Name:       "http",
				},
			},
			Selector: map[string]string{
				"app.kubernetes.io/name":     name,
				"app.kubernetes.io/instance": name,
			},
		},
	}
	deploymentSpec := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
			Labels: map[string]string{
				"helm.sh/chart":                "calendar-rest-go-0.1.0",
				"app.kubernetes.io/name":       name,
				"app.kubernetes.io/instance":   name,
				"app.kubernetes.io/version":    "0.15",
				"app.kubernetes.io/managed-by": "Helm",
			},
			Annotations: map[string]string{
				"openshift.io/deployment.name": "openshift",
			},
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{
					"app.kubernetes.io/name":     name,
					"app.kubernetes.io/instance": name,
				},
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						"helm.sh/chart":                "calendar-rest-go-0.1.0",
						"app.kubernetes.io/name":       name,
						"app.kubernetes.io/instance":   name,
						"app.kubernetes.io/version":    "0.15",
						"app.kubernetes.io/managed-by": "Helm",
						customLabelKey:                 customLabelValue,
					},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name:            name,
						Image:           "ghcr.io/datadog/apps-calendar-go:" + apps.Version,
						ImagePullPolicy: "IfNotPresent",
						Ports: []corev1.ContainerPort{{
							Name:          "http",
							ContainerPort: 9090,
						}},
						LivenessProbe: &corev1.Probe{
							ProbeHandler: corev1.ProbeHandler{
								HTTPGet: &corev1.HTTPGetAction{
									Path: "/calendar",
									Port: intstr.FromString("http"),
								},
							},
						},
						ReadinessProbe: &corev1.Probe{
							ProbeHandler: corev1.ProbeHandler{
								HTTPGet: &corev1.HTTPGetAction{
									Path: "/calendar",
									Port: intstr.FromString("http"),
								},
							},
						},
						Env: getCalendarAppEnvVars(name, otlpEndpoint, ust, service),
					},
					},
				},
			},
		},
	}

	_, err := s.Env().KubernetesCluster.Client().CoreV1().Services("datadog").Create(ctx, serviceSpec, metav1.CreateOptions{})
	require.NoError(s.T(), err, "Could not properly start service")
	_, err = s.Env().KubernetesCluster.Client().AppsV1().Deployments("datadog").Create(ctx, deploymentSpec, metav1.CreateOptions{})
	require.NoError(s.T(), err, "Could not properly start deployment")
}

func getCalendarAppEnvVars(name string, otlpEndpoint string, ust bool, service string) []corev1.EnvVar {
	envVars := []corev1.EnvVar{{
		Name:  "OTEL_CONTAINER_NAME",
		Value: name,
	}, {
		Name:      "OTEL_K8S_NAMESPACE",
		ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.namespace"}},
	}, {
		Name:      "OTEL_K8S_NODE_NAME",
		ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "spec.nodeName"}},
	}, {
		Name:      "OTEL_K8S_POD_NAME",
		ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.name"}},
	}, {
		Name:      "OTEL_K8S_POD_ID",
		ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.uid"}},
	}, {
		Name:  "OTEL_EXPORTER_OTLP_ENDPOINT",
		Value: otlpEndpoint,
	}, {
		Name:  "OTEL_EXPORTER_OTLP_PROTOCOL",
		Value: "grpc",
	}}
	resourceAttrs := "k8s.namespace.name=$(OTEL_K8S_NAMESPACE)," +
		"k8s.node.name=$(OTEL_K8S_NODE_NAME)," +
		"k8s.pod.name=$(OTEL_K8S_POD_NAME)," +
		"k8s.pod.uid=$(OTEL_K8S_POD_ID)," +
		"k8s.container.name=$(OTEL_CONTAINER_NAME)," +
		"host.name=$(OTEL_K8S_NODE_NAME)," +
		fmt.Sprintf("%v=%v", customAttribute, customAttributeValue)

	// Use Unified Service Tagging env vars instead of OTel env vars
	if ust {
		return append(envVars, []corev1.EnvVar{{
			Name:  "DD_SERVICE",
			Value: service,
		}, {
			Name:  "DD_ENV",
			Value: env,
		}, {
			Name:  "DD_VERSION",
			Value: version,
		}, {
			Name:  "OTEL_RESOURCE_ATTRIBUTES",
			Value: resourceAttrs,
		}}...)
	}

	return append(envVars, []corev1.EnvVar{{
		Name:  "OTEL_SERVICE_NAME",
		Value: service,
	}, {
		Name: "OTEL_RESOURCE_ATTRIBUTES",
		Value: resourceAttrs +
			fmt.Sprintf(",deployment.environment=%v,", env) +
			fmt.Sprintf("service.version=%v", version),
	}}...)
}

func testInfraTags(t *testing.T, tags map[string]string, iaParams IAParams) {
	assert.NotNil(t, tags["kube_deployment"])
	assert.NotNil(t, tags["kube_qos"])
	assert.NotNil(t, tags["kube_replica_set"])
	assert.NotNil(t, tags["pod_phase"])
	assert.Equal(t, "replicaset", tags["kube_ownerref_kind"])
	assert.Equal(t, tags["kube_app_instance"], tags["kube_app_name"])
	assert.Contains(t, tags["k8s.pod.name"], tags["kube_replica_set"])

	if iaParams.EKS {
		assert.NotNil(t, tags["container_id"])
		assert.NotNil(t, tags["image_id"])
		assert.NotNil(t, tags["image_name"])
		assert.NotNil(t, tags["image_tag"])
		assert.NotNil(t, tags["short_image"])
	}
	if iaParams.Cardinality == types.OrchestratorCardinality || iaParams.Cardinality == types.HighCardinality {
		assert.Contains(t, tags["k8s.pod.name"], tags["kube_ownerref_name"])
		assert.Equal(t, tags["kube_replica_set"], tags["kube_ownerref_name"])
	}
	if iaParams.Cardinality == types.HighCardinality && iaParams.EKS {
		assert.NotNil(t, tags["display_container_name"])
	}
}

// testCustomLabelAsTag verifies that the custom tagger-derived tag
// customLabelTag (from labels-as-tags on the calendar app's customLabelKey
// pod label) is surfaced as a real log tag when logsTagsAsDDTags is enabled,
// and as a log attribute (not a tag) otherwise -- this is the default,
// unchanged behavior of the infraattributes processor.
func testCustomLabelAsTag(t *testing.T, log *aggregator.Log, logsTagsAsDDTags bool) {
	tagMap := getTagMapFromSlice(t, log.Tags)
	var attrs map[string]interface{}
	require.NoError(t, json.Unmarshal([]byte(log.Message), &attrs))

	if logsTagsAsDDTags {
		assert.Equal(t, customLabelValue, tagMap[customLabelTag])
		_, hasAttr := attrs[customLabelTag]
		assert.False(t, hasAttr, "expected %q to not be a log attribute when logs_tags_as_ddtags is enabled", customLabelTag)
		return
	}

	_, hasTag := tagMap[customLabelTag]
	assert.False(t, hasTag, "expected %q to not be a log tag by default", customLabelTag)
	assert.Equal(t, customLabelValue, fmt.Sprint(attrs[customLabelTag]))
}

// getContainerTags returns the container tags of an indexed tracer payload, which the
// agent sets as its "_dd.tags.container" string attribute.
func getContainerTags(t assert.TestingT, tp *idx.TracerPayload) (map[string]string, bool) {
	ctags, ok := fakeintake.IdxStrAttr(tp.Strings, tp.Attributes, "_dd.tags.container")
	if !ok {
		return nil, false
	}
	splits := strings.Split(ctags, ",")
	return getTagMapFromSlice(t, splits), true
}

func getLogTagsAndAttrs(t require.TestingT, log *aggregator.Log) map[string]string {
	tags := getTagMapFromSlice(t, log.Tags)
	attrs := make(map[string]interface{})
	err := json.Unmarshal([]byte(log.Message), &attrs)
	require.NoError(t, err)
	for k, v := range attrs {
		tags[k] = fmt.Sprint(v)
	}
	return tags
}

func getTagMapFromSlice(t assert.TestingT, tagSlice []string) map[string]string {
	m := make(map[string]string)
	for _, s := range tagSlice {
		kv := strings.SplitN(s, ":", 2)
		if !assert.Len(t, kv, 2, "malformed tag: %v", s) {
			continue
		}
		m[kv[0]] = kv[1]
	}
	return m
}

// requireIdxTracePayloads checks that every trace payload was sent in the string-indexed
// (V1) format, which is what the trace-agent emits for OTLP traces unless the
// disable-convert-traces feature is set, which none of the OTel suites set. The trace
// assertions only read AgentPayload.IdxTracerPayloads, so this check makes a fallback to
// the legacy pipeline fail with an explicit message instead of as missing spans.
func requireIdxTracePayloads(t require.TestingT, traces []*aggregator.TracePayload) {
	for _, tp := range traces {
		require.NotNil(t, tp.AgentPayload)
		require.Empty(t, tp.TracerPayloads, "OTLP traces should not be sent as legacy tracer payloads")
		require.NotEmpty(t, tp.IdxTracerPayloads, "OTLP traces should be sent as indexed tracer payloads")
	}
}

// firstIdxTracerPayload returns the first indexed tracer payload of the first trace
// payload, and whether it has at least one chunk whose first span exists.
func firstIdxTracerPayload(t assert.TestingT, traces []*aggregator.TracePayload) (*idx.TracerPayload, bool) {
	if !assert.NotEmpty(t, traces) {
		return nil, false
	}
	tps := traces[0].GetIdxTracerPayloads()
	if !assert.NotEmpty(t, tps, "expected indexed tracer payloads") {
		return nil, false
	}
	tp := tps[0]
	if !assert.NotEmpty(t, tp.Chunks) {
		return nil, false
	}
	if !assert.NotEmpty(t, tp.Chunks[0].Spans) {
		return nil, false
	}
	return tp, true
}

// idxStrAttr returns the string attribute named key, or "" if there is none, like a
// lookup in a legacy span's Meta. Promoted span fields (env, version, component, kind)
// are not attributes: read them from the span's EnvRef, VersionRef, ComponentRef and Kind.
func idxStrAttr(strs []string, attrs map[uint32]*idx.AnyValue, key string) string {
	v, _ := fakeintake.IdxStrAttr(strs, attrs, key)
	return v
}

// idxStrAttrs returns the string-valued attributes as a map keyed by name.
func idxStrAttrs(strs []string, attrs map[uint32]*idx.AnyValue) map[string]string {
	m := make(map[string]string, len(attrs))
	for k, v := range attrs {
		if sv, ok := v.GetValue().(*idx.AnyValue_StringValueRef); ok {
			m[fakeintake.IdxStr(strs, k)] = fakeintake.IdxStr(strs, sv.StringValueRef)
		}
	}
	return m
}
