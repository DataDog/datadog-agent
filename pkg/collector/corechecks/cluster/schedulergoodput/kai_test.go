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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	kubernetesresourceparsers "github.com/DataDog/datadog-agent/comp/core/workloadmeta/collectors/util/kubernetes_resource_parsers"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	gpuutil "github.com/DataDog/datadog-agent/pkg/util/gpu"
)

type podGroupOption func(*kubernetesresourceparsers.KAIPodGroupEvents)

func minMember(n int32) podGroupOption {
	return func(data *kubernetesresourceparsers.KAIPodGroupEvents) { data.Goodput.MinMember = n }
}

func ownedByJob(data *kubernetesresourceparsers.KAIPodGroupEvents) { data.Goodput.OwnerJob = "train" }

func ownerUID(uid string) podGroupOption {
	return func(data *kubernetesresourceparsers.KAIPodGroupEvents) { data.Goodput.OwnerJobUID = uid }
}

func started(seconds float64) podGroupOption {
	return func(data *kubernetesresourceparsers.KAIPodGroupEvents) { data.LastStartTime = at(seconds) }
}

func evicted(seconds float64) podGroupOption {
	return func(data *kubernetesresourceparsers.KAIPodGroupEvents) { data.LastEvictionTime = at(seconds) }
}

func unschedulable(reason string) podGroupOption {
	return func(data *kubernetesresourceparsers.KAIPodGroupEvents) {
		data.SchedulingConditions = []kubernetesresourceparsers.KAISchedulingCondition{{
			Type: kaiUnschedulableCondition, Status: "True", Reason: "Unschedulable",
			Explanations: []kubernetesresourceparsers.KAISchedulingExplanation{{Reason: reason}},
		}}
	}
}

// kaiPodGroup builds a PodGroup named name in the ns namespace and team-a queue.
// Its uid is its name.
func newKAIPodGroup(name string, options ...podGroupOption) *workloadmeta.KubernetesKAIPodGroup {
	data := &kubernetesresourceparsers.KAIPodGroupEvents{Goodput: &kubernetesresourceparsers.KAIPodGroupGoodput{MinMember: 1}}
	for _, option := range options {
		option(data)
	}
	return &workloadmeta.KubernetesKAIPodGroup{
		EntityID:        workloadmeta.EntityID{Kind: workloadmeta.KindKubernetesKAIPodGroup, ID: "ns/" + name},
		EntityMeta:      workloadmeta.EntityMeta{Name: name, Namespace: "ns", UID: name},
		QueueName:       "team-a",
		SchedulerEvents: data,
	}
}

type podOption func(*corev1.Pod)

func phase(p corev1.PodPhase) podOption { return func(pod *corev1.Pod) { pod.Status.Phase = p } }

func deleting(pod *corev1.Pod) { pod.DeletionTimestamp = &metav1.Time{Time: start} }

func terminatedAt(seconds float64) podOption {
	return func(pod *corev1.Pod) {
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{{State: corev1.ContainerState{
			Terminated: &corev1.ContainerStateTerminated{FinishedAt: metav1.Time{Time: at(seconds)}},
		}}}
	}
}

func modelSelector(product string) podOption {
	return func(pod *corev1.Pod) {
		pod.Spec.NodeSelector = map[string]string{gpuutil.GFDProductLabel: product}
	}
}

// kaiPod builds a running pod of the pg PodGroup that requests gpus GPUs.
func kaiPod(podGroup string, index int, gpus string, options ...podOption) corev1.Pod {
	pod := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: fmt.Sprintf("%s-%d", podGroup, index), Namespace: "ns",
			Annotations: map[string]string{kaiPodGroupAnnotation: podGroup},
		},
		Spec:   corev1.PodSpec{Containers: []corev1.Container{gpuContainer(gpus)}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	for _, option := range options {
		option(&pod)
	}
	return pod
}

// fakeKAI serves the pods and Jobs of the tests.
type fakeKAI struct {
	pods     []corev1.Pod
	jobs     map[string]*batchv1.Job
	podsErr  error
	jobErr   error
	jobReads int
	lists    int
	stops    int
	// onJobRead runs on each Job read, such as to expire the run context.
	onJobRead func()
}

