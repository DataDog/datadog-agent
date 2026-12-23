// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package k8s

import (
	model "github.com/DataDog/agent-payload/v5/process"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/processors"
	corev1 "k8s.io/api/core/v1"

	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/transformers"
)

// ExtractNamespace returns the protobuf model corresponding to a Kubernetes Namespace resource.
//
//nolint:revive
func ExtractNamespace(ctx processors.ProcessorContext, ns *corev1.Namespace) *model.Namespace {
	n := &model.Namespace{
		Metadata: extractMetadata(&ns.ObjectMeta),
		// status value based on https://github.com/kubernetes/kubernetes/blob/1e12d92a5179dbfeb455c79dbf9120c8536e5f9c/pkg/printers/internalversion/printers.go#L1350
		Status:           string(ns.Status.Phase),
		ConditionMessage: getNamespaceConditionMessage(ns),
	}
	if len(ns.Status.Conditions) > 0 {
		n.Conditions = extractNamespaceConditions(ns)
	}

	n.Tags = append(n.Tags, NamespaceTags(ns)...)

	return n
}

// getNamespaceConditionMessage loops through the namespace conditions, and reports the message of the first one
// (in the normal state transition order) that's doesn't pass
func getNamespaceConditionMessage(n *corev1.Namespace) string {
	messageMap := make(map[corev1.NamespaceConditionType]string)

	// from https://github.com/kubernetes/api/blob/master/core/v1/types.go#L5379-L5393
	// context https://github.com/kubernetes/design-proposals-archive/blob/8da1442ea29adccea40693357d04727127e045ed/architecture/namespaces.md#phases
	// update if new ones appear
	chronologicalConditions := []corev1.NamespaceConditionType{
		corev1.NamespaceContentRemaining,
		corev1.NamespaceFinalizersRemaining,
		corev1.NamespaceDeletionDiscoveryFailure,
		corev1.NamespaceDeletionGVParsingFailure,
		corev1.NamespaceDeletionContentFailure,
	}

	// populate messageMap with messages for non-passing conditions
	for _, c := range n.Status.Conditions {
		if c.Status == corev1.ConditionTrue && c.Message != "" {
			messageMap[c.Type] = c.Message
		}
	}

	// return the message of the first one that failed
	for _, c := range chronologicalConditions {
		if m := messageMap[c]; m != "" {
			return m
		}
	}
	return ""
}

// NamespaceTags returns the tags that the content of the resource gives: its condition tags, unified service tags and
// team tag.
func NamespaceTags(n *corev1.Namespace) []string {
	var tags []string
	for _, condition := range n.Status.Conditions {
		tags = append(tags, createConditionTag(string(condition.Type), string(condition.Status)))
	}
	return append(tags, transformers.RetrieveResourceTags(n.ObjectMeta.Labels, n.ObjectMeta.Annotations)...)
}

// extractNamespaceConditions returns the payload representation of the conditions.
func extractNamespaceConditions(n *corev1.Namespace) []*model.NamespaceCondition {
	conditions := make([]*model.NamespaceCondition, 0, len(n.Status.Conditions))

	for _, condition := range n.Status.Conditions {
		c := &model.NamespaceCondition{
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
