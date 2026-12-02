// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver

package hardening

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	appslisters "k8s.io/client-go/listers/apps/v1"
	corelisters "k8s.io/client-go/listers/core/v1"
	k8stesting "k8s.io/client-go/testing"
)

// newLeader replaces h's controller with a fresh one, as a leader change does.
func (h *harness) newLeader() {
	now := h.c.now
	h.c = NewController(h.client, appslisters.NewDeploymentLister(h.deployments), corelisters.NewPodLister(h.pods), h.store, func() (bool, uint64) { return true, 0 })
	h.c.syncWait = 0
	h.c.now = now
}

// update applies change to each of the Deployments the policy marks.
func (h *harness) update(change func(*appsv1.Deployment), names ...string) {
	for _, name := range names {
		d := h.get(name)
		if len(ParseMarks(d.Spec.Template.Annotations[PoliciesAnnotation])["hp-caps"]) == 0 {
			continue
		}
		change(d)
		_, err := h.client.AppsV1().Deployments(d.Namespace).Update(context.Background(), d, metav1.UpdateOptions{})
		require.NoError(h.t, err)
	}
}

// startRollouts makes the rollouts of the Deployments the policy marks run,
// as the Deployment controller does after a template change.
func (h *harness) startRollouts(names ...string) {
	h.update(func(d *appsv1.Deployment) { d.Generation++ }, names...)
}

// finishRollouts completes the rollouts of the Deployments the policy marks,
// with a pod that carries the control.
func (h *harness) finishRollouts(names ...string) {
	h.update(func(d *appsv1.Deployment) { d.Status.ObservedGeneration = d.Generation }, names...)
	for _, name := range names {
		if d := h.get(name); len(ParseMarks(d.Spec.Template.Annotations[PoliciesAnnotation])["hp-caps"]) > 0 {
			rs := replicaSet(d, d.Spec.Template, 2)
			if err := h.client.Tracker().Add(rs); !apierrors.IsAlreadyExists(err) {
				require.NoError(h.t, err)
			}
			require.NoError(h.t, h.pods.Add(hardenedPod(rs, corev1.ContainerStatus{})))
		}
	}
}

// listed returns copies of the Deployments the fake API server holds.
func (h *harness) listed() []any {
	list, err := h.client.AppsV1().Deployments("").List(context.Background(), metav1.ListOptions{})
	require.NoError(h.t, err)
	items := make([]any, 0, len(list.Items))
	for i := range list.Items {
		items = append(items, list.Items[i].DeepCopy())
	}
	return items
}

// reconcileStale runs one pass on Deployments the informer shows as stale.
func (h *harness) reconcileStale(stale []any) {
	require.NoError(h.t, h.deployments.Replace(stale, ""))
	h.c.reconcile(context.Background())
}

func (h *harness) markedCount(names ...string) int {
	n := 0
	for _, name := range names {
		if len(h.marks(name)["hp-caps"]) > 0 {
			n++
		}
	}
	return n
}

func (h *harness) changed(name string) map[string]time.Time {
	return parseChanged(h.get(name).Annotations[ChangedAnnotation])
}

// patches returns the patches sent for name, other than dry runs.
func (h *harness) patches(name string) []string {
	var patches []string
	for _, a := range h.client.Actions() {
		if patch, ok := a.(k8stesting.PatchActionImpl); ok && patch.Name == name && len(patch.PatchOptions.DryRun) == 0 {
			patches = append(patches, string(patch.Patch))
		}
	}
	return patches
}

func testDeployments(n int) ([]string, []runtime.Object) {
	var names []string
	var objs []runtime.Object
	for i := range n {
		name := fmt.Sprintf("d%02d", i)
		names = append(names, name)
		objs = append(objs, testDeployment(name))
	}
	return names, objs
}

