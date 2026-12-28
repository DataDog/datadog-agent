// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package cilium

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/DataDog/datadog-agent/pkg/util/cilium/hubble"
	"github.com/DataDog/datadog-agent/pkg/util/cni/provider"
)

// withEventType returns f as decoded from a notification of the given type.
func withEventType(f *hubble.Flow, eventType int32) *hubble.Flow {
	f.EventType = &hubble.CiliumEventType{Type: eventType}
	return f
}

func TestNotificationOf(t *testing.T) {
	ingress := provider.DropNotification{
		Direction: provider.DirectionIngress, Reason: "policy_denied", ReasonTags: []string{"reason:Policy denied"},
	}

	n, ok := notificationOf(withEventType(dropFlow(hubble.TrafficDirection_INGRESS), hubble.MessageTypeDrop))
	assert.True(t, ok, "a drop notification")
	assert.Equal(t, ingress, n)

	n, ok = notificationOf(dropFlow(hubble.TrafficDirection_INGRESS))
	assert.True(t, ok, "a flow without an event type, from an older Hubble")
	assert.Equal(t, ingress, n)

	_, ok = notificationOf(withEventType(dropFlow(hubble.TrafficDirection_INGRESS), hubble.MessageTypePolicyVerdict))
	assert.False(t, ok, "a policy verdict: Cilium counts its packet with the drop")

	forwarded := dropFlow(hubble.TrafficDirection_INGRESS)
	forwarded.Verdict = hubble.Verdict_FORWARDED
	_, ok = notificationOf(forwarded)
	assert.False(t, ok, "not a drop")

	// Left out of the drops, but on Cilium's drop counter: a reply, and a
	// reason Cilium notifies although it delivered the packet.
	reply := withEventType(dropFlow(hubble.TrafficDirection_EGRESS), hubble.MessageTypeDrop)
	reply.IsReply = wrapperspb.Bool(true)
	_, isDrop := dropOf(reply)
	assert.False(t, isDrop)
	n, ok = notificationOf(reply)
	assert.True(t, ok, "a reply is a notification")
	assert.Equal(t, provider.DirectionEgress, n.Direction)

	multicast := withEventType(dropFlow(hubble.TrafficDirection_INGRESS), hubble.MessageTypeDrop)
	multicast.DropReasonDesc = hubble.DropReason_MULTICAST_HANDLED
	n, ok = notificationOf(multicast)
	assert.True(t, ok, "a delivered multicast packet is a notification")
	assert.Equal(t, "multicast_handled", n.Reason)
	assert.Equal(t, []string{"reason:Multicast handled"}, n.ReasonTags)

	// A reason outside the table of Cilium's names, of unknown direction.
	unnamed := withEventType(dropFlow(hubble.TrafficDirection_TRAFFIC_DIRECTION_UNKNOWN), hubble.MessageTypeDrop)
	unnamed.DropReasonDesc = hubble.DropReason(250)
	n, ok = notificationOf(unnamed)
	assert.True(t, ok)
	assert.Equal(t, provider.DropNotification{Direction: provider.DirectionUnknown, Reason: "250"}, n)
}
