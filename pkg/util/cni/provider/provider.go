// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package provider defines how the cni check reads the CNI plugins of a node:
// each CNI is a provider, which normalizes what its plugin reports, and the
// check reports it under the same metrics whatever the CNI, tagged with its
// name. Providers register themselves with Register, like the container
// metrics collectors.
package provider

import (
	"context"
	"strings"
)

// Direction is the direction of a drop relative to the pod of this node it
// is attributed to: egress when the pod is the source, ingress when it is the
// destination.
type Direction string

// Directions of a drop. Only a drop notification can be of unknown
// direction: a drop is attributed to a pod by its direction.
const (
	DirectionEgress  Direction = "egress"
	DirectionIngress Direction = "ingress"
	DirectionUnknown Direction = "unknown"
)

// DenyKind classifies a drop as a network policy verdict.
type DenyKind string

// Kinds of network policy deny. A drop that is not a policy verdict has none.
const (
	// DenyKindExplicit is a packet a deny rule matched: the CNI names the
	// policies responsible.
	DenyKindExplicit DenyKind = "explicit"
	// DenyKindImplicit is a packet no rule allows. No policy denied it: it was
	// denied by the absence of an allow across the policies isolating the pod.
	DenyKindImplicit DenyKind = "implicit"
)

// Workload is the workload owning a pod, e.g. its Deployment. Kind is
// lowercased.
type Workload struct {
	Kind, Name string
}

// Endpoint is one end of a drop: a pod, named by its namespace and name, or
// anything else, named by its entity, e.g. "world" or "host".
type Endpoint struct {
	Namespace string
	PodName   string
	Workload  Workload
	// ServiceAccount is the name of the pod's Kubernetes ServiceAccount, empty
	// if the CNI does not name it.
	ServiceAccount string
	// Entity names an end that is not a pod.
	Entity string
	IP     string
	// Tags are the provider-specific tags of the end, as "<key>:<value>"
	// without a side prefix, e.g. "cilium_identity:7497". They must stay the
	// same for the pods of a workload: drops are grouped by them.
	Tags []string
}

// IsPod reports whether the end is a pod.
func (e Endpoint) IsPod() bool {
	return e.PodName != "" && e.Namespace != ""
}

// Policy is a network policy the CNI names as denying a drop.
type Policy struct {
	Kind      string
	Namespace string
	Name      string
	// UID is the UID of the policy's Kubernetes object, empty for a policy
	// without one.
	UID string
}

// Ref returns the policy as "<kind>/<namespace>/<name>", or "<kind>/<name>"
// for a cluster-wide policy. It returns an empty string when the name is
// unknown, as the reference then identifies nothing.
func (p Policy) Ref() string {
	if p.Name == "" {
		return ""
	}
	parts := make([]string, 0, 3)
	for _, part := range []string{p.Kind, p.Namespace, p.Name} {
		if part != "" {
			parts = append(parts, part)
		}
	}
	return strings.Join(parts, "/")
}

// Drop is one packet dropped on this node, attributed to a pod of this node:
// the source for egress, the destination for ingress. A provider only reports
// drops it can attribute that way, so that each drop is reported once, by the
// node that dropped it, and only packets that were lost: not those its CNI
// reports as dropped after delivering them.
type Drop struct {
	Direction Direction
	// Protocol is "tcp" or "udp".
	Protocol string
	DstPort  uint32

	Source, Destination Endpoint

	// Reason is the CNI's name for the reason of the drop, lowercase, e.g.
	// "policy_denied".
	Reason string
	// ReasonTags are the provider-specific tags of the reason, e.g. the name
	// the CNI gives it on its own counter.
	ReasonTags []string

	DenyKind DenyKind
	// DeniedBy are the policies the CNI names as denying the packet. Only an
	// explicit deny has them.
	DeniedBy []Policy
}

// Local returns the end of the drop on this node.
func (d *Drop) Local() *Endpoint {
	if d.Direction == DirectionIngress {
		return &d.Destination
	}
	return &d.Source
}

// DropNotification is a drop the CNI notified on this node, whether or not
// it is reported as a Drop: replies, other protocols and the host's drops
// included. Counting them per node measures how many of the CNI's drops the
// provider received, against the CNI's own drop counter.
type DropNotification struct {
	Direction Direction
	// Reason and ReasonTags are as on a Drop.
	Reason     string
	ReasonTags []string
}

// Sink receives what a provider reads. Its methods are safe for concurrent
// use. Only Drop is fed by every provider: the others report what only some
// CNIs can say about the drops they did not deliver.
type Sink interface {
	// Drop records a dropped packet.
	Drop(Drop)
	// DropNotification records a drop notification of the CNI.
	DropNotification(DropNotification)
	// LostEvents records events the CNI reports it lost on their way to the
	// provider, from the given source, e.g. a ring buffer. They bound the
	// drops missed.
	LostEvents(source string, count uint64)
}

// Provider reads a CNI plugin of this node.
type Provider interface {
	// Run feeds the sink until ctx is canceled, reconnecting to the CNI on
	// its own, and releases its resources before returning.
	Run(ctx context.Context, sink Sink)
	// Healthy reports whether the provider is currently reading the CNI.
	Healthy() bool
}