func TestRecordsPacedChangesOnTheDeployment(t *testing.T) {
	a := testDeployment("a")
	a.Annotations = map[string]string{ChangedAnnotation: "null"}
	stopped := marked(testDeployment("stopped"))
	stopped.Namespace = "pay"
	h := newHarness(t, a, marked(testDeployment("exempt")), stopped)
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(`
		"workloads": [{"kind": "Deployment", "namespace": "shop", "name": "exempt", "reason": "user"}],
		"emergency_stops": [{"namespaces": ["pay"]}]`))
	h.reconcile()

	now := h.c.now()
	assert.Equal(t, map[string]time.Time{"hp-caps": now}, h.changed("a"), "a mark")
	patches := h.patches("a")
	require.Len(t, patches, 1, "the mark and its record go in one patch")
	assert.Contains(t, patches[0], ChangedAnnotation)
	assert.Contains(t, patches[0], PoliciesAnnotation)
	assert.Equal(t, map[string]time.Time{"hp-caps": now}, h.changed("exempt"), "an exemption by an exception")
	got, err := h.client.AppsV1().Deployments("pay").Get(context.Background(), "stopped", metav1.GetOptions{})
	require.NoError(t, err)
	assert.NotContains(t, got.Annotations, ChangedAnnotation, "an emergency stop does not count toward the hourly cap")
}

func TestRecordsTheUnmarkOfAStoppedPolicy(t *testing.T) {
	d := marked(testDeployment("web"))
	d.Annotations = map[string]string{ChangedAnnotation: `{"hp-priv":"2026-11-01T00:00:00Z"}`}
	h := newHarness(t, d)
	setRC(t, h.store, testPolicy(StateStopped, testAddedAt))
	h.reconcile()
	assert.Equal(t, map[string]time.Time{"hp-caps": h.c.now(), "hp-priv": testAddedAt}, h.changed("web"), "another policy's change stays")
}

func TestRecordsARequeue(t *testing.T) {
	h := newHarness(t, testDeployment("a"))
	now := h.clock()
	leading := true
	h.c.leadership = func() (bool, uint64) { return leading, 0 }
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()
	h.addPod(podWithResult(h.history("a"), "", ""))
	*now = now.Add(time.Minute)
	h.reconcile()
	require.Equal(t, Marks{"hp-caps": {}}, h.marks("a"), "requeued")
	assert.Equal(t, map[string]time.Time{"hp-caps": *now}, h.changed("a"), "the requeue, not the mark a minute before")

	leading = false
	h.reconcile()
	leading = true
	h.reconcile()
	assert.Equal(t, misses{addedAt: testAddedAt}, h.c.pacing["hp-caps"].misses, "the streak of misses stays with the leader that saw it")
}

func TestAnExemptionItCouldNotWriteDoesNotCount(t *testing.T) {
	h := newHarness(t, marked(testDeployment("web")))
	h.client.PrependReactor("patch", "deployments", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if len(a.(k8stesting.PatchActionImpl).PatchOptions.DryRun) > 0 {
			return false, nil, nil
		}
		return true, nil, apierrors.NewConflict(appsv1.Resource("deployments"), "web", nil)
	})
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(`"workloads": [{"kind": "Deployment", "namespace": "shop", "name": "web", "reason": "user"}]`))
	h.reconcile()
	require.NotEmpty(t, h.patches("web"), "the exemption was tried")
	assert.Empty(t, h.c.pacing["hp-caps"].changed)
}

func TestNewLeaderWaitsForTheBatchInFlight(t *testing.T) {
	names, objs := testDeployments(4)
	h := newHarness(t, objs...)
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()
	h.startRollouts(names...)
	require.Equal(t, 2, h.markedCount(names...))

	h.newLeader()
	h.reconcile()
	assert.Equal(t, 2, h.markedCount(names...), "the first batch still rolls out")

	h.finishRollouts(names...)
	h.reconcile()
	assert.Equal(t, 4, h.markedCount(names...))
}

func TestANewLeaderWaitsForABatchItsInformerShowsLate(t *testing.T) {
	names, objs := testDeployments(4)
	h := newHarness(t, objs...)
	now := h.clock()
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	stale := h.listed()
	h.reconcile()
	h.startRollouts(names...)

	h.newLeader()
	h.c.syncWait = time.Minute
	h.reconcileStale(stale)
	h.reconcile()
	*now = now.Add(time.Minute)
	h.reconcile()
	assert.Equal(t, 2, h.markedCount(names...), "the first batch still rolls out")
}

func TestLeaderChangesKeepTheHourlyCap(t *testing.T) {
	names, objs := testDeployments(30)
	h := newHarness(t, objs...)
	now := h.c.now()
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	for range 10 {
		h.newLeader()
		at := now
		h.c.now = func() time.Time { return at }
		h.reconcile()
		h.finishRollouts(names...)
		now = now.Add(time.Minute)
	}
	assert.Equal(t, 10, h.markedCount(names...), "hourly_cap is 10")
}