func (f *fakeKAI) list(context.Context) ([]*corev1.Pod, error) {
	f.lists++
	pods := make([]*corev1.Pod, len(f.pods))
	for i := range f.pods {
		pods[i] = &f.pods[i]
	}
	return pods, f.podsErr
}

func (f *fakeKAI) stop() { f.stops++ }

func (f *fakeKAI) close() { f.stops++ }

func (f *fakeKAI) getJob(_ context.Context, namespace, name string) (*batchv1.Job, error) {
	f.jobReads++
	if f.onJobRead != nil {
		f.onJobRead()
	}
	if f.jobErr != nil {
		return nil, f.jobErr
	}
	return f.jobs[namespace+"/"+name], nil
}

func activeJob() *batchv1.Job { return &batchv1.Job{} }

func failedJob(seconds float64) *batchv1.Job {
	return &batchv1.Job{Status: batchv1.JobStatus{Conditions: []batchv1.JobCondition{{
		Type: batchv1.JobFailed, Status: corev1.ConditionTrue, LastTransitionTime: metav1.Time{Time: at(seconds)},
	}}}}
}

// kaiRun is a KAI collector driven by the test clock.
type kaiRun struct {
	*kaiGoodput
	t   *testing.T
	api *fakeKAI
	now time.Time
}

func newKAIRun(t *testing.T) *kaiRun {
	r := &kaiRun{t: t, api: &fakeKAI{jobs: map[string]*batchv1.Job{}}}
	r.kaiGoodput = newKAIGoodput(r.api, r.api)
	return r
}

// run collects at the given second with the given PodGroups and pods.
func (r *kaiRun) run(seconds float64, podGroups []*workloadmeta.KubernetesKAIPodGroup, pods ...corev1.Pod) []contribution {
	r.now = at(seconds)
	r.api.pods = pods
	return r.collect(r.t.Context(), podGroups, r.now)
}

func pgs(podGroups ...*workloadmeta.KubernetesKAIPodGroup) []*workloadmeta.KubernetesKAIPodGroup {
	return podGroups
}

