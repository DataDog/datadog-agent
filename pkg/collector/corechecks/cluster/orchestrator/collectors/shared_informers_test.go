// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package collectors

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clientfeatures "k8s.io/client-go/features"
	clientfeaturestesting "k8s.io/client-go/features/testing"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/cache"

	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/sharedinformers"
)

// TestSharedInformersReleaseRemovesHandlers pins that a released check stops
// getting events from an informer that another check still holds.
func TestSharedInformersReleaseRemovesHandlers(t *testing.T) {
	clientfeaturestesting.SetFeatureDuringTest(t, clientfeatures.WatchListClient, false)
	client := fake.NewClientset()
	registry := sharedinformers.NewRegistry()
	key := sharedinformers.Key{GVR: appsv1.SchemeGroupVersion.WithResource("deployments")}
	otherHandle, err := registry.Acquire(client, key)
	require.NoError(t, err)
	defer otherHandle.Release()
	other := otherHandle.Informer

	s := NewSharedInformers(registry, client, "")
	informer, ok, err := s.Informer(key)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Error(t, informer.SetTransform(nil))

	var events atomic.Int32
	_, err = informer.AddEventHandler(cache.ResourceEventHandlerFuncs{AddFunc: func(interface{}) { events.Add(1) }})
	require.NoError(t, err)
	assert.False(t, other.HasSynced(), "the informer starts when the check runs it")
	stop := make(chan struct{})
	defer close(stop)
	go informer.Run(stop)

	create := func(name string) {
		_, err := client.AppsV1().Deployments("default").Create(t.Context(), &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}}, metav1.CreateOptions{})
		require.NoError(t, err)
	}
	create("a")
	require.Eventually(t, func() bool { return events.Load() == 1 }, 10*time.Second, 10*time.Millisecond)

	s.Release()
	assert.Equal(t, 1, registry.Refs(key))
	create("b")
	require.Eventually(t, func() bool { return len(other.GetStore().List()) == 2 }, 10*time.Second, 10*time.Millisecond)
	assert.Never(t, func() bool { return events.Load() != 1 }, 100*time.Millisecond, 10*time.Millisecond)

	_, err = informer.AddEventHandler(cache.ResourceEventHandlerFuncs{})
	assert.Error(t, err, "a released informer takes no handlers")
	_, ok, _ = s.Informer(key)
	assert.False(t, ok, "a released check does not share again")
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	informer.Run(ctx.Done())
	assert.False(t, other.IsStopped(), "the check cannot stop the shared informer")
}
