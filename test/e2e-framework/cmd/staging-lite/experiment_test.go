// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package main

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

func experimentPod(uid, ns, app string, qos corev1.PodQOSClass, daemonSet bool, containers ...corev1.ContainerStatus) corev1.Pod {
	p := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{UID: types.UID(uid), Name: uid, Namespace: ns, Labels: map[string]string{"app": app}},
		Status:     corev1.PodStatus{QOSClass: qos, ContainerStatuses: containers},
	}
	if daemonSet {
		p.OwnerReferences = []metav1.OwnerReference{{Kind: "DaemonSet"}}
	}
	return p
}

// finished gives every termination of the tests a distinct end time, after the counter's start.
var finished = time.Now().Add(time.Hour)

func status(name string, restarts int32, lastReason string) corev1.ContainerStatus {
	cs := corev1.ContainerStatus{Name: name, RestartCount: restarts}
	if lastReason != "" {
		finished = finished.Add(time.Second)
		cs.LastTerminationState.Terminated = &corev1.ContainerStateTerminated{Reason: lastReason, FinishedAt: metav1.NewTime(finished)}
	}
	return cs
}

func TestOOMCounter(t *testing.T) {
	const ns = "environment-dense-node-oom"
	before := []corev1.Pod{
		experimentPod("g", ns, "guaranteed", corev1.PodQOSGuaranteed, false, status("memhog", 0, "")),
		experimentPod("b", ns, "burstable", corev1.PodQOSBurstable, false, status("memhog", 1, "OOMKilled")),
		experimentPod("a", agentNamespace, "", corev1.PodQOSBurstable, true, status("system-probe", 4, "OOMKilled"), status("agent", 0, "")),
	}
	c := newOOMCounter(before)
	// Restarts before the count don't count.
	c.observe(before, ns)
	after := []corev1.Pod{
		experimentPod("g", ns, "guaranteed", corev1.PodQOSGuaranteed, false, status("memhog", 1, "OOMKilled")),
		experimentPod("b", ns, "burstable", corev1.PodQOSBurstable, false, status("memhog", 2, "OOMKilled")),
		experimentPod("a", agentNamespace, "", corev1.PodQOSBurstable, true, status("system-probe", 5, "OOMKilled"), status("agent", 1, "Error")),
		// A pod created during the count counts from zero.
		experimentPod("b2", ns, "burstable", corev1.PodQOSBurstable, false, status("memhog", 1, "OOMKilled")),
		// A workload pod killed with SIGKILL when the whole node ran out: an OOM kill too.
		experimentPod("b3", ns, "burstable", corev1.PodQOSBurstable, false, sigkilled("memhog", 1)),
	}
	c.observe(after, ns)
	r := c.result("candidate.yaml", 5*time.Minute)

	assert.Equal(t, 1, r.OOMKills["Guaranteed"])
	assert.Equal(t, 3, r.OOMKills["Burstable"])
	assert.Equal(t, 0, r.OOMKills["BestEffort"])
	assert.Equal(t, 1, r.OOMKills["NodeAgent"])
	assert.InDelta(t, 0.6, r.OOMKillsPerMinute["Burstable"], 1e-9)
	assert.Equal(t, map[string]int{"guaranteed": 1, "burstable": 3}, r.ByWorkload)
	assert.Equal(t, map[string]int{"system-probe": 1}, r.NodeAgent)
	// A restart that isn't an OOM kill is reported apart.
	assert.Equal(t, map[string]int{agentNamespace + "/agent": 1}, r.OtherRestarts)
}

func sigkilled(name string, restarts int32) corev1.ContainerStatus {
	cs := corev1.ContainerStatus{Name: name, RestartCount: restarts}
	finished = finished.Add(time.Second)
	cs.LastTerminationState.Terminated = &corev1.ContainerStateTerminated{Reason: "Error", ExitCode: 137, FinishedAt: metav1.NewTime(finished)}
	return cs
}

func TestNodeAgentSigkillIsNotCountedAsOOM(t *testing.T) {
	before := []corev1.Pod{experimentPod("a", agentNamespace, "", corev1.PodQOSBurstable, true, status("agent", 0, ""))}
	c := newOOMCounter(before)
	c.observe([]corev1.Pod{experimentPod("a", agentNamespace, "", corev1.PodQOSBurstable, true, sigkilled("agent", 1))}, "environment-dense-node-oom")
	r := c.result("baseline", time.Minute)
	// A liveness probe also ends with a SIGKILL: reported apart, not as an OOM kill of the node Agent.
	assert.Equal(t, 0, r.OOMKills["NodeAgent"])
	assert.Equal(t, map[string]int{agentNamespace + "/agent (SIGKILL: OOM or probe)": 1}, r.OtherRestarts)
}

