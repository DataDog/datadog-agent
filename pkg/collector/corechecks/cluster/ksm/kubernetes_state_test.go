// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package ksm

import (
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx"
	apiv1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	fakediscovery "k8s.io/client-go/discovery/fake"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	fakeclientset "k8s.io/client-go/kubernetes/fake"
	"k8s.io/kube-state-metrics/v2/pkg/allowdenylist"
	"k8s.io/kube-state-metrics/v2/pkg/customresource"
	"k8s.io/kube-state-metrics/v2/pkg/customresourcestate"
	"k8s.io/kube-state-metrics/v2/pkg/options"
	ksmutil "k8s.io/kube-state-metrics/v2/pkg/util"

	compcore "github.com/DataDog/datadog-agent/comp/core"
	taggerfxmock "github.com/DataDog/datadog-agent/comp/core/tagger/fx-mock"
	taggermock "github.com/DataDog/datadog-agent/comp/core/tagger/mock"
	"github.com/DataDog/datadog-agent/comp/core/tagger/types"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	workloadmetafxmock "github.com/DataDog/datadog-agent/comp/core/workloadmeta/fx-mock"
	workloadmetamock "github.com/DataDog/datadog-agent/comp/core/workloadmeta/mock"
	"github.com/DataDog/datadog-agent/pkg/aggregator/mocksender"
	"github.com/DataDog/datadog-agent/pkg/aggregator/sender"
	core "github.com/DataDog/datadog-agent/pkg/collector/corechecks"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/ksm/customresources"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	kubestatemetrics "github.com/DataDog/datadog-agent/pkg/kubestatemetrics/builder"
	ksmstore "github.com/DataDog/datadog-agent/pkg/kubestatemetrics/store"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/apiserver"
)

type metricsExpected struct {
	val      float64
	name     string
	tags     []string
	hostname string
}

