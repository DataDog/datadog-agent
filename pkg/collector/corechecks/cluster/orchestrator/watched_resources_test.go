// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver

package orchestrator

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster"
	mockconfig "github.com/DataDog/datadog-agent/pkg/config/mock"
)

func TestWatchedResources(t *testing.T) {
	cfg := mockconfig.New(t)
	served := []*metav1.APIResourceList{
		{GroupVersion: "v1", APIResources: []metav1.APIResource{
			{Name: "pods", Kind: "Pod", Namespaced: true}, {Name: "nodes", Kind: "Node"}, {Name: "configmaps", Kind: "ConfigMap", Namespaced: true},
		}},
		{GroupVersion: "apps/v1", APIResources: []metav1.APIResource{{Name: "deployments", Kind: "Deployment", Namespaced: true}}},
		{GroupVersion: "example.com/v1", APIResources: []metav1.APIResource{{Name: "widgets", Kind: "Widget", Namespaced: true}}},
	}
	resource := func(name, group, plural, namespace string) cluster.WatchedResource {
		return cluster.WatchedResource{Name: name, GVR: schema.GroupVersionResource{Group: group, Version: "v1", Resource: plural}, Namespace: namespace}
	}
	unassignedPods := resource("pods", "", "pods", "")
	unassignedPods.FieldSelector = "spec.nodeName="
	helmReleases := resource("helm-releases-configmaps", "", "configmaps", "")
	helmReleases.LabelSelector = "owner=helm"
	nodes, deployments := resource("nodes", "", "nodes", ""), resource("deployments", "apps", "deployments", "")

	tests := []struct {
		name, instance string
		helm           bool
		want           []cluster.WatchedResource
	}{
		{name: "default collectors", instance: "{}", want: []cluster.WatchedResource{unassignedPods, nodes, deployments}},
		{name: "the cluster shares the nodes", instance: "collectors: [clusters, nodes]", want: []cluster.WatchedResource{nodes}},
		{name: "clusters only", instance: "collectors: [clusters]", want: []cluster.WatchedResource{nodes}},
		{name: "namespace", instance: "{collectors: [deployments, nodes], namespace: a}", want: []cluster.WatchedResource{resource("deployments", "apps", "deployments", "a"), nodes}},
		{name: "custom resources only", instance: "{collectors: [], crd_collectors: [example.com/v1/widgets]}", want: []cluster.WatchedResource{resource("widgets", "example.com", "widgets", "")}},
		{name: "configmaps", instance: "collectors: [configmaps]", want: []cluster.WatchedResource{resource("configmaps", "", "configmaps", "")}},
		{name: "helm releases", instance: "collectors: [configmaps]", helm: true, want: []cluster.WatchedResource{resource("configmaps", "", "configmaps", ""), helmReleases}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg.SetInTest("orchestrator_explorer.helm_releases.configmaps.enabled", tt.helm)
			got, err := WatchedResources(integration.Data(tt.instance), served)
			require.NoError(t, err)
			assert.ElementsMatch(t, tt.want, got)
		})
	}

	_, err := WatchedResources(integration.Data("{}"), nil)
	assert.Error(t, err)
}
