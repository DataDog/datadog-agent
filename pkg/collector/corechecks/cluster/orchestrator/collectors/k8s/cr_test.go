// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

//go:build kubeapiserver && test

package k8s

import (
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/tools/cache"

	model "github.com/DataDog/agent-payload/v5/process"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/collectors"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/orchestrator"
	orchestratorconfig "github.com/DataDog/datadog-agent/pkg/orchestrator/config"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/apiserver"
)

func TestCRCollector(t *testing.T) {
	// Create a custom resource instance
	customResource := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "example.com/v1",
			"kind":       "MyCustomResource",
			"metadata": map[string]interface{}{
				"name":              "test-cr",
				"namespace":         "default",
				"uid":               "test-uid-123",
				"resourceVersion":   "1204",
				"creationTimestamp": metav1.Now().Format(time.RFC3339),
				"labels": map[string]interface{}{
					"app": "my-app",
				},
				"annotations": map[string]interface{}{
					"annotation": "my-annotation",
				},
			},
			"spec": map[string]interface{}{
				"replicas": float64(3),
				"image":    "nginx:latest",
			},
			"status": map[string]interface{}{
				"ready": true,
			},
		},
	}

	// Create a fake dynamic client
	scheme := runtime.NewScheme()
	dynamicClient := fake.NewSimpleDynamicClient(scheme, customResource)

	// Create fake dynamic informer factory
	dynamicInformerFactory := dynamicinformer.NewDynamicSharedInformerFactory(dynamicClient, 300*time.Second)

	// Create OrchestratorInformerFactory with dynamic informers
	orchestratorInformerFactory := &collectors.OrchestratorInformerFactory{
		DynamicInformerFactory: dynamicInformerFactory,
	}

	apiClient := &apiserver.APIClient{DynamicCl: dynamicClient}

	orchestratorCfg := orchestratorconfig.NewDefaultOrchestratorConfig(nil)
	orchestratorCfg.KubeClusterName = "test-cluster"

	runCfg := &collectors.CollectorRunConfig{
		K8sCollectorRunConfig: collectors.K8sCollectorRunConfig{
			APIClient:                   apiClient,
			OrchestratorInformerFactory: orchestratorInformerFactory,
		},
		ClusterID:   "test-cluster",
		Config:      orchestratorCfg,
		MsgGroupRef: atomic.NewInt32(0),
	}

	// Create CR collector
	collector, err := NewCRCollector("mycustomresources", "example.com/v1")
	assert.NoError(t, err)

	// Initialize the collector
	collector.Init(runCfg)

	// Start the informer factory
	stopCh := make(chan struct{})
	defer close(stopCh)
	dynamicInformerFactory.Start(stopCh)

	// Wait for the informer to sync
	cache.WaitForCacheSync(stopCh, collector.Informer().HasSynced)

	// Run the collector
	result, err := collector.Run(runCfg)
	assert.NoError(t, err)
	assert.NotNil(t, result)
	assert.Equal(t, 1, result.ResourcesListed)
	assert.Equal(t, 1, result.ResourcesProcessed)
	// CRs produce manifest messages but metadata messages are nil
	assert.Nil(t, result.Result.MetadataMessages[0])
	assert.Len(t, result.Result.ManifestMessages, 1)
	assert.IsType(t, &model.CollectorManifestCR{}, result.Result.ManifestMessages[0])

}

func TestCRCollectorMaximumQuota(t *testing.T) {
	tests := []struct {
		name            string
		maxCount        int
		bypassHardLimit bool
		want            int
	}{
		{name: "default", maxCount: 5000, want: 5000},
		{name: "max count above hard limit", maxCount: 20000, want: defaultMaximumCRDQuota},
		{name: "bypass ignores max count", maxCount: 5000, bypassHardLimit: true, want: math.MaxInt},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := configmock.New(t)
			cfg.SetInTest("orchestrator_explorer.custom_resources.max_count", tt.maxCount)
			cfg.SetInTest("orchestrator_explorer.custom_resources.bypass_hard_limit", tt.bypassHardLimit)

			collector, err := NewCRCollector("mycustomresources", "example.com/v1")
			require.NoError(t, err)
			assert.Equal(t, tt.want, collector.maximumCRDQuota)
		})
	}
}

