// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver && test

package watcher

import (
	"context"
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
	"k8s.io/client-go/dynamic/dynamicinformer"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/tools/cache"

	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/discovery"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/manifest"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/registry"
)

var widgets = schema.GroupVersionResource{Group: "example.com", Version: "v1", Resource: "widgets"}

func widget(name string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetAPIVersion("example.com/v1")
	u.SetKind("Widget")
	u.SetNamespace("default")
	u.SetName(name)
	u.SetUID(types.UID("uid-" + name))
	return u
}

func names(objects []manifest.Object) []string {
	var names []string
	for _, obj := range objects {
		names = append(names, obj.(*unstructured.Unstructured).GetName())
	}
	return names
}

// newWidgets returns a fake API server with widgets, and the informer and target of the widgets.
func newWidgets(t *testing.T, maxCount *int, objects ...runtime.Object) (*dynamicfake.FakeDynamicClient, cache.SharedIndexInformer, discovery.Target) {
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{widgets: "WidgetList"}, objects...)
	informer := dynamicinformer.NewDynamicSharedInformerFactory(client, 0).ForResource(widgets).Informer()
	entry, err := registry.CustomResource(widgets.Resource, widgets.GroupVersion().String(), "Widget")
	require.NoError(t, err)
	entry.MaxCount = maxCount
	return client, informer, discovery.Target{Resource: entry, Version: widgets.Version, GVR: widgets, Kind: "Widget", Namespaced: true}
}

// run starts a watcher and its informer in the synctest bubble of a test, waits until the informer synced, and stops
// both when the test ends.
func run(t *testing.T, w *Watcher) {
	stop := make(chan struct{})
	t.Cleanup(func() {
		w.Stop()
		close(stop)
	})
	w.Start()
	go w.Informer().Run(stop)
	synctest.Wait()
	require.True(t, w.Informer().HasSynced())
}

func TestWatcher(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, informer, target := newWidgets(t, nil, widget("a"), widget("b"), widget("c"))
		w := New(target, informer, nil)
		run(t, w)

		collection, err := w.Collect()
		require.NoError(t, err)
		require.ElementsMatch(t, []string{"a", "b", "c"}, names(collection.Objects))

		// Deletions are queued only while the watcher queues them.
		require.NoError(t, client.Resource(widgets).Namespace("default").Delete(context.Background(), "a", metav1.DeleteOptions{}))
		synctest.Wait()
		collection, err = w.Collect()
		require.NoError(t, err)
		require.ElementsMatch(t, []string{"b", "c"}, names(collection.Objects))
		require.Empty(t, collection.Deleted)

		w.QueueDeletions(true)
		require.NoError(t, client.Resource(widgets).Namespace("default").Delete(context.Background(), "b", metav1.DeleteOptions{}))
		synctest.Wait()
		collection, err = w.Collect()
		require.NoError(t, err)
		require.Equal(t, []string{"b"}, names(collection.Deleted), "a run returns the objects deleted since the previous run")
		require.NotNil(t, collection.Deleted[0].(*unstructured.Unstructured).GetDeletionTimestamp(), "a deleted object gets a deletion time")
		collection, err = w.Collect()
		require.NoError(t, err)
		require.Empty(t, collection.Deleted, "the next run returns no deleted objects")
	})
}

func TestWatcherMaxCount(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		maxCount := 1
		client, informer, target := newWidgets(t, &maxCount, widget("a"), widget("b"), widget("c"))
		w := New(target, informer, nil)
		run(t, w)

		w.QueueDeletions(true)
		require.NoError(t, client.Resource(widgets).Namespace("default").Delete(context.Background(), "b", metav1.DeleteOptions{}))
		synctest.Wait()

		collection, err := w.Collect()
		require.EqualError(t, err, "2 objects, more than the limit of 1")
		require.Equal(t, []string{"b"}, names(collection.Deleted), "a failed run still returns the deleted objects")
	})
}

// deletions is an event source that reports the deletions that a test sends.
type deletions struct {
	handlers []cache.ResourceEventHandler
	started  bool
}

func (d *deletions) AddEventHandler(handler cache.ResourceEventHandler) (cache.ResourceEventHandlerRegistration, error) {
	d.handlers = append(d.handlers, handler)
	return nil, nil
}

func (d *deletions) Run(<-chan struct{}) { d.started = true }

func (d *deletions) GetStore() cache.Store { return nil }

func (d *deletions) delete(obj interface{}) {
	for _, handler := range d.handlers {
		handler.OnDelete(obj)
	}
}

func TestWatcherDeletionSource(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, informer, target := newWidgets(t, nil, widget("a"))
		source := &deletions{}
		w := New(target, informer, source)
		run(t, w)

		w.QueueDeletions(true)
		source.delete(widget("gone"))
		source.delete(cache.DeletedFinalStateUnknown{Key: "default/missed", Obj: widget("missed")})
		collection, err := w.Collect()
		require.NoError(t, err)
		require.Equal(t, []string{"gone", "missed"}, names(collection.Deleted))
		require.Len(t, source.handlers, 1, "the source replaces the deletions of the informer")
	})
}

// TestSkippedUnsynced checks that the stand-in of a loading collector returns it once its informer synced, and passes
// on the deletions and the stop.
func TestSkippedUnsynced(t *testing.T) {
	_, informer, target := newWidgets(t, nil, widget("first"))
	source := &deletions{}
	w := New(target, informer, source)
	w.Start()
	skipped := NewUnsynced(w, assert.AnError, time.Now())
	require.Nil(t, skipped.Synced())

	skipped.QueueDeletions(true)
	source.delete(widget("deleted"))
	require.Equal(t, []string{"deleted"}, names(skipped.TakeDeleted()))

	stop := make(chan struct{})
	t.Cleanup(func() { close(stop) })
	go informer.Run(stop)
	require.True(t, cache.WaitForCacheSync(stop, informer.HasSynced))
	require.Same(t, w, skipped.Synced())

	skipped.Stop()
	select {
	case <-w.stop:
	default:
		t.Error("the collector still watches")
	}
}
