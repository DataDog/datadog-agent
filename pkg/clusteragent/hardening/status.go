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

	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// statusKey is a policy and a Deployment, or the cluster when deployment is empty.
type statusKey struct {
	policy     string
	deployment string
}

// report records one of the Deployment statuses the RFC defines (rejected,
// applied, rolled_back, degraded, removed, exempted) about the containers p
// marks on d, and sends it when it changed.
func (c *Controller) report(policy string, d *appsv1.Deployment, status, reason string) {
	c.reportContainers(policy, d, ParseMarks(d.Spec.Template.Annotations[PoliciesAnnotation])[policy], status, reason)
}

// reportContainers is report, about containers.
func (c *Controller) reportContainers(policy string, d *appsv1.Deployment, containers []string, status, reason string) {
	k := statusKey{policy, key(d)}
	if e, ok := c.events.deployments[k]; ok && e.DeploymentUID != d.UID {
		c.forget(k)
	}
	if !c.record(k, status, reason) {
		return
	}
	now := c.now()
	c.events.put(k, c.newDeploymentEvent(c.refFor(policy), d, containers, status, reason, now), now)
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
	c.events.forget(k)
}

// resetStatuses forgets every status and rejection when this replica is not
// the leader, so that it checks and reports every Deployment again once it
// leads: another leader may have changed them meanwhile.
func (c *Controller) resetStatuses() {
	if c.lastHeartbeat.IsZero() && len(c.status) == 0 && len(c.rejected) == 0 {
		return
	}
	clear(c.status)
	clear(c.rejected)
	c.events.reset()
	c.lastHeartbeat = time.Time{}
}

func emit(k statusKey, status string) {
	if k.deployment == "" {
		log.Infof("hardening policy %s: cluster %s", k.policy, status)
		return
	}
	log.Infof("hardening policy %s on %s: %s", k.policy, k.deployment, status)
}

// heartbeat ends a pass. It restores the statuses the excluded annotations
// record, then sends a policy's cluster event when its version or its pause
// changed, the statuses it restored, and those the forwarder refused before.
// Every heartbeatPeriod, starting with the leader's first pass, it sends
// every status again and every policy's cluster event. Cluster events go
// first, so that a burst of statuses cannot crowd them out.
func (c *Controller) heartbeat(deployments []*appsv1.Deployment, now time.Time) {
	c.pruneStatuses(deployments)
	restored := c.restoreExclusions(deployments)
	hourly := now.Sub(c.lastHeartbeat) >= heartbeatPeriod
	if hourly {
		c.lastHeartbeat = now
	}
	c.sendClusterEvents(hourly, now)
	if hourly {
		c.resendDeployments(now)
	} else {
		c.sendRestored(restored, now)
		c.retryUnsent(now)
	}
	c.events.endPass()
}

func (c *Controller) sendRestored(keys []statusKey, now time.Time) {
	for _, k := range keys {
		c.events.fresh[k] = true
		c.events.sendKey(k, now)
	}
}

// pruneStatuses forgets the statuses of Deployments that are gone, and of
// policies that no longer list this cluster.
func (c *Controller) pruneStatuses(deployments []*appsv1.Deployment) {
	uids := make(map[string]types.UID, len(deployments))
	for _, d := range deployments {
		uids[key(d)] = d.UID
	}
	listed := c.listedPolicies()
	for k := range c.status {
		if listed[k.policy] == nil || (k.deployment != "" && !c.stillExists(k, uids)) {
			c.forget(k)
		}
	}
	c.pruneSummaries(listed)
}

// stillExists reports whether k's Deployment is still the one its status is about.
func (c *Controller) stillExists(k statusKey, uids map[string]types.UID) bool {
	uid, ok := uids[k.deployment]
	e := c.events.deployments[k]
	return ok && (e == nil || e.DeploymentUID == uid)
}

func (c *Controller) resendDeployments(now time.Time) {
	for k := range c.events.deployments {
		if !c.events.fresh[k] {
			c.events.sendKey(k, now)
		}
	}
}

// retryUnsent sends again the events the forwarder refused. The key's status
// goes last, so that it stays its latest event even when only an older
// Exclusion was refused.
func (c *Controller) retryUnsent(now time.Time) {
	for k, events := range c.events.unsent {
		if c.events.fresh[k] {
			continue
		}
		if status := c.events.deployments[k]; events[len(events)-1] != status {
			events = append(slices.Clone(events), status)
		}
		c.events.sendEvents(k, events, now)
	}
}

func (c *Controller) newDeploymentEvent(ref policyRef, d *appsv1.Deployment, containers []string, status, reason string, since time.Time) *deploymentEvent {
	if containers == nil {
		containers = []string{}
	}
	return &deploymentEvent{
		eventHeader:   c.header(eventTypeDeployment, c.now()),
		policyRef:     ref,
		Namespace:     d.Namespace,
		Deployment:    d.Name,
		DeploymentUID: d.UID,
		Containers:    containers,
		Status:        status,
		Reason:        reason,
		Since:         since,
	}
}

func refTo(p *Policy) policyRef {
	return policyRef{PolicyID: p.ID, PolicyVersion: p.rcVersion, Control: p.Control}
}

// refFor returns the policy with this id as the current pass reconciles it.
func (c *Controller) refFor(id string) policyRef {
	for _, p := range c.events.policies {
		if p.ID == id {
			return refTo(p)
		}
	}
	return policyRef{PolicyID: id}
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
