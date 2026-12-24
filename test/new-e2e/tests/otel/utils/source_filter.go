// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package utils

import (
	"encoding/json"
	"fmt"
	"iter"
	"slices"
	"strings"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/DataDog/datadog-agent/pkg/proto/pbgo/trace"
	"github.com/DataDog/datadog-agent/pkg/proto/pbgo/trace/idx"
	"github.com/DataDog/datadog-agent/test/fakeintake/aggregator"
	fakeintake "github.com/DataDog/datadog-agent/test/fakeintake/client"
)

// The fakeintake keeps every payload it receives, and an agent left over from
// another environment can keep posting to a recycled fakeintake IP. That
// environment may run any OTel suite, including an earlier run of the current
// one, and every suite deploys the calendar app with the same service name.
//
// The helpers in this file drop the payloads that the calendar app reports
// (through the k8s.pod.uid resource attribute) as sent by another pod than
// this run's. A pod UID is unique per run, and it is not one of the tags the
// suites assert on. Payloads without a pod UID are kept, so that a payload
// that lost its resource attributes still fails the assertions on them.

// k8sPodUIDAttr is the resource attribute the calendar app sets to its pod UID.
const k8sPodUIDAttr = "k8s.pod.uid"

// calendarAppName returns the name createCalendarApp gives the calendar app of
// service in the running suite. Suites start the app from SetupSuite, so the
// name only depends on the top-level test name, and it is the same from any of
// the suite's tests.
func calendarAppName(s OTelTestSuite, service string) string {
	suiteName, _, _ := strings.Cut(s.T().Name(), "/")
	return fmt.Sprintf("%v-%v", service, strings.ToLower(suiteName))
}

// calendarAppPodUIDs returns the UIDs of the running suite's calendar app pods.
func calendarAppPodUIDs(c assert.TestingT, s OTelTestSuite) map[string]bool {
	pods, err := s.Env().KubernetesCluster.Client().CoreV1().Pods("datadog").List(s.T().Context(), metav1.ListOptions{
		LabelSelector: "app.kubernetes.io/instance=" + calendarAppName(s, CalendarService),
	})
	if !assert.NoError(c, err) {
		return nil
	}
	uids := make(map[string]bool, len(pods.Items))
	for _, pod := range pods.Items {
		uids[string(pod.UID)] = true
	}
	assert.NotEmpty(c, uids, "no calendar app pod found")
	return uids
}

// fromOtherPod reports whether podUID, as reported by a payload, is set to
// another pod than ownPods.
func fromOtherPod(podUID string, ownPods map[string]bool) bool {
	return podUID != "" && !ownPods[podUID]
}

// ownTracerPayloads drops the indexed tracer payloads whose spans were all
// reported by other pods, and returns the remaining ones with the hostnames of
// the trace payloads that had none left. Legacy tracer payloads are ignored:
// the trace-agent sends OTLP traces as indexed payloads, and an agent left
// over from another environment may still send legacy ones.
func ownTracerPayloads(traces []*aggregator.TracePayload, ownPods map[string]bool) (own []*idx.TracerPayload, foreignHosts []string) {
	for _, tr := range traces {
		kept := false
		for _, tp := range tr.GetIdxTracerPayloads() {
			if !idxTracerPayloadFromOtherPod(tp, ownPods) {
				own = append(own, tp)
				kept = true
			}
		}
		if !kept && len(tr.GetIdxTracerPayloads()) > 0 {
			foreignHosts = appendUnique(foreignHosts, tr.HostName)
		}
	}
	return own, foreignHosts
}

func idxTracerPayloadFromOtherPod(tp *idx.TracerPayload, ownPods map[string]bool) bool {
	return spansFromOtherPod(func(yield func(string) bool) {
		for _, chunk := range tp.Chunks {
			for _, sp := range chunk.Spans {
				podUID, _ := fakeintake.IdxStrAttr(tp.Strings, sp.Attributes, k8sPodUIDAttr)
				if !yield(podUID) {
					return
				}
			}
		}
	}, ownPods)
}

