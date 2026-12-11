// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver && test

package kubeapiserver

import (
	"context"
	"maps"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	fakediscovery "k8s.io/client-go/discovery/fake"
	fakeclientset "k8s.io/client-go/kubernetes/fake"

	"github.com/DataDog/datadog-agent/comp/core"
	"github.com/DataDog/datadog-agent/comp/core/config"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	workloadmetafxmock "github.com/DataDog/datadog-agent/comp/core/workloadmeta/fx-mock"
	workloadmetamock "github.com/DataDog/datadog-agent/comp/core/workloadmeta/mock"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/autoscaling/autoscalinggate"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
)

func TestShouldHaveDeploymentStore(t *testing.T) {
	tests := []struct {
		name     string
		cfg      map[string]interface{}
		expected bool
	}{
		{
			name: "language detection disabled",
			cfg: map[string]interface{}{
				"language_detection.enabled": false,
			},
			expected: false,
		},
		{
			name: "language detection enabled but reporting disabled",
			cfg: map[string]interface{}{
				"language_detection.enabled":           true,
				"language_detection.reporting.enabled": false,
			},
			expected: false,
		},
		{
			name: "language detection and reporting enabled",
			cfg: map[string]interface{}{
				"language_detection.reporting.enabled": true,
				"language_detection.enabled":           true,
			},
			expected: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := config.NewMockWithOverrides(t, tt.cfg)
			assert.Equal(t, tt.expected, shouldHaveDeploymentStore(cfg))
		})
	}
}

func TestShouldHavePodStore(t *testing.T) {
	tests := []struct {
		name     string
		cfg      map[string]interface{}
		expected bool
	}{
		{
			name:     "no triggers",
			cfg:      map[string]interface{}{},
			expected: false,
		},
		{
			name: "kubernetes tags collection",
			cfg: map[string]interface{}{
				"cluster_agent.collect_kubernetes_tags": true,
			},
			expected: true,
		},
		{
			name: "spot scheduling",
			cfg: map[string]interface{}{
				"autoscaling.cluster.spot.enabled": true,
			},
			expected: true,
		},
		{
			name: "pod labels as tags",
			cfg: map[string]interface{}{
				"kubernetes_pod_labels_as_tags": map[string]string{"app": "kube_app"},
			},
			expected: true,
		},
		{
			name: "pod annotations as tags",
			cfg: map[string]interface{}{
				"kubernetes_pod_annotations_as_tags": map[string]string{"team": "kube_team"},
			},
			expected: true,
		},
		{
			name: "workload autoscaling enabled",
			cfg: map[string]interface{}{
				"autoscaling.workload.enabled": true,
			},
			expected: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cfg := config.NewMockWithOverrides(t, test.cfg)
			assert.Equal(t, test.expected, shouldHavePodStore(cfg))
		})
	}
}

func TestShouldHaveKueueMetadata(t *testing.T) {
	tests := []struct {
		name     string
		cfg      map[string]interface{}
		expected bool
	}{
		{
			name:     "kueue disabled",
			cfg:      map[string]interface{}{},
			expected: false,
		},
		{
			name: "kueue enabled",
			cfg: map[string]interface{}{
				"cluster_agent.kueue.enabled": true,
			},
			expected: true,
		},
		{
			name: "kubernetes tags collection does not enable kueue collection",
			cfg: map[string]interface{}{
				"cluster_agent.collect_kubernetes_tags": true,
				"cluster_agent.kueue.enabled":           false,
			},
			expected: false,
		},
		{
			name: "metadata collection disabled does not disable kueue collection",
			cfg: map[string]interface{}{
				"cluster_agent.kube_metadata_collection.enabled": false,
				"cluster_agent.kueue.enabled":                    true,
			},
			expected: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cfg := config.NewMockWithOverrides(t, test.cfg)
			assert.Equal(t, test.expected, shouldHaveKueueMetadata(cfg))
		})
	}
}

