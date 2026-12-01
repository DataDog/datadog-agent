// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver

package hardening

import (
	"time"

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

// setProgress records what p's pass found: the Deployments left to harden,
// the exceptions generation it used, and why this Cluster Agent refuses the
// policy or that generation.
func (c *Controller) setProgress(p *Policy, exc *ExceptionSet, candidates []*appsv1.Deployment) {
	pr := progress{left: c.leftToHarden(p, exc, candidates), refused: errorString(p.refused)}
	if exc != nil {
		pr.generation = exc.Generation
		if pr.refused == "" {
			pr.refused = errorString(exc.refused)
		}
	}
	c.events.progress[p.ID] = pr
}

// leftToHarden counts the candidates with a container p would still harden.
// It counts them all while no exceptions generation is complete.
func (c *Controller) leftToHarden(p *Policy, exc *ExceptionSet, candidates []*appsv1.Deployment) int {
	if exc == nil {
		return len(candidates)
	}
	n := 0
	for _, d := range candidates {
		if gen, rejected := c.rejected[rejectionKey{p.ID, d.UID}]; rejected && gen == d.Generation {
			continue
		}
		if containers, _ := c.targets(p, exc, d); len(containers) > 0 {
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
	for id := range c.events.pending {
		if listed[id] == nil {
			delete(c.events.pending, id)
		}
	}
}

// sendClusterEvents sends the cluster event of each policy that lists this
// cluster, when it is new to this leader, its version or its pause changed,
// or hourly is set. One the forwarder refuses goes again on the next pass.
func (c *Controller) sendClusterEvents(hourly bool, now time.Time) {
	for _, p := range c.events.policies {
		if !p.Listed() {
			continue
		}
		sent, ok := c.events.sent[p.ID]
		if !hourly && ok && sent == p.rcVersion && !c.events.pending[p.ID] {
			continue
		}
		if c.events.send(c.clusterEvent(p, now)) {
			c.events.sent[p.ID] = p.rcVersion
			delete(c.events.pending, p.ID)
		} else {
			delete(c.events.sent, p.ID)
		}
	}
}

func (c *Controller) clusterEvent(p *Policy, now time.Time) *clusterEvent {
	statuses := map[string]int{}
	for k, e := range c.events.deployments {
		if k.policy == p.ID {
			statuses[e.Status]++
		}
	}
	pr := c.events.progress[p.ID]
	if !p.Active() {
		pr = progress{refused: errorString(p.refused)}
	}
	reason, paused := c.events.pauses[p.ID]
	return &clusterEvent{
		eventHeader:          c.header(eventTypeCluster, now),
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
