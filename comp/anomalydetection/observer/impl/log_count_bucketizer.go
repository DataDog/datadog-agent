// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package observerimpl

import (
	"sort"

	observerdef "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/def"
	pkgmetrics "github.com/DataDog/datadog-agent/pkg/metrics"
	"github.com/DataDog/datadog-agent/pkg/tagset"
)

const (
	defaultLogCountBucketSeconds    = int64(5)
	defaultLogCountIdleTTLSeconds   = int64(300)
	defaultLogCountRetentionSeconds = int64(600)
)

// LogCountBucketConfig controls fixed-width logical log count
// buckets. It applies only to count metrics emitted by log extractors.
type LogCountBucketConfig struct {
	Enabled          bool  `json:"enabled"`
	BucketSeconds    int64 `json:"bucket_seconds"`
	IdleTTLSeconds   int64 `json:"idle_ttl_seconds"`
	RetentionSeconds int64 `json:"retention_seconds"`
}

// DefaultLogCountBucketConfig returns the evaluated five-second cadence. The
// feature remains disabled until explicitly enabled in Agent configuration.
func DefaultLogCountBucketConfig() LogCountBucketConfig {
	return LogCountBucketConfig{
		BucketSeconds:    defaultLogCountBucketSeconds,
		IdleTTLSeconds:   defaultLogCountIdleTTLSeconds,
		RetentionSeconds: defaultLogCountRetentionSeconds,
	}
}

type logCountBucketInterval struct {
	firstEnd int64
	lastEnd  int64
}

type logCountBucketSeries struct {
	namespace  string
	name       string
	host       string
	tags       tagset.CompositeTags
	seriesKey  uint64
	context    observerdef.MetricContext
	hasContext bool
	anchor     int64
	// lastObserved is the latest real log timestamp. Synthetic zero buckets do
	// not advance it, so storage can evict genuinely idle series first.
	lastObserved  int64
	storageRef    observerdef.SeriesRef
	metricNameIdx int
	values        map[int64]float64
	intervals     []logCountBucketInterval
}

// materializedLogCountBucketizer incrementally turns sparse log occurrences
// into one logical count per completed bucket. Storage retains nonzero values
// and compact completed intervals, reconstructing zeros on reads only after
// discovery and through the idle TTL.
// It is confined to the engine's single dispatch goroutine.
type materializedLogCountBucketizer struct {
	config         LogCountBucketConfig
	series         map[uint64]*logCountBucketSeries
	byMetricName   map[seriesMetricKey][]*logCountBucketSeries
	byStorageRef   map[observerdef.SeriesRef]uint64
	flushedThrough int64
}

func newMaterializedLogCountBucketizer(config LogCountBucketConfig) *materializedLogCountBucketizer {
	defaults := DefaultLogCountBucketConfig()
	if config.BucketSeconds <= 0 {
		config.BucketSeconds = defaults.BucketSeconds
	}
	if config.IdleTTLSeconds < 0 {
		config.IdleTTLSeconds = defaults.IdleTTLSeconds
	}
	if config.RetentionSeconds < 0 {
		config.RetentionSeconds = defaults.RetentionSeconds
	}
	return &materializedLogCountBucketizer{
		config:       config,
		series:       make(map[uint64]*logCountBucketSeries),
		byMetricName: make(map[seriesMetricKey][]*logCountBucketSeries),
		byStorageRef: make(map[observerdef.SeriesRef]uint64),
	}
}

func (b *materializedLogCountBucketizer) handlesMetric(metric observerdef.MetricOutput) bool {
	return metric.MetricType == pkgmetrics.CountType
}

