// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver

package hardening

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"

	telemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	telemetryimpl "github.com/DataDog/datadog-agent/comp/core/telemetry/impl"
)

// capsTags returns the tags of a metric about testPolicy, with extra tags as
// key and value pairs.
func capsTags(extra ...string) map[string]string {
	return withTags(map[string]string{"policy": "hp-caps", "control": "capabilities"}, extra...)
}

func withTags(tags map[string]string, extra ...string) map[string]string {
	for i := 0; i+1 < len(extra); i += 2 {
		tags[extra[i]] = extra[i+1]
	}
	return tags
}

// valueOf returns the value of the series of metrics with exactly tags, and
// whether there is one.
func valueOf(metrics []telemetry.Metric, err error, tags map[string]string) (float64, bool) {
	if err != nil { // a metric with no series yet is not gathered
		return 0, false
	}
	for _, m := range metrics {
		if maps.Equal(m.Tags(), tags) {
			return m.Value(), true
		}
	}
	return 0, false
}

func counted(t *testing.T, tel telemetry.Mock, name string, tags map[string]string) float64 {
	t.Helper()
	metrics, err := tel.GetCountMetric(TelemetrySubsystem, name)
	v, _ := valueOf(metrics, err, tags)
	return v
}

func gauged(t *testing.T, tel telemetry.Mock, name string, tags map[string]string) (float64, bool) {
	t.Helper()
	metrics, err := tel.GetGaugeMetric(TelemetrySubsystem, name)
	return valueOf(metrics, err, tags)
}

func (h *harness) count(name string, tags map[string]string) float64 {
	return counted(h.t, h.telemetry, name, tags)
}

func (h *harness) gauge(name string, tags map[string]string) float64 {
	v, ok := gauged(h.t, h.telemetry, name, tags)
	require.True(h.t, ok, "no %s gauge with %v", name, tags)
	return v
}

func TestCountsMarksAndTheirPace(t *testing.T) {
	h := newHarness(t, testDeployment("a"), testDeployment("b"), testDeployment("c"))
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()

	assert.Equal(t, 2.0, h.count("marks", capsTags()))
	assert.Equal(t, 1.0, h.gauge("left_to_harden", capsTags()))
	assert.Equal(t, 2.0, h.gauge("batch_size", capsTags()))
	assert.Equal(t, 0.0, h.gauge("paused", capsTags()))
	histograms, err := h.telemetry.GetHistogramMetric(TelemetrySubsystem, "pass_duration_seconds")
	_, timed := valueOf(histograms, err, capsTags())
	assert.True(t, timed, "the pass over the policy is timed")

	h.reconcile()
	assert.Equal(t, 2.0, h.count("marks", capsTags()), "the batch's rollouts have not finished")
}

// failingRollout returns the objects of a Deployment whose rollout, which
// the leader started by marking it, stalled.
func failingRollout() []runtime.Object {
	before := testDeployment("web")
	d := marked(testDeployment("web"))
	d.Status.Conditions = []appsv1.DeploymentCondition{{Type: appsv1.DeploymentProgressing, Reason: "ProgressDeadlineExceeded"}}
	d.Status.UpdatedReplicas = 1
	return []runtime.Object{d, replicaSet(d, before.Spec.Template, 1), replicaSet(d, d.Spec.Template, 2)}
}

func TestCountsRevertsByTrigger(t *testing.T) {
	t.Run("progress deadline", func(t *testing.T) {
		h := newHarness(t, failingRollout()...)
		setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
		h.reconcile()

		assert.Equal(t, 1.0, h.count("reverts", capsTags("trigger", triggerProgressDeadline)))
		assert.Zero(t, h.count("revert_failures", capsTags()))
	})
	t.Run("the kubelet refuses a non-root container", func(t *testing.T) {
		h := newHarness(t, testDeployment("a"), testDeployment("b"))
		setNonRoot(t, h)
		h.reconcile()
		rs := h.history("b")
		h.stall("b", "ReplicaSetUpdated")
		h.addPod(hardenedPod(rs, waiting("CreateContainerConfigError", runsAsRoot)))
		h.reconcile()

		assert.Equal(t, 1.0, h.count("reverts", map[string]string{"policy": "hp-caps", "control": "non_root", "trigger": triggerNonRootRefused}))
	})
}

