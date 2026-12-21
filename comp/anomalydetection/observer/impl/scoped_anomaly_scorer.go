// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package observerimpl

import (
	"container/list"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/DataDog/datadog-agent/comp/anomalydetection/internal/logging"
	observerdef "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/def"
	severityeventsdef "github.com/DataDog/datadog-agent/comp/anomalydetection/severityevents/def"
	severityeventsimpl "github.com/DataDog/datadog-agent/comp/anomalydetection/severityevents/impl"
)

const (
	scopedAnomalyScorerName            = "scoped_anomaly_scorer"
	scopedScorerConfigPrefix           = "anomaly_detection.anomaly_scorer.scoped."
	defaultScopedScorerMaxScopes       = 128
	defaultScopedScorerIdleEvictionSec = 3600
	scopedEvictionReasonIdle           = "idle"
	scopedEvictionReasonCapacity       = "capacity"
)

// ScopedAnomalyScorerConfig configures a service-scoped anomaly scorer router.
type ScopedAnomalyScorerConfig struct {
	// Scorer configures per-service child scorers (CorrelationEvents and Logs are forced false).
	Scorer AnomalyScorerConfig
	// HostScorer configures the shared host scorer (inherits Scorer when zero-valued).
	HostScorer AnomalyScorerConfig
	// WorkloadScorer configures the untagged workload scorer (inherits Scorer when zero-valued).
	WorkloadScorer AnomalyScorerConfig
	// HostScoringEnabled enables the dedicated host scorer for unscoped host metrics.
	HostScoringEnabled bool
	// WorkloadScoringEnabled enables the dedicated untagged-workload scorer.
	WorkloadScoringEnabled bool
	// MaxScopes caps active per-service scorers (<= 0 uses defaultScopedScorerMaxScopes).
	MaxScopes int
	// IdleEvictionSec sets idle TTL in data-time seconds after returning to Low (<= 0 uses default).
	IdleEvictionSec int64
	// OnScopeEvicted is called when a scope is evicted ("idle" or "capacity").
	OnScopeEvicted func(reason string)
	// Gauges configures optional per-service EWMA/severity gauges on child scorers.
	Gauges scorerGauges
	// FilterWatchedScopes drops service anomalies whose ScopeKey is not registered via WatchScope (host and workload anomalies are unaffected).
	FilterWatchedScopes bool
}

// readScopedAnomalyScorerConfig reads scoped scorer settings from the agent config.
// prefix is the key prefix, e.g. "anomaly_detection.anomaly_scorer.scoped.".
func readScopedAnomalyScorerConfig(r ConfigReader, prefix string, scorerCfg AnomalyScorerConfig) (ScopedAnomalyScorerConfig, bool) {
	cfg := ScopedAnomalyScorerConfig{
		Scorer:                 scorerCfg,
		HostScorer:             readScorerOverrides(r, prefix+"host_scoring.", scorerCfg),
		WorkloadScorer:         readScorerOverrides(r, prefix+"workload_scoring.", scorerCfg),
		HostScoringEnabled:     r.GetBool(prefix + "host_scoring.enabled"),
		WorkloadScoringEnabled: r.GetBool(prefix + "workload_scoring.enabled"),
		MaxScopes:              defaultScopedScorerMaxScopes,
		IdleEvictionSec:        defaultScopedScorerIdleEvictionSec,
	}

	key := prefix + "max_scopes"
	if maxScopes := r.GetInt(key); maxScopes > 0 {
		cfg.MaxScopes = maxScopes
	} else {
		logging.Warnf("scoped anomaly scorer: %s must be > 0, got %d — using default %d", key, maxScopes, defaultScopedScorerMaxScopes)
	}

	key = prefix + "idle_eviction_ttl"
	if ttl := r.GetDuration(key); ttl >= time.Second {
		cfg.IdleEvictionSec = int64(ttl.Seconds())
	} else {
		logging.Warnf("scoped anomaly scorer: %s must be >= 1s, got %s — using default %ds", key, ttl, defaultScopedScorerIdleEvictionSec)
	}

	perServiceTelemetry := r.GetBool(prefix + "per_service_telemetry")
	return cfg, perServiceTelemetry
}

