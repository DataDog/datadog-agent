// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package leaderelection

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/apiserver/common/namespace"
)

const testPodName = "dca-0"

func newPodDeletionCostEngine(t *testing.T) (*LeaderEngine, *fake.Clientset) {
	client := fake.NewClientset(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: testPodName, Namespace: namespace.GetMyNamespace(), Annotations: map[string]string{"keep": "me"}},
	})
	return &LeaderEngine{
		ctx:            t.Context(),
		HolderIdentity: testPodName,
		coreClient:     client.CoreV1(),
		leaderMetric:   &dummyGauge{},
	}, client
}

func getPodAnnotations(t *testing.T, client *fake.Clientset) map[string]string {
	pod, err := client.CoreV1().Pods(namespace.GetMyNamespace()).Get(context.Background(), testPodName, metav1.GetOptions{})
	require.NoError(t, err)
	return pod.Annotations
}

func countPodPatches(client *fake.Clientset) int {
	n := 0
	for _, a := range client.Actions() {
		if a.GetVerb() == "patch" && a.GetResource().Resource == "pods" {
			n++
		}
	}
	return n
}

func TestPodDeletionCostStartAndStopLeading(t *testing.T) {
	le, client := newPodDeletionCostEngine(t)

	le.updateLeaderIdentity(testPodName)
	le.setPodDeletionCost(t.Context(), true)
	assert.Equal(t, map[string]string{"keep": "me", podDeletionCostAnnotation: leaderPodDeletionCost}, getPodAnnotations(t, client))

	le.onStoppedLeading()
	assert.Equal(t, map[string]string{"keep": "me"}, getPodAnnotations(t, client))
}

func TestPodDeletionCostClearedWhenNewLeaderAlreadyRecorded(t *testing.T) {
	le, client := newPodDeletionCostEngine(t)
	le.updateLeaderIdentity(testPodName)
	le.setPodDeletionCost(t.Context(), true)

	// OnNewLeader can record the next leader before OnStoppedLeading runs.
	le.updateLeaderIdentity("other")
	le.onStoppedLeading()
	assert.Equal(t, map[string]string{"keep": "me"}, getPodAnnotations(t, client))
}

func TestPodDeletionCostClearedOnShutdown(t *testing.T) {
	le, client := newPodDeletionCostEngine(t)
	ctx, cancel := context.WithCancel(t.Context())
	le.ctx = ctx
	le.updateLeaderIdentity(testPodName)
	le.setPodDeletionCost(t.Context(), true)

	cancel()
	le.onStoppedLeading()
	assert.Equal(t, map[string]string{"keep": "me"}, getPodAnnotations(t, client))
}

func TestPodDeletionCostSkippedWhenContextDone(t *testing.T) {
	le, client := newPodDeletionCostEngine(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	le.setPodDeletionCost(ctx, true)
	assert.Zero(t, countPodPatches(client))
}

func TestPodDeletionCostRetriesTransientError(t *testing.T) {
	le, client := newPodDeletionCostEngine(t)
	failures := 2
	client.PrependReactor("patch", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		if failures > 0 {
			failures--
			return true, nil, errors.New("transient")
		}
		return false, nil, nil
	})

	le.setPodDeletionCost(t.Context(), true)
	assert.Equal(t, leaderPodDeletionCost, getPodAnnotations(t, client)[podDeletionCostAnnotation])
}

func TestPodDeletionCostGivesUp(t *testing.T) {
	le, client := newPodDeletionCostEngine(t)
	client.PrependReactor("patch", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("forbidden")
	})

	le.setPodDeletionCost(t.Context(), true)
	assert.Equal(t, 4, countPodPatches(client))
	assert.NotContains(t, getPodAnnotations(t, client), podDeletionCostAnnotation)
}
