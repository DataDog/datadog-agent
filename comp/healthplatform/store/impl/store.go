// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

// Package storeimpl implements the health-platform store component interface
package storeimpl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/DataDog/agent-payload/v5/healthplatform"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	api "github.com/DataDog/datadog-agent/comp/api/api/def"
	"github.com/DataDog/datadog-agent/comp/core/config"
	flaretypes "github.com/DataDog/datadog-agent/comp/core/flare/types"
	hostnameinterface "github.com/DataDog/datadog-agent/comp/core/hostname/hostnameinterface/def"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	telemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	compdef "github.com/DataDog/datadog-agent/comp/def"
	"github.com/DataDog/datadog-agent/comp/healthplatform/issueregistry/utils/selfident"
	issuesmod "github.com/DataDog/datadog-agent/comp/healthplatform/issues"
	healthplatformdef "github.com/DataDog/datadog-agent/comp/healthplatform/store/def"
	noopimpl "github.com/DataDog/datadog-agent/comp/healthplatform/store/noop-impl"
	remotedef "github.com/DataDog/datadog-agent/comp/healthplatform/store/remote/def"
	configenv "github.com/DataDog/datadog-agent/pkg/config/env"
	"github.com/DataDog/datadog-agent/pkg/util/flavor"
	pkglog "github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/version"
)

// Requires defines the dependencies for the health-platform component
type Requires struct {
	Lifecycle    compdef.Lifecycle
	Config       config.Component
	Log          log.Component
	Telemetry    telemetry.Component
	Hostname     hostnameinterface.Component
	RemoteIssues remotedef.Component
	// SelfIdent resolves this agent's own DaemonSet/cluster identity. It is the
	// single shared resolver provided by the bundle (see selfident), so the
	// store and the issue registry share one instance per process.
	SelfIdent *selfident.SelfIdent
	// NewIssueLimits raise the bound on pending new issues for some IssueTypes, one map per provider; see
	// healthplatformdef.NewIssueLimits.
	NewIssueLimits []healthplatformdef.NewIssueLimits `group:"health_platform_new_issue_limits"`
}

// Provides defines the output of the health-platform component
type Provides struct {
	compdef.Out
	Comp          healthplatformdef.Component
	APIGetIssues  api.AgentEndpointProvider
	FlareProvider flaretypes.Provider
}

// storedIssue is the in-memory record for an active issue.
// Extra and Remediation are kept as raw JSON to avoid structpb heap allocations
// for the process lifetime; they are rehydrated on demand at read time.
type storedIssue struct {
	issue           *healthplatform.Issue // lean proto — Extra and Remediation are nil
	extraJSON       json.RawMessage
	remediationJSON json.RawMessage
}

// healthPlatformImpl implements the health platform component.
// It aggregates health issues reported by various agent components and integrations.
// The component provides methods to report issues, retrieve them, and manage the health monitoring lifecycle.
//
// The store cannot know which of its callers are on a critical path (e.g.
// Autodiscovery reports while holding its config lock), so mutations never
// block: they are queued for a single worker that applies them in order, and
// lifecycle state is persisted on a timer rather than on every change.
type healthPlatformImpl struct {
	// Core dependencies
	config           config.Component            // Config component for accessing configuration
	log              log.Component               // Logger for health platform operations
	telemetry        telemetry.Component         // Telemetry component for metrics collection
	hostnameProvider hostnameinterface.Component // Hostname provider for runtime resolution
	agentFlavor      string                      // Agent flavor captured at construction time
	selfIdent        *selfident.SelfIdent        // Resolves this agent's DaemonSet/cluster identity

	// Issue tracking: dehydrated when stored, rehydrated on GetAllIssues/GetIssue.
	issues       map[string]*storedIssue // IssueID → active issue (lean proto + raw JSON)
	issuesByName map[string][]string     // IssueName → active IssueIDs
	issuesMux    sync.RWMutex

	// Pending changes: ReportIssue/ResolveIssue record them
	// here and return; the worker applies them. See pendingState.
	pendingMu    sync.Mutex
	pendingState pendingState
	phase        storePhase    // guarded by pendingMu
	wake         chan struct{} // capacity 1: changes are pending
	workerStop   chan struct{}
	workerDone   chan struct{}
	dropLogLimit *pkglog.Limit

	// beforeApply runs before the worker applies each change; see the package variable.
	beforeApply func()

	// Persistence: lifecycle state only — proto payload is not stored here.
	persistedIssues map[string]*PersistedIssue // IssueID → lifecycle state
	activeCounts    map[activeGaugeKey]int     // active persisted issues per active_issues series; issuesMux guards it
	persistence     issuesPersistence
	unsavedChanges  atomic.Bool // persistedIssues changed since the last save
	persistInterval time.Duration
	persisterStop   chan struct{}
	persisterDone   chan struct{}

	// Issue observers: receive issue events outside issuesMux.
	observersMu sync.RWMutex
	observers   []healthplatformdef.IssuesObserver

	// Metrics
	metrics telemetryMetrics
}

type telemetryMetrics struct {
	activeIssues      telemetry.Gauge
	issuesResolved    telemetry.Counter
	droppedOperations telemetry.Counter
}

// IssueState is a type alias for the proto enum healthplatform.IssueState.
type IssueState = healthplatform.IssueState

// storePhase is the store-wide phase that admission and the worker depend on. It only moves forward.
type storePhase int

const (
	// phaseLoading: the saved state isn't restored yet. Admission can't tell a saved issue from an unknown one, and
	// the worker applies nothing, so changes wait for restore.
	phaseLoading storePhase = iota
	// phaseLoaded: restore ran, or failed. Admission knows every issue the store holds, and the worker applies changes.
	phaseLoaded
	// phaseStopping: stop began. Admission refuses every change, and the worker applies what is still pending.
	phaseStopping
)

