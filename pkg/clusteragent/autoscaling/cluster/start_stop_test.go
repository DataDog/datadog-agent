// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver && test

package cluster_test

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic/dynamicinformer"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	fakeclientset "k8s.io/client-go/kubernetes/fake"

	"github.com/DataDog/datadog-agent/pkg/aggregator/mocksender"
	"github.com/DataDog/datadog-agent/pkg/aggregator/sender"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/autoscaling/cluster"
	checkid "github.com/DataDog/datadog-agent/pkg/collector/check/id"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/remoteconfig/state"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/apiserver"
)

// senderManager returns the same sender for any id.
type senderManager struct {
	sender.SenderManager
	sender sender.Sender
}

func (m *senderManager) GetSender(checkid.ID) (sender.Sender, error) { return m.sender, nil }

// rcClient ignores the subscriptions.
type rcClient struct{}

func (rcClient) SubscribeIgnoreExpiration(string, func(map[string]state.RawConfig, func(string, state.ApplyStatus))) {
}

// TestStartClusterAutoscalingStopsWithContext starts the cluster autoscaling, and ends its context.
// A synctest bubble does not end while a goroutine of it is blocked, so synctest.Test fails with
// "deadlock: main bubble goroutine has exited but blocked goroutines remain" when the autoscaling
// leaves a goroutine after its context ended, for example the one of an event broadcaster.
func TestStartClusterAutoscalingStopsWithContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		configmock.New(t)

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		// A bare MockSender, without a demultiplexer: its goroutines would stay in the bubble.
		s := new(mocksender.MockSender)
		s.SetupAcceptAll()

		dynamicClient := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
			{Group: "karpenter.sh", Version: "v1", Resource: "nodepools"}: "NodePoolList",
		})
		apiCl := &apiserver.APIClient{
			Cl:                     fakeclientset.NewClientset(),
			DynamicInformerCl:      dynamicClient,
			DynamicInformerFactory: dynamicinformer.NewDynamicSharedInformerFactory(dynamicClient, 0),
		}

		err := cluster.StartClusterAutoscaling(ctx, "cluster-id", "cluster", func() bool { return true }, apiCl, rcClient{}, &senderManager{sender: s})
		require.NoError(t, err)

		time.Sleep(time.Minute)
		synctest.Wait()
		cancel()
	})
}
