// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver

package gputopology

import (
	"maps"
	"slices"

	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/gputopology/engine"
	"github.com/DataDog/datadog-agent/pkg/util/gpu"
)

const (
	// CheckName is the name of the check
	CheckName = "gpu_topology"

	// Values of the job_scheduler tag (tags.Scheduler), as in the
	// job_scheduler_events check
	schedulerKueue = "kueue"
	schedulerKAI   = "kai"

	// defaultNodePool is the KAI node pool of the nodes without the node pool
	// label, as KAI names it.
	defaultNodePool = "default"

	podSucceeded = "Succeeded"
	podFailed    = "Failed"
	// restartPolicyAlways marks an init container that is a sidecar
	restartPolicyAlways = "Always"
	nodeConditionReady  = "Ready"
	conditionTrue       = "True"
)

// engineNodes converts the workloadmeta nodes. Capacity holds the GPU and the
// MIG resources, so that the engine sees MIG nodes (unsupported) and shared
// GPUs (nvidia.com/gpu.shared, unsupported: replicas are never counted as
// GPUs).
func engineNodes(nodes []*workloadmeta.KubernetesNode) []engine.Node {
	out := make([]engine.Node, 0, len(nodes))
	for _, n := range nodes {
		capacity := make(map[string]int, len(n.GPUCapacity)+len(n.MIGCapacity))
		for r, v := range n.GPUCapacity {
			capacity[r] = int(v)
		}
		for r, v := range n.MIGCapacity {
			capacity[r] = int(v)
		}
		allocatable := make(map[string]int, len(n.GPUAllocatable))
		for r, v := range n.GPUAllocatable {
			allocatable[r] = int(v)
		}
		taints := make([]engine.Taint, 0, len(n.Taints))
		for _, t := range n.Taints {
			taints = append(taints, engine.Taint{Key: t.Key, Value: t.Value, Effect: t.Effect})
		}
		out = append(out, engine.Node{
			Name:          n.Name,
			Labels:        n.Labels,
			Capacity:      capacity,
			Allocatable:   allocatable,
			Ready:         isReady(n),
			Unschedulable: n.Unschedulable,
			Taints:        taints,
		})
	}
	return out
}

func isReady(n *workloadmeta.KubernetesNode) bool {
	for _, c := range n.Conditions {
		if c.Type == nodeConditionReady {
			return c.Status == conditionTrue
		}
	}
	return false
}

// flavorNodes returns the nodes selected by a ResourceFlavor's
// spec.nodeLabels: every label must match. A flavor without nodeLabels selects
// every node, as in Kueue.
func flavorNodes(nodes []engine.Node, nodeLabels map[string]string) []engine.Node {
	if len(nodeLabels) == 0 {
		return nodes
	}
	var out []engine.Node
	for _, n := range nodes {
		if matches(n.Labels, nodeLabels) {
			out = append(out, n)
		}
	}
	return out
}

// nodePools groups the nodes by KAI node pool: the value of their label
// key (gpu_topology.kai.node_pool_label), or defaultNodePool without the
// label, as KAI's default scheduling shard selects nodes where the key does
// not exist. A node with the key and an empty value is in no shard: skipped.
func nodePools(nodes []engine.Node, label string) map[string][]engine.Node {
	pools := map[string][]engine.Node{}
	for _, n := range nodes {
		pool, found := n.Labels[label]
		switch {
		case !found:
			pool = defaultNodePool
		case pool == "":
			continue
		}
		pools[pool] = append(pools[pool], n)
	}
	return pools
}

// untoleratedTaintKeys returns the sorted keys of the NoSchedule and
// NoExecute taints of the GPU nodes with the label key that aren't GPU
// resource taints, to tell users what to add to
// gpu_topology.assumed_tolerations.
func untoleratedTaintKeys(nodes []engine.Node, label string, tols []engine.Toleration) []string {
	var keys []string
	for _, n := range nodes {
		if !hasGPUNodeWithLabel([]engine.Node{n}, label) {
			continue
		}
		for _, t := range n.Taints {
			if t.Effect != engine.EffectNoSchedule && t.Effect != engine.EffectNoExecute {
				continue
			}
			if isGPUResource(t.Key) {
				continue
			}
			if slices.ContainsFunc(tols, func(tol engine.Toleration) bool { return toleratesTaint(tol, t) }) {
				continue
			}
			keys = append(keys, t.Key)
		}
	}
	slices.Sort(keys)
	return slices.Compact(keys)
}

