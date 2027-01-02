// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package queryactionsimpl

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/scheduler"
	"github.com/DataDog/datadog-agent/comp/core/config"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	telemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	workloadfilter "github.com/DataDog/datadog-agent/comp/core/workloadfilter/def"
	doqueryactions "github.com/DataDog/datadog-agent/comp/dataobs/queryactions/def"
	compdef "github.com/DataDog/datadog-agent/comp/def"
	clustercheckstypes "github.com/DataDog/datadog-agent/pkg/clusteragent/clusterchecks/types"
	"github.com/DataDog/datadog-agent/pkg/remoteconfig/state"
	"github.com/DataDog/datadog-agent/pkg/util/clusteragent"
	"go.yaml.in/yaml/v3"
)

const (
	// ClusterQueryActionsEnabledConfigKey is the startup-only Cluster Agent setting that gates
	// subscribing to DO_QUERY_ACTIONS and overlaying queries onto cluster checks.
	ClusterQueryActionsEnabledConfigKey = "data_observability.cluster_query_actions.enabled"

	// Shared bounded coordinator error reasons (contract with dd-source DOIO-434):
	// formatted as "do_cluster/<reason>: <sanitized message>".
	clusterReasonInvalidPayload      = "invalid_payload"
	clusterReasonUnsupportedPayload  = "unsupported_payload"
	clusterReasonMissingBase         = "missing_base"
	clusterReasonDODisabled          = "do_disabled"
	clusterReasonAmbiguousBase       = "ambiguous_base"
	clusterReasonInvalidBaseEndpoint = "invalid_base_endpoint"
	clusterReasonLocalQueryConflict  = "local_query_conflict"
	clusterReasonDuplicateTarget     = "duplicate_target"
	clusterReasonNoEligibleRunner    = "no_eligible_runner"
	clusterReasonTransformFailed     = "transform_failed"
)

func formatClusterApplyError(reason, message string) string {
	return fmt.Sprintf("do_cluster/%s: %s", reason, message)
}

// ClusterRequires defines Fx dependencies for the Cluster Agent query-actions runtime.
// It deliberately does not depend on Python or comp/remote-config/rcclient/def.
type ClusterRequires struct {
	Lc        compdef.Lifecycle
	Log       log.Component
	Config    config.Component
	Telemetry telemetry.Component `optional:"true"`
}

// ClusterProvides defines the Fx output for the Cluster Agent query-actions runtime.
type ClusterProvides struct {
	Comp doqueryactions.ClusterComponent
}

// ClusterRuntimeOptions configures optional overrides for tests and custom wiring.
type ClusterRuntimeOptions struct {
	RunnerClientFactory func() (RunnerVersionGetter, error)
	ProbeRetryPeriod    time.Duration
	MaxProbeConcurrency int
}

type clusterDesiredEntry struct {
	path           string
	configID       string
	remoteConfigID string
	integration    string
	version        uint64
	rcGen          uint64
	payload        DOQueryPayload
	errReason      string
	errMessage     string
	applyStatus    func(string, state.ApplyStatus)
}

type clusterEmptyDrainEntry struct {
	path        string
	version     uint64
	rcGen       uint64
	applyStatus func(string, state.ApplyStatus)
}

type clusterEffectiveEntry struct {
	effectiveCfg    integration.Config
	effectiveDigest string
	hasOverlay      bool
}

// ClusterRuntime implements doqueryactions.ClusterComponent inside comp/dataobs/queryactions.
type ClusterRuntime struct {
	log                 log.Component
	cfg                 config.Component
	tel                 *clusterTelemetry
	runnerClientFactory func() (RunnerVersionGetter, error)
	eligibility         *runnerEligibilityManager

	lifetimeCtx    context.Context
	lifetimeCancel context.CancelFunc

	mu             sync.Mutex
	enabled        bool
	disabledReason string
	rcGen          uint64
	desired        map[string]clusterDesiredEntry
	emptyDrains    map[string]clusterEmptyDrainEntry
	activeSession  *clusterLeaderSession
	lastActive     int
	lastPending    int
	lastErrors     map[string]int
}

