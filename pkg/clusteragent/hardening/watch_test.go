// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver

package hardening

import (
	"context"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
)

var toNonRoot = strings.NewReplacer(`"capabilities"`, `"non_root"`)

// nonRootPolicy returns testPolicy for the non_root control.
func nonRootPolicy(addedAt time.Time) []byte {
	return []byte(toNonRoot.Replace(string(testPolicy(StateEnforce, addedAt))))
}

func nonRootExceptions() []byte {
	return []byte(toNonRoot.Replace(string(testExceptions(""))))
}

func setNonRoot(t *testing.T, h *harness) {
	setRC(t, h.store, nonRootPolicy(testAddedAt), nonRootExceptions())
}

// history records the leader's mark on name as the rollout from the plain
// template, and returns the marked ReplicaSet.
func (h *harness) history(name string) *appsv1.ReplicaSet {
	d := h.get(name)
	require.NoError(h.t, h.client.Tracker().Add(replicaSet(d, testDeployment(name).Spec.Template, 1)))
	rs := replicaSet(d, d.Spec.Template, 2)
	require.NoError(h.t, h.client.Tracker().Add(rs))
	return rs
}

// stall makes name's rollout in progress, with the Progressing condition's
// reason: ReplicaSetUpdated short of its progress deadline, or
// ProgressDeadlineExceeded past it.
func (h *harness) stall(name, reason string) {
	d := h.get(name)
	d.Status.UpdatedReplicas, d.Status.Replicas = 1, 3
	d.Status.Conditions = []appsv1.DeploymentCondition{progressing(reason, time.Time{})}
	_, err := h.client.AppsV1().Deployments("shop").UpdateStatus(context.Background(), d, metav1.UpdateOptions{})
	require.NoError(h.t, err)
}

// progressing returns the Progressing condition the Deployment controller
// sets with reason, last at updated.
func progressing(reason string, updated time.Time) appsv1.DeploymentCondition {
	status := corev1.ConditionTrue
	if reason == "ProgressDeadlineExceeded" {
		status = corev1.ConditionFalse
	}
	return appsv1.DeploymentCondition{Type: appsv1.DeploymentProgressing, Status: status, Reason: reason, LastUpdateTime: metav1.NewTime(updated)}
}

func waiting(reason, message string) corev1.ContainerStatus {
	return corev1.ContainerStatus{State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: reason, Message: message}}}
}

const runsAsRoot = `container has runAsNonRoot and image will run as root (pod: "shop/b-200-x", container: app)`

func TestRevertsANonRootContainerTheKubeletRefuses(t *testing.T) {
	for name, message := range map[string]string{
		"root":           runsAsRoot,
		"non-numeric":    `container has runAsNonRoot and image has non-numeric user (nginx), cannot verify user is non-root (pod: "shop/b-200-x", container: app)`,
		"invalid uid":    `container has runAsNonRoot and image has an invalid user id (-1). (Must be 1-(2147483647)): must be between 0 and 2147483647, inclusive (pod: "shop/b-200-x", container: app)`,
		"runAsUser is 0": `container's runAsUser breaks non-root policy (pod: "shop/b-200-x", container: app)`,
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, testDeployment("a"), testDeployment("b"))
			setNonRoot(t, h)
			h.reconcile()
			rs := h.history("b")
			h.stall("b", "ReplicaSetUpdated")
			h.addPod(hardenedPod(rs, waiting("CreateContainerConfigError", message)))
			h.reconcile()

			assert.Empty(t, h.marks("b")["hp-caps"])
			require.Len(t, h.exclusions("b"), 1)
			assert.Equal(t, ReasonRolledBack, h.exclusions("b")[0].Reason)
			assert.Contains(t, h.c.status[statusKey{"hp-caps", "shop/b"}], "rolled_back: container app of pod b-200-x cannot start (CreateContainerConfigError: "+message)
		})
	}
}

func TestOtherWaitingReasonsWaitForTheDeadline(t *testing.T) {
	unschedulable := func(pod *corev1.Pod) {
		pod.Status = corev1.PodStatus{Phase: corev1.PodPending, Conditions: []corev1.PodCondition{
			{Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: corev1.PodReasonUnschedulable},
		}}
	}
	setCapabilities := func(t *testing.T, h *harness) {
		setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	}
	for name, tc := range map[string]struct {
		policy func(*testing.T, *harness)
		status corev1.ContainerStatus
		pod    func(*corev1.Pod)
	}{
		"missing ConfigMap":            {setNonRoot, waiting("CreateContainerConfigError", `configmap "web" not found`), nil},
		"missing Secret":               {setNonRoot, waiting("CreateContainerConfigError", `secret "web" not found`), nil},
		"missing key":                  {setNonRoot, waiting("CreateContainerConfigError", `couldn't find key password in Secret shop/web`), nil},
		"image pull back-off":          {setNonRoot, waiting("ImagePullBackOff", `Back-off pulling image "b:1"`), nil},
		"image pull":                   {setNonRoot, waiting("ErrImagePull", `failed to pull and unpack image "b:1"`), nil},
		"creating":                     {setNonRoot, waiting("ContainerCreating", ""), nil},
		"initializing":                 {setNonRoot, waiting("PodInitializing", ""), nil},
		"runtime error":                {setNonRoot, waiting("CreateContainerError", "context deadline exceeded"), nil},
		"refusal text, runtime error":  {setNonRoot, waiting("CreateContainerError", runsAsRoot), nil},
		"refusal text in a subPath":    {setNonRoot, waiting("CreateContainerConfigError", "error SubPath `/"+runsAsRoot+"` must not be an absolute path"), nil},
		"unschedulable":                {setNonRoot, corev1.ContainerStatus{}, unschedulable},
		"runAsNonRoot on capabilities": {setCapabilities, waiting("CreateContainerConfigError", runsAsRoot), nil},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, testDeployment("b"))
			tc.policy(t, h)
			h.reconcile()
			rs := h.history("b")
			h.stall("b", "ReplicaSetUpdated")
			pod := hardenedPod(rs, tc.status)
			if tc.pod != nil {
				tc.pod(pod)
			}
			h.addPod(pod)
			h.reconcile()

			assert.Equal(t, []string{"app"}, h.marks("b")["hp-caps"])
			assert.Empty(t, h.exclusions("b"))
			assert.NotContains(t, h.c.status, statusKey{"hp-caps", "shop/b"})

			h.stall("b", "ProgressDeadlineExceeded")
			h.reconcile()
			assert.Empty(t, h.marks("b")["hp-caps"], "reverted at the deadline")
			assert.Contains(t, h.c.status[statusKey{"hp-caps", "shop/b"}], "rolled_back: the rollout stalled")
		})
	}
}

