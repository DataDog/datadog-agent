// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package observerimpl

import (
	"encoding/json"
	"math"
	"os"
	"sort"
	"strings"
	"sync"

	observer "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/def"
	"github.com/DataDog/datadog-agent/pkg/metrics"
	"github.com/DataDog/datadog-agent/pkg/tagset"
)

// StorageConfig holds tunable parameters for timeSeriesStorage.
type StorageConfig struct {
	// MaxSeries caps live non-telemetry series. Before a new series is admitted at
	// capacity, the oldest existing series are evicted until the incoming series
	// can be added at MaxSeries*(1-EvictionFloorRatio). 0 disables the cap for replay.
	MaxSeries int

	// EvictionFloorRatio controls how far below MaxSeries eviction drains.
	// e.g. 0.1 → drain to 90% of cap, creating a 10% hysteresis band.
	EvictionFloorRatio float64

	// PointRetentionSecs is how long data points are kept per series.
	// Points older than (latest timestamp - PointRetentionSecs) are trimmed
	// on each Add. 0 disables trimming.
	PointRetentionSecs int64

	// MaxPointsPerSeries is the maximum number of processable points retained
	// for a series. Storage keeps one additional pending scheduler bucket.
	// Zero disables count-based trimming.
	MaxPointsPerSeries int

	// InactiveSeriesTTLSeconds is how long a non-telemetry series may remain
	// inactive before an engine advance evicts it. 0 disables inactivity eviction.
	InactiveSeriesTTLSeconds int64

	// InactiveSeriesCheckIntervalSeconds is the minimum advance-time interval
	// between inactivity scans. 0 disables inactivity eviction.
	InactiveSeriesCheckIntervalSeconds int64

	// MaxCorrelations caps how many unique correlation patterns are retained in
	// the engine's accumulated-correlations map. 0 uses the built-in default
	// (500). -1 disables the cap entirely (suitable for testbench replay where
	// all patterns must be visible regardless of scenario length).
	// Only meaningful when TrackCorrelationHistory is true.
	MaxCorrelations int

	// TrackCorrelationHistory enables the engine's accumulated-correlations map
	// (accumulateCorrelations / AccumulatedCorrelations / CorrelationHistory).
	// Default false — live production mode never reads this map, so the map
	// write + eviction scan on every Advance is avoided. The testbench sets
	// this to true alongside MaxCorrelations=-1 to retain the full history for
	// replay analysis.
	TrackCorrelationHistory bool

	// TrackAnomalyHistory enables full raw anomaly history for replay/debug
	// introspection. Default false: live production keeps only a bounded dedup
	// cache because reporters consume advance-local anomalies directly. The
	// testbench enables this to display every anomaly from a finite replay.
	TrackAnomalyHistory bool

	// TrackDetectorOutputHistory retains every anomaly returned by every
	// detector invocation before baseline gating, muting, or deduplication.
	// It is intended for finite replay comparisons and is disabled in live
	// production because its size is unbounded.
	TrackDetectorOutputHistory bool

	// TrackScorerHistory retains the scorer's full bucket history, emitted
	// severity transitions, episode contributor snapshots, and input timing for
	// the interactive testbench. It is disabled in live production.
	TrackScorerHistory bool
}

// DefaultStorageConfig returns the hard-coded production defaults.
func DefaultStorageConfig() StorageConfig {
	return StorageConfig{
		MaxSeries:                          storageMaxSeries,
		EvictionFloorRatio:                 storageEvictionBandRatio,
		PointRetentionSecs:                 storagePointRetentionSecs,
		InactiveSeriesTTLSeconds:           storageInactiveSeriesTTLSeconds,
		InactiveSeriesCheckIntervalSeconds: storageInactiveSeriesCheckIntervalSeconds,
		// History tracking defaults to false: live agent incurs no replay-only overhead.
	}
}

const (
	// storageMaxSeries is the default cap on live series in storage.
	// Eviction fires when exceeded, draining down to storageEvictionTarget.
	storageMaxSeries = 50_000

	// storageEvictionBandRatio controls how far below the cap eviction drains.
	storageEvictionBandRatio = 0.5

	// storagePointRetentionSecs is the default point retention window.
	// Points older than (latest_ts - 120s) are trimmed on each Add.
	storagePointRetentionSecs = 120

	// storageInactiveSeriesTTLSeconds is the default inactivity lifetime for
	// non-telemetry series. Inactivity is evaluated against advance timestamps.
	storageInactiveSeriesTTLSeconds = 5 * 60

	// storageInactiveSeriesCheckIntervalSeconds bounds the work done by
	// inactivity scans while keeping eviction deterministic under replay.
	storageInactiveSeriesCheckIntervalSeconds = 5 * 60
)

type seriesMetricKey struct {
	namespace string
	name      string
}

// timeSeriesStorage is an internal storage for time series data.
type timeSeriesStorage struct {
	cfg    StorageConfig
	mu     sync.RWMutex
	series map[uint64]*seriesStats // keyed by the series storage key; no string retained per entry

	// observationTimestamps tracks all timestamps where observations occurred,
	// even if no metric series was written for that timestamp.
	observationTimestamps map[int64]struct{}

	// Compact numeric IDs for O(1) lookups and API responses. Retired refs are
	// removed from the map and never reused, keeping this index bounded by live
	// series instead of cumulative series churn.
	seriesIDStats map[observer.SeriesRef]*seriesStats
	// seriesByMetricName indexes live series by (namespace, name) for O(k)
	// removal on extractor pattern eviction without scanning seriesIDStats.
	seriesByMetricName map[seriesMetricKey][]*seriesStats
	nextSeriesRef      observer.SeriesRef

	// liveSeriesCount is the number of non-telemetry series in the catalog.
	// It is updated under mu whenever a non-telemetry series is added or removed.
	liveSeriesCount int

	// Generation of filterable series membership and metadata, not point writes.
	seriesGen uint64

	// tagIntern maps an unordered tag-set fingerprint to the canonical immutable
	// composite view shared by all series with that tag combination. When the
	// count drops to zero on eviction the entry is deleted. Protected by s.mu.
	tagIntern map[uint64]*tagInternEntry
	// tagInternKeyGenerator owns scratch used only for storage misses while
	// calculating a tag-set fingerprint. Storage mutation is serialized by mu.
	tagInternKeyGenerator *SliceKeyGenerator
}

// tagInternEntry is the value stored in timeSeriesStorage.tagIntern.
// tags is the canonical CompositeTags view shared by all series with the same
// unordered, duplicate-insensitive tag set.
// count is the number of live series currently referencing it.
type tagInternEntry struct {
	tags  tagset.CompositeTags
	count int
}

// pointBucket contains the timestamp and sum for one one-second bucket.
// A count of one is implicit; seriesStats allocates a parallel count vector
// only after multiple samples land in the same bucket.
type pointBucket struct {
	timestamp int64
	sum       float64
}

// bucketCounts holds explicit per-bucket sample counts for series that have
// observed at least one same-second merge. Keeping the slice behind a pointer
// adds one word per series while reducing the common point payload from 24 to
// 16 bytes. Series whose buckets all contain one sample never allocate it.
type bucketCounts struct {
	values []int64
}

// cumulativeCounterState belongs to a storage series, so eviction also drops
// the previous reading. Analysis resets retain it alongside the stored increments.
type cumulativeCounterState struct {
	value     float64
	timestamp int64
}

// observe returns the increment since the previous reading. A decrease seeds a
// new counter lifetime; it is neither a negative increment nor a synthetic zero.
// Equal-second observations are processed in arrival order, before bucketing.
func (s *cumulativeCounterState) observe(value float64, timestamp int64) (float64, bool) {
	if timestamp < s.timestamp {
		return 0, false
	}
	increment := value - s.value
	s.value, s.timestamp = value, timestamp
	return increment, increment >= 0
}

// observeRate returns the per-second rate since the previous reading.
// Same-second samples update the reference value without dividing by zero.
func (s *cumulativeCounterState) observeRate(value float64, timestamp int64) (float64, bool) {
	dt := timestamp - s.timestamp
	if dt < 0 {
		return 0, false
	}
	if dt == 0 {
		s.value = value
		return 0, false
	}
	increment := value - s.value
	s.value, s.timestamp = value, timestamp
	if increment < 0 {
		return 0, false
	}
	rate := increment / float64(dt)
	if math.IsInf(rate, 0) || math.IsNaN(rate) {
		return 0, false
	}
	return rate, true
}

