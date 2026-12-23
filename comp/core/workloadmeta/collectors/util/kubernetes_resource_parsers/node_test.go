// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package kubernetesresourceparsers

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
)

func parseNode(t *testing.T, node *corev1.Node) *workloadmeta.KubernetesNode {
	t.Helper()
	entity := NewNodeParser(true).Parse(node)
	n, ok := entity.(*workloadmeta.KubernetesNode)
	require.True(t, ok)
	return n
}

func TestNodeParserConditionsAndCordon(t *testing.T) {
	now := metav1.NewTime(time.Now())
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "node-1"},
		Spec: corev1.NodeSpec{
			Unschedulable: true,
		},
		Status: corev1.NodeStatus{
			Conditions: []corev1.NodeCondition{
				{Type: corev1.NodeReady, Status: corev1.ConditionFalse, LastHeartbeatTime: now, LastTransitionTime: now, Reason: "KubeletNotReady", Message: "boom"},
				{Type: "nodehold", Status: corev1.ConditionTrue},
			},
		},
	}

	n := parseNode(t, node)

	assert.Equal(t, []workloadmeta.KubernetesNodeCondition{
		{Type: "Ready", Status: "False"},
		{Type: "nodehold", Status: "True"},
	}, n.Conditions)
	assert.True(t, n.Unschedulable)
}

func TestNodeParserWithoutConditions(t *testing.T) {
	n := parseNode(t, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}})

	assert.Empty(t, n.Conditions)
	assert.False(t, n.Unschedulable)
}

// The cluster agent serves Status as is on /api/v1/info/node; the conditions and
// cordon state are not part of that wire format.
func TestNodeParserStatusWireFormatUnchanged(t *testing.T) {
	n := parseNode(t, &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "node-1"},
		Spec:       corev1.NodeSpec{Unschedulable: true},
		Status:     corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}},
	})

	data, err := json.Marshal(&n.Status)
	require.NoError(t, err)
	assert.JSONEq(t, `{
		"kubeletVersion": "", "kernelVersion": "", "osImage": "", "containerRuntimeVersion": "",
		"architecture": "", "operatingSystem": ""
	}`, string(data))
}

func TestNodeDeepCopyKeepsConditions(t *testing.T) {
	n := parseNode(t, &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "node-1"},
		Spec:       corev1.NodeSpec{Unschedulable: true},
		Status:     corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: "nodehold", Status: corev1.ConditionTrue}}},
	})

	cp, ok := n.DeepCopy().(*workloadmeta.KubernetesNode)
	require.True(t, ok)
	assert.Equal(t, n, cp)
	cp.Conditions[0].Status = "False"
	assert.Equal(t, "True", n.Conditions[0].Status)
}

func TestNodeParserGPUResources(t *testing.T) {
	n := parseNode(t, &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "gpu-node"},
		Status: corev1.NodeStatus{
			Capacity: corev1.ResourceList{
				corev1.ResourceCPU:      resource.MustParse("96"),
				"nvidia.com/gpu":        resource.MustParse("8"),
				"amd.com/gpu":           resource.MustParse("0"),
				"gpu.intel.com/i915":    resource.MustParse("2"),
				"nvidia.com/mig-1g.5gb": resource.MustParse("7"),
				"nvidia.com/gpu.shared": resource.MustParse("16"),
			},
			Allocatable: corev1.ResourceList{
				corev1.ResourceCPU:      resource.MustParse("95"),
				"nvidia.com/gpu":        resource.MustParse("7"),
				"amd.com/gpu":           resource.MustParse("0"),
				"nvidia.com/mig-1g.5gb": resource.MustParse("7"),
				"nvidia.com/gpu.shared": resource.MustParse("16"),
			},
		},
	})

	// Resources with a count of 0 are kept, so that their presence is visible
	assert.Equal(t, map[string]int64{"nvidia.com/gpu": 8, "nvidia.com/gpu.shared": 16, "amd.com/gpu": 0, "gpu.intel.com/i915": 2}, n.GPUCapacity)
	// The Intel GPUs have no allocatable entry: the device plugin is down
	assert.Equal(t, map[string]int64{"nvidia.com/gpu": 7, "nvidia.com/gpu.shared": 16, "amd.com/gpu": 0, "gpu.intel.com/i915": 0}, n.GPUAllocatable)
	assert.Equal(t, map[string]int64{"nvidia.com/mig-1g.5gb": 7}, n.MIGCapacity)
}