func TestARefusedTeamReleasePausesUntilItIsFixed(t *testing.T) {
	for name, cond := range map[string]appsv1.DeploymentCondition{
		"before the deadline": progressing("ReplicaSetUpdated", testAddedAt.Add(-time.Hour)),
		"after the deadline":  progressing("ProgressDeadlineExceeded", testAddedAt.Add(time.Hour)),
	} {
		t.Run(name, func(t *testing.T) {
			ours := marked(testDeployment("web"))
			d := marked(testDeployment("web"))
			d.Spec.Template.Spec.Containers[0].Image = "web:2"
			d.Status.UpdatedReplicas, d.Status.Replicas = 1, 3
			d.Status.Conditions = []appsv1.DeploymentCondition{cond}
			rs := replicaSet(d, d.Spec.Template, 3)
			pod := hardenedPod(rs, waiting("CreateContainerConfigError", runsAsRoot))
			pod.CreationTimestamp = metav1.NewTime(testAddedAt.Add(-time.Hour))
			h := newHarness(t, d, testDeployment("next"), replicaSet(d, testDeployment("web").Spec.Template, 1), replicaSet(d, ours.Spec.Template, 2), rs, pod)
			setNonRoot(t, h)
			h.reconcile()

			assert.Equal(t, []string{"app"}, h.marks("web")["hp-caps"], "only a person removes a control after its rollout succeeded")
			assert.Contains(t, h.c.status[statusKey{"hp-caps", "shop/web"}], "degraded: container app of pod web-300-x cannot start")
			assert.Contains(t, h.c.status[statusKey{policy: "hp-caps"}], "paused", "the kubelet refuses the pod now, whenever it was created")
			assert.Empty(t, h.marks("next"))

			setRC(t, h.store, nonRootPolicy(h.c.now().Add(-time.Minute)), nonRootExceptions())
			h.reconcile()
			assert.Contains(t, h.c.status[statusKey{policy: "hp-caps"}], "paused", "the kubelet still refuses it after the cluster is added again")
			assert.Empty(t, h.marks("next"))
		})
	}
}

func TestARestartAfterResumePausesDespiteAnOlderStall(t *testing.T) {
	d := marked(testDeployment("web"))
	d.Status.UpdatedReplicas, d.Status.Replicas = 1, 3
	d.Status.Conditions = []appsv1.DeploymentCondition{progressing("ProgressDeadlineExceeded", testAddedAt.Add(time.Hour))}
	rs := replicaSet(d, d.Spec.Template, 2)
	h := newHarness(t, d, testDeployment("next"), rs, hardenedPod(rs, restartedAt(testAddedAt.Add(3*time.Hour))))
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt.Add(2*time.Hour)), testExceptions(""))
	h.reconcile()

	assert.Contains(t, h.c.status[statusKey{"hp-caps", "shop/web"}], "degraded: container app of pod web-200-x restarted")
	assert.Contains(t, h.c.status[statusKey{policy: "hp-caps"}], "paused", "the restart came after the cluster was added again")
	assert.Empty(t, h.marks("next"))
}

func TestRolloutFailureUsesCurrentReplicaSetAndNewMarks(t *testing.T) {
	before := marked(testDeployment("web"))
	before.Spec.Template.Spec.Containers = append(before.Spec.Template.Spec.Containers,
		corev1.Container{Name: "sidecar", Image: "web:1", ReadinessProbe: &corev1.Probe{}})
	d := before.DeepCopy()
	d.Spec.Template.Annotations[PoliciesAnnotation] = `{"hp-caps":["app","sidecar"]}`
	d.Status.UpdatedReplicas, d.Status.Replicas = 1, 3
	d.Status.Conditions = []appsv1.DeploymentCondition{progressing("ReplicaSetUpdated", testAddedAt)}

	previous := replicaSet(d, before.Spec.Template, 2)
	current := replicaSet(d, d.Spec.Template, 3)
	crash := restartedAt(testAddedAt.Add(time.Hour))
	oldPod := hardenedPod(previous, corev1.ContainerStatus{})
	oldPod.Status.ContainerStatuses = []corev1.ContainerStatus{crash}
	oldPod.Status.ContainerStatuses[0].Name = "sidecar"
	oldPod.Annotations[AppliedAnnotation] = `{"hp-caps/sidecar":"applied"}`
	currentPod := hardenedPod(current, crash)
	currentPod.Annotations[AppliedAnnotation] = `{"hp-caps/app":"applied","hp-caps/sidecar":"applied"}`
	foreignPod := oldPod.DeepCopy()
	foreignPod.Name = current.Name + "-foreign"
	foreignPod.OwnerReferences[0].Name = current.Name
	foreignPod.OwnerReferences[0].UID = "different-replicaset-uid"

	h := newHarness(t, d, previous, current, oldPod, currentPod, foreignPod)
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()
	require.ElementsMatch(t, []string{"app", "sidecar"}, h.marks("web")["hp-caps"])
	require.Empty(t, h.exclusions("web"))

	failed := currentPod.DeepCopy()
	crash.Name = "sidecar"
	failed.Status.ContainerStatuses = append(failed.Status.ContainerStatuses, crash)
	require.NoError(t, h.pods.Update(failed))
	h.reconcile()

	assert.Equal(t, []string{"app"}, h.marks("web")["hp-caps"])
	require.Len(t, h.exclusions("web"), 1)
	assert.Equal(t, []string{"sidecar"}, h.exclusions("web")[0].Containers)
	assert.Contains(t, h.c.status[statusKey{"hp-caps", "shop/web"}], "rolled_back: container sidecar")
}

func TestDeploymentFailurePrefersNewestCondition(t *testing.T) {
	older := testAddedAt.Add(time.Hour)
	newer := older.Add(time.Hour)
	for name, tc := range map[string]struct {
		stalled, unavailable time.Time
		want                 string
	}{
		"progress":     {newer, older, "ProgressDeadlineExceeded"},
		"availability": {older, newer, "Available=False"},
	} {
		t.Run(name, func(t *testing.T) {
			d := testDeployment("web")
			d.Annotations = map[string]string{"deployment.kubernetes.io/revision": "2"}
			progress := progressing("ProgressDeadlineExceeded", tc.stalled)
			available := appsv1.DeploymentCondition{
				Type: appsv1.DeploymentAvailable, Status: corev1.ConditionFalse,
				LastTransitionTime: metav1.NewTime(tc.unavailable), LastUpdateTime: metav1.NewTime(newer.Add(time.Hour)),
			}
			for _, conditions := range [][]appsv1.DeploymentCondition{{progress, available}, {available, progress}} {
				d.Status.Conditions = conditions
				reason, at := deploymentFailure(d)
				assert.Contains(t, reason, tc.want)
				assert.Equal(t, newer, at)
			}
		})
	}
}

