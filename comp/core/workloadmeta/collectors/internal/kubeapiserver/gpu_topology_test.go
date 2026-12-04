// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver && test

package kubeapiserver

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	fakediscovery "k8s.io/client-go/discovery/fake"
	fakedynamic "k8s.io/client-go/dynamic/fake"
	fakeclientset "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/DataDog/datadog-agent/comp/core/config"
	kubernetesresourceparsers "github.com/DataDog/datadog-agent/comp/core/workloadmeta/collectors/util/kubernetes_resource_parsers"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/gputopologygate"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	pkgconfigmodel "github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/config/structure"
)

func TestShouldHaveGPUTopologyData(t *testing.T) {
	tests := []struct {
		name         string
		cfg          map[string]interface{}
		expectedData bool
	}{
		{
			name: "disabled by default",
			cfg:  map[string]interface{}{},
		},
		{
			name: "needs Kueue",
			cfg: map[string]interface{}{
				"gpu_topology.enabled": true,
			},
		},
		{
			name: "with Kueue",
			cfg: map[string]interface{}{
				"gpu_topology.enabled":        true,
				"cluster_agent.kueue.enabled": true,
			},
			expectedData: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cfg := config.NewMockWithOverrides(t, test.cfg)
			assert.Equal(t, test.expectedData, shouldHaveGPUTopologyData(cfg))
			if test.expectedData {
				// Kueue already needs every pod at startup
				assert.True(t, podsRequiredAtStartup(cfg))
			}
		})
	}
}

func TestKueueGVRsToCollect(t *testing.T) {
	flavorGVR := schema.GroupVersionResource{Group: "kueue.x-k8s.io", Version: "v1beta2", Resource: "resourceflavors"}
	topologyGVR := schema.GroupVersionResource{Group: "kueue.x-k8s.io", Version: "v1alpha1", Resource: "topologies"}

	newDiscovery := func(resources ...*metav1.APIResourceList) *fakediscovery.FakeDiscovery {
		discoveryClient := fakeclientset.NewSimpleClientset().Discovery().(*fakediscovery.FakeDiscovery)
		discoveryClient.Resources = resources
		return discoveryClient
	}
	newDynamicClient := func() *fakedynamic.FakeDynamicClient {
		return fakedynamic.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
			flavorGVR:   "ResourceFlavorList",
			topologyGVR: "TopologyList",
		})
	}
	groupResources := []schema.GroupResource{kueueResourceFlavorGroupResource, kueueTopologyGroupResource}

	t.Run("served versions are used", func(t *testing.T) {
		// Older Kueue releases serve Topologies only on v1alpha1
		discoveryClient := newDiscovery(
			&metav1.APIResourceList{GroupVersion: "kueue.x-k8s.io/v1beta2", APIResources: []metav1.APIResource{{Name: "resourceflavors"}}},
			&metav1.APIResourceList{GroupVersion: "kueue.x-k8s.io/v1alpha1", APIResources: []metav1.APIResource{{Name: "topologies"}}},
		)

		gvrs := kueueGVRsToCollect(context.Background(), discoveryClient, newDynamicClient(), groupResources)
		assert.Equal(t, []schema.GroupVersionResource{flavorGVR, topologyGVR}, gvrs)
	})

	t.Run("missing Topology CRD", func(t *testing.T) {
		discoveryClient := newDiscovery(
			&metav1.APIResourceList{GroupVersion: "kueue.x-k8s.io/v1beta2", APIResources: []metav1.APIResource{{Name: "resourceflavors"}}},
		)

		gvrs := kueueGVRsToCollect(context.Background(), discoveryClient, newDynamicClient(), groupResources)
		assert.Equal(t, []schema.GroupVersionResource{flavorGVR}, gvrs)
	})

	t.Run("missing RBAC", func(t *testing.T) {
		discoveryClient := newDiscovery(
			&metav1.APIResourceList{GroupVersion: "kueue.x-k8s.io/v1beta2", APIResources: []metav1.APIResource{{Name: "resourceflavors"}}},
			&metav1.APIResourceList{GroupVersion: "kueue.x-k8s.io/v1alpha1", APIResources: []metav1.APIResource{{Name: "topologies"}}},
		)
		dynamicClient := newDynamicClient()
		dynamicClient.PrependReactor("list", "topologies", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, k8serrors.NewForbidden(topologyGVR.GroupResource(), "", nil)
		})

		gvrs := kueueGVRsToCollect(context.Background(), discoveryClient, dynamicClient, groupResources)
		assert.Equal(t, []schema.GroupVersionResource{flavorGVR}, gvrs)
	})

	t.Run("temporary error", func(t *testing.T) {
		discoveryClient := newDiscovery(
			&metav1.APIResourceList{GroupVersion: "kueue.x-k8s.io/v1beta2", APIResources: []metav1.APIResource{{Name: "resourceflavors"}}},
			&metav1.APIResourceList{GroupVersion: "kueue.x-k8s.io/v1alpha1", APIResources: []metav1.APIResource{{Name: "topologies"}}},
		)
		dynamicClient := newDynamicClient()
		dynamicClient.PrependReactor("list", "resourceflavors", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, k8serrors.NewServiceUnavailable("overloaded")
		})

		// The reflector retries it, so the resource is still collected
		gvrs := kueueGVRsToCollect(context.Background(), discoveryClient, dynamicClient, groupResources)
		assert.Equal(t, []schema.GroupVersionResource{flavorGVR, topologyGVR}, gvrs)
	})
}

