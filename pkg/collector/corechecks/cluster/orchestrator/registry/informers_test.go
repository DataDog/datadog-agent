// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver && test

package registry

import (
	"testing"
	"testing/synctest"

	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	apiextensionsfake "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset/fake"
	apiextensionsinformers "k8s.io/apiextensions-apiserver/pkg/client/informers/externalversions"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	vpafake "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/client/clientset/versioned/fake"
	vpai "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/client/informers/externalversions"
	"k8s.io/client-go/dynamic/dynamicinformer"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"
	metafake "k8s.io/client-go/metadata/fake"
	"k8s.io/client-go/metadata/metadatainformer"
	"k8s.io/client-go/tools/cache"

	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/collectors"
	utilTypes "github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/util"
)

func TestTrimSecretMetadata(t *testing.T) {
	secret := &metav1.PartialObjectMetadata{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "secret",
			Namespace: "namespace",
			Labels: map[string]string{
				"app": "my-app",
				"kubectl.kubernetes.io/last-applied-configuration": "label-value",
			},
			Annotations: map[string]string{
				"annotation": "my-annotation",
				"kubectl.kubernetes.io/last-applied-configuration": `{"kind":"Secret"}`,
				"consul.hashicorp.com/original-pod":                "pod-spec",
			},
			ManagedFields: []metav1.ManagedFieldsEntry{
				{Manager: "kubectl", Operation: metav1.ManagedFieldsOperationApply},
			},
		},
	}

	obj, err := trimSecretMetadata(secret)
	require.NoError(t, err)

	expected := &metav1.PartialObjectMetadata{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "secret",
			Namespace:   "namespace",
			Labels:      map[string]string{"app": "my-app"},
			Annotations: map[string]string{"annotation": "my-annotation"},
		},
	}
	if diff := cmp.Diff(expected, obj); diff != "" {
		t.Errorf("trimmed secret mismatch (-want +got):\n%s", diff)
	}
}

// TestBuiltInResourcesHaveInformers fails when a built-in entry has no row in the informer tables.
func TestBuiltInResourcesHaveInformers(t *testing.T) {
	typedFactory := informers.NewSharedInformerFactory(fake.NewClientset(), 0)
	metadataScheme := runtime.NewScheme()
	require.NoError(t, metav1.AddMetaToScheme(metadataScheme))
	metadataFactory := metadatainformer.NewSharedInformerFactory(metafake.NewSimpleMetadataClient(metadataScheme), 0)
	f := &collectors.OrchestratorInformerFactory{
		InformerFactory:                     typedFactory,
		UnassignedPodInformerFactory:        typedFactory,
		HelmReleaseConfigMapInformerFactory: typedFactory,
		DynamicInformerFactory:              dynamicinformer.NewDynamicSharedInformerFactory(dynamicfake.NewSimpleDynamicClient(runtime.NewScheme()), 0),
		CRDInformerFactory:                  apiextensionsinformers.NewSharedInformerFactory(apiextensionsfake.NewSimpleClientset(), 0),
		VPAInformerFactory:                  vpai.NewSharedInformerFactory(vpafake.NewSimpleClientset(), 0), //nolint:staticcheck // SA1019 NewClientset not yet available in VPA
		ConfigMapMetadataInformerFactory:    metadataFactory,
		SecretMetadataInformerFactory:       metadataFactory,
	}

	var errs []string
	for _, r := range Resources() {
		if r.IsCustomResource() || r.Watch.EventSource != nil {
			continue
		}
		for _, version := range r.Versions {
			if _, err := r.NewInformer(f, r.GVR(version)); err != nil {
				errs = append(errs, err.Error())
			}
		}
	}
	if diff := cmp.Diff([]string(nil), errs); diff != "" {
		t.Errorf("informer errors (-want +got):\n%s", diff)
	}
}