const (
	IssueStateActive   = healthplatform.IssueState_ISSUE_STATE_ACTIVE
	IssueStateResolved = healthplatform.IssueState_ISSUE_STATE_RESOLVED

	// resolvedIssueTTL is the time after which resolved issues are pruned from the persistence file.
	resolvedIssueTTL = 24 * time.Hour

	// persistedStateVersion is the on-disk schema version written by this binary.
	// restorePersistedState refuses to load files with a different version (no migration).
	persistedStateVersion = 2

	// persistInterval is how often lifecycle state is saved when it changed.
	// A crash loses at most this much state; health checks re-report on restart.
	persistInterval = 10 * time.Second
)

// wrapPersistence lets tests wrap the persistence of the stores NewComponent
// creates, see SetSaveDelay.
var wrapPersistence = func(p issuesPersistence) issuesPersistence { return p }

// beforeApply runs before the worker applies each change. Tests use it to hold
// the worker, see GateWorker. Each store copies it when it is built, so the
// worker never reads the package variable. It must never panic: apply would
// recover it as a failed change and skip the change.
var beforeApply = func() {}

var issueStateToString = map[IssueState]string{
	IssueStateActive:   "active",
	IssueStateResolved: "resolved",
}

func issueStateFromString(s string) IssueState {
	if s == "resolved" {
		return IssueStateResolved
	}
	return IssueStateActive
}

// PersistedIssue tracks the lifecycle state of an issue.
// It is both the in-memory and persisted representation; detailed proto payload fields are
// intentionally omitted because IssueIDs are deterministic — when the agent
// restarts, health checks re-run and call ReportIssue with the same ID, at which
// point storeIssue picks up the existing firstSeen/state from this struct.
//
// IssueType (this struct) is a legacy name for the issue's IssueName, kept as-is
// for on-disk compatibility — it is not the proto Issue.IssueType field. ProtoIssueType
// carries that proto field so resolved tombstones (ResolveIssue,
// restorePersistedState) can forward it same as they already do for IssueName.
type PersistedIssue struct {
	IssueID        string     `json:"issue_id"`
	Owner          string     `json:"owner,omitempty"` // Internal reconciliation owner.
	IssueType      string     `json:"issue_type"`
	ProtoIssueType string     `json:"proto_issue_type,omitempty"`
	Category       string     `json:"category,omitempty"`
	Severity       string     `json:"severity,omitempty"`
	State          IssueState `json:"state"`
	FirstSeen      string     `json:"first_seen"`
	LastSeen       string     `json:"last_seen"`
	ResolvedAt     string     `json:"resolved_at,omitempty"`
}

// MarshalJSON serialises State as a human-readable string.
func (p *PersistedIssue) MarshalJSON() ([]byte, error) {
	type Alias PersistedIssue
	return json.Marshal(&struct {
		*Alias
		State string `json:"state"`
	}{
		Alias: (*Alias)(p),
		State: issueStateToString[p.State],
	})
}

// UnmarshalJSON parses the string state back to the proto enum.
func (p *PersistedIssue) UnmarshalJSON(data []byte) error {
	type Alias PersistedIssue
	aux := &struct {
		*Alias
		State string `json:"state"`
	}{
		Alias: (*Alias)(p),
	}
	if err := json.Unmarshal(data, aux); err != nil {
		return err
	}
	p.State = issueStateFromString(aux.State)
	return nil
}

// persistedIssueToProto converts a PersistedIssue to the proto PersistedIssue
// embedded in Issue payloads.
func persistedIssueToProto(p *PersistedIssue) *healthplatform.PersistedIssue {
	pi := &healthplatform.PersistedIssue{
		State:     p.State,
		FirstSeen: p.FirstSeen,
		LastSeen:  p.LastSeen,
	}
	if p.ResolvedAt != "" {
		pi.ResolvedAt = &p.ResolvedAt
	}
	return pi
}

// PersistedState is the full lifecycle state stored by a persistence implementation.
// Version must equal persistedStateVersion; state with a different version is ignored on load.
type PersistedState struct {
	Version   int                        `json:"version"`
	UpdatedAt string                     `json:"updated_at"`
	Issues    map[string]*PersistedIssue `json:"issues"`
}

// pruneOldResolvedIssues removes resolved issues older than resolvedIssueTTL from the given map.
// It modifies the map in place.
func pruneOldResolvedIssues(issues map[string]*PersistedIssue) {
	now := time.Now()
	for id, p := range issues {
		if p == nil || p.State != IssueStateResolved || p.ResolvedAt == "" {
			continue
		}
		resolvedAt, err := time.Parse(time.RFC3339, p.ResolvedAt)
		if err != nil {
			continue
		}
		if now.Sub(resolvedAt) > resolvedIssueTTL {
			delete(issues, id)
		}
	}
}

// appendUnique appends id to ids only if not already present.
func appendUnique(ids []string, id string) []string {
	if slices.Contains(ids, id) {
		return ids
	}
	return append(ids, id)
}

// removeID removes the first occurrence of id from ids.
func removeID(ids []string, id string) []string {
	for i, existing := range ids {
		if existing == id {
			return append(ids[:i], ids[i+1:]...)
		}
	}
	return ids
}

// ============================================================================
// Constructor
// ============================================================================

