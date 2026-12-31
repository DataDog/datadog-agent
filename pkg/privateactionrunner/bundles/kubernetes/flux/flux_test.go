// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package com_datadoghq_kubernetes_flux

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	typesv1 "k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	ktesting "k8s.io/client-go/testing"

	testhelpers "github.com/DataDog/datadog-agent/pkg/privateactionrunner/bundle-support/test"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/libs/privateconnection"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/types"
)

var fixedNow = time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)

const fixedToken = "2026-12-28T12:00:00Z"

func newObject(kind, namespace, name string, spec map[string]interface{}, mutate ...func(*unstructured.Unstructured)) *unstructured.Unstructured {
	gvr := kinds[kind]
	obj := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": gvr.GroupVersion().String(),
		"kind":       kind,
		"metadata":   map[string]interface{}{"name": name, "namespace": namespace},
		"spec":       spec,
		"status": map[string]interface{}{
			"lastAppliedRevision": "main@sha1:abc",
			"conditions": []interface{}{
				map[string]interface{}{"type": "Ready", "status": "False", "reason": "ReconciliationFailed", "message": "boom"},
			},
		},
	}}
	for _, m := range mutate {
		m(obj)
	}
	return obj
}

func kustomization(name string, mutate ...func(*unstructured.Unstructured)) *unstructured.Unstructured {
	return newObject("Kustomization", "flux-system", name, map[string]interface{}{
		"path":      "./apps/checkout",
		"sourceRef": map[string]interface{}{"kind": "GitRepository", "name": "deploy"},
	}, mutate...)
}

func newClient(objects ...runtime.Object) *dynamicfake.FakeDynamicClient {
	listKinds := map[schema.GroupVersionResource]string{}
	for kind, gvr := range kinds {
		listKinds[gvr] = kind + "List"
	}
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), listKinds, objects...)
}

func run(t *testing.T, client *dynamicfake.FakeDynamicClient, action string, inputs map[string]any) (interface{}, error) {
	t.Helper()
	handler := newKubernetesFlux(clientProvider{client: client, now: func() time.Time { return fixedNow }}).GetAction(action)
	require.NotNil(t, handler, "action %s is not registered", action)
	task := testhelpers.NewTestTask("id", "type", &types.Attributes{
		Name:     action,
		BundleID: "com.datadoghq.kubernetes.flux",
		Inputs:   inputs,
		OrgId:    123,
	})
	return handler.Run(context.TODO(), task, &privateconnection.PrivateCredentials{Type: privateconnection.TokenAuthType})
}

type sentPatch struct {
	resource schema.GroupVersionResource
	name     string
	body     map[string]interface{}
}

func patches(t *testing.T, client *dynamicfake.FakeDynamicClient) []sentPatch {
	t.Helper()
	var result []sentPatch
	for _, action := range client.Actions() {
		p, ok := action.(ktesting.PatchAction)
		if !ok {
			continue
		}
		require.Equal(t, typesv1.MergePatchType, p.GetPatchType())
		var body map[string]interface{}
		require.NoError(t, json.Unmarshal(p.GetPatch(), &body))
		result = append(result, sentPatch{p.GetResource(), p.GetName(), body})
	}
	return result
}

func annotation(t *testing.T, client *dynamicfake.FakeDynamicClient, kind, name, key string) string {
	t.Helper()
	obj, err := client.Resource(kinds[kind]).Namespace("flux-system").Get(context.TODO(), name, metav1.GetOptions{})
	require.NoError(t, err)
	return obj.GetAnnotations()[key]
}

func withLabels(labels map[string]string) func(*unstructured.Unstructured) {
	return func(u *unstructured.Unstructured) { u.SetLabels(labels) }
}

func withSuspend(u *unstructured.Unstructured) {
	_ = unstructured.SetNestedField(u.Object, true, "spec", "suspend")
}

