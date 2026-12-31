// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package watcher

import (
	"context"
	"fmt"
	"math"
	"time"

	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/tools/cache"
	toolswatch "k8s.io/client-go/tools/watch"
	"k8s.io/utils/clock"

	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/manifest"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

const backoffResetInterval = 2 * time.Minute

// DeletionWatch reports the deletions of every object of a resource, without storing the objects. It filters the
// events on the client, so it reports every deletion, including forced ones.
type DeletionWatch struct {
	client   dynamic.ResourceInterface
	onDelete func(obj interface{})
	backoff  wait.Backoff
	clock    clock.Clock
}

// NewDeletionWatch returns the deletion watch of a resource, which calls onDelete with each deleted object.
func NewDeletionWatch(client dynamic.ResourceInterface, onDelete func(obj interface{})) *DeletionWatch {
	return &DeletionWatch{
		client:   client,
		onDelete: onDelete,
		// The backoff of the reflectors.
		backoff: wait.Backoff{Cap: 30 * time.Second, Duration: 800 * time.Millisecond, Factor: 2.0, Jitter: 1.0, Steps: math.MaxInt32},
		clock:   clock.RealClock{},
	}
}

// Run watches the deletions until stop is closed, and retries on every error with a backoff.
func (d *DeletionWatch) Run(stop <-chan struct{}) {
	ctx := wait.ContextForChannel(stop)
	delay := d.backoff.DelayWithReset(d.clock, backoffResetInterval)
	err := delay.Until(ctx, true, true, func(ctx context.Context) (bool, error) {
		resourceVersion, err := d.currentResourceVersion(ctx)
		if err != nil {
			log.Debugf("Failed to get the resource version of the deletion watch: %v", err)
			return false, nil
		}
		if err := d.watch(ctx, resourceVersion); err != nil {
			log.Debugf("Deletion watch returned an error: %v", err)
		}
		return false, nil
	})
	if err != nil && err != context.Canceled {
		log.Errorf("Deletion watch stopped with an error: %v", err)
	}
}

// currentResourceVersion returns the resource version of a minimal list.
func (d *DeletionWatch) currentResourceVersion(ctx context.Context) (string, error) {
	list, err := d.client.List(ctx, metav1.ListOptions{Limit: 1})
	if err != nil {
		return "", err
	}
	return list.GetResourceVersion(), nil
}

// watch reports the deletions until the context is done or the watch fails with an error that RetryWatcher does not
// retry.
func (d *DeletionWatch) watch(ctx context.Context, resourceVersion string) error {
	watcher, err := toolswatch.NewRetryWatcherWithContext(ctx, resourceVersion, &cache.ListWatch{
		WatchFuncWithContext: func(ctx context.Context, options metav1.ListOptions) (watch.Interface, error) {
			return d.client.Watch(ctx, options)
		},
	})
	if err != nil {
		return fmt.Errorf("failed to create the retry watcher: %w", err)
	}
	defer watcher.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case event, ok := <-watcher.ResultChan():
			if !ok {
				return nil
			}
			switch event.Type {
			case watch.Deleted:
				if obj, ok := event.Object.(*unstructured.Unstructured); ok {
					_, _ = manifest.Trim(obj)
					d.onDelete(obj)
				}
			case watch.Error:
				if status, ok := event.Object.(*metav1.Status); ok {
					return errors.FromObject(status)
				}
			}
		}
	}
}