func readScorerOverrides(r ConfigReader, prefix string, base AnomalyScorerConfig) AnomalyScorerConfig {
	out := base
	if key := prefix + "low_threshold"; r.IsConfigured(key) {
		out.LowThreshold = r.GetFloat64(key)
	}
	if key := prefix + "high_threshold"; r.IsConfigured(key) {
		out.HighThreshold = r.GetFloat64(key)
	}
	if key := prefix + "saturation_k"; r.IsConfigured(key) {
		if val := r.GetFloat64(key); val > 0 {
			out.SaturationK = val
		} else {
			logging.Warnf("scoped anomaly scorer: %s must be > 0, got %g — using inherited %g", key, val, base.SaturationK)
		}
	}
	if key := prefix + "margin_pct"; r.IsConfigured(key) {
		out.MarginPct = r.GetFloat64(key)
	}
	return out
}

type scopedSubscription struct {
	mu           sync.Mutex
	unsubscribed atomic.Bool
	cfg          severityeventsdef.SeverityEventsConfiguration
	listener     severityeventsdef.ScopedSeverityEventListener
}

type scopedChildDispatcher struct {
	mu                 sync.Mutex
	evicted            bool
	sub                *scopedSubscription
	dispatcher         *severityeventsimpl.Dispatcher
	deescalatedOnEvict atomic.Bool
}

type scopedListenerAdapter struct {
	kind     severityeventsdef.ScopeKind
	key      severityeventsdef.ScopeKey
	listener severityeventsdef.ScopedSeverityEventListener
}

func (adapter *scopedListenerAdapter) OnSeverityTransition(evt severityeventsdef.SeverityEvent) {
	adapter.listener.OnScopedSeverityTransition(severityeventsdef.ScopedSeverityEvent{
		ScopeKind: adapter.kind,
		ScopeKey:  adapter.key,
		Event:     evt,
	})
}

type scopedScorerEntry struct {
	kind        severityeventsdef.ScopeKind
	key         severityeventsdef.ScopeKey
	scorer      *anomalyScorer
	dispatchers []*scopedChildDispatcher
	idleSince   int64
	lruElem     *list.Element
}

// scopedAnomalyScorer routes anomalies by service ScopeKey into lazy per-service scorers.
type scopedAnomalyScorer struct {
	cfg ScopedAnomalyScorerConfig

	mu              sync.Mutex
	entries         map[severityeventsdef.ScopeKey]*scopedScorerEntry
	watchedScopes   map[severityeventsdef.ScopeKey]struct{}
	lru             *list.List
	hostEntry       *scopedScorerEntry
	workloadEntry   *scopedScorerEntry
	subs            []*scopedSubscription
	lastAdvancedSec int64

	scopedAnomalies   atomic.Uint64
	hostAnomalies     atomic.Uint64
	workloadAnomalies atomic.Uint64
	ignoredAnomalies  atomic.Uint64
	unscopedAnomalies atomic.Uint64

	testHooks scopedScorerTestHooks
}

var (
	_ observerdef.Correlator             = (*scopedAnomalyScorer)(nil)
	_ severityeventsdef.ScopedSubscriber = (*scopedAnomalyScorer)(nil)
)

// ScopedAnomalyScorer is the public interface for a scoped anomaly scorer router.
type ScopedAnomalyScorer interface {
	observerdef.Correlator
	severityeventsdef.ScopedSubscriber
}

// NewScopedAnomalyScorer creates a scoped anomaly scorer router for live or testbench replay.
func NewScopedAnomalyScorer(cfg ScopedAnomalyScorerConfig) ScopedAnomalyScorer {
	return newScopedAnomalyScorer(cfg)
}