// podWithResult returns a pod of rs on which the webhook recorded result for
// the policy, or nothing when result is empty.
func podWithResult(rs *appsv1.ReplicaSet, suffix, result string) *corev1.Pod {
	pod := hardenedPod(rs, corev1.ContainerStatus{})
	pod.Name += suffix
	pod.CreationTimestamp = metav1.NewTime(testAddedAt)
	if result == "" {
		delete(pod.Annotations, AppliedAnnotation)
	} else {
		pod.Annotations[AppliedAnnotation] = `{"hp-caps/app":"` + result + `"}`
	}
	if result != AppliedOK {
		clearControls(pod, "app")
	}
	return pod
}

// clearControls leaves pod's container ctr with no securityContext, as a pod
// the webhook did not harden.
func clearControls(pod *corev1.Pod, ctr string) {
	if c := FindContainer(&pod.Spec, ctr); c != nil {
		c.SecurityContext = nil
	}
}

// clock makes h's leader read the time from now.
func (h *harness) clock() *time.Time {
	now := h.c.now()
	h.c.now = func() time.Time { return now }
	return &now
}

// addPod adds pod to both the API server and the pod informer.
func (h *harness) addPod(pod *corev1.Pod) {
	require.NoError(h.t, h.client.Tracker().Add(pod))
	require.NoError(h.t, h.pods.Add(pod))
}

func (h *harness) deletePod(pod *corev1.Pod) {
	require.NoError(h.t, h.client.Tracker().Delete(corev1.SchemeGroupVersion.WithResource("pods"), pod.Namespace, pod.Name))
	require.NoError(h.t, h.pods.Delete(pod))
}

func TestRequeuesAMemberTheWebhookMissed(t *testing.T) {
	for name, result := range map[string]string{"no result": "", "unknown policy": AppliedUnknown, "stale policy": AppliedInactive} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, testDeployment("a"), testDeployment("b"), testDeployment("c"))
			now := h.clock()
			setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
			h.reconcile()
			h.addPod(hardenedPod(h.history("a"), corev1.ContainerStatus{}))
			rsB := h.history("b")
			h.addPod(podWithResult(rsB, "1", AppliedOK))
			h.addPod(podWithResult(rsB, "2", result))
			h.reconcile()

			assert.Equal(t, Marks{"hp-caps": {}}, h.marks("b"), "a member: the leader has not seen every pod carry the control")
			assert.Empty(t, h.exclusions("b"), "the control was not the cause")
			assert.NotContains(t, h.c.status, statusKey{"hp-caps", "shop/b"})
			assert.NotContains(t, h.c.status, statusKey{policy: "hp-caps"}, "one miss does not pause")
			assert.Len(t, h.c.pacing["hp-caps"].changed, 3, "the requeue counts toward the hourly cap")
			assert.Equal(t, 2, h.c.pacing["hp-caps"].batch, "back to the first batch")
			assert.Empty(t, h.marks("c"), "marking waits for the webhook to recover")

			*now = now.Add(10*time.Minute - time.Second)
			h.reconcile()
			assert.Empty(t, h.marks("c"), "at least 10 minutes later")
			*now = now.Add(time.Second)
			h.reconcile()
			assert.Equal(t, []string{"app"}, h.marks("b")["hp-caps"], "marked again, in a rollout the leader watches")
			assert.Equal(t, []string{"app"}, h.marks("c")["hp-caps"])
		})
	}
}

func TestLeavesAlonePodsThatReplacedTheRolloutsWithoutTheControl(t *testing.T) {
	done := testAddedAt.Add(time.Hour)
	d := marked(testDeployment("web"))
	d.Status.Conditions = []appsv1.DeploymentCondition{progressing("NewReplicaSetAvailable", done)}
	rs := replicaSet(d, d.Spec.Template, 2)
	hardened := hardenedPod(rs, corev1.ContainerStatus{})
	hardened.CreationTimestamp = metav1.NewTime(done.Add(-time.Minute))
	h := newHarness(t, d, replicaSet(d, testDeployment("web").Spec.Template, 1), rs, hardened)
	f := withEvents(h)
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()
	require.Equal(t, "applied", h.c.status[statusKey{"hp-caps", "shop/web"}])

	h.deletePod(hardened)
	drained := podWithResult(rs, "2", AppliedUnknown)
	drained.CreationTimestamp = metav1.NewTime(done) // the same second, as timestamps have no finer precision
	h.addPod(drained)
	f.events = nil
	h.reconcile()
	events := f.ofType(eventTypeDeployment)
	require.Len(t, events, 1)
	assert.Equal(t, ReasonRemoved, events[0]["status"])
	assert.Equal(t, webhookMissedReason, events[0]["reason"])
	assert.Equal(t, []string{"app"}, h.marks("web")["hp-caps"], "the rollout hardened its pods; a node drain while the webhook was down replaced them")
}

func TestRequeueWaitsForTheHourlyCap(t *testing.T) {
	h := newHarness(t, testDeployment("a"))
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()
	h.addPod(podWithResult(h.history("a"), "", AppliedUnknown))
	pc := h.c.pacing["hp-caps"]
	for len(pc.changed) < 10 {
		pc.changed = append(pc.changed, h.c.now())
	}
	h.reconcile()
	assert.Equal(t, []string{"app"}, h.marks("a")["hp-caps"])
}

func TestTwoBatchesTheWebhookMissedPauseUntilTheClusterIsAddedAgain(t *testing.T) {
	h := newHarness(t, testDeployment("a"), testDeployment("b"), testDeployment("c"))
	now := h.clock()
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()
	h.addPod(podWithResult(h.history("a"), "", ""))
	h.addPod(podWithResult(h.history("b"), "", ""))
	h.reconcile()
	assert.NotContains(t, h.c.status, statusKey{policy: "hp-caps"}, "two requeues count toward no pause_threshold")

	*now = now.Add(requeueWait)
	h.reconcile() // a and b marked again: their pods still miss the control
	h.reconcile()
	assert.Contains(t, h.c.status[statusKey{policy: "hp-caps"}], "paused: two batches in a row had a rollout without the control")
	*now = now.Add(requeueWait)
	h.reconcile()
	assert.Empty(t, h.marks("c"))

	setRC(t, h.store, testPolicy(StateEnforce, *now), testExceptions(""))
	h.reconcile()
	assert.NotContains(t, h.c.status, statusKey{policy: "hp-caps"})
}

func TestAddingTheClusterAgainForgetsEarlierMisses(t *testing.T) {
	h := newHarness(t, testDeployment("a"), testDeployment("b"), testDeployment("c"))
	now := h.clock()
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()
	h.addPod(podWithResult(h.history("a"), "", ""))
	h.addPod(podWithResult(h.history("b"), "", ""))
	h.reconcile()

	setRC(t, h.store, testPolicy(StateEnforce, *now), testExceptions(""))
	*now = now.Add(requeueWait)
	h.reconcile()
	h.reconcile()
	assert.Equal(t, Marks{"hp-caps": {}}, h.marks("a"), "requeued again")
	assert.NotContains(t, h.c.status, statusKey{policy: "hp-caps"}, "only one batch missed since the cluster was added again")
}

