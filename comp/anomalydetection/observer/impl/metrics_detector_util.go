// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package observerimpl

import (
	"math"
	"sort"

	observer "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/def"
	"github.com/DataDog/datadog-agent/pkg/metrics"
)

const scanMaxPoints = 120

// stableDetectorWorkspace is bounded detector-local scratch space for
// stable-series statistics. Detectors are single-writer, so a workspace can be
// reused across series and aggregations instead of allocating per scan.
type stableDetectorWorkspace struct {
	values      []float64
	ranks       []float64
	indexed     []scanIndexedValue
	sortScratch []float64
	intervals   []int64
}

type scanIndexedValue struct {
	value float64
	index int
}

func (w *stableDetectorWorkspace) valuesFromPoints(points []observer.Point) []float64 {
	w.values = reuseFloat64(w.values, len(points))
	for i, point := range points {
		w.values[i] = point.Value
	}
	return w.values
}

func (w *stableDetectorWorkspace) assignRanks(values []float64) ([]float64, float64) {
	n := len(values)
	w.indexed = reuseScanIndexedValues(w.indexed, n)
	for i, value := range values {
		w.indexed[i] = scanIndexedValue{value: value, index: i}
	}
	sort.Slice(w.indexed, func(i, j int) bool {
		return w.indexed[i].value < w.indexed[j].value
	})

	w.ranks = reuseFloat64(w.ranks, n)
	tieCorrection := 0.0
	for i := 0; i < n; {
		j := i
		for j < n && w.indexed[j].value == w.indexed[i].value {
			j++
		}
		avgRank := float64(i+1+j) / 2.0
		tieSize := float64(j - i)
		for k := i; k < j; k++ {
			w.ranks[w.indexed[k].index] = avgRank
		}
		tieCorrection += tieSize*tieSize*tieSize - tieSize
		i = j
	}
	return w.ranks, tieCorrection
}

func (w *stableDetectorWorkspace) median(values []float64) float64 {
	if len(values) == 0 {
		return 0
	}
	w.sortScratch = reuseFloat64(w.sortScratch, len(values))
	copy(w.sortScratch, values)
	sort.Float64s(w.sortScratch)
	n := len(w.sortScratch)
	if n%2 == 0 {
		return (w.sortScratch[n/2-1] + w.sortScratch[n/2]) / 2
	}
	return w.sortScratch[n/2]
}

func (w *stableDetectorWorkspace) mad(values []float64, median float64) float64 {
	if len(values) == 0 {
		return 0
	}
	w.sortScratch = reuseFloat64(w.sortScratch, len(values))
	for i, value := range values {
		w.sortScratch[i] = math.Abs(value - median)
	}
	sort.Float64s(w.sortScratch)
	n := len(w.sortScratch)
	if n%2 == 0 {
		return (w.sortScratch[n/2-1] + w.sortScratch[n/2]) / 2
	}
	return w.sortScratch[n/2]
}

func (w *stableDetectorWorkspace) medianPointInterval(points []observer.Point) int64 {
	if len(points) < 2 {
		return 0
	}
	w.intervals = reuseInt64(w.intervals, len(points)-1)
	for i := 1; i < len(points); i++ {
		w.intervals[i-1] = points[i].Timestamp - points[i-1].Timestamp
	}
	sort.Slice(w.intervals, func(i, j int) bool { return w.intervals[i] < w.intervals[j] })
	return w.intervals[len(w.intervals)/2]
}

func reuseFloat64(dst []float64, size int) []float64 {
	if cap(dst) < size {
		return make([]float64, size)
	}
	return dst[:size]
}

func reuseInt64(dst []int64, size int) []int64 {
	if cap(dst) < size {
		return make([]int64, size)
	}
	return dst[:size]
}

func reuseScanIndexedValues(dst []scanIndexedValue, size int) []scanIndexedValue {
	if cap(dst) < size {
		return make([]scanIndexedValue, size)
	}
	return dst[:size]
}

// appendPointWindow retains the newest maxPoints points in buf.
func appendPointWindow(buf []observer.Point, maxPoints int, point observer.Point) []observer.Point {
	if len(buf) < maxPoints {
		return append(buf, point)
	}
	copy(buf, buf[1:])
	buf[len(buf)-1] = point
	return buf
}

