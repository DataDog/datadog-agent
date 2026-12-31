// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver && test

package workload

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/record"

	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/autoscaling/workload/model"
	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes"

	datadoghqcommon "github.com/DataDog/datadog-operator/api/datadoghq/common"
	datadoghq "github.com/DataDog/datadog-operator/api/datadoghq/v1alpha2"
)

const (
	stabilizationPeriodSetting = "autoscaling.workload.in_place_vertical_scaling.disruption_stabilization_period"
	toleranceSetting           = "autoscaling.workload.in_place_vertical_scaling.disruption_tolerance_percent"

	// defaultStabilizationPeriod is the default of the stabilization period setting.
	// The tests that do not set it rely on it.
	defaultStabilizationPeriod = 5 * time.Minute
)

// setInTest sets a setting for the duration of a test and restores restoreTo afterwards.
func setInTest(t *testing.T, key string, value, restoreTo any) {
	t.Helper()
	cfg := pkgconfigsetup.Datadog()
	cfg.SetInTest(key, value)
	t.Cleanup(func() { cfg.SetInTest(key, restoreTo) })
}

// oldPod is a pod whose container last terminated 10 minutes before now: long enough for a resize that restarts it.
func oldPod(name string, now time.Time) *workloadmeta.KubernetesPod {
	return podWithContainers(name, workloadmeta.OrchestratorContainer{Name: "c1", Resources: defaultResources(), ResizePolicy: restartOnResize, LastTerminatedFinishedAt: now.Add(-10 * time.Minute)})
}

// recommendationWithMemory is a recommendation of the CPU and the memory of c1, for requests and limits alike.
func recommendationWithMemory(id, cpu, memory string) *model.VerticalScalingValues {
	resources := corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu), corev1.ResourceMemory: resource.MustParse(memory)}
	return &model.VerticalScalingValues{
		ResourcesHash: id,
		ContainerResources: []datadoghqcommon.DatadogPodAutoscalerContainerResources{
			{Name: "c1", Requests: resources, Limits: resources},
		},
	}
}

// recommendationForContainers recommends 1 CPU, up from 500m, for the containers.
func recommendationForContainers(id string, names ...string) *model.VerticalScalingValues {
	sv := &model.VerticalScalingValues{ResourcesHash: id}
	for _, name := range names {
		cpu := corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1000m")}
		sv.ContainerResources = append(sv.ContainerResources, datadoghqcommon.DatadogPodAutoscalerContainerResources{Name: name, Requests: cpu, Limits: cpu})
	}
	return sv
}

