// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver

package hardening

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stesting "k8s.io/client-go/testing"

	eventplatform "github.com/DataDog/datadog-agent/comp/forwarder/eventplatform/def"
	"github.com/DataDog/datadog-agent/pkg/logs/message"
	"github.com/DataDog/datadog-agent/pkg/remoteconfig/state"
	"github.com/DataDog/datadog-agent/pkg/version"
)

// fakeForwarder records the custom attributes of each workload hardening
// event. It refuses events, as when its input channel is full: every event
// while refuse is set, those of refuseStatus, and every event once it took
// budget events when limited is set.
type fakeForwarder struct {
	t            *testing.T
	events       []map[string]any
	refuse       bool
	refuseStatus string
	limited      bool
	budget       int
}

func (f *fakeForwarder) SendEventPlatformEvent(m *message.Message, eventType string) error {
	require.Equal(f.t, eventplatform.EventTypeWorkloadHardening, eventType)
	var payload struct {
		Custom map[string]any `json:"custom"`
	}
	require.NoError(f.t, json.Unmarshal(m.GetContent(), &payload))
	if f.refuse || (f.limited && f.budget == 0) || (f.refuseStatus != "" && payload.Custom["status"] == f.refuseStatus) {
		return errors.New("event platform forwarder pipeline channel is full")
	}
	f.budget--
	f.events = append(f.events, payload.Custom)
	return nil
}

func (f *fakeForwarder) SendEventPlatformEventBlocking(m *message.Message, eventType string) error {
	return f.SendEventPlatformEvent(m, eventType)
}

func (f *fakeForwarder) Purge() map[string][]*message.Message {
	return nil
}

func (f *fakeForwarder) ofType(eventType string) []map[string]any {
	var out []map[string]any
	for _, e := range f.events {
		if e["event_type"] == eventType {
			out = append(out, e)
		}
	}
	return out
}

// withEvents makes h's leader send its status events to the returned forwarder.
func withEvents(h *harness) *fakeForwarder {
	f := &fakeForwarder{t: h.t}
	h.c.events = newStatusEvents(Reporting{Forwarder: f, ClusterName: "shop-cluster", Env: "staging"})
	return f
}

// setRCVersion loads raws from Remote Config at version.
func setRCVersion(t *testing.T, s *Store, version uint64, raws ...[]byte) {
	t.Helper()
	updates := map[string]state.RawConfig{}
	for i, raw := range raws {
		updates[fmt.Sprintf("datadog/2/CWS_SECURITY_PROFILES/c%d/config", i)] = state.RawConfig{Config: raw, Metadata: state.Metadata{Version: version}}
	}
	s.OnRCUpdate(updates, func(string, state.ApplyStatus) {})
}

func (h *harness) at(now time.Time) {
	h.c.now = func() time.Time { return now }
}

