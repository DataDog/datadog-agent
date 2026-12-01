// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package observerimpl

import (
	observer "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/def"
	"github.com/DataDog/datadog-agent/pkg/metrics"
)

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

func counterMetricType(metricType metrics.MetricType) bool {
	switch metricType {
	case metrics.CountType, metrics.CounterType, metrics.MonotonicCountType:
		return true
	default:
		return false
	}
}

// metricPipelineAggregate selects the representation shared by classification
// and detection. Count means submissions in storage; Sum means event increments.
func metricPipelineAggregate(metricType metrics.MetricType) (observer.Aggregate, bool) {
	if metricType == metrics.GaugeType {
		return observer.AggregateAverage, true
	}
	return observer.AggregateSum, counterMetricType(metricType)
}

func usesMetricPipeline(detectors []detectorRegistration) bool {
	for _, registration := range detectors {
		if _, ok := registration.detector.(*MetricPipeline); ok {
			return true
		}
	}
	return false
}