func legacyTracerPayloadFromOtherPod(tp *trace.TracerPayload, ownPods map[string]bool) bool {
	return spansFromOtherPod(func(yield func(string) bool) {
		for _, chunk := range tp.Chunks {
			for _, sp := range chunk.Spans {
				if !yield(sp.Meta[k8sPodUIDAttr]) {
					return
				}
			}
		}
	}, ownPods)
}

// spansFromOtherPod reports whether the pod UIDs of a tracer payload's spans
// are all either unset or set to another pod than ownPods, with at least one set.
func spansFromOtherPod(podUIDs iter.Seq[string], ownPods map[string]bool) bool {
	other := false
	for podUID := range podUIDs {
		if podUID == "" {
			continue
		}
		if ownPods[podUID] {
			return false
		}
		other = true
	}
	return other
}

// requireNoOwnLegacyTracerPayloads checks that none of the legacy tracer
// payloads were sent from the suite's own pods: the trace-agent sends OTLP
// traces in the string-indexed (V1) format unless the disable-convert-traces or
// disable_receive_resource_spans_v2 feature is set, which none of the OTel
// suites set. The trace assertions only read indexed payloads, so this check
// makes a fallback to the legacy pipeline fail with an explicit message instead
// of as missing spans. Call it while waiting for the traces, before checking
// that there are indexed ones: otherwise the wait times out first, without that
// message. Legacy payloads from other pods are ignored, like any other payload
// of theirs.
func requireNoOwnLegacyTracerPayloads(t require.TestingT, traces []*aggregator.TracePayload, ownPods map[string]bool) {
	for _, tr := range traces {
		for _, tp := range tr.TracerPayloads {
			require.True(t, legacyTracerPayloadFromOtherPod(tp, ownPods), "OTLP traces should not be sent as legacy tracer payloads")
		}
	}
}

// ownMetrics drops the series tagged with another pod, and returns the
// remaining ones with the host resources of the dropped ones.
func ownMetrics(metrics []*aggregator.MetricSeries, ownPods map[string]bool) (own []*aggregator.MetricSeries, foreignHosts []string) {
	for _, m := range metrics {
		if !fromOtherPod(tagValue(m.Tags, k8sPodUIDAttr), ownPods) {
			own = append(own, m)
			continue
		}
		for _, r := range m.Resources {
			if r.Type == "host" {
				foreignHosts = appendUnique(foreignHosts, r.Name)
			}
		}
	}
	return own, foreignHosts
}

// ownLogs drops the logs from another pod, and returns the remaining ones with
// the hostnames of the dropped ones.
func ownLogs(logs []*aggregator.Log, ownPods map[string]bool) (own []*aggregator.Log, foreignHosts []string) {
	for _, l := range logs {
		if !fromOtherPod(logPodUID(l), ownPods) {
			own = append(own, l)
			continue
		}
		foreignHosts = appendUnique(foreignHosts, l.HostName)
	}
	return own, foreignHosts
}

// logPodUID returns the pod UID of an OTLP log, whose attributes (resource
// attributes included) are in the JSON message.
func logPodUID(l *aggregator.Log) string {
	var attrs map[string]any
	if err := json.Unmarshal([]byte(l.Message), &attrs); err != nil {
		return ""
	}
	podUID, _ := attrs[k8sPodUIDAttr].(string)
	return podUID
}

// tagValue returns the value of the first key:value tag named key, or "".
func tagValue(tags []string, key string) string {
	for _, tag := range tags {
		if v, ok := strings.CutPrefix(tag, key+":"); ok {
			return v
		}
	}
	return ""
}

func appendUnique(s []string, v string) []string {
	if slices.Contains(s, v) {
		return s
	}
	return append(s, v)
}

// logForeignHosts reports payloads that were ignored because another pod than
// the suite's calendar app sent them, so that a fakeintake receiving another
// environment's data is visible in the test output.
func logForeignHosts(s OTelTestSuite, signal string, foreignHosts []string) {
	if len(foreignHosts) > 0 {
		s.T().Logf("Ignored %s sent by other pods than %s, from hosts %v", signal, calendarAppName(s, CalendarService), foreignHosts)
	}
}