func newScopedAnomalyScorer(cfg ScopedAnomalyScorerConfig) *scopedAnomalyScorer {
	cfg.Scorer.CorrelationEvents = false
	cfg.Scorer.Logs = false
	cfg.Scorer.MaxBuckets = -1
	cfg.Scorer = newAnomalyScorerBase(cfg.Scorer).config
	normalizeSpecialScorerCfg := func(special AnomalyScorerConfig) AnomalyScorerConfig {
		if special.WindowSecs <= 0 && special.Alpha == 0 {
			return cfg.Scorer
		}
		special.CorrelationEvents = false
		special.Logs = false
		special.MaxBuckets = -1
		return newAnomalyScorerBase(special).config
	}
	cfg.HostScorer = normalizeSpecialScorerCfg(cfg.HostScorer)
	cfg.WorkloadScorer = normalizeSpecialScorerCfg(cfg.WorkloadScorer)
	if cfg.MaxScopes < 0 {
		logging.Warnf("scoped anomaly scorer: max_scopes must be > 0, got %d — using default %d", cfg.MaxScopes, defaultScopedScorerMaxScopes)
		cfg.MaxScopes = defaultScopedScorerMaxScopes
	} else if cfg.MaxScopes == 0 {
		cfg.MaxScopes = defaultScopedScorerMaxScopes
	}
	if cfg.IdleEvictionSec < 0 {
		logging.Warnf("scoped anomaly scorer: idle_eviction_sec must be > 0, got %d — using default %d", cfg.IdleEvictionSec, defaultScopedScorerIdleEvictionSec)
		cfg.IdleEvictionSec = defaultScopedScorerIdleEvictionSec
	} else if cfg.IdleEvictionSec == 0 {
		cfg.IdleEvictionSec = defaultScopedScorerIdleEvictionSec
	}
	return &scopedAnomalyScorer{
		cfg:           cfg,
		entries:       make(map[severityeventsdef.ScopeKey]*scopedScorerEntry),
		watchedScopes: make(map[severityeventsdef.ScopeKey]struct{}),
		lru:           list.New(),
	}
}

func hasWorkloadTagPrefix(tag string) bool {
	if len(tag) == 0 {
		return false
	}
	switch tag[0] {
	case 'c':
		return (strings.HasPrefix(tag, "container_id:") && len(tag) > len("container_id:")) ||
			(strings.HasPrefix(tag, "container_name:") && len(tag) > len("container_name:"))
	case 'p':
		return strings.HasPrefix(tag, "pod_name:") && len(tag) > len("pod_name:")
	case 'k':
		return (strings.HasPrefix(tag, "kube_container_name:") && len(tag) > len("kube_container_name:")) ||
			(strings.HasPrefix(tag, "kube_namespace:") && len(tag) > len("kube_namespace:"))
	default:
		return false
	}
}

// ClassifyAnomalyScope returns the scope kind, optional service name, and whether the anomaly is ignored.
func ClassifyAnomalyScope(anomaly observerdef.Anomaly, checkWorkloadTags bool) (severityeventsdef.ScopeKind, string, bool) {
	return classifyAnomalyScope(anomaly, checkWorkloadTags)
}

func classifyAnomalyScope(anomaly observerdef.Anomaly, checkWorkloadTags bool) (severityeventsdef.ScopeKind, string, bool) {
	return ClassifyAnomalyScope(anomaly, checkWorkloadTags)
}

// ClassifyAnomalyScope classifies an anomaly into service, workload, host, or ignored.
func ClassifyAnomalyScope(anomaly observerdef.Anomaly, checkWorkloadTags bool) (severityeventsdef.ScopeKind, string, bool) {
	if strings.HasPrefix(anomaly.Source.Name, "datadog.") {
		return 0, "", true
	}
	if anomaly.Context != nil && anomaly.Context.Service != "" {
		return severityeventsdef.ScopeKindService, anomaly.Context.Service, false
	}
	var service string
	var hasWorkloadTag bool
	anomaly.Source.Tags.Find(func(tag string) bool {
		if strings.HasPrefix(tag, "service:") && len(tag) > len("service:") {
			service = tag[len("service:"):]
			return true
		}
		if checkWorkloadTags && !hasWorkloadTag && hasWorkloadTagPrefix(tag) {
			hasWorkloadTag = true
		}
		return false
	})
	if service != "" {
		return severityeventsdef.ScopeKindService, service, false
	}
	if anomaly.Context != nil || hasWorkloadTag {
		return severityeventsdef.ScopeKindWorkload, "", false
	}
	return severityeventsdef.ScopeKindHost, "", false
}

