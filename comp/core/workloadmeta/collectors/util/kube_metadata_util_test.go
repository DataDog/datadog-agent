// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2023-present Datadog, Inc.

//go:build kubeapiserver

package util

import (
	"testing"

	"github.com/stretchr/testify/assert"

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

func TestKubernetesObjectEntityID(t *testing.T) {
	for _, tc := range []struct {
		name                                           string
		group, kind, resource, namespace, objName, uid string
		expected                                       workloadmeta.EntityID
	}{
		{
			name: "pod",
			kind: "Pod", resource: "pods", namespace: "default", objName: "web", uid: "uid",
			expected: workloadmeta.EntityID{Kind: workloadmeta.KindKubernetesPod, ID: "uid"},
		},
		{
			name:  "deployment",
			group: "apps", kind: "Deployment", resource: "deployments", namespace: "default", objName: "web",
			expected: workloadmeta.EntityID{Kind: workloadmeta.KindKubernetesDeployment, ID: "default/web"},
		},
		{
			name: "node",
			kind: "Node", resource: "nodes", objName: "node-1",
			expected: workloadmeta.EntityID{Kind: workloadmeta.KindKubernetesNode, ID: "node-1"},
		},
		{
			name:  "namespaced resource",
			group: "rbac.authorization.k8s.io", kind: "Role", resource: "roles", namespace: "default", objName: "reader",
			expected: workloadmeta.EntityID{Kind: workloadmeta.KindKubernetesMetadata, ID: "rbac.authorization.k8s.io/roles/default/reader"},
		},
		{
			name: "deployment without an API version",
			kind: "Deployment", namespace: "default", objName: "web",
			expected: workloadmeta.EntityID{Kind: workloadmeta.KindKubernetesDeployment, ID: "default/web"},
		},
		{
			name:  "custom resource with the kind of a node",
			group: "infra.example.com", kind: "Node", resource: "nodes", objName: "node-1",
			expected: workloadmeta.EntityID{Kind: workloadmeta.KindKubernetesMetadata, ID: "infra.example.com/nodes//node-1"},
		},
		{
			name:  "custom resource with the kind of a deployment",
			group: "example.com", kind: "Deployment", resource: "deployments", namespace: "default", objName: "web",
			expected: workloadmeta.EntityID{Kind: workloadmeta.KindKubernetesMetadata, ID: "example.com/deployments/default/web"},
		},
		{
			name:  "legacy extensions deployment",
			group: "extensions", kind: "Deployment", resource: "deployments", namespace: "default", objName: "web",
			expected: workloadmeta.EntityID{Kind: workloadmeta.KindKubernetesDeployment, ID: "default/web"},
		},
		{
			name:  "kueue workload",
			group: "kueue.x-k8s.io", kind: "Workload", resource: "workloads", namespace: "team-a", objName: "job-1",
			expected: workloadmeta.EntityID{Kind: workloadmeta.KindKubernetesMetadata, ID: "kueue.x-k8s.io/workloads/team-a/job-1"},
		},
		{
			name: "cluster-scoped resource",
			kind: "Namespace", resource: "namespaces", objName: "default",
			expected: workloadmeta.EntityID{Kind: workloadmeta.KindKubernetesMetadata, ID: "/namespaces//default"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.expected, KubernetesObjectEntityID(tc.group, tc.kind, tc.resource, tc.namespace, tc.objName, tc.uid))
		})
	}
}

func TestHasDedicatedEntityKind(t *testing.T) {
	type object struct{ group, kind string }
	expected := map[object]bool{
		{"", "Pod"}:                           true,
		{"", "Deployment"}:                    true,
		{"apps", "Deployment"}:                true,
		{"example.com", "Deployment"}:         false,
		{"example.com", "Pod"}:                false,
		{"", "Node"}:                          true,
		{"kueue.x-k8s.io", "Workload"}:        false,
		{"infra.example.com", "Node"}:         false,
		{"rbac.authorization.k8s.io", "Role"}: false,
		{"", "Namespace"}:                     false,
	}
	actual := make(map[object]bool, len(expected))
	for o := range expected {
		actual[o] = HasDedicatedEntityKind(o.group, o.kind)
	}
	assert.Equal(t, expected, actual)
}

func TestIsDedicatedResource(t *testing.T) {
	type resource struct{ group, resource string }
	expected := map[resource]bool{
		{"", "pods"}:                       true,
		{"metrics.k8s.io", "pods"}:         false,
		{"example.com", "deployments"}:     false,
		{"apps", "deployments"}:            true,
		{"extensions", "deployments"}:      true,
		{"", "deployments"}:                true,
		{"", "nodes"}:                      true,
		{"metrics.k8s.io", "nodes"}:        false,
		{"policy", "poddisruptionbudgets"}: false,
		{"storage.k8s.io", "csinodes"}:     false,
		{"", "namespaces"}:                 false,
	}
	actual := make(map[resource]bool, len(expected))
	for r := range expected {
		actual[r] = IsDedicatedResource(r.group, r.resource)
	}
	assert.Equal(t, expected, actual)
}

// A listed kind without its own case would fall back to a metadata entity that workloadmeta never creates, and event
// callers don't resolve its resource.
func TestKubernetesObjectEntityIDCoversDedicatedResources(t *testing.T) {
	for _, r := range dedicatedResources {
		entityID := KubernetesObjectEntityID(r.group, r.kind, r.resource, "default", "name", "uid")
		assert.NotEqual(t, workloadmeta.KindKubernetesMetadata, entityID.Kind, "group %q kind %q", r.group, r.kind)
	}
}
