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
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

const (
	testPodName      = "dca-0"
	testPodNamespace = "datadog"
)

func newPodDeletionCostEngine(t *testing.T) (*LeaderEngine, *fake.Clientset) {
	client := fake.NewClientset(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: testPodName, Namespace: testPodNamespace, Annotations: map[string]string{"keep": "me"}},
	})
	return &LeaderEngine{
		ctx:                t.Context(),
		HolderIdentity:     testPodName,
		podNamespace:       testPodNamespace,
		setPodDeletionCost: true,
		coreClient:         client.CoreV1(),
	}, client
}

func getPodAnnotations(t *testing.T, client *fake.Clientset) map[string]string {
	pod, err := client.CoreV1().Pods(testPodNamespace).Get(context.Background(), testPodName, metav1.GetOptions{})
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

func TestPodDeletionCostFollowsLeadership(t *testing.T) {
	le, client := newPodDeletionCostEngine(t)

	le.updateLeaderIdentity(testPodName)
	le.reconcilePodDeletionCost()
	assert.Equal(t, map[string]string{"keep": "me", podDeletionCostAnnotation: leaderPodDeletionCost}, getPodAnnotations(t, client))

	le.reconcilePodDeletionCost()
	assert.Equal(t, 1, countPodPatches(client), "no patch when the pod already matches")

	le.updateLeaderIdentity("other")
	le.reconcilePodDeletionCost()
	assert.Equal(t, map[string]string{"keep": "me"}, getPodAnnotations(t, client))
}

func TestPodDeletionCostClearsStaleAnnotationOnStart(t *testing.T) {
	le, client := newPodDeletionCostEngine(t)
	_, err := client.CoreV1().Pods(testPodNamespace).Patch(t.Context(), testPodName, types.MergePatchType,
		[]byte(`{"metadata":{"annotations":{"controller.kubernetes.io/pod-deletion-cost":"1000"}}}`), metav1.PatchOptions{})
	require.NoError(t, err)

	le.reconcilePodDeletionCost()
	assert.Equal(t, map[string]string{"keep": "me"}, getPodAnnotations(t, client))
}

func TestPodDeletionCostRetriesAfterPatchError(t *testing.T) {
	le, client := newPodDeletionCostEngine(t)
	fail := true
	client.PrependReactor("patch", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		if fail {
			return true, nil, errors.New("forbidden")
		}
		return false, nil, nil
	})
	le.updateLeaderIdentity(testPodName)

	le.reconcilePodDeletionCost()
	assert.Nil(t, le.podDeletionCostApplied)
	assert.True(t, le.podDeletionCostFailing)
	assert.NotContains(t, getPodAnnotations(t, client), podDeletionCostAnnotation)

	fail = false
	le.reconcilePodDeletionCost()
	assert.False(t, le.podDeletionCostFailing)
	assert.Equal(t, leaderPodDeletionCost, getPodAnnotations(t, client)[podDeletionCostAnnotation])
}

func TestPodDeletionCostReconcilerReactsToLeadership(t *testing.T) {
	le, client := newPodDeletionCostEngine(t)
	patched := make(chan string, 4)
	client.PrependReactor("patch", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
		patched <- string(a.(k8stesting.PatchAction).GetPatch())
		return false, nil, nil
	})
	ctx, cancel := context.WithCancel(t.Context())
	le.ctx = ctx
	le.podDeletionCostKick = make(chan struct{}, 1)
	done := make(chan struct{})
	go func() {
		le.runPodDeletionCostReconciler(time.Hour)
		close(done)
	}()

	assert.Contains(t, <-patched, "null", "the first pass clears stale state")
	le.updateLeaderIdentity(testPodName)
	le.kickPodDeletionCost()
	assert.Contains(t, <-patched, `"1000"`)

	cancel()
	<-done
}