func isCumulativeNormalizedType(metricType metrics.MetricType) bool {
	return metricType == metrics.MonotonicCountType || metricType == metrics.RateType
}

func isNormalizedMetricType(metricType metrics.MetricType) bool {
	return counterMetricType(metricType) || metricType == metrics.RateType
}

func counterMetricType(metricType metrics.MetricType) bool {
	switch metricType {
	case metrics.CountType, metrics.CounterType, metrics.MonotonicCountType:
		return true
	default:
		return false
	}
}

// seriesStats contains accumulated statistics for a time series (internal).
// Buckets are stored in timestamp order, enabling binary search for range queries.
type seriesStats struct {
	MetricKind observer.MetricKind
	MetricType metrics.MetricType
	Namespace  string
	Name       string
	Host       string
	Tags       tagset.CompositeTags
	storageKey uint64 // series identity key assigned at ingestion
	// tagInternFingerprint identifies the bounded interner entry retaining Tags.
	// Zero means this series owns its original composite view directly.
	tagInternFingerprint uint64
	ref                  observer.SeriesRef      // compact numeric ID assigned on creation
	metricNameIdx        int                     // slot index in timeSeriesStorage.seriesByMetricName
	context              *observer.MetricContext // optional; set by extractors for anomaly enrichment
	// supportedAggregations is a bit mask. Zero means all aggregations are
	// supported; materialized log count buckets set Average and Sum because each
	// stored point is already one aggregated window count.
	supportedAggregations uint8
	// retentionOverrideSecs, when positive, replaces the storage-wide point
	// retention for this series. Zero uses the storage default.
	retentionOverrideSecs int64
	// lastActivityTimestamp drives capacity eviction. It normally follows the
	// latest stored timestamp, but producers of synthetic points may override it
	// so generated data does not make an otherwise-idle series look active.
	lastActivityTimestamp int64

	// writeGeneration is per-series and increments on every committed bucket or
	// Add, including implicit zeros and same-bucket merges into an existing point.
	writeGeneration int64

	buckets []pointBucket
	counts  *bucketCounts
	counter *cumulativeCounterState
	// logCounts stores completed interval spans for bucketized logs. Their
	// buckets slice contains only nonzero values; readers expose logical zeros.
	logCounts *logCountHistory
}

func aggregateMask(agg observer.Aggregate) uint8 {
	return 1 << uint8(agg)
}

// pointCount returns the number of retained logical points.
func (s *seriesStats) pointCount() int {
	if s.logCounts != nil {
		return s.logCounts.count
	}
	return len(s.buckets)
}

// countAt returns the sample count for bucket i. A nil explicit count vector
// means every bucket contains exactly one sample.
func (s *seriesStats) countAt(i int) int64 {
	if s.counts == nil {
		return 1
	}
	return s.counts.values[i]
}

// incrementCount materializes exact counts on the first same-second merge.
func (s *seriesStats) incrementCount(i int) {
	if s.counts == nil {
		// Most merged series keep receiving samples. A small initial reserve
		// avoids growing the parallel vector on every early bucket without
		// imposing the full retention-window cost on a one-off merge.
		countCapacity := max(8, cap(s.buckets))
		values := make([]int64, len(s.buckets), countCapacity)
		for j := range values {
			values[j] = 1
		}
		s.counts = &bucketCounts{values: values}
	}
	s.counts.values[i]++
}

// insertCount appends the implicit count for a newly inserted bucket when a
// series already has an explicit count vector.
func (s *seriesStats) insertCount(i int) {
	if s.counts == nil {
		return
	}
	values := append(s.counts.values, 0)
	copy(values[i+1:], values[i:])
	values[i] = 1
	s.counts.values = values
}

// trimBuckets removes the oldest n buckets and keeps an explicit count vector
// aligned with the point data.
func (s *seriesStats) trimBuckets(n int) {
	s.buckets = trimFront(s.buckets, n)
	if s.counts != nil {
		s.counts.values = trimFront(s.counts.values, n)
	}
}

// sampleCount returns the total number of samples for a series.
// A point can contain multiple samples if it is aggregated.
func (s *seriesStats) sampleCount() int64 {
	if s.logCounts != nil {
		return int64(s.logCounts.count)
	}
	count := int64(0)
	for i := range s.buckets {
		count += s.countAt(i)
	}
	return count
}

// Aggregate is an alias to the definition in the observer component for internal use.
type Aggregate = observer.Aggregate

// Re-export aggregate constants for internal use.
const (
	AggregateAverage = observer.AggregateAverage
	AggregateSum     = observer.AggregateSum
	AggregateCount   = observer.AggregateCount
)

// aggregateAt extracts the specified statistic at index i.
func (s *seriesStats) aggregateAt(i int, agg Aggregate) float64 {
	bucket := s.buckets[i]
	count := s.countAt(i)
	switch agg {
	case AggregateAverage:
		if count == 0 {
			return 0
		}
		return bucket.sum / float64(count)
	case AggregateSum:
		return bucket.sum
	case AggregateCount:
		return float64(count)
	default:
		return 0
	}
}

// toSeries converts internal stats to the simplified Series for analyses.
func (s *seriesStats) toSeries(agg Aggregate) observer.Series {
	n := s.pointCount()
	points := snapshotPoints(s, 0, n, agg, nil)
	return observer.Series{
		Namespace: s.Namespace,
		Name:      s.Name,
		Host:      s.Host,
		Tags:      s.Tags,
		Points:    points,
	}
}

// searchAfter returns the index of the first bucket timestamp > value using binary search.
func searchAfter(buckets []pointBucket, value int64) int {
	return sort.Search(len(buckets), func(i int) bool {
		return buckets[i].timestamp > value
	})
}

// newTimeSeriesStorage creates a new time series storage with default config.
func newTimeSeriesStorage() *timeSeriesStorage {
	return newTimeSeriesStorageWith(DefaultStorageConfig())
}

// newTimeSeriesStorageWith creates a new time series storage with explicit config.
func newTimeSeriesStorageWith(cfg StorageConfig) *timeSeriesStorage {
	return &timeSeriesStorage{
		cfg:                   cfg,
		series:                make(map[uint64]*seriesStats),
		seriesIDStats:         make(map[observer.SeriesRef]*seriesStats),
		seriesByMetricName:    make(map[seriesMetricKey][]*seriesStats),
		observationTimestamps: make(map[int64]struct{}),
		tagIntern:             make(map[uint64]*tagInternEntry),
		tagInternKeyGenerator: NewSliceKeyGenerator(),
	}
}

// AddResult bundles the outputs of timeSeriesStorage.Add.
type AddResult struct {
	// IsNew is true if this Add created a brand-new series (cardinality +1).
	IsNew bool
	// Ref is the SeriesRef assigned to this point's series.
	// -1 when the reading is invalid.
	Ref observer.SeriesRef
	// CapacityEvictedRefs contains series evicted before admitting this point.
	// Callers must fan these refs out to detector and auxiliary state cleanup.
	CapacityEvictedRefs []observer.SeriesRef
}

// Add inserts a (namespace, name, value, timestamp, tags) point into storage.
// Invalid values are dropped at ingest.
// Timestamps are maintained in sorted order so replay and live ingestion remain
// correct even when data arrives out of order.
func (s *timeSeriesStorage) Add(namespace, name string, value float64, timestamp int64, tags []string) AddResult {
	return s.AddWithKeyAndHost(namespace, name, "", value, timestamp, tags, storageKeyForIdentity(namespace, name, "", tags))
}

// AddWithKeyAndHost inserts a point using a series key already computed by the
// caller. The key must be derived from namespace, name, host, and tags. Unlike
// the CompositeTags path, this legacy []string boundary copies caller-owned
// tags before storage may retain them.
func (s *timeSeriesStorage) AddWithKeyAndHost(namespace, name, host string, value float64, timestamp int64, tags []string, key uint64) AddResult {
	return s.AddWithKeyAndHostComposite(namespace, name, host, value, timestamp, tagset.CompositeTagsFromSlice(copyTags(tags)), key, observer.UnknownType)
}

