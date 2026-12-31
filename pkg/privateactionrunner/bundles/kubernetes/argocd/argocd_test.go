// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package com_datadoghq_kubernetes_argocd

import (
	"context"
	"encoding/json"
	"testing"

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

type appOption func(map[string]interface{})

func newApp(namespace, name string, opts ...appOption) *unstructured.Unstructured {
	obj := map[string]interface{}{
		"apiVersion": "argoproj.io/v1alpha1",
		"kind":       "Application",
		"metadata": map[string]interface{}{
			"name":            name,
			"namespace":       namespace,
			"resourceVersion": "42",
		},
		"spec": map[string]interface{}{
			"project": "default",
			"source": map[string]interface{}{
				"repoURL":        "https://github.com/example/deploy.git",
				"path":           "apps/checkout",
				"targetRevision": "main",
			},
			"destination": map[string]interface{}{"server": "https://kubernetes.default.svc", "namespace": "checkout"},
		},
		"status": map[string]interface{}{
			"sync":   map[string]interface{}{"status": "Synced", "revision": "bbb"},
			"health": map[string]interface{}{"status": "Degraded"},
			"history": []interface{}{
				map[string]interface{}{"id": int64(3), "revision": "aaa", "deployedAt": "2026-12-01T00:00:00Z", "source": map[string]interface{}{"repoURL": "https://github.com/example/deploy.git", "path": "apps/checkout", "targetRevision": "main"}},
				map[string]interface{}{"id": int64(4), "revision": "bbb", "deployedAt": "2026-12-02T00:00:00Z", "source": map[string]interface{}{"repoURL": "https://github.com/example/deploy.git", "path": "apps/checkout", "targetRevision": "main"}},
			},
		},
	}
	for _, opt := range opts {
		opt(obj)
	}
	return &unstructured.Unstructured{Object: obj}
}

func withAutoSync(automated map[string]interface{}) appOption {
	return func(obj map[string]interface{}) {
		spec := obj["spec"].(map[string]interface{})
		spec["syncPolicy"] = map[string]interface{}{"automated": automated}
	}
}

func withOperation() appOption {
	return func(obj map[string]interface{}) {
		obj["operation"] = map[string]interface{}{"sync": map[string]interface{}{"revision": "ccc"}}
		obj["status"].(map[string]interface{})["operationState"] = map[string]interface{}{"phase": "Running"}
	}
}

func withAnnotations(annotations map[string]interface{}) appOption {
	return func(obj map[string]interface{}) {
		obj["metadata"].(map[string]interface{})["annotations"] = annotations
	}
}

func withLabels(labels map[string]interface{}) appOption {
	return func(obj map[string]interface{}) {
		obj["metadata"].(map[string]interface{})["labels"] = labels
	}
}

func newClient(objects ...runtime.Object) *dynamicfake.FakeDynamicClient {
	scheme := runtime.NewScheme()
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme,
		map[schema.GroupVersionResource]string{applicationResource: "ApplicationList"}, objects...)
}

func run(t *testing.T, client *dynamicfake.FakeDynamicClient, action string, inputs map[string]any) (interface{}, error) {
	t.Helper()
	bundle := newKubernetesArgoCD(client)
	handler := bundle.GetAction(action)
	require.NotNil(t, handler, "action %s is not registered", action)
	task := testhelpers.NewTestTask("id", "type", &types.Attributes{
		Name:     action,
		BundleID: "com.datadoghq.kubernetes.argocd",
		Inputs:   inputs,
		OrgId:    123,
	})
	return handler.Run(context.TODO(), task, &privateconnection.PrivateCredentials{Type: privateconnection.TokenAuthType})
}

// patches returns the merge patches sent to the API server, decoded.
func patches(t *testing.T, client *dynamicfake.FakeDynamicClient) []map[string]interface{} {
	t.Helper()
	var result []map[string]interface{}
	for _, action := range client.Actions() {
		patch, ok := action.(ktesting.PatchAction)
		if !ok {
			continue
		}
		require.Equal(t, typesv1.MergePatchType, patch.GetPatchType())
		require.Equal(t, applicationResource, patch.GetResource())
		var body map[string]interface{}
		require.NoError(t, json.Unmarshal(patch.GetPatch(), &body))
		result = append(result, body)
	}
	return result
}

func stored(t *testing.T, client *dynamicfake.FakeDynamicClient, namespace, name string) *unstructured.Unstructured {
	t.Helper()
	app, err := client.Resource(applicationResource).Namespace(namespace).Get(context.TODO(), name, metav1.GetOptions{})
	require.NoError(t, err)
	return app
}