func TestARequeueSendsTheLeaderBackToTheFirstBatch(t *testing.T) {
	names := []string{"a", "b", "c", "d", "e", "f", "g"}
	var objs []runtime.Object
	for _, name := range names {
		objs = append(objs, testDeployment(name))
	}
	h := newHarness(t, objs...)
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()
	for _, name := range []string{"a", "b"} {
		h.addPod(hardenedPod(h.history(name), corev1.ContainerStatus{}))
	}
	h.reconcile()
	require.Equal(t, 4, h.c.pacing["hp-caps"].batch)
	h.addPod(podWithResult(h.history("c"), "", ""))
	for _, name := range []string{"d", "e", "f"} {
		h.addPod(hardenedPod(h.history(name), corev1.ContainerStatus{}))
	}
	h.reconcile()

	assert.Equal(t, Marks{"hp-caps": {}}, h.marks("c"))
	assert.Equal(t, 2, h.c.pacing["hp-caps"].batch)
}

func TestLeavesADeploymentSomePodsHardenAlone(t *testing.T) {
	d := marked(testDeployment("web"))
	d.Status.Conditions = []appsv1.DeploymentCondition{progressing("NewReplicaSetAvailable", testAddedAt.Add(time.Hour))}
	rs := replicaSet(d, d.Spec.Template, 2)
	h := newHarness(t, d, replicaSet(d, testDeployment("web").Spec.Template, 1), rs,
		podWithResult(rs, "1", AppliedOK), podWithResult(rs, "2", AppliedUnknown))
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()
	assert.Equal(t, []string{"app"}, h.marks("web")["hp-caps"], "the control ran on a pod of this template, so only a person removes it")
}

func TestRequeuesAfterALeaderChangeWhenNoPodHardens(t *testing.T) {
	done := testAddedAt.Add(time.Hour)
	d := marked(testDeployment("web"))
	d.Status.Conditions = []appsv1.DeploymentCondition{progressing("NewReplicaSetAvailable", done)}
	rs := replicaSet(d, d.Spec.Template, 2)
	pod := podWithResult(rs, "1", AppliedUnknown)
	pod.CreationTimestamp = metav1.NewTime(done.Add(-time.Minute))
	h := newHarness(t, d, replicaSet(d, testDeployment("web").Spec.Template, 1), rs, pod)
	now := h.clock()
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.c.report("hp-caps", d, "applied", "")
	h.reconcile()
	assert.Equal(t, Marks{"hp-caps": {}}, h.marks("web"), "the leader's own rollout left no pod hardened")
	assert.Empty(t, h.exclusions("web"))
	assert.Equal(t, ReasonRemoved+": "+webhookMissedReason, h.c.status[statusKey{"hp-caps", "shop/web"}])

	*now = now.Add(requeueWait)
	h.reconcile()
	assert.Equal(t, []string{"app"}, h.marks("web")["hp-caps"])
}

func TestLeavesATeamReleaseTheWebhookMissedAlone(t *testing.T) {
	ours := marked(testDeployment("web"))
	d := marked(testDeployment("web"))
	d.Spec.Template.Spec.Containers[0].Image = "web:2"
	d.Status.Conditions = []appsv1.DeploymentCondition{progressing("NewReplicaSetAvailable", testAddedAt.Add(time.Hour))}
	rs := replicaSet(d, d.Spec.Template, 3)
	h := newHarness(t, d, replicaSet(d, testDeployment("web").Spec.Template, 1), replicaSet(d, ours.Spec.Template, 2), rs,
		podWithResult(rs, "1", AppliedUnknown))
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()
	assert.Equal(t, []string{"app"}, h.marks("web")["hp-caps"], "the leader's own rollout tested the control on web:1")
}

func TestAPodTheWebhookRefusedIsRejectedAndReleasesTheBatch(t *testing.T) {
	b := testDeployment("b")
	b.Spec.Template.Spec.Containers = append(b.Spec.Template.Spec.Containers, corev1.Container{Name: "side", Image: "side:1", ReadinessProbe: &corev1.Probe{}})
	h := newHarness(t, testDeployment("a"), b, testDeployment("c"))
	f := withEvents(h)
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()
	h.addPod(hardenedPod(h.history("a"), corev1.ContainerStatus{}))
	pod := refusedPod(h.history("b"), "", `{"hp-caps/app":"applied","hp-caps/side":"skipped: container is privileged"}`)
	h.addPod(pod)
	h.reconcile()

	reason := `the control does not run on [side]: pod b-200-x runs without the control on side (webhook: "skipped: container is privileged")`
	assert.Equal(t, "rejected: "+reason, h.c.status[statusKey{"hp-caps", "shop/b"}])
	event := byDeployment(t, f.ofType(eventTypeDeployment))["b"]
	require.NotNil(t, event)
	assert.Equal(t, "rejected", event["status"])
	assert.Equal(t, []any{"side"}, event["containers"], "only the container the webhook refused")
	assert.Equal(t, reason, event["reason"])
	assert.Equal(t, []string{"app", "side"}, h.marks("b")["hp-caps"], "the mark stays")
	assert.Equal(t, []string{"app"}, h.marks("c")["hp-caps"], "the batch moved on")
}

func TestARefusedPolicyStillRequeuesARolloutTheWebhookMissed(t *testing.T) {
	h := newHarness(t, testDeployment("a"), testDeployment("b"), testDeployment("c"))
	now := h.clock()
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()
	h.addPod(podWithResult(h.history("a"), "", AppliedUnknown))
	h.addPod(hardenedPod(h.history("b"), corev1.ContainerStatus{}))
	setRCVersion(t, h.store, 2, withFields(testPolicy(StateEnforce, testAddedAt), `"requires": ["future"]`), testExceptions(""))
	require.Error(t, h.store.Policies()[0].refused)
	h.reconcile()
	assert.Equal(t, Marks{"hp-caps": {}}, h.marks("a"), "requeuing is part of the watch, which goes on for a refused policy")
	require.Empty(t, h.c.pacing["hp-caps"].members, "b settled, so only the refusal holds marking")

	*now = now.Add(requeueWait)
	h.reconcile()
	assert.Equal(t, Marks{"hp-caps": {}}, h.marks("a"), "a refused policy marks nothing")
	assert.Empty(t, h.marks("c"))
}

// withHash gives rs, and so the pods of its template, the pod-template-hash
// label the Deployment controller sets.
func withHash(rs *appsv1.ReplicaSet, hash string) *appsv1.ReplicaSet {
	rs.Labels = map[string]string{"app": rs.Labels["app"], appsv1.DefaultDeploymentUniqueLabelKey: hash}
	rs.Spec.Template.Labels = maps.Clone(rs.Spec.Template.Labels)
	rs.Spec.Template.Labels[appsv1.DefaultDeploymentUniqueLabelKey] = hash
	return rs
}

