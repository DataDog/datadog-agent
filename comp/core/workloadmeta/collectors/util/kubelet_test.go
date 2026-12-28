// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubelet

package util

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/DataDog/datadog-agent/comp/core"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	workloadmetafxmock "github.com/DataDog/datadog-agent/comp/core/workloadmeta/fx-mock"
	workloadmetamock "github.com/DataDog/datadog-agent/comp/core/workloadmeta/mock"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/kubelet"
	"github.com/DataDog/datadog-agent/pkg/util/pointer"
)

func TestParseKubeletPods_OwnerAPIGroup(t *testing.T) {
	store := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
		core.MockBundle(),
		workloadmetafxmock.MockModule(workloadmeta.NewParams()),
	))
	for _, tt := range []struct {
		apiVersion string
		wantGroup  string
	}{
		{apiVersion: "kubeai.org/v1", wantGroup: "kubeai.org"},
		{apiVersion: "apps/v1", wantGroup: "apps"},
		{apiVersion: "v1"},
		{apiVersion: ""},
		{apiVersion: "kubeai.org/v1/invalid"},
	} {
		t.Run(tt.apiVersion, func(t *testing.T) {
			var pod kubelet.Pod
			require.NoError(t, json.Unmarshal([]byte(fmt.Sprintf(`{
				"metadata": {
					"name": "model-pod", "namespace": "inference", "uid": "pod-uid",
					"ownerReferences": [{"apiVersion": %q, "kind": "Model", "name": "my-model", "uid": "model-uid", "controller": true}]
				}
			}`, tt.apiVersion)), &pod))

			events := ParseKubeletPods([]*kubelet.Pod{&pod}, false, store)
			require.Len(t, events, 1)
			entity, ok := events[0].Entity.(*workloadmeta.KubernetesPod)
			require.True(t, ok)
			assert.Equal(t, []workloadmeta.KubernetesPodOwner{{
				Kind: "Model", Name: "my-model", ID: "model-uid", Group: tt.wantGroup, Controller: pointer.Ptr(true),
			}}, entity.Owners)
		})
	}
}

// TestParseKubeletPods_ImageFromContainerSpec tests that the image from the container spec is used
func TestParseKubeletPods_ImageFromContainerSpec(t *testing.T) {
	// The container spec image should be used because it preserves the tag even when a digest is specified
	pod := &kubelet.Pod{
		Metadata: kubelet.PodMetadata{
			Name:      "test-pod",
			Namespace: "default",
			UID:       "test-uid-123",
		},
		Spec: kubelet.Spec{
			Containers: []kubelet.ContainerSpec{
				{
					Name: "test-container",
					// Spec has tag + digest
					Image: "nginx:1.23.0@sha256:5bef08742407efd622d243692b79ba0055383bbce12900324f75e56f589aedb0",
				},
			},
		},
		Status: kubelet.Status{
			Containers: []kubelet.ContainerStatus{
				{
					Name: "test-container",
					ID:   "containerd://abc123",
					// Status may not have the tag (only digest)
					Image:   "nginx@sha256:5bef08742407efd622d243692b79ba0055383bbce12900324f75e56f589aedb0",
					ImageID: "docker-pullable://nginx@sha256:5bef08742407efd622d243692b79ba0055383bbce12900324f75e56f589aedb0",
				},
			},
		},
	}

	mockStore := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
		core.MockBundle(),
		workloadmetafxmock.MockModule(workloadmeta.NewParams()),
	))
	events := ParseKubeletPods([]*kubelet.Pod{pod}, false, mockStore)

	// Find the container event
	var containerEvent *workloadmeta.CollectorEvent
	for i := range events {
		if events[i].Entity.GetID().Kind == workloadmeta.KindContainer {
			containerEvent = &events[i]
			break
		}
	}

	require.NotNil(t, containerEvent)
	container := containerEvent.Entity.(*workloadmeta.Container)

	// The image should come from the spec, which has the tag
	assert.Equal(t, "nginx:1.23.0@sha256:5bef08742407efd622d243692b79ba0055383bbce12900324f75e56f589aedb0", container.Image.RawName)
	assert.Equal(t, "nginx", container.Image.Name)
	assert.Equal(t, "1.23.0", container.Image.Tag, "tag should be preserved from spec")
	assert.Equal(t, "nginx", container.Image.ShortName)
}