func TestProcessMetrics(t *testing.T) {
	tests := []struct {
		name               string
		config             *KSMConfig
		metricsToProcess   map[string][]ksmstore.DDMetricsFam
		metricsToGet       []ksmstore.DDMetricsFam
		metricTransformers map[string]metricTransformerFunc
		expected           []metricsExpected
	}{
		{
			name:   "one metric family, default label mapper",
			config: &KSMConfig{LabelsMapper: defaultLabelsMapper()},
			metricsToProcess: map[string][]ksmstore.DDMetricsFam{
				"kube_pod_container_status_running": {
					{
						Type: "*v1.Pod",
						Name: "kube_pod_container_status_running",
						ListMetrics: []ksmstore.DDMetric{
							{
								Labels: ksmstore.LabelsFromMap(map[string]string{"container": "kube-state-metrics", "namespace": "default", "pod": "kube-state-metrics-b7fbc487d-4phhj", "uid": "bec19172-8abf-11ea-8546-42010a80022c"}),
								Val:    1,
							},
						},
					},
					{
						Type: "*v1.Pod",
						Name: "kube_pod_container_status_running",
						ListMetrics: []ksmstore.DDMetric{
							{
								Labels: ksmstore.LabelsFromMap(map[string]string{"container": "hello", "namespace": "default", "pod": "hello-1509998340-k4f8q", "uid": "05e99c5f-8a64-11ea-8546-42010a80022c"}),
								Val:    0,
							},
						},
					},
				},
			},
			metricsToGet:       []ksmstore.DDMetricsFam{},
			metricTransformers: defaultMetricTransformers(nil),
			expected: []metricsExpected{
				{
					name: "kubernetes_state.container.running",
					val:  1,
					tags: []string{"kube_container_name:kube-state-metrics", "kube_namespace:default", "pod_name:kube-state-metrics-b7fbc487d-4phhj", "uid:bec19172-8abf-11ea-8546-42010a80022c"},
				},
				{
					name: "kubernetes_state.container.running",
					val:  0,
					tags: []string{"kube_container_name:hello", "kube_namespace:default", "pod_name:hello-1509998340-k4f8q", "uid:05e99c5f-8a64-11ea-8546-42010a80022c"},
				},
			},
		},
		{
			name:   "host tag via label join, default label mapper, default label joins",
			config: &KSMConfig{LabelsMapper: defaultLabelsMapper(), LabelJoins: defaultLabelJoins()},
			metricsToProcess: map[string][]ksmstore.DDMetricsFam{
				"kube_pod_container_status_running": {
					{
						Type: "*v1.Pod",
						Name: "kube_pod_container_status_running",
						ListMetrics: []ksmstore.DDMetric{
							{
								Labels: ksmstore.LabelsFromMap(map[string]string{"container": "kube-state-metrics", "namespace": "default", "pod": "kube-state-metrics-b7fbc487d-4phhj"}),
								Val:    1,
							},
						},
					},
				},
			},
			metricsToGet: []ksmstore.DDMetricsFam{
				{
					Name:        "kube_pod_info",
					ListMetrics: []ksmstore.DDMetric{{Labels: ksmstore.LabelsFromMap(map[string]string{"created_by_kind": "ReplicaSet", "created_by_name": "kube-state-metrics-b7fbc487d", "host_ip": "192.168.99.100", "namespace": "default", "node": "minikube", "pod": "kube-state-metrics-b7fbc487d-4phhj", "pod_ip": "172.17.0.7"})}},
				},
			},
			metricTransformers: defaultMetricTransformers(nil),
			expected: []metricsExpected{
				{
					name:     "kubernetes_state.container.running",
					val:      1,
					tags:     []string{"kube_container_name:kube-state-metrics", "kube_namespace:default", "pod_name:kube-state-metrics-b7fbc487d-4phhj", "node:minikube"},
					hostname: "minikube",
				},
			},
		},
		{
			name:   "metadata metric, ignored",
			config: &KSMConfig{LabelsMapper: defaultLabelsMapper()},
			metricsToProcess: map[string][]ksmstore.DDMetricsFam{
				"kube_pod_info": {
					{
						Type: "*v1.Pod",
						Name: "kube_pod_info",
						ListMetrics: []ksmstore.DDMetric{
							{
								Labels: ksmstore.LabelsFromMap(map[string]string{"created_by_kind": "ReplicaSet", "created_by_name": "kube-state-metrics-b7fbc487d", "host_ip": "192.168.99.100", "namespace": "default", "node": "minikube", "pod": "kube-state-metrics-b7fbc487d-4phhj", "pod_ip": "172.17.0.7"}),
								Val:    1,
							},
						},
					},
				},
			},
			metricsToGet:       []ksmstore.DDMetricsFam{},
			metricTransformers: defaultMetricTransformers(nil),
			expected:           []metricsExpected{},
		},
		{
			name:   "datadog standard tags via label join, default label mapper, default label joins (deployment)",
			config: &KSMConfig{LabelsMapper: defaultLabelsMapper(), LabelJoins: defaultLabelJoins()},
			metricsToProcess: map[string][]ksmstore.DDMetricsFam{
				"kube_deployment_status_replicas": {
					{
						Type: "*v1.Deployment",
						Name: "kube_deployment_status_replicas",
						ListMetrics: []ksmstore.DDMetric{
							{
								Labels: ksmstore.LabelsFromMap(map[string]string{"namespace": "default", "deployment": "redis"}),
								Val:    1,
							},
						},
					},
				},
			},
			metricsToGet: []ksmstore.DDMetricsFam{
				{
					Name:        "kube_deployment_labels",
					ListMetrics: []ksmstore.DDMetric{{Labels: ksmstore.LabelsFromMap(map[string]string{"namespace": "default", "deployment": "redis", "label_tags_datadoghq_com_env": "dev", "label_tags_datadoghq_com_service": "redis", "label_tags_datadoghq_com_version": "v1"})}},
				},
			},
			metricTransformers: defaultMetricTransformers(nil),
			expected: []metricsExpected{
				{
					name:     "kubernetes_state.deployment.replicas",
					val:      1,
					tags:     []string{"kube_namespace:default", "kube_deployment:redis", "env:dev", "service:redis", "version:v1"},
					hostname: "",
				},
			},
		},
		{
			name:   "kubernetes standard tags via label join, default label mapper, default label joins (deployment)",
			config: &KSMConfig{LabelsMapper: defaultLabelsMapper(), LabelJoins: defaultLabelJoins()},
			metricsToProcess: map[string][]ksmstore.DDMetricsFam{
				"kube_deployment_status_replicas": {
					{
						Type: "*v1.Deployment",
						Name: "kube_deployment_status_replicas",
						ListMetrics: []ksmstore.DDMetric{
							{
								Labels: ksmstore.LabelsFromMap(map[string]string{"namespace": "default", "deployment": "mysql"}),
								Val:    1,
							},
						},
					},
				},
			},
			metricsToGet: []ksmstore.DDMetricsFam{
				{
					Name: "kube_deployment_labels",
					ListMetrics: []ksmstore.DDMetric{
						{
							Labels: ksmstore.LabelsFromMap(map[string]string{
								"namespace":                          "default",
								"deployment":                         "mysql",
								"label_app_kubernetes_io_name":       "mysql",
								"label_app_kubernetes_io_instance":   "mysql-123",
								"label_app_kubernetes_io_version":    "5.7",
								"label_app_kubernetes_io_component":  "db",
								"label_app_kubernetes_io_part_of":    "my-app",
								"label_app_kubernetes_io_managed_by": "helm",
								"label_helm_sh_chart":                "mysql-2.35.6",
							}),
						},
					},
				},
			},
			metricTransformers: defaultMetricTransformers(nil),
			expected: []metricsExpected{
				{
					name: "kubernetes_state.deployment.replicas",
					val:  1,
					tags: []string{
						"kube_namespace:default",
						"kube_deployment:mysql",
						"kube_app_name:mysql",
						"kube_app_instance:mysql-123",
						"kube_app_version:5.7",
						"kube_app_component:db",
						"kube_app_part_of:my-app",
						"kube_app_managed_by:helm",
						"helm_chart:mysql-2.35.6",
					},
					hostname: "",
				},
			},
		},
		{
			name:   "datadog standard tags via label join, default label mapper, default label joins (statefulset)",
			config: &KSMConfig{LabelsMapper: defaultLabelsMapper(), LabelJoins: defaultLabelJoins()},
			metricsToProcess: map[string][]ksmstore.DDMetricsFam{
				"kube_statefulset_replicas": {
					{
						Type: "*v1.Statefulset",
						Name: "kube_statefulset_replicas",
						ListMetrics: []ksmstore.DDMetric{
							{
								Labels: ksmstore.LabelsFromMap(map[string]string{"namespace": "default", "statefulset": "redis"}),
								Val:    1,
							},
						},
					},
				},
			},
			metricsToGet: []ksmstore.DDMetricsFam{
				{
					Name:        "kube_statefulset_labels",
					ListMetrics: []ksmstore.DDMetric{{Labels: ksmstore.LabelsFromMap(map[string]string{"namespace": "default", "statefulset": "redis", "label_tags_datadoghq_com_env": "dev", "label_tags_datadoghq_com_service": "redis", "label_tags_datadoghq_com_version": "v1"})}},
				},
			},
			metricTransformers: defaultMetricTransformers(nil),
			expected: []metricsExpected{
				{
					name:     "kubernetes_state.statefulset.replicas_desired",
					val:      1,
					tags:     []string{"kube_namespace:default", "kube_stateful_set:redis", "env:dev", "service:redis", "version:v1"},
					hostname: "",
				},
			},
		},
		{
			name:   "ingressclass tag via default label join on kube_ingress_info",
			config: &KSMConfig{LabelsMapper: defaultLabelsMapper(), LabelJoins: defaultLabelJoins()},
			metricsToProcess: map[string][]ksmstore.DDMetricsFam{
				"kube_ingress_path": {
					{
						Type: "*v1.Ingress",
						Name: "kube_ingress_path",
						ListMetrics: []ksmstore.DDMetric{
							{
								Labels: map[string]string{
									"namespace": "default", "ingress": "my-ingress", "host": "example.com", "path": "/api",
									"path_type": "Prefix", "service_name": "api-service", "service_port": "8080",
								},
								Val: 1,
							},
							{
								Labels: map[string]string{
									"namespace": "default", "ingress": "other-ingress", "host": "example.com", "path": "/other",
									"path_type": "Prefix", "service_name": "other-service", "service_port": "80",
								},
								Val: 1,
							},
						},
					},
				},
			},
			metricsToGet: []ksmstore.DDMetricsFam{
				{
					Type: "*v1.Ingress",
					Name: "kube_ingress_info",
					ListMetrics: []ksmstore.DDMetric{
						{
							Labels: map[string]string{"namespace": "default", "ingress": "my-ingress", "ingressclass": "nginx"},
							Val:    1,
						},
						{
							Labels: map[string]string{"namespace": "default", "ingress": "other-ingress", "ingressclass": "_default"},
							Val:    1,
						},
					},
				},
			},
			metricTransformers: defaultMetricTransformers(nil),
			expected: []metricsExpected{
				{
					name: "kubernetes_state.ingress.path",
					val:  1,
					tags: []string{
						"kube_ingress:my-ingress", "kube_ingress_host:example.com", "kube_ingress_path:/api", "kube_namespace:default",
						"kube_service:api-service", "kube_service_port:8080", "path_type:Prefix", "ingressclass:nginx",
					},
					hostname: "",
				},
				{
					name: "kubernetes_state.ingress.path",
					val:  1,
					tags: []string{
						"kube_ingress:other-ingress", "kube_ingress_host:example.com", "kube_ingress_path:/other", "kube_namespace:default",
						"kube_service:other-service", "kube_service_port:80", "path_type:Prefix", "ingressclass:_default",
					},
					hostname: "",
				},
			},
		},
		{
			name:   "only consider datadog standard tags in label join",
			config: &KSMConfig{LabelsMapper: defaultLabelsMapper(), LabelJoins: defaultLabelJoins()},
			metricsToProcess: map[string][]ksmstore.DDMetricsFam{
				"kube_deployment_status_replicas": {
					{
						Type: "*v1.Deployment",
						Name: "kube_deployment_status_replicas",
						ListMetrics: []ksmstore.DDMetric{
							{
								Labels: ksmstore.LabelsFromMap(map[string]string{"namespace": "default", "deployment": "redis"}),
								Val:    1,
							},
						},
					},
				},
			},
			metricsToGet: []ksmstore.DDMetricsFam{
				{
					Name:        "kube_deployment_labels",
					ListMetrics: []ksmstore.DDMetric{{Labels: ksmstore.LabelsFromMap(map[string]string{"namespace": "default", "deployment": "redis", "label_tags_datadoghq_com_env": "dev", "ignore": "this_label"})}},
				},
			},
			metricTransformers: defaultMetricTransformers(nil),
			expected: []metricsExpected{
				{
					name:     "kubernetes_state.deployment.replicas",
					val:      1,
					tags:     []string{"kube_namespace:default", "kube_deployment:redis", "env:dev"},
					hostname: "",
				},
			},
		},
		{
			name:   "honour metric transformers",
			config: &KSMConfig{LabelsMapper: defaultLabelsMapper()},
			metricsToProcess: map[string][]ksmstore.DDMetricsFam{
				"kube_pod_status_phase": {
					{
						Type: "*v1.Pod",
						Name: "kube_pod_status_phase",
						ListMetrics: []ksmstore.DDMetric{
							{
								Labels: ksmstore.LabelsFromMap(map[string]string{"namespace": "default", "pod": "redis-599d64fcb9-c654j", "phase": "Running"}),
								Val:    1,
							},
						},
					},
				},
			},
			metricsToGet: []ksmstore.DDMetricsFam{},
			metricTransformers: map[string]metricTransformerFunc{
				"kube_pod_status_phase": func(s sender.Sender, _ string, _ ksmstore.DDMetric, _ string, _ []string, _ time.Time) {
					s.Gauge("kube_pod_status_phase_transformed", 1, "", []string{"transformed:tag"})
				},
			},
			expected: []metricsExpected{
				{
					name:     "kube_pod_status_phase_transformed",
					val:      1,
					tags:     []string{"transformed:tag"},
					hostname: "",
				},
			},
		},
		{
			name:   "unknown metric",
			config: &KSMConfig{LabelsMapper: defaultLabelsMapper()},
			metricsToProcess: map[string][]ksmstore.DDMetricsFam{
				"kube_pod_unknown_metric": {
					{
						Type: "*v1.Pod",
						Name: "kube_pod_unknown_metric",
						ListMetrics: []ksmstore.DDMetric{
							{
								Labels: ksmstore.LabelsFromMap(map[string]string{"container": "kube-state-metrics", "namespace": "default", "pod": "kube-state-metrics-b7fbc487d-4phhj", "uid": "bec19172-8abf-11ea-8546-42010a80022c"}),
								Val:    1,
							},
						},
					},
					{
						Type: "*v1.Pod",
						Name: "kube_pod_unknown_metric",
						ListMetrics: []ksmstore.DDMetric{
							{
								Labels: ksmstore.LabelsFromMap(map[string]string{"container": "hello", "namespace": "default", "pod": "hello-1509998340-k4f8q", "uid": "05e99c5f-8a64-11ea-8546-42010a80022c"}),
								Val:    0,
							},
						},
					},
				},
			},
			metricsToGet:       []ksmstore.DDMetricsFam{},
			metricTransformers: defaultMetricTransformers(nil),
			expected:           []metricsExpected{},
		},
		{
			name:   "kube_node_spec_taint",
			config: &KSMConfig{LabelsMapper: defaultLabelsMapper()},
			metricsToProcess: map[string][]ksmstore.DDMetricsFam{
				"kube_node_spec_taint": {
					{
						Type: "*v1.Node",
						Name: "kube_node_spec_taint",
						ListMetrics: []ksmstore.DDMetric{
							{
								Labels: ksmstore.LabelsFromMap(map[string]string{"node": "nodename", "key": "dedicated", "value": "experiment", "effect": "NoSchedule"}),
								Val:    1,
							},
						},
					},
				},
			},
			metricsToGet:       []ksmstore.DDMetricsFam{},
			metricTransformers: defaultMetricTransformers(nil),
			expected: []metricsExpected{
				{
					name:     "kubernetes_state.node.taint",
					val:      1,
					tags:     []string{"node:nodename", "key:dedicated", "value:experiment", "effect:NoSchedule"},
					hostname: "nodename",
				},
			},
		},
		{
			name:   "kube_zone and kube_region tags from default label joins",
			config: &KSMConfig{LabelsMapper: defaultLabelsMapper(), LabelJoins: defaultLabelJoins()},
			metricsToProcess: map[string][]ksmstore.DDMetricsFam{
				"kube_node_status_capacity": {
					{
						Type: "*v1.Node",
						Name: "kube_node_status_capacity",
						ListMetrics: []ksmstore.DDMetric{
							{
								Labels: ksmstore.LabelsFromMap(map[string]string{"node": "nodename", "resource": "cpu", "unit": "core"}),
								Val:    4,
							},
						},
					},
				},
			},
			metricsToGet: []ksmstore.DDMetricsFam{
				{
					Name:        "kube_node_labels",
					ListMetrics: []ksmstore.DDMetric{{Labels: ksmstore.LabelsFromMap(map[string]string{"node": "nodename", "label_foo": "bar", "label_topology_kubernetes_io_region": "europe-west1", "label_topology_kubernetes_io_zone": "europe-west1-b"})}},
				},
			},
			metricTransformers: defaultMetricTransformers(nil),
			expected: []metricsExpected{
				{
					name:     "kubernetes_state.node.cpu_capacity",
					val:      4,
					tags:     []string{"node:nodename", "resource:cpu", "unit:core", "kube_region:europe-west1", "kube_zone:europe-west1-b"},
					hostname: "nodename",
				},
				{
					name: "kubernetes_state.node.cpu_capacity.total",
					val:  4,
					tags: []string{},
				},
			},
		},
		{
			name:   "node info tags from default label joins",
			config: &KSMConfig{LabelsMapper: defaultLabelsMapper(), LabelJoins: defaultLabelJoins()},
			metricsToProcess: map[string][]ksmstore.DDMetricsFam{
				"kube_node_status_capacity": {
					{
						Type: "*v1.Node",
						Name: "kube_node_status_capacity",
						ListMetrics: []ksmstore.DDMetric{
							{
								Labels: ksmstore.LabelsFromMap(map[string]string{"node": "nodename", "resource": "cpu", "unit": "core"}),
								Val:    4,
							},
						},
					},
				},
			},
			metricsToGet: []ksmstore.DDMetricsFam{
				{
					Name:        "kube_node_info",
					ListMetrics: []ksmstore.DDMetric{{Labels: ksmstore.LabelsFromMap(map[string]string{"node": "nodename", "container_runtime_version": "docker://19.3.15", "kernel_version": "5.4.109+", "kubelet_version": "v1.18.20-gke.901", "os_image": "Container-Optimized OS from Google"})}},
				},
			},
			metricTransformers: defaultMetricTransformers(nil),
			expected: []metricsExpected{
				{
					name:     "kubernetes_state.node.cpu_capacity",
					val:      4,
					tags:     []string{"node:nodename", "resource:cpu", "unit:core", "container_runtime_version:docker://19.3.15", "kernel_version:5.4.109+", "kubelet_version:v1.18.20-gke.901", "os_image:Container-Optimized OS from Google"},
					hostname: "nodename",
				},
				{
					name: "kubernetes_state.node.cpu_capacity.total",
					val:  4,
					tags: []string{},
				},
			},
		},
		{
			name:   "phase tag for pod",
			config: &KSMConfig{LabelsMapper: defaultLabelsMapper()},
			metricsToProcess: map[string][]ksmstore.DDMetricsFam{
				"kube_pod_status_phase": {
					{
						Type: "*v1.Pod",
						Name: "kube_pod_status_phase",
						ListMetrics: []ksmstore.DDMetric{
							{
								Labels: ksmstore.LabelsFromMap(map[string]string{"namespace": "default", "pod": "redis", "phase": "Running"}),
								Val:    1,
							},
						},
					},
				},
			},
			metricsToGet:       []ksmstore.DDMetricsFam{},
			metricTransformers: defaultMetricTransformers(nil),
			expected: []metricsExpected{
				{
					name:     "kubernetes_state.pod.status_phase",
					val:      1,
					tags:     []string{"kube_namespace:default", "pod_name:redis", "pod_phase:Running"},
					hostname: "",
				},
			},
		},
		{
			name:   "phase tag for pvc",
			config: &KSMConfig{LabelsMapper: defaultLabelsMapper()},
			metricsToProcess: map[string][]ksmstore.DDMetricsFam{
				"kube_persistentvolumeclaim_status_phase": {
					{
						Type: "*v1.PersistentVolumeClaim",
						Name: "kube_persistentvolumeclaim_status_phase",
						ListMetrics: []ksmstore.DDMetric{
							{
								Labels: ksmstore.LabelsFromMap(map[string]string{"namespace": "default", "persistentvolumeclaim": "pvc", "phase": "Bound"}),
								Val:    1,
							},
						},
					},
				},
			},
			metricsToGet:       []ksmstore.DDMetricsFam{},
			metricTransformers: defaultMetricTransformers(nil),
			expected: []metricsExpected{
				{
					name:     "kubernetes_state.persistentvolumeclaim.status",
					val:      1,
					tags:     []string{"kube_namespace:default", "persistentvolumeclaim:pvc", "phase:Bound"},
					hostname: "",
				},
			},
		},
		{
			name:   "phase tag for ns",
			config: &KSMConfig{LabelsMapper: defaultLabelsMapper()},
			metricsToProcess: map[string][]ksmstore.DDMetricsFam{
				"kube_namespace_status_phase": {
					{
						Type: "*v1.Namespace",
						Name: "kube_namespace_status_phase",
						ListMetrics: []ksmstore.DDMetric{
							{
								Labels: ksmstore.LabelsFromMap(map[string]string{"namespace": "default", "phase": "Active"}),
								Val:    1,
							},
						},
					},
				},
			},
			metricsToGet:       []ksmstore.DDMetricsFam{},
			metricTransformers: defaultMetricTransformers(nil),
			expected: []metricsExpected{
				{
					name:     "kubernetes_state.namespace.count",
					val:      1,
					tags:     []string{"phase:Active"},
					hostname: "",
				},
			},
		},
		{
			name:   "ingress metric",
			config: &KSMConfig{LabelsMapper: defaultLabelsMapper()},
			metricsToProcess: map[string][]ksmstore.DDMetricsFam{
				"kube_pod_status_phase": {
					{
						Type: "*networking.k8s.io/v1.Ingress",
						Name: "kube_ingress_path",
						ListMetrics: []ksmstore.DDMetric{
							{
								Labels: ksmstore.LabelsFromMap(map[string]string{"namespace": "default", "ingress": "ingress", "service_name": "svc", "service_port": "80", "host": "host", "path": "path"}),
								Val:    1,
							},
						},
					},
				},
			},
			metricsToGet:       []ksmstore.DDMetricsFam{},
			metricTransformers: defaultMetricTransformers(nil),
			expected: []metricsExpected{
				{
					name:     "kubernetes_state.ingress.path",
					val:      1,
					tags:     []string{"kube_namespace:default", "kube_ingress:ingress", "kube_service:svc", "kube_service_port:80", "kube_ingress_host:host", "kube_ingress_path:path"},
					hostname: "",
				},
			},
		},
		{
			name:   "networkpolicy spec rule counts",
			config: &KSMConfig{LabelsMapper: defaultLabelsMapper()},
			metricsToProcess: map[string][]ksmstore.DDMetricsFam{
				"kube_networkpolicy_spec_ingress_rules": {
					{
						Type: "*networking.k8s.io/v1.NetworkPolicy",
						Name: "kube_networkpolicy_spec_ingress_rules",
						ListMetrics: []ksmstore.DDMetric{
							{
								Labels: ksmstore.LabelsFromMap(map[string]string{"namespace": "default", "networkpolicy": "deny-all"}),
								Val:    2,
							},
						},
					},
				},
				"kube_networkpolicy_spec_egress_rules": {
					{
						Type: "*networking.k8s.io/v1.NetworkPolicy",
						Name: "kube_networkpolicy_spec_egress_rules",
						ListMetrics: []ksmstore.DDMetric{
							{
								Labels: ksmstore.LabelsFromMap(map[string]string{"namespace": "kube-system", "networkpolicy": "allow-dns"}),
								Val:    1,
							},
						},
					},
				},
			},
			metricsToGet:       []ksmstore.DDMetricsFam{},
			metricTransformers: defaultMetricTransformers(nil),
			expected: []metricsExpected{
				{
					name:     "kubernetes_state.networkpolicy.spec_ingress_rules",
					val:      2,
					tags:     []string{"kube_namespace:default", "kube_networkpolicy:deny-all"},
					hostname: "",
				},
				{
					name:     "kubernetes_state.networkpolicy.spec_egress_rules",
					val:      1,
					tags:     []string{"kube_namespace:kube-system", "kube_networkpolicy:allow-dns"},
					hostname: "",
				},
			},
		},
		{
			name:   "networkpolicy metrics with label joins",
			config: &KSMConfig{LabelsMapper: defaultLabelsMapper(), LabelJoins: defaultLabelJoins()},
			metricsToProcess: map[string][]ksmstore.DDMetricsFam{
				"kube_networkpolicy_spec_ingress_rules": {
					{
						Type: "*networking.k8s.io/v1.NetworkPolicy",
						Name: "kube_networkpolicy_spec_ingress_rules",
						ListMetrics: []ksmstore.DDMetric{
							{
								Labels: ksmstore.LabelsFromMap(map[string]string{"namespace": "default", "networkpolicy": "web"}),
								Val:    1,
							},
						},
					},
				},
			},
			metricsToGet: []ksmstore.DDMetricsFam{
				{
					Name:        "kube_networkpolicy_labels",
					ListMetrics: []ksmstore.DDMetric{{Labels: ksmstore.LabelsFromMap(map[string]string{"namespace": "default", "networkpolicy": "web", "label_tags_datadoghq_com_env": "staging", "label_tags_datadoghq_com_service": "webapp", "label_tags_datadoghq_com_version": "v2"})}},
				},
			},
			metricTransformers: defaultMetricTransformers(nil),
			expected: []metricsExpected{
				{
					name:     "kubernetes_state.networkpolicy.spec_ingress_rules",
					val:      1,
					tags:     []string{"kube_namespace:default", "kube_networkpolicy:web", "env:staging", "service:webapp", "version:v2"},
					hostname: "",
				},
			},
		},
		{
			name:   "node nvidia gpu capacity",
			config: &KSMConfig{LabelsMapper: defaultLabelsMapper(), LabelJoins: defaultLabelJoins()},
			metricsToProcess: map[string][]ksmstore.DDMetricsFam{
				"kube_node_status_capacity": {
					{
						Type: "*v1.Node",
						Name: "kube_node_status_capacity",
						ListMetrics: []ksmstore.DDMetric{
							{
								Labels: ksmstore.LabelsFromMap(map[string]string{"node": "nodename", "resource": "nvidia_com_gpu", "unit": "integer"}),
								Val:    4,
							},
						},
					},
				},
			},
			metricsToGet: []ksmstore.DDMetricsFam{
				{
					Name:        "kube_node_info",
					ListMetrics: []ksmstore.DDMetric{{Labels: ksmstore.LabelsFromMap(map[string]string{"node": "nodename", "container_runtime_version": "docker://19.3.15", "kernel_version": "5.4.109+", "kubelet_version": "v1.18.20-gke.901", "os_image": "Container-Optimized OS from Google"})}},
				},
			},
			metricTransformers: defaultMetricTransformers(nil),
			expected: []metricsExpected{
				{
					name:     "kubernetes_state.node.gpu_capacity",
					val:      4,
					tags:     []string{"node:nodename", "resource:nvidia_com_gpu", "unit:integer", "container_runtime_version:docker://19.3.15", "kernel_version:5.4.109+", "kubelet_version:v1.18.20-gke.901", "os_image:Container-Optimized OS from Google"},
					hostname: "nodename",
				},
				{
					name: "kubernetes_state.node.gpu_capacity.total",
					val:  4,
					tags: []string{},
				},
			},
		},
		{
			name:   "node amd gpu capacity",
			config: &KSMConfig{LabelsMapper: defaultLabelsMapper(), LabelJoins: defaultLabelJoins()},
			metricsToProcess: map[string][]ksmstore.DDMetricsFam{
				"kube_node_status_capacity": {
					{
						Type: "*v1.Node",
						Name: "kube_node_status_capacity",
						ListMetrics: []ksmstore.DDMetric{
							{
								Labels: ksmstore.LabelsFromMap(map[string]string{"node": "nodename", "resource": "amd_com_gpu", "unit": "integer"}),
								Val:    4,
							},
						},
					},
				},
			},
			metricsToGet: []ksmstore.DDMetricsFam{
				{
					Name:        "kube_node_info",
					ListMetrics: []ksmstore.DDMetric{{Labels: ksmstore.LabelsFromMap(map[string]string{"node": "nodename", "container_runtime_version": "docker://19.3.15", "kernel_version": "5.4.109+", "kubelet_version": "v1.18.20-gke.901", "os_image": "Container-Optimized OS from Google"})}},
				},
			},
			metricTransformers: defaultMetricTransformers(nil),
			expected: []metricsExpected{
				{
					name:     "kubernetes_state.node.gpu_capacity",
					val:      4,
					tags:     []string{"node:nodename", "resource:amd_com_gpu", "unit:integer", "container_runtime_version:docker://19.3.15", "kernel_version:5.4.109+", "kubelet_version:v1.18.20-gke.901", "os_image:Container-Optimized OS from Google"},
					hostname: "nodename",
				},
				{
					name: "kubernetes_state.node.gpu_capacity.total",
					val:  4,
					tags: []string{},
				},
			},
		},
		{
			name:   "node intel gpu capacity",
			config: &KSMConfig{LabelsMapper: defaultLabelsMapper(), LabelJoins: defaultLabelJoins()},
			metricsToProcess: map[string][]ksmstore.DDMetricsFam{
				"kube_node_status_capacity": {
					{
						Type: "*v1.Node",
						Name: "kube_node_status_capacity",
						ListMetrics: []ksmstore.DDMetric{
							{
								Labels: ksmstore.LabelsFromMap(map[string]string{"node": "nodename", "resource": "gpu_intel_com_i915", "unit": "integer"}),
								Val:    4,
							},
						},
					},
				},
			},
			metricsToGet: []ksmstore.DDMetricsFam{
				{
					Name:        "kube_node_info",
					ListMetrics: []ksmstore.DDMetric{{Labels: ksmstore.LabelsFromMap(map[string]string{"node": "nodename", "container_runtime_version": "docker://19.3.15", "kernel_version": "5.4.109+", "kubelet_version": "v1.18.20-gke.901", "os_image": "Container-Optimized OS from Google"})}},
				},
			},
			metricTransformers: defaultMetricTransformers(nil),
			expected: []metricsExpected{
				{
					name:     "kubernetes_state.node.gpu_capacity",
					val:      4,
					tags:     []string{"node:nodename", "resource:gpu_intel_com_i915", "unit:integer", "container_runtime_version:docker://19.3.15", "kernel_version:5.4.109+", "kubelet_version:v1.18.20-gke.901", "os_image:Container-Optimized OS from Google"},
					hostname: "nodename",
				},
				{
					name: "kubernetes_state.node.gpu_capacity.total",
					val:  4,
					tags: []string{},
				},
			},
		},
		{
			name:   "node nvidia mig capacity",
			config: &KSMConfig{LabelsMapper: defaultLabelsMapper(), LabelJoins: defaultLabelJoins()},
			metricsToProcess: map[string][]ksmstore.DDMetricsFam{
				"kube_node_status_capacity": {
					{
						Type: "*v1.Node",
						Name: "kube_node_status_capacity",
						ListMetrics: []ksmstore.DDMetric{
							{
								Labels: ksmstore.LabelsFromMap(map[string]string{"node": "nodename", "resource": "nvidia_com_mig_2c_4g_20gb", "unit": "integer"}),
								Val:    4,
							},
						},
					},
				},
			},
			metricsToGet: []ksmstore.DDMetricsFam{
				{
					Name:        "kube_node_info",
					ListMetrics: []ksmstore.DDMetric{{Labels: ksmstore.LabelsFromMap(map[string]string{"node": "nodename", "container_runtime_version": "docker://19.3.15", "kernel_version": "5.4.109+", "kubelet_version": "v1.18.20-gke.901", "os_image": "Container-Optimized OS from Google"})}},
				},
			},
			metricTransformers: defaultMetricTransformers(nil),
			expected: []metricsExpected{
				{
					name:     "kubernetes_state.node.gpu_capacity",
					val:      4,
					tags:     []string{"node:nodename", "resource:nvidia_com_mig_2c_4g_20gb", "unit:integer", "container_runtime_version:docker://19.3.15", "kernel_version:5.4.109+", "kubelet_version:v1.18.20-gke.901", "os_image:Container-Optimized OS from Google", "mig_profile:2c-4g-20gb"},
					hostname: "nodename",
				},
				{
					name: "kubernetes_state.node.gpu_capacity.total",
					val:  4,
					tags: []string{},
				},
			},
		},
		{
			// The transformer must be keyed on the exact KSM family name
			// (kube_pod_init_container_status_*), or the family is dropped as unknown.
			name:   "init container waiting and terminated reasons",
			config: &KSMConfig{LabelsMapper: defaultLabelsMapper()},
			metricsToProcess: map[string][]ksmstore.DDMetricsFam{
				"kube_pod_init_container_status_waiting_reason": {
					{
						Type: "*v1.Pod",
						Name: "kube_pod_init_container_status_waiting_reason",
						ListMetrics: []ksmstore.DDMetric{
							{
								Labels: map[string]string{"container": "init-db", "namespace": "default", "pod": "web-0", "reason": "CrashLoopBackOff"},
								Val:    1,
							},
						},
					},
				},
				"kube_pod_init_container_status_terminated_reason": {
					{
						Type: "*v1.Pod",
						Name: "kube_pod_init_container_status_terminated_reason",
						ListMetrics: []ksmstore.DDMetric{
							{
								Labels: map[string]string{"container": "init-db", "namespace": "default", "pod": "web-0", "reason": "OOMKilled"},
								Val:    1,
							},
						},
					},
				},
			},
			metricsToGet:       []ksmstore.DDMetricsFam{},
			metricTransformers: defaultMetricTransformers(nil),
			expected: []metricsExpected{
				{
					name: "kubernetes_state.initcontainer.status_report.count.waiting",
					val:  1,
					tags: []string{"kube_container_name:init-db", "kube_namespace:default", "pod_name:web-0", "reason:CrashLoopBackOff"},
				},
				{
					name: "kubernetes_state.initcontainer.status_report.count.terminated",
					val:  1,
					tags: []string{"kube_container_name:init-db", "kube_namespace:default", "pod_name:web-0", "reason:OOMKilled"},
				},
			},
		},
		{
			name:   "customresource info metric",
			config: &KSMConfig{LabelsMapper: defaultLabelsMapper()},
			metricsToProcess: map[string][]ksmstore.DDMetricsFam{
				"kube_customresource_metric_info": {
					{
						Type: "info",
						Name: "kube_customresource_metric_info",
						ListMetrics: []ksmstore.DDMetric{
							{
								Labels: ksmstore.LabelsFromMap(map[string]string{
									"namespace": "default",
									"name":      "example1",
									"attribute": "value",
								}),
								Val: 1,
							},
						},
					},
				},
			},
			metricsToGet:       []ksmstore.DDMetricsFam{},
			metricTransformers: defaultMetricTransformers(nil),
			expected: []metricsExpected{
				{
					name: "kubernetes_state_customresource.metric_info",
					val:  1,
					tags: []string{
						"kube_namespace:default",
						"name:example1",
						"attribute:value",
					},
					hostname: "",
				},
			},
		},
	}
	for _, test := range tests {
		fakeTagger := taggerfxmock.SetupFakeTagger(t)
		kubeStateMetricsCheck := newKSMCheck(core.NewCheckBase(CheckName), test.config, fakeTagger, nil)
		mocked := mocksender.NewMockSender(t, kubeStateMetricsCheck.ID())
		mocked.SetupAcceptAll()

		if _, ok := test.metricsToProcess["kube_customresource_metric_info"]; ok {
			kubeStateMetricsCheck.metricNamesMapper["kube_customresource_metric_info"] = "customresource.metric_info"
		}

		kubeStateMetricsCheck.metricTransformers = test.metricTransformers
		kubeStateMetricsCheck.processLabelJoins()
		labelJoiner := newLabelJoiner(test.config.labelJoins)
		for _, metricFam := range test.metricsToGet {
			labelJoiner.insertFamily(metricFam)
		}
		kubeStateMetricsCheck.processMetrics(mocked, test.metricsToProcess, labelJoiner, time.Now())
		t.Run(test.name, func(t *testing.T) {
			for _, expectMetric := range test.expected {
				mocked.AssertMetric(t, "Gauge", expectMetric.name, expectMetric.val, expectMetric.hostname, expectMetric.tags)
			}
			if len(test.expected) == 0 {
				mocked.AssertNotCalled(t, "Gauge")
			} else {
				mocked.AssertNumberOfCalls(t, "Gauge", len(test.expected))
			}
		})
	}
}