// observe adds one extractor output to its pending bucket. False means
// the late observation cannot be incorporated without rewriting or re-anchoring history.
func (b *materializedLogCountBucketizer) observe(
	namespace string,
	metric observerdef.MetricOutput,
	host string,
	timestamp int64,
	tags tagset.CompositeTags,
	seriesKey uint64,
) bool {
	state := b.series[seriesKey]
	if state == nil && timestamp <= b.flushedThrough {
		return false
	}
	anchor := timestamp
	if namespace == LogErrorCountExtractorName {
		// Use fixed boundaries across gaps without filling those gaps.
		anchor -= anchor % b.config.BucketSeconds
	}
	if state != nil {
		anchor = state.anchor
	}
	bucketEnd := logCountBucketEnd(timestamp, anchor, b.config.BucketSeconds)
	if bucketEnd <= b.flushedThrough {
		return false
	}

	if state == nil {
		state = &logCountBucketSeries{
			namespace:    namespace,
			name:         metric.Name,
			host:         host,
			tags:         tags,
			seriesKey:    seriesKey,
			context:      metric.Context,
			hasContext:   metric.HasContext,
			anchor:       anchor,
			lastObserved: timestamp,
			storageRef:   -1,
			values:       make(map[int64]float64),
		}
		b.series[seriesKey] = state
		mk := seriesMetricKey{namespace: namespace, name: metric.Name}
		bucket := b.byMetricName[mk]
		state.metricNameIdx = len(bucket)
		b.byMetricName[mk] = append(bucket, state)
	} else {
		state.lastObserved = max(state.lastObserved, timestamp)
		if metric.HasContext {
			state.context = metric.Context
			state.hasContext = true
		}
	}

	if metric.Value != 0 {
		state.values[bucketEnd] += metric.Value
	}

	lastEnd := bucketEnd
	activeThrough := timestamp + b.config.IdleTTLSeconds
	if activeThrough >= bucketEnd {
		lastEnd += ((activeThrough - bucketEnd) / b.config.BucketSeconds) * b.config.BucketSeconds
	}
	state.intervals = mergeLogCountBucketInterval(
		state.intervals,
		logCountBucketInterval{firstEnd: bucketEnd, lastEnd: lastEnd},
		b.config.BucketSeconds,
	)
	return true
}

// flush writes every completed bucket through upTo into shared storage and
// returns any series evicted while admitting newly materialized series.
func (b *materializedLogCountBucketizer) flush(storage *timeSeriesStorage, upTo int64) []observerdef.SeriesRef {
	if upTo <= b.flushedThrough {
		return nil
	}
	var capacityEvictedRefs []observerdef.SeriesRef
	for key, state := range b.series {
		remaining := state.intervals[:0]
		for _, interval := range state.intervals {
			nextEnd := interval.firstEnd
			for nextEnd <= interval.lastEnd && nextEnd <= upTo {
				result := storage.addWithKeyAndHost(
					state.namespace,
					state.name,
					state.host,
					state.values[nextEnd],
					nextEnd,
					state.tags,
					state.seriesKey,
					pkgmetrics.CountType,
					b.config.BucketSeconds,
					false,
				)
				// Delete evicted schedules before the map iterator can visit them.
				// Otherwise a synthetic zero can resurrect a series and evict
				// the real observations that were just admitted.
				b.removeSeriesByRefs(result.CapacityEvictedRefs)
				capacityEvictedRefs = append(capacityEvictedRefs, result.CapacityEvictedRefs...)
				if state.hasContext && result.Ref >= 0 {
					storage.SetContext(result.Ref, state.context)
				}
				if result.Ref >= 0 {
					if state.storageRef != result.Ref {
						if state.storageRef >= 0 && b.byStorageRef[state.storageRef] == state.seriesKey {
							delete(b.byStorageRef, state.storageRef)
						}
						state.storageRef = result.Ref
						b.byStorageRef[result.Ref] = state.seriesKey
					}
					storage.SetSupportedAggregations(result.Ref, observerdef.AggregateAverage, observerdef.AggregateSum)
					storage.SetSeriesRetention(result.Ref, b.config.RetentionSeconds)
					storage.SetSeriesActivityTimestamp(result.Ref, state.lastObserved)
				}
				delete(state.values, nextEnd)
				nextEnd += b.config.BucketSeconds
			}
			if nextEnd <= interval.lastEnd {
				interval.firstEnd = nextEnd
				remaining = append(remaining, interval)
			}
		}
		state.intervals = remaining
		if len(state.intervals) == 0 && len(state.values) == 0 {
			b.deleteSeries(key)
		}
	}
	b.flushedThrough = upTo
	return capacityEvictedRefs
}

