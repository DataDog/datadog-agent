// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package sharedinformers

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	clientfeatures "k8s.io/client-go/features"
	clientfeaturestesting "k8s.io/client-go/features/testing"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
)

type countingClient struct {
	*fake.Clientset
	mu      sync.Mutex
	actions map[string]int
}

func newCountingClient(t *testing.T, objects ...runtime.Object) *countingClient {
	clientfeaturestesting.SetFeatureDuringTest(t, clientfeatures.WatchListClient, false)
	c := &countingClient{Clientset: fake.NewClientset(objects...), actions: map[string]int{}}
	count := func(action k8stesting.Action) {
		c.mu.Lock()
		c.actions[action.GetVerb()+" "+action.GetResource().Resource]++
		c.mu.Unlock()
	}
	c.PrependReactor("list", "*", func(action k8stesting.Action) (bool, runtime.Object, error) {
		count(action)
		return false, nil, nil
	})
	c.PrependWatchReactor("*", func(action k8stesting.Action) (bool, watch.Interface, error) {
		count(action)
		return false, nil, nil
	})
	return c
}

func (c *countingClient) count(verb, resource string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.actions[verb+" "+resource]
}

func deployment(name string) *appsv1.Deployment {
	return &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", UID: types.UID("uid-" + name)}}
}

var deploymentsKey = Key{GVR: deployments}

// acquire acquires and starts the informer of a key.
func acquire(r *Registry, client *countingClient, key Key) (cache.SharedIndexInformer, func(), error) {
	h, err := r.Acquire(client, key)
	if err != nil {
		return nil, nil, err
	}
	h.Start()
	return h.Informer, h.Release, nil
}

func waitSynced(t *testing.T, informer cache.SharedIndexInformer) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	require.True(t, cache.WaitForCacheSync(ctx.Done(), informer.HasSynced))
}

func TestAcquireSharesOneListAndWatch(t *testing.T) {
	client := newCountingClient(t, deployment("a"))
	r := NewRegistry()

	h, err := r.Acquire(client, deploymentsKey)
	require.NoError(t, err)
	assert.Never(t, func() bool { return client.count("list", "deployments") > 0 }, 50*time.Millisecond, 10*time.Millisecond, "the informer starts on Start")
	h.Release()

	first, release1, err := acquire(r, client, deploymentsKey)
	require.NoError(t, err)
	second, release2, err := acquire(r, client, deploymentsKey)
	require.NoError(t, err)
	assert.Same(t, first, second)
	assert.Equal(t, 2, r.Refs(deploymentsKey))

	waitSynced(t, first)
	require.Eventually(t, func() bool { return client.count("watch", "deployments") == 1 }, 10*time.Second, 10*time.Millisecond)
	assert.Equal(t, 1, client.count("list", "deployments"))

	release1()
	release1()
	assert.Equal(t, 1, r.Refs(deploymentsKey))
	assert.False(t, first.IsStopped())

	release2()
	assert.Equal(t, 0, r.Refs(deploymentsKey))
	assert.Eventually(t, first.IsStopped, 10*time.Second, 10*time.Millisecond)
}

func TestAcquireAfterLastReleaseStartsANewInformer(t *testing.T) {
	client := newCountingClient(t, deployment("a"))
	r := NewRegistry()

	first, release, err := acquire(r, client, deploymentsKey)
	require.NoError(t, err)
	waitSynced(t, first)
	release()

	second, release, err := acquire(r, client, deploymentsKey)
	require.NoError(t, err)
	defer release()
	assert.NotSame(t, first, second)
	waitSynced(t, second)
	assert.Len(t, second.GetStore().List(), 1)
	assert.Equal(t, 2, client.count("list", "deployments"))
}

func TestDifferentKeysDoNotShare(t *testing.T) {
	client := newCountingClient(t)
	r := NewRegistry()

	a, releaseA, err := acquire(r, client, deploymentsKey)
	require.NoError(t, err)
	defer releaseA()
	b, releaseB, err := acquire(r, client, Key{GVR: deployments, Namespace: "default"})
	require.NoError(t, err)
	defer releaseB()
	assert.NotSame(t, a, b)

	_, _, err = acquire(r, client, Key{GVR: deployments.GroupVersion().WithResource("statefulsets")})
	assert.Error(t, err)
}

func TestAcquireWithAnotherClientFails(t *testing.T) {
	r := NewRegistry()
	_, release, err := acquire(r, newCountingClient(t), deploymentsKey)
	require.NoError(t, err)
	defer release()

	_, err = r.Acquire(newCountingClient(t), deploymentsKey)
	assert.Error(t, err)
}

// A late handler gets the stored objects as adds, so a consumer that joins a
// running informer starts complete.
func TestLateHandlerGetsStoredObjects(t *testing.T) {
	client := newCountingClient(t, deployment("a"), deployment("b"))
	r := NewRegistry()
	informer, release, err := acquire(r, client, deploymentsKey)
	require.NoError(t, err)
	defer release()
	waitSynced(t, informer)

	var mu sync.Mutex
	var added []string
	_, err = informer.AddEventHandler(cache.ResourceEventHandlerFuncs{AddFunc: func(obj interface{}) {
		mu.Lock()
		added = append(added, obj.(*appsv1.Deployment).Name)
		mu.Unlock()
	}})
	require.NoError(t, err)
	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		mu.Lock()
		defer mu.Unlock()
		assert.ElementsMatch(c, []string{"a", "b"}, added)
	}, 10*time.Second, 10*time.Millisecond)
	assert.Equal(t, 1, client.count("list", "deployments"))
}

func TestConcurrentAcquireAndRelease(t *testing.T) {
	client := newCountingClient(t, deployment("a"))
	r := NewRegistry()
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			for range 20 {
				informer, release, err := acquire(r, client, deploymentsKey)
				if !assert.NoError(t, err) {
					return
				}
				_ = informer.HasSynced()
				release()
			}
		})
	}
	wg.Wait()
	assert.Equal(t, 0, r.Refs(deploymentsKey))
}