func TestAStatusChangeSendsOneEventWithEveryField(t *testing.T) {
	d := marked(testDeployment("web"))
	rs := replicaSet(d, d.Spec.Template, 2)
	h := newHarness(t, d, testDeployment("next"), rs, hardenedPod(rs, corev1.ContainerStatus{}))
	h.c.syncWait = time.Hour // keeps "next" left to harden, so that the cluster can pause
	f := withEvents(h)
	setRCVersion(t, h.store, 42, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()
	require.Contains(t, h.c.status[statusKey{"hp-caps", "shop/web"}], "applied")

	f.events = nil
	crash := testAddedAt.Add(time.Hour)
	require.NoError(t, h.pods.Update(hardenedPod(rs, restartedAt(crash))))
	h.reconcile()

	now := testAddedAt.Add(24 * time.Hour).Format(time.RFC3339)
	deployments := f.ofType(eventTypeDeployment)
	require.Len(t, deployments, 1)
	assert.Equal(t, map[string]any{
		"event_type":     "hardening_deployment_status",
		"date":           now,
		"cluster_id":     testCluster,
		"cluster_name":   "shop-cluster",
		"env":            "staging",
		"policy_id":      "hp-caps",
		"policy_version": float64(42),
		"control":        "capabilities",
		"namespace":      "shop",
		"deployment":     "web",
		"deployment_uid": "uid-web",
		"containers":     []any{"app"},
		"status":         "degraded",
		"reason":         "container app of pod web-200-x restarted (Error, exit code 1)",
		"since":          now,
	}, deployments[0])

	clusters := f.ofType(eventTypeCluster)
	require.Len(t, clusters, 1, "the pause changed")
	assert.Equal(t, true, clusters[0]["paused"])
	assert.Contains(t, clusters[0]["pause_reason"], "shop/web is degraded")
}

func TestClusterEventOnANewPolicyVersionAndEveryHour(t *testing.T) {
	h := newHarness(t, testDeployment("web"))
	h.c.syncWait = time.Hour
	f := withEvents(h)
	setRCVersion(t, h.store, 1, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()

	clusters := f.ofType(eventTypeCluster)
	require.Len(t, clusters, 1)
	assert.Equal(t, map[string]any{
		"event_type":            "hardening_cluster_status",
		"date":                  testAddedAt.Add(24 * time.Hour).Format(time.RFC3339),
		"cluster_id":            testCluster,
		"cluster_name":          "shop-cluster",
		"env":                   "staging",
		"policy_id":             "hp-caps",
		"policy_version":        float64(1),
		"control":               "capabilities",
		"state":                 "enforce",
		"statuses":              map[string]any{},
		"left_to_harden":        float64(1),
		"paused":                false,
		"pause_reason":          "",
		"exceptions_generation": float64(1),
		"refused":               "",
	}, clusters[0], "no Deployment has a status yet")
	assert.Empty(t, f.ofType(eventTypeDeployment))

	f.events = nil
	h.reconcile()
	assert.Empty(t, f.ofType(eventTypeCluster), "nothing changed")

	setRCVersion(t, h.store, 2, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()
	clusters = f.ofType(eventTypeCluster)
	require.Len(t, clusters, 1)
	assert.Equal(t, float64(2), clusters[0]["policy_version"])

	f.events = nil
	h.at(testAddedAt.Add(25 * time.Hour))
	h.reconcile()
	assert.Len(t, f.ofType(eventTypeCluster), 1, "an hour later")
}

func TestEveryHourSendsEachStatusAgainButNotThoseOfDeletedDeployments(t *testing.T) {
	a, b := testDeployment("a"), testDeployment("b")
	a.Spec.Template.Spec.Containers[0].ReadinessProbe = nil
	b.Spec.Template.Spec.Containers[0].ReadinessProbe = nil
	h := newHarness(t, a, b)
	f := withEvents(h)
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()
	require.Contains(t, h.c.status[statusKey{"hp-caps", "shop/b"}], "rejected")

	require.NoError(t, h.client.AppsV1().Deployments("shop").Delete(context.Background(), "b", metav1.DeleteOptions{}))
	f.events = nil
	h.at(testAddedAt.Add(25 * time.Hour))
	h.reconcile()

	deployments := f.ofType(eventTypeDeployment)
	require.Len(t, deployments, 1)
	assert.Equal(t, "a", deployments[0]["deployment"])
	assert.Equal(t, testAddedAt.Add(25*time.Hour).Format(time.RFC3339), deployments[0]["date"])
	assert.Equal(t, testAddedAt.Add(24*time.Hour).Format(time.RFC3339), deployments[0]["since"])
	assert.Equal(t, map[string]any{"rejected": float64(1)}, f.ofType(eventTypeCluster)[0]["statuses"])
}

func TestReadinessReportsAMissingVerb(t *testing.T) {
	h := newHarness(t)
	h.client.PrependReactor("create", "selfsubjectaccessreviews", func(a k8stesting.Action) (bool, runtime.Object, error) {
		review := a.(k8stesting.CreateAction).GetObject().(*authorizationv1.SelfSubjectAccessReview)
		attrs := review.Spec.ResourceAttributes
		review.Status.Allowed = attrs.Verb != "patch" || attrs.Resource != "deployments"
		return true, review, nil
	})
	f := withEvents(h)
	last := h.c.readinessTick(context.Background(), time.Time{})

	readiness := f.ofType(eventTypeReadiness)
	require.Len(t, readiness, 1, "sent even when no policy lists the cluster, and without the informers")
	assert.Equal(t, true, readiness[0]["hardening_enabled"])
	assert.Equal(t, version.AgentVersion, readiness[0]["agent_version"])
	assert.Equal(t, []any{
		permissionAttrs("apps", "deployments", "get", true),
		permissionAttrs("apps", "deployments", "list", true),
		permissionAttrs("apps", "deployments", "watch", true),
		permissionAttrs("apps", "deployments", "patch", false),
		permissionAttrs("apps", "replicasets", "list", true),
		permissionAttrs("", "pods", "list", true),
		permissionAttrs("", "pods", "watch", true),
	}, readiness[0]["permissions"])

	f.events = nil
	last = h.c.readinessTick(context.Background(), last)
	assert.Empty(t, f.events, "not before the hour")
	h.at(testAddedAt.Add(25 * time.Hour))
	h.c.readinessTick(context.Background(), last)
	assert.Len(t, f.ofType(eventTypeReadiness), 1, "an hour later")
}

func TestReadinessIsSentOnceThisReplicaLeads(t *testing.T) {
	h := newHarness(t)
	f := withEvents(h)
	leading := false
	h.c.leadership = func() (bool, uint64) { return leading, 0 }
	last := h.c.readinessTick(context.Background(), time.Time{})
	assert.Empty(t, f.events, "not the leader")

	leading = true
	last = h.c.readinessTick(context.Background(), last)
	assert.Len(t, f.ofType(eventTypeReadiness), 1)

	leading = false
	last = h.c.readinessTick(context.Background(), last)
	leading = true
	h.c.readinessTick(context.Background(), last)
	assert.Len(t, f.ofType(eventTypeReadiness), 2, "leading again, within the hour")
}

func permissionAttrs(group, resource, verb string, allowed bool) map[string]any {
	return map[string]any{"group": group, "resource": resource, "verb": verb, "allowed": allowed, "error": ""}
}

var (
	rolledBackAt = testAddedAt.Add(time.Hour)
	removedAt    = testAddedAt.Add(2 * time.Hour)
)

// withExclusion returns d with one more Exclusion of the policy, as an earlier leader recorded it.
func withExclusion(d *appsv1.Deployment, reason string, at time.Time, containers ...string) *appsv1.Deployment {
	exclusions := append(parseExclusions(d.Annotations[ExcludedAnnotation]), Exclusion{Policy: "hp-caps", Containers: containers, Reason: reason, At: at})
	d.Annotations = map[string]string{ExcludedAnnotation: encodeExclusions(exclusions)}
	return d
}

// byDeployment maps each Deployment to its only event.
func byDeployment(t *testing.T, events []map[string]any) map[string]map[string]any {
	out := map[string]map[string]any{}
	for _, e := range events {
		name := e["deployment"].(string)
		require.NotContains(t, out, name, "one event per Deployment")
		out[name] = e
	}
	return out
}

func TestANewLeaderReportsRolledBackAndRemovedFromTheAnnotations(t *testing.T) {
	h := newHarness(t,
		withExclusion(testDeployment("a"), ReasonRolledBack, rolledBackAt, "app"),
		withExclusion(testDeployment("b"), ReasonRemoved, removedAt))
	f := withEvents(h)
	setRCVersion(t, h.store, 7, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()

	deployments := byDeployment(t, f.ofType(eventTypeDeployment))
	require.Len(t, deployments, 2)
	assert.Equal(t, map[string]any{
		"event_type":     "hardening_deployment_status",
		"date":           testAddedAt.Add(24 * time.Hour).Format(time.RFC3339),
		"cluster_id":     testCluster,
		"cluster_name":   "shop-cluster",
		"env":            "staging",
		"policy_id":      "hp-caps",
		"policy_version": float64(7),
		"control":        "capabilities",
		"namespace":      "shop",
		"deployment":     "a",
		"deployment_uid": "uid-a",
		"containers":     []any{"app"},
		"status":         "rolled_back",
		"reason":         "",
		"since":          rolledBackAt.Format(time.RFC3339),
	}, deployments["a"])
	assert.Equal(t, "removed", deployments["b"]["status"])
	assert.Equal(t, removedAt.Format(time.RFC3339), deployments["b"]["since"])
	assert.Equal(t, map[string]any{"rolled_back": float64(1), "removed": float64(1)}, f.ofType(eventTypeCluster)[0]["statuses"])
}

func TestTheHeartbeatRepeatsRestoredStatuses(t *testing.T) {
	h := newHarness(t, withExclusion(testDeployment("a"), ReasonRolledBack, rolledBackAt, "app"))
	f := withEvents(h)
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()
	f.events = nil
	h.reconcile()
	assert.Empty(t, f.ofType(eventTypeDeployment), "not before the hour")

	h.at(testAddedAt.Add(25 * time.Hour))
	h.reconcile()
	deployments := f.ofType(eventTypeDeployment)
	require.Len(t, deployments, 1)
	assert.Equal(t, "rolled_back", deployments[0]["status"])
	assert.Equal(t, rolledBackAt.Format(time.RFC3339), deployments[0]["since"])
	assert.Equal(t, testAddedAt.Add(25*time.Hour).Format(time.RFC3339), deployments[0]["date"])
}

func TestADeploymentWithALiveStatusAndAnExclusionIsReportedOnce(t *testing.T) {
	d := withExclusion(marked(testDeployment("web")), ReasonRemoved, removedAt, "sidecar")
	rs := replicaSet(d, d.Spec.Template, 2)
	h := newHarness(t, d, rs, hardenedPod(rs, corev1.ContainerStatus{}))
	f := withEvents(h)
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()

	deployments := f.ofType(eventTypeDeployment)
	require.Len(t, deployments, 1)
	assert.Equal(t, "applied", deployments[0]["status"])
	assert.Equal(t, map[string]any{"applied": float64(1)}, f.ofType(eventTypeCluster)[0]["statuses"])

	f.events = nil
	h.at(testAddedAt.Add(25 * time.Hour))
	h.reconcile()
	deployments = f.ofType(eventTypeDeployment)
	require.Len(t, deployments, 1)
	assert.Equal(t, "applied", deployments[0]["status"])
}

func TestARestoredStatusGoesOnceTheAnnotationNoLongerRecordsIt(t *testing.T) {
	h := newHarness(t, withExclusion(testDeployment("a"), ReasonRolledBack, rolledBackAt, "app"))
	f := withEvents(h)
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()
	require.Equal(t, "rolled_back", h.c.status[statusKey{"hp-caps", "shop/a"}])

	a := h.get("a")
	a.Annotations = nil
	_, err := h.client.AppsV1().Deployments("shop").Update(context.Background(), a, metav1.UpdateOptions{})
	require.NoError(t, err)
	f.events = nil
	h.at(testAddedAt.Add(25 * time.Hour))
	h.reconcile()

	assert.NotContains(t, h.c.status, statusKey{"hp-caps", "shop/a"})
	assert.Empty(t, f.ofType(eventTypeDeployment))
}

func TestANewLeadersFirstPassSendsEachStatusOnce(t *testing.T) {
	web := marked(testDeployment("web"))
	rs := replicaSet(web, web.Spec.Template, 2)
	noProbe := testDeployment("no-probe")
	noProbe.Spec.Template.Spec.Containers[0].ReadinessProbe = nil
	h := newHarness(t, web, rs, hardenedPod(rs, corev1.ContainerStatus{}), noProbe,
		withExclusion(testDeployment("a"), ReasonRolledBack, rolledBackAt, "app"))
	f := withEvents(h)
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()

	deployments := byDeployment(t, f.ofType(eventTypeDeployment))
	assert.Equal(t, "applied", deployments["web"]["status"])
	assert.Equal(t, "rejected", deployments["no-probe"]["status"])
	assert.Equal(t, "rolled_back", deployments["a"]["status"])
	assert.Len(t, deployments, 3)
	assert.Len(t, f.ofType(eventTypeCluster), 1)
}

func TestRefusedEventsAreSentAgainOnTheNextPass(t *testing.T) {
	d := testDeployment("web")
	d.Spec.Template.Spec.Containers[0].ReadinessProbe = nil
	h := newHarness(t, d)
	f := withEvents(h)
	f.refuse = true
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()
	require.Empty(t, f.events)

	f.refuse = false
	h.reconcile()
	assert.Len(t, f.ofType(eventTypeCluster), 1)
	assert.Len(t, f.ofType(eventTypeDeployment), 1)

	f.events = nil
	h.reconcile()
	assert.Empty(t, f.events, "nothing is left to send again")
}

func TestARemovalCarriesTheContainersItRemoved(t *testing.T) {
	d := testDeployment("web")
	h := newHarness(t, d, replicaSet(d, d.Spec.Template, 1), replicaSet(d, marked(testDeployment("web")).Spec.Template, 2), replicaSet(d, d.Spec.Template, 3))
	f := withEvents(h)
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()

	deployments := f.ofType(eventTypeDeployment)
	require.Len(t, deployments, 1)
	assert.Equal(t, "removed", deployments[0]["status"])
	assert.Equal(t, []any{"app"}, deployments[0]["containers"])
}

func TestNothingIsLeftToHardenWhenEveryContainerIsExcluded(t *testing.T) {
	h := newHarness(t, withExclusion(testDeployment("a"), ReasonRolledBack, rolledBackAt, "app"), testDeployment("b"))
	h.c.syncWait = time.Hour
	f := withEvents(h)
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()

	clusters := f.ofType(eventTypeCluster)
	require.Len(t, clusters, 1)
	assert.Equal(t, float64(1), clusters[0]["left_to_harden"], "only b")
	assert.Equal(t, map[string]any{"rolled_back": float64(1)}, clusters[0]["statuses"])
}

func TestAStoppedPolicyIsNoLongerPaused(t *testing.T) {
	d := marked(testDeployment("web"))
	rs := replicaSet(d, d.Spec.Template, 2)
	h := newHarness(t, d, testDeployment("next"), rs, hardenedPod(rs, restartedAt(testAddedAt.Add(time.Hour))))
	f := withEvents(h)
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()
	require.Equal(t, true, f.ofType(eventTypeCluster)[0]["paused"])

	f.events = nil
	setRCVersion(t, h.store, 2, testPolicy(StateStopped, testAddedAt), testExceptions(""))
	h.reconcile()
	clusters := f.ofType(eventTypeCluster)
	require.Len(t, clusters, 1)
	assert.Equal(t, "stopped", clusters[0]["state"])
	assert.Equal(t, false, clusters[0]["paused"])
}

func TestReportsTheVersionThePassReconciled(t *testing.T) {
	h := newHarness(t, testDeployment("a"))
	f := withEvents(h)
	setRCVersion(t, h.store, 1, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.client.PrependReactor("patch", "deployments", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if len(a.(k8stesting.PatchActionImpl).PatchOptions.DryRun) == 0 {
			setRCVersion(t, h.store, 2, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
		}
		return false, nil, nil
	})
	h.reconcile()
	require.Equal(t, []string{"app"}, h.marks("a")["hp-caps"], "the policy at version 2 arrived during the pass")
	assert.Equal(t, float64(1), f.ofType(eventTypeCluster)[0]["policy_version"])

	f.events = nil
	h.reconcile()
	clusters := f.ofType(eventTypeCluster)
	require.Len(t, clusters, 1)
	assert.Equal(t, float64(2), clusters[0]["policy_version"])
}

func TestARecreatedDeploymentGetsItsOwnStatus(t *testing.T) {
	d := testDeployment("web")
	d.Spec.Template.Spec.Containers[0].ReadinessProbe = nil
	h := newHarness(t, d)
	f := withEvents(h)
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()

	require.NoError(t, h.client.AppsV1().Deployments("shop").Delete(context.Background(), "web", metav1.DeleteOptions{}))
	recreated := d.DeepCopy()
	recreated.UID = "uid-web-2"
	_, err := h.client.AppsV1().Deployments("shop").Create(context.Background(), recreated, metav1.CreateOptions{})
	require.NoError(t, err)
	f.events = nil
	h.reconcile()

	deployments := f.ofType(eventTypeDeployment)
	require.Len(t, deployments, 1)
	assert.Equal(t, "uid-web-2", deployments[0]["deployment_uid"])
	assert.Equal(t, "rejected", deployments[0]["status"])
}

func TestALeaderThatLeadsAgainReportsAsANewLeader(t *testing.T) {
	d := testDeployment("web")
	d.Spec.Template.Spec.Containers[0].ReadinessProbe = nil
	h := newHarness(t, d)
	f := withEvents(h)
	leading := true
	h.c.leadership = func() (bool, uint64) { return leading, 0 }
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()

	require.NotEmpty(t, h.c.pacing)
	require.NotEmpty(t, h.c.firstSeen)
	leading = false
	h.reconcile()
	assert.Empty(t, h.c.pacing)
	assert.Empty(t, h.c.firstSeen)
	assert.Empty(t, h.c.events.completed)
	leading = true
	f.events = nil
	h.at(testAddedAt.Add(24*time.Hour + 20*time.Minute))
	h.reconcile()

	assert.Len(t, f.ofType(eventTypeDeployment), 1)
	assert.Len(t, f.ofType(eventTypeCluster), 1)
}

func TestARefusedPolicyReportsWhyAndKeepsItsCounts(t *testing.T) {
	d := marked(testDeployment("web"))
	rs := replicaSet(d, d.Spec.Template, 2)
	h := newHarness(t, d, testDeployment("next"), rs, hardenedPod(rs, corev1.ContainerStatus{}))
	f := withEvents(h)
	refused := strings.Replace(string(testPolicy(StateEnforce, testAddedAt)), `"min_exceptions_generation": 1`, `"min_exceptions_generation": 1, "requires": ["future"]`, 1)
	setRCVersion(t, h.store, 1, []byte(refused), testExceptions(""))
	h.reconcile()

	assert.Empty(t, h.marks("next"), "a refused policy marks no new Deployment")
	clusters := f.ofType(eventTypeCluster)
	require.Len(t, clusters, 1)
	assert.Contains(t, clusters[0]["refused"], "future")
	assert.Equal(t, map[string]any{"applied": float64(1)}, clusters[0]["statuses"])
	assert.Equal(t, float64(1), clusters[0]["left_to_harden"])
}

func TestAClusterEventWaitsForACompletePassOverItsVersion(t *testing.T) {
	d := marked(testDeployment("web"))
	rs := replicaSet(d, d.Spec.Template, 2)
	h := newHarness(t, d, rs, hardenedPod(rs, corev1.ContainerStatus{}))
	f := withEvents(h)
	setRCVersion(t, h.store, 1, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()

	failPatches := true
	h.client.PrependReactor("patch", "deployments", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if failPatches && len(a.(k8stesting.PatchActionImpl).PatchOptions.DryRun) == 0 {
			return true, nil, errors.New("the API server is unavailable")
		}
		return false, nil, nil
	})
	f.events = nil
	setRCVersion(t, h.store, 2, testPolicy(StateEnforce, testAddedAt),
		testExceptions(`"workloads": [{"kind": "Deployment", "namespace": "shop", "name": "web", "reason": "user"}]`))
	h.reconcile()
	assert.Empty(t, f.ofType(eventTypeCluster), "the pass over version 2 failed")

	h.at(testAddedAt.Add(25 * time.Hour))
	h.reconcile()
	clusters := f.ofType(eventTypeCluster)
	require.Len(t, clusters, 1, "the hourly event goes out all the same")
	assert.Equal(t, float64(1), clusters[0]["policy_version"], "with the version its last complete pass reconciled")
	assert.Equal(t, testAddedAt.Add(24*time.Hour), dateOf(t, clusters[0]), "with the date of that complete pass")

	failPatches = false
	f.events = nil
	h.reconcile()
	clusters = f.ofType(eventTypeCluster)
	require.Len(t, clusters, 1)
	assert.Equal(t, float64(2), clusters[0]["policy_version"])
	assert.Equal(t, map[string]any{"exempted": float64(1)}, clusters[0]["statuses"])
}

func TestADryRunRefusalCarriesItsContainersAndLeavesNothingToHarden(t *testing.T) {
	h := newHarness(t, testDeployment("web"))
	h.client.PrependReactor("patch", "deployments", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if len(a.(k8stesting.PatchActionImpl).PatchOptions.DryRun) > 0 {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Group: "apps", Resource: "deployments"}, "web", errors.New("denied by policy"))
		}
		return false, nil, nil
	})
	f := withEvents(h)
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()

	deployments := f.ofType(eventTypeDeployment)
	require.Len(t, deployments, 1)
	assert.Equal(t, "rejected", deployments[0]["status"])
	assert.Equal(t, []any{"app"}, deployments[0]["containers"])
	clusters := f.ofType(eventTypeCluster)
	require.Len(t, clusters, 1)
	assert.Equal(t, float64(0), clusters[0]["left_to_harden"])
	assert.Equal(t, map[string]any{"rejected": float64(1)}, clusters[0]["statuses"])
}

func TestAPolicyThatListsTheClusterAgainReportsItsRejections(t *testing.T) {
	d := testDeployment("web")
	d.Spec.Template.Spec.Containers[0].ReadinessProbe = nil
	h := newHarness(t, d)
	f := withEvents(h)
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()
	require.Contains(t, h.c.status[statusKey{"hp-caps", "shop/web"}], "rejected")

	elsewhere := strings.Replace(string(testPolicy(StateEnforce, testAddedAt)), testCluster, "elsewhere", 1)
	setRC(t, h.store, []byte(elsewhere), testExceptions(""))
	h.reconcile()
	require.NotContains(t, h.c.status, statusKey{"hp-caps", "shop/web"})

	f.events = nil
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()
	deployments := f.ofType(eventTypeDeployment)
	require.Len(t, deployments, 1)
	assert.Equal(t, "rejected", deployments[0]["status"])
}

func TestReadinessIsNotSentOnceLeadershipMoved(t *testing.T) {
	h := newHarness(t)
	leading := true
	h.c.leadership = func() (bool, uint64) { return leading, 0 }
	h.client.PrependReactor("create", "selfsubjectaccessreviews", func(k8stesting.Action) (bool, runtime.Object, error) {
		leading = false
		return false, nil, nil
	})
	f := withEvents(h)
	last := h.c.readinessTick(context.Background(), time.Time{})

	assert.Empty(t, f.events)
	assert.True(t, last.IsZero())
}

func TestAnotherPolicysMarkLeavesThisPolicysWorkCounted(t *testing.T) {
	h := newHarness(t, testDeployment("web"))
	f := withEvents(h)
	priv := strings.NewReplacer(`"hp-caps"`, `"hp-priv"`, `"capabilities"`, `"no_privilege_escalation"`)
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""),
		[]byte(priv.Replace(string(testPolicy(StateEnforce, testAddedAt)))), []byte(priv.Replace(string(testExceptions("")))))
	h.reconcile()
	require.Equal(t, []string{"app"}, h.marks("web")["hp-caps"], "hp-caps marked web first")

	for _, e := range f.ofType(eventTypeCluster) {
		if e["policy_id"] == "hp-priv" {
			assert.Equal(t, float64(1), e["left_to_harden"], "web is left for hp-priv")
			return
		}
	}
	t.Fatal("no cluster event for hp-priv")
}

