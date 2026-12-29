// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build clusterchecks && kubeapiserver

package clusterchecks

import (
	"context"
	"errors"
	"maps"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	taggerfxmock "github.com/DataDog/datadog-agent/comp/core/tagger/fx-mock"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
)

func watchedResource(name string) cluster.WatchedResource {
	return cluster.WatchedResource{Name: name, GVR: schema.GroupVersionResource{Version: "v1", Resource: name}}
}

func objectList(items int, remaining *int64, next string) *metav1.PartialObjectMetadataList {
	return &metav1.PartialObjectMetadataList{
		ListMeta: metav1.ListMeta{RemainingItemCount: remaining, Continue: next},
		Items:    make([]metav1.PartialObjectMetadata, items),
	}
}

func TestCountObjects(t *testing.T) {
	remaining := int64(41)
	forbidden := apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "", nil)
	withField, withLabel := watchedResource("pods"), watchedResource("configmaps")
	withField.FieldSelector = "spec.nodeName="
	withLabel.LabelSelector = "owner=helm"

	tests := []struct {
		name        string
		resource    cluster.WatchedResource
		list        *metav1.PartialObjectMetadataList
		err         error
		want        int
		wantErr     string
		wantOptions metav1.ListOptions
	}{
		{name: "many", resource: watchedResource("pods"), list: objectList(1, &remaining, "next"), want: 42, wantOptions: metav1.ListOptions{Limit: 1}},
		{name: "one", resource: watchedResource("pods"), list: objectList(1, nil, ""), want: 1, wantOptions: metav1.ListOptions{Limit: 1}},
		{name: "none", resource: watchedResource("pods"), list: objectList(0, nil, ""), wantOptions: metav1.ListOptions{Limit: 1}},
		{name: "limit ignored", resource: watchedResource("pods"), list: objectList(7, nil, ""), want: 7, wantOptions: metav1.ListOptions{Limit: 1}},
		{name: "no count", resource: watchedResource("pods"), list: objectList(1, nil, "next"), wantErr: "doesn't return the number", wantOptions: metav1.ListOptions{Limit: 1}},
		{name: "not served", resource: watchedResource("pods"), err: apierrors.NewNotFound(schema.GroupResource{}, ""), wantOptions: metav1.ListOptions{Limit: 1}},
		{name: "forbidden", resource: watchedResource("pods"), err: forbidden, wantErr: "forbidden", wantOptions: metav1.ListOptions{Limit: 1}},
		{name: "field selector", resource: withField, list: objectList(3, nil, ""), want: 3, wantOptions: metav1.ListOptions{FieldSelector: "spec.nodeName=", ResourceVersion: "0"}},
		{name: "label selector", resource: withLabel, list: objectList(3, nil, ""), want: 3, wantOptions: metav1.ListOptions{LabelSelector: "owner=helm", ResourceVersion: "0"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			count, err := countObjects(t.Context(), func(_ context.Context, resource cluster.WatchedResource, options metav1.ListOptions) (*metav1.PartialObjectMetadataList, error) {
				assert.Equal(t, tt.resource, resource)
				assert.Equal(t, tt.wantOptions, options)
				return tt.list, tt.err
			}, tt.resource)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, count)
		})
	}
}

// fakeAPI counts the list requests per resource.
type fakeAPI struct {
	counts map[string]int64 // negative when forbidden
	delay  map[string]time.Duration

	mu       sync.Mutex
	requests map[string]int
}

func (f *fakeAPI) list(ctx context.Context, resource cluster.WatchedResource, _ metav1.ListOptions) (*metav1.PartialObjectMetadataList, error) {
	key := resource.Namespace + "/" + resource.GVR.Resource
	f.mu.Lock()
	if f.requests == nil {
		f.requests = map[string]int{}
	}
	f.requests[key]++
	count := f.counts[key]
	f.mu.Unlock()
	select {
	case <-time.After(f.delay[key]):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if count < 0 {
		return nil, apierrors.NewForbidden(resource.GVR.GroupResource(), "", nil)
	}
	remaining := count - 1
	return objectList(1, &remaining, "next"), nil
}

func (f *fakeAPI) requestCounts() map[string]int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return maps.Clone(f.requests)
}

