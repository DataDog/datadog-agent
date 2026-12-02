// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

// Package store provides the interface for the health platform store component.
// The store is the central state owner: it receives issue reports, owns the
// in-memory issue map, persists lifecycle state, and exposes the local
// /health-platform/issues HTTP endpoint.
package store

// team: fleet-remediation

import (
	"errors"

	healthplatformpayload "github.com/DataDog/agent-payload/v5/healthplatform"
)

// ErrQueueFull is returned by ReportIssue and ResolveIssue when the store's
// mutation queue is full, or the store is stopping, and the change was
// dropped. The drop is counted in the health_platform.operations_dropped
// telemetry counter. Nothing retries the change.
var ErrQueueFull = errors.New("health platform queue is full, change dropped")

// IssuesObserver holds the channels the store writes issue events into.
// It is the extension point for reactive integrations — e.g. an MCP server
// exposing issues to AI agents for proactive remediation.
type IssuesObserver struct {
	// ResolvedCh receives issues when they transition to RESOLVED, including
	// resolved issues recovered from persistence on startup.
	ResolvedCh chan *healthplatformpayload.Issue
}

// Component is the health platform store component interface.
// All methods have a caller return-time budget of less than 100 ms at p99,
// including when identity resolution or persistence is unavailable. Mutations
// must use bounded buffering and count dropped events on saturation rather than
// wait for queue space. The store implementation's stress tests enforce this
// contract; it does not bound eventual processing or persistence latency.
type Component interface {
	// RegisterIssuesObserver registers a state-change listener. Multiple observers
	// may be registered. Observers registered before OnStart also receive
	// resolved issues recovered from persistence on startup.
	RegisterIssuesObserver(obs IssuesObserver)

	// ReportIssue records a new or ongoing issue keyed by issue.Id. Two calls
	// with the same issue.Id update the same instance (state machine: new →
	// ongoing). issue.IssueName is used as the issue-type key for telemetry
	// and persistence. Call ResolveIssue to mark an issue as resolved.
	//
	// ReportIssue never blocks: it validates issue, queues a copy and returns,
	// so a query right after it may not reflect the report yet. Reports and
	// resolutions apply in call order. Returns an error on invalid input, or
	// ErrQueueFull when the queue is full and the report was dropped.
	ReportIssue(issue *healthplatformpayload.Issue) error

	// =========================================================================
	// Query Methods
	// =========================================================================

	// GetAllIssues returns the count and all active issues, indexed by IssueId.
	// The returned map contains deep copies; modifying it does not affect the store.
	GetAllIssues() (int, map[string]*healthplatformpayload.Issue)

	// GetIssue returns the active issue with the given IssueId, or nil if none.
	GetIssue(issueID string) *healthplatformpayload.Issue

	// =========================================================================
	// Resolve Methods
	// =========================================================================

	// ResolveIssue marks the issue with the given IssueId as resolved.
	// No-op if no such issue is currently active. Like ReportIssue, it queues
	// the change and returns without waiting for it to apply. It returns
	// ErrQueueFull when the queue is full, or the store is stopping, and the
	// resolution was dropped. The resolution is not retried, so the issue stays
	// active until it is resolved again.
	ResolveIssue(issueID string) error

	// ResolveAllIssues marks every active issue as resolved. Like ReportIssue,
	// it queues the change and returns without waiting for it to apply.
	ResolveAllIssues()

	// GetActiveIssueIDsByIssueName returns the IDs of all currently active issues
	// with the given IssueName (e.g. "Docker Socket Permission").
	GetActiveIssueIDsByIssueName(issueName string) []string

	// IssueDiscriminator returns the identifier issue ids should be scoped by:
	// this agent's Kubernetes DaemonSet UID when resolvable, so that per-host
	// issues caused by the same cluster-distributed template collapse into one
	// backend issue, or hostID as a fallback for non-Kubernetes agents. It never
	// returns "" unless hostID is empty and the OS hostname is unavailable.
	IssueDiscriminator(hostID string) string

	// ResourceIdentity returns the resource_type/resource_id describing the
	// entity this agent process represents, for HostInfo enrichment on
	// outbound reports: ("cluster", cluster id) for the Cluster Agent,
	// ("deployment", DaemonSet UID) for a node agent under a DaemonSet, or
	// ("host", hostname) otherwise. Callers pass the hostname they already
	// resolved for the report so Host.Hostname and resource_id can't diverge.
	ResourceIdentity(hostname string) (resourceType string, resourceID string)

	// ResourceID returns the resource_id outbound reports carry for this
	// agent, i.e. ResourceIdentity of this agent's hostname. Issues scoped to
	// the reporting resource append it to their id so both always agree.
	ResourceID() string
}
