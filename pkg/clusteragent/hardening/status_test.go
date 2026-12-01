// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver

package hardening

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"

	eventplatform "github.com/DataDog/datadog-agent/comp/forwarder/eventplatform/def"
	"github.com/DataDog/datadog-agent/pkg/logs/message"
	"github.com/DataDog/datadog-agent/pkg/remoteconfig/state"
	"github.com/DataDog/datadog-agent/pkg/version"
)

// fakeForwarder records the custom attributes of each workload hardening event.
type fakeForwarder struct {
	t      *testing.T
	events []map[string]any
}

func (f *fakeForwarder) SendEventPlatformEvent(m *message.Message, eventType string) error {
	require.Equal(f.t, eventplatform.EventTypeWorkloadHardening, eventType)
	var payload struct {
		Custom map[string]any `json:"custom"`
	}
	require.NoError(f.t, json.Unmarshal(m.GetContent(), &payload))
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
		"exceptions_generation": float64(1),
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
	assert.Len(t, f.ofType(eventTypeReadiness), 1)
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
	h.reconcile()

	readiness := f.ofType(eventTypeReadiness)
	require.Len(t, readiness, 1, "sent even when no policy lists the cluster")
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
}

func permissionAttrs(group, resource, verb string, allowed bool) map[string]any {
	return map[string]any{"group": group, "resource": resource, "verb": verb, "allowed": allowed}
}
