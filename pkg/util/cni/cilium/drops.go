// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package cilium

import (
	"strconv"
	"strings"

	"github.com/DataDog/datadog-agent/pkg/util/cilium/hubble"
	"github.com/DataDog/datadog-agent/pkg/util/cni/provider"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes"
)

// identityTagKey is the tag of the Cilium identity of a pod end, the key
// pods carry it under too, so that drops join to the policies selecting it.
const identityTagKey = "cilium_identity"

// dropOf maps a dropped flow to a drop. A drop is attributed to the endpoint
// its direction designates as local, the source for egress and the
// destination for ingress, which must be a pod of this node: that way each
// drop is reported once, by the node that dropped it. Replies, flows of
// unknown direction and flows other than TCP or UDP are skipped, and so are
// the events a packet is not counted from (see countedEvent) and the reasons
// that report a delivered packet (see notLost).
func dropOf(f *hubble.Flow) (d provider.Drop, ok bool) {
	if f.GetVerdict() != hubble.Verdict_DROPPED || f.GetIsReply().GetValue() ||
		notLost(f.GetDropReasonDesc()) || !countedEvent(f) {
		return d, false
	}

	switch l4 := f.GetL4(); {
	case l4.GetTCP() != nil:
		d.Protocol, d.DstPort = "tcp", l4.GetTCP().GetDestinationPort()
	case l4.GetUDP() != nil:
		d.Protocol, d.DstPort = "udp", l4.GetUDP().GetDestinationPort()
	default:
		return d, false
	}

	var local *hubble.Endpoint
	var deniedBy []*hubble.Policy
	switch f.GetTrafficDirection() {
	case hubble.TrafficDirection_EGRESS:
		d.Direction, local, deniedBy = provider.DirectionEgress, f.GetSource(), f.GetEgressDeniedBy()
	case hubble.TrafficDirection_INGRESS:
		d.Direction, local, deniedBy = provider.DirectionIngress, f.GetDestination(), f.GetIngressDeniedBy()
	default:
		return d, false
	}
	if local.GetID() == 0 || local.GetPodName() == "" || local.GetNamespace() == "" {
		return d, false
	}

	reason := f.GetDropReasonDesc()
	d.Source = endpointOf(f.GetSource(), f.GetIP().GetSource())
	d.Destination = endpointOf(f.GetDestination(), f.GetIP().GetDestination())
	d.Reason = reasonString(reason)
	d.ReasonTags = reasonTags(reason)
	d.DenyKind = denyKind(reason)
	d.DeniedBy = policiesOf(deniedBy)
	return d, true
}

// countedEvent reports whether a dropped flow is the one event its packet is
// counted from. A packet denied by a deny rule yields a policy verdict
// notification, which names the rules that matched, followed by a drop
// notification, which does not: it is counted from the verdict. Any other
// drop, default-deny (POLICY_DENIED, where no rule allows the traffic and so
// no verdict is emitted) included, only yields a drop notification. A flow
// without an event type, from an older Hubble, is counted.
func countedEvent(f *hubble.Flow) bool {
	et := f.GetEventType()
	if et == nil {
		return true
	}
	switch f.GetDropReasonDesc() {
	case hubble.DropReason_POLICY_DENY, hubble.DropReason_AUTH_REQUIRED:
		return et.GetType() == hubble.MessageTypePolicyVerdict
	default:
		return et.GetType() == hubble.MessageTypeDrop
	}
}

// notLost reports whether a reason is one Cilium maps to a drop code
// although the packet was not lost, so that delivered traffic is not counted
// as dropped. The datapath says so itself for two of them ("Mapped as drop
// code, though drop not necessary"), and mcast.h reports
// DROP_MULTICAST_HANDLED through send_drop_notify after delivering the
// packet, which Hubble decodes as a DROPPED verdict like any other drop
// notification: it sets one for every drop notification, whatever its
// reason.
//
// Most of these are filtered anyway, as only TCP and UDP flows whose local
// end is a pod of this node are kept, but UDP multicast delivered to a local
// pod satisfies both. They are listed rather than relied upon to be
// filtered, and all of them are, not only the one that notifies today.
func notLost(r hubble.DropReason) bool {
	switch r {
	case hubble.DropReason_NAT_NOT_NEEDED,
		hubble.DropReason_IGMP_HANDLED,
		hubble.DropReason_IGMP_SUBSCRIBED,
		hubble.DropReason_MULTICAST_HANDLED,
		hubble.DropReason_DROP_PUNT_PROXY:
		return true
	default:
		return false
	}
}

// denyKind classifies a drop reason as a network policy verdict. It matches
// by allowlist and reports "" for everything else, so that a reason Cilium
// adds upstream, or one only adjacent to policy, is never silently counted
// as a policy deny: AUTH_REQUIRED is a pending mutual authentication rather
// than a deny, and the reasons naming a policy decision that could not be
// made (NO_CONFIGURATION_AVAILABLE_TO_PERFORM_POLICY_DECISION,
// DROP_EP_NOT_READY) report a broken enforcement path, not a verdict.
func denyKind(r hubble.DropReason) provider.DenyKind {
	switch r {
	case hubble.DropReason_POLICY_DENY:
		return provider.DenyKindExplicit
	case hubble.DropReason_POLICY_DENIED:
		return provider.DenyKindImplicit
	default:
		return ""
	}
}

