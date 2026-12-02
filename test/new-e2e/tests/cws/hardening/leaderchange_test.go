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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// slowDeployments is how many Deployments the leader change test paces: a
// batch of 1, then of 2, then the hourly cap of 3 holds the last one.
const slowDeployments = 4

// A new leader rebuilds the batch in flight and the hourly count from the
// Deployments' changed annotations: a leader change during a batch neither
// starts the next batch early nor resets the hourly cap.
func (s *hardeningSuite) TestALeaderChangeDuringABatch() {
	ns := s.createNamespace(s.namespace + "-leader")
	s.T().Cleanup(func() { s.deleteNamespace(ns) })
	// A policy of its own, so that no other test's changes count toward its cap,
	// and a new id at each attempt, as a retry runs within the hour.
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
	for i := range slowDeployments {
		w := workload{name: fmt.Sprintf("paced-%d", i), replicas: 3}
		if i == 0 {
			// The leader marks the first by name. Its pods become ready after a
			// minute, so its rollout outlasts the leader change and the new
			// leader's minute of waiting for the replicas.
			w.readyDelay = 60
		}
		_, err := s.client.AppsV1().Deployments(ns).Create(s.T().Context(), s.deployment(ns, w), metav1.CreateOptions{})
		s.Require().NoError(err)
	}

	first := s.waitFirstBatch(ns, id)
	oldLeader, page := s.leader(s.T())
	changesBefore := page.policy(id).Leader.ChangesLastHour
	s.Require().NoError(s.client.CoreV1().Pods(s.dca.namespace).Delete(s.T().Context(), oldLeader, metav1.DeleteOptions{}))

	s.waitNewLeader(oldLeader, id, changesBefore)
	s.onlyMarkedUntilRolledOut(ns, id, first)
	s.eventually(func(c *assert.CollectT) {
		require.Len(c, s.marked(c, ns, id), 3, "the leader did not mark the second batch")
		_, page := s.leader(c)
		st := page.policy(id).Leader
		require.Equal(c, 3, st.ChangesLastHour)
		require.Equal(c, "the hourly cap", st.NotMarking)
	}, 10*time.Minute, "the hourly cap did not hold the last Deployment")
}

// waitFirstBatch waits until the leader marked the first Deployment and its
// rollout started, and returns its name.
func (s *hardeningSuite) waitFirstBatch(ns, id string) string {
	var first string
	s.eventually(func(c *assert.CollectT) {
		marked := s.marked(c, ns, id)
		require.Len(c, marked, 1, "the first batch is not marked yet")
		first = marked[0]
	}, 4*time.Minute, "the leader did not start the first batch")
	return first
}

// waitNewLeader waits until another replica leads and rebuilt the hourly count.
func (s *hardeningSuite) waitNewLeader(oldLeader, id string, changes int) {
	s.eventually(func(c *assert.CollectT) {
		pod, page := s.leader(c)
		require.NotEqual(c, oldLeader, pod, "the old leader still leads")
		st := page.policy(id)
		require.NotNil(c, st.Leader, "the new leader has not passed over %s", id)
		require.GreaterOrEqual(c, st.Leader.ChangesLastHour, changes, "the new leader forgot the hourly count")
	}, 4*time.Minute, "no new leader took over")
}

// onlyMarkedUntilRolledOut checks that, until first rolls out, the leader
// marks no other Deployment of ns.
func (s *hardeningSuite) onlyMarkedUntilRolledOut(ns, id, first string) {
	var early []string
	s.eventually(func(c *assert.CollectT) {
		// The marks are read before the rollout: a rollout that is in progress
		// after the read was in progress during it.
		marked := s.marked(c, ns, id)
		d, err := s.client.AppsV1().Deployments(ns).Get(s.T().Context(), first, metav1.GetOptions{})
		require.NoError(c, err)
		if rolloutInProgress(d) && !slices.Equal(marked, []string{first}) {
			early = marked
			return
		}
		require.False(c, rolloutInProgress(d), "%s is still rolling out", first)
	}, 8*time.Minute, first+" did not roll out")
	s.Empty(early, "the new leader started a batch while %s rolled out", first)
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