// AddWithKeyAndHostComposite inserts a point using immutable composite tags.
// A new series retains the supplied view directly, or a matching canonical
// composite view from the bounded tag interner. Existing-series writes do not
// inspect or transform tags. The first known metric type is retained per series.
func (s *timeSeriesStorage) AddWithKeyAndHostComposite(namespace, name, host string, value float64, timestamp int64, tags tagset.CompositeTags, key uint64, metricType metrics.MetricType) AddResult {
	return s.addWithKeyAndHost(namespace, name, host, value, timestamp, tags, key, metricType, 0, false)
}

func (s *timeSeriesStorage) addWithKeyAndHost(namespace, name, host string, value float64, timestamp int64, tags tagset.CompositeTags, key uint64, metricType metrics.MetricType, logBucketWidth int64, normalizeCounters bool) AddResult {
	s.mu.Lock()
	defer s.mu.Unlock()

	if math.IsInf(value, 0) || math.IsNaN(value) {
		return AddResult{Ref: -1}
	}
	// Guard against known finite sentinel values (MaxFloat64 used as "unlimited")
	// that overflow downstream aggregation math when summed.
	if value == math.MaxFloat64 || value == -math.MaxFloat64 {
		return AddResult{Ref: -1}
	}
	// Reject invalid cumulative totals before admission can evict a valid series.
	if normalizeCounters && isCumulativeNormalizedType(metricType) && value < 0 {
		return AddResult{Ref: -1}
	}
	stats, exists := s.series[key]
	var capacityEvictedRefs []observer.SeriesRef
	if !exists {
		if namespace != observer.TelemetryNamespace {
			capacityEvictedRefs = s.evictForAdmissionLocked()
		}
		// Composite tags are immutable and can be retained directly. The interner
		// only hashes storage misses and never flattens or copies a tag view.
		tags, tagInternFingerprint := s.internCompositeTags(tags)
		id := s.nextSeriesRef
		s.nextSeriesRef++
		stats = &seriesStats{
			MetricType:           metricType,
			Namespace:            namespace,
			Name:                 name,
			Host:                 host,
			Tags:                 tags,
			tagInternFingerprint: tagInternFingerprint,
			storageKey:           key,
			ref:                  id,
		}
		s.series[key] = stats
		s.seriesIDStats[id] = stats
		mk := seriesMetricKey{namespace: namespace, name: name}
		bucket := s.seriesByMetricName[mk]
		stats.metricNameIdx = len(bucket)
		s.seriesByMetricName[mk] = append(bucket, stats)
		if namespace != observer.TelemetryNamespace {
			s.liveSeriesCount++
		}
		s.seriesGen++
	}
	// Keep one stable type per series. Missing metadata may be filled in by a
	// later observation, but conflicting known types do not rewrite history.
	if stats.MetricType == observer.UnknownType && metricType != observer.UnknownType {
		stats.MetricType = metricType
		s.seriesGen++
	}
	res := AddResult{IsNew: !exists, Ref: stats.ref, CapacityEvictedRefs: capacityEvictedRefs}
	if normalizeCounters && (isNormalizedMetricType(metricType) || isNormalizedMetricType(stats.MetricType)) && stats.MetricType != metricType {
		// A conflicting type cannot share cumulative conversion state.
		return res
	}
	if normalizeCounters && isCumulativeNormalizedType(metricType) {
		if stats.counter == nil {
			stats.counter = &cumulativeCounterState{value: value, timestamp: timestamp}
			// Unknown historical values cannot be interpreted as increments or rates.
			stats.buckets, stats.counts = nil, nil
			stats.lastActivityTimestamp = timestamp
			return res
		}
		var accepted bool
		if metricType == metrics.RateType {
			value, accepted = stats.counter.observeRate(value, timestamp)
		} else {
			value, accepted = stats.counter.observe(value, timestamp)
		}
		if !accepted {
			stats.lastActivityTimestamp = max(stats.lastActivityTimestamp, stats.counter.timestamp)
			return res
		}
	}
	stats.writeGeneration++
	if len(stats.buckets) == 0 || timestamp > stats.lastActivityTimestamp {
		stats.lastActivityTimestamp = timestamp
	}
	if logBucketWidth > 0 && (stats.logCounts != nil || value == 0) {
		retention := s.cfg.PointRetentionSecs
		if stats.retentionOverrideSecs > 0 {
			retention = stats.retentionOverrideSecs
		}
		// Completion advances the logical revision even for a zero. Existing
		// detector gates therefore keep processing after the point cap is full,
		// without requiring a physical zero point or a new scheduling policy.
		stats.appendLogCount(value, timestamp, logBucketWidth, retention, s.cfg.MaxPointsPerSeries)
		return res
	}

	// Bucket by second.
	bucket := timestamp

	// Binary search for the bucket in the sorted bucket array.
	idx := sort.Search(len(stats.buckets), func(i int) bool {
		return stats.buckets[i].timestamp >= bucket
	})

	if idx < len(stats.buckets) && stats.buckets[idx].timestamp == bucket {
		// Update existing bucket in-place.
		stats.buckets[idx].sum += value
		stats.incrementCount(idx)
		return res
	}

	stats.buckets = insertBucket(stats.buckets, idx, pointBucket{
		timestamp: bucket,
		sum:       value,
	})
	stats.insertCount(idx)

	retentionSecs := s.cfg.PointRetentionSecs
	if stats.retentionOverrideSecs > 0 {
		retentionSecs = stats.retentionOverrideSecs
	}
	if retentionSecs > 0 {
		// Trim points outside the retention window. Use the series' latest
		// timestamp (not the incoming bucket) so that backfilled/out-of-order
		// points don't shift the cutoff backwards and over-retain stale data.
		latestTS := stats.buckets[len(stats.buckets)-1].timestamp
		if trim := searchAfter(stats.buckets, latestTS-retentionSecs-1); trim > 0 {
			stats.trimBuckets(trim)
		}
	}
	if s.cfg.MaxPointsPerSeries > 0 {
		physicalCapacity := s.cfg.MaxPointsPerSeries + 1
		if trim := len(stats.buckets) - physicalCapacity; trim > 0 {
			stats.trimBuckets(trim)
		}
	}
	return res
}

// trimFront removes the first n elements from s in-place, reusing the backing
// array to avoid allocation. Used to enforce the point retention window.
func trimFront[T any](s []T, n int) []T {
	keep := len(s) - n
	copy(s, s[n:])
	return s[:keep]
}

// insertBucket inserts v at position idx in s, maintaining timestamp order.
func insertBucket(s []pointBucket, idx int, v pointBucket) []pointBucket {
	s = append(s, pointBucket{})
	copy(s[idx+1:], s[idx:])
	s[idx] = v
	return s
}

// Namespaces returns the set of namespaces that have data.
func (s *timeSeriesStorage) Namespaces() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()

	seen := make(map[string]struct{})
	for _, stats := range s.seriesIDStats {
		if stats != nil {
			seen[stats.Namespace] = struct{}{}
		}
	}
	result := make([]string, 0, len(seen))
	for ns := range seen {
		result = append(result, ns)
	}
	sort.Strings(result)
	return result
}

// AllSeries returns all series in a namespace using the specified aggregation.
func (s *timeSeriesStorage) AllSeries(namespace string, agg Aggregate) []observer.Series {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var result []observer.Series
	for _, stats := range s.seriesIDStats {
		if stats != nil && stats.Namespace == namespace {
			result = append(result, stats.toSeries(agg))
		}
	}
	return result
}

// TimeBounds returns the minimum and maximum timestamps across all stored points.
func (s *timeSeriesStorage) TimeBounds() (minTs int64, maxTs int64, ok bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var min int64
	var max int64
	found := false

	for _, stats := range s.seriesIDStats {
		if stats == nil {
			continue
		}
		n := stats.pointCount()
		if n == 0 {
			continue
		}
		// Timestamps are sorted, but some series may start with default/non-data
		// zero timestamps. Ignore only the non-positive prefix, not the series.
		firstIdx := stats.pointsUpTo(0)
		if firstIdx >= n {
			continue
		}
		first := stats.timestampAt(firstIdx)
		last := stats.timestampAt(n - 1)
		if !found {
			min = first
			max = last
			found = true
		} else {
			if first < min {
				min = first
			}
			if last > max {
				max = last
			}
		}
	}

	return min, max, found
}

