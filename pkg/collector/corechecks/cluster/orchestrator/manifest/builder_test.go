// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver && test

package manifest

import (
	stdjson "encoding/json"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	model "github.com/DataDog/agent-payload/v5/process"
	taggerfxmock "github.com/DataDog/datadog-agent/comp/core/tagger/fx-mock"
	taggertypes "github.com/DataDog/datadog-agent/comp/core/tagger/types"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/discovery"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/registry"
	"github.com/DataDog/datadog-agent/pkg/orchestrator"
	"github.com/DataDog/datadog-agent/pkg/redact"
)

func TestBuild(t *testing.T) {
	orchestrator.KubernetesResourceCache.Flush()
	defer orchestrator.KubernetesResourceCache.Flush()

	kind := Kind{Key: "deployments.apps", Group: "apps", Resource: "deployments", Kind: "Deployment", APIVersion: "apps/v1"}
	deployment := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "apps/v1",
		"kind":       "Deployment",
		"metadata": map[string]interface{}{
			"name":            "app",
			"namespace":       "default",
			"uid":             "uid-1",
			"resourceVersion": "1",
			"annotations": map[string]interface{}{
				"kubectl.kubernetes.io/last-applied-configuration": "{}",
				"team": "containers",
			},
		},
	}}
	_, err := Trim(deployment)
	require.NoError(t, err)
	fakeTagger := taggerfxmock.SetupFakeTagger(t)
	fakeTagger.SetTags(taggertypes.NewEntityID(taggertypes.KubernetesDeployment, "default/app"), "test", []string{"team:from-label"}, nil, nil, nil)
	builder := NewBuilder(NewTagger(fakeTagger), nil)

	m, ok := builder.Build(kind, deployment, false)
	require.True(t, ok)
	want := &model.Manifest{
		Uid:             "uid-1",
		ResourceVersion: "1",
		Content:         []byte(`{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"annotations":{"kubectl.kubernetes.io/last-applied-configuration":"-","team":"containers"},"name":"app","namespace":"default","resourceVersion":"1","uid":"uid-1"}}`),
		Version:         "v1",
		ContentType:     "json",
		Tags:            []string{"team:from-label"},
		Kind:            "Deployment",
		ApiVersion:      "apps/v1",
	}
	require.Empty(t, cmp.Diff(want, m, cmpopts.IgnoreUnexported(model.Manifest{})))

	_, ok = builder.Build(kind, deployment, false)
	require.False(t, ok, "an unchanged object is not sent again")

	m, ok = builder.Build(kind, deployment, true)
	require.True(t, ok, "a deleted object is always sent")
	require.True(t, m.IsTerminated)
	_, ok = builder.Build(kind, deployment, false)
	require.False(t, ok, "a deleted object leaves the cache unchanged")
}

func TestBuildMetadata(t *testing.T) {
	orchestrator.KubernetesResourceCache.Flush()
	defer orchestrator.KubernetesResourceCache.Flush()

	kind := Kind{Key: "secrets", Kind: "Secret", APIVersion: "v1", Metadata: true}
	secret := &metav1.PartialObjectMetadata{
		TypeMeta:   metav1.TypeMeta{Kind: "PartialObjectMetadata", APIVersion: "meta.k8s.io/v1"},
		ObjectMeta: metav1.ObjectMeta{Name: "token", Namespace: "default", UID: "uid-2", ResourceVersion: "7"},
	}

	m, ok := NewBuilder(nil, nil).Build(kind, secret, false)
	require.True(t, ok)
	want := &model.Manifest{
		Uid:             "uid-2",
		ResourceVersion: "7",
		Content:         []byte(`{"kind":"Secret","apiVersion":"v1","metadata":{"name":"token","namespace":"default","uid":"uid-2","resourceVersion":"7","creationTimestamp":null}}`),
		Version:         "v1",
		ContentType:     "json",
		Kind:            "Secret",
		ApiVersion:      "v1",
		IsMetadata:      true,
	}
	require.Empty(t, cmp.Diff(want, m, cmpopts.IgnoreUnexported(model.Manifest{})), "the metadata API kind is replaced by the kind of the resource")
}

