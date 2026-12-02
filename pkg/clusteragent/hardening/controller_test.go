// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver

package hardening

import (
	"context"
	"fmt"
	"strconv"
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
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	appslisters "k8s.io/client-go/listers/apps/v1"
	corelisters "k8s.io/client-go/listers/core/v1"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	"k8s.io/utils/ptr"

	telemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	telemetryimpl "github.com/DataDog/datadog-agent/comp/core/telemetry/impl"
	"github.com/DataDog/datadog-agent/pkg/remoteconfig/state"
)

var deploymentsGVR = appsv1.SchemeGroupVersion.WithResource("deployments")

// testDeployment returns a Deployment whose rollout completed, with one
// probed container.
func testDeployment(name string) *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "shop", UID: types.UID("uid-" + name), Generation: 1},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr.To(int32(1)),
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": name}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": name}},
				Spec: corev1.PodSpec{Containers: []corev1.Container{
					{Name: "app", Image: name + ":1", ReadinessProbe: &corev1.Probe{}},
				}},
			},
		},
		Status: appsv1.DeploymentStatus{
			ObservedGeneration: 1, Replicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1,
			Conditions: []appsv1.DeploymentCondition{{Type: appsv1.DeploymentProgressing, Status: corev1.ConditionTrue, Reason: "NewReplicaSetAvailable"}},
		},
	}
}

// marked returns d with the policy marking its container, as the leader left it.
func marked(d *appsv1.Deployment) *appsv1.Deployment {
	d.Spec.Template.Labels[EnabledLabel] = "true"
	d.Spec.Template.Annotations = map[string]string{PoliciesAnnotation: `{"hp-caps":["app"]}`}
	return d
}

// replicaSet returns d's ReplicaSet running template at revision rev.
func replicaSet(d *appsv1.Deployment, template corev1.PodTemplateSpec, rev int) *appsv1.ReplicaSet {
	name := fmt.Sprintf("%s-%d00", d.Name, rev)
	return &appsv1.ReplicaSet{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: d.Namespace, UID: types.UID("uid-" + name), Labels: d.Spec.Selector.MatchLabels,
			Annotations:     map[string]string{"deployment.kubernetes.io/revision": strconv.Itoa(rev)},
			OwnerReferences: []metav1.OwnerReference{{Kind: "Deployment", Name: d.Name, UID: d.UID, Controller: ptr.To(true)}},
		},
		Spec: appsv1.ReplicaSetSpec{Template: *template.DeepCopy()},
	}
}

// hardenedPod returns a pod of rs on which the webhook applied the policy: its
// containers carry every control.
func hardenedPod(rs *appsv1.ReplicaSet, status corev1.ContainerStatus) *corev1.Pod {
	status.Name = "app"
	spec := rs.Spec.Template.Spec.DeepCopy()
	for i := range spec.Containers {
		spec.Containers[i].SecurityContext = &corev1.SecurityContext{
			Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
			RunAsNonRoot:             ptr.To(true),
			AllowPrivilegeEscalation: ptr.To(false),
		}
	}
	annotations := map[string]string{AppliedAnnotation: `{"hp-caps/app":"applied"}`}
	for k, v := range rs.Spec.Template.Annotations {
		annotations[k] = v
	}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: rs.Name + "-x", Namespace: rs.Namespace, Labels: rs.Spec.Template.Labels, Annotations: annotations,
			OwnerReferences: []metav1.OwnerReference{{Kind: "ReplicaSet", Name: rs.Name, UID: rs.UID, Controller: ptr.To(true)}},
		},
		Spec:   *spec,
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{status}},
	}
}

func restartedAt(t time.Time) corev1.ContainerStatus {
	return corev1.ContainerStatus{RestartCount: 1, LastTerminationState: corev1.ContainerState{
		Terminated: &corev1.ContainerStateTerminated{Reason: "Error", ExitCode: 1, FinishedAt: metav1.NewTime(t)},
	}}
}

type harness struct {
	t           *testing.T
	client      *fake.Clientset
	store       *Store
	c           *Controller
	deployments cache.Indexer
	pods        cache.Indexer
	telemetry   telemetry.Mock
}

// newHarness returns a leader whose fake API server, like a real one,
// persists nothing for dry-run patches.
func newHarness(t *testing.T, objs ...runtime.Object) *harness {
	client := fake.NewClientset(objs...)
	client.PrependReactor("patch", "deployments", func(a k8stesting.Action) (bool, runtime.Object, error) {
		patch := a.(k8stesting.PatchActionImpl)
		if len(patch.PatchOptions.DryRun) > 0 {
			obj, err := client.Tracker().Get(deploymentsGVR, patch.Namespace, patch.Name)
			return true, obj, err
		}
		return false, nil, nil
	})
	h := &harness{
		t:           t,
		client:      client,
		store:       NewStore(testCluster),
		deployments: cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc}),
		pods:        cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc}),
		telemetry:   telemetryimpl.NewMock(t),
	}
	h.store.metrics = newMetrics(h.telemetry)
	for _, o := range objs {
		if p, ok := o.(*corev1.Pod); ok {
			require.NoError(t, h.pods.Add(p))
		}
	}
	h.c = NewController(client, appslisters.NewDeploymentLister(h.deployments), corelisters.NewPodLister(h.pods), h.store, func() (bool, uint64) { return true, 0 })
	h.c.metrics = h.store.metrics
	h.c.syncWait = 0
	h.c.now = func() time.Time { return testAddedAt.Add(24 * time.Hour) }
	return h
}

// reconcile runs one pass on the Deployments the fake API server holds.
func (h *harness) reconcile() {
	list, err := h.client.AppsV1().Deployments("").List(context.Background(), metav1.ListOptions{})
	require.NoError(h.t, err)
	items := make([]any, 0, len(list.Items))
	for i := range list.Items {
		items = append(items, &list.Items[i])
	}
	require.NoError(h.t, h.deployments.Replace(items, ""))
	h.c.reconcile(context.Background())
}