// NewComponent creates a new health-platform component.
// It initializes the component with its dependencies and configures telemetry metrics.
func NewComponent(reqs Requires) (Provides, error) {
	if !reqs.Config.GetBool("health_platform.enabled") {
		reqs.Log.Info("Health platform component is disabled")
		noop := noopimpl.NewNoopHealthPlatform()
		return Provides{
			Comp: noop,
			APIGetIssues: api.NewAgentEndpointProvider(
				noop.GetIssuesHandler,
				"/health-platform/issues",
				"GET",
			),
			FlareProvider: flaretypes.NewProvider(noop.FillFlare),
		}, nil
	}

	reqs.Log.Info("Creating health platform component")

	agentFlavor := flavor.GetFlavor()
	isKubernetes := configenv.IsKubernetes()
	persistOnKubernetes := reqs.Config.GetBool("health_platform.persist_on_kubernetes")
	persistRemotelyOnKubernetes := reqs.Config.GetBool("health_platform.persist_remotely_on_kubernetes")
	var persistence issuesPersistence = &noopPersistence{}
	switch {
	case isKubernetes && persistRemotelyOnKubernetes:
		if persistOnKubernetes {
			reqs.Log.Warn("Both health_platform.persist_on_kubernetes and health_platform.persist_remotely_on_kubernetes are enabled; remote persistence takes precedence")
		}
		reqs.Log.Info("Running on Kubernetes: remote health platform persistence enabled")
		persistence = newRemotePersistence(reqs.RemoteIssues)
	case !isKubernetes || persistOnKubernetes:
		runPath := reqs.Config.GetString("run_path")
		persistencePath := filepath.Join(runPath, "health-platform", "issues.json")
		persistence = newDiskPersistence(persistencePath, reqs.Log)
	default:
		reqs.Log.Info("Running on Kubernetes: health platform persistence disabled")
	}

	persistence = wrapPersistence(persistence)

	// Initialize the health platform implementation
	comp := newHealthPlatform(reqs.Log, reqs.Telemetry, reqs.Hostname, agentFlavor, reqs.SelfIdent, persistence)
	comp.setNewIssueLimits(reqs.NewIssueLimits)
	comp.config = reqs.Config

	// Register lifecycle hooks for component start/stop
	reqs.Lifecycle.Append(compdef.Hook{
		OnStart: comp.start,
		OnStop:  comp.stop,
	})

	// Return the component wrapped in Provides with API endpoints.
	return Provides{
		Comp: comp,
		APIGetIssues: api.NewAgentEndpointProvider(
			comp.getIssuesHandler,
			"/health-platform/issues",
			"GET",
		),
		FlareProvider: flaretypes.NewProvider(comp.fillFlare),
	}, nil
}

// newHealthPlatform builds the store with its telemetry and an empty queue.
// Nothing is applied until start runs the worker.
func newHealthPlatform(
	logger log.Component,
	tel telemetry.Component,
	hostname hostnameinterface.Component,
	agentFlavor string,
	selfIdent *selfident.SelfIdent,
	persistence issuesPersistence,
) *healthPlatformImpl {
	return &healthPlatformImpl{
		beforeApply:      beforeApply,
		log:              logger,
		telemetry:        tel,
		hostnameProvider: hostname,
		agentFlavor:      agentFlavor,
		selfIdent:        selfIdent,

		issues:       make(map[string]*storedIssue),
		issuesByName: make(map[string][]string),

		pendingState: newPendingState(),
		wake:         make(chan struct{}, 1),
		workerStop:   make(chan struct{}),
		workerDone:   make(chan struct{}),
		dropLogLimit: pkglog.NewLogLimit(10, 10*time.Minute),

		persistedIssues: make(map[string]*PersistedIssue),
		activeCounts:    make(map[activeGaugeKey]int),
		persistence:     persistence,
		persistInterval: persistInterval,
		persisterStop:   make(chan struct{}),
		persisterDone:   make(chan struct{}),

		metrics: telemetryMetrics{
			activeIssues: tel.NewGauge(
				"health_platform", "active_issues", []string{"issue_type", "severity"}, "Number of active health issue instances"),
			issuesResolved: tel.NewCounter(
				"health_platform", "issues_resolved", []string{"issue_type"}, "Number of health issue instances resolved"),
			droppedOperations: tel.NewCounter(
				"health_platform",
				"operations_dropped",
				[]string{"operation"},
				"Number of issue reports and resolutions dropped because the store queue was full",
			),
		},
	}
}

// ============================================================================
// Lifecycle Methods
// ============================================================================

// start restores persisted state, then starts the worker so mutations queued
// before start apply on top of the restored state.
func (h *healthPlatformImpl) start(ctx context.Context) error {
	h.log.Info("Starting health platform component")
	if err := h.loadPersistedState(ctx); err != nil {
		h.log.Warn("Failed to restore persisted issues: " + err.Error())
	}
	// Whatever the outcome, admission now knows every issue the store holds.
	h.markRestored(nil, nil, nil)
	// Start resolving this agent's identity now so the first issues get stamped.
	h.selfIdent.DeploymentIDNonBlocking()
	h.selfIdent.ClusterIDNonBlocking()
	go h.runWorker()
	go h.runPersister()
	return nil
}

// stop applies every queued mutation, then saves state one last time.
func (h *healthPlatformImpl) stop(ctx context.Context) error {
	h.log.Info("Stopping health platform component")
	// Close admission before signalling the worker: a change is admitted under
	// pendingMu, so once stopping every admitted change is pending, and
	// the worker's drain applies it. Later changes are refused.
	h.pendingMu.Lock()
	h.phase = phaseStopping
	h.pendingMu.Unlock()
	close(h.workerStop)
	select {
	case <-h.workerDone:
	case <-ctx.Done():
		// Return on time, but keep the final save after the drain: saving now
		// would persist a snapshot missing resolutions the worker has yet to
		// apply, and those issues would be active again after a restart.
		go func() {
			<-h.workerDone
			close(h.persisterStop)
		}()
		return ctx.Err()
	}
	close(h.persisterStop)
	select {
	case <-h.persisterDone:
	case <-ctx.Done():
		return ctx.Err()
	}
	return nil
}

