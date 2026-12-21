// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package observerimpl

import (
	"fmt"
	"maps"
	"math"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/DataDog/datadog-agent/comp/anomalydetection/internal/logging"
	observerdef "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/def"
	"github.com/DataDog/datadog-agent/pkg/metrics"
	"github.com/DataDog/datadog-agent/pkg/tagset"
	"github.com/hashicorp/golang-lru/v2/simplelru"
)

// Note: stateView is defined in stateview.go and provides read-only access
// to engine state for consumers like the testbench UI.

// anomalyDedupKey is a map key for O(1) anomaly deduplication.
type anomalyDedupKey struct {
	sourceRef       observerdef.SeriesRef
	sourceAggregate observerdef.Aggregate
	detectorName    string
	timestamp       int64
}

const (
	maxLiveAnomalyDedupEntries          = 5_000
	anomalyDedupEvictionReasonCapacity  = "capacity"
	anomalyDedupEvictionReasonSeries    = "series_evicted"
	anomalyDedupEvictionReasonRetention = "retention"
)

type anomalyDedupEntry struct {
	// expiresAt is expressed in data time. Zero disables time-based expiry.
	expiresAt int64
}

// anomalyDeduper suppresses detector outputs that are re-emitted across
// consecutive advances. Live mode uses a fixed-size LRU; testbench history mode
// intentionally uses an unbounded map for finite replays.
type anomalyDeduper struct {
	live       *simplelru.LRU[anomalyDedupKey, anomalyDedupEntry]
	replay     map[anomalyDedupKey]struct{}
	nextExpiry int64
}

func newAnomalyDeduper(maxEntries int) (anomalyDeduper, error) {
	if maxEntries <= 0 {
		return anomalyDeduper{replay: make(map[anomalyDedupKey]struct{})}, nil
	}
	cache, err := simplelru.NewLRU[anomalyDedupKey, anomalyDedupEntry](maxEntries, nil)
	if err != nil {
		// Unreachable: NewLRU only rejects non-positive sizes, handled above.
		return anomalyDeduper{}, fmt.Errorf("anomaly deduper: %w", err)
	}
	return anomalyDeduper{live: cache}, nil
}

func anomalyDedupCapacity(trackHistory bool) int {
	if trackHistory {
		return 0
	}
	return maxLiveAnomalyDedupEntries
}

// Detector outputs always carry a storage series reference.
func anomalyDedupKeyFor(anomaly observerdef.Anomaly) anomalyDedupKey {
	return anomalyDedupKey{
		sourceRef:       anomaly.SourceRef.Ref,
		sourceAggregate: anomaly.SourceRef.Aggregate,
		detectorName:    anomaly.DetectorName,
		timestamp:       anomaly.Timestamp,
	}
}

func (d *anomalyDeduper) accept(key anomalyDedupKey, expiresAt int64) (accepted bool, capacityEvicted int) {
	if d.live == nil {
		if _, duplicate := d.replay[key]; duplicate {
			return false, 0
		}
		d.replay[key] = struct{}{}
		return true, 0
	}
	if _, duplicate := d.live.Get(key); duplicate {
		return false, 0
	}
	if expiresAt > 0 && (d.nextExpiry == 0 || expiresAt < d.nextExpiry) {
		d.nextExpiry = expiresAt
	}
	if d.live.Add(key, anomalyDedupEntry{expiresAt: expiresAt}) {
		return true, 1
	}
	return true, 0
}

// removeExpired discards live dedup entries after their source series can no
// longer retain the point that produced them. Replay mode keeps complete history.
func (d *anomalyDeduper) removeExpired(dataTime int64) int {
	if d.live == nil || d.nextExpiry == 0 || dataTime <= d.nextExpiry {
		return 0
	}
	removed := 0
	nextExpiry := int64(0)
	for _, key := range d.live.Keys() {
		entry, exists := d.live.Peek(key)
		if !exists || entry.expiresAt == 0 {
			continue
		}
		if dataTime > entry.expiresAt {
			d.live.Remove(key)
			removed++
			continue
		}
		if nextExpiry == 0 || entry.expiresAt < nextExpiry {
			nextExpiry = entry.expiresAt
		}
	}
	d.nextExpiry = nextExpiry
	return removed
}

// removeSourceRefs discards live dedup entries for storage series that no longer
// exist. The scan is bounded by maxLiveAnomalyDedupEntries and happens only when
// storage evicts series. Replay mode retains complete dedup history.
func (d *anomalyDeduper) removeSourceRefs(refs []observerdef.SeriesRef) int {
	if d.live == nil || len(refs) == 0 {
		return 0
	}
	removedRefs := make(map[observerdef.SeriesRef]struct{}, len(refs))
	for _, ref := range refs {
		removedRefs[ref] = struct{}{}
	}
	removed := 0
	for _, key := range d.live.Keys() {
		if _, exists := removedRefs[key.sourceRef]; exists {
			if d.live.Remove(key) {
				removed++
			}
		}
	}
	return removed
}

// engine is the shared orchestration core for the observer pipeline.
// It encapsulates storage, log extraction, detection, and correlation,
// providing a single execution path used by both the live observer and testbench.
//
// The engine does not own reporters or scheduling policy. It accepts explicit
// Advance calls and returns results that callers route to their own outputs.
type engine struct {
	// mu protects detectors, correlators, extractors, logObservers,
	// lastAnalyzedDataTime, and latestDataTime from concurrent access.
	// Writers (Advance, Reset, SetDetectors, SetCorrelators, SetExtractors)
	// take a write lock; readers (stateView methods) take a read lock.
	mu sync.RWMutex

	storage         *timeSeriesStorage
	extractors      []observerdef.LogMetricsExtractor
	detectors       []detectorRegistration
	correlators     []observerdef.Correlator
	logCounts       *materializedLogCountBucketizer
	errorCounts     *materializedLogCountBucketizer
	logKeyGenerator *SliceKeyGenerator

	// scorer is a typed pointer to the anomaly scorer (when present).
	// It is also included in correlators for processing; this pointer is used
	// only for ScoreState() introspection without a type assertion at read time.
	scorer *anomalyScorer

	// scopedScorer is the optional per-service scorer router (also in correlators).
	scopedScorer *scopedAnomalyScorer

	// scheduler decides when the engine should advance analysis.
	scheduler schedulerPolicy

	// logObservers are detectors that also implement LogObserver.
	// Cached at construction time to avoid repeated type assertions.
	logObservers []observerdef.LogObserver

	// lastAnalyzedDataTime is the data timestamp up to which detection has run.
	lastAnalyzedDataTime int64

	// latestDataTime is the latest data timestamp seen across all ingested observations.
	latestDataTime int64

	// inactiveSeriesEvictionChecked tracks the advance timestamp of the last
	// inactivity scan. It is engine-goroutine owned, like storage mutation.
	inactiveSeriesEvictionChecked   bool
	lastInactiveSeriesEvictionCheck int64

	// lastFreshnessSampleCutoff is the last advance cutoff sampled for
	// freshness. Freshness is sampled at most once per data-time second.
	// Guarded by mu.
	lastFreshnessSampleCutoff int64

	// pendingFreshSeries batches sampled fresh-series counts until the next
	// telemetry publication.
	pendingFreshSeries atomic.Uint64

	// Cross-advance detector deduplication is always active. Full anomaly history
	// and its introspection indexes are populated only for testbench/replay.
	anomalyDeduper             anomalyDeduper
	trackAnomalyHistory        bool
	trackDetectorOutputHistory bool
	rawAnomalies               []observerdef.Anomaly
	detectorOutputAnomalies    []observerdef.Anomaly
	rawAnomalyMu               sync.RWMutex
	totalAnomalyCount          int             // total count ever (no cap)
	uniqueAnomalySources       map[string]bool // testbench-only, capped unique source set

	// Accumulated correlations — populated only when trackCorrelationHistory is true.
	// Correlators maintain sliding windows that evict old state, but for
	// testbench/replay we want the full history. This map accumulates
	// every correlation ever seen, keyed by Pattern string, updating
	// existing entries when the correlator reports a newer version.
	// In live production mode this field is nil and accumulateCorrelations is a no-op,
	// so the map write + eviction scan on every Advance is avoided.
	accumulatedCorrelations map[string]observerdef.ActiveCorrelation
	correlationMu           sync.RWMutex
	// maxCorrelations caps accumulatedCorrelations. 0 = built-in default (500),
	// -1 = unlimited (testbench replay). Only meaningful when trackCorrelationHistory.
	maxCorrelations int
	// trackCorrelationHistory gates accumulateCorrelations calls. Set from
	// StorageConfig.TrackCorrelationHistory in ResetForReplay; never set in the
	// live agent path (newEngine in observer.go).
	trackCorrelationHistory bool

	// emissionCounts aggregates accepted emissions between telemetry drains.
	emissionCounts map[emissionKey]uint64

	// Optional callbacks for direct telemetry emission.
	onStorageSeriesEvicted  func(reason string, count int)
	onStorageCapacityHit    func()
	onErrorCountCapacityHit func()
	onAnomalyDedupEvicted   func(reason string, count int)
	onAdvanceSkipped        func(reason string)

	// Event subscription management.
	sinks   []eventSink
	sinksMu sync.RWMutex

	// Replay progress counters (atomic, lock-free reads).
	replayTimestampsDone  atomic.Int64
	replayTimestampsTotal atomic.Int64
	replayAdvances        atomic.Int64
	replayAnomalies       atomic.Int64
	replayPhase           atomic.Value // string: "", "loading", "detecting", "done"

	// Optional instrumentation for live/replay parity debugging.
	onDetectDigest func(detectDigest)
	instrStorage   *instrumentedStorage
	onAdvance      func(advanceEntry) // scheduler trace

	// Counters for data ingestion anomalies, reset after each advance.
	latePoints         atomic.Int64     // points ingested after their timestamp was already analyzed
	latePointsBySource map[string]int64 // per-source breakdown (single-goroutine access from run loop)
	handles            []*handle        // registered handles for per-source drop collection
	handlesMu          sync.Mutex       // protects handles slice

	// sourceTagCache memoises the source tag and its immutable tag view used in
	// IngestLog. Sources are a small bounded set (e.g. "logs", "profiles",
	// "traces"), so a single-goroutine map is plenty; access is confined to the
	// engine run loop. Lock-free via atomic.Pointer to a copy-on-write map so we
	// don't add a mutex to the hot path.
	sourceTagCache atomic.Pointer[map[string]cachedSourceTag]

	// errorCountHeartbeats throttles active-service zero heartbeats to at most
	// one per five-second bucket per canonical (host, service, env) scope.
	// Single-goroutine access from the engine run loop.
	errorCountHeartbeats map[errorCountScopeKey]int64

	// baseline is accessed only from the engine run goroutine.
	baseline *baselineController

	// metricFilter provides package-wide metric-type filtering for both external
	// and log-derived metrics.
	metricFilter       *metricsFilterRules
	pipelineTypeFilter atomic.Uint32
	// normalizeCounters is enabled only for the opt-in metric pipeline.
	normalizeCounters bool
}

