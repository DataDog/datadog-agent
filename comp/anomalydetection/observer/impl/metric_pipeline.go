// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package observerimpl

import (
	"errors"
	"fmt"
	"maps"
	"time"

	observer "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/def"
	"github.com/DataDog/datadog-agent/pkg/metrics"
)

// pipelineDetector is a detector owned by one committed-kind registration.
type pipelineDetector interface {
	observer.Detector
	observer.SeriesRemover
	Reset()
}

// pipelineRegistration binds one detector instance to a fixed committed kind
// with a type-to-aggregation policy shared by classification and detection.
type pipelineRegistration struct {
	kind               observer.MetricKind
	metricAggregations map[metrics.MetricType]observer.Aggregate
	detector           pipelineDetector
	timing             detectorTiming
}

// metricPipelineSeriesState tracks matching progress without owning storage.
type metricPipelineSeriesState struct {
	lastMatchedTime int64
	reactivated     bool
	outputAfter     int64
	kindMatchFrom   int64 // Zero means no pending request.
}

// MetricPipeline routes gauges and increment counts by input type and committed kind.
type MetricPipeline struct {
	name          string
	registrations []pipelineRegistration
	byKind        map[observer.MetricKind]int
	matcher       observer.MetricKindMatcher
	window        observer.DetectorPointWindow
	series        map[observer.SeriesRef]*metricPipelineSeriesState
	cachedRefs    []observer.SeriesRef
	cachedGen     uint64
	scratch       []observer.Point
	anomalyCutoff bool

	kindTransitions metricKindTransitionCounts
}

func newMetricPipeline(
	registrations []pipelineRegistration,
	matcher observer.MetricKindMatcher,
) (*MetricPipeline, error) {
	if matcher == nil {
		return nil, errors.New("metric pipeline requires a matcher")
	}
	p := &MetricPipeline{
		name:          "metric_pipeline",
		registrations: make([]pipelineRegistration, 0, len(registrations)),
		byKind:        make(map[observer.MetricKind]int, len(registrations)),
		matcher:       matcher,
		window:        matcher.Window(),
		series:        make(map[observer.SeriesRef]*metricPipelineSeriesState),
		anomalyCutoff: true,
	}
	for _, registration := range registrations {
		if registration.detector == nil {
			return nil, fmt.Errorf("metric pipeline kind %s has no detector", registration.kind)
		}
		if _, exists := p.byKind[registration.kind]; exists {
			return nil, fmt.Errorf("metric pipeline has duplicate kind %s", registration.kind)
		}
		registration.metricAggregations = maps.Clone(registration.metricAggregations)
		p.registrations = append(p.registrations, registration)
		p.byKind[registration.kind] = len(p.registrations) - 1
		if p.name == "metric_pipeline" {
			p.name = registration.detector.Name()
		}
		pipelineExpandWindow(&p.window, registration.detector)
	}
	return p, nil
}