func (h *harness) get(name string) *appsv1.Deployment {
	d, err := h.client.AppsV1().Deployments("shop").Get(context.Background(), name, metav1.GetOptions{})
	require.NoError(h.t, err)
	return d
}

func (h *harness) marks(name string) Marks {
	return ParseMarks(h.get(name).Spec.Template.Annotations[PoliciesAnnotation])
}

func (h *harness) exclusions(name string) []Exclusion {
	return parseExclusions(h.get(name).Annotations[ExcludedAnnotation])
}

func TestMarksAFirstBatch(t *testing.T) {
	h := newHarness(t, testDeployment("a"), testDeployment("b"), testDeployment("c"))
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()

	assert.Equal(t, []string{"app"}, h.marks("a")["hp-caps"])
	assert.Equal(t, "true", h.get("a").Spec.Template.Labels[EnabledLabel])
	assert.Equal(t, []string{"app"}, h.marks("b")["hp-caps"])
	assert.Empty(t, h.marks("c"), "the first batch is 2")

	h.reconcile()
	assert.Empty(t, h.marks("c"), "the batch's pods do not carry the control yet")
}

func TestWaitsForExceptionsAndReplicas(t *testing.T) {
	h := newHarness(t, testDeployment("a"))
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt))
	h.reconcile()
	assert.Empty(t, h.marks("a"), "no exceptions generation is loaded")

	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.c.syncWait = time.Hour
	h.reconcile()
	assert.Empty(t, h.marks("a"), "replicas may not have loaded the policy yet")
}

func TestTargetSelection(t *testing.T) {
	excluded := testDeployment("excluded")
	excluded.Annotations = map[string]string{ExcludedAnnotation: `[{"policy":"hp-caps","reason":"rolled_back","at":"2026-10-01T00:00:00Z"}]`}
	optedOut := testDeployment("opted-out")
	optedOut.Annotations = map[string]string{OptOutAnnotation: "true"}
	noProbe := testDeployment("no-probe")
	noProbe.Spec.Template.Spec.Containers[0].ReadinessProbe = nil
	declared := testDeployment("declared")
	declared.Spec.Template.Spec.Containers[0].SecurityContext = &corev1.SecurityContext{Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}}
	recreate := testDeployment("recreate")
	recreate.Spec.Strategy.Type = appsv1.RecreateDeploymentStrategyType

	h := newHarness(t, testDeployment("exempt"), excluded, optedOut, noProbe, declared, recreate)
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(`"workloads": [{"kind": "Deployment", "namespace": "shop", "name": "exempt", "reason": "user"}]`))
	h.reconcile()
	h.reconcile()

	for _, name := range []string{"exempt", "excluded", "opted-out", "no-probe", "declared", "recreate"} {
		assert.Empty(t, h.marks(name), name)
	}
	assert.Contains(t, h.c.status[statusKey{"hp-caps", "shop/no-probe"}], "rejected: app: no readiness or startup probe")
	assert.Contains(t, h.c.status[statusKey{"hp-caps", "shop/recreate"}], "rejected: deployment uses the Recreate strategy")
	assert.NotContains(t, h.c.status, statusKey{"hp-caps", "shop/exempt"})
}

func TestRevertsAFailedRolloutItStarted(t *testing.T) {
	before := testDeployment("web")
	d := marked(testDeployment("web"))
	d.Status.Conditions = []appsv1.DeploymentCondition{{Type: appsv1.DeploymentProgressing, Reason: "ProgressDeadlineExceeded"}}
	d.Status.UpdatedReplicas = 1
	h := newHarness(t, d, replicaSet(d, before.Spec.Template, 1), replicaSet(d, d.Spec.Template, 2))
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()

	got := h.get("web")
	assert.NotContains(t, got.Spec.Template.Annotations, PoliciesAnnotation)
	assert.NotContains(t, got.Spec.Template.Labels, EnabledLabel)
	require.Len(t, h.exclusions("web"), 1)
	assert.Equal(t, Exclusion{Policy: "hp-caps", Containers: []string{"app"}, Reason: ReasonRolledBack, At: h.c.now()}, h.exclusions("web")[0])
	assert.Contains(t, h.c.status[statusKey{"hp-caps", "shop/web"}], "rolled_back")
}

func TestRevertsOnlyThePolicyWhoseMarkStartedTheRollout(t *testing.T) {
	plain := testDeployment("web")
	before := marked(testDeployment("web"))
	d := marked(testDeployment("web"))
	d.Spec.Template.Annotations[PoliciesAnnotation] = `{"hp-caps":["app"],"hp-priv":["app"]}`
	d.Status.Conditions = []appsv1.DeploymentCondition{{Type: appsv1.DeploymentProgressing, Reason: "ProgressDeadlineExceeded"}}
	d.Status.UpdatedReplicas = 1
	h := newHarness(t, d, replicaSet(d, plain.Spec.Template, 1), replicaSet(d, before.Spec.Template, 2), replicaSet(d, d.Spec.Template, 3))
	priv := strings.NewReplacer(`"hp-caps"`, `"hp-priv"`, `"capabilities"`, `"no_privilege_escalation"`)
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""),
		[]byte(priv.Replace(string(testPolicy(StateEnforce, testAddedAt)))), []byte(priv.Replace(string(testExceptions("")))))
	h.reconcile()

	assert.Equal(t, Marks{"hp-caps": {"app"}}, h.marks("web"), "the rollout that failed only added hp-priv")
	require.Len(t, h.exclusions("web"), 1)
	assert.Equal(t, "hp-priv", h.exclusions("web")[0].Policy)
	assert.NotContains(t, h.c.status[statusKey{"hp-caps", "shop/web"}], "rolled_back")
}