// MaxTimestamp returns the latest timestamp across all series in storage.
func (s *timeSeriesStorage) MaxTimestamp() int64 {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var max int64
	for _, stats := range s.seriesIDStats {
		if stats == nil {
			continue
		}
		if n := stats.pointCount(); n > 0 {
			if t := stats.timestampAt(n - 1); t > max {
				max = t
			}
		}
	}
	return max
}

func seriesKeyComposite(namespace, name, host string, tags tagset.CompositeTags) string {
	n := len(namespace) + len(name) + len(host) + 3
	tags.ForEach(func(tag string) { n += len(tag) })
	n += max(0, tags.Len()-1)
	var b strings.Builder
	b.Grow(n)
	b.WriteString(namespace)
	b.WriteByte('|')
	b.WriteString(name)
	b.WriteByte('|')
	b.WriteString(host)
	b.WriteByte('|')
	first := true
	tags.ForEach(func(tag string) {
		if !first {
			b.WriteByte(',')
		}
		b.WriteString(tag)
		first = false
	})
	return b.String()
}

// copyTags creates a copy of tags slice.
func copyTags(tags []string) []string {
	if tags == nil {
		return nil
	}
	result := make([]string, len(tags))
	copy(result, tags)
	return result
}

// tagInternMaxSize caps the number of unique tag-set entries in the intern
// pool. New combinations beyond the cap are used as-is (no sharing, no pool
// growth); hits on already-interned combinations still return the canonical
// slice. Matches the default for dogstatsd_string_interner_size.
const tagInternMaxSize = 4096

// compositeTagsEqual compares tag views as unordered, duplicate-insensitive
// sets without flattening either view. It is used only after matching an
// interner fingerprint, so the O(n²) collision-safe comparison is cold.
func compositeTagsEqual(left, right tagset.CompositeTags) bool {
	leftContainsRight := true
	left.ForEach(func(tag string) {
		if !right.Find(func(candidate string) bool { return candidate == tag }) {
			leftContainsRight = false
		}
	})
	if !leftContainsRight {
		return false
	}
	right.ForEach(func(tag string) {
		if !left.Find(func(candidate string) bool { return candidate == tag }) {
			leftContainsRight = false
		}
	})
	return leftContainsRight
}

// internCompositeTags hashes a storage miss and either returns a matching
// canonical composite view (incrementing its ref count) or records the input
// view as a new entry. It never flattens, sorts, or copies tags. A zero
// fingerprint means no interning because tags are empty, the pool is full, or
// the fingerprint collided with a different tag set. Must hold s.mu for write.
func (s *timeSeriesStorage) internCompositeTags(tags tagset.CompositeTags) (tagset.CompositeTags, uint64) {
	if tags.Len() == 0 {
		return tags, 0
	}
	fingerprint := uint64(s.tagInternKeyGenerator.GenerateComposite("", "", tags))
	if entry, ok := s.tagIntern[fingerprint]; ok {
		if compositeTagsEqual(entry.tags, tags) {
			entry.count++
			return entry.tags, fingerprint
		}
		return tags, 0
	}
	if len(s.tagIntern) >= tagInternMaxSize {
		return tags, 0
	}
	s.tagIntern[fingerprint] = &tagInternEntry{tags: tags, count: 1}
	return tags, fingerprint
}

// releaseTagIntern decrements the ref count for the intern entry at th and
// deletes it when count reaches zero. No-op when th is 0. Must be called with
// s.mu write-locked.
func (s *timeSeriesStorage) releaseTagIntern(th uint64) {
	if th == 0 {
		return
	}
	if entry, ok := s.tagIntern[th]; ok {
		entry.count--
		if entry.count == 0 {
			delete(s.tagIntern, th)
		}
	}
}

// TagInternedCount returns the number of unique tag-set entries in the intern
// pool. Useful for telemetry and tests.
func (s *timeSeriesStorage) TagInternedCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.tagIntern)
}

// contextKeyForIdentity derives a key for raw storage/query callers that start
// from a metric identity rather than a precomputed metrics-pipeline key.
func contextKeyForIdentity(name, host string, tags []string) uint64 {
	contextKey := NewSliceKeyGenerator().Generate(name, host, tags)
	return uint64(contextKey)
}

func storageKeyForIdentity(namespace, name, host string, tags []string) uint64 {
	return storageKeyForContextKey(namespace, contextKeyForIdentity(name, host, tags))
}

func storageKeyForCompositeIdentity(namespace, name, host string, tags tagset.CompositeTags) uint64 {
	contextKey := NewSliceKeyGenerator().GenerateComposite(name, host, tags)
	return storageKeyForContextKey(namespace, uint64(contextKey))
}

func storageKeyForContextKey(namespace string, contextKey uint64) uint64 {
	return avalanche64(contextKey ^ fnv64aString(namespace))
}

// avalanche64 is the MurmurHash3 64-bit finalizer. It thoroughly diffuses the
// namespace and metric identity bits before the result is used as a map key.
func avalanche64(v uint64) uint64 {
	v ^= v >> 33
	v *= 0xff51afd7ed558ccd
	v ^= v >> 33
	v *= 0xc4ceb9fe1a85ec53
	v ^= v >> 33
	return v
}

// resolveByID returns the seriesStats for a numeric series ID.
// Returns nil for unknown or retired IDs. Caller must hold s.mu (read or write).
func (s *timeSeriesStorage) resolveByID(ref observer.SeriesRef) *seriesStats {
	if ref < 0 {
		return nil
	}
	return s.seriesIDStats[ref]
}

// FindRefsByHashes returns the SeriesRef for each hash present in storage.
// Uses the existing s.series hash map for O(1) per lookup; hashes with no
// matching series are silently skipped.
func (s *timeSeriesStorage) FindRefsByHashes(hashes map[uint64]struct{}) []observer.SeriesRef {
	s.mu.RLock()
	defer s.mu.RUnlock()
	refs := make([]observer.SeriesRef, 0, len(hashes))
	for h := range hashes {
		if stats := s.series[h]; stats != nil {
			refs = append(refs, stats.ref)
		}
	}
	return refs
}

// StorageKey returns the series key assigned at ingestion time.
func (s *timeSeriesStorage) StorageKey(ref observer.SeriesRef) (uint64, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if stats := s.resolveByID(ref); stats != nil {
		return stats.storageKey, true
	}
	return 0, false
}

// GetSeriesMeta returns the metadata for a series by its numeric ref.
// Returns nil if the ref is out of range.
func (s *timeSeriesStorage) GetSeriesMeta(ref observer.SeriesRef) *observer.SeriesMeta {
	s.mu.RLock()
	defer s.mu.RUnlock()
	ss := s.resolveByID(ref)
	if ss == nil {
		return nil
	}
	return &observer.SeriesMeta{
		MetricType: ss.MetricType,
		MetricKind: ss.MetricKind,
		Ref:        ref,
		Namespace:  ss.Namespace,
		Name:       ss.Name,
		Host:       ss.Host,
		Tags:       ss.Tags,
	}
}

// seriesMeta is lightweight series metadata including point count,
// used for API listing without materializing point data.
type seriesMeta struct {
	MetricKind observer.MetricKind
	MetricType metrics.MetricType
	Ref        observer.SeriesRef // compact numeric ref
	Namespace  string
	Name       string
	Host       string
	Tags       tagset.CompositeTags
	PointCount int
}

// ListSeriesMetadata returns lightweight metadata for all series in a namespace.
// Unlike AllSeries, this does not materialize point data — it only reads point counts.
func (s *timeSeriesStorage) ListSeriesMetadata(namespace string) []seriesMeta {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var result []seriesMeta
	for _, stats := range s.seriesIDStats {
		if stats != nil && stats.Namespace == namespace {
			result = append(result, seriesMeta{
				MetricType: stats.MetricType,
				MetricKind: stats.MetricKind,
				Ref:        stats.ref,
				Namespace:  stats.Namespace,
				Name:       stats.Name,
				Host:       stats.Host,
				Tags:       stats.Tags,
				PointCount: stats.pointCount(),
			})
		}
	}
	sort.Slice(result, func(i, j int) bool {
		return result[i].Ref < result[j].Ref
	})
	return result
}

