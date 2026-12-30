// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver

package schedulergoodput

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	gpuutil "github.com/DataDog/datadog-agent/pkg/util/gpu"
)

func TestPointsSubmitBothMetricsAndTheReasonOnlyOnBadput(t *testing.T) {
	tags := []string{"kueue_workload:w"}
	got := points([]contribution{
		{category: categoryBadput, gpus: 4, seconds: 900, tags: tags, gpuType: "a100", cause: quotaOrCapacity, reason: "WaitingForQuota"},
		{category: categoryFullyAdmitted, gpus: 2, seconds: 1800, tags: tags},
		{category: categoryBadput, gpus: 1, seconds: 3600, tags: tags},
	}, []string{"kube_cluster_name:prod"})

	assert.Equal(t, []point{
		{waitingMetric, 1, []string{"kueue_workload:w", "kube_cluster_name:prod", "gpu_type:a100", "reason:quota_or_capacity", "scheduler_reason:WaitingForQuota"}},
		{fullyAdmittedMetric, 0, []string{"kueue_workload:w", "kube_cluster_name:prod", "gpu_type:a100"}},
		{fullyAdmittedMetric, 1, []string{"kueue_workload:w", "kube_cluster_name:prod"}},
		{waitingMetric, 0, []string{"kueue_workload:w", "kube_cluster_name:prod"}},
		// A wait whose reason is unknown is still tagged with a category.
		{waitingMetric, 1, []string{"kueue_workload:w", "kube_cluster_name:prod", "reason:other_or_unknown"}},
		{fullyAdmittedMetric, 0, []string{"kueue_workload:w", "kube_cluster_name:prod"}},
	}, got)
}

func TestPodGPUs(t *testing.T) {
	always := corev1.ContainerRestartPolicyAlways
	requested := func(name corev1.ResourceName, gpus string) corev1.Container {
		return corev1.Container{Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{name: resource.MustParse(gpus)}}}
	}
	sidecar := func(gpus string) corev1.Container {
		c := gpuContainer(gpus)
		c.RestartPolicy = &always
		return c
	}
	tests := []struct {
		name string
		spec corev1.PodSpec
		want float64
	}{
		{"containers add up", corev1.PodSpec{Containers: []corev1.Container{gpuContainer("2"), gpuContainer("1")}}, 3},
		{"request wins over the limit", corev1.PodSpec{Containers: []corev1.Container{requested("nvidia.com/gpu", "1")}}, 1},
		{"amd gpus count", corev1.PodSpec{Containers: []corev1.Container{requested("amd.com/gpu", "2")}}, 2},
		{"mig profiles do not count", corev1.PodSpec{Containers: []corev1.Container{requested("nvidia.com/mig-1g.5gb", "1")}}, 0},
		{"an init container larger than the app", corev1.PodSpec{
			InitContainers: []corev1.Container{gpuContainer("4")},
			Containers:     []corev1.Container{gpuContainer("1")},
		}, 4},
		{"sidecars run next to the app and later init containers", corev1.PodSpec{
			InitContainers: []corev1.Container{sidecar("1"), gpuContainer("2")},
			Containers:     []corev1.Container{gpuContainer("1")},
		}, 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := podGPUs(&tt.spec)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}

	_, err := podGPUs(&corev1.PodSpec{Containers: []corev1.Container{gpuContainer("-1")}})
	assert.Error(t, err, "a negative request is not counted")
}

func TestPodGPUModel(t *testing.T) {
	affinity := func(terms ...[]string) corev1.PodSpec {
		required := &corev1.NodeSelector{}
		for _, values := range terms {
			required.NodeSelectorTerms = append(required.NodeSelectorTerms, corev1.NodeSelectorTerm{
				MatchExpressions: []corev1.NodeSelectorRequirement{{Key: gpuutil.GFDProductLabel, Operator: corev1.NodeSelectorOpIn, Values: values}},
			})
		}
		return corev1.PodSpec{Affinity: &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: required}}}
	}
	tests := []struct {
		name string
		spec corev1.PodSpec
		want string
	}{
		{"unconstrained", corev1.PodSpec{}, ""},
		{"node selector", corev1.PodSpec{NodeSelector: map[string]string{gpuutil.GFDProductLabel: "NVIDIA-A100-SXM4-80GB"}}, "a100"},
		{"affinity", affinity([]string{"NVIDIA-H100-80GB-HBM3"}), "h100"},
		{"several models", affinity([]string{"NVIDIA-A100-SXM4-80GB", "NVIDIA-H100-80GB-HBM3"}), ""},
		{"terms with different models", affinity([]string{"NVIDIA-A100-SXM4-80GB"}, []string{"NVIDIA-H100-80GB-HBM3"}), ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, podGPUModel(&tt.spec))
		})
	}
}
