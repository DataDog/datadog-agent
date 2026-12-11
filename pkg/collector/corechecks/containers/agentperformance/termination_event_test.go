// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package agentperformance

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	agenttelemetry "github.com/DataDog/datadog-agent/comp/core/agenttelemetry/def"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
)

type captureAgentTelemetry struct {
	agenttelemetry.Component
	t      *testing.T
	events []capturedTermination
}

type capturedTermination struct {
	eventType string
	event     terminationEvent
	raw       map[string]any
}

func (s *captureAgentTelemetry) SubmitEvent(eventType string, payload []byte) {
	var evt terminationEvent
	require.NoError(s.t, json.Unmarshal(payload, &evt))
	var raw map[string]any
	require.NoError(s.t, json.Unmarshal(payload, &raw))
	s.events = append(s.events, capturedTermination{eventType: eventType, event: evt, raw: raw})
}

func TestIsAbnormalTermination(t *testing.T) {
	assert.True(t, IsAbnormalTermination("OOMKilled", 137))
	assert.True(t, IsAbnormalTermination("oomkilled", 0))
	assert.True(t, IsAbnormalTermination("Error", 137))
	assert.True(t, IsAbnormalTermination("error", 2))
	assert.True(t, IsAbnormalTermination("error", 1))
	assert.True(t, IsAbnormalTermination("containercannotrun", 128))
	assert.False(t, IsAbnormalTermination("completed", 0))
	assert.False(t, IsAbnormalTermination("error", 0))
}

func TestReportKubeletTermination_DeduplicatesAndResolvesMemoryLimitLazily(t *testing.T) {
	sender := &captureAgentTelemetry{t: t}
	reporter := NewTerminationReporter(sender)

	pod := newNodeAgentTestPod("datadog-agent-abc12")
	pod.ID = "pod-uid-1"

	started1 := time.Date(2026, 12, 8, 8, 0, 0, 0, time.UTC)
	finished1 := time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)
	started2 := time.Date(2026, 12, 8, 9, 0, 5, 0, time.UTC)
	finished2 := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)

	limitCalls := 0
	limitFn := func() uint64 {
		limitCalls++
		return 512 * 1024 * 1024
	}

	// First observation in State.Terminated (current).
	reporter.ReportKubeletTermination(pod, "system-probe", 1, &workloadmeta.KubernetesContainerStateTerminated{
		Reason: "OOMKilled", ExitCode: 137, StartedAt: started1, FinishedAt: finished1,
	}, TerminationStateCurrent, limitFn)
	// Same termination observed again after moving to LastTerminationState (last) with incremented restart count: must deduplicate without calling limitFn.
	reporter.ReportKubeletTermination(pod, "system-probe", 2, &workloadmeta.KubernetesContainerStateTerminated{
		Reason: "oomkilled", ExitCode: 137, StartedAt: started1, FinishedAt: finished1,
	}, TerminationStateLast, limitFn)
	// Normal exit (exit code 0, non-OOM) must be ignored without calling limitFn.
	reporter.ReportKubeletTermination(pod, "init-volume", 0, &workloadmeta.KubernetesContainerStateTerminated{
		Reason: "Completed", ExitCode: 0, StartedAt: started1, FinishedAt: finished1,
	}, TerminationStateLast, limitFn)
	// Non-Agent pod must be ignored without calling limitFn.
	nonAgentPod := &workloadmeta.KubernetesPod{
		EntityID:   workloadmeta.EntityID{Kind: workloadmeta.KindKubernetesPod, ID: "other-uid"},
		EntityMeta: workloadmeta.EntityMeta{Name: "app-pod"},
	}
	reporter.ReportKubeletTermination(nonAgentPod, "app", 1, &workloadmeta.KubernetesContainerStateTerminated{
		Reason: "oomkilled", ExitCode: 137, StartedAt: started1, FinishedAt: finished1,
	}, TerminationStateLast, limitFn)

	// Second distinct termination (e.g. Go panic exit code 2) with a later finishedAt: must emit.
	reporter.ReportKubeletTermination(pod, "agent", 2, &workloadmeta.KubernetesContainerStateTerminated{
		Reason: "Error", ExitCode: 2, StartedAt: started2, FinishedAt: finished2,
	}, TerminationStateCurrent, limitFn)

	assert.Equal(t, 2, limitCalls, "memoryLimit must only be evaluated for newly emitted Agent terminations")
	require.Len(t, sender.events, 2)
	assert.Equal(t, terminationEventType, sender.events[0].eventType)
	assert.Equal(t, terminationEvent{
		Source:           terminationSourceKubelet,
		Kind:             nodeAgentComponent,
		PodName:          "datadog-agent-abc12",
		PodUID:           "pod-uid-1",
		ContainerName:    "system-probe",
		Reason:           "oomkilled",
		ExitCode:         137,
		State:            string(TerminationStateCurrent),
		FinishedAt:       finished1.Unix(),
		StartedAt:        started1.Unix(),
		Restarts:         1,
		MemoryLimitBytes: 512 * 1024 * 1024,
	}, sender.events[0].event)

	assert.Equal(t, terminationEventType, sender.events[1].eventType)
	assert.Equal(t, terminationEvent{
		Source:           terminationSourceKubelet,
		Kind:             nodeAgentComponent,
		PodName:          "datadog-agent-abc12",
		PodUID:           "pod-uid-1",
		ContainerName:    "agent",
		Reason:           "error",
		ExitCode:         2,
		State:            string(TerminationStateCurrent),
		FinishedAt:       finished2.Unix(),
		StartedAt:        started2.Unix(),
		Restarts:         2,
		MemoryLimitBytes: 512 * 1024 * 1024,
	}, sender.events[1].event)
}

func TestReportKubeletTermination_ZeroFinishedAtDeduplicatesByRestarts(t *testing.T) {
	sender := &captureAgentTelemetry{t: t}
	reporter := NewTerminationReporter(sender)

	pod := newNodeAgentTestPod("datadog-agent-zero")
	pod.ID = "pod-uid-zero"
	term := &workloadmeta.KubernetesContainerStateTerminated{Reason: "oomkilled", ExitCode: 137}

	reporter.ReportKubeletTermination(pod, "agent", 3, term, TerminationStateLast, nil)
	reporter.ReportKubeletTermination(pod, "agent", 3, term, TerminationStateLast, nil)
	reporter.ReportKubeletTermination(pod, "agent", 4, term, TerminationStateLast, nil)

	require.Len(t, sender.events, 2)
	_, hasFinishedAt := sender.events[0].raw["finished_at"]
	assert.False(t, hasFinishedAt, "zero finished_at must be omitted from JSON")
	assert.Equal(t, int32(3), sender.events[0].event.Restarts)
	assert.Equal(t, int32(4), sender.events[1].event.Restarts)
}

func TestTerminationReporter_SeenSetBounded(t *testing.T) {
	reporter := NewTerminationReporter(&captureAgentTelemetry{t: t})

	for i := 0; i < maxSeenTerminations+50; i++ {
		reporter.reportEvent(terminationEvent{
			Source:        terminationSourceKubelet,
			Kind:          nodeAgentComponent,
			PodUID:        fmt.Sprintf("uid-%d", i),
			ContainerName: "agent",
			Reason:        "oomkilled",
			ExitCode:      137,
			FinishedAt:    int64(1796721000 + i),
		}, nil)
	}

	reporter.mu.Lock()
	seenLen := len(reporter.seen)
	reporter.mu.Unlock()
	require.LessOrEqual(t, seenLen, maxSeenTerminations)
}
