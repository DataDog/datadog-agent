// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package hardening

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// A mark copied from another cluster's manifest hardens the containers only
// for the policies this cluster enforces. The leader removes the mark of a
// policy that doesn't list this cluster, as it does for a stopped one, and
// leaves the mark of a policy it doesn't know.
func (s *hardeningSuite) TestACopiedMarkHardensOnlyWhereAPolicyIsActive() {
	s.waitHardened(copied, policyCaps)
	s.eventually(func(c *assert.CollectT) {
		d := s.get(c, copied)
		m := marks(d)
		require.Contains(c, m, policyElsewhere)
		require.Empty(c, m[policyElsewhere], "the leader kept the mark of a policy that doesn't list this cluster")
		require.Equal(c, []string{"main"}, m[policyUnknown], "the leader changed the mark of a policy it doesn't know")
		require.False(c, rolloutInProgress(d), "%s is still rolling out", copied)
		for _, pod := range s.pods(c, d) {
			require.Equal(c, appliedUnknown, applied(&pod)[policyUnknown+"/main"], "pod %s", pod.Name)
			require.False(c, hasControl(controlNoPE, pod.Spec.Containers[0].SecurityContext), "pod %s got %s, which doesn't list this cluster", pod.Name, policyElsewhere)
		}
	}, 4*time.Minute, "the copied mark was not handled as expected")
}

// Each replica's webhook sets the controls of the active policies, whichever
// replica the API server sends a pod to, and none for a policy that doesn't
// list this cluster or that it doesn't know: what it does to the first pods of
// a copied mark, before the leader removes the inactive one.
func (s *hardeningSuite) TestEachReplicaHardensThePodsItAdmits() {
	pod := s.markedPod(policyCaps, policyNonRoot, policyElsewhere, policyUnknown)
	replicas := s.clusterAgentPods(s.T())
	s.Require().Len(replicas, 2, "the suite runs two Cluster Agent replicas")
	for _, replica := range replicas {
		s.eventually(func(c *assert.CollectT) {
			a := s.admit(c, replica, pod)
			require.Equal(c, map[string]string{
				policyCaps + "/main":      appliedOK,
				policyNonRoot + "/main":   appliedOK,
				policyElsewhere + "/main": appliedInactive,
				policyUnknown + "/main":   appliedUnknown,
			}, a.results, "replica %s", replica)
			require.True(c, hasControl(controlCaps, a.securityContext), "replica %s: %+v", replica, a.securityContext)
			require.True(c, hasControl(controlNoRoot, a.securityContext), "replica %s: %+v", replica, a.securityContext)
			require.False(c, hasControl(controlNoPE, a.securityContext), "replica %s: %+v", replica, a.securityContext)
		}, time.Minute, replica+" did not harden the pod")
	}
}

// markedPod returns a pod whose template the leader marked with policies.
func (s *hardeningSuite) markedPod(policies ...string) *corev1.Pod {
	m := map[string][]string{}
	for _, p := range policies {
		m[p] = []string{"main"}
	}
	raw, err := json.Marshal(m)
	s.Require().NoError(err)
	return &corev1.Pod{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
		ObjectMeta: metav1.ObjectMeta{
			Name: "admitted", Namespace: s.namespace,
			Labels:      map[string]string{enabledLabel: "true"},
			Annotations: map[string]string{policiesAnnotation: string(raw)},
		},
		Spec: s.podSpec(workload{name: "admitted"}),
	}
}

// The webhook sets the controls on the containers the leader marked, never on
// those Datadog's other webhooks inject.
func (s *hardeningSuite) TestContainersDatadogInjectsAreLeftAlone() {
	d := s.waitHardened(injected, policyCaps, policyNonRoot)
	pods := s.pods(s.T(), d)
	s.Require().NotEmpty(pods)
	for _, pod := range pods {
		s.Require().NotEmpty(pod.Spec.InitContainers, "the library injection added no init container to %s", pod.Name)
		for _, ctr := range pod.Spec.InitContainers {
			for _, control := range []string{controlCaps, controlNoRoot} {
				s.Falsef(hasControl(control, ctr.SecurityContext), "init container %s of %s got %s: %+v", ctr.Name, pod.Name, control, ctr.SecurityContext)
			}
		}
		for key := range applied(&pod) {
			s.True(strings.HasSuffix(key, "/main"), "the webhook acted on %s", key)
		}
	}
}

// Every pod of a rollout runs with the controls.
func (s *hardeningSuite) TestEveryPodOfARolloutIsHardened() {
	s.waitHardened(manyReplicas, policyCaps, policyNonRoot)
}
