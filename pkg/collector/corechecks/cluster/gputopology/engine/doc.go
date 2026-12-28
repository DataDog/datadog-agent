// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package engine computes how free GPUs are spread over a scheduler topology
// (Kueue TAS, KAI), for the gpu.scheduling.topology.* metrics.
//
// It has no Kubernetes or workloadmeta dependency on purpose, so it can be
// tested on synthetic clusters. The caller (the gpu_topology Cluster Agent
// check) converts nodes and pods into the input types.
//
// # Nodes
//
// Each node of the node group (the nodes a Kueue ResourceFlavor selects, or
// the nodes of a KAI node pool) is classified once per attributed GPU
// resource, in this precedence. States can differ between the resources of a
// mixed-vendor node: one vendor's device plugin down (no_gpu_allocatable), a
// taint keyed on one vendor's resource (tainted), or NVIDIA MIG or sharing
// (unsupported, only for the NVIDIA resource):
//
//  1. unsupported: GPUs v1 doesn't model. MIG is active (any
//     nvidia.com/mig-* capacity, or a nvidia.com/gpu.product label containing
//     -MIG-; nvidia.com/mig.strategy is never used: GPU Feature Discovery
//     sets it to "none" on every node), or GPUs are shared by time-slicing
//     or MPS (nvidia.com/gpu.shared with non-zero capacity, or the GFD labels
//     nvidia.com/gpu.replicas > 1, nvidia.com/gpu.sharing-strategy
//     time-slicing/mps, or a -SHARED product suffix). Only the NVIDIA
//     resource is unsupported: other vendors' GPUs on the node are counted.
//  2. missing_labels: lacks a topology level label.
//  3. unavailable: NotReady or cordoned.
//  4. no_gpu_allocatable: allocatable is 0 for the resource (e.g. device
//     plugin down).
//  5. tainted: a NoSchedule/NoExecute taint that is not tolerated. Tolerated
//     means: by the Kueue flavor tolerations, by Topology.AssumedTolerations,
//     or, with Topology.ExtendedResourceToleration (KAI), a NoSchedule taint
//     keyed on the resource being counted (ExtendedResourceToleration adds
//     that toleration to pods requesting the resource; GKE taints GPU pools
//     nvidia.com/gpu=present:NoSchedule). It adds none for NoExecute, nor for
//     another vendor's resource. Kueue TAS doesn't apply it: it places a
//     workload from its pod template, before the pods exist.
//  6. in_topology.
//
// A node is attributed to the whole-GPU resources (nvidia.com/gpu,
// amd.com/gpu, gpu.intel.com/*) present in its capacity at any value, plus
// those of its GPU presence labels for vendors missing from capacity: when a
// device plugin dies, kubelet zeroes the resource after about 5 minutes (a
// re-registered node may not have it at all), and the node must stay visible
// as no_gpu_allocatable. Its NVIDIA capacity is then read from the
// nvidia.com/gpu.count label (or Karpenter's instance-gpu-count), so
// unschedulable GPUs and pod sizes don't drop. The Intel presence label maps
// to gpu.intel.com/i915 (it can't tell xe from i915). Unsupported nodes keep
// a real resource key (nvidia.com/gpu, or nvidia.com/gpu.shared when the
// device plugin renames shared GPUs) and carry a slicing mode ("mig") or a
// sharing mode ("time-slicing" or "mps" from the sharing-strategy label,
// "unknown" without one). Nodes with no GPU evidence are
// ignored.
//
// GPUs allocated through Dynamic Resource Allocation (the gpu.nvidia.com and
// gpu.amd.com DRA drivers) are a v1 limitation: they are published in
// ResourceSlices, not as node extended resources, so the engine doesn't see
// them. A DRA-only node has no GPU evidence and is ignored, unless a GPU
// presence label is set (e.g. the GPU Operator still labels it): it is then
// attributed to the vendor's whole-GPU resource and classified like a node
// whose device plugin is down (usually no_gpu_allocatable, its
// nvidia.com/gpu.count GPUs counted as unschedulable). On a node that also
// has device-plugin GPUs, only those are counted.
//
// Result.Nodes has a row for every node state and every (resource, GPU
// type) seen, zeros included, plus the unsupported counts per slicing or
// sharing mode. Those mode rows are non-zero only, so they disappear with the
// last MIG or shared node; the unsupported row without a mode is always
// there, so "no data" monitors keep working. Rows carry the GPU type. It is
// empty when no node of the group has a GPU (e.g. a GPU pool scaled to 0), because
// no attribution is known: the check should then emit
// gpu.scheduling.topology.nodes = 0 for every NodeState with
// gpu_resource:none (GPUResourceNone) and gpu_type:unknown (GPUTypeUnknown),
// so monitors see 0 rather than no data and every nodes series has the same
// tag set. A topology with no levels is invalid (Kueue and KAI require at least one)
// and yields an empty Result.
//
// # Domains
//
// A Topology is an ordered list of node label keys, coarsest first. A domain
// at level k is the tuple of label values for levels 0..k, so "rack-1" in two
// blocks are two racks. If the topology has no kubernetes.io/hostname level,
// an implicit host level keyed on the node name is appended and flagged
// Implicit, as Kueue >= 0.20 does internally.
//
// Everything is computed per (GPU resource, GPU type), so a rack with H100
// and A100 nodes is one rack per type. The GPU type is read from the first
// parseable label of the resource's vendor (see gpuTypeLabels), normalized
// like the gpu_type tag of the node GPU check: for NVIDIA,
// nvidia.com/gpu.product (GFD), then cloud.google.com/gke-accelerator (GKE),
// then karpenter.k8s.aws/instance-gpu-name (EKS Karpenter, when the
// manufacturer label is nvidia); for AMD, amd.com/gpu.product-name (AMD node
// labeller). It is "unknown" otherwise, and always for Intel. Nodes with no
// GPU evidence (CPU-only) are ignored entirely, so they never create an
// "unknown" partition.
//
// Domains contain the labelled nodes attributed to the resource (any state
// but unsupported and missing_labels), but only in_topology nodes contribute
// capacity (= allocatable). Free =
// allocatable - allocated, clamped at 0 per node (overcommit is reported in
// Result.Overcommits for logging).
//
// Each domain gets one state:
//   - unusable: no in_topology capacity, so the scheduler can't place a GPU
//     pod there. Keeping these domains in the count stops "% free racks" from
//     going up when racks fail, and stops a down rack from looking
//     fully_occupied (busy) when nobody is using it.
//   - fully_occupied: usable capacity, nothing free.
//   - free: usable capacity, nothing allocated.
//   - partially_occupied: otherwise.
//
// unusable follows the node rules Kueue TAS and KAI apply (Ready, cordon,
// level labels, allocatable, NoSchedule/NoExecute taints), with one known
// difference: the scheduler evaluates taints per workload or pod, the engine
// per node group (Kueue flavor tolerations, GPU resource taints, assumed
// tolerations). A taint only some workloads tolerate makes the node tainted
// here. Neither scheduler reports this per domain: Kueue reports quota and
// unadmitted workloads, KAI per-queue usage and PodGroup fit errors.
//
// A domain with usable capacity that also contains a node that isn't
// in_topology or an unhealthy GPU is also degraded: a rack with one cordoned host and nothing
// allocated is free and degraded. Each domain reports its free, allocated and
// unschedulable GPUs and an ID (its label values joined by "/") for a
// per-domain drill-down.
//
// Per level, the engine reports domains per state, GPUs by GPU state and
// domain state, the most free GPUs in one domain, and, per pod size s in
// PodSizes up to the largest host capacity of the resource (in any node
// state, so the reported sizes don't change with node health), the most pods
// of s GPUs that fit in one domain: slots(domain, s) = sum over its hosts of
// floor(free/s), as Kueue and KAI count. Per resource, it reports the GPUs
// the scheduler can't use, by reason (UnschedulableReason; the check doesn't
// emit it, as GPU health belongs to the fleet health funnel): unhealthy (capacity - allocatable on
// in_topology nodes), or the capacity of unavailable, tainted,
// no_gpu_allocatable and missing_labels nodes.
package engine