// Name implements observerdef.Correlator.
func (router *scopedAnomalyScorer) Name() string {
	return scopedAnomalyScorerName
}

// ActiveScopeCount returns the number of active per-service child scorers.
func (router *scopedAnomalyScorer) ActiveScopeCount() int {
	router.mu.Lock()
	defer router.mu.Unlock()
	return len(router.entries)
}

// drainDetailedAnomalyCounts returns and resets pending counts per routing bucket.
func (router *scopedAnomalyScorer) drainDetailedAnomalyCounts() (scoped, host, workload, ignored, unscoped uint64) {
	return router.scopedAnomalies.Swap(0),
		router.hostAnomalies.Swap(0),
		router.workloadAnomalies.Swap(0),
		router.ignoredAnomalies.Swap(0),
		router.unscopedAnomalies.Swap(0)
}

// ProcessAnomaly implements observerdef.Correlator.
func (router *scopedAnomalyScorer) ProcessAnomaly(anomaly observerdef.Anomaly) {
	checkWorkloadTags := router.cfg.HostScoringEnabled || router.cfg.WorkloadScoringEnabled
	kind, service, ignore := classifyAnomalyScope(anomaly, checkWorkloadTags)
	if ignore {
		router.ignoredAnomalies.Add(1)
		return
	}
	if kind == severityeventsdef.ScopeKindHost && !router.cfg.HostScoringEnabled {
		router.unscopedAnomalies.Add(1)
		return
	}
	if kind == severityeventsdef.ScopeKindWorkload && !router.cfg.WorkloadScoringEnabled {
		router.unscopedAnomalies.Add(1)
		return
	}

	var key severityeventsdef.ScopeKey
	if kind == severityeventsdef.ScopeKindService {
		key = severityeventsdef.ScopeKeyForService(service)
	}
	if kind == severityeventsdef.ScopeKindService && key == 0 {
		router.unscopedAnomalies.Add(1)
		return
	}

	var evictedScorer *anomalyScorer
	var deescalations []pendingScopedDeescalation

	router.mu.Lock()
	if router.cfg.FilterWatchedScopes && kind == severityeventsdef.ScopeKindService {
		if _, watched := router.watchedScopes[key]; !watched {
			router.mu.Unlock()
			return
		}
	}
	if router.lastAdvancedSec > 0 && router.cfg.Scorer.LateAnomalyBehavior == lateAnomalyIgnore {
		cutoff := router.lastAdvancedSec - router.cfg.Scorer.ReorderingWindowSecs
		if anomaly.Timestamp <= cutoff {
			router.mu.Unlock()
			return
		}
	}
	var entry *scopedScorerEntry
	switch kind {
	case severityeventsdef.ScopeKindHost:
		if router.hostEntry == nil {
			router.hostEntry = router.createSpecialEntryLocked(severityeventsdef.ScopeKindHost, true, "_host")
		}
		entry = router.hostEntry
		router.hostAnomalies.Add(1)
	case severityeventsdef.ScopeKindWorkload:
		if router.workloadEntry == nil {
			router.workloadEntry = router.createSpecialEntryLocked(severityeventsdef.ScopeKindWorkload, false, "_workload")
		}
		entry = router.workloadEntry
		router.workloadAnomalies.Add(1)
	default:
		var ok bool
		entry, ok = router.entries[key]
		if ok {
			entry.idleSince = 0
			router.lru.MoveToFront(entry.lruElem)
		} else {
			if len(router.entries) >= router.cfg.MaxScopes {
				evictTime := max(anomaly.Timestamp, router.lastAdvancedSec)
				evictedScorer, deescalations = router.evictOneLRULocked(evictTime)
			}
			entry = router.createEntryLocked(key, service)
		}
		router.scopedAnomalies.Add(1)
	}
	router.mu.Unlock()

	if evictedScorer != nil {
		evictedScorer.clearGauges()
		deliverPendingDeescalations(deescalations)
		if router.cfg.OnScopeEvicted != nil {
			router.cfg.OnScopeEvicted(scopedEvictionReasonCapacity)
		}
	}
	entry.scorer.ProcessAnomaly(anomaly)
}