func TestCountsAFailedRevert(t *testing.T) {
	h := newHarness(t, failingRollout()...)
	h.client.PrependReactor("patch", "deployments", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if len(a.(k8stesting.PatchActionImpl).PatchOptions.DryRun) > 0 {
			return false, nil, nil
		}
		return true, nil, apierrors.NewInternalError(errors.New("etcd is unavailable"))
	})
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()

	assert.Equal(t, []string{"app"}, h.marks("web")["hp-caps"], "the revert failed")
	assert.Equal(t, 1.0, h.count("revert_failures", capsTags()))
	assert.Zero(t, h.count("reverts", capsTags("trigger", triggerProgressDeadline)))
	assert.Equal(t, 1.0, h.count("api_errors", map[string]string{"operation": opPatchDeployment, "reason": "InternalError"}))
}

func TestCountsARequeueWhenTheWebhookMissedAPod(t *testing.T) {
	h := newHarness(t, testDeployment("a"), testDeployment("b"), testDeployment("c"))
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()
	h.addPod(hardenedPod(h.history("a"), corev1.ContainerStatus{}))
	rsB := h.history("b")
	h.addPod(podWithResult(rsB, "1", AppliedOK))
	h.addPod(podWithResult(rsB, "2", AppliedUnknown))
	h.reconcile()

	assert.Equal(t, 1.0, h.count("requeues", capsTags()))
	assert.Equal(t, 2.0, h.gauge("left_to_harden", capsTags()), "c, and b, requeued")
	assert.Equal(t, 2.0, h.count("marks", capsTags()), "a requeue is no mark")
}

func TestCountsARejectionOncePerReason(t *testing.T) {
	noProbe := testDeployment("no-probe")
	noProbe.Spec.Template.Spec.Containers[0].ReadinessProbe = nil
	recreate := testDeployment("recreate")
	recreate.Spec.Strategy.Type = appsv1.RecreateDeploymentStrategyType
	h := newHarness(t, noProbe, recreate, testDeployment("web"))
	h.refuseDryRunsOf("app")
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()
	h.reconcile()

	assert.Equal(t, 1.0, h.count("rejections", capsTags("reason", rejectNoProbe)))
	assert.Equal(t, 1.0, h.count("rejections", capsTags("reason", rejectRolloutSafety)))
	assert.Equal(t, 1.0, h.count("rejections", capsTags("reason", rejectDryRun)))
	assert.Zero(t, h.count("api_errors", map[string]string{"operation": opDryRunDeployment, "reason": "Invalid"}), "the API server refusing a dry run rejects the Deployment")
}

func TestCountsAPauseOnce(t *testing.T) {
	revert := map[string]string{ExcludedAnnotation: fmt.Sprintf(`[{"policy":"hp-caps","reason":"rolled_back","at":%q}]`, testAddedAt.Add(time.Hour).Format(time.RFC3339))}
	a, b := testDeployment("a"), testDeployment("b")
	a.Annotations, b.Annotations = revert, revert
	h := newHarness(t, a, b, testDeployment("c"), testDeployment("d"))
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()
	c := h.get("c")
	c.Annotations = revert
	_, err := h.client.AppsV1().Deployments("shop").Update(context.Background(), c, metav1.UpdateOptions{})
	require.NoError(t, err)
	h.reconcile()

	require.Contains(t, h.c.status[statusKey{policy: "hp-caps"}], "paused: 3 rollouts were reverted", "the pause's reason changed")
	assert.Equal(t, 1.0, h.count("pauses", capsTags()))
	assert.Equal(t, 1.0, h.gauge("paused", capsTags()))

	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt.Add(2*time.Hour)), testExceptions(""))
	h.reconcile()
	assert.Equal(t, 0.0, h.gauge("paused", capsTags()), "adding the cluster again resumes it")
}

func TestCountsUnmarksByReason(t *testing.T) {
	t.Run("opt-out", func(t *testing.T) {
		d := marked(testDeployment("web"))
		d.Annotations = map[string]string{OptOutAnnotation: "true"}
		d.Spec.Template.Annotations[PoliciesAnnotation] = `{"hp-caps":["app"],"hp-gone":["app"]}`
		h := newHarness(t, d)
		setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
		h.reconcile()

		assert.Equal(t, 1.0, h.count("unmarks", capsTags("reason", unmarkOptOut)))
		assert.Equal(t, 1.0, h.count("unmarks", map[string]string{"policy": unknownPolicy, "control": "", "reason": unmarkOptOut}), "a policy the leader does not hold")
	})
	t.Run("stopped policy", func(t *testing.T) {
		h := newHarness(t, marked(testDeployment("web")))
		setRC(t, h.store, testPolicy(StateStopped, testAddedAt), testExceptions(""))
		h.reconcile()

		assert.Equal(t, 1.0, h.count("unmarks", capsTags("reason", unmarkInactive)))
	})
	t.Run("exception and emergency stop", func(t *testing.T) {
		stopped := marked(testDeployment("stopped"))
		stopped.Namespace = "pay"
		h := newHarness(t, stopped, marked(testDeployment("exempt")))
		setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(`
			"workloads": [{"kind": "Deployment", "namespace": "shop", "name": "exempt", "reason": "user"}],
			"emergency_stops": [{"namespaces": ["pay"]}]`))
		h.reconcile()

		assert.Equal(t, 1.0, h.count("unmarks", capsTags("reason", unmarkException)))
		assert.Equal(t, 1.0, h.count("unmarks", capsTags("reason", unmarkEmergencyStop)))
	})
}