func TestLegacyTransform(t *testing.T) {
	deployments, _ := Lookup(utilTypes.DeploymentGroup, utilTypes.DeploymentName)
	configMaps, _ := Lookup(utilTypes.ConfigMapGroup, utilTypes.ConfigMapName)
	secrets, _ := Lookup(utilTypes.SecretGroup, utilTypes.SecretName)
	metrics, err := CustomResource("datadogmetrics", "datadoghq.com/v1alpha1", "DatadogMetric")
	require.NoError(t, err)

	sensitive := func() metav1.ObjectMeta {
		return metav1.ObjectMeta{
			Name:          "object",
			Namespace:     "default",
			Labels:        map[string]string{"app": "web"},
			Annotations:   map[string]string{"kubectl.kubernetes.io/last-applied-configuration": "{}"},
			ManagedFields: []metav1.ManagedFieldsEntry{{Manager: "kubectl"}},
		}
	}
	deployment := &unstructured.Unstructured{}
	deployment.SetAPIVersion("apps/v1")
	deployment.SetKind("Deployment")
	deployment.SetName("object")
	deployment.SetNamespace("default")
	metric := &unstructured.Unstructured{}
	metric.SetAPIVersion("datadoghq.com/v1alpha1")
	metric.SetKind("DatadogMetric")
	metric.SetName("object")

	tests := []struct {
		name     string
		resource Resource
		obj      interface{}
		want     interface{}
	}{
		{
			name:     "a resource with a processor gets its Go type, without type metadata",
			resource: deployments,
			obj:      deployment,
			want:     &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "object", Namespace: "default"}},
		},
		{
			name:     "a custom resource stays unstructured",
			resource: metrics,
			obj:      metric.DeepCopy(),
			want:     metric,
		},
		{
			name:     "a ConfigMap redacts its sensitive metadata",
			resource: configMaps,
			obj:      &metav1.PartialObjectMetadata{ObjectMeta: sensitive()},
			want: &metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{
				Name:        "object",
				Namespace:   "default",
				Labels:      map[string]string{"app": "web"},
				Annotations: map[string]string{"kubectl.kubernetes.io/last-applied-configuration": "-"},
			}},
		},
		{
			name:     "a Secret drops its sensitive metadata",
			resource: secrets,
			obj:      &metav1.PartialObjectMetadata{ObjectMeta: sensitive()},
			want: &metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{
				Name:        "object",
				Namespace:   "default",
				Labels:      map[string]string{"app": "web"},
				Annotations: map[string]string{},
			}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.resource.legacyTransform()(tt.obj)
			require.NoError(t, err)
			if diff := cmp.Diff(tt.want, got); diff != "" {
				t.Errorf("transformed object mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

// TestBuiltInResourcesHaveGoTypes fails when the dedicated manifest pipeline cannot convert the objects of a built-in
// entry with a processor to the Go type that its processor reads.
func TestBuiltInResourcesHaveGoTypes(t *testing.T) {
	var unknown []string
	for _, r := range Resources() {
		if r.NewProcessor == nil || r.Watch.MetadataOnly || !r.Stored() || r.DerivedFrom != nil {
			continue
		}
		for _, version := range r.Versions {
			if gvk := (schema.GroupVersionKind{Group: r.Group, Version: version, Kind: r.Kind}); !typedScheme().Recognizes(gvk) {
				unknown = append(unknown, gvk.String())
			}
		}
	}
	if diff := cmp.Diff([]string(nil), unknown); diff != "" {
		t.Errorf("kinds without a Go type (-want +got):\n%s", diff)
	}
}

// TestSharedInformers checks that the pipelines get one informer for the same objects, and that a cluster-scoped
// resource ignores the namespace of the check.
func TestSharedInformers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		deploymentsGVR := appsv1.SchemeGroupVersion.WithResource("deployments")
		nodesGVR := schema.GroupVersionResource{Version: "v1", Resource: "nodes"}
		client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{deploymentsGVR: "DeploymentList", nodesGVR: "NodeList"})
		clients := collectors.InformerClients{Dynamic: client, Metadata: metafake.NewSimpleMetadataClient(metafake.NewTestScheme())}
		f := &collectors.OrchestratorInformerFactory{Shared: collectors.NewSharedInformers(clients, "default", 0)}

		informer := func(group, name string, clusterScoped bool) cache.SharedIndexInformer {
			r, found := Lookup(group, name)
			require.True(t, found)
			r.ClusterScoped = clusterScoped
			informer, err := r.NewInformer(f, r.GVR(r.Versions[0]))
			require.NoError(t, err)
			return informer
		}
		deployments := informer(utilTypes.DeploymentGroup, utilTypes.DeploymentName, false)
		nodes := informer(utilTypes.NodeGroup, utilTypes.NodeName, true)
		type sharing struct {
			SameDeployments, SameConfigMaps bool
			ListNamespaces                  map[string]string
		}
		got := sharing{
			SameDeployments: deployments == informer(utilTypes.DeploymentGroup, utilTypes.DeploymentName, false),
			// The ConfigMaps of Helm releases have another selector.
			SameConfigMaps: informer(utilTypes.ConfigMapGroup, utilTypes.ConfigMapName, false) == informer(utilTypes.ConfigMapGroup, utilTypes.HelmReleaseConfigMapName, false),
			ListNamespaces: map[string]string{},
		}

		stop := make(chan struct{})
		go deployments.Run(stop)
		go nodes.Run(stop)
		synctest.Wait()
		close(stop)
		synctest.Wait()
		for _, action := range client.Actions() {
			if action.GetVerb() == "list" {
				got.ListNamespaces[action.GetResource().Resource] = action.GetNamespace()
			}
		}

		want := sharing{SameDeployments: true, ListNamespaces: map[string]string{"deployments": "default", "nodes": ""}}
		if diff := cmp.Diff(want, got); diff != "" {
			t.Errorf("shared informers mismatch (-want +got):\n%s", diff)
		}
	})
}