func TestGetApplication(t *testing.T) {
	client := newClient(newApp("argocd", "checkout",
		withAutoSync(map[string]interface{}{"prune": true, "selfHeal": true}),
		withAnnotations(map[string]interface{}{trackingAnnotation: "root:argoproj.io/Application:argocd/checkout"}),
		withLabels(map[string]interface{}{"team": "payments"}),
	))

	out, err := run(t, client, "getApplication", map[string]any{"name": "checkout"})
	require.NoError(t, err)
	got := out.(*GetApplicationOutputs).Application

	assert.Equal(t, "argocd", got.Namespace)
	assert.Equal(t, []string{"https://github.com/example/deploy.git"}, got.RepoURLs)
	assert.Equal(t, []string{"apps/checkout"}, got.Paths)
	assert.Equal(t, []string{"main"}, got.TargetRevisions)
	assert.Equal(t, "Synced", got.SyncStatus)
	assert.Equal(t, "Degraded", got.HealthStatus)
	assert.Equal(t, AutoSync{Enabled: true, Prune: true, SelfHeal: true}, got.AutoSync)
	assert.False(t, got.OperationInProgress)
	require.Len(t, got.History, 2)
	assert.Equal(t, int64(4), got.History[1].ID)
	assert.Equal(t, "payments", got.Labels["team"])
	require.NotNil(t, got.ManagedBy)
	assert.Equal(t, "argocd/root", got.ManagedBy.Ref)
	assert.Equal(t, "certain", got.ManagedBy.Confidence)
}

func TestGetApplicationNotFound(t *testing.T) {
	_, err := run(t, newClient(), "getApplication", map[string]any{"name": "missing"})
	assert.ErrorContains(t, err, `Argo CD application "missing" not found`)
}

func TestListApplications(t *testing.T) {
	client := newClient(newApp("argocd", "a"), newApp("argocd", "b"), newApp("other", "c"))
	out, err := run(t, client, "listApplications", map[string]any{})
	require.NoError(t, err)
	assert.Len(t, out.(*ListApplicationsOutputs).Applications, 2)
}

func TestSync(t *testing.T) {
	client := newClient(newApp("argocd", "checkout"))

	out, err := run(t, client, "sync", map[string]any{"name": "checkout", "prune": true})
	require.NoError(t, err)
	assert.Equal(t, "sync started", out.(*MutationOutputs).Message)

	sent := patches(t, client)
	require.Len(t, sent, 1)
	assert.Equal(t, "42", sent[0]["metadata"].(map[string]interface{})["resourceVersion"])
	op := sent[0]["operation"].(map[string]interface{})
	assert.Equal(t, map[string]interface{}{"username": initiatedBy}, op["initiatedBy"])
	syncOp := op["sync"].(map[string]interface{})
	assert.Equal(t, true, syncOp["prune"])
	assert.Equal(t, "apps/checkout", syncOp["source"].(map[string]interface{})["path"])
	assert.NotContains(t, syncOp, "revision")

	app := stored(t, client, "argocd", "checkout")
	_, found, _ := unstructured.NestedMap(app.Object, "operation", "sync")
	assert.True(t, found)
}

func TestSyncRefusals(t *testing.T) {
	tests := []struct {
		name    string
		app     *unstructured.Unstructured
		inputs  map[string]any
		wantErr string
	}{
		{"operation in progress", newApp("argocd", "checkout", withOperation()), map[string]any{"name": "checkout"}, "another operation is already in progress"},
		{"other revision under auto-sync", newApp("argocd", "checkout", withAutoSync(map[string]interface{}{})), map[string]any{"name": "checkout", "revision": "v1"}, "cannot sync to v1: auto-sync is set to main"},
		{"missing name", newApp("argocd", "checkout"), map[string]any{}, "name is required"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			client := newClient(tc.app)
			_, err := run(t, client, "sync", tc.inputs)
			assert.ErrorContains(t, err, tc.wantErr)
			assert.Empty(t, patches(t, client))
		})
	}
}

func TestSyncOtherRevisionWhenAutoSyncDisabledExplicitly(t *testing.T) {
	client := newClient(newApp("argocd", "checkout", withAutoSync(map[string]interface{}{"enabled": false})))
	_, err := run(t, client, "sync", map[string]any{"name": "checkout", "revision": "v1"})
	require.NoError(t, err)
	assert.Equal(t, "v1", patches(t, client)[0]["operation"].(map[string]interface{})["sync"].(map[string]interface{})["revision"])
}