func TestCustomerRolloutFailureIsDegraded(t *testing.T) {
	ours := marked(testDeployment("web"))
	d := marked(testDeployment("web"))
	d.Spec.Template.Spec.Containers[0].Image = "web:2"
	d.Status.Conditions = []appsv1.DeploymentCondition{{Type: appsv1.DeploymentProgressing, Reason: "ProgressDeadlineExceeded"}}
	h := newHarness(t, d, replicaSet(d, testDeployment("web").Spec.Template, 1), replicaSet(d, ours.Spec.Template, 2), replicaSet(d, d.Spec.Template, 3))
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()

	assert.Equal(t, []string{"app"}, h.marks("web")["hp-caps"])
	assert.Contains(t, h.c.status[statusKey{"hp-caps", "shop/web"}], "degraded")
}

func TestCrashAfterSuccessPausesUntilTheClusterIsAddedAgain(t *testing.T) {
	d := marked(testDeployment("web"))
	rs := replicaSet(d, d.Spec.Template, 2)
	crash := testAddedAt.Add(time.Hour)
	h := newHarness(t, d, testDeployment("next"), rs, hardenedPod(rs, restartedAt(crash)))
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()

	assert.Equal(t, []string{"app"}, h.marks("web")["hp-caps"], "only a person removes a control after its rollout succeeded")
	assert.Contains(t, h.c.status[statusKey{"hp-caps", "shop/web"}], "degraded")
	assert.Contains(t, h.c.status[statusKey{policy: "hp-caps"}], "paused")
	assert.Empty(t, h.marks("next"))

	setRC(t, h.store, testPolicy(StateEnforce, crash.Add(time.Minute)), testExceptions(""))
	h.reconcile()
	assert.NotContains(t, h.c.status, statusKey{policy: "hp-caps"})
	assert.Equal(t, []string{"app"}, h.marks("next")["hp-caps"])
}

func TestExemptingADegradedDeploymentResumes(t *testing.T) {
	d := marked(testDeployment("web"))
	d.Status.AvailableReplicas = 1
	rs := replicaSet(d, d.Spec.Template, 2)
	h := newHarness(t, d, testDeployment("next"), rs, hardenedPod(rs, restartedAt(testAddedAt.Add(time.Hour))))
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(`"workloads": [{"kind": "Deployment", "namespace": "shop", "name": "web", "reason": "user"}]`))
	h.reconcile()
	assert.Equal(t, Marks{"hp-caps": {}}, h.marks("web"))

	h.reconcile()
	assert.NotContains(t, h.c.status, statusKey{policy: "hp-caps"})
	assert.Equal(t, []string{"app"}, h.marks("next")["hp-caps"])
}

func TestRevertsPauseTheCluster(t *testing.T) {
	revert := fmt.Sprintf(`{"policy":"hp-caps","reason":"rolled_back","at":%q}`, testAddedAt.Add(time.Hour).Format(time.RFC3339))
	a, b := testDeployment("a"), testDeployment("b")
	a.Annotations = map[string]string{ExcludedAnnotation: "[" + revert + "]"}
	b.Annotations = map[string]string{ExcludedAnnotation: "[" + revert + "]"}
	h := newHarness(t, a, b, testDeployment("c"))
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()
	assert.Empty(t, h.marks("c"))
	assert.Contains(t, h.c.status[statusKey{policy: "hp-caps"}], "paused: 2 rollouts were reverted")

	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt.Add(2*time.Hour)), testExceptions(""))
	h.reconcile()
	assert.Equal(t, []string{"app"}, h.marks("c")["hp-caps"])
}

func TestRevertsInOnePassPauseBeforeTheNextMark(t *testing.T) {
	var objs []runtime.Object
	for _, name := range []string{"a", "b"} {
		before := testDeployment(name)
		d := marked(testDeployment(name))
		d.Status.Conditions = []appsv1.DeploymentCondition{{Type: appsv1.DeploymentProgressing, Reason: "ProgressDeadlineExceeded"}}
		d.Status.UpdatedReplicas = 1
		objs = append(objs, d, replicaSet(d, before.Spec.Template, 1), replicaSet(d, d.Spec.Template, 2))
	}
	h := newHarness(t, append(objs, testDeployment("c"))...)
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()

	assert.Len(t, h.exclusions("a"), 1)
	assert.Len(t, h.exclusions("b"), 1)
	assert.Empty(t, h.marks("c"), "the pass that reaches the pause threshold marks nothing")
	assert.Contains(t, h.c.status[statusKey{policy: "hp-caps"}], "paused: 2 rollouts were reverted")
}

func TestRecordsAMarkSomeoneRemoved(t *testing.T) {
	d := testDeployment("web")
	h := newHarness(t, d, replicaSet(d, d.Spec.Template, 1), replicaSet(d, marked(testDeployment("web")).Spec.Template, 2), replicaSet(d, d.Spec.Template, 3))
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()
	h.reconcile()

	assert.Empty(t, h.marks("web"))
	require.Len(t, h.exclusions("web"), 1)
	assert.Equal(t, ReasonRemoved, h.exclusions("web")[0].Reason)
}

func TestRemarksAfterItsOwnUnmark(t *testing.T) {
	d := testDeployment("web")
	d.Spec.Template.Annotations = map[string]string{PoliciesAnnotation: `{"hp-caps":[]}`}
	h := newHarness(t, d, replicaSet(d, marked(testDeployment("web")).Spec.Template, 1), replicaSet(d, d.Spec.Template, 2))
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()

	assert.Equal(t, []string{"app"}, h.marks("web")["hp-caps"])
	assert.Empty(t, h.exclusions("web"))
}

