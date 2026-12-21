// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver

package gputopology

import (
	"strconv"
	"strings"

	"github.com/DataDog/datadog-agent/comp/core/tagger/tags"
	"github.com/DataDog/datadog-agent/pkg/aggregator/sender"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/gputopology/engine"
	"github.com/DataDog/datadog-agent/pkg/util/gpu"
)

// Metric names. They are declared in
// pkg/collector/corechecks/gpu/spec/cluster_metrics.yaml, which the metadata
// and billing allowlist generators read: a test checks both stay in sync.
const (
	metricPrefix            = "gpu.scheduling.topology."
	metricFree              = metricPrefix + "free"
	metricPartiallyOccupied = metricPrefix + "partially_occupied"
	metricFullyOccupied     = metricPrefix + "fully_occupied"
	metricUnusable          = metricPrefix + "unusable"
	metricTotal             = metricPrefix + "total"
	metricDegraded          = metricPrefix + "degraded"
	metricGPUs              = metricPrefix + "gpus"
	metricDomainGPUs        = metricPrefix + "domain.gpus"
	metricLargestFreeGPUs   = metricPrefix + "largest_free_gpus"
	metricLargestFreeSlots  = metricPrefix + "largest_free_slots"
	metricNodes             = metricPrefix + "nodes"
)

// domainCountMetrics is the domain count metric of each domain state.
var domainCountMetrics = map[engine.DomainState]string{
	engine.DomainFree:              metricFree,
	engine.DomainPartiallyOccupied: metricPartiallyOccupied,
	engine.DomainFullyOccupied:     metricFullyOccupied,
	engine.DomainUnusable:          metricUnusable,
}

// usableDomainStates are the states of domains with usable capacity: the
// only ones with GPUs (gpus) and that can be degraded.
var usableDomainStates = []engine.DomainState{engine.DomainFree, engine.DomainPartiallyOccupied, engine.DomainFullyOccupied}

// Tag names, other than the common ones (see Check.commonTags).
const (
	tagTopologyName          = "topology_name"
	tagResourceFlavor        = "kueue_resource_flavor"
	tagNodePool              = "kai_node_pool"
	tagGPUResource           = "gpu_resource"
	tagGPUVendor             = "gpu_vendor"
	tagGPUType               = "gpu_type"
	tagTopologyLevel         = "topology_level"
	tagTopologyLevelDepth    = "topology_level_depth"
	tagTopologyLevelImplicit = "topology_level_implicit"
	tagTopologyDomain        = "topology_domain"
	tagDomainState           = "domain_state"
	tagGPUState              = "gpu_state"
	tagPodGPUs               = "pod_gpus"
	tagNodeState             = "node_state"
	tagGPUSlicingMode        = "gpu_slicing_mode"
	tagGPUSharingMode        = "gpu_sharing_mode"

	// The engine also counts unschedulable GPUs (per reason and per
	// domain): they aren't sent in v1, because GPU health is the fleet
	// health views' job, which use more than the Kubernetes node state.
	gpuStateFree      = "free"
	gpuStateAllocated = "allocated"

	// vendorNone is the gpu_vendor of the nodes series sent when no Kueue flavor
	// node has a GPU, with gpu_resource:none, so that every nodes series has
	// the same tags.
	vendorNone = "none"
)

// emitter sends the metrics of engine results.
type emitter struct {
	sender             sender.Sender
	common             []string
	maxDomainsPerLevel int
	// capped is called with the key of each level above the host, its number
	// of domains and whether it is over maxDomainsPerLevel.
	capped func(key string, domains int, capped bool)
}

func (e *emitter) gauge(name string, value int, tagLists ...[]string) {
	n := 0
	for _, t := range tagLists {
		n += len(t)
	}
	all := make([]string, 0, n)
	for _, t := range tagLists {
		all = append(all, t...)
	}
	e.sender.Gauge(name, float64(value), "", all)
}

// emit sends the metrics of one (Topology, node group): a Kueue
// ResourceFlavor or a KAI node pool.
func (e *emitter) emit(result engine.Result) {
	nodeGroupTag := tagResourceFlavor
	if result.Topology.Scheduler == schedulerKAI {
		nodeGroupTag = tagNodePool
	}
	scope := append(append([]string{}, e.common...),
		tags.Scheduler+":"+result.Topology.Scheduler,
		tagTopologyName+":"+result.Topology.Name,
		nodeGroupTag+":"+result.Topology.NodeGroup,
	)

	e.emitNodes(result, scope)

	for _, rr := range result.Resources {
		unit := []string{
			tagGPUResource + ":" + rr.Resource,
			tagGPUVendor + ":" + vendorOf(rr.Resource),
			tagGPUType + ":" + rr.GPUType,
		}
		for i, level := range rr.Levels {
			levelTags := []string{
				tagTopologyLevel + ":" + level.Label,
				tagTopologyLevelDepth + ":" + strconv.Itoa(level.Depth),
				tagTopologyLevelImplicit + ":" + strconv.FormatBool(level.Implicit),
			}
			e.emitLevel(level, scope, unit, levelTags)

			// The host level is always the finest one: per-domain series are
			// only sent for the levels above it.
			if i < len(rr.Levels)-1 {
				key := strings.Join([]string{result.Topology.Scheduler, result.Topology.Name, result.Topology.NodeGroup, rr.Resource, rr.GPUType, level.Label}, "/")
				e.emitDomains(key, level, scope, unit, levelTags)
			}
		}
	}
}