func TestRefresh(t *testing.T) {
	client := newClient(newApp("argocd", "checkout"))
	_, err := run(t, client, "refresh", map[string]any{"name": "checkout", "hard": true})
	require.NoError(t, err)
	assert.Equal(t, "hard", stored(t, client, "argocd", "checkout").GetAnnotations()[refreshAnnotation])
}

func TestTerminateOperation(t *testing.T) {
	client := newClient(newApp("argocd", "checkout", withOperation()))
	_, err := run(t, client, "terminateOperation", map[string]any{"name": "checkout"})
	require.NoError(t, err)
	phase, _, _ := unstructured.NestedString(stored(t, client, "argocd", "checkout").Object, "status", "operationState", "phase")
	assert.Equal(t, "Terminating", phase)

	idle := newClient(newApp("argocd", "checkout"))
	_, err = run(t, idle, "terminateOperation", map[string]any{"name": "checkout"})
	assert.ErrorContains(t, err, "no operation is in progress")
}

func TestSetAutoSync(t *testing.T) {
	t.Run("turns off", func(t *testing.T) {
		client := newClient(newApp("argocd", "checkout", withAutoSync(map[string]interface{}{"selfHeal": true})))
		out, err := run(t, client, "setAutoSync", map[string]any{"name": "checkout", "enabled": false})
		require.NoError(t, err)
		assert.False(t, out.(*MutationOutputs).RevertedByController)
		_, found, _ := unstructured.NestedMap(stored(t, client, "argocd", "checkout").Object, "spec", "syncPolicy", "automated")
		assert.False(t, found)
	})
	t.Run("turns on and re-enables an explicitly disabled policy", func(t *testing.T) {
		client := newClient(newApp("argocd", "checkout", withAutoSync(map[string]interface{}{"enabled": false, "prune": true})))
		out, err := run(t, client, "setAutoSync", map[string]any{"name": "checkout", "enabled": true, "selfHeal": true})
		require.NoError(t, err)
		assert.Equal(t, AutoSync{Enabled: true, Prune: true, SelfHeal: true}, out.(*MutationOutputs).Application.AutoSync)
	})
	t.Run("reports a parent app that will revert it", func(t *testing.T) {
		client := newClient(
			newApp("argocd", "checkout", withAutoSync(map[string]interface{}{}), withAnnotations(map[string]interface{}{trackingAnnotation: "root:argoproj.io/Application:argocd/checkout"})),
			newApp("argocd", "root", withAutoSync(map[string]interface{}{"selfHeal": true})),
		)
		out, err := run(t, client, "setAutoSync", map[string]any{"name": "checkout", "enabled": false})
		require.NoError(t, err)
		assert.True(t, out.(*MutationOutputs).RevertedByController)
		assert.Contains(t, out.(*MutationOutputs).RevertReason, "argocd/root")
	})
	t.Run("refuses when asked to and a parent app will revert it", func(t *testing.T) {
		client := newClient(
			newApp("argocd", "checkout", withAutoSync(map[string]interface{}{}), withLabels(map[string]interface{}{instanceLabel: "root"})),
			newApp("argocd", "root", withAutoSync(map[string]interface{}{})),
		)
		_, err := run(t, client, "setAutoSync", map[string]any{"name": "checkout", "enabled": false, "failIfReverted": true})
		assert.ErrorContains(t, err, "auto-sync was not changed")
		assert.Empty(t, patches(t, client))
	})
	t.Run("parent without auto-sync does not revert", func(t *testing.T) {
		client := newClient(
			newApp("argocd", "checkout", withAutoSync(map[string]interface{}{}), withLabels(map[string]interface{}{instanceLabel: "root"})),
			newApp("argocd", "root"),
		)
		out, err := run(t, client, "setAutoSync", map[string]any{"name": "checkout", "enabled": false, "failIfReverted": true})
		require.NoError(t, err)
		assert.False(t, out.(*MutationOutputs).RevertedByController)
	})
}