func TestProcessTelemetry(t *testing.T) {
	tests := []struct {
		name     string
		config   *KSMConfig
		metrics  map[string][]ksmstore.DDMetricsFam
		expected telemetryCache
	}{
		{
			name:   "pod metrics",
			config: &KSMConfig{LabelsMapper: defaultLabelsMapper(), Telemetry: true},
			metrics: map[string][]ksmstore.DDMetricsFam{
				"kube_pod_container_status_running": {
					{
						Type: "*v1.Pod",
						Name: "kube_pod_container_status_running",
						ListMetrics: []ksmstore.DDMetric{
							{
								Labels: ksmstore.LabelsFromMap(map[string]string{"container": "kube-state-metrics", "namespace": "default", "pod": "kube-state-metrics-b7fbc487d-4phhj", "uid": "bec19172-8abf-11ea-8546-42010a80022c"}),
								Val:    1,
							},
						},
					},
					{
						Type: "*v1.Pod",
						Name: "kube_pod_container_status_running",
						ListMetrics: []ksmstore.DDMetric{
							{
								Labels: ksmstore.LabelsFromMap(map[string]string{"container": "hello", "namespace": "default", "pod": "hello-1509998340-k4f8q"}),
								Val:    0,
							},
							{
								Labels: ksmstore.LabelsFromMap(map[string]string{"container": "hello", "namespace": "default", "pod": "hello-1509998340-csfgb"}),
								Val:    0,
							},
						},
					},
				},
			},
			expected: telemetryCache{
				totalCount:             3,
				unknownMetricsCount:    0,
				metricsCountByResource: map[string]int{"pod": 3},
			},
		},
		{
			name:   "deployment metric",
			config: &KSMConfig{LabelsMapper: defaultLabelsMapper(), Telemetry: true},
			metrics: map[string][]ksmstore.DDMetricsFam{
				"kube_deployment_status_replicas": {
					{
						Type: "*v1.Deployment",
						Name: "kube_deployment_status_replicas",
						ListMetrics: []ksmstore.DDMetric{
							{
								Labels: ksmstore.LabelsFromMap(map[string]string{"namespace": "default", "deployment": "redis"}),
								Val:    1,
							},
						},
					},
				},
			},
			expected: telemetryCache{
				totalCount:             1,
				unknownMetricsCount:    0,
				metricsCountByResource: map[string]int{"deployment": 1},
			},
		},
		{
			name:   "telemetry disabled",
			config: &KSMConfig{LabelsMapper: defaultLabelsMapper()},
			metrics: map[string][]ksmstore.DDMetricsFam{
				"kube_deployment_status_replicas": {
					{
						Type: "*v1.Deployment",
						Name: "kube_deployment_status_replicas",
						ListMetrics: []ksmstore.DDMetric{
							{
								Labels: ksmstore.LabelsFromMap(map[string]string{"namespace": "default", "deployment": "redis"}),
								Val:    1,
							},
						},
					},
				},
			},
			expected: telemetryCache{
				totalCount:             0,
				unknownMetricsCount:    0,
				metricsCountByResource: map[string]int{},
			},
		},
		{
			name:   "unknown metric",
			config: &KSMConfig{LabelsMapper: defaultLabelsMapper(), Telemetry: true},
			metrics: map[string][]ksmstore.DDMetricsFam{
				"kube_unknown_metric": {
					{
						Type: "*v1.Deployment",
						Name: "kube_unknown_metric",
						ListMetrics: []ksmstore.DDMetric{
							{
								Labels: ksmstore.LabelsFromMap(map[string]string{"foo": "bar"}),
								Val:    1,
							},
						},
					},
				},
			},
			expected: telemetryCache{
				totalCount:             0,
				unknownMetricsCount:    1,
				metricsCountByResource: map[string]int{},
			},
		},
		{
			name:   "customresource metric is not treated as a metadata metric",
			config: &KSMConfig{LabelsMapper: defaultLabelsMapper(), Telemetry: true},
			metrics: map[string][]ksmstore.DDMetricsFam{
				"kube_customresource_foo_info": {
					{
						Type: "*v1.DatadogAgent",
						Name: "kube_customresource_foo_info",
						ListMetrics: []ksmstore.DDMetric{
							{
								Labels: ksmstore.LabelsFromMap(map[string]string{"foo": "bar"}),
								Val:    1,
							},
						},
					},
				},
			},
			expected: telemetryCache{
				totalCount:             0,
				unknownMetricsCount:    1,
				metricsCountByResource: map[string]int{},
			},
		},
		{
			name:   "pod, deployment and unknown metrics",
			config: &KSMConfig{LabelsMapper: defaultLabelsMapper(), Telemetry: true},
			metrics: map[string][]ksmstore.DDMetricsFam{
				"kube_pod_container_status_running": {
					{
						Type: "*v1.Pod",
						Name: "kube_pod_container_status_running",
						ListMetrics: []ksmstore.DDMetric{
							{
								Labels: ksmstore.LabelsFromMap(map[string]string{"container": "kube-state-metrics", "namespace": "default", "pod": "kube-state-metrics-b7fbc487d-4phhj", "uid": "bec19172-8abf-11ea-8546-42010a80022c"}),
								Val:    1,
							},
						},
					},
					{
						Type: "*v1.Pod",
						Name: "kube_pod_container_status_running",
						ListMetrics: []ksmstore.DDMetric{
							{
								Labels: ksmstore.LabelsFromMap(map[string]string{"container": "hello", "namespace": "default", "pod": "hello-1509998340-k4f8q", "uid": "05e99c5f-8a64-11ea-8546-42010a80022c"}),
								Val:    0,
							},
						},
					},
				},
				"kube_deployment_status_replicas": {
					{
						Type: "*v1.Deployment",
						Name: "kube_deployment_status_replicas",
						ListMetrics: []ksmstore.DDMetric{
							{
								Labels: ksmstore.LabelsFromMap(map[string]string{"namespace": "default", "deployment": "redis"}),
								Val:    1,
							},
						},
					},
				},
				"kube_unknown_metric": {
					{
						Type: "*v1.Deployment",
						Name: "kube_unknown_metric",
						ListMetrics: []ksmstore.DDMetric{
							{
								Labels: ksmstore.LabelsFromMap(map[string]string{"foo": "bar"}),
								Val:    1,
							},
						},
					},
				},
			},
			expected: telemetryCache{
				totalCount:             3,
				unknownMetricsCount:    1,
				metricsCountByResource: map[string]int{"pod": 2, "deployment": 1},
			},
		},
	}
	for _, test := range tests {
		fakeTagger := taggerfxmock.SetupFakeTagger(t)
		kubeStateMetricsSCheck := newKSMCheck(core.NewCheckBase(CheckName), test.config, fakeTagger, nil)
		kubeStateMetricsSCheck.processTelemetry(test.metrics)
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.expected.getTotal(), kubeStateMetricsSCheck.telemetry.getTotal())
			assert.Equal(t, test.expected.getUnknown(), kubeStateMetricsSCheck.telemetry.getUnknown())
			assert.True(t, reflect.DeepEqual(test.expected.getResourcesCount(), kubeStateMetricsSCheck.telemetry.getResourcesCount()))
		})
	}
}

func TestSendTelemetry(t *testing.T) {
	tests := []struct {
		name     string
		config   *KSMConfig
		cache    *telemetryCache
		expected []metricsExpected
	}{
		{
			name:     "telemetry disabled",
			config:   &KSMConfig{},
			cache:    newTelemetryCache(),
			expected: []metricsExpected{},
		},
		{
			name:   "populated cache",
			config: &KSMConfig{Tags: []string{"kube_cluster_name:foo"}, Telemetry: true},
			cache: &telemetryCache{
				totalCount:             5,
				unknownMetricsCount:    1,
				metricsCountByResource: map[string]int{"baz": 2, "bar": 3},
			},
			expected: []metricsExpected{
				{
					name:     "kubernetes_state.telemetry.metrics.count.total",
					val:      5,
					hostname: "",
				},
				{
					name:     "kubernetes_state.telemetry.metrics.count",
					val:      2,
					tags:     []string{"resource_name:baz"},
					hostname: "",
				},
				{
					name:     "kubernetes_state.telemetry.metrics.count",
					val:      3,
					tags:     []string{"resource_name:bar"},
					hostname: "",
				},
				{
					name:     "kubernetes_state.telemetry.unknown_metrics.count",
					val:      1,
					hostname: "",
				},
			},
		},
	}
	for _, test := range tests {
		fakeTagger := taggerfxmock.SetupFakeTagger(t)
		kubeStateMetricsSCheck := newKSMCheck(core.NewCheckBase(CheckName), test.config, fakeTagger, nil)
		mocked := mocksender.NewMockSender(t, kubeStateMetricsSCheck.ID())
		mocked.SetupAcceptAll()

		kubeStateMetricsSCheck.telemetry = test.cache
		kubeStateMetricsSCheck.sendTelemetry(mocked)
		t.Run(test.name, func(t *testing.T) {
			for _, expectMetric := range test.expected {
				mocked.AssertMetric(t, "Gauge", expectMetric.name, expectMetric.val, expectMetric.hostname, expectMetric.tags)
			}

			if len(test.expected) == 0 {
				mocked.AssertNotCalled(t, "Gauge")
			}

			// assert the cache has been reset
			assert.Equal(t, 0, kubeStateMetricsSCheck.telemetry.totalCount)
			assert.Equal(t, 0, kubeStateMetricsSCheck.telemetry.unknownMetricsCount)
			assert.Len(t, kubeStateMetricsSCheck.telemetry.metricsCountByResource, 0)
		})
	}
}