func TestClassifyKAI(t *testing.T) {
	active := &ownerStatus{}
	tests := []struct {
		name       string
		pg         *workloadmeta.KubernetesKAIPodGroup
		pods       []corev1.Pod
		owner      *ownerStatus
		wantState  string
		wantReason string
	}{
		{"pending", newKAIPodGroup("pg"), []corev1.Pod{kaiPod("pg", 0, "1", phase(corev1.PodPending))}, nil, kaiWaiting, kaiPodsPending},
		{"partial with minMember 1", newKAIPodGroup("pg"), []corev1.Pod{kaiPod("pg", 0, "1"), kaiPod("pg", 1, "1", phase(corev1.PodPending))}, nil, kaiWaiting, kaiPartiallyRunning},
		{"all running", newKAIPodGroup("pg"), []corev1.Pod{kaiPod("pg", 0, "1"), kaiPod("pg", 1, "1")}, nil, kaiRunnable, ""},
		{"below minMember", newKAIPodGroup("pg", minMember(2)), []corev1.Pod{kaiPod("pg", 0, "1")}, nil, kaiWaiting, kaiPartiallyRunning},
		{"running but deleting", newKAIPodGroup("pg"), []corev1.Pod{kaiPod("pg", 0, "1", deleting)}, nil, kaiWaiting, kaiPodsPending},
		// The node stopped reporting the pod: it is not known to run, but it still holds its GPUs.
		{"unknown pod", newKAIPodGroup("pg"), []corev1.Pod{kaiPod("pg", 0, "1"), kaiPod("pg", 1, "1", phase(corev1.PodUnknown))}, nil, kaiWaiting, kaiPartiallyRunning},
		{"completed ranks count towards minMember", newKAIPodGroup("pg", minMember(4)), []corev1.Pod{
			kaiPod("pg", 0, "1", phase(corev1.PodSucceeded)), kaiPod("pg", 1, "1", phase(corev1.PodSucceeded)), kaiPod("pg", 2, "1"), kaiPod("pg", 3, "1"),
		}, nil, kaiRunnable, ""},
		{"a completed pod does not make a pending one runnable", newKAIPodGroup("pg"), []corev1.Pod{
			kaiPod("pg", 0, "1", phase(corev1.PodSucceeded)), kaiPod("pg", 1, "1", phase(corev1.PodPending)),
		}, nil, kaiWaiting, kaiPodsPending},
		{"done", newKAIPodGroup("pg"), []corev1.Pod{kaiPod("pg", 0, "1", phase(corev1.PodSucceeded)), kaiPod("pg", 1, "1", phase(corev1.PodFailed))}, nil, kaiFinished, ""},
		{"no pods", newKAIPodGroup("pg"), nil, nil, kaiNoPods, ""},
		{"kai reason", newKAIPodGroup("pg", unschedulable("OverLimit")), []corev1.Pod{kaiPod("pg", 0, "1", phase(corev1.PodPending))}, nil, kaiWaiting, "OverLimit"},
		{"evicted after its last start", newKAIPodGroup("pg", started(0), evicted(10)), []corev1.Pod{kaiPod("pg", 0, "1", phase(corev1.PodPending))}, nil, kaiPreempted, kaiEvicted},
		{"started again after the eviction", newKAIPodGroup("pg", started(20), evicted(10)), []corev1.Pod{kaiPod("pg", 0, "1", phase(corev1.PodPending))}, nil, kaiWaiting, kaiPodsPending},
		{"failed pod while the Job retries", newKAIPodGroup("pg"), []corev1.Pod{kaiPod("pg", 0, "1", phase(corev1.PodFailed))}, active, kaiWaiting, kaiNoPodsReason},
		{"failed pod with an unknown owner", newKAIPodGroup("pg"), []corev1.Pod{kaiPod("pg", 0, "1", phase(corev1.PodFailed))}, nil, kaiFinished, ""},
		{"suspended Job without pods", newKAIPodGroup("pg"), nil, &ownerStatus{suspended: true}, kaiInactive, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pods := make([]*corev1.Pod, len(tt.pods))
			for i := range tt.pods {
				pods[i] = &tt.pods[i]
			}
			pg := kaiPodGroup{tt.pg, tt.pg.SchedulerEvents.(*kubernetesresourceparsers.KAIPodGroupEvents)}
			state, reason := classifyKAI(pg, pods, tt.owner)
			assert.Equal(t, tt.wantState, state)
			assert.Equal(t, tt.wantReason, reason)
		})
	}
}

func TestKAICause(t *testing.T) {
	for reason, want := range map[string]reasonCategory{
		"OverLimit":                 quotaOrCapacity,
		"NonPreemptibleOverQuota":   quotaOrCapacity,
		"PodSchedulingErrors":       otherOrUnknown,
		"PreemptionDelayNotElapsed": preemptionOrReclaim,
		"QueueDoesNotExist":         configurationOrRequest,
		kaiPodsPending:              startupOrSystem,
		kaiPartiallyRunning:         startupOrSystem,
		kaiNoPodsReason:             startupOrSystem,
		"SomethingNew":              otherOrUnknown,
	} {
		assert.Equal(t, want, kaiCause(kaiWaiting, reason), reason)
	}
	assert.Equal(t, preemptionOrReclaim, kaiCause(kaiPreempted, kaiEvicted))
}

func TestKAINormalWorkload(t *testing.T) {
	r := newKAIRun(t)
	pg := pgs(newKAIPodGroup("pg", ownedByJob))
	assert.Empty(t, r.run(0, pg, kaiPod("pg", 0, "2", phase(corev1.PodPending))), "the first run is a baseline")
	assert.Equal(t, map[string]float64{"badput/startup_or_system": 30}, gpuSeconds(r.run(15, pg, kaiPod("pg", 0, "2"))))
	assert.Equal(t, map[string]float64{"fully_admitted": 30}, gpuSeconds(r.run(30, pg, kaiPod("pg", 0, "2"))))

	// Finishes 5 seconds into the next interval: only those seconds count.
	// Running ends with the pod, not when the Job is marked complete later.
	r.api.jobs["ns/train"] = &batchv1.Job{Status: batchv1.JobStatus{Conditions: []batchv1.JobCondition{{
		Type: batchv1.JobComplete, Status: corev1.ConditionTrue, LastTransitionTime: metav1.Time{Time: at(42)},
	}}}}
	done := kaiPod("pg", 0, "2", phase(corev1.PodSucceeded), terminatedAt(35))
	assert.Equal(t, map[string]float64{"fully_admitted": 10}, gpuSeconds(r.run(45, pg, done)))
	assert.Empty(t, r.run(60, pg, done))
}

