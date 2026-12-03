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
	k8stesting "k8s.io/client-go/testing"
)

// markRemoved returns d, with a history in which the policy marked it before
// a rollback to a template without the mark. kubectl rollout undo also
// restores the annotations of that template's ReplicaSet, so d records no
// change for the policy.
func markRemoved(d *appsv1.Deployment) []runtime.Object {
	return []runtime.Object{d, replicaSet(d, d.Spec.Template, 1), replicaSet(d, marked(testDeployment(d.Name)).Spec.Template, 2), replicaSet(d, d.Spec.Template, 3)}
}

func (h *harness) replicaSetLists() int {
	n := 0
	for _, a := range h.client.Actions() {
		if a.Matches("list", "replicasets") {
			n++
		}
	}
	return n
}

func TestRecordsARemovalWhateverHoldsMarkingBack(t *testing.T) {
	revert := fmt.Sprintf(`[{"policy":"hp-caps","reason":"rolled_back","at":%q}]`, testAddedAt.Add(time.Hour).Format(time.RFC3339))
	reverted := func(name string) *appsv1.Deployment {
		d := testDeployment(name)
		d.Annotations = map[string]string{ExcludedAnnotation: revert}
		return d
	}
	for name, tc := range map[string]struct {
		objs []runtime.Object
		rc   [][]byte
	}{
		"a paused cluster":         {[]runtime.Object{reverted("a"), reverted("b")}, [][]byte{testPolicy(StateEnforce, testAddedAt), testExceptions("")}},
		"a refused policy":         {nil, [][]byte{withFields(testPolicy(StateEnforce, testAddedAt), `"requires": ["future"]`), testExceptions("")}},
		"no exceptions generation": {nil, [][]byte{testPolicy(StateEnforce, testAddedAt)}},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, append(markRemoved(testDeployment("web")), tc.objs...)...)
			applyRC(h.store, tc.rc...)
			h.reconcile()

			require.Len(t, h.exclusions("web"), 1)
			assert.Equal(t, Exclusion{Policy: "hp-caps", Containers: []string{"app"}, Reason: ReasonRemoved, At: h.c.now()}, h.exclusions("web")[0])
			assert.Contains(t, h.c.status[statusKey{"hp-caps", "shop/web"}], "removed")
			assert.NotContains(t, h.get("web").Annotations, ChangedAnnotation, "recording a removal changes no template")
			assert.Empty(t, h.c.pacing["hp-caps"].changed, "so it does not count toward the hourly cap")
		})
	}
}

func TestRecordingARemovalChangesNoTemplate(t *testing.T) {
	d := testDeployment("web")
	d.Spec.Template.Labels[EnabledLabel] = "true" // a hand edit removed the mark only
	h := newHarness(t, markRemoved(d)...)
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt))
	h.reconcile()

	require.Len(t, h.exclusions("web"), 1)
	assert.Equal(t, "true", h.get("web").Spec.Template.Labels[EnabledLabel])
	for _, patch := range h.patches("web") {
		assert.NotContains(t, patch, `"spec"`)
	}
}

func TestReusesRemovalHistoryWhenMarkingANewContainer(t *testing.T) {
	d := testDeployment("web")
	d.Annotations = map[string]string{ExcludedAnnotation: fmt.Sprintf(`[{"policy":"hp-caps","containers":["app"],"reason":"rolled_back","at":%q}]`, testAddedAt.Add(time.Hour).Format(time.RFC3339))}
	d.Spec.Template.Spec.Containers = append(d.Spec.Template.Spec.Containers, corev1.Container{Name: "sidecar", Image: "sidecar:1", ReadinessProbe: &corev1.Probe{}})
	h := newHarness(t, markRemoved(d)...)
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()

	assert.Equal(t, 1, h.replicaSetLists(), "eligibility reuses the history read by the removal watch")
	assert.Len(t, h.exclusions("web"), 1)
	assert.Equal(t, []string{"sidecar"}, h.marks("web")["hp-caps"], "the team added sidecar since")
}

