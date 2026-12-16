// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver

package schedulergoodput

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	tagger "github.com/DataDog/datadog-agent/comp/core/tagger/def"
	taggerfxmock "github.com/DataDog/datadog-agent/comp/core/tagger/fx-mock"
	"github.com/DataDog/datadog-agent/comp/core/tagger/types"
	kubernetesresourceparsers "github.com/DataDog/datadog-agent/comp/core/workloadmeta/collectors/util/kubernetes_resource_parsers"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
)

func cond(conditionType, status, reason string) kueueCondition {
	return kueueCondition{Type: conditionType, Status: status, Reason: reason, LastTransitionTime: start}
}

// kueueStates are the conditions of the Kueue states of the scenarios, as
// Kueue reports them with waitForPodsReady, which sets PodsReady on every
// Workload, pending ones included.
var kueueStates = map[string][]kueueCondition{
	"pending_quota":     {cond("QuotaReserved", "False", "WaitingForQuota"), cond("PodsReady", "False", "WaitForStart")},
	"pending_max_quota": {cond("QuotaReserved", "False", "ExceedsMaxQuota"), cond("PodsReady", "False", "WaitForStart")},
	"quota_reserved": {
		cond("QuotaReserved", "True", "QuotaReserved"), cond("Admitted", "False", "UnsatisfiedAdmissionChecks"), cond("PodsReady", "False", "WaitForStart"),
	},
	"admitted_pods_pending": {cond("QuotaReserved", "True", "QuotaReserved"), cond("Admitted", "True", "Admitted"), cond("PodsReady", "False", "WaitForStart")},
	"admitted_no_podsready": {cond("QuotaReserved", "True", "QuotaReserved"), cond("Admitted", "True", "Admitted")},
	"running":               {cond("QuotaReserved", "True", "QuotaReserved"), cond("Admitted", "True", "Admitted"), cond("PodsReady", "True", "Started")},
	"recovering":            {cond("QuotaReserved", "True", "QuotaReserved"), cond("Admitted", "True", "Admitted"), cond("PodsReady", "False", "WaitForRecovery")},
	"preempted": {
		cond("QuotaReserved", "False", "Pending"), cond("Admitted", "False", "NoReservation"), cond("PodsReady", "False", "WaitForStart"),
		cond("Evicted", "True", "Preempted"), cond("Preempted", "True", "InClusterQueue"),
	},
}

// admittedStates are the states in which Kueue reserved quota, so that the
// admission holds the ClusterQueue.
var admittedStates = map[string]bool{"quota_reserved": true, "admitted_pods_pending": true, "admitted_no_podsready": true, "running": true, "recovering": true, "finished": true}

type kueueOption func(*workloadmeta.KubernetesKueueWorkload, *kubernetesresourceparsers.KueueWorkloadEvents)

func clusterQueue(name string) kueueOption {
	return func(w *workloadmeta.KubernetesKueueWorkload, _ *kubernetesresourceparsers.KueueWorkloadEvents) {
		if w.ClusterQueueName != "" {
			w.ClusterQueueName = name
		}
	}
}

// recovered sets PodsReady=True with the Recovered reason, as Kueue does when
// a Workload that waited to recover is ready again.
func recovered(seconds float64) kueueOption {
	return func(_ *workloadmeta.KubernetesKueueWorkload, data *kubernetesresourceparsers.KueueWorkloadEvents) {
		for i := range data.Conditions {
			if data.Conditions[i].Type == "PodsReady" {
				data.Conditions[i] = kueueCondition{Type: "PodsReady", Status: "True", Reason: "Recovered", LastTransitionTime: at(seconds)}
			}
		}
	}
}

func finishedAt(seconds float64) kueueOption {
	return func(_ *workloadmeta.KubernetesKueueWorkload, data *kubernetesresourceparsers.KueueWorkloadEvents) {
		data.Conditions = append(data.Conditions, kueueCondition{Type: "Finished", Status: "True", Reason: "Succeeded", LastTransitionTime: at(seconds)})
	}
}