// TestParseKubeletPods_InitContainerWithoutStatus checks that an init container
// present in the spec but without a runtime status yet stays in the pod entity.
func TestParseKubeletPods_InitContainerWithoutStatus(t *testing.T) {
	pod := &kubelet.Pod{
		Metadata: kubelet.PodMetadata{Name: "test-pod", Namespace: "default", UID: "test-uid-init"},
		Spec: kubelet.Spec{
			InitContainers: []kubelet.ContainerSpec{
				{Name: "init-fabric-proxy", Image: "init:1"},
				{Name: "fabric-proxy", Image: "proxy:1"},
			},
			Containers: []kubelet.ContainerSpec{{Name: "app", Image: "app:1"}},
		},
		Status: kubelet.Status{
			// Only the first init container has been created by the runtime.
			InitContainers: []kubelet.ContainerStatus{
				{Name: "init-fabric-proxy", ID: "containerd://init1", Image: "init:1"},
				{Name: "fabric-proxy", Image: "proxy:1"},
			},
			Containers: []kubelet.ContainerStatus{{Name: "app", Image: "app:1"}},
		},
	}

	mockStore := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
		core.MockBundle(),
		workloadmetafxmock.MockModule(workloadmeta.NewParams()),
	))
	events := ParseKubeletPods([]*kubelet.Pod{pod}, false, mockStore)

	var wmPod *workloadmeta.KubernetesPod
	for i := range events {
		if p, ok := events[i].Entity.(*workloadmeta.KubernetesPod); ok {
			wmPod = p
		}
	}
	require.NotNil(t, wmPod)

	names := []string{}
	for _, c := range wmPod.InitContainers {
		names = append(names, c.Name)
	}
	require.Equal(t, []string{"init-fabric-proxy", "fabric-proxy"}, names, "init containers keep spec order, including the one without status")
	assert.Equal(t, "init1", wmPod.InitContainers[0].ID)
	assert.Empty(t, wmPod.InitContainers[1].ID)
}

// TestParseKubeletPods_ContainerStateTimestamps covers StartedAt/FinishedAt reported
// as-is and CreatedAt left zero, since the kubelet API reports no creation time.
func TestParseKubeletPods_ContainerStateTimestamps(t *testing.T) {
	startedAt := time.Unix(1700000000, 0).UTC()
	finishedAt := time.Unix(1700000100, 0).UTC()

	pod := &kubelet.Pod{
		Metadata: kubelet.PodMetadata{
			Name:      "test-pod",
			Namespace: "default",
			UID:       "test-uid-timestamps",
		},
		Spec: kubelet.Spec{
			Containers: []kubelet.ContainerSpec{
				{Name: "running-container", Image: "nginx:1.23.0"},
				{Name: "terminated-container", Image: "busybox:latest"},
			},
		},
		Status: kubelet.Status{
			Containers: []kubelet.ContainerStatus{
				{
					Name:    "running-container",
					ID:      "containerd://running123",
					Image:   "nginx:1.23.0",
					ImageID: "nginx@sha256:abc123",
					State: kubelet.ContainerState{
						Running: &kubelet.ContainerStateRunning{StartedAt: startedAt},
					},
				},
				{
					Name:    "terminated-container",
					ID:      "containerd://terminated456",
					Image:   "busybox:latest",
					ImageID: "busybox@sha256:def456",
					State: kubelet.ContainerState{
						Terminated: &kubelet.ContainerStateTerminated{
							StartedAt:  startedAt,
							FinishedAt: finishedAt,
						},
					},
				},
			},
		},
	}

	mockStore := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
		core.MockBundle(),
		workloadmetafxmock.MockModule(workloadmeta.NewParams()),
	))
	events := ParseKubeletPods([]*kubelet.Pod{pod}, false, mockStore)

	states := make(map[string]workloadmeta.ContainerState)
	for _, ev := range events {
		if c, ok := ev.Entity.(*workloadmeta.Container); ok {
			states[c.Name] = c.State
		}
	}
	require.Len(t, states, 2)

	running := states["running-container"]
	assert.True(t, running.Running)
	assert.Equal(t, workloadmeta.ContainerStatusRunning, running.Status)
	assert.Equal(t, startedAt, running.StartedAt, "StartedAt should be reported as-is")
	assert.True(t, running.CreatedAt.IsZero(), "CreatedAt should stay zero, the kubelet does not report it")

	terminated := states["terminated-container"]
	assert.False(t, terminated.Running)
	assert.Equal(t, workloadmeta.ContainerStatusStopped, terminated.Status)
	assert.Equal(t, startedAt, terminated.StartedAt, "StartedAt should be reported as-is")
	assert.Equal(t, finishedAt, terminated.FinishedAt, "FinishedAt should be reported as-is")
	assert.True(t, terminated.CreatedAt.IsZero(), "CreatedAt should stay zero, the kubelet does not report it")
}