// NewClusterComponent creates the Cluster Agent DO query-actions Fx component.
func NewClusterComponent(reqs ClusterRequires) (ClusterProvides, error) {
	rt := NewClusterRuntime(reqs.Log, reqs.Config, reqs.Telemetry, ClusterRuntimeOptions{})
	reqs.Lc.Append(compdef.Hook{
		OnStop: func(context.Context) error {
			rt.Stop()
			return nil
		},
	})
	return ClusterProvides{Comp: rt}, nil
}

// NewClusterRuntime constructs a ClusterRuntime with optional test/wiring overrides.
func NewClusterRuntime(logger log.Component, cfg config.Component, tel telemetry.Component, opts ClusterRuntimeOptions) *ClusterRuntime {
	factory := opts.RunnerClientFactory
	if factory == nil {
		factory = func() (RunnerVersionGetter, error) {
			return clusteragent.GetCLCRunnerClient()
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	rt := &ClusterRuntime{
		log:                 logger,
		cfg:                 cfg,
		tel:                 newClusterTelemetry(tel),
		runnerClientFactory: factory,
		lifetimeCtx:         ctx,
		lifetimeCancel:      cancel,
		desired:             make(map[string]clusterDesiredEntry),
		emptyDrains:         make(map[string]clusterEmptyDrainEntry),
		lastErrors:          make(map[string]int),
	}
	rt.eligibility = newRunnerEligibilityManager(
		logger,
		nil,
		rt.onEligibilityChanged,
		opts.ProbeRetryPeriod,
		opts.MaxProbeConcurrency,
	)
	return rt
}

// CheckPrerequisites validates all startup-only prerequisites before subscribing to DO_QUERY_ACTIONS.
func (r *ClusterRuntime) CheckPrerequisites(clusterID string, rcAvailable bool) (bool, string) {
	if r.cfg == nil || !r.cfg.GetBool(ClusterQueryActionsEnabledConfigKey) {
		r.setDisabled("disabled by data_observability.cluster_query_actions.enabled")
		return false, "disabled by configuration"
	}
	if !rcAvailable {
		reason := "remote configuration is disabled or unavailable"
		r.setDisabled(reason)
		r.log.Warnf("Data Observability cluster query actions disabled: %s", reason)
		return false, reason
	}
	if clusterID == "" {
		reason := "cluster ID is unavailable"
		r.setDisabled(reason)
		r.log.Warnf("Data Observability cluster query actions disabled: %s", reason)
		return false, reason
	}
	if !r.cfg.GetBool("cluster_checks.enabled") {
		reason := "cluster_checks.enabled is false"
		r.setDisabled(reason)
		r.log.Warnf("Data Observability cluster query actions disabled: %s", reason)
		return false, reason
	}
	if !r.cfg.GetBool("cluster_checks.advanced_dispatching_enabled") {
		reason := "cluster_checks.advanced_dispatching_enabled is required for runner qualification"
		r.setDisabled(reason)
		r.log.Warnf("Data Observability cluster query actions disabled: %s", reason)
		return false, reason
	}
	runnerClient, err := r.runnerClientFactory()
	if err != nil || runnerClient == nil {
		reason := "cluster check runners client is unavailable"
		if err != nil {
			reason = fmt.Sprintf("cluster check runners client is unavailable: %v", err)
		}
		r.setDisabled(reason)
		r.log.Warnf("Data Observability cluster query actions disabled: %s", reason)
		return false, reason
	}

	r.eligibility.setVersionGetter(runnerClient)
	r.mu.Lock()
	r.enabled = true
	r.disabledReason = ""
	r.mu.Unlock()
	r.eligibility.start(r.lifetimeCtx)
	return true, ""
}

func (r *ClusterRuntime) setDisabled(reason string) {
	r.mu.Lock()
	r.enabled = false
	r.disabledReason = reason
	r.mu.Unlock()
}

// Stop shuts down background runner qualification and any active leader session.
func (r *ClusterRuntime) Stop() {
	r.lifetimeCancel()
	r.mu.Lock()
	session := r.activeSession
	r.mu.Unlock()
	if session != nil {
		session.Stop()
	}
	r.eligibility.stop()
}

// Subscribe binds the DO_QUERY_ACTIONS RC callback before polling starts.
func (r *ClusterRuntime) Subscribe(sub doqueryactions.RCSubscriber) {
	if sub == nil {
		return
	}
	sub.Subscribe(state.ProductDOQueryActions, r.onRCUpdate)
	r.log.Info("Subscribed Cluster Agent Data Observability query actions to RC DO_QUERY_ACTIONS")
}

// AttachRunnerSnapshots provides the read-only runner snapshot accessor from clusterchecks.Handler.
func (r *ClusterRuntime) AttachRunnerSnapshots(getSnapshots func() []clustercheckstypes.RunnerSnapshot) {
	r.eligibility.setRunnerSnapshots(getSnapshots)
}

// OnRunnersChanged triggers an asynchronous runner qualification sync outside dispatcher locks.
func (r *ClusterRuntime) OnRunnersChanged() {
	r.eligibility.triggerSync()
}

// PlacementPredicate returns the lock-free placement predicate enforced by cluster-check core.
func (r *ClusterRuntime) PlacementPredicate() func(config integration.Config, runner clustercheckstypes.RunnerSnapshot) bool {
	return r.eligibility.allowsPlacement
}

// SchedulerWrapperFactory returns the per-leadership-term scheduler wrapper factory.
func (r *ClusterRuntime) SchedulerWrapperFactory() func(ctx context.Context, downstream scheduler.Scheduler) scheduler.Scheduler {
	return func(ctx context.Context, downstream scheduler.Scheduler) scheduler.Scheduler {
		session := newClusterLeaderSession(ctx, r, downstream)
		r.mu.Lock()
		r.activeSession = session
		r.mu.Unlock()
		r.eligibility.triggerSync()
		return session
	}
}

// Status returns a read-only diagnostic snapshot of the cluster runtime.
func (r *ClusterRuntime) Status() doqueryactions.ClusterStatus {
	r.mu.Lock()
	status := doqueryactions.ClusterStatus{
		Enabled:         r.enabled,
		Leader:          r.activeSession != nil,
		DesiredConfigs:  len(r.desired),
		ActiveOverlays:  r.lastActive,
		PendingOverlays: r.lastPending,
		EligibleRunners: r.eligibility.eligibleCounts(),
		ErrorReasons:    maps.Clone(r.lastErrors),
		DisabledReason:  r.disabledReason,
	}
	r.mu.Unlock()
	return status
}

func (r *ClusterRuntime) onEligibilityChanged() {
	r.tel.setEligibleRunners(r.eligibility.eligibleCounts())
	r.mu.Lock()
	session := r.activeSession
	r.mu.Unlock()
	if session != nil {
		session.triggerReconcile()
	}
}

func (r *ClusterRuntime) onRCUpdate(updates map[string]state.RawConfig, applyStatus func(string, state.ApplyStatus)) {
	type immediateStatus struct {
		path   string
		status state.ApplyStatus
	}
	var followerStatuses []immediateStatus

	r.mu.Lock()
	r.rcGen++
	gen := r.rcGen
	nextDesired := make(map[string]clusterDesiredEntry, len(updates))
	nextDrains := make(map[string]clusterEmptyDrainEntry)

	for path, rawCfg := range updates {
		entry, isEmptyDrain := decodeClusterRCEntry(path, rawCfg, gen, applyStatus)
		if isEmptyDrain {
			// Empty-query drain snapshot: discard desired queries for this path.
			if r.activeSession == nil {
				// Follower acknowledges valid empty-query drain snapshots so backend drain converges.
				followerStatuses = append(followerStatuses, immediateStatus{
					path:   path,
					status: state.ApplyStatus{State: state.ApplyStateAcknowledged},
				})
			} else {
				// Leader acknowledges only after its overlay has been removed and canonical base restored.
				nextDrains[path] = clusterEmptyDrainEntry{
					path:        path,
					version:     rawCfg.Metadata.Version,
					rcGen:       gen,
					applyStatus: applyStatus,
				}
			}
			continue
		}

		nextDesired[path] = entry
		if r.activeSession == nil {
			if entry.errReason != "" {
				followerStatuses = append(followerStatuses, immediateStatus{
					path: path,
					status: state.ApplyStatus{
						State: state.ApplyStateError,
						Error: formatClusterApplyError(entry.errReason, entry.errMessage),
					},
				})
			} else {
				// Follower caches valid non-empty recurring payloads as pending without claiming dispatch.
				followerStatuses = append(followerStatuses, immediateStatus{
					path:   path,
					status: state.ApplyStatus{State: state.ApplyStateUnacknowledged},
				})
			}
		}
	}

	r.desired = nextDesired
	r.emptyDrains = nextDrains
	session := r.activeSession
	if session == nil {
		r.lastActive = 0
		r.lastPending = len(nextDesired)
		r.lastErrors = make(map[string]int)
	}
	r.mu.Unlock()

	for _, st := range followerStatuses {
		if applyStatus != nil {
			applyStatus(st.path, st.status)
		}
	}

	if session != nil {
		session.triggerReconcile()
	}
}

func decodeClusterRCEntry(path string, rawCfg state.RawConfig, gen uint64, applyStatus func(string, state.ApplyStatus)) (entry clusterDesiredEntry, isEmptyDrain bool) {
	entry = clusterDesiredEntry{
		path:        path,
		version:     rawCfg.Metadata.Version,
		rcGen:       gen,
		applyStatus: applyStatus,
	}

	if err := json.Unmarshal(rawCfg.Config, &entry.payload); err != nil {
		entry.errReason = clusterReasonInvalidPayload
		entry.errMessage = "malformed DO_QUERY_ACTIONS JSON payload"
		return entry, false
	}

	if entry.payload.Kind != "" {
		entry.errReason = clusterReasonUnsupportedPayload
		entry.errMessage = fmt.Sprintf("payload kind %q is not supported by the Cluster Agent", entry.payload.Kind)
		return entry, false
	}

	if entry.payload.ConfigID == "" {
		entry.errReason = clusterReasonInvalidPayload
		entry.errMessage = "empty config_id"
		return entry, false
	}
	entry.configID = entry.payload.ConfigID
	entry.remoteConfigID = rawCfg.Metadata.ID
	if entry.remoteConfigID == "" {
		entry.remoteConfigID = entry.payload.ConfigID
	}

	integName, scoped := integrationForConfigID(entry.configID)
	if !scoped || !isClusterSupportedIntegration(integName) {
		entry.errReason = clusterReasonUnsupportedPayload
		entry.errMessage = fmt.Sprintf("config_id %q does not target a supported Cluster Agent integration", entry.configID)
		return entry, false
	}
	entry.integration = integName

	// Valid empty-query snapshot signals removal/drain of all queries for this config.
	if len(entry.payload.Queries) == 0 {
		return entry, true
	}

	if err := validateQuerySpecs(entry.payload.Queries); err != nil {
		entry.errReason = clusterReasonInvalidPayload
		entry.errMessage = "invalid query schedule or interval"
		return entry, false
	}

	if _, _, ok := normalizeClusterEndpoint(entry.payload.DBIdentifier.Host, clusterSupportedIntegrations[integName].defaultPort); !ok {
		entry.errReason = clusterReasonInvalidPayload
		entry.errMessage = "db_identifier.host must be a literal TCP host or host:port"
		return entry, false
	}

	return entry, false
}

// reportStatusLocked invokes applyStatus only when (path, version, rcGen) still matches the
// latest desired/drain state, preventing stale callbacks from overwriting a newer RC version.
func (r *ClusterRuntime) reportDesiredStatus(entry clusterDesiredEntry, status state.ApplyStatus) {
	if entry.applyStatus == nil {
		return
	}
	r.mu.Lock()
	cur, exists := r.desired[entry.path]
	current := exists && cur.version == entry.version && cur.rcGen == entry.rcGen
	r.mu.Unlock()
	if current {
		entry.applyStatus(entry.path, status)
	}
}

func (r *ClusterRuntime) reportAndClearDrain(drain clusterEmptyDrainEntry) {
	r.mu.Lock()
	cur, exists := r.emptyDrains[drain.path]
	current := exists && cur.version == drain.version && cur.rcGen == drain.rcGen
	if current {
		delete(r.emptyDrains, drain.path)
	}
	r.mu.Unlock()
	if current && drain.applyStatus != nil {
		drain.applyStatus(drain.path, state.ApplyStatus{State: state.ApplyStateAcknowledged})
	}
}

// clusterLeaderSession wraps the downstream clusterchecks dispatcher for a single leader term.
type clusterLeaderSession struct {
	runtime    *ClusterRuntime
	downstream scheduler.Scheduler

	workerCtx    context.Context
	workerCancel context.CancelFunc
	reconcileCh  chan struct{}
	wg           sync.WaitGroup
	stopOnce     sync.Once

	mu             sync.Mutex
	stopped        bool
	canonicalBases map[string]integration.Config
	effective      map[string]clusterEffectiveEntry
}

func newClusterLeaderSession(ctx context.Context, rt *ClusterRuntime, downstream scheduler.Scheduler) *clusterLeaderSession {
	workerCtx, workerCancel := context.WithCancel(ctx)
	s := &clusterLeaderSession{
		runtime:        rt,
		downstream:     downstream,
		workerCtx:      workerCtx,
		workerCancel:   workerCancel,
		reconcileCh:    make(chan struct{}, 1),
		canonicalBases: make(map[string]integration.Config),
		effective:      make(map[string]clusterEffectiveEntry),
	}
	s.wg.Add(1)
	go s.runWorker()
	return s
}

func (s *clusterLeaderSession) runWorker() {
	defer s.wg.Done()
	for {
		select {
		case <-s.workerCtx.Done():
			return
		case <-s.reconcileCh:
			s.mu.Lock()
			if !s.stopped {
				s.reconcileLocked()
			}
			s.mu.Unlock()
		}
	}
}

func (s *clusterLeaderSession) triggerReconcile() {
	select {
	case s.reconcileCh <- struct{}{}:
	default:
	}
}

func isTrackedClusterBase(cfg integration.Config) bool {
	return cfg.ClusterCheck && cfg.NodeName == "" && isClusterSupportedIntegration(cfg.Name)
}

func (s *clusterLeaderSession) Schedule(configs []integration.Config) {
	var passthrough []integration.Config
	var tracked []integration.Config
	for _, cfg := range configs {
		if isTrackedClusterBase(cfg) {
			tracked = append(tracked, cfg)
		} else {
			passthrough = append(passthrough, cfg)
		}
	}
	if len(passthrough) > 0 {
		s.downstream.Schedule(passthrough)
	}
	if len(tracked) == 0 {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return
	}
	for _, cfg := range tracked {
		s.canonicalBases[cfg.Digest()] = cfg
	}
	s.reconcileLocked()
}

func (s *clusterLeaderSession) Unschedule(configs []integration.Config) {
	var passthrough []integration.Config
	var tracked []integration.Config
	for _, cfg := range configs {
		if isTrackedClusterBase(cfg) {
			tracked = append(tracked, cfg)
		} else {
			passthrough = append(passthrough, cfg)
		}
	}
	if len(passthrough) > 0 {
		s.downstream.Unschedule(passthrough)
	}
	if len(tracked) == 0 {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return
	}
	for _, cfg := range tracked {
		delete(s.canonicalBases, cfg.Digest())
	}
	s.reconcileLocked()
}

func (s *clusterLeaderSession) ExclusionScopes() []workloadfilter.Scope {
	return s.downstream.ExclusionScopes()
}

// Stop cancels and joins the session worker goroutine, detaches from ClusterRuntime, and retires
// leader-specific apply statuses back to pending (Unacknowledged) while retaining desired RC state.
func (s *clusterLeaderSession) Stop() {
	s.stopOnce.Do(func() {
		s.workerCancel()
		s.wg.Wait()

		s.mu.Lock()
		s.stopped = true
		s.canonicalBases = nil
		s.effective = nil
		s.mu.Unlock()

		var toRetire []clusterDesiredEntry
		s.runtime.mu.Lock()
		if s.runtime.activeSession == s {
			s.runtime.activeSession = nil
			s.runtime.lastActive = 0
			s.runtime.lastPending = len(s.runtime.desired)
			s.runtime.lastErrors = make(map[string]int)
			for _, entry := range s.runtime.desired {
				if entry.errReason == "" {
					toRetire = append(toRetire, entry)
				}
			}
		}
		s.runtime.mu.Unlock()

		for _, entry := range toRetire {
			s.runtime.reportDesiredStatus(entry, state.ApplyStatus{State: state.ApplyStateUnacknowledged})
		}
	})
}

type targetInstanceKey struct {
	baseDigest  string
	instanceIdx int
}

type matchedClusterTarget struct {
	baseDigest     string
	instanceIdx    int
	parsedInstance map[string]any
}

// reconcileLocked computes effective configurations from canonicalBases + desired RC state,
// applies unschedule-before-schedule diffs to downstream, and reports version-guarded apply statuses.
// Caller holds s.mu.
func (s *clusterLeaderSession) reconcileLocked() {
	s.runtime.mu.Lock()
	desiredSnap := maps.Clone(s.runtime.desired)
	drainsSnap := maps.Clone(s.runtime.emptyDrains)
	s.runtime.mu.Unlock()

	sortedPaths := slices.Sorted(maps.Keys(desiredSnap))

	type evalOutcome struct {
		entry     clusterDesiredEntry
		target    matchedClusterTarget
		hasTarget bool
		errReason string
		errMsg    string
	}

	outcomes := make(map[string]*evalOutcome, len(sortedPaths))
	targetOwners := make(map[targetInstanceKey][]string)

	for _, path := range sortedPaths {
		entry := desiredSnap[path]
		out := &evalOutcome{entry: entry}
		outcomes[path] = out

		if entry.errReason != "" {
			out.errReason = entry.errReason
			out.errMsg = entry.errMessage
			continue
		}

		target, reason, msg := s.matchCanonicalBase(entry)
		if reason != "" {
			out.errReason = reason
			out.errMsg = msg
			continue
		}

		out.target = target
		out.hasTarget = true
		key := targetInstanceKey{baseDigest: target.baseDigest, instanceIdx: target.instanceIdx}
		targetOwners[key] = append(targetOwners[key], path)
	}

	// Reject competing RC configs that target the same canonical instance rather than merging config_ids.
	for _, owners := range targetOwners {
		if len(owners) <= 1 {
			continue
		}
		for _, path := range owners {
			out := outcomes[path]
			out.hasTarget = false
			out.errReason = clusterReasonDuplicateTarget
			out.errMsg = "multiple RC configurations target the same cluster-check instance"
		}
	}

	// Enforce runner eligibility per integration before building overlays.
	overlaysByBase := make(map[string][]clusterInstanceOverlay)
	overlayPathsByBase := make(map[string][]string)

	for _, path := range sortedPaths {
		out := outcomes[path]
		if !out.hasTarget {
			continue
		}
		if !s.runtime.eligibility.hasEligibleRunner(out.entry.integration) {
			out.hasTarget = false
			out.errReason = clusterReasonNoEligibleRunner
			out.errMsg = "no eligible cluster-check runner meets the minimum version for " + out.entry.integration
			continue
		}
		overlaysByBase[out.target.baseDigest] = append(overlaysByBase[out.target.baseDigest], clusterInstanceOverlay{
			instanceIdx:    out.target.instanceIdx,
			parsedInstance: out.target.parsedInstance,
			remoteConfigID: out.entry.remoteConfigID,
			queries:        out.entry.payload.Queries,
		})
		overlayPathsByBase[out.target.baseDigest] = append(overlayPathsByBase[out.target.baseDigest], path)
	}

	// 1. Unschedule effective configs whose canonical base was removed (never resurrect removed bases).
	for _, baseDigest := range slices.Sorted(maps.Keys(s.effective)) {
		if _, exists := s.canonicalBases[baseDigest]; exists {
			continue
		}
		prev := s.effective[baseDigest]
		s.downstream.Unschedule([]integration.Config{prev.effectiveCfg})
		delete(s.effective, baseDigest)
		s.runtime.tel.recordDispatchChange(prev.effectiveCfg.Name, "base_removed")
	}

	// 2. Compute and dispatch effective configs for every live canonical base.
	for _, baseDigest := range slices.Sorted(maps.Keys(s.canonicalBases)) {
		baseCfg := s.canonicalBases[baseDigest]
		overlays := overlaysByBase[baseDigest]

		desiredCfg := baseCfg
		hasOverlay := false
		if len(overlays) > 0 {
			overlaid, err := overlayClusterBaseConfig(baseCfg, overlays)
			if err != nil {
				for _, path := range overlayPathsByBase[baseDigest] {
					out := outcomes[path]
					out.hasTarget = false
					out.errReason = clusterReasonTransformFailed
					out.errMsg = "failed to build overlaid cluster-check configuration"
				}
			} else {
				desiredCfg = overlaid
				hasOverlay = true
			}
		}

		desiredDigest := desiredCfg.Digest()
		prev, hadPrev := s.effective[baseDigest]
		if hadPrev && prev.effectiveDigest == desiredDigest {
			continue
		}
		if hadPrev {
			// Unschedule previous effective configuration before scheduling replacement.
			s.downstream.Unschedule([]integration.Config{prev.effectiveCfg})
		}
		s.downstream.Schedule([]integration.Config{desiredCfg})
		s.effective[baseDigest] = clusterEffectiveEntry{
			effectiveCfg:    desiredCfg,
			effectiveDigest: desiredDigest,
			hasOverlay:      hasOverlay,
		}

		action := "base_scheduled"
		if hadPrev && hasOverlay {
			action = "overlay_updated"
		} else if !hadPrev && hasOverlay {
			action = "overlay_applied"
		} else if hadPrev && !hasOverlay {
			action = "base_restored"
		}
		s.runtime.tel.recordDispatchChange(baseCfg.Name, action)
	}

	// 3. Report apply statuses and update telemetry/diagnostics.
	activeCount := 0
	pendingByInteg := make(map[string]int, len(clusterSupportedIntegrations))
	for integName := range clusterSupportedIntegrations {
		pendingByInteg[integName] = 0
	}
	errorCounts := make(map[string]int)

	for _, path := range sortedPaths {
		out := outcomes[path]
		if out.errReason != "" {
			errorCounts[out.errReason]++
			if out.entry.integration != "" {
				pendingByInteg[out.entry.integration]++
			}
			s.runtime.tel.recordReconciliation("error", out.errReason)
			s.runtime.log.Warnf(
				"Cluster Agent DO query actions reconciliation error: path=%s config_id=%s version=%d integration=%s reason=%s",
				out.entry.path, out.entry.configID, out.entry.version, out.entry.integration, out.errReason,
			)
			s.runtime.reportDesiredStatus(out.entry, state.ApplyStatus{
				State: state.ApplyStateError,
				Error: formatClusterApplyError(out.errReason, out.errMsg),
			})
			continue
		}

		activeCount++
		s.runtime.tel.recordReconciliation("applied", "ok")
		s.runtime.reportDesiredStatus(out.entry, state.ApplyStatus{State: state.ApplyStateAcknowledged})
	}

	// 4. Acknowledge empty-query drain snapshots only after overlays have been removed above.
	for _, path := range slices.Sorted(maps.Keys(drainsSnap)) {
		s.runtime.reportAndClearDrain(drainsSnap[path])
	}

	totalPending := 0
	for integName, cnt := range pendingByInteg {
		totalPending += cnt
		s.runtime.tel.setPendingOverlays(integName, cnt)
	}
	s.runtime.tel.setEligibleRunners(s.runtime.eligibility.eligibleCounts())

	s.runtime.mu.Lock()
	if s.runtime.activeSession == s {
		s.runtime.lastActive = activeCount
		s.runtime.lastPending = totalPending
		s.runtime.lastErrors = errorCounts
	}
	s.runtime.mu.Unlock()
}

func (s *clusterLeaderSession) matchCanonicalBase(entry clusterDesiredEntry) (matchedClusterTarget, string, string) {
	spec, ok := clusterSupportedIntegrations[entry.integration]
	if !ok {
		return matchedClusterTarget{}, clusterReasonUnsupportedPayload, "unsupported integration"
	}
	targetHost, targetPort, ok := normalizeClusterEndpoint(entry.payload.DBIdentifier.Host, spec.defaultPort)
	if !ok {
		return matchedClusterTarget{}, clusterReasonInvalidPayload, "invalid db_identifier.host"
	}

	var enabledMatches []matchedClusterTarget
	var disabledMatchCount int
	var invalidEndpointSeen bool

	for _, baseDigest := range slices.Sorted(maps.Keys(s.canonicalBases)) {
		cfg := s.canonicalBases[baseDigest]
		if cfg.Name != entry.integration {
			continue
		}
		for idx, rawInst := range cfg.Instances {
			var parsed map[string]any
			if err := yaml.Unmarshal(rawInst, &parsed); err != nil {
				continue
			}
			instHost, instPort, invalidReason, valid := clusterInstanceEndpoint(parsed, spec)
			if !valid {
				if invalidReason != "" {
					invalidEndpointSeen = true
				}
				continue
			}
			if instHost != targetHost || instPort != targetPort {
				continue
			}
			if !instanceHasDOEnabled(parsed) {
				disabledMatchCount++
				continue
			}
			enabledMatches = append(enabledMatches, matchedClusterTarget{
				baseDigest:     baseDigest,
				instanceIdx:    idx,
				parsedInstance: parsed,
			})
		}
	}

	switch {
	case len(enabledMatches) > 1:
		return matchedClusterTarget{}, clusterReasonAmbiguousBase, "multiple enabled cluster-check instances match endpoint"
	case len(enabledMatches) == 0 && disabledMatchCount > 0:
		return matchedClusterTarget{}, clusterReasonDODisabled, "matching cluster-check instance does not have data_observability.enabled=true"
	case len(enabledMatches) == 0 && invalidEndpointSeen:
		return matchedClusterTarget{}, clusterReasonInvalidBaseEndpoint, "no literal TCP cluster-check instance matched (found unresolved template or unsupported endpoint)"
	case len(enabledMatches) == 0:
		return matchedClusterTarget{}, clusterReasonMissingBase, "no matching cluster-check instance found"
	}

	selected := enabledMatches[0]
	if instanceHasLocalDOQueries(selected.parsedInstance) {
		return matchedClusterTarget{}, clusterReasonLocalQueryConflict, "matching cluster-check instance already configures local data_observability.queries"
	}
	return selected, "", ""
}
