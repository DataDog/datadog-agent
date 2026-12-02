// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2023-present Datadog, Inc.

//go:build kubeapiserver

package util

import (
	"testing"

	"github.com/stretchr/testify/assert"

	taggertypes "github.com/DataDog/datadog-agent/comp/core/tagger/types"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
)

func TestGenerateKubeMetadataEntityID(t *testing.T) {
	tests := []struct {
		name         string
		group        string
		namespace    string
		resourceType string
		resourceName string
		expectedID   workloadmeta.KubeMetadataEntityID
	}{
		{
			name:         "namespace scoped resource",
			group:        "apps",
			namespace:    "default",
			resourceType: "deployments",
			resourceName: "app",
			expectedID:   "apps/deployments/default/app",
		},
		{
			name:         "cluster scoped resource",
			group:        "",
			namespace:    "",
			resourceType: "nodes",
			resourceName: "foo-node",
			expectedID:   "/nodes//foo-node",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(tt *testing.T) {
			assert.Equal(tt, test.expectedID, GenerateKubeMetadataEntityID(test.group, test.resourceType, test.namespace, test.resourceName))
		})
	}

}

func TestParseKubeMetadataEntityID(t *testing.T) {
	tests := []struct {
		name              string
		entityID          workloadmeta.KubeMetadataEntityID
		expectedGroup     string
		expectedName      string
		expectedNamespace string
		expectedResource  string
		expectError       bool
	}{
		{
			name:              "namespace scoped resource",
			expectedGroup:     "apps",
			expectedNamespace: "default",
			expectedResource:  "deployments",
			expectedName:      "app",
			entityID:          "apps/deployments/default/app",
			expectError:       false,
		},
		{
			name:              "cluster scoped resource",
			expectedGroup:     "",
			expectedNamespace: "",
			expectedResource:  "nodes",
			expectedName:      "foo-node",
			entityID:          GenerateKubeMetadataEntityID("", "nodes", "", "foo-node"),
			expectError:       false,
		},
		{
			name:              "malformatted id",
			expectedGroup:     "",
			expectedNamespace: "",
			expectedResource:  "",
			expectedName:      "",
			entityID:          "mal//formatted//id",
			expectError:       true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(tt *testing.T) {
			group, resource, namespace, name, err := ParseKubeMetadataEntityID(test.entityID)
			if test.expectError {
				assert.Error(tt, err)
			} else {
				assert.NoError(tt, err)
			}

			assert.Equal(tt, group, test.expectedGroup)
			assert.Equal(tt, name, test.expectedName)
			assert.Equal(tt, namespace, test.expectedNamespace)
			assert.Equal(tt, resource, test.expectedResource)
		})
	}

}

var kubeMetadataEntityIDSink workloadmeta.KubeMetadataEntityID

func BenchmarkGenerateKubeMetadataEntityID(b *testing.B) {
	name := b.Name()
	b.ReportAllocs()
	for b.Loop() {
		kubeMetadataEntityIDSink = GenerateKubeMetadataEntityID("apps", "deployments", "default", name)
	}
}

