// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build clusterchecks && test

package clusterchecks

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	taggerfxmock "github.com/DataDog/datadog-agent/comp/core/tagger/fx-mock"
	"github.com/DataDog/datadog-agent/comp/healthplatform/issues/missingclcrunners"
	healthplatformmock "github.com/DataDog/datadog-agent/comp/healthplatform/store/mock"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/clusterchecks/types"
)

// testClusterID is the mock cluster resource id; scopedIssueID is the per-cluster
// issue id the detector derives from it (ResourceID), used for report/lookup/resolve.
const testClusterID = "test-cluster"

var scopedIssueID = missingclcrunners.IssueID + ":" + testClusterID

// newHealthTestDispatcher returns a dispatcher wired to a mock health platform store
// that reports a stable cluster identity (so the issue id is cluster-scoped).
func newHealthTestDispatcher(t *testing.T) (*dispatcher, *healthplatformmock.Mock) {
	fakeTagger := taggerfxmock.SetupFakeTagger(t)
	hp := healthplatformmock.New(t, healthplatformmock.WithResourceIdentity("cluster", testClusterID))
	return newDispatcher(fakeTagger, hp), hp
}

// markDanglingChecksStuck ages all dangling configs past the unscheduled-check
// threshold and runs the scan, so they are considered stranded rather than in
// the transient startup/failover window.
func markDanglingChecksStuck(d *dispatcher) {
	d.store.Lock()
	for _, c := range d.store.danglingConfigs {
		c.timeCreated = time.Now().Add(-24 * time.Hour)
	}
	d.store.Unlock()
	d.scanUnscheduledChecks()
}

func TestCheckCLCRunnersHealth_ReportsWhenChecksStrandedNoWorkers(t *testing.T) {
	d, hp := newHealthTestDispatcher(t)

	// A cluster check with no node of any type to run it, stuck past the threshold.
	d.Schedule([]integration.Config{generateIntegration("cluster-check")})
	markDanglingChecksStuck(d)

	d.checkCLCRunnersHealth()

	issue := hp.GetIssue(scopedIssueID)
	require.NotNil(t, issue, "expected the missing cluster check runners issue to be reported")
	assert.Equal(t, missingclcrunners.IssueName, issue.IssueName)
	assert.Equal(t, missingclcrunners.IssueType, issue.IssueType)
	assert.Equal(t, "1", issue.Extra.Fields["pending_checks"].GetStringValue())
}

// TestCheckCLCRunnersHealth_IssueIDScopedPerCluster guards the cross-cluster
// identity finding: the backend dedups health issues by id alone, so two clusters
// in one org must report distinct ids. Each dispatcher derives its id from its
// cluster's ResourceID, so the reported ids differ and neither cluster's recovery
// can resolve the other's outage.
func TestCheckCLCRunnersHealth_IssueIDScopedPerCluster(t *testing.T) {
	newClusterDispatcher := func(clusterID string) (*dispatcher, *healthplatformmock.Mock) {
		fakeTagger := taggerfxmock.SetupFakeTagger(t)
		hp := healthplatformmock.New(t, healthplatformmock.WithResourceIdentity("cluster", clusterID))
		return newDispatcher(fakeTagger, hp), hp
	}

	dA, hpA := newClusterDispatcher("cluster-a")
	dB, hpB := newClusterDispatcher("cluster-b")
	for _, d := range []*dispatcher{dA, dB} {
		d.Schedule([]integration.Config{generateIntegration("cluster-check")})
		markDanglingChecksStuck(d)
		d.checkCLCRunnersHealth()
	}

	idA := missingclcrunners.IssueID + ":cluster-a"
	idB := missingclcrunners.IssueID + ":cluster-b"
	require.NotEqual(t, idA, idB)
	assert.NotNil(t, hpA.GetIssue(idA), "cluster A must report under its own scoped id")
	assert.NotNil(t, hpB.GetIssue(idB), "cluster B must report under its own scoped id")
	assert.Nil(t, hpA.GetIssue(idB), "cluster A must not report under cluster B's id")
}