func TestNodeParserWithoutGPUs(t *testing.T) {
	n := parseNode(t, &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "cpu-node"},
		Status: corev1.NodeStatus{
			Capacity:    corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4")},
			Allocatable: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4")},
		},
	})

	assert.Nil(t, n.GPUCapacity)
	assert.Nil(t, n.GPUAllocatable)
	assert.Nil(t, n.MIGCapacity)
	assert.Nil(t, n.Taints)
}

func TestNodeParserTaintsAndGPULabels(t *testing.T) {
	n := parseNode(t, &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "gpu-node",
			Labels: map[string]string{
				"nvidia.com/gpu.product": "NVIDIA-H100-80GB-HBM3",
				"nvidia.com/gpu.present": "true",
			},
		},
		Spec: corev1.NodeSpec{
			Taints: []corev1.Taint{
				{Key: "nvidia.com/gpu", Value: "present", Effect: corev1.TaintEffectNoSchedule},
				{Key: "node.kubernetes.io/unreachable", Effect: corev1.TaintEffectNoExecute, TimeAdded: &metav1.Time{Time: time.Now()}},
			},
		},
	})

	assert.Equal(t, []workloadmeta.KubernetesNodeTaint{
		{Key: "nvidia.com/gpu", Value: "present", Effect: "NoSchedule"},
		{Key: "node.kubernetes.io/unreachable", Effect: "NoExecute"},
	}, n.Taints)
	// The GPU labels the GPU topology check reads are kept
	assert.Equal(t, "NVIDIA-H100-80GB-HBM3", n.Labels["nvidia.com/gpu.product"])
	assert.Equal(t, "true", n.Labels["nvidia.com/gpu.present"])
}

// With renameByDefault, time-sliced GPUs are only advertised as
// nvidia.com/gpu.shared
func TestNodeParserSharedGPUs(t *testing.T) {
	n := parseNode(t, &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "shared-gpu-node"},
		Status: corev1.NodeStatus{
			Capacity:    corev1.ResourceList{"nvidia.com/gpu.shared": resource.MustParse("40")},
			Allocatable: corev1.ResourceList{"nvidia.com/gpu.shared": resource.MustParse("40")},
		},
	})

	assert.Equal(t, map[string]int64{"nvidia.com/gpu.shared": 40}, n.GPUCapacity)
	assert.Equal(t, map[string]int64{"nvidia.com/gpu.shared": 40}, n.GPUAllocatable)
}

// Without gpu_topology, the node entities are unchanged
func TestNodeParserWithoutGPUTopology(t *testing.T) {
	entity := NewNodeParser(false).Parse(&corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "gpu-node"},
		Spec:       corev1.NodeSpec{Taints: []corev1.Taint{{Key: "nvidia.com/gpu", Effect: corev1.TaintEffectNoSchedule}}},
		Status: corev1.NodeStatus{
			Capacity:    corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("8"), "nvidia.com/mig-1g.5gb": resource.MustParse("7")},
			Allocatable: corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("8")},
		},
	})
	n, ok := entity.(*workloadmeta.KubernetesNode)
	require.True(t, ok)

	assert.Nil(t, n.Taints)
	assert.Nil(t, n.GPUCapacity)
	assert.Nil(t, n.GPUAllocatable)
	assert.Nil(t, n.MIGCapacity)
}
