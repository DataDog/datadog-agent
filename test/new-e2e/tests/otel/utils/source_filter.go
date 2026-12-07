// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package utils

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/DataDog/datadog-agent/pkg/proto/pbgo/trace"
	"github.com/DataDog/datadog-agent/test/fakeintake/aggregator"
)

// The fakeintake keeps every payload it receives, and an agent left over from
// another environment can keep posting to a recycled fakeintake IP. Every OTel
// suite deploys the calendar app with the same service name, so the service
// alone cannot tell a suite's payloads from another suite's. The helpers in
// this file select payloads by the suite's calendar app name instead: it is
// unique per suite, and the app reports it as the k8s.container.name resource
// attribute (see getCalendarAppEnvVars).

// k8sContainerNameAttr is the resource attribute set to the calendar app name.
const k8sContainerNameAttr = "k8s.container.name"

// calendarAppName returns the name createCalendarApp gives the calendar app of
// service in the running suite. Suites start the app from SetupSuite, so the
// name only depends on the top-level test name, and it is the same from any of
// the suite's tests.
func calendarAppName(s OTelTestSuite, service string) string {
	suiteName, _, _ := strings.Cut(s.T().Name(), "/")
	return fmt.Sprintf("%v-%v", service, strings.ToLower(suiteName))
}

// ownTracerPayloads returns the tracer payloads that carry spans from app, and
// the hostnames of the trace payloads that carried none.
func ownTracerPayloads(traces []*aggregator.TracePayload, app string) (own []*trace.TracerPayload, foreignHosts []string) {
	for _, tr := range traces {
		found := false
		for _, tp := range tr.TracerPayloads {
			if tracerPayloadFromApp(tp, app) {
				own = append(own, tp)
				found = true
			}
		}
		if !found {
			foreignHosts = appendUnique(foreignHosts, tr.HostName)
		}
	}
	return own, foreignHosts
}

func tracerPayloadFromApp(tp *trace.TracerPayload, app string) bool {
	for _, chunk := range tp.Chunks {
		for _, sp := range chunk.Spans {
			if sp.Meta[k8sContainerNameAttr] == app {
				return true
			}
		}
	}
	return false
}

// ownMetrics returns the series tagged with app as their container, and the
// host resources of the series that were not.
func ownMetrics(metrics []*aggregator.MetricSeries, app string) (own []*aggregator.MetricSeries, foreignHosts []string) {
	for _, m := range metrics {
		if slices.Contains(m.Tags, k8sContainerNameAttr+":"+app) || slices.Contains(m.Tags, "kube_container_name:"+app) {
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

// ownLogs returns the logs from app, and the hostnames of the other logs.
func ownLogs(logs []*aggregator.Log, app string) (own []*aggregator.Log, foreignHosts []string) {
	for _, l := range logs {
		if logFromApp(l, app) {
			own = append(own, l)
			continue
		}
		foreignHosts = appendUnique(foreignHosts, l.HostName)
	}
	return own, foreignHosts
}

func logFromApp(l *aggregator.Log, app string) bool {
	if slices.Contains(l.Tags, "kube_container_name:"+app) {
		return true
	}
	// OTLP log attributes, resource attributes included, are in the JSON message.
	var attrs map[string]any
	if err := json.Unmarshal([]byte(l.Message), &attrs); err != nil {
		return false
	}
	return attrs[k8sContainerNameAttr] == app
}

func appendUnique(s []string, v string) []string {
	if slices.Contains(s, v) {
		return s
	}
	return append(s, v)
}

// logForeignHosts reports payloads that were ignored because they did not come
// from the suite's calendar app, so that a fakeintake receiving another
// environment's data is visible in the test output.
func logForeignHosts(s OTelTestSuite, signal string, app string, foreignHosts []string) {
	if len(foreignHosts) > 0 {
		s.T().Logf("Ignored %s not sent by %s, from hosts %v", signal, app, foreignHosts)
	}
}