func TestKSMCheck_hostnameAndTags(t *testing.T) {
	type args struct {
		labels          map[string]string
		lMapperOverride map[string]string
		metricsToGet    []ksmstore.DDMetricsFam
		clusterName     string
	}
	tests := []struct {
		name         string
		config       *KSMConfig
		args         args
		wantTags     []string
		wantHostname string
	}{
		{
			name: "join labels, multiple match",
			config: &KSMConfig{
				labelJoins: map[string]*joinsConfig{
					"foo": {
						labelsToMatch: []string{"foo_label", "bar_label"},
						labelsToGet:   map[string]string{"baz_label": "baz_tag"},
					},
				},
			},
			args: args{
				labels: map[string]string{"foo_label": "foo_value", "bar_label": "bar_value"},
				metricsToGet: []ksmstore.DDMetricsFam{
					{
						Name:        "foo",
						ListMetrics: []ksmstore.DDMetric{{Labels: ksmstore.LabelsFromMap(map[string]string{"foo_label": "foo_value", "bar_label": "bar_value", "baz_label": "baz_value"})}},
					},
				},
			},
			wantTags:     []string{"foo_label:foo_value", "bar_label:bar_value", "baz_tag:baz_value"},
			wantHostname: "",
		},
		{
			name: "join labels, multiple get",
			config: &KSMConfig{
				labelJoins: map[string]*joinsConfig{
					"foo": {
						labelsToMatch: []string{"foo_label"},
						labelsToGet:   map[string]string{"bar_label": "bar_tag", "baz_label": "baz_tag"},
					},
				},
			},
			args: args{
				labels: map[string]string{"foo_label": "foo_value"},
				metricsToGet: []ksmstore.DDMetricsFam{
					{
						Name:        "foo",
						ListMetrics: []ksmstore.DDMetric{{Labels: ksmstore.LabelsFromMap(map[string]string{"foo_label": "foo_value", "bar_label": "bar_value", "baz_label": "baz_value"})}},
					},
				},
			},
			wantTags:     []string{"foo_label:foo_value", "bar_tag:bar_value", "baz_tag:baz_value"},
			wantHostname: "",
		},
		{
			name: "no label match",
			config: &KSMConfig{
				labelJoins: map[string]*joinsConfig{
					"foo": {
						labelsToMatch: []string{"foo_label"},
						labelsToGet:   map[string]string{"bar_label": "bar_tag"},
					},
				},
			},
			args: args{
				labels: map[string]string{"baz_label": "baz_value"},
				metricsToGet: []ksmstore.DDMetricsFam{
					{
						Name:        "foo",
						ListMetrics: []ksmstore.DDMetric{{Labels: ksmstore.LabelsFromMap(map[string]string{"bar_label": "bar_value", "baz_label": "baz_value"})}},
					},
				},
			},
			wantTags:     []string{"baz_label:baz_value"},
			wantHostname: "",
		},
		{
			name: "no metric name match",
			config: &KSMConfig{
				labelJoins: map[string]*joinsConfig{
					"foo": {
						labelsToMatch: []string{"foo_label"},
						labelsToGet:   map[string]string{"bar_label": "bar_tag"},
					},
				},
			},
			args: args{
				labels: map[string]string{"foo_label": "foo_value"},
				metricsToGet: []ksmstore.DDMetricsFam{
					{
						Name:        "bar",
						ListMetrics: []ksmstore.DDMetric{{Labels: ksmstore.LabelsFromMap(map[string]string{"foo_label": "foo_value", "bar_label": "bar_value"})}},
					},
				},
			},
			wantTags:     []string{"foo_label:foo_value"},
			wantHostname: "",
		},
		{
			name: "join labels, multiple metric match",
			config: &KSMConfig{
				labelJoins: map[string]*joinsConfig{
					"foo": {
						labelsToMatch: []string{"foo_label", "bar_label"},
						labelsToGet:   map[string]string{"baz_label": "baz_tag"},
					},
					"bar": {
						labelsToMatch: []string{"bar_label"},
						labelsToGet:   map[string]string{"baf_label": "baf_tag"},
					},
				},
			},
			args: args{
				labels: map[string]string{"foo_label": "foo_value", "bar_label": "bar_value"},
				metricsToGet: []ksmstore.DDMetricsFam{
					{
						Name:        "foo",
						ListMetrics: []ksmstore.DDMetric{{Labels: ksmstore.LabelsFromMap(map[string]string{"foo_label": "foo_value", "bar_label": "bar_value", "baz_label": "baz_value"})}},
					},
					{
						Name:        "bar",
						ListMetrics: []ksmstore.DDMetric{{Labels: ksmstore.LabelsFromMap(map[string]string{"bar_label": "bar_value", "baf_label": "baf_value"})}},
					},
				},
			},
			wantTags:     []string{"foo_label:foo_value", "bar_label:bar_value", "baz_tag:baz_value", "baf_tag:baf_value"},
			wantHostname: "",
		},
		{
			name: "join all labels",
			config: &KSMConfig{
				labelJoins: map[string]*joinsConfig{
					"foo": {
						labelsToMatch: []string{"foo_label"},
						getAllLabels:  true,
					},
				},
			},
			args: args{
				labels: map[string]string{"foo_label": "foo_value"},
				metricsToGet: []ksmstore.DDMetricsFam{
					{
						Name:        "foo",
						ListMetrics: []ksmstore.DDMetric{{Labels: ksmstore.LabelsFromMap(map[string]string{"foo_label": "foo_value", "bar_label": "bar_value", "baz_label": "baz_value"})}},
					},
				},
			},
			wantTags:     []string{"foo_label:foo_value", "bar_label:bar_value", "baz_label:baz_value"},
			wantHostname: "",
		},
		{
			// instance tags are added in the sender by `initTags`. They do not need to be provided as arguments in sender functions.
			name: "do not add check instance tags",
			config: &KSMConfig{
				Tags: []string{"instance:tag"},
			},
			args: args{
				labels: map[string]string{"foo_label": "foo_value"},
			},
			wantTags:     []string{"foo_label:foo_value"},
			wantHostname: "",
		},
		{
			name:   "hostname from labels",
			config: &KSMConfig{},
			args: args{
				labels: map[string]string{"foo_label": "foo_value", "node": "foo"},
			},
			wantTags:     []string{"foo_label:foo_value", "node:foo"},
			wantHostname: "foo",
		},
		{
			name: "hostname from label joins",
			config: &KSMConfig{
				labelJoins: map[string]*joinsConfig{
					"foo": {
						labelsToMatch: []string{"foo_label"},
						labelsToGet:   map[string]string{"bar_label": "bar_tag", "node": "node"},
					},
				},
			},
			args: args{
				labels: map[string]string{"foo_label": "foo_value"},
				metricsToGet: []ksmstore.DDMetricsFam{
					{
						Name:        "foo",
						ListMetrics: []ksmstore.DDMetric{{Labels: ksmstore.LabelsFromMap(map[string]string{"foo_label": "foo_value", "node": "foo", "bar_label": "bar_value"})}},
					},
				},
			},
			wantTags:     []string{"foo_label:foo_value", "bar_tag:bar_value", "node:foo"},
			wantHostname: "foo",
		},
		{
			name:   "cluster name appended to hostname",
			config: &KSMConfig{},
			args: args{
				labels:      map[string]string{"foo_label": "foo_value", "node": "foo"},
				clusterName: "bar",
			},
			wantTags:     []string{"foo_label:foo_value", "node:foo"},
			wantHostname: "foo-bar",
		},
		{
			name: "cluster name appended to hostname from label joins",
			config: &KSMConfig{
				labelJoins: map[string]*joinsConfig{
					"foo": {
						labelsToMatch: []string{"foo_label"},
						labelsToGet:   map[string]string{"bar_label": "bar_tag", "node": "node"},
					},
				},
			},
			args: args{
				labels: map[string]string{"foo_label": "foo_value"},
				metricsToGet: []ksmstore.DDMetricsFam{
					{
						Name:        "foo",
						ListMetrics: []ksmstore.DDMetric{{Labels: ksmstore.LabelsFromMap(map[string]string{"foo_label": "foo_value", "node": "foo", "bar_label": "bar_value"})}},
					},
				},
				clusterName: "bar",
			},
			wantTags:     []string{"foo_label:foo_value", "bar_tag:bar_value", "node:foo"},
			wantHostname: "foo-bar",
		},
		{
			name: "created_by_kind/created_by_name",
			config: &KSMConfig{
				labelJoins: map[string]*joinsConfig{
					"foo": {
						labelsToMatch: []string{"foo_label"},
						labelsToGet:   map[string]string{"created_by_kind": "created_by_kind", "created_by_name": "created_by_name"},
					},
				},
			},
			args: args{
				labels: map[string]string{"foo_label": "foo_value"},
				metricsToGet: []ksmstore.DDMetricsFam{
					{
						Name:        "foo",
						ListMetrics: []ksmstore.DDMetric{{Labels: ksmstore.LabelsFromMap(map[string]string{"foo_label": "foo_value", "created_by_kind": "DaemonSet", "created_by_name": "foo_name"})}},
					},
				},
			},
			wantTags:     []string{"foo_label:foo_value", "kube_daemon_set:foo_name"},
			wantHostname: "",
		},
		{
			name: "owner_kind/owner_name",
			config: &KSMConfig{
				labelJoins: map[string]*joinsConfig{
					"foo": {
						labelsToMatch: []string{"foo_label"},
						labelsToGet:   map[string]string{"owner_kind": "owner_kind", "owner_name": "owner_name"},
					},
				},
			},
			args: args{
				labels: map[string]string{"foo_label": "foo_value"},
				metricsToGet: []ksmstore.DDMetricsFam{
					{
						Name:        "foo",
						ListMetrics: []ksmstore.DDMetric{{Labels: ksmstore.LabelsFromMap(map[string]string{"foo_label": "foo_value", "owner_kind": "DaemonSet", "owner_name": "foo_name"})}},
					},
				},
			},
			wantTags:     []string{"foo_label:foo_value", "kube_daemon_set:foo_name"},
			wantHostname: "",
		},
		{
			name:   "labels mapper override",
			config: &KSMConfig{},
			args: args{
				labels:          map[string]string{"foo_label": "foo_value"},
				metricsToGet:    []ksmstore.DDMetricsFam{},
				lMapperOverride: map[string]string{"foo_label": "new_foo_label"},
			},
			wantTags:     []string{"new_foo_label:foo_value"},
			wantHostname: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeTagger := taggerfxmock.SetupFakeTagger(t)
			kubeStateMetricsSCheck := newKSMCheck(core.NewCheckBase(CheckName), tt.config, fakeTagger, nil)
			kubeStateMetricsSCheck.clusterNameRFC1123 = tt.args.clusterName
			labelJoiner := newLabelJoiner(tt.config.labelJoins)
			for _, metricFam := range tt.args.metricsToGet {
				labelJoiner.insertFamily(metricFam)
			}

			hostname, tags := kubeStateMetricsSCheck.hostnameAndTags("", ksmstore.LabelsFromMap(tt.args.labels), labelJoiner, tt.args.lMapperOverride)
			assert.ElementsMatch(t, tt.wantTags, tags)
			assert.Equal(t, tt.wantHostname, hostname)
		})
	}
}

func TestKSMCheck_hostnameAndTagsArgoRollout(t *testing.T) {
	tests := []struct {
		name                      string
		ownerKind                 string
		ownerName                 string
		argoRolloutLabel          string
		namespaceArgoRolloutLabel string
		labelsAsTags              map[string]map[string]string
		expectedTags              []string
	}{
		{
			name:             "Argo Rollout pod",
			ownerKind:        kubernetes.ReplicaSetKind,
			ownerName:        "my-rollout-7f59c78c9b",
			argoRolloutLabel: "7f59c78c9b",
			expectedTags: []string{
				"kube_namespace:default",
				"pod_name:my-rollout-7f59c78c9b-abcde",
				"kube_replica_set:my-rollout-7f59c78c9b",
				"kube_deployment:my-rollout",
				"kube_argo_rollout:my-rollout",
			},
		},
		{
			name:             "Argo Rollout pod with rollouts-pod-template-hash in labels as tags",
			ownerKind:        kubernetes.ReplicaSetKind,
			ownerName:        "my-rollout-7f59c78c9b",
			argoRolloutLabel: "7f59c78c9b",
			labelsAsTags:     map[string]map[string]string{"pod": {"rollouts-pod-template-hash": "rollouts-pod-template-hash"}},
			expectedTags: []string{
				"kube_namespace:default",
				"pod_name:my-rollout-7f59c78c9b-abcde",
				"kube_replica_set:my-rollout-7f59c78c9b",
				"kube_deployment:my-rollout",
				"kube_argo_rollout:my-rollout",
				"rollouts-pod-template-hash:7f59c78c9b",
			},
		},
		{
			name:             "Argo Rollout pod with renamed rollouts-pod-template-hash tag",
			ownerKind:        kubernetes.ReplicaSetKind,
			ownerName:        "my-rollout-7f59c78c9b",
			argoRolloutLabel: "7f59c78c9b",
			labelsAsTags:     map[string]map[string]string{"pod": {"rollouts-pod-template-hash": "rollout_hash"}},
			expectedTags: []string{
				"kube_namespace:default",
				"pod_name:my-rollout-7f59c78c9b-abcde",
				"kube_replica_set:my-rollout-7f59c78c9b",
				"kube_deployment:my-rollout",
				"kube_argo_rollout:my-rollout",
				"rollout_hash:7f59c78c9b",
			},
		},
		{
			name:      "Deployment pod",
			ownerKind: kubernetes.ReplicaSetKind,
			ownerName: "my-deployment-7f59c78c9b",
			expectedTags: []string{
				"kube_namespace:default",
				"pod_name:my-rollout-7f59c78c9b-abcde",
				"kube_replica_set:my-deployment-7f59c78c9b",
				"kube_deployment:my-deployment",
			},
		},
		{
			name:                      "Deployment pod in a namespace with rollouts-pod-template-hash in labels as tags",
			ownerKind:                 kubernetes.ReplicaSetKind,
			ownerName:                 "my-deployment-7f59c78c9b",
			namespaceArgoRolloutLabel: "7f59c78c9b",
			labelsAsTags:              map[string]map[string]string{"namespace": {"rollouts-pod-template-hash": "rollout_hash"}},
			expectedTags: []string{
				"kube_namespace:default",
				"pod_name:my-rollout-7f59c78c9b-abcde",
				"kube_replica_set:my-deployment-7f59c78c9b",
				"kube_deployment:my-deployment",
				"rollout_hash:7f59c78c9b",
			},
		},
		{
			name:             "non-ReplicaSet Argo-labeled pod",
			ownerKind:        kubernetes.DaemonSetKind,
			ownerName:        "my-daemonset",
			argoRolloutLabel: "7f59c78c9b",
			expectedTags: []string{
				"kube_namespace:default",
				"pod_name:my-rollout-7f59c78c9b-abcde",
				"kube_daemon_set:my-daemonset",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			const (
				namespace = "default"
				podName   = "my-rollout-7f59c78c9b-abcde"
			)

			config := &KSMConfig{
				LabelsMapper: defaultLabelsMapper(),
				LabelJoins:   defaultLabelJoins(),
				LabelsAsTags: tt.labelsAsTags,
			}
			fakeTagger := taggerfxmock.SetupFakeTagger(t)
			check := newKSMCheck(core.NewCheckBase(CheckName), config, fakeTagger, nil)
			check.processLabelJoins()
			check.processLabelsAsTags()

			labelJoiner := newLabelJoiner(config.labelJoins)
			labelJoiner.insertFamily(ksmstore.DDMetricsFam{
				Name: "kube_pod_labels",
				ListMetrics: []ksmstore.DDMetric{{Labels: ksmstore.LabelsFromMap(map[string]string{
					namespaceKey:         namespace,
					"pod":                podName,
					argoRolloutLabelName: tt.argoRolloutLabel,
				})}},
			})
			labelJoiner.insertFamily(ksmstore.DDMetricsFam{
				Name: "kube_pod_info",
				ListMetrics: []ksmstore.DDMetric{{Labels: ksmstore.LabelsFromMap(map[string]string{
					namespaceKey:     namespace,
					"pod":            podName,
					createdByKindKey: tt.ownerKind,
					createdByNameKey: tt.ownerName,
				})}},
			})
			if tt.namespaceArgoRolloutLabel != "" {
				labelJoiner.insertFamily(ksmstore.DDMetricsFam{
					Name: "kube_namespace_labels",
					ListMetrics: []ksmstore.DDMetric{{Labels: ksmstore.LabelsFromMap(map[string]string{
						namespaceKey:         namespace,
						argoRolloutLabelName: tt.namespaceArgoRolloutLabel,
					})}},
				})
			}

			_, actualTags := check.hostnameAndTags("kube_pod_status_ready", ksmstore.LabelsFromMap(map[string]string{
				namespaceKey: namespace,
				"pod":        podName,
			}), labelJoiner, nil)

			assert.ElementsMatch(t, tt.expectedTags, actualTags)
		})
	}
}