func TestKueueTopologyStore(t *testing.T) {
	wmeta := mockedWorkloadmeta(t)
	_, store := newKueueTopologyStore(wmeta, nil, schema.GroupVersionResource{})

	newTopology := func(name string, levels ...string) *unstructured.Unstructured {
		levelList := make([]interface{}, 0, len(levels))
		for _, level := range levels {
			levelList = append(levelList, map[string]interface{}{"nodeLabel": level})
		}
		return &unstructured.Unstructured{Object: map[string]interface{}{
			"metadata": map[string]interface{}{"name": name, "uid": "uid-" + name},
			"spec":     map[string]interface{}{"levels": levelList},
		}}
	}
	levelsByTopology := func() map[string][]string {
		result := map[string][]string{}
		for _, topology := range wmeta.ListKubernetesKueueTopologies() {
			result[topology.ID] = topology.Levels
		}
		return result
	}

	require.NoError(t, store.Add(newTopology("default", "rack", "kubernetes.io/hostname")))
	require.NoError(t, store.Add(newTopology("blocks", "block")))
	assert.Equal(t, map[string][]string{
		"default": {"rack", "kubernetes.io/hostname"},
		"blocks":  {"block"},
	}, levelsByTopology())

	require.NoError(t, store.Update(newTopology("default", "block", "rack")))
	assert.Equal(t, []string{"block", "rack"}, levelsByTopology()["default"])

	require.NoError(t, store.Delete(newTopology("blocks")))
	assert.Equal(t, map[string][]string{"default": {"block", "rack"}}, levelsByTopology())
}

// gpu_topology.assumed_tolerations is read by the gpu_topology check, in the
// Kubernetes toleration format
func TestAssumedTolerationsConfig(t *testing.T) {
	type toleration struct {
		Key               string `mapstructure:"key"`
		Operator          string `mapstructure:"operator"`
		Value             string `mapstructure:"value"`
		Effect            string `mapstructure:"effect"`
		TolerationSeconds *int64 `mapstructure:"tolerationSeconds"`
	}
	unmarshal := func(cfg pkgconfigmodel.Reader) []toleration {
		t.Helper()
		var tolerations []toleration
		require.NoError(t, structure.UnmarshalKey(cfg, "gpu_topology.assumed_tolerations", &tolerations, structure.ErrorUnused))
		return tolerations
	}

	assert.Empty(t, unmarshal(configmock.New(t)))

	t.Run("env var", func(t *testing.T) {
		t.Setenv("DD_GPU_TOPOLOGY_ASSUMED_TOLERATIONS", `[{"key":"a","operator":"Exists"}]`)
		assert.Equal(t, []toleration{{Key: "a", Operator: "Exists"}}, unmarshal(configmock.New(t)))
	})

	seconds := int64(300)
	cfg := configmock.NewFromYAML(t, `
gpu_topology:
  assumed_tolerations:
    - key: node.kubernetes.io/unreachable
      operator: Exists
      effect: NoExecute
      tolerationSeconds: 300
`)
	assert.Equal(t, []toleration{{Key: "node.kubernetes.io/unreachable", Operator: "Exists", Effect: "NoExecute", TolerationSeconds: &seconds}}, unmarshal(cfg))
}

// The GPU requests are only parsed when a leader can report them
func TestPodParserOptions(t *testing.T) {
	gpuTopology := map[string]interface{}{
		"gpu_topology.enabled":        true,
		"cluster_agent.kueue.enabled": true,
		"leader_election":             true,
	}
	assert.True(t, podParserOptions(config.NewMockWithOverrides(t, gpuTopology)).GPUTopology)

	gpuTopology["leader_election"] = false
	assert.False(t, podParserOptions(config.NewMockWithOverrides(t, gpuTopology)).GPUTopology)

	assert.False(t, podParserOptions(config.NewMockWithOverrides(t, map[string]interface{}{})).GPUTopology)
}