func withSuspendOwnedBy(manager string) func(*unstructured.Unstructured) {
	return func(u *unstructured.Unstructured) {
		u.SetManagedFields([]metav1.ManagedFieldsEntry{{
			Manager:   manager,
			Operation: metav1.ManagedFieldsOperationApply,
			FieldsV1:  &metav1.FieldsV1{Raw: []byte(`{"f:spec":{"f:path":{},"f:suspend":{}}}`)},
		}})
	}
}

func TestGetResource(t *testing.T) {
	client := newClient(kustomization("checkout", withLabels(map[string]string{
		kustomizationNameLabel:      "apps",
		kustomizationNamespaceLabel: "flux-system",
	})))
	out, err := run(t, client, "getResource", map[string]any{"kind": "Kustomization", "name": "checkout"})
	require.NoError(t, err)
	s := out.(*GetResourceOutputs).Summary
	assert.Equal(t, "False", s.Ready)
	assert.Equal(t, "ReconciliationFailed", s.ReadyReason)
	assert.Equal(t, "main@sha1:abc", s.LastAppliedRevision)
	assert.Equal(t, &SourceRef{Kind: "GitRepository", Name: "deploy", Namespace: "flux-system"}, s.SourceRef)
	require.NotNil(t, s.ManagedBy)
	assert.Equal(t, "flux-system/apps", s.ManagedBy.Ref)
}

func TestGetResourceHelmReleaseSource(t *testing.T) {
	hr := newObject("HelmRelease", "flux-system", "redis", map[string]interface{}{
		"chart": map[string]interface{}{"spec": map[string]interface{}{
			"chart":     "redis",
			"sourceRef": map[string]interface{}{"kind": "HelmRepository", "name": "bitnami", "namespace": "sources"},
		}},
	})
	out, err := run(t, newClient(hr), "getResource", map[string]any{"kind": "HelmRelease", "name": "redis"})
	require.NoError(t, err)
	s := out.(*GetResourceOutputs).Summary
	assert.Equal(t, "redis", s.Chart)
	assert.Equal(t, &SourceRef{Kind: "HelmRepository", Name: "bitnami", Namespace: "sources"}, s.SourceRef)
}

func TestInputValidation(t *testing.T) {
	_, err := run(t, newClient(), "getResource", map[string]any{"kind": "Deployment", "name": "x"})
	assert.ErrorContains(t, err, `unsupported Flux kind "Deployment"`)
	_, err = run(t, newClient(), "getResource", map[string]any{"name": "x"})
	assert.ErrorContains(t, err, "kind is required")
	_, err = run(t, newClient(), "getResource", map[string]any{"kind": "Kustomization"})
	assert.ErrorContains(t, err, "name is required")
	_, err = run(t, newClient(), "getResource", map[string]any{"kind": "Kustomization", "name": "missing"})
	assert.ErrorContains(t, err, "not found")
}

func TestListResources(t *testing.T) {
	client := newClient(kustomization("a"), kustomization("b"))
	out, err := run(t, client, "listResources", map[string]any{"kind": "Kustomization"})
	require.NoError(t, err)
	assert.Len(t, out.(*ListResourcesOutputs).Items, 2)
}