func TestCountsKubernetesAPIErrors(t *testing.T) {
	h := newHarness(t, failingRollout()...)
	h.client.PrependReactor("list", "replicasets", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(appsv1.Resource("replicasets"), "", errors.New("no list verb"))
	})
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()

	assert.Equal(t, 1.0, h.count("api_errors", map[string]string{"operation": opListReplicaSets, "reason": "Forbidden"}))
	assert.Zero(t, h.count("revert_failures", capsTags()), "the leader could not tell whether it started the rollout")
}

func TestDropsTheLeaderGaugesOnceItNoLongerLeads(t *testing.T) {
	h := newHarness(t, testDeployment("a"))
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()
	require.Equal(t, 2.0, h.gauge("batch_size", capsTags()))

	h.c.leadership = func() (bool, uint64) { return false, 0 }
	h.reconcile()
	for _, name := range []string{"batch_size", "left_to_harden", "paused"} {
		_, ok := gauged(t, h.telemetry, name, capsTags())
		assert.False(t, ok, "only the leader reports %s", name)
	}
}

func TestPublishesNoLeaderGaugesAfterLosingLeadershipDuringThePass(t *testing.T) {
	h := newHarness(t, testDeployment("a"))
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	leads := true
	h.c.leadership = func() (bool, uint64) {
		was := leads
		leads = false
		return was, 0
	}
	h.reconcile()

	assert.Equal(t, []string{"app"}, h.marks("a")["hp-caps"], "the replica led when the pass started")
	for _, name := range []string{"batch_size", "left_to_harden", "paused"} {
		_, ok := gauged(t, h.telemetry, name, capsTags())
		assert.False(t, ok, "the new leader reports %s", name)
	}
	leading, _, _ := h.c.view.get()
	assert.False(t, leading, "nor does the status page show the pass")
}

func TestGaugesTheConfigsItIgnoresOrRefuses(t *testing.T) {
	tel := telemetryimpl.NewMock(t)
	s := NewStore(testCluster)
	s.metrics = newMetrics(tel)
	applyRC(s, []byte(`{"type": "policy", "id": "bad id"}`), withFields(testPolicy(StateEnforce, testAddedAt), `"requires": ["zones"]`))

	rc := map[string]string{"source": sourceRC}
	ignored, _ := gauged(t, tel, "configs_ignored", rc)
	refused, _ := gauged(t, tel, "configs_refused", rc)
	assert.Equal(t, 1.0, ignored)
	assert.Equal(t, 1.0, refused)

	applyRC(s, testPolicy(StateEnforce, testAddedAt))
	ignored, _ = gauged(t, tel, "configs_ignored", rc)
	refused, _ = gauged(t, tel, "configs_refused", rc)
	assert.Zero(t, ignored, "each update replaces the configs")
	assert.Zero(t, refused)
}

func TestBoundsTheReasonOfAnAPIError(t *testing.T) {
	assert.Equal(t, "Conflict", errorReason(apierrors.NewConflict(appsv1.Resource("deployments"), "web", errors.New("changed"))))
	assert.Equal(t, "Other", errorReason(&apierrors.StatusError{ErrStatus: metav1.Status{Reason: "PolicyDeniedShopWeb"}}), "a webhook's own reason")
	assert.Equal(t, "Unknown", errorReason(errors.New("connection refused")))
	forbidden := apierrors.NewForbidden(appsv1.Resource("deployments"), "", errors.New("no list verb"))
	assert.Equal(t, "Forbidden", errorReason(fmt.Errorf("failed to list: %w", forbidden)), "as an informer wraps it")
}