func (router *scopedAnomalyScorer) createEntryLocked(key severityeventsdef.ScopeKey, service string) *scopedScorerEntry {
	child := newAnomalyScorerBase(router.cfg.Scorer)
	if router.lastAdvancedSec > 0 {
		child.advanceStates(router.lastAdvancedSec)
	}
	if router.cfg.Gauges.enabled() {
		child.gauges = router.cfg.Gauges
		child.gaugeTag = service
	}
	entry := &scopedScorerEntry{
		kind:        severityeventsdef.ScopeKindService,
		key:         key,
		scorer:      child,
		dispatchers: make([]*scopedChildDispatcher, 0, len(router.subs)),
	}
	for _, sub := range router.subs {
		adapter := &scopedListenerAdapter{kind: severityeventsdef.ScopeKindService, key: key, listener: sub.listener}
		entry.dispatchers = append(entry.dispatchers, &scopedChildDispatcher{
			sub:        sub,
			dispatcher: severityeventsimpl.NewDispatcher(sub.cfg, adapter),
		})
	}
	entry.lruElem = router.lru.PushFront(entry)
	router.entries[key] = entry
	return entry
}

func (router *scopedAnomalyScorer) createSpecialEntryLocked(kind severityeventsdef.ScopeKind, dedupByMetric bool, gaugeTag string) *scopedScorerEntry {
	scorerCfg := router.cfg.WorkloadScorer
	if kind == severityeventsdef.ScopeKindHost {
		scorerCfg = router.cfg.HostScorer
	}
	child := newAnomalyScorerBase(scorerCfg)
	child.deduplicateByMetricName = dedupByMetric
	if router.lastAdvancedSec > 0 {
		child.advanceStates(router.lastAdvancedSec)
	}
	if router.cfg.Gauges.enabled() {
		child.gauges = router.cfg.Gauges
		child.gaugeTag = gaugeTag
	}
	entry := &scopedScorerEntry{
		kind:        kind,
		scorer:      child,
		dispatchers: make([]*scopedChildDispatcher, 0, len(router.subs)),
	}
	for _, sub := range router.subs {
		adapter := &scopedListenerAdapter{kind: kind, listener: sub.listener}
		entry.dispatchers = append(entry.dispatchers, &scopedChildDispatcher{
			sub:        sub,
			dispatcher: severityeventsimpl.NewDispatcher(sub.cfg, adapter),
		})
	}
	return entry
}

type pendingScopedDeescalation struct {
	sub      *scopedSubscription
	listener severityeventsdef.ScopedSeverityEventListener
	event    severityeventsdef.ScopedSeverityEvent
}

func deliverPendingDeescalations(deescalations []pendingScopedDeescalation) {
	for _, pending := range deescalations {
		pending.sub.mu.Lock()
		if !pending.sub.unsubscribed.Load() {
			pending.listener.OnScopedSeverityTransition(pending.event)
		}
		pending.sub.mu.Unlock()
	}
}

func appendDispatcherCOW(existing []*scopedChildDispatcher, child *scopedChildDispatcher) []*scopedChildDispatcher {
	next := make([]*scopedChildDispatcher, len(existing)+1)
	copy(next, existing)
	next[len(existing)] = child
	return next
}

func removeSubDispatcherCOW(existing []*scopedChildDispatcher, sub *scopedSubscription) ([]*scopedChildDispatcher, bool) {
	for idx, child := range existing {
		if child.sub != sub {
			continue
		}
		next := make([]*scopedChildDispatcher, 0, len(existing)-1)
		next = append(next, existing[:idx]...)
		next = append(next, existing[idx+1:]...)
		return next, true
	}
	return existing, false
}

// WatchScope adds key to the allowlist of scored scopes.
func (router *scopedAnomalyScorer) WatchScope(key severityeventsdef.ScopeKey) {
	if key == 0 {
		return
	}
	router.mu.Lock()
	router.watchedScopes[key] = struct{}{}
	router.mu.Unlock()
}

