// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver

package schedulergoodput

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/DataDog/datadog-agent/comp/core/tagger/tags"
	kubernetesresourceparsers "github.com/DataDog/datadog-agent/comp/core/workloadmeta/collectors/util/kubernetes_resource_parsers"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// States of a KAI PodGroup. KAI has no equivalent of the Kueue PodsReady
// condition: a PodGroup only records when the scheduler last allocated or
// evicted its pods, and it keeps its UnschedulableOnNodePool condition while
// only some of its pods run. Whether a PodGroup is fully runnable is therefore
// read from its pods.
const (
	// kaiWaiting is not fully runnable: some active pods are pending, or fewer
	// than minMember run, or the owning Job will create pods again.
	kaiWaiting = "waiting"
	// kaiPreempted is evicted after its last start and not fully running again.
	kaiPreempted = "preempted"
	// kaiRunnable has every active pod running, and at least minMember of them.
	kaiRunnable = "runnable"
	// kaiInactive has no active pod and its owning Job is suspended.
	kaiInactive = "inactive"
	// kaiNoPods has no pod and no owning batch Job known to create them, such as
	// a PodGroup left behind by another controller: nothing says it waits.
	kaiNoPods = "no_pods"
	// kaiFinished has no active pod left, and its owning Job completed or
	// failed, or, without a known owner, a pod completed.
	kaiFinished = "finished"

	kaiScheduler = "kai"

	kaiUnschedulableCondition = "UnschedulableOnNodePool"
	// kaiPodGroupAnnotation names the PodGroup of a pod.
	kaiPodGroupAnnotation = "pod-group-name"
	// kaiGPUFractionAnnotation holds the fraction of a GPU that a pod using KAI
	// GPU sharing requests, instead of a resource request.
	kaiGPUFractionAnnotation = "gpu-fraction"

	// ownerStatusTTL is how long the status of an active or suspended owning
	// Job is reused before it is read again.
	ownerStatusTTL = 60 * time.Second
	// jobReadsDeadline bounds the Job reads of a run, below the default check
	// interval, and maxJobReadsPerRun caps them: the other PodGroups are read
	// on the next runs, the ones that were running first. A PodGroup whose Job
	// was not read is not classified for the run (see collect).
	jobReadsDeadline  = 10 * time.Second
	maxJobReadsPerRun = 20
	// maxJobReadFailures is how many reads of the same Job may fail before the
	// PodGroup is treated as having an unknown owner, as when the Cluster Agent
	// may not get Jobs. A Forbidden error falls back at once.
	maxJobReadFailures = 3
)

var kaiStateCategory = map[string]category{
	kaiWaiting:   categoryBadput,
	kaiPreempted: categoryBadput,
	kaiRunnable:  categoryFullyAdmitted,
}

// kaiReasonCategories maps KAI reasons to the general categories. A reason
// that is not listed is other_or_unknown: that includes PodSchedulingErrors,
// which covers both missing capacity and unsatisfied placement.
var kaiReasonCategories = map[string]reasonCategory{
	"NonPreemptibleOverQuota":   quotaOrCapacity,
	"OverLimit":                 quotaOrCapacity,
	"PreemptionDelayNotElapsed": preemptionOrReclaim,
	"QueueDoesNotExist":         configurationOrRequest,
	"PodSchedulingErrors":       otherOrUnknown,
}

// Reasons the check derives when KAI reports none. They are submitted as
// scheduler_reason, so that the waits they stand for can be told apart.
const (
	// kaiPodsPending is a PodGroup that KAI scheduled, but none of whose
	// active pods runs yet (image pull, node or kubelet startup).
	kaiPodsPending = "PodsPending"
	// kaiPartiallyRunning is partial scheduling: some active pods run, others
	// do not, so the PodGroup cannot make progress yet.
	kaiPartiallyRunning = "PartiallyRunning"
	// kaiNoPodsReason is a PodGroup whose Job has not created its pods yet, or
	// created them again after an eviction.
	kaiNoPodsReason = "NoPods"
	// kaiEvicted is a PodGroup that KAI evicted and has not started again.
	kaiEvicted = "Evicted"
)

