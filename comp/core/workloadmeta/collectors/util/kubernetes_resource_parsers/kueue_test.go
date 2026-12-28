// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver && test

package kubernetesresourceparsers

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	gpuutil "github.com/DataDog/datadog-agent/pkg/util/gpu"
)

func TestKueueQueueParser(t *testing.T) {
	tests := []struct {
		name      string
		queueType workloadmeta.KueueQueueType
		obj       *unstructured.Unstructured
		expected  *workloadmeta.KubernetesKueueQueue
	}{
		{
			name:      "local queue",
			queueType: workloadmeta.KueueLocalQueue,
			obj: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"metadata": map[string]interface{}{
						"name":        "local-a",
						"namespace":   "team-a",
						"labels":      map[string]interface{}{"team": "a"},
						"annotations": map[string]interface{}{"owner": "batch"},
						"uid":         "uid-local-a",
					},
					"spec": map[string]interface{}{
						"clusterQueue": "cluster-a",
					},
				},
			},
			expected: &workloadmeta.KubernetesKueueQueue{
				EntityID: workloadmeta.EntityID{
					Kind: workloadmeta.KindKubernetesKueueQueue,
					ID:   "localqueue/team-a/local-a",
				},
				EntityMeta: workloadmeta.EntityMeta{
					Name:        "local-a",
					Namespace:   "team-a",
					Labels:      map[string]string{"team": "a"},
					Annotations: map[string]string{"owner": "batch"},
					UID:         "uid-local-a",
				},
				QueueType:        workloadmeta.KueueLocalQueue,
				ClusterQueueName: "cluster-a",
			},
		},
		{
			name:      "cluster queue",
			queueType: workloadmeta.KueueClusterQueue,
			obj: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"metadata": map[string]interface{}{
						"name": "cluster-a",
						"uid":  "uid-cluster-a",
					},
				},
			},
			expected: &workloadmeta.KubernetesKueueQueue{
				EntityID: workloadmeta.EntityID{
					Kind: workloadmeta.KindKubernetesKueueQueue,
					ID:   "clusterqueue//cluster-a",
				},
				EntityMeta: workloadmeta.EntityMeta{
					Name: "cluster-a",
					UID:  "uid-cluster-a",
				},
				QueueType:        workloadmeta.KueueClusterQueue,
				ClusterQueueName: "cluster-a",
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			parser, err := NewKueueQueueParser(test.queueType)
			assert.NoError(t, err)
			assert.Equal(t, test.expected, parser.Parse(test.obj))
		})
	}
}

func TestKueueResourceFlavorParser(t *testing.T) {
	obj := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"metadata": map[string]interface{}{
				"name":        "a100",
				"labels":      map[string]interface{}{"team": "ml"},
				"annotations": map[string]interface{}{"owner": "batch"},
				"uid":         "uid-a100",
			},
			"spec": map[string]interface{}{
				"nodeLabels": map[string]interface{}{
					"nvidia.com/gpu.product": "NVIDIA-A100-SXM4-40GB",
				},
			},
		},
	}

	expected := &workloadmeta.KubernetesKueueResourceFlavor{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindKubernetesKueueResourceFlavor,
			ID:   "a100",
		},
		EntityMeta: workloadmeta.EntityMeta{
			Name:        "a100",
			Labels:      map[string]string{"team": "ml"},
			Annotations: map[string]string{"owner": "batch"},
			UID:         "uid-a100",
		},
		NodeAffinityLabels: map[string]string{
			"nvidia.com/gpu.product": "NVIDIA-A100-SXM4-40GB",
		},
	}

	parser := NewKueueResourceFlavorParser(false)
	assert.Equal(t, expected, parser.Parse(obj))
}