func TestPodsRequiredAtStartup(t *testing.T) {
	tests := []struct {
		name     string
		cfg      map[string]interface{}
		expected bool
	}{
		{
			name:     "no triggers",
			cfg:      map[string]interface{}{},
			expected: false,
		},
		{
			name: "kubernetes tags collection",
			cfg: map[string]interface{}{
				"cluster_agent.collect_kubernetes_tags": true,
			},
			expected: true,
		},
		{
			name: "spot scheduling",
			cfg: map[string]interface{}{
				"autoscaling.cluster.spot.enabled": true,
			},
			expected: true,
		},
		{
			name: "pod labels as tags",
			cfg: map[string]interface{}{
				"kubernetes_pod_labels_as_tags": map[string]string{"app": "kube_app"},
			},
			expected: true,
		},
		{
			name: "pod annotations as tags",
			cfg: map[string]interface{}{
				"kubernetes_pod_annotations_as_tags": map[string]string{"team": "kube_team"},
			},
			expected: true,
		},
		{
			name: "Kueue",
			cfg: map[string]interface{}{
				"cluster_agent.kueue.enabled": true,
			},
			expected: true,
		},
		{
			name: "KAI Scheduler",
			cfg: map[string]interface{}{
				"cluster_agent.kai_scheduler.enabled": true,
			},
			expected: true,
		},
		{
			name: "autoscaler tags",
			cfg: map[string]interface{}{
				"cluster_agent.autoscaler_tags.enabled": true,
			},
			expected: true,
		},
		{
			name: "workload autoscaling alone is not a startup-time requirement",
			cfg: map[string]interface{}{
				"autoscaling.workload.enabled": true,
			},
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := config.NewMockWithOverrides(t, tt.cfg)
			assert.Equal(t, tt.expected, podsRequiredAtStartup(cfg))
		})
	}
}