func onFlavors(flavors ...string) kueueOption {
	return func(w *workloadmeta.KubernetesKueueWorkload, _ *kubernetesresourceparsers.KueueWorkloadEvents) {
		w.PodSetAssignments = nil
		for i, flavor := range flavors {
			w.PodSetAssignments = append(w.PodSetAssignments, workloadmeta.KueuePodSetAssignment{
				Name: fmt.Sprintf("ps%d", i), Flavors: map[string]string{"cpu": "default-flavor", "nvidia.com/gpu": flavor},
			})
		}
	}
}

func requiresModel(model string) kueueOption {
	return func(_ *workloadmeta.KubernetesKueueWorkload, data *kubernetesresourceparsers.KueueWorkloadEvents) {
		data.Goodput.PodSets[0].GPUModel = model
	}
}

// kueueWorkload builds a Workload with one pod set of pods pods, each requesting
// gpusPerPod GPUs. Its uid is its name.
func kueueWorkload(name, state string, gpusPerPod, pods int32, options ...kueueOption) *workloadmeta.KubernetesKueueWorkload {
	base := state
	if state == "finished" {
		base = "running"
	}
	conditions, found := kueueStates[base]
	if !found {
		panic("unknown state " + state)
	}
	data := &kubernetesresourceparsers.KueueWorkloadEvents{
		Conditions: append([]kueueCondition{}, conditions...),
		Goodput: &kubernetesresourceparsers.KueueWorkloadGoodput{
			PodSets: []kubernetesresourceparsers.KueuePodSet{{Name: "main", Count: pods, GPUsPerPod: float64(gpusPerPod)}},
		},
	}
	w := &workloadmeta.KubernetesKueueWorkload{
		EntityID:   workloadmeta.EntityID{Kind: workloadmeta.KindKubernetesKueueWorkload, ID: "team-a/" + name},
		EntityMeta: workloadmeta.EntityMeta{Name: name, Namespace: "team-a", UID: name},
		QueueName:  "gpu",
	}
	if admittedStates[state] {
		w.ClusterQueueName = "a100-cq"
	}
	if state == "finished" {
		finishedAt(0)(w, data)
	}
	for _, option := range options {
		option(w, data)
	}
	w.SchedulerEvents = data
	return w
}

func TestKueueState(t *testing.T) {
	tests := []struct {
		state    string
		inactive bool
		want     string
	}{
		{"pending_quota", false, kueueWaiting},
		{"quota_reserved", false, kueueWaiting},
		{"admitted_pods_pending", false, kueueWaiting},
		{"admitted_no_podsready", false, kueueReadinessUnknown},
		{"running", false, kueueRunnable},
		{"recovering", false, kueueRecovering},
		{"preempted", false, kueuePreempted},
		{"running", true, kueueInactive},
		{"finished", false, kueueFinished},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprintf("%s inactive=%v", tt.state, tt.inactive), func(t *testing.T) {
			w := kueueWorkload("w", tt.state, 1, 1)
			data := w.SchedulerEvents.(*kubernetesresourceparsers.KueueWorkloadEvents)
			conditions := map[string]kueueCondition{}
			for _, c := range data.Conditions {
				conditions[c.Type] = c
			}
			assert.Equal(t, tt.want, kueueState(conditions, tt.inactive))
		})
	}
}

func TestKueueStateTrustsPodsReadyOnlyWithAdmittedAndNotWhileEvicted(t *testing.T) {
	stillReady := map[string]kueueCondition{
		"Admitted":  cond("Admitted", "False", "NoReservation"),
		"PodsReady": cond("PodsReady", "True", "Started"),
	}
	assert.Equal(t, kueueWaiting, kueueState(stillReady, false))

	evicted := map[string]kueueCondition{
		"Admitted":  cond("Admitted", "True", "Admitted"),
		"PodsReady": cond("PodsReady", "True", "Started"),
		"Evicted":   cond("Evicted", "True", "PodsReadyTimeout"),
	}
	assert.Equal(t, kueueWaiting, kueueState(evicted, false))
}