// TestParseKubeletPods_ImageID checks that a docker-pullable:// image ID loses
// its prefix and the tag of its repo digest, and other image IDs stay as given.
func TestParseKubeletPods_ImageID(t *testing.T) {
	const digest = "sha256:5bef08742407efd622d243692b79ba0055383bbce12900324f75e56f589aedb0"
	for _, tc := range []struct {
		name    string
		imageID string
		want    string
	}{
		{name: "repo digest", imageID: "docker-pullable://nginx@" + digest, want: "nginx@" + digest},
		{name: "tag and digest", imageID: "docker-pullable://nginx:1.23.0@" + digest, want: "nginx@" + digest},
		{name: "registry port, tag and digest", imageID: "docker-pullable://registry.local:5000/nginx:1.23.0@" + digest, want: "registry.local:5000/nginx@" + digest},
		{name: "image ID", imageID: digest, want: digest},
		{name: "containerd tag and digest", imageID: "docker.io/library/nginx:1.23.0@" + digest, want: "docker.io/library/nginx:1.23.0@" + digest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pod := &kubelet.Pod{
				Metadata: kubelet.PodMetadata{
					Name:      "test-pod",
					Namespace: "default",
					UID:       "test-uid-123",
				},
				Spec: kubelet.Spec{
					Containers: []kubelet.ContainerSpec{{Name: "test-container", Image: "nginx:1.23.0"}},
				},
				Status: kubelet.Status{
					Containers: []kubelet.ContainerStatus{{
						Name:    "test-container",
						ID:      "docker://abc123",
						Image:   "nginx:1.23.0",
						ImageID: tc.imageID,
					}},
				},
			}

			mockStore := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
				core.MockBundle(),
				workloadmetafxmock.MockModule(workloadmeta.NewParams()),
			))
			var container *workloadmeta.Container
			var kubePod *workloadmeta.KubernetesPod
			for _, event := range ParseKubeletPods([]*kubelet.Pod{pod}, false, mockStore) {
				switch e := event.Entity.(type) {
				case *workloadmeta.Container:
					container = e
				case *workloadmeta.KubernetesPod:
					kubePod = e
				}
			}
			require.NotNil(t, container)
			assert.Equal(t, tc.want, container.Image.ID)
			require.NotNil(t, kubePod)
			require.Len(t, kubePod.Containers, 1)
			assert.Equal(t, tc.want, kubePod.Containers[0].Image.ID)
			assert.Equal(t, "nginx", container.Image.Name)
			assert.Equal(t, "1.23.0", container.Image.Tag)
		})
	}
}

