// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package cilium

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/DataDog/datadog-agent/pkg/util/cilium/hubble"
	"github.com/DataDog/datadog-agent/pkg/util/cni/provider"
)

// dropFlow is a TCP flow from pod a-1 (10.0.0.1, Deployment a, identity
// 9730) to pod c-1 (10.0.0.3, Deployment c, identity 35303) on port 8080,
// dropped because no policy allows it, in the given direction. Both
// endpoints carry an ID, as if both pods were on the reporting node.
func dropFlow(direction hubble.TrafficDirection) *hubble.Flow {
	return &hubble.Flow{
		Verdict:          hubble.Verdict_DROPPED,
		TrafficDirection: direction,
		DropReasonDesc:   hubble.DropReason_POLICY_DENIED,
		IP:               &hubble.IP{Source: "10.0.0.1", Destination: "10.0.0.3"},
		L4:               &hubble.Layer4{Protocol: &hubble.Layer4_TCP{TCP: &hubble.TCP{SourcePort: 40000, DestinationPort: 8080}}},
		Source: &hubble.Endpoint{ID: 1, Identity: 9730, PodName: "a-1", Namespace: "demo",
			Workloads: []*hubble.Workload{{Kind: "Deployment", Name: "a"}}},
		Destination: &hubble.Endpoint{ID: 2, Identity: 35303, PodName: "c-1", Namespace: "demo",
			Workloads: []*hubble.Workload{{Kind: "Deployment", Name: "c"}}},
	}
}

var (
	podA = provider.Endpoint{Namespace: "demo", PodName: "a-1", Workload: provider.Workload{Kind: "deployment", Name: "a"},
		IP: "10.0.0.1", Tags: []string{"cilium_identity:9730"}}
	podC = provider.Endpoint{Namespace: "demo", PodName: "c-1", Workload: provider.Workload{Kind: "deployment", Name: "c"},
		IP: "10.0.0.3", Tags: []string{"cilium_identity:35303"}}
)