func TestKueueCause(t *testing.T) {
	tests := []struct {
		reason, message string
		want            reasonCategory
	}{
		// The reasons Kueue reports with the UnadmittedWorkloadsObservability feature gate.
		{"WaitingForQuota", "", quotaOrCapacity},
		{"ExceedsMaxQuota", "", configurationOrRequest},
		{"NoMatchingFlavor", "", placementOrTopology},
		{"TopologyPlacementFailed", "", placementOrTopology},
		{"WaitingForPreemptedWorkloads", "", preemptionOrReclaim},
		{"Misconfigured", "", configurationOrRequest},
		{"WaitingForPodsReady", "", startupOrSystem},
		{"PendingEvaluation", "", otherOrUnknown},
		{"Suspended", "", otherOrUnknown},
		{"DRAResourcesUnresolved", "", otherOrUnknown},
		{"UnrecordableResourceUsage", "", otherOrUnknown},
		// Reasons the check categorizes itself.
		{"UnsatisfiedAdmissionChecks", "", startupOrSystem},
		{"WaitForStart", "", startupOrSystem},
		{"WaitForRecovery", "", startupOrSystem},
		{"ClusterQueueStopped", "", configurationOrRequest},
		// Without UnadmittedWorkloadsObservability, the cause is in the message.
		{"Pending", "couldn't assign flavors to pod set main: insufficient unused quota for nvidia.com/gpu", quotaOrCapacity},
		{"Pending", "ClusterQueue a100-cq doesn't exist", configurationOrRequest},
		{"Pending", "couldn't assign flavors to pod set main: insufficient quota for nvidia.com/gpu in flavor a100, request > maximum capacity (24 > 16)", configurationOrRequest},
		{"Inadmissible", "couldn't assign flavors to pod set main: no flavor matches", placementOrTopology},
		{"SomethingNew", "", otherOrUnknown},
	}
	for _, tt := range tests {
		t.Run(tt.reason+" "+tt.message, func(t *testing.T) {
			assert.Equal(t, tt.want, kueueCause(kueueWaiting, &kueueCondition{Reason: tt.reason, Message: tt.message}))
		})
	}
	assert.Equal(t, preemptionOrReclaim, kueueCause(kueuePreempted, &kueueCondition{Reason: "InClusterQueue"}))
	assert.Equal(t, otherOrUnknown, kueueCause(kueueWaiting, nil))
}

// step is one run of a scenario: the Workloads at that time, and the
// GPU-seconds expected for the interval that ends then, by category and reason.
type step struct {
	t         float64
	workloads []*workloadmeta.KubernetesKueueWorkload
	want      map[string]float64
}