func TestRegainedLeadershipWaitsForTheOtherLeadersBatch(t *testing.T) {
	for name, observed := range map[string]bool{"after a pass as a follower": true, "between two passes": false} {
		t.Run(name, func(t *testing.T) {
			names, objs := testDeployments(10)
			h := newHarness(t, objs...)
			setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
			leading := true
			var epoch uint64
			h.c.leadership = func() (bool, uint64) { return leading, epoch }
			first := h.c
			h.reconcile()
			h.startRollouts(names...)
			h.finishRollouts(names...) // first would grow its next batch to 4

			epoch++
			if observed {
				leading = false
				h.reconcile()
			}
			h.newLeader() // another replica marks a first batch of its own
			h.reconcile()
			h.startRollouts("d02", "d03")
			require.Equal(t, 4, h.markedCount(names...))

			h.c, leading = first, true
			h.reconcile()
			require.Equal(t, 4, h.markedCount(names...), "the other leader's batch still rolls out")

			h.finishRollouts(names...)
			h.reconcile()
			assert.Equal(t, 6, h.markedCount(names...), "the regained leader starts at the first batch size")
		})
	}
}

func TestFractionalResumeUsesExactRevertAndFailureTimes(t *testing.T) {
	second := testAddedAt.Add(time.Hour)
	addedAt := second.Add(500 * time.Millisecond)
	d := marked(testDeployment("degraded"))
	d.Status.Conditions = []appsv1.DeploymentCondition{progressing("ProgressDeadlineExceeded", second)}
	reverted := testDeployment("reverted")
	exclusions := []Exclusion{
		{Policy: "hp-caps", Containers: []string{"app"}, Reason: ReasonRolledBack, At: addedAt.Add(-time.Millisecond)},
		{Policy: "hp-caps", Containers: []string{"app"}, Reason: ReasonRolledBack, At: addedAt.Add(time.Millisecond)},
	}
	reverted.Annotations = map[string]string{ExcludedAnnotation: encodeExclusions(exclusions)}
	h := newHarness(t, d, reverted, testDeployment("next"))
	setRC(t, h.store, testPolicy(StateEnforce, addedAt), testExceptions(""))
	h.reconcile()
	assert.Contains(t, h.c.status[statusKey{"hp-caps", "shop/degraded"}], "degraded")
	assert.Equal(t, []string{"app"}, h.marks("next")["hp-caps"], "one revert and no failure after added_at")

	policy := h.c.snapshotPolicies()[0]
	require.Equal(t, addedAt, policy.cluster.AddedAt)
	exclusions[0].At = addedAt.Add(2 * time.Millisecond)
	reverted.Annotations[ExcludedAnnotation] = encodeExclusions(exclusions)
	assert.Contains(t, pauseReason(policy, []*appsv1.Deployment{reverted}, &passSummary{}), "2 rollouts were reverted")
}

func TestResumingStartsAgainFromTheFirstBatch(t *testing.T) {
	names, objs := testDeployments(12)
	h := newHarness(t, objs...)
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()
	h.finishRollouts(names...)
	h.reconcile() // the batch grows to 4
	h.finishRollouts(names...)
	require.Equal(t, 6, h.markedCount(names...))

	setRC(t, h.store, testPolicy(StateEnforce, h.c.now()), testExceptions(""))
	h.reconcile()
	assert.Equal(t, 8, h.markedCount(names...), "not 10: the batch is back to 2")
}

func TestAResumeKeepsTheWebhooksHold(t *testing.T) {
	h := newHarness(t, testDeployment("a"), testDeployment("b"), testDeployment("c"))
	now := h.clock()
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()
	h.addPod(podWithResult(h.history("a"), "", ""))
	h.addPod(hardenedPod(h.history("b"), corev1.ContainerStatus{}))
	h.reconcile()
	require.Equal(t, Marks{"hp-caps": {}}, h.marks("a"), "requeued")

	setRC(t, h.store, testPolicy(StateEnforce, *now), testExceptions(""))
	h.reconcile()
	assert.Empty(t, h.marks("c"), "the webhook may still lack the policy")
	*now = now.Add(requeueWait)
	h.reconcile()
	assert.Equal(t, []string{"app"}, h.marks("c")["hp-caps"])
}