func TestKueueResourceFlavorParserTopologyAwareScheduling(t *testing.T) {
	obj := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"metadata": map[string]interface{}{
				"name": "tas-flavor",
				"uid":  "uid-tas-flavor",
			},
			"spec": map[string]interface{}{
				"nodeLabels": map[string]interface{}{
					"cloud.provider.com/node-group": "tas-group",
				},
				"topologyName": "default",
				"tolerations": []interface{}{
					map[string]interface{}{
						"key":      "nvidia.com/gpu",
						"operator": "Exists",
						"effect":   "NoSchedule",
					},
					map[string]interface{}{
						"key":               "node.kubernetes.io/unreachable",
						"operator":          "Equal",
						"value":             "true",
						"effect":            "NoExecute",
						"tolerationSeconds": int64(300),
					},
					"malformed",
				},
			},
		},
	}
	tolerationSeconds := int64(300)

	expected := &workloadmeta.KubernetesKueueResourceFlavor{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindKubernetesKueueResourceFlavor,
			ID:   "tas-flavor",
		},
		EntityMeta: workloadmeta.EntityMeta{
			Name: "tas-flavor",
			UID:  "uid-tas-flavor",
		},
		NodeAffinityLabels: map[string]string{
			"cloud.provider.com/node-group": "tas-group",
		},
		TopologyName: "default",
		Tolerations: []workloadmeta.KubernetesPodToleration{
			{Key: "nvidia.com/gpu", Operator: "Exists", Effect: "NoSchedule"},
			{Key: "node.kubernetes.io/unreachable", Operator: "Equal", Value: "true", Effect: "NoExecute", TolerationSeconds: &tolerationSeconds},
		},
	}

	assert.Equal(t, expected, NewKueueResourceFlavorParser(true).Parse(obj))

	// Without gpu_topology, the ResourceFlavor entities are unchanged
	expected.TopologyName = ""
	expected.Tolerations = nil
	assert.Equal(t, expected, NewKueueResourceFlavorParser(false).Parse(obj))
}

func TestKueueTopologyParser(t *testing.T) {
	tests := []struct {
		name     string
		spec     map[string]interface{}
		expected []string
	}{
		{
			name: "levels keep their order",
			spec: map[string]interface{}{
				"levels": []interface{}{
					map[string]interface{}{"nodeLabel": "cloud.provider.com/topology-block"},
					map[string]interface{}{"nodeLabel": "cloud.provider.com/topology-rack"},
					map[string]interface{}{"nodeLabel": "kubernetes.io/hostname"},
				},
			},
			expected: []string{
				"cloud.provider.com/topology-block",
				"cloud.provider.com/topology-rack",
				"kubernetes.io/hostname",
			},
		},
		{
			name: "malformed levels are skipped",
			spec: map[string]interface{}{
				"levels": []interface{}{
					"not-a-map",
					map[string]interface{}{},
					map[string]interface{}{"nodeLabel": "cloud.provider.com/topology-rack"},
				},
			},
			expected: []string{"cloud.provider.com/topology-rack"},
		},
		{
			name:     "no levels",
			spec:     map[string]interface{}{},
			expected: nil,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			obj := &unstructured.Unstructured{
				Object: map[string]interface{}{
					"apiVersion": "kueue.x-k8s.io/v1beta2",
					"kind":       "Topology",
					"metadata": map[string]interface{}{
						"name":   "default",
						"labels": map[string]interface{}{"team": "ml"},
						"uid":    "uid-default",
					},
					"spec": test.spec,
				},
			}

			expected := &workloadmeta.KubernetesKueueTopology{
				EntityID: workloadmeta.EntityID{
					Kind: workloadmeta.KindKubernetesKueueTopology,
					ID:   "default",
				},
				EntityMeta: workloadmeta.EntityMeta{
					Name:   "default",
					Labels: map[string]string{"team": "ml"},
					UID:    "uid-default",
				},
				Levels: test.expected,
			}

			assert.Equal(t, expected, NewKueueTopologyParser().Parse(obj))
		})
	}
}

