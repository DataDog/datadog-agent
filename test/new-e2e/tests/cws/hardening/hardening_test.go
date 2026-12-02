// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package hardening

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// A control that breaks startup is rolled back while the old pods keep
// serving, and the Deployment is excluded from the policy.
func (s *hardeningSuite) TestARevertKeepsTheOldReplicaSetServing() {
	d, e := s.waitExcluded(capsBreaks, policyCaps, "rolled_back")
	s.Empty(marks(d)[policyCaps], "the revert left the mark")
	s.Equal([]string{"main"}, e.Containers)
	marked := changed(d)[policyCaps]
	s.Require().False(marked.IsZero(), "the leader did not record when it marked %s", capsBreaks)
	s.eventually(func(c *assert.CollectT) {
		d := s.get(c, capsBreaks)
		require.False(c, rolloutInProgress(d), "the revert has not finished")
		require.Equal(c, s.oldestReplicaSet(c, d).Name, s.currentReplicaSet(c, d).Name, "the revert did not return to the original ReplicaSet")
		for _, pod := range s.pods(c, d) {
			require.True(c, pod.CreationTimestamp.Time.Before(marked), "pod %s replaced an original pod", pod.Name)
			require.NotEmpty(c, pod.Status.ContainerStatuses, "pod %s has no container status", pod.Name)
			require.Zero(c, pod.Status.ContainerStatuses[0].RestartCount, "original pod %s restarted", pod.Name)
		}
	}, 3*time.Minute, "the original pods did not keep serving")
}

// The kubelet's refusal to start a non-root container whose image runs as
// root is reverted at the next pass, long before the default 600 s deadline.
func (s *hardeningSuite) TestANonRootRefusalIsRevertedBeforeTheDeadline() {
	d, e := s.waitExcluded(nonRootRefused, policyNonRoot, "rolled_back")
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

// Rolling back to before the hardened revision removes the control for good.
func (s *hardeningSuite) TestRolloutUndoRemovesTheControl() {
	s.waitHardened(undo, policyCaps, policyNonRoot)
	s.rolloutUndo(undo, 1)
	for _, p := range []string{policyCaps, policyNonRoot} {
		s.waitExcluded(undo, p, "removed")
	}
	s.neverMarkedAgain(undo)
}

// opt-out=true removes every control at once, for good.
func (s *hardeningSuite) TestOptOutRemovesTheControl() {
	s.waitHardened(optOut, policyCaps, policyNonRoot)
	s.annotate(optOut, optOutAnnotation, "true")
	for _, p := range []string{policyCaps, policyNonRoot} {
		s.waitExcluded(optOut, p, "removed")
	}
	s.neverMarkedAgain(optOut)
}

// A new image is a template change that keeps the marks, so its pods stay hardened.
func (s *hardeningSuite) TestANewImageKeepsTheControl() {
	d := s.waitHardened(newImage, policyCaps, policyNonRoot)
	ctr := d.Spec.Template.Spec.Containers[0]
	patch := `{"spec":{"template":{"spec":{"containers":[{"name":"main","image":"` + strings.Replace(ctr.Image, "1.37.0", "1.36.1", 1) + `"}]}}}}`
	s.strategicPatch(newImage, patch)
	d = s.waitHardened(newImage, policyCaps, policyNonRoot)
	s.Contains(d.Spec.Template.Spec.Containers[0].Image, "1.36.1")
}

// kubectl apply leaves the keys it didn't set, and kubectl replace drops them,
// which the leader records as a removal.
func (s *hardeningSuite) TestApplyKeepsTheMarksAndReplaceDropsThem() {
	s.waitHardened(applyReplace, policyCaps, policyNonRoot)
	s.serverSideApply(applyReplace, withEnv("RELEASE", "2"))
	d := s.waitHardened(applyReplace, policyCaps, policyNonRoot)
	s.Equal("2", d.Spec.Template.Spec.Containers[0].Env[0].Value)

	s.replace(applyReplace, withEnv("RELEASE", "3"))
	for _, p := range []string{policyCaps, policyNonRoot} {
		s.waitExcluded(applyReplace, p, "removed")
	}
	s.neverMarkedAgain(applyReplace)
}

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
			results := applied(&pod)
			require.Equal(c, appliedUnknown, results[policyUnknown+"/main"], "pod %s", pod.Name)
			require.NotContains(c, results, policyElsewhere+"/main", "pod %s", pod.Name)
			sc := ptrSecurityContext(pod.Spec.Containers[0].SecurityContext)
			require.Contains(c, ptrCapabilities(&sc).Drop, corev1.Capability("ALL"), "pod %s lacks capabilities", pod.Name)
			require.Nil(c, sc.AllowPrivilegeEscalation, "pod %s got %s, which doesn't list this cluster", pod.Name, policyElsewhere)
		}
	}, 4*time.Minute, "the copied mark was not handled as expected")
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
			s.Falsef(slices.Contains(ptrCapabilities(ctr.SecurityContext).Drop, "ALL"),
				"init container %s of %s was hardened: %+v", ctr.Name, pod.Name, ctr.SecurityContext)
		}
		for key := range applied(&pod) {
			s.True(strings.HasSuffix(key, "/main"), "the webhook acted on %s", key)
		}
	}
}

