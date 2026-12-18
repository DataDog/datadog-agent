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
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	model "github.com/DataDog/agent-payload/v5/process"
	taggertypes "github.com/DataDog/datadog-agent/comp/core/tagger/types"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/processors"
	k8sProcessors "github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/processors/k8s"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/processors/manifest"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/processorstest"
	"github.com/DataDog/datadog-agent/pkg/orchestrator"
	orchestratorconfig "github.com/DataDog/datadog-agent/pkg/orchestrator/config"
)

// TestProcessor checks that the manifest processor sends the manifests of the existing processor, with its own cache of
// sent resources: once, whatever the existing processor sent. The generic handlers prepare the manifests without the
// model, so the content, unified service, team and tagger tags must match those of the model.
func TestProcessor(t *testing.T) {
	orchestrator.KubernetesResourceCache.Flush()
	orchestrator.KubernetesManifestCache().Flush()
	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "deployment",
			Namespace:       "default",
			UID:             "deployment-uid",
			ResourceVersion: "1",
			Labels:          map[string]string{"app": "web", "tags.datadoghq.com/service": "web", "team": "a"},
		},
		Status: appsv1.DeploymentStatus{Conditions: []appsv1.DeploymentCondition{{Type: appsv1.DeploymentAvailable, Status: "True"}}},
	}
	cfg := orchestratorconfig.NewDefaultOrchestratorConfig(nil)
	cfg.KubeClusterName = "test-cluster"
	cfg.IsManifestCollectionEnabled = true
	ctx := &processors.K8sProcessorContext{BaseProcessorContext: processors.BaseProcessorContext{
		Cfg:              cfg,
		Clock:            clock.New(),
		ClusterID:        "test-cluster-id",
		MsgGroupID:       1,
		ManifestProducer: true,
		NodeType:         orchestrator.K8sDeployment,
		Kind:             "Deployment",
		APIVersion:       "apps/v1",
		CollectorGroup:   "apps",
		CollectorName:    "deployments",
		CollectorTags:    []string{"kube_api_version:apps/v1"},
	}}
	fakeTagger := processorstest.NewFakeTagger(map[taggertypes.EntityID][]string{
		taggertypes.NewEntityID(taggertypes.KubernetesDeployment, "default/deployment"): {"tagger:tag"},
	})
	existing := k8sProcessors.NewDeploymentHandlers(fakeTagger)
	handlers := manifest.NewHandlers(fakeTagger)
	assertExistingManifests(t, ctx, existing, handlers, []interface{}{deployment}, func(m model.MessageBody) []*model.Manifest {
		return m.(*model.CollectorManifest).Manifests
	})
}

// TestProcessorMetadataOnly checks that the manifests of resources from a metadata-only informer are marked as
// metadata, like in the existing pipeline.
func TestProcessorMetadataOnly(t *testing.T) {
	orchestrator.KubernetesResourceCache.Flush()
	orchestrator.KubernetesManifestCache().Flush()
	secret := &metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{
		Name: "secret", Namespace: "default", UID: "secret-uid", ResourceVersion: "1",
	}}
	cfg := orchestratorconfig.NewDefaultOrchestratorConfig(nil)
	cfg.KubeClusterName = "test-cluster"
	cfg.IsManifestCollectionEnabled = true
	ctx := &processors.K8sProcessorContext{BaseProcessorContext: processors.BaseProcessorContext{
		Cfg:              cfg,
		Clock:            clock.New(),
		ClusterID:        "test-cluster-id",
		MsgGroupID:       1,
		ManifestProducer: true,
		NodeType:         orchestrator.K8sSecret,
		Kind:             "Secret",
		APIVersion:       "v1",
		CollectorName:    "secrets",
		CollectorTags:    []string{"kube_api_version:v1"},
	}}
	manifestsOf := func(m model.MessageBody) []*model.Manifest {
		manifests := m.(*model.CollectorManifest).Manifests
		// The comparison with the existing pipeline only proves the mark while the existing pipeline sets it.
		require.True(t, manifests[0].IsMetadata)
		return manifests
	}
	fakeTagger := processorstest.NewFakeTagger(nil)
	assertExistingManifests(t, ctx, k8sProcessors.NewSecretHandlers(), manifest.NewHandlers(fakeTagger), []interface{}{secret}, manifestsOf)
}