func TestKueueWorkloadParser(t *testing.T) {
	priority := int32(100)
	obj := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"metadata": map[string]interface{}{
				"name":              "job-sample-df83f",
				"namespace":         "team-a",
				"labels":            map[string]interface{}{"team": "a"},
				"annotations":       map[string]interface{}{"owner": "batch"},
				"uid":               "uid-workload",
				"creationTimestamp": "2026-10-14T14:00:00Z",
			},
			"spec": map[string]interface{}{
				"queueName":        "gpu",
				"priority":         int64(100),
				"priorityClassRef": map[string]interface{}{"name": "high"},
				"podSets": []interface{}{
					map[string]interface{}{
						"name": "driver",
						"template": map[string]interface{}{
							"metadata": map[string]interface{}{
								"labels": map[string]interface{}{
									"team":       "ml",
									"spark-role": "driver",
								},
								"annotations": map[string]interface{}{
									"owner": "platform",
									"note":  "driver",
								},
							},
						},
					},
					map[string]interface{}{
						"name": "executor",
						"template": map[string]interface{}{
							"metadata": map[string]interface{}{
								"labels": map[string]interface{}{
									"team":       "ml",
									"spark-role": "executor",
								},
								"annotations": map[string]interface{}{
									"owner": "platform",
									"note":  "executor",
								},
							},
						},
					},
				},
			},
			"status": map[string]interface{}{
				"conditions": []interface{}{
					map[string]interface{}{
						"type":               "QuotaReserved",
						"status":             "True",
						"reason":             "QuotaReserved",
						"message":            "Quota reserved in ClusterQueue team-a-gpu",
						"lastTransitionTime": "2026-10-14T14:01:00Z",
					},
					map[string]interface{}{"status": "True"},
				},
				"admission": map[string]interface{}{
					"clusterQueue": "team-a-gpu",
					"podSetAssignments": []interface{}{
						map[string]interface{}{
							"name": "main",
							"flavors": map[string]interface{}{
								"nvidia.com/gpu": "a100",
								"cpu":            "default",
							},
						},
					},
				},
			},
		},
	}

	expected := &workloadmeta.KubernetesKueueWorkload{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindKubernetesKueueWorkload,
			ID:   "team-a/job-sample-df83f",
		},
		EntityMeta: workloadmeta.EntityMeta{
			Name:        "job-sample-df83f",
			Namespace:   "team-a",
			Labels:      map[string]string{"team": "a"},
			Annotations: map[string]string{"owner": "batch"},
			UID:         "uid-workload",
		},
		QueueName:        "gpu",
		ClusterQueueName: "team-a-gpu",
		SchedulerEvents: &KueueWorkloadEvents{
			CreationTimestamp: time.Date(2026, 10, 14, 14, 0, 0, 0, time.UTC),
			Priority:          &priority,
			PriorityClassName: "high",
			Conditions: []KueueWorkloadCondition{
				{
					Type:               "QuotaReserved",
					Status:             "True",
					Reason:             "QuotaReserved",
					Message:            "Quota reserved in ClusterQueue team-a-gpu",
					LastTransitionTime: time.Date(2026, 10, 14, 14, 1, 0, 0, time.UTC),
				},
			},
		},
		PodTemplateLabels: map[string]string{
			"team": "ml",
		},
		PodTemplateAnnotations: map[string]string{
			"owner": "platform",
		},
		PodSetAssignments: []workloadmeta.KueuePodSetAssignment{
			{
				Name: "main",
				Flavors: map[string]string{
					"nvidia.com/gpu": "a100",
					"cpu":            "default",
				},
			},
		},
	}

	parser := NewKueueWorkloadParser(true, true, false)
	assert.Equal(t, expected, parser.Parse(obj))

	disabled := NewKueueWorkloadParser(false, true, false)
	expected.PodTemplateLabels = nil
	expected.PodTemplateAnnotations = nil
	assert.Equal(t, expected, disabled.Parse(obj))
}

func TestGenerateKueueQueueEntityID(t *testing.T) {
	tests := []struct {
		name        string
		queueType   workloadmeta.KueueQueueType
		namespace   string
		queueName   string
		expectedID  string
		expectedErr string
	}{
		{
			name:       "local queue",
			queueType:  workloadmeta.KueueLocalQueue,
			namespace:  "team-a",
			queueName:  "local-a",
			expectedID: "localqueue/team-a/local-a",
		},
		{
			name:       "cluster queue",
			queueType:  workloadmeta.KueueClusterQueue,
			namespace:  "ignored",
			queueName:  "cluster-a",
			expectedID: "clusterqueue//cluster-a",
		},
		{
			name:        "unsupported queue type",
			queueType:   workloadmeta.KueueQueueType("cohort"),
			namespace:   "team-a",
			queueName:   "cohort-a",
			expectedErr: `unsupported Kueue queue type "cohort"`,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			entityID, err := GenerateKueueQueueEntityID(test.queueType, test.namespace, test.queueName)
			if test.expectedErr != "" {
				assert.EqualError(t, err, test.expectedErr)
				assert.Empty(t, entityID)
				return
			}
			assert.NoError(t, err)
			assert.Equal(t, test.expectedID, entityID)
		})
	}
}

func TestNewKueueQueueParserUnsupportedQueueType(t *testing.T) {
	parser, err := NewKueueQueueParser(workloadmeta.KueueQueueType("cohort"))
	assert.EqualError(t, err, `unsupported Kueue queue type "cohort"`)
	assert.Nil(t, parser)
}

