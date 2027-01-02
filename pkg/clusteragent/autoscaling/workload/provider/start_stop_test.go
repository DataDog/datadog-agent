// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver && test

package provider_test

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/fx"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic/dynamicinformer"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/informers"
	fakeclientset "k8s.io/client-go/kubernetes/fake"
	metadatafake "k8s.io/client-go/metadata/fake"
	scalefake "k8s.io/client-go/scale/fake"

	coreconfig "github.com/DataDog/datadog-agent/comp/core/config"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	nooptagger "github.com/DataDog/datadog-agent/comp/core/tagger/impl-noop"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	workloadmetafxmock "github.com/DataDog/datadog-agent/comp/core/workloadmeta/fx-mock"
	workloadmetamock "github.com/DataDog/datadog-agent/comp/core/workloadmeta/mock"
	"github.com/DataDog/datadog-agent/pkg/aggregator/mocksender"
	"github.com/DataDog/datadog-agent/pkg/aggregator/sender"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/autoscaling/autoscalinggate"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/autoscaling/workload/provider"
	checkid "github.com/DataDog/datadog-agent/pkg/collector/check/id"
	rcmock "github.com/DataDog/datadog-agent/pkg/config/remote/client/mock"
	"github.com/DataDog/datadog-agent/pkg/util/common"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/apiserver"
)

// senderManager returns the same sender for any id.
type senderManager struct {
	sender.SenderManager
	sender sender.Sender
}

func (m *senderManager) GetSender(checkid.ID) (sender.Sender, error) { return m.sender, nil }

// TestStartWorkloadAutoscalingStopsWithContext starts the workload autoscaling, and ends its context.
// A synctest bubble does not end while a goroutine of it is blocked, so synctest.Test fails with
// "deadlock: main bubble goroutine has exited but blocked goroutines remain" when the autoscaling
// leaves a goroutine after its context ended, for example the one of an event broadcaster.
func TestStartWorkloadAutoscalingStopsWithContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		common.ResetMainCtx()
		t.Cleanup(common.ResetMainCtx)
		_, cancelMainCtx := common.GetMainCtxCancel() // WLM uses main context
		defer cancelMainCtx()

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		wlm := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
			fx.Provide(func() log.Component { return logmock.New(t) }),
			fx.Provide(func() coreconfig.Component { return coreconfig.NewMock(t) }),
			fx.Supply(ctx),
			workloadmetafxmock.MockModule(workloadmeta.NewParams()),
		))

		// A bare MockSender, without a demultiplexer: its goroutines would stay in the bubble.
		s := new(mocksender.MockSender)
		s.SetupAcceptAll()

		scheme := runtime.NewScheme()
		dynamicClient := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, map[schema.GroupVersionResource]string{
			{Group: "datadoghq.com", Version: "v1alpha2", Resource: "datadogpodautoscalers"}:               "DatadogPodAutoscalerList",
			{Group: "datadoghq.com", Version: "v1alpha2", Resource: "datadogpodautoscalerclusterprofiles"}: "DatadogPodAutoscalerClusterProfileList",
		})
		client := fakeclientset.NewClientset()
		apiCl := &apiserver.APIClient{
			Cl:                     client,
			DynamicCl:              dynamicClient,
			DynamicInformerCl:      dynamicClient,
			ScaleCl:                &scalefake.FakeScaleClient{},
			RESTMapper:             meta.NewDefaultRESTMapper(nil),
			MetadataInformerCl:     metadatafake.NewSimpleMetadataClient(metadatafake.NewTestScheme()),
			InformerFactory:        informers.NewSharedInformerFactory(client, 0),
			DynamicInformerFactory: dynamicinformer.NewDynamicSharedInformerFactory(dynamicClient, 0),
		}

		_, err := provider.StartWorkloadAutoscaling(ctx, "cluster-id", "cluster", func() bool { return true }, apiCl, rcmock.New(), wlm, nooptagger.NewComponent(), &senderManager{sender: s}, autoscalinggate.New())
		require.NoError(t, err)

		time.Sleep(time.Minute)
		synctest.Wait()
		cancel()
	})
}