func TestOptOutRemovesEveryMark(t *testing.T) {
	d := marked(testDeployment("web"))
	d.Annotations = map[string]string{OptOutAnnotation: "true"}
	h := newHarness(t, d)
	h.reconcile()

	got := h.get("web")
	assert.NotContains(t, got.Spec.Template.Annotations, PoliciesAnnotation)
	require.Len(t, h.exclusions("web"), 1)
	assert.Equal(t, ReasonRemoved, h.exclusions("web")[0].Reason)
}

func TestExemptions(t *testing.T) {
	stopped := marked(testDeployment("stopped"))
	stopped.Namespace = "pay"
	exempt := marked(testDeployment("exempt"))
	h := newHarness(t, stopped, exempt)
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(`
		"workloads": [{"kind": "Deployment", "namespace": "shop", "name": "exempt", "reason": "user"}],
		"emergency_stops": [{"namespaces": ["pay"]}]`))
	h.reconcile()

	got, err := h.client.AppsV1().Deployments("pay").Get(context.Background(), "stopped", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, Marks{"hp-caps": {}}, ParseMarks(got.Spec.Template.Annotations[PoliciesAnnotation]))
	assert.NotContains(t, got.Spec.Template.Labels, EnabledLabel)
	assert.Equal(t, Marks{"hp-caps": {}}, h.marks("exempt"))
	assert.Contains(t, h.c.status[statusKey{"hp-caps", "shop/exempt"}], "exempted")
}

func TestLiftingAPartialExemptionMarksOnlyNewlyEligibleContainers(t *testing.T) {
	for name, matcher := range map[string]string{
		"exception": `"workloads": [%s]`,
		"stop":      `"emergency_stops": [{"workloads": [%s]}]`,
	} {
		t.Run(name, func(t *testing.T) {
			d := marked(testDeployment("web"))
			for _, name := range []string{"sidecar", "excluded"} {
				d.Spec.Template.Spec.Containers = append(d.Spec.Template.Spec.Containers,
					corev1.Container{Name: name, Image: "web:1", ReadinessProbe: &corev1.Probe{}})
			}
			d.Spec.Template.Annotations[PoliciesAnnotation] = `{"hp-caps":["app","sidecar"]}`
			d.Annotations = map[string]string{
				ExcludedAnnotation: `[{"policy":"hp-caps","containers":["excluded"],"reason":"removed"}]`,
			}
			h := newHarness(t, d)
			policy := testPolicy(StateEnforce, testAddedAt)
			setRC(t, h.store, policy)
			h.reconcile()
			require.ElementsMatch(t, []string{"app", "sidecar"}, h.marks("web")["hp-caps"])

			match := fmt.Sprintf(matcher, `{"kind":"Deployment","namespace":"shop","name":"web","container":"sidecar","reason":"user"}`)
			setRC(t, h.store, policy, testExceptions(match))
			h.reconcile()
			require.Equal(t, []string{"app"}, h.marks("web")["hp-caps"])

			setRC(t, h.store, policy, testExceptions(""))
			h.reconcile()
			assert.ElementsMatch(t, []string{"app", "sidecar"}, h.marks("web")["hp-caps"])
			assert.Equal(t, parseExclusions(d.Annotations[ExcludedAnnotation]), h.exclusions("web"))
		})
	}
}

func TestStoppedPolicyUnmarks(t *testing.T) {
	h := newHarness(t, marked(testDeployment("web")))
	setRC(t, h.store, testPolicy(StateStopped, testAddedAt))
	h.reconcile()
	assert.Equal(t, Marks{"hp-caps": {}}, h.marks("web"))
}

func TestBatchGrowsOnceItsPodsCarryTheControl(t *testing.T) {
	var objs []runtime.Object
	for _, name := range []string{"a", "b", "c", "d", "e", "f", "g"} {
		objs = append(objs, testDeployment(name))
	}
	h := newHarness(t, objs...)
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()
	for _, name := range []string{"a", "b"} {
		rs := replicaSet(h.get(name), h.get(name).Spec.Template, 2)
		require.NoError(t, h.client.Tracker().Add(rs))
		require.NoError(t, h.pods.Add(hardenedPod(rs, corev1.ContainerStatus{})))
	}
	h.reconcile()
	h.reconcile()
	n := 0
	for _, name := range []string{"c", "d", "e", "f", "g"} {
		if len(h.marks(name)["hp-caps"]) > 0 {
			n++
		}
	}
	assert.Equal(t, 4, n, "the second batch doubles")
}