// A revert and a removal are recorded on the Deployment, so a new leader
// after a restart marks neither again.
func (s *hardeningSuite) TestARevertAndARemovalSurviveARestart() {
	s.waitExcluded(restartRevert, policyCaps, "rolled_back")
	s.waitHardened(restartOptOut, policyCaps, policyNonRoot)
	s.annotate(restartOptOut, optOutAnnotation, "true")
	s.waitExcluded(restartOptOut, policyCaps, "removed")
	before := map[string]*appsv1.Deployment{restartRevert: s.get(s.T(), restartRevert), restartOptOut: s.get(s.T(), restartOptOut)}

	s.restartClusterAgent()
	s.waitLeaderMayMark(policyCaps)
	for name, d := range before {
		s.neverMarkedAgain(name)
		s.Equal(d.Generation, s.get(s.T(), name).Generation, "%s changed after the restart", name)
	}
}

// Every pod of a rollout is hardened, whichever replica's webhook serves it.
func (s *hardeningSuite) TestEveryPodOfARolloutIsHardened() {
	d := s.waitHardened(manyReplicas, policyCaps, policyNonRoot)
	s.Len(s.pods(s.T(), d), 6)
}

// An exception removes the control at the usual pace, and an emergency stop at once.
func (s *hardeningSuite) TestAnExceptionAndAnEmergencyStopUnmark() {
	s.waitHardened(excepted, policyCaps)
	s.waitHardened(stopped, policyCaps)
	s.updateConfigs(func(f *configsFile) {
		caps := f.policy(policyCaps)
		caps.exempt = append(caps.exempt, excepted)
		caps.stopped = append(caps.stopped, stopped)
	})
	for _, name := range []string{excepted, stopped} {
		s.eventually(func(c *assert.CollectT) {
			d := s.get(c, name)
			m, ok := marks(d)[policyCaps]
			require.True(c, ok && len(m) == 0, "%s still carries %v", name, d.Spec.Template.Annotations[policiesAnnotation])
			require.False(c, rolloutInProgress(d), "%s is still rolling out", name)
			for _, pod := range s.pods(c, d) {
				require.Empty(c, applied(&pod)[policyCaps+"/main"], "pod %s still has the control", pod.Name)
			}
		}, 4*time.Minute, name+" was not unmarked")
	}
}

// waitLeaderMayMark waits until a leader completed a pass in which nothing
// but the Deployments themselves could stop it from marking for policy: a new
// leader first waits a minute for the replicas to load the policy.
func (s *hardeningSuite) waitLeaderMayMark(policy string) {
	s.T().Helper()
	s.eventually(func(c *assert.CollectT) {
		_, page := s.leader(c)
		st := page.policy(policy)
		require.NotNil(c, st, "the leader has not loaded %s", policy)
		require.NotNil(c, st.Leader, "the leader has not passed over %s", policy)
		require.NotContains(c, []string{"every Cluster Agent replica to load the policy", "the Deployments to show the changes of the previous leader"},
			st.Leader.NotMarking, "the new leader is still warming up")
	}, 5*time.Minute, "the new leader did not start marking")
}

// neverMarkedAgain checks that the leader leaves name unmarked for three
// passes. Never may still run a check after it returns, once the test ended,
// so the check neither uses the test's context nor fails it.
func (s *hardeningSuite) neverMarkedAgain(name string) {
	s.T().Helper()
	s.Never(func() bool {
		d, err := s.client.AppsV1().Deployments(s.namespace).Get(context.Background(), name, metav1.GetOptions{})
		if err != nil {
			return false
		}
		for _, containers := range marks(d) {
			if len(containers) > 0 {
				return true
			}
		}
		return false
	}, 90*time.Second, 10*time.Second, "the leader marked %s again", name)
}

func ptrSecurityContext(sc *corev1.SecurityContext) corev1.SecurityContext {
	if sc == nil {
		return corev1.SecurityContext{}
	}
	return *sc
}

func ptrCapabilities(sc *corev1.SecurityContext) corev1.Capabilities {
	if sc == nil || sc.Capabilities == nil {
		return corev1.Capabilities{}
	}
	return *sc.Capabilities
}
