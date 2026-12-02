// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package hardening

import (
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A control that crashes a container at startup is rolled back while the old
// pods keep serving, and the Deployment is excluded from the policy.
func (s *hardeningSuite) TestACrashIsRevertedWhileTheOldPodsServe() {
	s.revertedWhileServing(capsBreaks, policyCaps)
}

// A control that keeps a running container from becoming ready stalls the
// rollout, which the leader rolls back at its progress deadline.
func (s *hardeningSuite) TestAStalledRolloutIsRevertedWhileTheOldPodsServe() {
	s.revertedWhileServing(capsStalls, policyCaps)
}

// revertedWhileServing checks that the leader reverted name for policy, that
// name never lost a replica, and that its original pods still run, unchanged.
func (s *hardeningSuite) revertedWhileServing(name, policy string) {
	d, e := s.waitRevertedServing(name, policy)
	s.Empty(marks(d)[policy], "the revert left the mark")
	s.Equal([]string{"main"}, e.Containers)
	marked := changed(d)[policy]
	s.Require().False(marked.IsZero(), "the leader did not record when it marked %s", name)
	s.eventually(func(c *assert.CollectT) {
		d := s.get(c, name)
		require.False(c, rolloutInProgress(d), "the revert has not finished")
		require.Equal(c, s.oldestReplicaSet(c, d).Name, s.currentReplicaSet(c, d).Name, "the revert did not return to the original ReplicaSet")
		pods := s.pods(c, d)
		require.Len(c, pods, int(replicas(d)))
		for _, pod := range pods {
			require.True(c, pod.CreationTimestamp.Time.Before(marked), "pod %s replaced an original pod", pod.Name)
			require.NotEmpty(c, pod.Status.ContainerStatuses, "pod %s has no container status", pod.Name)
			require.Zero(c, pod.Status.ContainerStatuses[0].RestartCount, "original pod %s restarted", pod.Name)
		}
	}, 3*time.Minute, "the original pods did not keep serving")
}

// The kubelet's refusal to start a non-root container whose image runs as
// root is reverted at the next pass, long before the default 600 s deadline.
func (s *hardeningSuite) TestANonRootRefusalIsRevertedBeforeTheDeadline() {
	d, e := s.waitRevertedServing(nonRootRefused, policyNonRoot)
	marked, ok := changed(d)[policyNonRoot]
	s.Require().True(ok, "the leader did not record when it marked %s", nonRootRefused)
	s.Less(e.At.Sub(marked), 3*time.Minute, "the revert waited for the progress deadline")
	s.Empty(marks(d)[policyNonRoot])
}

// Pre-flight rejects what a failing control could take down, or never report.
func (s *hardeningSuite) TestRejectsARiskyDeployment() {
	reasons := map[string]string{
		noProbe:      "rejected: main: no readiness or startup probe",
		recreate:     "rejected: deployment uses the Recreate strategy",
		longDeadline: "rejected: progressDeadlineSeconds is 3600, above 1800",
	}
	for name, reason := range reasons {
		s.eventually(func(c *assert.CollectT) {
			require.True(c, s.leaderLogged(c, policyCaps, name, reason), "no %q for %s", reason, name)
		}, 4*time.Minute, name+" was not rejected")
		s.Empty(marks(s.get(s.T(), name)), "%s was marked", name)
	}
}