func TestKAIPartialSchedulingCountsTheWholeRequestAsBadput(t *testing.T) {
	// KAI allocated the PodGroup, but one of its pods is still pending: the
	// allocation alone does not end the badput.
	r := newKAIRun(t)
	pg := pgs(newKAIPodGroup("pg", started(0)))
	partial := []corev1.Pod{kaiPod("pg", 0, "3"), kaiPod("pg", 1, "3", phase(corev1.PodPending))}
	r.run(0, pg, partial...)
	got := r.run(15, pg, partial...)
	assert.Equal(t, map[string]float64{"badput/startup_or_system": 90}, gpuSeconds(got))
	badput := points(got, nil)[0]
	assert.Contains(t, badput.tags, "scheduler_reason:PartiallyRunning")

	full := []corev1.Pod{kaiPod("pg", 0, "3"), kaiPod("pg", 1, "3")}
	assert.Equal(t, map[string]float64{"badput/startup_or_system": 90}, gpuSeconds(r.run(30, pg, full...)))
	assert.Equal(t, map[string]float64{"fully_admitted": 90}, gpuSeconds(r.run(45, pg, full...)))
}

func TestKAIPreemptedPodGroupKeepsItsRequestUntilTheJobGivesUp(t *testing.T) {
	r := newKAIRun(t)
	r.api.jobs["ns/train"] = activeJob()
	r.run(0, pgs(newKAIPodGroup("pg", ownedByJob, started(0))), kaiPod("pg", 0, "2"))
	evictedPG := pgs(newKAIPodGroup("pg", ownedByJob, started(0), evicted(5)))
	// The evicted pod is gone and its replacement is not created yet.
	assert.Equal(t, map[string]float64{"fully_admitted": 30}, gpuSeconds(r.run(15, evictedPG)))

	// The request is kept while the Job has no pod.
	waiting := r.run(30, evictedPG)
	require.Len(t, waiting, 1)
	assert.Equal(t, 30.0, waiting[0].gpus*waiting[0].seconds)
	assert.Equal(t, preemptionOrReclaim, waiting[0].cause)
	assert.Equal(t, kaiEvicted, waiting[0].reason)

	// The Job failed 5 seconds into the interval: only those seconds count. Its
	// active status was cached, so the failure is seen once the cache expires.
	r.api.jobs["ns/train"] = failedJob(35)
	r.owners = map[string]cachedOwner{}
	assert.Equal(t, map[string]float64{"badput/preemption_or_reclaim": 10}, gpuSeconds(r.run(45, evictedPG)))
	assert.Empty(t, r.run(60, evictedPG))
}

func TestKAIPodGroupWithoutPodsAndUnknownOwnerIsNotCounted(t *testing.T) {
	// Such as a PodGroup left behind by another controller: nothing says it
	// waits for GPUs, so it must not accrue badput.
	r := newKAIRun(t)
	pg := pgs(newKAIPodGroup("pg"))
	r.run(0, pg, kaiPod("pg", 0, "2"))
	assert.Equal(t, map[string]float64{"fully_admitted": 30}, gpuSeconds(r.run(15, pg)))
	assert.Empty(t, r.run(30, pg))
}

func TestKAIJobFailureTimeClosesTheLastRetryWait(t *testing.T) {
	// The pods failed and the Job waited to retry, then failed: the wait lasts
	// until the Job failure. The pods of the failed attempts do not inflate the
	// request: the PodGroup still needs 2 GPUs, not 6.
	r := newKAIRun(t)
	r.api.jobs["ns/train"] = activeJob()
	pg := pgs(newKAIPodGroup("pg", ownedByJob))
	r.run(0, pg, kaiPod("pg", 0, "2"))
	var failed []corev1.Pod
	for i := 0; i < 3; i++ {
		failed = append(failed, kaiPod("pg", i, "2", phase(corev1.PodFailed), terminatedAt(10)))
	}
	// Running ended when the pods failed, 10 seconds into the interval.
	assert.Equal(t, map[string]float64{"fully_admitted": 20}, gpuSeconds(r.run(15, pg, failed...)))
	r.api.jobs["ns/train"] = failedJob(25)
	assert.Equal(t, map[string]float64{"badput/startup_or_system": 20}, gpuSeconds(r.run(30, pg, failed...)))
}

