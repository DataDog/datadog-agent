// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

//go:build kubeapiserver && test

package k8s

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"go.uber.org/atomic"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiextensionsfake "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset/fake"
	apiextensionsinformers "k8s.io/apiextensions-apiserver/pkg/client/informers/externalversions"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	vpav1 "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/apis/autoscaling.k8s.io/v1"
	vpafake "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/client/clientset/versioned/fake"
	vpai "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/client/informers/externalversions"
	"k8s.io/client-go/dynamic/dynamicinformer"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"
	metafake "k8s.io/client-go/metadata/fake"
	"k8s.io/client-go/metadata/metadatainformer"
	"k8s.io/client-go/tools/cache"

	model "github.com/DataDog/agent-payload/v5/process"

	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/collectors"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/registry"
	orchestratorconfig "github.com/DataDog/datadog-agent/pkg/orchestrator/config"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/apiserver"
)

// CollectorTestConfig holds the configuration for running a collector test
type CollectorTestConfig struct {
	// Resources to create in the fake client that serves their type: typed, metadata-only (PartialObjectMetadata),
	// unstructured, CRD or VPA.
	Resources []runtime.Object
	// Metadata-only resources (PartialObjectMetadata) to create in the fake metadata client
	MetadataResources []runtime.Object
	// Expected metadata message type. Nil expects nil metadata messages, as manifest-only resources produce.
	ExpectedMetadataType interface{}
	// Expected manifest message type. Nil means a regular manifest message.
	ExpectedManifestType interface{}
	// Expected number of resources
	ExpectedResourcesListed int
	// Expected number of processed resources
	ExpectedResourcesProcessed int
	// Expected number of metadata messages
	ExpectedMetadataMessages int
	// Expected number of manifest messages
	ExpectedManifestMessages int
	// Additional setup function to run before the test
	SetupFn func(*collectors.CollectorRunConfig)
	// Additional assertions to run after the test
	AssertionsFn func(*testing.T, *collectors.CollectorRunConfig, *collectors.CollectorRunResult)
}

