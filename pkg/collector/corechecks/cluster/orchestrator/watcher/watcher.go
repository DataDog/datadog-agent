// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

// Package watcher watches the objects of the resources that the orchestrator check collects. One generic watcher
// serves every resource: it stores the objects as unstructured objects, or as their metadata only, and queues their
// deletions.
package watcher

import (
	"sync"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/metadata"
	"k8s.io/client-go/metadata/metadatainformer"
	"k8s.io/client-go/tools/cache"

	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/discovery"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/manifest"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// Collector is what the check collects from: the objects of a target and their deletions.
type Collector interface {
	Target() discovery.Target
	// Informer is the informer that the collector lists, which the check waits for.
	Informer() cache.SharedIndexInformer
	// Start starts watching, until Stop.
	Start()
	// Stop stops watching. A stopped collector cannot start again.
	Stop()
	// Collect returns what one run of the check sends. A failed run still returns the deleted objects.
	Collect() (Collection, error)
	// TakeDeleted returns the objects deleted since the previous call, without listing the stored ones.
	TakeDeleted() []manifest.Object
	// QueueDeletions starts or stops queueing the deleted objects.
	QueueDeletions(queue bool)
}

// Collection is what one run of a collector returns: the current objects and those deleted since the previous run.
type Collection struct {
	Objects []manifest.Object
	Deleted []manifest.Object
}

// Clients are the API clients of the watchers, which have no request timeout.
type Clients struct {
	Dynamic  dynamic.Interface
	Metadata metadata.Interface
}

// Watcher is the collector of a resource that the API server serves.
type Watcher struct {
	target    discovery.Target
	informer  cache.SharedIndexInformer
	deletions *DeletionWatch
	stop      chan struct{}
	stopOnce  sync.Once

	mu       sync.Mutex
	queueing bool
	deleted  []manifest.Object
}

var _ Collector = (*Watcher)(nil)

// New returns the watcher of a target. A namespace limits it to that namespace, when the resource is namespaced.
func New(target discovery.Target, clients Clients, namespace string) *Watcher {
	if !target.Namespaced {
		namespace = metav1.NamespaceAll
	}
	watch := target.Resource.Watch
	tweak := func(options *metav1.ListOptions) {
		options.LabelSelector = watch.LabelSelector
		options.FieldSelector = watch.FieldSelector
	}

	// The check lists the stores on each run, so the informers need no resync.
	var informer cache.SharedIndexInformer
	if watch.MetadataOnly {
		informer = metadatainformer.NewFilteredMetadataInformer(clients.Metadata, target.GVR, namespace, 0, cache.Indexers{}, tweak).Informer()
	} else {
		informer = dynamicinformer.NewFilteredDynamicInformer(clients.Dynamic, target.GVR, namespace, 0, cache.Indexers{}, tweak).Informer()
	}
	if err := informer.SetTransform(manifest.Trim); err != nil {
		log.Warnf("Failed to trim the objects of %s: %s", target.Name(), err)
	}

	w := &Watcher{target: target, informer: informer, stop: make(chan struct{})}
	if watch.WatchDeletions {
		w.deletions = NewDeletionWatch(clients.Dynamic.Resource(target.GVR).Namespace(namespace), w.onDelete)
	} else if _, err := informer.AddEventHandler(cache.ResourceEventHandlerFuncs{DeleteFunc: w.onDelete}); err != nil {
		log.Warnf("Failed to watch the deletions of %s: %s", target.Name(), err)
	}
	return w
}

// Target returns the target of the watcher.
func (w *Watcher) Target() discovery.Target { return w.target }

// Informer returns the informer of the watcher.
func (w *Watcher) Informer() cache.SharedIndexInformer { return w.informer }

// Start starts the informer and the deletion watch, until Stop.
func (w *Watcher) Start() {
	go w.informer.Run(w.stop)
	if w.deletions != nil {
		go w.deletions.Run(w.stop)
	}
}

// Stop stops the informer and the deletion watch.
func (w *Watcher) Stop() {
	w.stopOnce.Do(func() { close(w.stop) })
}

// Collect returns the stored objects and the objects deleted since the previous call.
func (w *Watcher) Collect() (Collection, error) {
	deleted := w.TakeDeleted()
	return Collection{Objects: w.List(), Deleted: deleted}, nil
}

// List returns the stored objects.
func (w *Watcher) List() []manifest.Object {
	stored := w.informer.GetStore().List()
	objects := make([]manifest.Object, 0, len(stored))
	for _, obj := range stored {
		if o, ok := obj.(manifest.Object); ok {
			objects = append(objects, o)
		}
	}
	return objects
}

// TakeDeleted returns the objects deleted since the previous call.
func (w *Watcher) TakeDeleted() []manifest.Object {
	w.mu.Lock()
	defer w.mu.Unlock()
	deleted := w.deleted
	w.deleted = nil
	return deleted
}

// QueueDeletions starts or stops queueing the deleted objects. Stopping drops the queue.
func (w *Watcher) QueueDeletions(queue bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.queueing = queue
	if !queue {
		w.deleted = nil
	}
}

// onDelete queues a deleted object, with a deletion time when it has none.
func (w *Watcher) onDelete(obj interface{}) {
	if tombstone, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		obj = tombstone.Obj
	}
	deleted, ok := withDeletionTimestamp(obj, time.Now())
	if !ok {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.queueing {
		w.deleted = append(w.deleted, deleted)
	}
}

// withDeletionTimestamp returns a copy of a deleted object with a deletion time when it has none, so that the informer
// cache keeps its object.
func withDeletionTimestamp(obj interface{}, now time.Time) (manifest.Object, bool) {
	deletionTimestamp := metav1.NewTime(now)
	switch o := obj.(type) {
	case *unstructured.Unstructured:
		if o == nil {
			return nil, false
		}
		if o.GetDeletionTimestamp() != nil {
			return o, true
		}
		c := o.DeepCopy()
		c.SetDeletionTimestamp(&deletionTimestamp)
		return c, true
	case *metav1.PartialObjectMetadata:
		if o == nil {
			return nil, false
		}
		if o.DeletionTimestamp != nil {
			return o, true
		}
		c := o.DeepCopy()
		c.DeletionTimestamp = &deletionTimestamp
		return c, true
	default:
		return nil, false
	}
}
