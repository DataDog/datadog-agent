// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package utils

import (
	"testing"

	metricspb "github.com/DataDog/agent-payload/v5/gogen"
	"github.com/stretchr/testify/assert"

	"github.com/DataDog/datadog-agent/pkg/proto/pbgo/trace"
	"github.com/DataDog/datadog-agent/test/fakeintake/aggregator"
)

const (
	testApp     = "calendar-rest-go-testotelagentiausteks"
	foreignApp  = "calendar-rest-go-testotelagentnativehistograms"
	foreignHost = "ci-2335474416-14012-e2e-nativehistogram-control-plane"
)

func newTracePayload(host string, apps ...string) *aggregator.TracePayload {
	ap := &trace.AgentPayload{HostName: host}
	for _, app := range apps {
		ap.TracerPayloads = append(ap.TracerPayloads, &trace.TracerPayload{
			Chunks: []*trace.TraceChunk{{Spans: []*trace.Span{{
				Service: CalendarService,
				Meta:    map[string]string{k8sContainerNameAttr: app},
			}}}},
		})
	}
	return &aggregator.TracePayload{AgentPayload: ap}
}

func TestOwnTracerPayloads(t *testing.T) {
	foreign := newTracePayload(foreignHost, foreignApp)
	// The service is the same in every suite, so it must not be enough.
	mixed := newTracePayload("own-node", foreignApp, testApp)

	own, foreignHosts := ownTracerPayloads([]*aggregator.TracePayload{foreign, mixed}, testApp)

	assert.Equal(t, []*trace.TracerPayload{mixed.TracerPayloads[1]}, own)
	assert.Equal(t, []string{foreignHost}, foreignHosts)

	own, foreignHosts = ownTracerPayloads([]*aggregator.TracePayload{foreign, foreign, {AgentPayload: &trace.AgentPayload{}}}, testApp)
	assert.Empty(t, own)
	assert.Equal(t, []string{foreignHost, ""}, foreignHosts)
}

func newMetricSeries(host string, tags ...string) *aggregator.MetricSeries {
	return &aggregator.MetricSeries{MetricPayload_MetricSeries: metricspb.MetricPayload_MetricSeries{
		Tags:      append([]string{"service:" + CalendarService}, tags...),
		Resources: []*metricspb.MetricPayload_Resource{{Type: "host", Name: host}},
	}}
}

func TestOwnMetrics(t *testing.T) {
	byResourceAttr := newMetricSeries("own-node", k8sContainerNameAttr+":"+testApp)
	byInfraAttr := newMetricSeries("own-node", "kube_container_name:"+testApp)
	foreign := newMetricSeries(foreignHost, k8sContainerNameAttr+":"+foreignApp, "kube_container_name:"+foreignApp)
	// A container name only matches exactly, not by prefix.
	prefix := newMetricSeries("other-node", "kube_container_name:"+testApp+"-other")
	untagged := newMetricSeries("other-node")

	own, foreignHosts := ownMetrics([]*aggregator.MetricSeries{foreign, byResourceAttr, prefix, byInfraAttr, untagged, foreign}, testApp)

	assert.Equal(t, []*aggregator.MetricSeries{byResourceAttr, byInfraAttr}, own)
	assert.Equal(t, []string{foreignHost, "other-node"}, foreignHosts)
}

func TestOwnLogs(t *testing.T) {
	byAttr := &aggregator.Log{HostName: "own-node", Message: `{"k8s.container.name":"` + testApp + `","message":"random date"}`}
	byTag := &aggregator.Log{HostName: "own-node", Message: "random date", Tags: []string{"kube_container_name:" + testApp}}
	foreign := &aggregator.Log{HostName: foreignHost, Message: `{"k8s.container.name":"` + foreignApp + `"}`, Tags: []string{"kube_container_name:" + foreignApp}}
	notJSON := &aggregator.Log{HostName: "other-node", Message: "random date"}

	own, foreignHosts := ownLogs([]*aggregator.Log{foreign, byAttr, notJSON, byTag}, testApp)

	assert.Equal(t, []*aggregator.Log{byAttr, byTag}, own)
	assert.Equal(t, []string{foreignHost, "other-node"}, foreignHosts)
}

type fakeSuite struct {
	OTelTestSuite
	t *testing.T
}

func (s fakeSuite) T() *testing.T { return s.t }

func TestCalendarAppName(t *testing.T) {
	// From SetupSuite, the name is the top-level test name; from a test, it
	// must stay the same so that the test finds the app SetupSuite started.
	assert.Equal(t, "calendar-rest-go-testcalendarappname", calendarAppName(fakeSuite{t: t}, CalendarService))
	t.Run("TestOTLPLogs", func(t *testing.T) {
		assert.Equal(t, "calendar-rest-go-testcalendarappname", calendarAppName(fakeSuite{t: t}, CalendarService))
	})
}
