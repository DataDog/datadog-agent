// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package hardening

import (
	"fmt"
	"slices"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// pacedDeployments is how many Deployments the leader change test paces: a
// batch of 1, then of 2, then the hourly cap of 3 holds the last one.
const pacedDeployments = 4

// A new leader rebuilds the batch in flight and the hourly count from the
// Deployments' changed annotations: a leader change during a batch neither
// starts the next batch early nor resets the hourly cap.
func (s *hardeningSuite) TestALeaderChangeDuringABatch() {
	ns := s.namespace + "-leader"
	id := s.pacedPolicy(ns)
	s.createNamespace(ns)
	// Registered after the configs' restore, so it runs first: the shared
	// policies cover ns again only once its Deployments are gone.
	s.T().Cleanup(func() { s.deleteNamespaceAndWait(ns) })
	// The first Deployment alone, so the first batch is it, whichever
	// Deployment would finish its first rollout first.
	first := s.createPaced(ns, 0, heldOnceHardened)
	s.waitFirstBatch(ns, id, first)
	for i := 1; i < pacedDeployments; i++ {
		s.createPaced(ns, i, "")
	}
	oldLeader := s.waitLeaderChanges(id, 1)
	s.keepStatusLog(oldLeader)
	s.Require().NoError(s.client.CoreV1().Pods(s.dca.namespace).Delete(s.T().Context(), oldLeader, metav1.DeleteOptions{}))

	s.waitNewLeaderWaits(oldLeader, id)
	s.Equal([]string{first}, s.marked(s.T(), ns, id), "the new leader started a batch while the first one rolled out")
	s.release(ns, first)
	s.eventually(func(c *assert.CollectT) {
		require.Len(c, s.marked(c, ns, id), 3, "the leader did not mark the second batch")
		_, page := s.leader(c)
		st := page.policy(id).Leader
		require.Equal(c, 3, st.ChangesLastHour)
		require.Equal(c, "the hourly cap", st.NotMarking)
	}, 6*time.Minute, "the hourly cap did not hold the last Deployment")
}

// pacedPolicy adds a no_privilege_escalation policy of its own over ns only,
// so that no other test's changes count toward its cap, and returns its id,
// new at each attempt since a retry runs within the hour.
func (s *hardeningSuite) pacedPolicy(ns string) string {
	id := fmt.Sprintf("e2e-leader-change-%d", time.Now().Unix())
	s.updateConfigs(func(f *configsFile) {
		// A cluster has one policy per control: this one replaces policyElsewhere.
		f.policies = slices.DeleteFunc(f.policies, func(p *policySpec) bool { return p.control == controlNoPE })
		for _, p := range f.policies {
			p.namespaces = append(p.namespaces, ns)
		}
		f.policies = append(f.policies, &policySpec{
			id: id, control: controlNoPE,
			limits:     limits{FirstBatch: 1, HourlyCap: 3, PauseThreshold: 1000},
			namespaces: []string{s.namespace},
		})
	})
	return id
}

// createPaced creates the i-th Deployment of ns, running command, and returns its name.
func (s *hardeningSuite) createPaced(ns string, i int, command string) string {
	w := workload{name: fmt.Sprintf("paced-%d", i), command: command}
	_, err := s.client.AppsV1().Deployments(ns).Create(s.T().Context(), s.deployment(ns, w), metav1.CreateOptions{})
	s.Require().NoError(err)
	return w.name
}

// waitFirstBatch waits until the leader marked first, whose hardened pods its
// rollout holds.
func (s *hardeningSuite) waitFirstBatch(ns, id, first string) {
	s.eventually(func(c *assert.CollectT) {
		require.Equal(c, []string{first}, s.marked(c, ns, id), "the first batch is not marked yet")
		require.True(c, rolloutInProgress(s.getIn(c, ns, first)), "the rollout of %s has not started", first)
	}, 4*time.Minute, "the leader did not start the first batch")
}

// waitLeaderChanges waits until the leader published changes for policy in the
// last hour, and returns its pod.
func (s *hardeningSuite) waitLeaderChanges(policy string, changes int) string {
	var leader string
	s.eventually(func(c *assert.CollectT) {
		pod, page := s.leader(c)
		st := page.policy(policy)
		require.NotNil(c, st, "the leader has not loaded %s", policy)
		require.NotNil(c, st.Leader, "the leader has not passed over %s", policy)
		require.Equal(c, changes, st.Leader.ChangesLastHour)
		leader = pod
	}, 2*time.Minute, "the leader did not publish its changes")
	return leader
}

// waitNewLeaderWaits waits until another replica leads, completed a pass that
// rebuilt the batch in flight and the hourly count, and waits for that batch.
func (s *hardeningSuite) waitNewLeaderWaits(oldLeader, id string) {
	s.eventually(func(c *assert.CollectT) {
		pod, page := s.leader(c)
		require.NotEqual(c, oldLeader, pod, "the old leader still leads")
		st := page.policy(id)
		require.NotNil(c, st, "the new leader has not loaded %s", id)
		require.NotNil(c, st.Leader, "the new leader has not passed over %s", id)
		require.Equal(c, 1, st.Leader.ChangesLastHour, "the new leader did not rebuild the hourly count")
		require.Equal(c, 1, st.Leader.Members, "the new leader did not rebuild the batch in flight")
		require.Equal(c, "the current batch to finish its rollouts", st.Leader.NotMarking)
	}, 5*time.Minute, "the new leader does not wait for the batch in flight")
}

// release lets the held pods of name become ready, one at a time as the
// rollout creates them, until it finishes.
func (s *hardeningSuite) release(ns, name string) {
	s.eventually(func(c *assert.CollectT) {
		d := s.getIn(c, ns, name)
		for _, pod := range s.pods(c, d) {
			if pod.Status.Phase == corev1.PodRunning && !podReady(&pod) {
				_, stderr, err := s.Env().KubernetesCluster.KubernetesClient.PodExec(ns, pod.Name, "main", []string{"touch", "/tmp/ready"})
				require.NoError(c, err, "cannot release %s: %s", pod.Name, stderr)
			}
		}
		require.False(c, rolloutInProgress(d), "%s is still rolling out", name)
	}, 4*time.Minute, name+" did not finish its rollout")
}

// marked returns the Deployments of ns that policy marks, by name.
func (s *hardeningSuite) marked(c require.TestingT, ns, policy string) []string {
	list, err := s.client.AppsV1().Deployments(ns).List(s.T().Context(), metav1.ListOptions{})
	require.NoError(c, err)
	var names []string
	for _, d := range list.Items {
		if len(marks(&d)[policy]) > 0 {
			names = append(names, d.Name)
		}
	}
	slices.Sort(names)
	return names
}

func (s *hardeningSuite) getIn(c require.TestingT, ns, name string) *appsv1.Deployment {
	d, err := s.client.AppsV1().Deployments(ns).Get(s.T().Context(), name, metav1.GetOptions{})
	require.NoError(c, err)
	return d
}