// TestCheckCLCRunnersHealth_ResolvesStaleIDAfterIdentityChange guards against a
// mid-outage cluster-identity change: if the issue was reported under a
// hostname-fallback id (before ResourceID resolved the cluster id), recovery must
// still clear it. Resolution looks up active ids by issue name, so it clears the
// stale id even though the current computed id now differs.
func TestCheckCLCRunnersHealth_ResolvesStaleIDAfterIdentityChange(t *testing.T) {
	fakeTagger := taggerfxmock.SetupFakeTagger(t)
	staleID := missingclcrunners.IssueID + ":old-hostname"
	reported, err := (&missingclcrunners.MissingCLCRunnersIssue{}).BuildIssue(map[string]string{})
	require.NoError(t, err)
	reported.Id = staleID
	// Cluster identity has since resolved to a different value.
	hp := healthplatformmock.New(t,
		healthplatformmock.WithResourceIdentity("cluster", testClusterID),
		healthplatformmock.WithIssue(reported))
	d := newDispatcher(fakeTagger, hp)
	require.NotEqual(t, staleID, d.missingRunnersIssueID())

	// No stranded/pending checks: recovered.
	d.checkCLCRunnersHealth()

	assert.Nil(t, hp.GetIssue(staleID), "stale hostname-scoped issue must be resolved on recovery")
	assert.Equal(t, []string{staleID}, hp.ResolvedIDs())
}

// TestResolveMissingCLCRunners_ResolvesReportedIDNotYetApplied guards the async
// handoff race: ReportIssue is queued and may not be reflected in the store's
// active-id index when cleanup runs (e.g. leadership lost right after a report).
// The id reported this term is remembered locally and resolved regardless, so the
// queued report cannot outlive the leader.
func TestResolveMissingCLCRunners_ResolvesReportedIDNotYetApplied(t *testing.T) {
	d, hp := newHealthTestDispatcher(t)

	// A report was enqueued but has not reached the active-id index yet: the id is
	// remembered locally but absent from GetActiveIssueIDsByIssueName.
	pendingID := missingclcrunners.IssueID + ":pending"
	d.reportedMissingRunnerIDs[pendingID] = struct{}{}
	require.Empty(t, hp.GetActiveIssueIDsByIssueName(missingclcrunners.IssueName))

	d.resolveMissingCLCRunnersIssue()

	assert.Equal(t, []string{pendingID}, hp.ResolvedIDs(),
		"a reported-but-not-yet-indexed id must still be resolved")
	assert.Empty(t, d.reportedMissingRunnerIDs, "remembered ids are cleared after resolve")
}

// TestReportMissingCLCRunners_RemembersReportedID verifies the reported id is
// tracked for later cleanup.
func TestReportMissingCLCRunners_RemembersReportedID(t *testing.T) {
	d, _ := newHealthTestDispatcher(t)

	d.reportMissingCLCRunnersIssue(1)

	_, ok := d.reportedMissingRunnerIDs[scopedIssueID]
	assert.True(t, ok, "the reported id must be remembered for handoff cleanup")
}

// TestCheckCLCRunnersHealth_NoIssueDuringStartupWindow is the debounce guarantee:
// freshly-scheduled checks with no workers yet must NOT raise an issue until they
// are stuck past the unscheduled-check threshold.
func TestCheckCLCRunnersHealth_NoIssueDuringStartupWindow(t *testing.T) {
	d, hp := newHealthTestDispatcher(t)

	d.Schedule([]integration.Config{generateIntegration("cluster-check")})

	d.checkCLCRunnersHealth()

	assert.Nil(t, hp.GetIssue(scopedIssueID),
		"must not report during the transient window before checks are stuck")
}

func TestCheckCLCRunnersHealth_NoIssueWhenEligibleWorkerPresent(t *testing.T) {
	d, hp := newHealthTestDispatcher(t)

	// A general worker that can run the (ungrouped) check: not stranded.
	d.Schedule([]integration.Config{generateIntegration("cluster-check")})
	d.processNodeStatus("runner1", "10.0.0.10", types.NodeStatus{LastChange: 1, NodeType: types.NodeTypeCLCRunner})
	markDanglingChecksStuck(d)

	d.checkCLCRunnersHealth()

	assert.Nil(t, hp.GetIssue(scopedIssueID))
}

// TestCheckCLCRunnersHealth_ReportsWhenRunnerGroupHasNoRunner covers the
// eligibility rule (finding 1): a check claimed by a runner group is stranded
// when that group has no live runner, even though other workers are present.
func TestCheckCLCRunnersHealth_ReportsWhenRunnerGroupHasNoRunner(t *testing.T) {
	d, hp := newHealthTestDispatcher(t)
	d.checkGroup = map[string]string{"grouped-check": "groupA"}
	d.runnerGroups = map[string]struct{}{"groupA": {}}

	// The grouped check can only run in groupA, but the only worker is general.
	d.Schedule([]integration.Config{generateIntegration("grouped-check")})
	d.processNodeStatus("general-runner", "10.0.0.10", types.NodeStatus{LastChange: 1, NodeType: types.NodeTypeCLCRunner})
	markDanglingChecksStuck(d)

	d.checkCLCRunnersHealth()

	require.NotNil(t, hp.GetIssue(scopedIssueID),
		"a grouped check with no runner in its group is stranded even with other workers present")
}

