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

// NewIssueLimits maps an IssueType to how many reports of issues the store
// doesn't hold yet can be pending for it, in place of the store's small
// default. Every issue of that type counts, whatever its ID: an issue type
// can have one issue per instance or resource on a host. Declare a limit,
// through NewIssueLimitsProvider, for a reporter whose number of distinct
// issues grows with the workload, such as one issue per pod. The store's
// total bound on new issues still applies.
type NewIssueLimits map[string]int

// NewIssueLimitsProvider provides NewIssueLimits to the store: return it from
// an fx constructor. When several providers set a limit for one IssueType,
// the highest wins.
type NewIssueLimitsProvider struct {
	fx.Out

	Limits NewIssueLimits `group:"health_platform_new_issue_limits"`
}

// ErrQueueFull is returned when the store dropped a change: by ReportIssue
// and ResolveIssue when the store is stopping, by ReportIssue when the issue
// is new to the store and too many new issues with its IssueType, or in
// total, are pending, and by ResolveIssue when the resolution may change
// nothing, as the store neither holds the issue, nor has a pending change of
// it, nor resolved it within the last day, or a resolution of it is already
// pending, and too many such resolutions are pending; an already pending
// resolution still applies. Any other change
// to an issue the store holds or has pending is only dropped when the store
// is stopping. The drop is counted
// in the health_platform.operations_dropped telemetry counter. Nothing
// retries the change.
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
	// ReportIssue never blocks: it validates issue, records a copy and returns,
	// so a query right after it may not reflect the report yet. Reports and
	// resolutions apply in call order. A severity outside IssueSeverity is
	// stored as ISSUE_SEVERITY_UNSPECIFIED. Returns an error on invalid input,
	// including an IssueName or IssueType that isn't valid UTF-8, or ErrQueueFull
	// when the report was dropped (see ErrQueueFull).
	//
	// A report that replaces the issue's pending report, before the worker
	// applied it, is applied in its place, so the store logs one state change,
	// from the stored issue to the latest report. A caller that needs every
	// transition logged logs it itself.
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
	// No-op if no such issue is currently active. Like ReportIssue, it records
	// the change and returns without waiting for it to apply. However many
	// changes are pending, the resolution of an issue the store holds or has
	// pending is kept: it returns ErrQueueFull only when the store is stopping,
	// or when the resolution may change nothing, for an issue it neither holds,
	// nor has pending, nor resolved within the last day, or repeating a pending
	// resolution, which still applies (see ErrQueueFull). Retrying the
	// resolution of an issue resolved within the last day, to recover a lost
	// notification, is never refused for that reason.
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
