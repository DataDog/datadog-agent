// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver && test

package manifest_test

import (
	"testing"

	"github.com/benbjohnson/clock"
	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	model "github.com/DataDog/agent-payload/v5/process"
	taggertypes "github.com/DataDog/datadog-agent/comp/core/tagger/types"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/manifest"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/processors"
	k8sProcessors "github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/processors/k8s"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/processorstest"
	"github.com/DataDog/datadog-agent/pkg/orchestrator"
	orchestratorconfig "github.com/DataDog/datadog-agent/pkg/orchestrator/config"
	pkgorchestratormodel "github.com/DataDog/datadog-agent/pkg/orchestrator/model"
)

// TestBuilderUnstructured checks that the builder sends the manifests and payloads of the existing processor for the
// unstructured objects, once, then nothing while they do not change: the custom resources, with their autoscaler tags
// and without the payload envelope of the existing processor, and the built-in kinds without a typed processor, like
// the EndpointSlices and the webhook configurations. processors/k8s compares the typed kinds.
func TestBuilderUnstructured(t *testing.T) {
	object := func(apiVersion, kind, name string) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": apiVersion,
			"kind":       kind,
			"metadata": map[string]interface{}{
				"name": name, "namespace": "default", "uid": name + "-uid", "resourceVersion": "1",
				"annotations": map[string]interface{}{"kubectl.kubernetes.io/last-applied-configuration": "secret"},
			},
			"spec": map[string]interface{}{"password": "secret"},
		}}
	}
	for _, tc := range []struct {
		name       string
		object     *unstructured.Unstructured
		nodeType   pkgorchestratormodel.NodeType
		group      string
		resource   string
		isCustom   bool
		taggerTags map[taggertypes.EntityID][]string
		// payloadOf returns the manifest payload of a message of the existing processor.
		payloadOf func(model.MessageBody) *model.CollectorManifest
	}{
		{
			name: "custom resource", object: object("argoproj.io/v1alpha1", "Rollout", "rollout"), nodeType: orchestrator.K8sCR,
			group: "argoproj.io", resource: "rollouts", isCustom: true,
			taggerTags: map[taggertypes.EntityID][]string{
				taggertypes.NewKubernetesAutoscaledWorkloadEntityID("argo_rollout", "default", "rollout"): {"kube_autoscaler_kind:horizontalpodautoscaler"},
			},
			payloadOf: func(m model.MessageBody) *model.CollectorManifest { return m.(*model.CollectorManifestCR).Manifest },
		},
		{
			name: "built-in kind without a typed processor", object: object("discovery.k8s.io/v1", "EndpointSlice", "endpoints"), nodeType: orchestrator.K8sEndpointSlice,
			group: "discovery.k8s.io", resource: "endpointslices",
			payloadOf: func(m model.MessageBody) *model.CollectorManifest { return m.(*model.CollectorManifest) },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			orchestrator.KubernetesResourceCache.Flush()
			orchestrator.KubernetesManifestCache().Flush()
			cfg := orchestratorconfig.NewDefaultOrchestratorConfig(nil)
			cfg.KubeClusterName = "test-cluster"
			cfg.IsManifestCollectionEnabled = true
			cfg.IsScrubbingEnabled = true
			apiVersion := tc.object.GetAPIVersion()
			ctx := &processors.K8sProcessorContext{BaseProcessorContext: processors.BaseProcessorContext{
				Cfg: cfg, Clock: clock.New(), ClusterID: "test-cluster-id", MsgGroupID: 1, ManifestProducer: true,
				NodeType: tc.nodeType, Kind: tc.object.GetKind(), APIVersion: apiVersion,
				CollectorGroup: tc.group, CollectorName: tc.resource, CollectorTags: []string{"kube_api_version:" + apiVersion},
			}}
			fakeTagger := processorstest.NewFakeTagger(tc.taggerTags)
			list := []interface{}{tc.object}
			existing, _, _ := processors.NewProcessor(k8sProcessors.NewCRHandlers(fakeTagger, !tc.isCustom)).Process(ctx, list)
			builder := manifest.NewBuilder(nil, nil, fakeTagger)

			type run struct {
				Manifests []interface{}
				Ok        bool
			}
			build := func() run {
				manifests, err := builder.Build(ctx, []manifest.Object{tc.object})
				return run{Manifests: manifests, Ok: err == nil}
			}
			require.Len(t, existing.ManifestMessages, 1)
			payload := tc.payloadOf(existing.ManifestMessages[0])
			var want []interface{}
			for _, m := range payload.Manifests {
				want = append(want, m)
			}
			if diff := cmp.Diff([]run{{Manifests: want, Ok: true}, {Manifests: []interface{}{}, Ok: true}}, []run{build(), build()}); diff != "" {
				t.Errorf("manifest runs mismatch (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff([]model.MessageBody{payload}, builder.Messages(ctx, want)); diff != "" {
				t.Errorf("manifest payloads mismatch (-existing +builder):\n%s", diff)
			}
		})
	}
}

