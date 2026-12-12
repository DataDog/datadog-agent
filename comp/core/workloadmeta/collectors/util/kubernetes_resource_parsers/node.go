// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package kubernetesresourceparsers

import (
	corev1 "k8s.io/api/core/v1"

	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
)

type nodeParser struct{}

// NewNodeParser returns an ObjectParser for corev1.Node objects.
func NewNodeParser() ObjectParser {
	return nodeParser{}
}

func (p nodeParser) Parse(obj interface{}) workloadmeta.Entity {
	node := obj.(*corev1.Node)

	var conditions []workloadmeta.KubernetesNodeCondition
	for _, c := range node.Status.Conditions {
		conditions = append(conditions, workloadmeta.KubernetesNodeCondition{
			Type:   string(c.Type),
			Status: string(c.Status),
		})
	}

	var taints []workloadmeta.KubernetesNodeTaint
	if len(node.Spec.Taints) > 0 {
		taints = make([]workloadmeta.KubernetesNodeTaint, 0, len(node.Spec.Taints))
		for _, taint := range node.Spec.Taints {
			taints = append(taints, workloadmeta.KubernetesNodeTaint{
				Key:    taint.Key,
				Value:  taint.Value,
				Effect: string(taint.Effect),
			})
		}
	}

	gpuCapacity, gpuAllocatable := NodeGPUResources(node.Status.Capacity, node.Status.Allocatable)

	return &workloadmeta.KubernetesNode{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindKubernetesNode,
			ID:   node.Name,
		},
		EntityMeta: workloadmeta.EntityMeta{
			Name:        node.Name,
			Labels:      node.Labels,
			Annotations: node.Annotations,
			UID:         string(node.UID),
		},
		Status: workloadmeta.KubernetesNodeStatus{
			KubeletVersion:          node.Status.NodeInfo.KubeletVersion,
			KernelVersion:           node.Status.NodeInfo.KernelVersion,
			OSImage:                 node.Status.NodeInfo.OSImage,
			ContainerRuntimeVersion: node.Status.NodeInfo.ContainerRuntimeVersion,
			Architecture:            node.Status.NodeInfo.Architecture,
			OperatingSystem:         node.Status.NodeInfo.OperatingSystem,
		},
		Conditions:     conditions,
		Unschedulable:  node.Spec.Unschedulable,
		Taints:         taints,
		GPUCapacity:    gpuCapacity,
		GPUAllocatable: gpuAllocatable,
		MIGCapacity:    NodeMIGCapacity(node.Status.Capacity),
	}
}
