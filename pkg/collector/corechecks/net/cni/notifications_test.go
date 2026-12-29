// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubelet

package cni

import (
	"fmt"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	mocksender "github.com/DataDog/datadog-agent/pkg/aggregator/mocksender"
	"github.com/DataDog/datadog-agent/pkg/util/cni/provider"
)

// TestFlushNotifications verifies that the drop notifications of a CNI are
// counted per node and key, tagged like the drops, and reset at each flush.
func TestFlushNotifications(t *testing.T) {
	c := newTestCheck(t)
	cni := newTestCNIState(nil)

	denied := provider.DropNotification{Direction: provider.DirectionIngress, Reason: "policy_denied", ReasonTags: []string{"reason:Policy denied"}}
	cni.DropNotification(denied)
	cni.DropNotification(denied)
	cni.DropNotification(provider.DropNotification{Direction: provider.DirectionEgress, Reason: "policy_denied", ReasonTags: []string{"reason:Policy denied"}})
	cni.DropNotification(provider.DropNotification{Direction: provider.DirectionUnknown, Reason: "250"})

	s := mocksender.NewMockSender(t, "notifications-test")
	s.SetupAcceptAll()
	c.flushNotifications(s, cni)

	// series renders a call comparably, its tags sorted.
	series := func(value float64, host string, tags []string) string {
		sorted := slices.Clone(tags)
		slices.Sort(sorted)
		return fmt.Sprintf("%v %s %v", value, host, sorted)
	}
	var got []string
	for _, call := range callsOf(s, "Count") {
		require.Equal(t, "kubernetes.cni.drop_notifications", call.String(0))
		got = append(got, series(call.Get(1).(float64), call.String(2), call.Get(3).([]string)))
	}
	assert.ElementsMatch(t, []string{
		series(2, "node-1", []string{"cni:cilium", "drop_reason:policy_denied", "direction:ingress", "reason:Policy denied"}),
		series(1, "node-1", []string{"cni:cilium", "drop_reason:policy_denied", "direction:egress", "reason:Policy denied"}),
		// No provider reason tag for a reason it has none for.
		series(1, "node-1", []string{"cni:cilium", "drop_reason:250", "direction:unknown"}),
	}, got)

	again := mocksender.NewMockSender(t, "notifications-test-again")
	again.SetupAcceptAll()
	c.flushNotifications(again, cni)
	assert.Empty(t, callsOf(again, "Count"), "the counts are reset at each flush")
}

// TestFlushLostEvents verifies that the lost events of a CNI are reported
// per source, on the node's host, and reset at each flush.
func TestFlushLostEvents(t *testing.T) {
	c := newTestCheck(t)
	cni := newTestCNIState(nil)
	cni.LostEvents("perf_event_ring_buffer", 3)
	cni.LostEvents("perf_event_ring_buffer", 4)
	cni.LostEvents("hubble_ring_buffer", 5)

	s := mocksender.NewMockSender(t, "lost-events-test")
	s.SetupAcceptAll()
	c.flushLostEvents(s, cni)

	s.AssertMetric(t, "Count", "kubernetes.cni.lost_events", 7, "node-1", []string{"cni:cilium", "lost_event_source:perf_event_ring_buffer"})
	s.AssertMetric(t, "Count", "kubernetes.cni.lost_events", 5, "node-1", []string{"cni:cilium", "lost_event_source:hubble_ring_buffer"})
	require.Len(t, callsOf(s, "Count"), 2)

	again := mocksender.NewMockSender(t, "lost-events-test-again")
	again.SetupAcceptAll()
	c.flushLostEvents(again, cni)
	assert.Empty(t, callsOf(again, "Count"), "the counts are reset at each flush")
}

// TestReportWithoutOptionalCapabilities verifies that a CNI reporting
// neither notifications nor lost events gets no such series.
func TestReportWithoutOptionalCapabilities(t *testing.T) {
	c := newTestCheck(t)
	p := newFakeProvider()
	cni := newTestCNIState(p)
	cni.Drop(testDrop(provider.DirectionIngress))

	s := mocksender.NewMockSender(t, "report-test")
	s.SetupAcceptAll()
	c.report(s, []*cniState{cni})

	for _, call := range callsOf(s, "Count") {
		assert.Equal(t, "kubernetes.cni.packet_drops", call.String(0))
	}
}