func TestKueueWorkloadParserDeprecatedPriorityClassName(t *testing.T) {
	obj := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"metadata": map[string]interface{}{"name": "wl", "namespace": "ns"},
			"spec":     map[string]interface{}{"priorityClassName": "legacy"},
		},
	}

	workload := NewKueueWorkloadParser(false, true, false).Parse(obj).(*workloadmeta.KubernetesKueueWorkload)

	events := workload.SchedulerEvents.(*KueueWorkloadEvents)
	assert.Equal(t, "legacy", events.PriorityClassName)
	assert.Nil(t, events.Priority)
	assert.True(t, events.CreationTimestamp.IsZero())
	assert.Empty(t, events.Conditions)
}

func TestParseRFC3339(t *testing.T) {
	assert.True(t, parseTime("").IsZero())
	assert.True(t, parseTime("yesterday").IsZero(), "a malformed value gives the zero time")
	assert.Equal(t, time.Date(2026, 11, 19, 10, 0, 0, 0, time.UTC), parseTime("2026-11-19T10:00:00Z"))
}

func TestKueueWorkloadParserWithoutEventsLeavesOutConditions(t *testing.T) {
	obj := &unstructured.Unstructured{Object: map[string]interface{}{
		"metadata": map[string]interface{}{"name": "job-1", "namespace": "team-a", "uid": "uid-1"},
		"status": map[string]interface{}{
			"conditions": []interface{}{
				map[string]interface{}{"type": "Admitted", "status": "True", "lastTransitionTime": "2026-11-19T10:00:00Z"},
			},
		},
	}}

	with := NewKueueWorkloadParser(false, true, false).Parse(obj).(*workloadmeta.KubernetesKueueWorkload)
	assert.Len(t, with.SchedulerEvents.(*KueueWorkloadEvents).Conditions, 1)

	without := NewKueueWorkloadParser(false, false, false).Parse(obj).(*workloadmeta.KubernetesKueueWorkload)
	assert.Nil(t, without.SchedulerEvents)
}

func TestKueueWorkloadParserGoodput(t *testing.T) {
	obj := &unstructured.Unstructured{Object: map[string]interface{}{
		"metadata": map[string]interface{}{"name": "job-1", "namespace": "team-a", "uid": "uid-1"},
		"spec": map[string]interface{}{
			"active": false,
			"podSets": []interface{}{
				map[string]interface{}{
					"name":  "workers",
					"count": int64(4),
					"template": map[string]interface{}{"spec": map[string]interface{}{
						"nodeSelector": map[string]interface{}{"nvidia.com/gpu.product": "NVIDIA-A100-SXM4-80GB"},
						"containers": []interface{}{map[string]interface{}{
							"name":  "trainer",
							"image": "trainer:latest",
							"env":   []interface{}{map[string]interface{}{"name": "KEPT", "value": "no"}},
							"resources": map[string]interface{}{
								"limits": map[string]interface{}{"nvidia.com/gpu": "2"},
							},
						}},
					}},
				},
				// A pod set without a count has one pod.
				map[string]interface{}{"name": "launcher", "template": map[string]interface{}{"spec": map[string]interface{}{
					"containers": []interface{}{map[string]interface{}{"name": "launcher"}},
				}}},
			},
		},
		"status": map[string]interface{}{
			"admission": map[string]interface{}{"podSetAssignments": []interface{}{
				map[string]interface{}{"name": "workers", "count": int64(3)},
			}},
			"reclaimablePods": []interface{}{map[string]interface{}{"name": "workers", "count": int64(1)}},
		},
	}}

	workload := NewKueueWorkloadParser(false, false, true).Parse(obj).(*workloadmeta.KubernetesKueueWorkload)

	goodput := workload.SchedulerEvents.(*KueueWorkloadEvents).Goodput
	require.NotNil(t, goodput)
	assert.True(t, goodput.Inactive)
	assert.Empty(t, goodput.ParseError)
	assert.Equal(t, map[string]int32{"workers": 3}, goodput.AdmittedCounts)
	assert.Equal(t, map[string]int32{"workers": 1}, goodput.ReclaimablePods)
	require.Len(t, goodput.PodSets, 2)
	assert.Equal(t, []KueuePodSet{
		{Name: "workers", Count: 4, GPUsPerPod: 2, GPUModel: "a100"},
		{Name: "launcher", Count: 1},
	}, goodput.PodSets)

	withoutGoodput := NewKueueWorkloadParser(false, true, false).Parse(obj).(*workloadmeta.KubernetesKueueWorkload)
	assert.Nil(t, withoutGoodput.SchedulerEvents.(*KueueWorkloadEvents).Goodput)
}

