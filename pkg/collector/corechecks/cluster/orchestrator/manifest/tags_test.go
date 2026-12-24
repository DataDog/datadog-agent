// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver && test

package manifest

import (
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	taggerfxmock "github.com/DataDog/datadog-agent/comp/core/tagger/fx-mock"
	taggertypes "github.com/DataDog/datadog-agent/comp/core/tagger/types"
)

func TestPayloadTags(t *testing.T) {
	fakeTagger := taggerfxmock.SetupFakeTagger(t)
	tagger := NewTagger(fakeTagger)
	setInfraTags := func(tags ...string) {
		fakeTagger.SetTags(taggertypes.GetInfraTagsEntityID(), "test", tags, nil, nil, nil)
	}
	configured := []string{"env:prod"}
	require.Equal(t, []string{"env:prod"}, tagger.PayloadTags(configured))

	setInfraTags("infra_mode:basic")
	require.Equal(t, []string{"env:prod", "infra_mode:basic"}, tagger.PayloadTags(configured), "the mode can come late")
	require.Equal(t, []string{"infra_mode:basic"}, tagger.PayloadTags([]string{"infra_mode:basic"}), "a configured mode is not repeated")

	setInfraTags()
	require.Equal(t, []string{"env:prod", "infra_mode:basic"}, tagger.PayloadTags(configured), "the last known mode is kept")

	setInfraTags("infra_mode:full")
	require.Equal(t, []string{"env:prod", "infra_mode:full"}, tagger.PayloadTags(configured), "a new mode replaces the last one")
}

func TestAutoscalerTags(t *testing.T) {
	const hpa, vpa, dpa = "kube_autoscaler_kind:horizontalpodautoscaler", "kube_autoscaler_kind:verticalpodautoscaler", "kube_autoscaler_kind:datadogpodautoscaler"
	fakeTagger := taggerfxmock.SetupFakeTagger(t)
	setTags := func(entity taggertypes.EntityID, tags ...string) {
		fakeTagger.SetTags(entity, "test", tags, nil, nil, nil)
	}
	setTags(taggertypes.NewEntityID(taggertypes.KubernetesDeployment, "ns/app"), "team:from-label")
	setTags(taggertypes.NewKubernetesAutoscaledWorkloadEntityID("deployment", "ns", "app"), hpa)
	setTags(taggertypes.NewKubernetesAutoscaledWorkloadEntityID("statefulset", "ns", "app"), vpa)
	setTags(taggertypes.NewKubernetesAutoscaledWorkloadEntityID("argo_rollout", "ns", "app"), dpa)

	deployment := metav1.OwnerReference{APIVersion: "apps/v1", Kind: "Deployment", Name: "app"}
	rollout := metav1.OwnerReference{APIVersion: "argoproj.io/v1alpha1", Kind: "Rollout", Name: "app"}
	invalid := metav1.OwnerReference{APIVersion: "invalid/group/version", Kind: "Deployment", Name: "wrong"}
	for _, tc := range []struct {
		name  string
		kind  Kind
		owner []metav1.OwnerReference
		want  []string
	}{
		{"deployment", Kind{Group: "apps", Kind: "Deployment", Resource: "deployments"}, nil, []string{"team:from-label", hpa}},
		{"statefulset", Kind{Group: "apps", Kind: "StatefulSet", Resource: "statefulsets"}, nil, []string{vpa}},
		{"rollout", Kind{Group: "argoproj.io", Kind: "Rollout", Resource: "rollouts"}, nil, []string{dpa}},
		{"replicaset of a deployment", Kind{Group: "apps", Kind: "ReplicaSet", Resource: "replicasets"}, []metav1.OwnerReference{invalid, deployment}, []string{hpa}},
		{"replicaset of a rollout", Kind{Group: "apps", Kind: "ReplicaSet", Resource: "replicasets"}, []metav1.OwnerReference{rollout}, []string{dpa}},
		{"replicaset without owner", Kind{Group: "apps", Kind: "ReplicaSet", Resource: "replicasets"}, nil, nil},
		{"other group", Kind{Group: "example.com", Kind: "Deployment", Resource: "deployments"}, nil, nil},
		{"daemonset", Kind{Group: "apps", Kind: "DaemonSet", Resource: "daemonsets"}, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			obj := &unstructured.Unstructured{Object: map[string]interface{}{}}
			obj.SetNamespace("ns")
			obj.SetName("app")
			obj.SetOwnerReferences(tc.owner)
			require.ElementsMatch(t, tc.want, NewTagger(fakeTagger).ObjectTags(tc.kind, obj))
		})
	}
}