// hasGPUNodeWithLabel tells whether a node with the label key has a GPU, as
// the engine sees it: it reports a node only when the node has GPU evidence
// (a GPU resource in capacity, MIG, or a GPU presence label).
func hasGPUNodeWithLabel(nodes []engine.Node, label string) bool {
	var labelled []engine.Node
	for _, n := range nodes {
		if _, found := n.Labels[label]; found {
			labelled = append(labelled, n)
		}
	}
	if len(labelled) == 0 {
		return false
	}
	return len(engine.Compute(engine.Topology{Levels: []string{label}}, labelled, nil).Nodes) > 0
}

// toleratesTaint follows Kubernetes' ToleratesTaint: an empty key with
// Exists matches every taint, an empty effect matches every effect, and
// Equal (the default operator) also compares the value.
func toleratesTaint(tol engine.Toleration, t engine.Taint) bool {
	if tol.Effect != "" && tol.Effect != t.Effect {
		return false
	}
	if tol.Key == "" {
		return tol.Operator == engine.OpExists
	}
	if tol.Key != t.Key {
		return false
	}
	return tol.Operator == engine.OpExists || tol.Value == t.Value
}

// isGPUResource tells whether a taint key is a GPU resource name, whose
// taints the engine tolerates (ExtendedResourceToleration).
func isGPUResource(key string) bool {
	if _, ok := gpu.ExtractSimpleGPUName(gpu.ResourceGPU(key)); ok {
		return true
	}
	return gpu.IsNvidiaKubernetesResource(key)
}

func matches(labels, selector map[string]string) bool {
	for k, v := range selector {
		if value, found := labels[k]; !found || value != v {
			return false
		}
	}
	return true
}

// allocations returns the GPUs allocated on each node: the effective GPU
// request, per resource, of the pods bound to it that aren't terminated. The
// pod store holds every pod (other features need them all), so the check
// filters them itself.
func allocations(pods []*workloadmeta.KubernetesPod) engine.Allocations {
	alloc := engine.Allocations{}
	for _, p := range pods {
		if p.NodeName == "" || p.Phase == podSucceeded || p.Phase == podFailed {
			continue
		}
		for resource, request := range podRequests(p) {
			if request <= 0 {
				continue
			}
			if alloc[p.NodeName] == nil {
				alloc[p.NodeName] = map[string]int{}
			}
			alloc[p.NodeName][resource] += request
		}
	}
	return alloc
}

// podRequests returns the effective GPU request of a pod for each resource
// its containers or init containers request, following Kubernetes (see
// engine.PodRequest).
func podRequests(p *workloadmeta.KubernetesPod) map[string]int {
	resources := map[string]struct{}{}
	for _, c := range p.Containers {
		for r := range c.Resources.GPURequests {
			resources[r] = struct{}{}
		}
	}
	for _, c := range p.InitContainers {
		for r := range c.Resources.GPURequests {
			resources[r] = struct{}{}
		}
	}
	if len(resources) == 0 {
		return nil
	}

	requests := make(map[string]int, len(resources))
	for _, r := range slices.Sorted(maps.Keys(resources)) {
		containers := make([]int, 0, len(p.Containers))
		for _, c := range p.Containers {
			containers = append(containers, int(c.Resources.GPURequests[r]))
		}
		initContainers := make([]engine.InitContainer, 0, len(p.InitContainers))
		for _, c := range p.InitContainers {
			initContainers = append(initContainers, engine.InitContainer{
				Request: int(c.Resources.GPURequests[r]),
				Sidecar: c.RestartPolicy == restartPolicyAlways,
			})
		}
		requests[r] = engine.PodRequest(containers, initContainers)
	}
	return requests
}

// tolerations converts the tolerations of a ResourceFlavor.
func tolerations(in []workloadmeta.KubernetesPodToleration) []engine.Toleration {
	out := make([]engine.Toleration, 0, len(in))
	for _, t := range in {
		out = append(out, engine.Toleration{Key: t.Key, Operator: t.Operator, Value: t.Value, Effect: t.Effect})
	}
	return out
}
