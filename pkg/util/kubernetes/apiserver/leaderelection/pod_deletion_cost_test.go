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
	coordv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/apiserver/common/namespace"
)

const testPodName = "dca-0"

func newPodDeletionCostEngine(t *testing.T, enabled bool) (*LeaderEngine, *fake.Clientset) {
	configmock.New(t).SetInTest("leader_election_set_pod_deletion_cost", enabled)
	client := fake.NewClientset(
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: testPodName, Namespace: namespace.GetMyNamespace(), Annotations: map[string]string{"keep": "me"}}},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "leader", Namespace: "default", Annotations: map[string]string{"control-plane.alpha.kubernetes.io/leader": `{"holderIdentity":"dca-0","leaderTransitions":4}`}}},
	)
	return &LeaderEngine{
		ctx:             t.Context(),
		lockType:        "configmaps",
		LeaseName:       "leader",
		LeaderNamespace: "default",
		HolderIdentity:  testPodName,
		coreClient:      client.CoreV1(),
		leaderMetric:    &dummyGauge{},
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
	le, client := newPodDeletionCostEngine(t, true)

	le.updateLeaderIdentity(testPodName)
	le.setPodDeletionCost(t.Context(), true)
	assert.Equal(t, map[string]string{"keep": "me", podDeletionCostAnnotation: "5"}, getPodAnnotations(t, client))

	le.onStoppedLeading()
	<-le.podCostDone
	assert.Equal(t, map[string]string{"keep": "me"}, getPodAnnotations(t, client))
}

func TestPodDeletionCostClearedWhenNewLeaderAlreadyRecorded(t *testing.T) {
	le, client := newPodDeletionCostEngine(t, true)
	le.updateLeaderIdentity(testPodName)
	le.setPodDeletionCost(t.Context(), true)

	// OnNewLeader can record the next leader before OnStoppedLeading runs.
	le.updateLeaderIdentity("other")
	le.onStoppedLeading()
	<-le.podCostDone
	assert.Equal(t, map[string]string{"keep": "me"}, getPodAnnotations(t, client))
}

func TestPodDeletionCostClearedOnShutdown(t *testing.T) {
	le, client := newPodDeletionCostEngine(t, true)
	ctx, cancel := context.WithCancel(t.Context())
	le.ctx = ctx
	le.updateLeaderIdentity(testPodName)
	le.setPodDeletionCost(t.Context(), true)

	cancel()
	le.onStoppedLeading()
	<-le.podCostDone
	assert.Equal(t, map[string]string{"keep": "me"}, getPodAnnotations(t, client))
}

func TestPodDeletionCostDisabled(t *testing.T) {
	le, client := newPodDeletionCostEngine(t, false)

	le.setPodDeletionCost(t.Context(), true)
	assert.Zero(t, countPodPatches(client))
}

func TestPodDeletionCostSkippedWhenContextDone(t *testing.T) {
	le, client := newPodDeletionCostEngine(t, true)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	le.setPodDeletionCost(ctx, true)
	assert.Zero(t, countPodPatches(client))
}

func TestPodDeletionCostRetriesTransientError(t *testing.T) {
	le, client := newPodDeletionCostEngine(t, true)
	failures := 2
	client.PrependReactor("patch", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		if failures > 0 {
			failures--
			return true, nil, errors.New("transient")
		}
		return false, nil, nil
	})

	le.setPodDeletionCost(t.Context(), true)
	assert.Equal(t, "5", getPodAnnotations(t, client)[podDeletionCostAnnotation])
}

func TestPodDeletionCostGivesUp(t *testing.T) {
	le, client := newPodDeletionCostEngine(t, true)
	client.PrependReactor("patch", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("forbidden")
	})

	le.setPodDeletionCost(t.Context(), true)
	assert.Equal(t, 4, countPodPatches(client))
	assert.NotContains(t, getPodAnnotations(t, client), podDeletionCostAnnotation)
}

func TestPodDeletionCostWritesAreOrdered(t *testing.T) {
	le, client := newPodDeletionCostEngine(t, true)
	entered := make(chan struct{})
	release := make(chan struct{})
	client.PrependReactor("patch", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		select {
		case <-entered:
		default:
			close(entered)
			<-release
		}
		return false, nil, nil
	})
	le.queuePodDeletionCost(context.Background(), false)
	<-entered
	le.queuePodDeletionCost(t.Context(), true)
	close(release)
	<-le.podCostDone
	assert.Equal(t, "5", getPodAnnotations(t, client)[podDeletionCostAnnotation])
}

func TestPodDeletionCostRejectsStaleLeader(t *testing.T) {
	le, client := newPodDeletionCostEngine(t, true)
	le.HolderIdentity = "former-leader"
	le.setPodDeletionCost(t.Context(), true)
	assert.Zero(t, countPodPatches(client))
}

func TestPodDeletionCostLeaseTransitions(t *testing.T) {
	le, client := newPodDeletionCostEngine(t, true)
	transitions := int32(7)
	_, err := client.CoordinationV1().Leases("default").Create(t.Context(), &coordv1.Lease{
		ObjectMeta: metav1.ObjectMeta{Name: "leader", Namespace: "default"},
		Spec:       coordv1.LeaseSpec{HolderIdentity: &le.HolderIdentity, LeaseTransitions: &transitions},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	le.lockType = "leases"
	le.coordClient = client.CoordinationV1()
	le.setPodDeletionCost(t.Context(), true)
	assert.Equal(t, "8", getPodAnnotations(t, client)[podDeletionCostAnnotation])
}

func TestPodDeletionCostCleanupDoesNotBlock(t *testing.T) {
	le, client := newPodDeletionCostEngine(t, true)
	entered := make(chan struct{})
	release := make(chan struct{})
	client.PrependReactor("patch", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		close(entered)
		<-release
		return false, nil, nil
	})
	returned := make(chan struct{})
	go func() {
		le.onStoppedLeading()
		close(returned)
	}()
	select {
	case <-returned:
	case <-time.After(time.Second):
		close(release)
		t.Fatal("onStoppedLeading blocked on the pod patch")
	}
	<-entered
	close(release)
	<-le.podCostDone
}
