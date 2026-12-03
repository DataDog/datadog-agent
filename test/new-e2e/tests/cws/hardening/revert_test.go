// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package hardening

import (
	"context"
	"regexp"
	"slices"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// A control that crashes a container at startup is rolled back while the old
// pods keep serving, and the Deployment is excluded from the policy.
func (s *hardeningSuite) TestACrashIsRevertedWhileTheOldPodsServe() {
	s.revertedWhileServing(capsBreaks, policyCaps, `rolled_back: container main of pod \S+ restarted`)
}

// A control that keeps a running container from becoming ready stalls the
// rollout, which the leader rolls back once Kubernetes reports
// ProgressDeadlineExceeded.
func (s *hardeningSuite) TestAStalledRolloutIsRevertedWhileTheOldPodsServe() {
	marked, reverted := s.revertedWhileServing(capsStalls, policyCaps, `rolled_back: the rollout stalled \(ProgressDeadlineExceeded\)`)
	deadline := time.Duration(*s.fixtures[capsStalls].Spec.ProgressDeadlineSeconds) * time.Second
	s.GreaterOrEqual(reverted.Sub(marked), deadline, "the leader reverted the stalled rollout before its progress deadline")
}

func (s *hardeningSuite) TestAClusterResumesWithFractionalAddedAt() {
	var latestRevert time.Time
	for _, name := range []string{capsBreaks, capsStalls, restartRevert} {
		_, e := s.waitExcluded(name, policyCaps, "rolled_back")
		s.Require().NotNil(e)
		if e.At.After(latestRevert) {
			latestRevert = e.At
		}
	}
	s.updateConfigs(func(f *configsFile) { f.policy(policyCaps).limits.PauseThreshold = 1 })
	const name = "fractional-resume"
	deployments := s.client.AppsV1().Deployments(s.namespace)
	_, err := deployments.Create(s.T().Context(), s.deployment(s.namespace, workload{name: name}), metav1.CreateOptions{})
	s.Require().NoError(err)
	s.T().Cleanup(func() { s.NoError(deployments.Delete(context.Background(), name, metav1.DeleteOptions{})) })

	s.Require().True(s.eventually(func(c *assert.CollectT) {
		_, page := s.leader(c)
		st := page.policy(policyCaps)
		require.NotNil(c, st)
		require.NotNil(c, st.Leader)
		require.True(c, st.Leader.Paused)
		require.Contains(c, st.Leader.PauseReason, "rollouts were reverted")
		require.Empty(c, marks(s.get(c, name))[policyCaps])
	}, 4*time.Minute, "the reverted rollouts did not pause capabilities"))

	addedAt := latestRevert.UTC().Truncate(time.Second).Add(time.Second + 537*time.Millisecond)
	s.configs.policy(policyCaps).addedAt = addedAt
	s.writeConfigs()
	s.waitHardened(name, policyCaps)
	s.Require().True(s.eventually(func(c *assert.CollectT) {
		_, page := s.leader(c)
		st := page.policy(policyCaps)
		require.NotNil(c, st)
		require.NotNil(c, st.Leader)
		require.False(c, st.Leader.Paused)
		require.Equal(c, addedAt.Format(time.RFC3339Nano), st.AddedAt)
	}, 2*time.Minute, "the leader did not report the fractional resume"))
}

// revertedWhileServing checks that the leader reverted name for policy, for
// the trigger its status line names, and that name's original pods served all
// along, unchanged. The fixtures roll out from SetupSuite on, so this reads
// the history of the original pods and the Deployment's availability, rather
// than watching them. It returns when the leader marked and reverted name.
func (s *hardeningSuite) revertedWhileServing(name, policy, trigger string) (marked, reverted time.Time) {
	d, e := s.waitExcluded(name, policy, "rolled_back")
	s.eventually(func(c *assert.CollectT) {
		require.True(c, s.leaderLogged(policy, name, trigger), "the leader did not log %q for %s", trigger, name)
	}, time.Minute, name+" was reverted for another reason")
	s.Empty(marks(d)[policy], "the revert left the mark")
	s.Equal([]string{"main"}, e.Containers)
	marked = changed(d)[policy]
	s.Require().False(marked.IsZero(), "the leader did not record when it marked %s", name)
	s.eventually(func(c *assert.CollectT) {
		d := s.get(c, name)
		require.False(c, rolloutInProgress(d), "the revert has not finished")
		require.Equal(c, s.oldestReplicaSet(c, d).Name, s.currentReplicaSet(c, d).Name, "the revert did not return to the original ReplicaSet")
		requireAvailableSince(c, d, marked)
		pods := s.pods(c, d)
		require.Len(c, pods, int(replicas(d)))
		for _, pod := range pods {
			requireOriginalPod(c, &pod, marked)
		}
	}, 3*time.Minute, "the original pods did not keep serving")
	return marked, e.At
}

// requireAvailableSince checks that d kept every replica available since t:
// its Available condition, true, last changed before.
func requireAvailableSince(c require.TestingT, d *appsv1.Deployment, t time.Time) {
	i := slices.IndexFunc(d.Status.Conditions, func(cond appsv1.DeploymentCondition) bool { return cond.Type == appsv1.DeploymentAvailable })
	require.GreaterOrEqual(c, i, 0, "%s has no Available condition", d.Name)
	cond := d.Status.Conditions[i]
	require.Equal(c, corev1.ConditionTrue, cond.Status, "%s is not available", d.Name)
	require.True(c, cond.LastTransitionTime.Time.Before(t), "%s lost availability after the mark, at %s", d.Name, cond.LastTransitionTime)
}

// requireOriginalPod checks that pod existed and was ready before t, and
// neither restarted nor lost readiness since.
func requireOriginalPod(c require.TestingT, pod *corev1.Pod, t time.Time) {
	require.True(c, pod.CreationTimestamp.Time.Before(t), "pod %s replaced an original pod", pod.Name)
	require.NotEmpty(c, pod.Status.ContainerStatuses, "pod %s has no container status", pod.Name)
	require.Zero(c, pod.Status.ContainerStatuses[0].RestartCount, "original pod %s restarted", pod.Name)
	i := slices.IndexFunc(pod.Status.Conditions, func(cond corev1.PodCondition) bool { return cond.Type == corev1.PodReady })
	require.GreaterOrEqual(c, i, 0, "pod %s has no Ready condition", pod.Name)
	ready := pod.Status.Conditions[i]
	require.Equal(c, corev1.ConditionTrue, ready.Status, "pod %s is not ready", pod.Name)
	require.True(c, ready.LastTransitionTime.Time.Before(t), "pod %s lost readiness after the mark, at %s", pod.Name, ready.LastTransitionTime)
}

// The kubelet's refusal to start a non-root container whose image runs as
// root is reverted at the next pass, long before the default 600 s deadline.
func (s *hardeningSuite) TestANonRootRefusalIsRevertedBeforeTheDeadline() {
	marked, reverted := s.revertedWhileServing(nonRootRefused, policyNonRoot,
		`rolled_back: container main of pod \S+ cannot start \(CreateContainerConfigError: container has runAsNonRoot`)
	s.Less(reverted.Sub(marked), 3*time.Minute, "the revert waited for the progress deadline")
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
			require.True(c, s.leaderLogged(policyCaps, name, regexp.QuoteMeta(reason)), "no %q for %s", reason, name)
		}, 4*time.Minute, name+" was not rejected")
		s.Empty(marks(s.get(s.T(), name)), "%s was marked", name)
	}
}