func TestKueueScenarios(t *testing.T) {
	scenarios := []struct {
		name  string
		steps []step
	}{
		{"normal: badput until all pods are ready, then fully admitted until finished", []step{
			{0, wl(kueueWorkload("w", "pending_quota", 2, 2)), nil},
			{10, wl(kueueWorkload("w", "admitted_pods_pending", 2, 2)), map[string]float64{"badput/quota_or_capacity": 40}},
			{20, wl(kueueWorkload("w", "running", 2, 2)), map[string]float64{"badput/startup_or_system": 40}},
			// The last interval stops at completion.
			{30, wl(kueueWorkload("w", "finished", 2, 2, finishedAt(25))), map[string]float64{"fully_admitted": 20}},
			{40, wl(kueueWorkload("w", "finished", 2, 2, finishedAt(25))), nil},
		}},
		{"not enough resources: badput for its whole life", []step{
			{0, wl(kueueWorkload("w", "pending_max_quota", 8, 1)), nil},
			{15, wl(kueueWorkload("w", "pending_max_quota", 8, 1)), map[string]float64{"badput/configuration_or_request": 120}},
		}},
		{"admitted but unable to run: admission alone does not end badput", []step{
			{0, wl(kueueWorkload("w", "admitted_pods_pending", 1, 4)), nil},
			{10, wl(kueueWorkload("w", "admitted_pods_pending", 1, 4)), map[string]float64{"badput/startup_or_system": 40}},
		}},
		{"preemption: badput again, tagged as preemption, until running", []step{
			{0, wl(kueueWorkload("w", "running", 1, 2)), nil},
			{10, wl(kueueWorkload("w", "preempted", 1, 2)), map[string]float64{"fully_admitted": 20}},
			{20, wl(kueueWorkload("w", "pending_quota", 1, 2)), map[string]float64{"badput/preemption_or_reclaim": 20}},
			{30, wl(kueueWorkload("w", "running", 1, 2)), map[string]float64{"badput/quota_or_capacity": 20}},
		}},
		{"unknown readiness is not counted", []step{
			{0, wl(kueueWorkload("u", "admitted_no_podsready", 1, 1)), nil},
			{10, wl(kueueWorkload("u", "admitted_no_podsready", 1, 1)), nil},
		}},
		{"recovery: badput held while recovering, submitted once running again", []step{
			{0, wl(kueueWorkload("w", "running", 1, 2)), nil},
			{10, wl(kueueWorkload("w", "recovering", 1, 2)), map[string]float64{"fully_admitted": 20}},
			{20, wl(kueueWorkload("w", "recovering", 1, 2)), nil},
			{30, wl(kueueWorkload("w", "running", 1, 2)), map[string]float64{"badput/startup_or_system": 40}},
			{40, wl(kueueWorkload("w", "running", 1, 2)), map[string]float64{"fully_admitted": 20}},
		}},
		{"recovery: badput held while recovering, submitted once evicted", []step{
			{0, wl(kueueWorkload("w", "recovering", 1, 2)), nil},
			{10, wl(kueueWorkload("w", "recovering", 1, 2)), nil},
			{20, wl(kueueWorkload("w", "pending_quota", 1, 2)), map[string]float64{"badput/startup_or_system": 40}},
		}},
		{"recovery: the WaitForRecovery Kueue reports before Finished is dropped", []step{
			{0, wl(kueueWorkload("w", "running", 1, 2)), nil},
			{10, wl(kueueWorkload("w", "recovering", 1, 2)), map[string]float64{"fully_admitted": 20}},
			{20, wl(kueueWorkload("w", "finished", 1, 2, finishedAt(15))), nil},
		}},
		{"recovery: a Workload that recovers and finishes between two runs keeps its badput, cut at the recovery", []step{
			{0, wl(kueueWorkload("w", "running", 1, 2)), nil},
			{10, wl(kueueWorkload("w", "recovering", 1, 2)), map[string]float64{"fully_admitted": 20}},
			{20, wl(kueueWorkload("w", "recovering", 1, 2)), nil},
			{30, wl(kueueWorkload("w", "finished", 1, 2, recovered(27), finishedAt(29))), map[string]float64{"badput/startup_or_system": 34}},
		}},
		{"recovery: a Workload that disappears while recovering is dropped", []step{
			{0, wl(kueueWorkload("w", "recovering", 1, 2)), nil},
			{10, wl(kueueWorkload("w", "recovering", 1, 2)), nil},
			{20, nil, nil},
			{30, wl(kueueWorkload("w", "running", 1, 2)), nil},
		}},
		{"a Workload already finished when first seen has nothing to attribute", []step{
			{0, wl(kueueWorkload("w", "finished", 1, 1)), nil},
			{10, wl(kueueWorkload("w", "finished", 1, 1)), nil},
		}},
	}
	for _, scenario := range scenarios {
		t.Run(scenario.name, func(t *testing.T) {
			k := newKueueGoodput(newFakeWmeta(), nil)
			for _, s := range scenario.steps {
				got := gpuSeconds(k.collect(s.workloads, at(s.t)))
				want := s.want
				if want == nil {
					want = map[string]float64{}
				}
				assert.Equal(t, want, got, "at %vs", s.t)
			}
		})
	}
}

func wl(workloads ...*workloadmeta.KubernetesKueueWorkload) []*workloadmeta.KubernetesKueueWorkload {
	return workloads
}

func TestKueueInactiveWorkloadIsNotCounted(t *testing.T) {
	k := newKueueGoodput(newFakeWmeta(), nil)
	inactive := kueueWorkload("w", "pending_quota", 1, 1)
	inactive.SchedulerEvents.(*kubernetesresourceparsers.KueueWorkloadEvents).Goodput.Inactive = true
	k.collect(wl(inactive), at(0))
	assert.Empty(t, k.collect(wl(inactive), at(10)))
}