func TestAResumeDoesNotWaitForADeploymentTheBatchReleased(t *testing.T) {
	h := newHarness(t, testDeployment("a"), testDeployment("b"), testDeployment("c"))
	now := h.clock()
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()
	h.addPod(refusedPod(h.history("a"), "", `{"hp-caps/app":"skipped: container is privileged"}`))
	h.reconcile()
	require.Contains(t, h.c.status[statusKey{"hp-caps", "shop/a"}], "rejected", "a leaves the batch")

	setRC(t, h.store, testPolicy(StateEnforce, *now), testExceptions(""))
	h.reconcile()
	h.addPod(hardenedPod(h.history("b"), corev1.ContainerStatus{}))
	h.reconcile()
	assert.Equal(t, []string{"app"}, h.marks("c")["hp-caps"], "b's rollout finished, so the batch did")
}

func TestANewLeaderLeavesATeamReleaseAfterAMarkAlone(t *testing.T) {
	for name, inProgress := range map[string]bool{"finished before the new leader": false, "running at the leader change": true} {
		t.Run(name, func(t *testing.T) {
			ours := marked(testDeployment("web"))
			d := marked(testDeployment("web"))
			d.Spec.Template.Spec.Containers[0].Image = "web:2"
			d.Status.Conditions = []appsv1.DeploymentCondition{progressing("NewReplicaSetAvailable", testAddedAt.Add(time.Hour))}
			// The leader marked web half an hour ago, by the newHarness clock.
			d.Annotations = map[string]string{ChangedAnnotation: fmt.Sprintf(`{"hp-caps":%q}`, testAddedAt.Add(24*time.Hour-30*time.Minute).Format(time.RFC3339))}
			if inProgress {
				d.Generation = 2
			}
			rs := replicaSet(d, d.Spec.Template, 3)
			h := newHarness(t, d, replicaSet(d, testDeployment("web").Spec.Template, 1), replicaSet(d, ours.Spec.Template, 2), rs,
				podWithResult(rs, "1", AppliedUnknown))
			setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
			h.reconcile()
			h.update(func(d *appsv1.Deployment) { d.Status.ObservedGeneration = d.Generation }, "web")
			h.reconcile()
			assert.Equal(t, []string{"app"}, h.marks("web")["hp-caps"], "web:2 is the team's release")
			assert.Empty(t, h.c.pacing["hp-caps"].members, "the batch moves on")
		})
	}
}

func TestANewLeaderRequeuesAMemberOfTheBatchInFlightTheWebhookMissed(t *testing.T) {
	done := testAddedAt.Add(time.Hour)
	for name, tc := range map[string]struct {
		created  time.Time
		requeued bool
	}{
		"a pod of the rollout":                      {testAddedAt, true},
		"a pod that replaced one after the rollout": {done.Add(time.Minute), false},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, testDeployment("a"), testDeployment("b"))
			setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
			h.reconcile()
			h.complete("a", done)
			rs := h.history("a")
			h.addPod(podWithResult(rs, "1", AppliedOK))
			missed := podWithResult(rs, "2", "")
			missed.CreationTimestamp = metav1.NewTime(tc.created)
			h.addPod(missed)

			h.newLeader()
			h.reconcile()
			if tc.requeued {
				assert.Equal(t, Marks{"hp-caps": {}}, h.marks("a"), "the first leader's rollout ran without the control on a pod, though Kubernetes completed it")
			} else {
				assert.Equal(t, []string{"app"}, h.marks("a")["hp-caps"], "the rollout tested the control: the replacement is left to the next one")
			}
		})
	}
}

func TestAPausedRolloutHoldsNoBatch(t *testing.T) {
	for name, tc := range map[string]struct{ pausedFirst, pausedLater bool }{
		"paused before the leader change": {pausedFirst: true},
		"paused after it":                 {pausedLater: true},
		"running":                         {},
	} {
		t.Run(name, func(t *testing.T) {
			web := marked(testDeployment("web"))
			web.Annotations = map[string]string{ChangedAnnotation: fmt.Sprintf(`{"hp-caps":%q}`, testAddedAt.Add(24*time.Hour-30*time.Minute).Format(time.RFC3339))}
			web.Generation = 2 // a rollout another leader's mark started, or a team's
			web.Spec.Paused = tc.pausedFirst
			h := newHarness(t, web, testDeployment("api"))
			now := h.clock()
			setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
			h.reconcile()
			if tc.pausedLater {
				require.Empty(t, h.marks("api"), "web is in another leader's batch")
				h.update(func(d *appsv1.Deployment) { d.Spec.Paused = true }, "web")
			}
			*now = now.Add(2 * time.Hour)
			h.reconcile()
			if tc.pausedFirst || tc.pausedLater {
				assert.Equal(t, []string{"app"}, h.marks("api")["hp-caps"], "a person paused web's rollout")
			} else {
				assert.Empty(t, h.marks("api"), "web's rollout may be slow, but it runs")
			}
		})
	}
}