// TestSyncInternal_InPlace_RestartingResizesWaitForTheStabilizationPeriod verifies which pods the controller resizes
// when the resize restarts a container, for containers that terminated a given time ago.
func TestSyncInternal_InPlace_RestartingResizesWaitForTheStabilizationPeriod(t *testing.T) {
	now := time.Now()
	ago := func(d time.Duration) time.Time { return now.Add(-d) }

	for _, tt := range []struct {
		name string
		// period is the stabilization period setting. Empty keeps the default.
		period string
		// tolerance is the disruption tolerance setting in percent. Zero lifts the limit.
		tolerance int
		// recommendation is what the backend recommends. The pods have 500m of CPU and 256Mi of memory unless they say otherwise.
		recommendation *model.VerticalScalingValues
		pods           []*workloadmeta.KubernetesPod
		wantResized    []string
	}{
		{
			name:           "a container that restarted recently is not restarted",
			recommendation: scalingValWithRequests("r2", "1000m"),
			pods: []*workloadmeta.KubernetesPod{
				podWithContainers("p1", workloadmeta.OrchestratorContainer{Name: "c1", Resources: defaultResources(), ResizePolicy: restartOnResize, LastTerminatedFinishedAt: ago(time.Minute)}),
			},
			wantResized: nil,
		},
		{
			name:           "a container that restarted a period ago is restarted",
			recommendation: scalingValWithRequests("r2", "1000m"),
			pods: []*workloadmeta.KubernetesPod{
				podWithContainers("p1", workloadmeta.OrchestratorContainer{Name: "c1", Resources: defaultResources(), ResizePolicy: restartOnResize, LastTerminatedFinishedAt: ago(defaultStabilizationPeriod)}),
			},
			wantResized: []string{"p1"},
		},
		{
			name:           "the default period is 5 minutes",
			recommendation: scalingValWithRequests("r2", "1000m"),
			pods: []*workloadmeta.KubernetesPod{
				podWithContainers("p1", workloadmeta.OrchestratorContainer{Name: "c1", Resources: defaultResources(), ResizePolicy: restartOnResize, LastTerminatedFinishedAt: ago(4 * time.Minute)}),
				podWithContainers("p2", workloadmeta.OrchestratorContainer{Name: "c1", Resources: defaultResources(), ResizePolicy: restartOnResize, LastTerminatedFinishedAt: ago(6 * time.Minute)}),
			},
			wantResized: []string{"p2"},
		},
		{
			name:           "a configured period replaces the default",
			recommendation: scalingValWithRequests("r2", "1000m"),
			period:         "10m",
			pods: []*workloadmeta.KubernetesPod{
				podWithContainers("p1", workloadmeta.OrchestratorContainer{Name: "c1", Resources: defaultResources(), ResizePolicy: restartOnResize, LastTerminatedFinishedAt: ago(6 * time.Minute)}),
				podWithContainers("p2", workloadmeta.OrchestratorContainer{Name: "c1", Resources: defaultResources(), ResizePolicy: restartOnResize, LastTerminatedFinishedAt: ago(11 * time.Minute)}),
			},
			wantResized: []string{"p2"},
		},
		{
			name:           "a period of zero disables the wait",
			recommendation: scalingValWithRequests("r2", "1000m"),
			period:         "0",
			pods: []*workloadmeta.KubernetesPod{
				podWithContainers("p1", workloadmeta.OrchestratorContainer{Name: "c1", Resources: defaultResources(), ResizePolicy: restartOnResize, LastTerminatedFinishedAt: ago(time.Second)}),
			},
			wantResized: []string{"p1"},
		},
		{
			name:           "a container that never terminated does not wait",
			recommendation: scalingValWithRequests("r2", "1000m"),
			pods: []*workloadmeta.KubernetesPod{
				podWithContainers("p1", workloadmeta.OrchestratorContainer{Name: "c1", Resources: defaultResources(), ResizePolicy: restartOnResize}),
			},
			wantResized: []string{"p1"},
		},
		{
			name:           "a resize that does not restart the container does not wait",
			recommendation: scalingValWithRequests("r2", "1000m"),
			pods: []*workloadmeta.KubernetesPod{
				podWithContainers("p1", workloadmeta.OrchestratorContainer{Name: "c1", Resources: defaultResources(), ResizePolicy: resizeInPlace, LastTerminatedFinishedAt: ago(time.Second)}),
			},
			wantResized: []string{"p1"},
		},
		{
			name:           "an OOMKilled container does not wait when its memory is raised",
			recommendation: recommendationWithMemory("r2", "1000m", "512Mi"),
			pods: []*workloadmeta.KubernetesPod{
				podWithContainers("p1", workloadmeta.OrchestratorContainer{Name: "c1", Resources: defaultResources(), ResizePolicy: restartOnResize, LastTerminatedFinishedAt: ago(time.Minute), LastTerminatedReason: "OOMKilled"}),
			},
			wantResized: []string{"p1"},
		},
		{
			name:           "an OOMKilled container waits when a resize that started after the kill is in progress",
			recommendation: recommendationWithMemory("r2", "1000m", "512Mi"),
			pods: []*workloadmeta.KubernetesPod{
				withConditions(
					podWithContainers("p1", workloadmeta.OrchestratorContainer{Name: "c1", Resources: defaultResources(), ResizePolicy: restartOnResize, LastTerminatedFinishedAt: ago(time.Minute), LastTerminatedReason: "OOMKilled"}),
					resizeInProgress(ago(10*time.Second))),
			},
			wantResized: nil,
		},
		{
			name:           "an OOMKilled container waits when only its CPU changes",
			recommendation: scalingValWithRequests("r2", "1000m"),
			pods: []*workloadmeta.KubernetesPod{
				podWithContainers("p1", workloadmeta.OrchestratorContainer{Name: "c1", Resources: defaultResources(), ResizePolicy: restartOnResize, LastTerminatedFinishedAt: ago(time.Minute), LastTerminatedReason: "OOMKilled"}),
			},
			wantResized: nil,
		},
		{
			name:           "an OOMKilled container waits when its memory is lowered",
			recommendation: recommendationWithMemory("r2", "1000m", "128Mi"),
			pods: []*workloadmeta.KubernetesPod{
				podWithContainers("p1", workloadmeta.OrchestratorContainer{Name: "c1", Resources: defaultResources(), ResizePolicy: restartOnResize, LastTerminatedFinishedAt: ago(time.Minute), LastTerminatedReason: "OOMKilled"}),
			},
			wantResized: nil,
		},
		{
			name: "an OOMKilled container waits when the memory request is capped to its limit",
			recommendation: &model.VerticalScalingValues{
				ResourcesHash: "r2",
				ContainerResources: []datadoghqcommon.DatadogPodAutoscalerContainerResources{{
					Name:     "c1",
					Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1000m"), corev1.ResourceMemory: resource.MustParse("512Mi")},
				}},
			},
			pods: []*workloadmeta.KubernetesPod{
				podWithContainers("p1", workloadmeta.OrchestratorContainer{
					Name: "c1",
					Resources: workloadmeta.ContainerResources{
						CPURequest:    new(50.0),
						MemoryRequest: new(uint64(256 * 1024 * 1024)),
						MemoryLimit:   new(uint64(256 * 1024 * 1024)),
					},
					ResizePolicy:             restartOnResize,
					LastTerminatedFinishedAt: ago(time.Minute),
					LastTerminatedReason:     "OOMKilled",
				}),
			},
			wantResized: nil,
		},
		{
			name: "a container whose capped request does not change does not make the pod wait",
			recommendation: &model.VerticalScalingValues{
				ResourcesHash: "r2",
				ContainerResources: []datadoghqcommon.DatadogPodAutoscalerContainerResources{
					{Name: "c1", Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1000m")}},
					{Name: "c2", Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1000m")}},
				},
			},
			pods: []*workloadmeta.KubernetesPod{
				podWithContainers("p1",
					workloadmeta.OrchestratorContainer{
						Name:                     "c1",
						Resources:                workloadmeta.ContainerResources{CPURequest: new(50.0), CPULimit: new(50.0)},
						ResizePolicy:             restartOnResize,
						LastTerminatedFinishedAt: ago(time.Minute),
					},
					workloadmeta.OrchestratorContainer{Name: "c2", Resources: workloadmeta.ContainerResources{CPURequest: new(50.0)}, ResizePolicy: restartOnResize},
				),
			},
			wantResized: []string{"p1"},
		},
		{
			name: "an OOMKilled container does not wait when only its memory limit is raised",
			recommendation: &model.VerticalScalingValues{
				ResourcesHash: "r2",
				ContainerResources: []datadoghqcommon.DatadogPodAutoscalerContainerResources{{
					Name:   "c1",
					Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("512Mi")},
				}},
			},
			pods: []*workloadmeta.KubernetesPod{
				podWithContainers("p1", workloadmeta.OrchestratorContainer{Name: "c1", Resources: defaultResources(), ResizePolicy: restartOnResize, LastTerminatedFinishedAt: ago(time.Minute), LastTerminatedReason: "OOMKilled"}),
			},
			wantResized: []string{"p1"},
		},
		{
			// The kernel kills first the containers that request the least memory, so a request is an answer to the kill.
			name: "an OOMKilled container without a memory request does not wait when a request is recommended",
			recommendation: &model.VerticalScalingValues{
				ResourcesHash: "r2",
				ContainerResources: []datadoghqcommon.DatadogPodAutoscalerContainerResources{{
					Name:     "c1",
					Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("128Mi")},
				}},
			},
			pods: []*workloadmeta.KubernetesPod{
				podWithContainers("p1", workloadmeta.OrchestratorContainer{
					Name:                     "c1",
					Resources:                resources(new(50.0), new(50.0), nil, new(uint64(256<<20))),
					ResizePolicy:             restartOnResize,
					LastTerminatedFinishedAt: ago(time.Minute),
					LastTerminatedReason:     "OOMKilled",
				}),
			},
			wantResized: []string{"p1"},
		},
		{
			// A limit that a container did not have is not more memory.
			name: "an OOMKilled container without a memory limit waits when only a limit is recommended",
			recommendation: &model.VerticalScalingValues{
				ResourcesHash: "r2",
				ContainerResources: []datadoghqcommon.DatadogPodAutoscalerContainerResources{{
					Name:   "c1",
					Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("512Mi")},
				}},
			},
			pods: []*workloadmeta.KubernetesPod{
				podWithContainers("p1", workloadmeta.OrchestratorContainer{
					Name:                     "c1",
					Resources:                resources(new(50.0), new(50.0), new(uint64(256<<20)), nil),
					ResizePolicy:             restartOnResize,
					LastTerminatedFinishedAt: ago(time.Minute),
					LastTerminatedReason:     "OOMKilled",
				}),
			},
			wantResized: nil,
		},
		{
			name:           "a pod waits for the container that restarted last",
			recommendation: recommendationForContainers("r2", "c1", "c2"),
			pods: []*workloadmeta.KubernetesPod{
				podWithContainers("p1",
					workloadmeta.OrchestratorContainer{Name: "c1", Resources: defaultResources(), ResizePolicy: restartOnResize, LastTerminatedFinishedAt: ago(10 * time.Minute)},
					workloadmeta.OrchestratorContainer{Name: "c2", Resources: defaultResources(), ResizePolicy: restartOnResize, LastTerminatedFinishedAt: ago(time.Minute)}),
			},
			wantResized: nil,
		},
		{
			name:           "a pod is resized when all its containers restarted long enough ago",
			recommendation: recommendationForContainers("r2", "c1", "c2"),
			pods: []*workloadmeta.KubernetesPod{
				podWithContainers("p1",
					workloadmeta.OrchestratorContainer{Name: "c1", Resources: defaultResources(), ResizePolicy: restartOnResize, LastTerminatedFinishedAt: ago(10 * time.Minute)},
					workloadmeta.OrchestratorContainer{Name: "c2", Resources: defaultResources(), ResizePolicy: restartOnResize, LastTerminatedFinishedAt: ago(10 * time.Minute)}),
			},
			wantResized: []string{"p1"},
		},
		{
			name:           "a container that a resize does not restart does not hold the pod",
			recommendation: recommendationForContainers("r2", "c1", "c2"),
			pods: []*workloadmeta.KubernetesPod{
				podWithContainers("p1",
					workloadmeta.OrchestratorContainer{Name: "c1", Resources: defaultResources(), ResizePolicy: restartOnResize, LastTerminatedFinishedAt: ago(10 * time.Minute)},
					workloadmeta.OrchestratorContainer{Name: "c2", Resources: defaultResources(), ResizePolicy: resizeInPlace, LastTerminatedFinishedAt: ago(time.Minute)}),
			},
			wantResized: []string{"p1"},
		},
		{
			name:           "a sidecar init container that restarted recently holds the pod",
			recommendation: recommendationForContainers("r2", "c1", "c-init"),
			pods: []*workloadmeta.KubernetesPod{
				withInitContainers(
					podWithContainers("p1", workloadmeta.OrchestratorContainer{Name: "c1", Resources: defaultResources(), ResizePolicy: restartOnResize, LastTerminatedFinishedAt: ago(10 * time.Minute)}),
					workloadmeta.OrchestratorContainer{
						Name: "c-init", Resources: defaultResources(), ResizePolicy: restartOnResize, LastTerminatedFinishedAt: ago(time.Minute),
						RestartPolicy: string(corev1.ContainerRestartPolicyAlways),
					}),
			},
			wantResized: nil,
		},
		{
			name:           "an init container that is not a sidecar does not hold the pod",
			recommendation: recommendationForContainers("r2", "c1", "c-init"),
			pods: []*workloadmeta.KubernetesPod{
				withInitContainers(
					podWithContainers("p1", workloadmeta.OrchestratorContainer{Name: "c1", Resources: defaultResources(), ResizePolicy: restartOnResize, LastTerminatedFinishedAt: ago(10 * time.Minute)}),
					workloadmeta.OrchestratorContainer{Name: "c-init", Resources: defaultResources(), ResizePolicy: restartOnResize, LastTerminatedFinishedAt: ago(time.Minute)}),
			},
			wantResized: []string{"p1"},
		},
		{
			name:           "a container that is not in the recommendation does not hold the pod",
			recommendation: recommendationForContainers("r2", "c1"),
			pods: []*workloadmeta.KubernetesPod{
				podWithContainers("p1",
					workloadmeta.OrchestratorContainer{Name: "c1", Resources: defaultResources(), ResizePolicy: restartOnResize, LastTerminatedFinishedAt: ago(10 * time.Minute)},
					workloadmeta.OrchestratorContainer{Name: "c2", Resources: defaultResources(), ResizePolicy: restartOnResize, LastTerminatedFinishedAt: ago(time.Minute)}),
			},
			wantResized: []string{"p1"},
		},
		{
			// The status of the container has not caught up with the resize that restarts it.
			name:           "a pod waits while the resize that restarted its container is in progress",
			recommendation: scalingValWithRequests("r2", "1000m"),
			pods: []*workloadmeta.KubernetesPod{
				withConditions(
					podWithContainers("p1", workloadmeta.OrchestratorContainer{Name: "c1", Resources: defaultResources(), ResizePolicy: restartOnResize, LastTerminatedFinishedAt: ago(10 * time.Minute)}),
					resizeInProgress(ago(10*time.Second))),
			},
			wantResized: nil,
		},
		{
			// The container has no termination to wait for, but a resize is restarting it now.
			name:           "a container that never terminated waits while a resize is in progress",
			recommendation: scalingValWithRequests("r2", "1000m"),
			pods: []*workloadmeta.KubernetesPod{
				withConditions(
					podWithContainers("p1", workloadmeta.OrchestratorContainer{Name: "c1", Resources: defaultResources(), ResizePolicy: restartOnResize}),
					resizeInProgress(ago(10*time.Second))),
			},
			wantResized: nil,
		},
		{
			name:           "the latest of several resizes in progress counts",
			recommendation: scalingValWithRequests("r2", "1000m"),
			pods: []*workloadmeta.KubernetesPod{
				withConditions(
					podWithContainers("p1", workloadmeta.OrchestratorContainer{Name: "c1", Resources: defaultResources(), ResizePolicy: restartOnResize, LastTerminatedFinishedAt: ago(10 * time.Minute)}),
					resizeInProgress(ago(8*time.Minute)), resizeInProgress(ago(10*time.Second))),
			},
			wantResized: nil,
		},
		{
			name:           "a resize that has been in progress for the period does not hold the pod",
			recommendation: scalingValWithRequests("r2", "1000m"),
			pods: []*workloadmeta.KubernetesPod{
				withConditions(
					podWithContainers("p1", workloadmeta.OrchestratorContainer{Name: "c1", Resources: defaultResources(), ResizePolicy: restartOnResize, LastTerminatedFinishedAt: ago(10 * time.Minute)}),
					resizeInProgress(ago(defaultStabilizationPeriod))),
			},
			wantResized: []string{"p1"},
		},
		{
			name:           "a resize that failed does not hold the pod",
			recommendation: scalingValWithRequests("r2", "1000m"),
			pods: []*workloadmeta.KubernetesPod{
				withConditions(
					podWithContainers("p1", workloadmeta.OrchestratorContainer{Name: "c1", Resources: defaultResources(), ResizePolicy: restartOnResize, LastTerminatedFinishedAt: ago(10 * time.Minute)}),
					workloadmeta.KubernetesPodCondition{
						Type: kubePodConditionResizeInProgress, Status: "True", Reason: kubePodConditionResizeInProgressReasonError, LastTransitionTime: ago(10 * time.Second),
					}),
			},
			wantResized: []string{"p1"},
		},
		{
			name:           "a container that was not OOMKilled waits when its memory is raised",
			recommendation: recommendationWithMemory("r2", "1000m", "512Mi"),
			pods: []*workloadmeta.KubernetesPod{
				podWithContainers("p1", workloadmeta.OrchestratorContainer{Name: "c1", Resources: defaultResources(), ResizePolicy: restartOnResize, LastTerminatedFinishedAt: ago(time.Minute)}),
			},
			wantResized: nil,
		},
		{
			name:           "pods that wait do not use up the disruption tolerance",
			recommendation: scalingValWithRequests("r2", "1000m"),
			tolerance:      50,
			pods: []*workloadmeta.KubernetesPod{
				podWithContainers("p1", workloadmeta.OrchestratorContainer{Name: "c1", Resources: defaultResources(), ResizePolicy: restartOnResize, LastTerminatedFinishedAt: ago(time.Minute)}),
				podWithContainers("p2", workloadmeta.OrchestratorContainer{Name: "c1", Resources: defaultResources(), ResizePolicy: restartOnResize, LastTerminatedFinishedAt: ago(time.Minute)}),
				podWithContainers("p3", workloadmeta.OrchestratorContainer{Name: "c1", Resources: defaultResources(), ResizePolicy: restartOnResize, LastTerminatedFinishedAt: ago(10 * time.Minute)}),
				podWithContainers("p4", workloadmeta.OrchestratorContainer{Name: "c1", Resources: defaultResources(), ResizePolicy: restartOnResize, LastTerminatedFinishedAt: ago(10 * time.Minute)}),
			},
			wantResized: []string{"p3", "p4"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if tt.period != "" {
				setInTest(t, stabilizationPeriodSetting, tt.period, "5m")
			}
			tolerance := 100
			if tt.tolerance != 0 {
				tolerance = tt.tolerance
			}
			setInTest(t, toleranceSetting, tolerance, 15)

			f := newVerticalControllerFixture(t, now)
			var resized []string
			f.dynamicClient.PrependReactor("patch", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
				pa := a.(k8stesting.PatchAction)
				if pa.GetSubresource() == "resize" {
					resized = append(resized, pa.GetName())
				}
				return true, &unstructured.Unstructured{}, nil
			})

			result, err := f.runSyncInPlaceMode(t, nil, tt.recommendation, tt.recommendation.ResourcesHash, tt.pods)
			require.NoError(t, err)

			assert.ElementsMatch(t, tt.wantResized, resized)
			// The pods that wait stay to be resized, so the controller comes back for them.
			assert.True(t, result.Requeue)
			assert.Equal(t, inplaceResizeRequeueDelay, result.RequeueAfter)
		})
	}
}