func TestBuildKubernetesTaggerEntityID(t *testing.T) {
	for _, tc := range []struct {
		name                                           string
		group, kind, resource, namespace, objName, uid string
		expected                                       taggertypes.EntityID
	}{
		{
			name: "pod",
			kind: "Pod", resource: "pods", namespace: "default", objName: "web", uid: "uid",
			expected: taggertypes.NewEntityID(taggertypes.KubernetesPodUID, "uid"),
		},
		{
			name:  "deployment",
			group: "apps", kind: "Deployment", resource: "deployments", namespace: "default", objName: "web",
			expected: taggertypes.NewEntityID(taggertypes.KubernetesDeployment, "default/web"),
		},
		{
			name: "node",
			kind: "Node", resource: "nodes", objName: "node-1",
			expected: taggertypes.NewEntityID(taggertypes.KubernetesNode, "node-1"),
		},
		{
			name:  "namespaced resource",
			group: "rbac.authorization.k8s.io", kind: "Role", resource: "roles", namespace: "default", objName: "reader",
			expected: taggertypes.NewEntityID(taggertypes.KubernetesMetadata, "rbac.authorization.k8s.io/roles/default/reader"),
		},
		{
			name: "deployment without an API version",
			kind: "Deployment", namespace: "default", objName: "web",
			expected: taggertypes.NewEntityID(taggertypes.KubernetesDeployment, "default/web"),
		},
		{
			name:  "custom resource with the kind of a node",
			group: "infra.example.com", kind: "Node", resource: "nodes", objName: "node-1",
			expected: taggertypes.NewEntityID(taggertypes.KubernetesMetadata, "infra.example.com/nodes//node-1"),
		},
		{
			name:  "custom resource with the kind of a deployment",
			group: "example.com", kind: "Deployment", resource: "deployments", namespace: "default", objName: "web",
			expected: taggertypes.NewEntityID(taggertypes.KubernetesMetadata, "example.com/deployments/default/web"),
		},
		{
			name:  "legacy extensions deployment",
			group: "extensions", kind: "Deployment", resource: "deployments", namespace: "default", objName: "web",
			expected: taggertypes.NewEntityID(taggertypes.KubernetesDeployment, "default/web"),
		},
		{
			name:  "kueue local queue",
			group: "kueue.x-k8s.io", kind: "LocalQueue", resource: "localqueues", namespace: "team-a", objName: "local-a",
			expected: taggertypes.NewEntityID(taggertypes.KubernetesKueueQueue, "localqueue/team-a/local-a"),
		},
		{
			name:  "kueue cluster queue",
			group: "kueue.x-k8s.io", kind: "ClusterQueue", resource: "clusterqueues", objName: "cluster-a",
			expected: taggertypes.NewEntityID(taggertypes.KubernetesKueueQueue, "clusterqueue//cluster-a"),
		},
		{
			name:  "kueue resource flavor",
			group: "kueue.x-k8s.io", kind: "ResourceFlavor", resource: "resourceflavors", objName: "a100",
			expected: taggertypes.NewEntityID(taggertypes.KueueResourceFlavor, "a100"),
		},
		{
			name:  "kueue workload",
			group: "kueue.x-k8s.io", kind: "Workload", resource: "workloads", namespace: "team-a", objName: "job-1",
			expected: taggertypes.NewEntityID(taggertypes.KueueWorkload, "team-a/job-1"),
		},
		{
			name:  "custom resource with the kind of a kueue workload",
			group: "example.com", kind: "Workload", resource: "workloads", namespace: "team-a", objName: "job-1",
			expected: taggertypes.NewEntityID(taggertypes.KubernetesMetadata, "example.com/workloads/team-a/job-1"),
		},
		{
			name: "cluster-scoped resource",
			kind: "Namespace", resource: "namespaces", objName: "default",
			expected: taggertypes.NewEntityID(taggertypes.KubernetesMetadata, "/namespaces//default"),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.expected, BuildKubernetesTaggerEntityID(tc.group, tc.kind, tc.resource, tc.namespace, tc.objName, tc.uid))
		})
	}
}

func TestHasDedicatedTaggerEntity(t *testing.T) {
	type object struct{ group, kind string }
	expected := map[object]bool{
		{"", "Pod"}:                           true,
		{"", "Deployment"}:                    true,
		{"apps", "Deployment"}:                true,
		{"", "Node"}:                          true,
		{"kueue.x-k8s.io", "Workload"}:        true,
		{"infra.example.com", "Node"}:         false,
		{"rbac.authorization.k8s.io", "Role"}: false,
		{"", "Namespace"}:                     false,
	}
	actual := make(map[object]bool, len(expected))
	for o := range expected {
		actual[o] = HasDedicatedTaggerEntity(o.group, o.kind)
	}
	assert.Equal(t, expected, actual)
}