func TestCountsTheFailedListAndWatchCallsOfAnInformer(t *testing.T) {
	tel := telemetryimpl.NewMock(t)
	handle := newMetrics(tel).watchErrorHandler(opWatchDeployments)
	r := cache.NewReflector(&cache.ListWatch{}, &appsv1.Deployment{}, cache.NewStore(cache.MetaNamespaceKeyFunc), 0)
	handle(context.Background(), r, apierrors.NewForbidden(appsv1.Resource("deployments"), "", errors.New("no list verb")))
	handle(context.Background(), r, io.EOF)
	handle(context.Background(), r, apierrors.NewResourceExpired("too old resource version"))

	assert.Equal(t, 1.0, counted(t, tel, "api_errors", map[string]string{"operation": opWatchDeployments, "reason": "Forbidden"}))
	metrics, err := tel.GetCountMetric(TelemetrySubsystem, "api_errors")
	require.NoError(t, err)
	assert.Len(t, metrics, 1, "a watch the API server closed or expired is no error")
}

// failingPasses makes every later pass over the policy fail: a's rollout,
// which the leader started, stalls, and the API server fails to list its
// ReplicaSets, so the leader cannot tell whether to revert it.
func (h *harness) failingPasses() {
	h.stall("a", "ProgressDeadlineExceeded")
	h.client.PrependReactor("list", "replicasets", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewInternalError(errors.New("etcd is unavailable"))
	})
}

func TestDropsTheGaugesWhileNoPassCompletedSinceTheConfigsChanged(t *testing.T) {
	h := newHarness(t, testDeployment("a"), testDeployment("b"), testDeployment("c"))
	applyVersion(h.store, 1, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()
	require.Equal(t, 1.0, h.gauge("left_to_harden", capsTags()))

	h.failingPasses()
	applyVersion(h.store, 1, testPolicy(StateEnforce, testAddedAt), testExceptions(""), exceptionsGeneration2)
	h.reconcile()

	_, ok := gauged(t, h.telemetry, "left_to_harden", capsTags())
	assert.False(t, ok, "the pass with exceptions generation 2 failed: generation 1's count may no longer hold")
}

func TestDropsTheGaugesWhenTheConfigsChangeDuringThePass(t *testing.T) {
	h := newHarness(t, testDeployment("a"))
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.client.PrependReactor("patch", "deployments", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if len(a.(k8stesting.PatchActionImpl).PatchOptions.DryRun) == 0 {
			applyRC(h.store, testPolicy(StateStopped, testAddedAt), testExceptions(""))
		}
		return false, nil, nil
	})
	h.reconcile()

	_, ok := gauged(t, h.telemetry, "left_to_harden", capsTags())
	assert.False(t, ok, "the policy stopped while the pass marked a")
}

func TestKeepsTheGaugesOfTheLastCompletePassWhileTheConfigsHold(t *testing.T) {
	h := newHarness(t, testDeployment("a"), testDeployment("b"), testDeployment("c"))
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()

	h.failingPasses()
	h.c.pacing["hp-caps"].batch = 7 // as a revert during the failed pass would change it
	h.reconcile()
	assert.Equal(t, 1.0, h.gauge("left_to_harden", capsTags()), "a failed pass over the same configs leaves the count as it was")
	assert.Equal(t, 2.0, h.gauge("batch_size", capsTags()), "with the pacing of the same pass")
}

func TestCountingAllocatesNothingOnceTheSeriesExists(t *testing.T) {
	tel := telemetryimpl.NewMock(t)
	m := newMetrics(tel)
	p := &Policy{ID: "hp-caps", Control: ControlCapabilities}
	conflict := apierrors.NewConflict(appsv1.Resource("deployments"), "web", errors.New("changed"))
	refused := fmt.Errorf("list pods: %w", errors.New("connection refused"))
	count := func() {
		m.marks.count(p, "")
		m.unmarks.count(p, unmarkInactive)
		m.reverts.count(p, triggerRestart)
		m.rejections.count(p, rejectNoProbe)
		m.countAPIError(opPatchDeployment, conflict)
		m.countAPIError(opListPods, refused)
	}
	count()

	assert.Zero(t, testing.AllocsPerRun(100, count))
	assert.Greater(t, counted(t, tel, "marks", capsTags()), 100.0, "every call counted")
}

func TestCountsADryRunThatFailsWithoutARefusal(t *testing.T) {
	h := newHarness(t, testDeployment("web"))
	h.client.PrependReactor("patch", "deployments", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if len(a.(k8stesting.PatchActionImpl).PatchOptions.DryRun) == 0 {
			return false, nil, nil
		}
		return true, nil, apierrors.NewInternalError(errors.New("etcd is unavailable"))
	})
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()

	assert.Equal(t, 1.0, h.count("api_errors", map[string]string{"operation": opDryRunDeployment, "reason": "InternalError"}))
	assert.Zero(t, h.count("rejections", capsTags("reason", rejectDryRun)), "an error that says nothing about the Deployment rejects nothing")
}