func TestBuildDerived(t *testing.T) {
	orchestrator.KubernetesResourceCache.Flush()
	defer orchestrator.KubernetesResourceCache.Flush()

	kind := Kind{Key: "clusters.virtual.datadoghq.com", Group: "virtual.datadoghq.com", Resource: "clusters", Kind: "Cluster", APIVersion: "virtual.datadoghq.com/v1"}
	cluster := &Derived{UID: "cluster-id", ResourceVersion: "42", Content: map[string]int{"nodeCount": 3}}

	m, ok := NewBuilder(NewTagger(taggerfxmock.SetupFakeTagger(t)), nil).Build(kind, cluster, false)
	require.True(t, ok)
	want := &model.Manifest{
		Uid:             "cluster-id",
		ResourceVersion: "42",
		Content:         []byte(`{"nodeCount":3}`),
		Version:         "v1",
		ContentType:     "json",
		Kind:            "Cluster",
		ApiVersion:      "virtual.datadoghq.com/v1",
	}
	require.Empty(t, cmp.Diff(want, m, cmpopts.IgnoreUnexported(model.Manifest{})), "the content of a derived object is sent as is")
}

func TestBuildFailureIsRetried(t *testing.T) {
	orchestrator.KubernetesResourceCache.Flush()
	defer orchestrator.KubernetesResourceCache.Flush()

	kind := Kind{Key: "clusters.virtual.datadoghq.com", Kind: "Cluster"}
	invalid := &Derived{UID: "cluster-id", ResourceVersion: "42", Content: make(chan int)}

	_, ok := NewBuilder(nil, nil).Build(kind, invalid, false)
	require.False(t, ok)
	require.False(t, orchestrator.IsManifestSent(kind.Key, invalid.UID, invalid.ResourceVersion), "a manifest that fails to build is tried again")
}

func TestBuildPanicIsContained(t *testing.T) {
	orchestrator.KubernetesResourceCache.Flush()
	defer orchestrator.KubernetesResourceCache.Flush()

	obj := &unstructured.Unstructured{Object: map[string]interface{}{}}
	obj.SetUID("uid-1")
	kind := Kind{Key: "widgets.example.com", Kind: "Widget", Hook: registry.Hook{NodeName: func(*unstructured.Unstructured) string { panic("unexpected content") }}}

	m, ok := NewBuilder(nil, nil).Build(kind, obj, false)
	require.False(t, ok, "the object is skipped, so that the others are still sent")
	require.Nil(t, m)
	require.False(t, orchestrator.IsManifestSent(kind.Key, obj.GetUID(), obj.GetResourceVersion()))
}

func TestBuildVersionedTags(t *testing.T) {
	orchestrator.KubernetesResourceCache.Flush()
	defer orchestrator.KubernetesResourceCache.Flush()

	pods, found := registry.Lookup("", "pods")
	require.True(t, found)
	kind := KindOf(discovery.Target{Resource: pods, GVR: schema.GroupVersionResource{Version: "v1", Resource: "pods"}, Kind: "Pod", Namespaced: true})
	pod := &unstructured.Unstructured{Object: map[string]interface{}{}}
	pod.SetName("app")
	pod.SetUID("uid-1")
	pod.SetResourceVersion("1")
	fakeTagger := taggerfxmock.SetupFakeTagger(t)
	setTags := func(tags ...string) {
		fakeTagger.SetTags(taggertypes.NewEntityID(taggertypes.KubernetesPodUID, "uid-1"), "test", tags, nil, nil, nil)
	}
	builder := NewBuilder(NewTagger(fakeTagger), nil)

	setTags("a:1", "b:2")
	first, ok := builder.Build(kind, pod, false)
	require.True(t, ok)
	setTags("b:2", "a:1")
	_, ok = builder.Build(kind, pod, false)
	require.False(t, ok, "the order of the tags does not matter")

	setTags("a:1", "b:2", "kube_autoscaler_kind:horizontalpodautoscaler")
	second, ok := builder.Build(kind, pod, false)
	require.True(t, ok, "new tags are sent at once")
	require.NotEqual(t, first.ResourceVersion, second.ResourceVersion)
	require.ElementsMatch(t, []string{"a:1", "b:2", "kube_autoscaler_kind:horizontalpodautoscaler"}, second.Tags)
}

