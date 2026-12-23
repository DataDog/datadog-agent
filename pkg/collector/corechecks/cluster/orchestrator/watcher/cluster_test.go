// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver && test

package watcher

import (
	"testing"
	"time"

	"github.com/benbjohnson/clock"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/version"
	fakediscovery "k8s.io/client-go/discovery/fake"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/cache"

	model "github.com/DataDog/agent-payload/v5/process"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/discovery"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/manifest"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/processors"
	k8sProcessors "github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/processors/k8s"
	"github.com/DataDog/datadog-agent/pkg/orchestrator"
	orchestratorconfig "github.com/DataDog/datadog-agent/pkg/orchestrator/config"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/apiserver"
)

// clusterNode returns a node with the fields that the cluster aggregates.
func clusterNode(name, region string) *corev1.Node {
	resources := corev1.ResourceList{
		corev1.ResourceCPU:                    resource.MustParse("2"),
		corev1.ResourceMemory:                 resource.MustParse("4Gi"),
		corev1.ResourcePods:                   resource.MustParse("110"),
		corev1.ResourceName("nvidia.com/gpu"): resource.MustParse("1"),
	}
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, UID: types.UID(name + "-uid"), ResourceVersion: "1",
			Labels: map[string]string{labelInstanceType: "m5.large", labelRegionDeprecated: region},
		},
		Status: corev1.NodeStatus{
			NodeInfo: corev1.NodeSystemInfo{
				KubeletVersion: "v1.33.0", Architecture: "arm64", OperatingSystem: "linux", OSImage: "Debian",
				KernelVersion: "6.8", ContainerRuntimeVersion: "containerd://2.1",
			},
			Capacity:    resources,
			Allocatable: resources,
		},
	}
}

// TestClusterManifests checks that the dedicated manifest pipeline sends the manifest of the existing cluster processor,
// once while the nodes and the API server do not change. Both pipelines buffer the cluster manifest with the others, so
// the payload of the existing processor is not compared.
func TestClusterManifests(t *testing.T) {
	orchestrator.KubernetesResourceCache.Flush()
	orchestrator.KubernetesManifestCache().Flush()
	// The informer store is not ordered, so the nodes are not in name order.
	nodes := []*corev1.Node{clusterNode("node-b", "eu-west-1"), clusterNode("node-a", "us-east-1")}
	kubeSystem := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name: metav1.NamespaceSystem, CreationTimestamp: metav1.NewTime(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
	}}
	client := fake.NewClientset(nodes[0], nodes[1], kubeSystem)
	client.Discovery().(*fakediscovery.FakeDiscovery).FakedServerVersion = &version.Info{GitVersion: "v1.33.1"}
	informer := informers.NewSharedInformerFactory(client, 0).Core().V1().Nodes().Informer()
	stop := make(chan struct{})
	defer close(stop)
	go informer.Run(stop)
	require.True(t, cache.WaitForCacheSync(stop, informer.HasSynced))

	cfg := orchestratorconfig.NewDefaultOrchestratorConfig(nil)
	cfg.KubeClusterName = "test-cluster"
	ctx := &processors.K8sProcessorContext{
		BaseProcessorContext: processors.BaseProcessorContext{
			Cfg: cfg, Clock: clock.New(), ClusterID: "test-cluster-id", MsgGroupID: 1, ManifestProducer: true,
			CollectorName: "clusters", Kind: "Cluster", NodeType: orchestrator.K8sCluster,
		},
		APIClient: &apiserver.APIClient{Cl: client},
	}
	existing, _, _, err := k8sProcessors.NewClusterProcessor().Process(ctx, nodes)
	require.NoError(t, err)

	cluster := NewCluster(discovery.Target{}, New(discovery.Target{}, informer, nil), client, "test-cluster-id")
	require.Same(t, informer, cluster.Informer())
	builder := manifest.NewBuilder(nil, nil, nil)
	require.Len(t, existing.ManifestMessages, 1)
	var want []interface{}
	for _, m := range existing.ManifestMessages[0].(*model.CollectorManifest).Manifests {
		want = append(want, m)
	}
	var got [][]interface{}
	for range 2 {
		collection, err := cluster.Collect()
		require.NoError(t, err)
		manifests, err := builder.Build(ctx, collection.Objects)
		require.NoError(t, err)
		got = append(got, manifests)
	}
	if diff := cmp.Diff([][]interface{}{want, {}}, got, cmpopts.EquateEmpty()); diff != "" {
		t.Errorf("unexpected runs of the dedicated manifest pipeline (-want +got):\n%s", diff)
	}

	// The cluster asks the API server version at each run, and sends the cluster again when it changes.
	client.Discovery().(*fakediscovery.FakeDiscovery).FakedServerVersion = &version.Info{GitVersion: "v1.34.0"}
	collection, err := cluster.Collect()
	require.NoError(t, err)
	require.Equal(t, map[string]int32{"v1.34.0": 1}, collection.Objects[0].(*manifest.Derived).Content.(*model.Cluster).ApiServerVersions)
	manifests, err := builder.Build(ctx, collection.Objects)
	require.NoError(t, err)
	require.Len(t, manifests, 1)
}

// TestClusterReadsUnstructuredNodes checks that the cluster reads the nodes of a dynamic informer like typed ones.
func TestClusterReadsUnstructuredNodes(t *testing.T) {
	node := clusterNode("node", "us-east-1")
	content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(node)
	require.NoError(t, err)

	got, err := toNode(&unstructured.Unstructured{Object: content})
	require.NoError(t, err)
	if diff := cmp.Diff(node, got); diff != "" {
		t.Errorf("node mismatch (-typed +unstructured):\n%s", diff)
	}
}