func TestReadsAFewHistoriesAPass(t *testing.T) {
	for name, failing := range map[string]bool{"": false, "while the API server fails": true} {
		t.Run(name, func(t *testing.T) {
			names, objs := testDeployments(removalChecksPerPass + 5)
			h := newHarness(t, objs...)
			if failing {
				h.client.PrependReactor("list", "replicasets", func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, apierrors.NewServiceUnavailable("overloaded")
				})
			}
			setRC(t, h.store, testPolicy(StateEnforce, testAddedAt))
			h.reconcile()
			assert.Equal(t, removalChecksPerPass, h.replicaSetLists())
			if failing {
				return
			}
			h.reconcile()
			assert.Equal(t, len(names), h.replicaSetLists())
			h.reconcile()
			assert.Equal(t, len(names), h.replicaSetLists(), "each history once per generation")
		})
	}
}

func TestEachDeploymentGetsItsTurn(t *testing.T) {
	for name, refuse := range map[string]func(h *harness){
		"while the API server refuses the others": func(h *harness) {
			h.client.PrependReactor("patch", "deployments", func(a k8stesting.Action) (bool, runtime.Object, error) {
				if patch := a.(k8stesting.PatchActionImpl); patch.Name != "web" && strings.Contains(string(patch.Patch), ExcludedAnnotation) {
					return true, nil, apierrors.NewForbidden(appsv1.Resource("deployments"), patch.Name, nil)
				}
				return false, nil, nil
			})
		},
		"while the others keep changing": nil,
	} {
		t.Run(name, func(t *testing.T) {
			var names []string
			var objs []runtime.Object
			for i := range removalChecksPerPass {
				d := testDeployment(fmt.Sprintf("d%02d", i))
				names = append(names, d.Name)
				if refuse != nil {
					objs = append(objs, markRemoved(d)...)
				} else {
					objs = append(objs, d)
				}
			}
			h := newHarness(t, append(objs, markRemoved(testDeployment("web"))...)...)
			if refuse != nil {
				refuse(h)
			}
			setRC(t, h.store, testPolicy(StateEnforce, testAddedAt))
			for range 2 {
				h.reconcile()
				if refuse == nil {
					for _, name := range names {
						d := h.get(name)
						d.Generation++
						_, err := h.client.AppsV1().Deployments("shop").Update(context.Background(), d, metav1.UpdateOptions{})
						require.NoError(t, err)
					}
				}
			}
			assert.Len(t, h.exclusions("web"), 1)
		})
	}
}

func TestMarkingWritesNoRemoval(t *testing.T) {
	var objs []runtime.Object
	var workloads []string
	for i := range removalChecksPerPass {
		name := fmt.Sprintf("d%02d", i)
		objs = append(objs, testDeployment(name))
		workloads = append(workloads, fmt.Sprintf(`{"kind": "Deployment", "namespace": "shop", "name": %q, "reason": "user"}`, name))
	}
	h := newHarness(t, append(objs, markRemoved(testDeployment("web"))...)...)
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(`"workloads": [`+strings.Join(workloads, ", ")+`]`))
	h.reconcile()
	assert.Empty(t, h.patches("web"), "the exempt Deployments took this pass's reads, and marking waits for web's")

	h.reconcile()
	assert.Len(t, h.exclusions("web"), 1)
}

func TestARemovalItCannotRecordHoldsBackNoOther(t *testing.T) {
	objs := append(markRemoved(testDeployment("a")), markRemoved(testDeployment("web"))...)
	h := newHarness(t, objs...)
	h.client.PrependReactor("patch", "deployments", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if patch := a.(k8stesting.PatchActionImpl); patch.Name == "a" && strings.Contains(string(patch.Patch), ExcludedAnnotation) {
			return true, nil, apierrors.NewForbidden(appsv1.Resource("deployments"), "a", nil)
		}
		return false, nil, nil
	})
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt))
	h.reconcile()
	assert.Empty(t, h.exclusions("a"))
	assert.Len(t, h.exclusions("web"), 1)
}

func TestARemovalItCannotRecordHoldsBackNoCandidate(t *testing.T) {
	h := newHarness(t, append(markRemoved(testDeployment("a")), testDeployment("b"))...)
	h.client.PrependReactor("patch", "deployments", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if patch := a.(k8stesting.PatchActionImpl); patch.Name == "a" && strings.Contains(string(patch.Patch), ExcludedAnnotation) {
			return true, nil, apierrors.NewForbidden(appsv1.Resource("deployments"), "a", nil)
		}
		return false, nil, nil
	})
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()
	assert.Empty(t, h.exclusions("a"))
	assert.Equal(t, []string{"app"}, h.marks("b")["hp-caps"])
}

