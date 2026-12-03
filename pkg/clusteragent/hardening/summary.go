// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver

package hardening

import (
	"slices"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/types"
)

// snapshotPolicies returns the policies for a pass to reconcile, and reports
// them as they were then: Remote Config may update the Store meanwhile.
func (c *Controller) snapshotPolicies() []*Policy {
	c.events.policies, c.events.configs = c.store.snapshot()
	return c.events.policies
}

// listedPolicies maps the id of each policy of the pass that lists this cluster to it.
func (c *Controller) listedPolicies() map[string]*Policy {
	listed := map[string]*Policy{}
	for _, p := range c.events.policies {
		if p.Listed() {
			listed[p.ID] = p
		}
	}
	return listed
}

// setProgress records what p's pass over deployments found once it
// completed: the Deployments left to harden, including the requeued ones
// that the listed copies still show marked, the exceptions generation it
// used, why this Cluster Agent refuses the policy or that generation, and
// why the pass marked nothing, if it did not.
func (c *Controller) setProgress(p *Policy, exc *ExceptionSet, deployments []*appsv1.Deployment, pc *pacing, requeued map[types.UID]bool, notMarking string) {
	pr := progress{
		completedAt: c.now(), configs: c.events.configs, left: c.leftToHarden(p, exc, deployments, pc, requeued),
		refused: errorString(p.refused), notMarking: notMarking,
	}
	if exc != nil {
		pr.generation = exc.Generation
		if pr.refused == "" {
			pr.refused = errorString(exc.refused)
		}
	}
	if pr.left == 0 {
		c.setPaused(p, "")
	}
	pr.pacing = c.pacingProgress(p, pc)
	c.events.progress[p.ID] = pr
}

// leftToHarden counts remaining candidates outside the policy's current batch,
// including Deployments it just requeued and candidates touched by other policies.
// While preflight cannot tell, every unmarked Deployment is a candidate.
func (c *Controller) leftToHarden(p *Policy, exc *ExceptionSet, deployments []*appsv1.Deployment, pc *pacing, requeued map[types.UID]bool) int {
	n := len(requeued)
	for _, d := range deployments {
		if optedOut(d) || pc.members[d.UID] || requeued[d.UID] {
			continue
		}
		if !preflightable(p, exc) {
			if len(ParseMarks(d.Spec.Template.Annotations[PoliciesAnnotation])[p.ID]) == 0 {
				n++
			}
			continue
		}
		if containers, _ := c.candidateTargets(p, exc, d); len(c.withoutNewlyExcluded(p, d, containers)) > 0 {
			n++
		}
	}
	return n
}

// pacingProgress returns p's pause and pacing now.
func (c *Controller) pacingProgress(p *Policy, pc *pacing) pacingProgress {
	reason, paused := c.events.pauses[p.ID]
	return pacingProgress{
		paused: paused, pauseReason: reason,
		batch: pc.batch, members: len(pc.members), changesLastHour: pc.changesSince(c.now().Add(-time.Hour)),
	}
}

func errorString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// pruneSummaries forgets what it recorded about policies that no longer list this cluster.
func (c *Controller) pruneSummaries(listed map[string]*Policy) {
	for id := range c.events.progress {
		if listed[id] == nil {
			delete(c.events.progress, id)
		}
	}
	for id := range c.events.sent {
		if listed[id] == nil {
			delete(c.events.sent, id)
		}
	}
	for id := range c.events.completed {
		if listed[id] == nil {
			delete(c.events.completed, id)
		}
	}
}

func (c *Controller) sendClusterEvents(hourly bool) {
	for _, p := range c.events.policies {
		if !p.Listed() {
			continue
		}
		pr, completed := c.events.progress[p.ID]
		if completed {
			c.events.completed[p.ID] = c.clusterEvent(p, pr)
		}
		event := c.events.completed[p.ID]
		if event == nil || (!hourly && !clusterStatusChanged(c.events.sent[p.ID], event)) {
			continue
		}
		if c.events.send(event) {
			c.events.sent[p.ID] = event
		} else {
			delete(c.events.sent, p.ID)
		}
	}
}

func clusterStatusChanged(previous, current *clusterEvent) bool {
	return previous == nil || previous.policyRef != current.policyRef || previous.State != current.State ||
		previous.ExceptionsGeneration != current.ExceptionsGeneration || previous.Refused != current.Refused ||
		previous.Paused != current.Paused || previous.PauseReason != current.PauseReason ||
		(previous.LeftToHarden == 0) != (current.LeftToHarden == 0)
}

func (c *Controller) clusterEvent(p *Policy, pr progress) *clusterEvent {
	statuses := map[string]int{}
	for k, e := range c.events.deployments {
		if k.policy == p.ID {
			statuses[e.Status]++
		}
	}
	reason, paused := c.events.pauses[p.ID]
	return &clusterEvent{
		eventHeader:          c.header(eventTypeCluster, pr.completedAt),
		policyRef:            refTo(p),
		State:                p.State,
		Statuses:             statuses,
		LeftToHarden:         pr.left,
		Paused:               paused,
		PauseReason:          reason,
		ExceptionsGeneration: pr.generation,
		Refused:              pr.refused,
	}
}

// withoutNewlyExcluded removes from containers those this leader just
// recorded that p no longer hardens on d, which the listed copy of d does not
// show yet. A restored status comes from that copy, which targets reads.
func (c *Controller) withoutNewlyExcluded(p *Policy, d *appsv1.Deployment, containers []string) []string {
	e, ok := c.events.deployments[statusKey{p.ID, key(d)}]
	if !ok || e.restored || e.DeploymentUID != d.UID || e.Reason == webhookMissedReason || (e.Status != ReasonRolledBack && e.Status != ReasonRemoved) {
		return containers
	}
	if len(e.Containers) == 0 {
		return nil
	}
	return slices.DeleteFunc(slices.Clone(containers), func(ctr string) bool { return slices.Contains(e.Containers, ctr) })
}
