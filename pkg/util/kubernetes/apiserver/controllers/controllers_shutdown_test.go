// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package controllers

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"k8s.io/client-go/dynamic/fake"
	fake_k "k8s.io/client-go/kubernetes/fake"

	datadogclientmock "github.com/DataDog/datadog-agent/comp/autoscaling/datadogclient/mock"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
)

// requireReturnsOnStop starts run, waits for the controller to process a first
// key, calls stop and checks that run returns and shuts the queue down.
//
// Processing a key guarantees that the worker is inside its loop. A worker
// blocked in the work queue's Get() is not woken up by the stop channel
// (wait.Until only looks at it between two runs of the worker): run must shut
// the queue down itself. queueShuttingDown reports whether the queue of the
// worker is shut down. The tests run in a synctest bubble: a worker left
// blocked would make the bubble fail when the test ends.
func requireReturnsOnStop(t *testing.T, processed <-chan interface{}, stop context.CancelFunc, run func(), queueShuttingDown func() bool) {
	t.Helper()

	done := make(chan struct{})
	go func() {
		defer close(done)
		run()
	}()

	select {
	case <-processed:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "timeout waiting for the controller to process a first key")
	}

	stop()

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "the controller did not return after the stop channel was closed")
	}
	// The worker is blocked in Get() until its queue is shut down.
	require.True(t, queueShuttingDown(), "the controller did not shut its queue down")
}

func TestRunHPAReturnsOnStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		configmock.New(t).SetInTest("kube_resources_namespace", "nsfoo")

		client := newClient(newFakeHorizontalPodAutoscaler("hpa_1", "nsfoo", "1", "foo", map[string]string{"foo": "bar"}))
		hctrl, inf := newFakeAutoscalerController(t, client, alwaysLeader, datadogclientmock.New(t).Comp)
		hctrl.autoscalers = make(chan interface{}, 1)
		// Unblock the worker, and the test, if runHPA does not return.
		t.Cleanup(hctrl.hpaQueue.ShutDown)

		// The context is also cancelled at the end of the test, which stops the informers.
		ctx, stop := context.WithCancel(t.Context())
		inf.Start(ctx.Done())

		requireReturnsOnStop(t, hctrl.autoscalers, stop, func() { hctrl.runHPA(ctx.Done()) }, func() bool { return hctrl.hpaQueue.ShuttingDown() })
	})
}

func TestRunWPAReturnsOnStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		configmock.New(t).SetInTest("kube_resources_namespace", "nsfoo")

		_, mockedWPA := newFakeWatermarkPodAutoscaler("wpa_1", "nsfoo", "1", "foo", map[string]string{"foo": "bar"})
		wpaClient := fake.NewSimpleDynamicClient(scheme, mockedWPA)
		hctrl, inf := newFakeWPAController(t, fake_k.NewSimpleClientset(), wpaClient, alwaysLeader, datadogclientmock.New(t).Comp)
		hctrl.autoscalers = make(chan interface{}, 1)
		// newFakeWPAController also creates an HPA queue, which runs background goroutines
		// until it is shut down, although runWPA only shuts down the WPA queue.
		t.Cleanup(hctrl.hpaQueue.ShutDown)
		ctx, stop := context.WithCancel(t.Context())

		requireReturnsOnStop(t, hctrl.autoscalers, stop, func() { hctrl.runWPA(ctx.Done(), wpaClient, inf) }, func() bool { return hctrl.wpaQueue.ShuttingDown() })
	})
}