func TestTheLeadersOwnUnmarkIsNoRemoval(t *testing.T) {
	d := testDeployment("web")
	unmarked := testDeployment("web")
	unmarked.Spec.Template.Annotations = map[string]string{PoliciesAnnotation: `{"hp-caps":[]}`}
	h := newHarness(t, d, replicaSet(d, marked(testDeployment("web")).Spec.Template, 1), replicaSet(d, unmarked.Spec.Template, 2), replicaSet(d, d.Spec.Template, 3))
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(`"workloads": [{"kind": "Deployment", "namespace": "shop", "name": "web", "reason": "user"}]`))
	h.reconcile()
	assert.Empty(t, h.exclusions("web"), "an exception unmarked web, and a release then dropped the empty entry")
}

func TestAnErrorAboutOneDeploymentHoldsBackNoWatch(t *testing.T) {
	stopped := marked(testDeployment("a"))
	h := newHarness(t, append(markRemoved(testDeployment("web")), stopped)...)
	h.client.PrependReactor("patch", "deployments", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if a.(k8stesting.PatchActionImpl).Name == "a" {
			return true, nil, apierrors.NewForbidden(appsv1.Resource("deployments"), "a", nil)
		}
		return false, nil, nil
	})
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(`"emergency_stops": [{"workloads": [{"kind": "Deployment", "namespace": "shop", "name": "a", "reason": "incident"}]}]`))
	h.reconcile()
	assert.Equal(t, []string{"app"}, h.marks("a")["hp-caps"], "the stop could not be written")
	assert.Len(t, h.exclusions("web"), 1, "web comes after a")
}

func TestClearingOptOutAndExclusionsAllowsMarkingWithOldReplicaSet(t *testing.T) {
	d := marked(testDeployment("web"))
	d.Annotations = map[string]string{OptOutAnnotation: "true"}
	old := replicaSet(d, d.Spec.Template, 1)
	h := newHarness(t, d, old)
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()
	require.Empty(t, h.marks("web"))
	require.Len(t, h.exclusions("web"), 1)

	d = h.get("web")
	delete(d.Annotations, OptOutAnnotation)
	delete(d.Annotations, ExcludedAnnotation)
	d.Generation++
	d.Status.ObservedGeneration = d.Generation
	_, err := h.client.AppsV1().Deployments(d.Namespace).Update(context.Background(), d, metav1.UpdateOptions{})
	require.NoError(t, err)
	h.newLeader()
	h.reconcile()

	require.Equal(t, []string{"app"}, h.marks("web")["hp-caps"])
	require.Empty(t, h.exclusions("web"))
	assert.NotContains(t, h.get("web").Annotations, acknowledgedUnmarksAnnotation)
	_, err = h.client.AppsV1().ReplicaSets(old.Namespace).Get(context.Background(), old.Name, metav1.GetOptions{})
	require.NoError(t, err)

	d = h.get("web")
	delete(d.Spec.Template.Annotations, PoliciesAnnotation)
	d.Generation++
	_, err = h.client.AppsV1().Deployments(d.Namespace).Update(context.Background(), d, metav1.UpdateOptions{})
	require.NoError(t, err)
	h.reconcile()
	require.Len(t, h.exclusions("web"), 1, "a new customer unmark still records a removal")
	assert.Equal(t, []string{"app"}, h.exclusions("web")[0].Containers)
}

func TestRecordsOnlyTheRemovedContainerFromAPartialMark(t *testing.T) {
	d := marked(testDeployment("web"))
	d.Spec.Template.Spec.Containers = append(d.Spec.Template.Spec.Containers, corev1.Container{Name: "sidecar", Image: "sidecar:1", ReadinessProbe: &corev1.Probe{}})
	prior := d.Spec.Template.DeepCopy()
	prior.Annotations[PoliciesAnnotation] = `{"hp-caps":["app","sidecar"]}`
	h := newHarness(t, d, replicaSet(d, *prior, 1), replicaSet(d, d.Spec.Template, 2))
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()
	h.reconcile()

	require.Len(t, h.exclusions("web"), 1)
	assert.Equal(t, Exclusion{Policy: "hp-caps", Containers: []string{"sidecar"}, Reason: ReasonRemoved, At: h.c.now()}, h.exclusions("web")[0])
	assert.Equal(t, []string{"app"}, h.marks("web")["hp-caps"])
	for _, patch := range h.patches("web") {
		assert.NotContains(t, patch, `"spec"`)
	}
}
