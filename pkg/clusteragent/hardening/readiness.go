// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver

package hardening

import (
	"context"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/version"
)

// leaderPermissions are the cluster-wide verbs the leader uses.
var leaderPermissions = []authorizationv1.ResourceAttributes{
	{Group: "apps", Resource: "deployments", Verb: "get"},
	{Group: "apps", Resource: "deployments", Verb: "list"},
	{Group: "apps", Resource: "deployments", Verb: "watch"},
	{Group: "apps", Resource: "deployments", Verb: "patch"},
	{Group: "apps", Resource: "replicasets", Verb: "list"},
	{Group: "", Resource: "pods", Verb: "list"},
	{Group: "", Resource: "pods", Verb: "watch"},
}

// permission is whether the leader may use a verb, from a SelfSubjectAccessReview.
type permission struct {
	Group    string `json:"group"`
	Resource string `json:"resource"`
	Verb     string `json:"verb"`
	Allowed  bool   `json:"allowed"`
	// Error is set when the review itself failed, so Allowed says nothing.
	Error string `json:"error"`
}

// runReadiness sends the readiness event while this replica leads: as soon
// as it leads, then every heartbeatPeriod. It runs apart from reconcile,
// whose informers never sync without the list and watch verbs it checks.
func (c *Controller) runReadiness(ctx context.Context) {
	if c.events.Forwarder == nil {
		return
	}
	ticker := time.NewTicker(resyncPeriod)
	defer ticker.Stop()
	var last time.Time
	for {
		last = c.readinessTick(ctx, last)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// readinessTick sends the readiness event if this replica leads and last,
// when it last sent one, is a heartbeatPeriod ago. It returns when it last
// sent one while leading.
func (c *Controller) readinessTick(ctx context.Context, last time.Time) time.Time {
	if !c.isLeader() {
		return time.Time{}
	}
	now := c.now()
	if now.Sub(last) < heartbeatPeriod {
		return last
	}
	permissions := c.permissions(ctx)
	// Leadership may have moved during the reviews.
	if ctx.Err() != nil || !c.isLeader() {
		return last
	}
	logMissing(permissions)
	sent := c.events.send(&readinessEvent{
		eventHeader: c.header(eventTypeReadiness, now),
		// Only a leader with hardening enabled sends it.
		HardeningEnabled: true,
		AgentVersion:     version.AgentVersion,
		Permissions:      permissions,
	})
	if !sent {
		return last
	}
	return now
}

func (c *Controller) permissions(ctx context.Context) []permission {
	out := make([]permission, 0, len(leaderPermissions))
	for _, attrs := range leaderPermissions {
		review := &authorizationv1.SelfSubjectAccessReview{
			Spec: authorizationv1.SelfSubjectAccessReviewSpec{ResourceAttributes: &attrs},
		}
		p := permission{Group: attrs.Group, Resource: attrs.Resource, Verb: attrs.Verb}
		res, err := c.client.AuthorizationV1().SelfSubjectAccessReviews().Create(ctx, review, metav1.CreateOptions{})
		switch {
		case err != nil:
			c.metrics.countAPIError(opAccessReview, err)
			p.Error = err.Error()
		case !res.Status.Allowed && res.Status.EvaluationError != "":
			// The authorizer could not decide, which is not a denial.
			p.Error = res.Status.EvaluationError
		default:
			p.Allowed = res.Status.Allowed
		}
		out = append(out, p)
	}
	return out
}

func (p permission) String() string {
	if p.Group == "" {
		return p.Verb + " " + p.Resource
	}
	return p.Verb + " " + p.Resource + "." + p.Group
}

func logMissing(permissions []permission) {
	var missing []string
	for _, p := range permissions {
		if !p.Allowed && p.Error == "" {
			missing = append(missing, p.String())
		}
	}
	if len(missing) > 0 {
		log.Warnf("hardening: the Cluster Agent's leader lacks these permissions: %v", missing)
	}
}