func TestKAIFailedPodOfAnEarlierAttemptDoesNotEndTheRunningRetry(t *testing.T) {
	r := newKAIRun(t)
	r.api.jobs["ns/train"] = activeJob()
	pg := pgs(newKAIPodGroup("pg", ownedByJob))
	oldFailure := kaiPod("pg", 0, "2", phase(corev1.PodFailed), terminatedAt(5))
	r.run(0, pg, kaiPod("pg", 1, "2"))
	r.run(15, pg, oldFailure, kaiPod("pg", 1, "2"))
	// The retry was deleted and its termination time is unknown, so the
	// interval it was observed running counts in full.
	assert.Equal(t, map[string]float64{"fully_admitted": 30}, gpuSeconds(r.run(30, pg, oldFailure)))
}

func TestKAICPUPodsCountNoGPUTime(t *testing.T) {
	r := newKAIRun(t)
	podGroups := pgs(newKAIPodGroup("pg"), newKAIPodGroup("cpu"))
	r.run(0, podGroups, kaiPod("pg", 0, "2"), kaiPod("pg", 1, "0"), kaiPod("cpu", 0, "0"))
	tail := []corev1.Pod{kaiPod("pg", 0, "2", phase(corev1.PodSucceeded)), kaiPod("pg", 1, "0"), kaiPod("cpu", 0, "0")}
	// The last GPU interval still counts the GPUs of the previous run; a
	// PodGroup that never requested a GPU is not counted.
	got := r.run(15, podGroups, tail...)
	require.Len(t, got, 1)
	assert.Contains(t, got[0].tags, "kai_pod_group:pg")
	assert.Equal(t, map[string]float64{"fully_admitted": 30}, gpuSeconds(got))
	assert.Empty(t, r.run(30, podGroups, tail...))
}

func TestKAIFailedInitContainerClosesTheLastInterval(t *testing.T) {
	r := newKAIRun(t)
	pg := pgs(newKAIPodGroup("pg"))
	r.run(0, pg, kaiPod("pg", 0, "2", phase(corev1.PodPending)))
	failed := kaiPod("pg", 0, "2", phase(corev1.PodFailed))
	failed.Status.InitContainerStatuses = []corev1.ContainerStatus{{State: corev1.ContainerState{
		Terminated: &corev1.ContainerStateTerminated{FinishedAt: metav1.Time{Time: at(5)}},
	}}}
	assert.Equal(t, map[string]float64{"badput/startup_or_system": 10}, gpuSeconds(r.run(15, pg, failed)))
}

func TestKAIGPUFractionIsCounted(t *testing.T) {
	r := newKAIRun(t)
	pg := pgs(newKAIPodGroup("pg"))
	shared := kaiPod("pg", 0, "0")
	shared.Annotations[kaiGPUFractionAnnotation] = "0.5"
	r.run(0, pg, shared)
	assert.Equal(t, map[string]float64{"fully_admitted": 5}, gpuSeconds(r.run(10, pg, shared)))

	for i, fraction := range []string{"half", "NaN", "+Inf", "-1"} {
		shared.Annotations[kaiGPUFractionAnnotation] = fraction
		assert.Empty(t, r.run(float64(20+10*i), pg, shared), "a PodGroup whose request is %q is not counted", fraction)
	}
}

func TestKAIGPUTypeFollowsTheModelTheActivePodsRequire(t *testing.T) {
	r := newKAIRun(t)
	r.api.jobs["ns/train"] = activeJob()
	pg := pgs(newKAIPodGroup("pg", ownedByJob))
	a100 := kaiPod("pg", 0, "1", phase(corev1.PodPending), modelSelector("NVIDIA-A100-SXM4-80GB"))
	h100 := kaiPod("pg", 1, "1", phase(corev1.PodPending), modelSelector("NVIDIA-H100-80GB-HBM3"))
	gpuTypeAt := func(seconds float64, pods ...corev1.Pod) string {
		got := r.run(seconds, pg, pods...)
		require.Len(t, got, 1)
		return got[0].gpuType
	}

	r.run(0, pg, a100)
	assert.Equal(t, "a100", gpuTypeAt(10, a100))
	gpuTypeAt(20)
	assert.Equal(t, "a100", gpuTypeAt(30, a100, h100), "the model is kept while the pods are briefly missing")
	assert.Equal(t, "", gpuTypeAt(40, a100, h100), "pods requiring different models have no single model")
}

