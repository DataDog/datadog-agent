// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver && test

package orchestrator

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"

	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/collectors"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/collectors/sources"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/registry"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/apiserver"
)

func TestOrchestratorInstanceNamespace(t *testing.T) {
	instance := &OrchestratorInstance{}
	require.NoError(t, instance.parse(integration.Data(`
namespace: datadog
collectors:
  - deployments
`)))
	assert.Equal(t, "datadog", instance.Namespace)
}

func TestGetOrchestratorInformerFactoryNamespace(t *testing.T) {
	dpaGVR := schema.GroupVersionResource{Group: "datadoghq.com", Version: "v1alpha2", Resource: "datadogpodautoscalers"}
	dpa := func(namespace string) *unstructured.Unstructured {
		u := &unstructured.Unstructured{}
		u.SetAPIVersion("datadoghq.com/v1alpha2")
		u.SetKind("DatadogPodAutoscaler")
		u.SetNamespace(namespace)
		u.SetName("dpa")
		return u
	}
	deployment := func(namespace string) *appsv1.Deployment {
		return &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "app"}}
	}
	client := fake.NewSimpleClientset(deployment("datadog"), deployment("other")) //nolint:staticcheck // matches the other tests
	dynamicClient := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{dpaGVR: "DatadogPodAutoscalerList"},
		dpa("datadog"), dpa("other"))
	apiClient := &apiserver.APIClient{InformerCl: client, DynamicInformerCl: dynamicClient}

	namespaces := func(t *testing.T, namespace string) (deployments, dpas []string) {
		of := getOrchestratorInformerFactory(apiClient, namespace)
		deploymentInformer := of.InformerFactory.Apps().V1().Deployments().Informer()
		dpaInformer := of.DynamicInformerFactory.ForResource(dpaGVR).Informer()
		stopCh := make(chan struct{})
		defer close(stopCh)
		of.InformerFactory.Start(stopCh)
		of.DynamicInformerFactory.Start(stopCh)
		waitForSync(t, deploymentInformer.HasSynced, dpaInformer.HasSynced)
		for _, obj := range deploymentInformer.GetStore().List() {
			deployments = append(deployments, obj.(*appsv1.Deployment).Namespace)
		}
		for _, obj := range dpaInformer.GetStore().List() {
			dpas = append(dpas, obj.(*unstructured.Unstructured).GetNamespace())
		}
		return deployments, dpas
	}

	deployments, dpas := namespaces(t, "")
	assert.ElementsMatch(t, []string{"datadog", "other"}, deployments, "all namespaces by default")
	assert.ElementsMatch(t, []string{"datadog", "other"}, dpas, "all namespaces by default")

	deployments, dpas = namespaces(t, "datadog")
	assert.Equal(t, []string{"datadog"}, deployments)
	assert.Equal(t, []string{"datadog"}, dpas)
}

func TestNamespacedFactoryCollectsClusterScopedCustomResources(t *testing.T) {
	gvr := schema.GroupVersionResource{Group: "karpenter.sh", Version: "v1", Resource: "nodepools"}
	nodePool := &unstructured.Unstructured{}
	nodePool.SetAPIVersion("karpenter.sh/v1")
	nodePool.SetKind("NodePool")
	nodePool.SetName("default")
	dynamicClient := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{gvr: "NodePoolList"}, nodePool)
	of := getOrchestratorInformerFactory(&apiserver.APIClient{DynamicInformerCl: dynamicClient}, "datadog")

	entry, err := registry.CustomResource("nodepools", "karpenter.sh/v1", "NodePool")
	require.NoError(t, err)
	entry.ClusterScoped = true
	informer, err := entry.NewInformer(of, gvr)
	require.NoError(t, err)

	stopCh := make(chan struct{})
	defer close(stopCh)
	go informer.Run(stopCh)
	waitForSync(t, informer.HasSynced)
	assert.Len(t, informer.GetStore().List(), 1)
}

func TestPodDeletionSourceNamespace(t *testing.T) {
	client := fake.NewSimpleClientset() //nolint:staticcheck // matches the other tests
	listed := make(chan string, 1)
	watched := make(chan string, 1)
	client.PrependReactor("list", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		select {
		case listed <- action.GetNamespace():
		default:
		}
		return false, nil, nil
	})
	client.PrependWatchReactor("pods", func(action k8stesting.Action) (bool, watch.Interface, error) {
		select {
		case watched <- action.GetNamespace():
		default:
		}
		return false, nil, nil
	})

	stopCh := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		sources.NewPodDeletionSource(client, "datadog").Run(stopCh)
	}()
	defer func() {
		close(stopCh)
		<-stopped
	}()

	for verb, calls := range map[string]chan string{"list": listed, "watch": watched} {
		select {
		case namespace := <-calls:
			assert.Equal(t, "datadog", namespace, verb)
		case <-time.After(30 * time.Second):
			t.Fatalf("no pod %s call", verb)
		}
	}
}

func TestPermissionCheckUsesNamespace(t *testing.T) {
	gvr := schema.GroupVersionResource{Group: "datadoghq.com", Version: "v1alpha2", Resource: "datadogpodautoscalers"}
	dynamicClient := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{gvr: "DatadogPodAutoscalerList"})
	var namespaces []string
	dynamicClient.PrependReactor("list", "datadogpodautoscalers", func(action k8stesting.Action) (bool, runtime.Object, error) {
		namespaces = append(namespaces, action.GetNamespace())
		return false, nil, nil
	})
	cb := &CollectorBundle{runCfg: &collectors.CollectorRunConfig{K8sCollectorRunConfig: collectors.K8sCollectorRunConfig{
		APIClient: &apiserver.APIClient{DynamicCl: dynamicClient},
		Namespace: "datadog",
	}}}

	assert.False(t, cb.isForbidden(gvr, false))
	assert.False(t, cb.isForbidden(gvr, true))
	assert.Equal(t, []string{"datadog", ""}, namespaces, "namespaced, then cluster-scoped")
}

// waitForSync waits for the informers to sync, failing the test after a deadline instead of hanging.
func waitForSync(t *testing.T, synced ...cache.InformerSynced) {
	t.Helper()
	timeout := make(chan struct{})
	timer := time.AfterFunc(30*time.Second, func() { close(timeout) })
	defer timer.Stop()
	require.True(t, cache.WaitForCacheSync(timeout, synced...), "informers did not sync")
}