// newDefaultMetricPipeline builds the kind-routed metric composition.
// stableCfg and linearCfg may be nil to select their defaults (stable enabled,
// linear disabled).
func newDefaultMetricPipeline(stableCfg *StablePipelineConfig, linearCfg *LinearPipelineConfig, kindMatcherCfg *observer.MetricKindMatcherConfig, anomalyCutoff bool) (*MetricPipeline, error) {
	stableConfig := DefaultStablePipelineConfig()
	if stableCfg != nil {
		stableConfig = *stableCfg
	}
	detector, err := newStableDetector(stableConfig)
	if err != nil {
		return nil, fmt.Errorf("select stable detector: %w", err)
	}
	stable, err := newStablePipeline(detector, stableConfig)
	if err != nil {
		return nil, fmt.Errorf("build stable pipeline: %w", err)
	}
	linearConfig := DefaultLinearPipelineConfig()
	if linearCfg != nil {
		linearConfig = *linearCfg
	}
	if err := validateLinearPipelineConfig(linearConfig); err != nil {
		return nil, fmt.Errorf("validate linear pipeline: %w", err)
	}
	metricAggregations := map[metrics.MetricType]observer.Aggregate{
		metrics.GaugeType:          observer.AggregateAverage,
		metrics.RateType:           observer.AggregateAverage,
		metrics.CountType:          observer.AggregateSum,
		metrics.CounterType:        observer.AggregateSum,
		metrics.MonotonicCountType: observer.AggregateSum,
	}
	registrations := []pipelineRegistration{
		{
			kind:               observer.STABLE,
			detector:           stable,
			metricAggregations: metricAggregations,
		},
	}
	if linearConfig.Enabled {
		linearDetector, err := newLinearDetector(linearConfig)
		if err != nil {
			return nil, fmt.Errorf("select linear detector: %w", err)
		}
		linear, err := newLinearPipeline(linearDetector, linearConfig)
		if err != nil {
			return nil, fmt.Errorf("build linear pipeline: %w", err)
		}
		registrations = append(registrations, pipelineRegistration{
			kind:               observer.LINEAR,
			detector:           linear,
			metricAggregations: metricAggregations,
		})
	}
	matcherConfig := DefaultMetricKindMatcherConfig()
	if kindMatcherCfg != nil {
		matcherConfig = *kindMatcherCfg
	}
	p, err := newMetricPipeline(registrations, NewMetricKindMatcher(matcherConfig))
	if err != nil {
		return nil, err
	}
	p.anomalyCutoff = anomalyCutoff
	return p, nil
}

func pipelineExpandWindow(window *observer.DetectorPointWindow, detector observer.Detector) {
	requirement, ok := detector.(observer.DetectorPointWindowRequirement)
	if !ok {
		return
	}
	points := requirement.DetectorPointWindow()
	// MinPoints is the earliest meaningful warmup across kinds, so take the
	// minimum. MaxPoints is the largest history requirement, so take the max.
	if window.MinPoints == 0 || (points.MinPoints > 0 && points.MinPoints < window.MinPoints) {
		window.MinPoints = points.MinPoints
	}
	if points.MaxPoints > window.MaxPoints {
		window.MaxPoints = points.MaxPoints
	}
}

// Name preserves the first route's identity for workflow diagnostics and selection.
// Each routed anomaly carries its own detector name.
func (p *MetricPipeline) Name() string { return p.name }

// Ready reports workflow readiness when any routed detector is ready.
// Baseline qualification uses each route's readiness independently.
func (p *MetricPipeline) Ready() bool {
	for i := range p.registrations {
		if p.registrations[i].detector.Ready() {
			return true
		}
	}
	return false
}

// DetectorPointWindow reports the broadest detector history requirement. The
// matcher keeps its own bounded classification window.
func (p *MetricPipeline) DetectorPointWindow() observer.DetectorPointWindow { return p.window }

// Detect runs each detector under its constructor-bound kind and aggregation policy.
func (p *MetricPipeline) Detect(
	storage observer.StorageReader,
	dataTime int64,
	filter observer.DetectionFilter,
) observer.DetectionResult {
	var result observer.DetectionResult
	for i := range p.registrations {
		detectorFilter, ok := pipelineDetectionFilter(&p.registrations[i], filter)
		if !ok {
			continue
		}
		registration := &p.registrations[i]
		start := time.Now()
		detected := registration.detector.Detect(storage, dataTime, detectorFilter)
		registration.timing.record(time.Since(start))
		for _, anomaly := range detected.Anomalies {
			anomaly.DetectorName = registration.detector.Name()
			anomaly.MetricKind = registration.kind
			if anomaly.SourceRef == nil {
				result.Anomalies = append(result.Anomalies, anomaly)
				continue
			}
			state := p.series[anomaly.SourceRef.Ref]
			if p.anomalyCutoff && state != nil && state.reactivated && anomaly.Timestamp <= state.outputAfter {
				continue
			}
			if state == nil {
				state = &metricPipelineSeriesState{}
				p.series[anomaly.SourceRef.Ref] = state
			}
			state.kindMatchFrom = max(state.kindMatchFrom, anomaly.Timestamp)
			result.Anomalies = append(result.Anomalies, anomaly)
		}
	}
	return result
}