// restartSimulator plays the kubelet for the pods that a controller resizes: when the controller sends a resize,
// it applies the resources of the patch to the pod and restarts the container. All of its containers restart on resize.
// With a lag the restart takes time, as it does for a real container that has to stop: the resize is in progress,
// and the container has its previous termination until it runs again.
// The cluster it simulates advertises the pods/resize subresource: the controller caches whether the API server
// supports it, and asks again through discovery when the cache expires ([inPlaceResizeSupportedCacheTTL]).
type restartSimulator struct {
	f        *verticalControllerFixture
	pods     []*workloadmeta.KubernetesPod
	restarts map[string][]time.Time
	// lag is how long the kubelet takes to restart a container after a resize. Zero restarts the container at once.
	lag       time.Duration
	completes map[string]time.Time
	// queued is the pods that got a resize while another one was in progress: the kubelet actuates it when the first is done.
	queued map[string]bool
	// starts is when the containers actually started, by pod.
	starts map[string][]time.Time
}

func newRestartSimulator(f *verticalControllerFixture, pods ...*workloadmeta.KubernetesPod) *restartSimulator {
	s := &restartSimulator{f: f, pods: pods, restarts: map[string][]time.Time{}, completes: map[string]time.Time{}, queued: map[string]bool{}, starts: map[string][]time.Time{}}
	f.attachK8sClient().Resources = []*metav1.APIResourceList{{
		GroupVersion: "v1",
		APIResources: []metav1.APIResource{{Name: "pods/resize"}},
	}}
	f.dynamicClient.PrependReactor("patch", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
		pa := a.(k8stesting.PatchAction)
		s.apply(pa.GetName(), pa.GetSubresource(), pa.GetPatch())
		return true, &unstructured.Unstructured{}, nil
	})
	return s
}

