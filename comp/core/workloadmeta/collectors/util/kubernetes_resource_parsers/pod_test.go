// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver && test

package kubernetesresourceparsers

import (
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
)

func TestPodParser_Parse(t *testing.T) {
	filterAnnotations := []string{"ignoreAnnotation"}

	parser, err := NewPodParser(filterAnnotations)
	assert.NoError(t, err)

	referencePod := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "TestPod",
			UID:  "uniqueIdentifier",
			OwnerReferences: []metav1.OwnerReference{
				{
					Kind: "ReplicaSet",
					Name: "deployment-hashrs",
					UID:  "ownerUID",
				},
			},
			Annotations: map[string]string{
				"annotationKey":    "annotationValue",
				"ignoreAnnotation": "ignoreValue",
			},
			Labels: map[string]string{
				"labelKey": "labelValue",
			},
		},
		Spec: corev1.PodSpec{
			PriorityClassName: "priorityClass",
			Volumes: []corev1.Volume{
				{
					Name: "pvcVol",
					VolumeSource: corev1.VolumeSource{
						PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
							ClaimName: "pvcName",
						},
					},
				},
			},
			Containers: []corev1.Container{
				{
					Name: "gpuContainer1",
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							"nvidia.com/gpu": resource.Quantity{
								Format: "1",
							},
						},
					},
				},
				{
					Name: "gpuContainer2",
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							"gpu.intel.com/xe": resource.Quantity{
								Format: "2",
							},
						},
					},
				},
			},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			Conditions: []corev1.PodCondition{
				{
					Type:   corev1.PodReady,
					Status: corev1.ConditionTrue,
				},
			},
			PodIP:    "127.0.0.1",
			QOSClass: corev1.PodQOSGuaranteed,
		},
	}

	parsed := parser.Parse(&referencePod)

	expected := &workloadmeta.KubernetesPod{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindKubernetesPod,
			ID:   "uniqueIdentifier",
		},
		EntityMeta: workloadmeta.EntityMeta{
			Name:      "TestPod",
			Namespace: "",
			Annotations: map[string]string{
				"annotationKey": "annotationValue",
			},
			Labels: map[string]string{
				"labelKey": "labelValue",
			},
		},
		Phase: "Running",
		Owners: []workloadmeta.KubernetesPodOwner{
			{
				Kind: "ReplicaSet",
				Name: "deployment-hashrs",
				ID:   "ownerUID",
			},
		},
		PersistentVolumeClaimNames: []string{"pvcName"},
		Containers: []workloadmeta.OrchestratorContainer{
			{
				Name: "gpuContainer1",
			},
			{
				Name: "gpuContainer2",
			},
		},
		Ready:         true,
		IP:            "127.0.0.1",
		PriorityClass: "priorityClass",
		GPUVendorList: []string{"nvidia", "intel"},
		QOSClass:      "Guaranteed",
	}

	opt := cmpopts.SortSlices(func(a, b string) bool {
		return a < b
	})
	assert.True(t,
		cmp.Equal(expected, parsed, opt),
		cmp.Diff(expected, parsed, opt),
	)
}

func TestPodParser_ParseInitContainers(t *testing.T) {
	parser, err := NewPodParser(nil)
	require.NoError(t, err)

	alwaysRestart := corev1.ContainerRestartPolicyAlways
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "init-pod", UID: "uid-1"},
		Spec: corev1.PodSpec{
			InitContainers: []corev1.Container{
				{
					Name:          "sidecar",
					RestartPolicy: &alwaysRestart,
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("100m"),
							corev1.ResourceMemory: resource.MustParse("64Mi"),
						},
					},
					ResizePolicy: []corev1.ContainerResizePolicy{
						{ResourceName: corev1.ResourceCPU, RestartPolicy: corev1.RestartContainer},
					},
				},
				{
					Name: "migrate",
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("200m"),
						},
					},
				},
			},
			Containers: []corev1.Container{{Name: "app"}},
		},
	}

	parsed := parser.Parse(pod).(*workloadmeta.KubernetesPod)
	require.Len(t, parsed.InitContainers, 2)
	assert.Equal(t, "sidecar", parsed.InitContainers[0].Name)
	assert.Equal(t, string(corev1.ContainerRestartPolicyAlways), parsed.InitContainers[0].RestartPolicy)
	assert.Equal(t, string(corev1.RestartContainer), parsed.InitContainers[0].ResizePolicy.CPURestartPolicy)
	if assert.NotNil(t, parsed.InitContainers[0].Resources.CPURequest) {
		assert.Equal(t, float64(10), *parsed.InitContainers[0].Resources.CPURequest)
	}
	assert.Equal(t, "migrate", parsed.InitContainers[1].Name)
	assert.Empty(t, parsed.InitContainers[1].RestartPolicy)
}