// The minimal and full pod parsers fill the same GPU requests
func TestPodParsersGPURequests(t *testing.T) {
	sidecar := corev1.ContainerRestartPolicyAlways
	fullPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "trainer", UID: "uid-trainer"},
		Spec: corev1.PodSpec{
			InitContainers: []corev1.Container{
				{
					Name:      "warmup",
					Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{"amd.com/gpu": resource.MustParse("1")}},
				},
				{Name: "sidecar", RestartPolicy: &sidecar},
			},
			Containers: []corev1.Container{
				{
					Name:      "main",
					Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("4")}},
				},
				{Name: "cpu"},
			},
		},
	}
	minimalPod := &MinimalPod{
		ObjectMeta: fullPod.ObjectMeta,
		Spec: MinimalPodSpec{
			InitContainers: []MinimalContainer{
				{Name: "warmup", Resources: fullPod.Spec.InitContainers[0].Resources},
				{Name: "sidecar", RestartPolicy: &sidecar},
			},
			Containers: []MinimalContainer{
				{Name: "main", Resources: fullPod.Spec.Containers[0].Resources},
				{Name: "cpu"},
			},
		},
	}

	for _, gpuTopology := range []bool{false, true} {
		options := kubernetesresourceparsers.PodParserOptions{GPUTopology: gpuTopology}
		fullParser, err := kubernetesresourceparsers.NewPodParserWithOptions(nil, options)
		require.NoError(t, err)
		full := fullParser.Parse(fullPod).(*workloadmeta.KubernetesPod)
		minimal := (minimalPodParser{options: options}).Parse(minimalPod).(*workloadmeta.KubernetesPod)
		assert.Equal(t, full, minimal)

		var expectedInit, expectedMain map[string]int64
		if gpuTopology {
			expectedInit = map[string]int64{"amd.com/gpu": 1}
			expectedMain = map[string]int64{"nvidia.com/gpu": 4}
		}
		assert.Equal(t, expectedInit, minimal.InitContainers[0].Resources.GPURequests)
		assert.Nil(t, minimal.InitContainers[1].Resources.GPURequests)
		assert.Equal(t, expectedMain, minimal.Containers[0].Resources.GPURequests)
		assert.Nil(t, minimal.Containers[1].Resources.GPURequests)
	}
}

type syncedFakeStore struct{}

func (syncedFakeStore) HasSynced() bool { return true }

// The Topology store only gates the gpu_topology check, never the Cluster
// Agent readiness
func TestStartGPUTopologyKueueStores(t *testing.T) {
	flavorGVR := schema.GroupVersionResource{Group: "kueue.x-k8s.io", Version: "v1beta2", Resource: "resourceflavors"}
	topologyGVR := schema.GroupVersionResource{Group: "kueue.x-k8s.io", Version: "v1beta2", Resource: "topologies"}

	for _, topologyBroken := range []bool{false, true} {
		t.Run(fmt.Sprintf("topology broken: %v", topologyBroken), func(t *testing.T) {
			discoveryClient := fakeclientset.NewSimpleClientset().Discovery().(*fakediscovery.FakeDiscovery)
			discoveryClient.Resources = []*metav1.APIResourceList{
				{GroupVersion: "kueue.x-k8s.io/v1beta2", APIResources: []metav1.APIResource{{Name: "resourceflavors"}, {Name: "topologies"}}},
			}
			dynamicClient := fakedynamic.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
				flavorGVR:   "ResourceFlavorList",
				topologyGVR: "TopologyList",
			})
			if topologyBroken {
				// e.g. the Kueue conversion webhook is down
				dynamicClient.PrependReactor("list", "topologies", func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, k8serrors.NewInternalError(errors.New("conversion webhook unavailable"))
				})
			}

			gate := gputopologygate.New()
			gate.SetPodStore(syncedFakeStore{})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			readinessStores := startGPUTopologyKueueStores(ctx, mockedWorkloadmeta(t), discoveryClient, dynamicClient, dynamicClient, gate)

			// Only the ResourceFlavor store is in the readiness check, as without gpu_topology
			require.Len(t, readinessStores, 1)
			require.Eventually(t, readinessStores[0].HasSynced, 10*time.Second, 10*time.Millisecond)

			if topologyBroken {
				// The check waits for the Topologies, the Cluster Agent doesn't
				assert.Never(t, gate.Synced, 200*time.Millisecond, 10*time.Millisecond)
			} else {
				require.Eventually(t, gate.Synced, 10*time.Second, 10*time.Millisecond)
			}
		})
	}
}
