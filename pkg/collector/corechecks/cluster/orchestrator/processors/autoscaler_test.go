// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver

package processors

import (
	"testing"

	"github.com/stretchr/testify/assert"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	taggertypes "github.com/DataDog/datadog-agent/comp/core/tagger/types"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/processorstest"
)

func TestGetAutoscalerTags(t *testing.T) {
	const (
		workloadName        = "app"
		workloadNamespace   = "ns"
		deploymentOwnerName = "parent-deployment"
		rolloutOwnerName    = "parent-rollout"

		hpa = "kube_autoscaler_kind:horizontalpodautoscaler"
		vpa = "kube_autoscaler_kind:verticalpodautoscaler"
		dpa = "kube_autoscaler_kind:datadogpodautoscaler"
	)

	meta := metav1.ObjectMeta{Name: workloadName, Namespace: workloadNamespace}
	replicaSet := func(owners ...metav1.OwnerReference) *appsv1.ReplicaSet {
		rs := &appsv1.ReplicaSet{ObjectMeta: meta}
		rs.OwnerReferences = owners
		return rs
	}
	deploymentOwner := metav1.OwnerReference{APIVersion: "apps/v1", Kind: "Deployment", Name: deploymentOwnerName}
	rolloutOwner := metav1.OwnerReference{APIVersion: "argoproj.io/v1alpha1", Kind: "Rollout", Name: rolloutOwnerName}
	customResource := func(group, kind string) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": group + "/v1alpha1", "kind": kind,
			"metadata": map[string]interface{}{"namespace": workloadNamespace, "name": workloadName},
		}}
	}
	lookup := processorstest.NewFakeTagger(map[taggertypes.EntityID][]string{
		taggertypes.NewKubernetesAutoscaledWorkloadEntityID("deployment", workloadNamespace, workloadName):        {hpa},
		taggertypes.NewKubernetesAutoscaledWorkloadEntityID("statefulset", workloadNamespace, workloadName):       {vpa},
		taggertypes.NewKubernetesAutoscaledWorkloadEntityID("argo_rollout", workloadNamespace, workloadName):      {dpa},
		taggertypes.NewKubernetesAutoscaledWorkloadEntityID("deployment", workloadNamespace, deploymentOwnerName): {hpa, vpa},
		taggertypes.NewKubernetesAutoscaledWorkloadEntityID("argo_rollout", workloadNamespace, rolloutOwnerName):  {hpa, dpa},

		// These entities have tags, but a missing name or namespace makes them
		// invalid autoscaler targets. The helper must return no tags for them.
		taggertypes.NewKubernetesAutoscaledWorkloadEntityID("deployment", "", workloadName):      {"unexpected:namespace"},
		taggertypes.NewKubernetesAutoscaledWorkloadEntityID("deployment", workloadNamespace, ""): {"unexpected:name"},
	})

	for _, test := range []struct {
		name     string
		resource interface{}
		want     []string
	}{
		{
			name:     "deployment",
			resource: &appsv1.Deployment{ObjectMeta: meta},
			want:     []string{hpa},
		},
		{
			name:     "statefulset",
			resource: &appsv1.StatefulSet{ObjectMeta: meta},
			want:     []string{vpa},
		},
		{
			name:     "deployment replica set",
			resource: replicaSet(deploymentOwner),
			want:     []string{hpa, vpa},
		},
		{
			name:     "argo rollout replica set",
			resource: replicaSet(rolloutOwner),
			want:     []string{hpa, dpa},
		},
		{
			name:     "argo rollout",
			resource: customResource("argoproj.io", "Rollout"),
			want:     []string{dpa},
		},
		{
			name:     "unowned replica set",
			resource: replicaSet(),
			want:     nil,
		},
		{
			name:     "replica set with Deployment owner outside apps API group",
			resource: replicaSet(metav1.OwnerReference{APIVersion: "example.com/v1", Kind: "Deployment", Name: deploymentOwnerName}),
			want:     nil,
		},
		{
			name: "replica set uses valid owner after skipping owner with invalid API version",
			resource: replicaSet(
				metav1.OwnerReference{APIVersion: "invalid/group/version", Kind: "Deployment", Name: "wrong"},
				deploymentOwner,
			),
			want: []string{hpa, vpa},
		},
		{
			name:     "unsupported workload",
			resource: &appsv1.DaemonSet{ObjectMeta: meta},
			want:     nil,
		},
		{
			name:     "missing namespace",
			resource: &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: workloadName}},
			want:     nil,
		},
		{
			name:     "missing name",
			resource: &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: workloadNamespace}},
			want:     nil,
		},
		{
			name:     "non Kubernetes object",
			resource: workloadName,
			want:     nil,
		},
		{
			name:     "nil resource",
			resource: nil,
			want:     nil,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			assert.ElementsMatch(t, test.want, GetAutoscalerTags(lookup, test.resource))
		})
	}
}