// GetSeriesByNumericID looks up a series by its compact numeric ID and returns
// the data using the specified aggregation.
func (s *timeSeriesStorage) GetSeriesByNumericID(ref observer.SeriesRef, agg Aggregate) *observer.Series {
	s.mu.RLock()
	defer s.mu.RUnlock()

	stats := s.resolveByID(ref)
	if stats == nil {
		return nil
	}
	series := stats.toSeries(agg)
	return &series
}

// ListAllSeriesCompact returns lightweight metadata for every stored series.
func (s *timeSeriesStorage) ListAllSeriesCompact() []seriesCompact {
	s.mu.RLock()
	defer s.mu.RUnlock()

	result := make([]seriesCompact, 0, len(s.seriesIDStats))
	for _, st := range s.seriesIDStats {
		if st == nil {
			continue
		}
		result = append(result, seriesCompact{
			Namespace: st.Namespace,
			Name:      st.Name,
			Host:      st.Host,
			Tags:      st.Tags,
		})
	}
	return result
}

// ---------------------------------------------------------------------------
// Inline FNV-1a (64-bit) — zero alloc on the hot path.
// Produces identical output to stdlib hash/fnv.New64a().
// ---------------------------------------------------------------------------

const (
	fnvOffsetBasis64 = uint64(14695981039346656037)
	fnvPrime64       = uint64(1099511628211)
)

// fnv64aString computes FNV-1a over a string without allocating a hasher or
// converting to []byte.
func fnv64aString(s string) uint64 {
	h := fnvOffsetBasis64
	for i := 0; i < len(s); i++ {
		h ^= uint64(s[i])
		h *= fnvPrime64
	}
	return h
}

// DumpToFile writes all series to a JSON file for debugging.
func (s *timeSeriesStorage) DumpToFile(path string) error {
	s.mu.RLock()
	defer s.mu.RUnlock()

	type dumpPoint struct {
		Timestamp int64   `json:"ts"`
		Sum       float64 `json:"sum"`
		Count     int64   `json:"count"`
	}
	type dumpSeries struct {
		Namespace string      `json:"namespace"`
		Name      string      `json:"name"`
		Host      string      `json:"host,omitempty"`
		Tags      []string    `json:"tags"`
		Points    []dumpPoint `json:"points"`
	}

	var out []dumpSeries
	for _, st := range s.seriesIDStats {
		if st == nil {
			continue
		}
		ds := dumpSeries{
			Namespace: st.Namespace,
			Name:      st.Name,
			Host:      st.Host,
			Tags:      st.Tags.UnsafeToReadOnlySliceString(),
		}
		points := snapshotPoints(st, 0, st.pointCount(), AggregateSum, nil)
		for i, point := range points {
			count := int64(1)
			if st.logCounts == nil {
				count = st.countAt(i)
			}
			ds.Points = append(ds.Points, dumpPoint{
				Timestamp: point.Timestamp,
				Sum:       point.Value,
				Count:     count,
			})
		}
		out = append(out, ds)
	}

	data, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0644)
}

// DataTimestamps returns all unique timestamps that have data, sorted ascending.
func (s *timeSeriesStorage) DataTimestamps() []int64 {
	s.mu.RLock()
	defer s.mu.RUnlock()

	seen := make(map[int64]struct{})
	for _, stats := range s.seriesIDStats {
		if stats == nil {
			continue
		}
		if stats.logCounts != nil {
			for _, interval := range stats.logCounts.intervals {
				for timestamp := interval.firstEnd; timestamp <= interval.lastEnd; timestamp += stats.logCounts.width {
					seen[timestamp] = struct{}{}
				}
			}
		} else {
			for _, bucket := range stats.buckets {
				seen[bucket.timestamp] = struct{}{}
			}
		}
	}
	// Include observation timestamps (e.g., from logs that produced no virtual metrics).
	for ts := range s.observationTimestamps {
		seen[ts] = struct{}{}
	}

	timestamps := make([]int64, 0, len(seen))
	for ts := range seen {
		timestamps = append(timestamps, ts)
	}
	sort.Slice(timestamps, func(i, j int) bool { return timestamps[i] < timestamps[j] })
	return timestamps
}

// SeriesGeneration invalidates filtered series caches on admission/removal,
// committed-kind changes and unknown-to-known input-type promotion.
// Ordinary point writes leave it unchanged.
func (s *timeSeriesStorage) SeriesGeneration() uint64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.seriesGen
}

// SeriesKindAndType reads the committed kind and input type without allocating
// a full SeriesMeta on every matching pass.
func (s *timeSeriesStorage) SeriesKindAndType(ref observer.SeriesRef) (observer.MetricKind, metrics.MetricType, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	stats := s.resolveByID(ref)
	if stats == nil {
		return observer.UNSET, observer.UnknownType, false
	}
	return stats.MetricKind, stats.MetricType, true
}

// SeriesKind returns the committed shape without allocating SeriesMeta.
func (s *timeSeriesStorage) SeriesKind(ref observer.SeriesRef) (observer.MetricKind, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	stats := s.resolveByID(ref)
	if stats == nil {
		return observer.UNSET, false
	}
	return stats.MetricKind, true
}

// SetSeriesKind commits a classification without modifying observations or identity.
func (s *timeSeriesStorage) SetSeriesKind(ref observer.SeriesRef, kind observer.MetricKind) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if stats := s.resolveByID(ref); stats != nil && stats.MetricKind != kind {
		stats.MetricKind = kind
		s.seriesGen++
	}
}

// ResetSeriesKinds starts a fresh analysis while retaining observations.
func (s *timeSeriesStorage) ResetSeriesKinds() {
	s.mu.Lock()
	defer s.mu.Unlock()
	changed := false
	for _, stats := range s.seriesIDStats {
		if stats.MetricKind != observer.UNSET {
			stats.MetricKind = observer.UNSET
			changed = true
		}
	}
	if changed {
		s.seriesGen++
	}
}

// RemoveSeriesByRefs deletes series by their compact numeric refs. Each removed
// series is deleted from seriesIDStats (ref is never reused) and its hash slot
// is deleted from s.series. Returns the refs actually freed; unknown or already
// removed refs are silently skipped. seriesGen is bumped iff at least
// one series was removed so cached ListSeries results are invalidated.
//
// Callers use the returned refs to fan out per-series teardown to detector
// state keyed by SeriesRef (BOCPD posteriors, ScanMW/ScanWelch segment buffers,
// seriesDetectorAdapter visible-count maps, etc.).
func (s *timeSeriesStorage) RemoveSeriesByRefs(refs []observer.SeriesRef) []observer.SeriesRef {
	if len(refs) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var removed []observer.SeriesRef
	for _, ref := range refs {
		stats := s.resolveByID(ref)
		if stats == nil {
			continue
		}
		if s.removeSeries(stats) {
			removed = append(removed, ref)
		}
	}
	if len(removed) > 0 {
		s.seriesGen++
	}
	return removed
}

// removeSeries removes a live series from every catalog index and cardinality
// counter. The caller must hold s.mu for writing.
func (s *timeSeriesStorage) removeSeries(stats *seriesStats) bool {
	if stats == nil || stats.ref < 0 || s.seriesIDStats[stats.ref] != stats {
		return false
	}
	if s.series[stats.storageKey] == stats {
		delete(s.series, stats.storageKey)
	}
	s.releaseTagIntern(stats.tagInternFingerprint)
	delete(s.seriesIDStats, stats.ref)
	mk := seriesMetricKey{namespace: stats.Namespace, name: stats.Name}
	if bucket := s.seriesByMetricName[mk]; len(bucket) > 0 {
		idx := stats.metricNameIdx
		if idx >= 0 && idx < len(bucket) && bucket[idx] == stats {
			last := len(bucket) - 1
			if idx != last {
				moved := bucket[last]
				bucket[idx] = moved
				moved.metricNameIdx = idx
			}
			bucket[last] = nil
			bucket = bucket[:last]
			if len(bucket) == 0 {
				delete(s.seriesByMetricName, mk)
			} else {
				s.seriesByMetricName[mk] = bucket
			}
		}
	}
	stats.metricNameIdx = -1
	if stats.Namespace != observer.TelemetryNamespace {
		s.liveSeriesCount--
	}
	return true
}

