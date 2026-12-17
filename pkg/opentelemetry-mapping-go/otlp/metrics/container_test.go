// Copyright The OpenTelemetry Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package metrics

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/component/componenttest"
	"go.opentelemetry.io/collector/pdata/pmetric"
	"go.uber.org/zap"

	"github.com/DataDog/datadog-agent/pkg/opentelemetry-mapping-go/otlp/attributes"
)

type tagSetCall struct {
	metricSuffix string
	tags         []string
}

type mockContainerConsumer struct {
	mockFullConsumer
	hosts       []string
	tagSetCalls []tagSetCall
}

func (c *mockContainerConsumer) ConsumeHost(host string) {
	c.hosts = append(c.hosts, host)
}

func (c *mockContainerConsumer) ConsumeTagSet(metricSuffix string, tags []string) {
	c.tagSetCalls = append(c.tagSetCalls, tagSetCall{metricSuffix, tags})
}

func (c *mockContainerConsumer) containerTagSets() [][]string {
	var sets [][]string
	for _, call := range c.tagSetCalls {
		if call.metricSuffix == "container" {
			sets = append(sets, call.tags)
		}
	}
	return sets
}

// containerMetrics builds one ResourceMetrics per attribute map, each with a
// single gauge, so every resource counts as having non-APM metrics.
func containerMetrics(resources ...map[string]string) pmetric.Metrics {
	md := pmetric.NewMetrics()
	for _, resourceAttrs := range resources {
		rm := md.ResourceMetrics().AppendEmpty()
		for key, value := range resourceAttrs {
			rm.Resource().Attributes().PutStr(key, value)
		}
		metric := rm.ScopeMetrics().AppendEmpty().Metrics().AppendEmpty()
		metric.SetName("container.cpu.usage")
		metric.SetEmptyGauge().DataPoints().AppendEmpty().SetIntValue(1)
	}
	return md
}

func containerTranslators(t *testing.T) map[string]Provider {
	t.Helper()
	settings := componenttest.NewNopTelemetrySettings()
	attributesTranslator, err := attributes.NewTranslator(settings)
	require.NoError(t, err)
	fallback := WithFallbackSourceProvider(testProvider(fallbackHostname))
	minimal, err := NewMinimalTranslator(zap.NewNop(), attributesTranslator, fallback)
	require.NoError(t, err)
	return map[string]Provider{
		"full":    NewTestTranslator(t, fallback),
		"minimal": minimal,
	}
}

func TestContainerRunningMetricIdentity(t *testing.T) {
	tests := []struct {
		name  string
		attrs map[string]string
		want  [][]string
	}{
		{
			name: "container.id present",
			attrs: map[string]string{
				"host":               "node-1",
				"container.id":       "abc123",
				"k8s.pod.uid":        "pod-uid-1",
				"k8s.container.name": "app",
			},
			want: [][]string{{"container_id:abc123", "pod_uid:pod-uid-1", "kube_container_name:app", "host:node-1"}},
		},
		{
			name: "container.id only",
			attrs: map[string]string{
				"host":         "node-1",
				"container.id": "abc123",
			},
			want: [][]string{{"container_id:abc123", "host:node-1"}},
		},
		{
			name: "fallback only",
			attrs: map[string]string{
				"host":               "node-1",
				"k8s.pod.uid":        "pod-uid-1",
				"k8s.container.name": "app",
			},
			want: [][]string{{"pod_uid:pod-uid-1", "kube_container_name:app", "host:node-1"}},
		},
		{
			name: "empty container.id uses fallback",
			attrs: map[string]string{
				"host":               "node-1",
				"container.id":       "",
				"k8s.pod.uid":        "pod-uid-1",
				"k8s.container.name": "app",
			},
			want: [][]string{{"pod_uid:pod-uid-1", "kube_container_name:app", "host:node-1"}},
		},
		{
			name: "pod resource without container name",
			attrs: map[string]string{
				"host":        "node-1",
				"k8s.pod.uid": "pod-uid-1",
			},
		},
		{
			name: "container name without pod uid",
			attrs: map[string]string{
				"host":               "node-1",
				"k8s.container.name": "app",
			},
		},
		{
			name:  "no container attributes",
			attrs: map[string]string{"host": "node-1"},
		},
	}

	for translatorName, translator := range containerTranslators(t) {
		for _, tt := range tests {
			t.Run(translatorName+"/"+tt.name, func(t *testing.T) {
				consumer := &mockContainerConsumer{}
				_, err := translator.MapMetrics(t.Context(), containerMetrics(tt.attrs), consumer, nil)
				require.NoError(t, err)

				assert.Equal(t, tt.want, consumer.containerTagSets())
				// The host is still consumed, with or without a container.
				assert.Equal(t, []string{"node-1"}, consumer.hosts)
			})
		}
	}
}