// RunCollectorTest is a generic test function that can be used by all collector tests
func RunCollectorTest(t *testing.T, config CollectorTestConfig, collector collectors.Collector) {
	typedResources, metadataResources := []runtime.Object{}, append([]runtime.Object{}, config.MetadataResources...)
	var dynamicResources, crdResources, vpaResources []runtime.Object
	for _, resource := range config.Resources {
		switch resource.(type) {
		case *metav1.PartialObjectMetadata:
			metadataResources = append(metadataResources, resource)
		case *unstructured.Unstructured:
			dynamicResources = append(dynamicResources, resource)
		case *apiextensionsv1.CustomResourceDefinition:
			crdResources = append(crdResources, resource)
		case *vpav1.VerticalPodAutoscaler:
			vpaResources = append(vpaResources, resource)
		default:
			typedResources = append(typedResources, resource)
		}
	}

	// Create fake clients
	client := fake.NewClientset(typedResources...)
	metadataScheme := runtime.NewScheme()
	assert.NoError(t, metav1.AddMetaToScheme(metadataScheme))
	metadataClient := metafake.NewSimpleMetadataClient(metadataScheme, metadataResources...)
	dynamicClient := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), dynamicResources...)
	crdClient := apiextensionsfake.NewSimpleClientset(crdResources...)
	vpaClient := vpafake.NewSimpleClientset(vpaResources...) //nolint:staticcheck // SA1019 NewClientset not yet available in VPA

	// Create fake informer factories
	informerFactory := informers.NewSharedInformerFactoryWithOptions(client, 300*time.Second)
	secretMetadataInformerFactory := metadatainformer.NewSharedInformerFactory(metadataClient, 300*time.Second)
	configMapMetadataInformerFactory := metadatainformer.NewFilteredSharedInformerFactory(metadataClient, 300*time.Second, metav1.NamespaceAll,
		func(opts *metav1.ListOptions) {
			opts.LabelSelector = registry.NonHelmReleaseLabelSelector
		})
	helmReleaseConfigMapInformerFactory := informers.NewSharedInformerFactoryWithOptions(client, 300*time.Second,
		informers.WithTweakListOptions(func(opts *metav1.ListOptions) {
			opts.LabelSelector = registry.HelmReleaseLabelSelector
		}))
	dynamicInformerFactory := dynamicinformer.NewDynamicSharedInformerFactory(dynamicClient, 300*time.Second)
	crdInformerFactory := apiextensionsinformers.NewSharedInformerFactory(crdClient, 300*time.Second)
	vpaInformerFactory := vpai.NewSharedInformerFactory(vpaClient, 300*time.Second)

	// Create OrchestratorInformerFactory with fake informers. Tests only create unassigned pods.
	orchestratorInformerFactory := &collectors.OrchestratorInformerFactory{
		InformerFactory:                     informerFactory,
		UnassignedPodInformerFactory:        informerFactory,
		DynamicInformerFactory:              dynamicInformerFactory,
		CRDInformerFactory:                  crdInformerFactory,
		VPAInformerFactory:                  vpaInformerFactory,
		HelmReleaseConfigMapInformerFactory: helmReleaseConfigMapInformerFactory,
		ConfigMapMetadataInformerFactory:    configMapMetadataInformerFactory,
		SecretMetadataInformerFactory:       secretMetadataInformerFactory,
	}

	apiClient := &apiserver.APIClient{Cl: client, DynamicCl: dynamicClient, VPAInformerClient: vpaClient}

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

	// Run additional setup if provided
	if config.SetupFn != nil {
		config.SetupFn(runCfg)
	}

	// Initialize the collector
	collector.Init(runCfg)

	// Start the informer factories
	stopCh := make(chan struct{})
	defer close(stopCh)
	informerFactory.Start(stopCh)
	secretMetadataInformerFactory.Start(stopCh)
	helmReleaseConfigMapInformerFactory.Start(stopCh)
	configMapMetadataInformerFactory.Start(stopCh)
	dynamicInformerFactory.Start(stopCh)
	crdInformerFactory.Start(stopCh)
	vpaInformerFactory.Start(stopCh)

	// Wait for the informer to sync
	if k8sCollector, ok := collector.(collectors.K8sCollector); ok {
		cache.WaitForCacheSync(stopCh, k8sCollector.Informer().HasSynced)
	}

	// Run the collector
	result, err := collector.Run(runCfg)
	assert.NoError(t, err)
	assert.NotNil(t, result)

	// Assertions
	assert.Equal(t, config.ExpectedResourcesListed, result.ResourcesListed)
	assert.Equal(t, config.ExpectedResourcesProcessed, result.ResourcesProcessed)
	assert.Len(t, result.Result.MetadataMessages, config.ExpectedMetadataMessages)
	assert.Len(t, result.Result.ManifestMessages, config.ExpectedManifestMessages)

	for _, message := range result.Result.MetadataMessages {
		if config.ExpectedMetadataType == nil {
			assert.Nil(t, message)
		} else {
			assert.IsType(t, config.ExpectedMetadataType, message)
		}
	}
	expectedManifestType := config.ExpectedManifestType
	if expectedManifestType == nil {
		expectedManifestType = &model.CollectorManifest{}
	}
	for _, message := range result.Result.ManifestMessages {
		assert.IsType(t, expectedManifestType, message)
	}

	// Run additional assertions if provided
	if config.AssertionsFn != nil {
		config.AssertionsFn(t, runCfg, result)
	}
}

// CreateTestTime returns a consistent test time for all tests
func CreateTestTime() metav1.Time {
	return metav1.NewTime(time.Date(2021, time.April, 16, 14, 30, 0, 0, time.UTC))
}

// MustBuiltinCollector builds the collector of a built-in resource of the registry, and panics when it is unknown.
func MustBuiltinCollector(name, version string, deps registry.Dependencies) collectors.K8sCollector {
	for _, resource := range registry.Resources() {
		if resource.Resource == name && !resource.IsCustomResource() && slices.Contains(resource.Versions, version) {
			return NewResourceCollector(resource, version, deps)
		}
	}
	panic(fmt.Sprintf("no registry resource %s with version %s", name, version))
}

// NewCRCollectorForTest builds the collector of a custom resource, as API discovery does, without a kind.
func NewCRCollectorForTest(name, groupVersion string) (*ResourceCollector, error) {
	entry, err := registry.CustomResource(name, groupVersion, "")
	if err != nil {
		return nil, err
	}
	return NewResourceCollector(entry, entry.Versions[0], registry.Dependencies{}), nil
}