func TestANewDeploymentHasNoAvailabilityToLose(t *testing.T) {
	d := marked(testDeployment("copied")) // a manifest copied with the leader's mark
	d.Annotations = map[string]string{"deployment.kubernetes.io/revision": "1"}
	d.Status.AvailableReplicas = 0
	d.Status.Conditions = []appsv1.DeploymentCondition{
		{Type: appsv1.DeploymentAvailable, Status: corev1.ConditionFalse, Reason: "MinimumReplicasUnavailable", LastTransitionTime: metav1.NewTime(testAddedAt.Add(time.Hour))},
		{Type: appsv1.DeploymentProgressing, Status: corev1.ConditionTrue, Reason: "ReplicaSetUpdated"},
	}
	rs := replicaSet(d, d.Spec.Template, 1)
	h := newHarness(t, d, rs, testDeployment("next"))
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()

	assert.NotContains(t, h.c.status, statusKey{"hp-caps", "shop/copied"}, "its first rollout is still running")
	assert.NotContains(t, h.c.status, statusKey{policy: "hp-caps"}, "not paused")
	assert.Equal(t, []string{"app"}, h.marks("next")["hp-caps"])

	paused := h.get("copied") // kubectl rollout pause replaces the Progressing condition
	paused.Status.Conditions[1] = appsv1.DeploymentCondition{Type: appsv1.DeploymentProgressing, Status: corev1.ConditionUnknown, Reason: "DeploymentPaused"}
	_, err := h.client.AppsV1().Deployments("shop").UpdateStatus(context.Background(), paused, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.NoError(t, h.pods.Add(hardenedPod(rs, restartedAt(testAddedAt.Add(2*time.Hour)))))
	h.reconcile()
	assert.Contains(t, h.c.status[statusKey{"hp-caps", "shop/copied"}], "degraded: container app of pod copied-100-x restarted", "a crash is a failure, whatever the revision")
}

func TestAPausedNewDeploymentHasNoAvailabilityToLose(t *testing.T) {
	for name, revision := range map[string]string{"no revision yet": "", "copied revision": "2"} {
		t.Run(name, func(t *testing.T) {
			d := marked(testDeployment("copied")) // created paused, so no ReplicaSet yet
			d.Spec.Paused = true
			if revision != "" {
				d.Annotations = map[string]string{"deployment.kubernetes.io/revision": revision}
			}
			d.Status = appsv1.DeploymentStatus{ObservedGeneration: 1, Conditions: []appsv1.DeploymentCondition{
				{Type: appsv1.DeploymentAvailable, Status: corev1.ConditionFalse, Reason: "MinimumReplicasUnavailable", LastTransitionTime: metav1.NewTime(testAddedAt.Add(time.Hour))},
			}}
			h := newHarness(t, d, testDeployment("next"))
			setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
			h.reconcile()

			assert.NotContains(t, h.c.status, statusKey{"hp-caps", "shop/copied"})
			assert.Equal(t, []string{"app"}, h.marks("next")["hp-caps"], "not paused")
		})
	}
}

func TestARolloutItStartedThatLosesAvailabilityIsReverted(t *testing.T) {
	d := marked(testDeployment("web"))
	d.Annotations = map[string]string{"deployment.kubernetes.io/revision": "2"}
	d.Status.AvailableReplicas = 0
	d.Status.Conditions = []appsv1.DeploymentCondition{
		{Type: appsv1.DeploymentAvailable, Status: corev1.ConditionFalse, Reason: "MinimumReplicasUnavailable"},
		{Type: appsv1.DeploymentProgressing, Status: corev1.ConditionTrue, Reason: "ReplicaSetUpdated"},
	}
	h := newHarness(t, d, replicaSet(d, testDeployment("web").Spec.Template, 1), replicaSet(d, d.Spec.Template, 2))
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()

	assert.Empty(t, h.marks("web")["hp-caps"])
	assert.Contains(t, h.c.status[statusKey{"hp-caps", "shop/web"}], "rolled_back: the Deployment lost availability")
}

func TestAHealthyDeploymentThatLosesEveryPodIsDegraded(t *testing.T) {
	d := marked(testDeployment("web")) // a node drain, whose replacement pods admission refused
	d.Annotations = map[string]string{"deployment.kubernetes.io/revision": "2"}
	d.Status.Replicas, d.Status.UpdatedReplicas, d.Status.AvailableReplicas = 0, 0, 0
	d.Status.Conditions = []appsv1.DeploymentCondition{
		{Type: appsv1.DeploymentAvailable, Status: corev1.ConditionFalse, Reason: "MinimumReplicasUnavailable", LastTransitionTime: metav1.NewTime(testAddedAt.Add(time.Hour))},
		{Type: appsv1.DeploymentProgressing, Status: corev1.ConditionTrue, Reason: "NewReplicaSetAvailable"},
	}
	h := newHarness(t, d, replicaSet(d, testDeployment("web").Spec.Template, 1), replicaSet(d, d.Spec.Template, 2))
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()

	assert.Contains(t, h.c.status[statusKey{"hp-caps", "shop/web"}], "degraded: the Deployment lost availability")
}

func TestRefusedPolicyKeepsRevertingButMarksNothingNew(t *testing.T) {
	before := testDeployment("web")
	d := marked(testDeployment("web"))
	d.Status.Conditions = []appsv1.DeploymentCondition{{Type: appsv1.DeploymentProgressing, Reason: "ProgressDeadlineExceeded"}}
	d.Status.UpdatedReplicas = 1
	h := newHarness(t, d, replicaSet(d, before.Spec.Template, 1), replicaSet(d, d.Spec.Template, 2), testDeployment("next"))
	statuses := applyRC(h.store, withFields(testPolicy(StateEnforce, testAddedAt), `"requires": ["future"]`), testExceptions(""))
	require.Equal(t, state.ApplyStateError, statuses[0].State)
	h.reconcile()

	assert.Contains(t, h.c.status[statusKey{"hp-caps", "shop/web"}], "rolled_back", "the leader keeps watching the rollout it started")
	assert.Empty(t, h.marks("next"))
}

func TestRefusedPolicyUnmarksOnceStopped(t *testing.T) {
	h := newHarness(t, marked(testDeployment("web")))
	statuses := applyRC(h.store, withFields(testPolicy(StateStopped, testAddedAt), `"requires": ["future"]`))
	require.Equal(t, state.ApplyStateError, statuses[0].State)
	h.reconcile()
	assert.Equal(t, Marks{"hp-caps": {}}, h.marks("web"))
}

func TestRefusedExceptionsStillStopButMarkNothingNew(t *testing.T) {
	stopped := marked(testDeployment("stopped"))
	stopped.Namespace = "pay"
	h := newHarness(t, stopped, testDeployment("next"))
	statuses := applyRC(h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(`"requires": ["future"], "emergency_stops": [{"namespaces": ["pay"]}]`))
	require.Equal(t, state.ApplyStateError, statuses[1].State)
	h.reconcile()

	got, err := h.client.AppsV1().Deployments("pay").Get(context.Background(), "stopped", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, Marks{"hp-caps": {}}, ParseMarks(got.Spec.Template.Annotations[PoliciesAnnotation]), "the stops it can read still apply")
	assert.Empty(t, h.marks("next"))
}

// dropsAll returns a securityContext that sets the capabilities control.
func dropsAll() *corev1.SecurityContext {
	return &corev1.SecurityContext{Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}}
}