func detectorSeriesFilter(filter observer.DetectionFilter) observer.SeriesFilter {
	selection := observer.WorkloadSeriesFilter()
	selection.MetricKind, selection.MetricType = filter.MetricKind, filter.MetricType
	if len(filter.MetricAggregations) > 0 {
		selection.MetricTypes = make([]metrics.MetricType, 0, len(filter.MetricAggregations))
		for metricType := range filter.MetricAggregations {
			selection.MetricTypes = append(selection.MetricTypes, metricType)
		}
		sort.Slice(selection.MetricTypes, func(i, j int) bool { return selection.MetricTypes[i] < selection.MetricTypes[j] })
	}
	if len(filter.ExcludeNamespaces) > 0 {
		selection.ExcludeNamespaces = append(selection.ExcludeNamespaces, filter.ExcludeNamespaces...)
	}
	return selection
}

// detectorSeriesSelection caches identities and their preferred aggregates together.
// Input types change only with SeriesGeneration; point writes reuse both slices.
type detectorSeriesSelection struct {
	refs       []observer.SeriesRef
	aggregates []observer.Aggregate
	generation uint64
}

func (c *detectorSeriesSelection) refresh(storage observer.StorageReader, filter observer.DetectionFilter) {
	generation := storage.SeriesGeneration()
	if c.refs != nil && c.generation == generation {
		return
	}
	c.refs = listSeriesRefs(storage, detectorSeriesFilter(filter), c.refs)
	c.generation = generation
	if len(filter.MetricAggregations) == 0 {
		c.aggregates = nil
		return
	}
	if cap(c.aggregates) < len(c.refs) {
		c.aggregates = make([]observer.Aggregate, len(c.refs))
	}
	c.aggregates = c.aggregates[:len(c.refs)]
	typed, fast := storage.(interface {
		SeriesKindAndType(observer.SeriesRef) (observer.MetricKind, metrics.MetricType, bool)
	})
	for i, ref := range c.refs {
		metricType, exists := observer.UnknownType, false
		if fast {
			_, metricType, exists = typed.SeriesKindAndType(ref)
		} else if meta := storage.GetSeriesMeta(ref); meta != nil {
			metricType, exists = meta.MetricType, true
		}
		aggregate, supported := filter.MetricAggregations[metricType]
		c.aggregates[i] = observer.AggregateNone
		if exists && supported {
			c.aggregates[i] = aggregate
		}
	}
}

func (c *detectorSeriesSelection) allows(index int, aggregate observer.Aggregate) bool {
	return c.aggregates == nil || c.aggregates[index] == aggregate
}

func detectorAggregationCandidates(filter observer.DetectionFilter) ([3]observer.Aggregate, int) {
	if len(filter.MetricAggregations) == 0 || len(filter.Aggregations) > 0 {
		return detectorAggregations(filter.Aggregations)
	}
	var mask uint8
	for _, aggregate := range filter.MetricAggregations {
		switch aggregate {
		case observer.AggregateAverage, observer.AggregateSum, observer.AggregateCount:
			mask |= aggregateMask(aggregate)
		}
	}
	var values [3]observer.Aggregate
	count := 0
	for _, aggregate := range [...]observer.Aggregate{observer.AggregateAverage, observer.AggregateSum, observer.AggregateCount} {
		if mask&aggregateMask(aggregate) != 0 {
			values[count] = aggregate
			count++
		}
	}
	return values, count
}

func detectorTypeAggregations(metricType metrics.MetricType, filter observer.DetectionFilter, defaults [3]observer.Aggregate, count int) ([3]observer.Aggregate, int) {
	if len(filter.MetricAggregations) == 0 {
		return defaults, count
	}
	aggregate, supported := filter.MetricAggregations[metricType]
	if !supported {
		return [3]observer.Aggregate{}, 0
	}
	return detectorSelectedAggregate(aggregate, filter.Aggregations)
}

func detectorSelectedAggregate(aggregate observer.Aggregate, requested []observer.Aggregate) ([3]observer.Aggregate, int) {
	if len(requested) > 0 {
		selected := false
		for _, value := range requested {
			selected = selected || aggregate == value
		}
		if !selected {
			return [3]observer.Aggregate{}, 0
		}
	}
	return detectorAggregations([]observer.Aggregate{aggregate})
}

// detectorAggregations returns valid, unique selections in invocation order.
func detectorAggregations(requested []observer.Aggregate) (values [3]observer.Aggregate, count int) {
	if len(requested) == 0 {
		return [3]observer.Aggregate{observer.AggregateAverage, observer.AggregateCount}, 2
	}
	var seen uint8
	for _, agg := range requested {
		switch agg {
		case observer.AggregateAverage, observer.AggregateSum, observer.AggregateCount:
		default:
			continue
		}
		mask := aggregateMask(agg)
		if seen&mask != 0 {
			continue
		}
		seen |= mask
		values[count] = agg
		count++
	}
	return values, count
}

// seriesStatus holds point count and write generation for a single series.
// Used by bulkSeriesStatus and scan-based detectors.
type seriesStatus struct {
	pointCount      int
	writeGeneration int64
}

