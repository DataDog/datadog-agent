// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver && test

package k8s

import (
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"

	model "github.com/DataDog/agent-payload/v5/process"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/collectors"
	utilTypes "github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/util"
	mockconfig "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/orchestrator"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes"
)

func TestHelmReleaseConfigMapCollector(t *testing.T) {
	const releasePayload = "H4sIAAAAAAAA/encoded-release"

	helmRelease := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "sh.helm.release.v1.my-app.v2",
			Namespace:         "namespace",
			UID:               "1a7d6c4e-0749-11e8-a2b8-000c29dea4f6",
			ResourceVersion:   "1220",
			CreationTimestamp: CreateTestTime(),
			Labels: map[string]string{
				"owner":   "helm",
				"name":    "my-app",
				"status":  "superseded",
				"version": "2",
			},
			Annotations: map[string]string{
				lastAppliedConfigAnnotation: `{"apiVersion":"v1","data":{"key":"value"},"kind":"ConfigMap"}`,
			},
			ManagedFields: []metav1.ManagedFieldsEntry{
				{Manager: "helm", Operation: metav1.ManagedFieldsOperationUpdate},
			},
		},
		Data: map[string]string{
			"release": releasePayload,
			"other":   "not-a-release",
		},
		BinaryData: map[string][]byte{"blob": []byte("binary")},
	}
	otherConfigMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "not-helm",
			Namespace:       "namespace",
			UID:             "2b8e7d5f-0749-11e8-a2b8-000c29dea4f6",
			ResourceVersion: "1221",
		},
		Data: map[string]string{"key": "value"},
	}

	orchestrator.KubernetesResourceCache.Flush()
	t.Cleanup(orchestrator.KubernetesResourceCache.Flush)

	collector := NewHelmReleaseConfigMapCollector()

	config := CollectorTestConfig{
		Resources:                  []runtime.Object{helmRelease, otherConfigMap},
		ExpectedResourcesListed:    1,
		ExpectedResourcesProcessed: 1,
		// Helm releases are manifest-only: the processor yields a nil metadata body, which is never sent.
		ExpectedMetadataMessages: 1,
		ExpectedManifestMessages: 1,
		AssertionsFn: func(t *testing.T, _ *collectors.CollectorRunConfig, result *collectors.CollectorRunResult) {
			assert.Nil(t, result.Result.MetadataMessages[0])

			// Only Helm ConfigMaps reach the informer cache, trimmed like regular ConfigMaps.
			cached, err := collector.lister.List(labels.Everything())
			require.NoError(t, err)
			require.Len(t, cached, 1)
			assert.Equal(t, helmRelease.Data, cached[0].Data)
			assert.Equal(t, helmRelease.BinaryData, cached[0].BinaryData)
			assert.Nil(t, cached[0].ManagedFields)
			assert.Equal(t, "-", cached[0].Annotations[lastAppliedConfigAnnotation])

			collectorManifest, ok := result.Result.ManifestMessages[0].(*model.CollectorManifest)
			require.True(t, ok)
			require.Len(t, collectorManifest.Manifests, 1)

			manifest := collectorManifest.Manifests[0]
			assert.Equal(t, int32(orchestrator.K8sConfigMap), manifest.Type)
			assert.Equal(t, string(helmRelease.UID), manifest.Uid)
			assert.Equal(t, helmRelease.ResourceVersion, manifest.ResourceVersion)

			var parsed map[string]interface{}
			require.NoError(t, yaml.Unmarshal(manifest.Content, &parsed))
			assert.Equal(t, "ConfigMap", parsed["kind"])
			assert.Equal(t, "v1", parsed["apiVersion"])
			assert.Equal(t, map[string]interface{}{"release": releasePayload, "other": "not-a-release"}, parsed["data"])
			assert.Contains(t, parsed, "binaryData")

			metadata, ok := parsed["metadata"].(map[string]interface{})
			require.True(t, ok)
			assert.Equal(t, "sh.helm.release.v1.my-app.v2", metadata["name"])
			assert.NotContains(t, metadata, "managedFields")
			annotations, ok := metadata["annotations"].(map[string]interface{})
			require.True(t, ok)
			assert.Equal(t, "-", annotations[lastAppliedConfigAnnotation])
		},
	}

	RunCollectorTest(t, config, collector)
}

// TestHelmReleaseConfigMapCollectorMetadata checks that Helm releases skip the manifest buffer and have their own
// message size budget.
func TestHelmReleaseConfigMapCollectorMetadata(t *testing.T) {
	mockconfig.New(t)

	helmMaxMessageBytes := 4500000
	expected := &collectors.CollectorMetadata{
		IsDefaultVersion:                     true,
		IsManifestProducer:                   true,
		SupportsTerminatedResourceCollection: true,
		Group:                                utilTypes.ConfigMapGroup,
		Version:                              utilTypes.ConfigMapVersion,
		Kind:                                 kubernetes.ConfigMapKind,
		Name:                                 utilTypes.HelmReleaseConfigMapName,
		NodeType:                             orchestrator.K8sConfigMap,
		MaxMessageBytes:                      &helmMaxMessageBytes,
	}
	if diff := cmp.Diff(expected, NewHelmReleaseConfigMapCollector().Metadata()); diff != "" {
		t.Errorf("unexpected metadata (-want +got):\n%s", diff)
	}
}

// TestHelmReleaseConfigMapMessageBudget checks that Helm releases are chunked with their own message size budget.
func TestHelmReleaseConfigMapMessageBudget(t *testing.T) {
	cfg := mockconfig.New(t)
	cfg.SetInTest("orchestrator_explorer.helm_releases.configmaps.max_message_bytes", 2000)

	release := func(version, dataSize int) *corev1.ConfigMap {
		return &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:            fmt.Sprintf("sh.helm.release.v1.my-app.v%d", version),
				Namespace:       "namespace",
				UID:             types.UID(fmt.Sprintf("uid-%d", version)),
				ResourceVersion: "1",
				Labels:          map[string]string{"owner": "helm", "name": "my-app", "version": strconv.Itoa(version)},
			},
			Data: map[string]string{"release": strings.Repeat("x", dataSize)},
		}
	}

	orchestrator.KubernetesResourceCache.Flush()
	t.Cleanup(orchestrator.KubernetesResourceCache.Flush)

	RunCollectorTest(t, CollectorTestConfig{
		// Each release fits the budget alone but not with another one.
		Resources:                  []runtime.Object{release(1, 1200), release(2, 1200), release(3, 1200)},
		ExpectedResourcesListed:    3,
		ExpectedResourcesProcessed: 3,
		ExpectedMetadataMessages:   3,
		ExpectedManifestMessages:   3,
		AssertionsFn: func(t *testing.T, _ *collectors.CollectorRunConfig, result *collectors.CollectorRunResult) {
			var uids [][]string
			for _, message := range result.Result.ManifestMessages {
				collectorManifest, ok := message.(*model.CollectorManifest)
				require.True(t, ok)
				var chunk []string
				for _, manifest := range collectorManifest.Manifests {
					chunk = append(chunk, manifest.Uid)
				}
				uids = append(uids, chunk)
			}
			assert.ElementsMatch(t, [][]string{{"uid-1"}, {"uid-2"}, {"uid-3"}}, uids)
		},
	}, NewHelmReleaseConfigMapCollector())
}