func TestDropOf(t *testing.T) {
	t.Run("an ingress drop is attributed to the destination", func(t *testing.T) {
		d, ok := dropOf(dropFlow(hubble.TrafficDirection_INGRESS))
		require.True(t, ok)
		assert.Equal(t, provider.Drop{
			Direction: provider.DirectionIngress, Protocol: "tcp", DstPort: 8080,
			Source: podA, Destination: podC,
			Reason: "policy_denied", ReasonTags: []string{"reason:Policy denied"},
			DenyKind: provider.DenyKindImplicit,
		}, d)
		assert.Equal(t, podC, *d.Local())
	})

	t.Run("an egress drop is attributed to the source", func(t *testing.T) {
		d, ok := dropOf(dropFlow(hubble.TrafficDirection_EGRESS))
		require.True(t, ok)
		assert.Equal(t, provider.DirectionEgress, d.Direction)
		assert.Equal(t, podA, *d.Local())
	})

	t.Run("a remote end that is not a pod is named by its reserved identity", func(t *testing.T) {
		f := dropFlow(hubble.TrafficDirection_EGRESS)
		f.Destination = &hubble.Endpoint{Identity: 2, Labels: []string{"reserved:world"}}
		f.IP.Destination = "93.184.216.34"
		d, ok := dropOf(f)
		require.True(t, ok)
		assert.Equal(t, provider.Endpoint{Entity: "world", IP: "93.184.216.34"}, d.Destination,
			"a non-pod end's identity is not reported: CIDR and FQDN identities are node-local")

		f.Destination = &hubble.Endpoint{Labels: []string{"cidr:93.184.216.0/24"}}
		d, ok = dropOf(f)
		require.True(t, ok)
		assert.Equal(t, "world", d.Destination.Entity)
	})

	t.Run("UDP drops are recorded", func(t *testing.T) {
		f := dropFlow(hubble.TrafficDirection_EGRESS)
		f.L4 = &hubble.Layer4{Protocol: &hubble.Layer4_UDP{UDP: &hubble.UDP{DestinationPort: 53}}}
		d, ok := dropOf(f)
		require.True(t, ok)
		assert.Equal(t, "udp", d.Protocol)
		assert.Equal(t, uint32(53), d.DstPort)
	})

	t.Run("a pod Hubble names no workload or identity for", func(t *testing.T) {
		f := dropFlow(hubble.TrafficDirection_INGRESS)
		f.Destination.Workloads = nil
		f.Destination.Identity = 0
		d, ok := dropOf(f)
		require.True(t, ok)
		assert.Equal(t, provider.Workload{}, d.Destination.Workload)
		assert.Empty(t, d.Destination.Tags)
	})

	t.Run("a pod is named with its ServiceAccount, from the labels of its identity", func(t *testing.T) {
		f := dropFlow(hubble.TrafficDirection_INGRESS)
		f.Destination.Labels = []string{"k8s:app=c", "k8s:io.cilium.k8s.policy.serviceaccount=c-sa"}
		d, ok := dropOf(f)
		require.True(t, ok)
		assert.Equal(t, "c-sa", d.Destination.ServiceAccount)
		assert.Empty(t, d.Source.ServiceAccount, "no such label")
	})

	t.Run("a pod of an Argo Rollout is named by it, not by its ReplicaSet", func(t *testing.T) {
		f := dropFlow(hubble.TrafficDirection_INGRESS)
		f.Destination.Workloads = []*hubble.Workload{{Kind: "ReplicaSet", Name: "web-6d4cf56db6"}}
		d, ok := dropOf(f)
		require.True(t, ok)
		assert.Equal(t, provider.Workload{Kind: "replicaset", Name: "web-6d4cf56db6"}, d.Destination.Workload, "a ReplicaSet of its own")

		f.Destination.Labels = []string{"k8s:app=web", "k8s:rollouts-pod-template-hash=6d4cf56db6"}
		d, ok = dropOf(f)
		require.True(t, ok)
		assert.Equal(t, provider.Workload{Kind: "rollout", Name: "web"}, d.Destination.Workload)
	})

	for name, mutate := range map[string]func(*hubble.Flow){
		"not dropped":                 func(f *hubble.Flow) { f.Verdict = hubble.Verdict_FORWARDED },
		"a reply":                     func(f *hubble.Flow) { f.IsReply = wrapperspb.Bool(true) },
		"of unknown direction":        func(f *hubble.Flow) { f.TrafficDirection = hubble.TrafficDirection_TRAFFIC_DIRECTION_UNKNOWN },
		"neither TCP nor UDP":         func(f *hubble.Flow) { f.L4 = nil },
		"attributed to a remote pod":  func(f *hubble.Flow) { f.Destination.ID = 0 },
		"attributed to a non-pod end": func(f *hubble.Flow) { f.Destination = &hubble.Endpoint{ID: 3, Labels: []string{"reserved:host"}} },
		"notifying a policy drop": func(f *hubble.Flow) {
			f.DropReasonDesc = hubble.DropReason_POLICY_DENY
			f.EventType = &hubble.CiliumEventType{Type: hubble.MessageTypeDrop}
		},
		// Cilium delivers the packet and still notifies a drop: mcast.h
		// reports DROP_MULTICAST_HANDLED through send_drop_notify. UDP to a
		// local pod passes the protocol and local-end guards, so the reason
		// is what has to exclude it.
		"reporting a delivered multicast packet": func(f *hubble.Flow) {
			f.DropReasonDesc = hubble.DropReason_MULTICAST_HANDLED
			f.L4 = &hubble.Layer4{Protocol: &hubble.Layer4_UDP{UDP: &hubble.UDP{DestinationPort: 5353}}}
		},
		"reporting that no NAT was needed": func(f *hubble.Flow) {
			f.DropReasonDesc = hubble.DropReason_NAT_NOT_NEEDED
		},
	} {
		t.Run("skips a flow "+name, func(t *testing.T) {
			f := dropFlow(hubble.TrafficDirection_INGRESS)
			mutate(f)
			_, ok := dropOf(f)
			assert.False(t, ok)
		})
	}

	t.Run("each packet is counted from exactly one event", func(t *testing.T) {
		for _, tt := range []struct {
			reason    hubble.DropReason
			eventType *hubble.CiliumEventType
			counted   bool
		}{
			// Drops by a deny rule: from the verdict, which names the rules.
			{hubble.DropReason_POLICY_DENY, &hubble.CiliumEventType{Type: hubble.MessageTypePolicyVerdict}, true},
			{hubble.DropReason_POLICY_DENY, &hubble.CiliumEventType{Type: hubble.MessageTypeDrop}, false},
			{hubble.DropReason_AUTH_REQUIRED, &hubble.CiliumEventType{Type: hubble.MessageTypeDrop}, false},
			// Default-deny: no rule allows the traffic, so Cilium emits no
			// verdict, only a drop notification.
			{hubble.DropReason_POLICY_DENIED, &hubble.CiliumEventType{Type: hubble.MessageTypeDrop}, true},
			{hubble.DropReason_POLICY_DENIED, &hubble.CiliumEventType{Type: hubble.MessageTypePolicyVerdict}, false},
			// Other drops only have a drop notification.
			{hubble.DropReason(140), &hubble.CiliumEventType{Type: hubble.MessageTypeDrop}, true},
			{hubble.DropReason(140), &hubble.CiliumEventType{Type: hubble.MessageTypePolicyVerdict}, false},
			// An older Hubble without event types.
			{hubble.DropReason_POLICY_DENY, nil, true},
		} {
			f := dropFlow(hubble.TrafficDirection_INGRESS)
			f.DropReasonDesc, f.EventType = tt.reason, tt.eventType
			_, ok := dropOf(f)
			assert.Equal(t, tt.counted, ok, "reason %v, event type %v", tt.reason, tt.eventType.GetType())
		}
	})

	t.Run("a policy verdict names the policies whose deny rules matched", func(t *testing.T) {
		f := dropFlow(hubble.TrafficDirection_INGRESS)
		f.DropReasonDesc = hubble.DropReason_POLICY_DENY
		f.EventType = &hubble.CiliumEventType{Type: hubble.MessageTypePolicyVerdict}
		f.IngressDeniedBy = []*hubble.Policy{
			{Kind: "CiliumNetworkPolicy", Namespace: "demo", Name: "c-deny",
				Labels: []string{"k8s:io.cilium.k8s.policy.name=c-deny", "k8s:io.cilium.k8s.policy.uid=c-deny-uid"}},
			{Kind: "CiliumClusterwideNetworkPolicy", Name: "deny-all"},
		}
		f.EgressDeniedBy = []*hubble.Policy{{Kind: "CiliumNetworkPolicy", Namespace: "demo", Name: "ignored"}}
		d, ok := dropOf(f)
		require.True(t, ok)
		assert.Equal(t, provider.DenyKindExplicit, d.DenyKind)
		assert.Equal(t, []provider.Policy{
			{Kind: "CiliumNetworkPolicy", Namespace: "demo", Name: "c-deny", UID: "c-deny-uid"},
			// A policy without a Kubernetes object has no UID.
			{Kind: "CiliumClusterwideNetworkPolicy", Name: "deny-all"},
		}, d.DeniedBy, "the policies of the drop's direction only")
	})

	t.Run("a delivered packet is never counted as dropped", func(t *testing.T) {
		for _, reason := range []hubble.DropReason{
			hubble.DropReason_NAT_NOT_NEEDED,
			hubble.DropReason_IGMP_HANDLED,
			hubble.DropReason_IGMP_SUBSCRIBED,
			hubble.DropReason_MULTICAST_HANDLED,
			hubble.DropReason_DROP_PUNT_PROXY,
		} {
			assert.True(t, notLost(reason), "reason %v reports a delivered packet", reason)
		}
		for _, reason := range []hubble.DropReason{
			hubble.DropReason_POLICY_DENY,
			hubble.DropReason_POLICY_DENIED,
			hubble.DropReason_AUTH_REQUIRED,
			hubble.DropReason_SERVICE_BACKEND_NOT_FOUND,
			hubble.DropReason_MISSED_TAIL_CALL,
		} {
			assert.False(t, notLost(reason), "reason %v is a real drop", reason)
		}
	})

	t.Run("every Cilium reason renders by name, not as its number", func(t *testing.T) {
		f := dropFlow(hubble.TrafficDirection_INGRESS)
		f.DropReasonDesc = hubble.DropReason(158)
		d, ok := dropOf(f)
		require.True(t, ok)
		assert.Equal(t, "service_backend_not_found", d.Reason)
		assert.Equal(t, []string{"reason:Service backend not found"}, d.ReasonTags)
	})

	t.Run("a reason outside Cilium's names has no reason tag", func(t *testing.T) {
		assert.Equal(t, "250", reasonString(hubble.DropReason(250)))
		assert.Empty(t, reasonTags(hubble.DropReason(250)))
	})

	t.Run("only policy verdicts are classified as a deny", func(t *testing.T) {
		for reason, want := range map[hubble.DropReason]provider.DenyKind{
			hubble.DropReason_POLICY_DENY:   provider.DenyKindExplicit,
			hubble.DropReason_POLICY_DENIED: provider.DenyKindImplicit,
			// Mutual authentication is pending, not denied: the policy allows
			// the traffic.
			hubble.DropReason_AUTH_REQUIRED: "",
			// Policy could not be decided, which is a broken enforcement path
			// rather than a verdict.
			hubble.DropReason_NO_CONFIGURATION_AVAILABLE_TO_PERFORM_POLICY_DECISION: "",
			hubble.DropReason_DROP_EP_NOT_READY:                                     "",
			// A deny, but by a Service's source ranges, not by a network policy.
			hubble.DropReason_DENIED_BY_LB_SRC_RANGE_CHECK: "",
			hubble.DropReason_MISSED_TAIL_CALL:             "",
			// A reason added upstream must never be taken for a deny.
			hubble.DropReason(250): "",
		} {
			assert.Equal(t, want, denyKind(reason), "reason %v", reason)
		}
	})
}

// TestDatapathDropReasons verifies that the names of Cilium's drop counter
// are keyed by the same codes as Hubble's drop reasons.
func TestDatapathDropReasons(t *testing.T) {
	for reason, name := range map[hubble.DropReason]string{
		hubble.DropReason_POLICY_DENIED:             "Policy denied",
		hubble.DropReason_POLICY_DENY:               "Policy denied by denylist",
		hubble.DropReason_SERVICE_BACKEND_NOT_FOUND: "Service backend not found",
		hubble.DropReason_AUTH_REQUIRED:             "Authentication required",
	} {
		assert.Equal(t, name, datapathDropReasons[int32(reason)], "reason %v", reason)
	}
}