// emissionKey identifies a detector emission telemetry series.
type emissionKey struct {
	detector string
	kind     string
	severity string
}

// engineConfig holds the parameters for constructing an engine.
type engineConfig struct {
	storage      *timeSeriesStorage
	extractors   []observerdef.LogMetricsExtractor
	detectors    []detectorRegistration
	correlators  []observerdef.Correlator
	metricFilter *metricsFilterRules
	// scorer is the optional unified anomaly scorer. When non-nil, it is also
	// appended to correlators so it participates in the normal correlator loop.
	scorer *anomalyScorer
	// scopedScorer is the optional per-service scorer router appended to correlators.
	scopedScorer *scopedAnomalyScorer
	// scheduler is the scheduling policy. If nil, defaults to currentBehaviorPolicy.
	scheduler schedulerPolicy

	// trackAnomalyHistory enables full raw anomaly history for testbench replay.
	// Live production engines leave this false and retain only bounded dedup state.
	trackAnomalyHistory bool
	// trackDetectorOutputHistory retains every detector return value before
	// downstream pipeline filtering. Used only by finite replay comparisons.
	trackDetectorOutputHistory bool
	// trackCorrelationHistory enables the accumulated-correlations map.
	// Only used in tests and testbench replay; live production engines leave this false.
	trackCorrelationHistory bool
	baseline                BaselineConfig
	logCountBuckets         LogCountBucketConfig
}

// newEngine creates an engine with the given configuration.
func newEngine(cfg engineConfig) (*engine, error) {
	sched := cfg.scheduler
	if sched == nil {
		sched = &currentBehaviorPolicy{}
	}
	if err := validateUniqueExtractorNames(cfg.extractors); err != nil {
		return nil, err
	}

	deduper, err := newAnomalyDeduper(anomalyDedupCapacity(cfg.trackAnomalyHistory))
	if err != nil {
		return nil, err
	}
	for i := range cfg.detectors {
		cfg.detectors[i].timing = &detectorTiming{}
	}

	// Include the scorer in correlators so it participates in the normal loop.
	correlators := cfg.correlators
	if cfg.scorer != nil {
		correlators = append(correlators, cfg.scorer)
	}
	if cfg.scopedScorer != nil {
		correlators = append(correlators, cfg.scopedScorer)
	}

	e := &engine{
		storage:           cfg.storage,
		extractors:        cfg.extractors,
		errorCounts:       errorCountBucketizer(cfg.extractors),
		detectors:         withLogFailureFilters(cfg.detectors),
		correlators:       correlators,
		logKeyGenerator:   NewSliceKeyGenerator(),
		scorer:            cfg.scorer,
		scopedScorer:      cfg.scopedScorer,
		scheduler:         sched,
		metricFilter:      cfg.metricFilter,
		normalizeCounters: usesMetricPipeline(cfg.detectors),

		anomalyDeduper:             deduper,
		trackAnomalyHistory:        cfg.trackAnomalyHistory,
		trackDetectorOutputHistory: cfg.trackDetectorOutputHistory,
		trackCorrelationHistory:    cfg.trackCorrelationHistory,
		emissionCounts:             make(map[emissionKey]uint64),
	}
	if cfg.logCountBuckets.Enabled {
		e.logCounts = newMaterializedLogCountBucketizer(cfg.logCountBuckets)
	}
	if cfg.baseline.Enabled {
		e.baseline = newBaselineController(cfg.baseline, baselineDetectorNames(cfg.detectors))
	}
	e.syncPipelineTypeFilter(cfg.detectors)

	// Cache log observers from detectors.
	for _, registration := range e.detectors {
		d := registration.detector
		if lo, ok := d.(observerdef.LogObserver); ok {
			e.logObservers = append(e.logObservers, lo)
		}
	}

	return e, nil
}

// enableDetectDigestRecording sets a callback invoked after each Detect() call
// with a digest of the detection output and input hash. Pass nil to disable.
func (e *engine) enableDetectDigestRecording(fn func(detectDigest)) {
	e.onDetectDigest = fn
	if fn != nil {
		e.instrStorage = newInstrumentedStorage(e.storage)
	} else {
		e.instrStorage = nil
	}
}

// Subscribe registers an event sink to receive engine events.
// Returns an unsubscribe function that removes the sink.
func (e *engine) Subscribe(sink eventSink) func() {
	e.sinksMu.Lock()
	e.sinks = append(e.sinks, sink)
	// Capture the sink pointer for removal.
	registered := sink
	e.sinksMu.Unlock()

	return func() {
		e.sinksMu.Lock()
		defer e.sinksMu.Unlock()
		for i, s := range e.sinks {
			if s == registered {
				e.sinks = append(e.sinks[:i], e.sinks[i+1:]...)
				return
			}
		}
	}
}

// emit sends an event to all registered sinks.
func (e *engine) emit(evt engineEvent) {
	e.sinksMu.RLock()
	sinks := make([]eventSink, len(e.sinks))
	copy(sinks, e.sinks)
	e.sinksMu.RUnlock()

	for _, sink := range sinks {
		sink.onEngineEvent(evt)
	}
}

// registerHandle adds a handle to the engine's handle list so that per-source
// drop counts can be collected at advance time.
func (e *engine) registerHandle(h *handle) {
	e.handlesMu.Lock()
	e.handles = append(e.handles, h)
	e.handlesMu.Unlock()
}

// sourceTagForIngest returns "observer_source:<source>" with memoisation so
// IngestLog / IngestMetric don't allocate a fresh string per ingest. The
// source set is small and bounded; a copy-on-write map indexed via an
// atomic.Pointer keeps reads lock-free on the hot path.
//
// The bounded-source assumption: every production caller of obs.GetHandle()
// passes a statically-defined string constant. As of this writing the full
// set is:
//   - "all-metrics"          (pkg/aggregator/demultiplexer_agent.go)
//   - "logs"                 (comp/anomalydetection/logssource/impl/logssource.go)
//   - "agent-internal-logs"  (comp/anomalydetection/observer/impl/observer.go)
//
// If a future caller ever passes a user-controlled or per-container source
// string, the COW map becomes unbounded and this memoisation strategy is
// the wrong shape (use sync.Map or a bounded LRU). Adding an entry to that
// list above means revisiting this function.
type cachedSourceTag struct {
	value string
	tags  tagset.CompositeTags
}

func (e *engine) sourceTagForIngest(source string) cachedSourceTag {
	if m := e.sourceTagCache.Load(); m != nil {
		if tag, ok := (*m)[source]; ok {
			return tag
		}
	}
	tag := cachedSourceTag{value: "observer_source:" + source}
	tag.tags = tagset.CompositeTagsFromSlice([]string{tag.value})
	for {
		old := e.sourceTagCache.Load()
		newMap := make(map[string]cachedSourceTag, 4)
		if old != nil {
			maps.Copy(newMap, *old)
		}
		newMap[source] = tag
		if e.sourceTagCache.CompareAndSwap(old, &newMap) {
			break
		}
	}
	return tag
}

// isMetricTypeAllowed reports whether mt is permitted by the configured metric-type filter.
func (e *engine) isMetricTypeAllowed(mt metrics.MetricType) bool {
	if e.metricFilter != nil {
		return e.metricFilter.isMetricTypeAllowed(mt)
	}
	return metricTypeFilter(e.pipelineTypeFilter.Load()).isTypeAllowed(mt)
}

