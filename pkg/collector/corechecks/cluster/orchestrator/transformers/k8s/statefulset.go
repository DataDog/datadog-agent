// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package k8s

import (
	model "github.com/DataDog/agent-payload/v5/process"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/processors"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/transformers"
	v1 "k8s.io/api/apps/v1"
)

// ExtractStatefulSet returns the protobuf model corresponding to a
// Kubernetes StatefulSet resource.
//
//nolint:revive
func ExtractStatefulSet(ctx processors.ProcessorContext, sts *v1.StatefulSet) *model.StatefulSet {
	statefulSet := model.StatefulSet{
		Metadata: extractMetadata(&sts.ObjectMeta),
		Spec: &model.StatefulSetSpec{
			ServiceName:         sts.Spec.ServiceName,
			PodManagementPolicy: string(sts.Spec.PodManagementPolicy),
			UpdateStrategy:      string(sts.Spec.UpdateStrategy.Type),
		},
		Status: &model.StatefulSetStatus{
			Replicas:        sts.Status.Replicas,
			ReadyReplicas:   sts.Status.ReadyReplicas,
			CurrentReplicas: sts.Status.CurrentReplicas,
			UpdatedReplicas: sts.Status.UpdatedReplicas,
		},
	}

	if sts.Spec.UpdateStrategy.Type == "RollingUpdate" && sts.Spec.UpdateStrategy.RollingUpdate != nil {
		if sts.Spec.UpdateStrategy.RollingUpdate.Partition != nil {
			statefulSet.Spec.Partition = *sts.Spec.UpdateStrategy.RollingUpdate.Partition
		}
	}

	if sts.Spec.Replicas != nil {
		statefulSet.Spec.DesiredReplicas = *sts.Spec.Replicas
	}

	if sts.Spec.Selector != nil {
		statefulSet.Spec.Selectors = extractLabelSelector(sts.Spec.Selector)
	}

	if len(sts.Status.Conditions) > 0 {
		statefulSet.Conditions = extractStatefulSetConditions(sts)
	}

	statefulSet.Spec.ResourceRequirements = ExtractPodTemplateResourceRequirements(sts.Spec.Template)

	statefulSet.Tags = append(statefulSet.Tags, StatefulSetTags(sts)...)

	return &statefulSet
}

// StatefulSetTags returns the tags that the content of the resource gives: its condition tags, unified service tags and
// team tag.
func StatefulSetTags(s *v1.StatefulSet) []string {
	var tags []string
	for _, condition := range s.Status.Conditions {
		tags = append(tags, createConditionTag(string(condition.Type), string(condition.Status)))
	}
	return append(tags, transformers.RetrieveResourceTags(s.ObjectMeta.Labels, s.ObjectMeta.Annotations)...)
}

// extractStatefulSetConditions returns the payload representation of the conditions.
func extractStatefulSetConditions(s *v1.StatefulSet) []*model.StatefulSetCondition {
	conditions := make([]*model.StatefulSetCondition, 0, len(s.Status.Conditions))

	for _, condition := range s.Status.Conditions {
		c := &model.StatefulSetCondition{
			Message: condition.Message,
			Reason:  condition.Reason,
			Status:  string(condition.Status),
			Type:    string(condition.Type),
		}
		if !condition.LastTransitionTime.IsZero() {
			c.LastTransitionTime = condition.LastTransitionTime.Unix()
		}

		conditions = append(conditions, c)
	}

	return conditions
}
