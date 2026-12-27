// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build clusterchecks && kubeapiserver

package clusterchecks

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/metadata"

	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/ksm"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/apiserver"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

const (
	countTTL          = 10 * time.Minute
	countTimeout      = 30 * time.Second
	countQPS          = 50
	countBurst        = 100
	countConcurrency  = 10
	maxCountsByConfig = 200 // a config with many namespaces is not estimated
)

func newCostEstimators() map[string]costEstimator {
	objects := newObjectCounter(listMetadata, discoverResources)
	return map[string]costEstimator{
		ksm.CheckName: &watchCostEstimator{
			resourceWeights: ksmWeights,
			objects:         objects,
			watched: func(instance integration.Data, served []*metav1.APIResourceList) ([]cluster.WatchedResource, error) {
				client, err := apiserver.GetAPIClient()
				if err != nil {
					return nil, err
				}
				return ksm.WatchedResources(client, instance, served)
			},
		},
		orchestrator.CheckName: &watchCostEstimator{
			resourceWeights: orchestratorWeights,
			objects:         objects,
			watched:         orchestrator.WatchedResources,
		},
	}
}

// watchCostEstimator estimates the cost of a check that watches Kubernetes
// objects, by counting them.
type watchCostEstimator struct {
	resourceWeights
	objects *objectCounter
	watched func(instance integration.Data, served []*metav1.APIResourceList) ([]cluster.WatchedResource, error)
}

func (e *watchCostEstimator) reset() {
	e.objects.reset()
}

func (e *watchCostEstimator) estimate(ctx context.Context, config integration.Config) (map[string]int, bool) {
	served, err := e.objects.served.get(ctx, struct{}{})
	if err != nil {
		log.Warnf("Cannot estimate the objects of %s: API discovery: %v", config.Name, err)
		return nil, false
	}
	var watched []cluster.WatchedResource
	for _, instance := range config.Instances {
		resources, err := e.watched(instance, served)
		if err != nil {
			log.Warnf("Cannot estimate the objects of %s: %v", config.Name, err)
			return nil, false
		}
		watched = append(watched, resources...)
	}
	if len(watched) > maxCountsByConfig {
		log.Infof("Not estimating the objects of %s: it watches %d resources and namespaces, more than %d", config.Name, len(watched), maxCountsByConfig)
		return nil, false
	}

	type result struct {
		count int
		err   error
	}
	results := make([]result, len(watched))
	var wg sync.WaitGroup
	for i, resource := range watched {
		wg.Go(func() {
			resource.Name = "" // stores can share a count
			results[i].count, results[i].err = e.objects.counts.get(ctx, resource)
		})
	}
	wg.Wait()

	counts := make(map[string]int, len(watched))
	complete := true
	for i, resource := range watched {
		if err := results[i].err; err != nil {
			log.Debugf("Cannot count %s for %s: %v", resource.GVR.String(), config.Name, err)
			complete = false
			continue
		}
		counts[resource.Name] += results[i].count
	}
	return counts, complete
}

// objectCounter counts the objects of the API server.
type objectCounter struct {
	counts *refreshedCache[cluster.WatchedResource, int]
	served *refreshedCache[struct{}, []*metav1.APIResourceList]
}

type listFunc func(ctx context.Context, resource cluster.WatchedResource, options metav1.ListOptions) (*metav1.PartialObjectMetadataList, error)

func newObjectCounter(list listFunc, discover func() ([]*metav1.APIResourceList, error)) *objectCounter {
	slots := make(chan struct{}, countConcurrency)
	return &objectCounter{
		served: newRefreshedCache(func(struct{}) ([]*metav1.APIResourceList, error) { return discover() }),
		counts: newRefreshedCache(func(resource cluster.WatchedResource) (int, error) {
			ctx, cancel := context.WithTimeout(context.Background(), countTimeout)
			defer cancel()
			select {
			case slots <- struct{}{}:
				defer func() { <-slots }()
			case <-ctx.Done():
				return 0, ctx.Err()
			}
			start := time.Now()
			count, err := countObjects(ctx, list, resource)
			log.Debugf("Counted %d %s in namespace %q in %s (error: %v)", count, resource.GVR.String(), resource.Namespace, time.Since(start), err)
			return count, err
		}),
	}
}