// TestKueuePerWorkloadSeriesSumForAnyGrouping runs 18 Workloads in 3 queues,
// some at the same time and some at different times, each waiting then
// running. Summing the series by queue, by reason, by Workload, or all of them,
// must give the GPU-hours of each Workload's own timeline, as a query would.
func TestKueuePerWorkloadSeriesSumForAnyGrouping(t *testing.T) {
	queues := []string{"a100-cq", "h100-cq", "l4-cq"}
	waitingStates := []string{"quota_reserved", "admitted_pods_pending"}
	type timeline struct {
		queue                       string
		gpus                        int32
		waiting                     string
		created, admitted, finished int
	}
	timelines := map[string]timeline{}
	for i := 0; i < 18; i++ {
		created := i % 5
		timelines[fmt.Sprintf("w%d", i)] = timeline{
			queue: queues[i%3], gpus: int32(1 + i%4), waiting: waitingStates[i%2],
			created: created, admitted: created + 1 + i%3, finished: created + 3 + i%4,
		}
	}

	k := newKueueGoodput(newFakeWmeta(), nil)
	var all []point
	for poll := 0; poll < 12; poll++ {
		var snapshot []*workloadmeta.KubernetesKueueWorkload
		for name, tl := range timelines {
			switch {
			case poll < tl.created:
				continue
			case poll >= tl.finished:
				// Finished exactly at the poll: the last interval runs until then.
				snapshot = append(snapshot, kueueWorkload(name, "finished", tl.gpus, 1, clusterQueue(tl.queue), finishedAt(float64(tl.finished*10))))
			case poll >= tl.admitted:
				snapshot = append(snapshot, kueueWorkload(name, "running", tl.gpus, 1, clusterQueue(tl.queue)))
			default:
				snapshot = append(snapshot, kueueWorkload(name, tl.waiting, tl.gpus, 1, clusterQueue(tl.queue)))
			}
		}
		all = append(all, points(k.collect(snapshot, at(float64(poll*10))), nil)...)
	}

	want := map[string]map[string]float64{"": {}, "kueue_cluster_queue": {}, "kueue_workload": {}, "reason": {}}
	for name, tl := range timelines {
		badput := float64(tl.gpus) * float64(tl.admitted-tl.created) * 10 / secondsPerHour
		fullyAdmitted := float64(tl.gpus) * float64(tl.finished-tl.admitted) * 10 / secondsPerHour
		for tag, value := range map[string]string{"": "", "kueue_cluster_queue": tl.queue, "kueue_workload": name} {
			suffix := ""
			if tag != "" {
				suffix = "|" + value
			}
			want[tag][waitingMetric+suffix] += badput
			want[tag][fullyAdmittedMetric+suffix] += fullyAdmitted
		}
		want["reason"][waitingMetric+"|"+string(startupOrSystem)] += badput
	}
	for tag, expected := range want {
		got := sums(all, tag)
		require.Len(t, got, len(expected), tag)
		for key, value := range expected {
			assert.InDelta(t, value, got[key], 1e-9, "%s %s", tag, key)
		}
	}
	for _, p := range all {
		workload, _ := tagValue(p.tags, "kueue_workload")
		shared, _ := tagValue(p.tags, "job_scheduler_workload")
		assert.Equal(t, workload, shared)
	}
}

func TestKueueGPUsCountAdmittedPodsMinusReclaimableOnes(t *testing.T) {
	k := newKueueGoodput(newFakeWmeta(), nil)
	w := kueueWorkload("w", "running", 2, 8)
	data := w.SchedulerEvents.(*kubernetesresourceparsers.KueueWorkloadEvents).Goodput
	// Partial admission: Kueue admitted 6 of the 8 pods, and 2 completed.
	data.AdmittedCounts = map[string]int32{"main": 6}
	data.ReclaimablePods = map[string]int32{"main": 2}

	k.collect(wl(w), at(0))
	got := k.collect(wl(w), at(10))

	assert.Equal(t, map[string]float64{"fully_admitted": 80}, gpuSeconds(got))
}