func TestContainerRunningMetricHostBranches(t *testing.T) {
	container := map[string]string{"container.id": "abc123"}
	tests := []struct {
		name     string
		hostAttr map[string]string
		wantHost string
	}{
		{
			name:     "host",
			hostAttr: map[string]string{"host": "literal-host", "datadog.host.name": "custom-host"},
			wantHost: "literal-host",
		},
		{
			name:     "datadog.host.name",
			hostAttr: map[string]string{"datadog.host.name": "custom-host", "k8s.node.name": "node-1"},
			wantHost: "custom-host",
		},
		{
			name:     "cloud provider",
			hostAttr: map[string]string{"cloud.provider": "aws", "host.id": "i-0123456789", "k8s.node.name": "node-1"},
			wantHost: "i-0123456789",
		},
		{
			name:     "k8s.node.name with cluster name",
			hostAttr: map[string]string{"k8s.node.name": "node-1", "k8s.cluster.name": "cluster-1", "host.id": "host-id"},
			wantHost: "node-1-cluster-1",
		},
		{
			name:     "host.id",
			hostAttr: map[string]string{"host.id": "host-id", "host.name": "host-name"},
			wantHost: "host-id",
		},
		{
			name:     "host.name",
			hostAttr: map[string]string{"host.name": "host-name"},
			wantHost: "host-name",
		},
		{
			name:     "fallback source provider",
			hostAttr: map[string]string{},
			wantHost: fallbackHostname,
		},
	}

	for translatorName, translator := range containerTranslators(t) {
		for _, tt := range tests {
			t.Run(translatorName+"/"+tt.name, func(t *testing.T) {
				attrs := map[string]string{}
				for k, v := range container {
					attrs[k] = v
				}
				for k, v := range tt.hostAttr {
					attrs[k] = v
				}
				consumer := &mockContainerConsumer{}
				_, err := translator.MapMetrics(t.Context(), containerMetrics(attrs), consumer, nil)
				require.NoError(t, err)

				// The container is paired with the same host the resource is attributed to.
				assert.Equal(t, []string{tt.wantHost}, consumer.hosts)
				assert.Equal(t, [][]string{{"container_id:abc123", "host:" + tt.wantHost}}, consumer.containerTagSets())
			})
		}
	}
}