func TestChangePerMinute(t *testing.T) {
	baseline := variantResult{OOMKillsPerMinute: map[string]float64{"Guaranteed": 0, "Burstable": 1, "NodeAgent": 2}}
	candidate := variantResult{OOMKillsPerMinute: map[string]float64{"Guaranteed": 0.5, "Burstable": 3, "NodeAgent": 0}}
	assert.Equal(t, map[string]float64{"Burstable": 2, "Guaranteed": 0.5, "NodeAgent": -2}, changePerMinute(baseline, candidate))
}

func TestProfileDatadogAgentNotChangedByOverlays(t *testing.T) {
	p, err := lookupProfile(profileDenseNodeOOM)
	require.NoError(t, err)
	profile, err := p.datadogAgent()
	require.NoError(t, err)
	copied, err := deepCopyValues(profile)
	require.NoError(t, err)
	// An overlay merged into the copy leaves the profile as it was.
	sp := copied["spec"].(map[string]any)["override"].(map[string]any)["nodeAgent"].(map[string]any)["containers"].(map[string]any)["system-probe"].(map[string]any)
	sp["resources"].(map[string]any)["requests"].(map[string]any)["memory"] = "512Mi"
	orig := profile["spec"].(map[string]any)["override"].(map[string]any)["nodeAgent"].(map[string]any)["containers"].(map[string]any)["system-probe"].(map[string]any)
	assert.Equal(t, "58Mi", orig["resources"].(map[string]any)["requests"].(map[string]any)["memory"])
}

func TestMixReport(t *testing.T) {
	mix, differs := mixReport(map[string]int{"guaranteed": 15, "burstable": 15}, map[string]int{"guaranteed": 15, "burstable": 15}, map[string]int{"guaranteed": 15, "burstable": 13})
	assert.True(t, differs, "2 burstable pods stopped running")
	assert.Equal(t, mixCount{Wanted: 15, RunningStart: 15, RunningEnd: 13}, mix["burstable"])
	_, differs = mixReport(map[string]int{"guaranteed": 1}, map[string]int{"guaranteed": 1}, map[string]int{"guaranteed": 1})
	assert.False(t, differs)
}

func TestSeveralRestartsBetweenPolls(t *testing.T) {
	before := []corev1.Pod{experimentPod("a", agentNamespace, "", corev1.PodQOSBurstable, true, status("system-probe", 0, ""))}
	c := newOOMCounter(before)
	c.observe([]corev1.Pod{experimentPod("a", agentNamespace, "", corev1.PodQOSBurstable, true, status("system-probe", 3, "OOMKilled"))}, "environment-dense-node-oom")
	r := c.result("baseline", time.Minute)
	// Only the last termination's reason is known: one OOM kill, two restarts of unknown cause.
	assert.Equal(t, 1, r.OOMKills["NodeAgent"])
	assert.Equal(t, map[string]int{agentNamespace + "/system-probe (cause unknown)": 2}, r.OtherRestarts)
}

func TestKillBeforeRestartCountedOnce(t *testing.T) {
	const ns = "environment-dense-node-oom"
	before := []corev1.Pod{experimentPod("b", ns, "burstable", corev1.PodQOSBurstable, false, status("memhog", 0, ""))}
	c := newOOMCounter(before)
	at := metav1.NewTime(time.Now().Add(time.Minute))
	dead := corev1.ContainerStatus{Name: "memhog", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Reason: "OOMKilled", FinishedAt: at}}}
	// Killed, not restarted yet: counted at this poll.
	c.observe([]corev1.Pod{experimentPod("b", ns, "burstable", corev1.PodQOSBurstable, false, dead)}, ns)
	// Restarted since: the same termination, not counted again.
	restarted := corev1.ContainerStatus{Name: "memhog", RestartCount: 1, LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Reason: "OOMKilled", FinishedAt: at}}}
	c.observe([]corev1.Pod{experimentPod("b", ns, "burstable", corev1.PodQOSBurstable, false, restarted)}, ns)
	assert.Equal(t, 1, c.result("baseline", time.Minute).OOMKills["Burstable"])
}

func TestRunningByAppNeedsRunningContainers(t *testing.T) {
	const ns = "environment-dense-node-oom"
	running := experimentPod("g", ns, "guaranteed", corev1.PodQOSGuaranteed, false, corev1.ContainerStatus{Name: "memhog", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}})
	running.Status.Phase = corev1.PodRunning
	waiting := experimentPod("g2", ns, "guaranteed", corev1.PodQOSGuaranteed, false, corev1.ContainerStatus{Name: "memhog", State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}})
	waiting.Status.Phase = corev1.PodRunning
	assert.Equal(t, map[string]int{"guaranteed": 1}, runningByApp([]corev1.Pod{running, waiting}, ns))
}