var kaiDerivedReasonCategories = map[string]reasonCategory{
	kaiPodsPending:      startupOrSystem,
	kaiPartiallyRunning: startupOrSystem,
	kaiNoPodsReason:     startupOrSystem,
	kaiEvicted:          preemptionOrReclaim,
}

// podSource returns the pods that KAI schedules, which the Cluster Agent
// workloadmeta does not hold with their GPU requests. It is safe for
// concurrent use.
type podSource interface {
	// list returns the pods, or errPodsNotSynced until the first list completed.
	list(ctx context.Context) ([]*corev1.Pod, error)
	// stop releases the source, which starts again on the next list.
	stop()
	// close releases the source for good.
	close()
}

// jobGetter reads the batch Jobs that own PodGroups without pods.
type jobGetter interface {
	// getJob returns a batch Job, or nil when it does not exist.
	getJob(ctx context.Context, namespace, name string) (*batchv1.Job, error)
}

var errPodsNotSynced = errors.New("the pods are not listed yet")

// ownerStatus is the status of the owning batch Job of a PodGroup.
type ownerStatus struct {
	// finishedAt is when the Job completed or failed, zero while it is active
	// and will create pods again.
	finishedAt time.Time
	// suspended is true when the Job is suspended, so it creates no pods
	// until it is resumed.
	suspended bool
}

type cachedOwner struct {
	status ownerStatus
	readAt time.Time
}

type kaiPodGroup struct {
	*workloadmeta.KubernetesKAIPodGroup
	data *kubernetesresourceparsers.KAIPodGroupEvents
}

// kaiGoodput computes the scheduling goodput of KAI PodGroups.
type kaiGoodput struct {
	pods    podSource
	jobs    jobGetter
	tracker *tracker
	owners  map[string]cachedOwner

	// jobFailures counts the consecutive failed reads of the owning Job of
	// each PodGroup.
	jobFailures map[string]int

	apiFailing        bool
	jobLookupsFailing bool
	skipping          bool
}

func newKAIGoodput(pods podSource, jobs jobGetter) *kaiGoodput {
	return &kaiGoodput{
		pods:        pods,
		jobs:        jobs,
		tracker:     newTracker(kaiCutoff),
		owners:      map[string]cachedOwner{},
		jobFailures: map[string]int{},
	}
}

// reset forgets the baseline and stops the pod source, such as when this
// replica stops being the leader.
func (k *kaiGoodput) reset() {
	k.tracker.reset()
	k.pods.stop()
}

// kaiCutoff returns when the last interval of a PodGroup ends. Running ends
// with the last pod, whether the Job then retries or completes: the time the
// Job controller takes to mark the Job complete is not GPU time. A wait, such
// as for a retry, lasts until the Job gives up, which can be after its last pod.
func kaiCutoff(previous, current observation, previousRun time.Time) (time.Time, bool) {
	podCutoff := current.finishedAt
	if !podCutoff.IsZero() && podCutoff.Before(previousRun) {
		// A pod that terminated before the previous run belongs to an earlier
		// attempt, such as a failed pod kept after its retry was deleted, so it
		// cannot end this interval.
		podCutoff = time.Time{}
	}
	switch {
	case previous.state == kaiRunnable:
		if podCutoff.IsZero() {
			podCutoff = current.ownerFinishedAt
		}
		return podCutoff, !podCutoff.IsZero()
	case current.state == kaiFinished:
		cutoff := podCutoff
		if current.ownerFinishedAt.After(cutoff) {
			cutoff = current.ownerFinishedAt
		}
		return cutoff, !cutoff.IsZero()
	default:
		return time.Time{}, false
	}
}