// runWorker applies pending changes. It starts with those made before start,
// and on stop it applies what is still pending so a clean shutdown loses
// nothing.
func (h *healthPlatformImpl) runWorker() {
	defer close(h.workerDone)
	for h.applyPending() {
	}
	for {
		select {
		case <-h.wake:
			// Each call takes a bounded batch: keep going until nothing is pending.
			for h.applyPending() {
			}
		case <-h.workerStop:
			for h.applyPending() {
			}
			return
		}
	}
}

// apply runs op, recovering a panic so one bad issue can't stop the worker.
func (h *healthPlatformImpl) apply(op func()) {
	defer func() {
		if r := recover(); r != nil {
			h.log.Errorf("health platform: panic while applying an issue update: %v", r)
		}
	}()
	h.beforeApply()
	op()
}

// countDropped counts a change that was not admitted and logs it, rate-limited.
// The caller must not hold pendingMu: a stalled log write must not hold up
// stop, which needs it.
func (h *healthPlatformImpl) countDropped(operation, reason string) {
	h.metrics.droppedOperations.Inc(operation)
	if h.dropLogLimit.ShouldLog() {
		h.log.Warnf("health platform: dropping %s: %s", operation, reason)
	}
}

// runPersister saves lifecycle state every persistInterval if it changed, and
// once more on stop, so a burst of reports costs one write instead of one each.
func (h *healthPlatformImpl) runPersister() {
	defer close(h.persisterDone)
	ticker := time.NewTicker(h.persistInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			h.persistIfChanged()
		case <-h.persisterStop:
			h.persistIfChanged()
			return
		}
	}
}

// persistIfChanged saves lifecycle state if it changed since the last save.
func (h *healthPlatformImpl) persistIfChanged() {
	if !h.unsavedChanges.Swap(false) {
		return
	}
	if err := h.saveToDisk(); err != nil {
		// Retry on the next tick even if nothing else changes.
		h.unsavedChanges.Store(true)
		h.log.Warn("Failed to persist issues to disk: " + err.Error())
	}
}

// RegisterIssuesObserver appends an observer. Observers registered after
// OnStart will miss events that occurred before registration.
func (h *healthPlatformImpl) RegisterIssuesObserver(obs healthplatformdef.IssuesObserver) {
	h.observersMu.Lock()
	h.observers = append(h.observers, obs)
	h.observersMu.Unlock()
}

// notifyResolved writes a resolved tombstone to each observer's ResolvedCh.
// Must be called outside issuesMux.
func (h *healthPlatformImpl) notifyResolved(resolved *healthplatform.Issue) {
	h.observersMu.RLock()
	obs := h.observers
	h.observersMu.RUnlock()
	for _, o := range obs {
		if o.ResolvedCh != nil {
			select {
			case o.ResolvedCh <- resolved:
			default:
				h.log.Warnf("health platform: resolved channel full, %s recoverable from disk", resolved.Id)
			}
		}
	}
}

// ============================================================================
// Core Public API
// ============================================================================

// ReportIssue records a new or ongoing issue keyed by issue.Id. The caller is
// responsible for building the complete proto Issue (template lookup, field
// population), including issue.IssueType, which tags its telemetry.
// issue.IssueName is the issue-type key for persistence.
//
// It validates and records the issue; the worker enriches and stores it. See
// healthplatformdef.Component.ReportIssue for the errors.
func (h *healthPlatformImpl) ReportIssue(issue *healthplatform.Issue) error {
	issue, err := prepareIssue(issue)
	if err != nil {
		return err
	}
	if !h.admitReport(issue) {
		h.countDropped("report_issue", "the store is stopping, or too many new "+issue.IssueType+" issues are pending")
		return healthplatformdef.ErrQueueFull
	}
	return nil
}

// prepareIssue validates and copies a report, normalizing unknown severities.
func prepareIssue(issue *healthplatform.Issue) (*healthplatform.Issue, error) {
	if issue == nil {
		return nil, errors.New("issue cannot be nil")
	}
	if issue.Id == "" {
		return nil, errors.New("issue id cannot be empty")
	}
	if issue.IssueName == "" {
		return nil, errors.New("issue name cannot be empty")
	}

	// IssueName and IssueType become telemetry labels, and Prometheus panics on a label that isn't valid UTF-8.
	// Other fields may hold such strings: egress sends the report as JSON, which replaces the invalid bytes.
	if !utf8.ValidString(issue.IssueName) || !utf8.ValidString(issue.IssueType) {
		return nil, fmt.Errorf("invalid issue %q: issue_name and issue_type must be valid UTF-8", issue.Id)
	}

	// Clone so the worker owns its copy: reporters may reuse the same *Issue.
	issue = proto.Clone(issue).(*healthplatform.Issue)
	// Proto3 accepts severities outside the enum. Store them as unspecified: the active_issues gauge has a series per
	// severity, so an open set of values would grow it without bound.
	if _, ok := healthplatform.IssueSeverity_name[int32(issue.Severity)]; !ok {
		issue.Severity = healthplatform.IssueSeverity_ISSUE_SEVERITY_UNSPECIFIED
	}
	return issue, nil
}