func TestCheckCLCRunnersHealth_NoIssueWhenNoChecks(t *testing.T) {
	d, hp := newHealthTestDispatcher(t)

	// No workers, but also nothing to dispatch: not an incident.
	d.checkCLCRunnersHealth()

	assert.Nil(t, hp.GetIssue(scopedIssueID))
}

func TestCheckCLCRunnersHealth_ResolvesWhenWorkerReturns(t *testing.T) {
	d, hp := newHealthTestDispatcher(t)

	d.Schedule([]integration.Config{generateIntegration("cluster-check")})
	markDanglingChecksStuck(d)
	d.checkCLCRunnersHealth()
	require.NotNil(t, hp.GetIssue(scopedIssueID))

	// A worker comes back: the issue must be resolved.
	d.processNodeStatus("runner1", "10.0.0.10", types.NodeStatus{LastChange: 1, NodeType: types.NodeTypeCLCRunner})
	d.checkCLCRunnersHealth()

	assert.Nil(t, hp.GetIssue(scopedIssueID))
	assert.Equal(t, []string{scopedIssueID}, hp.ResolvedIDs())
}

// TestCheckCLCRunnersHealth_ResolveIsEdgeTriggered guards finding 2: once the
// issue is resolved, subsequent healthy ticks must NOT call ResolveIssue again
// (which would re-publish a tombstone every tick).
func TestCheckCLCRunnersHealth_ResolveIsEdgeTriggered(t *testing.T) {
	d, hp := newHealthTestDispatcher(t)

	d.Schedule([]integration.Config{generateIntegration("cluster-check")})
	markDanglingChecksStuck(d)
	d.checkCLCRunnersHealth() // report
	d.processNodeStatus("runner1", "10.0.0.10", types.NodeStatus{LastChange: 1, NodeType: types.NodeTypeCLCRunner})

	// First healthy tick resolves; further healthy ticks must be no-ops.
	d.checkCLCRunnersHealth()
	d.checkCLCRunnersHealth()
	d.checkCLCRunnersHealth()

	assert.Equal(t, []string{scopedIssueID}, hp.ResolvedIDs(),
		"ResolveIssue must be called exactly once, not on every healthy tick")
}

// TestCheckCLCRunnersHealth_ClearsRestoredActiveIssueOnRecovery covers finding A:
// after an unclean restart the active issue is restored into the store's
// by-name index (not the payload map), and a fresh leader with no local state
// must still clear it once checks have recovered.
func TestCheckCLCRunnersHealth_ClearsRestoredActiveIssueOnRecovery(t *testing.T) {
	fakeTagger := taggerfxmock.SetupFakeTagger(t)
	restored, err := (&missingclcrunners.MissingCLCRunnersIssue{}).BuildIssue(map[string]string{})
	require.NoError(t, err)
	restored.Id = scopedIssueID
	hp := healthplatformmock.New(t,
		healthplatformmock.WithResourceIdentity("cluster", testClusterID),
		healthplatformmock.WithIssue(restored))
	d := newDispatcher(fakeTagger, hp)

	// No stranded checks: runners recovered while this (now restarted) leader was down.
	d.checkCLCRunnersHealth()

	assert.Nil(t, hp.GetIssue(scopedIssueID))
	assert.Equal(t, []string{scopedIssueID}, hp.ResolvedIDs(),
		"a restored active issue must be cleared once, with no local prior report")
}

// TestCheckCLCRunnersHealth_KeepsRestoredIssueWhileChecksPendingUnaged covers the
// restart-mid-outage flap: after an unclean restart the active issue is restored,
// and the dispatcher replays checks with fresh timestamps (no worker yet, not aged
// past the threshold). The health tick must hold — neither resolve the restored
// issue nor re-report — until the checks either recover or age into an outage.
func TestCheckCLCRunnersHealth_KeepsRestoredIssueWhileChecksPendingUnaged(t *testing.T) {
	fakeTagger := taggerfxmock.SetupFakeTagger(t)
	restored, err := (&missingclcrunners.MissingCLCRunnersIssue{}).BuildIssue(map[string]string{})
	require.NoError(t, err)
	restored.Id = scopedIssueID
	hp := healthplatformmock.New(t,
		healthplatformmock.WithResourceIdentity("cluster", testClusterID),
		healthplatformmock.WithIssue(restored))
	d := newDispatcher(fakeTagger, hp)

	// Replayed check: no worker, but fresh (not marked unscheduled) — the outage
	// is still ongoing but the dispatcher has not re-observed it as stuck yet.
	d.Schedule([]integration.Config{generateIntegration("cluster-check")})

	d.checkCLCRunnersHealth()

	assert.NotNil(t, hp.GetIssue(scopedIssueID),
		"restored issue must stay active while checks are pending with no worker")
	assert.Empty(t, hp.ResolvedIDs(), "must not resolve during the replay window")
}