// collect returns the contributions of the PodGroups since the previous run.
func (k *kaiGoodput) collect(ctx context.Context, entities []*workloadmeta.KubernetesKAIPodGroup, now time.Time) []contribution {
	podGroups := make([]kaiPodGroup, 0, len(entities))
	for _, entity := range entities {
		data, ok := entity.SchedulerEvents.(*kubernetesresourceparsers.KAIPodGroupEvents)
		if entity.UID == "" || !ok || data == nil || data.Goodput == nil {
			continue
		}
		podGroups = append(podGroups, kaiPodGroup{entity, data})
	}
	if len(podGroups) == 0 {
		// Nothing to count, so the pods are not read.
		return k.tracker.update(nil, now)
	}

	pods, err := k.pods.list(ctx)
	if err != nil {
		// Without the pods the next interval cannot be attributed, so it starts
		// a new baseline. The pod source reports why itself: watch errors and
		// a lasting failure to sync, such as without RBAC on pods. Other errors
		// come from creating the informer, and only the first of a streak warns.
		k.tracker.reset()
		if errors.Is(err, errPodsNotSynced) || errors.Is(err, errPodSourceClosed) {
			return nil
		}
		apiErrors.Inc(kaiScheduler, "start_pod_informer")
		if !k.apiFailing {
			log.Warnf("Cannot watch the pods of the KAI scheduler: %v", err)
		}
		k.apiFailing = true
		return nil
	}
	k.apiFailing = false

	podsByGroup := groupPods(pods)
	owners, unread := k.ownerStatuses(ctx, podGroups, podsByGroup, now)
	current := make(map[string]observation, len(podGroups))
	skipped := 0
	for _, pg := range podGroups {
		var owner *ownerStatus
		if status, found := owners[pg.UID]; found {
			owner = &status
		}
		previous, tracked := k.tracker.tracked(pg.UID)
		if _, found := unread[pg.UID]; found && tracked {
			current[pg.UID] = holdWithoutJob(previous, podsByGroup[podGroupKey{pg.Namespace, pg.Name}])
			continue
		}
		o, gpusKnown, err := observeKAI(pg, podsByGroup[podGroupKey{pg.Namespace, pg.Name}], owner)
		if err != nil {
			// Not tracking it means it re-baselines once it can be read, instead
			// of contributing a guess.
			skipped++
			log.Debugf("Scheduling goodput: skipping KAI PodGroup %s/%s: %v", pg.Namespace, pg.Name, err)
			continue
		}
		if !gpusKnown {
			// Pods can be briefly missing, such as between an eviction and the
			// replacement pod: keep the request and the GPU model, so that the
			// series of a PodGroup do not change meanwhile.
			o.gpus, o.gpuType = 0, ""
			if tracked {
				o.gpus, o.gpuType = previous.gpus, previous.gpuType
			}
		}
		if o.gpus <= 0 && !tracked {
			continue
		}
		if o.finished && !tracked {
			// Already finished when first seen: there is no interval to attribute.
			continue
		}
		current[pg.UID] = o
	}
	if skipped > 0 {
		skippedWorkloads.Add(float64(skipped), kaiScheduler)
		if !k.skipping {
			log.Warnf("Scheduling goodput: %d KAI PodGroups could not be read and are not counted; enable debug logs for details", skipped)
		}
	}
	k.skipping = skipped > 0

	return k.tracker.update(current, now)
}

// holdWithoutJob returns the observation of a tracked PodGroup without an
// active pod whose owning Job was not read on this run. Without its Job, it
// cannot be told apart from a finished one, so it is not classified: it keeps
// its previous observation. One that was running ended with its last pod,
// which needs no Job: that interval counts until then, and the PodGroup does
// not keep running. A wait can last until the Job gives up, so its interval
// contributes nothing.
func holdWithoutJob(previous observation, pods []*corev1.Pod) observation {
	held := previous
	if held.category != categoryFullyAdmitted {
		held.skipInterval = true
		return held
	}
	held.category = categoryNone
	held.ownerFinishedAt = time.Time{}
	held.finishedAt = time.Time{}
	for _, pod := range pods {
		if finished := podFinishedAt(pod); finished.After(held.finishedAt) {
			held.finishedAt = finished
		}
	}
	return held
}