func TestAFailedTeamReleaseHoldsNoBatch(t *testing.T) {
	ours := marked(testDeployment("web"))
	web := marked(testDeployment("web"))
	web.Spec.Template.Spec.Containers[0].Image = "web:2"
	web.Annotations = map[string]string{ChangedAnnotation: fmt.Sprintf(`{"hp-caps":%q}`, testAddedAt.Add(24*time.Hour-30*time.Minute).Format(time.RFC3339))}
	web.Status.UpdatedReplicas = 0 // web:2's pods never become ready
	web.Status.Conditions = []appsv1.DeploymentCondition{progressing("ProgressDeadlineExceeded", testAddedAt.Add(-time.Hour))}
	h := newHarness(t, web, replicaSet(web, testDeployment("web").Spec.Template, 1), replicaSet(web, ours.Spec.Template, 2),
		replicaSet(web, web.Spec.Template, 3), testDeployment("api"))
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()

	assert.Contains(t, h.c.status[statusKey{"hp-caps", "shop/web"}], "degraded")
	assert.Equal(t, []string{"app"}, h.marks("api")["hp-caps"], "web:2 is the team's, and failed before the cluster was added")
}

func TestAMissInTheBatchAResumeCarriesCountsTowardNoPause(t *testing.T) {
	h := newHarness(t, testDeployment("a"), testDeployment("b"), testDeployment("c"))
	now := h.clock()
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()
	setRC(t, h.store, testPolicy(StateEnforce, *now), testExceptions(""))
	h.complete("a", testAddedAt.Add(time.Hour))
	h.addPod(podWithResult(h.history("a"), "", ""))
	h.reconcile()
	require.Equal(t, Marks{"hp-caps": {}}, h.marks("a"), "requeued")
	assert.False(t, h.c.pacing["hp-caps"].misses.batch, "the batch began before the resume")
}

func TestANewLeaderChangesNothingBeforeItsInformerCatchesUp(t *testing.T) {
	capped := []byte(strings.Replace(string(testPolicy(StateEnforce, testAddedAt)), `"hourly_cap": 10`, `"hourly_cap": 2`, 1))
	h := newHarness(t, testDeployment("a"), testDeployment("b"), marked(testDeployment("web")))
	setRC(t, h.store, capped, testExceptions(""))
	stale := h.listed()
	h.reconcile()
	require.Equal(t, 2, h.markedCount("a", "b"), "the hour's two changes")

	setRC(t, h.store, capped, testExceptions(`"workloads": [{"kind": "Deployment", "namespace": "shop", "name": "web", "reason": "user"}]`))
	h.newLeader()
	h.c.syncWait = time.Minute
	h.reconcileStale(stale)
	h.reconcile()
	assert.Equal(t, []string{"app"}, h.marks("web")["hp-caps"], "the hourly cap is spent")
}

func TestAMissInAnotherLeadersBatchCountsTowardNoPause(t *testing.T) {
	names, objs := testDeployments(4)
	h := newHarness(t, objs...)
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	first := h.c
	h.reconcile()
	h.finishRollouts(names...)
	h.newLeader() // another replica leads, while the first runs no pass
	h.reconcile()
	require.Equal(t, 4, h.markedCount(names...))

	h.c = first
	h.complete("d02", testAddedAt.Add(time.Hour))
	h.addPod(podWithResult(h.history("d02"), "", ""))
	h.reconcile()
	require.Equal(t, Marks{"hp-caps": {}}, h.marks("d02"), "requeued")
	assert.False(t, h.c.pacing["hp-caps"].misses.batch, "d02 is in the other leader's batch")
}

func TestParseChanged(t *testing.T) {
	for _, v := range []string{"", "null", "{", `["x"]`} {
		assert.NotNil(t, parseChanged(v), v)
	}
	assert.Equal(t, map[string]time.Time{"hp-caps": testAddedAt}, parseChanged(`{"hp-caps":"`+testAddedAt.Format(time.RFC3339)+`"}`))
}