func TestPodsOfAReplacedReplicaSetAreIgnored(t *testing.T) {
	for name, replaced := range map[string]func(*corev1.Pod){
		"terminating":                func(pod *corev1.Pod) { pod.DeletionTimestamp = ptr.To(metav1.NewTime(testAddedAt)) },
		"evicted":                    func(pod *corev1.Pod) { pod.Status.Phase, pod.Status.Reason = corev1.PodFailed, "Evicted" },
		"completed":                  func(pod *corev1.Pod) { pod.Status.Phase = corev1.PodSucceeded },
		"not yet seen as terminated": func(*corev1.Pod) {},
	} {
		t.Run(name, func(t *testing.T) {
			ours := marked(testDeployment("web"))
			d := marked(testDeployment("web"))
			d.Spec.Template.Spec.Containers[0].Image = "web:2"
			old := withHash(replicaSet(d, ours.Spec.Template, 2), "200")
			pod := podWithResult(old, "1", "skipped: container is privileged")
			replaced(pod)
			rs := withHash(replicaSet(d, d.Spec.Template, 3), "300")
			h := newHarness(t, d, replicaSet(d, testDeployment("web").Spec.Template, 1), old, rs, pod, hardenedPod(rs, corev1.ContainerStatus{}))
			setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
			h.reconcile()
			h.reconcile()
			assert.NotContains(t, h.c.status[statusKey{"hp-caps", "shop/web"}], "rejected", "every pod of the current template carries the control")
		})
	}
}

func TestARestartOfATerminatingHardenedPodStillReverts(t *testing.T) {
	d := marked(testDeployment("web"))
	d.Status.UpdatedReplicas, d.Status.Replicas = 1, 3
	d.Status.Conditions = []appsv1.DeploymentCondition{progressing("ReplicaSetUpdated", testAddedAt)}
	rs := replicaSet(d, d.Spec.Template, 2)
	pod := hardenedPod(rs, restartedAt(testAddedAt.Add(time.Hour)))
	pod.DeletionTimestamp = ptr.To(metav1.NewTime(testAddedAt.Add(2 * time.Hour)))
	h := newHarness(t, d, replicaSet(d, testDeployment("web").Spec.Template, 1), rs, pod)
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()
	assert.Empty(t, h.marks("web")["hp-caps"], "the restart is the only sign of the failure")
	require.Len(t, h.exclusions("web"), 1)
}

func TestATerminalPodOfTheCurrentReplicaSetIsIgnored(t *testing.T) {
	for name, gone := range map[string]func(*corev1.Pod){
		"terminating": func(pod *corev1.Pod) { pod.DeletionTimestamp = ptr.To(metav1.NewTime(testAddedAt)) },
		"evicted":     func(pod *corev1.Pod) { pod.Status.Phase, pod.Status.Reason = corev1.PodFailed, "Evicted" },
		"completed":   func(pod *corev1.Pod) { pod.Status.Phase = corev1.PodSucceeded },
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, testDeployment("web"))
			setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
			h.reconcile()
			rs := h.history("web")
			missed := podWithResult(rs, "2", AppliedUnknown)
			gone(missed)
			h.addPod(missed)
			h.addPod(hardenedPod(rs, corev1.ContainerStatus{}))
			h.reconcile()

			assert.Equal(t, []string{"app"}, h.marks("web")["hp-caps"], "not requeued")
			assert.Equal(t, "applied", h.c.status[statusKey{"hp-caps", "shop/web"}], "the replicas carry the control")
		})
	}
}

// complete makes name's rollout complete at done.
func (h *harness) complete(name string, done time.Time) {
	d := h.get(name)
	d.Status = testDeployment(name).Status
	d.Status.Conditions = []appsv1.DeploymentCondition{progressing("NewReplicaSetAvailable", done)}
	_, err := h.client.AppsV1().Deployments("shop").UpdateStatus(context.Background(), d, metav1.UpdateOptions{})
	require.NoError(h.t, err)
}

// lateRollout returns name marked by an earlier leader, whose rollout is still
// in progress, with a pod it created that the webhook missed.
func lateRollout(name string) []runtime.Object {
	plain := testDeployment(name)
	d := marked(testDeployment(name))
	d.Status.UpdatedReplicas, d.Status.Replicas = 1, 3
	d.Status.Conditions = []appsv1.DeploymentCondition{progressing("ReplicaSetUpdated", testAddedAt)}
	rs := replicaSet(d, d.Spec.Template, 2)
	pod := podWithResult(rs, "1", AppliedUnknown)
	return []runtime.Object{d, replicaSet(d, plain.Spec.Template, 1), rs, pod}
}

// twoReplicas returns name marked, its rollout completed at done with two replicas.
func twoReplicas(name string, done time.Time) *appsv1.Deployment {
	d := marked(testDeployment(name))
	d.Spec.Replicas = ptr.To(int32(2))
	d.Status.Replicas, d.Status.UpdatedReplicas, d.Status.AvailableReplicas = 2, 2, 2
	d.Status.Conditions = []appsv1.DeploymentCondition{progressing("NewReplicaSetAvailable", done)}
	return d
}

func TestDecidesFromThePodsOfTheAPIServer(t *testing.T) {
	done := testAddedAt.Add(time.Hour)
	t.Run("the informer has yet to show a replica", func(t *testing.T) {
		d := twoReplicas("web", done)
		rs := replicaSet(d, d.Spec.Template, 2)
		h := newHarness(t, d, replicaSet(d, testDeployment("web").Spec.Template, 1), rs, podWithResult(rs, "1", AppliedUnknown))
		require.NoError(t, h.client.Tracker().Add(hardenedPod(rs, corev1.ContainerStatus{})))
		setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
		h.reconcile()
		assert.Equal(t, []string{"app"}, h.marks("web")["hp-caps"], "the other replica carries the control")
	})
	t.Run("the informer still shows a replaced pod", func(t *testing.T) {
		d := marked(testDeployment("web"))
		d.Status.Conditions = []appsv1.DeploymentCondition{progressing("NewReplicaSetAvailable", done)}
		rs := replicaSet(d, d.Spec.Template, 2)
		replacement := hardenedPod(rs, corev1.ContainerStatus{})
		replacement.CreationTimestamp = metav1.NewTime(done.Add(time.Hour))
		h := newHarness(t, d, replicaSet(d, testDeployment("web").Spec.Template, 1), rs, replacement)
		require.NoError(t, h.pods.Delete(replacement))
		require.NoError(t, h.pods.Add(podWithResult(rs, "1", AppliedUnknown)))
		setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
		h.reconcile()
		assert.Equal(t, []string{"app"}, h.marks("web")["hp-caps"], "the running pod carries the control")
	})
}