func TestKSMCheck_processLabelsAsTags(t *testing.T) {
	tests := []struct {
		name           string
		config         *KSMConfig
		expectedJoins  map[string]*joinsConfig
		expectedMapper map[string]string
	}{
		{
			name: "Initially empty",
			config: &KSMConfig{
				labelJoins:   map[string]*joinsConfig{},
				LabelsMapper: map[string]string{},
				LabelsAsTags: map[string]map[string]string{
					"pod": {"my_pod_label": "my_pod_tag"},
				},
			},
			expectedJoins: map[string]*joinsConfig{
				"kube_pod_labels": {
					labelsToMatch: []string{"pod", "namespace"},
					labelsToGet:   map[string]string{"label_my_pod_label": "my_pod_tag"},
				},
			},
		},
		{
			name: "Already initialized",
			config: &KSMConfig{
				labelJoins: map[string]*joinsConfig{
					"kube_pod_labels": {
						labelsToMatch: []string{"pod", "namespace"},
						labelsToGet:   map[string]string{"standard_pod_label": "standard_pod_tag"},
					},
				},
				LabelsAsTags: map[string]map[string]string{
					"pod":  {"my_pod_label": "my_pod_tag"},
					"node": {"my_node_label": "my_node_tag"},
				},
			},
			expectedJoins: map[string]*joinsConfig{
				"kube_pod_labels": {
					labelsToMatch: []string{"pod", "namespace"},
					labelsToGet:   map[string]string{"standard_pod_label": "standard_pod_tag", "label_my_pod_label": "my_pod_tag"},
				},
				"kube_node_labels": {
					labelsToMatch: []string{"node"},
					labelsToGet:   map[string]string{"label_my_node_label": "my_node_tag"},
				},
			},
		},
		{
			name: "With labels in CamelCase",
			// KSM converts labels to snake case.
			config: &KSMConfig{
				labelJoins:   map[string]*joinsConfig{},
				LabelsMapper: map[string]string{},
				LabelsAsTags: map[string]map[string]string{
					"pod": {"my_podLabel": "my_pod_tag"}, // CamelCase
				},
			},
			expectedJoins: map[string]*joinsConfig{
				"kube_pod_labels": {
					labelsToMatch: []string{"pod", "namespace"},
					labelsToGet:   map[string]string{"label_my_pod_label": "my_pod_tag"}, // snake_case
				},
			},
		},
		{
			name: "With wildcard template",
			config: &KSMConfig{
				labelJoins:   map[string]*joinsConfig{},
				LabelsMapper: map[string]string{},
				LabelsAsTags: map[string]map[string]string{
					"pod": {"*": "%%label%%"},
				},
			},
			expectedJoins: map[string]*joinsConfig{
				"kube_pod_labels": {
					labelsToMatch:    []string{"pod", "namespace"},
					labelsToGet:      map[string]string{},
					getAllLabels:     true,
					wildcardTemplate: "%%label%%",
				},
			},
		},
		{
			name: "With wildcard template prefix",
			config: &KSMConfig{
				labelJoins:   map[string]*joinsConfig{},
				LabelsMapper: map[string]string{},
				LabelsAsTags: map[string]map[string]string{
					"pod": {"*": "prefix_%%label%%",
						"special.label/test": "special",
					},
				},
			},
			expectedJoins: map[string]*joinsConfig{
				"kube_pod_labels": {
					labelsToMatch:    []string{"pod", "namespace"},
					labelsToGet:      map[string]string{"label_special_label_test": "special"},
					getAllLabels:     true,
					wildcardTemplate: "prefix_%%label%%",
				},
			},
		},
		{
			name: "Mixed wildcard and non-wildcard templates",
			config: &KSMConfig{
				labelJoins:   map[string]*joinsConfig{},
				LabelsMapper: map[string]string{},
				LabelsAsTags: map[string]map[string]string{
					"pod":  {"*": "test_%%label%%"},
					"node": {"special.label/test": "special"},
				},
			},
			expectedJoins: map[string]*joinsConfig{
				"kube_pod_labels": {
					labelsToMatch:    []string{"pod", "namespace"},
					labelsToGet:      map[string]string{},
					getAllLabels:     true,
					wildcardTemplate: "test_%%label%%",
				},
				"kube_node_labels": {
					labelsToMatch: []string{"node"},
					labelsToGet:   map[string]string{"label_special_label_test": "special"},
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			k := &KSMCheck{instance: tt.config}
			k.processLabelsAsTags()
			assert.Equal(t, tt.expectedJoins, k.instance.labelJoins)
		})
	}
}

func TestKSMCheck_processAnnotationsAsTags(t *testing.T) {
	tests := []struct {
		name           string
		config         *KSMConfig
		expectedJoins  map[string]*joinsConfig
		expectedMapper map[string]string
	}{
		{
			name: "With labels in CamelCase",
			// KSM converts labels that contains annotations to snake case.
			config: &KSMConfig{
				labelJoins:   map[string]*joinsConfig{},
				LabelsMapper: map[string]string{},
				AnnotationsAsTags: map[string]map[string]string{
					"pod": {"my_podAnnotation": "my_pod_annotation"}, // CamelCase
				},
			},
			expectedJoins: map[string]*joinsConfig{
				"kube_pod_annotations": {
					labelsToMatch: []string{"pod", "namespace"},
					labelsToGet:   map[string]string{"annotation_my_pod_annotation": "my_pod_annotation"}, // snake_case
				},
			},
		},
		{
			name: "With wildcard template",
			config: &KSMConfig{
				labelJoins:   map[string]*joinsConfig{},
				LabelsMapper: map[string]string{},
				AnnotationsAsTags: map[string]map[string]string{
					"pod": {"*": "%%annotation%%"},
				},
			},
			expectedJoins: map[string]*joinsConfig{
				"kube_pod_annotations": {
					labelsToMatch:    []string{"pod", "namespace"},
					labelsToGet:      map[string]string{},
					getAllLabels:     true,
					wildcardTemplate: "%%annotation%%",
				},
			},
		},
		{
			// Regression test: a wildcard on the "namespace" kind must not
			// duplicate the "namespace" entry in labelsToMatch, or insertMetric panics
			// (`makeslice: cap out of range`) on any un-annotated namespace.
			name: "With wildcard template on namespace kind",
			config: &KSMConfig{
				labelJoins:   map[string]*joinsConfig{},
				LabelsMapper: map[string]string{},
				AnnotationsAsTags: map[string]map[string]string{
					"namespace": {"*": "%%annotation%%"},
				},
			},
			expectedJoins: map[string]*joinsConfig{
				"kube_namespace_annotations": {
					labelsToMatch:    []string{"namespace"},
					labelsToGet:      map[string]string{},
					getAllLabels:     true,
					wildcardTemplate: "%%annotation%%",
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			k := &KSMCheck{instance: tt.config}
			k.processAnnotationsAsTags()
			assert.Equal(t, tt.expectedJoins, k.instance.labelJoins)
		})
	}
}

func TestKSMCheck_mergeLabelsMapper(t *testing.T) {
	tests := []struct {
		name     string
		config   *KSMConfig
		extra    map[string]string
		expected map[string]string
	}{
		{
			name:     "collision",
			config:   &KSMConfig{LabelsMapper: map[string]string{"foo": "bar", "baz": "baf"}},
			extra:    map[string]string{"foo": "tar", "tar": "foo"},
			expected: map[string]string{"foo": "bar", "baz": "baf", "tar": "foo"},
		},
		{
			name:     "no collision",
			config:   &KSMConfig{LabelsMapper: map[string]string{"foo": "bar", "baz": "baf"}},
			extra:    map[string]string{"tar": "foo"},
			expected: map[string]string{"foo": "bar", "baz": "baf", "tar": "foo"},
		},
		{
			name:     "empty LabelsMapper",
			config:   &KSMConfig{LabelsMapper: map[string]string{}},
			extra:    map[string]string{"tar": "foo"},
			expected: map[string]string{"tar": "foo"},
		},
		{
			name:     "empty extra",
			config:   &KSMConfig{LabelsMapper: map[string]string{"tar": "foo"}},
			extra:    map[string]string{},
			expected: map[string]string{"tar": "foo"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			k := &KSMCheck{instance: tt.config}
			k.mergeLabelsMapper(tt.extra)
			assert.True(t, reflect.DeepEqual(tt.expected, k.instance.LabelsMapper))
		})
	}
}

func TestKSMCheck_ensureArgoRolloutLabelJoin(t *testing.T) {
	tests := []struct {
		name     string
		config   *KSMConfig
		expected []string
	}{
		{
			name:     "no kube_pod_labels join configured",
			config:   &KSMConfig{LabelJoins: map[string]*JoinsConfigWithoutLabelsMapping{}},
			expected: nil,
		},
		{
			name: "user-defined kube_pod_labels join missing the argo label",
			config: &KSMConfig{LabelJoins: map[string]*JoinsConfigWithoutLabelsMapping{
				"kube_pod_labels": {LabelsToGet: []string{"label_team"}},
			}},
			expected: []string{"label_team", argoRolloutLabelName},
		},
		{
			name: "user-defined kube_pod_labels join already has the argo label",
			config: &KSMConfig{LabelJoins: map[string]*JoinsConfigWithoutLabelsMapping{
				"kube_pod_labels": {LabelsToGet: []string{argoRolloutLabelName}},
			}},
			expected: []string{argoRolloutLabelName},
		},
		{
			name: "user-defined kube_pod_labels join uses get_all_labels",
			config: &KSMConfig{LabelJoins: map[string]*JoinsConfigWithoutLabelsMapping{
				"kube_pod_labels": {GetAllLabels: true},
			}},
			expected: nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			k := &KSMCheck{instance: tt.config}
			k.ensureArgoRolloutLabelJoin()

			podLabelJoin, found := k.instance.LabelJoins["kube_pod_labels"]
			if !found {
				assert.Nil(t, tt.expected)
				return
			}
			assert.Equal(t, tt.expected, podLabelJoin.LabelsToGet)
		})
	}
}

func TestKSMCheck_ensureArgoRolloutLabelJoinReplicaSets(t *testing.T) {
	k := &KSMCheck{instance: &KSMConfig{LabelJoins: map[string]*JoinsConfigWithoutLabelsMapping{
		"kube_replicaset_labels": {LabelsToGet: []string{"label_team"}},
	}}}
	k.ensureArgoRolloutLabelJoin()

	assert.Equal(t, []string{"label_team", argoRolloutLabelName}, k.instance.LabelJoins["kube_replicaset_labels"].LabelsToGet)
}

func TestKSMCheck_mergeLabelsOrAnnotationAsTags(t *testing.T) {
	tests := []struct {
		name                    string
		conf                    map[string]map[string]string
		extra                   map[string]map[string]string
		shouldTransformResource bool
		isNodeAgent             bool
		expected                map[string]map[string]string
	}{
		{
			name:        "nominal",
			conf:        make(map[string]map[string]string),
			extra:       defaultAnnotationsAsTags(),
			isNodeAgent: false,
			expected:    defaultAnnotationsAsTags(),
		},
		{
			name:        "nil conf",
			conf:        nil,
			extra:       defaultAnnotationsAsTags(),
			isNodeAgent: false,
			expected:    defaultAnnotationsAsTags(),
		},
		{
			name:        "collision",
			conf:        map[string]map[string]string{"pod": {"common_key": "in_val"}},
			extra:       map[string]map[string]string{"pod": {"common_key": "extra_val", "foo": "bar"}},
			isNodeAgent: false,
			expected:    map[string]map[string]string{"pod": {"common_key": "in_val", "foo": "bar"}},
		},
		{
			name:        "no collision",
			conf:        map[string]map[string]string{"pod": {"common_key": "in_val"}},
			extra:       map[string]map[string]string{"deployment": {"common_key": "extra_val", "foo": "bar"}},
			isNodeAgent: false,
			expected:    map[string]map[string]string{"pod": {"common_key": "in_val"}, "deployment": {"common_key": "extra_val", "foo": "bar"}},
		},
		{
			name:        "nil extra",
			conf:        map[string]map[string]string{"pod": {"common_key": "in_val"}},
			extra:       nil,
			isNodeAgent: false,
			expected:    map[string]map[string]string{"pod": {"common_key": "in_val"}},
		},
		{
			name:        "conf nil values",
			conf:        map[string]map[string]string{"job": nil, "deployment": nil, "statefulset": nil, "daemonset": nil},
			extra:       defaultAnnotationsAsTags(),
			isNodeAgent: false,
			expected:    defaultAnnotationsAsTags(),
		},
		{
			name:                    "resource annotations as tags",
			conf:                    map[string]map[string]string{"pod": {"common_key": "in_val"}, "deployment": {"foo": "bar"}},
			extra:                   map[string]map[string]string{"endpoints": {"foo": "bar"}, "daemonsets.apps": {"fizz": "buzz"}, "pods": {"common_key": "some_val", "another_key": "another_value"}, "deployments.apps": {"foo": "another_bar", "fizz": "buzz"}},
			shouldTransformResource: true,
			isNodeAgent:             false,
			expected:                map[string]map[string]string{"pod": {"common_key": "in_val", "another_key": "another_value"}, "endpoint": {"foo": "bar"}, "daemonset": {"fizz": "buzz"}, "deployment": {"foo": "bar", "fizz": "buzz"}},
		},
		{
			name:                    "node agent skips resource transformation",
			conf:                    map[string]map[string]string{"pod": {"common_key": "in_val"}},
			extra:                   map[string]map[string]string{"endpoints": {"foo": "bar"}, "daemonsets.apps": {"fizz": "buzz"}, "pods": {"another_key": "another_value"}},
			shouldTransformResource: true,
			isNodeAgent:             true,
			expected:                map[string]map[string]string{"pod": {"common_key": "in_val"}, "endpoints": {"foo": "bar"}, "daemonsets.apps": {"fizz": "buzz"}, "pods": {"another_key": "another_value"}},
		},
		{
			name:                    "node agent with shouldTransformResource false",
			conf:                    map[string]map[string]string{"pod": {"common_key": "in_val"}},
			extra:                   map[string]map[string]string{"endpoints": {"foo": "bar"}, "daemonsets.apps": {"fizz": "buzz"}},
			shouldTransformResource: false,
			isNodeAgent:             true,
			expected:                map[string]map[string]string{"pod": {"common_key": "in_val"}, "endpoints": {"foo": "bar"}, "daemonsets.apps": {"fizz": "buzz"}},
		},
	}

	client := fakeclientset.NewClientset()
	fakeDiscoveryClient := client.Discovery().(*fakediscovery.FakeDiscovery)
	fakeDiscoveryClient.Resources = []*apiv1.APIResourceList{
		{
			GroupVersion: "",
			APIResources: []apiv1.APIResource{
				{Kind: "Endpoint", Name: "endpoints"},
				{Kind: "Pod", Name: "pods"},
			},
		},
		{
			GroupVersion: "apps/v1",
			APIResources: []apiv1.APIResource{
				{Kind: "Deployment", Name: "deployments"},
				{Kind: "Daemonset", Name: "daemonsets"},
			},
		},
	}

	err := apiserver.InitializeGlobalResourceTypeCache(fakeDiscoveryClient)
	assert.NoError(t, err)

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			annotationsAsTags := mergeLabelsOrAnnotationAsTags(tt.extra, tt.conf, tt.shouldTransformResource, tt.isNodeAgent)
			assert.Truef(t, reflect.DeepEqual(tt.expected, annotationsAsTags), "expected %v, found %v", tt.expected, annotationsAsTags)
		})
	}
}

var metadataMetrics = []string{
	"kube_cronjob_info",
	"kube_job_info",
	"kube_pod_container_info",
	"kube_pod_info",
	"kube_service_info",
	"kube_persistentvolume_info",
	"kube_persistentvolumeclaim_info",
	"kube_deployment_labels",
	"kube_namespace_labels",
	"kube_node_labels",
	"kube_node_info",
	"kube_daemonset_labels",
	"kube_pod_labels",
	"kube_service_labels",
	"kube_statefulset_labels",
	"kube_verticalpodautoscaler_labels",
	"kube_networkpolicy_labels",
}

func TestShouldDropForMetadata(t *testing.T) {
	for _, m := range metadataMetrics {
		assert.True(t, shouldDropForMetadata(m), "expected %s to be dropped", m)
	}

	assert.False(t, shouldDropForMetadata("kube_pod_status_phase"))
	assert.False(t, shouldDropForMetadata("kube_customresource_info"))
	assert.False(t, shouldDropForMetadata("kube_customresource_labels"))
}

func TestResourceNameFromMetric(t *testing.T) {
	testCases := map[string]string{
		"kube_cronjob_info":                     "cronjob",
		"kube_job_info":                         "job",
		"kube_pod_container_info":               "pod",
		"kube_service_info":                     "service",
		"kube_persistentvolume_info":            "persistentvolume",
		"kube_persistentvolumeclaim_info":       "persistentvolumeclaim",
		"kube_deployment_labels":                "deployment",
		"kube_networkpolicy_spec_ingress_rules": "networkpolicy",
		"foo_":                                  "",
		"foo":                                   "",
		"":                                      "",
	}
	for k, v := range testCases {
		assert.Equal(t, v, resourceNameFromMetric(k))
	}
}

func TestUsesCustomResourceMetrics(t *testing.T) {
	tests := []struct {
		name     string
		config   *KSMConfig
		expected bool
	}{
		{
			name:     "empty config",
			config:   &KSMConfig{},
			expected: false,
		},
		{
			name: "custom resource metrics configured",
			config: &KSMConfig{
				CustomResource: customresourcestate.Metrics{
					Spec: customresourcestate.MetricsSpec{
						Resources: []customresourcestate.Resource{
							{
								GroupVersionKind: customresourcestate.GroupVersionKind{
									Group:   "datadoghq.com",
									Version: "v1",
									Kind:    "DatadogAgent",
								},
							},
						},
					},
				},
			},
			expected: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, tt.config.usesCustomResourceMetrics())
		})
	}
}

func TestDefaultCollectors(t *testing.T) {
	collectors := defaultCollectors()
	assert.Contains(t, collectors, "endpoints")
	assert.Contains(t, collectors, "horizontalpodautoscalers")
	for _, c := range excludedDefaultCollectors {
		assert.NotContains(t, collectors, c)
	}
}

func newKSMCheckWithLabelJoins(t *testing.T) *KSMCheck {
	config := &KSMConfig{
		LabelsMapper: defaultLabelsMapper(),
		LabelJoins:   defaultLabelJoins(),
	}
	fakeTagger := taggerfxmock.SetupFakeTagger(t)
	check := newKSMCheck(core.NewCheckBase(CheckName), config, fakeTagger, nil)
	check.processLabelJoins()
	return check
}

func TestAllowList(t *testing.T) {
	check := newKSMCheckWithLabelJoins(t)
	allowedMetrics := check.buildAllowedMetricsSet()
	allowDenyList, err := allowdenylist.New(allowedMetrics, options.MetricSet{})
	assert.NoError(t, err)

	err = allowDenyList.Parse()
	assert.NoError(t, err)

	// Make sure allowed metrics have been parsed and included
	assert.NotEqual(t, "", allowDenyList.Status())

	included := map[string]struct{}{}

	// Make sure we don't exclude metrics by mistake
	for metric := range defaultMetricNamesMapper() {
		included[metric] = struct{}{}
		isIncluded, err := allowDenyList.IsIncluded(metric)
		assert.NoError(t, err)
		assert.True(t, isIncluded)
		isExcluded, err := allowDenyList.IsExcluded(metric)
		assert.NoError(t, err)
		assert.False(t, isExcluded)
	}

	// Make sure we don't exclude metric transformers
	for metric := range defaultMetricTransformers(nil) {
		included[metric] = struct{}{}
		isIncluded, err := allowDenyList.IsIncluded(metric)
		assert.NoError(t, err)
		assert.True(t, isIncluded)
		isExcluded, err := allowDenyList.IsExcluded(metric)
		assert.NoError(t, err)
		assert.False(t, isExcluded)
	}

	// Make sure we don't exclude metric aggregators
	for metric := range defaultMetricAggregators() {
		included[metric] = struct{}{}
		isIncluded, err := allowDenyList.IsIncluded(metric)
		assert.NoError(t, err)
		assert.True(t, isIncluded)
		isExcluded, err := allowDenyList.IsExcluded(metric)
		assert.NoError(t, err)
		assert.False(t, isExcluded)
	}

	// Make sure we don't exclude metadata metrics that are actually used as
	// label-join sources by the default configuration.
	for metric := range defaultLabelJoins() {
		included[metric] = struct{}{}
		isIncluded, err := allowDenyList.IsIncluded(metric)
		assert.NoError(t, err)
		assert.True(t, isIncluded)
		isExcluded, err := allowDenyList.IsExcluded(metric)
		assert.NoError(t, err)
		assert.False(t, isExcluded)
	}

	// Make sure we exclude other metadata metrics
	for _, metric := range metadataMetrics {
		if _, found := included[metric]; found {
			continue
		}
		isExcluded, err := allowDenyList.IsExcluded(metric)
		assert.NoError(t, err)
		assert.True(t, isExcluded)
		isIncluded, err := allowDenyList.IsIncluded(metric)
		assert.NoError(t, err)
		assert.False(t, isIncluded)
	}
}

func TestCreationMetricsFiltering(t *testing.T) {
	check := newKSMCheckWithLabelJoins(t)
	allowDenyList, err := allowdenylist.New(check.buildAllowedMetricsSet(), options.MetricSet{})
	assert.NoError(t, err)

	err = allowDenyList.Parse()
	assert.NoError(t, err)

	included := []string{"kube_node_created", "kube_pod_created"}
	for _, metric := range included {
		isIncluded, err := allowDenyList.IsIncluded(metric)
		assert.NoError(t, err)
		assert.True(t, isIncluded)
		isExcluded, err := allowDenyList.IsExcluded(metric)
		assert.NoError(t, err)
		assert.False(t, isExcluded)
	}

	excluded := []string{
		"kube_cronjob_created",
		"kube_daemonset_created",
		"kube_deployment_created",
		"kube_endpoint_created",
		"kube_endpointslice_created",
		"kube_job_created",
		"kube_namespace_created",
		"kube_replicaset_created",
		"kube_service_created",
		"kube_replicationcontroller_created",
	}
	for _, metric := range excluded {
		isExcluded, err := allowDenyList.IsExcluded(metric)
		assert.NoError(t, err)
		assert.True(t, isExcluded)
		isIncluded, err := allowDenyList.IsIncluded(metric)
		assert.NoError(t, err)
		assert.False(t, isIncluded)
	}
}

func TestCronJobStartTimeMetricsAllowed(t *testing.T) {
	// The kubernetes_state.cronjob.complete service check needs these families
	check := newKSMCheckWithLabelJoins(t)
	allowDenyList, err := allowdenylist.New(check.buildAllowedMetricsSet(), options.MetricSet{})
	require.NoError(t, err)
	require.NoError(t, allowDenyList.Parse())

	for _, metric := range []string{"kube_job_complete_start_time", "kube_job_failed_start_time"} {
		isIncluded, err := allowDenyList.IsIncluded(metric)
		require.NoError(t, err)
		assert.True(t, isIncluded, metric)
	}
}