// plainPod returns a pod of rs, which the hardening webhook never saw.
func plainPod(rs *appsv1.ReplicaSet, containers ...corev1.Container) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: rs.Name + "-x", Namespace: rs.Namespace, Labels: rs.Spec.Template.Labels,
			OwnerReferences: []metav1.OwnerReference{{Kind: "ReplicaSet", Name: rs.Name, UID: rs.UID, Controller: ptr.To(true)}},
		},
		Spec: corev1.PodSpec{Containers: containers},
	}
}

func (h *harness) podLists() int {
	n := 0
	for _, a := range h.client.Actions() {
		if a.Matches("list", "pods") {
			n++
		}
	}
	return n
}

func TestNoPauseWhenNothingIsLeftToHarden(t *testing.T) {
	d := marked(testDeployment("web"))
	rs := replicaSet(d, d.Spec.Template, 2)
	noProbe := testDeployment("no-probe")
	noProbe.Spec.Template.Spec.Containers[0].ReadinessProbe = nil
	declared := testDeployment("declared")
	declared.Spec.Template.Spec.Containers[0].SecurityContext = dropsAll()
	h := newHarness(t, d, rs, hardenedPod(rs, restartedAt(testAddedAt.Add(time.Hour))), testDeployment("exempt"), noProbe, declared)
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(`"workloads": [{"kind": "Deployment", "namespace": "shop", "name": "exempt", "reason": "user"}]`))
	h.reconcile()

	assert.Contains(t, h.c.status[statusKey{"hp-caps", "shop/web"}], "degraded")
	assert.Contains(t, h.c.status[statusKey{"hp-caps", "shop/no-probe"}], "rejected")
	assert.NotContains(t, h.c.status, statusKey{policy: "hp-caps"}, "no Deployment is left to harden")
}

func TestPodsThatCarryTheControlAreListedOncePerGeneration(t *testing.T) {
	d := testDeployment("web")
	rs := replicaSet(d, d.Spec.Template, 1)
	h := newHarness(t, d, rs, plainPod(rs, corev1.Container{Name: "app", SecurityContext: dropsAll()}))
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()
	h.reconcile()
	assert.Empty(t, h.marks("web"))
	assert.Equal(t, 1, h.podLists())

	changed := h.get("web")
	changed.Generation++
	changed.Status.ObservedGeneration++
	_, err := h.client.AppsV1().Deployments("shop").Update(context.Background(), changed, metav1.UpdateOptions{})
	require.NoError(t, err)
	h.reconcile()
	assert.Equal(t, 2, h.podLists(), "a spec change checks the pods again")
}

// withSidecar returns d with a second, probed container.
func withSidecar(d *appsv1.Deployment) *appsv1.Deployment {
	d.Spec.Template.Spec.Containers = append(d.Spec.Template.Spec.Containers, corev1.Container{Name: "sidecar", Image: "sidecar:1", ReadinessProbe: &corev1.Probe{}})
	return d
}

// liftSidecarException reconciles with an exception on web's sidecar, then
// without it, and returns what the policy marks on web.
func liftSidecarException(t *testing.T, objs ...runtime.Object) []string {
	h := newHarness(t, objs...)
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(`"workloads": [{"kind": "Deployment", "namespace": "shop", "name": "web", "container": "sidecar", "reason": "user"}]`))
	h.reconcile()
	require.Empty(t, h.marks("web"))

	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()
	return h.marks("web")["hp-caps"]
}

func TestLiftingAnExceptionMarksTheContainer(t *testing.T) {
	t.Run("the pods carry the control on the other container", func(t *testing.T) {
		d := withSidecar(testDeployment("web"))
		rs := replicaSet(d, d.Spec.Template, 1)
		pod := plainPod(rs, corev1.Container{Name: "app", SecurityContext: dropsAll()}, corev1.Container{Name: "sidecar"})
		assert.Equal(t, []string{"sidecar"}, liftSidecarException(t, d, rs, pod))
	})
	t.Run("pre-flight rejected the other container", func(t *testing.T) {
		d := withSidecar(testDeployment("web"))
		d.Spec.Template.Spec.Containers[0].ReadinessProbe = nil
		assert.Equal(t, []string{"sidecar"}, liftSidecarException(t, d))
	})
}

func TestRegainedLeadershipChecksTheCarryingPodsAgain(t *testing.T) {
	d := testDeployment("web")
	rs := replicaSet(d, d.Spec.Template, 1)
	h := newHarness(t, d, rs, plainPod(rs, corev1.Container{Name: "app", SecurityContext: dropsAll()}))
	leading := true
	h.c.leadership = func() (bool, uint64) { return leading, 0 }
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()
	require.Equal(t, 1, h.podLists())

	leading = false
	h.reconcile()
	leading = true
	h.reconcile()
	assert.Equal(t, 2, h.podLists(), "the pods may have lost the control while another replica led")
}

// refuseDryRunsOf makes the API server refuse the dry runs that render a
// securityContext for container.
func (h *harness) refuseDryRunsOf(container string) {
	h.client.PrependReactor("patch", "deployments", func(a k8stesting.Action) (bool, runtime.Object, error) {
		patch := a.(k8stesting.PatchActionImpl)
		if len(patch.PatchOptions.DryRun) == 0 || !strings.Contains(string(patch.Patch), fmt.Sprintf(`"name":%q`, container)) {
			return false, nil, nil
		}
		return true, nil, apierrors.NewInvalid(appsv1.SchemeGroupVersion.WithKind("Deployment").GroupKind(), patch.Name, nil)
	})
}

