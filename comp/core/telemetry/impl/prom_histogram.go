// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build !serverless

package telemetryimpl

import (
	telemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	"github.com/prometheus/client_golang/prometheus"
)

// Prometheus implements histograms using Prometheus.
type promHistogram struct {
	roleMetric[*prometheus.HistogramVec]
}

// Observe samples the value for the given tags.
func (h *promHistogram) Observe(value float64, tagsValue ...string) {
	h.current().WithLabelValues(tagsValue...).Observe(value)
}

// Delete deletes the value for the Histogram with the given tags.
func (h *promHistogram) Delete(tagsValue ...string) {
	h.follower.DeleteLabelValues(tagsValue...)
	if h.leader != nil {
		h.leader.DeleteLabelValues(tagsValue...)
	}
}

// WithValues returns SimpleHistogram for this metric with the given tag values.
func (h *promHistogram) WithValues(tagsValue ...string) telemetry.SimpleHistogram {
	// Prometheus does not directly expose the underlying histogram so we have to cast it.
	s := &simplePromHistogram{roleMetric[prometheus.Histogram]{follower: h.follower.WithLabelValues(tagsValue...).(prometheus.Histogram), isLeader: h.isLeader}}
	if h.leader != nil {
		s.leader = h.leader.WithLabelValues(tagsValue...).(prometheus.Histogram)
	}
	return s
}

// WithTags returns SimpleHistogram for this metric with the given tag values.
func (h *promHistogram) WithTags(tags map[string]string) telemetry.SimpleHistogram {
	// Prometheus does not directly expose the underlying histogram so we have to cast it.
	s := &simplePromHistogram{roleMetric[prometheus.Histogram]{follower: h.follower.With(tags).(prometheus.Histogram), isLeader: h.isLeader}}
	if h.leader != nil {
		s.leader = h.leader.With(tags).(prometheus.Histogram)
	}
	return s
}
