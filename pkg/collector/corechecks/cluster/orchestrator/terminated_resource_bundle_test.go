// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver && test

//nolint:revive // TODO(CAPP) Fix revive linter
package orchestrator

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"

	model "github.com/DataDog/agent-payload/v5/process"

	taggerfxmock "github.com/DataDog/datadog-agent/comp/core/tagger/fx-mock"
	core "github.com/DataDog/datadog-agent/pkg/collector/corechecks"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/collectors"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/collectors/k8s"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/collectors/sources"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/processors"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/registry"
	utilTypes "github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/util"

	"github.com/DataDog/datadog-agent/pkg/aggregator/mocksender"
	"github.com/DataDog/datadog-agent/pkg/orchestrator"
	orchcfg "github.com/DataDog/datadog-agent/pkg/orchestrator/config"
)

func TestGetResource(t *testing.T) {
	tests := []struct {
		name     string
		resource interface{}
		wantOk   bool
	}{
		{
			name:     "nil resource",
			resource: nil,
			wantOk:   false,
		},
		{
			name: "DeletedFinalStateUnknown with nil object",
			resource: cache.DeletedFinalStateUnknown{
				Obj: nil,
			},
			wantOk: false,
		},
		{
			name: "DeletedFinalStateUnknown with ReplicaSet",
			resource: cache.DeletedFinalStateUnknown{
				Obj: &appsv1.ReplicaSet{
					ObjectMeta: metav1.ObjectMeta{
						Name: "rs",
					},
				},
			},
			wantOk: true,
		},
		{
			name: "direct ReplicaSet",
			resource: &appsv1.ReplicaSet{
				ObjectMeta: metav1.ObjectMeta{
					Name: "rs",
				},
			},
			wantOk: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := getResource(tt.resource)
			require.Equal(t, tt.wantOk, err == nil)
		})
	}
}

// fakeK8sCollector is a minimal k8s.Collector whose Process returns a
// fixed result containing manifest messages.
type fakeK8sCollector struct {
	metadata      *collectors.CollectorMetadata
	processResult *collectors.CollectorRunResult
	source        sources.EventSource
}

func (f *fakeK8sCollector) Init(*collectors.CollectorRunConfig) {}
func (f *fakeK8sCollector) Metadata() *collectors.CollectorMetadata {
	return f.metadata
}
func (f *fakeK8sCollector) Run(*collectors.CollectorRunConfig) (*collectors.CollectorRunResult, error) {
	return f.processResult, nil
}
func (f *fakeK8sCollector) Process(*collectors.CollectorRunConfig, interface{}) (*collectors.CollectorRunResult, error) {
	return f.processResult, nil
}
func (f *fakeK8sCollector) Source() sources.EventSource { return f.source }
func (f *fakeK8sCollector) GVR() schema.GroupVersionResource {
	return schema.GroupVersionResource{}
}
func (f *fakeK8sCollector) ClusterScoped() bool          { return false }
func (f *fakeK8sCollector) List() ([]interface{}, error) { return nil, nil }

// TestDisableDoesNotBlockWithStoppedManifestBuffer proves that Disable
// completes even when the ManifestBuffer goroutine is not running.
//
// Before the fix, Disable → Run → BufferManifestProcessResult would send
// on the unbuffered ManifestChan with no reader, blocking forever while
// holding tb.mu.
func TestDisableDoesNotBlockWithStoppedManifestBuffer(t *testing.T) {
	checkBase := core.NewCheckBase("test-orchestrator")
	mockSender := mocksender.NewMockSender(t, checkBase.ID())
	mockSender.On("OrchestratorManifest", mock.Anything, mock.Anything).Return()
	mockSender.On("OrchestratorMetadata", mock.Anything, mock.Anything, mock.Anything).Return()

	orchCheck := &OrchestratorCheck{CheckBase: checkBase}
	_ = orchCheck.CommonConfigure(mockSender.GetSenderManager(), nil, nil, "test", "provider")

	runCfg := &collectors.CollectorRunConfig{
		ClusterID: "test-cluster",
		Config: &orchcfg.OrchestratorConfig{
			MaxPerMessage:            100,
			MaxWeightPerMessageBytes: 1000000,
		},
	}

	manifestBuffer := &ManifestBuffer{
		ManifestChan: make(chan interface{}),
		stopCh:       make(chan struct{}),
	}

	collector := &fakeK8sCollector{
		metadata: &collectors.CollectorMetadata{
			Name:                      "fake-replicaset",
			SupportsManifestBuffering: true,
			IsMetadataProducer:        true,
			NodeType:                  orchestrator.K8sReplicaSet,
			Version:                   "v1",
			Group:                     "apps",
		},
		processResult: &collectors.CollectorRunResult{
			Result: processors.ProcessResult{
				ManifestMessages: []model.MessageBody{
					&model.CollectorManifest{
						Manifests: []*model.Manifest{{Type: int32(1), Uid: "test-uid"}},
					},
				},
			},
			ResourcesListed:    1,
			ResourcesProcessed: 1,
		},
	}

	tb := NewTerminatedResourceBundle(orchCheck, runCfg, manifestBuffer)
	tb.Enable()

	tb.mu.Lock()
	tb.terminatedResources[collector] = []interface{}{
		&appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Name: "deleted-rs"}},
	}
	tb.mu.Unlock()

	done := make(chan struct{})
	go func() {
		defer close(done)
		tb.Disable()
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Disable() blocked: ManifestBuffer goroutine is not running but flush tried to send through ManifestChan")
	}

	require.False(t, tb.enabled)
	mockSender.AssertCalled(t, "OrchestratorManifest", mock.Anything, mock.Anything)
}