func (h *harness) dryRuns() int {
	n := 0
	for _, a := range h.client.Actions() {
		if patch, ok := a.(k8stesting.PatchActionImpl); ok && len(patch.PatchOptions.DryRun) > 0 {
			n++
		}
	}
	return n
}

func exemptContainer(name string) []byte {
	return testExceptions(fmt.Sprintf(`"workloads": [{"kind": "Deployment", "namespace": "shop", "name": "web", "container": %q, "reason": "user"}]`, name))
}

func TestAnExceptionNarrowsATargetADryRunRefused(t *testing.T) {
	h := newHarness(t, withSidecar(testDeployment("web")))
	h.refuseDryRunsOf("sidecar")
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()
	require.Contains(t, h.c.status[statusKey{"hp-caps", "shop/web"}], "rejected: dry run of the securityContext failed")

	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), exemptContainer("sidecar"))
	h.reconcile()
	assert.Equal(t, []string{"app"}, h.marks("web")["hp-caps"])
}

func TestAPreFlightRejectionKeepsADryRunRefusal(t *testing.T) {
	d := withSidecar(testDeployment("web"))
	d.Spec.Template.Spec.Containers[1].ReadinessProbe = nil
	h := newHarness(t, d)
	h.refuseDryRunsOf("app")
	for _, exempt := range []string{"sidecar", "app", "sidecar"} {
		setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), exemptContainer(exempt))
		h.reconcile()
	}
	assert.Equal(t, 2, h.dryRuns(), "only the first pass dry-runs app's template change and securityContext")
	assert.Contains(t, h.c.status[statusKey{"hp-caps", "shop/web"}], "rejected: dry run of the securityContext failed", "the refusal still applies")
}

func TestFewerTargetsThatCarryTheControlLeaveNothingToHarden(t *testing.T) {
	web := marked(testDeployment("web"))
	webRS := replicaSet(web, web.Spec.Template, 2)
	api := withSidecar(testDeployment("api"))
	apiRS := replicaSet(api, api.Spec.Template, 1)
	h := newHarness(t, web, webRS, api, apiRS, plainPod(apiRS, corev1.Container{Name: "app", SecurityContext: dropsAll()}, corev1.Container{Name: "sidecar", SecurityContext: dropsAll()}))
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()
	require.Equal(t, 1, h.podLists())

	require.NoError(t, h.pods.Add(hardenedPod(webRS, restartedAt(testAddedAt.Add(time.Hour)))))
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(`"workloads": [{"kind": "Deployment", "namespace": "shop", "name": "api", "container": "sidecar", "reason": "user"}]`))
	h.reconcile()
	assert.Contains(t, h.c.status[statusKey{"hp-caps", "shop/web"}], "degraded")
	assert.NotContains(t, h.c.status, statusKey{policy: "hp-caps"}, "api's remaining container carries the control")
}

func TestPreFlightRejectionsCarryTheirContainers(t *testing.T) {
	noProbe := withSidecar(testDeployment("no-probe"))
	noProbe.Spec.Template.Spec.Containers[0].ReadinessProbe = nil
	noProbe.Spec.Template.Spec.Containers[1].SecurityContext = dropsAll()
	recreate := withSidecar(testDeployment("recreate"))
	recreate.Spec.Strategy.Type = appsv1.RecreateDeploymentStrategyType
	h := newHarness(t, noProbe, recreate)
	f := withEvents(h)
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()

	deployments := byDeployment(t, f.ofType(eventTypeDeployment))
	assert.Equal(t, []any{"app"}, deployments["no-probe"]["containers"], "the sidecar declares the control")
	assert.Equal(t, []any{"app", "sidecar"}, deployments["recreate"]["containers"])
}

func TestNoPreFlightWhileThePolicyOrItsExceptionsAreRefused(t *testing.T) {
	for name, raws := range map[string][][]byte{
		"policy":     {withFields(testPolicy(StateEnforce, testAddedAt), `"requires": ["future"]`), testExceptions("")},
		"exceptions": {testPolicy(StateEnforce, testAddedAt), testExceptions(`"requires": ["future"]`)},
	} {
		t.Run(name, func(t *testing.T) {
			d := testDeployment("web")
			d.Spec.Template.Spec.Containers[0].ReadinessProbe = nil
			h := newHarness(t, d)
			f := withEvents(h)
			applyRC(h.store, raws...)
			h.reconcile()

			assert.NotContains(t, h.c.status, statusKey{"hp-caps", "shop/web"}, "pre-flight would read the policy or its exceptions in part")
			clusters := f.ofType(eventTypeCluster)
			require.Len(t, clusters, 1)
			assert.Equal(t, float64(1), clusters[0]["left_to_harden"], "the leader cannot tell")
		})
	}
}

func TestAPolicyStaysPausedWhileAnotherMarksItsLastCandidate(t *testing.T) {
	priv := strings.NewReplacer(`"hp-caps"`, `"hp-priv"`, `"capabilities"`, `"no_privilege_escalation"`)
	web := testDeployment("web")
	web.Spec.Template.Labels[EnabledLabel] = "true"
	web.Spec.Template.Annotations = map[string]string{PoliciesAnnotation: `{"hp-priv":["app"]}`}
	rs := replicaSet(web, web.Spec.Template, 2)
	crashed := hardenedPod(rs, restartedAt(testAddedAt.Add(time.Hour)))
	crashed.Annotations[AppliedAnnotation] = `{"hp-priv/app":"applied"}`
	done := testDeployment("done")
	done.Spec.Template.Spec.Containers[0].SecurityContext = &corev1.SecurityContext{
		Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}, AllowPrivilegeEscalation: ptr.To(false),
	}
	h := newHarness(t, web, rs, crashed, testDeployment("api"), done)
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), exemptContainer("app"),
		[]byte(priv.Replace(string(testPolicy(StateEnforce, testAddedAt)))), []byte(priv.Replace(string(testExceptions("")))))
	h.reconcile()

	require.Equal(t, []string{"app"}, h.marks("api")["hp-caps"], "hp-caps changes api first")
	assert.Contains(t, h.c.status[statusKey{policy: "hp-priv"}], "paused: shop/web is degraded", "api is still left to harden for hp-priv")
	assert.Empty(t, h.marks("api")["hp-priv"])
}