// bulkStatusReader is an optional optimization interface for StorageReader
// implementations that support batch status queries in a single lock acquisition.
type bulkStatusReader interface {
	BulkSeriesStatus(refs []observer.SeriesRef, endTime int64) []seriesStatus
}

// seriesRefLister is an optional optimization interface for StorageReader
// implementations that can list matching series refs without materializing
// full SeriesMeta values. The dst slice may be reused for the returned refs.
type seriesRefLister interface {
	ListSeriesRefsInto(filter observer.SeriesFilter, dst []observer.SeriesRef) []observer.SeriesRef
}

// seriesAggregateSupport is an optional policy for series whose stored point
// representation gives only some aggregations useful semantics.
type seriesAggregateSupport interface {
	SupportsAggregate(ref observer.SeriesRef, agg observer.Aggregate) bool
}

// tailPointReader is implemented by storage that can snapshot a bounded tail
// without first materializing the whole retained range.
type tailPointReader interface {
	ForEachLastPoints(observer.SeriesRef, int64, int, observer.Aggregate, func(*observer.Series, observer.Point)) bool
}

// collectLastPoints appends the newest maxPoints visible points to dst and
// returns their series metadata. Production storage uses its bounded tail
// primitive; the fallback keeps StorageReader test doubles compatible.
func collectLastPoints(storage observer.StorageReader, ref observer.SeriesRef, end int64, maxPoints int, agg observer.Aggregate, dst []observer.Point) (*observer.Series, []observer.Point) {
	dst = dst[:0]
	var meta *observer.Series
	appendPoint := func(series *observer.Series, p observer.Point) {
		if meta == nil {
			copy := *series
			meta = &copy
		}
		dst = append(dst, p)
	}
	if reader, ok := storage.(tailPointReader); ok {
		reader.ForEachLastPoints(ref, end, maxPoints, agg, appendPoint)
		return meta, dst
	}
	storage.ForEachPoint(ref, 0, end, agg, func(series *observer.Series, p observer.Point) {
		if len(dst) == maxPoints {
			copy(dst, dst[1:])
			dst[len(dst)-1] = p
			return
		}
		appendPoint(series, p)
	})
	return meta, dst
}

func supportsSeriesAggregate(storage observer.StorageReader, ref observer.SeriesRef, agg observer.Aggregate) bool {
	if support, ok := storage.(seriesAggregateSupport); ok {
		return support.SupportsAggregate(ref, agg)
	}
	return true
}

func listSeriesRefs(storage observer.StorageReader, filter observer.SeriesFilter, dst []observer.SeriesRef) []observer.SeriesRef {
	if lister, ok := storage.(seriesRefLister); ok {
		return lister.ListSeriesRefsInto(filter, dst)
	}

	metas := storage.ListSeries(filter)
	if cap(dst) < len(metas) {
		dst = make([]observer.SeriesRef, 0, len(metas))
	} else {
		dst = dst[:0]
	}
	for _, meta := range metas {
		dst = append(dst, meta.Ref)
	}
	return dst
}

// bulkSeriesStatus returns the point count and write generation for each ref.
// If storage implements bulkStatusReader (e.g. timeSeriesStorage), it uses a
// single lock acquisition. Otherwise falls back to individual PointCountUpTo +
// WriteGeneration calls per ref.
func bulkSeriesStatus(storage observer.StorageReader, refs []observer.SeriesRef, endTime int64) []seriesStatus {
	if br, ok := storage.(bulkStatusReader); ok {
		return br.BulkSeriesStatus(refs, endTime)
	}
	// Fallback: individual calls (2 lock acquisitions per ref).
	result := make([]seriesStatus, len(refs))
	for i, h := range refs {
		result[i] = seriesStatus{
			pointCount:      storage.PointCountUpTo(h, endTime),
			writeGeneration: storage.WriteGeneration(h),
		}
	}
	return result
}

// detectorMedian computes the median of a float64 slice without modifying the input.
func detectorMedian(vals []float64) float64 {
	if len(vals) == 0 {
		return 0
	}
	sorted := make([]float64, len(vals))
	copy(sorted, vals)
	sort.Float64s(sorted)
	n := len(sorted)
	if n%2 == 0 {
		return (sorted[n/2-1] + sorted[n/2]) / 2
	}
	return sorted[n/2]
}