func TestAPolicyThatArrivesLaterCountsTheExclusionsAtOnce(t *testing.T) {
	h := newHarness(t, withExclusion(testDeployment("a"), ReasonRolledBack, rolledBackAt, "app"))
	f := withEvents(h)
	h.reconcile()
	require.Empty(t, f.events, "no policy yet")

	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()
	clusters := f.ofType(eventTypeCluster)
	require.Len(t, clusters, 1)
	assert.Equal(t, map[string]any{"rolled_back": float64(1)}, clusters[0]["statuses"])
	assert.Len(t, f.ofType(eventTypeDeployment), 1)
}

// byStatus maps each status to the only event that carries it.
func byStatus(t *testing.T, events []map[string]any) map[string]map[string]any {
	out := map[string]map[string]any{}
	for _, e := range events {
		status := e["status"].(string)
		require.NotContains(t, out, status)
		out[status] = e
	}
	return out
}

func dateOf(t *testing.T, e map[string]any) time.Time {
	date, err := time.Parse(time.RFC3339Nano, e["date"].(string))
	require.NoError(t, err)
	return date
}

func TestEachExclusionIsReportedButTheDeploymentCountedOnce(t *testing.T) {
	d := withExclusion(testDeployment("web"), ReasonRolledBack, rolledBackAt, "app")
	d = withExclusion(d, ReasonRemoved, removedAt, "sidecar")
	h := newHarness(t, d)
	f := withEvents(h)
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()

	deployments := byStatus(t, f.ofType(eventTypeDeployment))
	require.Len(t, deployments, 2)
	assert.Equal(t, []any{rolledBackAt.Format(time.RFC3339), []any{"app"}},
		[]any{deployments["rolled_back"]["since"], deployments["rolled_back"]["containers"]})
	assert.Equal(t, []any{removedAt.Format(time.RFC3339), []any{"sidecar"}},
		[]any{deployments["removed"]["since"], deployments["removed"]["containers"]})
	assert.GreaterOrEqual(t, dateOf(t, deployments["removed"]).Sub(dateOf(t, deployments["rolled_back"])), time.Millisecond,
		"the status is the latest event, at Event Platform's millisecond precision")
	assert.Equal(t, map[string]any{"removed": float64(1)}, f.ofType(eventTypeCluster)[0]["statuses"])

	f.events = nil
	h.at(testAddedAt.Add(25 * time.Hour))
	h.reconcile()
	assert.Len(t, f.ofType(eventTypeDeployment), 2, "an hour later")
}