func TestPodParser_ParseContainerStates(t *testing.T) {
	parser, err := NewPodParser(nil)
	require.NoError(t, err)

	finishedAt := time.Date(2026, 10, 19, 19, 0, 0, 0, time.UTC)
	running := corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(finishedAt)}}
	oomKilled := corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Reason: "OOMKilled", ExitCode: 137, FinishedAt: metav1.NewTime(finishedAt)}}
	restartOnResize := []corev1.ContainerResizePolicy{{ResourceName: corev1.ResourceMemory, RestartPolicy: corev1.RestartContainer}}
	inPlace := []corev1.ContainerResizePolicy{{ResourceName: corev1.ResourceMemory, RestartPolicy: corev1.NotRequired}}

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "states-pod", UID: "uid-1"},
		Spec: corev1.PodSpec{
			InitContainers: []corev1.Container{
				{Name: "sidecar", ResizePolicy: restartOnResize},
			},
			Containers: []corev1.Container{
				{Name: "restarts-running", ResizePolicy: restartOnResize},
				{Name: "restarts-waiting", ResizePolicy: restartOnResize},
				{Name: "restarts-no-status", ResizePolicy: restartOnResize},
				{Name: "in-place", ResizePolicy: inPlace},
			},
		},
		Status: corev1.PodStatus{
			InitContainerStatuses: []corev1.ContainerStatus{
				{Name: "sidecar", State: running},
			},
			ContainerStatuses: []corev1.ContainerStatus{
				{Name: "restarts-running", State: running, LastTerminationState: oomKilled},
				{Name: "restarts-waiting", State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}, LastTerminationState: oomKilled},
				{Name: "in-place", State: running, LastTerminationState: oomKilled},
			},
		},
	}

	parsed := parser.Parse(pod).(*workloadmeta.KubernetesPod)

	type state struct {
		LastTerminatedFinishedAt time.Time
		LastTerminatedReason     string
	}
	states := func(containers []workloadmeta.OrchestratorContainer) map[string]state {
		m := make(map[string]state, len(containers))
		for _, c := range containers {
			m[c.Name] = state{c.LastTerminatedFinishedAt, c.LastTerminatedReason}
		}
		return m
	}

	assert.Equal(t, map[string]state{
		// The container never terminated.
		"sidecar": {},
	}, states(parsed.InitContainers))
	assert.Equal(t, map[string]state{
		"restarts-running":   {LastTerminatedFinishedAt: finishedAt, LastTerminatedReason: "OOMKilled"},
		"restarts-waiting":   {LastTerminatedFinishedAt: finishedAt, LastTerminatedReason: "OOMKilled"},
		"restarts-no-status": {},
		// The container is not restarted by a resize, so the state that changes at each restart is not recorded.
		"in-place": {},
	}, states(parsed.Containers))
}

func TestResizeConditionsFromPodConditions(t *testing.T) {
	transition := metav1.NewTime(time.Date(2026, 10, 19, 19, 28, 50, 0, time.UTC))

	tests := []struct {
		name       string
		conditions []corev1.PodCondition
		want       []workloadmeta.KubernetesPodCondition
	}{
		{
			name:       "no conditions",
			conditions: nil,
			want:       nil,
		},
		{
			name: "non-resize conditions are dropped",
			conditions: []corev1.PodCondition{
				{Type: corev1.PodReady, Status: corev1.ConditionTrue},
				{Type: corev1.PodScheduled, Status: corev1.ConditionTrue},
			},
			want: nil,
		},
		{
			name: "pending and in-progress are kept, others dropped",
			conditions: []corev1.PodCondition{
				{Type: corev1.PodReady, Status: corev1.ConditionTrue},
				{Type: corev1.PodResizePending, Status: corev1.ConditionTrue, Reason: corev1.PodReasonInfeasible, LastTransitionTime: transition},
				{Type: corev1.PodResizeInProgress, Status: corev1.ConditionTrue, Reason: corev1.PodReasonError},
			},
			want: []workloadmeta.KubernetesPodCondition{
				{Type: "PodResizePending", Status: "True", Reason: "Infeasible", LastTransitionTime: transition.Time},
				{Type: "PodResizeInProgress", Status: "True", Reason: "Error"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, ResizeConditionsFromPodConditions(tt.conditions))
		})
	}
}

func TestResizePolicyFromContainerResizePolicy(t *testing.T) {
	rule := func(r corev1.ResourceName, p corev1.ResourceResizeRestartPolicy) corev1.ContainerResizePolicy {
		return corev1.ContainerResizePolicy{ResourceName: r, RestartPolicy: p}
	}

	tests := []struct {
		name  string
		rules []corev1.ContainerResizePolicy
		want  workloadmeta.ContainerResizePolicy
	}{
		{
			name:  "no rules",
			rules: nil,
			want:  workloadmeta.ContainerResizePolicy{},
		},
		{
			name:  "cpu only",
			rules: []corev1.ContainerResizePolicy{rule(corev1.ResourceCPU, corev1.NotRequired)},
			want:  workloadmeta.ContainerResizePolicy{CPURestartPolicy: string(corev1.NotRequired)},
		},
		{
			name:  "memory only",
			rules: []corev1.ContainerResizePolicy{rule(corev1.ResourceMemory, corev1.RestartContainer)},
			want:  workloadmeta.ContainerResizePolicy{MemoryRestartPolicy: string(corev1.RestartContainer)},
		},
		{
			name: "both resources",
			rules: []corev1.ContainerResizePolicy{
				rule(corev1.ResourceCPU, corev1.NotRequired),
				rule(corev1.ResourceMemory, corev1.RestartContainer),
			},
			want: workloadmeta.ContainerResizePolicy{
				CPURestartPolicy:    string(corev1.NotRequired),
				MemoryRestartPolicy: string(corev1.RestartContainer),
			},
		},
		{
			name:  "unsupported resource ignored",
			rules: []corev1.ContainerResizePolicy{rule(corev1.ResourceName("ephemeral-storage"), corev1.RestartContainer)},
			want:  workloadmeta.ContainerResizePolicy{},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, ResizePolicyFromContainerResizePolicy(tc.rules))
		})
	}
}