func TestAMemberSettlesOnlyOnceTheInformerShowsEveryReplica(t *testing.T) {
	d := twoReplicas("web", testAddedAt.Add(time.Hour))
	d.Spec.Template.Labels = map[string]string{"app": "web"}
	d.Spec.Template.Annotations = nil
	h := newHarness(t, d)
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()
	rs := h.history("web")
	h.addPod(hardenedPod(rs, corev1.ContainerStatus{}))
	missed := podWithResult(rs, "2", AppliedUnknown)
	require.NoError(t, h.client.Tracker().Add(missed))
	h.reconcile()
	assert.NotContains(t, h.c.status, statusKey{"hp-caps", "shop/web"}, "not applied")
	assert.True(t, h.c.pacing["hp-caps"].members[h.get("web").UID], "the batch waits for the other replica")

	require.NoError(t, h.pods.Add(missed))
	h.reconcile()
	assert.Equal(t, Marks{"hp-caps": {}}, h.marks("web"), "a member: requeued for the replica the webhook missed")
}

func TestReadsTheAPIServerOncePerRolloutItLeavesAlone(t *testing.T) {
	ours := marked(testDeployment("web"))
	d := marked(testDeployment("web"))
	d.Spec.Template.Spec.Containers[0].Image = "web:2"
	d.Status.Conditions = []appsv1.DeploymentCondition{progressing("NewReplicaSetAvailable", testAddedAt.Add(time.Hour))}
	rs := replicaSet(d, d.Spec.Template, 3)
	h := newHarness(t, d, replicaSet(d, testDeployment("web").Spec.Template, 1), replicaSet(d, ours.Spec.Template, 2), rs, podWithResult(rs, "1", AppliedUnknown))
	leading := true
	h.c.isLeader = func() bool { return leading }
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()
	require.Positive(t, h.podLists(), "the first pass decides from the API server")

	h.client.ClearActions()
	h.reconcile()
	h.reconcile()
	assert.Zero(t, h.podLists(), "a team's release is left to its next rollout")

	leading = false
	h.reconcile()
	leading = true
	h.client.ClearActions()
	h.reconcile()
	assert.Positive(t, h.podLists(), "a leader checks again once it leads again")
}

// podLists counts the pod lists sent to the API server.
func (h *harness) podLists() int {
	n := 0
	for _, a := range h.client.Actions() {
		if a.Matches("list", "pods") {
			n++
		}
	}
	return n
}

func TestALateMissOfAnEarlierBatchCountsTowardNoPause(t *testing.T) {
	h := newHarness(t, append(lateRollout("b"), testDeployment("a"), testDeployment("c"))...)
	now := h.clock()
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile() // a new leader marks a and c, while b, of the old leader's batch, still rolls out
	h.addPod(hardenedPod(h.history("a"), corev1.ContainerStatus{}))
	h.addPod(podWithResult(h.history("c"), "", AppliedUnknown))
	h.complete("b", *now)
	h.reconcile() // c misses, and b's rollout finishes with its miss
	h.reconcile()

	assert.Equal(t, Marks{"hp-caps": {}}, h.marks("b"), "requeued")
	assert.Equal(t, Marks{"hp-caps": {}}, h.marks("c"), "requeued")
	assert.NotContains(t, h.c.status, statusKey{policy: "hp-caps"}, "only c's batch missed among the new leader's")
}

func TestAMissOfAnotherBatchDuringAHealthyOneDoesNotPause(t *testing.T) {
	h := newHarness(t, append(lateRollout("d"), testDeployment("a"), testDeployment("b"), testDeployment("e"))...)
	now := h.clock()
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile() // marks a and b
	rsA, rsB := h.history("a"), h.history("b")
	missedA, missedB := podWithResult(rsA, "", ""), podWithResult(rsB, "", "")
	h.addPod(missedA)
	h.addPod(missedB)
	h.reconcile() // the batch misses on a and b
	*now = now.Add(requeueWait)
	h.reconcile() // marks a and b again
	h.deletePod(missedA)
	h.deletePod(missedB)
	h.addPod(hardenedPod(rsA, corev1.ContainerStatus{}))
	h.addPod(hardenedPod(rsB, corev1.ContainerStatus{}))
	h.complete("d", *now)
	h.reconcile() // that batch ends with every pod hardened, as d's earlier rollout finishes with its miss
	h.reconcile()

	assert.Equal(t, Marks{"hp-caps": {}}, h.marks("d"), "requeued")
	assert.NotContains(t, h.c.status, statusKey{policy: "hp-caps"}, "the batch after the one that missed had every pod hardened")
	assert.Equal(t, 2, h.c.pacing["hp-caps"].batch, "d's requeue keeps the next batch at first_batch")
}

func TestARejectionNamesEveryContainerTheWebhookRefused(t *testing.T) {
	d := marked(testDeployment("web"))
	d.Spec.Template.Spec.Containers = append(d.Spec.Template.Spec.Containers, corev1.Container{Name: "side", Image: "side:1", ReadinessProbe: &corev1.Probe{}})
	d.Spec.Template.Annotations[PoliciesAnnotation] = `{"hp-caps":["app","side"]}`
	rs := replicaSet(d, d.Spec.Template, 2)
	first := refusedPod(rs, "", `{"hp-caps/app":"skipped: container is privileged","hp-caps/side":"applied"}`)
	first.Name = "web-200-1"
	h := newHarness(t, d, rs, first)
	f := withEvents(h)
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()
	second := refusedPod(rs, "", `{"hp-caps/app":"applied","hp-caps/side":"skipped: container is privileged"}`)
	second.Name = "web-200-2"
	h.addPod(second)
	h.reconcile()

	events := f.ofType(eventTypeDeployment)
	require.NotEmpty(t, events)
	last := events[len(events)-1]
	assert.Equal(t, "rejected", last["status"])
	assert.Equal(t, []any{"app", "side"}, last["containers"])
	assert.Contains(t, last["reason"], "on [app side]: pod web-200-1 runs without the control on app")
}

func TestARequeueInThePassCountsAsLeftToHarden(t *testing.T) {
	h := newHarness(t, testDeployment("a"))
	now := h.clock()
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()
	h.addPod(podWithResult(h.history("a"), "", ""))
	h.reconcile()
	*now = now.Add(requeueWait)
	h.reconcile()
	h.reconcile() // the second batch in a row with a requeue, and a is the only Deployment

	assert.Contains(t, h.c.status[statusKey{policy: "hp-caps"}], "paused: two batches in a row", "in the pass that requeued a")
	assert.Equal(t, 1, h.c.events.progress["hp-caps"].left)
}

// refusedPod returns a pod of rs, named after suffix, with the webhook's result for each container.
func refusedPod(rs *appsv1.ReplicaSet, suffix, results string) *corev1.Pod {
	pod := hardenedPod(rs, corev1.ContainerStatus{})
	pod.Name += suffix
	pod.Annotations[AppliedAnnotation] = results
	for k, r := range appliedResults(pod) {
		if r != AppliedOK {
			clearControls(pod, strings.TrimPrefix(k, "hp-caps/"))
		}
	}
	return pod
}