func (s *restartSimulator) pod(name string) *workloadmeta.KubernetesPod {
	for _, p := range s.pods {
		if p.Name == name {
			return p
		}
	}
	s.f.t.Fatalf("no pod %s", name)
	return nil
}

// apply updates a pod with a patch that the controller sent.
func (s *restartSimulator) apply(name, subresource string, body []byte) {
	p := s.pod(name)
	if subresource != "resize" {
		var patch struct {
			Metadata struct {
				Annotations map[string]string `json:"annotations"`
			} `json:"metadata"`
		}
		require.NoError(s.f.t, json.Unmarshal(body, &patch))
		maps.Copy(p.Annotations, patch.Metadata.Annotations)
		return
	}

	var patch struct {
		Spec struct {
			Containers []struct {
				Name      string                      `json:"name"`
				Resources corev1.ResourceRequirements `json:"resources"`
			} `json:"containers"`
		} `json:"spec"`
	}
	require.NoError(s.f.t, json.Unmarshal(body, &patch))
	now := s.f.clock.Now()
	for _, patched := range patch.Spec.Containers {
		for i := range p.Containers {
			c := &p.Containers[i]
			if c.Name != patched.Name {
				continue
			}
			if q, ok := patched.Resources.Requests[corev1.ResourceCPU]; ok {
				c.Resources.CPURequest = cpuPercent(q)
			}
			if q, ok := patched.Resources.Limits[corev1.ResourceCPU]; ok {
				c.Resources.CPULimit = cpuPercent(q)
			}
			if q, ok := patched.Resources.Requests[corev1.ResourceMemory]; ok {
				c.Resources.MemoryRequest = memoryBytes(q)
			}
			if q, ok := patched.Resources.Limits[corev1.ResourceMemory]; ok {
				c.Resources.MemoryLimit = memoryBytes(q)
			}
			if s.lag == 0 {
				c.LastTerminatedFinishedAt = now
				c.LastTerminatedReason = ""
			}
		}
	}
	if s.lag > 0 {
		if _, inProgress := s.completes[name]; inProgress {
			s.queued[name] = true
		} else {
			p.Conditions = append(p.Conditions, workloadmeta.KubernetesPodCondition{Type: kubePodConditionResizeInProgress, Status: "True", LastTransitionTime: now})
			s.completes[name] = now.Add(s.lag)
		}
	}
	s.restarts[name] = append(s.restarts[name], now)
}

