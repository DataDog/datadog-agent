// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver

package schedulergoodput

import (
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/DataDog/datadog-agent/comp/core/tagger/common"
	tagger "github.com/DataDog/datadog-agent/comp/core/tagger/def"
	"github.com/DataDog/datadog-agent/comp/core/tagger/tags"
	"github.com/DataDog/datadog-agent/comp/core/tagger/types"
	kubernetesresourceparsers "github.com/DataDog/datadog-agent/comp/core/workloadmeta/collectors/util/kubernetes_resource_parsers"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	gpuutil "github.com/DataDog/datadog-agent/pkg/util/gpu"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// States of a Kueue Workload.
const (
	// kueueWaiting is not fully runnable yet: no quota reserved, admission
	// checks pending, or admitted with pods not all ready.
	kueueWaiting = "waiting"
	// kueuePreempted is evicted by preemption and not running again.
	kueuePreempted = "preempted"
	// kueueRunnable is admitted, and Kueue reports PodsReady=True.
	kueueRunnable = "runnable"
	// kueueRecovering was ready, and Kueue reports PodsReady=False with
	// WaitForRecovery: it holds its quota but its pods are not all ready.
	// Kueue also reports it for a few seconds when the pods complete, before
	// Finished, so its badput is held until the recovery ends (settleRecovery).
	kueueRecovering = "recovering"
	// kueueReadinessUnknown has no PodsReady condition, which Kueue only sets
	// when waitForPodsReady is enabled: the time the Workload runs cannot be
	// told apart from its waits, so it is not counted.
	kueueReadinessUnknown = "readiness_unknown"
	// kueueInactive is deactivated with spec.active: false.
	kueueInactive  = "inactive"
	kueueFinished  = "finished"
	kueueScheduler = "kueue"
)

var kueueStateCategory = map[string]category{
	kueueWaiting:   categoryBadput,
	kueuePreempted: categoryBadput,
	kueueRunnable:  categoryFullyAdmitted,
	// Held until the recovery ends, see settleRecovery.
	kueueRecovering: categoryBadput,
}

// kueueReasonCategories maps Kueue reasons to the general categories. Most
// QuotaReserved reasons need the UnadmittedWorkloadsObservability feature gate;
// without it Kueue reports Pending or Inadmissible, and the cause is only in the
// message (kueueMessageCategories). A reason that is not listed is other_or_unknown.
var kueueReasonCategories = map[string]reasonCategory{
	"WaitingForQuota":              quotaOrCapacity,
	"NoMatchingFlavor":             placementOrTopology,
	"TopologyPlacementFailed":      placementOrTopology,
	"WaitingForPreemptedWorkloads": preemptionOrReclaim,
	"Misconfigured":                configurationOrRequest,
	"ExceedsMaxQuota":              configurationOrRequest,
	"WaitingForPodsReady":          startupOrSystem,
	"PendingEvaluation":            otherOrUnknown,
	"Suspended":                    otherOrUnknown,
	"DRAResourcesUnresolved":       otherOrUnknown,
	"UnrecordableResourceUsage":    otherOrUnknown,
	// Admission checks are controllers outside Kueue (capacity provisioning,
	// multi-cluster dispatch) that the Workload waits for.
	"UnsatisfiedAdmissionChecks":     startupOrSystem,
	"UnsatisfiedChecks":              startupOrSystem,
	"NoReservationUnsatisfiedChecks": startupOrSystem,
	"AdmissionCheck":                 startupOrSystem,
	// Admitted, but the pods are not all ready yet, or were not ready in time.
	"WaitForStart":     startupOrSystem,
	"PodsReadyTimeout": startupOrSystem,
	// Was ready, and waits for its pods to be ready again.
	"WaitForRecovery": startupOrSystem,
	// A stopped queue is an administrator decision on the queue configuration.
	"ClusterQueueStopped": configurationOrRequest,
	"LocalQueueStopped":   configurationOrRequest,
}

// kueueMessageCategories are fragments of the messages Kueue writes for
// Pending and Inadmissible, checked in order. They were checked against the
// messages of Kueue v0.18 and v0.20; another version may word them differently,
// and its Workloads then fall back to other_or_unknown.
var kueueMessageCategories = []struct {
	fragment string
	category reasonCategory
}{
	// ExceedsMaxQuota, see kueueReasonCategories. Checked before the
	// "insufficient quota" that the same message contains.
	{"maximum capacity", configurationOrRequest},
	{"insufficient unused quota", quotaOrCapacity},
	{"insufficient quota", quotaOrCapacity},
	{"waiting for workloads to be preempted", preemptionOrReclaim},
	{"couldn't assign flavors", placementOrTopology},
	{"doesn't exist", configurationOrRequest},
	{"is inactive", configurationOrRequest},
}

const (
	readinessUnknownWarnRuns       = 2
	unresolvedClusterQueueWarnRuns = 3
)

type kueueCondition = kubernetesresourceparsers.KueueWorkloadCondition

// kueueGoodput computes the scheduling goodput of Kueue Workloads.
type kueueGoodput struct {
	wmeta   workloadmeta.Component
	tagger  tagger.Component
	tracker *tracker
	// recovering holds the badput of the Workloads that wait to recover, by
	// uid, until their recovery ends.
	recovering map[string][]contribution

	readinessUnknownRuns   int
	warnedReadinessUnknown bool
	unresolvedQueueRuns    int
	warnedUnresolvedQueue  bool
	skipping               bool
	// taggerFailing is true while the tagger fails to return the tags of a
	// Workload, so that only the first failure of a streak warns.
	taggerFailing bool
}

// newKueueGoodput returns the goodput of the Kueue Workloads. tagger may be
// nil, and the series then only carry the tags the check sets.
func newKueueGoodput(wmeta workloadmeta.Component, tagger tagger.Component) *kueueGoodput {
	return &kueueGoodput{wmeta: wmeta, tagger: tagger, tracker: newTracker(kueueCutoff)}
}

// kueueCutoff stops the last interval of a Workload at its completion, or, for
// a Workload that recovered and then finished between two runs, at its
// recovery, which ends the recovery badput.
func kueueCutoff(previous, current observation, _ time.Time) (time.Time, bool) {
	if previous.state == kueueRecovering && current.finished && !current.recoveredAt.IsZero() {
		return current.recoveredAt, true
	}
	return current.finishedAt, !current.finishedAt.IsZero()
}

// collect returns the contributions of the Workloads since the previous run.
func (k *kueueGoodput) collect(workloads []*workloadmeta.KubernetesKueueWorkload, now time.Time) []contribution {
	current := make(map[string]observation, len(workloads))
	readinessUnknown, skipped := 0, 0
	for _, w := range workloads {
		data, ok := w.SchedulerEvents.(*kubernetesresourceparsers.KueueWorkloadEvents)
		if w.UID == "" || !ok || data == nil || data.Goodput == nil {
			continue
		}
		if data.Goodput.ParseError != "" {
			// Not tracking it means it re-baselines once it can be read, instead
			// of contributing a guess.
			skipped++
			log.Debugf("Scheduling goodput: skipping Kueue Workload %s/%s: %s", w.Namespace, w.Name, data.Goodput.ParseError)
			continue
		}
		previous, tracked := k.tracker.tracked(w.UID)
		o := k.observe(w, data, previous, tracked)
		if o.state == kueueReadinessUnknown && !tracked {
			if o.gpus > 0 && len(data.Conditions) > 0 {
				readinessUnknown++
			}
			continue
		}
		if o.gpus <= 0 && !tracked {
			continue
		}
		if o.finished && !tracked {
			// Already finished when first seen: there is no interval to attribute.
			continue
		}
		current[w.UID] = o
	}

	k.warn(readinessUnknown, skipped, current)
	return k.settleRecovery(k.tracker.update(current, now), current)
}

// reset forgets the baseline and the held recovery badput.
func (k *kueueGoodput) reset() {
	k.tracker.reset()
	k.recovering = nil
}

// settleRecovery holds the badput of a Workload while it waits to recover, and
// returns it once the Workload leaves the recovery for any state but finished.
// Kueue also reports WaitForRecovery for a few seconds when the pods complete,
// before Finished: that time is not badput and is dropped. So is the time of a
// Workload that disappears or cannot be read while it recovers, as how its
// recovery ended is unknown. The held badput is submitted late, at the end of
// the recovery, rather than over the intervals it covers.
func (k *kueueGoodput) settleRecovery(contributions []contribution, current map[string]observation) []contribution {
	out := make([]contribution, 0, len(contributions))
	for _, c := range contributions {
		if c.state != kueueRecovering {
			out = append(out, c)
			continue
		}
		if k.recovering == nil {
			k.recovering = map[string][]contribution{}
		}
		held := k.recovering[c.uid]
		if last := len(held) - 1; last >= 0 && sameSeries(held[last], c) {
			held[last].seconds += c.seconds
			continue
		}
		k.recovering[c.uid] = append(held, c)
	}

	uids := make([]string, 0, len(k.recovering))
	for uid := range k.recovering {
		uids = append(uids, uid)
	}
	sort.Strings(uids)
	for _, uid := range uids {
		o, found := current[uid]
		if found && o.state == kueueRecovering {
			continue
		}
		// A Workload that finished after it recovered (PodsReady=True,
		// Recovered) really waited, unlike the WaitForRecovery Kueue reports
		// for a moment when the pods complete.
		if found && (!o.finished || !o.recoveredAt.IsZero()) {
			out = append(out, k.recovering[uid]...)
		}
		delete(k.recovering, uid)
	}
	return out
}

// sameSeries returns whether two contributions of a workload go to the same
// series with the same GPUs, so that their seconds add up.
func sameSeries(a, b contribution) bool {
	return a.category == b.category && a.gpus == b.gpus && a.gpuType == b.gpuType &&
		a.reason == b.reason && a.cause == b.cause && slices.Equal(a.tags, b.tags)
}

func (k *kueueGoodput) observe(w *workloadmeta.KubernetesKueueWorkload, data *kubernetesresourceparsers.KueueWorkloadEvents, previous observation, tracked bool) observation {
	conditions := make(map[string]kueueCondition, len(data.Conditions))
	for _, condition := range data.Conditions {
		conditions[condition.Type] = condition
	}
	state := kueueState(conditions, data.Goodput.Inactive)
	gpus := kueueGPUs(data.Goodput)

	o := observation{
		state:      state,
		category:   kueueStateCategory[state],
		gpus:       gpus,
		finished:   state == kueueFinished,
		localQueue: w.QueueName,
		queue:      w.ClusterQueueName,
	}
	if o.queue == "" && w.QueueName != "" {
		// Unadmitted Workloads have no admission, so their ClusterQueue comes
		// from their LocalQueue.
		o.queue = k.clusterQueueOf(w.Namespace, w.QueueName)
	}
	if o.queue == "" && tracked && previous.queue != "" && previous.localQueue == o.localQueue {
		// Keep the ClusterQueue once known, so that the series of a Workload
		// keep the same queue tags.
		o.queue = previous.queue
	}

	flavorModels := k.flavorGPUModels(w)
	o.gpuType = single(flavorModels)
	mixedGPUTypes := distinctKnown(flavorModels) > 1
	if o.gpuType == "" {
		o.gpuType = kueueRequestedGPUModel(data.Goodput)
	}
	if o.gpuType == "" && !mixedGPUTypes && tracked {
		// Keep the GPU model once known, so that the series of a Workload do
		// not change when its flavors are briefly unknown, but not once it is
		// admitted again on flavors of several models.
		o.gpuType = previous.gpuType
	}

	if finished, found := conditions["Finished"]; found && finished.Status == "True" {
		o.finishedAt = finished.LastTransitionTime
	}
	if podsReady, found := conditions["PodsReady"]; found && podsReady.Status == "True" && podsReady.Reason == "Recovered" {
		o.recoveredAt = podsReady.LastTransitionTime
	}
	if o.category == categoryBadput {
		condition := kueueBlockingCondition(conditions, state)
		if condition != nil {
			o.reason = condition.Reason
		}
		o.cause = kueueCause(state, condition)
	}
	o.tags = k.workloadTags(w.EntityID, kueueTags(w.Namespace, w.Name, o.localQueue, o.queue))
	return o
}

// kueueState classifies a Workload from its conditions.
func kueueState(conditions map[string]kueueCondition, inactive bool) string {
	if isTrue(conditions, "Finished") {
		return kueueFinished
	}
	if inactive {
		return kueueInactive
	}
	podsReady, found := conditions["PodsReady"]
	// Kueue sets PodsReady on every Workload, from before its admission until
	// after it finishes, only when waitForPodsReady is enabled. Checking it per
	// Workload also leaves out the Workloads created after it was disabled.
	if !found {
		return kueueReadinessUnknown
	}
	// An evicted Workload is not fully runnable, even while Admitted and
	// PodsReady are still True for a moment. Kueue sets Evicted=False once it
	// admits the Workload again.
	if isTrue(conditions, "Evicted") {
		if conditions["Evicted"].Reason == "Preempted" || isTrue(conditions, "Preempted") {
			return kueuePreempted
		}
		return kueueWaiting
	}
	// PodsReady can stay True for a moment after the admission is removed, so
	// it is only trusted together with Admitted.
	admitted := isTrue(conditions, "Admitted")
	if admitted && podsReady.Status == "True" {
		return kueueRunnable
	}
	if admitted && podsReady.Reason == "WaitForRecovery" {
		return kueueRecovering
	}
	return kueueWaiting
}

// kueueBlockingCondition returns the condition that explains a badput state:
// the preemption or eviction, or the first of QuotaReserved, Admitted and
// PodsReady that is False.
func kueueBlockingCondition(conditions map[string]kueueCondition, state string) *kueueCondition {
	pick := func(conditionType string) *kueueCondition {
		if condition, found := conditions[conditionType]; found {
			return &condition
		}
		return nil
	}
	if state == kueueRecovering {
		return pick("PodsReady")
	}
	if state == kueuePreempted {
		if condition := pick("Preempted"); condition != nil {
			return condition
		}
		return pick("Evicted")
	}
	if state != kueueWaiting {
		return nil
	}
	// An evicted Workload keeps Evicted=True until it is admitted again. Once
	// it waits for quota again, the QuotaReserved=False reason is the current
	// one; until then the eviction explains the wait.
	if isTrue(conditions, "Evicted") {
		if quota := pick("QuotaReserved"); quota != nil && quota.Status == "False" {
			return quota
		}
		return pick("Evicted")
	}
	for _, conditionType := range []string{"QuotaReserved", "Admitted", "PodsReady"} {
		if condition := pick(conditionType); condition != nil && condition.Status == "False" {
			return condition
		}
	}
	return nil
}

// kueueCause maps the blocking condition of a badput state to a general category.
func kueueCause(state string, condition *kueueCondition) reasonCategory {
	if state == kueuePreempted {
		return preemptionOrReclaim
	}
	if condition == nil {
		return otherOrUnknown
	}
	if cause, found := kueueReasonCategories[condition.Reason]; found {
		return cause
	}
	message := strings.ToLower(condition.Message)
	for _, entry := range kueueMessageCategories {
		if strings.Contains(message, entry.fragment) {
			return entry.category
		}
	}
	return otherOrUnknown
}

// kueueGPUs returns the GPUs a Workload still needs: the sum over its pod sets
// of (pods - reclaimable pods) x GPUs per pod. The pods of a pod set are the
// ones Kueue admitted once it reserved quota, which can be fewer than the spec
// asks for with partial admission. Reclaimable pods, such as completed ones, no
// longer hold GPUs: Kueue counts completed pods as ready, and the Workload
// would otherwise keep its whole request while only some of its pods run.
func kueueGPUs(data *kubernetesresourceparsers.KueueWorkloadGoodput) float64 {
	var total float64
	for _, podSet := range data.PodSets {
		pods := podSet.Count
		if admitted, found := data.AdmittedCounts[podSet.Name]; found {
			pods = admitted
		}
		pods = max(pods-data.ReclaimablePods[podSet.Name], 0)
		total += float64(pods) * podSet.GPUsPerPod
	}
	return total
}

// kueueRequestedGPUModel returns the GPU model that the GPU pod sets of a
// Workload explicitly require, or "".
func kueueRequestedGPUModel(data *kubernetesresourceparsers.KueueWorkloadGoodput) string {
	var models []string
	for _, podSet := range data.PodSets {
		if podSet.GPUsPerPod > 0 {
			models = append(models, podSet.GPUModel)
		}
	}
	return single(models)
}

// flavorGPUModels returns the GPU model of each ResourceFlavor that Kueue
// assigned to the GPU resources of the Workload, "" for a flavor that is
// unknown or has no GPU model label.
func (k *kueueGoodput) flavorGPUModels(w *workloadmeta.KubernetesKueueWorkload) []string {
	var models []string
	for _, assignment := range w.PodSetAssignments {
		for resource, flavor := range assignment.Flavors {
			if !gpuutil.IsGPUResource(resource) {
				continue
			}
			model := ""
			if entity, err := k.wmeta.GetKubernetesKueueResourceFlavor(workloadmeta.GenerateKueueResourceFlavorEntityID(flavor)); err == nil && entity != nil {
				if label, found := entity.NodeAffinityLabels[gpuutil.GFDProductLabel]; found {
					model = gpuutil.GPUTypeFromGFDLabel(label)
				}
			}
			models = append(models, model)
		}
	}
	return models
}

// clusterQueueOf returns the ClusterQueue of a LocalQueue, or "" when unknown.
func (k *kueueGoodput) clusterQueueOf(namespace, localQueue string) string {
	id, err := workloadmeta.GenerateKueueQueueEntityID(workloadmeta.KueueLocalQueue, namespace, localQueue)
	if err != nil {
		return ""
	}
	queue, err := k.wmeta.GetKubernetesKueueQueue(id)
	if err != nil || queue == nil {
		return ""
	}
	return queue.ClusterQueueName
}

func (k *kueueGoodput) warn(readinessUnknown, skipped int, current map[string]observation) {
	if skipped > 0 {
		skippedWorkloads.Add(float64(skipped), kueueScheduler)
	}
	if skipped > 0 && !k.skipping {
		log.Warnf("Scheduling goodput: %d Kueue Workloads could not be read and are not counted; enable debug logs for details", skipped)
	}
	k.skipping = skipped > 0

	// Kueue may not have set PodsReady yet on a Workload it just reconciled, so
	// only a lasting gap warns.
	k.readinessUnknownRuns = nextStreak(k.readinessUnknownRuns, readinessUnknown > 0)
	if k.readinessUnknownRuns >= readinessUnknownWarnRuns && !k.warnedReadinessUnknown {
		k.warnedReadinessUnknown = true
		log.Warnf("Scheduling goodput: %d GPU Workloads have no PodsReady condition, so their fully admitted time cannot be measured and they are not counted. Enable waitForPodsReady in the Kueue configuration.", readinessUnknown)
	}

	unresolved := 0
	for _, o := range current {
		if o.queue == "" {
			unresolved++
		}
	}
	// The LocalQueues may not be known yet right after the Cluster Agent
	// starts, so only a lasting gap warns.
	k.unresolvedQueueRuns = nextStreak(k.unresolvedQueueRuns, unresolved > 0)
	if k.unresolvedQueueRuns >= unresolvedClusterQueueWarnRuns && !k.warnedUnresolvedQueue {
		k.warnedUnresolvedQueue = true
		log.Warnf("Scheduling goodput: the ClusterQueue of %d GPU Workloads is unknown, so their series have no ClusterQueue tag; group them by kueue_local_queue", unresolved)
	}
}

// kueueOwnTagKeys are the tags the check sets itself (kueueTags and gpu_type).
// Their values from the tagger are left out, so that each keeps one value: the
// tagger has a gpu_type per ResourceFlavor, and a Workload on flavors of
// several GPU models would otherwise be counted under each.
var kueueOwnTagKeys = map[string]struct{}{
	tags.Scheduler: {}, tags.SchedulerQueue: {}, tags.SchedulerWorkload: {},
	tags.KubeNamespace: {}, tags.KueueLocalQueue: {}, tags.KueueClusterQueue: {},
	tags.KueueWorkload: {}, tags.GPUType: {},
}

// workloadTags returns the tags of a Workload: own, then the tags the tagger
// gives its entity, as the Kueue events and the metrics of its pods carry,
// such as its labels as tags and the tags of its queues and ResourceFlavors.
func (k *kueueGoodput) workloadTags(id workloadmeta.EntityID, own []string) []string {
	if k.tagger == nil {
		return own
	}
	// The tagger returns no tags, and no error, for a Workload it does not
	// know yet: an error is a failure of the tagger itself.
	entityTags, err := k.tagger.Tag(common.BuildTaggerEntityID(id), types.OrchestratorCardinality)
	if err != nil {
		if !k.taggerFailing {
			log.Warnf("Scheduling goodput: cannot get the tags of Kueue Workload %s from the tagger, so the series only carry the tags the check sets until it works again: %v", id.ID, err)
		} else {
			log.Debugf("Scheduling goodput: cannot get the tags of Kueue Workload %s from the tagger: %v", id.ID, err)
		}
		k.taggerFailing = true
		return own
	}
	k.taggerFailing = false
	out := append(make([]string, 0, len(own)+len(entityTags)), own...)
	seen := make(map[string]struct{}, len(out))
	for _, tag := range own {
		seen[tag] = struct{}{}
	}
	// Sorted, so that the tags of a Workload, and so its series, do not
	// depend on the order the tagger returns them in.
	entityTags = slices.Clone(entityTags)
	slices.Sort(entityTags)
	for _, tag := range entityTags {
		key, _, _ := strings.Cut(tag, ":")
		if _, owned := kueueOwnTagKeys[key]; owned {
			continue
		}
		if _, duplicate := seen[tag]; duplicate {
			continue
		}
		seen[tag] = struct{}{}
		out = append(out, tag)
	}
	return out
}

func kueueTags(namespace, name, localQueue, clusterQueue string) []string {
	out := []string{tags.Scheduler + ":" + kueueScheduler}
	if namespace != "" {
		out = append(out, tags.KubeNamespace+":"+namespace)
	}
	if localQueue != "" {
		out = append(out, tags.KueueLocalQueue+":"+localQueue)
	}
	if clusterQueue != "" {
		out = append(out, tags.KueueClusterQueue+":"+clusterQueue, tags.SchedulerQueue+":"+clusterQueue)
	}
	return append(out, tags.KueueWorkload+":"+name, tags.SchedulerWorkload+":"+name)
}

func isTrue(conditions map[string]kueueCondition, conditionType string) bool {
	condition, found := conditions[conditionType]
	return found && condition.Status == "True"
}

func nextStreak(streak int, hit bool) int {
	if hit {
		return streak + 1
	}
	return 0
}