// advanceKinds evaluates matching after detection. It is the only pipeline
// phase allowed to update committed kinds.
func (p *MetricPipeline) advanceKinds(storage *timeSeriesStorage, dataTime int64, excludeNamespaces ...string) {
	generation := storage.SeriesGeneration()
	if p.cachedRefs == nil || generation != p.cachedGen {
		filter := observer.WorkloadSeriesFilter()
		if len(excludeNamespaces) > 0 {
			filter.ExcludeNamespaces = append(filter.ExcludeNamespaces, excludeNamespaces...)
		}
		refs := listSeriesRefs(storage, filter, p.cachedRefs)
		p.cachedRefs = refs[:0]
		for _, ref := range refs {
			_, metricType, exists := storage.SeriesKindAndType(ref)
			if _, supported := p.matchingAggregate(metricType); exists && supported {
				p.cachedRefs = append(p.cachedRefs, ref)
			}
		}
		p.cachedGen = generation
	}

	statuses := bulkSeriesStatus(storage, p.cachedRefs, dataTime)
	matcherWindow := p.matcher.Window()
	for i, ref := range p.cachedRefs {
		current, metricType, exists := storage.SeriesKindAndType(ref)
		aggregate, supported := p.matchingAggregate(metricType)
		if !exists || !supported {
			continue
		}
		_, hasDetector := p.registrationFor(current, metricType)
		state := p.series[ref]
		var transition observer.KindTransition
		if current != observer.UNSET && hasDetector {
			if state == nil || state.kindMatchFrom == 0 {
				continue
			}
			var expired bool
			p.scratch, expired = storage.snapshotFirstPointsFrom(
				ref, state.kindMatchFrom, dataTime, matcherWindow.MinPoints,
				aggregate, p.scratch,
			)
			if expired {
				state.kindMatchFrom = 0
				continue
			}
			if len(p.scratch) < matcherWindow.MinPoints {
				continue
			}
			next := p.matcher.Classify(p.scratch)
			state.kindMatchFrom = 0
			if next == current {
				continue
			}
			transition = observer.KindTransition{Ref: ref, From: current, To: next}
		} else {
			if statuses[i].pointCount < matcherWindow.MinPoints {
				continue
			}
			_, p.scratch = collectLastPoints(
				storage, ref, dataTime, matcherWindow.MaxPoints,
				aggregate, p.scratch,
			)
			if len(p.scratch) < matcherWindow.MinPoints {
				continue
			}
			lastPointTime := p.scratch[len(p.scratch)-1].Timestamp
			if state != nil && lastPointTime <= state.lastMatchedTime {
				continue
			}
			if state == nil {
				state = &metricPipelineSeriesState{}
				p.series[ref] = state
			}
			state.lastMatchedTime = lastPointTime
			state.kindMatchFrom = 0
			var changed bool
			transition, changed = p.matcher.Observe(ref, current, p.scratch, dataTime)
			if !changed {
				continue
			}
		}
		if previous, exists := p.registrationFor(transition.From, metricType); exists {
			p.registrations[previous].detector.RemoveSeries([]observer.SeriesRef{ref})
		}
		if p.anomalyCutoff {
			if _, supported := p.registrationFor(transition.To, metricType); supported && transition.From != observer.UNSET {
				state.reactivated = true
				state.outputAfter = dataTime
			}
		}
		storage.SetSeriesKind(ref, transition.To)
		p.recordKindTransition(transition.From, transition.To)
	}
}

// Gauges retain classification even without detector registrations. Counter
// classification is enabled by a registration for that input type.
func (p *MetricPipeline) matchingAggregate(metricType metrics.MetricType) (observer.Aggregate, bool) {
	for _, registration := range p.registrations {
		if aggregate, ok := registration.metricAggregations[metricType]; ok {
			return aggregate, true
		}
	}
	if metricType == metrics.GaugeType {
		return observer.AggregateAverage, true
	}
	return 0, false
}