// TestFlushSendsDeletedResourcesOfRegistryCollectors sends deleted objects through real collectors of the registry,
// which receive them as a list of interfaces.
func TestFlushSendsDeletedResourcesOfRegistryCollectors(t *testing.T) {
	checkBase := core.NewCheckBase("test-orchestrator")
	mockSender := mocksender.NewMockSender(t, checkBase.ID())
	mockSender.On("OrchestratorManifest", mock.Anything, mock.Anything).Return()
	mockSender.On("OrchestratorMetadata", mock.Anything, mock.Anything, mock.Anything).Return()
	orchCheck := &OrchestratorCheck{CheckBase: checkBase}
	require.NoError(t, orchCheck.CommonConfigure(mockSender.GetSenderManager(), nil, nil, "test", "provider"))

	cfg := orchcfg.NewDefaultOrchestratorConfig(nil)
	cfg.KubeClusterName = "test-cluster"
	runCfg := &collectors.CollectorRunConfig{
		ClusterID:           "test-cluster",
		Config:              cfg,
		MsgGroupRef:         atomic.NewInt32(0),
		TerminatedResources: true,
	}
	// Disable sends the manifests directly, so the manifest buffer does not run.
	tb := NewTerminatedResourceBundle(orchCheck, runCfg, &ManifestBuffer{ManifestChan: make(chan interface{}), stopCh: make(chan struct{})})
	tb.Enable()

	deployments := k8s.MustBuiltinCollector(utilTypes.DeploymentName, utilTypes.DeploymentVersion, registry.Dependencies{Tagger: taggerfxmock.SetupFakeTagger(t)})
	// API discovery sets the kind of a custom resource.
	datadogMetrics, err := registry.CustomResource("datadogmetrics", "datadoghq.com/v1alpha1", "DatadogMetric")
	require.NoError(t, err)
	customResources := k8s.NewResourceCollector(datadogMetrics, datadogMetrics.Versions[0], registry.Dependencies{})
	deployment := func(name string) *appsv1.Deployment {
		return &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", UID: types.UID(name), ResourceVersion: "1"}}
	}
	customResource := &unstructured.Unstructured{}
	customResource.SetAPIVersion("datadoghq.com/v1alpha1")
	customResource.SetKind("DatadogMetric")
	customResource.SetName("deleted-metric")
	customResource.SetNamespace("default")
	customResource.SetUID("deleted-metric")
	customResource.SetResourceVersion("1")

	tb.Add(deployments, deployment("deleted-a"))
	tb.Add(deployments, cache.DeletedFinalStateUnknown{Key: "default/deleted-b", Obj: deployment("deleted-b")})
	tb.Add(customResources, customResource)
	tb.Disable()

	type sent struct {
		Metadata  []string
		Manifests []string
	}
	var got sent
	for _, call := range mockSender.Calls {
		switch call.Method {
		case "OrchestratorMetadata":
			for _, message := range call.Arguments.Get(0).([]model.MessageBody) {
				for _, d := range message.(*model.CollectorDeployment).Deployments {
					got.Metadata = append(got.Metadata, d.Metadata.Uid)
				}
			}
		case "OrchestratorManifest":
			for _, message := range call.Arguments.Get(0).([]model.MessageBody) {
				// Custom resources keep their own envelope.
				manifests, ok := message.(*model.CollectorManifest)
				if cr, isCR := message.(*model.CollectorManifestCR); isCR {
					manifests, ok = cr.Manifest, true
				}
				require.True(t, ok, "unexpected manifest message %T", message)
				for _, m := range manifests.Manifests {
					got.Manifests = append(got.Manifests, fmt.Sprintf("%T %s %s terminated=%t", message, m.Kind, m.Uid, m.IsTerminated))
				}
			}
		}
	}
	slices.Sort(got.Metadata)
	slices.Sort(got.Manifests)
	assert.Equal(t, sent{
		Metadata: []string{"deleted-a", "deleted-b"},
		Manifests: []string{
			"*process.CollectorManifest Deployment deleted-a terminated=true",
			"*process.CollectorManifest Deployment deleted-b terminated=true",
			"*process.CollectorManifestCR DatadogMetric deleted-metric terminated=true",
		},
	}, got)
}