// newWatchEstimator returns an estimator of configs whose instances are the
// names of the watched resources.
func newWatchEstimator(api *fakeAPI, discoverErr error, watched map[string][]cluster.WatchedResource) *watchCostEstimator {
	return &watchCostEstimator{
		objects: newObjectCounter(api.list, func() ([]*metav1.APIResourceList, error) { return nil, discoverErr }),
		watched: func(instance integration.Data, _ []*metav1.APIResourceList) ([]cluster.WatchedResource, error) {
			resources, found := watched[string(instance)]
			if !found {
				return nil, errors.New("invalid instance")
			}
			return resources, nil
		},
	}
}

func TestWatchCostEstimator(t *testing.T) {
	extended := watchedResource("pods")
	extended.Name = "pods_extended"
	team1, team2 := watchedResource("jobs"), watchedResource("jobs")
	team1.Namespace, team2.Namespace = "team-1", "team-2"
	var manyNamespaces []cluster.WatchedResource
	for i := range maxCountsByInstance + 1 {
		resource := watchedResource("jobs")
		resource.Namespace = strconv.Itoa(i)
		manyNamespaces = append(manyNamespaces, resource)
	}
	watched := map[string][]cluster.WatchedResource{
		"pods":            {watchedResource("pods"), extended},
		"jobs":            {team1, team2},
		"secrets":         {watchedResource("secrets"), watchedResource("nodes")},
		"many-namespaces": manyNamespaces,
	}

	tests := []struct {
		name         string
		instance     string
		discoverErr  error
		want         map[string]int
		wantComplete bool
		wantRequests map[string]int
	}{
		{
			name:         "stores of the same objects share a count",
			instance:     "pods",
			want:         map[string]int{"pods": 500, "pods_extended": 500},
			wantComplete: true,
			wantRequests: map[string]int{"/pods": 1},
		},
		{
			name:         "namespaces add up",
			instance:     "jobs",
			want:         map[string]int{"jobs": 30},
			wantComplete: true,
			wantRequests: map[string]int{"team-1/jobs": 1, "team-2/jobs": 1},
		},
		{
			name:         "forbidden",
			instance:     "secrets",
			want:         map[string]int{"nodes": 7},
			wantRequests: map[string]int{"/secrets": 1, "/nodes": 1},
		},
		{name: "too many namespaces", instance: "many-namespaces"},
		{name: "invalid instance", instance: "invalid"},
		{name: "discovery failure", instance: "pods", discoverErr: errors.New("unavailable")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			api := &fakeAPI{counts: map[string]int64{"/pods": 500, "team-1/jobs": 10, "team-2/jobs": 20, "/secrets": -1, "/nodes": 7}}
			counts, complete := newWatchEstimator(api, tt.discoverErr, watched).estimate(t.Context(), integration.Data(tt.instance))
			assert.Equal(t, tt.want, counts)
			assert.Equal(t, tt.wantComplete, complete)
			assert.Equal(t, tt.wantRequests, api.requestCounts())
		})
	}
}

