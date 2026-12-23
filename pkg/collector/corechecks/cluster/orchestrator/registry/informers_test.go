// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver && test

package registry

import (
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/require"
	apiextensionsfake "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset/fake"
	apiextensionsinformers "k8s.io/apiextensions-apiserver/pkg/client/informers/externalversions"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	vpafake "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/client/clientset/versioned/fake"
	vpai "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/client/informers/externalversions"
	"k8s.io/client-go/dynamic/dynamicinformer"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"
	metafake "k8s.io/client-go/metadata/fake"
	"k8s.io/client-go/metadata/metadatainformer"

	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/collectors"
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