// observeKAI classifies a PodGroup. gpusKnown is false when it has no active
// pod, so that the request of the previous run can be kept.
func observeKAI(pg kaiPodGroup, pods []*corev1.Pod, owner *ownerStatus) (observation, bool, error) {
	state, reason := classifyKAI(pg, pods, owner)
	o := observation{
		state:    state,
		category: kaiStateCategory[state],
		finished: state == kaiFinished,
		tags:     kaiTags(pg.Namespace, pg.Name, pg.QueueName),
	}
	if o.category == categoryBadput {
		o.reason = reason
		o.cause = kaiCause(state, reason)
	}
	if state == kaiFinished && owner != nil {
		o.ownerFinishedAt = owner.finishedAt
	}

	var models []string
	active := 0
	for _, pod := range pods {
		if !isActive(pod) {
			continue
		}
		active++
		gpus, err := kaiPodGPUs(pod)
		if err != nil {
			return observation{}, false, err
		}
		o.gpus += gpus
		if gpus > 0 {
			models = append(models, podGPUModel(&pod.Spec))
		}
	}
	if active == 0 {
		// Running stops when the last pod terminates, even if the Job retries.
		for _, pod := range pods {
			if finished := podFinishedAt(pod); finished.After(o.finishedAt) {
				o.finishedAt = finished
			}
		}
		return o, false, nil
	}
	o.gpuType = single(models)
	return o, true, nil
}

// classifyKAI classifies a PodGroup from its pods, and from its owning Job when
// it has no active pod. owner is nil when the owner is unknown: it is not a
// batch Job, or it was not or could not be read.
func classifyKAI(pg kaiPodGroup, pods []*corev1.Pod, owner *ownerStatus) (string, string) {
	var active []*corev1.Pod
	succeeded, terminated := 0, false
	for _, pod := range pods {
		switch {
		case isActive(pod):
			active = append(active, pod)
		case pod.Status.Phase == corev1.PodSucceeded:
			succeeded++
			terminated = true
		case pod.Status.Phase == corev1.PodFailed:
			terminated = true
		}
	}

	if len(active) == 0 {
		switch {
		case owner != nil && !owner.finishedAt.IsZero():
			return kaiFinished, ""
		case owner != nil && owner.suspended:
			return kaiInactive, ""
		case owner == nil && terminated:
			return kaiFinished, ""
		case owner == nil && len(pods) == 0:
			return kaiNoPods, ""
		}
		// Otherwise the Job is still active, so it will create pods again: after
		// an eviction or a failed pod, the PodGroup waits for its replacement.
	}

	running := 0
	for _, pod := range active {
		if isRunning(pod) {
			running++
		}
	}
	// Every active pod must run, not only minMember of them: a Job whose
	// PodGroup has the default minMember of 1 would otherwise be fully admitted
	// with one of its pods running and the others pending. Pods that already
	// completed count towards minMember, so a gang whose first ranks finished
	// keeps running fully admitted.
	if len(active) > 0 && running == len(active) && running+succeeded >= int(max(pg.data.Goodput.MinMember, 1)) {
		return kaiRunnable, ""
	}

	lastStart, lastEviction := pg.data.LastStartTime, pg.data.LastEvictionTime
	if !lastEviction.IsZero() && (lastStart.IsZero() || !lastEviction.Before(lastStart)) {
		return kaiPreempted, kaiEvicted
	}
	return kaiWaiting, kaiWaitingReason(pg.data, active, running)
}

// kaiWaitingReason returns the KAI reason a PodGroup waits, or, when KAI
// reports none, whether some of its active pods run, none does, or it has none.
func kaiWaitingReason(data *kubernetesresourceparsers.KAIPodGroupEvents, active []*corev1.Pod, running int) string {
	for _, condition := range data.SchedulingConditions {
		if condition.Type != kaiUnschedulableCondition || condition.Status != "True" {
			continue
		}
		for _, explanation := range condition.Explanations {
			if explanation.Reason != "" {
				return explanation.Reason
			}
		}
		if condition.Reason != "" {
			return condition.Reason
		}
		return kaiUnschedulableCondition
	}
	switch {
	case len(active) == 0:
		return kaiNoPodsReason
	case running > 0:
		return kaiPartiallyRunning
	default:
		return kaiPodsPending
	}
}