// SetContext updates the MetricContext on the series identified by ref.
// The first update allocates one context for the series; subsequent updates
// reuse it. Readers receive snapshots rather than this mutable pointer.
// No-op when ref is out of range or the series has been removed.
func (s *timeSeriesStorage) SetContext(ref observer.SeriesRef, ctx observer.MetricContext) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if stats := s.resolveByID(ref); stats != nil {
		if stats.context == nil {
			stats.context = new(observer.MetricContext)
		}
		*stats.context = ctx
	}
}

// GetContext returns a value snapshot of the series context. The SplitTags map
// is shared and must remain immutable after being passed to SetContext.
func (s *timeSeriesStorage) GetContext(ref observer.SeriesRef) (observer.MetricContext, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if stats := s.resolveByID(ref); stats != nil && stats.context != nil {
		return *stats.context, true
	}
	return observer.MetricContext{}, false
}

// SetSupportedAggregations limits which interpretations detectors should use
// for a series. An empty list restores the default of supporting all.
func (s *timeSeriesStorage) SetSupportedAggregations(ref observer.SeriesRef, aggregations ...observer.Aggregate) {
	s.mu.Lock()
	defer s.mu.Unlock()
	stats := s.resolveByID(ref)
	if stats == nil {
		return
	}
	var mask uint8
	for _, agg := range aggregations {
		mask |= aggregateMask(agg)
	}
	stats.supportedAggregations = mask
}

// SupportsAggregate implements the optional detector aggregate policy.
func (s *timeSeriesStorage) SupportsAggregate(ref observer.SeriesRef, agg observer.Aggregate) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	stats := s.resolveByID(ref)
	if stats == nil || stats.supportedAggregations == 0 {
		return true
	}
	return stats.supportedAggregations&aggregateMask(agg) != 0
}

// SetSeriesRetention overrides point retention for one series. Zero restores
// the storage-wide default.
func (s *timeSeriesStorage) SetSeriesRetention(ref observer.SeriesRef, retentionSecs int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if stats := s.resolveByID(ref); stats != nil {
		stats.retentionOverrideSecs = max(retentionSecs, 0)
	}
}

// pointRetentionForSeries returns the effective point-retention window for a
// series. Missing series use the storage-wide value, which also provides the
// fallback for anomalies that do not have a storage-backed source.
func (s *timeSeriesStorage) pointRetentionForSeries(ref observer.SeriesRef) int64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if stats := s.resolveByID(ref); stats != nil && stats.retentionOverrideSecs > 0 {
		return stats.retentionOverrideSecs
	}
	return s.cfg.PointRetentionSecs
}

// SetSeriesActivityTimestamp overrides the timestamp used to rank a series for
// capacity eviction. Materialized log-count series use the last real log time
// so synthetic zero buckets do not keep an idle series artificially hot.
func (s *timeSeriesStorage) SetSeriesActivityTimestamp(ref observer.SeriesRef, timestamp int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if stats := s.resolveByID(ref); stats != nil {
		stats.lastActivityTimestamp = timestamp
	}
}

// RemoveSeriesByMetricName removes all series in the given namespace whose Name
// matches name. Used when an extractor GC/LRU evicts a pattern cluster — the
// cluster identity (namespace + metric name) is deterministic, so we can clean
// up all tag variants without needing to track individual SeriesRefs.
// Returns the freed refs for fan-out to detectors.
func (s *timeSeriesStorage) RemoveSeriesByMetricName(namespace, name string) []observer.SeriesRef {
	if name == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	mk := seriesMetricKey{namespace: namespace, name: name}
	bucket := s.seriesByMetricName[mk]
	if len(bucket) == 0 {
		return nil
	}
	removed := make([]observer.SeriesRef, 0, len(bucket))
	for len(bucket) > 0 {
		stats := bucket[len(bucket)-1]
		if !s.removeSeries(stats) {
			break
		}
		removed = append(removed, stats.ref)
		bucket = s.seriesByMetricName[mk]
	}
	if len(removed) > 0 {
		s.seriesGen++
	}
	return removed
}

// EvictToCapacity evicts the oldest series (by last activity timestamp) when
// the live series count exceeds seriesLimit, draining down to target. The band
// between the two thresholds prevents a fan-out on every Advance when the
// count hovers near the cap. Returns the freed SeriesRefs for detector cleanup.
func (s *timeSeriesStorage) EvictToCapacity(seriesLimit, target int) []observer.SeriesRef {
	if seriesLimit <= 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.evictToCapacityLocked(seriesLimit, target)
}

// evictToCapacityLocked is EvictToCapacity with the storage write lock already
// held. Capacity admission uses it before allocating the incoming series.
func (s *timeSeriesStorage) evictToCapacityLocked(seriesLimit, target int) []observer.SeriesRef {
	if target < 0 {
		target = 0
	}

	// Common case is under the limit, skip allocation entirely.
	count := s.liveSeriesCount
	if count <= seriesLimit {
		return nil
	}

	type entry struct {
		ref    observer.SeriesRef
		lastTs int64
	}
	candidates := make([]entry, 0, count)
	for _, st := range s.seriesIDStats {
		if st == nil || st.Namespace == observer.TelemetryNamespace {
			continue
		}
		candidates = append(candidates, entry{ref: st.ref, lastTs: st.lastActivityTimestamp})
	}

	excess := count - target
	if excess <= 0 {
		return nil
	}

	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].lastTs != candidates[j].lastTs {
			return candidates[i].lastTs < candidates[j].lastTs
		}
		return candidates[i].ref < candidates[j].ref
	})

	var freed []observer.SeriesRef
	for i := 0; i < excess; i++ {
		st := s.resolveByID(candidates[i].ref)
		if st == nil {
			continue
		}
		if s.removeSeries(st) {
			freed = append(freed, candidates[i].ref)
		}
	}
	if len(freed) > 0 {
		s.seriesGen++
	}
	return freed
}

// capacityEvictionTarget is the number of live series that should remain after
// a capacity event. Production config validation guarantees a ratio in [0, 1),
// while the clamps keep explicit replay/test configurations safe as well.
func (s *timeSeriesStorage) capacityEvictionTarget() int {
	if s.cfg.MaxSeries <= 0 {
		return 0
	}
	if math.IsNaN(s.cfg.EvictionFloorRatio) || s.cfg.EvictionFloorRatio < 0 {
		return s.cfg.MaxSeries
	}
	if s.cfg.EvictionFloorRatio >= 1 {
		return 1
	}
	target := s.cfg.MaxSeries - int(float64(s.cfg.MaxSeries)*s.cfg.EvictionFloorRatio)
	return max(1, min(s.cfg.MaxSeries, target))
}

// evictForAdmissionLocked makes room before a new non-telemetry series is
// allocated. New identities win admission even when their first point is older
// than existing activity. It leaves one slot below the configured post-eviction
// target so admitting the incoming series lands exactly on that target.
func (s *timeSeriesStorage) evictForAdmissionLocked() []observer.SeriesRef {
	if s.cfg.MaxSeries <= 0 || s.liveSeriesCount < s.cfg.MaxSeries {
		return nil
	}
	targetBeforeAdmission := s.capacityEvictionTarget() - 1
	return s.evictToCapacityLocked(s.cfg.MaxSeries-1, targetBeforeAdmission)
}

// EvictInactiveBefore removes non-telemetry series whose last activity is at
// or before cutoff. The caller supplies a data-time cutoff so eviction is
// deterministic in both live operation and replay.
func (s *timeSeriesStorage) EvictInactiveBefore(cutoff int64) []observer.SeriesRef {
	s.mu.Lock()
	defer s.mu.Unlock()

	var freed []observer.SeriesRef
	for _, stats := range s.seriesIDStats {
		if stats == nil || stats.Namespace == observer.TelemetryNamespace || stats.lastActivityTimestamp > cutoff {
			continue
		}
		if s.removeSeries(stats) {
			freed = append(freed, stats.ref)
		}
	}
	if len(freed) > 0 {
		s.seriesGen++
	}
	return freed
}