// ReconcileIssues reports issues for owner and, with resolveOmitted, resolves its omitted active or pending issues.
func (h *healthPlatformImpl) ReconcileIssues(owner string, issues []*healthplatform.Issue, resolveOmitted bool) error {
	if owner == "" {
		return errors.New("issue owner cannot be empty")
	}
	var errs []error
	prepared := make(map[string]*healthplatform.Issue, len(issues))
	reported := make(map[string]struct{}, len(issues))
	var order []string
	for _, issue := range issues {
		if issue.GetId() != "" {
			reported[issue.Id] = struct{}{}
		}
		issue, err := prepareIssue(issue)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if prepared[issue.Id] == nil {
			order = append(order, issue.Id)
		}
		prepared[issue.Id] = issue
	}

	h.pendingMu.Lock()
	if h.phase == phaseStopping {
		h.pendingMu.Unlock()
		h.countDropped("report_issue", "the store is stopping")
		return errors.Join(append(errs, healthplatformdef.ErrQueueFull)...)
	}
	var droppedReports []string
	for _, id := range order {
		issue := prepared[id]
		if h.admitReportLocked(issue) {
			h.pendingState.entries[id].owner = owner
		} else {
			droppedReports = append(droppedReports, issue.IssueType)
		}
	}
	droppedResolutions := 0
	if resolveOmitted && h.phase == phaseLoaded {
		var omitted []string
		for id, entry := range h.pendingState.entries {
			_, present := reported[id]
			if entry.owner == owner && !present &&
				((entry.base == baseHeld && entry.pending != pendingResolve) || entry.pending == pendingReport) {
				omitted = append(omitted, id)
			}
		}
		for _, id := range omitted {
			if !h.admitResolutionLocked(id) {
				droppedResolutions++
			}
		}
	}
	h.pendingMu.Unlock()

	for _, issueType := range droppedReports {
		h.countDropped("report_issue", "the store is stopping, or too many new "+issueType+" issues are pending")
	}
	for range droppedResolutions {
		h.countDropped("resolve_issue", "the store is stopping, or too many resolutions of unknown issues are pending")
	}
	if len(droppedReports) > 0 || droppedResolutions > 0 {
		errs = append(errs, healthplatformdef.ErrQueueFull)
	}
	return errors.Join(errs...)
}

// applyReport enriches and stores a queued issue. Runs on the worker.
func (h *healthPlatformImpl) applyReport(issue *healthplatform.Issue, owner string) {
	h.enrichWithClusterIdentity(issue)

	h.issuesMux.RLock()
	var previousIssue *healthplatform.Issue
	if prev := h.issues[issue.Id]; prev != nil {
		previousIssue = prev.issue
	}
	h.issuesMux.RUnlock()

	h.handleIssueStateChange(issue.Source, previousIssue, issue)
	h.storeIssue(issue.IssueName, issue, owner)
}

// ============================================================================
// Query Methods
// ============================================================================

// GetAllIssues returns the count and all issues from all checks (indexed by check ID).
func (h *healthPlatformImpl) GetAllIssues() (int, map[string]*healthplatform.Issue) {
	h.issuesMux.RLock()
	defer h.issuesMux.RUnlock()

	count := 0
	result := make(map[string]*healthplatform.Issue)
	for checkID, stored := range h.issues {
		if stored != nil {
			result[checkID] = h.readIssue(stored)
			count++
		} else {
			result[checkID] = nil
		}
	}
	return count, result
}

// GetIssue returns the issue for a specific check (nil if no issue).
func (h *healthPlatformImpl) GetIssue(checkID string) *healthplatform.Issue {
	h.issuesMux.RLock()
	defer h.issuesMux.RUnlock()

	stored := h.issues[checkID]
	if stored == nil {
		return nil
	}
	return h.readIssue(stored)
}

// readIssue returns a copy of a stored issue with Extra and Remediation restored from JSON.
// The hot store keeps issues without these fields; Impact and Metadata are derived from Extra.
func (h *healthPlatformImpl) readIssue(stored *storedIssue) *healthplatform.Issue {
	issue := proto.CloneOf(stored.issue)
	if len(stored.extraJSON) > 0 {
		issue.Extra = &structpb.Struct{}
		if err := json.Unmarshal(stored.extraJSON, issue.Extra); err != nil {
			issue.Extra = nil
		}
	}
	if len(stored.remediationJSON) > 0 {
		issue.Remediation = &healthplatform.Remediation{}
		if err := json.Unmarshal(stored.remediationJSON, issue.Remediation); err != nil {
			issue.Remediation = nil
		}
	}
	// Re-enrich at read time so that issues first stored before cluster
	// identity resolved still carry up-to-date deployment_id/cluster_id.
	// appendUnique makes tag enrichment idempotent.
	h.enrichWithClusterIdentity(issue)
	fields := issue.GetExtra().GetFields()
	if issue.Impact == "" {
		issue.Impact = fields["impact"].GetStringValue()
	}
	if issue.Metadata == nil && len(fields) > 0 {
		// Callers may mutate nested values in either copy independently.
		attributes := proto.CloneOf(issue.Extra)
		delete(attributes.Fields, "impact")
		delete(attributes.Fields, "deployment_id")
		delete(attributes.Fields, "cluster_id")
		if len(attributes.Fields) > 0 {
			issue.Metadata = &healthplatform.Issue_Attributes{Attributes: attributes}
		}
	}
	return issue
}

// ============================================================================
// Clear Methods
// ============================================================================

// ResolveIssue records the resolution without waiting for the worker. See
// healthplatformdef.ErrQueueFull for when it is dropped.
func (h *healthPlatformImpl) ResolveIssue(issueID string) error {
	if issueID == "" {
		return nil
	}
	if !h.admitResolution(issueID) {
		h.countDropped("resolve_issue", "the store is stopping, or too many resolutions of unknown issues are pending")
		return healthplatformdef.ErrQueueFull
	}
	return nil
}