func cpuPercent(q resource.Quantity) *float64 {
	percent := float64(q.MilliValue()) / 10
	return &percent
}

func memoryBytes(q resource.Quantity) *uint64 {
	bytes := uint64(q.Value())
	return &bytes
}

// oomKill restarts the container of a pod, as the kubelet does when the kernel kills it for its memory.
func (s *restartSimulator) oomKill(name string) {
	c := &s.pod(name).Containers[0]
	c.LastTerminatedFinishedAt = s.f.clock.Now()
	c.LastTerminatedReason = "OOMKilled"
}

// complete finishes the restarts that are due: the containers start, and the resizes are no longer in progress.
func (s *restartSimulator) complete() {
	now := s.f.clock.Now()
	for name, at := range s.completes {
		if at.After(now) {
			continue
		}
		p := s.pod(name)
		for i := range p.Containers {
			p.Containers[i].LastTerminatedFinishedAt = at
			p.Containers[i].LastTerminatedReason = ""
		}
		s.starts[name] = append(s.starts[name], at)
		if s.queued[name] {
			// The next resize starts as soon as this one is done.
			s.queued[name] = false
			s.completes[name] = at.Add(s.lag)
			continue
		}
		p.Conditions = slices.DeleteFunc(p.Conditions, func(c workloadmeta.KubernetesPodCondition) bool { return c.Type == kubePodConditionResizeInProgress })
		delete(s.completes, name)
	}
}