func TestEstimatesDoNotBlock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		api := &fakeAPI{counts: map[string]int64{"/pods": 500, "/nodes": 7}, delay: map[string]time.Duration{"/pods": 20 * time.Second}}
		estimator := newWatchEstimator(api, nil, map[string][]cluster.WatchedResource{"all": {watchedResource("pods"), watchedResource("nodes")}})
		estimate := func() (counts map[string]int, complete bool, took time.Duration) {
			start := time.Now()
			counts, complete = estimator.estimate(t.Context(), integration.Data("all"))
			return counts, complete, time.Since(start)
		}

		counts, complete, took := estimate()
		assert.Equal(t, map[string]int{"nodes": 7}, counts)
		assert.False(t, complete)
		assert.Equal(t, estimateTimeout, took)

		// The slow request goes on, but delays nothing else.
		_, complete, took = estimate()
		assert.False(t, complete)
		assert.Zero(t, took)

		time.Sleep(20 * time.Second)
		counts, complete, took = estimate()
		assert.Equal(t, map[string]int{"pods": 500, "nodes": 7}, counts)
		assert.True(t, complete)
		assert.Zero(t, took)
		assert.Equal(t, map[string]int{"/pods": 1, "/nodes": 1}, api.requestCounts())

		// Expired counts are used until the new ones are there, or if they fail.
		api.mu.Lock()
		api.counts = map[string]int64{"/pods": 600, "/nodes": -1}
		api.mu.Unlock()
		time.Sleep(countTTL)
		counts, _, took = estimate()
		assert.Equal(t, map[string]int{"pods": 500, "nodes": 7}, counts)
		assert.Zero(t, took)
		time.Sleep(30 * time.Second)
		counts, complete, _ = estimate()
		assert.Equal(t, map[string]int{"pods": 600, "nodes": 7}, counts)
		assert.True(t, complete)
		assert.Equal(t, map[string]int{"/pods": 2, "/nodes": 2}, api.requestCounts())

		// A new leader counts again.
		estimator.reset()
		estimate()
		assert.Equal(t, 3, api.requestCounts()["/nodes"])
		time.Sleep(countTimeout)
	})
}

func TestSlowEstimatesDelayOneConfig(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		api := &fakeAPI{counts: map[string]int64{"/pods": 500, "/nodes": 7}, delay: map[string]time.Duration{"/pods": 20 * time.Second, "/nodes": 20 * time.Second}}
		d := &dispatcher{store: newClusterStore(), costEstimators: map[string]costEstimator{ksmCheck: newWatchEstimator(api, nil, map[string][]cluster.WatchedResource{
			"id: pods": {watchedResource("pods")}, "id: nodes": {watchedResource("nodes")},
		})}}
		d.advancedDispatching.Store(true)
		pods, nodes := resourceCheck{name: ksmCheck, id: "pods"}, resourceCheck{name: ksmCheck, id: "nodes"}
		update := func(c resourceCheck) time.Duration {
			start := time.Now()
			d.updateEstimates([]integration.Config{c.config()})
			return time.Since(start)
		}

		assert.Equal(t, estimateTimeout, update(pods))
		assert.Zero(t, update(nodes))
		time.Sleep(21 * time.Second)
		assert.Zero(t, update(nodes))
		assert.True(t, d.store.estimates[nodes.digest()].complete)
	})
}

func TestQueuedCountsExpire(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		api := &fakeAPI{delay: map[string]time.Duration{}}
		var watched []cluster.WatchedResource
		for i := range 5 * countConcurrency {
			resource := watchedResource("pods")
			resource.Namespace = strconv.Itoa(i)
			api.delay[resource.Namespace+"/pods"] = time.Hour
			watched = append(watched, resource)
		}
		_, complete := newWatchEstimator(api, nil, map[string][]cluster.WatchedResource{"all": watched}).estimate(t.Context(), integration.Data("all"))
		assert.False(t, complete)

		// All of them time out together, however long the queue is.
		time.Sleep(countTimeout)
		synctest.Wait()
		requests := len(api.requestCounts())
		time.Sleep(10 * countTimeout)
		synctest.Wait()
		assert.Len(t, api.requestCounts(), requests)
	})
}

func TestResourceBalancingSetting(t *testing.T) {
	cfg := configmock.New(t)
	assert.Empty(t, newDispatcher(taggerfxmock.SetupFakeTagger(t), nil).costEstimators)

	cfg.SetInTest("cluster_checks.resource_balancing_enabled", true)
	estimators := newDispatcher(taggerfxmock.SetupFakeTagger(t), nil).costEstimators
	assert.Contains(t, estimators, ksmCheck)
	assert.Contains(t, estimators, orchCheck)
}