// serviceAccountLabelPrefix is the label Cilium names the ServiceAccount of a
// pod with among the labels of its identity.
const serviceAccountLabelPrefix = "k8s:io.cilium.k8s.policy.serviceaccount="

// endpointOf maps an end of a flow. A pod end carries its Cilium identity,
// which policies select pods by; any other end, e.g. the world, a host or a
// remote node, is named by its entity, from its identity labels.
func endpointOf(e *hubble.Endpoint, ip string) provider.Endpoint {
	if e.GetPodName() == "" || e.GetNamespace() == "" {
		return provider.Endpoint{Entity: entityOf(e), IP: ip}
	}
	out := provider.Endpoint{
		Namespace: e.GetNamespace(),
		PodName:   e.GetPodName(),
		Workload:  workloadOf(e),
		IP:        ip,
	}
	for _, l := range e.GetLabels() {
		if name, ok := strings.CutPrefix(l, serviceAccountLabelPrefix); ok {
			out.ServiceAccount = name
			break
		}
	}
	if identity := e.GetIdentity(); identity != 0 {
		out.Tags = []string{identityTagKey + ":" + strconv.FormatUint(uint64(identity), 10)}
	}
	return out
}

// entityOf names a non-pod endpoint from its identity labels: the reserved
// identity (world, host, remote-node, kube-apiserver, ...), or "world" for a
// CIDR or FQDN identity.
func entityOf(e *hubble.Endpoint) string {
	for _, l := range e.GetLabels() {
		if name, ok := strings.CutPrefix(l, "reserved:"); ok {
			return name
		}
	}
	for _, l := range e.GetLabels() {
		if strings.HasPrefix(l, "cidr:") || strings.HasPrefix(l, "fqdn:") {
			return "world"
		}
	}
	return "unknown"
}

// rolloutLabelPrefix is the label of the pods of an Argo Rollout, as Cilium
// writes it among the labels of an identity.
const rolloutLabelPrefix = "k8s:" + kubernetes.ArgoRolloutLabelKey + "="

// workloadOf returns the workload owning a pod end. Cilium resolves a
// ReplicaSet to its Deployment, but not to its Argo Rollout: it names the
// ReplicaSet, whose name changes with every deploy. The labels of the
// identity tell the two apart, unless Cilium is configured to leave that one
// out of identities.
func workloadOf(e *hubble.Endpoint) provider.Workload {
	w := e.GetWorkloads()
	if len(w) == 0 {
		return provider.Workload{}
	}
	kind, name := w[0].GetKind(), w[0].GetName()
	for _, l := range e.GetLabels() {
		if hash, ok := strings.CutPrefix(l, rolloutLabelPrefix); ok {
			kind, name = kubernetes.ResolvePodRootOwner(kind, name, map[string]string{kubernetes.ArgoRolloutLabelKey: hash})
			break
		}
	}
	return provider.Workload{Kind: strings.ToLower(kind), Name: name}
}

// policyUIDLabel is the Cilium label holding the UID of the Kubernetes
// policy a rule comes from, as "<source>:<key>=<uid>". Cilium's built-in
// rules have no Kubernetes object behind them and so no such label.
const policyUIDLabel = "io.cilium.k8s.policy.uid="

// policiesOf maps the policies Cilium names as denying a packet. It names
// none when Hubble policy correlation is disabled.
func policiesOf(policies []*hubble.Policy) []provider.Policy {
	if len(policies) == 0 {
		return nil
	}
	out := make([]provider.Policy, 0, len(policies))
	for _, p := range policies {
		policy := provider.Policy{Kind: p.GetKind(), Namespace: p.GetNamespace(), Name: p.GetName()}
		for _, label := range p.GetLabels() {
			if _, uid, ok := strings.Cut(label, policyUIDLabel); ok && uid != "" {
				policy.UID = uid
				break
			}
		}
		out = append(out, policy)
	}
	return out
}

// reasonString normalizes a drop reason to a lowercase tag value, e.g.
// "policy_denied". A reason outside the trimmed enum renders as its number.
func reasonString(r hubble.DropReason) string {
	return strings.ToLower(r.String())
}

// reasonTags returns the provider-specific tags of a drop reason: reason,
// Cilium's name for it on its drop counter, e.g. "Policy denied", so that the
// drops join with that counter, whose tags the backend normalizes alike. It
// is absent for a reason Cilium's names do not cover.
func reasonTags(r hubble.DropReason) []string {
	if text, ok := datapathDropReasons[int32(r)]; ok {
		return []string{"reason:" + text}
	}
	return nil
}
