// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver && test

package registry

import (
	"fmt"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"

	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/processors"
	utilTypes "github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/util"
	"github.com/DataDog/datadog-agent/pkg/orchestrator/config"
)

// TestManifestHandlers checks the handlers of every kind of the registry in the dedicated manifest pipeline: the
// generic handlers with the payload envelope of the kind, or the handlers of the pods and of the cluster.
func TestManifestHandlers(t *testing.T) {
	discovered, err := CustomResource("datadogmetrics", "datadoghq.com/v1alpha1", "DatadogMetric")
	if err != nil {
		t.Fatal(err)
	}
	ctx := &processors.K8sProcessorContext{BaseProcessorContext: processors.BaseProcessorContext{Cfg: config.NewDefaultOrchestratorConfig(nil)}}
	handlersOf := func(r Resource) string {
		h := r.ManifestHandlers(Dependencies{})
		return fmt.Sprintf("%T with payload %T", h, h.BuildManifestMessageBody(ctx, nil, 0))
	}

	const (
		generic         = "*manifest.genericHandlers with payload *process.CollectorManifest"
		customResources = "*manifest.genericHandlers with payload *process.CollectorManifestCR"
		pods            = "*manifest.podHandlers with payload *process.CollectorManifest"
	)
	got := map[string][]string{}
	want := map[string][]string{
		"*k8s.ClusterManifestHandlers with payload *process.CollectorManifest": {utilTypes.ClusterName},
		// A typed kind added here also needs a row in TestModelHandlersWiring, which compares its manifests with the
		// existing pipeline.
		generic: {"clusterrolebindings", "clusterroles", "configmaps", "cronjobs", "daemonsets", "deployments", "endpointslices", utilTypes.HelmReleaseConfigMapName,
			"horizontalpodautoscalers", "ingresses", "jobs", "limitranges", "namespaces", "networkpolicies", "nodes",
			"persistentvolumeclaims", "persistentvolumes", "poddisruptionbudgets", "replicasets", "rolebindings", "roles",
			"secrets", "serviceaccounts", "services", "statefulsets", "storageclasses", "verticalpodautoscalers",
			utilTypes.MutatingWebhookConfigurationName, utilTypes.ValidatingWebhookConfigurationName},
		"*manifest.genericHandlers with payload *process.CollectorManifestCRD": {"customresourcedefinitions"},
		pods: {"pods", utilTypes.TerminatedPodName},
	}
	for _, r := range append(Resources(), discovered) {
		handlers := handlersOf(r)
		got[handlers] = append(got[handlers], r.Resource)
		if r.IsCustomResource() {
			want[customResources] = append(want[customResources], r.Resource)
		}
	}
	if diff := cmp.Diff(want, got, cmpopts.SortSlices(func(a, b string) bool { return a < b })); diff != "" {
		t.Errorf("manifest handlers mismatch (-want +got):\n%s", diff)
	}
}