func TestKueueClusterQueueComesFromTheLocalQueueAndIsKept(t *testing.T) {
	wmeta := newFakeWmeta()
	k := newKueueGoodput(wmeta, nil)
	pending := kueueWorkload("w", "pending_quota", 1, 1)

	k.collect(wl(pending), at(0))
	unresolved := k.collect(wl(pending), at(10))
	_, found := tagValue(unresolved[0].tags, "job_scheduler_queue")
	assert.False(t, found, "the ClusterQueue of an unadmitted Workload is unknown without its LocalQueue")

	wmeta.setLocalQueue("team-a", "gpu", "a100-cq")
	k.collect(wl(pending), at(20))
	resolved := k.collect(wl(pending), at(30))
	assert.Contains(t, resolved[0].tags, "kueue_cluster_queue:a100-cq")

	// The LocalQueue is briefly unknown: the series keep their queue tags.
	wmeta.queues = map[string]*workloadmeta.KubernetesKueueQueue{}
	k.collect(wl(pending), at(40))
	kept := k.collect(wl(pending), at(50))
	assert.Contains(t, kept[0].tags, "job_scheduler_queue:a100-cq")
}

func TestKueueGPUType(t *testing.T) {
	wmeta := newFakeWmeta()
	wmeta.setFlavor("a100-flavor", "NVIDIA-A100-SXM4-80GB")
	wmeta.setFlavor("h100-flavor", "NVIDIA-H100-80GB-HBM3")
	wmeta.setFlavor("unlabeled-flavor", "")
	k := newKueueGoodput(wmeta, nil)
	gpuTypeAt := func(seconds float64, w *workloadmeta.KubernetesKueueWorkload) string {
		got := k.collect(wl(w), at(seconds))
		require.Len(t, got, 1)
		return got[0].gpuType
	}

	k.collect(wl(kueueWorkload("w", "pending_quota", 1, 1)), at(0))
	assert.Equal(t, "", gpuTypeAt(10, kueueWorkload("w", "running", 1, 1, onFlavors("a100-flavor"))), "nothing says the model while pending")
	assert.Equal(t, "a100", gpuTypeAt(20, kueueWorkload("w", "running", 1, 1, onFlavors("a100-flavor"))), "the flavor gives the model once admitted")
	gpuTypeAt(30, kueueWorkload("w", "running", 1, 1, onFlavors("unknown-flavor")))
	assert.Equal(t, "a100", gpuTypeAt(40, kueueWorkload("w", "running", 1, 1, onFlavors("a100-flavor", "h100-flavor"))), "a model is kept while the flavors are unknown")
	assert.Equal(t, "", gpuTypeAt(50, kueueWorkload("w", "running", 1, 1, onFlavors("a100-flavor", "h100-flavor"))), "flavors of several models have no single model")

	// The pods' node selector is the fallback when the flavors tell nothing.
	other := newKueueGoodput(wmeta, nil)
	other.collect(wl(kueueWorkload("s", "running", 1, 1, onFlavors("unlabeled-flavor"), requiresModel("l4"))), at(0))
	got := other.collect(wl(kueueWorkload("s", "running", 1, 1, onFlavors("unlabeled-flavor"), requiresModel("l4"))), at(10))
	assert.Equal(t, "l4", got[0].gpuType)
}

func TestKueueSkipsWorkloadsItCannotRead(t *testing.T) {
	k := newKueueGoodput(newFakeWmeta(), nil)
	broken := kueueWorkload("w", "running", 1, 1)
	broken.SchedulerEvents.(*kubernetesresourceparsers.KueueWorkloadEvents).Goodput.ParseError = "bad quantity"
	k.collect(wl(broken), at(0))
	assert.Empty(t, k.collect(wl(broken), at(10)))
	assert.True(t, k.skipping)
}

