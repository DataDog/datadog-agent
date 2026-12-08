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
	ownPod = "dee41ef0-e84b-41a7-be7d-6c3cb55ad523"
	// otherPod is another run's calendar app: another suite's, or an earlier
	// run of the same suite, whose app has the same name but another pod UID.
	otherPod    = "d07a284f-f476-4dd0-964d-24bdc2282df1"
	foreignHost = "ci-2335474416-14012-e2e-nativehistogram-control-plane"
)

var ownPods = map[string]bool{ownPod: true}

// newTracePayload returns a trace payload with one tracer payload per entry of
// podUIDs, whose span reports that pod UID ("" for none).
func newTracePayload(host string, podUIDs ...string) *aggregator.TracePayload {
	ap := &trace.AgentPayload{HostName: host}
	for _, podUID := range podUIDs {
		meta := map[string]string{}
		if podUID != "" {
			meta[k8sPodUIDAttr] = podUID
		}
		ap.TracerPayloads = append(ap.TracerPayloads, &trace.TracerPayload{
			Chunks: []*trace.TraceChunk{{Spans: []*trace.Span{{Service: CalendarService, Meta: meta}}}},
		})
	}
	return &aggregator.TracePayload{AgentPayload: ap}
}

func TestOwnTracerPayloads(t *testing.T) {
	foreign := newTracePayload(foreignHost, otherPod, otherPod)
	// A payload that lost its pod UID is kept, so that its assertions fail.
	mixed := newTracePayload("own-node", otherPod, ownPod, "")

	own, foreignHosts := ownTracerPayloads([]*aggregator.TracePayload{foreign, mixed, foreign}, ownPods)

	assert.Equal(t, []*trace.TracerPayload{mixed.TracerPayloads[1], mixed.TracerPayloads[2]}, own)
	assert.Equal(t, []string{foreignHost}, foreignHosts)
}

func TestOwnTracerPayloadsSpansFromSeveralPods(t *testing.T) {
	tp := &trace.TracerPayload{Chunks: []*trace.TraceChunk{
		{Spans: []*trace.Span{{Meta: map[string]string{k8sPodUIDAttr: otherPod}}}},
		{Spans: []*trace.Span{{Meta: map[string]string{}}, {Meta: map[string]string{k8sPodUIDAttr: ownPod}}}},
	}}
	tr := &aggregator.TracePayload{AgentPayload: &trace.AgentPayload{TracerPayloads: []*trace.TracerPayload{tp}}}

	own, foreignHosts := ownTracerPayloads([]*aggregator.TracePayload{tr}, ownPods)

	assert.Equal(t, []*trace.TracerPayload{tp}, own)
	assert.Empty(t, foreignHosts)
}

func newMetricSeries(host string, tags ...string) *aggregator.MetricSeries {
	return &aggregator.MetricSeries{MetricPayload_MetricSeries: metricspb.MetricPayload_MetricSeries{
		Tags:      append([]string{"service:" + CalendarService}, tags...),
		Resources: []*metricspb.MetricPayload_Resource{{Type: "host", Name: host}},
	}}
}

func TestOwnMetrics(t *testing.T) {
	own := newMetricSeries("own-node", k8sPodUIDAttr+":"+ownPod)
	foreign := newMetricSeries(foreignHost, k8sPodUIDAttr+":"+otherPod)
	// The tag key must match exactly, not as a prefix.
	otherKey := newMetricSeries("own-node", k8sPodUIDAttr+"_other:"+otherPod)
	// A series that lost its container tags is kept, so that its assertions fail.
	untagged := newMetricSeries("own-node")

	got, foreignHosts := ownMetrics([]*aggregator.MetricSeries{foreign, own, otherKey, untagged, foreign}, ownPods)

	assert.Equal(t, []*aggregator.MetricSeries{own, otherKey, untagged}, got)
	assert.Equal(t, []string{foreignHost}, foreignHosts)
}

func TestOwnLogs(t *testing.T) {
	own := &aggregator.Log{HostName: "own-node", Message: `{"k8s.pod.uid":"` + ownPod + `","message":"random date"}`}
	foreign := &aggregator.Log{HostName: foreignHost, Message: `{"k8s.pod.uid":"` + otherPod + `","message":"random date"}`}
	// Logs without a pod UID, or that aren't JSON, are kept so that their assertions fail.
	noPodUID := &aggregator.Log{HostName: "own-node", Message: `{"message":"random date"}`}
	notJSON := &aggregator.Log{HostName: "own-node", Message: "random date"}

	got, foreignHosts := ownLogs([]*aggregator.Log{foreign, own, noPodUID, notJSON}, ownPods)

	assert.Equal(t, []*aggregator.Log{own, noPodUID, notJSON}, got)
	assert.Equal(t, []string{foreignHost}, foreignHosts)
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