func TestKueueWorkloadParserGoodputReportsAnUnreadableTemplate(t *testing.T) {
	obj := &unstructured.Unstructured{Object: map[string]interface{}{
		"metadata": map[string]interface{}{"name": "job-1", "namespace": "team-a"},
		"spec": map[string]interface{}{"podSets": []interface{}{map[string]interface{}{
			"name": "main",
			"template": map[string]interface{}{"spec": map[string]interface{}{
				"containers": []interface{}{map[string]interface{}{
					"resources": map[string]interface{}{"limits": map[string]interface{}{"nvidia.com/gpu": "two"}},
				}},
			}},
		}}},
	}}

	goodput := NewKueueWorkloadParser(false, false, true).Parse(obj).(*workloadmeta.KubernetesKueueWorkload).SchedulerEvents.(*KueueWorkloadEvents).Goodput

	assert.NotEmpty(t, goodput.ParseError)
	assert.Empty(t, goodput.PodSets)
}

func TestTemplateGPUs(t *testing.T) {
	container := func(gpus interface{}, restartPolicy string) interface{} {
		c := map[string]interface{}{"resources": map[string]interface{}{"limits": map[string]interface{}{"nvidia.com/gpu": gpus}}}
		if restartPolicy != "" {
			c["restartPolicy"] = restartPolicy
		}
		return c
	}
	affinity := func(terms ...[]interface{}) map[string]interface{} {
		var selectorTerms []interface{}
		for _, values := range terms {
			selectorTerms = append(selectorTerms, map[string]interface{}{"matchExpressions": []interface{}{
				map[string]interface{}{"key": gpuutil.GFDProductLabel, "operator": "In", "values": values},
			}})
		}
		return map[string]interface{}{"nodeAffinity": map[string]interface{}{
			"requiredDuringSchedulingIgnoredDuringExecution": map[string]interface{}{"nodeSelectorTerms": selectorTerms},
		}}
	}
	tests := []struct {
		name      string
		spec      map[string]interface{}
		wantGPUs  float64
		wantModel string
	}{
		{"containers add up, as strings or numbers", map[string]interface{}{"containers": []interface{}{container("2", ""), container(int64(1), "")}}, 3, ""},
		{"request wins over the limit", map[string]interface{}{"containers": []interface{}{map[string]interface{}{"resources": map[string]interface{}{
			"requests": map[string]interface{}{"amd.com/gpu": "1"}, "limits": map[string]interface{}{"amd.com/gpu": "1"},
		}}}}, 1, ""},
		{"an init container larger than the app", map[string]interface{}{
			"initContainers": []interface{}{container("4", "")}, "containers": []interface{}{container("1", "")},
		}, 4, ""},
		{"sidecars run next to the app and later init containers", map[string]interface{}{
			"initContainers": []interface{}{container("1", "Always"), container("2", "")}, "containers": []interface{}{container("1", "")},
		}, 3, ""},
		{"node selector", map[string]interface{}{"nodeSelector": map[string]interface{}{gpuutil.GFDProductLabel: "NVIDIA-A100-SXM4-80GB"}}, 0, "a100"},
		{"affinity", map[string]interface{}{"affinity": affinity([]interface{}{"NVIDIA-H100-80GB-HBM3"})}, 0, "h100"},
		{"affinity with several models", map[string]interface{}{"affinity": affinity([]interface{}{"NVIDIA-A100-SXM4-80GB", "NVIDIA-H100-80GB-HBM3"})}, 0, ""},
		{"terms with different models", map[string]interface{}{"affinity": affinity([]interface{}{"NVIDIA-A100-SXM4-80GB"}, []interface{}{"NVIDIA-H100-80GB-HBM3"})}, 0, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gpus, model, err := templateGPUs(tt.spec)
			require.NoError(t, err)
			assert.Equal(t, tt.wantGPUs, gpus)
			assert.Equal(t, tt.wantModel, model)
		})
	}

	_, _, err := templateGPUs(map[string]interface{}{"containers": []interface{}{container("-1", "")}})
	assert.Error(t, err, "a negative request is not counted")
}