// IngestMetric stores a metric observation and consults the scheduler policy
// to determine whether detectors should advance. Returns advance requests
// that the caller should execute via Advance.
func (e *engine) IngestMetric(source string, m *metricObs) []advanceRequest {
	if !e.isMetricTypeAllowed(m.metricType) {
		return nil
	}
	addResult := e.storage.addWithKeyAndHost(source, m.name, m.host, m.value, m.timestamp, m.tags, m.storageKey, m.metricType, 0, e.normalizeCounters)
	e.handleCapacityEvictions(addResult.CapacityEvictedRefs)
	if e.errorCounts != nil {
		if service, env := extractErrorCountScopeFromComposite(m.tags); service != "" {
			e.recordErrorCountHeartbeat(m.host, service, env, m.timestamp)
		}
	}
	// Track points that arrive after their timestamp was already analyzed.
	// These points are in storage but were invisible to detectors at analysis time.
	if m.timestamp <= e.lastAnalyzedDataTime {
		e.latePoints.Add(1)
		if e.latePointsBySource == nil {
			e.latePointsBySource = make(map[string]int64)
		}
		e.latePointsBySource[source]++
	}
	e.trackLatestDataTime(m.timestamp)
	return e.scheduler.onObservation(m.timestamp, e.schedulerState())
}

// IngestErrorCountHeartbeat records a zero-count liveness heartbeat for a
// below-minimum log dropped by handle admission, advancing data time and
// scheduler state identically to a non-error log ingested during replay.
func (e *engine) IngestErrorCountHeartbeat(host, service, env string, timestamp int64) []advanceRequest {
	e.recordErrorCountHeartbeat(host, service, env, timestamp)
	e.trackLatestDataTime(timestamp)
	return e.scheduler.onObservation(timestamp, e.schedulerState())
}

// recordErrorCountHeartbeat keeps an active (host, service, env) scope's
// log.errors.count series alive with zero-compressed buckets so statistical
// changepoint detectors have baseline history before the first error arrives.
func (e *engine) recordErrorCountHeartbeat(host, service, env string, timestamp int64) {
	if e.errorCounts == nil || !e.isMetricTypeAllowed(metrics.CountType) {
		return
	}
	bucket := timestamp / defaultLogCountBucketSeconds
	key := errorCountScopeKey{host: host, service: service, env: env}
	if e.errorCountHeartbeats == nil {
		e.errorCountHeartbeats = make(map[errorCountScopeKey]int64)
	}
	if last, ok := e.errorCountHeartbeats[key]; ok && last >= bucket {
		return
	}
	if _, exists := e.errorCountHeartbeats[key]; !exists && len(e.errorCountHeartbeats) >= errorCountMaxPendingSeries {
		pruneBefore := bucket - defaultLogCountIdleTTLSeconds/defaultLogCountBucketSeconds
		for k, last := range e.errorCountHeartbeats {
			if last < pruneBefore {
				delete(e.errorCountHeartbeats, k)
			}
		}
	}
	tags := errorCountScopeTags(service, env)
	contextKey := e.contextKeyForLogComposite(logErrorCountMetric, host, tags)
	seriesKey := storageKeyForContextKey(LogErrorCountExtractorName, contextKey)
	if e.baseline != nil && e.baseline.config.MuteNoisyMetrics && len(e.baseline.mutedHashes) > 0 {
		if _, muted := e.baseline.mutedHashes[seriesKey]; muted {
			return
		}
	}
	if !e.errorCounts.hasErrorCountCapacity(seriesKey, timestamp, false) {
		return
	}
	zeroMetric := observerdef.MetricOutput{
		Name:       logErrorCountMetric,
		Value:      0,
		Tags:       tags,
		MetricType: metrics.CountType,
		HasContext: true,
		Context: observerdef.MetricContext{
			Source:  LogErrorCountExtractorName,
			Service: service,
		},
	}
	if e.errorCounts.observe(LogErrorCountExtractorName, zeroMetric, host, timestamp, tags, seriesKey) {
		if _, exists := e.errorCountHeartbeats[key]; exists || len(e.errorCountHeartbeats) < errorCountMaxPendingSeries {
			e.errorCountHeartbeats[key] = bucket
		}
	}
}

// IngestLog processes a log observation: runs extractors to produce virtual metrics,
// notifies log observers, and consults the scheduler policy to determine whether
// detectors should advance. Returns advance requests that the caller should execute.
func (e *engine) IngestLog(source string, l *logObs) []advanceRequest {
	sourceTag := e.sourceTagForIngest(source)
	var group TagGroupByKey
	var groupReady bool
	var errorCountObserved bool
	for _, extractor := range e.extractors {
		var out observerdef.LogMetricsExtractorOutput
		if grouped, ok := extractor.(groupedLogExtractor); ok {
			if !groupReady {
				group = resolveLogGroupFn(l)
				groupReady = true
			}
			out = grouped.processLogWithGroup(l, group)
		} else {
			out = extractor.ProcessLog(l)
		}
		e.removeEvictedMetricSeries(extractor.Name(), out.EvictedMetricNames)
		for _, m := range out.Metrics {
			if !e.isMetricTypeAllowed(m.MetricType) {
				continue
			}
			tags := m.Tags
			if extractor.Name() != LogErrorCountExtractorName && !tags.Find(func(tag string) bool { return tag == sourceTag.value }) {
				sourceTags, _ := sourceTag.tags.UnsafeGet()
				tags = tagset.CombineCompositeTagsAndSlice(tags, sourceTags)
			}
			host := m.Host
			if host == "" {
				host = l.hostname
			}
			contextKey := e.contextKeyForLogComposite(m.Name, host, tags)
			if extractor.Name() != LogErrorCountExtractorName && l.service != "" && !hasExactServiceTag(tags, l.service) {
				contextKey ^= fnv64aString(l.service)
			}
			seriesKey := storageKeyForContextKey(extractor.Name(), contextKey)
			if e.baseline != nil && e.baseline.config.MuteNoisyMetrics && len(e.baseline.mutedHashes) > 0 {
				if _, ok := e.baseline.mutedHashes[seriesKey]; ok {
					continue
				}
			}
			timestamp := l.timestampMs / 1000
			buckets := e.logCounts
			if extractor.Name() == LogErrorCountExtractorName {
				errorCountObserved = true
				buckets = e.errorCounts
				if buckets != nil && !buckets.hasErrorCountCapacity(seriesKey, timestamp, true) {
					if e.onErrorCountCapacityHit != nil {
						e.onErrorCountCapacityHit()
					}
					continue
				}
			}
			if buckets != nil && buckets.handlesMetric(m) {
				if !buckets.observe(extractor.Name(), m, host, timestamp, tags, seriesKey) {
					e.latePoints.Add(1)
					if e.latePointsBySource == nil {
						e.latePointsBySource = make(map[string]int64)
					}
					e.latePointsBySource[source]++
				}
				continue
			}
			res := e.storage.AddWithKeyAndHostComposite(extractor.Name(), m.Name, host, m.Value, timestamp, tags, seriesKey, m.MetricType)
			e.handleCapacityEvictions(res.CapacityEvictedRefs)
			if m.HasContext && res.Ref >= 0 {
				e.storage.SetContext(res.Ref, m.Context)
			}
		}
	}
	dataTimeSec := l.timestampMs / 1000
	if e.errorCounts != nil && !errorCountObserved {
		service, env := extractErrorCountScopeFromSlice(l.service, l.tags)
		e.recordErrorCountHeartbeat(l.hostname, service, env, dataTimeSec)
	}
	for _, lo := range e.logObservers {
		lo.ProcessLog(l)
	}
	e.trackLatestDataTime(dataTimeSec)
	return e.scheduler.onObservation(dataTimeSec, e.schedulerState())
}

func (e *engine) contextKeyForLogComposite(name, host string, tags tagset.CompositeTags) uint64 {
	return uint64(e.logKeyGenerator.GenerateComposite(name, host, tags))
}

func hasExactServiceTag(tags tagset.CompositeTags, service string) bool {
	return tags.Find(func(tag string) bool {
		return len(tag) == len("service:")+len(service) &&
			strings.HasPrefix(tag, "service:") &&
			tag[len("service:"):] == service
	})
}

// removeEvictedMetricSeries removes all storage series for the given metric
// names in namespace. Called when an extractor GC/LRU evicts a pattern cluster.
func (e *engine) removeEvictedMetricSeries(namespace string, evictedNames []string) {
	var freedAll []observerdef.SeriesRef
	for _, name := range evictedNames {
		if name == "" {
			continue
		}
		for _, buckets := range []*materializedLogCountBucketizer{e.logCounts, e.errorCounts} {
			if buckets == nil {
				continue
			}
			buckets.removeMetricName(namespace, name)
		}
		freedAll = append(freedAll, e.storage.RemoveSeriesByMetricName(namespace, name)...)
	}
	if len(freedAll) > 0 && e.onStorageSeriesEvicted != nil {
		e.onStorageSeriesEvicted("extractor", len(freedAll))
	}
	e.fanOutSeriesRemoval(freedAll)
}