// sync runs the controller once for the recommendation.
func (s *restartSimulator) sync(recommendation *model.VerticalScalingValues) {
	s.f.t.Helper()
	s.complete()
	_, err := s.f.runSyncInPlaceMode(s.f.t, nil, recommendation, recommendation.ResourcesHash, s.pods)
	require.NoError(s.f.t, err)
}

// TestSyncInternal_InPlace_RestartingResizesArePaced verifies that a recommendation that changes every minute
// restarts a container once per stabilization period, and not at every change.
func TestSyncInternal_InPlace_RestartingResizesArePaced(t *testing.T) {
	setInTest(t, toleranceSetting, 100, 15)

	now := time.Now()
	f := newVerticalControllerFixture(t, now)
	sim := newRestartSimulator(f, oldPod("p1", now), oldPod("p2", now), oldPod("p3", now))

	// The recommendation changes every minute for an hour. The controller comes back every 30 seconds, as it requeues.
	for i := range 120 {
		minute := i / 2
		sim.sync(scalingValWithRequests(fmt.Sprintf("r%d", minute), fmt.Sprintf("%dm", 600+10*minute)))
		f.clock.Step(inplaceResizeRequeueDelay)
	}

	for _, name := range []string{"p1", "p2", "p3"} {
		restarts := sim.restarts[name]
		require.Len(t, restarts, 12, "pod %s restarts once per period of an hour, not at each of the 60 changes", name)
		for i := 1; i < len(restarts); i++ {
			assert.Equal(t, defaultStabilizationPeriod, restarts[i].Sub(restarts[i-1]), "pod %s", name)
		}
	}
}

