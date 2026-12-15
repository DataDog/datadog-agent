// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

// Package sources provides the event sources of the resources that the orchestrator check does not store.
package sources

import (
	"context"
	"fmt"
	"math"
	"sync"
	"time"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
	toolswatch "k8s.io/client-go/tools/watch"
	"k8s.io/utils/clock"

	"github.com/DataDog/datadog-agent/pkg/util/log"
)

const (
	backoffResetInterval = 2 * time.Minute
)

// PodDeletionSource is the event source of the deleted pods. It watches for pod deletion events using the Kubernetes
// watch API. It uses client-go's RetryWatcher for automatic retry handling and performs client-side
// filtering to process only deletion events. This ensures complete coverage of all pod
// deletions regardless of phase, including force-deleted pods.
type PodDeletionSource struct {
	backoff  wait.Backoff
	client   kubernetes.Interface
	clock    clock.Clock
	mu       sync.Mutex
	handlers []cache.ResourceEventHandler
}

// NewPodDeletionSource creates a new pod deletion event source, which watches from Run until its stop channel is
// closed. The watcher will use exponential backoff to retry 410 Gone errors (resource version expired).
func NewPodDeletionSource(client kubernetes.Interface) *PodDeletionSource {
	// Same as reflectors
	backoff := wait.Backoff{
		Cap:      30 * time.Second,
		Duration: 800 * time.Millisecond,
		Factor:   2.0,
		Jitter:   1.0,
		Steps:    math.MaxInt32,
	}

	return &PodDeletionSource{
		backoff: backoff,
		client:  client,
		clock:   clock.RealClock{},
	}
}

// AddEventHandler adds a handler of the deleted pods.
func (w *PodDeletionSource) AddEventHandler(handler cache.ResourceEventHandler) (cache.ResourceEventHandlerRegistration, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.handlers = append(w.handlers, handler)
	return syncedRegistration{}, nil
}

// GetStore returns nil: the source does not store the pods.
func (w *PodDeletionSource) GetStore() cache.Store {
	return nil
}

// syncedRegistration is the registration of a handler of a source that stores nothing, so it has no initial events to
// deliver and has always synced.
type syncedRegistration struct{}

// closedChannel is the channel of an activity that is done.
var closedChannel = func() chan struct{} {
	c := make(chan struct{})
	close(c)
	return c
}()

// HasSynced returns true.
func (syncedRegistration) HasSynced() bool {
	return true
}

// HasSyncedChecker returns the registration, whose activity is done.
func (r syncedRegistration) HasSyncedChecker() cache.DoneChecker {
	return r
}

// Name describes the handler of deleted pods.
func (syncedRegistration) Name() string {
	return "pod deletion handler"
}

// Done returns a closed channel.
func (syncedRegistration) Done() <-chan struct{} {
	return closedChannel
}

// getInitialResourceVersion gets the current resource version using a cheap List operation.
// Using limit=1 ensures minimal data transfer while getting the current resource version.
func (w *PodDeletionSource) getInitialResourceVersion(ctx context.Context) (string, error) {
	listOpts := metav1.ListOptions{
		Limit: 1,
	}

	podList, err := w.client.CoreV1().Pods(metav1.NamespaceAll).List(ctx, listOpts)
	if err != nil {
		return "", fmt.Errorf("failed to get initial resource version: %w", err)
	}

	return podList.ResourceVersion, nil
}

// runWatch is used to watch events until the context is cancelled or an error not retried by the underlying
// RetryWatcher occurs. In the later case the [errors.StatusError] object is returned.
func (w *PodDeletionSource) runWatch(ctx context.Context, resourceVersion string) error {
	watchFunc := func(ctx context.Context, options metav1.ListOptions) (watch.Interface, error) {
		return w.client.CoreV1().Pods(metav1.NamespaceAll).Watch(ctx, options)
	}

	retryWatcher, err := toolswatch.NewRetryWatcherWithContext(ctx, resourceVersion, &cache.ListWatch{
		WatchFuncWithContext: watchFunc,
	})
	if err != nil {
		return fmt.Errorf("failed to create retry watcher: %w", err)
	}

	defer retryWatcher.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case event, ok := <-retryWatcher.ResultChan():
			if !ok {
				return nil
			}

			switch event.Type {
			// Pod deletion event
			case watch.Deleted:
				pod, ok := event.Object.(*v1.Pod)
				if !ok {
					log.Warnf("Delete event with non-pod object: %T", event.Object)
					continue
				}
				w.notifyDeletion(pod)

			// Error not retried by RetryWatcher
			case watch.Error:
				status, ok := event.Object.(*metav1.Status)
				if !ok {
					continue
				}

				return errors.FromObject(status)
			}
		}
	}
}

// Run runs the pod deletion event watch loop until stopCh is closed or an unhandled error occurs.
func (w *PodDeletionSource) Run(stopCh <-chan struct{}) {
	if err := w.watchLoop(wait.ContextForChannel(stopCh)); err != nil && err != context.Canceled {
		log.Errorf("Watch loop exited with error: %v", err)
	}
}

// watchLoop uses exponential backoff to retry the list+watch operation on errors.
func (w *PodDeletionSource) watchLoop(ctx context.Context) error {
	delayFunc := w.backoff.DelayWithReset(w.clock, backoffResetInterval)

	return delayFunc.Until(ctx, true, true, func(context.Context) (done bool, err error) {
		rv, err := w.getInitialResourceVersion(ctx)
		if err != nil {
			log.Debugf("Failed to get resource version: %v", err)
			return false, nil
		}

		err = w.runWatch(ctx, rv)
		// Backoff on all errors
		if err != nil {
			log.Debugf("Watch returned error: %v", err)
			return false, nil
		}

		// Watch completed without error, should happen when:
		//   - context is cancelled
		//   - retry watcher result chan is closed
		// We should continue only when the context is not cancelled, the delay function will handle that.
		return false, nil
	})
}

func (w *PodDeletionSource) notifyDeletion(pod *v1.Pod) {
	w.mu.Lock()
	handlers := w.handlers
	w.mu.Unlock()
	for _, handler := range handlers {
		handler.OnDelete(pod)
	}
}