// TestParseKubeletPods_StatusImageID checks that a container named by its status
// alone takes the tagless image ID, and the name and tag of the reported image,
// latest by default.
func TestParseKubeletPods_StatusImageID(t *testing.T) {
	const digest = "sha256:5bef08742407efd622d243692b79ba0055383bbce12900324f75e56f589aedb0"
	const configDigest = "sha256:3333333333333333333333333333333333333333333333333333333333333333"
	for _, tc := range []struct {
		name        string
		statusImage string
		imageID     string
		wantID      string
		wantName    string
		wantTag     string
	}{
		{name: "pinned tag", statusImage: "nginx:1.23.0", imageID: "docker-pullable://nginx:1.23.0@" + digest, wantID: "nginx@" + digest, wantName: "nginx", wantTag: "1.23.0"},
		{name: "pinned tag, status by ID", statusImage: digest, imageID: "docker-pullable://nginx:1.23.0@" + digest, wantID: "nginx@" + digest, wantName: "nginx", wantTag: "1.23.0"},
		{name: "containerd repo digest, status by ID", statusImage: configDigest, imageID: "docker.io/library/nginx@" + digest, wantID: "docker.io/library/nginx@" + digest, wantName: "docker.io/library/nginx", wantTag: "latest"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pod := &kubelet.Pod{
				Metadata: kubelet.PodMetadata{Name: "test-pod", Namespace: "default", UID: "test-uid-123"},
				Status: kubelet.Status{
					Containers: []kubelet.ContainerStatus{{
						Name:    "test-container",
						ID:      "docker://abc123",
						Image:   tc.statusImage,
						ImageID: tc.imageID,
					}},
				},
			}

			mockStore := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
				core.MockBundle(),
				workloadmetafxmock.MockModule(workloadmeta.NewParams()),
			))
			var container *workloadmeta.Container
			for _, event := range ParseKubeletPods([]*kubelet.Pod{pod}, false, mockStore) {
				if c, ok := event.Entity.(*workloadmeta.Container); ok {
					container = c
				}
			}
			require.NotNil(t, container)
			assert.Equal(t, tc.wantID, container.Image.ID)
			assert.Equal(t, tc.wantName, container.Image.Name)
			assert.Equal(t, tc.wantTag, container.Image.Tag)
		})
	}
}

// TestParseKubeletPods_NamespaceMetadataFromCache tests that namespace labels and annotations
// are applied to pods from cached namespace metadata entities
func TestParseKubeletPods_NamespaceMetadataFromCache(t *testing.T) {
	mockStore := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
		core.MockBundle(),
		workloadmetafxmock.MockModule(workloadmeta.NewParams()),
	))

	// Create namespace metadata entity with labels and annotations
	namespaceLabels := map[string]string{
		"team":        "container-platform",
		"environment": "production",
	}
	namespaceAnnotations := map[string]string{
		"owner":       "team-container-platform@example.com",
		"cost-center": "engineering",
	}

	nsEntityID := GenerateKubeMetadataEntityID("", "namespaces", "", "test-namespace")
	nsEntity := &workloadmeta.KubernetesMetadata{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindKubernetesMetadata,
			ID:   string(nsEntityID),
		},
		EntityMeta: workloadmeta.EntityMeta{
			Name:        "test-namespace",
			Namespace:   "test-namespace",
			Labels:      namespaceLabels,
			Annotations: namespaceAnnotations,
		},
		GVR: &schema.GroupVersionResource{
			Group:    "",
			Version:  "v1",
			Resource: "namespaces",
		},
	}
	mockStore.Set(nsEntity)

	// Create a pod in the namespace
	podLabels := map[string]string{
		"app": "web-server",
	}
	podAnnotations := map[string]string{
		"version": "1.0.0",
	}
	pod := &kubelet.Pod{
		Metadata: kubelet.PodMetadata{
			Name:        "test-pod",
			Namespace:   "test-namespace",
			UID:         "test-pod-uid-456",
			Labels:      podLabels,
			Annotations: podAnnotations,
		},
		Spec: kubelet.Spec{
			Containers: []kubelet.ContainerSpec{
				{
					Name:  "test-container",
					Image: "nginx:1.23.0",
				},
			},
		},
		Status: kubelet.Status{
			Containers: []kubelet.ContainerStatus{
				{
					Name:    "test-container",
					ID:      "containerd://xyz789",
					Image:   "nginx:1.23.0",
					ImageID: "nginx@sha256:abc123",
				},
			},
		},
	}

	// Parse pods with the mock store
	events := ParseKubeletPods([]*kubelet.Pod{pod}, false, mockStore)
	var podEvent *workloadmeta.CollectorEvent
	for i := range events {
		if events[i].Entity.GetID().Kind == workloadmeta.KindKubernetesPod {
			podEvent = &events[i]
			break
		}
	}

	require.NotNil(t, podEvent, "pod event should be created")
	kubePod := podEvent.Entity.(*workloadmeta.KubernetesPod)

	// Assert that namespace labels/annotations were applied from cache
	assert.Equal(t, namespaceLabels, kubePod.NamespaceLabels, "namespace labels should be applied from cached metadata")
	assert.Equal(t, namespaceAnnotations, kubePod.NamespaceAnnotations, "namespace annotations should be applied from cached metadata")

	// Assert that pod's own labels and annotations are still present
	assert.Equal(t, podLabels, kubePod.Labels)
	assert.Equal(t, podAnnotations, kubePod.Annotations)
}