func (p *MetricPipeline) supportedMetricTypes() metricTypeFilter {
	// Gauges always retain classification in matchingAggregate even when unconfigured.
	gaugeBit, _ := metricTypeBit(metrics.GaugeType)
	mask := metricTypeFilter(gaugeBit)
	for _, registration := range p.registrations {
		if len(registration.metricAggregations) == 0 {
			// An empty policy accepts every metric type.
			return 0
		}
		for metricType := range registration.metricAggregations {
			bit, ok := metricTypeBit(metricType)
			if !ok {
				return 0
			}
			mask |= metricTypeFilter(bit)
		}
	}
	return mask
}

func (p *MetricPipeline) registrationFor(kind observer.MetricKind, metricType metrics.MetricType) (int, bool) {
	index, exists := p.byKind[kind]
	if !exists {
		return 0, false
	}
	policy := p.registrations[index].metricAggregations
	_, supported := policy[metricType]
	return index, len(policy) == 0 || supported
}

func pipelineDetectionFilter(registration *pipelineRegistration, filter observer.DetectionFilter) (observer.DetectionFilter, bool) {
	if filter.MetricKind != nil && *filter.MetricKind != registration.kind {
		return observer.DetectionFilter{}, false
	}
	policy := registration.metricAggregations
	if len(filter.MetricAggregations) > 0 {
		if len(policy) == 0 {
			policy = filter.MetricAggregations
		} else {
			policy = make(map[metrics.MetricType]observer.Aggregate)
			for metricType, aggregate := range registration.metricAggregations {
				if requested, ok := filter.MetricAggregations[metricType]; ok && requested == aggregate {
					policy[metricType] = aggregate
				}
			}
			if len(policy) == 0 {
				return observer.DetectionFilter{}, false
			}
		}
	}
	if len(policy) > 0 {
		matched := false
		for metricType, aggregate := range policy {
			if filter.MetricType != nil && *filter.MetricType != metricType {
				continue
			}
			if len(filter.Aggregations) == 0 {
				matched = true
			}
			for _, requested := range filter.Aggregations {
				matched = matched || requested == aggregate
			}
		}
		if !matched {
			return observer.DetectionFilter{}, false
		}
	}
	kind := registration.kind
	return observer.DetectionFilter{
		ExcludeNamespaces: filter.ExcludeNamespaces,
		MetricKind:        &kind, MetricType: filter.MetricType,
		Aggregations: filter.Aggregations, MetricAggregations: policy,
	}, true
}

// RemoveSeries drops routed detector and matcher state for evicted series.
func (p *MetricPipeline) RemoveSeries(refs []observer.SeriesRef) {
	if len(refs) == 0 {
		return
	}
	p.matcher.RemoveSeries(refs)
	for i := range p.registrations {
		p.registrations[i].detector.RemoveSeries(refs)
	}
	for _, ref := range refs {
		delete(p.series, ref)
	}
	p.cachedRefs = nil
	p.cachedGen = 0
}

// Reset clears routed detector and matcher state. Committed kinds are owned by
// storage and reset by the caller.
func (p *MetricPipeline) Reset() {
	p.matcher.Reset()
	p.kindTransitions = metricKindTransitionCounts{}
	for i := range p.registrations {
		p.registrations[i].detector.Reset()
		p.registrations[i].timing = detectorTiming{}
	}
	clear(p.series)
	p.cachedRefs = nil
	p.cachedGen = 0
	p.scratch = p.scratch[:0]
}

const metricKindCount = 4

type metricKindTransitionCounts [metricKindCount][metricKindCount]uint64

func (p *MetricPipeline) recordKindTransition(from, to observer.MetricKind) {
	if from < metricKindCount && to < metricKindCount && from != to {
		p.kindTransitions[from][to]++
	}
}

func (p *MetricPipeline) drainKindTransitionCounts() metricKindTransitionCounts {
	counts := p.kindTransitions
	p.kindTransitions = metricKindTransitionCounts{}
	return counts
}