// detectorMAD computes the Median Absolute Deviation from a given median.
// MAD = median(|x_i - median|).
// When scaleToSigma is true, the result is scaled by 1.4826 to estimate the
// standard deviation for normally distributed data. Use scaleToSigma=true when
// comparing against sigma-based thresholds (e.g. Mann-Whitney's deviation check),
// and false when using raw MAD as a denominator for relative change scores
// (e.g. ScanMW/ScanWelch preMAD checks).
func detectorMAD(vals []float64, median float64, scaleToSigma bool) float64 {
	if len(vals) == 0 {
		return 0
	}
	absDevs := make([]float64, len(vals))
	for i, v := range vals {
		absDevs[i] = math.Abs(v - median)
	}
	sort.Float64s(absDevs)
	n := len(absDevs)
	var mad float64
	if n%2 == 0 {
		mad = (absDevs[n/2-1] + absDevs[n/2]) / 2
	} else {
		mad = absDevs[n/2]
	}
	if scaleToSigma {
		mad *= 1.4826
	}
	return mad
}

// medianPointInterval computes the median gap between consecutive point
// timestamps. Returns 0 if fewer than 2 points.
//
// Perf note: this is O(N log N) due to the sort. For hot paths it could be
// replaced with O(N) mean: (last-first)/(len-1), or O(1) if the storage
// tracks per-series intervals. N is typically 30-100 (MinPoints), so the
// sort is negligible in practice.
func medianPointInterval(points []observer.Point) int64 {
	if len(points) < 2 {
		return 0
	}
	intervals := make([]int64, len(points)-1)
	for i := 1; i < len(points); i++ {
		intervals[i-1] = points[i].Timestamp - points[i-1].Timestamp
	}
	sort.Slice(intervals, func(i, j int) bool { return intervals[i] < intervals[j] })
	return intervals[len(intervals)/2]
}

// medianTimestampInterval computes the median gap between consecutive
// timestamps. It is the timestamp-array equivalent of medianPointInterval for
// detectors that keep a compact timestamp ring instead of retaining Points.
func medianTimestampInterval(timestamps []int64) int64 {
	if len(timestamps) < 2 {
		return 0
	}
	intervals := make([]int64, len(timestamps)-1)
	for i := 1; i < len(timestamps); i++ {
		intervals[i-1] = timestamps[i] - timestamps[i-1]
	}
	sort.Slice(intervals, func(i, j int) bool { return intervals[i] < intervals[j] })
	return intervals[len(intervals)/2]
}

// rankBiserialCorrelation computes the rank-biserial correlation from a Mann-Whitney U statistic.
// Used by ScanMW and ScanWelch for effect size verification.
func rankBiserialCorrelation(u float64, n1, n2 int) float64 {
	fn1 := float64(n1)
	fn2 := float64(n2)
	product := fn1 * fn2
	if product == 0 {
		return 0
	}
	return 1 - 2*u/product
}

// normalCDFUpper computes P(Z > z) for z >= 0 using the Abramowitz & Stegun approximation.
// Used by ScanMW and ScanWelch for p-value computation.
func normalCDFUpper(z float64) float64 {
	if z < 0 {
		return 1 - normalCDFUpper(-z)
	}
	// Rational approximation (Abramowitz & Stegun 26.2.17)
	const (
		p  = 0.2316419
		b1 = 0.319381530
		b2 = -0.356563782
		b3 = 1.781477937
		b4 = -1.821255978
		b5 = 1.330274429
	)
	t := 1.0 / (1.0 + p*z)
	t2 := t * t
	t3 := t2 * t
	t4 := t3 * t
	t5 := t4 * t
	phi := math.Exp(-z*z/2) / math.Sqrt(2*math.Pi)
	return phi * (b1*t + b2*t2 + b3*t3 + b4*t4 + b5*t5)
}

// localizeChangepointCUSUM refines a detected split index in [minPre, len(values)-minPost]
// via capped CUSUM around preMedian + dir*departureThresh. Used by ScanMW and ScanWelch.
func localizeChangepointCUSUM(values []float64, minPre, minPost int, preMedian, postMedian, departureThresh float64) int {
	if departureThresh <= 0 {
		return minPre
	}
	dir := 1.0
	if postMedian < preMedian {
		dir = -1.0
	}
	tau := preMedian + dir*departureThresh
	maxK := len(values) - minPost
	if minPre < 1 {
		minPre = 1
	}
	if maxK <= minPre {
		return minPre
	}

	score := func(v float64) float64 {
		d := (v - tau) * dir
		if d > departureThresh {
			return departureThresh
		}
		if d < -departureThresh {
			return -departureThresh
		}
		return d
	}

	var prefix float64
	for i := 0; i < minPre; i++ {
		prefix += score(values[i])
	}
	bestSum := prefix
	bestIdx := minPre
	for k := minPre + 1; k <= maxK; k++ {
		prefix += score(values[k-1])
		if prefix <= bestSum {
			bestSum = prefix
			bestIdx = k
		}
	}
	return bestIdx
}