func TestPartlyRefusedEventsAreSentAgainOnceAfterTheClusterEvents(t *testing.T) {
	d := withExclusion(testDeployment("web"), ReasonRolledBack, rolledBackAt, "app")
	d = withExclusion(d, ReasonRemoved, removedAt, "sidecar")
	h := newHarness(t, d)
	f := withEvents(h)
	f.limited, f.budget = true, 2
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()

	require.Len(t, f.events, 2)
	assert.Equal(t, eventTypeCluster, f.events[0]["event_type"], "cluster events go first")
	assert.Equal(t, "removed", f.events[1]["status"], "then the status")

	f.events, f.limited = nil, false
	h.reconcile()
	require.Len(t, f.events, 1, "only the refused event")
	assert.Equal(t, "rolled_back", f.events[0]["status"])
}

func TestARetriedExclusionKeepsItsDateBeforeTheStatus(t *testing.T) {
	d := withExclusion(testDeployment("web"), ReasonRolledBack, rolledBackAt, "app")
	d = withExclusion(d, ReasonRemoved, removedAt, "sidecar")
	h := newHarness(t, d)
	f := withEvents(h)
	f.refuseStatus = ReasonRolledBack
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()
	removed := f.ofType(eventTypeDeployment)
	require.Len(t, removed, 1)

	f.events, f.refuseStatus = nil, ""
	h.at(testAddedAt.Add(24*time.Hour + time.Minute))
	h.reconcile()
	retried := f.ofType(eventTypeDeployment)
	require.Len(t, retried, 1, "only the refused Exclusion")
	assert.Equal(t, "rolled_back", retried[0]["status"])
	assert.GreaterOrEqual(t, dateOf(t, removed[0]).Sub(dateOf(t, retried[0])), time.Millisecond, "the status stays the latest event")
}