func kaiCause(state, reason string) reasonCategory {
	if state == kaiPreempted {
		return preemptionOrReclaim
	}
	if cause, found := kaiReasonCategories[reason]; found {
		return cause
	}
	if cause, found := kaiDerivedReasonCategories[reason]; found {
		return cause
	}
	return otherOrUnknown
}

// kaiPodGPUs returns the GPU request of a pod, plus a KAI GPU fraction.
func kaiPodGPUs(pod *corev1.Pod) (float64, error) {
	gpus, err := podGPUs(&pod.Spec)
	if err != nil {
		return 0, err
	}
	if fraction := pod.Annotations[kaiGPUFractionAnnotation]; fraction != "" {
		value, err := strconv.ParseFloat(fraction, 64)
		if err != nil || value < 0 || math.IsNaN(value) || math.IsInf(value, 0) {
			return 0, fmt.Errorf("invalid %s annotation %q", kaiGPUFractionAnnotation, fraction)
		}
		gpus += value
	}
	return gpus, nil
}

// ownerStatuses returns the status of the owning batch Job of the tracked
// PodGroups without an active pod, by uid. Only those PodGroups need it, to
// tell a Job that will create pods again from one that is done, so a cluster
// normally makes no extra request. A finished Job is read once, and an active
// or suspended one at most every ownerStatusTTL.
//
// unread holds the PodGroups that have an owning Job that was not read on this
// run, because of the cap, the deadline or an error.
func (k *kaiGoodput) ownerStatuses(ctx context.Context, podGroups []kaiPodGroup, podsByGroup map[podGroupKey][]*corev1.Pod, now time.Time) (owners map[string]ownerStatus, unread map[string]struct{}) {
	ctx, cancel := context.WithTimeout(ctx, jobReadsDeadline)
	defer cancel()
	owners, unread = map[string]ownerStatus{}, map[string]struct{}{}
	present := make(map[string]struct{}, len(podGroups))
	var toRead []kaiPodGroup
	for _, pg := range podGroups {
		present[pg.UID] = struct{}{}
		if _, tracked := k.tracker.tracked(pg.UID); !tracked {
			continue
		}
		if hasActivePod(podsByGroup[podGroupKey{pg.Namespace, pg.Name}]) {
			// A status read before these pods ran says nothing about how the Job
			// ended once they stop.
			delete(k.owners, pg.UID)
			delete(k.jobFailures, pg.UID)
			continue
		}
		if cached, found := k.owners[pg.UID]; found && (!cached.status.finishedAt.IsZero() || now.Sub(cached.readAt) < ownerStatusTTL) {
			owners[pg.UID] = cached.status
			continue
		}
		if pg.data.Goodput.OwnerJob != "" {
			toRead = append(toRead, pg)
		}
	}
	// The PodGroups that were running are read first: their Job decides
	// whether they finished.
	sort.SliceStable(toRead, func(i, j int) bool {
		previousI, _ := k.tracker.tracked(toRead[i].UID)
		previousJ, _ := k.tracker.tracked(toRead[j].UID)
		return previousI.state == kaiRunnable && previousJ.state != kaiRunnable
	})

	failures := 0
	for i, pg := range toRead {
		if i >= maxJobReadsPerRun || ctx.Err() != nil {
			unread[pg.UID] = struct{}{}
			continue
		}
		job, err := k.jobs.getJob(ctx, pg.Namespace, pg.data.Goodput.OwnerJob)
		if err != nil && ctx.Err() != nil {
			// The run deadline expired or the check stopped: this is not a
			// failure of the Job, so the PodGroup only waits for the next run.
			unread[pg.UID] = struct{}{}
			continue
		}
		if err != nil {
			failures++
			apiErrors.Inc(kaiScheduler, "get_job")
			log.Debugf("Scheduling goodput: cannot read Job %s/%s: %v", pg.Namespace, pg.data.Goodput.OwnerJob, err)
			k.jobFailures[pg.UID]++
			if !apierrors.IsForbidden(err) && k.jobFailures[pg.UID] < maxJobReadFailures {
				unread[pg.UID] = struct{}{}
			}
			// Otherwise the PodGroup is treated as having an unknown owner.
			continue
		}
		delete(k.jobFailures, pg.UID)
		if job != nil && pg.data.Goodput.OwnerJobUID != "" && string(job.UID) != pg.data.Goodput.OwnerJobUID {
			// A Job created again under the same name: the owner was deleted.
			job = nil
		}
		status := jobStatus(job, now)
		owners[pg.UID] = status
		if previous, _ := k.tracker.tracked(pg.UID); previous.state != kaiRunnable {
			// Right after its pods stop, the Job controller may not have marked
			// the Job finished yet, so that first read is not reused.
			k.owners[pg.UID] = cachedOwner{status: status, readAt: now}
		}
	}
	if failures > 0 && !k.jobLookupsFailing {
		log.Warnf("Scheduling goodput: cannot read the owning Job of %d KAI PodGroups without pods; check that the Cluster Agent can get batch Jobs", failures)
	}
	k.jobLookupsFailing = failures > 0
	for uid := range k.owners {
		if _, found := present[uid]; !found {
			delete(k.owners, uid)
		}
	}
	for uid := range k.jobFailures {
		if _, found := present[uid]; !found {
			delete(k.jobFailures, uid)
		}
	}
	return owners, unread
}