// TestExtractResources_InPlaceResize covers merging pod spec resources with
// the live values reported by the kubelet for in-place vertical scaling.
func TestExtractResources_InPlaceResize(t *testing.T) {
	tests := []struct {
		name          string
		spec          *kubelet.ContainerSpec
		status        *kubelet.ContainerStatus
		wantCPUReq    *float64
		wantCPULimit  *float64
		wantMemReq    *uint64
		wantMemLimit  *uint64
		wantRawReqs   map[string]string
		wantRawLimits map[string]string
	}{
		{
			name: "status.resources overrides spec (resized down)",
			spec: &kubelet.ContainerSpec{
				Name: "c",
				Resources: &kubelet.ResourcesSpec{
					Requests: kubelet.ResourceList{
						kubelet.ResourceCPU:              resource.MustParse("500m"),
						kubelet.ResourceMemory:           resource.MustParse("1Gi"),
						kubelet.ResourceGenericNvidiaGPU: resource.MustParse("1"),
					},
					Limits: kubelet.ResourceList{
						kubelet.ResourceCPU:    resource.MustParse("500m"),
						kubelet.ResourceMemory: resource.MustParse("1Gi"),
					},
				},
			},
			status: &kubelet.ContainerStatus{
				Name: "c",
				Resources: &kubelet.ResourcesSpec{
					Requests: kubelet.ResourceList{
						kubelet.ResourceCPU:    resource.MustParse("200m"),
						kubelet.ResourceMemory: resource.MustParse("512Mi"),
					},
					Limits: kubelet.ResourceList{
						kubelet.ResourceCPU:    resource.MustParse("200m"),
						kubelet.ResourceMemory: resource.MustParse("512Mi"),
					},
				},
			},
			wantCPUReq:   pointer.Ptr(20.0),
			wantCPULimit: pointer.Ptr(20.0),
			wantMemReq:   pointer.Ptr(uint64(512 * 1024 * 1024)),
			wantMemLimit: pointer.Ptr(uint64(512 * 1024 * 1024)),
			wantRawReqs: map[string]string{
				"cpu":            "200m",
				"memory":         "512Mi",
				"nvidia.com/gpu": "1",
			},
			wantRawLimits: map[string]string{
				"cpu":    "200m",
				"memory": "512Mi",
			},
		},
		{
			name: "legacy cluster (no status resources) falls back to spec",
			spec: &kubelet.ContainerSpec{
				Name: "c",
				Resources: &kubelet.ResourcesSpec{
					Requests: kubelet.ResourceList{
						kubelet.ResourceCPU:    resource.MustParse("100m"),
						kubelet.ResourceMemory: resource.MustParse("256Mi"),
					},
					Limits: kubelet.ResourceList{
						kubelet.ResourceCPU:    resource.MustParse("200m"),
						kubelet.ResourceMemory: resource.MustParse("512Mi"),
					},
				},
			},
			status:       &kubelet.ContainerStatus{Name: "c"},
			wantCPUReq:   pointer.Ptr(10.0),
			wantCPULimit: pointer.Ptr(20.0),
			wantMemReq:   pointer.Ptr(uint64(256 * 1024 * 1024)),
			wantMemLimit: pointer.Ptr(uint64(512 * 1024 * 1024)),
			wantRawReqs: map[string]string{
				"cpu":    "100m",
				"memory": "256Mi",
			},
			wantRawLimits: map[string]string{
				"cpu":    "200m",
				"memory": "512Mi",
			},
		},
		{
			name: "status.resources with partial keys falls through to spec for missing keys",
			spec: &kubelet.ContainerSpec{
				Name: "c",
				Resources: &kubelet.ResourcesSpec{
					Requests: kubelet.ResourceList{
						kubelet.ResourceCPU:              resource.MustParse("500m"),
						kubelet.ResourceMemory:           resource.MustParse("1Gi"),
						kubelet.ResourceEphemeralStorage: resource.MustParse("500Mi"),
					},
					Limits: kubelet.ResourceList{
						kubelet.ResourceCPU:    resource.MustParse("500m"),
						kubelet.ResourceMemory: resource.MustParse("1Gi"),
					},
				},
			},
			status: &kubelet.ContainerStatus{
				Name: "c",
				Resources: &kubelet.ResourcesSpec{
					Requests: kubelet.ResourceList{
						kubelet.ResourceCPU: resource.MustParse("300m"),
					},
				},
			},
			wantCPUReq:   pointer.Ptr(30.0),
			wantCPULimit: pointer.Ptr(50.0),
			wantMemReq:   pointer.Ptr(uint64(1024 * 1024 * 1024)),
			wantMemLimit: pointer.Ptr(uint64(1024 * 1024 * 1024)),
			wantRawReqs: map[string]string{
				"cpu":               "300m",
				"memory":            "1Gi",
				"ephemeral-storage": "500Mi",
			},
			wantRawLimits: map[string]string{
				"cpu":    "500m",
				"memory": "1Gi",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := extractResources(tc.spec, tc.status)

			if tc.wantCPUReq != nil {
				require.NotNil(t, got.CPURequest)
				assert.InDelta(t, *tc.wantCPUReq, *got.CPURequest, 0.001)
			}
			if tc.wantCPULimit != nil {
				require.NotNil(t, got.CPULimit)
				assert.InDelta(t, *tc.wantCPULimit, *got.CPULimit, 0.001)
			}
			if tc.wantMemReq != nil {
				require.NotNil(t, got.MemoryRequest)
				assert.Equal(t, *tc.wantMemReq, *got.MemoryRequest)
			}
			if tc.wantMemLimit != nil {
				require.NotNil(t, got.MemoryLimit)
				assert.Equal(t, *tc.wantMemLimit, *got.MemoryLimit)
			}
			assert.Equal(t, tc.wantRawReqs, got.RawRequests)
			assert.Equal(t, tc.wantRawLimits, got.RawLimits)
		})
	}
}

func TestExtractEnvFromSpec_BoundsSelfReferencingExpansion(t *testing.T) {
	envSpec := []kubelet.EnvVar{
		{Name: "DD_SERVICE", Value: "svc"},
		{Name: "DD_ENV", Value: "AAAAAAAA"},
	}
	// Each duplicate doubles DD_ENV; 30 doublings would reach 8 GiB unbounded.
	for range 30 {
		envSpec = append(envSpec, kubelet.EnvVar{Name: "DD_ENV", Value: "$(DD_ENV)$(DD_ENV)"})
	}
	envSpec = append(envSpec, kubelet.EnvVar{Name: "DD_VERSION", Value: "$(DD_SERVICE)-1"})

	env := extractEnvFromSpec(envSpec)

	assert.NotContains(t, env, "DD_ENV")
	assert.Equal(t, map[string]string{"DD_SERVICE": "svc", "DD_VERSION": "svc-1"}, env)
}