func (b *materializedLogCountBucketizer) deleteSeries(key uint64) {
	state, ok := b.series[key]
	if !ok {
		return
	}
	delete(b.series, key)
	if state.storageRef >= 0 && b.byStorageRef[state.storageRef] == key {
		delete(b.byStorageRef, state.storageRef)
	}
	mk := seriesMetricKey{namespace: state.namespace, name: state.name}
	if bucket := b.byMetricName[mk]; len(bucket) > 0 {
		idx := state.metricNameIdx
		if idx >= 0 && idx < len(bucket) && bucket[idx] == state {
			last := len(bucket) - 1
			if idx != last {
				moved := bucket[last]
				bucket[idx] = moved
				moved.metricNameIdx = idx
			}
			bucket[last] = nil
			bucket = bucket[:last]
			if len(bucket) == 0 {
				delete(b.byMetricName, mk)
			} else {
				b.byMetricName[mk] = bucket
			}
		}
	}
	state.metricNameIdx = -1
}

func (b *materializedLogCountBucketizer) removeMetricName(namespace, name string) {
	mk := seriesMetricKey{namespace: namespace, name: name}
	for bucket := b.byMetricName[mk]; len(bucket) > 0; bucket = b.byMetricName[mk] {
		b.deleteSeries(bucket[len(bucket)-1].seriesKey)
	}
}

func (b *materializedLogCountBucketizer) removeSeriesByHashes(hashes map[uint64]struct{}) {
	for hash := range hashes {
		b.deleteSeries(hash)
	}
}

func (b *materializedLogCountBucketizer) removeSeriesByRefs(refs []observerdef.SeriesRef) {
	for _, ref := range refs {
		if key, ok := b.byStorageRef[ref]; ok {
			b.deleteSeries(key)
		}
	}
}

func (b *materializedLogCountBucketizer) reset() {
	clear(b.series)
	clear(b.byMetricName)
	clear(b.byStorageRef)
	b.flushedThrough = 0
}

func logCountBucketEnd(timestamp, anchor, bucketSeconds int64) int64 {
	if timestamp < anchor {
		return anchor - 1 - ((anchor - timestamp - 1) / bucketSeconds * bucketSeconds)
	}
	return anchor + ((timestamp-anchor)/bucketSeconds+1)*bucketSeconds - 1
}

func mergeLogCountBucketInterval(
	intervals []logCountBucketInterval,
	candidate logCountBucketInterval,
	bucketSeconds int64,
) []logCountBucketInterval {
	insertAt := sort.Search(len(intervals), func(i int) bool {
		return intervals[i].lastEnd+bucketSeconds >= candidate.firstEnd
	})
	if insertAt == len(intervals) {
		return append(intervals, candidate)
	}
	if candidate.lastEnd+bucketSeconds < intervals[insertAt].firstEnd {
		intervals = append(intervals, logCountBucketInterval{})
		copy(intervals[insertAt+1:], intervals[insertAt:])
		intervals[insertAt] = candidate
		return intervals
	}

	first := min(candidate.firstEnd, intervals[insertAt].firstEnd)
	last := max(candidate.lastEnd, intervals[insertAt].lastEnd)
	mergeThrough := insertAt + 1
	for mergeThrough < len(intervals) && intervals[mergeThrough].firstEnd <= last+bucketSeconds {
		last = max(last, intervals[mergeThrough].lastEnd)
		mergeThrough++
	}
	intervals[insertAt] = logCountBucketInterval{firstEnd: first, lastEnd: last}
	return append(intervals[:insertAt+1], intervals[mergeThrough:]...)
}
