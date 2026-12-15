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
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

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
// sent resources: once, whatever the existing processor sent.
func TestProcessor(t *testing.T) {
	orchestrator.KubernetesResourceCache.Flush()
	orchestrator.KubernetesManifestCache().Flush()
	deployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
		Name:            "deployment",
		Namespace:       "default",
		UID:             "deployment-uid",
		ResourceVersion: "1",
		Labels:          map[string]string{"app": "web"},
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
		NodeType:         orchestrator.K8sDeployment,
		Kind:             "Deployment",
		APIVersion:       "apps/v1",
		CollectorGroup:   "apps",
		CollectorName:    "deployments",
		CollectorTags:    []string{"kube_api_version:apps/v1"},
	}}
	handlers := k8sProcessors.NewDeploymentHandlers(processorstest.NewFakeTagger(map[taggertypes.EntityID][]string{}))
	list := []interface{}{deployment}

	existing, _, _ := processors.NewProcessor(handlers).Process(ctx, list)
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
	for _, m := range existing.ManifestMessages[0].(*model.CollectorManifest).Manifests {
		want = append(want, m)
	}
	if diff := cmp.Diff([]run{{Manifests: want, Ok: true}, {Manifests: []interface{}{}, Ok: true}}, []run{process(), process()}); diff != "" {
		t.Errorf("manifest runs mismatch (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff(existing.ManifestMessages, processor.Messages(ctx, want)); diff != "" {
		t.Errorf("manifest payloads mismatch (-existing +manifest processor):\n%s", diff)
	}
}
