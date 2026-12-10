// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package collectors

import (
	"sync"

	v1 "k8s.io/api/core/v1"
	"k8s.io/client-go/tools/cache"
)

// Watches are the API server watches that the collector bundles of a check share, so that the dedicated manifest
// pipeline does not watch the resources a second time.
type Watches struct {
	mu sync.Mutex
	// runningInformers is keyed by the informer store, because typed informer factories return a new wrapper around
	// the same informer on each call.
	runningInformers    map[cache.Store]struct{}
	podDeletionHandlers []func(*v1.Pod)
}

// NewWatches returns the watches of a check.
func NewWatches() *Watches {
	return &Watches{runningInformers: map[cache.Store]struct{}{}}
}

// RunInformer runs an informer until stopCh is closed, unless a bundle already runs it.
func (w *Watches) RunInformer(informer cache.SharedInformer, stopCh chan struct{}) {
	w.mu.Lock()
	defer w.mu.Unlock()
	store := informer.GetStore()
	if _, found := w.runningInformers[store]; found {
		return
	}
	w.runningInformers[store] = struct{}{}
	go informer.Run(stopCh)
}

// AddPodDeletionHandler registers a handler of the pod deletion watch. It returns true for the first handler, whose
// caller starts the watch.
func (w *Watches) AddPodDeletionHandler(handler func(*v1.Pod)) (first bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.podDeletionHandlers = append(w.podDeletionHandlers, handler)
	return len(w.podDeletionHandlers) == 1
}

// NotifyPodDeletion sends a deleted pod to every handler of the pod deletion watch.
func (w *Watches) NotifyPodDeletion(pod *v1.Pod) {
	w.mu.Lock()
	handlers := w.podDeletionHandlers
	w.mu.Unlock()
	for _, handler := range handlers {
		handler(pod)
	}
}