func TestARejectionIsSentAgainWhenOnlyItsContainersChange(t *testing.T) {
	d := withSidecar(testDeployment("web"))
	d.Spec.Strategy.Type = appsv1.RecreateDeploymentStrategyType
	h := newHarness(t, d)
	f := withEvents(h)
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()
	f.events = nil

	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), exemptContainer("sidecar"))
	h.reconcile()
	deployments := f.ofType(eventTypeDeployment)
	require.Len(t, deployments, 1)
	assert.Equal(t, []any{"app"}, deployments[0]["containers"])
	assert.Equal(t, "rejected", deployments[0]["status"])
}

func TestForgetsWhatItCheckedAboutDeletedDeployments(t *testing.T) {
	carried := testDeployment("carried")
	rs := replicaSet(carried, carried.Spec.Template, 1)
	h := newHarness(t, carried, rs, plainPod(rs, corev1.Container{Name: "app", SecurityContext: dropsAll()}), testDeployment("refused"))
	h.refuseDryRunsOf("app")
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()
	require.Len(t, h.c.carried, 1)
	require.Len(t, h.c.rejected, 1)

	for _, name := range []string{"carried", "refused"} {
		require.NoError(t, h.client.AppsV1().Deployments("shop").Delete(context.Background(), name, metav1.DeleteOptions{}))
	}
	h.reconcile()
	assert.Empty(t, h.c.carried)
	assert.Empty(t, h.c.rejected)
}

func TestPausedEligibilityChecksAreBoundedAndClearClusterStatus(t *testing.T) {
	web := marked(testDeployment("web"))
	rs := replicaSet(web, web.Spec.Template, 2)
	objects := []runtime.Object{web, rs, hardenedPod(rs, restartedAt(testAddedAt.Add(time.Hour)))}
	for i := 0; i <= pausedEligibilityBatch; i++ {
		objects = append(objects, testDeployment(fmt.Sprintf("candidate-%02d", i)))
	}
	h := newHarness(t, objects...)
	f := withEvents(h)
	h.refuseDryRunsOf("app")
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()

	assert.Equal(t, 2*pausedEligibilityBatch, h.dryRuns())
	clusters := f.ofType(eventTypeCluster)
	require.Len(t, clusters, 1)
	assert.Equal(t, true, clusters[0]["paused"])
	assert.Equal(t, float64(1), clusters[0]["left_to_harden"])

	h.reconcile()
	clusters = f.ofType(eventTypeCluster)
	require.Len(t, clusters, 2)
	assert.Equal(t, false, clusters[1]["paused"])
	assert.Equal(t, float64(0), clusters[1]["left_to_harden"])
	assert.Equal(t, 2*(pausedEligibilityBatch+1), h.dryRuns())
	assert.Empty(t, h.c.pacing["hp-caps"].changed)
}

func TestPausedEligibilityChecksDoNotMarkEligibleDeployments(t *testing.T) {
	web := marked(testDeployment("web"))
	rs := replicaSet(web, web.Spec.Template, 2)
	h := newHarness(t, web, rs, hardenedPod(rs, restartedAt(testAddedAt.Add(time.Hour))), testDeployment("next"))
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()

	assert.Equal(t, 2, h.dryRuns())
	assert.Empty(t, h.marks("next"))
	assert.Contains(t, h.c.status[statusKey{policy: "hp-caps"}], "paused")
}

func TestCarriedControlCacheExpiresAfterPodReplacement(t *testing.T) {
	web := testDeployment("web")
	rs := replicaSet(web, web.Spec.Template, 1)
	pod := plainPod(rs, corev1.Container{Name: "app", SecurityContext: dropsAll()})
	h := newHarness(t, web, rs, pod)
	now := h.clock()
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()
	h.deletePod(pod)
	h.addPod(plainPod(rs, corev1.Container{Name: "app"}))

	*now = now.Add(eligibilityCacheTTL - time.Second)
	h.reconcile()
	assert.Equal(t, 1, h.podLists())
	assert.Empty(t, h.marks("web"))
	assert.Equal(t, web.Generation, h.get("web").Generation)

	*now = now.Add(time.Second)
	h.reconcile()
	assert.Equal(t, 2, h.podLists())
	assert.Equal(t, []string{"app"}, h.marks("web")["hp-caps"])
}

func TestDryRunRefusalCacheExpiresAfterPermissionsRecover(t *testing.T) {
	web := testDeployment("web")
	h := newHarness(t, web)
	now := h.clock()
	forbidden := true
	h.client.PrependReactor("patch", "deployments", func(a k8stesting.Action) (bool, runtime.Object, error) {
		patch := a.(k8stesting.PatchActionImpl)
		if forbidden && len(patch.PatchOptions.DryRun) > 0 {
			return true, nil, apierrors.NewForbidden(deploymentsGVR.GroupResource(), patch.Name, fmt.Errorf("missing patch permission"))
		}
		return false, nil, nil
	})
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()
	assert.Equal(t, 1, h.dryRuns())
	forbidden = false

	*now = now.Add(eligibilityCacheTTL - time.Second)
	h.reconcile()
	assert.Equal(t, 1, h.dryRuns())
	assert.Empty(t, h.marks("web"))
	assert.Equal(t, web.Generation, h.get("web").Generation)

	*now = now.Add(time.Second)
	h.reconcile()
	assert.Equal(t, 3, h.dryRuns())
	assert.Equal(t, []string{"app"}, h.marks("web")["hp-caps"])
}