// TestProcessorCustomResource checks that the generic handlers prepare the manifests of the existing custom resource
// handlers: the scrubbed object, with the kind from the API server, and the autoscaler tags.
func TestProcessorCustomResource(t *testing.T) {
	orchestrator.KubernetesResourceCache.Flush()
	orchestrator.KubernetesManifestCache().Flush()
	rollout := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "argoproj.io/v1alpha1",
		"kind":       "Rollout",
		"metadata": map[string]interface{}{
			"name": "rollout", "namespace": "default", "uid": "rollout-uid", "resourceVersion": "1",
			"annotations": map[string]interface{}{"kubectl.kubernetes.io/last-applied-configuration": "secret"},
		},
		"spec": map[string]interface{}{"password": "secret"},
	}}
	cfg := orchestratorconfig.NewDefaultOrchestratorConfig(nil)
	cfg.KubeClusterName = "test-cluster"
	cfg.IsManifestCollectionEnabled = true
	cfg.IsScrubbingEnabled = true
	ctx := &processors.K8sProcessorContext{BaseProcessorContext: processors.BaseProcessorContext{
		Cfg:              cfg,
		Clock:            clock.New(),
		ClusterID:        "test-cluster-id",
		MsgGroupID:       1,
		ManifestProducer: true,
		NodeType:         orchestrator.K8sCR,
		Kind:             "Rollout",
		APIVersion:       "argoproj.io/v1alpha1",
		CollectorGroup:   "argoproj.io",
		CollectorName:    "rollouts",
		CollectorTags:    []string{"kube_api_version:argoproj.io/v1alpha1"},
	}}
	fakeTagger := processorstest.NewFakeTagger(map[taggertypes.EntityID][]string{
		taggertypes.NewKubernetesAutoscaledWorkloadEntityID("argo_rollout", "default", "rollout"): {"kube_autoscaler_kind:horizontalpodautoscaler"},
	})
	existing := k8sProcessors.NewCRHandlers(fakeTagger, false)
	handlers := manifest.NewCustomResourceHandlers(fakeTagger)
	assertExistingManifests(t, ctx, existing, handlers, []interface{}{rollout}, func(m model.MessageBody) []*model.Manifest {
		return m.(*model.CollectorManifestCR).Manifest.Manifests
	})
}

// assertExistingManifests checks that the manifest processor sends the manifests and payloads of the existing processor
// once, then nothing while the resources do not change.
func assertExistingManifests(t *testing.T, ctx *processors.K8sProcessorContext, existingHandlers processors.Handlers, handlers manifest.Handlers, list []interface{}, manifestsOf func(model.MessageBody) []*model.Manifest) {
	t.Helper()
	existing, _, _ := processors.NewProcessor(existingHandlers).Process(ctx, list)
	processor := manifest.NewProcessor(handlers)
	type run struct {
		Manifests []interface{}
		Ok        bool
	}
	process := func() run {
		manifests, err := processor.Process(ctx, list)
		return run{Manifests: manifests, Ok: err == nil}
	}

	var want []interface{}
	for _, m := range manifestsOf(existing.ManifestMessages[0]) {
		want = append(want, m)
	}
	if diff := cmp.Diff([]run{{Manifests: want, Ok: true}, {Manifests: []interface{}{}, Ok: true}}, []run{process(), process()}); diff != "" {
		t.Errorf("manifest runs mismatch (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff(existing.ManifestMessages, processor.Messages(ctx, want)); diff != "" {
		t.Errorf("manifest payloads mismatch (-existing +manifest processor):\n%s", diff)
	}
}