func TestKueueRecoveryBadputCarriesItsReasonAndIsDroppedOnReset(t *testing.T) {
	k := newKueueGoodput(newFakeWmeta(), nil)
	k.collect(wl(kueueWorkload("w", "recovering", 1, 2)), at(0))
	k.collect(wl(kueueWorkload("w", "recovering", 1, 2)), at(10))
	got := k.collect(wl(kueueWorkload("w", "running", 1, 2)), at(20))
	require.Len(t, got, 1)
	assert.Equal(t, "WaitForRecovery", got[0].reason)
	assert.Equal(t, 40.0, got[0].gpus*got[0].seconds, "the two held intervals add up")

	k.collect(wl(kueueWorkload("w", "recovering", 1, 2)), at(30))
	k.collect(wl(kueueWorkload("w", "recovering", 1, 2)), at(40))
	k.reset()
	assert.Nil(t, k.recovering)
	assert.Empty(t, k.collect(wl(kueueWorkload("w", "running", 1, 2)), at(50)), "a new baseline")
	assert.Equal(t, map[string]float64{"fully_admitted": 20}, gpuSeconds(k.collect(wl(kueueWorkload("w", "running", 1, 2)), at(60))),
		"a new leader does not submit the badput held before")
}

func TestKueueSeriesCarryTheTaggerTagsOfTheWorkload(t *testing.T) {
	fakeTagger := taggerfxmock.SetupFakeTagger(t)
	fakeTagger.SetTags(types.NewEntityID(types.KueueWorkload, "team-a/w"), "test",
		[]string{"team:ml", "kueue_resource_flavor:a100", "gpu_type:a100", "gpu_type:h100", "kueue_cluster_queue:a100-cq", "job_scheduler:kueue"},
		[]string{"kueue_workload_uid:w", "kueue_workload:w"}, nil, nil)
	k := newKueueGoodput(newFakeWmeta(), fakeTagger)

	k.collect(wl(kueueWorkload("w", "running", 1, 2)), at(0))
	got := k.collect(wl(kueueWorkload("w", "running", 1, 2)), at(10))
	require.Len(t, got, 1)
	assert.Subset(t, got[0].tags, []string{"team:ml", "kueue_resource_flavor:a100", "kueue_workload_uid:w"}, "the tags the Workload gets from the tagger")
	for _, key := range []string{"job_scheduler", "kueue_cluster_queue", "kueue_workload"} {
		assert.Len(t, tagValues(got[0].tags, key), 1, "the check sets %s itself, with one value", key)
	}
	assert.Empty(t, tagValues(got[0].tags, "gpu_type"), "the per-flavor gpu_type of the tagger is left out: the check sets its own")
}

func TestKueueSeriesKeepTheirOwnTagsWithoutTheTagger(t *testing.T) {
	k := newKueueGoodput(newFakeWmeta(), taggerfxmock.SetupFakeTagger(t))
	k.collect(wl(kueueWorkload("w", "running", 1, 2)), at(0))
	got := k.collect(wl(kueueWorkload("w", "running", 1, 2)), at(10))
	require.Len(t, got, 1)
	assert.Equal(t, kueueTags("team-a", "w", "gpu", "a100-cq"), got[0].tags, "a Workload the tagger does not know yet")
}

func tagValues(tagList []string, key string) []string {
	var values []string
	for _, tag := range tagList {
		if name, value, found := strings.Cut(tag, ":"); found && name == key {
			values = append(values, value)
		}
	}
	return values
}

// failingTagger is a tagger whose lookups fail. Only Tag is used.
type failingTagger struct {
	tagger.Component
	err error
}

func (f *failingTagger) Tag(types.EntityID, types.TagCardinality) ([]string, error) {
	return nil, f.err
}

func TestKueueSeriesKeepTheirOwnTagsWhenTheTaggerFails(t *testing.T) {
	failing := &failingTagger{err: errors.New("tagger stopped")}
	k := newKueueGoodput(newFakeWmeta(), failing)
	k.collect(wl(kueueWorkload("w", "running", 1, 2)), at(0))
	got := k.collect(wl(kueueWorkload("w", "running", 1, 2)), at(10))
	require.Len(t, got, 1)
	assert.Equal(t, kueueTags("team-a", "w", "gpu", "a100-cq"), got[0].tags)
	assert.True(t, k.taggerFailing, "the first failure of a streak warns, the next ones do not")

	failing.err = nil
	k.collect(wl(kueueWorkload("w", "running", 1, 2)), at(20))
	assert.False(t, k.taggerFailing, "a lookup that works ends the streak, so that the next failure warns again")
}