// EvictDefault evicts to capacity using the storage's own config.
// The eviction target is MaxSeries*(1-EvictionFloorRatio).
func (s *timeSeriesStorage) EvictDefault() []observer.SeriesRef {
	if s.cfg.MaxSeries <= 0 {
		return nil
	}
	return s.EvictToCapacity(s.cfg.MaxSeries, s.capacityEvictionTarget())
}

// StorageReader interface implementation

// ListSeries returns metadata for all series matching the filter.
func (s *timeSeriesStorage) ListSeries(filter observer.SeriesFilter) []observer.SeriesMeta {
	s.mu.RLock()
	defer s.mu.RUnlock()

	// Preallocate to len(s.series): an upper bound under the lock that lets
	// us avoid repeated growslice in the common case where the filter matches
	// most series.
	return s.listSeriesLocked(filter, make([]observer.SeriesMeta, 0, len(s.series)))
}

// ListSeriesInto uses dst as scratch and returns metadata for all series
// matching the filter. Previous dst contents are discarded. Unlike ListSeries,
// it does not preallocate to len(s.series), keeping the buffer sized to the
// matching subset for selective callers such as LogFailureDetector.
func (s *timeSeriesStorage) ListSeriesInto(filter observer.SeriesFilter, dst []observer.SeriesMeta) []observer.SeriesMeta {
	s.mu.RLock()
	defer s.mu.RUnlock()

	return s.listSeriesLocked(filter, dst[:0])
}

func (s *timeSeriesStorage) listSeriesLocked(filter observer.SeriesFilter, result []observer.SeriesMeta) []observer.SeriesMeta {
	for _, stats := range s.seriesIDStats {
		if stats == nil {
			continue
		}
		if !matchesSeriesFilter(stats, filter) {
			continue
		}
		result = append(result, observer.SeriesMeta{
			MetricType: stats.MetricType,
			MetricKind: stats.MetricKind,
			Ref:        stats.ref,
			Namespace:  stats.Namespace,
			Name:       stats.Name,
			Host:       stats.Host,
			Tags:       stats.Tags,
		})
	}
	return result
}

// ListSeriesRefsInto uses dst as scratch and returns refs for all series
// matching the filter. Previous dst contents are discarded. It is the
// allocation-light detector hot path for callers that only need the stable
// numeric SeriesRef handles.
func (s *timeSeriesStorage) ListSeriesRefsInto(filter observer.SeriesFilter, dst []observer.SeriesRef) []observer.SeriesRef {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if cap(dst) < len(s.series) {
		dst = make([]observer.SeriesRef, 0, len(s.series))
	} else {
		dst = dst[:0]
	}
	for _, stats := range s.seriesIDStats {
		if stats == nil {
			continue
		}
		if !matchesSeriesFilter(stats, filter) {
			continue
		}
		dst = append(dst, stats.ref)
	}
	return dst
}

// TotalSampleCount returns the total number of stored samples across all series,
// excluding series in excludeNamespace (pass "" to include all namespaces).
// A point can contain multiple samples if it is aggregated.
func (s *timeSeriesStorage) TotalSampleCount(excludeNamespace string) int64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	total := int64(0)
	for _, stats := range s.seriesIDStats {
		if stats == nil {
			continue
		}
		if excludeNamespace != "" && stats.Namespace == excludeNamespace {
			continue
		}
		total += stats.sampleCount()
	}
	return total
}

// TotalSeriesCount returns the number of unique non-telemetry series (name +
// tag combinations).
func (s *timeSeriesStorage) TotalSeriesCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.liveSeriesCount
}

// FreshSeriesCount returns the number of non-telemetry series whose latest
// bucket visible at cutoff is newer than previousCutoff. Buckets beyond cutoff
// are not yet visible to analysis and are ignored.
func (s *timeSeriesStorage) FreshSeriesCount(excludeNamespace string, cutoff, previousCutoff int64) int {
	s.mu.Lock()
	defer s.mu.Unlock()

	fresh := 0
	for _, stats := range s.seriesIDStats {
		if stats == nil || (excludeNamespace != "" && stats.Namespace == excludeNamespace) {
			continue
		}
		lastVisible := stats.pointsUpTo(cutoff) - 1
		if lastVisible < 0 || stats.timestampAt(lastVisible) <= previousCutoff {
			continue
		}
		fresh++
	}
	return fresh
}

// PointCountUpTo returns the retained logical point count through endTime.
// Bucketized logs include completed implicit zeros.
func (s *timeSeriesStorage) PointCountUpTo(ref observer.SeriesRef, endTime int64) int {
	s.mu.RLock()
	defer s.mu.RUnlock()

	stats := s.resolveByID(ref)
	if stats == nil || stats.pointCount() == 0 {
		return 0
	}
	return stats.pointsUpTo(endTime)
}

// RecordObservationTime records that an observation occurred at the given timestamp.
// This is used for log observations that may not produce virtual metrics but still
// need to appear in DataTimestamps for replay fidelity.
func (s *timeSeriesStorage) RecordObservationTime(timestamp int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.observationTimestamps[timestamp] = struct{}{}
}

// WriteGeneration returns a counter that increments on every Add call
// (including same-bucket merges) or completed implicit zero bucket. Detectors
// use this to detect changes when the retained point count stays constant.
func (s *timeSeriesStorage) WriteGeneration(ref observer.SeriesRef) int64 {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if stats := s.resolveByID(ref); stats != nil {
		return stats.writeGeneration
	}
	return 0
}

// BulkSeriesStatus returns the point count (up to endTime) and write generation
// for each ref in a single lock acquisition. This avoids the overhead of
// 2×len(refs) individual RLock/RUnlock calls in hot detector loops.
// Implements bulkStatusReader (metrics_detector_util.go).
func (s *timeSeriesStorage) BulkSeriesStatus(refs []observer.SeriesRef, endTime int64) []seriesStatus {
	result := make([]seriesStatus, len(refs))

	s.mu.RLock()
	defer s.mu.RUnlock()

	for i, ref := range refs {
		stats := s.resolveByID(ref)
		if stats == nil || stats.pointCount() == 0 {
			continue
		}
		result[i] = seriesStatus{
			pointCount:      stats.pointsUpTo(endTime),
			writeGeneration: stats.writeGeneration,
		}
	}
	return result
}

// matchTags checks if tags contain all required key=value pairs.
func matchTags(tags tagset.CompositeTags, matchers map[string]string) bool {
	if len(matchers) == 0 {
		return true
	}
	tagMap := make(map[string]string)
	tags.ForEach(func(t string) {
		if idx := strings.Index(t, ":"); idx > 0 {
			tagMap[t[:idx]] = t[idx+1:]
		}
	})
	for k, v := range matchers {
		if tagMap[k] != v {
			return false
		}
	}
	return true
}

func matchesSeriesFilter(stats *seriesStats, filter observer.SeriesFilter) bool {
	if filter.MetricType != nil && stats.MetricType != *filter.MetricType {
		return false
	}
	if len(filter.MetricTypes) > 0 {
		matched := false
		for _, metricType := range filter.MetricTypes {
			matched = matched || stats.MetricType == metricType
		}
		if !matched {
			return false
		}
	}
	if filter.MetricKind != nil && stats.MetricKind != *filter.MetricKind {
		return false
	}
	if filter.Namespace != "" {
		if stats.Namespace != filter.Namespace {
			return false
		}
	} else {
		for _, ex := range filter.ExcludeNamespaces {
			if stats.Namespace == ex {
				return false
			}
		}
	}
	if filter.NamePattern != "" && !strings.HasPrefix(stats.Name, filter.NamePattern) {
		return false
	}
	if filter.Host != "" && stats.Host != filter.Host {
		return false
	}
	return matchTags(stats.Tags, filter.TagMatchers)
}

