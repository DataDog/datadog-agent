// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package agentperformance

import (
	"encoding/json"
	"strings"
	"sync"

	agenttelemetry "github.com/DataDog/datadog-agent/comp/core/agenttelemetry/def"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
)

const (
	// terminationEventType is the registered COAT event name in comp/core/agenttelemetry/impl/defaultProfiles.yaml.
	terminationEventType = "agentterminations"
	// terminationSourceKubelet identifies termination events observed via the Kubernetes kubelet check.
	terminationSourceKubelet = "kubelet"

	maxSeenTerminations = 1024
)

// TerminationState identifies whether a Kubernetes container termination came
// from ContainerStatus.State or ContainerStatus.LastTerminationState.
type TerminationState string

const (
	// TerminationStateCurrent identifies ContainerStatus.State.Terminated.
	TerminationStateCurrent TerminationState = "current"
	// TerminationStateLast identifies ContainerStatus.LastTerminationState.Terminated.
	TerminationStateLast TerminationState = "last"
)

// terminationEvent is the structured payload sent to COAT via agenttelemetry.SubmitEvent(terminationEventType, ...).
type terminationEvent struct {
	Source           string `json:"source"`
	Kind             string `json:"kind"`
	PodName          string `json:"pod_name,omitempty"`
	PodUID           string `json:"pod_uid,omitempty"`
	ContainerName    string `json:"container_name,omitempty"`
	Reason           string `json:"reason"`
	ExitCode         int32  `json:"exit_code"`
	State            string `json:"state,omitempty"`
	FinishedAt       int64  `json:"finished_at,omitempty"`
	StartedAt        int64  `json:"started_at,omitempty"`
	Restarts         int32  `json:"restarts,omitempty"`
	MemoryLimitBytes uint64 `json:"memory_limit_bytes,omitempty"`
}

type terminationEventKey struct {
	source        string
	podKey        string
	containerName string
	reason        string
	exitCode      int32
	finishedAt    int64
	restarts      int32
}

// TerminationReporter deduplicates and submits abnormal Datadog Agent container
// terminations to COAT.
type TerminationReporter struct {
	agentTelemetry agenttelemetry.Component

	mu   sync.Mutex
	seen map[terminationEventKey]struct{}
}

// NewTerminationReporter returns a TerminationReporter backed by agentTelemetry,
// or nil when agentTelemetry is nil.
func NewTerminationReporter(agentTelemetry agenttelemetry.Component) *TerminationReporter {
	if agentTelemetry == nil {
		return nil
	}
	return &TerminationReporter{
		agentTelemetry: agentTelemetry,
		seen:           make(map[terminationEventKey]struct{}),
	}
}

// IsAbnormalTermination reports whether a Kubernetes container termination
// represents an abnormal exit (OOMKilled or any non-zero exit code).
func IsAbnormalTermination(reason string, exitCode int32) bool {
	return strings.EqualFold(reason, "oomkilled") || exitCode != 0
}

// ReportKubeletTermination reports an abnormal Kubernetes Agent container
// termination as a COAT agent-terminations event. Repeated observations of the
// same termination (including State -> LastTerminationState transitions) are
// deduplicated in-process before invoking memoryLimit or calling SubmitEvent.
//
// Delivery is best-effort: keys are recorded as seen before SubmitEvent, so a
// queue overflow drops that observation permanently until the core Agent restarts.
func (r *TerminationReporter) ReportKubeletTermination(
	pod *workloadmeta.KubernetesPod,
	containerName string,
	restarts int32,
	terminated *workloadmeta.KubernetesContainerStateTerminated,
	state TerminationState,
	memoryLimit func() uint64,
) {
	if r == nil || terminated == nil || !IsAbnormalTermination(terminated.Reason, terminated.ExitCode) {
		return
	}
	kind, podName, ok := agentPodMetricLabels(pod)
	if !ok {
		return
	}

	evt := terminationEvent{
		Source:        terminationSourceKubelet,
		Kind:          kind,
		PodName:       podName,
		PodUID:        pod.ID,
		ContainerName: containerName,
		Reason:        strings.ToLower(terminated.Reason),
		ExitCode:      terminated.ExitCode,
		State:         string(state),
		Restarts:      restarts,
	}
	if ts := terminated.FinishedAt.Unix(); ts > 0 {
		evt.FinishedAt = ts
	}
	if ts := terminated.StartedAt.Unix(); ts > 0 {
		evt.StartedAt = ts
	}

	r.reportEvent(evt, memoryLimit)
}

func (r *TerminationReporter) reportEvent(evt terminationEvent, memoryLimit func() uint64) {
	if !r.markSeen(terminationKeyForEvent(evt)) {
		return
	}
	if memoryLimit != nil {
		evt.MemoryLimitBytes = memoryLimit()
	}
	payload, err := json.Marshal(evt)
	if err != nil {
		return
	}
	r.agentTelemetry.SubmitEvent(terminationEventType, payload)
}

// markSeen records key if not already present and reports whether it was new.
// On reaching maxSeenTerminations the set is cleared to bound memory (trading an
// occasional re-emit after 1024 distinct terminations for zero LRU overhead;
// downstream COAT queries deduplicate on (org_id, pod_uid, container_name, finished_at)).
func (r *TerminationReporter) markSeen(key terminationEventKey) bool {
	r.mu.Lock()
	defer r.mu.Unlock()

	if _, exists := r.seen[key]; exists {
		return false
	}
	if len(r.seen) >= maxSeenTerminations {
		clear(r.seen)
	}
	r.seen[key] = struct{}{}
	return true
}

func terminationKeyForEvent(evt terminationEvent) terminationEventKey {
	podKey := evt.PodUID
	if podKey == "" {
		podKey = evt.PodName
	}
	// When finished_at is known, omit state and restarts so a termination transitioning
	// from State.Terminated to LastTerminationState.Terminated emits only once, while a
	// subsequent termination with a new finished_at emits a distinct event. When finished_at
	// is missing (0), include restarts so each new restart count emits once.
	restarts := int32(0)
	if evt.FinishedAt == 0 {
		restarts = evt.Restarts
	}
	return terminationEventKey{
		source:        evt.Source,
		podKey:        podKey,
		containerName: evt.ContainerName,
		reason:        evt.Reason,
		exitCode:      evt.ExitCode,
		finishedAt:    evt.FinishedAt,
		restarts:      restarts,
	}
}
