// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver && test

package spot_test

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	fakeclientset "k8s.io/client-go/kubernetes/fake"

	nooptagger "github.com/DataDog/datadog-agent/comp/core/tagger/impl-noop"
	"github.com/DataDog/datadog-agent/pkg/aggregator/mocksender"
	"github.com/DataDog/datadog-agent/pkg/aggregator/sender"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/autoscaling/cluster/spot"
	checkid "github.com/DataDog/datadog-agent/pkg/collector/check/id"
	"github.com/DataDog/datadog-agent/pkg/util/common"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/apiserver"
)

// senderManager returns the same sender for any id.
type senderManager struct {
	sender.SenderManager
	sender sender.Sender
}

func (m *senderManager) GetSender(checkid.ID) (sender.Sender, error) { return m.sender, nil }

// TestStartSpotSchedulingStopsWithContext starts the spot scheduling, and ends its context.
// A synctest bubble does not end while a goroutine of it is blocked, so synctest.Test fails with
// "deadlock: main bubble goroutine has exited but blocked goroutines remain" when the scheduling
// leaves a goroutine after its context ended, for example the one of an event broadcaster.
func TestStartSpotSchedulingStopsWithContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		common.ResetMainCtx()
		t.Cleanup(common.ResetMainCtx)
		_, cancelMainCtx := common.GetMainCtxCancel() // WLM uses main context
		defer cancelMainCtx()

		cluster := newFakeCluster(t)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		// A bare MockSender, without a demultiplexer: its goroutines would stay in the bubble.
		s := new(mocksender.MockSender)
		s.SetupAcceptAll()

		apiCl := &apiserver.APIClient{
			Cl:                fakeclientset.NewClientset(),
			DynamicInformerCl: cluster.DynamicClient(),
		}
		_, err := spot.StartSpotScheduling(ctx, "cluster-id", cluster.WLM(), apiCl, func() bool { return true }, &senderManager{sender: s}, nooptagger.NewComponent())
		require.NoError(t, err)

		time.Sleep(time.Minute)
		synctest.Wait()
		cancel()
	})
}
