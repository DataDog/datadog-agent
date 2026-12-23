// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver

package kubernetesresourceparsers

import (
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
)

// kaiPodGroupExcludedAnnotations are dropped rather than streamed to every node:
// the first is copied by KAI from the top owner and holds its whole spec, the
// second changes every time the PodGroup is scheduled again. The Cluster Agent
// reads the times they hold before they are dropped when it has to send events.
var kaiPodGroupExcludedAnnotations = []string{
	"kubectl.kubernetes.io/last-applied-configuration",
	kaiLastStartAnnotation,
}

const (
	kaiLastStartAnnotation    = "kai.scheduler/last-start-timestamp"
	kaiLastEvictionAnnotation = "kai.scheduler/last-eviction-timestamp"
)

type kaiPodGroupParser struct {
	events  bool
	goodput bool
}

// NewKAIPodGroupParser returns a parser for KAI Scheduler PodGroup resources.
// events fills the start and eviction times and the scheduling conditions that
// the events of the Cluster Agent are built from, and goodput fills them too,
// with the minimum member count and owning Job that the scheduling goodput is
// computed from. They change on every status update, so they are left out when
// nothing needs them, to keep the store from notifying its subscribers for them.
func NewKAIPodGroupParser(events, goodput bool) ObjectParser {
	return kaiPodGroupParser{events: events, goodput: goodput}
}

func (p kaiPodGroupParser) Parse(obj interface{}) workloadmeta.Entity {
	u := obj.(*unstructured.Unstructured)
	annotations := u.GetAnnotations()
	spec, _ := u.Object["spec"].(map[string]interface{})
	topologyConstraint, _ := spec["topologyConstraint"].(map[string]interface{})

	// The excluded annotations are dropped from the entity metadata, but the
	// Cluster Agent still needs the times they hold to emit events.
	var events any
	if p.events || p.goodput {
		podGroupEvents := &KAIPodGroupEvents{
			CreationTimestamp:    u.GetCreationTimestamp().UTC(),
			PriorityClassName:    stringField(spec, "priorityClassName"),
			LastStartTime:        parseTime(annotations[kaiLastStartAnnotation]),
			LastEvictionTime:     parseTime(annotations[kaiLastEvictionAnnotation]),
			SchedulingConditions: kaiSchedulingConditions(u),
		}
		if p.goodput {
			podGroupEvents.Goodput = kaiPodGroupGoodput(u)
		}
		events = podGroupEvents
	}
	for _, annotation := range kaiPodGroupExcludedAnnotations {
		delete(annotations, annotation)
	}

	return &workloadmeta.KubernetesKAIPodGroup{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindKubernetesKAIPodGroup,
			ID:   workloadmeta.GenerateKAIPodGroupEntityID(u.GetNamespace(), u.GetName()),
		},
		EntityMeta: workloadmeta.EntityMeta{
			Name:        u.GetName(),
			Namespace:   u.GetNamespace(),
			Labels:      u.GetLabels(),
			Annotations: annotations,
			UID:         string(u.GetUID()),
		},
		QueueName:              stringField(spec, "queue"),
		RequiredTopologyLevel:  stringField(topologyConstraint, "requiredTopologyLevel"),
		PreferredTopologyLevel: stringField(topologyConstraint, "preferredTopologyLevel"),
		SchedulerEvents:        events,
	}
}

// kaiPodGroupGoodput returns the minimum member count and owning Job of a PodGroup.
func kaiPodGroupGoodput(u *unstructured.Unstructured) *KAIPodGroupGoodput {
	goodput := &KAIPodGroupGoodput{MinMember: 1}
	if value, found, err := unstructured.NestedInt64(u.Object, "spec", "minMember"); found && err == nil && value > 1 {
		goodput.MinMember = int32(value)
	}
	for _, owner := range u.GetOwnerReferences() {
		if owner.Kind == "Job" && strings.HasPrefix(owner.APIVersion, "batch/") && owner.Name != "" {
			goodput.OwnerJob, goodput.OwnerJobUID = owner.Name, string(owner.UID)
			break
		}
	}
	return goodput
}

// kaiSchedulingConditions returns the entries of status.schedulingConditions
// of a PodGroup that have a type.
func kaiSchedulingConditions(u *unstructured.Unstructured) []KAISchedulingCondition {
	var conditions []KAISchedulingCondition
	for _, fields := range typedEntries(u.Object, "status", "schedulingConditions") {
		var explanations []KAISchedulingExplanation
		rawExplanations, _ := fields["reasons"].([]interface{})
		for _, rawExplanation := range rawExplanations {
			if explanationFields, ok := rawExplanation.(map[string]interface{}); ok {
				explanations = append(explanations, KAISchedulingExplanation{
					Reason:  stringField(explanationFields, "reason"),
					Message: stringField(explanationFields, "message"),
				})
			}
		}

		conditions = append(conditions, KAISchedulingCondition{
			Type:               stringField(fields, "type"),
			Status:             stringField(fields, "status"),
			NodePool:           stringField(fields, "nodePool"),
			Reason:             stringField(fields, "reason"),
			Message:            stringField(fields, "message"),
			Explanations:       explanations,
			LastTransitionTime: parseTime(stringField(fields, "lastTransitionTime")),
		})
	}
	return conditions
}

type kaiTopologyParser struct{}

// NewKAITopologyParser returns a parser for KAI Scheduler Topology resources.
func NewKAITopologyParser() ObjectParser {
	return kaiTopologyParser{}
}

func (p kaiTopologyParser) Parse(obj interface{}) workloadmeta.Entity {
	u := obj.(*unstructured.Unstructured)
	meta := workloadmeta.EntityMeta{
		Name:        u.GetName(),
		Labels:      u.GetLabels(),
		Annotations: u.GetAnnotations(),
		UID:         string(u.GetUID()),
	}

	return &workloadmeta.KubernetesKAITopology{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindKubernetesKAITopology,
			ID:   workloadmeta.GenerateKAITopologyEntityID(meta.Name),
		},
		EntityMeta: meta,
		Levels:     topologyLevelNodeLabels(u),
	}
}
