// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package builder

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clientfeatures "k8s.io/client-go/features"
	clientfeaturestesting "k8s.io/client-go/features/testing"
	"k8s.io/client-go/kubernetes/fake"
	metadatafake "k8s.io/client-go/metadata/fake"
	"k8s.io/client-go/tools/cache"
	cachetesting "k8s.io/client-go/tools/cache/testing"

	ksmstore "github.com/DataDog/datadog-agent/pkg/kubestatemetrics/store"
)

// unstructuredForGroup returns the ExpectedType a custom resource factory would
// report for the given API group, mirroring customresourcestate's ExpectedType.
func unstructuredForGroup(group, version, kind string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(schema.GroupVersionKind{Group: group, Version: version, Kind: kind})
	return u
}

// TestCustomResourceClientKeyIsGroupAware ensures two CRDs that share the same
// Kind/plural but differ by API group produce distinct client keys, so they do
// not collide onto a single client (CONS-8512).
func TestCustomResourceClientKeyIsGroupAware(t *testing.T) {
	const (
		resource = "projects"
		version  = "v1alpha1"
		kind     = "Project"
	)

	artifactory := unstructuredForGroup("artifactory.example.com", version, kind)
	sonarqube := unstructuredForGroup("sonarqube.example.com", version, kind)

	artifactoryKey := CustomResourceClientKey(resource, artifactory)
	sonarqubeKey := CustomResourceClientKey(resource, sonarqube)

	assert.NotEqual(t, artifactoryKey, sonarqubeKey,
		"same-plural CRDs from different groups must not share a client key")
	assert.Contains(t, artifactoryKey, "artifactory.example.com")
	assert.Contains(t, sonarqubeKey, "sonarqube.example.com")
}

// TestGetCustomResourceClientDoesNotCollide verifies that when two same-plural
// custom resources from different groups are registered, each store resolves
// its own client rather than sharing one (the root cause of the "Unexpected
// watch event object gvk" errors in CONS-8512).
func TestGetCustomResourceClientDoesNotCollide(t *testing.T) {
	const (
		resource = "projects"
		version  = "v1alpha1"
		kind     = "Project"
	)

	artifactory := unstructuredForGroup("artifactory.example.com", version, kind)
	sonarqube := unstructuredForGroup("sonarqube.example.com", version, kind)

	// Sentinel clients so we can assert identity without a real API client.
	artifactoryClient := "artifactory-client"
	sonarqubeClient := "sonarqube-client"

	b := New()
	b.customResourceClients = map[string]interface{}{
		CustomResourceClientKey(resource, artifactory): artifactoryClient,
		CustomResourceClientKey(resource, sonarqube):   sonarqubeClient,
	}

	// Both entries survive population (no overwrite) ...
	assert.Len(t, b.customResourceClients, 2)

	// ... and each store's lookup, driven by its own ExpectedType, resolves the
	// matching client instead of whichever one was inserted last.
	assert.Equal(t, artifactoryClient, b.getCustomResourceClient(resource, artifactory))
	assert.Equal(t, sonarqubeClient, b.getCustomResourceClient(resource, sonarqube))
}

func TestStandardAndExtendedCollectorsShareOneWatch(t *testing.T) {
	b := New()
	informerClient := fake.NewClientset()
	defaultClient := fake.NewClientset()
	b.kubeClient = informerClient
	registry := ksmstore.NewStoreFactoryRegistry()
	resourceInfos := resourceInfoIndex{
		schema.GroupKind{Kind: "Pod"}: {name: "pods", scope: ksmstore.ResourceScopeNamespaced},
	}
	source := cachetesting.NewFakeControllerSource()
	listWatchFunc := func(interface{}, string, string) cache.ListerWatcher {
		return source
	}

	require.NoError(t, registerStoreFactory[interface{}](
		b, registry, resourceInfos, "", nil, &corev1.Pod{}, informerClient, listWatchFunc, false,
	))
	// Extended collectors would list through the default client; they watch
	// through the informer client so they can share the standard reflector.
	require.NoError(t, registerStoreFactory[interface{}](
		b, registry, resourceInfos, "pods_extended", nil, &corev1.Pod{}, b.sharedWatchClient(defaultClient), listWatchFunc, false,
	))

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	manager := ksmstore.NewSharedWatchManager(ctx)
	stores := ksmstore.NewSharedShardStores(manager, registry, ksmstore.ShardConfig{
		ShardCriteria: []string{"namespace"},
		ShardCount:    1,
	}, []string{""})
	t.Cleanup(stores.Close)

	require.Equal(t, 1, manager.WatchCount())
	require.Len(t, stores.Snapshot(), 2)
}

func TestSharedWatchClientKeepsNonTypedClients(t *testing.T) {
	b := New()
	b.kubeClient = fake.NewClientset()
	require.Same(t, b.kubeClient, b.sharedWatchClient(fake.NewClientset()))
	require.Equal(t, "vpa-client", b.sharedWatchClient("vpa-client"))
}

func TestTypeNameDistinguishesAPIVersions(t *testing.T) {
	require.Equal(t, "*k8s.io/api/autoscaling/v2.HorizontalPodAutoscaler", typeName(&autoscalingv2.HorizontalPodAutoscaler{}))
	require.NotEqual(t, typeName(&autoscalingv1.HorizontalPodAutoscaler{}), typeName(&autoscalingv2.HorizontalPodAutoscaler{}))
	require.Equal(t, "*k8s.io/api/core/v1.Pod", typeName(&corev1.Pod{}))
	require.Equal(t, "<nil>", typeName(nil))
}

