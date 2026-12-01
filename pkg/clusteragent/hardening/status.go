// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver

package hardening

import (
	"context"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// statusKey is a policy and a Deployment, or the cluster when deployment is empty.
type statusKey struct {
	policy     string
	deployment string
}

// report records one of the Deployment statuses the RFC defines (rejected,
// applied, rolled_back, degraded, removed, exempted), and sends it when it changed.
func (c *Controller) report(policy string, d *appsv1.Deployment, status, reason string) {
	k := statusKey{policy, key(d)}
	if !c.record(k, status, reason) {
		return
	}
	e := c.deploymentEvent(policy, d, status, reason)
	c.events.deployments[k] = e
	c.events.send(e)
}

// setPaused reports the cluster paused for p, or resumed once reason is empty.
func (c *Controller) setPaused(p *Policy, reason string) {
	k := statusKey{policy: p.ID}
	if reason == "" {
		if _, ok := c.status[k]; ok {
			delete(c.status, k)
			emit(k, "resumed")
			c.events.setPause(p.ID, "")
		}
		return
	}
	if c.record(k, "paused", reason) {
		c.events.setPause(p.ID, reason)
	}
}

// record sets k's status and reports whether it changed.
func (c *Controller) record(k statusKey, status, reason string) bool {
	if reason != "" {
		status += ": " + reason
	}
	if c.status[k] == status {
		return false
	}
	c.status[k] = status
	emit(k, status)
	return true
}

func (c *Controller) clearStatus(policy string, d *appsv1.Deployment) {
	c.forget(statusKey{policy, key(d)})
}

func (c *Controller) forget(k statusKey) {
	delete(c.status, k)
	delete(c.events.deployments, k)
	if k.deployment == "" {
		delete(c.events.pauses, k.policy)
	}
}

// setLeft records how many Deployments p has left to harden.
func (c *Controller) setLeft(p *Policy, n int) {
	c.events.left[p.ID] = n
}

func emit(k statusKey, status string) {
	if k.deployment == "" {
		log.Infof("hardening policy %s: cluster %s", k.policy, status)
		return
	}
	log.Infof("hardening policy %s on %s: %s", k.policy, k.deployment, status)
}

// heartbeat sends a policy's cluster event when its version or its pause
// changed. Every heartbeatPeriod, it also sends every status again, every
// policy's cluster event and the readiness event, in one go.
func (c *Controller) heartbeat(ctx context.Context, deployments []*appsv1.Deployment, now time.Time) {
	hourly := now.Sub(c.lastHeartbeat) >= heartbeatPeriod
	if hourly {
		c.lastHeartbeat = now
		c.pruneStatuses(deployments)
		c.resendDeployments(now)
		c.sendReadiness(ctx, now)
	}
	c.sendClusterEvents(hourly, now)
	c.events.logDrops()
}

// pruneStatuses forgets the statuses of Deployments that are gone, and of
// policies that no longer list this cluster.
func (c *Controller) pruneStatuses(deployments []*appsv1.Deployment) {
	uids := make(map[string]types.UID, len(deployments))
	for _, d := range deployments {
		uids[key(d)] = d.UID
	}
	listed := map[string]bool{}
	for _, p := range c.store.Policies() {
		listed[p.ID] = p.Listed()
	}
	for k := range c.status {
		if !listed[k.policy] || (k.deployment != "" && !c.stillExists(k, uids)) {
			c.forget(k)
		}
	}
}

// stillExists reports whether k's Deployment is still the one its status is about.
func (c *Controller) stillExists(k statusKey, uids map[string]types.UID) bool {
	uid, ok := uids[k.deployment]
	e := c.events.deployments[k]
	return ok && (e == nil || e.DeploymentUID == uid)
}

func (c *Controller) resendDeployments(now time.Time) {
	for _, e := range c.events.deployments {
		e.Date = now
		c.events.send(e)
	}
}

// sendClusterEvents sends the cluster event of each policy that lists this
// cluster, when it is new to this leader, its version or its pause changed,
// or hourly is set.
func (c *Controller) sendClusterEvents(hourly bool, now time.Time) {
	for _, p := range c.store.Policies() {
		if !p.Listed() {
			continue
		}
		sent, ok := c.events.sent[p.ID]
		if !hourly && ok && sent == p.rcVersion && !c.events.pending[p.ID] {
			continue
		}
		c.events.send(c.clusterEvent(p, now))
		c.events.sent[p.ID] = p.rcVersion
		delete(c.events.pending, p.ID)
	}
}

func (c *Controller) clusterEvent(p *Policy, now time.Time) *clusterEvent {
	statuses := map[string]int{}
	for k, e := range c.events.deployments {
		if k.policy == p.ID {
			statuses[e.Status]++
		}
	}
	reason, paused := c.events.pauses[p.ID]
	e := &clusterEvent{
		eventHeader: c.header(eventTypeCluster, now),
		policyRef:   refTo(p),
		State:       p.State,
		Statuses:    statuses,
		Paused:      paused,
		PauseReason: reason,
	}
	if p.Active() {
		e.LeftToHarden = c.events.left[p.ID]
	}
	if exc, ok := c.store.Exceptions(p.Control, p.MinExceptionsGeneration); ok {
		e.ExceptionsGeneration = exc.Generation
	}
	return e
}

func (c *Controller) deploymentEvent(policy string, d *appsv1.Deployment, status, reason string) *deploymentEvent {
	now := c.now()
	ref := policyRef{PolicyID: policy}
	if p, ok := c.store.Policy(policy); ok {
		ref = refTo(p)
	}
	return &deploymentEvent{
		eventHeader:   c.header(eventTypeDeployment, now),
		policyRef:     ref,
		Namespace:     d.Namespace,
		Deployment:    d.Name,
		DeploymentUID: d.UID,
		Containers:    ParseMarks(d.Spec.Template.Annotations[PoliciesAnnotation])[policy],
		Status:        status,
		Reason:        reason,
		Since:         now,
	}
}

func refTo(p *Policy) policyRef {
	return policyRef{PolicyID: p.ID, PolicyVersion: p.rcVersion, Control: p.Control}
}

func (c *Controller) header(eventType string, now time.Time) eventHeader {
	return eventHeader{
		EventType:   eventType,
		Date:        now,
		ClusterID:   c.store.ClusterID(),
		ClusterName: c.events.ClusterName,
		Env:         c.events.Env,
	}
}