// UnwatchScope removes key from the allowlist and evicts any active child scorer for it.
func (router *scopedAnomalyScorer) UnwatchScope(key severityeventsdef.ScopeKey) {
	if key == 0 {
		return
	}
	var evictedScorer *anomalyScorer
	var deescalations []pendingScopedDeescalation

	router.mu.Lock()
	delete(router.watchedScopes, key)
	if entry, ok := router.entries[key]; ok {
		evictedScorer, deescalations = router.evictEntryLocked(entry, router.lastAdvancedSec)
	}
	router.mu.Unlock()

	if evictedScorer != nil {
		evictedScorer.clearGauges()
		deliverPendingDeescalations(deescalations)
	}
}

func (router *scopedAnomalyScorer) evictOneLRULocked(evictSec int64) (*anomalyScorer, []pendingScopedDeescalation) {
	for elem := router.lru.Back(); elem != nil; elem = elem.Prev() {
		candidate := elem.Value.(*scopedScorerEntry)
		if router.entryIsIdle(candidate) {
			router.lru.Remove(elem)
			delete(router.entries, candidate.key)
			return candidate.scorer, nil
		}
	}

	elem := router.lru.Back()
	if elem == nil {
		return nil, nil
	}
	victim := elem.Value.(*scopedScorerEntry)
	return router.evictEntryLocked(victim, evictSec)
}

func (router *scopedAnomalyScorer) evictEntryLocked(victim *scopedScorerEntry, evictSec int64) (*anomalyScorer, []pendingScopedDeescalation) {
	if victim.lruElem != nil {
		router.lru.Remove(victim.lruElem)
		victim.lruElem = nil
	}
	delete(router.entries, victim.key)

	var deescalations []pendingScopedDeescalation
	for _, child := range victim.dispatchers {
		child.mu.Lock()
		child.evicted = true
		deliveredLevel := child.dispatcher.Level()
		child.mu.Unlock()
		if deliveredLevel <= severityeventsdef.SeverityLow {
			continue
		}
		if !child.deescalatedOnEvict.CompareAndSwap(false, true) {
			continue
		}
		evt := severityeventsdef.SeverityEvent{
			Timestamp: evictSec,
			FromLevel: deliveredLevel,
			ToLevel:   severityeventsdef.SeverityLow,
			Direction: severityeventsdef.SeverityEventDeescalation,
		}
		if severityeventsimpl.EventFilterMatches(child.sub.cfg.Filter, evt) {
			deescalations = append(deescalations, pendingScopedDeescalation{
				sub:      child.sub,
				listener: child.sub.listener,
				event: severityeventsdef.ScopedSeverityEvent{
					ScopeKey: victim.key,
					Event:    evt,
				},
			})
		}
	}
	return victim.scorer, deescalations
}

func (s *anomalyScorer) isIdleForEviction() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.score.initialized &&
		s.score.level == severityeventsdef.SeverityLow &&
		len(s.pending) == 0 &&
		len(s.late) == 0 &&
		len(s.windowMap) == 0
}

func (router *scopedAnomalyScorer) entryIsIdle(entry *scopedScorerEntry) bool {
	if !entry.scorer.isIdleForEviction() {
		return false
	}
	for _, child := range entry.dispatchers {
		if child.dispatcher.Level() > severityeventsdef.SeverityLow {
			return false
		}
	}
	return true
}