func TestResourceClaimCreatedMetricAllowed(t *testing.T) {
	// Regression test: the resourceclaim.pending.age transformer consumes
	// kube_resourceclaim_created, so the family must survive the allow-list,
	// which derives from the transformer map.
	check := newKSMCheckWithLabelJoins(t)
	allowDenyList, err := allowdenylist.New(check.buildAllowedMetricsSet(), options.MetricSet{})
	require.NoError(t, err)
	require.NoError(t, allowDenyList.Parse())

	isIncluded, err := allowDenyList.IsIncluded("kube_resourceclaim_created")
	require.NoError(t, err)
	assert.True(t, isIncluded)

	// Non-DRA *_created families stay dropped.
	isIncluded, err = allowDenyList.IsIncluded("kube_deployment_created")
	require.NoError(t, err)
	assert.False(t, isIncluded)
}

func TestRolloutTrackerFamiliesAllowed(t *testing.T) {
	// Regression test: the rollout-tracker families emit no metrics, so they
	// appear in none of the maps the allow-list is derived from. Their
	// generators only populate the rollout tracker (StoreReplicaSet,
	// StoreControllerRevision, StoreDaemonSetControllerRevision) that the
	// rollout-duration transformers read; without an explicit entry the
	// generator filter drops them and rollout durations start at
	// observation time instead of revision-creation time.
	check := newKSMCheckWithLabelJoins(t)
	allowDenyList, err := allowdenylist.New(check.buildAllowedMetricsSet(), options.MetricSet{})
	require.NoError(t, err)
	require.NoError(t, allowDenyList.Parse())

	for _, family := range []string{
		customresources.ReplicaSetRolloutTrackerFamily,
		customresources.ControllerRevisionRolloutTrackerFamily,
	} {
		isIncluded, err := allowDenyList.IsIncluded(family)
		require.NoError(t, err)
		assert.True(t, isIncluded, family)
		isExcluded, err := allowDenyList.IsExcluded(family)
		require.NoError(t, err)
		assert.False(t, isExcluded, family)
	}
}

func TestKSMCheckInitTags(t *testing.T) {
	type fields struct {
		instance    *KSMConfig
		clusterName string
		clusterID   string
	}
	tests := []struct {
		name         string
		tagsInConfig []string
		fields       fields
		expected     []string
	}{
		{
			name:         "with check tags",
			tagsInConfig: nil,
			fields: fields{
				instance: &KSMConfig{Tags: []string{"check:tag1", "check:tag2"}},
			},
			expected: []string{"check:tag1", "check:tag2"},
		},
		{
			name:         "with cluster name",
			tagsInConfig: nil,
			fields: fields{
				instance:    &KSMConfig{},
				clusterName: "clustername",
			},
			expected: []string{"kube_cluster_name:clustername"},
		},
		{
			name:         "with global tags",
			tagsInConfig: []string{"global:tag1", "global:tag2"},
			fields:       fields{instance: &KSMConfig{}},
			expected:     []string{"global:tag1", "global:tag2"},
		},
		{
			name:         "with everything",
			tagsInConfig: []string{"global:tag1", "global:tag2"},
			fields: fields{
				instance:    &KSMConfig{Tags: []string{"check:tag1", "check:tag2"}},
				clusterName: "clustername",
			},
			expected: []string{"check:tag1", "check:tag2", "kube_cluster_name:clustername", "global:tag1", "global:tag2"},
		},
		{
			name:         "with disable_global_tags",
			tagsInConfig: []string{"global:tag1", "global:tag2"},
			fields: fields{
				instance:    &KSMConfig{Tags: []string{"check:tag1", "check:tag2"}, DisableGlobalTags: true},
				clusterName: "clustername",
			},
			expected: []string{"check:tag1", "check:tag2", "kube_cluster_name:clustername"},
		},
		{
			name:         "with cluster id",
			tagsInConfig: nil,
			fields: fields{
				instance:    &KSMConfig{},
				clusterName: "clustername",
				clusterID:   "clusterid",
			},
			expected: []string{"kube_cluster_name:clustername", "orch_cluster_id:clusterid"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			conf := configmock.New(t)
			conf.SetInTest("tags", tt.tagsInConfig)

			k := &KSMCheck{
				instance:            tt.fields.instance,
				clusterNameTagValue: tt.fields.clusterName,
				clusterIDTagValue:   tt.fields.clusterID,
				agentConfig:         conf,
			}

			k.initTags()
			assert.ElementsMatch(t, tt.expected, k.instance.Tags)
		})
	}
}

func TestOwnerTags(t *testing.T) {
	tests := []struct {
		tc             string
		kind           string
		name           string
		want           []string
		wantDeployment string
	}{
		{
			tc:             "rs + deploy",
			kind:           "ReplicaSet",
			name:           "foo-6768ddc4d",
			want:           []string{"kube_replica_set:foo-6768ddc4d", "kube_deployment:foo"},
			wantDeployment: "foo",
		},
		{
			tc:   "rs only",
			kind: "ReplicaSet",
			name: "foo",
			want: []string{"kube_replica_set:foo"},
		},
		{
			tc:   "job + cronjob",
			kind: "Job",
			name: "foo-1627309500",
			want: []string{"kube_job:foo-1627309500", "kube_cronjob:foo"},
		},
		{
			tc:   "job only",
			kind: "Job",
			name: "foo",
			want: []string{"kube_job:foo"},
		},
		{
			tc:   "sts",
			kind: "StatefulSet",
			name: "foo",
			want: []string{"kube_stateful_set:foo"},
		},
		{
			tc:   "ds",
			kind: "DaemonSet",
			name: "foo",
			want: []string{"kube_daemon_set:foo"},
		},
		{
			tc:   "replication",
			kind: "ReplicationController",
			name: "foo",
			want: []string{"kube_replication_controller:foo"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.tc, func(t *testing.T) {
			actualTags, actualDeployment := (&KSMCheck{}).appendOwnerTags(nil, tt.kind, tt.name)
			assert.EqualValues(t, tt.want, actualTags)
			assert.Equal(t, tt.wantDeployment, actualDeployment)
		})
	}
}

func BenchmarkOwnerTags(b *testing.B) {
	// The check is reused, as across the series and the runs, so that the
	// tags come from its cache.
	b.Run("ReplicaSet", func(b *testing.B) {
		k := &KSMCheck{}
		b.ReportAllocs()
		for b.Loop() {
			_, _ = k.appendOwnerTags(nil, "ReplicaSet", "foo-6768ddc4d")
		}
	})

	b.Run("Job", func(b *testing.B) {
		k := &KSMCheck{}
		b.ReportAllocs()
		for b.Loop() {
			_, _ = k.appendOwnerTags(nil, "Job", "foo-1627309500")
		}
	})
}

func TestProcessMetrics_SuppressModeMatrix(t *testing.T) {
	fakeTagger := taggerfxmock.SetupFakeTagger(t)

	sourceMetric := map[string][]ksmstore.DDMetricsFam{
		"kube_pod_container_resource_with_owner_tag_requests": {{
			Name: "kube_pod_container_resource_with_owner_tag_requests",
			ListMetrics: []ksmstore.DDMetric{{
				Labels: ksmstore.LabelsFromMap(map[string]string{"namespace": "kube-system", "container": "kindnet", "owner_name": "kindnet", "owner_kind": "DaemonSet", "resource": "cpu"}),
				Val:    0.1,
			}},
		}},
		// A non-.total aggregator source (pod.count) must not double-count in aggregatesOnly mode.
		"kube_pod_info": {{
			Name: "kube_pod_info",
			ListMetrics: []ksmstore.DDMetric{{
				Labels: ksmstore.LabelsFromMap(map[string]string{"namespace": "default", "pod": "p1", "uid": "u1", "node": "node-a", "created_by_kind": "Deployment", "created_by_name": "d1"}),
				Val:    1,
			}},
		}},
	}

	hasTotalGauge := func(s *mocksender.MockSender) bool {
		for _, call := range s.Mock.Calls {
			if call.Method == "Gauge" {
				if name, ok := call.Arguments.Get(0).(string); ok && strings.Contains(name, ".total") {
					return true
				}
			}
		}
		return false
	}

	tests := []struct {
		name         string
		mode         podCollectionMode
		flagEnabled  bool
		wantSuppress bool // node should NOT emit .total when true
		wantHasTotal bool // node SHOULD emit .total when true
	}{
		{
			name: "node_kubelet + flag=true → suppress (DCA is authoritative)",
			mode: nodeKubeletPodCollection, flagEnabled: true,
			wantSuppress: true, wantHasTotal: false,
		},
		{
			name: "node_kubelet + flag=false → emit (safe rollout, DCA not ready)",
			mode: nodeKubeletPodCollection, flagEnabled: false,
			wantSuppress: false, wantHasTotal: true,
		},
		{
			name: "cluster_unassigned + flag=true → suppress",
			mode: clusterUnassignedPodCollection, flagEnabled: true,
			wantSuppress: true, wantHasTotal: false,
		},
		{
			name: "cluster_unassigned + flag=false → emit",
			mode: clusterUnassignedPodCollection, flagEnabled: false,
			wantSuppress: false, wantHasTotal: true,
		},
		{
			name: "default + flag=true → emit (single full-pod check is authoritative, design goal #5)",
			mode: defaultPodCollection, flagEnabled: true,
			wantSuppress: false, wantHasTotal: true,
		},
		{
			name: "default + flag=false → emit (backwards-compat: feature off, no change)",
			mode: defaultPodCollection, flagEnabled: false,
			wantSuppress: false, wantHasTotal: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			k := newKSMCheck(core.NewCheckBase(CheckName), &KSMConfig{PodCollectionMode: tt.mode, ClusterAggregatesEnabled: tt.flagEnabled}, fakeTagger, nil)

			s := mocksender.NewMockSender(t, k.ID())
			s.SetupAcceptAll()

			k.processMetrics(s, sourceMetric, newLabelJoiner(nil), time.Now())
			for _, agg := range k.metricAggregators {
				agg.flush(s, k, newLabelJoiner(nil))
			}

			if tt.wantSuppress {
				for _, call := range s.Mock.Calls {
					if call.Method == "Gauge" {
						name, _ := call.Arguments.Get(0).(string)
						assert.NotContains(t, name, ".total", "mode=%s flag=%v must suppress .total", tt.mode, tt.flagEnabled)
					}
				}
			}
			if tt.wantHasTotal {
				assert.True(t, hasTotalGauge(s), "mode=%s flag=%v must emit .total", tt.mode, tt.flagEnabled)
			}
		})
	}
}

func TestProcessMetrics_ClusterAggregatesOnly_EmitsOnlyTotalFamily(t *testing.T) {
	fakeTagger := taggerfxmock.SetupFakeTagger(t)

	k := newKSMCheck(core.NewCheckBase(CheckName), &KSMConfig{PodCollectionMode: clusterAggregatesOnlyPodCollection, ClusterAggregatesEnabled: true}, fakeTagger, nil)

	metrics := map[string][]ksmstore.DDMetricsFam{
		"kube_pod_container_resource_with_owner_tag_requests": {{
			Name: "kube_pod_container_resource_with_owner_tag_requests",
			ListMetrics: []ksmstore.DDMetric{{
				Labels: ksmstore.LabelsFromMap(map[string]string{"namespace": "kube-system", "container": "kindnet", "owner_name": "kindnet", "owner_kind": "DaemonSet", "resource": "cpu"}),
				Val:    0.1,
			}},
		}},
		// pod.count source: must NOT be accumulated (double-count prevention)
		"kube_pod_info": {{
			Name: "kube_pod_info",
			ListMetrics: []ksmstore.DDMetric{{
				Labels: ksmstore.LabelsFromMap(map[string]string{"namespace": "default", "pod": "p1", "uid": "u1", "node": "node-a", "created_by_kind": "Deployment", "created_by_name": "d1"}),
				Val:    1,
			}},
		}},
	}

	s := mocksender.NewMockSender(t, k.ID())
	s.SetupAcceptAll()

	k.processMetrics(s, metrics, newLabelJoiner(nil), time.Now())
	for _, agg := range k.metricAggregators {
		agg.flush(s, k, newLabelJoiner(nil))
	}

	for _, call := range s.Mock.Calls {
		if call.Method == "Gauge" {
			name, _ := call.Arguments.Get(0).(string)
			// Only .total metrics should be emitted
			assert.True(t, strings.HasSuffix(name, ".total") || strings.HasPrefix(name, "kubernetes_state.telemetry"),
				"cluster_aggregates_only must not emit non-.total metric %q", name)
			// pod.count must not appear (it's a non-.total aggregator)
			assert.NotContains(t, name, "pod.count")
		}
	}
}

// TestDiscoverCustomResources_ClusterAggregatesOnly guards the wiring that makes
// cluster_aggregates_only build ONLY the extended pod store: discoverCustomResources
// must return exactly the extended pods GVR key (not the plain "pods" collector, and
// not nil). If this regresses, the aggregate pod store is never built and the .total
// family silently disappears.
func TestDiscoverCustomResources_ClusterAggregatesOnly(t *testing.T) {
	fakeTagger := taggerfxmock.SetupFakeTagger(t)
	k := newKSMCheck(core.NewCheckBase(CheckName), &KSMConfig{PodCollectionMode: clusterAggregatesOnlyPodCollection}, fakeTagger, nil)
	c := &apiserver.APIClient{InformerCl: fakeclientset.NewSimpleClientset()}

	cr := k.discoverCustomResources(c, []string{"pods"}, nil)

	assert.Equal(t, []string{extendedCollectors["pods"]}, cr.collectors,
		"cluster_aggregates_only must enable ONLY the extended pods store, not the standard 'pods' collector")
	assert.NotContains(t, cr.collectors, "pods",
		"the standard pods collector must not be enabled in cluster_aggregates_only mode")
	assert.Len(t, cr.factories, 1, "cluster_aggregates_only should register exactly the extended pod factory")
}

// TestDiscoverCustomResources_EnablesDRAResources guards the DRA wiring: when
// the cluster serves resource.k8s.io and collection is enabled, the
// resourceclaim/resourceslice factories are registered AND their stores are
// enabled, even when the config carries an explicit collectors list. If this
// regresses, WithEnabledResources(cr.collectors) never enables them, the
// informers never start, and kubernetes_state.resourceclaim.*/.resourceslice.*
// silently vanish.
func TestDiscoverCustomResources_EnablesDRAResources(t *testing.T) {
	fakeTagger := taggerfxmock.SetupFakeTagger(t)
	k := newKSMCheck(core.NewCheckBase(CheckName), &KSMConfig{}, fakeTagger, nil)

	cr := k.discoverCustomResources(newDRATestClient(t), []string{"pods", "nodes", "resourceclaims", "resourceslices"}, draAPIResourceList("v1"))

	assert.Contains(t, cr.collectors, "resource.k8s.io/v1, Resource=resourceclaims")
	assert.Contains(t, cr.collectors, "resource.k8s.io/v1, Resource=resourceslices")
	// The short names must be replaced, not kept alongside: they name no
	// registered store, and WithEnabledResources fails the whole instance on
	// an unknown name.
	assert.NotContains(t, cr.collectors, "resourceclaims")
	assert.NotContains(t, cr.collectors, "resourceslices")

	// The enabled-resource GVR strings must be exactly what the factories
	// register under (util.GVRFromType), otherwise WithEnabledResources fails
	// with "resource <name> does not exist" and the informers never start.
	for _, name := range []string{"resourceclaims", "resourceslices"} {
		f := draFactoryByName(cr, name)
		require.NotNil(t, f, "factory %s must be registered", name)
		gvr, err := ksmutil.GVRFromType(f.Name(), f.ExpectedType())
		require.NoError(t, err)
		require.NotNil(t, gvr)
		assert.Contains(t, cr.collectors, gvr.String(),
			"collectors must contain the GVR string for %s", name)
	}
}

// draAPIResourceList builds the discovery result for a cluster serving the DRA
// group at one version.
func draAPIResourceList(version string) []*apiv1.APIResourceList {
	return []*apiv1.APIResourceList{{
		GroupVersion: "resource.k8s.io/" + version,
		APIResources: []apiv1.APIResource{
			{Name: "resourceclaims", Kind: "ResourceClaim", Namespaced: true},
			{Name: "resourceslices", Kind: "ResourceSlice", Namespaced: false},
		},
	}}
}

// hpaV2APIResourceList builds the discovery result for a cluster serving
// autoscaling/v2 HorizontalPodAutoscalers.
func hpaV2APIResourceList() []*apiv1.APIResourceList {
	return []*apiv1.APIResourceList{{
		GroupVersion: "autoscaling/v2",
		APIResources: []apiv1.APIResource{{Name: "horizontalpodautoscalers", Kind: "HorizontalPodAutoscaler", Namespaced: true}},
	}}
}

func newDRATestClient(t *testing.T) *apiserver.APIClient {
	t.Helper()
	return &apiserver.APIClient{
		InformerCl:        fakeclientset.NewSimpleClientset(),
		DynamicInformerCl: dynamicfake.NewSimpleDynamicClient(runtime.NewScheme()),
	}
}

func draFactoryByName(cr customResources, name string) customresource.RegistryFactory {
	for _, f := range cr.factories {
		if f.Name() == name {
			return f
		}
	}
	return nil
}

func assertNoDRA(t *testing.T, cr customResources) {
	t.Helper()
	for _, name := range []string{"resourceclaims", "resourceslices", "devicetaintrules"} {
		assert.Nil(t, draFactoryByName(cr, name), "no %s factory expected", name)
		assert.NotContains(t, cr.collectors, name, "the %s short name must not reach the builder", name)
	}
	for _, c := range cr.collectors {
		assert.NotContains(t, c, "resource.k8s.io")
	}
}

