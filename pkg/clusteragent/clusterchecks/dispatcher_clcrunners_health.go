// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build clusterchecks

package clusterchecks

import (
	"strconv"

	"github.com/DataDog/datadog-agent/comp/healthplatform/issues/missingclcrunners"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// checkCLCRunnersHealth reports a health platform issue when cluster checks are
// stranded (stuck undispatched with no eligible worker) and resolves it once they
// can be placed again. Open and resolve are asymmetric:
//   - Open once checks have been unplaceable past the unscheduled-check threshold
//     (debounced, so startup/failover/restart does not alarm).
//   - Resolve only on positive evidence: every pending check has an eligible worker
//     (or there are none). While checks have no worker but have not aged yet, hold —
//     neither report nor resolve — so an inherited/restored issue stays active
//     instead of flapping resolved→reopened.
//
// Resolution is edge-triggered off the store's active set (not a local flag), so a
// leader that inherited the issue still clears it on recovery and handoff never
// emits a spurious tombstone. No-op when health platform reporting is unavailable.
func (d *dispatcher) checkCLCRunnersHealth() {
	if d.healthPlatform == nil {
		return
	}

	stranded, pending := d.strandedCheckCounts()

	if stranded > 0 {
		d.reportMissingCLCRunnersIssue(stranded)
		return
	}

	// Checks still have no eligible worker but have not aged past the threshold
	// yet (startup / failover / restart replay): hold — do not report (debounce)
	// and do not resolve (an inherited issue stays active until checks recover).
	if pending > 0 {
		return
	}

	// Recovered: every cluster check can be placed. Clear any active issue of this
	// (singleton-per-cluster) type. resolveMissingCLCRunnersIssue is a no-op when
	// none is active, so we don't re-emit a resolved tombstone on every tick.
	d.resolveMissingCLCRunnersIssue()
}

// missingRunnersIssueID returns the per-cluster-scoped issue id. The backend
// dedups health issues by id alone (ignoring host/tags), so every cluster must
// use a distinct id; otherwise two clusters in one org would collapse into one
// issue and either cluster's recovery would resolve the other's ongoing outage.
// ResourceID() is the cluster id for the Cluster Agent and is identical across
// its replicas, so report, active-id lookup, and resolve all agree within a
// cluster and differ across clusters. Callers must hold a non-nil healthPlatform.
func (d *dispatcher) missingRunnersIssueID() string {
	if rid := d.healthPlatform.ResourceID(); rid != "" {
		return missingclcrunners.IssueID + ":" + rid
	}
	return missingclcrunners.IssueID
}

// strandedCheckCounts walks the dangling cluster checks that have no eligible
// worker (same eligibility rule as dispatch) and returns:
//   - stranded: those already past the unscheduled-check threshold (an outage)
//   - pending:  all of them regardless of age (pending >= stranded)
//
// The gap between the two is the transient window where a check has no worker
// yet but has not been pending long enough to count as an outage.
//
// A check is dispatchable iff some worker shares its runner group. We build the
// set of groups backed by a worker once, then look each config up, keeping the
// walk O(nodes + configs) under the read lock instead of rescanning nodes per
// config.
func (d *dispatcher) strandedCheckCounts() (stranded, pending int) {
	d.store.RLock()
	defer d.store.RUnlock()

	groupsWithWorkers := make(map[string]struct{}, len(d.store.nodes))
	for _, node := range d.store.nodes {
		groupsWithWorkers[node.group] = struct{}{}
	}

	for _, c := range d.store.danglingConfigs {
		if _, ok := groupsWithWorkers[d.checkGroup[c.config.Name]]; ok {
			continue // has an eligible worker; not stranded
		}
		pending++
		if c.unscheduledCheck {
			stranded++
		}
	}
	return stranded, pending
}

// reportMissingCLCRunnersIssue reports (or refreshes) the missing cluster check
// runners health issue, recording how many cluster checks are stranded.
func (d *dispatcher) reportMissingCLCRunnersIssue(strandedChecks int) {
	issue, err := (&missingclcrunners.MissingCLCRunnersIssue{}).BuildIssue(map[string]string{
		"pending_checks": strconv.Itoa(strandedChecks),
	})
	if err != nil {
		log.Warnf("Failed to build missing cluster check runners health issue: %v", err)
		return
	}
	// Scope the instance id to this cluster (BuildIssue sets the bare constant).
	issue.Id = d.missingRunnersIssueID()

	if err := d.healthPlatform.ReportIssue(issue); err != nil {
		log.Warnf("Failed to report missing cluster check runners health issue: %v", err)
		return
	}
	// Remember what we reported this term. ReportIssue is async, so this id may not
	// be in the store's active-id index yet at cleanup time; tracking it ensures a
	// resolve is still queued (and, being FIFO, applied after the report).
	d.reportedMissingRunnerIDs[issue.Id] = struct{}{}
}

// resolveMissingCLCRunnersIssue clears the issue, resolving the union of the
// store's active ids for this type and the ids this leader reported this term.
// Active ids are looked up by name (not a recomputed id) so a changed cluster
// identity can't orphan a stale id; the reported ids cover reports still queued
// in the async store that have not reached the active-id index yet. No-op when
// both sets are empty.
func (d *dispatcher) resolveMissingCLCRunnersIssue() {
	if d.healthPlatform == nil {
		return
	}
	ids := make(map[string]struct{})
	for _, id := range d.healthPlatform.GetActiveIssueIDsByIssueName(missingclcrunners.IssueName) {
		ids[id] = struct{}{}
	}
	for id := range d.reportedMissingRunnerIDs {
		ids[id] = struct{}{}
	}
	for id := range ids {
		// In-process callers ignore the queue-full error (nothing to retry); a
		// subsequent tick re-attempts resolution if the issue is still active.
		_ = d.healthPlatform.ResolveIssue(id)
	}
	clear(d.reportedMissingRunnerIDs)
}