func TestReconcile(t *testing.T) {
	t.Run("annotates the object", func(t *testing.T) {
		client := newClient(kustomization("checkout"))
		_, err := run(t, client, "reconcile", map[string]any{"kind": "Kustomization", "name": "checkout"})
		require.NoError(t, err)
		sent := patches(t, client)
		require.Len(t, sent, 1)
		assert.Equal(t, kinds["Kustomization"], sent[0].resource)
		assert.Equal(t, fixedToken, annotation(t, client, "Kustomization", "checkout", requestedAtAnnotation))
	})
	t.Run("reconciles the source first", func(t *testing.T) {
		source := newObject("GitRepository", "flux-system", "deploy", map[string]interface{}{"url": "https://example.com/deploy.git"})
		client := newClient(kustomization("checkout"), source)
		out, err := run(t, client, "reconcile", map[string]any{"kind": "Kustomization", "name": "checkout", "withSource": true})
		require.NoError(t, err)
		sent := patches(t, client)
		require.Len(t, sent, 2)
		assert.Equal(t, kinds["GitRepository"], sent[0].resource)
		assert.Equal(t, kinds["Kustomization"], sent[1].resource)
		assert.Equal(t, fixedToken, annotation(t, client, "GitRepository", "deploy", requestedAtAnnotation))
		assert.Contains(t, out.(*MutationOutputs).Message, "GitRepository flux-system/deploy")
	})
	t.Run("forces a HelmRelease", func(t *testing.T) {
		client := newClient(newObject("HelmRelease", "flux-system", "redis", map[string]interface{}{}))
		_, err := run(t, client, "reconcile", map[string]any{"kind": "HelmRelease", "name": "redis", "force": true, "reset": true})
		require.NoError(t, err)
		for _, key := range []string{requestedAtAnnotation, forceAtAnnotation, resetAtAnnotation} {
			assert.Equal(t, fixedToken, annotation(t, client, "HelmRelease", "redis", key), key)
		}
	})
	t.Run("force is HelmRelease only", func(t *testing.T) {
		_, err := run(t, newClient(kustomization("checkout")), "reconcile", map[string]any{"kind": "Kustomization", "name": "checkout", "force": true})
		assert.ErrorContains(t, err, "HelmRelease only")
	})
	t.Run("refuses a suspended object", func(t *testing.T) {
		client := newClient(kustomization("checkout", withSuspend))
		_, err := run(t, client, "reconcile", map[string]any{"kind": "Kustomization", "name": "checkout"})
		assert.ErrorContains(t, err, "is suspended")
		assert.Empty(t, patches(t, client))
	})
}

func TestSuspendAndResume(t *testing.T) {
	t.Run("suspend", func(t *testing.T) {
		client := newClient(kustomization("checkout"))
		out, err := run(t, client, "suspend", map[string]any{"kind": "Kustomization", "name": "checkout"})
		require.NoError(t, err)
		assert.True(t, out.(*MutationOutputs).Object.Suspended)
		assert.False(t, out.(*MutationOutputs).RevertedByController)
	})
	t.Run("resume also requests a reconciliation", func(t *testing.T) {
		client := newClient(kustomization("checkout", withSuspend))
		out, err := run(t, client, "resume", map[string]any{"kind": "Kustomization", "name": "checkout"})
		require.NoError(t, err)
		assert.False(t, out.(*MutationOutputs).Object.Suspended)
		assert.Equal(t, fixedToken, annotation(t, client, "Kustomization", "checkout", requestedAtAnnotation))
	})
	t.Run("reports a parent Kustomization that sets suspend from Git", func(t *testing.T) {
		client := newClient(kustomization("checkout",
			withLabels(map[string]string{kustomizationNameLabel: "apps", kustomizationNamespaceLabel: "flux-system"}),
			withSuspendOwnedBy("kustomize-controller"),
		))
		out, err := run(t, client, "suspend", map[string]any{"kind": "Kustomization", "name": "checkout"})
		require.NoError(t, err)
		assert.True(t, out.(*MutationOutputs).RevertedByController)
		assert.Contains(t, out.(*MutationOutputs).RevertReason, "flux-system/apps")
	})
	t.Run("refuses when asked to and the parent would revert it", func(t *testing.T) {
		client := newClient(kustomization("checkout",
			withLabels(map[string]string{kustomizationNameLabel: "apps"}),
			withSuspendOwnedBy("kustomize-controller"),
		))
		_, err := run(t, client, "suspend", map[string]any{"kind": "Kustomization", "name": "checkout", "failIfReverted": true})
		assert.ErrorContains(t, err, "was not changed")
		assert.Empty(t, patches(t, client))
	})
	t.Run("parent that does not set suspend does not revert it", func(t *testing.T) {
		client := newClient(kustomization("checkout",
			withLabels(map[string]string{kustomizationNameLabel: "apps"}),
			withSuspendOwnedBy("flux-client-side-apply"),
		))
		out, err := run(t, client, "suspend", map[string]any{"kind": "Kustomization", "name": "checkout", "failIfReverted": true})
		require.NoError(t, err)
		assert.False(t, out.(*MutationOutputs).RevertedByController)
	})
}