// Advance implements observerdef.Correlator.
func (router *scopedAnomalyScorer) Advance(dataTime int64) {
	type advanceEntry struct {
		entry           *scopedScorerEntry
		states          []secState
		missedDiscovery severityDiscovery
		dispatchers     []*scopedChildDispatcher
	}

	router.mu.Lock()
	if dataTime > router.lastAdvancedSec {
		router.lastAdvancedSec = dataTime
	}
	specialCount := 0
	if router.hostEntry != nil {
		specialCount++
	}
	if router.workloadEntry != nil {
		specialCount++
	}
	if len(router.entries) == 0 && specialCount == 0 {
		router.mu.Unlock()
		return
	}
	snapshot := make([]advanceEntry, 0, len(router.entries)+specialCount)
	for _, entry := range router.entries {
		snapshot = append(snapshot, advanceEntry{entry: entry})
	}
	if router.hostEntry != nil {
		snapshot = append(snapshot, advanceEntry{entry: router.hostEntry})
	}
	if router.workloadEntry != nil {
		snapshot = append(snapshot, advanceEntry{entry: router.workloadEntry})
	}
	router.mu.Unlock()

	for idx := range snapshot {
		snapshot[idx].states, snapshot[idx].missedDiscovery = snapshot[idx].entry.scorer.advanceStates(dataTime)
	}

	router.mu.Lock()
	for idx := range snapshot {
		entry := snapshot[idx].entry
		if router.entryStillActiveLocked(entry) {
			snapshot[idx].dispatchers = entry.dispatchers
		}
	}
	router.mu.Unlock()

	router.testHooks.runBeforeAdvanceDeliver()

	for _, item := range snapshot {
		if len(item.states) == 0 || len(item.dispatchers) == 0 {
			continue
		}
		for _, child := range item.dispatchers {
			child.sub.mu.Lock()
			if !child.sub.unsubscribed.Load() {
				child.mu.Lock()
				if !child.evicted {
					for _, st := range item.states {
						feedDispatcherState(child.dispatcher, dataTime, st, item.missedDiscovery)
					}
				}
				child.mu.Unlock()
			}
			child.sub.mu.Unlock()
		}
	}

	idleEvicted := 0
	var evictedScorers []*anomalyScorer
	router.mu.Lock()
	for _, item := range snapshot {
		entry := item.entry
		if entry.kind != severityeventsdef.ScopeKindService || router.entries[entry.key] != entry {
			continue
		}
		if router.entryIsIdle(entry) {
			if entry.idleSince == 0 {
				entry.idleSince = dataTime
			}
			if dataTime-entry.idleSince >= router.cfg.IdleEvictionSec {
				router.lru.Remove(entry.lruElem)
				delete(router.entries, entry.key)
				idleEvicted++
				if router.cfg.Gauges.enabled() {
					evictedScorers = append(evictedScorers, entry.scorer)
				}
			}
		} else {
			entry.idleSince = 0
		}
	}
	router.mu.Unlock()

	for _, scorer := range evictedScorers {
		scorer.clearGauges()
	}
	if idleEvicted > 0 && router.cfg.OnScopeEvicted != nil {
		for range idleEvicted {
			router.cfg.OnScopeEvicted(scopedEvictionReasonIdle)
		}
	}
}

func (router *scopedAnomalyScorer) entryStillActiveLocked(entry *scopedScorerEntry) bool {
	switch entry.kind {
	case severityeventsdef.ScopeKindHost:
		return router.hostEntry == entry
	case severityeventsdef.ScopeKindWorkload:
		return router.workloadEntry == entry
	default:
		return router.entries[entry.key] == entry
	}
}

// ActiveCorrelations implements observerdef.Correlator.
func (router *scopedAnomalyScorer) ActiveCorrelations() []observerdef.ActiveCorrelation {
	return nil
}

// PendingEvents implements observerdef.Correlator.
func (router *scopedAnomalyScorer) PendingEvents() []observerdef.CorrelatorEvent {
	return nil
}

// Reset implements observerdef.Correlator.
func (router *scopedAnomalyScorer) Reset() {
	router.mu.Lock()
	oldEntries := router.entries
	oldHost := router.hostEntry
	oldWorkload := router.workloadEntry
	router.entries = make(map[severityeventsdef.ScopeKey]*scopedScorerEntry)
	router.lru = list.New()
	router.hostEntry = nil
	router.workloadEntry = nil
	router.lastAdvancedSec = 0
	router.mu.Unlock()
	router.scopedAnomalies.Store(0)
	router.hostAnomalies.Store(0)
	router.workloadAnomalies.Store(0)
	router.ignoredAnomalies.Store(0)
	router.unscopedAnomalies.Store(0)

	if router.cfg.Gauges.enabled() {
		for _, entry := range oldEntries {
			entry.scorer.clearGauges()
		}
		if oldHost != nil {
			oldHost.scorer.clearGauges()
		}
		if oldWorkload != nil {
			oldWorkload.scorer.clearGauges()
		}
	}
}

