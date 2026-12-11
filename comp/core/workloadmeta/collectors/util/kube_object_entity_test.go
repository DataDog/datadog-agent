// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver

package util

import (
	"testing"

	"github.com/stretchr/testify/assert"

	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
)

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