func TestANewlyEligibleContainerIsLeftToHarden(t *testing.T) {
	d := testDeployment("web")
	d.Spec.Template.Spec.Containers = append(d.Spec.Template.Spec.Containers,
		corev1.Container{Name: "sidecar", Image: "sidecar:1", ReadinessProbe: &corev1.Probe{}})
	d = withExclusion(d, ReasonRolledBack, rolledBackAt, "app")
	h := newHarness(t, d)
	h.c.syncWait = time.Hour
	f := withEvents(h)
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.c.snapshotPolicies()
	h.c.reportContainers("hp-caps", d, []string{"app"}, "rolled_back", "the rollout stalled")
	h.reconcile()

	clusters := f.ofType(eventTypeCluster)
	require.Len(t, clusters, 1)
	assert.Equal(t, float64(1), clusters[0]["left_to_harden"], "sidecar is left, though app was rolled back")
}

func TestRestoredStatusesFollowThePolicyVersion(t *testing.T) {
	h := newHarness(t, withExclusion(testDeployment("a"), ReasonRolledBack, rolledBackAt, "app"))
	f := withEvents(h)
	setRCVersion(t, h.store, 7, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()

	setRCVersion(t, h.store, 8, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	f.events = nil
	h.at(testAddedAt.Add(25 * time.Hour))
	h.reconcile()
	deployments := f.ofType(eventTypeDeployment)
	require.Len(t, deployments, 1)
	assert.Equal(t, float64(8), deployments[0]["policy_version"])
	assert.Equal(t, rolledBackAt.Format(time.RFC3339), deployments[0]["since"])
}

func TestAnUnchangedStatusFollowsThePolicyVersionAndItsContainers(t *testing.T) {
	d := marked(testDeployment("web"))
	rs := replicaSet(d, d.Spec.Template, 2)
	h := newHarness(t, d, rs, hardenedPod(rs, corev1.ContainerStatus{}))
	f := withEvents(h)
	setRCVersion(t, h.store, 1, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()
	setRCVersion(t, h.store, 2, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()

	f.events = nil
	h.at(testAddedAt.Add(25 * time.Hour))
	h.reconcile()
	deployments := f.ofType(eventTypeDeployment)
	require.Len(t, deployments, 1)
	assert.Equal(t, "applied", deployments[0]["status"])
	assert.Equal(t, float64(2), deployments[0]["policy_version"])

	f.events = nil
	h.c.reportContainers("hp-caps", d, []string{"app", "sidecar"}, "applied", "")
	deployments = f.ofType(eventTypeDeployment)
	require.Len(t, deployments, 1, "the containers changed")
	assert.Equal(t, []any{"app", "sidecar"}, deployments[0]["containers"])
}

func TestARecreatedDeploymentIsNotHiddenByItsPredecessorsRollback(t *testing.T) {
	old := testDeployment("web")
	h := newHarness(t, old)
	h.c.syncWait = time.Hour
	f := withEvents(h)
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.c.snapshotPolicies()
	h.c.reportContainers("hp-caps", old, []string{"app"}, "rolled_back", "the rollout stalled")

	require.NoError(t, h.client.AppsV1().Deployments("shop").Delete(context.Background(), "web", metav1.DeleteOptions{}))
	recreated := testDeployment("web")
	recreated.UID = "uid-web-2"
	_, err := h.client.AppsV1().Deployments("shop").Create(context.Background(), recreated, metav1.CreateOptions{})
	require.NoError(t, err)
	h.reconcile()

	clusters := f.ofType(eventTypeCluster)
	require.Len(t, clusters, 1)
	assert.Equal(t, float64(1), clusters[0]["left_to_harden"])
}

func TestReadinessReportsAnInconclusiveReviewAsAnError(t *testing.T) {
	h := newHarness(t)
	h.client.PrependReactor("create", "selfsubjectaccessreviews", func(a k8stesting.Action) (bool, runtime.Object, error) {
		review := a.(k8stesting.CreateAction).GetObject().(*authorizationv1.SelfSubjectAccessReview)
		if attrs := review.Spec.ResourceAttributes; attrs.Verb == "watch" && attrs.Resource == "pods" {
			review.Status.EvaluationError = "the webhook authorizer is unavailable"
		} else {
			review.Status.Allowed = true
		}
		return true, review, nil
	})
	f := withEvents(h)
	h.c.readinessTick(context.Background(), time.Time{})

	readiness := f.ofType(eventTypeReadiness)
	require.Len(t, readiness, 1)
	permissions := readiness[0]["permissions"].([]any)
	assert.Equal(t, map[string]any{"group": "", "resource": "pods", "verb": "watch", "allowed": false, "error": "the webhook authorizer is unavailable"},
		permissions[len(permissions)-1])
}

func TestUppercaseClusterUUIDMatchesPolicyAndStops(t *testing.T) {
	h := newHarness(t)
	h.store = NewStore(strings.ToUpper(testCluster))
	h.c.store = h.store
	f := withEvents(h)
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt),
		testExceptions(`"emergency_stops": [{"clusters": ["`+testCluster+`"]}]`))
	exc, ok := h.store.Exceptions(ControlCapabilities, 1)
	require.True(t, ok)
	assert.True(t, exc.Stops(h.store.ClusterID(), "shop", "web", "app", "web:1"))

	h.reconcile()
	clusters := f.ofType(eventTypeCluster)
	require.Len(t, clusters, 1)
	assert.Equal(t, testCluster, clusters[0]["cluster_id"])
}

func TestClusterStatusChangesWithExceptionsGenerationAndRefusal(t *testing.T) {
	h := newHarness(t)
	f := withEvents(h)
	policy := testPolicy(StateEnforce, testAddedAt)
	load := func(exceptions []byte) {
		f.events = nil
		setRCVersion(t, h.store, 1, policy, exceptions)
		h.reconcile()
	}
	load(testExceptions(""))
	generationTwo := func(fields string) []byte {
		return []byte(strings.Replace(string(testExceptions(fields)), `"generation": 1`, `"generation": 2`, 1))
	}
	load(generationTwo(""))
	clusters := f.ofType(eventTypeCluster)
	require.Len(t, clusters, 1)
	assert.Equal(t, float64(2), clusters[0]["exceptions_generation"])

	load(generationTwo(`"requires": ["future"]`))
	clusters = f.ofType(eventTypeCluster)
	require.Len(t, clusters, 1)
	assert.Contains(t, clusters[0]["refused"], "future")

	load(generationTwo(""))
	clusters = f.ofType(eventTypeCluster)
	require.Len(t, clusters, 1)
	assert.Empty(t, clusters[0]["refused"])
}

func TestHourlyRetryKeepsOriginalDeploymentPayload(t *testing.T) {
	d := withExclusion(testDeployment("web"), ReasonRolledBack, rolledBackAt, "app")
	h := newHarness(t, d)
	f := withEvents(h)
	f.refuseStatus = ReasonRolledBack
	setRCVersion(t, h.store, 1, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()

	f.events, f.refuseStatus = nil, ""
	setRCVersion(t, h.store, 2, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.at(testAddedAt.Add(25 * time.Hour))
	h.reconcile()

	events := f.ofType(eventTypeDeployment)
	require.Len(t, events, 1)
	assert.Equal(t, float64(1), events[0]["policy_version"])
	assert.Equal(t, testAddedAt.Add(24*time.Hour), dateOf(t, events[0]))
}

func TestReplacingContainersKeepsTheQueuedSnapshotImmutable(t *testing.T) {
	d := testDeployment("web")
	h := newHarness(t, d)
	f := withEvents(h)
	f.refuse = true
	setRCVersion(t, h.store, 1, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.c.snapshotPolicies()
	h.c.reportContainers("hp-caps", d, []string{"app"}, "applied", "")
	k := statusKey{"hp-caps", "shop/web"}
	require.Len(t, h.c.events.unsent[k], 1)
	queued := h.c.events.unsent[k][0]

	h.at(testAddedAt.Add(25 * time.Hour))
	h.c.reportContainers("hp-caps", d, []string{"sidecar"}, "applied", "")
	require.Len(t, h.c.events.unsent[k], 1)
	assert.Equal(t, []string{"app"}, queued.Containers)
	assert.Equal(t, testAddedAt.Add(24*time.Hour), queued.Date)
	assert.Equal(t, []string{"sidecar"}, h.c.events.unsent[k][0].Containers)
}