// jobStatus returns whether a batch Job completed or failed, and when. A
// deleted Job will never create pods again.
func jobStatus(job *batchv1.Job, now time.Time) ownerStatus {
	if job == nil {
		return ownerStatus{finishedAt: now}
	}
	for _, condition := range job.Status.Conditions {
		if (condition.Type == batchv1.JobComplete || condition.Type == batchv1.JobFailed) && condition.Status == corev1.ConditionTrue {
			if condition.LastTransitionTime.IsZero() {
				return ownerStatus{finishedAt: now}
			}
			return ownerStatus{finishedAt: condition.LastTransitionTime.Time}
		}
	}
	return ownerStatus{suspended: job.Spec.Suspend != nil && *job.Spec.Suspend}
}

type podGroupKey struct{ namespace, name string }

func groupPods(pods []*corev1.Pod) map[podGroupKey][]*corev1.Pod {
	groups := map[podGroupKey][]*corev1.Pod{}
	for _, pod := range pods {
		if name := pod.Annotations[kaiPodGroupAnnotation]; name != "" {
			key := podGroupKey{pod.Namespace, name}
			groups[key] = append(groups[key], pod)
		}
	}
	return groups
}

// isActive tells whether a pod holds its resources. Unknown means the node
// stopped reporting the pod, which still holds its GPUs.
func isActive(pod *corev1.Pod) bool {
	switch pod.Status.Phase {
	case corev1.PodPending, corev1.PodRunning, corev1.PodUnknown:
		return true
	}
	return false
}

func hasActivePod(pods []*corev1.Pod) bool {
	for _, pod := range pods {
		if isActive(pod) {
			return true
		}
	}
	return false
}

// isRunning tells whether a pod runs. A pod being deleted, such as an evicted
// one, is on its way out and does not count as running.
func isRunning(pod *corev1.Pod) bool {
	return pod.Status.Phase == corev1.PodRunning && pod.DeletionTimestamp == nil
}

// podFinishedAt returns when the last container of a pod terminated. Init
// containers count too: a pod whose init container failed has no other
// termination, and a native sidecar can terminate after the app containers.
func podFinishedAt(pod *corev1.Pod) time.Time {
	var finished time.Time
	for _, statuses := range [][]corev1.ContainerStatus{pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses} {
		for _, status := range statuses {
			if terminated := status.State.Terminated; terminated != nil && terminated.FinishedAt.After(finished) {
				finished = terminated.FinishedAt.Time
			}
		}
	}
	return finished
}

func kaiTags(namespace, name, queue string) []string {
	out := []string{tags.Scheduler + ":" + kaiScheduler}
	if namespace != "" {
		out = append(out, tags.KubeNamespace+":"+namespace)
	}
	if queue != "" {
		out = append(out, tags.KAIQueue+":"+queue, tags.SchedulerQueue+":"+queue)
	}
	return append(out, tags.KAIPodGroup+":"+name, tags.SchedulerWorkload+":"+name)
}