// TestCheckCLCRunnersHealth_NoResolveWhenNeverReported ensures a healthy agent
// that never reported does not emit spurious resolutions.
func TestCheckCLCRunnersHealth_NoResolveWhenNeverReported(t *testing.T) {
	d, hp := newHealthTestDispatcher(t)

	d.checkCLCRunnersHealth()
	d.checkCLCRunnersHealth()

	assert.Empty(t, hp.ResolvedIDs())
}

func TestCheckCLCRunnersHealth_NilHealthPlatformIsNoop(t *testing.T) {
	fakeTagger := taggerfxmock.SetupFakeTagger(t)
	d := newDispatcher(fakeTagger, nil)
	d.Schedule([]integration.Config{generateIntegration("cluster-check")})
	markDanglingChecksStuck(d)

	// Must not panic when the health platform is unavailable.
	assert.NotPanics(t, func() {
		d.checkCLCRunnersHealth()
		d.resolveMissingCLCRunnersIssue()
	})
}

// newHealthTestHandler wraps a health-wired dispatcher in a Handler with a
// mocked autoconfig, so runDispatch's leadership-loss / shutdown teardown can
// be exercised directly.
func newHealthTestHandler(t *testing.T) (*Handler, *healthplatformmock.Mock) {
	d, hp := newHealthTestDispatcher(t)
	ac := &mockedPluggableAutoConfig{}
	ac.Test(t)
	ac.On("AddScheduler", mock.Anything, mock.Anything, mock.Anything).Return()
	ac.On("RemoveScheduler", mock.Anything).Return()
	return &Handler{autoconfig: ac, dispatcher: d}, hp
}

// TestRunDispatch_ResolvesIssueOnLeadershipLoss verifies that when a leader loses
// leadership with the missing-CLC-runners issue still active, it stops asserting it
// (egress is not leader-gated, so it would otherwise re-send the issue forever). The
// new leader re-reports if the condition persists.
func TestRunDispatch_ResolvesIssueOnLeadershipLoss(t *testing.T) {
	h, hp := newHealthTestHandler(t)
	h.dispatcher.reportMissingCLCRunnersIssue(1)
	require.NotNil(t, hp.GetIssue(scopedIssueID))

	// Leadership loss: the dispatch context is cancelled but the handler's
	// lifetime context is still alive.
	parentCtx := context.Background()
	dispatchCtx, dispatchCancel := context.WithCancel(parentCtx)
	dispatchCancel()
	h.runDispatch(parentCtx, dispatchCtx)

	assert.Nil(t, hp.GetIssue(scopedIssueID),
		"former leader must resolve the issue on leadership loss")
	assert.Equal(t, []string{scopedIssueID}, hp.ResolvedIDs())
}

// TestRunDispatch_KeepsIssueOnAgentShutdown is the other half of the fix: on agent
// shutdown (the handler's lifetime context is cancelled too) the dispatcher must
// NOT resolve, since emitting a resolution would be a false "recovered" signal for
// an outage that may still be ongoing.
func TestRunDispatch_KeepsIssueOnAgentShutdown(t *testing.T) {
	h, hp := newHealthTestHandler(t)
	h.dispatcher.reportMissingCLCRunnersIssue(1)
	require.NotNil(t, hp.GetIssue(scopedIssueID))

	// Shutdown: cancelling the parent cancels the dispatch context too.
	parentCtx, parentCancel := context.WithCancel(context.Background())
	dispatchCtx, dispatchCancel := context.WithCancel(parentCtx)
	parentCancel()
	dispatchCancel()
	h.runDispatch(parentCtx, dispatchCtx)

	assert.NotNil(t, hp.GetIssue(scopedIssueID),
		"agent shutdown must not emit a spurious resolution")
	assert.Empty(t, hp.ResolvedIDs())
}
