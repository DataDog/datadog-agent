// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver

package hardening

import (
	appsv1 "k8s.io/api/apps/v1"
)

// restoreExclusions gives each Deployment that an earlier leader rolled back
// or found removed for a listed policy its status again, from its excluded
// annotation, unless this leader holds another status for them. Statuses are
// in memory, so without this a leader change would drop them.
func (c *Controller) restoreExclusions(deployments []*appsv1.Deployment) {
	policies := map[string]*Policy{}
	for _, p := range c.store.Policies() {
		if p.Listed() {
			policies[p.ID] = p
		}
	}
	for _, d := range deployments {
		latest := latestExclusions(d, policies)
		for id, p := range policies {
			c.restoreExclusion(p, d, latest[id])
		}
	}
}

// latestExclusions returns the newest Exclusion of each policy in d's annotation.
func latestExclusions(d *appsv1.Deployment, policies map[string]*Policy) map[string]*Exclusion {
	latest := map[string]*Exclusion{}
	exclusions := parseExclusions(d.Annotations[ExcludedAnnotation])
	for i, e := range exclusions {
		if _, listed := policies[e.Policy]; !listed || (e.Reason != ReasonRolledBack && e.Reason != ReasonRemoved) {
			continue
		}
		if prev := latest[e.Policy]; prev == nil || !e.At.Before(prev.At) {
			latest[e.Policy] = &exclusions[i]
		}
	}
	return latest
}

// restoreExclusion sets d's status for p from e, unless the leader recorded a
// status for them itself. It forgets a restored status once the annotation no
// longer records one (e is nil).
func (c *Controller) restoreExclusion(p *Policy, d *appsv1.Deployment, e *Exclusion) {
	k := statusKey{p.ID, key(d)}
	current, held := c.events.deployments[k]
	switch {
	case held && !current.restored:
		return
	case e == nil:
		if held {
			c.forget(k)
		}
		return
	}
	restored := c.newDeploymentEvent(refTo(p), d, e.Containers, e.Reason, "", e.At)
	restored.restored = true
	c.status[k] = e.Reason
	c.events.setDeployment(k, restored)
}