// TestBuilderSendsDeletedObjects checks that the builder sends a deleted object even when it sent its version, and that
// the deletion leaves the cache of sent objects as it was.
func TestBuilderSendsDeletedObjects(t *testing.T) {
	orchestrator.KubernetesManifestCache().Flush()
	cfg := orchestratorconfig.NewDefaultOrchestratorConfig(nil)
	cfg.KubeClusterName = "test-cluster"
	ctx := &processors.K8sProcessorContext{BaseProcessorContext: processors.BaseProcessorContext{
		Cfg: cfg, Clock: clock.New(), ClusterID: "test-cluster-id", ManifestProducer: true, NodeType: orchestrator.K8sCR,
		Kind: "Rollout", APIVersion: "argoproj.io/v1alpha1", CollectorGroup: "argoproj.io", CollectorName: "rollouts",
	}}
	rollout := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "argoproj.io/v1alpha1",
		"kind":       "Rollout",
		"metadata":   map[string]interface{}{"name": "rollout", "namespace": "default", "uid": "rollout-uid", "resourceVersion": "1"},
	}}
	builder := manifest.NewBuilder(nil, nil, processorstest.NewFakeTagger(nil))
	build := func(deleted bool) []bool {
		ctx.TerminatedResources = deleted
		manifests, err := builder.Build(ctx, []manifest.Object{rollout})
		require.NoError(t, err)
		var terminated []bool
		for _, m := range manifests {
			terminated = append(terminated, m.(*model.Manifest).IsTerminated)
		}
		return terminated
	}

	got := [][]bool{build(false), build(true), build(true), build(false)}
	if diff := cmp.Diff([][]bool{{false}, {true}, {true}, nil}, got); diff != "" {
		t.Errorf("sent manifests mismatch (-want +got):\n%s", diff)
	}
}

// TestBuilderRetriesFailedObjects checks that the builder records a version as sent only once its manifest is built, so
// that an object that fails to build is sent on the next run.
func TestBuilderRetriesFailedObjects(t *testing.T) {
	orchestrator.KubernetesManifestCache().Flush()
	cfg := orchestratorconfig.NewDefaultOrchestratorConfig(nil)
	ctx := &processors.K8sProcessorContext{BaseProcessorContext: processors.BaseProcessorContext{
		Cfg: cfg, Clock: clock.New(), ClusterID: "test-cluster-id", ManifestProducer: true, NodeType: orchestrator.K8sCluster,
		CollectorName: "clusters",
	}}
	builder := manifest.NewBuilder(nil, nil, nil)
	build := func(content any) int {
		manifests, err := builder.Build(ctx, []manifest.Object{&manifest.Derived{UID: "cluster-uid", ResourceVersion: "1", Content: content}})
		require.NoError(t, err)
		return len(manifests)
	}

	// A channel cannot be marshalled.
	got := []int{build(make(chan int)), build(map[string]string{"name": "cluster"}), build(map[string]string{"name": "cluster"})}
	require.Equal(t, []int{0, 1, 0}, got)
}
