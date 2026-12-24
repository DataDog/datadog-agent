// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver && test

package watcher

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/discovery"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/manifest"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/registry"
)

var widgets = schema.GroupVersionResource{Group: "example.com", Version: "v1", Resource: "widgets"}

func widget(namespace, name string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetAPIVersion("example.com/v1")
	u.SetKind("Widget")
	u.SetNamespace(namespace)
	u.SetName(name)
	u.SetUID(types.UID("uid-" + name))
	u.SetManagedFields([]metav1.ManagedFieldsEntry{{Manager: "kubectl"}})
	u.SetAnnotations(map[string]string{"kubectl.kubernetes.io/last-applied-configuration": "{}"})
	return u
}

func names(objects []manifest.Object) []string {
	var names []string
	for _, obj := range objects {
		names = append(names, obj.GetNamespace()+"/"+obj.GetName())
	}
	return names
}

func TestWatcher(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
			map[schema.GroupVersionResource]string{widgets: "WidgetList"},
			widget("datadog", "a"), widget("datadog", "b"), widget("other", "c"))
		target := discovery.Target{Resource: registry.Unlisted("example.com", "widgets", "v1"), GVR: widgets, Kind: "Widget", Namespaced: true}
		w := New(target, Clients{Dynamic: client}, "datadog")

		w.Start()
		t.Cleanup(w.Stop)
		synctest.Wait()
		require.True(t, w.Informer().HasSynced())

		collection, err := w.Collect()
		require.NoError(t, err)
		require.ElementsMatch(t, []string{"datadog/a", "datadog/b"}, names(collection.Objects), "the namespace limits a namespaced resource")
		for _, obj := range collection.Objects {
			u := obj.(*unstructured.Unstructured)
			require.Empty(t, u.GetManagedFields(), "the informer stores trimmed objects")
			require.Equal(t, map[string]string{"kubectl.kubernetes.io/last-applied-configuration": "-"}, u.GetAnnotations())
		}

		// Deletions are queued only while the watcher queues them.
		require.NoError(t, client.Resource(widgets).Namespace("datadog").Delete(t.Context(), "a", metav1.DeleteOptions{}))
		synctest.Wait()
		collection, err = w.Collect()
		require.NoError(t, err)
		require.Empty(t, collection.Deleted)

		w.QueueDeletions(true)
		require.NoError(t, client.Resource(widgets).Namespace("datadog").Delete(t.Context(), "b", metav1.DeleteOptions{}))
		synctest.Wait()
		collection, err = w.Collect()
		require.NoError(t, err)
		require.Equal(t, []string{"datadog/b"}, names(collection.Deleted), "a run returns the objects deleted since the previous run")
		require.NotNil(t, collection.Deleted[0].(*unstructured.Unstructured).GetDeletionTimestamp())
	})
}

// TestSkippedUnsynced checks that the stand-in of a loading collector returns it once its informer synced, and passes
// on the deletions and the stop.
func TestSkippedUnsynced(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
			map[schema.GroupVersionResource]string{widgets: "WidgetList"}, widget("datadog", "a"))
		target := discovery.Target{Resource: registry.Unlisted("example.com", "widgets", "v1"), GVR: widgets, Kind: "Widget", Namespaced: true}
		w := New(target, Clients{Dynamic: client}, "datadog")
		skipped := NewUnsynced(w, assert.AnError, time.Now())
		require.Nil(t, skipped.Synced(), "the informer has not synced")

		skipped.QueueDeletions(true)
		w.Start()
		synctest.Wait()
		require.Same(t, w, skipped.Synced())

		require.NoError(t, client.Resource(widgets).Namespace("datadog").Delete(t.Context(), "a", metav1.DeleteOptions{}))
		synctest.Wait()
		require.Equal(t, []string{"datadog/a"}, names(skipped.TakeDeleted()))

		skipped.Stop()
		select {
		case <-w.stop:
		default:
			t.Error("the collector still watches")
		}
	})
}