func Test_metadataCollectionGVRs_WithFunctionalDiscovery(t *testing.T) {
	tests := []struct {
		name                  string
		apiServerResourceList []*metav1.APIResourceList
		expectedGVRs          []schema.GroupVersionResource
		cfg                   map[string]interface{}
	}{
		{
			name:                  "no requested resources, no resources at all!",
			apiServerResourceList: []*metav1.APIResourceList{},
			expectedGVRs:          []schema.GroupVersionResource{},
			cfg: map[string]interface{}{
				"cluster_agent.kube_metadata_collection.enabled":   true,
				"cluster_agent.kube_metadata_collection.resources": "",
			},
		},
		{
			name:                  "requested resources, but no resources at all!",
			apiServerResourceList: []*metav1.APIResourceList{},
			expectedGVRs:          []schema.GroupVersionResource{},
			cfg: map[string]interface{}{
				"cluster_agent.kube_metadata_collection.enabled":   true,
				"cluster_agent.kube_metadata_collection.resources": "apps/deployments",
			},
		},
		{
			name: "only one resource (statefulsets), only one version, correct resource requested",
			apiServerResourceList: []*metav1.APIResourceList{
				{
					GroupVersion: "apps/v1",
					APIResources: []metav1.APIResource{
						{
							Name:       "statefulsets",
							Kind:       "Statefulset",
							Namespaced: true,
						},
					},
				},
			},
			expectedGVRs: []schema.GroupVersionResource{{Resource: "statefulsets", Group: "apps", Version: "v1"}},
			cfg: map[string]interface{}{
				"cluster_agent.kube_metadata_collection.enabled":   true,
				"cluster_agent.kube_metadata_collection.resources": "apps/statefulsets",
			},
		},
		{
			name: "deployments should be skipped from metadata collection",
			apiServerResourceList: []*metav1.APIResourceList{
				{
					GroupVersion: "apps/v1",
					APIResources: []metav1.APIResource{
						{
							Name:       "deployments",
							Kind:       "Deployment",
							Namespaced: true,
						},
					},
				},
			},
			expectedGVRs: []schema.GroupVersionResource{},
			cfg: map[string]interface{}{
				"cluster_agent.kube_metadata_collection.enabled":   true,
				"cluster_agent.kube_metadata_collection.resources": "apps/deployments",
			},
		},
		{
			name: "pods should be skipped from metadata collection",
			apiServerResourceList: []*metav1.APIResourceList{
				{
					GroupVersion: "apps/v1",
					APIResources: []metav1.APIResource{
						{
							Name:       "pods",
							Kind:       "Pod",
							Namespaced: true,
						},
					},
				},
			},
			expectedGVRs: []schema.GroupVersionResource{},
			cfg: map[string]interface{}{
				"cluster_agent.kube_metadata_collection.enabled":   true,
				"cluster_agent.kube_metadata_collection.resources": "/pods",
			},
		},
		{
			name: "only one resource (statefulsets), only one version, correct resource requested, but version is empty (with double slash)",
			apiServerResourceList: []*metav1.APIResourceList{
				{
					GroupVersion: "apps/v1",
					APIResources: []metav1.APIResource{
						{
							Name:       "statefulsets",
							Kind:       "Statefulset",
							Namespaced: true,
						},
					},
				},
			},
			expectedGVRs: []schema.GroupVersionResource{{Resource: "statefulsets", Group: "apps", Version: "v1"}},
			cfg: map[string]interface{}{
				"cluster_agent.kube_metadata_collection.enabled":   true,
				"cluster_agent.kube_metadata_collection.resources": "apps//statefulsets",
			},
		},
		{
			name:                  "only one resource with specific version",
			apiServerResourceList: []*metav1.APIResourceList{},
			expectedGVRs:          []schema.GroupVersionResource{{Resource: "foo", Group: "g", Version: "v"}},
			cfg: map[string]interface{}{
				"cluster_agent.kube_metadata_collection.enabled":   true,
				"cluster_agent.kube_metadata_collection.resources": "g/v/foo",
			},
		},
		{
			name: "only one resource (deployments), only one version, wrong resource requested",
			apiServerResourceList: []*metav1.APIResourceList{
				{
					GroupVersion: "apps/v1",
					APIResources: []metav1.APIResource{
						{
							Name:       "deployments",
							Kind:       "Deployment",
							Namespaced: true,
						},
					},
				},
			},
			expectedGVRs: []schema.GroupVersionResource{},
			cfg: map[string]interface{}{
				"cluster_agent.kube_metadata_collection.enabled":   true,
				"cluster_agent.kube_metadata_collection.resources": "apps/daemonsets",
			},
		},
		{
			name: "multiple resources (deployments, statefulsets), multiple versions, all resources requested",
			apiServerResourceList: []*metav1.APIResourceList{
				{
					GroupVersion: "apps/v1",
					APIResources: []metav1.APIResource{
						{
							Name:       "deployments",
							Kind:       "Deployment",
							Namespaced: true,
						},
					},
				},
				{
					GroupVersion: "apps/v1beta1",
					APIResources: []metav1.APIResource{
						{
							Name:       "deployments",
							Kind:       "Deployment",
							Namespaced: true,
						},
					},
				},
				{
					GroupVersion: "apps/v1",
					APIResources: []metav1.APIResource{
						{
							Name:       "statefulsets",
							Kind:       "StatefulSet",
							Namespaced: true,
						},
					},
				},
				{
					GroupVersion: "apps/v1beta1",
					APIResources: []metav1.APIResource{
						{
							Name:       "statefulsets",
							Kind:       "StatefulSet",
							Namespaced: true,
						},
					},
				},
			},
			expectedGVRs: []schema.GroupVersionResource{
				{Resource: "statefulsets", Group: "apps", Version: "v1"},
			},
			cfg: map[string]interface{}{
				"cluster_agent.kube_metadata_collection.enabled":   true,
				"cluster_agent.kube_metadata_collection.resources": "apps/deployments apps/statefulsets",
			},
		},
		{
			name: "multiple resources (deployments, statefulsets), multiple versions, only one resource requested",
			apiServerResourceList: []*metav1.APIResourceList{
				{
					GroupVersion: "apps/v1",
					APIResources: []metav1.APIResource{
						{
							Name:       "deployments",
							Kind:       "Deployment",
							Namespaced: true,
						},
					},
				},
				{
					GroupVersion: "apps/v1beta1",
					APIResources: []metav1.APIResource{
						{
							Name:       "deployments",
							Kind:       "Deployment",
							Namespaced: true,
						},
					},
				},
				{
					GroupVersion: "apps/v1",
					APIResources: []metav1.APIResource{
						{
							Name:       "statefulsets",
							Kind:       "StatefulSet",
							Namespaced: true,
						},
					},
				},
				{
					GroupVersion: "apps/v1beta1",
					APIResources: []metav1.APIResource{
						{
							Name:       "statefulsets",
							Kind:       "StatefulSet",
							Namespaced: true,
						},
					},
				},
			},
			expectedGVRs: []schema.GroupVersionResource{},
			cfg: map[string]interface{}{
				"cluster_agent.kube_metadata_collection.enabled":   true,
				"cluster_agent.kube_metadata_collection.resources": "apps/deployments",
			},
		},
		{
			name: "multiple resources (deployments, statefulsets), multiple versions, two resources requested (one with a typo)",
			apiServerResourceList: []*metav1.APIResourceList{
				{
					GroupVersion: "apps/v1",
					APIResources: []metav1.APIResource{
						{
							Name:       "deployments",
							Kind:       "Deployment",
							Namespaced: true,
						},
					},
				},
				{
					GroupVersion: "apps/v1beta1",
					APIResources: []metav1.APIResource{
						{
							Name:       "deployments",
							Kind:       "Deployment",
							Namespaced: true,
						},
					},
				},
				{
					GroupVersion: "apps/v1",
					APIResources: []metav1.APIResource{
						{
							Name:       "daemonsets",
							Kind:       "Daemonset",
							Namespaced: true,
						},
					},
				},
				{
					GroupVersion: "apps/v1beta1",
					APIResources: []metav1.APIResource{
						{
							Name:       "daemonsets",
							Kind:       "Daemonset",
							Namespaced: true,
						},
					},
				},
				{
					GroupVersion: "apps/v1",
					APIResources: []metav1.APIResource{
						{
							Name:       "statefulsets",
							Kind:       "StatefulSet",
							Namespaced: true,
						},
					},
				},
				{
					GroupVersion: "apps/v1beta1",
					APIResources: []metav1.APIResource{
						{
							Name:       "statefulsets",
							Kind:       "StatefulSet",
							Namespaced: true,
						},
					},
				},
			},
			expectedGVRs: []schema.GroupVersionResource{
				{Resource: "daemonsets", Group: "apps", Version: "v1"},
			},
			cfg: map[string]interface{}{
				"cluster_agent.kube_metadata_collection.enabled":   true,
				"cluster_agent.kube_metadata_collection.resources": "apps/daemonsets apps/statefulsetsy",
			},
		},
		{
			name: "resource served only on a non-preferred group version is discovered",
			apiServerResourceList: []*metav1.APIResourceList{
				{
					GroupVersion: "datadoghq.com/v2alpha1",
					APIResources: []metav1.APIResource{
						{
							Name:       "datadogagents",
							Kind:       "DatadogAgent",
							Namespaced: true,
						},
					},
				},
				{
					GroupVersion: "datadoghq.com/v1alpha1",
					APIResources: []metav1.APIResource{
						{
							Name:       "datadogslos",
							Kind:       "DatadogSLO",
							Namespaced: true,
						},
					},
				},
			},
			expectedGVRs: []schema.GroupVersionResource{
				{Resource: "datadogagents", Group: "datadoghq.com", Version: "v2alpha1"},
				{Resource: "datadogslos", Group: "datadoghq.com", Version: "v1alpha1"},
			},
			cfg: map[string]interface{}{
				"cluster_agent.kube_metadata_collection.enabled":   true,
				"cluster_agent.kube_metadata_collection.resources": "datadoghq.com/datadogagents datadoghq.com/datadogslos",
			},
		},
		{
			name: "resource served on both preferred and non-preferred versions resolves to preferred",
			apiServerResourceList: []*metav1.APIResourceList{
				{
					GroupVersion: "datadoghq.com/v2alpha1",
					APIResources: []metav1.APIResource{
						{
							Name:       "datadogagents",
							Kind:       "DatadogAgent",
							Namespaced: true,
						},
					},
				},
				{
					GroupVersion: "datadoghq.com/v1alpha1",
					APIResources: []metav1.APIResource{
						{
							Name:       "datadogagents",
							Kind:       "DatadogAgent",
							Namespaced: true,
						},
					},
				},
			},
			expectedGVRs: []schema.GroupVersionResource{
				{Resource: "datadogagents", Group: "datadoghq.com", Version: "v2alpha1"},
			},
			cfg: map[string]interface{}{
				"cluster_agent.kube_metadata_collection.enabled":   true,
				"cluster_agent.kube_metadata_collection.resources": "datadoghq.com/datadogagents",
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(tt *testing.T) {
			cfg := config.NewMockWithOverrides(t, test.cfg)

			client := fakeclientset.NewSimpleClientset()
			fakeDiscoveryClient, ok := client.Discovery().(*fakediscovery.FakeDiscovery)
			assert.Truef(tt, ok, "Failed to initialise fake discovery client")

			fakeDiscoveryClient.Resources = test.apiServerResourceList

			discoveredGVRs, err := metadataCollectionGVRs(cfg, fakeDiscoveryClient)
			require.NoErrorf(tt, err, "Function should not have returned an error")

			assert.ElementsMatch(tt, test.expectedGVRs, discoveredGVRs)
		})
	}
}

func TestResourcesWithMetadataCollectionEnabled(t *testing.T) {
	tests := []struct {
		name              string
		cfg               map[string]interface{}
		expectedResources []string
	}{
		{
			name: "no resources requested",
			cfg: map[string]interface{}{
				"cluster_agent.kube_metadata_collection.enabled":   true,
				"cluster_agent.kube_metadata_collection.resources": "",
			},
			expectedResources: nil,
		},
		{
			name: "duplicate versions for the same group/resource should not be allowed",
			cfg: map[string]interface{}{
				"cluster_agent.kube_metadata_collection.enabled":   true,
				"cluster_agent.kube_metadata_collection.resources": "apps/deployments apps/statefulsets apps//deployments apps/v1/statefulsets apps/v1/daemonsets",
			},
			expectedResources: []string{"apps/v1/daemonsets"},
		},
		{
			name: "with generic resource tagging based on annotations and/or labels configured",
			cfg: map[string]interface{}{
				"language_detection.enabled":                       false,
				"language_detection.reporting.enabled":             false,
				"cluster_agent.kube_metadata_collection.enabled":   false,
				"cluster_agent.kube_metadata_collection.resources": "",
				"kubernetes_resources_labels_as_tags":              `{"deployments.apps": {"x-team": "team"}, "custom.example.com": {"x-team": "team"}}`,
				"kubernetes_resources_annotations_as_tags":         `{"namespaces": {"x-team": "team"}}`,
			},
			expectedResources: []string{"//namespaces", "example.com//custom"},
		},
		{
			name: "generic resources tagging should be exclude invalid resources",
			cfg: map[string]interface{}{
				"language_detection.enabled":                       false,
				"language_detection.reporting.enabled":             false,
				"cluster_agent.kube_metadata_collection.enabled":   false,
				"cluster_agent.kube_metadata_collection.resources": "",
				"kubernetes_resources_labels_as_tags":              `{"-invalid": {"x-team": "team"}, "invalid.exa_mple.com": {"x-team": "team"}}`,
				"kubernetes_resources_annotations_as_tags":         `{"in valid.example.com": {"x-team": "team"}, "invalid.example.com-": {"x-team": "team"}}`,
			},
			expectedResources: nil,
		},
		{
			name: "deployments should be excluded from metadata collection",
			cfg: map[string]interface{}{
				"language_detection.enabled":                       true,
				"language_detection.reporting.enabled":             true,
				"cluster_agent.kube_metadata_collection.enabled":   true,
				"cluster_agent.kube_metadata_collection.resources": "apps/daemonsets apps/deployments",
			},
			expectedResources: []string{"apps//daemonsets"},
		},
		{
			name: "pods should be excluded from metadata collection",
			cfg: map[string]interface{}{
				"autoscaling.workload.enabled":                     true,
				"cluster_agent.kube_metadata_collection.enabled":   true,
				"cluster_agent.kube_metadata_collection.resources": "apps/daemonsets pods",
			},
			expectedResources: []string{"apps//daemonsets"},
		},
		{
			name: "resources explicitly requested",
			cfg: map[string]interface{}{
				"cluster_agent.kube_metadata_collection.enabled":   true,
				"cluster_agent.kube_metadata_collection.resources": "apps/deployments apps/statefulsets example.com/custom",
			},
			expectedResources: []string{"apps//statefulsets", "example.com//custom"},
		},
		{
			name: "resources whose name merely starts with pods or deployments should not be excluded",
			cfg: map[string]interface{}{
				"kubernetes_resources_labels_as_tags":      `{"podsets.example.com": {"x-team": "team"}, "pods": {"x-team": "team"}}`,
				"kubernetes_resources_annotations_as_tags": `{"deploymentsets.example.com": {"x-team": "team"}, "deployments.apps": {"x-team": "team"}}`,
			},
			expectedResources: []string{"example.com//podsets", "example.com//deploymentsets"},
		},
		{
			name: "pods and deployments outside their built-in API groups should not be excluded",
			cfg: map[string]interface{}{
				"cluster_agent.kube_metadata_collection.enabled":   true,
				"cluster_agent.kube_metadata_collection.resources": "example.com/vmpods metrics.k8s.io/pods example.com/deployments",
			},
			expectedResources: []string{"example.com//vmpods", "metrics.k8s.io//pods", "example.com//deployments"},
		},
		{
			name: "non-core resources whose name merely ends in nodes should not be excluded",
			cfg: map[string]interface{}{
				"cluster_agent.kube_metadata_collection.enabled":   true,
				"cluster_agent.kube_metadata_collection.resources": "storage.k8s.io/csinodes metrics.k8s.io/nodes",
			},
			expectedResources: []string{"storage.k8s.io//csinodes", "metrics.k8s.io//nodes"},
		},
		{
			name: "core nodes are excluded from metadata collection even with node labels/annotations as tags configured",
			cfg: map[string]interface{}{
				"kubernetes_node_labels_as_tags": map[string]string{
					"label1": "tag1",
				},
				"kubernetes_node_annotations_as_tags": map[string]string{
					"annotation1": "tag1",
				},
			},
			expectedResources: nil,
		},
		{
			name: "namespaces needed for namespace labels as tags",
			cfg: map[string]interface{}{
				"kubernetes_namespace_labels_as_tags": map[string]string{
					"label1": "tag1",
				},
			},
			expectedResources: []string{"//namespaces"},
		},
		{
			name: "namespaces needed for namespace annotations as tags",
			cfg: map[string]interface{}{
				"kubernetes_namespace_annotations_as_tags": map[string]string{
					"annotation1": "tag1",
				},
			},
			expectedResources: []string{"//namespaces"},
		},
		{
			name: "namespaces needed for namespace labels and annotations as tags",
			cfg: map[string]interface{}{
				"kubernetes_namespace_labels_as_tags":      `{"label1": "tag1"}`,
				"kubernetes_namespace_annotations_as_tags": `{"annotation1": "tag2"}`,
			},
			expectedResources: []string{"//namespaces"},
		},
		{
			name: "resources explicitly requested and also needed for namespace labels as tags",
			cfg: map[string]interface{}{
				"cluster_agent.kube_metadata_collection.enabled":   true,
				"cluster_agent.kube_metadata_collection.resources": "namespaces apps/deployments",
				"kubernetes_namespace_labels_as_tags":              `{"label1": "tag1"}`,
			},
			expectedResources: []string{"//namespaces"}, // namespaces are not duplicated
		},
		{
			name: "resources explicitly requested with apm enabled and also needed for namespace labels as tags",
			cfg: map[string]interface{}{
				"apm_config.instrumentation.enabled":                                     true,
				"cluster_agent.kube_metadata_collection.enabled":                         true,
				"cluster_agent.kube_metadata_collection.resources":                       "namespaces apps/deployments",
				"kubernetes_namespace_labels_as_tagkubernetes_namespace_labels_as_tagss": `{"label1": "tag1"}`,
			},
			expectedResources: []string{"//namespaces"}, // namespaces are not duplicated
		},
		{
			name: "apm enabled enables namespace collection",
			cfg: map[string]interface{}{
				"apm_config.instrumentation.enabled": true,
			},
			expectedResources: []string{"//namespaces"},
		},
		{
			name: "auto instrumentation enables csidrivers collection",
			cfg: map[string]interface{}{
				"admission_controller.enabled":                      true,
				"admission_controller.auto_instrumentation.enabled": true,
			},
			expectedResources: []string{"storage.k8s.io//csidrivers"},
		},
		{
			name: "auto instrumentation disabled disables csidrivers collection",
			cfg: map[string]interface{}{
				"admission_controller.enabled":                      true,
				"admission_controller.auto_instrumentation.enabled": false,
			},
			expectedResources: nil,
		},
		{
			name: "apm on demand enables namespace collection",
			cfg: map[string]interface{}{
				"apm_config.instrumentation.enabled":   false,
				"apm_config.instrumentation.on_demand": true,
			},
			expectedResources: []string{"//namespaces"},
		},
		{
			name: "apm enabled and on demand do not duplicate namespaces",
			cfg: map[string]interface{}{
				"apm_config.instrumentation.enabled":   true,
				"apm_config.instrumentation.on_demand": true,
			},
			expectedResources: []string{"//namespaces"},
		},
		{
			name: "apm disabled and not on demand disables namespace collection",
			cfg: map[string]interface{}{
				"apm_config.instrumentation.enabled":   false,
				"apm_config.instrumentation.on_demand": false,
			},
			expectedResources: nil,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// on_demand defaults to true, which would add namespaces to every case.
			overrides := map[string]interface{}{"apm_config.instrumentation.on_demand": false}
			maps.Copy(overrides, test.cfg)
			cfg := config.NewMockWithOverrides(t, overrides)
			assert.ElementsMatch(t, test.expectedResources, resourcesWithMetadataCollectionEnabled(cfg))
		})
	}
}