func (c *objectCounter) reset() {
	c.counts.reset()
	c.served.reset()
}

func countObjects(ctx context.Context, list listFunc, resource cluster.WatchedResource) (int, error) {
	// The API server returns how many objects remain after the first one, but
	// neither with a selector nor from its cache. The selected objects are few,
	// so they are all listed, from the cache because it's cheaper.
	options := metav1.ListOptions{Limit: 1}
	if resource.LabelSelector != "" || resource.FieldSelector != "" {
		options = metav1.ListOptions{LabelSelector: resource.LabelSelector, FieldSelector: resource.FieldSelector, ResourceVersion: "0"}
	}
	objects, err := list(ctx, resource, options)
	if apierrors.IsNotFound(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	count := len(objects.Items)
	if objects.RemainingItemCount != nil {
		return count + int(*objects.RemainingItemCount), nil
	}
	if objects.Continue != "" {
		return 0, errors.New("the API server doesn't return the number of objects")
	}
	return count, nil
}

var metadataClient = sync.OnceValues(func() (metadata.Interface, error) {
	config, err := apiserver.GetClientConfig(countTimeout, countQPS, countBurst)
	if err != nil {
		return nil, err
	}
	return metadata.NewForConfig(config)
})

func listMetadata(ctx context.Context, resource cluster.WatchedResource, options metav1.ListOptions) (*metav1.PartialObjectMetadataList, error) {
	client, err := metadataClient()
	if err != nil {
		return nil, err
	}
	return client.Resource(resource.GVR).Namespace(resource.Namespace).List(ctx, options)
}

func discoverResources() ([]*metav1.APIResourceList, error) {
	client, err := apiserver.GetAPIClient()
	if err != nil {
		return nil, err
	}
	_, resources, err := client.Cl.Discovery().ServerGroupsAndResources()
	if err != nil && !discovery.IsGroupDiscoveryFailedError(err) {
		return nil, fmt.Errorf("unable to discover the API resources: %w", err)
	}
	return resources, nil
}

// refreshedCache caches the results of slow requests, including the failures.
// An expired result is still returned while a new request replaces it, so only
// the first request for a key makes the callers wait.
type refreshedCache[K comparable, V any] struct {
	fetch   func(K) (V, error)
	mu      sync.Mutex
	entries map[K]*cacheEntry[V]
}

type cacheEntry[V any] struct {
	started  time.Time
	done     chan struct{} // closed once value and err are set
	value    V
	err      error
	previous *cacheEntry[V] // done
}

func newRefreshedCache[K comparable, V any](fetch func(K) (V, error)) *refreshedCache[K, V] {
	return &refreshedCache[K, V]{fetch: fetch, entries: map[K]*cacheEntry[V]{}}
}

func (c *refreshedCache[K, V]) reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries = map[K]*cacheEntry[V]{}
}

func (e *cacheEntry[V]) isDone() bool {
	select {
	case <-e.done:
		return true
	default:
		return false
	}
}

func (c *refreshedCache[K, V]) get(ctx context.Context, key K) (V, error) {
	c.mu.Lock()
	entry := c.entries[key]
	if entry == nil || entry.isDone() && time.Since(entry.started) >= countTTL {
		var previous *cacheEntry[V]
		if entry != nil {
			previous = &cacheEntry[V]{value: entry.value, err: entry.err}
		}
		entry = &cacheEntry[V]{started: time.Now(), done: make(chan struct{}), previous: previous}
		c.entries[key] = entry
		go func(entry *cacheEntry[V]) {
			entry.value, entry.err = c.fetch(key)
			if entry.err != nil && previous != nil && previous.err == nil {
				entry.value, entry.err = previous.value, nil
			}
			close(entry.done)
		}(entry)
	}
	c.mu.Unlock()

	if !entry.isDone() {
		if entry.previous != nil {
			return entry.previous.value, entry.previous.err
		}
		// Measured from the start of the request, so that a slow one doesn't
		// delay every caller.
		ctx, cancel := context.WithDeadline(ctx, entry.started.Add(estimateTimeout))
		defer cancel()
		select {
		case <-entry.done:
		case <-ctx.Done():
			var zero V
			return zero, ctx.Err()
		}
	}
	return entry.value, entry.err
}
