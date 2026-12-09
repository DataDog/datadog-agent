// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver && test

package collectors

import (
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic/dynamicinformer"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/tools/cache"
	"k8s.io/utils/ptr"
)

func TestToTyped(t *testing.T) {
	deployment := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "apps/v1",
		"kind":       "Deployment",
		"metadata":   map[string]interface{}{"name": "web", "namespace": "default", "uid": "uid-1"},
		"spec":       map[string]interface{}{"replicas": int64(3)},
	}}

	typed, err := toTyped(deployment)
	require.NoError(t, err)

	// Typed clients clear the type metadata, so the converted object has none either.
	expected := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "default", UID: "uid-1"},
		Spec:       appsv1.DeploymentSpec{Replicas: ptr.To[int32](3)},
	}
	assert.Empty(t, cmp.Diff(expected, typed))
}

func TestNewTypedSharedInformer(t *testing.T) {
	deployment := &appsv1.Deployment{
		TypeMeta:   metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"},
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "default", UID: "uid-1"},
		Spec:       appsv1.DeploymentSpec{Replicas: ptr.To[int32](3)},
	}
	client := dynamicfake.NewSimpleDynamicClient(NewTypedScheme(), deployment)
	factory := dynamicinformer.NewDynamicSharedInformerFactory(client, 0)

	informer := NewTypedSharedInformer(factory, appsv1.SchemeGroupVersion.WithResource("deployments"))
	stopCh := make(chan struct{})
	defer close(stopCh)
	factory.Start(stopCh)
	require.True(t, cache.WaitForCacheSync(stopCh, informer.HasSynced))

	expected := []interface{}{&appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "default", UID: "uid-1"},
		Spec:       appsv1.DeploymentSpec{Replicas: ptr.To[int32](3)},
	}}
	assert.Empty(t, cmp.Diff(expected, informer.GetStore().List()))
}

func TestToTypedKeepsTypedObjects(t *testing.T) {
	deployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "web"}}

	typed, err := toTyped(deployment)
	require.NoError(t, err)
	assert.Same(t, deployment, typed)
}

func TestToTypedFailsOnUnknownKind(t *testing.T) {
	custom := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "example.com/v1",
		"kind":       "Widget",
		"metadata":   map[string]interface{}{"name": "w"},
	}}

	_, err := toTyped(custom)
	assert.Error(t, err)
}
