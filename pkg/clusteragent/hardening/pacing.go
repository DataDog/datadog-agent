// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver

package hardening

import (
	"cmp"
	"fmt"
	"slices"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/types"
)

// pacing is how fast the leader changes one policy's Deployments in this cluster.
type pacing struct {
	// batch is how many Deployments the next batch marks.
	batch int
	// members are the Deployments of the current batch whose rollout has
	// not finished with the control on every pod.
	members map[types.UID]bool
	// inBatch is set from the start of a batch until its members settle.
	inBatch bool
	// reverted is set when the leader reverted a Deployment during the batch.
	reverted bool
	// changed holds when the leader changed a template for the policy, over the last hour.
	changed []time.Time
	// lastEligibilityCheck is the Deployment key where the paused scan stopped.
	lastEligibilityCheck string
	// requeued is set when the leader unmarked a Deployment whose rollout ran
	// without the control, since the last batch ended. requeuedAt is when it
	// last did, which lastRequeue describes.
	requeued    bool
	requeuedAt  time.Time
	lastRequeue string
	// ponytail: misses are in memory, so a new leader requeues up to two
	// more first batches before it pauses.
	misses misses
}

// requeueWait is how long the leader marks nothing more for a policy after
// a rollout ran without the control: it spans a Cluster Agent restart and a
// Remote Config poll, so the webhook has the policy when the leader marks again.
const requeueWait = 10 * time.Minute

// misses are the batches with a rollout that ran without the control, since
// the team last added the cluster at addedAt.
type misses struct {
	addedAt time.Time
	// batch is set when the current batch has one, and previous when the
	// batch before it had one.
	batch, previous bool
	// pause is why the cluster is paused once two batches in a row had one.
	pause string
}

// passSummary is what one pass over a policy's marked Deployments found.
type passSummary struct {
	// degraded describes the first Deployment that failed after its rollout
	// succeeded and after the cluster was added, or is empty.
	degraded string
	// reverts counts the rollouts reverted during the pass, which the
	// Deployments it started from do not record yet.
	reverts int
	// requeued tracks the Deployments requeued during the pass, which the
	// listed copies still show marked.
	requeued map[types.UID]bool
}

func (c *Controller) pacingFor(p *Policy) *pacing {
	pc, ok := c.pacing[p.ID]
	if !ok {
		pc = &pacing{batch: p.Limits.FirstBatch, members: map[types.UID]bool{}}
		c.pacing[p.ID] = pc
	}
	return pc
}

// hourlyLeft returns how many more templates the leader may change this hour.
func (pc *pacing) hourlyLeft(p *Policy, now time.Time) int {
	pc.changed = slices.DeleteFunc(pc.changed, func(t time.Time) bool { return now.Sub(t) >= time.Hour })
	return max(0, p.Limits.HourlyCap-len(pc.changed))
}

// onRevert sends the leader back to small batches.
func (pc *pacing) onRevert(p *Policy, d *appsv1.Deployment) {
	pc.reverted = true
	pc.batch = p.Limits.FirstBatch
	delete(pc.members, d.UID)
}

// onMiss sends the leader back to small batches after it requeued d, whose
// rollout ran without the control, and holds marking for requeueWait.
// Only a member of the current batch counts toward the pause: the leader
// cannot tell which batch, if any, another Deployment's rollout came from.
func (pc *pacing) onMiss(p *Policy, d *appsv1.Deployment, why string, now time.Time) {
	if pc.members[d.UID] {
		pc.missesFor(p).batch = true
	}
	pc.requeued, pc.requeuedAt = true, now
	pc.lastRequeue = fmt.Sprintf("%s: %s", key(d), why)
	pc.batch = p.Limits.FirstBatch
	delete(pc.members, d.UID)
}

// missesFor returns pc's misses since the team last added the cluster, which
// re-adding it forgets.
func (pc *pacing) missesFor(p *Policy) *misses {
	if !pc.misses.addedAt.Equal(p.cluster.AddedAt) {
		pc.misses = misses{addedAt: p.cluster.AddedAt}
	}
	return &pc.misses
}

// endBatch grows the next batch, unless the leader reverted or requeued a
// Deployment meanwhile. Two batches in a row with a member requeued pause the
// cluster, as the webhook is then unlikely to catch up.
func (pc *pacing) endBatch(p *Policy) {
	m := pc.missesFor(p)
	if m.batch && m.previous {
		m.pause = "two batches in a row had a rollout without the control, last " + pc.lastRequeue
	}
	if !pc.reverted && !pc.requeued {
		pc.batch = min(2*pc.batch, p.Limits.HourlyCap)
	}
	m.previous, m.batch = m.batch, false
	pc.inBatch, pc.reverted, pc.requeued = false, false, false
}

// settle drops the batch members whose rollout finished with the control on
// every pod, or that the policy no longer marks. Once none is left, the batch ends.
func (c *Controller) settle(p *Policy, pc *pacing, deployments []*appsv1.Deployment) {
	for _, d := range deployments {
		if !pc.members[d.UID] {
			continue
		}
		containers := ParseMarks(d.Spec.Template.Annotations[PoliciesAnnotation])[p.ID]
		if len(containers) == 0 {
			delete(pc.members, d.UID)
		}
	}
	present := map[types.UID]bool{}
	for _, d := range deployments {
		present[d.UID] = true
	}
	for uid := range pc.members {
		if !present[uid] {
			delete(pc.members, uid)
		}
	}
	if pc.inBatch && len(pc.members) == 0 {
		pc.endBatch(p)
	}
}

// markWait returns why the leader marks no new Deployment for p with exc
// now, or "".
func (c *Controller) markWait(p *Policy, pc *pacing, exc *ExceptionSet, sum *passSummary, deployments, candidates []*appsv1.Deployment, now time.Time) string {
	if len(candidates) == 0 && len(sum.requeued) == 0 {
		c.setPaused(p, "")
		return "no Deployment left to mark"
	}
	paused := cmp.Or(pauseReason(p, deployments, sum), pc.missesFor(p).pause)
	c.setPaused(p, paused)
	switch {
	case paused != "":
		return "paused: " + paused
	case p.refused != nil:
		return p.refused.Error()
	case exc == nil:
		return fmt.Sprintf("every shard of an exceptions generation of at least %d", p.MinExceptionsGeneration)
	case exc.refused != nil:
		return exc.refused.Error()
	case now.Sub(c.firstSeen[p.ID]) < c.syncWait:
		return "every Cluster Agent replica to load the policy"
	case now.Sub(pc.requeuedAt) < requeueWait:
		return "the webhook to recover, after " + pc.lastRequeue
	case len(pc.members) > 0:
		return "the current batch to finish its rollouts"
	case pc.hourlyLeft(p, now) == 0:
		return "the hourly cap"
	}
	return ""
}

// pauseReason returns why the cluster is paused for p, or "". Only reverts
// and failures since the team last added the cluster count, so re-adding a
// paused cluster resumes it.
func pauseReason(p *Policy, deployments []*appsv1.Deployment, sum *passSummary) string {
	reverts := sum.reverts
	for _, d := range deployments {
		reverts += revertsSince(parseExclusions(d.Annotations[ExcludedAnnotation]), p.ID, p.cluster.AddedAt)
	}
	if reverts >= p.Limits.PauseThreshold {
		return fmt.Sprintf("%d rollouts were reverted since the cluster was added at %s", reverts, p.cluster.AddedAt.Format(time.RFC3339))
	}
	return sum.degraded
}
