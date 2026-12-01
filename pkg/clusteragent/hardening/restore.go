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

// restoreExclusions reports again each Exclusion of a listed policy that an
// earlier leader recorded in a Deployment's excluded annotation (rolled_back
// or removed), unless this leader holds another status for that Deployment
// and policy. Statuses are in memory, so without this a leader change would
// drop them.
func (c *Controller) restoreExclusions(deployments []*appsv1.Deployment) {
	listed := c.listedPolicies()
	for _, d := range deployments {
		byPolicy := exclusionsByPolicy(d, listed)
		for id, p := range listed {
			c.restoreExclusion(p, d, byPolicy[id])
		}
	}
}

// exclusionsByPolicy returns the rolled_back and removed Exclusions of each
// listed policy in d's annotation, oldest first.
func exclusionsByPolicy(d *appsv1.Deployment, listed map[string]*Policy) map[string][]Exclusion {
	byPolicy := map[string][]Exclusion{}
	for _, e := range parseExclusions(d.Annotations[ExcludedAnnotation]) {
		if listed[e.Policy] != nil && (e.Reason == ReasonRolledBack || e.Reason == ReasonRemoved) {
			byPolicy[e.Policy] = append(byPolicy[e.Policy], e)
		}
	}
	for _, list := range byPolicy {
		slices.SortStableFunc(list, func(a, b Exclusion) int { return a.At.Compare(b.At) })
	}
	return byPolicy
}

// restoreExclusion reports d's Exclusions for p, one event each, unless the
// leader recorded a status for them itself. The newest stands for d's status
// for p, so that the cluster event counts d once. It forgets a restored
// status once the annotation no longer records any.
func (c *Controller) restoreExclusion(p *Policy, d *appsv1.Deployment, exclusions []Exclusion) {
	k := statusKey{p.ID, key(d)}
	current, held := c.events.deployments[k]
	switch {
	case held && !current.restored:
		return
	case len(exclusions) == 0:
		if held {
			c.forget(k)
		}
		return
	}
	events := make([]*deploymentEvent, 0, len(exclusions))
	for _, e := range exclusions {
		restored := c.newDeploymentEvent(refTo(p), d, e.Containers, e.Reason, "", e.At)
		restored.restored = true
		events = append(events, restored)
	}
	newest := events[len(events)-1]
	c.status[k] = newest.Status
	c.events.put(k, newest, events[:len(events)-1], c.now())
}