// resolveIssue marks an issue as resolved and removes it from the active set.
// Runs on the worker.
func (h *healthPlatformImpl) resolveIssue(issueID string) {
	h.issuesMux.Lock()

	stateChanged := false
	var resolved *healthplatform.Issue
	var resolvedAt time.Time

	if _, ok := h.issues[issueID]; ok {
		h.log.Info("Cleared issue: " + issueID)
		delete(h.issues, issueID)
		stateChanged = true
	}

	if persisted := h.persistedIssues[issueID]; persisted != nil {
		h.issuesByName[persisted.IssueType] = removeID(h.issuesByName[persisted.IssueType], issueID)
		before, wasActive := activeKeyOf(persisted)
		if persisted.State != IssueStateResolved {
			persisted.State = IssueStateResolved
			persisted.ResolvedAt = time.Now().Format(time.RFC3339)
			h.recordResolution(persisted)
			stateChanged = true
		}
		h.updateActive(before, wasActive, persisted)
		resolvedAt = parseResolvedAt(persisted)

		resolved = &healthplatform.Issue{
			Id:             issueID,
			IssueName:      persisted.IssueType,
			IssueType:      persisted.ProtoIssueType,
			Category:       persisted.Category,
			PersistedIssue: persistedIssueToProto(persisted),
		}
	}

	h.issuesMux.Unlock()

	if stateChanged {
		h.unsavedChanges.Store(true)
	}

	if resolved != nil {
		h.noteResolved(map[string]time.Time{issueID: resolvedAt})
		h.notifyResolved(resolved)
	}
}

// activeGaugeKey identifies one active_issues series.
type activeGaugeKey struct {
	issueType string // proto IssueType, as tagged: see metricIssueType
	severity  string // IssueSeverity enum name
}

// gaugeKeyOf returns the series of an issue. Records without a saved severity (written before
// severity was persisted, or restored from the Agent Health API) count as ISSUE_SEVERITY_UNSPECIFIED,
// like issues reported without one, so that both share one series.
func gaugeKeyOf(p *PersistedIssue) activeGaugeKey {
	severity := p.Severity
	if severity == "" {
		severity = healthplatform.IssueSeverity_ISSUE_SEVERITY_UNSPECIFIED.String()
	}
	return activeGaugeKey{issueType: metricIssueType(p.ProtoIssueType), severity: severity}
}

// activeKeyOf returns the active_issues series of p, and whether p counts in it: it is active and has an IssueName.
func activeKeyOf(p *PersistedIssue) (activeGaugeKey, bool) {
	if p == nil || p.IssueType == "" || p.State == IssueStateResolved {
		return activeGaugeKey{}, false
	}
	return gaugeKeyOf(p), true
}

// updateActive moves a persisted issue between active_issues series once it changed, given the series it counted in
// before, if any, so that the gauge doesn't rescan every issue on each change. issuesMux must be held.
func (h *healthPlatformImpl) updateActive(before activeGaugeKey, wasActive bool, p *PersistedIssue) {
	after, isActive := activeKeyOf(p)
	if wasActive == isActive && before == after {
		return
	}
	if wasActive {
		h.addActive(before, -1)
	}
	if isActive {
		h.addActive(after, 1)
	}
}

// addActive adds delta to the active issues of key, and sets its gauge. issuesMux must be held.
func (h *healthPlatformImpl) addActive(key activeGaugeKey, delta int) {
	count := max(h.activeCounts[key]+delta, 0)
	if count == 0 {
		delete(h.activeCounts, key)
	} else {
		h.activeCounts[key] = count
	}
	h.metrics.activeIssues.Set(float64(count), key.issueType, key.severity)
}

// metricIssueType keeps telemetry tags non-empty for issues reported without a proto IssueType.
func metricIssueType(issueType string) string {
	if issueType == "" {
		return "unknown"
	}
	return issueType
}

func (h *healthPlatformImpl) recordResolution(persisted *PersistedIssue) {
	h.metrics.issuesResolved.Inc(metricIssueType(persisted.ProtoIssueType))
}

// GetActiveIssueIDsByIssueName returns the IDs of all currently active issues
// with the given IssueName. Used by bundle.go to compute the initial set of
// issue IDs for the scheduler after an agent restart.
func (h *healthPlatformImpl) GetActiveIssueIDsByIssueName(issueName string) []string {
	h.issuesMux.RLock()
	defer h.issuesMux.RUnlock()
	ids := h.issuesByName[issueName]
	result := make([]string, len(ids))
	copy(result, ids)
	return result
}

// IssueDiscriminator returns the identifier issue ids should be scoped by;
// see the Component interface doc for the collapse rationale. selfIdent only
// reports this agent's DaemonSet uid, or "" when there is none, so the per-host
// fallback lives in issuesmod.IssueDiscriminator — shared with the issue
// modules that scope their own ids.
func (h *healthPlatformImpl) IssueDiscriminator(hostID string) string {
	return issuesmod.IssueDiscriminator(h.selfIdent, hostID)
}

// HostInfo returns the host section of outbound reports; see the Component
// interface doc.
func (h *healthPlatformImpl) HostInfo(hostname string) *healthplatform.HostInfo {
	// Waits for the ID it needs, so the first reports aren't filed under the host.
	resourceType, resourceID := issuesmod.ResourceIdentity(h.agentFlavor, h.selfIdent, hostname)
	return &healthplatform.HostInfo{
		Hostname:     hostname,
		AgentVersion: new(version.AgentVersion),
		ResourceType: resourceType,
		ResourceId:   resourceID,
		DeploymentId: h.selfIdent.DeploymentIDNonBlocking(),
		ClusterId:    h.selfIdent.ClusterIDNonBlocking(),
	}
}