// handleCapacityEvictions synchronizes every state holder after storage makes
// room for a newly admitted series or the post-advance safety check finds an
// over-capacity catalog.
func (e *engine) handleCapacityEvictions(freed []observerdef.SeriesRef) {
	if len(freed) == 0 {
		return
	}
	for _, buckets := range []*materializedLogCountBucketizer{e.logCounts, e.errorCounts} {
		if buckets != nil {
			buckets.removeSeriesByRefs(freed)
		}
	}
	if e.onStorageCapacityHit != nil {
		e.onStorageCapacityHit()
	}
	if e.onStorageSeriesEvicted != nil {
		e.onStorageSeriesEvicted("capacity", len(freed))
	}
	e.fanOutSeriesRemoval(freed)
}

// fanOutSeriesRemoval notifies every detector that implements the optional
// SeriesRemover interface that the listed SeriesRefs have been freed by
// storage. This keeps detector-side per-series state (BOCPD posterior maps,
// ScanMW/ScanWelch segment trackers, seriesDetectorAdapter visible-count
// maps) symmetric with storage so the LRU caps placed on extractors'
// contexts actually translate into bounded heap usage end-to-end.
//
// The caller (removeEvictedMetricSeries / Reset / future GC paths) is
// responsible for invoking this with whatever refs storage actually freed.
// Detectors are expected to ignore unknown refs, so it's safe to broadcast
// the same ref list to all of them.
//
// Concurrency invariant: this method, like every method on engine and
// every detector RemoveSeries / Detect callback, runs only on the single
// goroutine driving observerImpl.run() (observer.go). Ingest, advance,
// detection, and these eviction fan-outs are all serialised through that
// loop, so detector implementations may mutate per-series state without
// taking their own locks. Adding a new caller of this function from a
// different goroutine would break that invariant for every detector.
func (e *engine) fanOutSeriesRemoval(refs []observerdef.SeriesRef) {
	e.removeAnomalyDedupSourceRefs(refs)
	e.mu.RLock()
	detectors := e.detectors
	e.mu.RUnlock()
	fanOutSeriesRemoval(detectors, refs)
}

func fanOutSeriesRemoval(detectors []detectorRegistration, refs []observerdef.SeriesRef) {
	if len(refs) == 0 || len(detectors) == 0 {
		return
	}
	for _, registration := range detectors {
		d := registration.detector
		if remover, ok := d.(observerdef.SeriesRemover); ok {
			remover.RemoveSeries(refs)
		}
	}
}

// trackLatestDataTime updates latestDataTime if the given timestamp is newer.
func (e *engine) trackLatestDataTime(dataTimeSec int64) {
	e.mu.Lock()
	if dataTimeSec > e.latestDataTime {
		e.latestDataTime = dataTimeSec
	}
	e.mu.Unlock()
}

// schedulerState returns the current scheduler-relevant state.
func (e *engine) schedulerState() schedulerState {
	return schedulerState{
		lastAnalyzedDataTime: e.lastAnalyzedDataTime,
		latestDataTime:       e.latestDataTime,
	}
}

// advanceResult holds the outputs from an Advance call.
type advanceResult struct {
	anomalies        []observerdef.Anomaly
	correlatorEvents []observerdef.CorrelatorEvent
}

// Advance runs detectors and correlators up to the given event time.
// It returns all anomalies produced and updates the lastAnalyzedDataTime.
// The caller is responsible for routing anomalies to reporters or UI.
func (e *engine) Advance(upToSec int64) advanceResult {
	return e.advanceWithReason(upToSec, advanceReasonManual)
}

// advanceWithReason runs detectors and correlators up to the given event time,
// recording the reason for the advance in the emitted event.
func (e *engine) advanceWithReason(upToSec int64, reason advanceReason) advanceResult {
	// Snapshot mutable fields under the lock. We cannot hold mu during
	// runDetectorsAndCorrelators because emit() callbacks may re-enter
	// stateView methods that take mu.RLock, causing a deadlock.
	e.mu.Lock()
	if upToSec <= e.lastAnalyzedDataTime {
		if e.onAdvanceSkipped != nil {
			e.onAdvanceSkipped(advanceReasonString(reason))
		}
		e.mu.Unlock()
		return advanceResult{}
	}
	previousCutoff := e.lastAnalyzedDataTime
	sampleFreshness := upToSec > e.lastFreshnessSampleCutoff
	if sampleFreshness {
		e.lastFreshnessSampleCutoff = upToSec
	}
	detectors := e.detectors
	correlators := e.correlators
	e.lastAnalyzedDataTime = upToSec
	e.mu.Unlock()

	if e.onAdvance != nil {
		var lateBySource map[string]int64
		if len(e.latePointsBySource) > 0 {
			lateBySource = e.latePointsBySource
			e.latePointsBySource = nil
		}
		var totalDrops int64
		var dropsBySource map[string]int64
		e.handlesMu.Lock()
		for _, h := range e.handles {
			n := h.dropCount.Swap(0)
			if n > 0 {
				totalDrops += n
				if dropsBySource == nil {
					dropsBySource = make(map[string]int64)
				}
				dropsBySource[h.source] += n
			}
		}
		e.handlesMu.Unlock()
		e.onAdvance(advanceEntry{
			DataTime:           upToSec,
			Reason:             advanceReasonString(reason),
			LatePoints:         e.latePoints.Swap(0),
			LatePointsBySource: lateBySource,
			DroppedObs:         totalDrops,
			DroppedBySource:    dropsBySource,
		})
	}

	if e.baseline != nil {
		e.baseline.start(upToSec)
		// Complete windows before detecting at their exact end. This removes
		// series globally before a slower detector can process them again.
		e.completeDueBaselines(upToSec)
	}
	for _, buckets := range []*materializedLogCountBucketizer{e.logCounts, e.errorCounts} {
		if buckets != nil {
			e.handleCapacityEvictions(buckets.flush(e.storage, upToSec))
		}
	}
	// Inactivity eviction happens after materialized log-count buckets have
	// restored their real last-observation activity time, and before detectors
	// can recreate state for series that are no longer relevant.
	e.evictInactiveSeries(upToSec, detectors)
	e.removeExpiredAnomalyDedup(upToSec)

	if sampleFreshness {
		freshCount := e.storage.FreshSeriesCount(observerdef.TelemetryNamespace, upToSec, previousCutoff)
		if freshCount > 0 {
			e.pendingFreshSeries.Add(uint64(freshCount))
		}
	}

	result := e.runDetectorsAndCorrelatorsSnapshot(upToSec, detectors, correlators)

	// Admission normally keeps storage within its cap. Retain this post-advance
	// check as a safety net for direct storage writes and configuration changes.
	e.handleCapacityEvictions(e.storage.EvictDefault())

	e.emit(engineEvent{
		kind:      eventAdvanceCompleted,
		timestamp: upToSec,
		advanceCompleted: &advanceCompletedEvent{
			advancedToSec:    upToSec,
			reason:           reason,
			anomalyCount:     len(result.anomalies),
			anomalies:        result.anomalies,
			correlatorEvents: result.correlatorEvents,
		},
	})

	return result
}

func (e *engine) evictInactiveSeries(upToSec int64, detectors []detectorRegistration) {
	e.mu.Lock()
	cfg := e.storage.cfg
	if cfg.InactiveSeriesTTLSeconds <= 0 || cfg.InactiveSeriesCheckIntervalSeconds <= 0 {
		e.mu.Unlock()
		return
	}
	if e.inactiveSeriesEvictionChecked && upToSec-e.lastInactiveSeriesEvictionCheck < cfg.InactiveSeriesCheckIntervalSeconds {
		e.mu.Unlock()
		return
	}
	e.inactiveSeriesEvictionChecked = true
	e.lastInactiveSeriesEvictionCheck = upToSec
	e.mu.Unlock()

	freed := e.storage.EvictInactiveBefore(upToSec - cfg.InactiveSeriesTTLSeconds)
	if len(freed) == 0 {
		return
	}
	for _, buckets := range []*materializedLogCountBucketizer{e.logCounts, e.errorCounts} {
		if buckets == nil {
			continue
		}
		buckets.removeSeriesByRefs(freed)
	}
	if e.onStorageSeriesEvicted != nil {
		e.onStorageSeriesEvicted("inactive", len(freed))
	}
	e.removeAnomalyDedupSourceRefs(freed)
	fanOutSeriesRemoval(detectors, freed)
}

// recordEmission accumulates one accepted detector emission for telemetry.
func (e *engine) recordEmission(detector, kind, severity string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.emissionCounts[emissionKey{detector: detector, kind: kind, severity: severity}]++
}

// drainEmissionCounts returns and clears pending emission counts.
func (e *engine) drainEmissionCounts() map[emissionKey]uint64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	counts := e.emissionCounts
	e.emissionCounts = make(map[emissionKey]uint64)
	return counts
}

