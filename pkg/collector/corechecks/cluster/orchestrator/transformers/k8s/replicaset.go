// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package k8s

import (
	model "github.com/DataDog/agent-payload/v5/process"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/processors"
	appsv1 "k8s.io/api/apps/v1"

	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/transformers"
)

// ExtractReplicaSet returns the protobuf model corresponding to a Kubernetes
// ReplicaSet resource.
//
//nolint:revive
func ExtractReplicaSet(ctx processors.ProcessorContext, rs *appsv1.ReplicaSet) *model.ReplicaSet {
	replicaSet := model.ReplicaSet{
		Metadata: extractMetadata(&rs.ObjectMeta),
	}
	// spec
	replicaSet.ReplicasDesired = 1 // default
	if rs.Spec.Replicas != nil {
		replicaSet.ReplicasDesired = *rs.Spec.Replicas
	}
	if rs.Spec.Selector != nil {
		replicaSet.Selectors = extractLabelSelector(rs.Spec.Selector)
	}

	// status
	replicaSet.Replicas = rs.Status.Replicas
	replicaSet.FullyLabeledReplicas = rs.Status.FullyLabeledReplicas
	replicaSet.ReadyReplicas = rs.Status.ReadyReplicas
	replicaSet.AvailableReplicas = rs.Status.AvailableReplicas

	if len(rs.Status.Conditions) > 0 {
		replicaSet.Conditions = extractReplicaSetConditions(rs)
	}

	replicaSet.ResourceRequirements = ExtractPodTemplateResourceRequirements(rs.Spec.Template)

	replicaSet.Tags = append(replicaSet.Tags, ReplicaSetTags(rs)...)

	return &replicaSet
}

// ReplicaSetTags returns the tags that the content of the resource gives: its condition tags, unified service tags and
// team tag.
func ReplicaSetTags(p *appsv1.ReplicaSet) []string {
	var tags []string
	for _, condition := range p.Status.Conditions {
		tags = append(tags, createConditionTag(string(condition.Type), string(condition.Status)))
	}
	return append(tags, transformers.RetrieveResourceTags(p.ObjectMeta.Labels, p.ObjectMeta.Annotations)...)
}

// extractReplicaSetConditions returns the payload representation of the conditions.
func extractReplicaSetConditions(p *appsv1.ReplicaSet) []*model.ReplicaSetCondition {
	conditions := make([]*model.ReplicaSetCondition, 0, len(p.Status.Conditions))

	for _, condition := range p.Status.Conditions {
		c := &model.ReplicaSetCondition{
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
