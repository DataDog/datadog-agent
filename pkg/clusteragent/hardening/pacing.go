// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver

package hardening

import (
	"cmp"
	"fmt"
	"maps"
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
	// changed holds when leaders changed a template for the policy over the
	// last hour: each change this leader made, and the last change of each
	// Deployment that another leader recorded on it.
	changed []time.Time
	// lastEligibilityCheck is the Deployment key where the paused scan stopped.
	lastEligibilityCheck string
	// known maps a Deployment to the time of its last change that changed
	// holds, so that a change is counted once.
	known map[types.UID]time.Time
	// adopted are the members of another leader's batch.
	adopted map[types.UID]bool
	// warmUntil is when a new pacing may change templates: until then, the
	// Deployment informer may not show another leader's last changes yet.
	warmUntil time.Time
	// addedAt is the cluster's added_at that the pacing started from.
	addedAt time.Time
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

// removalChecksPerPass bounds the ReplicaSet histories that a pass over a
// policy reads to find removed marks, failed reads included, as a rollback
// leaves nothing else to tell them by.
const removalChecksPerPass = 20

// pacingFor returns p's pacing, with the changes other leaders recorded on
// deployments adopted. A new leader starts from the first batch, and so does
// the team adding the cluster again.
func (c *Controller) pacingFor(p *Policy, deployments []*appsv1.Deployment, now time.Time) *pacing {
	var addedAt time.Time
	if p.Listed() {
		addedAt = p.cluster.AddedAt
	}
	pc, ok := c.pacing[p.ID]
	switch {
	case !ok:
		pc = &pacing{
			batch: p.Limits.FirstBatch, members: map[types.UID]bool{}, known: map[types.UID]time.Time{}, adopted: map[types.UID]bool{},
			warmUntil: now.Add(c.syncWait), addedAt: addedAt,
		}
		c.pacing[p.ID] = pc
	case !pc.addedAt.Equal(addedAt):
		pc.resume(p, addedAt)
	}
	pc.adopt(p, deployments, now)
	return pc
}

// resume starts again from the first batch, once the batch in flight ends.
// That batch is then like another leader's: its misses count toward no pause.
func (pc *pacing) resume(p *Policy, addedAt time.Time) {
	pc.addedAt = addedAt
	pc.batch = p.Limits.FirstBatch
	pc.inBatch, pc.reverted, pc.requeued = false, false, false
	for uid := range pc.members {
		pc.adopted[uid] = true
	}
}

// adopt counts the changes for p that deployments record over the last hour
// and that this leader neither made nor adopted: another leader made them. It
// takes those that p marks as members, of another leader's batch, which
// settle drops once their rollout has finished. It adopts them on every pass,
// as the Deployment informer may lag behind a leader change. A person who
// pauses a rollout releases it from that batch, since it would hold it until
// they resume it.
func (pc *pacing) adopt(p *Policy, deployments []*appsv1.Deployment, now time.Time) {
	maps.DeleteFunc(pc.known, func(_ types.UID, at time.Time) bool { return now.Sub(at) >= time.Hour })
	maps.DeleteFunc(pc.adopted, func(uid types.UID, _ bool) bool { return !pc.members[uid] })
	for _, d := range deployments {
		if pc.adopted[d.UID] && d.Spec.Paused {
			delete(pc.members, d.UID)
			delete(pc.adopted, d.UID)
		}
		at, ok := parseChanged(d.Annotations[ChangedAnnotation])[p.ID]
		if !ok || now.Sub(at) >= time.Hour || !at.After(pc.known[d.UID]) {
			continue
		}
		pc.known[d.UID] = at
		pc.changed = append(pc.changed, at)
		if !d.Spec.Paused && len(ParseMarks(d.Spec.Template.Annotations[PoliciesAnnotation])[p.ID]) > 0 {
			pc.members[d.UID], pc.adopted[d.UID] = true, true
		}
	}
}

// count counts a change this leader made to d now toward the hourly cap.
func (pc *pacing) count(d *appsv1.Deployment, now time.Time) {
	pc.changed = append(pc.changed, now)
	pc.known[d.UID] = now
}

// hourlyLeft returns how many more templates the leader may change this hour.
func (pc *pacing) hourlyLeft(p *Policy, now time.Time) int {
	if now.Before(pc.warmUntil) {
		return 0
	}
	pc.changed = slices.DeleteFunc(pc.changed, func(t time.Time) bool { return now.Sub(t) >= time.Hour })
	return max(0, p.Limits.HourlyCap-len(pc.changed))
}

// changesSince counts the changes toward the hourly cap made after t.
func (pc *pacing) changesSince(t time.Time) int {
	n := 0
	for _, at := range pc.changed {
		if at.After(t) {
			n++
		}
	}
	return n
}

// onRevert sends the leader back to small batches.
func (pc *pacing) onRevert(p *Policy, d *appsv1.Deployment) {
	pc.reverted = true
	pc.batch = p.Limits.FirstBatch
	delete(pc.members, d.UID)
}

// onMiss sends the leader back to small batches after it requeued d, whose
// rollout ran without the control, and holds marking for requeueWait.
// Only a member of the leader's own current batch counts toward the pause:
// the leader cannot tell which batch, if any, another Deployment's rollout
// came from, and the streak of misses stays with the leader that saw it.
func (pc *pacing) onMiss(p *Policy, d *appsv1.Deployment, why string, now time.Time) {
	if pc.members[d.UID] && !pc.adopted[d.UID] {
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
	case now.Before(pc.warmUntil):
		return "the Deployments to show the changes of the previous leader"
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