// runDetectorsAndCorrelatorsSnapshot runs the given detectors and correlators.
// Uses explicit slices so the caller can snapshot them under a lock.
//
// Scan detectors (ScanMW, ScanWelch) emit anomalies with historical changepoint
// timestamps that may be hundreds of seconds behind upTo. The correlator's
// currentDataTime persists across calls at the previous upTo, so advancing
// correlators to upTo after processing would evict just-formed clusters before
// they can be accumulated. We accumulate correlations BEFORE advancing so
// clusters are captured while still alive.
func (e *engine) runDetectorsAndCorrelatorsSnapshot(upTo int64, detectors []detectorRegistration, correlators []observerdef.Correlator) advanceResult {
	var allAnomalies []observerdef.Anomaly
	severityConfig := DefaultAnomalyScorerConfig().AnomalyScorerConfig
	if e.scorer != nil {
		severityConfig = e.scorer.config.AnomalyScorerConfig
	}

	// Detect, deduplicate, and feed anomalies to correlators.
	for _, registration := range detectors {
		detector := registration.detector
		// Use instrumented storage when digest recording is active.
		storageForDetect := observerdef.StorageReader(e.storage)
		if e.instrStorage != nil {
			e.instrStorage.inner = e.storage // rebind in case storage was swapped
			e.instrStorage.reset()
			storageForDetect = e.instrStorage
		}

		var result observerdef.DetectionResult
		pipeline, isPipeline := detector.(*MetricPipeline)
		if isPipeline {
			result = detector.Detect(storageForDetect, upTo, registration.filter)
		} else {
			start := time.Now()
			result = detector.Detect(storageForDetect, upTo, registration.filter)
			duration := time.Since(start)
			e.mu.Lock()
			if registration.timing != nil {
				registration.timing.record(duration)
			}
			e.mu.Unlock()
		}
		if e.trackDetectorOutputHistory && len(result.Anomalies) > 0 {
			e.recordDetectorOutputs(detector.Name(), result.Anomalies)
		}
		if e.baseline != nil {
			if isPipeline {
				for _, route := range pipeline.registrations {
					if route.detector.Ready() {
						e.baseline.ready(route.detector.Name(), upTo)
					}
				}
			} else if detector.Ready() {
				e.baseline.ready(detector.Name(), upTo)
			}
		}

		// Emit detect digest (captures raw result BEFORE dedup).
		if e.onDetectDigest != nil {
			fps := make([]string, len(result.Anomalies))
			for i, a := range result.Anomalies {
				fps[i] = anomalyFingerprint(a)
			}
			sort.Strings(fps)
			dd := detectDigest{
				DetectorName:        detector.Name(),
				DataTime:            upTo,
				AnomalyCount:        len(result.Anomalies),
				AnomalyFingerprints: fps,
			}
			if e.instrStorage != nil {
				rd := e.instrStorage.digest(detector.Name(), upTo)
				dd.InputHash = rd.Hash
				dd.ReadCount = rd.ReadCount
				dd.PointCount = rd.PointCount
			}
			e.onDetectDigest(dd)
		}

		for _, anomaly := range result.Anomalies {
			if anomaly.SourceRef == nil {
				continue // invalid detector output: no storage series to identify it
			}
			e.enrichAnomaly(&anomaly)
			if anomaly.Source.Namespace == LogErrorCountExtractorName {
				if detector.Name() != LogFailureDetectorName && hasLogFailureDetector(e.detectors) {
					continue
				}
			}
			// Baseline gate must precede acceptAnomaly: scan detectors re-emit
			// the same anomaly (same {source ref,aggregate,detector,ts}) on consecutive advances,
			// so acceptAnomaly would return false (duplicate) before we could mark it.
			baselineName := detector.Name()
			if isPipeline {
				baselineName = anomaly.DetectorName
			}
			if e.baseline != nil && e.baseline.isAnalyzingAt(baselineName, upTo) {
				e.baseline.mark(baselineName, e.anomalyStorageKey(anomaly))
				continue
			}
			if e.baseline != nil && e.baseline.config.MuteNoisyMetrics && len(e.baseline.mutedHashes) > 0 {
				h := e.anomalyStorageKey(anomaly)
				if _, muted := e.baseline.mutedHashes[h]; muted {
					continue
				}
			}
			if !e.acceptAnomaly(anomaly) {
				continue // duplicate
			}
			detectorName := anomaly.DetectorName
			if detectorName == "" {
				detectorName = detector.Name()
			}
			e.recordEmission(detectorName, anomaly.MetricKind.String(), anomalySeverityLabel(anomalyLevel(anomaly, severityConfig)))
			e.processAnomaly(anomaly)
			allAnomalies = append(allAnomalies, anomaly)
			e.emit(engineEvent{
				kind:      eventAnomalyCreated,
				timestamp: anomaly.Timestamp,
				anomalyCreated: &anomalyCreatedEvent{
					anomaly: anomaly,
				},
			})
		}
	}

	// Advance correlators and collect pending events.
	e.advancePipelineKinds(detectors, upTo)
	// accumulateCorrelations is called only in testbench mode (trackCorrelationHistory=true)
	// to avoid map writes + eviction scans on every live Advance.
	//
	// Two accumulation paths:
	//  1. ActiveCorrelations() before and after Advance — captures currently-open
	//     episodes and live cluster state, including in-place updates (such as
	//     replay pulling back an open episode's HistoricalFirstSeen).
	//  2. EpisodeStarted/EpisodeEnded PendingEvents after Advance — captures scorer
	//     episodes that opened or closed during this tick (closed episodes are no
	//     longer buffered in the scorer).
	var allCorrelatorEvents []observerdef.CorrelatorEvent
	for _, correlator := range correlators {
		if e.trackCorrelationHistory {
			e.accumulateCorrelations(correlator.ActiveCorrelations())
		}
		correlator.Advance(upTo)
		evts := correlator.PendingEvents()
		if e.trackCorrelationHistory {
			for _, ce := range evts {
				if ce.Kind == observerdef.CorrelatorEventEpisodeStarted || ce.Kind == observerdef.CorrelatorEventEpisodeEnded {
					e.accumulateCorrelations([]observerdef.ActiveCorrelation{ce.Correlation})
				}
			}
			e.accumulateCorrelations(correlator.ActiveCorrelations())
		}
		allCorrelatorEvents = append(allCorrelatorEvents, evts...)
		e.emit(engineEvent{
			kind:      eventCorrelationUpdated,
			timestamp: upTo,
			correlationUpdated: &correlationUpdatedEvent{
				correlatorName: correlator.Name(),
			},
		})
	}

	return advanceResult{
		anomalies:        allAnomalies,
		correlatorEvents: allCorrelatorEvents,
	}
}

// advancePipelineKinds runs matching after detection so transitions apply on the next pass.
func (e *engine) advancePipelineKinds(detectors []detectorRegistration, dataTime int64) {
	for _, registration := range detectors {
		if pipeline, ok := registration.detector.(*MetricPipeline); ok {
			pipeline.advanceKinds(e.storage, dataTime, registration.filter.ExcludeNamespaces...)
		}
	}
}

// resetPipelineKinds clears committed assignments when restarting analysis on retained storage.
func (e *engine) resetPipelineKinds() {
	for _, registration := range e.detectors {
		if _, ok := registration.detector.(*MetricPipeline); ok {
			e.storage.ResetSeriesKinds()
			return
		}
	}
}

func (e *engine) anomalyStorageKey(anomaly observerdef.Anomaly) uint64 {
	if anomaly.SourceRef != nil {
		if key, ok := e.storage.StorageKey(anomaly.SourceRef.Ref); ok {
			return key
		}
	}
	return storageKeyForCompositeIdentity(anomaly.Source.Namespace, anomaly.Source.Name, anomaly.Source.Host, anomaly.Source.Tags)
}

// enrichAnomaly decorates an anomaly with context stored on the source series.
// Context is written at ingest time via storage.SetContext when an extractor
// emits a MetricOutput.Context; here we read it back in O(1).
func (e *engine) enrichAnomaly(a *observerdef.Anomaly) {
	if ctx, ok := e.storage.GetContext(a.SourceRef.Ref); ok {
		a.Context = &ctx
	}
}

// processAnomaly sends an anomaly to all registered correlators.
func (e *engine) processAnomaly(anomaly observerdef.Anomaly) {
	for _, correlator := range e.correlators {
		correlator.ProcessAnomaly(anomaly)
	}
}

// acceptAnomaly deduplicates by SourceRef+Aggregate+DetectorName+Timestamp.
// When testbench history is enabled, it stores the accepted anomaly for display.
// The anomaly must have a SourceRef. Returns true if new, false if a duplicate.
func (e *engine) acceptAnomaly(anomaly observerdef.Anomaly) bool {
	expiresAt := e.anomalyDedupExpiry(anomaly)
	e.rawAnomalyMu.Lock()
	e.totalAnomalyCount++

	accepted, capacityEvicted := e.anomalyDeduper.accept(anomalyDedupKeyFor(anomaly), expiresAt)
	if accepted && e.trackAnomalyHistory {
		if e.uniqueAnomalySources == nil {
			e.uniqueAnomalySources = make(map[string]bool)
		}
		const maxUniqueSources = 500
		if len(e.uniqueAnomalySources) < maxUniqueSources {
			e.uniqueAnomalySources[anomaly.Source.Key()] = true
		}
		e.rawAnomalies = append(e.rawAnomalies, anomaly)
	}
	e.rawAnomalyMu.Unlock()

	e.recordAnomalyDedupEviction(anomalyDedupEvictionReasonCapacity, capacityEvicted)
	return accepted
}

