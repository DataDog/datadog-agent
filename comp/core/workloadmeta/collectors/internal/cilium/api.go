// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubelet

// Package cilium implements the workloadmeta collector that sets the Cilium
// security identity of the pods of this node, as read from the local Cilium
// agent.
package cilium

// The types below are minimal views of the Cilium agent API (v1) responses:
// only the fields used by the collector are decoded.

// endpointID identifies a Cilium endpoint (a workload) on this node. It is
// node-local: another node can use the same ID for another endpoint.
type endpointID int64

// identityID is a Cilium security identity, shared cluster-wide by all
// workloads with the same security-relevant labels.
type identityID int64

// snapshot is what the local Cilium agent knows of the endpoints on this
// node: their identity and addresses, and, from the ipcache, the Kubernetes
// pod behind each endpoint IP, which Cilium endpoints do not expose.
//
// The two responses are read without a consistency check: a change between
// the reads can make one pull slightly inconsistent, and the next pull
// corrects it.
type snapshot struct {
	endpoints []endpoint
	ips       []ipEntry
}

// endpoint is an entry of GET /v1/endpoint. It describes a workload on this node.
type endpoint struct {
	ID     endpointID     `json:"id"`
	Status endpointStatus `json:"status"`
}

type endpointStatus struct {
	Identity   endpointIdentity   `json:"identity"`
	Networking endpointNetworking `json:"networking"`
}

type endpointIdentity struct {
	ID identityID `json:"id"`
}

type endpointNetworking struct {
	Addressing []endpointAddress `json:"addressing"`
}

type endpointAddress struct {
	IPv4 string `json:"ipv4"`
	IPv6 string `json:"ipv6"`
}

// ipEntry is an entry of GET /v1/ip, the IP to identity mapping (ipcache).
type ipEntry struct {
	CIDR     string     `json:"cidr"`
	Identity identityID `json:"identity"`
	Metadata ipMetadata `json:"metadata"`
}

// ipMetadata is set when the IP belongs to a Kubernetes pod.
type ipMetadata struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
}