// TestSyncInternal_InPlace_RestartingResizesTheFirstOneDoesNotWait verifies that a container that never terminated is
// restarted by the first resize at once, however young it is, and that the resizes that follow wait for the period.
func TestSyncInternal_InPlace_RestartingResizesTheFirstOneDoesNotWait(t *testing.T) {
	setInTest(t, toleranceSetting, 100, 15)

	now := time.Now()
	f := newVerticalControllerFixture(t, now)
	sim := newRestartSimulator(f, podWithContainers("p1", workloadmeta.OrchestratorContainer{Name: "c1", Resources: defaultResources(), ResizePolicy: restartOnResize}))

	sim.sync(scalingValWithRequests("r1", "1000m"))
	require.Len(t, sim.restarts["p1"], 1, "the first resize restarts the container at once")

	f.clock.Step(time.Minute)
	sim.sync(scalingValWithRequests("r2", "1500m"))
	require.Len(t, sim.restarts["p1"], 1, "the next one waits for the period after the restart")

	f.clock.Step(defaultStabilizationPeriod - time.Minute)
	sim.sync(scalingValWithRequests("r2", "1500m"))
	require.Len(t, sim.restarts["p1"], 2)
	assert.Equal(t, defaultStabilizationPeriod, sim.restarts["p1"][1].Sub(sim.restarts["p1"][0]))
}

// TestSyncInternal_InPlace_RestartingResizesAnOOMKilledContainerDoesNotWait verifies that a container that was OOMKilled
// is resized for more memory right after a restart, and that it waits again for the resizes that follow.
func TestSyncInternal_InPlace_RestartingResizesAnOOMKilledContainerDoesNotWait(t *testing.T) {
	setInTest(t, toleranceSetting, 100, 15)

	now := time.Now()
	f := newVerticalControllerFixture(t, now)
	sim := newRestartSimulator(f, oldPod("p1", now))

	sim.sync(scalingValWithRequests("r1", "1000m"))
	require.Len(t, sim.restarts["p1"], 1)

	// The container is OOMKilled, and a minute later the recommendation raises its memory.
	sim.oomKill("p1")
	f.clock.Step(time.Minute)
	sim.sync(recommendationWithMemory("r2", "1000m", "512Mi"))
	require.Len(t, sim.restarts["p1"], 2, "the memory is raised without waiting for the period")

	// The resize answered the OOM kill, so the next one waits for the period since the restart that it caused.
	f.clock.Step(time.Minute)
	sim.sync(recommendationWithMemory("r3", "1500m", "512Mi"))
	require.Len(t, sim.restarts["p1"], 2, "a resize that follows waits")

	f.clock.Step(defaultStabilizationPeriod - time.Minute)
	sim.sync(recommendationWithMemory("r3", "1500m", "512Mi"))
	require.Len(t, sim.restarts["p1"], 3)
	assert.Equal(t, defaultStabilizationPeriod, sim.restarts["p1"][2].Sub(sim.restarts["p1"][1]))
}

// TestSyncInternal_InPlace_RestartingResizesWaitForTheKubeletToRestart verifies that a recommendation that comes while the
// kubelet restarts a container for the previous resize does not restart it again. The status of the container has its
// previous termination until the new one runs, and the kubelet does the second resize as soon as it is done with the first.
func TestSyncInternal_InPlace_RestartingResizesWaitForTheKubeletToRestart(t *testing.T) {
	setInTest(t, toleranceSetting, 100, 15)

	now := time.Now()
	f := newVerticalControllerFixture(t, now)
	sim := newRestartSimulator(f, oldPod("p1", now))
	// The kubelet needs 40 seconds to stop the container and to start it, and the recommendation changes each 30 seconds.
	sim.lag = 40 * time.Second

	for i := range 120 {
		sim.sync(scalingValWithRequests(fmt.Sprintf("r%d", i), fmt.Sprintf("%dm", 600+i)))
		f.clock.Step(inplaceResizeRequeueDelay)
	}

	starts := sim.starts["p1"]
	require.GreaterOrEqual(t, len(starts), 8, "the container still gets the recommendations")
	for i := 1; i < len(starts); i++ {
		assert.GreaterOrEqual(t, starts[i].Sub(starts[i-1]), defaultStabilizationPeriod, "start %d of the container", i)
	}
}