func TestCRCollectorRunMaxCount(t *testing.T) {
	tests := []struct {
		name            string
		bypassHardLimit bool
		wantErr         bool
		wantListed      int
	}{
		{name: "above max count is skipped", wantErr: true},
		{name: "bypass collects every resource", bypassHardLimit: true, wantListed: 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := configmock.New(t)
			cfg.SetInTest("orchestrator_explorer.custom_resources.max_count", 2)
			cfg.SetInTest("orchestrator_explorer.custom_resources.bypass_hard_limit", tt.bypassHardLimit)

			var objects []runtime.Object
			for _, name := range []string{"cr-1", "cr-2", "cr-3"} {
				objects = append(objects, &unstructured.Unstructured{Object: map[string]interface{}{
					"apiVersion": "example.com/v1",
					"kind":       "MyCustomResource",
					"metadata": map[string]interface{}{
						"name":            name,
						"namespace":       "default",
						"uid":             "uid-" + name,
						"resourceVersion": "1",
					},
				}})
			}
			dynamicClient := fake.NewSimpleDynamicClient(runtime.NewScheme(), objects...)
			dynamicInformerFactory := dynamicinformer.NewDynamicSharedInformerFactory(dynamicClient, 300*time.Second)
			runCfg := &collectors.CollectorRunConfig{
				K8sCollectorRunConfig: collectors.K8sCollectorRunConfig{
					APIClient:                   &apiserver.APIClient{DynamicCl: dynamicClient},
					OrchestratorInformerFactory: &collectors.OrchestratorInformerFactory{DynamicInformerFactory: dynamicInformerFactory},
				},
				ClusterID:   "test-cluster",
				Config:      orchestratorconfig.NewDefaultOrchestratorConfig(nil),
				MsgGroupRef: atomic.NewInt32(0),
			}

			collector, err := NewCRCollector("mycustomresources", "example.com/v1")
			require.NoError(t, err)
			collector.Init(runCfg)
			stopCh := make(chan struct{})
			defer close(stopCh)
			dynamicInformerFactory.Start(stopCh)
			cache.WaitForCacheSync(stopCh, collector.Informer().HasSynced)

			result, err := collector.Run(runCfg)
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantListed, result.ResourcesListed)
			assert.Equal(t, tt.wantListed, result.ResourcesProcessed)
		})
	}
}

func TestGenericCollectorManifestKind(t *testing.T) {
	collector := (GenericResource{
		Name:     "endpointslices",
		Kind:     "EndpointSlice",
		Group:    "discovery.k8s.io",
		Version:  "v1",
		NodeType: orchestrator.K8sEndpointSlice,
	}).NewGenericCollector()
	assert.Equal(t, "EndpointSlice", collector.Metadata().Kind)

	resource := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "discovery.k8s.io/v1",
		"kind":       "EndpointSlice",
		"metadata": map[string]interface{}{
			"name":            "test-slice",
			"namespace":       "default",
			"uid":             "generic-manifest-kind-test",
			"resourceVersion": "1",
		},
	}}
	runCfg := &collectors.CollectorRunConfig{
		Config:      orchestratorconfig.NewDefaultOrchestratorConfig(nil),
		ClusterID:   "test-cluster",
		MsgGroupRef: atomic.NewInt32(0),
	}
	result, err := collector.Process(runCfg, []runtime.Object{resource})
	if !assert.NoError(t, err) || !assert.Len(t, result.Result.ManifestMessages, 1) {
		return
	}
	message := result.Result.ManifestMessages[0].(*model.CollectorManifest)
	if assert.Len(t, message.Manifests, 1) {
		assert.Equal(t, "EndpointSlice", message.Manifests[0].Kind)
		assert.Equal(t, "discovery.k8s.io/v1", message.Manifests[0].ApiVersion)
	}
}
