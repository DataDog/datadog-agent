// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver

package hardening

import (
	"slices"

	appsv1 "k8s.io/api/apps/v1"
)

// snapshotPolicies returns the policies for a pass to reconcile, and reports
// them as they were then: Remote Config may update the Store meanwhile.
func (c *Controller) snapshotPolicies() []*Policy {
	c.events.policies = c.store.Policies()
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
// used, and why this Cluster Agent refuses the policy or that generation.
func (c *Controller) setProgress(p *Policy, exc *ExceptionSet, deployments []*appsv1.Deployment, pc *pacing, requeued int) {
	pr := progress{completedAt: c.now(), left: c.leftToHarden(p, exc, deployments, pc) + requeued, refused: errorString(p.refused)}
	if exc != nil {
		pr.generation = exc.Generation
		if pr.refused == "" {
			pr.refused = errorString(exc.refused)
		}
	}
	c.events.progress[p.ID] = pr
}

// leftToHarden counts the Deployments that p neither marks nor has in its
// batch, and that have a container p would still harden. It reads p's own
// outcomes, not which Deployments another policy changed during the pass.
// While no exceptions generation is complete, it cannot tell, so it counts
// every unmarked Deployment.
func (c *Controller) leftToHarden(p *Policy, exc *ExceptionSet, deployments []*appsv1.Deployment, pc *pacing) int {
	n := 0
	for _, d := range deployments {
		if optedOut(d) || pc.members[d.UID] || len(ParseMarks(d.Spec.Template.Annotations[PoliciesAnnotation])[p.ID]) > 0 {
			continue
		}
		if exc == nil {
			n++
			continue
		}
		if gen, rejected := c.rejected[rejectionKey{p.ID, d.UID}]; rejected && gen == d.Generation {
			continue
		}
		if containers, _ := c.targets(p, exc, d); len(c.withoutNewlyExcluded(p, d, containers)) > 0 {
			n++
		}
	}
	return n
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
	// A policy that lists this cluster again checks its rejected Deployments again.
	for k := range c.rejected {
		if listed[k.policy] == nil {
			delete(c.rejected, k)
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
		previous.Paused != current.Paused || previous.PauseReason != current.PauseReason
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
