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
	appsv1 "k8s.io/api/apps/v1"
)

// ExtractDaemonSet returns the protobuf model corresponding to a Kubernetes
// DaemonSet resource.
//
//nolint:revive
func ExtractDaemonSet(ctx processors.ProcessorContext, ds *appsv1.DaemonSet) *model.DaemonSet {
	daemonSet := model.DaemonSet{
		Metadata: extractMetadata(&ds.ObjectMeta),
		Spec: &model.DaemonSetSpec{
			MinReadySeconds: ds.Spec.MinReadySeconds,
		},
		Status: &model.DaemonSetStatus{
			CurrentNumberScheduled: ds.Status.CurrentNumberScheduled,
			NumberMisscheduled:     ds.Status.NumberMisscheduled,
			DesiredNumberScheduled: ds.Status.DesiredNumberScheduled,
			NumberReady:            ds.Status.NumberReady,
			UpdatedNumberScheduled: ds.Status.UpdatedNumberScheduled,
			NumberAvailable:        ds.Status.NumberAvailable,
			NumberUnavailable:      ds.Status.NumberUnavailable,
		},
	}

	if ds.Spec.RevisionHistoryLimit != nil {
		daemonSet.Spec.RevisionHistoryLimit = *ds.Spec.RevisionHistoryLimit
	}

	daemonSet.Spec.DeploymentStrategy = string(ds.Spec.UpdateStrategy.Type)
	if ds.Spec.UpdateStrategy.Type == "RollingUpdate" && ds.Spec.UpdateStrategy.RollingUpdate != nil {
		if ds.Spec.UpdateStrategy.RollingUpdate.MaxUnavailable != nil {
			daemonSet.Spec.MaxUnavailable = ds.Spec.UpdateStrategy.RollingUpdate.MaxUnavailable.String()
		}
	}

	if ds.Spec.Selector != nil {
		daemonSet.Spec.Selectors = extractLabelSelector(ds.Spec.Selector)
	}

	if len(ds.Status.Conditions) > 0 {
		daemonSet.Conditions = extractDaemonSetConditions(ds)
	}

	daemonSet.Spec.ResourceRequirements = ExtractPodTemplateResourceRequirements(ds.Spec.Template)

	daemonSet.Tags = append(daemonSet.Tags, DaemonSetTags(ds)...)

	return &daemonSet
}

// DaemonSetTags returns the tags that the content of the resource gives: its condition tags, unified service tags and
// team tag.
func DaemonSetTags(p *appsv1.DaemonSet) []string {
	var tags []string
	for _, condition := range p.Status.Conditions {
		tags = append(tags, createConditionTag(string(condition.Type), string(condition.Status)))
	}
	return append(tags, transformers.RetrieveResourceTags(p.ObjectMeta.Labels, p.ObjectMeta.Annotations)...)
}

// extractDaemonSetConditions returns the payload representation of the conditions.
func extractDaemonSetConditions(p *appsv1.DaemonSet) []*model.DaemonSetCondition {
	conditions := make([]*model.DaemonSetCondition, 0, len(p.Status.Conditions))

	for _, condition := range p.Status.Conditions {
		c := &model.DaemonSetCondition{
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
