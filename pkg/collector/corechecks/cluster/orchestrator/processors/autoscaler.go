// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver

package processors

import (
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	taggercommon "github.com/DataDog/datadog-agent/comp/core/tagger/common"
	tagger "github.com/DataDog/datadog-agent/comp/core/tagger/def"
	taggertypes "github.com/DataDog/datadog-agent/comp/core/tagger/types"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes"
)

const argoRolloutGroup = "argoproj.io"

// GetAutoscalerTags returns the tags for the autoscaled workload represented by
// the resource or, for ReplicaSets, its owner.
func GetAutoscalerTags(t tagger.Component, resource interface{}) []string {
	if t == nil {
		return nil
	}
	target, ok := autoscalerTarget(resource)
	if !ok || target.Namespace == "" || target.Name == "" {
		return nil
	}
	entityID := taggercommon.BuildAutoscaledWorkloadEntityID(target)
	tags, _ := t.Tag(entityID, taggertypes.LowCardinality)
	return tags
}

func autoscalerTarget(resource interface{}) (workloadmeta.AutoscalerTarget, bool) {
	meta, ok := resource.(metav1.Object)
	if !ok {
		return workloadmeta.AutoscalerTarget{}, false
	}
	target := workloadmeta.AutoscalerTarget{Namespace: meta.GetNamespace(), Name: meta.GetName()}
	switch r := resource.(type) {
	case *appsv1.Deployment:
		target.Kind = workloadmeta.AutoscalerTargetDeployment
	case *appsv1.StatefulSet:
		target.Kind = workloadmeta.AutoscalerTargetStatefulSet
	case *appsv1.ReplicaSet:
		for _, owner := range r.OwnerReferences {
			gv, err := schema.ParseGroupVersion(owner.APIVersion)
			if err != nil {
				continue
			}
			switch {
			case owner.Kind == kubernetes.DeploymentKind && gv.Group == appsv1.GroupName:
				target.Kind = workloadmeta.AutoscalerTargetDeployment
			case owner.Kind == kubernetes.RolloutKind && gv.Group == argoRolloutGroup:
				target.Kind = workloadmeta.AutoscalerTargetArgoRollout
			default:
				continue
			}
			target.Name = owner.Name
			break
		}
	case *unstructured.Unstructured:
		if r.GroupVersionKind().Group == argoRolloutGroup && r.GetKind() == kubernetes.RolloutKind {
			target.Kind = workloadmeta.AutoscalerTargetArgoRollout
		}
	}
	return target, target.Kind != ""
}