func TestKAIAPIFailureResetsTheBaseline(t *testing.T) {
	r := newKAIRun(t)
	pg := pgs(newKAIPodGroup("pg"))
	r.run(0, pg, kaiPod("pg", 0, "1"))
	r.api.podsErr = errors.New("forbidden")
	assert.Empty(t, r.run(10, pg, kaiPod("pg", 0, "1")))
	r.api.podsErr = nil
	assert.Empty(t, r.run(20, pg, kaiPod("pg", 0, "1")), "the run after a failure only sets a new baseline")
	assert.Equal(t, map[string]float64{"fully_admitted": 10}, gpuSeconds(r.run(30, pg, kaiPod("pg", 0, "1"))))
}

func TestKAIOwnerJobReads(t *testing.T) {
	t.Run("an active Job is read again only after the TTL", func(t *testing.T) {
		r := newKAIRun(t)
		r.api.jobs["ns/train"] = activeJob()
		pg := pgs(newKAIPodGroup("pg", ownedByJob))
		r.run(0, pg, kaiPod("pg", 0, "1", phase(corev1.PodPending)))
		r.run(10, pg)
		r.run(20, pg)
		assert.Equal(t, 1, r.api.jobReads)
		r.run(10+ownerStatusTTL.Seconds(), pg)
		assert.Equal(t, 2, r.api.jobReads)
	})
	t.Run("the Job is read again after a retry ran", func(t *testing.T) {
		r := newKAIRun(t)
		r.api.jobs["ns/train"] = activeJob()
		pg := pgs(newKAIPodGroup("pg", ownedByJob))
		r.run(0, pg, kaiPod("pg", 0, "1", phase(corev1.PodPending)))
		r.run(10, pg)
		r.run(20, pg, kaiPod("pg", 1, "1", phase(corev1.PodPending)))
		r.run(30, pg)
		assert.Equal(t, 2, r.api.jobReads)
	})
	t.Run("the first read right after the pods stop running is not reused", func(t *testing.T) {
		r := newKAIRun(t)
		r.api.jobs["ns/train"] = activeJob()
		pg := pgs(newKAIPodGroup("pg", ownedByJob))
		r.run(0, pg, kaiPod("pg", 0, "1"))
		r.run(10, pg)
		r.run(20, pg)
		assert.Equal(t, 2, r.api.jobReads)
	})
	t.Run("a Job that keeps failing falls back to an unknown owner", func(t *testing.T) {
		r := newKAIRun(t)
		r.api.jobErr = errors.New("timeout")
		pg := pgs(newKAIPodGroup("pg", ownedByJob))
		r.run(0, pg, kaiPod("pg", 0, "1", phase(corev1.PodPending)))
		assert.Empty(t, r.run(10, pg))
		assert.Empty(t, r.run(20, pg))
		assert.True(t, r.jobLookupsFailing)
		// The third failure: without pods and without a known owner, nothing
		// says it waits, so it is no longer counted.
		assert.Equal(t, map[string]float64{"badput/startup_or_system": 10}, gpuSeconds(r.run(30, pg)))
		assert.Empty(t, r.run(40, pg))
	})
	t.Run("reads stopped by the run deadline are not Job failures", func(t *testing.T) {
		r := newKAIRun(t)
		pg := pgs(newKAIPodGroup("pg", ownedByJob))
		r.run(0, pg, kaiPod("pg", 0, "1", phase(corev1.PodPending)))
		r.api.jobErr = context.DeadlineExceeded
		for _, seconds := range []float64{10, 20, 30, 40} {
			ctx, cancel := context.WithCancel(t.Context())
			r.api.onJobRead = cancel
			r.now, r.api.pods = at(seconds), nil
			assert.Empty(t, r.collect(ctx, pg, r.now))
		}
		_, tracked := r.tracker.tracked("pg")
		assert.True(t, tracked, "it still waits for its Job instead of falling back to an unknown owner")
		assert.False(t, r.jobLookupsFailing)
	})
	t.Run("a Forbidden error falls back to an unknown owner at once", func(t *testing.T) {
		r := newKAIRun(t)
		r.api.jobErr = apierrors.NewForbidden(schema.GroupResource{Group: "batch", Resource: "jobs"}, "train", errors.New("no RBAC"))
		pg := pgs(newKAIPodGroup("pg", ownedByJob))
		r.run(0, pg, kaiPod("pg", 0, "2", phase(corev1.PodPending)))
		failed := kaiPod("pg", 0, "2", phase(corev1.PodFailed), terminatedAt(5))
		// A terminated pod and an unknown owner: finished at the pod's end.
		assert.Equal(t, map[string]float64{"badput/startup_or_system": 10}, gpuSeconds(r.run(10, pg, failed)))
		assert.Empty(t, r.run(20, pg, failed), "a finished PodGroup is not tracked any longer")
	})
	t.Run("the Jobs of PodGroups that were running are read first", func(t *testing.T) {
		r := newKAIRun(t)
		var podGroups []*workloadmeta.KubernetesKAIPodGroup
		var first []corev1.Pod
		for i := 0; i < maxJobReadsPerRun; i++ {
			name := fmt.Sprintf("waiting%d", i)
			podGroups = append(podGroups, newKAIPodGroup(name, ownedByJob))
			first = append(first, kaiPod(name, 0, "1", phase(corev1.PodPending)))
		}
		podGroups = append(podGroups, newKAIPodGroup("running", ownedByJob))
		first = append(first, kaiPod("running", 0, "1"))
		r.run(0, podGroups, first...)
		r.api.jobs["ns/train"] = &batchv1.Job{Status: batchv1.JobStatus{Conditions: []batchv1.JobCondition{{
			Type: batchv1.JobComplete, Status: corev1.ConditionTrue, LastTransitionTime: metav1.Time{Time: at(5)},
		}}}}
		r.run(10, podGroups)
		_, tracked := r.tracker.tracked("running")
		assert.False(t, tracked, "its Job was read within the cap, so it finished")
	})
}