// TestSyncInternal_InPlace_SummaryEventCountsDeferredResizes verifies that the summary event of a sync, which an eviction
// causes, says how many resizes the stabilization period deferred.
func TestSyncInternal_InPlace_SummaryEventCountsDeferredResizes(t *testing.T) {
	for _, tt := range []struct {
		name   string
		period string
		want   string
	}{
		{name: "a resize that waits is counted", want: "1 deferred to respect the disruption stabilization period"},
		{name: "no resize waits when the period is zero", period: "0"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if tt.period != "" {
				setInTest(t, stabilizationPeriodSetting, tt.period, "5m")
			}
			setInTest(t, toleranceSetting, 100, 15)

			now := time.Now()
			f := newVerticalControllerFixture(t, now)
			interceptEvictions(f.attachK8sClient())

			pods := []*workloadmeta.KubernetesPod{
				// The resize of this pod failed: the controller evicts it, which makes the event.
				podWithResizeCondition("p1", "r2", kubernetes.ReplicaSetKind, "rs1", kubePodConditionResizeInProgress, kubePodConditionResizeInProgressReasonError),
				// The container of this pod terminated a minute ago, so the resize that restarts it waits.
				podWithContainers("p2", workloadmeta.OrchestratorContainer{Name: "c1", Resources: defaultResources(), ResizePolicy: restartOnResize, LastTerminatedFinishedAt: now.Add(-time.Minute)}),
			}
			recommendation := scalingValWithRequests("r2", "1000m")
			_, err := f.runSyncInPlaceMode(t, nil, recommendation, recommendation.ResourcesHash, pods)
			require.NoError(t, err)

			recorder := f.controller.eventRecorder.(*record.FakeRecorder)
			var summary string
			for len(recorder.Events) > 0 {
				if event := <-recorder.Events; strings.Contains(event, "In-place resize:") {
					summary = event
				}
			}
			require.NotEmpty(t, summary, "the eviction makes a summary event")
			assert.Contains(t, summary, "1 evicted")
			if tt.want == "" {
				assert.NotContains(t, summary, "stabilization period")
			} else {
				assert.Contains(t, summary, tt.want)
			}
		})
	}
}

// TestSyncInternal_InPlace_DeferredResizesAreOneThrottleCount verifies that the resizes that the stabilization period defers
// and those that the disruption tolerance defers are in the same count, the one of the metric disruption_throttled.
func TestSyncInternal_InPlace_DeferredResizesAreOneThrottleCount(t *testing.T) {
	// A tolerance of 25% of 4 pods lets one disruptive resize through.
	setInTest(t, toleranceSetting, 25, 15)
	pkgconfigsetup.Datadog().SetInTest("autoscaling.workload.in_place_vertical_scaling.enabled", true)
	t.Cleanup(func() {
		pkgconfigsetup.Datadog().SetInTest("autoscaling.workload.in_place_vertical_scaling.enabled", false)
	})

	now := time.Now()
	f := newVerticalControllerFixture(t, now)
	var resized int
	f.dynamicClient.PrependReactor("patch", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if a.(k8stesting.PatchAction).GetSubresource() == "resize" {
			resized++
		}
		return true, &unstructured.Unstructured{}, nil
	})
	recommendation := scalingValWithRequests("r2", "1000m")
	ai := buildInPlacePAI("default", "ai", recommendation, datadoghqcommon.DatadogPodAutoscalerAutoUpdateStrategy)
	pods := []*workloadmeta.KubernetesPod{
		// The containers of these two pods terminated a minute ago: the stabilization period defers them.
		podWithContainers("p1", workloadmeta.OrchestratorContainer{Name: "c1", Resources: defaultResources(), ResizePolicy: restartOnResize, LastTerminatedFinishedAt: now.Add(-time.Minute)}),
		podWithContainers("p2", workloadmeta.OrchestratorContainer{Name: "c1", Resources: defaultResources(), ResizePolicy: restartOnResize, LastTerminatedFinishedAt: now.Add(-time.Minute)}),
		// These two have run long enough, and the tolerance lets one of them through: it defers the other.
		oldPod("p3", now),
		oldPod("p4", now),
	}

	_, err := f.controller.syncInternal(context.Background(), &datadoghq.DatadogPodAutoscaler{ObjectMeta: metav1.ObjectMeta{Name: "ai", Namespace: "default"}},
		&ai, NamespacedPodOwner{Namespace: "default", Kind: kubernetes.DeploymentKind, Name: "target"},
		schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: kubernetes.DeploymentKind}, recommendation.ResourcesHash,
		pods, map[string]int32{}, map[string]int32{}, buildPodsByResizeStatus(pods, recommendation.ResourcesHash))
	require.NoError(t, err)

	// The count is what was wanted and was not done, measured by the resizes that the controller sent.
	assert.Equal(t, 1, resized, "the tolerance lets one pod through")
	assert.EqualValues(t, len(pods)-resized, ai.InPlaceDisruptionThrottledCount(), "pods that needed a disruptive resize and did not get it")
	assert.EqualValues(t, 3, ai.InPlaceDisruptionThrottledCount(), "two pods deferred by the stabilization period and one by the tolerance")
}
