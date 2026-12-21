// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

// Package watcher watches the objects of the resources that the dedicated manifest pipeline collects. One generic
// watcher serves every resource: it lists the objects of an informer and queues their deletions.
package watcher

import (
	"fmt"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/cache"

	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/collectors/sources"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/discovery"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/manifest"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// Collector is what the check collects from: the objects of a target and their deletions.
type Collector interface {
	Target() discovery.Target
	// Informer is the shared informer that the collector lists, which the check runs and waits for.
	Informer() cache.SharedIndexInformer
	// Start starts watching the deletions, until Stop.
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

// Watcher is the collector of a resource that the API server serves.
type Watcher struct {
	target    discovery.Target
	informer  cache.SharedIndexInformer
	deletions sources.EventSource
	stop      chan struct{}
	stopOnce  sync.Once

	mu       sync.Mutex
	queueing bool
	deleted  []manifest.Object
}

var _ Collector = (*Watcher)(nil)

// New returns the watcher of a target, which lists an informer. The deletions source, when set, reports the deletions
// instead of the informer.
func New(target discovery.Target, informer cache.SharedIndexInformer, deletions sources.EventSource) *Watcher {
	return &Watcher{target: target, informer: informer, deletions: deletions, stop: make(chan struct{})}
}

// Target returns the target of the watcher.
func (w *Watcher) Target() discovery.Target { return w.target }

// Informer returns the informer of the watcher.
func (w *Watcher) Informer() cache.SharedIndexInformer { return w.informer }

// Start watches the deletions until Stop. It removes its handler from the informer then, because the informer is shared
// and outlives the watcher.
func (w *Watcher) Start() {
	if w.deletions != nil {
		if _, err := w.deletions.AddEventHandler(cache.ResourceEventHandlerFuncs{DeleteFunc: w.onDelete}); err != nil {
			log.Warnf("Failed to watch the deletions of %s: %s", w.target.Name(), err)
		}
		go w.deletions.Run(w.stop)
		return
	}
	if w.target.Resource.IgnoreDeletions {
		return
	}
	registration, err := w.informer.AddEventHandler(cache.ResourceEventHandlerFuncs{DeleteFunc: w.onDelete})
	if err != nil {
		log.Warnf("Failed to watch the deletions of %s: %s", w.target.Name(), err)
		return
	}
	go func() {
		<-w.stop
		if err := w.informer.RemoveEventHandler(registration); err != nil {
			log.Debugf("Failed to remove the deletion handler of %s: %s", w.target.Name(), err)
		}
	}()
}

// Stop stops watching the deletions.
func (w *Watcher) Stop() { w.stopOnce.Do(func() { close(w.stop) }) }

// Collect returns the stored objects and the objects deleted since the previous call. It fails when there are more
// stored objects than the target allows.
func (w *Watcher) Collect() (Collection, error) {
	deleted := w.TakeDeleted()
	objects, err := w.List()
	return Collection{Objects: objects, Deleted: deleted}, err
}

// List returns the stored objects. It fails when there are more than the target allows.
func (w *Watcher) List() ([]manifest.Object, error) {
	stored := w.informer.GetStore().List()
	if limit := w.target.Resource.MaxCount; limit != nil && len(stored) > *limit {
		return nil, fmt.Errorf("%d objects, more than the limit of %d", len(stored), *limit)
	}
	objects := make([]manifest.Object, 0, len(stored))
	for _, obj := range stored {
		if o, ok := obj.(manifest.Object); ok {
			objects = append(objects, o)
		}
	}
	return objects, nil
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
	resource, err := sources.DeletedResource(obj)
	if err != nil {
		log.Debugf("Ignoring a deleted object of %s: %s", w.target.Name(), err)
		return
	}
	deleted, ok := withDeletionTimestamp(resource, time.Now()).(manifest.Object)
	if !ok {
		log.Debugf("Ignoring a deleted object of %s without metadata", w.target.Name())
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
func withDeletionTimestamp(resource interface{}, now time.Time) interface{} {
	object, ok := resource.(runtime.Object)
	if !ok {
		return resource
	}
	if accessor, err := meta.Accessor(object); err != nil || accessor.GetDeletionTimestamp() != nil {
		return resource
	}
	deletionTimestamp := metav1.NewTime(now)
	// Through metav1.Object, the linker would keep the setter of every API type of the binary.
	switch stamped := object.DeepCopyObject().(type) {
	case *unstructured.Unstructured:
		stamped.SetDeletionTimestamp(&deletionTimestamp)
		return stamped
	case metav1.ObjectMetaAccessor:
		if objectMeta, ok := stamped.GetObjectMeta().(*metav1.ObjectMeta); ok {
			objectMeta.SetDeletionTimestamp(&deletionTimestamp)
			return stamped
		}
	}
	return resource
}