func TestContainerRunningMetricSkipsServerlessSources(t *testing.T) {
	container := map[string]string{
		"container.id":       "abc123",
		"k8s.pod.uid":        "pod-uid-1",
		"k8s.container.name": "app",
	}
	tests := []struct {
		name  string
		attrs map[string]string
	}{
		{
			name: "ECS Fargate",
			attrs: map[string]string{
				"cloud.provider":     "aws",
				"aws.ecs.launchtype": "fargate",
				"aws.ecs.task.arn":   "arn:aws:ecs:us-east-1:123456789012:task/cluster/abc",
			},
		},
		{
			name: "AWS Lambda",
			attrs: map[string]string{
				"cloud.provider": "aws",
				"cloud.platform": "aws_lambda",
				"faas.id":        "arn:aws:lambda:us-east-1:123456789012:function:orders",
			},
		},
		{
			name: "Azure Container Apps",
			attrs: map[string]string{
				"cloud.platform":                  "azure.container_apps",
				"cloud.account.id":                "subscription-1",
				"azure.resource_group.name":       "resource-group-1",
				"service.name":                    "container-app-1",
				"azure.container_app.instance.id": "replica-1",
			},
		},
		{
			name: "Azure App Service",
			attrs: map[string]string{
				"cloud.platform":                "azure.app_service",
				"cloud.account.id":              "subscription-1",
				"azure.resource_group.name":     "resource-group-1",
				"service.name":                  "app-1",
				"azure.app_service.instance.id": "instance-1",
			},
		},
		{
			name: "Azure Functions",
			attrs: map[string]string{
				"cloud.platform":            "azure.functions",
				"cloud.account.id":          "subscription-1",
				"azure.resource_group.name": "resource-group-1",
				"service.name":              "function-app-1",
				"faas.instance":             "instance-1",
			},
		},
		{
			name: "GCP Cloud Run",
			attrs: map[string]string{
				"cloud.provider":    "gcp",
				"cloud.platform":    "gcp_cloud_run",
				"cloud.resource_id": "//run.googleapis.com/projects/project-1/locations/us-central1/services/my-service",
				"faas.instance":     "instance-1",
			},
		},
		{
			name: "GCP Cloud Run functions",
			attrs: map[string]string{
				"cloud.provider":    "gcp",
				"cloud.platform":    "gcp_cloud_functions",
				"cloud.resource_id": "//cloudfunctions.googleapis.com/projects/project-1/locations/us-central1/functions/my-service",
				"faas.instance":     "instance-1",
			},
		},
		{
			name: "GCP Cloud Run jobs",
			attrs: map[string]string{
				"cloud.provider":              "gcp",
				"cloud.platform":              "gcp_cloud_run",
				"cloud.resource_id":           "//run.googleapis.com/projects/project-1/locations/us-central1/jobs/daily-job",
				"faas.instance":               "instance-1",
				"gcp.cloud_run.job.execution": "daily-job-abc",
			},
		},
		{
			name: "GKE Autopilot",
			attrs: map[string]string{
				"cloud.provider":   "gcp",
				"cloud.platform":   "gcp_kubernetes_engine",
				"cloud.account.id": "project-1",
				"k8s.cluster.name": "autopilot-cluster",
				"host.name":        "gk3-autopilot-cluster-pool-abc",
			},
		},
	}

	for translatorName, translator := range containerTranslators(t) {
		for _, tt := range tests {
			t.Run(translatorName+"/"+tt.name, func(t *testing.T) {
				attrs := map[string]string{}
				for k, v := range container {
					attrs[k] = v
				}
				for k, v := range tt.attrs {
					attrs[k] = v
				}
				consumer := &mockContainerConsumer{}
				_, err := translator.MapMetrics(t.Context(), containerMetrics(attrs), consumer, nil)
				require.NoError(t, err)

				// No host means the resource resolved to its serverless source.
				assert.Empty(t, consumer.hosts)
				assert.Empty(t, consumer.containerTagSets())
			})
		}
	}
}

func TestContainerRunningMetricOncePerResource(t *testing.T) {
	for translatorName, translator := range containerTranslators(t) {
		t.Run(translatorName, func(t *testing.T) {
			consumer := &mockContainerConsumer{}
			_, err := translator.MapMetrics(t.Context(), containerMetrics(
				map[string]string{"host": "node-1", "container.id": "abc123"},
				map[string]string{"host": "node-1", "container.id": "def456"},
				map[string]string{"host": "node-1"},
			), consumer, nil)
			require.NoError(t, err)

			assert.Equal(t, [][]string{
				{"container_id:abc123", "host:node-1"},
				{"container_id:def456", "host:node-1"},
			}, consumer.containerTagSets())
		})
	}
}

func TestContainerRunningMetricNotEmittedForAPMOnlyResources(t *testing.T) {
	for translatorName, translator := range containerTranslators(t) {
		t.Run(translatorName, func(t *testing.T) {
			md := pmetric.NewMetrics()
			rm := md.ResourceMetrics().AppendEmpty()
			rm.Resource().Attributes().PutStr("host", "node-1")
			rm.Resource().Attributes().PutStr("container.id", "abc123")
			metric := rm.ScopeMetrics().AppendEmpty().Metrics().AppendEmpty()
			metric.SetName("process.runtime.go.goroutines")
			metric.SetEmptyGauge().DataPoints().AppendEmpty().SetIntValue(1)

			consumer := &mockContainerConsumer{}
			_, err := translator.MapMetrics(t.Context(), md, consumer, nil)
			require.NoError(t, err)

			assert.Empty(t, consumer.hosts)
			assert.Empty(t, consumer.containerTagSets())
		})
	}
}
