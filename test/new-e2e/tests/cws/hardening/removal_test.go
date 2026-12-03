// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package hardening

import (
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// Rolling back to before the hardened revision removes the control for good.
func (s *hardeningSuite) TestRolloutUndoRemovesTheControl() {
	s.waitHardened(undo, policyCaps, policyNonRoot)
	s.rolloutUndo(undo, 1)
	s.waitRemoved(undo, policyCaps, policyNonRoot)
	s.neverMarkedAgain(undo)
}

func (s *hardeningSuite) TestOptOutRemovesTheControlUntilReenabled() {
	d := s.waitHardened(optOut, policyCaps, policyNonRoot)
	s.Require().False(s.T().Failed())
	old := s.currentReplicaSet(s.T(), d)
	s.annotate(optOut, optOutAnnotation, "true")
	s.waitRemoved(optOut, policyCaps, policyNonRoot)
	s.Require().True(s.eventually(func(c *assert.CollectT) {
		d := s.get(c, optOut)
		require.Empty(c, marks(d))
		require.False(c, rolloutInProgress(d))
		pods := s.pods(c, d)
		require.Len(c, pods, int(replicas(d)))
		for _, pod := range pods {
			require.Empty(c, applied(&pod), "pod %s", pod.Name)
			for _, control := range []string{controlCaps, controlNoRoot} {
				require.False(c, hasControl(control, pod.Spec.Containers[0].SecurityContext), "pod %s still has %s", pod.Name, control)
			}
		}
	}, 4*time.Minute, "opt-out did not roll out unmodified pods"))
	s.neverMarkedAgain(optOut)
	sets := s.client.AppsV1().ReplicaSets(d.Namespace)
	_, err := sets.Get(s.T().Context(), old.Name, metav1.GetOptions{})
	s.Require().NoError(err, "the pre-opt-out ReplicaSet must still exist at re-enable")

	reenable := `{"metadata":{"annotations":{"` + optOutAnnotation + `":null,"` + excludedAnnotation + `":null}},
		"spec":{"template":{"spec":{"containers":[{"name":"main","env":[{"name":"RELEASE","value":"reenabled"}]}]}}}}`
	s.patch(optOut, types.StrategicMergePatchType, []byte(reenable), metav1.PatchOptions{})
	d = s.waitHardened(optOut, policyCaps, policyNonRoot)
	s.Require().False(s.T().Failed())
	s.Empty(d.Annotations[excludedAnnotation])
	s.NotEqual(old.UID, s.currentReplicaSet(s.T(), d).UID)
	_, err = sets.Get(s.T().Context(), old.Name, metav1.GetOptions{})
	s.Require().NoError(err, "the old ReplicaSet must still exist after re-enable")
}

// A new image is a template change that keeps the marks, so its pods stay hardened.
func (s *hardeningSuite) TestANewImageKeepsTheControl() {
	s.waitHardened(newImage, policyCaps, policyNonRoot)
	image := `{"spec":{"template":{"spec":{"containers":[{"name":"main","image":"` + s.images.busyboxPrev + `"}]}}}}`
	s.patch(newImage, types.StrategicMergePatchType, []byte(image), metav1.PatchOptions{})
	s.eventually(func(c *assert.CollectT) {
		d := s.get(c, newImage)
		require.Equal(c, s.images.busyboxPrev, d.Spec.Template.Spec.Containers[0].Image)
		require.False(c, rolloutInProgress(d), "%s is still rolling out", newImage)
		require.Equal(c, s.images.busyboxPrev, s.pods(c, d)[0].Spec.Containers[0].Image)
	}, 4*time.Minute, "the new image did not roll out")
	s.waitHardened(newImage, policyCaps, policyNonRoot)
}

// kubectl apply, server- or client-side, leaves the keys it didn't set, and
// kubectl replace drops them, which the leader records as a removal.
func (s *hardeningSuite) TestApplyKeepsTheMarksAndReplaceDropsThem() {
	s.waitHardened(applyReplace, policyCaps, policyNonRoot)
	applies := []struct {
		apply   func(string, func(*appsv1.Deployment))
		release string
	}{{s.serverSideApply, "2"}, {s.clientSideApply, "3"}}
	for _, a := range applies {
		value := a.release
		a.apply(applyReplace, withEnv("RELEASE", value))
		s.eventually(func(c *assert.CollectT) {
			d := s.get(c, applyReplace)
			require.Equal(c, value, d.Spec.Template.Spec.Containers[0].Env[0].Value)
			require.False(c, rolloutInProgress(d), "%s is still rolling out", applyReplace)
		}, 4*time.Minute, "the applied change did not roll out")
		s.waitHardened(applyReplace, policyCaps, policyNonRoot)
	}

	s.replace(applyReplace, withEnv("RELEASE", "4"))
	s.waitRemoved(applyReplace, policyCaps, policyNonRoot)
	s.neverMarkedAgain(applyReplace)
}

// A revert and a removal are recorded on the Deployment, so a new leader
// after a restart marks neither again.
func (s *hardeningSuite) TestARevertAndARemovalSurviveARestart() {
	s.waitExcluded(restartRevert, policyCaps, "rolled_back")
	s.waitHardened(restartUndo, policyCaps, policyNonRoot)
	s.rolloutUndo(restartUndo, 1)
	s.waitRemoved(restartUndo, policyCaps, policyNonRoot)
	generations := map[string]int64{}
	for _, name := range []string{restartRevert, restartUndo} {
		generations[name] = s.get(s.T(), name).Generation
	}

	s.restartClusterAgent()
	s.waitLeaderMayMark(policyCaps)
	for name, generation := range generations {
		s.neverMarkedAgain(name)
		s.Equal(generation, s.get(s.T(), name).Generation, "%s changed after the restart", name)
	}
}

// waitRemoved waits until the leader records that someone removed each
// policy's mark from name.
func (s *hardeningSuite) waitRemoved(name string, policies ...string) {
	s.T().Helper()
	for _, p := range policies {
		s.waitExcluded(name, p, "removed")
	}
}