func TestJobStatus(t *testing.T) {
	suspend := true
	tests := []struct {
		name string
		job  *batchv1.Job
		want ownerStatus
	}{
		{"failed", failedJob(20), ownerStatus{finishedAt: at(20)}},
		{"still running", activeJob(), ownerStatus{}},
		{"suspended", &batchv1.Job{Spec: batchv1.JobSpec{Suspend: &suspend}}, ownerStatus{suspended: true}},
		{"deleted", nil, ownerStatus{finishedAt: at(100)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, jobStatus(tt.job, at(100)))
		})
	}
}

func TestKAIDoesNotReadPodsWithoutPodGroups(t *testing.T) {
	r := newKAIRun(t)
	assert.Empty(t, r.run(0, nil, kaiPod("pg", 0, "1")))
	assert.Zero(t, r.api.lists)
}

func TestKAIReadsAtMostSomeJobsPerRun(t *testing.T) {
	r := newKAIRun(t)
	var podGroups []*workloadmeta.KubernetesKAIPodGroup
	var pending []corev1.Pod
	for i := 0; i < maxJobReadsPerRun+5; i++ {
		name := fmt.Sprintf("pg%d", i)
		podGroups = append(podGroups, newKAIPodGroup(name, ownedByJob))
		pending = append(pending, kaiPod(name, 0, "1", phase(corev1.PodPending)))
	}
	r.run(0, podGroups, pending...)
	r.run(10, podGroups)
	assert.Equal(t, maxJobReadsPerRun, r.api.jobReads, "the other Jobs wait for the next run")
	r.run(20, podGroups)
	assert.Equal(t, maxJobReadsPerRun+5, r.api.jobReads, "the cached ones are not read again")
}

