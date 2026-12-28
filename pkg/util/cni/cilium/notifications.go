// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package cilium

import (
	"github.com/DataDog/datadog-agent/pkg/util/cilium/hubble"
	"github.com/DataDog/datadog-agent/pkg/util/cni/provider"
)

// Every drop notification is reported, whatever is reported of it as a
// drop, so that the stream's coverage can be measured against Cilium's own
// count of drops: the datapath bumps its drop counter
// (cilium_drop_count_total) and sends the drop notification in the same
// function, send_drop_notify. So the two match but for the notifications
// lost on their way, and the few drops Cilium counts without notifying them:
// packets too big for a nodeport backend's path, answered with an ICMP
// "fragmentation needed", and denied packets answered with an ICMP rejection
// when Cilium is configured to.

// notificationOf returns the drop notification of a flow decoded from one,
// split by the reason and direction Cilium's drop counter carries too. A
// policy verdict is not one: a packet denied by a deny rule yields both, and
// Cilium counts it once, with the drop. A flow without an event type, from
// an older Hubble, is taken for one.
func notificationOf(f *hubble.Flow) (provider.DropNotification, bool) {
	if f.GetVerdict() != hubble.Verdict_DROPPED {
		return provider.DropNotification{}, false
	}
	if et := f.GetEventType(); et != nil && et.GetType() != hubble.MessageTypeDrop {
		return provider.DropNotification{}, false
	}
	reason := f.GetDropReasonDesc()
	return provider.DropNotification{
		Direction:  directionOf(f.GetTrafficDirection()),
		Reason:     reasonString(reason),
		ReasonTags: reasonTags(reason),
	}, true
}

// directionOf maps a traffic direction.
func directionOf(d hubble.TrafficDirection) provider.Direction {
	switch d {
	case hubble.TrafficDirection_INGRESS:
		return provider.DirectionIngress
	case hubble.TrafficDirection_EGRESS:
		return provider.DirectionEgress
	default:
		return provider.DirectionUnknown
	}
}
