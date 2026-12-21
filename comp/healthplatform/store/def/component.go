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
	"go.uber.org/fx"
)

// NewIssueLimits overrides the default limit of 100 pending `ReportIssue` of new issues per IssueType.
// The store's total bound still applies.
type NewIssueLimits map[string]int

// NewIssueLimitsProvider provides NewIssueLimits from an fx constructor. When
// several set one IssueType, the highest limit wins.
type NewIssueLimitsProvider struct {
	fx.Out

	Limits NewIssueLimits `group:"health_platform_new_issue_limits"`
}

// ErrQueueFull is returned when the store dropped a change, which nothing
// retries:
//   - any change, while the store is stopping;
//   - a report of a new issue, when too many are pending for its IssueType
//     or in total;
//   - before the store restored its saved issues, a resolution of an unknown
//     issue (not held, nothing pending, not resolved within the last day),
//     when too many are pending. Once restored, such a resolution changes
//     nothing: it is accepted without error and dropped. A repeat of a
//     pending resolution adds nothing, so it is never dropped.
//
// Drops are counted in health_platform.operations_dropped.
var ErrQueueFull = errors.New("health platform dropped the change: the store is stopping, or too many changes of its kind are pending")

// IssuesObserver holds the channels the store writes issue events into.
// It is the extension point for reactive integrations — e.g. an MCP server
// exposing issues to AI agents for proactive remediation.
type IssuesObserver struct {
	// ResolvedCh receives issues when they transition to RESOLVED, including
	// resolved issues recovered from persistence on startup.
	ResolvedCh chan *healthplatformpayload.Issue
}

// Component is the health platform store component interface.
type Component interface {
	// RegisterIssuesObserver registers a state-change listener. Multiple observers
	// may be registered. Observers registered before OnStart also receive
	// resolved issues recovered from persistence on startup.
	RegisterIssuesObserver(obs IssuesObserver)

	// ReportIssue records a new or ongoing issue keyed by issue.Id. Two calls
	// with the same issue.Id update the same instance (state machine: new →
	// ongoing). issue.IssueName is the issue-type key for persistence, and
	// issue.IssueType tags its telemetry. Call ResolveIssue to mark an issue as
	// resolved.
	//
	// ReportIssue never blocks: it records the report, which a worker applies
	// later, so a query to the store right after it may not see it yet. Each
	// issue has at most one pending change: a later report or resolution of the
	// same issue.Id replaces it, so only the outcome of the latest applies. An
	// unknown severity is stored as ISSUE_SEVERITY_UNSPECIFIED. Returns an
	// error on invalid input (including non-UTF-8 IssueName or IssueType), or
	// ErrQueueFull.
	ReportIssue(issue *healthplatformpayload.Issue) error

	// ReportOwnedIssues reports issues for owner without resolving any omitted issues.
	ReportOwnedIssues(owner string, issues []*healthplatformpayload.Issue) error

	// ReconcileIssues reports issues for owner and resolves the owner's other active or pending issues once the store restored.
	ReconcileIssues(owner string, issues []*healthplatformpayload.Issue) error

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
	// No-op if no such issue is active. Like ReportIssue, it doesn't wait. The
	// resolution of an issue the store holds, has pending, or resolved within
	// the last day is always kept while the store runs; see ErrQueueFull.
	ResolveIssue(issueID string) error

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
