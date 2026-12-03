// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver

package hardening

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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
			require.NoError(t, h.pods.Add(hardenedPod(rs, waiting("CreateContainerConfigError", message))))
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
			require.NoError(t, h.pods.Add(pod))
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