func TestStartPodStoreOnGate(t *testing.T) {
	testPodUID := "test-pod-uid"

	client := fakeclientset.NewClientset(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-pod",
			Namespace: "default",
			UID:       types.UID(testPodUID),
		},
	})

	gate := autoscalinggate.New()

	wmeta := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
		core.MockBundle(),
		workloadmetafxmock.MockModule(workloadmeta.NewParams()),
	))

	testCollector := &collector{
		id:              collectorID,
		catalog:         workloadmeta.ClusterAgent,
		config:          wmeta.GetConfig(),
		autoscalingGate: gate,
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan struct{})
	go func() {
		testCollector.startPodStoreOnGate(ctx, wmeta, client, newPodStoreWithTypedClient)
		close(done)
	}()

	// Before enabling the gate, no pod should appear in workloadmeta.
	assert.Never(t, func() bool {
		_, err := wmeta.GetKubernetesPod(testPodUID)
		return err == nil
	}, 100*time.Millisecond, 20*time.Millisecond)

	gate.Enable()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("startPodStoreOnGate did not return after gate enabled")
	}

	// The pod reflector should eventually populate workloadmeta after enabling
	// the gate.
	require.Eventually(t, func() bool {
		_, err := wmeta.GetKubernetesPod(testPodUID)
		return err == nil
	}, 10*time.Second, 100*time.Millisecond)
}
