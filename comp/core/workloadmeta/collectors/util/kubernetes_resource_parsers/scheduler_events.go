// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver

package kubernetesresourceparsers

import "time"

// The types below hold what the job_scheduler_events and job_scheduler_goodput
// checks of the Cluster Agent build their events and metrics from. They are
// set in the SchedulerEvents field of the entities, which is an interface.
// They are declared here, and not next to the entities, so that they are
// linked in the Cluster Agent only: node Agents receive the entities through
// the kube metadata stream, which does not carry this data, and would
// otherwise pay for the types in the binary.

// KueueWorkloadCondition is a status condition of a Kueue Workload.
type KueueWorkloadCondition struct {
	Type               string
	Status             string
	Reason             string
	Message            string
	LastTransitionTime time.Time
}

// KueueWorkloadEvents is the SchedulerEvents of a KubernetesKueueWorkload.
type KueueWorkloadEvents struct {
	CreationTimestamp time.Time
	// Priority is spec.priority, nil when the Workload does not set one.
	Priority          *int32
	PriorityClassName string
	// Conditions are the status conditions that have a type, in the order
	// Kueue reports them.
	Conditions []KueueWorkloadCondition
	// Goodput is what the scheduling goodput is computed from, nil unless it
	// is enabled.
	Goodput *KueueWorkloadGoodput
}

// KueueWorkloadGoodput is what the job_scheduler_goodput check reads from a
// Kueue Workload, besides its conditions and admission.
type KueueWorkloadGoodput struct {
	// Inactive is true when spec.active is false.
	Inactive bool
	// PodSets are the pod sets of the spec.
	PodSets []KueuePodSet
	// AdmittedCounts are the pod counts that Kueue admitted, by pod set name.
	// With partial admission they can be lower than the counts of the spec.
	AdmittedCounts map[string]int32
	// ReclaimablePods are status.reclaimablePods, by pod set name: pods that
	// no longer need their resources, such as completed ones.
	ReclaimablePods map[string]int32
	// ParseError is set when a pod set template cannot be read, so that the
	// check skips the Workload rather than count a guess.
	ParseError string
}

// KueuePodSet is a pod set of a Kueue Workload.
type KueuePodSet struct {
	Name  string
	Count int32
	// GPUsPerPod is the GPU request of each pod of the template (see PodGPUs).
	GPUsPerPod float64
	// GPUModel is the GPU model that the template explicitly requires, or ""
	// (see GPUModel).
	GPUModel string
}

// KAISchedulingExplanation is one reason KAI gives for not scheduling a PodGroup.
type KAISchedulingExplanation struct {
	Reason  string
	Message string
}

// KAISchedulingCondition is an entry of the status.schedulingConditions of a
// KAI PodGroup. KAI reports why a PodGroup cannot be scheduled in one
// condition per node pool, and removes it once the PodGroup is scheduled.
type KAISchedulingCondition struct {
	Type               string
	Status             string
	NodePool           string
	Reason             string
	Message            string
	Explanations       []KAISchedulingExplanation
	LastTransitionTime time.Time
}

// KAIPodGroupEvents is the SchedulerEvents of a KubernetesKAIPodGroup.
type KAIPodGroupEvents struct {
	CreationTimestamp time.Time
	PriorityClassName string
	// LastStartTime and LastEvictionTime are the times KAI last allocated or
	// evicted the pods of the PodGroup, read from its annotations. They are
	// zero when KAI has not stamped them.
	LastStartTime        time.Time
	LastEvictionTime     time.Time
	SchedulingConditions []KAISchedulingCondition
	// Goodput is what the scheduling goodput is computed from, nil unless it
	// is enabled.
	Goodput *KAIPodGroupGoodput
}

// KAIPodGroupGoodput is what the job_scheduler_goodput check reads from a KAI
// PodGroup, besides its times and scheduling conditions.
type KAIPodGroupGoodput struct {
	// MinMember is spec.minMember, at least 1.
	MinMember int32
	// OwnerJob is the name of the batch Job that owns the PodGroup, or "" when
	// it is owned by something else.
	OwnerJob string
	// OwnerJobUID is the uid of that Job, to tell it from a Job created again
	// under the same name.
	OwnerJobUID string
}