func (e *engine) anomalyDedupExpiry(anomaly observerdef.Anomaly) int64 {
	retentionSecs := e.storage.pointRetentionForSeries(anomaly.SourceRef.Ref)
	if retentionSecs <= 0 {
		return 0
	}
	return anomaly.Timestamp + retentionSecs
}

func (e *engine) removeExpiredAnomalyDedup(dataTime int64) {
	e.rawAnomalyMu.Lock()
	removed := e.anomalyDeduper.removeExpired(dataTime)
	e.rawAnomalyMu.Unlock()
	e.recordAnomalyDedupEviction(anomalyDedupEvictionReasonRetention, removed)
}

func (e *engine) removeAnomalyDedupSourceRefs(refs []observerdef.SeriesRef) {
	if len(refs) == 0 {
		return
	}
	e.rawAnomalyMu.Lock()
	removed := e.anomalyDeduper.removeSourceRefs(refs)
	e.rawAnomalyMu.Unlock()
	e.recordAnomalyDedupEviction(anomalyDedupEvictionReasonSeries, removed)
}

func (e *engine) recordAnomalyDedupEviction(reason string, count int) {
	if count > 0 && e.onAnomalyDedupEvicted != nil {
		e.onAnomalyDedupEvicted(reason, count)
	}
}

// RawAnomalies returns replay/debug history when anomaly history is enabled.
// Live production mode returns an empty slice.
func (e *engine) RawAnomalies() []observerdef.Anomaly {
	e.rawAnomalyMu.RLock()
	defer e.rawAnomalyMu.RUnlock()

	result := make([]observerdef.Anomaly, len(e.rawAnomalies))
	copy(result, e.rawAnomalies)
	return result
}

// DetectorOutputAnomalies returns every anomaly emitted directly by detectors
// during a replay before downstream pipeline filtering. Live production mode
// returns an empty slice.
func (e *engine) DetectorOutputAnomalies() []observerdef.Anomaly {
	e.rawAnomalyMu.RLock()
	defer e.rawAnomalyMu.RUnlock()

	result := make([]observerdef.Anomaly, len(e.detectorOutputAnomalies))
	copy(result, e.detectorOutputAnomalies)
	return result
}

func (e *engine) recordDetectorOutputs(detectorName string, anomalies []observerdef.Anomaly) {
	if !e.trackDetectorOutputHistory || len(anomalies) == 0 {
		return
	}

	e.rawAnomalyMu.Lock()
	defer e.rawAnomalyMu.Unlock()
	for _, anomaly := range anomalies {
		if anomaly.DetectorName == "" {
			anomaly.DetectorName = detectorName
		}
		e.detectorOutputAnomalies = append(e.detectorOutputAnomalies, anomaly)
	}
}

// TotalAnomalyCount returns the total number of anomalies ever detected.
func (e *engine) TotalAnomalyCount() int {
	e.rawAnomalyMu.RLock()
	defer e.rawAnomalyMu.RUnlock()
	return e.totalAnomalyCount
}

// UniqueAnomalySourceCount returns the number of unique sources that had anomalies.
func (e *engine) UniqueAnomalySourceCount() int {
	e.rawAnomalyMu.RLock()
	defer e.rawAnomalyMu.RUnlock()
	return len(e.uniqueAnomalySources)
}

// accumulateCorrelations merges active correlations into the engine's historical set.
// Existing entries are updated if the new version has more anomalies, a later timestamp,
// or an earlier HistoricalFirstSeen from scorer replay.
const maxAccumulatedCorrelations = 500

func (e *engine) accumulateCorrelations(active []observerdef.ActiveCorrelation) {
	e.correlationMu.Lock()
	defer e.correlationMu.Unlock()

	if e.accumulatedCorrelations == nil {
		e.accumulatedCorrelations = make(map[string]observerdef.ActiveCorrelation)
	}
	for _, ac := range active {
		existing, ok := e.accumulatedCorrelations[ac.Pattern]
		earlierHistorical := ac.HistoricalFirstSeen > 0 &&
			(existing.HistoricalFirstSeen == 0 || ac.HistoricalFirstSeen < existing.HistoricalFirstSeen)
		if !ok || len(ac.Anomalies) > len(existing.Anomalies) || ac.LastUpdated > existing.LastUpdated || earlierHistorical {
			e.accumulatedCorrelations[ac.Pattern] = ac
		}
	}

	// Evict oldest entries if over cap. cap=-1 means unlimited (testbench).
	cap := e.maxCorrelations
	if cap == 0 {
		cap = maxAccumulatedCorrelations
	}
	for cap > 0 && len(e.accumulatedCorrelations) > cap {
		var oldestKey string
		var oldestTime int64 = math.MaxInt64
		for k, ac := range e.accumulatedCorrelations {
			if ac.LastUpdated < oldestTime {
				oldestTime = ac.LastUpdated
				oldestKey = k
			}
		}
		delete(e.accumulatedCorrelations, oldestKey)
	}
}

// AccumulatedCorrelations returns all correlations ever detected across the run.
func (e *engine) AccumulatedCorrelations() []observerdef.ActiveCorrelation {
	e.correlationMu.RLock()
	defer e.correlationMu.RUnlock()

	result := make([]observerdef.ActiveCorrelation, 0, len(e.accumulatedCorrelations))
	for _, ac := range e.accumulatedCorrelations {
		result = append(result, ac)
	}
	return result
}

// completeDueBaselines closes every detector window due at dataSec. It is
// called before detection so a series muted by one detector is immediately
// removed from storage and every other detector's local state.
func (e *engine) completeDueBaselines(dataSec int64) {
	names := e.baseline.due(dataSec)
	sort.Strings(names)
	for _, name := range names {
		e.completeBaseline(name, dataSec)
	}
}

func (e *engine) completeBaseline(detectorName string, upToSec int64) {
	newHashes, snapshotChanged, windowAnomalyCount, allComplete := e.baseline.complete(detectorName)
	if e.baseline.config.MuteNoisyMetrics && len(newHashes) > 0 {
		for _, buckets := range []*materializedLogCountBucketizer{e.logCounts, e.errorCounts} {
			if buckets != nil {
				buckets.removeSeriesByHashes(newHashes)
			}
		}
	}

	needRefs := e.baseline.config.MuteNoisyMetrics || e.baseline.config.Verbose
	var refs []observerdef.SeriesRef
	if needRefs && len(newHashes) > 0 {
		refs = e.storage.FindRefsByHashes(newHashes)
	}

	// Collect display names before removal (GetSeriesMeta returns nil after RemoveSeriesByRefs).
	var displayNames []string
	if e.baseline.config.Verbose {
		for _, ref := range refs {
			if meta := e.storage.GetSeriesMeta(ref); meta != nil {
				displayNames = append(displayNames, seriesKeyComposite(meta.Namespace, meta.Name, meta.Host, meta.Tags))
			}
		}
		sort.Strings(displayNames)
		e.baseline.recordMutedNames(displayNames)
	}

	totalSeries := e.storage.TotalSeriesCount()

	// Emit before removal so testbench sinks can read metadata. The controller
	// uses copy-on-write snapshots, so this immutable union can be published to
	// concurrent ingress handlers without another full-map copy.
	e.emit(engineEvent{
		kind:      eventBaselineCompleted,
		timestamp: upToSec,
		baselineCompleted: &baselineCompletedEvent{
			detectorName:    detectorName,
			mutedHashes:     e.baseline.mutedHashes,
			snapshotChanged: snapshotChanged,
			mutedRefs:       refs,
			allComplete:     allComplete,
		},
	})

	if e.baseline.config.MuteNoisyMetrics && len(refs) > 0 {
		freed := e.storage.RemoveSeriesByRefs(refs)
		if len(freed) > 0 {
			e.fanOutSeriesRemoval(freed)
		}
	}

	logging.Debugf("baseline %d/%d ended for detector %q: %d new series muted (%d anomalies seen)",
		e.baseline.completedCount(), len(e.baseline.detectors), detectorName, len(newHashes), windowAnomalyCount)

	if allComplete {
		logging.Infof("all baseline windows ended: %d/%d series muted from anomaly detection", len(e.baseline.mutedHashes), totalSeries)
	}
	if allComplete && e.baseline.config.Verbose {
		for _, name := range e.baseline.takeMutedDisplayNames() {
			logging.Infof("baseline muted: %s", name)
		}
	}
}

// Storage returns the engine's storage.
func (e *engine) Storage() *timeSeriesStorage {
	return e.storage
}

func usesMetricPipeline(detectors []detectorRegistration) bool {
	for _, registration := range detectors {
		if _, ok := registration.detector.(*MetricPipeline); ok {
			return true
		}
	}
	return false
}