func TestSlimPodKeepsWhatTheGoodputReads(t *testing.T) {
	always := corev1.ContainerRestartPolicyAlways
	pod := kaiPod("pg", 0, "2", phase(corev1.PodFailed), terminatedAt(5), modelSelector("NVIDIA-A100-SXM4-80GB"), deleting)
	pod.Annotations[kaiGPUFractionAnnotation] = "0.5"
	pod.Annotations["other"] = "dropped"
	pod.Labels = map[string]string{"dropped": "yes"}
	pod.Spec.Containers[0].Image = "trainer:latest"
	pod.Spec.Containers[0].Resources.Requests = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4")}
	pod.Spec.InitContainers = []corev1.Container{{Image: "init", RestartPolicy: &always}}
	pod.Status.ContainerStatuses = append(pod.Status.ContainerStatuses, corev1.ContainerStatus{Name: "running"})

	obj, err := slimPod(&pod)
	require.NoError(t, err)
	slim := obj.(*corev1.Pod)

	assert.Equal(t, map[string]string{kaiPodGroupAnnotation: "pg", kaiGPUFractionAnnotation: "0.5"}, slim.Annotations)
	assert.Empty(t, slim.Labels)
	assert.Empty(t, slim.Spec.Containers[0].Image)
	assert.NotContains(t, slim.Spec.Containers[0].Resources.Requests, corev1.ResourceCPU, "only GPU resources are kept")
	gpus, err := kaiPodGPUs(slim)
	require.NoError(t, err)
	assert.Equal(t, 2.5, gpus)
	assert.Equal(t, "a100", podGPUModel(&slim.Spec))
	assert.Equal(t, at(5), podFinishedAt(slim))
	assert.Len(t, slim.Status.ContainerStatuses, 1, "only terminated statuses are kept")
	assert.Equal(t, &always, slim.Spec.InitContainers[0].RestartPolicy)
	assert.True(t, isActive(slim) == isActive(&pod) && isRunning(slim) == isRunning(&pod))
}

func TestKAIPodGroupWhoseJobWasNotReadKeepsItsPreviousObservation(t *testing.T) {
	t.Run("a retry wait goes on", func(t *testing.T) {
		r := newKAIRun(t)
		pg := pgs(newKAIPodGroup("pg", ownedByJob))
		failed := kaiPod("pg", 0, "2", phase(corev1.PodFailed), terminatedAt(5))
		r.run(0, pg, kaiPod("pg", 0, "2", phase(corev1.PodPending)))
		// The Job cannot be read: the PodGroup is neither finished nor dropped,
		// and the interval contributes nothing.
		r.api.jobErr = errors.New("timeout")
		assert.Empty(t, r.run(10, pg, failed))
		r.api.jobErr = nil
		r.api.jobs["ns/train"] = activeJob()
		r.run(20, pg, failed)
		assert.Equal(t, map[string]float64{"badput/startup_or_system": 20}, gpuSeconds(r.run(30, pg, failed)))
	})
	t.Run("a PodGroup that was running counts until its last pod, then stops", func(t *testing.T) {
		r := newKAIRun(t)
		pg := pgs(newKAIPodGroup("pg", ownedByJob))
		r.run(0, pg, kaiPod("pg", 0, "2"))
		r.api.jobErr = errors.New("timeout")
		done := kaiPod("pg", 0, "2", phase(corev1.PodSucceeded), terminatedAt(4))
		assert.Equal(t, map[string]float64{"fully_admitted": 8}, gpuSeconds(r.run(10, pg, done)), "the Job is not needed for that")
		r.api.jobErr = nil
		r.api.jobs["ns/train"] = activeJob()
		assert.Empty(t, r.run(20, pg, done), "it does not keep running once its pods stopped")
	})
}

func TestKAIJobCreatedAgainUnderTheSameNameIsNotTheOwner(t *testing.T) {
	tests := []struct {
		name, jobUID string
		want         map[string]float64
	}{
		{"the owner will create pods again", "u1", map[string]float64{"badput/startup_or_system": 10}},
		{"a Job created again under the same name", "u2", map[string]float64{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newKAIRun(t)
			job := activeJob()
			job.UID = types.UID(tt.jobUID)
			r.api.jobs["ns/train"] = job
			pg := pgs(newKAIPodGroup("pg", ownedByJob, ownerUID("u1")))

			r.run(0, pg, kaiPod("pg", 0, "1", phase(corev1.PodPending)))
			r.run(10, pg)
			assert.Equal(t, tt.want, gpuSeconds(r.run(20, pg)))
		})
	}
}
