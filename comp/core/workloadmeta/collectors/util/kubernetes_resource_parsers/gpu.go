// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver

package kubernetesresourceparsers

import (
	"strings"

	corev1 "k8s.io/api/core/v1"

	"github.com/DataDog/datadog-agent/pkg/util/gpu"
)

// ContainerGPURequests returns the request of each GPU device plugin
// resource of a container (see gpu.CountedGPUKubernetesResources), keyed by
// resource name. Kubernetes defaults the request of an extended resource to
// its limit, so a resource's limit is used when its request is missing. It is
// nil when the container requests no GPU.
func ContainerGPURequests(resources corev1.ResourceRequirements) map[string]int64 {
	var requests map[string]int64
	add := func(resourceName corev1.ResourceName, count int64) {
		if count <= 0 || !gpu.IsCountedGPUKubernetesResource(string(resourceName)) {
			return
		}
		if requests == nil {
			requests = make(map[string]int64, 1)
		}
		requests[string(resourceName)] = count
	}

	for resourceName, quantity := range resources.Requests {
		add(resourceName, quantity.Value())
	}
	for resourceName, quantity := range resources.Limits {
		if _, found := resources.Requests[resourceName]; found {
			continue
		}
		add(resourceName, quantity.Value())
	}
	return requests
}

// NodeGPUResources returns the capacity and allocatable count of each GPU
// device plugin resource of a node (see gpu.CountedGPUKubernetesResources), keyed
// by resource name. A resource is in both maps as soon as it is in the node's
// capacity or allocatable, even with a count of 0, so that a node whose GPUs
// are all unhealthy (capacity 8, allocatable 0) or whose device plugin
// advertises no GPU stays visible. Both maps are nil when the node has none of
// these resources.
func NodeGPUResources(capacity, allocatable corev1.ResourceList) (gpuCapacity map[string]int64, gpuAllocatable map[string]int64) {
	add := func(resourceName corev1.ResourceName) {
		if !gpu.IsCountedGPUKubernetesResource(string(resourceName)) {
			return
		}
		if gpuCapacity == nil {
			gpuCapacity = make(map[string]int64, 1)
			gpuAllocatable = make(map[string]int64, 1)
		}
		capacityQuantity := capacity[resourceName]
		allocatableQuantity := allocatable[resourceName]
		gpuCapacity[string(resourceName)] = max(capacityQuantity.Value(), 0)
		gpuAllocatable[string(resourceName)] = max(allocatableQuantity.Value(), 0)
	}

	for resourceName := range capacity {
		add(resourceName)
	}
	for resourceName := range allocatable {
		add(resourceName)
	}
	return gpuCapacity, gpuAllocatable
}

// NodeMIGCapacity returns the capacity of each NVIDIA MIG resource of a node
// (nvidia.com/mig-*), keyed by resource name, even with a count of 0. It is
// nil when the node has no MIG resource. MIG is active when any value is
// positive: the keys can stay at 0 after MIG is disabled.
func NodeMIGCapacity(capacity corev1.ResourceList) map[string]int64 {
	var result map[string]int64
	for resourceName, quantity := range capacity {
		if !strings.HasPrefix(string(resourceName), string(gpu.GpuNvidiaMigPrefix)) {
			continue
		}
		if result == nil {
			result = make(map[string]int64, 1)
		}
		result[string(resourceName)] = max(quantity.Value(), 0)
	}
	return result
}