func pipelineMetricTypeFilter(detectors []detectorRegistration) metricTypeFilter {
	var mask metricTypeFilter
	hasPipeline := false
	hasLogFailure := false
	for _, registration := range detectors {
		switch d := registration.detector.(type) {
		case *MetricPipeline:
			hasPipeline = true
			supported := d.supportedMetricTypes()
			if supported == 0 {
				return 0
			}
			mask |= supported
		case *LogFailureDetector:
			hasLogFailure = true
		default:
			// Legacy or custom detectors do not declare a per-type allowlist.
			return 0
		}
	}
	if !hasPipeline {
		return 0
	}
	if hasLogFailure {
		if bit, ok := metricTypeBit(metrics.CountType); ok {
			mask |= metricTypeFilter(bit)
		}
	}
	return mask
}

func (e *engine) syncPipelineTypeFilter(detectors []detectorRegistration) {
	mask := pipelineMetricTypeFilter(detectors)
	e.pipelineTypeFilter.Store(uint32(mask))
	e.metricFilter.setPipelineTypeFilter(mask)
}

// SetDetectors replaces the engine's detectors. Used when testbench components
// are toggled. Also refreshes the cached log observers list.
func (e *engine) SetDetectors(detectors []detectorRegistration) {
	e.mu.Lock()
	defer e.mu.Unlock()

	for i := range detectors {
		detectors[i].timing = &detectorTiming{}
	}
	e.detectors = withLogFailureFilters(detectors)
	e.normalizeCounters = usesMetricPipeline(detectors)
	e.syncPipelineTypeFilter(detectors)
	e.emissionCounts = make(map[emissionKey]uint64)
	e.logObservers = nil
	for _, registration := range e.detectors {
		d := registration.detector
		if lo, ok := d.(observerdef.LogObserver); ok {
			e.logObservers = append(e.logObservers, lo)
		}
	}
}

// SetCorrelators replaces the engine's correlators.
func (e *engine) SetCorrelators(correlators []observerdef.Correlator) {
	e.mu.Lock()
	defer e.mu.Unlock()

	e.correlators = correlators
}

// SetExtractors replaces the engine's log-metrics extractors. Used when
// testbench components are toggled so that replayed log ingestion uses
// only the currently-enabled extractors.
func (e *engine) SetExtractors(extractors []observerdef.LogMetricsExtractor) error {
	e.mu.Lock()
	defer e.mu.Unlock()

	if err := validateUniqueExtractorNames(extractors); err != nil {
		return err
	}
	e.extractors = extractors
	e.errorCounts = errorCountBucketizer(extractors)
	clear(e.errorCountHeartbeats)
	return nil
}

// Reset clears analysis state so detectors will re-analyze from scratch.
// This does NOT clear storage or raw anomalies — use resetFull for that.
func (e *engine) Reset() {
	e.mu.Lock()
	defer e.mu.Unlock()

	e.lastAnalyzedDataTime = 0
	e.latestDataTime = 0
	e.inactiveSeriesEvictionChecked = false
	e.lastInactiveSeriesEvictionCheck = 0
	e.resetFreshnessSamplingLocked()
	e.emissionCounts = make(map[emissionKey]uint64)

	for _, registration := range e.detectors {
		if registration.timing != nil {
			*registration.timing = detectorTiming{}
		}
		detector := registration.detector
		if resetter, ok := detector.(interface{ Reset() }); ok {
			resetter.Reset()
		}
	}

	for _, correlator := range e.correlators {
		correlator.Reset()
	}

	for _, extractor := range e.extractors {
		if resetter, ok := extractor.(interface{ Reset() }); ok {
			resetter.Reset()
		}
	}
	for _, buckets := range []*materializedLogCountBucketizer{e.logCounts, e.errorCounts} {
		if buckets != nil {
			buckets.reset()
		}
	}
	clear(e.errorCountHeartbeats)
	e.resetPipelineKinds()

	if e.baseline != nil {
		e.baseline = newBaselineController(e.baseline.config, baselineDetectorNames(e.detectors))
	}
}

// resetRawAnomalies clears the raw anomaly tracking state.
func (e *engine) resetRawAnomalies() error {
	e.rawAnomalyMu.Lock()
	defer e.rawAnomalyMu.Unlock()

	deduper, err := newAnomalyDeduper(anomalyDedupCapacity(e.trackAnomalyHistory))
	if err != nil {
		return err
	}
	e.anomalyDeduper = deduper
	e.rawAnomalies = nil
	e.detectorOutputAnomalies = nil
	e.totalAnomalyCount = 0
	e.uniqueAnomalySources = nil
	return nil
}

func (e *engine) configureAnomalyTracking(trackHistory, trackDetectorOutputHistory bool) error {
	e.rawAnomalyMu.Lock()
	defer e.rawAnomalyMu.Unlock()

	deduper, err := newAnomalyDeduper(anomalyDedupCapacity(trackHistory))
	if err != nil {
		return err
	}
	e.anomalyDeduper = deduper
	e.trackAnomalyHistory = trackHistory
	e.trackDetectorOutputHistory = trackDetectorOutputHistory
	e.rawAnomalies = nil
	e.detectorOutputAnomalies = nil
	e.totalAnomalyCount = 0
	e.uniqueAnomalySources = nil
	return nil
}

// resetCorrelations clears accumulated correlation history.
func (e *engine) resetCorrelations() {
	e.correlationMu.Lock()
	defer e.correlationMu.Unlock()
	e.accumulatedCorrelations = nil
}

// resetFull resets all engine state: analysis progress, raw anomalies, and correlations.
// Storage is NOT cleared — the caller manages storage lifecycle.
func (e *engine) resetFull() error {
	e.Reset()
	if err := e.resetRawAnomalies(); err != nil {
		return err
	}
	e.resetCorrelations()
	return nil
}

// resetAnalysisState resets detector and correlator state, anomaly tracking,
// telemetry, and correlations — but does NOT reset extractors. Used before
// batch replay so that enrichAnomaly can still attach context (stored on
// seriesStats) during replay. Detectors and correlators ARE reset so they
// start from a clean slate and produce correct results.
func (e *engine) resetAnalysisState() error {
	e.mu.Lock()
	e.lastAnalyzedDataTime = 0
	e.latestDataTime = 0
	e.inactiveSeriesEvictionChecked = false
	e.lastInactiveSeriesEvictionCheck = 0
	e.resetFreshnessSamplingLocked()
	e.emissionCounts = make(map[emissionKey]uint64)
	for _, registration := range e.detectors {
		if registration.timing != nil {
			*registration.timing = detectorTiming{}
		}
	}
	e.mu.Unlock()

	for _, registration := range e.detectors {
		detector := registration.detector
		if resetter, ok := detector.(interface{ Reset() }); ok {
			resetter.Reset()
		}
	}
	for _, correlator := range e.correlators {
		correlator.Reset()
	}
	// Extractors are intentionally NOT reset: their state was built during
	// log ingestion and is needed by enrichAnomaly during replay.

	if e.baseline != nil {
		e.baseline = newBaselineController(e.baseline.config, baselineDetectorNames(e.detectors))
	}
	e.resetPipelineKinds()

	if err := e.resetRawAnomalies(); err != nil {
		return err
	}
	e.resetCorrelations()
	return nil
}

// resetFreshnessSamplingLocked starts a new freshness lifecycle. Callers must
// hold e.mu.
func (e *engine) resetFreshnessSamplingLocked() {
	e.lastFreshnessSampleCutoff = math.MinInt64
	e.pendingFreshSeries.Store(0)
}

// ResetForReplay reconfigures with new components, clears all state, and replaces storage.
// The caller supplies storageCfg so it owns any non-default retention policy
// (e.g. the testbench passes PointRetentionSecs=0 for unbounded replay storage).
// If scorer is non-nil it is appended to correlators so it participates in
// the normal correlator loop.
func (e *engine) ResetForReplay(detectors []detectorRegistration, correlators []observerdef.Correlator, scorer *anomalyScorer, extractors []observerdef.LogMetricsExtractor, storageCfg StorageConfig, baselineCfg BaselineConfig) error {
	return e.resetForReplayWithScoped(detectors, correlators, scorer, nil, extractors, storageCfg, baselineCfg)
}

func (e *engine) resetForReplayWithScoped(detectors []detectorRegistration, correlators []observerdef.Correlator, scorer *anomalyScorer, scopedScorer *scopedAnomalyScorer, extractors []observerdef.LogMetricsExtractor, storageCfg StorageConfig, baselineCfg BaselineConfig) error {
	// Validate before mutating any state so a rejection leaves the engine as-is.
	if err := validateUniqueExtractorNames(extractors); err != nil {
		return err
	}
	e.SetDetectors(detectors)
	allCorrelators := correlators
	if scorer != nil {
		allCorrelators = append(allCorrelators, scorer)
	}
	if scopedScorer != nil {
		allCorrelators = append(allCorrelators, scopedScorer)
	}
	e.SetCorrelators(allCorrelators)
	e.mu.Lock()
	e.scorer = scorer
	e.scopedScorer = scopedScorer
	e.mu.Unlock()
	if err := e.SetExtractors(extractors); err != nil {
		return err
	}
	if err := e.resetFull(); err != nil {
		return err
	}
	e.replayTimestampsDone.Store(0)
	e.replayTimestampsTotal.Store(0)
	e.replayAdvances.Store(0)
	e.replayAnomalies.Store(0)
	e.mu.Lock()
	e.storage = newTimeSeriesStorageWith(storageCfg)
	e.maxCorrelations = storageCfg.MaxCorrelations
	e.trackCorrelationHistory = storageCfg.TrackCorrelationHistory
	e.mu.Unlock()
	if err := e.configureAnomalyTracking(storageCfg.TrackAnomalyHistory, storageCfg.TrackDetectorOutputHistory); err != nil {
		return err
	}
	if baselineCfg.Enabled {
		e.baseline = newBaselineController(baselineCfg, baselineDetectorNames(detectors))
	} else {
		e.baseline = nil
	}
	return nil
}