// SubscribeScopedSeverityEvents implements severityeventsdef.ScopedSubscriber.
func (router *scopedAnomalyScorer) SubscribeScopedSeverityEvents(
	cfg severityeventsdef.SeverityEventsConfiguration,
	listener severityeventsdef.ScopedSeverityEventListener,
) (severityeventsdef.ScopedSeverityEventsSubscription, error) {
	if listener == nil {
		return severityeventsdef.ScopedSeverityEventsSubscription{}, errors.New("nil scoped severity event listener")
	}

	sub := &scopedSubscription{
		cfg:      cfg,
		listener: listener,
	}
	sub.mu.Lock()
	defer sub.mu.Unlock()

	type initialSeed struct {
		entry    *scopedScorerEntry
		child    *scopedChildDispatcher
		score    scoringState
		entrySec int64
	}

	router.mu.Lock()
	router.subs = append(router.subs, sub)
	seeds := make([]initialSeed, 0, len(router.entries)+2)
	addSeed := func(entry *scopedScorerEntry) {
		if entry == nil {
			return
		}
		score, entryLastSec := entry.scorer.rawScoreSnapshot()
		adapter := &scopedListenerAdapter{kind: entry.kind, key: entry.key, listener: listener}
		child := &scopedChildDispatcher{
			sub:        sub,
			dispatcher: severityeventsimpl.NewDispatcher(cfg, adapter),
		}
		entry.dispatchers = appendDispatcherCOW(entry.dispatchers, child)
		seeds = append(seeds, initialSeed{
			entry:    entry,
			child:    child,
			score:    score,
			entrySec: entryLastSec,
		})
	}
	for _, entry := range router.entries {
		addSeed(entry)
	}
	addSeed(router.hostEntry)
	addSeed(router.workloadEntry)
	router.mu.Unlock()

	for _, seed := range seeds {
		if sub.unsubscribed.Load() {
			break
		}
		if !seed.score.initialized {
			continue
		}
		seed.child.dispatcher.DeliverInitial(seed.entrySec, seed.score.level)
		if seed.score.level <= severityeventsdef.SeverityLow || sub.unsubscribed.Load() {
			continue
		}
		router.mu.Lock()
		stillActive := router.entryStillActiveLocked(seed.entry)
		router.mu.Unlock()
		if stillActive {
			continue
		}
		deliveredLevel := seed.child.dispatcher.Level()
		if deliveredLevel <= severityeventsdef.SeverityLow || !seed.child.deescalatedOnEvict.CompareAndSwap(false, true) {
			continue
		}
		evt := severityeventsdef.SeverityEvent{
			Timestamp: seed.entrySec,
			FromLevel: deliveredLevel,
			ToLevel:   severityeventsdef.SeverityLow,
			Direction: severityeventsdef.SeverityEventDeescalation,
		}
		if severityeventsimpl.EventFilterMatches(cfg.Filter, evt) {
			listener.OnScopedSeverityTransition(severityeventsdef.ScopedSeverityEvent{
				ScopeKind: seed.entry.kind,
				ScopeKey:  seed.entry.key,
				Event:     evt,
			})
		}
	}

	var unsubOnce sync.Once
	return severityeventsdef.ScopedSeverityEventsSubscription{
		Unsubscribe: func() {
			unsubOnce.Do(func() {
				sub.unsubscribed.Store(true)
				router.unsubscribe(sub)
			})
		},
	}, nil
}

func (router *scopedAnomalyScorer) unsubscribe(sub *scopedSubscription) {
	router.mu.Lock()
	subIdx := slices.Index(router.subs, sub)
	if subIdx < 0 {
		router.mu.Unlock()
		return
	}
	router.subs = slices.Delete(router.subs, subIdx, subIdx+1)
	for _, entry := range router.entries {
		entry.dispatchers, _ = removeSubDispatcherCOW(entry.dispatchers, sub)
	}
	if router.hostEntry != nil {
		router.hostEntry.dispatchers, _ = removeSubDispatcherCOW(router.hostEntry.dispatchers, sub)
	}
	if router.workloadEntry != nil {
		router.workloadEntry.dispatchers, _ = removeSubDispatcherCOW(router.workloadEntry.dispatchers, sub)
	}
	router.mu.Unlock()
}