func TestBuildScrubs(t *testing.T) {
	// A pod template and a reference, like those that a ControllerRevision and a Deployment hold.
	content := func() map[string]interface{} {
		return map[string]interface{}{
			"secretName": "app-token",
			"template": map[string]interface{}{"spec": map[string]interface{}{"containers": []interface{}{
				map[string]interface{}{"name": "app", "env": []interface{}{map[string]interface{}{"name": "DB_PASSWORD", "value": "hunter2"}}},
			}}},
		}
	}
	const containers = `"template":{"spec":{"containers":[{"env":[{"name":"DB_PASSWORD","value":"********"}],"name":"app"}]}}`

	deployments, found := registry.Lookup("apps", "deployments")
	require.True(t, found)
	rollouts, found := registry.Lookup(registry.ArgoAPIGroup, "rollouts")
	require.True(t, found)

	for _, tc := range []struct {
		resource registry.Resource
		kind     string
		field    string
		want     string
	}{
		{deployments, "Deployment", "spec", `{"secretName":"app-token",` + containers + `}`},
		{rollouts, "Rollout", "spec", `{"secretName":"********",` + containers + `}`},
		{registry.Unlisted("apps", "controllerrevisions", "v1"), "ControllerRevision", "data", `{"secretName":"********",` + containers + `}`},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			orchestrator.KubernetesResourceCache.Flush()
			defer orchestrator.KubernetesResourceCache.Flush()

			gvr := schema.GroupVersionResource{Group: tc.resource.Group, Version: tc.resource.Versions[0], Resource: tc.resource.Resource}
			kind := KindOf(discovery.Target{Resource: tc.resource, GVR: gvr, Kind: tc.kind, Namespaced: true})
			obj := &unstructured.Unstructured{Object: map[string]interface{}{tc.field: content()}}
			obj.SetAPIVersion(kind.APIVersion)
			obj.SetKind(tc.kind)

			m, ok := NewBuilder(nil, redact.NewDefaultDataScrubber()).Build(kind, obj, false)
			require.True(t, ok)
			var got map[string]stdjson.RawMessage
			require.NoError(t, stdjson.Unmarshal(m.Content, &got))
			require.JSONEq(t, tc.want, string(got[tc.field]), "only the content of known kinds keeps its references")
		})
	}
}

// TestBuildScrubsGenericResource checks that the JSON inside a DatadogGenericResource is scrubbed too, in a copy.
func TestBuildScrubsGenericResource(t *testing.T) {
	orchestrator.KubernetesResourceCache.Flush()
	defer orchestrator.KubernetesResourceCache.Flush()

	resource, found := registry.Lookup(registry.DatadogAPIGroup, "datadoggenericresources")
	require.True(t, found)
	gvr := schema.GroupVersionResource{Group: resource.Group, Version: resource.Versions[0], Resource: resource.Resource}
	kind := KindOf(discovery.Target{Resource: resource, GVR: gvr, Kind: "DatadogGenericResource", Namespaced: true})
	obj := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": kind.APIVersion,
		"kind":       kind.Kind,
		"spec":       map[string]interface{}{"type": "monitor", "jsonSpec": `{"arbitrary":"opaque","password":"hunter2"}`},
	}}
	original := obj.DeepCopy()

	m, ok := NewBuilder(nil, redact.NewDefaultDataScrubber()).Build(kind, obj, false)
	require.True(t, ok)
	want := original.DeepCopy()
	want.Object["spec"].(map[string]interface{})["jsonSpec"] = `{"arbitrary":"opaque","password":"********"}`
	got := &unstructured.Unstructured{}
	require.NoError(t, stdjson.Unmarshal(m.Content, &got.Object))
	require.Empty(t, cmp.Diff(want, got))
	require.Empty(t, cmp.Diff(original, obj), "the object of the informer cache does not change")
}