func TestRollback(t *testing.T) {
	t.Run("rolls back to a history entry", func(t *testing.T) {
		client := newClient(newApp("argocd", "checkout"))
		_, err := run(t, client, "rollback", map[string]any{"name": "checkout", "id": 3})
		require.NoError(t, err)
		syncOp := patches(t, client)[0]["operation"].(map[string]interface{})["sync"].(map[string]interface{})
		assert.Equal(t, "aaa", syncOp["revision"])
		assert.Equal(t, map[string]interface{}{"apply": map[string]interface{}{}}, syncOp["syncStrategy"])
	})
	t.Run("refuses under auto-sync", func(t *testing.T) {
		client := newClient(newApp("argocd", "checkout", withAutoSync(map[string]interface{}{})))
		_, err := run(t, client, "rollback", map[string]any{"name": "checkout", "id": 3})
		assert.ErrorContains(t, err, "auto-sync is enabled")
		assert.ErrorIs(t, err, errAutoSyncEnabled)
		assert.Empty(t, patches(t, client))
	})
	t.Run("turns auto-sync off in the same write when asked", func(t *testing.T) {
		client := newClient(newApp("argocd", "checkout", withAutoSync(map[string]interface{}{})))
		out, err := run(t, client, "rollback", map[string]any{"name": "checkout", "id": 3, "disableAutoSync": true})
		require.NoError(t, err)
		sent := patches(t, client)
		require.Len(t, sent, 1)
		assert.Nil(t, sent[0]["spec"].(map[string]interface{})["syncPolicy"].(map[string]interface{})["automated"])
		assert.Contains(t, out.(*MutationOutputs).Message, "auto-sync was turned off")
		assert.False(t, out.(*MutationOutputs).Application.AutoSync.Enabled)
	})
	t.Run("rollback-aware auto-sync records the revision rolled back from", func(t *testing.T) {
		client := newClient(newApp("argocd", "checkout", withAutoSync(map[string]interface{}{"rollbackAware": true})))
		_, err := run(t, client, "rollback", map[string]any{"name": "checkout", "id": 3})
		require.NoError(t, err)
		sent := patches(t, client)
		syncOp := sent[0]["operation"].(map[string]interface{})["sync"].(map[string]interface{})
		assert.Equal(t, "bbb", syncOp["rolledBackFromRevision"])
		assert.NotContains(t, sent[0], "spec")
	})
	t.Run("reports a parent app that will turn auto-sync back on", func(t *testing.T) {
		client := newClient(
			newApp("argocd", "checkout", withAutoSync(map[string]interface{}{}), withAnnotations(map[string]interface{}{trackingAnnotation: "team-apps_root:argoproj.io/Application:argocd/checkout"})),
			newApp("team-apps", "root", withAutoSync(map[string]interface{}{"selfHeal": true})),
		)
		out, err := run(t, client, "rollback", map[string]any{"name": "checkout", "id": 3, "disableAutoSync": true})
		require.NoError(t, err)
		assert.True(t, out.(*MutationOutputs).RevertedByController)
		assert.Contains(t, out.(*MutationOutputs).RevertReason, "team-apps/root")
	})
	t.Run("unknown history id", func(t *testing.T) {
		client := newClient(newApp("argocd", "checkout"))
		_, err := run(t, client, "rollback", map[string]any{"name": "checkout", "id": 99})
		assert.ErrorContains(t, err, "has no deployment with id 99")
	})
	t.Run("id is required", func(t *testing.T) {
		_, err := run(t, newClient(newApp("argocd", "checkout")), "rollback", map[string]any{"name": "checkout"})
		assert.ErrorContains(t, err, "id is required")
	})
	t.Run("operation in progress", func(t *testing.T) {
		_, err := run(t, newClient(newApp("argocd", "checkout", withOperation())), "rollback", map[string]any{"name": "checkout", "id": 3})
		assert.ErrorIs(t, err, errOperationInProgress)
	})
}

func TestParentFromTrackingID(t *testing.T) {
	ref, ok := parentFromTrackingID("root:argoproj.io/Application:argocd/child", "argocd")
	assert.True(t, ok)
	assert.Equal(t, ApplicationRef{Namespace: "argocd", Name: "root"}, ref)

	ref, ok = parentFromTrackingID("apps_root:argoproj.io/Application:apps/child", "argocd")
	assert.True(t, ok)
	assert.Equal(t, ApplicationRef{Namespace: "apps", Name: "root"}, ref)

	_, ok = parentFromTrackingID("garbage", "argocd")
	assert.False(t, ok)
}

func TestManagedByIgnoresSelfInstanceLabel(t *testing.T) {
	app := newApp("argocd", "checkout", withLabels(map[string]interface{}{instanceLabel: "checkout"}))
	assert.Nil(t, managedByOf(app))
}