// GetSeriesRange returns points within a time range (start, end].
// Start is exclusive, end is inclusive. Use start=0 to read from the beginning.
// Uses binary search on the ordered buckets for O(log N) range lookup.
func (s *timeSeriesStorage) GetSeriesRange(ref observer.SeriesRef, start, end int64, agg Aggregate) *observer.Series {
	s.mu.RLock()
	defer s.mu.RUnlock()

	stats := s.resolveByID(ref)
	if stats == nil {
		return nil
	}

	// Binary search: find first index where timestamp > start
	lo := stats.pointsUpTo(start)
	// Binary search: find first index where timestamp > end
	hi := stats.pointsUpTo(end)

	// Range is [lo, hi) in the bucket slice, corresponding to (start, end] in time.
	resultLen := hi - lo
	points := make([]observer.Point, resultLen)

	// For aggregates that map directly to a column, avoid per-point switch.
	if stats.logCounts != nil {
		stats.snapshotLogCountPoints(lo, hi, agg, points)
	} else {
		switch agg {
		case AggregateSum:
			for i := 0; i < resultLen; i++ {
				points[i] = observer.Point{
					Timestamp: stats.buckets[lo+i].timestamp,
					Value:     stats.buckets[lo+i].sum,
				}
			}
		case AggregateCount:
			for i := 0; i < resultLen; i++ {
				points[i] = observer.Point{
					Timestamp: stats.buckets[lo+i].timestamp,
					Value:     float64(stats.countAt(lo + i)),
				}
			}
		default: // AggregateAverage and any unknown
			for i := 0; i < resultLen; i++ {
				points[i] = observer.Point{
					Timestamp: stats.buckets[lo+i].timestamp,
					Value:     stats.aggregateAt(lo+i, agg),
				}
			}
		}
	}

	return &observer.Series{
		Namespace: stats.Namespace,
		Name:      stats.Name,
		Host:      stats.Host,
		Tags:      stats.Tags,
		Points:    points,
	}
}

// pointBufPool reuses point buffers across ForEachPoint calls to avoid
// per-call allocation. Each buffer grows to its high-water mark and stays.
var pointBufPool = sync.Pool{
	New: func() any { return &[]observer.Point{} },
}

// ForEachPoint calls fn for every point in the time range (start, end].
// The Series pointer is valid only for the duration of the callback.
// Returns false if the series was not found.
//
// Points are copied under the read lock into a pooled buffer; the callback
// runs outside the lock so callers cannot block writers.
func (s *timeSeriesStorage) ForEachPoint(
	ref observer.SeriesRef, start, end int64, agg Aggregate,
	fn func(*observer.Series, observer.Point),
) bool {
	bufp := pointBufPool.Get().(*[]observer.Point)
	buf := *bufp

	series, buf, ok := s.snapshotRange(ref, start, end, agg, buf)
	if !ok {
		*bufp = buf
		pointBufPool.Put(bufp)
		return false
	}

	for _, p := range buf {
		fn(&series, p)
	}

	*bufp = buf
	pointBufPool.Put(bufp)
	return true
}

// ForEachLastPoints calls fn for up to n of the newest points with timestamp
// <= end. Like ForEachPoint, it snapshots points under the read lock and runs
// the callback outside the lock. The Series pointer is valid only during fn.
func (s *timeSeriesStorage) ForEachLastPoints(
	ref observer.SeriesRef, end int64, n int, agg Aggregate,
	fn func(*observer.Series, observer.Point),
) bool {
	if n <= 0 {
		return false
	}

	bufp := pointBufPool.Get().(*[]observer.Point)
	buf := *bufp

	s.mu.RLock()
	stats := s.resolveByID(ref)
	if stats == nil {
		s.mu.RUnlock()
		*bufp = buf
		pointBufPool.Put(bufp)
		return false
	}
	endIndex := stats.pointsUpTo(end)
	startIndex := max(0, endIndex-n)
	series := observer.Series{Namespace: stats.Namespace, Name: stats.Name, Host: stats.Host, Tags: stats.Tags}
	buf = snapshotPoints(stats, startIndex, endIndex, agg, buf)
	s.mu.RUnlock()

	for _, p := range buf {
		fn(&series, p)
	}

	*bufp = buf
	pointBufPool.Put(bufp)
	return true
}

// SumRange returns the aggregate total over the time range (start, end] without
// allocating any intermediate slices. It operates directly on the bucket
// slice, using binary search to locate the range boundaries.
// Returns 0 if the series is not found or the range is empty.
func (s *timeSeriesStorage) SumRange(ref observer.SeriesRef, start, end int64, agg Aggregate) float64 {
	s.mu.RLock()
	defer s.mu.RUnlock()

	stats := s.resolveByID(ref)
	if stats == nil {
		return 0
	}
	if stats.logCounts != nil && agg == AggregateCount {
		return float64(max(0, stats.pointsUpTo(end)-stats.pointsUpTo(start)))
	}

	lo := searchAfter(stats.buckets, start)
	hi := searchAfter(stats.buckets, end)
	if lo >= hi {
		return 0
	}

	var total float64
	switch agg {
	case AggregateSum:
		for _, bucket := range stats.buckets[lo:hi] {
			total += bucket.sum
		}
	case AggregateCount:
		for i := lo; i < hi; i++ {
			total += float64(stats.countAt(i))
		}
	default: // AggregateAverage
		for i := lo; i < hi; i++ {
			total += stats.aggregateAt(i, agg)
		}
	}
	return total
}

// snapshotRange copies points for a time range into buf under the read lock.
// Returns the series metadata, the (potentially grown) buffer, and whether the
// series was found.
func (s *timeSeriesStorage) snapshotRange(
	ref observer.SeriesRef, start, end int64, agg Aggregate,
	buf []observer.Point,
) (observer.Series, []observer.Point, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	stats := s.resolveByID(ref)
	if stats == nil {
		return observer.Series{}, buf, false
	}

	lo := stats.pointsUpTo(start)
	hi := stats.pointsUpTo(end)
	buf = snapshotPoints(stats, lo, hi, agg, buf)

	return observer.Series{
		Namespace: stats.Namespace,
		Name:      stats.Name,
		Host:      stats.Host,
		Tags:      stats.Tags,
	}, buf, true
}

// snapshotFirstPointsFrom copies the first n points in [start, end] into buf.
// An empty result means not ready; expired means the start is no longer retained.
func (s *timeSeriesStorage) snapshotFirstPointsFrom(
	ref observer.SeriesRef, start, end int64, n int, agg Aggregate,
	buf []observer.Point,
) (points []observer.Point, expired bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	stats := s.resolveByID(ref)
	if stats == nil || stats.pointCount() == 0 || stats.timestampAt(0) > start {
		return buf[:0], true
	}
	lo := 0
	if start > math.MinInt64 {
		lo = stats.pointsUpTo(start - 1)
	}
	hi := stats.pointsUpTo(end)
	if n <= 0 || hi-lo < n {
		return buf[:0], false
	}
	return snapshotPoints(stats, lo, lo+n, agg, buf), false
}

// snapshotPoints copies [lo, hi) from stats into buf. The caller must hold
// stats' storage read lock.
func snapshotPoints(stats *seriesStats, lo, hi int, agg Aggregate, buf []observer.Point) []observer.Point {
	n := hi - lo
	if cap(buf) >= n {
		buf = buf[:n]
	} else {
		buf = make([]observer.Point, n)
	}
	if stats.logCounts != nil {
		stats.snapshotLogCountPoints(lo, hi, agg, buf)
		return buf
	}
	for i := range buf {
		buf[i] = observer.Point{
			Timestamp: stats.buckets[lo+i].timestamp,
			Value:     stats.aggregateAt(lo+i, agg),
		}
	}
	return buf
}

// SeriesCountByKind counts routable non-telemetry series by committed kind.
func (s *timeSeriesStorage) SeriesCountByKind() [metricKindCount]uint64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var counts [metricKindCount]uint64
	for _, stats := range s.series {
		if stats.Namespace != observer.TelemetryNamespace && (stats.MetricType == metrics.GaugeType || isNormalizedMetricType(stats.MetricType)) && stats.MetricKind < metricKindCount {
			counts[stats.MetricKind]++
		}
	}
	return counts
}
