// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver && test

package watcher

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/version"
	fakediscovery "k8s.io/client-go/discovery/fake"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"

	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/discovery"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/registry"
)

var nodes = schema.GroupVersionResource{Version: "v1", Resource: "nodes"}

func node(name, resourceVersion string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetAPIVersion("v1")
	u.SetKind("Node")
	u.SetName(name)
	u.SetUID(types.UID("uid-" + name))
	u.SetResourceVersion(resourceVersion)
	return u
}

func TestClusterReusesUnchangedCluster(t *testing.T) {
	dynamic := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{nodes: "NodeList"}, node("a", "1"), node("b", "1"))
	entry, _ := registry.Lookup("", "nodes")
	nodeWatcher := New(discovery.Target{Resource: entry, GVR: nodes, Kind: "Node"}, Clients{Dynamic: dynamic}, "")
	client := kubefake.NewClientset(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: metav1.NamespaceSystem}})
	client.Discovery().(*fakediscovery.FakeDiscovery).FakedServerVersion = &version.Info{GitVersion: "v1.31.0"}
	clusterEntry, _ := registry.Lookup(registry.VirtualAPIGroup, "clusters")
	cluster := NewCluster(discovery.Target{Resource: clusterEntry}, nodeWatcher, true, client, "cluster-id")

	stop := make(chan struct{})
	defer close(stop)
	cluster.Start()
	defer cluster.Stop()
	require.True(t, cache.WaitForCacheSync(stop, cluster.Informer().HasSynced))

	first, err := cluster.cluster()
	require.NoError(t, err)
	second, err := cluster.cluster()
	require.NoError(t, err)
	require.Same(t, first, second, "the cluster is not rebuilt while its nodes do not change")
	require.Equal(t, 2, versionRequests(client), "the server version is asked at each run")

	_, err = dynamic.Resource(nodes).Update(t.Context(), node("b", "2"), metav1.UpdateOptions{})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		obj, found, _ := nodeWatcher.Informer().GetStore().GetByKey("b")
		return found && obj.(*unstructured.Unstructured).GetResourceVersion() == "2"
	}, 10*time.Second, 10*time.Millisecond)
	third, err := cluster.cluster()
	require.NoError(t, err)
	require.NotSame(t, first, third, "a changed node rebuilds the cluster")
}

func TestClusterFailsWithoutServerVersion(t *testing.T) {
	dynamic := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{nodes: "NodeList"}, node("a", "1"))
	entry, _ := registry.Lookup("", "nodes")
	nodeWatcher := New(discovery.Target{Resource: entry, GVR: nodes, Kind: "Node"}, Clients{Dynamic: dynamic}, "")
	client := kubefake.NewClientset(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: metav1.NamespaceSystem}})
	client.Discovery().(*fakediscovery.FakeDiscovery).FakedServerVersion = &version.Info{GitVersion: "v1.31.0"}
	clusterEntry, _ := registry.Lookup(registry.VirtualAPIGroup, "clusters")
	cluster := NewCluster(discovery.Target{Resource: clusterEntry}, nodeWatcher, true, client, "cluster-id")

	stop := make(chan struct{})
	defer close(stop)
	cluster.Start()
	defer cluster.Stop()
	require.True(t, cache.WaitForCacheSync(stop, cluster.Informer().HasSynced))

	_, err := cluster.cluster()
	require.NoError(t, err)
	client.PrependReactor("get", "version", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("unavailable")
	})
	_, err = cluster.cluster()
	require.EqualError(t, err, "failed to get the API server version: unavailable", "like the cluster processor of the Agent, the run fails")
}

func versionRequests(client *kubefake.Clientset) int {
	var requests int
	for _, action := range client.Actions() {
		if action.Matches("get", "version") {
			requests++
		}
	}
	return requests
}