// recordedSelectors registers Pod, pods_extended and Deployment collectors,
// subscribes one shard to them, and returns the field selector each watch used.
func recordedSelectors(t *testing.T, b *Builder) map[string]string {
	t.Helper()
	registry := ksmstore.NewStoreFactoryRegistry()
	resourceInfos := resourceInfoIndex{
		schema.GroupKind{Kind: "Pod"}:                       {name: "pods", scope: ksmstore.ResourceScopeNamespaced},
		schema.GroupKind{Group: "apps", Kind: "Deployment"}: {name: "deployments", scope: ksmstore.ResourceScopeNamespaced},
	}

	var mu sync.Mutex
	selectors := make(map[string]string)
	recording := func(resource string) func(interface{}, string, string) cache.ListerWatcher {
		return func(_ interface{}, _ string, fieldSelector string) cache.ListerWatcher {
			mu.Lock()
			defer mu.Unlock()
			selectors[resource] = fieldSelector
			return cachetesting.NewFakeControllerSource()
		}
	}

	client := fake.NewClientset()
	for _, collector := range []string{"", "pods_extended"} {
		require.NoError(t, registerStoreFactory[interface{}](
			b, registry, resourceInfos, collector, nil, &corev1.Pod{}, client, recording("pods"), false,
		))
	}
	require.NoError(t, registerStoreFactory[interface{}](
		b, registry, resourceInfos, "", nil, &appsv1.Deployment{}, client, recording("deployments"), false,
	))

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	manager := ksmstore.NewSharedWatchManager(ctx)
	stores := ksmstore.NewSharedShardStores(manager, registry, ksmstore.ShardConfig{
		ShardCriteria: []string{"namespace"},
		ShardCount:    1,
	}, []string{""})
	t.Cleanup(stores.Close)
	require.Equal(t, 2, manager.WatchCount(), "pods and pods_extended still share one watch")

	mu.Lock()
	defer mu.Unlock()
	return selectors
}

func TestHashShardedPodWatchHonorsUnassignedMode(t *testing.T) {
	b := New()
	b.WithUnassignedPodsCollection()
	selectors := recordedSelectors(t, b)
	require.Equal(t, "spec.nodeName=", selectors["pods"], "cluster_unassigned only watches unscheduled pods")
	require.Empty(t, selectors["deployments"], "other resources keep the default selector")
}

func TestHashShardedPodWatchCoversAllPodsByDefault(t *testing.T) {
	selectors := recordedSelectors(t, New())
	require.Empty(t, selectors["pods"])
	require.Empty(t, selectors["deployments"])
}

func TestHashShardedConfigMapsUseMetadataWatch(t *testing.T) {
	// The fake metadata client does not stream initial events, so make the
	// reflector use LIST, which exercises the metadata-only list conversion.
	clientfeaturestesting.SetFeatureDuringTest(t, clientfeatures.WatchListClient, false)

	scheme := metadatafake.NewTestScheme()
	require.NoError(t, metav1.AddMetaToScheme(scheme))
	metadataClient := metadatafake.NewSimpleMetadataClient(scheme, &metav1.PartialObjectMetadata{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
		ObjectMeta: metav1.ObjectMeta{Name: "settings", Namespace: "shop", UID: "cm-1"},
	})

	b := New()
	b.kubeClient = fake.NewClientset()
	resourceInfos := resourceInfoIndex{
		schema.GroupKind{Kind: "ConfigMap"}: {name: "configmaps", scope: ksmstore.ResourceScopeNamespaced},
	}
	metadataRegistry := ksmstore.NewStoreFactoryRegistry()
	require.NoError(t, registerConfigMapMetadataFactory(b, metadataRegistry, resourceInfos, nil, metadataClient, false))

	// A full ConfigMap watch from another instance must not share the
	// metadata-only watch.
	fullRegistry := ksmstore.NewStoreFactoryRegistry()
	require.NoError(t, registerStoreFactory[interface{}](
		b, fullRegistry, resourceInfos, "", nil, &corev1.ConfigMap{}, b.kubeClient,
		func(interface{}, string, string) cache.ListerWatcher { return cachetesting.NewFakeControllerSource() }, false,
	))

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	manager := ksmstore.NewSharedWatchManager(ctx)
	config := ksmstore.ShardConfig{ShardCriteria: []string{"namespace"}, ShardCount: 1}
	metadataStores := ksmstore.NewSharedShardStores(manager, metadataRegistry, config, []string{""})
	t.Cleanup(metadataStores.Close)
	fullStores := ksmstore.NewSharedShardStores(manager, fullRegistry, config, []string{""})
	t.Cleanup(fullStores.Close)
	require.Equal(t, 2, manager.WatchCount())

	require.Eventually(t, func() bool {
		inventory := metadataStores.Inventory()
		return len(inventory) == 1 && inventory[0].Objects != nil && *inventory[0].Objects == 1
	}, 5*time.Second, 10*time.Millisecond, "the metadata-only list feeds the ConfigMap store")
}