func TestARejectionIsReportedAgainAfterTheDeploymentWasApplied(t *testing.T) {
	d := marked(testDeployment("web"))
	rs := replicaSet(d, d.Spec.Template, 2)
	first := refusedPod(rs, "1", `{"hp-caps/app":"skipped: container is privileged"}`)
	h := newHarness(t, d, rs, first)
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()
	require.Contains(t, h.c.status[statusKey{"hp-caps", "shop/web"}], "rejected")

	h.deletePod(first)
	second := hardenedPod(rs, corev1.ContainerStatus{})
	h.addPod(second)
	h.reconcile()
	require.Equal(t, "applied", h.c.status[statusKey{"hp-caps", "shop/web"}])

	h.deletePod(second)
	h.addPod(refusedPod(rs, "3", `{"hp-caps/app":"skipped: container is privileged"}`))
	h.reconcile()
	assert.Contains(t, h.c.status[statusKey{"hp-caps", "shop/web"}], "rejected: the control does not run on [app]: pod web-200-x3")
}

func TestARejectionDropsAContainerTheWebhookNoLongerRefuses(t *testing.T) {
	d := marked(testDeployment("web"))
	d.Spec.Template.Spec.Containers = append(d.Spec.Template.Spec.Containers, corev1.Container{Name: "side", Image: "side:1", ReadinessProbe: &corev1.Probe{}})
	d.Spec.Template.Annotations[PoliciesAnnotation] = `{"hp-caps":["app","side"]}`
	rs := replicaSet(d, d.Spec.Template, 2)
	first := refusedPod(rs, "1", `{"hp-caps/app":"skipped: container is privileged","hp-caps/side":"skipped: container is privileged"}`)
	h := newHarness(t, d, rs, first)
	f := withEvents(h)
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()
	h.deletePod(first)
	h.addPod(refusedPod(rs, "2", `{"hp-caps/app":"applied","hp-caps/side":"skipped: container is privileged"}`))
	h.reconcile()

	events := f.ofType(eventTypeDeployment)
	require.NotEmpty(t, events)
	assert.Equal(t, []any{"side"}, events[len(events)-1]["containers"])
}

func TestForgetsItsDecisionsAboutADeletedDeployment(t *testing.T) {
	ours := marked(testDeployment("web"))
	d := marked(testDeployment("web"))
	d.Spec.Template.Spec.Containers[0].Image = "web:2"
	rs := replicaSet(d, d.Spec.Template, 3)
	h := newHarness(t, d, replicaSet(d, testDeployment("web").Spec.Template, 1), replicaSet(d, ours.Spec.Template, 2), rs, podWithResult(rs, "1", AppliedUnknown))
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()
	require.Len(t, h.c.decided, 1, "a team's release left to its next rollout")

	require.NoError(t, h.client.AppsV1().Deployments("shop").Delete(context.Background(), "web", metav1.DeleteOptions{}))
	h.reconcile()
	assert.Empty(t, h.c.decided)
}

func TestBatchMemberWithRefusedAndMissedPodsIsRequeued(t *testing.T) {
	h := newHarness(t, testDeployment("web"))
	f := withEvents(h)
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()
	rs := h.history("web")
	d, err := h.client.AppsV1().Deployments("shop").Get(context.Background(), "web", metav1.GetOptions{})
	require.NoError(t, err)
	h.c.report("hp-caps", d, "applied", "")
	f.events = nil
	h.addPod(podWithResult(rs, "1", "skipped: container is privileged"))
	h.addPod(podWithResult(rs, "2", AppliedUnknown))
	h.reconcile()

	assert.Equal(t, Marks{"hp-caps": {}}, h.marks("web"))
	assert.True(t, h.c.pacing["hp-caps"].missesFor(h.store.Policies()[0]).previous)
	require.Len(t, f.ofType(eventTypeDeployment), 1)
	assert.Equal(t, ReasonRemoved, f.ofType(eventTypeDeployment)[0]["status"])
	assert.Empty(t, h.exclusions("web"))
}

// rewritten returns a pod of rs that the webhook hardened, and whose
// securityContext a later admission controller rewrote.
func rewritten(rs *appsv1.ReplicaSet) *corev1.Pod {
	pod := hardenedPod(rs, corev1.ContainerStatus{})
	pod.Spec.Containers[0].SecurityContext = &corev1.SecurityContext{Capabilities: &corev1.Capabilities{Add: []corev1.Capability{"NET_ADMIN"}}}
	return pod
}

func TestAPodALaterWebhookRewroteIsNotApplied(t *testing.T) {
	d := marked(testDeployment("web"))
	rs := replicaSet(d, d.Spec.Template, 2)
	h := newHarness(t, d, replicaSet(d, testDeployment("web").Spec.Template, 1), rs, rewritten(rs))
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()

	status := h.c.status[statusKey{"hp-caps", "shop/web"}]
	assert.NotEqual(t, "applied", status)
	assert.Contains(t, status, `rejected: the control does not run on [app]: pod web-200-x runs without the control on app (webhook: "applied"): a later admission controller rewrote the securityContext`)
	assert.Equal(t, []string{"app"}, h.marks("web")["hp-caps"], "rejected, not unmarked")
}

func TestRestartWithoutTheControlIsNotReverted(t *testing.T) {
	d := marked(testDeployment("web"))
	d.Status.UpdatedReplicas, d.Status.Replicas = 1, 2
	d.Status.Conditions = []appsv1.DeploymentCondition{progressing("ReplicaSetUpdated", testAddedAt)}
	rs := replicaSet(d, d.Spec.Template, 2)
	pod := rewritten(rs)
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{restartedAt(testAddedAt.Add(time.Hour))}
	pod.Status.ContainerStatuses[0].Name = "app"
	h := newHarness(t, d, replicaSet(d, testDeployment("web").Spec.Template, 1), rs, pod)
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()

	assert.Equal(t, []string{"app"}, h.marks("web")["hp-caps"], "the restarted container did not run with the control")
	assert.Empty(t, h.exclusions("web"))
}

func TestARewrittenPodIsRejectedAndReleasesTheBatch(t *testing.T) {
	h := newHarness(t, testDeployment("a"), testDeployment("b"), testDeployment("c"))
	f := withEvents(h)
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()
	h.addPod(hardenedPod(h.history("a"), corev1.ContainerStatus{}))
	h.addPod(rewritten(h.history("b")))
	h.reconcile()

	event := byDeployment(t, f.ofType(eventTypeDeployment))["b"]
	require.NotNil(t, event)
	assert.Equal(t, "rejected", event["status"])
	assert.Equal(t, []any{"app"}, event["containers"])
	assert.Contains(t, event["reason"], "a later admission controller rewrote the securityContext")
	assert.Equal(t, []string{"app"}, h.marks("b")["hp-caps"], "the mark stays")
	assert.Equal(t, []string{"app"}, h.marks("c")["hp-caps"], "the batch moved on")
}