// TestDiscoverCustomResources_DRANotRequested pins the opt-in: a cluster that
// serves the group does not get DRA informers unless they are listed.
func TestDiscoverCustomResources_DRANotRequested(t *testing.T) {
	fakeTagger := taggerfxmock.SetupFakeTagger(t)
	k := newKSMCheck(core.NewCheckBase(CheckName), &KSMConfig{}, fakeTagger, nil)

	cr := k.discoverCustomResources(newDRATestClient(t), []string{"pods"}, draAPIResourceList("v1"))

	assertNoDRA(t, cr)
}

// TestDiscoverCustomResources_OnlyRequestedDRAResources pins that the three
// resources are independent: listing one registers that one only.
func TestDiscoverCustomResources_OnlyRequestedDRAResources(t *testing.T) {
	fakeTagger := taggerfxmock.SetupFakeTagger(t)
	k := newKSMCheck(core.NewCheckBase(CheckName), &KSMConfig{}, fakeTagger, nil)

	cr := k.discoverCustomResources(newDRATestClient(t), []string{"pods", "resourceslices"}, draAPIResourceList("v1"))

	assert.NotNil(t, draFactoryByName(cr, "resourceslices"))
	assert.Nil(t, draFactoryByName(cr, "resourceclaims"))
	assert.Contains(t, cr.collectors, "resource.k8s.io/v1, Resource=resourceslices")
	assert.NotContains(t, cr.collectors, "resource.k8s.io/v1, Resource=resourceclaims")
}

// TestDiscoverCustomResources_DRAGroupAbsent covers names that reach this
// point for a cluster that serves no version this code understands. Nothing is
// registered -- informers could only fail -- and the short names are still
// stripped, since leaving them would fail the whole check instance.
func TestDiscoverCustomResources_DRAGroupAbsent(t *testing.T) {
	fakeTagger := taggerfxmock.SetupFakeTagger(t)
	k := newKSMCheck(core.NewCheckBase(CheckName), &KSMConfig{}, fakeTagger, nil)

	cr := k.discoverCustomResources(newDRATestClient(t), []string{"pods", "resourceclaims", "resourceslices", "devicetaintrules"}, nil)

	assertNoDRA(t, cr)
}

// TestDiscoverCustomResources_DRABetaVersion pins version negotiation: the
// group reached v1 only in Kubernetes 1.34, and pinning v1 makes the informer
// 404 on every earlier cluster.
func TestDiscoverCustomResources_DRABetaVersion(t *testing.T) {
	fakeTagger := taggerfxmock.SetupFakeTagger(t)
	k := newKSMCheck(core.NewCheckBase(CheckName), &KSMConfig{}, fakeTagger, nil)

	cr := k.discoverCustomResources(newDRATestClient(t), []string{"pods", "resourceclaims", "resourceslices"}, draAPIResourceList("v1beta1"))

	assert.Contains(t, cr.collectors, "resource.k8s.io/v1beta1, Resource=resourceclaims")
	assert.Contains(t, cr.collectors, "resource.k8s.io/v1beta1, Resource=resourceslices")
}

// TestDiscoverCustomResources_DeviceTaintRuleOwnVersion pins, end to end, that
// devicetaintrules registers and is enabled at its own negotiated version. On
// Kubernetes 1.36 claims are at v1 while devicetaintrules is only at v1beta2.
func TestDiscoverCustomResources_DeviceTaintRuleOwnVersion(t *testing.T) {
	fakeTagger := taggerfxmock.SetupFakeTagger(t)
	k := newKSMCheck(core.NewCheckBase(CheckName), &KSMConfig{}, fakeTagger, nil)
	resources := append(draAPIResourceList("v1"), &apiv1.APIResourceList{
		GroupVersion: "resource.k8s.io/v1beta2",
		APIResources: []apiv1.APIResource{{Name: "devicetaintrules", Kind: "DeviceTaintRule"}},
	})

	cr := k.discoverCustomResources(newDRATestClient(t), []string{"pods", "devicetaintrules"}, resources)

	f := draFactoryByName(cr, "devicetaintrules")
	require.NotNil(t, f)
	gvr, err := ksmutil.GVRFromType(f.Name(), f.ExpectedType())
	require.NoError(t, err)
	assert.Equal(t, "resource.k8s.io/v1beta2, Resource=devicetaintrules", gvr.String())
	assert.Contains(t, cr.collectors, gvr.String())
}

// TestDiscoverCustomResources_DRAInKubeletMode pins that node_kubelet mode
// never collects DRA resources. It runs on every node agent, so collecting
// cluster-scoped objects there would report the whole cluster's claims and
// slices once per node; the cluster-side companion instance owns them.
func TestDiscoverCustomResources_DRAInKubeletMode(t *testing.T) {
	fakeTagger := taggerfxmock.SetupFakeTagger(t)
	k := newKSMCheck(core.NewCheckBase(CheckName), &KSMConfig{PodCollectionMode: nodeKubeletPodCollection}, fakeTagger, nil)

	cr := k.discoverCustomResources(newDRATestClient(t), []string{"pods", "resourceclaims", "resourceslices"}, draAPIResourceList("v1"))

	assert.NotNil(t, draFactoryByName(cr, "pods_extended"), "kubelet mode must register the kubelet pod factory")
	assertNoDRA(t, cr)
}

// TestExtendedPodsCollectorKeyMatchesFactory guards the invariant the whole
// cluster_aggregates_only fix hinges on: extendedCollectors["pods"] must be byte-for-byte
// equal to the GVR key the extended pod factory registers under
// (util.GVRFromType(factory.Name(), factory.ExpectedType())). If either side drifts,
// enabledResources won't match availableStores, no pod store is built, and .total vanishes.
func TestExtendedPodsCollectorKeyMatchesFactory(t *testing.T) {
	f := customresources.NewExtendedPodFactoryForKubelet() // same Name()/ExpectedType() as NewExtendedPodFactory
	gvr, err := ksmutil.GVRFromType(f.Name(), f.ExpectedType())
	require.NoError(t, err)
	require.NotNil(t, gvr)
	assert.Equal(t, extendedCollectors["pods"], gvr.String(),
		"extendedCollectors[\"pods\"] must equal the extended pod factory's registered GVR key; "+
			"if these drift, cluster_aggregates_only builds no pod store and .total disappears")
}

func TestDRACollectorsUseTheNegotiatedTaintRuleVersion(t *testing.T) {
	// DeviceTaintRule graduates later than claims/slices, so its version is
	// negotiated separately. The collector key has to match the key the
	// factory registered its store under, or the vendored KSM builder rejects
	// it with "resource ... does not exist" and the whole check instance
	// fails to initialize -- taking every KSM metric with it, not just DRA.
	tests := []struct {
		name         string
		apiVersion   string
		taintVersion string
		expected     []string
	}{
		{
			name:         "same version",
			apiVersion:   "v1",
			taintVersion: "v1",
			expected: []string{
				"resource.k8s.io/v1, Resource=resourceclaims",
				"resource.k8s.io/v1, Resource=resourceslices",
				"resource.k8s.io/v1, Resource=devicetaintrules",
			},
		},
		{
			// Kubernetes 1.36: claims/slices are v1, DeviceTaintRule is not
			// stable until 1.37 and is still served at v1beta2.
			name:         "mixed version",
			apiVersion:   "v1",
			taintVersion: "v1beta2",
			expected: []string{
				"resource.k8s.io/v1, Resource=resourceclaims",
				"resource.k8s.io/v1, Resource=resourceslices",
				"resource.k8s.io/v1beta2, Resource=devicetaintrules",
			},
		},
		{
			name:         "taint rules not served",
			apiVersion:   "v1beta1",
			taintVersion: "",
			expected: []string{
				"resource.k8s.io/v1beta1, Resource=resourceclaims",
				"resource.k8s.io/v1beta1, Resource=resourceslices",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			all := map[string]bool{"resourceclaims": true, "resourceslices": true, "devicetaintrules": true}
			assert.Equal(t, tt.expected, draCollectors(all, tt.apiVersion, tt.taintVersion))
		})
	}
}

func TestApiResourceAvailable(t *testing.T) {
	resources := []*apiv1.APIResourceList{
		{
			GroupVersion: "autoscaling/v2",
			APIResources: []apiv1.APIResource{
				{Kind: "HorizontalPodAutoscaler"},
			},
		},
		{
			GroupVersion: "apps/v1",
			APIResources: []apiv1.APIResource{
				{Kind: "Deployment"},
			},
		},
	}

	assert.True(t, apiResourceAvailable(resources, "autoscaling/v2", "HorizontalPodAutoscaler"))
	assert.False(t, apiResourceAvailable(resources, "autoscaling/v2beta2", "HorizontalPodAutoscaler"),
		"a different group/version for the same kind must not match")
	assert.False(t, apiResourceAvailable(resources, "autoscaling/v2", "Deployment"),
		"a different kind under the same group/version must not match")
	assert.False(t, apiResourceAvailable(nil, "autoscaling/v2", "HorizontalPodAutoscaler"))
}

// TestDiscoverCustomResources_ExtendedHPACollector pins that the extended HPA
// factory and its collector key are registered together when autoscaling/v2 is
// served: BuildStores only builds stores for keys listed in collectors.
func TestDiscoverCustomResources_ExtendedHPACollector(t *testing.T) {
	fakeTagger := taggerfxmock.SetupFakeTagger(t)
	k := newKSMCheck(core.NewCheckBase(CheckName), &KSMConfig{}, fakeTagger, nil)
	cr := k.discoverCustomResources(newDRATestClient(t), []string{"pods"}, hpaV2APIResourceList())

	assert.Contains(t, cr.collectors, "autoscaling/v2, Resource=horizontalpodautoscalers_extended")
	var found bool
	for _, f := range cr.factories {
		found = found || f.Name() == "horizontalpodautoscalers_extended"
	}
	assert.True(t, found)

	cr = k.discoverCustomResources(newDRATestClient(t), []string{"pods"}, nil)
	assert.NotContains(t, cr.collectors, "autoscaling/v2, Resource=horizontalpodautoscalers_extended")
}

// TestDiscoverCustomResources_UsesInformerClients pins that no store is given
// the low-timeout client: its timeout would close every watch of the store's
// reflector after kubernetes_apiserver_client_timeout, and keep failing the
// initial list of large resources.
func TestDiscoverCustomResources_UsesInformerClients(t *testing.T) {
	fakeTagger := taggerfxmock.SetupFakeTagger(t)
	k := newKSMCheck(core.NewCheckBase(CheckName), &KSMConfig{}, fakeTagger, nil)
	c := newDRATestClient(t)
	c.Cl = fakeclientset.NewSimpleClientset()

	for name, resources := range map[string][]*apiv1.APIResourceList{
		"legacy replacement factories": nil,
		"extended HPA and DRA":         append(hpaV2APIResourceList(), draAPIResourceList("v1")...),
	} {
		t.Run(name, func(t *testing.T) {
			cr := k.discoverCustomResources(c, []string{"pods", "resourceclaims", "resourceslices"}, resources)

			require.NotEmpty(t, cr.clients)
			for key, client := range cr.clients {
				assert.False(t, client == any(c.Cl), "store %s must use an informer client", key)
			}
		})
	}
}

// TestDiscoverCustomResources_ResourceReplacements guards the stores replacing
// the KSM built-in ones on clusters that only serve a deprecated version of an
// API. They are registered under a group/version qualified key, which is what
// must be enabled: enabling the plain resource name instead builds the KSM
// built-in store, for an API version that isn't served, and never the
// replacement one.
func TestDiscoverCustomResources_ResourceReplacements(t *testing.T) {
	fakeTagger := taggerfxmock.SetupFakeTagger(t)
	k := newKSMCheck(core.NewCheckBase(CheckName), &KSMConfig{}, fakeTagger, nil)

	resourceList := func(groupVersion, name, kind string) *apiv1.APIResourceList {
		return &apiv1.APIResourceList{
			GroupVersion: groupVersion,
			APIResources: []apiv1.APIResource{{Name: name, Kind: kind, Namespaced: true}},
		}
	}
	cronJobs := func(groupVersion string) *apiv1.APIResourceList {
		return resourceList(groupVersion, "cronjobs", "CronJob")
	}
	pdbs := func(groupVersion string) *apiv1.APIResourceList {
		return resourceList(groupVersion, "poddisruptionbudgets", "PodDisruptionBudget")
	}
	hpas := func(groupVersion string) *apiv1.APIResourceList {
		return resourceList(groupVersion, "horizontalpodautoscalers", "HorizontalPodAutoscaler")
	}

	collectors := []string{"pods", "cronjobs", "poddisruptionbudgets", "horizontalpodautoscalers"}
	legacyKeys := []string{
		"batch/v1beta1, Resource=cronjobs",
		"policy/v1beta1, Resource=poddisruptionbudgets",
		"autoscaling/v2beta2, Resource=horizontalpodautoscalers",
	}

	tests := []struct {
		name       string
		resources  []*apiv1.APIResourceList
		expected   []string
		unexpected []string
	}{
		{
			name:       "current API versions served",
			resources:  []*apiv1.APIResourceList{cronJobs("batch/v1"), pdbs("policy/v1"), hpas("autoscaling/v1"), hpas("autoscaling/v2")},
			expected:   []string{"cronjobs", "poddisruptionbudgets", "horizontalpodautoscalers"},
			unexpected: legacyKeys,
		},
		{
			name:       "only deprecated API versions served",
			resources:  []*apiv1.APIResourceList{cronJobs("batch/v1beta1"), pdbs("policy/v1beta1"), hpas("autoscaling/v1"), hpas("autoscaling/v2beta1"), hpas("autoscaling/v2beta2")},
			expected:   legacyKeys,
			unexpected: []string{"cronjobs", "poddisruptionbudgets", "horizontalpodautoscalers"},
		},
		{
			name:       "HPAs served neither as autoscaling/v2 nor as autoscaling/v2beta2",
			resources:  []*apiv1.APIResourceList{cronJobs("batch/v1"), pdbs("policy/v1"), hpas("autoscaling/v1"), hpas("autoscaling/v2beta1")},
			expected:   []string{"cronjobs", "poddisruptionbudgets", "horizontalpodautoscalers"},
			unexpected: []string{"autoscaling/v2beta2, Resource=horizontalpodautoscalers"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cr := k.discoverCustomResources(newDRATestClient(t), collectors, tt.resources)

			for _, c := range tt.expected {
				assert.Contains(t, cr.collectors, c)
			}
			for _, c := range tt.unexpected {
				assert.NotContains(t, cr.collectors, c)
			}

			// Every enabled collector must name a registered store, and the
			// custom resource ones must have a client.
			builder := kubestatemetrics.New()
			builder.WithCustomResourceStoreFactories(cr.factories...)
			assert.NoError(t, builder.WithEnabledResources(cr.collectors))
			for _, c := range cr.collectors {
				if strings.Contains(c, ", Resource=") {
					assert.Contains(t, cr.clients, c)
				}
			}
		})
	}
}

// unstructuredFactory is the minimal custom resource factory
// GetCustomResourceClientsAndCollectors needs.
type unstructuredFactory struct{ customresource.RegistryFactory }

func (unstructuredFactory) Name() string { return "widgets" }

func (unstructuredFactory) ExpectedType() interface{} {
	u := &unstructured.Unstructured{}
	u.SetAPIVersion("example.com/v1")
	u.SetKind("Widget")
	return u
}

// TestGetCustomResourceClientsAndCollectors_UsesInformerClient pins that the
// custom_resource stores are given the dynamic informer client, not the
// low-timeout one (left nil here, so using it would panic).
func TestGetCustomResourceClientsAndCollectors_UsesInformerClient(t *testing.T) {
	c := &apiserver.APIClient{DynamicInformerCl: dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())}

	clients, collectors := customresources.GetCustomResourceClientsAndCollectors([]customresource.RegistryFactory{unstructuredFactory{}}, c)

	assert.Equal(t, []string{"example.com/v1, Resource=widgets"}, collectors)
	assert.NotNil(t, clients["example.com/v1, Resource=widgets"])
}