// ResourceID returns the resource_id outbound reports carry for this agent;
// see the Component interface doc.
func (h *healthPlatformImpl) ResourceID() string {
	hostname, err := h.hostnameProvider.Get(context.Background())
	if err != nil {
		hostname = ""
	}
	_, resourceID := issuesmod.ResourceIdentity(h.agentFlavor, h.selfIdent, hostname)
	return resourceID
}

// ============================================================================
// Internal Helper Methods
// ============================================================================

// handleIssueStateChange detects state changes and logs appropriately.
// source is the reporting integration/component name, used for log context.
func (h *healthPlatformImpl) handleIssueStateChange(source string, oldIssue, newIssue *healthplatform.Issue) {
	if oldIssue == nil && newIssue == nil {
		return
	}
	if newIssue != nil && oldIssue == nil {
		h.log.Info("Health platform: NEW issue from " + source + ": " + newIssue.Title + " (" + newIssue.Severity.String() + ")")
		return
	}
	if newIssue == nil && oldIssue != nil {
		h.log.Info("Health platform: issue RESOLVED from " + source)
		return
	}
	if oldIssue.Title != newIssue.Title ||
		oldIssue.Severity != newIssue.Severity ||
		oldIssue.Description != newIssue.Description {
		h.log.Info("Health platform: issue CHANGED from " + source + ": " + newIssue.Title + " (" + newIssue.Severity.String() + ")")
	}
}

// enrichWithClusterIdentity stamps deployment_id/cluster_id into the issue's
// Extra and Tags, so that when a module keys issue.Id by deployment_id
// (collapsing issues across a DaemonSet), the UI can still identify which
// DaemonSet/cluster the collapsed issue came from. No-op on non-Kubernetes
// agents, where both resolve to empty, and while identity is still unresolved.
func (h *healthPlatformImpl) enrichWithClusterIdentity(issue *healthplatform.Issue) {
	deploymentID := h.selfIdent.DeploymentIDNonBlocking()
	clusterID := h.selfIdent.ClusterIDNonBlocking()
	if deploymentID == "" && clusterID == "" {
		return
	}

	if issue.Extra == nil {
		issue.Extra = &structpb.Struct{}
	}
	if issue.Extra.Fields == nil {
		issue.Extra.Fields = make(map[string]*structpb.Value)
	}
	if deploymentID != "" {
		issue.Extra.Fields["deployment_id"] = structpb.NewStringValue(deploymentID)
		issue.Tags = appendUnique(issue.Tags, "deployment_id:"+deploymentID)
	}
	if clusterID != "" {
		issue.Extra.Fields["cluster_id"] = structpb.NewStringValue(clusterID)
		issue.Tags = appendUnique(issue.Tags, "cluster_id:"+clusterID)
	}
}

// storeIssue stores an issue keyed by issue.Id (the unique instance key set by ReportIssue).
// issueType is the template identifier (issue.IssueName), used for persistence; telemetry is
// tagged with issue.IssueType.
// It takes ownership of issue. Runs on the worker.
func (h *healthPlatformImpl) storeIssue(issueType string, issue *healthplatform.Issue, owner string) {
	// Deferred, so that a panic while the lock is held, which apply recovers, can't leave it locked: every later
	// change and read would block on it, for the Agent's lifetime.
	h.issuesMux.Lock()
	defer h.issuesMux.Unlock()

	issueID := issue.Id
	now := time.Now().Format(time.RFC3339)
	issue.DetectedAt = now

	existing := h.persistedIssues[issueID]
	if existing != nil && existing.State == IssueStateActive && existing.IssueType != issueType {
		// An active issue reported under another IssueName leaves its old name's index.
		h.issuesByName[existing.IssueType] = removeID(h.issuesByName[existing.IssueType], issueID)
	}
	h.issuesByName[issueType] = appendUnique(h.issuesByName[issueType], issueID)
	severity := issue.Severity.String()
	before, wasActive := activeKeyOf(existing)
	if existing == nil {
		h.persistedIssues[issueID] = &PersistedIssue{
			IssueID:   issueID,
			IssueType: issueType,
			State:     IssueStateActive,
			FirstSeen: now,
			LastSeen:  now,
		}
	} else if existing.State == IssueStateResolved {
		existing.IssueID = issueID
		existing.IssueType = issueType
		existing.State = IssueStateActive
		existing.FirstSeen = now
		existing.LastSeen = now
		existing.ResolvedAt = ""
	} else if existing.IssueType != issueType {
		h.log.Warnf("health platform: issue %s changed type from %s to %s; resetting", issueID, existing.IssueType, issueType)
		existing.IssueID = issueID
		existing.IssueType = issueType
		existing.State = IssueStateActive
		existing.FirstSeen = now
		existing.LastSeen = now
		existing.ResolvedAt = ""
	} else {
		existing.LastSeen = now
	}
	persisted := h.persistedIssues[issueID]
	persisted.Owner = owner
	persisted.ProtoIssueType = issue.IssueType
	persisted.Category = issue.Category
	persisted.Severity = severity
	h.updateActive(before, wasActive, persisted)

	// Serialize Extra/Remediation to raw JSON and strip them from the stored
	// issue so that structpb heap allocations are not retained for the process lifetime.
	si := &storedIssue{}
	if issue.Extra != nil {
		if raw, err := json.Marshal(issue.Extra); err == nil {
			si.extraJSON = raw
		} else {
			h.log.Warnf("health platform: failed to serialize Extra for issue %s: %v", issueID, err)
		}
	}
	if issue.Remediation != nil {
		if raw, err := json.Marshal(issue.Remediation); err == nil {
			si.remediationJSON = raw
		} else {
			h.log.Warnf("health platform: failed to serialize Remediation for issue %s: %v", issueID, err)
		}
	}
	issue.Extra = nil
	issue.Remediation = nil
	issue.PersistedIssue = persistedIssueToProto(h.persistedIssues[issueID])
	si.issue = issue
	h.issues[issueID] = si
	h.unsavedChanges.Store(true)
}