func TestAPodThatCarriesTheControlIsHardenedWhateverTheWebhookRecorded(t *testing.T) {
	d := twoReplicas("web", testAddedAt.Add(time.Hour))
	rs := replicaSet(d, d.Spec.Template, 2)
	carried := hardenedPod(rs, corev1.ContainerStatus{})
	delete(carried.Annotations, AppliedAnnotation)
	carried.CreationTimestamp = metav1.NewTime(testAddedAt)
	h := newHarness(t, d, replicaSet(d, testDeployment("web").Spec.Template, 1), rs, carried, podWithResult(rs, "2", AppliedUnknown))
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()
	assert.Equal(t, []string{"app"}, h.marks("web")["hp-caps"], "a pod runs with the control, so the Deployment is left alone")
}

func TestARestartOfAPodOfAnUnmarkedTemplateIsNotAFailure(t *testing.T) {
	plain := testDeployment("web")
	d := marked(testDeployment("web"))
	d.Status.UpdatedReplicas, d.Status.Replicas = 1, 2
	d.Status.Conditions = []appsv1.DeploymentCondition{progressing("ReplicaSetUpdated", testAddedAt)}
	old := replicaSet(d, plain.Spec.Template, 1)
	carried := hardenedPod(old, restartedAt(testAddedAt.Add(time.Hour)))
	delete(carried.Annotations, AppliedAnnotation) // another admission controller set the control
	rs := replicaSet(d, d.Spec.Template, 2)
	h := newHarness(t, d, old, rs, carried, hardenedPod(rs, corev1.ContainerStatus{}))
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()

	assert.Equal(t, []string{"app"}, h.marks("web")["hp-caps"], "the restarted pod is not of the rollout the leader started")
	assert.Empty(t, h.exclusions("web"))
}

func TestARejectionNamesARewriteBesideARefusal(t *testing.T) {
	d := twoReplicas("web", testAddedAt.Add(time.Hour))
	rs := replicaSet(d, d.Spec.Template, 2)
	h := newHarness(t, d, rs, refusedPod(rs, "1", `{"hp-caps/app":"skipped: container is privileged"}`), rewritten(rs))
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()

	status := h.c.status[statusKey{"hp-caps", "shop/web"}]
	assert.Contains(t, status, `(webhook: "skipped: container is privileged")`)
	assert.Contains(t, status, "a later admission controller rewrote the securityContext")
}

func TestARejectionFollowsARefusalThatBecameARewrite(t *testing.T) {
	d := marked(testDeployment("web"))
	rs := replicaSet(d, d.Spec.Template, 2)
	refused := refusedPod(rs, "1", `{"hp-caps/app":"skipped: container is privileged"}`)
	h := newHarness(t, d, rs, refused)
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()
	require.NotContains(t, h.c.status[statusKey{"hp-caps", "shop/web"}], "rewrote")

	h.deletePod(refused)
	h.addPod(rewritten(rs))
	h.reconcile()
	assert.Contains(t, h.c.status[statusKey{"hp-caps", "shop/web"}], "a later admission controller rewrote the securityContext")
}

func TestARestartOfAPodOfAnotherMarkedTemplateIsNotAFailure(t *testing.T) {
	d := marked(testDeployment("web"))
	d.Spec.Template.Spec.Containers = append(d.Spec.Template.Spec.Containers, corev1.Container{Name: "side", Image: "side:1", ReadinessProbe: &corev1.Probe{}})
	before := d.DeepCopy()
	before.Spec.Template.Annotations[PoliciesAnnotation] = `{"hp-caps":["app","side"]}`
	d.Status.UpdatedReplicas, d.Status.Replicas = 1, 2
	d.Status.Conditions = []appsv1.DeploymentCondition{progressing("ReplicaSetUpdated", testAddedAt)}
	old := replicaSet(d, before.Spec.Template, 1)
	missed := hardenedPod(old, restartedAt(testAddedAt.Add(time.Hour)))
	missed.Annotations[AppliedAnnotation] = `{"hp-caps/app":"skipped: unknown policy","hp-caps/side":"skipped: unknown policy"}`
	rs := replicaSet(d, d.Spec.Template, 2)
	h := newHarness(t, d, old, rs, missed, hardenedPod(rs, corev1.ContainerStatus{}))
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(`"workloads": [{"kind": "Deployment", "namespace": "shop", "name": "web", "container": "side", "reason": "user"}]`))
	h.reconcile()

	assert.Equal(t, []string{"app"}, h.marks("web")["hp-caps"], "the restarted pod is of the template before the exception")
	assert.Empty(t, h.exclusions("web"))
}

func TestARestartOfAPodTheWebhookMissedIsNotAFailure(t *testing.T) {
	d := marked(testDeployment("web"))
	d.Status.UpdatedReplicas, d.Status.Replicas = 1, 2
	d.Status.Conditions = []appsv1.DeploymentCondition{progressing("ReplicaSetUpdated", testAddedAt)}
	rs := replicaSet(d, d.Spec.Template, 2)
	earlier := hardenedPod(rs, restartedAt(testAddedAt.Add(time.Hour)))
	earlier.Name += "-earlier"
	earlier.Annotations[AppliedAnnotation] = `{"hp-caps/app":"skipped: unknown policy"}` // the control came from elsewhere
	earlier.DeletionTimestamp = ptr.To(metav1.NewTime(testAddedAt.Add(2 * time.Hour)))
	h := newHarness(t, d, replicaSet(d, testDeployment("web").Spec.Template, 1), rs, earlier, hardenedPod(rs, corev1.ContainerStatus{}))
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()

	assert.Equal(t, []string{"app"}, h.marks("web")["hp-caps"], "a pod of an earlier attempt, which the webhook missed, says nothing about this one")
	assert.Empty(t, h.exclusions("web"))
}

func TestAppliedWaitsForEveryActivePodOfTheCurrentReplicaSet(t *testing.T) {
	d := marked(testDeployment("web"))
	d.Spec.Replicas = ptr.To(int32(2))
	d.Status.UpdatedReplicas, d.Status.Replicas, d.Status.AvailableReplicas = 2, 2, 2
	before := d.Spec.Template.DeepCopy()
	before.Spec.Containers[0].Image = "web:older"
	old := replicaSet(d, *before, 1)
	current := replicaSet(d, d.Spec.Template, 2)
	terminating := podWithResult(current, "terminating", AppliedOK)
	terminating.DeletionTimestamp = ptr.To(metav1.NewTime(testAddedAt))
	h := newHarness(t, d, old, current, hardenedPod(old, corev1.ContainerStatus{}),
		hardenedPod(current, corev1.ContainerStatus{}), terminating)
	f := withEvents(h)
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()
	assert.Empty(t, f.ofType(eventTypeDeployment))

	h.addPod(podWithResult(current, "ready", AppliedOK))
	h.reconcile()
	events := f.ofType(eventTypeDeployment)
	require.Len(t, events, 1)
	assert.Equal(t, "applied", events[0]["status"])
}
