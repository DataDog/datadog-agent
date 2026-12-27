// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver

package ksm

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	fakeclientset "k8s.io/client-go/kubernetes/fake"
	"k8s.io/kube-state-metrics/v2/pkg/allowdenylist"
	"k8s.io/kube-state-metrics/v2/pkg/options"

	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster"
	kubestatemetrics "github.com/DataDog/datadog-agent/pkg/kubestatemetrics/builder"
	ksmstore "github.com/DataDog/datadog-agent/pkg/kubestatemetrics/store"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/apiserver"
)

func TestWatchedResources(t *testing.T) {
	served := []*v1.APIResourceList{
		{GroupVersion: "metrics.k8s.io/v1beta1", APIResources: []v1.APIResource{{Name: "pods", Kind: "PodMetrics", Namespaced: true}}},
		{GroupVersion: "v1", APIResources: []v1.APIResource{
			{Name: "pods", Kind: "Pod", Namespaced: true}, {Name: "pods/status", Kind: "Pod", Namespaced: true},
			{Name: "nodes", Kind: "Node"}, {Name: "configmaps", Kind: "ConfigMap", Namespaced: true},
		}},
		{GroupVersion: "apps/v1", APIResources: []v1.APIResource{{Name: "deployments", Kind: "Deployment", Namespaced: true}}},
		{GroupVersion: "apiextensions.k8s.io/v1", APIResources: []v1.APIResource{{Name: "customresourcedefinitions", Kind: "CustomResourceDefinition"}}},
		{GroupVersion: "example.com/v1", APIResources: []v1.APIResource{{Name: "widgets", Kind: "Widget", Namespaced: true}, {Name: "widgets/status", Kind: "Widget", Namespaced: true}, {Name: "gadgets", Kind: "Gadget"}}},
	}
	withHPA := append([]*v1.APIResourceList{
		{GroupVersion: "autoscaling/v2", APIResources: []v1.APIResource{{Name: "horizontalpodautoscalers", Kind: "HorizontalPodAutoscaler", Namespaced: true}}},
	}, served...)
	resource := func(name, group, version, plural, namespace string) cluster.WatchedResource {
		return cluster.WatchedResource{Name: name, GVR: schema.GroupVersionResource{Group: group, Version: version, Resource: plural}, Namespace: namespace}
	}
	unassigned := func(name string) cluster.WatchedResource {
		pods := resource(name, "", "v1", "pods", "")
		pods.FieldSelector = "spec.nodeName="
		return pods
	}
	pods, podsExtended := resource("pods", "", "v1", "pods", ""), resource("pods_extended", "", "v1", "pods", "")
	nodes, nodesExtended := resource("nodes", "", "v1", "nodes", ""), resource("nodes_extended", "", "v1", "nodes", "")
	configMaps := resource("configmaps", "", "v1", "configmaps", "")
	widgets, gadgets := resource("widgets", "example.com", "v1", "widgets", ""), resource("gadgets", "example.com", "v1", "gadgets", "")
	customResources := `
custom_resource:
  spec:
    resources:
      - groupVersionKind: {group: example.com, version: "*", kind: KIND}
`

	tests := []struct {
		name     string
		instance string
		served   []*v1.APIResourceList
		want     []cluster.WatchedResource
	}{
		{name: "collectors with their extended stores", instance: "collectors: [pods, nodes, unknown]", want: []cluster.WatchedResource{pods, podsExtended, nodes, nodesExtended}},
		{
			name: "default collectors", instance: "{}",
			want: []cluster.WatchedResource{pods, podsExtended, nodes, nodesExtended, configMaps, resource("deployments", "apps", "v1", "deployments", ""), resource("deployments_extended", "apps", "v1", "deployments", "")},
		},
		{name: "renamed collector", instance: "collectors: [customresourcedefinitions]", want: []cluster.WatchedResource{resource("customresourcedefinitions", "apiextensions.k8s.io", "v1", "customresourcedefinitions", "")}},
		{
			name: "HPAs are always watched", instance: "collectors: [configmaps]", served: withHPA,
			want: []cluster.WatchedResource{configMaps, resource("horizontalpodautoscalers_extended", "autoscaling", "v2", "horizontalpodautoscalers", "")},
		},
		{
			name: "namespaces", instance: "{collectors: [configmaps, nodes], namespaces: [a, b]}",
			want: []cluster.WatchedResource{resource("configmaps", "", "v1", "configmaps", "a"), resource("configmaps", "", "v1", "configmaps", "b"), nodes, nodes, nodesExtended, nodesExtended},
		},
		{name: "unassigned pods", instance: "{collectors: [pods, configmaps], pod_collection_mode: cluster_unassigned}", want: []cluster.WatchedResource{unassigned("pods"), unassigned("pods_extended"), configMaps}},
		{name: "cluster aggregates", instance: "{pod_collection_mode: cluster_aggregates_only}", want: []cluster.WatchedResource{podsExtended}},
		{name: "pods from the kubelet, which runners don't support", instance: "{collectors: [pods], pod_collection_mode: node_kubelet}", want: []cluster.WatchedResource{pods, podsExtended}},
		{name: "custom resources that are not served", instance: "collectors: [configmaps]" + customResources, want: []cluster.WatchedResource{configMaps}},
		{name: "custom resources of a kind", instance: "collectors: [configmaps]" + strings.ReplaceAll(customResources, "KIND", "Widget"), want: []cluster.WatchedResource{configMaps, widgets}},
		{name: "custom resources of every kind", instance: "collectors: [configmaps]" + strings.ReplaceAll(customResources, "KIND", `"*"`), want: []cluster.WatchedResource{configMaps, widgets, gadgets}},
	}
	client := fakeclientset.NewSimpleClientset()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.served == nil {
				tt.served = served
			}
			got, err := WatchedResources(&apiserver.APIClient{InformerCl: client, Cl: client}, integration.Data(tt.instance), tt.served)
			require.NoError(t, err)
			assert.ElementsMatch(t, tt.want, got)
		})
	}

	_, err := WatchedResources(nil, integration.Data("collectors: 1"), served)
	assert.Error(t, err)
}

// The Cluster Agent uses the collector names, and the runners report the store names.
func TestStoreResourcesMatchCollectors(t *testing.T) {
	builder := kubestatemetrics.New()
	builder.WithKubeClient(fakeclientset.NewSimpleClientset())
	builder.WithNamespaces(options.DefaultNamespaces)
	builder.WithContext(t.Context())
	filter, err := allowdenylist.New(options.MetricSet{}, options.MetricSet{})
	require.NoError(t, err)
	builder.WithFamilyGeneratorFilter(filter)
	builder.WithGenerateStoresFunc(builder.GenerateStores)
	require.NoError(t, builder.WithEnabledResources(defaultCollectors()))

	var resources []string
	for _, stores := range builder.BuildStores() {
		for _, store := range stores {
			resources = append(resources, store.(*ksmstore.MetricsStore).Resource)
		}
	}
	assert.ElementsMatch(t, defaultCollectors(), resources)
}