func TestKSMCheck_hostnameAndTagsAutoscalers(t *testing.T) {
	const podName = "my-pod"

	tests := []struct {
		name                string
		autoscaledWorkloads map[types.EntityID][]string
		metricName          string
		labels              map[string]string
		podOwnerKind        string
		podOwnerName        string
		argoRolloutLabel    string
		expectedTags        []string
	}{
		// kube_pod_* series with a ReplicaSet owner
		{
			name: "pod of an Argo Rollout with the Argo Rollout label",
			autoscaledWorkloads: map[types.EntityID][]string{
				types.NewKubernetesAutoscaledWorkloadEntityID("argo_rollout", "default", "web"): {"kube_autoscaler_kind:horizontalpodautoscaler"},
			},
			metricName:       "kube_pod_status_ready",
			labels:           map[string]string{"namespace": "default", "pod": podName},
			podOwnerKind:     kubernetes.ReplicaSetKind,
			podOwnerName:     "web-7f59c78c9b",
			argoRolloutLabel: "7f59c78c9b",
			expectedTags:     []string{"kube_autoscaler_kind:horizontalpodautoscaler"},
		},
		{
			name: "pod of a Deployment",
			autoscaledWorkloads: map[types.EntityID][]string{
				types.NewKubernetesAutoscaledWorkloadEntityID("deployment", "default", "web"): {"kube_autoscaler_kind:horizontalpodautoscaler"},
			},
			metricName:   "kube_pod_status_ready",
			labels:       map[string]string{"namespace": "default", "pod": podName},
			podOwnerKind: kubernetes.ReplicaSetKind,
			podOwnerName: "web-7f59c78c9b",
			expectedTags: []string{"kube_autoscaler_kind:horizontalpodautoscaler"},
		},
		{
			name: "pod of a Deployment with an autoscaled Argo Rollout of the same name",
			autoscaledWorkloads: map[types.EntityID][]string{
				types.NewKubernetesAutoscaledWorkloadEntityID("argo_rollout", "default", "web"): {"kube_autoscaler_kind:horizontalpodautoscaler"},
			},
			metricName:   "kube_pod_status_ready",
			labels:       map[string]string{"namespace": "default", "pod": podName},
			podOwnerKind: kubernetes.ReplicaSetKind,
			podOwnerName: "web-7f59c78c9b",
			expectedTags: []string{},
		},
		{
			name: "aggregated pod series: no pod label, so the Deployment and the Argo Rollout are looked up",
			autoscaledWorkloads: map[types.EntityID][]string{
				types.NewKubernetesAutoscaledWorkloadEntityID("argo_rollout", "default", "web"): {"kube_autoscaler_kind:horizontalpodautoscaler"},
			},
			metricName:   "kube_pod_info",
			labels:       map[string]string{"namespace": "default", "created_by_kind": "ReplicaSet", "created_by_name": "web-7f59c78c9b"},
			expectedTags: []string{"kube_autoscaler_kind:horizontalpodautoscaler"},
		},
		// kube_pod_* series with a Deployment owner (with_owner_tag metrics)
		{
			name: "container of a Deployment",
			autoscaledWorkloads: map[types.EntityID][]string{
				types.NewKubernetesAutoscaledWorkloadEntityID("deployment", "default", "web"): {"kube_autoscaler_kind:horizontalpodautoscaler"},
			},
			metricName:   "kube_pod_container_resource_with_owner_tag_requests",
			labels:       map[string]string{"namespace": "default", "container": "app", "owner_kind": "Deployment", "owner_name": "web"},
			expectedTags: []string{"kube_autoscaler_kind:horizontalpodautoscaler"},
		},
		{
			name: "container of an Argo Rollout, with a Deployment owner",
			autoscaledWorkloads: map[types.EntityID][]string{
				types.NewKubernetesAutoscaledWorkloadEntityID("argo_rollout", "default", "web"): {"kube_autoscaler_kind:horizontalpodautoscaler"},
			},
			metricName:   "kube_pod_container_resource_with_owner_tag_requests",
			labels:       map[string]string{"namespace": "default", "container": "app", "owner_kind": "Deployment", "owner_name": "web"},
			expectedTags: []string{"kube_autoscaler_kind:horizontalpodautoscaler"},
		},
		// kube_pod_* series with other owners
		{
			name: "pod of a StatefulSet",
			autoscaledWorkloads: map[types.EntityID][]string{
				types.NewKubernetesAutoscaledWorkloadEntityID("statefulset", "default", "my-sts"): {"kube_autoscaler_kind:verticalpodautoscaler"},
			},
			metricName:   "kube_pod_status_ready",
			labels:       map[string]string{"namespace": "default", "pod": podName},
			podOwnerKind: kubernetes.StatefulSetKind,
			podOwnerName: "my-sts",
			expectedTags: []string{"kube_autoscaler_kind:verticalpodautoscaler"},
		},
		{
			name: "pod of a DaemonSet: unsupported, nothing is looked up",
			autoscaledWorkloads: map[types.EntityID][]string{
				types.NewKubernetesAutoscaledWorkloadEntityID("deployment", "default", "my-app"): {"kube_autoscaler_kind:horizontalpodautoscaler"},
			},
			metricName:   "kube_pod_status_ready",
			labels:       map[string]string{"namespace": "default", "pod": podName},
			podOwnerKind: kubernetes.DaemonSetKind,
			podOwnerName: "my-app",
			expectedTags: []string{},
		},
		// kube_replicaset_owner
		{
			name: "ReplicaSet owner of a Deployment",
			autoscaledWorkloads: map[types.EntityID][]string{
				types.NewKubernetesAutoscaledWorkloadEntityID("deployment", "default", "web"): {"kube_autoscaler_kind:horizontalpodautoscaler"},
			},
			metricName:   "kube_replicaset_owner",
			labels:       map[string]string{"namespace": "default", "owner_kind": "Deployment", "owner_name": "web"},
			expectedTags: []string{"kube_autoscaler_kind:horizontalpodautoscaler"},
		},
		{
			name: "ReplicaSet owner of an Argo Rollout",
			autoscaledWorkloads: map[types.EntityID][]string{
				types.NewKubernetesAutoscaledWorkloadEntityID("argo_rollout", "default", "web"): {"kube_autoscaler_kind:horizontalpodautoscaler"},
			},
			metricName:   "kube_replicaset_owner",
			labels:       map[string]string{"namespace": "default", "owner_kind": "Rollout", "owner_name": "web"},
			expectedTags: []string{"kube_autoscaler_kind:horizontalpodautoscaler"},
		},
		// Other kube_replicaset_* series, from the replicaset label
		{
			name: "ReplicaSet of an Argo Rollout",
			autoscaledWorkloads: map[types.EntityID][]string{
				types.NewKubernetesAutoscaledWorkloadEntityID("argo_rollout", "default", "web"): {"kube_autoscaler_kind:horizontalpodautoscaler"},
			},
			metricName:       "kube_replicaset_status_ready_replicas",
			labels:           map[string]string{"namespace": "default", "replicaset": "web-7f59c78c9b"},
			argoRolloutLabel: "7f59c78c9b",
			expectedTags:     []string{"kube_autoscaler_kind:horizontalpodautoscaler"},
		},
		{
			name: "ReplicaSet of a Deployment",
			autoscaledWorkloads: map[types.EntityID][]string{
				types.NewKubernetesAutoscaledWorkloadEntityID("deployment", "default", "web"): {"kube_autoscaler_kind:horizontalpodautoscaler"},
			},
			metricName:   "kube_replicaset_status_ready_replicas",
			labels:       map[string]string{"namespace": "default", "replicaset": "web-7f59c78c9b"},
			expectedTags: []string{"kube_autoscaler_kind:horizontalpodautoscaler"},
		},
		{
			name: "ReplicaSet of a Deployment with an autoscaled Argo Rollout of the same name",
			autoscaledWorkloads: map[types.EntityID][]string{
				types.NewKubernetesAutoscaledWorkloadEntityID("argo_rollout", "default", "web"): {"kube_autoscaler_kind:horizontalpodautoscaler"},
			},
			metricName:   "kube_replicaset_status_ready_replicas",
			labels:       map[string]string{"namespace": "default", "replicaset": "web-7f59c78c9b"},
			expectedTags: []string{},
		},
		// kube_deployment_* series
		{
			name: "Deployment",
			autoscaledWorkloads: map[types.EntityID][]string{
				types.NewKubernetesAutoscaledWorkloadEntityID("deployment", "default", "my-app"): {"kube_autoscaler_kind:horizontalpodautoscaler"},
			},
			metricName:   "kube_deployment_spec_replicas",
			labels:       map[string]string{"namespace": "default", "deployment": "my-app"},
			expectedTags: []string{"kube_autoscaler_kind:horizontalpodautoscaler"},
		},
		{
			name: "Deployment in another namespace with its own autoscaler",
			autoscaledWorkloads: map[types.EntityID][]string{
				types.NewKubernetesAutoscaledWorkloadEntityID("deployment", "default", "my-app"):  {"kube_autoscaler_kind:horizontalpodautoscaler"},
				types.NewKubernetesAutoscaledWorkloadEntityID("deployment", "other-ns", "my-app"): {"kube_autoscaler_kind:datadogpodautoscaler"},
			},
			metricName:   "kube_deployment_spec_replicas",
			labels:       map[string]string{"namespace": "other-ns", "deployment": "my-app"},
			expectedTags: []string{"kube_autoscaler_kind:datadogpodautoscaler"},
		},
		{
			name: "Deployment without autoscaler: no entity, no tags",
			autoscaledWorkloads: map[types.EntityID][]string{
				types.NewKubernetesAutoscaledWorkloadEntityID("deployment", "default", "my-app"): {"kube_autoscaler_kind:horizontalpodautoscaler"},
			},
			metricName:   "kube_deployment_spec_replicas",
			labels:       map[string]string{"namespace": "default", "deployment": "other-app"},
			expectedTags: []string{},
		},
		// kube_statefulset_* series
		{
			name: "StatefulSet",
			autoscaledWorkloads: map[types.EntityID][]string{
				types.NewKubernetesAutoscaledWorkloadEntityID("statefulset", "default", "my-sts"): {"kube_autoscaler_kind:verticalpodautoscaler"},
			},
			metricName:   "kube_statefulset_replicas",
			labels:       map[string]string{"namespace": "default", "statefulset": "my-sts"},
			expectedTags: []string{"kube_autoscaler_kind:verticalpodautoscaler"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := &KSMConfig{
				LabelsMapper: defaultLabelsMapper(),
				LabelJoins:   defaultLabelJoins(),
			}
			check := newKSMCheck(core.NewCheckBase(CheckName), config, newAutoscalerTagger(t, tt.autoscaledWorkloads), nil)
			check.processLabelJoins()

			labelJoiner := newLabelJoiner(config.labelJoins)
			labelJoiner.insertFamily(ksmstore.DDMetricsFam{
				Name: "kube_pod_labels",
				ListMetrics: []ksmstore.DDMetric{{Labels: ksmstore.LabelsFromMap(map[string]string{
					namespaceKey:         "default",
					"pod":                podName,
					argoRolloutLabelName: tt.argoRolloutLabel,
				})}},
			})
			labelJoiner.insertFamily(ksmstore.DDMetricsFam{
				Name: "kube_pod_info",
				ListMetrics: []ksmstore.DDMetric{{Labels: ksmstore.LabelsFromMap(map[string]string{
					namespaceKey:     "default",
					"pod":            podName,
					createdByKindKey: tt.podOwnerKind,
					createdByNameKey: tt.podOwnerName,
				})}},
			})
			labelJoiner.insertFamily(ksmstore.DDMetricsFam{
				Name: "kube_replicaset_labels",
				ListMetrics: []ksmstore.DDMetric{{Labels: ksmstore.LabelsFromMap(map[string]string{
					namespaceKey:         "default",
					replicaSetKey:        "web-7f59c78c9b",
					argoRolloutLabelName: tt.argoRolloutLabel,
				})}},
			})

			_, tagList := check.hostnameAndTags(tt.metricName, ksmstore.LabelsFromMap(tt.labels), labelJoiner, labelsMapperOverride(tt.metricName))
			assert.ElementsMatch(t, tt.expectedTags, filterAutoscalerTags(tagList))
		})
	}
}

// In node_kubelet mode on a node agent, the tags come from the autoscaler kinds
// of the pod in workloadmeta
func TestKSMCheck_hostnameAndTagsNodeKubeletAutoscalers(t *testing.T) {
	wmeta := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
		compcore.MockBundle(),
		workloadmetafxmock.MockModule(workloadmeta.NewParams()),
	))
	for _, pod := range testNodeKubeletPods() {
		wmeta.Set(pod)
	}

	config := &KSMConfig{
		LabelsMapper:      defaultLabelsMapper(),
		LabelJoins:        defaultLabelJoins(),
		PodCollectionMode: nodeKubeletPodCollection,
	}
	check := newKSMCheck(core.NewCheckBase(CheckName), config, taggerfxmock.SetupFakeTagger(t), wmeta)
	check.isRunningOnNodeAgent = true
	check.podAutoscalerTags, check.podOwnerAutoscalerTags = autoscalerTagsFromPods(wmeta.ListKubernetesPods())
	check.processLabelJoins()
	labelJoiner := newLabelJoiner(config.labelJoins)

	tests := []struct {
		name         string
		pod          string
		uid          string
		expectedTags []string
	}{
		{
			name:         "pod with an autoscaler",
			pod:          "web-7f59c78c9b-abcde",
			uid:          "web-uid",
			expectedTags: []string{"kube_autoscaler_kind:horizontalpodautoscaler"},
		},
		{
			name:         "pod without autoscalers",
			pod:          "plain-5c8d7b9f4-fghij",
			uid:          "plain-uid",
			expectedTags: []string{},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, tagList := check.hostnameAndTags("kube_pod_status_ready", ksmstore.LabelsFromMap(map[string]string{
				namespaceKey: "default",
				podKey:       test.pod,
				uidKey:       test.uid,
			}), labelJoiner, labelsMapperOverride("kube_pod_status_ready"))

			assert.ElementsMatch(t, test.expectedTags, filterAutoscalerTags(tagList))
		})
	}
}

// In node_kubelet mode on a node agent, aggregated series have no uid. They get
// the tags of their owner, from the autoscaler kinds of the pods in workloadmeta.
func TestProcessMetrics_NodeKubeletAggregatedAutoscalerTags(t *testing.T) {
	wmeta := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
		compcore.MockBundle(),
		workloadmetafxmock.MockModule(workloadmeta.NewParams()),
	))
	for _, pod := range testNodeKubeletPods() {
		wmeta.Set(pod)
	}

	metrics := map[string][]ksmstore.DDMetricsFam{
		"kube_pod_info": {
			{
				Name: "kube_pod_info",
				ListMetrics: []ksmstore.DDMetric{
					{
						Labels: ksmstore.LabelsFromMap(map[string]string{
							"namespace":       "default",
							"pod":             "web-7f59c78c9b-abcde",
							"uid":             "web-uid",
							"node":            "node-a",
							"created_by_kind": "ReplicaSet",
							"created_by_name": "web-7f59c78c9b",
						}),
						Val: 1,
					},
					{
						Labels: ksmstore.LabelsFromMap(map[string]string{
							"namespace":       "default",
							"pod":             "plain-5c8d7b9f4-fghij",
							"uid":             "plain-uid",
							"node":            "node-a",
							"created_by_kind": "ReplicaSet",
							"created_by_name": "plain-5c8d7b9f4",
						}),
						Val: 1,
					},
				},
			},
		},
		"kube_pod_container_resource_with_owner_tag_requests": {
			{
				Name: "kube_pod_container_resource_with_owner_tag_requests",
				ListMetrics: []ksmstore.DDMetric{
					{
						Labels: ksmstore.LabelsFromMap(map[string]string{
							"namespace":  "default",
							"pod":        "web-7f59c78c9b-abcde",
							"uid":        "web-uid",
							"container":  "app",
							"owner_kind": "Deployment",
							"owner_name": "web",
							"resource":   "cpu",
						}),
						Val: 0.1,
					},
					{
						Labels: ksmstore.LabelsFromMap(map[string]string{
							"namespace":  "default",
							"pod":        "plain-5c8d7b9f4-fghij",
							"uid":        "plain-uid",
							"container":  "app",
							"owner_kind": "Deployment",
							"owner_name": "plain",
							"resource":   "cpu",
						}),
						Val: 0.1,
					},
				},
			},
		},
	}

	check := newKSMCheck(
		core.NewCheckBase(CheckName),
		&KSMConfig{PodCollectionMode: nodeKubeletPodCollection},
		taggerfxmock.SetupFakeTagger(t),
		wmeta,
	)
	check.isRunningOnNodeAgent = true

	s := mocksender.NewMockSender(t, check.ID())
	s.SetupAcceptAll()
	check.processMetrics(s, metrics, newLabelJoiner(nil), time.Now())

	// Autoscaler tags of each emitted series, by metric name and Deployment
	autoscalerTags := map[string][]string{}
	for _, call := range s.Mock.Calls {
		if call.Method != "Gauge" {
			continue
		}
		name := call.Arguments.Get(0).(string)
		tagList := call.Arguments.Get(3).([]string)
		for _, deployment := range []string{"web", "plain"} {
			if slices.Contains(tagList, "kube_deployment:"+deployment) {
				autoscalerTags[name+" "+deployment] = filterAutoscalerTags(tagList)
			}
		}
	}

	assert.Equal(t, map[string][]string{
		"kubernetes_state.pod.count web":                       {"kube_autoscaler_kind:horizontalpodautoscaler"},
		"kubernetes_state.pod.count plain":                     {},
		"kubernetes_state.container.cpu_requested.total web":   {"kube_autoscaler_kind:horizontalpodautoscaler"},
		"kubernetes_state.container.cpu_requested.total plain": {},
	}, autoscalerTags)
}

// newAutoscalerTagger returns a fake tagger with the given autoscaled
// workload entities and their tags.
func newAutoscalerTagger(t *testing.T, autoscaledWorkloads map[types.EntityID][]string) taggermock.Mock {
	fakeTagger := taggerfxmock.SetupFakeTagger(t)
	for id, autoscalerTags := range autoscaledWorkloads {
		fakeTagger.SetTags(id, "workloadmeta-kubernetes_autoscaler", autoscalerTags, nil, nil, nil)
	}
	return fakeTagger
}

func filterAutoscalerTags(tagList []string) []string {
	res := []string{}
	for _, tag := range tagList {
		if strings.HasPrefix(tag, "kube_autoscaler_kind:") {
			res = append(res, tag)
		}
	}
	return res
}

// testNodeKubeletPods returns a pod of a Deployment with an HPA, and a pod of a
// Deployment without autoscalers
func testNodeKubeletPods() []*workloadmeta.KubernetesPod {
	return []*workloadmeta.KubernetesPod{
		{
			EntityID:        workloadmeta.EntityID{Kind: workloadmeta.KindKubernetesPod, ID: "web-uid"},
			EntityMeta:      workloadmeta.EntityMeta{Name: "web-7f59c78c9b-abcde", Namespace: "default"},
			Owners:          []workloadmeta.KubernetesPodOwner{{Kind: kubernetes.ReplicaSetKind, Name: "web-7f59c78c9b"}},
			AutoscalerKinds: []workloadmeta.AutoscalerKind{workloadmeta.AutoscalerKindHPA},
		},
		{
			EntityID:   workloadmeta.EntityID{Kind: workloadmeta.KindKubernetesPod, ID: "plain-uid"},
			EntityMeta: workloadmeta.EntityMeta{Name: "plain-5c8d7b9f4-fghij", Namespace: "default"},
			Owners:     []workloadmeta.KubernetesPodOwner{{Kind: kubernetes.ReplicaSetKind, Name: "plain-5c8d7b9f4"}},
		},
	}
}
