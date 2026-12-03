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

// An emergency stop removes the control at once, even when the hourly cap is
// spent, while an exception waits for the cap, as every paced change does.
func (s *hardeningSuite) TestAnEmergencyStopUnmarksAtOnceAndAnExceptionAtThePace() {
	s.waitHardened(excepted, policyCaps)
	s.waitHardened(stopped, policyCaps)
	_, page := s.leader(s.T())
	spent := page.policy(policyCaps).Leader.ChangesLastHour
	s.Require().Positive(spent, "the leader counts no change for %s", policyCaps)
	s.updateConfigs(func(f *configsFile) {
		caps := f.policy(policyCaps)
		// A valid policy's first batch fits in its hourly cap.
		caps.limits.FirstBatch, caps.limits.HourlyCap = spent, spent
		caps.exempt = append(caps.exempt, excepted)
		caps.stopped = append(caps.stopped, stopped)
	})
	s.eventually(func(c *assert.CollectT) {
		_, page := s.leader(c)
		st := page.policy(policyCaps).Leader
		require.NotNil(c, st, "the leader has not passed over %s", policyCaps)
		require.Equal(c, spent, st.HourlyCap, "the leader does not use the new cap yet")
		require.GreaterOrEqual(c, st.ChangesLastHour, spent, "the hourly cap is not spent")
	}, 2*time.Minute, "the leader did not spend its hourly cap")

	s.waitUnmarked(stopped)
	s.Equal([]string{"main"}, marks(s.get(s.T(), excepted))[policyCaps], "the exception did not wait for the hourly cap")
	s.configs.policy(policyCaps).limits = suiteLimits
	s.writeConfigs()
	s.waitUnmarked(excepted)
}

func (s *hardeningSuite) TestV1StoppedCapabilitiesPolicyUnmarksPods() {
	s.waitHardened(excepted, policyCaps, policyNonRoot)
	s.Require().False(s.T().Failed())
	s.updateConfigs(func(f *configsFile) { f.policy(policyCaps).state = "stopped" })
	for _, replica := range s.clusterAgentPods(s.T()) {
		a := s.admit(s.T(), replica, s.markedPod(policyCaps))
		s.Equal(appliedInactive, a.results[policyCaps+"/main"])
		s.False(hasControl(controlCaps, a.securityContext))
	}
	s.waitUnmarked(excepted)
	s.waitHardened(excepted, policyNonRoot)
}

// waitUnmarked waits until the leader removed policyCaps from name, leaving its
// own empty mark, and name's pods run without capabilities dropped.
func (s *hardeningSuite) waitUnmarked(name string) {
	s.T().Helper()
	s.eventually(func(c *assert.CollectT) {
		d := s.get(c, name)
		m, ok := marks(d)[policyCaps]
		require.True(c, ok && len(m) == 0, "%s still carries %v", name, d.Spec.Template.Annotations[policiesAnnotation])
		require.False(c, rolloutInProgress(d), "%s is still rolling out", name)
		pods := s.pods(c, d)
		require.Len(c, pods, int(replicas(d)))
		for _, pod := range pods {
			require.NotContains(c, applied(&pod), policyCaps+"/main", "pod %s", pod.Name)
			require.False(c, hasControl(controlCaps, pod.Spec.Containers[0].SecurityContext), "pod %s still drops every capability", pod.Name)
		}
	}, 4*time.Minute, name+" was not unmarked")
}