// ============================================================================
// Persistence Methods
// ============================================================================

// loadPersistedState restores lifecycle state from the persistence layer.
func (h *healthPlatformImpl) loadPersistedState(ctx context.Context) error {
	state, err := h.persistence.load(ctx)
	if err != nil {
		return err
	}
	return h.restorePersistedState(state)
}

// restorePersistedState restores lifecycle state into the in-memory store.
// Proto payload (issue title, description, etc.) is not stored in lifecycle state —
// IssueIDs are deterministic, so health checks re-running after restart will call
// ReportIssue with the same ID and storeIssue will pick up firstSeen/state from the
// restored PersistedIssue.
func (h *healthPlatformImpl) restorePersistedState(state *PersistedState) error {
	if state == nil {
		return nil
	}

	if state.Version != persistedStateVersion {
		h.log.Warnf("Incompatible health-platform persistence state (version %d, expected %d); ignoring and starting fresh",
			state.Version, persistedStateVersion)
		return nil
	}

	pruneOldResolvedIssues(state.Issues)

	h.issuesMux.Lock()

	activeCount := 0
	var resolvedIssues []*healthplatform.Issue
	activeIDs := make(map[string]string)
	owners := make(map[string]string)
	resolvedIDs := make(map[string]time.Time)

	for issueID, persisted := range state.Issues {
		if persisted == nil {
			continue
		}
		persisted.IssueID = issueID
		before, wasActive := activeKeyOf(h.persistedIssues[issueID])
		h.persistedIssues[issueID] = persisted
		h.updateActive(before, wasActive, persisted)

		if persisted.State != IssueStateResolved {
			// resolveIssue resolves it, whether it has an IssueType or not.
			activeIDs[issueID] = persisted.IssueType
			owners[issueID] = persisted.Owner
		} else {
			// A retry resends its resolution, whether it has an IssueType or not.
			resolvedIDs[issueID] = parseResolvedAt(persisted)
		}
		if persisted.IssueType == "" {
			continue
		}

		if persisted.State == IssueStateResolved {
			resolvedIssues = append(resolvedIssues, &healthplatform.Issue{
				Id:             issueID,
				IssueName:      persisted.IssueType,
				IssueType:      persisted.ProtoIssueType,
				Category:       persisted.Category,
				PersistedIssue: persistedIssueToProto(persisted),
			})
			continue
		}

		h.issuesByName[persisted.IssueType] = append(h.issuesByName[persisted.IssueType], issueID)
		activeCount++
	}

	h.issuesMux.Unlock()
	h.markRestored(activeIDs, resolvedIDs, owners)

	h.log.Info(fmt.Sprintf("Loaded %d persisted issues (%d active, %d resolved pending send)",
		len(state.Issues), activeCount, len(resolvedIssues)))

	for _, t := range resolvedIssues {
		h.notifyResolved(t)
	}

	return nil
}

// saveToDisk persists the current lifecycle state via the persistence layer.
// Only state metadata is written; proto payload fields are omitted because they are
// repopulated by health checks on the next agent start. Only the persister
// calls it outside tests, so saves never overlap.
func (h *healthPlatformImpl) saveToDisk() error {
	h.issuesMux.RLock()
	// Make a deep copy to avoid race conditions during marshaling
	issuesCopy := make(map[string]*PersistedIssue, len(h.persistedIssues))
	for k, v := range h.persistedIssues {
		if v != nil {
			copied := *v
			issuesCopy[k] = &copied
		}
	}
	h.issuesMux.RUnlock()

	pruneOldResolvedIssues(issuesCopy)

	state := PersistedState{
		Version:   persistedStateVersion,
		UpdatedAt: time.Now().Format(time.RFC3339),
		Issues:    issuesCopy,
	}
	return h.persistence.save(&state)
}

// ============================================================================
// HTTP API Handlers
// ============================================================================

// getIssuesHandler handles GET /health-platform/issues
func (h *healthPlatformImpl) getIssuesHandler(w http.ResponseWriter, _ *http.Request) {
	count, issues := h.GetAllIssues()

	response := struct {
		Count  int                              `json:"count"`
		Issues map[string]*healthplatform.Issue `json:"issues"`
	}{
		Count:  count,
		Issues: issues,
	}

	h.writeJSONResponse(w, http.StatusOK, response)
}

// writeJSONResponse writes a JSON response with the given status code
func (h *healthPlatformImpl) writeJSONResponse(w http.ResponseWriter, statusCode int, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	if err := json.NewEncoder(w).Encode(data); err != nil {
		h.log.Warn("Failed to encode JSON response: " + err.Error())
	}
}

// ============================================================================
// Flare Provider
// ============================================================================

// fillFlare adds health platform issues to the flare archive
func (h *healthPlatformImpl) fillFlare(_ context.Context, fb flaretypes.FlareBuilder) error {
	count, issues := h.GetAllIssues()

	// Only create the file if there are issues
	if count == 0 {
		return nil
	}

	hostname, err := h.hostnameProvider.Get(context.Background())
	if err != nil {
		hostname = "unknown"
	}
	report := &healthplatform.HealthReport{
		EventType: "agent.health",
		EmittedAt: time.Now().UTC().Format(time.RFC3339),
		Service:   h.agentFlavor,
		Host:      h.HostInfo(hostname),
		Issues:    issues,
	}

	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return err
	}

	return fb.AddFile("health-platform-issues.json", data)
}