func (e *emitter) emitLevel(level engine.LevelResult, scope, unit, levelTags []string) {
	total := 0
	for _, state := range engine.DomainStates() {
		e.gauge(domainCountMetrics[state], level.Domains[state], scope, unit, levelTags)
		total += level.Domains[state]
	}
	e.gauge(metricTotal, total, scope, unit, levelTags)

	for _, state := range usableDomainStates {
		stateTag := tagDomainState + ":" + state.String()
		e.gauge(metricDegraded, level.DegradedDomains[state], scope, unit, levelTags, []string{stateTag})
		e.gauge(metricGPUs, level.FreeGPUs[state], scope, unit, levelTags, []string{tagGPUState + ":" + gpuStateFree, stateTag})
		e.gauge(metricGPUs, level.AllocatedGPUs[state], scope, unit, levelTags, []string{tagGPUState + ":" + gpuStateAllocated, stateTag})
	}

	e.gauge(metricLargestFreeGPUs, level.LargestFreeGPUs, scope, unit, levelTags)
	for _, slots := range level.LargestFreeSlots {
		e.gauge(metricLargestFreeSlots, slots.Count, scope, unit, levelTags, []string{tagPodGPUs + ":" + strconv.Itoa(slots.PodGPUs)})
	}
}

func (e *emitter) emitDomains(key string, level engine.LevelResult, scope, unit, levelTags []string) {
	if e.maxDomainsPerLevel <= 0 {
		// Per-domain series disabled
		return
	}
	capped := len(level.DomainStats) > e.maxDomainsPerLevel
	if e.capped != nil {
		e.capped(key, len(level.DomainStats), capped)
	}
	if capped {
		return
	}
	for _, d := range level.DomainStats {
		domain := []string{tagTopologyDomain + ":" + d.ID}
		e.gauge(metricDomainGPUs, d.Free, scope, unit, levelTags, domain, []string{tagGPUState + ":" + gpuStateFree})
		e.gauge(metricDomainGPUs, d.Allocated, scope, unit, levelTags, domain, []string{tagGPUState + ":" + gpuStateAllocated})
	}
}

// emitNodes sends the node counts, at 0 too, so that "no data" monitors can
// tell an outage from a cluster without topology-aware scheduling.
func (e *emitter) emitNodes(result engine.Result, scope []string) {
	if len(result.Nodes) == 0 {
		// No node of the Kueue flavor has a GPU (e.g. a GPU pool scaled to 0).
		// KAI node pools without a GPU node are not reported at all.
		none := []string{
			tagGPUResource + ":" + engine.GPUResourceNone,
			tagGPUVendor + ":" + vendorNone,
			tagGPUType + ":" + engine.GPUTypeUnknown,
		}
		for _, state := range engine.NodeStates() {
			e.gauge(metricNodes, 0, scope, none, []string{tagNodeState + ":" + state.String()})
		}
		return
	}
	for _, n := range result.Nodes {
		nodeTags := []string{
			tagNodeState + ":" + n.State.String(),
			tagGPUResource + ":" + n.GPUResource,
			tagGPUVendor + ":" + vendorOf(n.GPUResource),
			tagGPUType + ":" + n.GPUType,
		}
		if n.SlicingMode != "" {
			nodeTags = append(nodeTags, tagGPUSlicingMode+":"+n.SlicingMode)
		}
		if n.SharingMode != "" {
			nodeTags = append(nodeTags, tagGPUSharingMode+":"+n.SharingMode)
		}
		e.gauge(metricNodes, n.Count, scope, nodeTags)
	}
}

// vendorOf returns the gpu_vendor tag value of a GPU resource, as the node
// GPU check names vendors (nvidia, amd, intel).
func vendorOf(resource string) string {
	if vendor, ok := gpu.ExtractSimpleGPUName(gpu.ResourceGPU(resource)); ok {
		return vendor
	}
	if gpu.IsNvidiaKubernetesResource(resource) {
		// nvidia.com/gpu.shared
		return "nvidia"
	}
	return "unknown"
}