// ExtractorCount returns the number of extractors currently registered.
func (e *engine) ExtractorCount() int {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return len(e.extractors)
}

// SetReplayPhase stores the current replay phase for progress reporting.
func (e *engine) SetReplayPhase(phase string) {
	e.replayPhase.Store(phase)
}

// ReplayProgress holds lock-free replay progress counters.
type ReplayProgress struct {
	Phase           string `json:"phase"` // "", "loading", "detecting", "done"
	TimestampsDone  int64  `json:"timestampsDone"`
	TimestampsTotal int64  `json:"timestampsTotal"`
	Advances        int64  `json:"advances"`
	Anomalies       int64  `json:"anomalies"`
}

// GetReplayProgress returns the current replay progress (lock-free).
func (e *engine) GetReplayProgress() ReplayProgress {
	phase, _ := e.replayPhase.Load().(string)
	return ReplayProgress{
		Phase:           phase,
		TimestampsDone:  e.replayTimestampsDone.Load(),
		TimestampsTotal: e.replayTimestampsTotal.Load(),
		Advances:        e.replayAdvances.Load(),
		Anomalies:       e.replayAnomalies.Load(),
	}
}

// ReplayStoredData replays all data in storage through the scheduler policy,
// using the same timing semantics as live ingestion. For each unique data
// timestamp, it consults the scheduler to decide when to advance analysis.
// After all timestamps are processed, calls onReplayEnd to flush remaining data.
func (e *engine) ReplayStoredData() advanceResult {
	var allAnomalies []observerdef.Anomaly

	timestamps := e.storage.DataTimestamps()

	e.replayPhase.Store("detecting")
	e.replayTimestampsTotal.Store(int64(len(timestamps)))
	e.replayTimestampsDone.Store(0)
	e.replayAdvances.Store(0)
	e.replayAnomalies.Store(0)

	advances := 0
	for i, ts := range timestamps {
		e.trackLatestDataTime(ts)
		requests := e.scheduler.onObservation(ts, e.schedulerState())
		for _, req := range requests {
			result := e.advanceWithReason(req.upToSec, req.reason)
			allAnomalies = append(allAnomalies, result.anomalies...)
			advances++
		}
		e.replayTimestampsDone.Store(int64(i + 1))
		e.replayAdvances.Store(int64(advances))
		e.replayAnomalies.Store(int64(len(allAnomalies)))
	}

	// Final flush for any remaining data not yet analyzed.
	endRequests := e.scheduler.onReplayEnd(e.schedulerState())
	for _, req := range endRequests {
		result := e.advanceWithReason(req.upToSec, req.reason)
		allAnomalies = append(allAnomalies, result.anomalies...)
		advances++
	}

	e.replayAdvances.Store(int64(advances))
	e.replayAnomalies.Store(int64(len(allAnomalies)))
	e.replayPhase.Store("done")

	return advanceResult{
		anomalies: allAnomalies,
	}
}

// FinishReplayStream flushes analysis through the latest observed data time.
// Unlike ReplayStoredData, it does not reset analysis or walk storage: callers
// have already advanced analysis synchronously as observations arrived.
func (e *engine) FinishReplayStream() advanceResult {
	var allAnomalies []observerdef.Anomaly

	e.replayPhase.Store("detecting")
	endRequests := e.scheduler.onReplayEnd(e.schedulerState())
	for _, req := range endRequests {
		result := e.advanceWithReason(req.upToSec, req.reason)
		allAnomalies = append(allAnomalies, result.anomalies...)
	}

	e.replayAdvances.Add(int64(len(endRequests)))
	e.replayAnomalies.Store(int64(e.TotalAnomalyCount()))
	e.replayPhase.Store("done")

	return advanceResult{anomalies: allAnomalies}
}

// ReplayWithLiveSchedule replays stored data but only advances at the timestamps
// recorded in the live advance log. The live advance log records upToSec values
// (typically dataTimeSec-1 from the scheduler), which may not match data timestamps
// exactly. We advance at each live time once the data stream has reached or passed it.
func (e *engine) ReplayWithLiveSchedule(liveAdvanceTimes []int64) advanceResult {
	var allAnomalies []observerdef.Anomaly

	timestamps := e.storage.DataTimestamps()

	e.replayPhase.Store("detecting")
	e.replayTimestampsTotal.Store(int64(len(timestamps)))
	e.replayTimestampsDone.Store(0)
	e.replayAdvances.Store(0)
	e.replayAnomalies.Store(0)

	// liveAdvanceTimes must be sorted (guaranteed by liveAdvanceTimes()).
	liveIdx := 0
	advances := 0
	for i, ts := range timestamps {
		e.trackLatestDataTime(ts)

		// Advance at all live advance times that the data stream has reached.
		// Live advance times are upToSec values (often dataTimeSec-1), so they
		// may not appear in DataTimestamps(). We trigger when ts >= advanceTime.
		for liveIdx < len(liveAdvanceTimes) && liveAdvanceTimes[liveIdx] <= ts {
			result := e.advanceWithReason(liveAdvanceTimes[liveIdx], advanceReasonInputDriven)
			allAnomalies = append(allAnomalies, result.anomalies...)
			advances++
			liveIdx++
		}

		e.replayTimestampsDone.Store(int64(i + 1))
		e.replayAdvances.Store(int64(advances))
		e.replayAnomalies.Store(int64(len(allAnomalies)))
	}

	// Final flush for any remaining data not yet analyzed.
	endRequests := e.scheduler.onReplayEnd(e.schedulerState())
	for _, req := range endRequests {
		result := e.advanceWithReason(req.upToSec, req.reason)
		allAnomalies = append(allAnomalies, result.anomalies...)
		advances++
	}

	e.replayAdvances.Store(int64(advances))
	e.replayAnomalies.Store(int64(len(allAnomalies)))
	e.replayPhase.Store("done")

	return advanceResult{
		anomalies: allAnomalies,
	}
}

// detectorTiming accumulates calls without retaining per-call samples.
type detectorTiming struct {
	duration time.Duration
	calls    uint64
}

func (d *detectorTiming) record(duration time.Duration) {
	d.duration += duration
	d.calls++
}

func (d *detectorTiming) publish(t *observerTelemetry, detector, kind string) {
	if d.calls == 0 {
		t.recordDetectorTiming(detector, kind, 0, 0)
		return
	}
	t.recordDetectorTiming(detector, kind, float64(d.duration.Nanoseconds())/float64(d.calls), d.calls)
	*d = detectorTiming{}
}

// publishMetricKindTelemetry runs on the dispatch loop's single writer.
func (e *engine) publishMetricKindTelemetry(t *observerTelemetry) {
	if t == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	for key, count := range e.emissionCounts {
		t.recordDetectorEmission(key.detector, key.kind, key.severity, count)
	}
	e.emissionCounts = make(map[emissionKey]uint64)
	for kind, count := range e.storage.SeriesCountByKind() {
		t.metricKindSeriesCount.Set(float64(count), observerdef.MetricKind(kind).String())
	}
	for i := range e.detectors {
		registration := &e.detectors[i]
		if p, ok := registration.detector.(*MetricPipeline); ok {
			for from, destinations := range p.drainKindTransitionCounts() {
				for to, count := range destinations {
					if count > 0 {
						t.recordMetricKindTransitions(observerdef.MetricKind(from).String(), observerdef.MetricKind(to).String(), count)
					}
				}
			}
			for j := range p.registrations {
				inner := &p.registrations[j]
				if gated, ok := inner.detector.(gatedPipelineDetector); ok {
					t.recordGatedDetections(
						inner.detector.Name(),
						inner.kind.String(),
						relativeChangeGateName,
						gated.drainGatedRejections(),
					)
				}
				inner.timing.publish(t, inner.detector.Name(), inner.kind.String())
			}
		} else if registration.timing != nil {
			registration.timing.publish(t, registration.detector.Name(), observerdef.UNSET.String())
		}
	}
}

// publishScopedScorerTelemetry pulls low-cardinality scoped scorer metrics on the dispatch loop.
func (e *engine) publishScopedScorerTelemetry(t *observerTelemetry) {
	if t == nil {
		return
	}
	e.mu.RLock()
	scopedScorer := e.scopedScorer
	e.mu.RUnlock()
	if scopedScorer == nil {
		return
	}
	t.setScopedScorerActiveScopes(scopedScorer.ActiveScopeCount())
	scoped, host, workload, unscoped := scopedScorer.drainDetailedAnomalyCounts()
	t.recordScopedScorerAnomalies("scoped", scoped)
	t.recordScopedScorerAnomalies("host", host)
	t.recordScopedScorerAnomalies("workload", workload)
	t.recordScopedScorerAnomalies("unscoped", unscoped)
}
