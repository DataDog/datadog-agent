// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package cnm

import (
	"slices"
	"strings"
	"time"

	"go.opentelemetry.io/collector/pdata/pcommon"
)

// producerGap separates a producer's first export, which can arrive split across calls, from
// its later exports.
const producerGap = time.Second

// cumulativeTracker turns cumulative OTLP points into per-interval deltas, so the
// assembler works with or without a cumulativetodelta processor upstream.
type cumulativeTracker struct {
	startTime time.Time
	points    map[string]trackedPoint
	producers map[string]trackedProducer
}

type trackedPoint struct {
	start    pcommon.Timestamp
	value    float64
	lastSeen time.Time
}

type trackedProducer struct {
	firstSeen, lastSeen time.Time
}

func newCumulativeTracker(startTime time.Time) *cumulativeTracker {
	return &cumulativeTracker{
		startTime: startTime,
		points:    make(map[string]trackedPoint),
		producers: make(map[string]trackedProducer),
	}
}

// seenProducer records an export from a producer and reports whether its earlier exports were
// seen. Cumulative exports repeat every live series, so a series missing from them is newer.
func (t *cumulativeTracker) seenProducer(key string, now time.Time) bool {
	p, ok := t.producers[key]
	if !ok {
		p.firstSeen = now
	}
	p.lastSeen = now
	t.producers[key] = p
	return now.Sub(p.firstSeen) >= producerGap
}

// delta returns the increase since the previous point of the same series; a drop in value or a
// new start time is a counter reset. A series' first point counts in full when its producer's
// earlier exports were seen or it started after the tracker. Otherwise it can hold history from
// before then and only sets the baseline.
func (t *cumulativeTracker) delta(key string, start pcommon.Timestamp, value float64, now time.Time, seen bool) float64 {
	prev, ok := t.points[key]
	t.points[key] = trackedPoint{start: start, value: value, lastSeen: now}
	switch {
	case !ok && (seen || start.AsTime().After(t.startTime)):
		return value
	case !ok:
		return 0
	case start != prev.start || value < prev.value:
		return value
	default:
		return value - prev.value
	}
}

// prune forgets series and producers not seen since the cutoff.
func (t *cumulativeTracker) prune(cutoff time.Time) {
	for k, p := range t.points {
		if p.lastSeen.Before(cutoff) {
			delete(t.points, k)
		}
	}
	for k, p := range t.producers {
		if p.lastSeen.Before(cutoff) {
			delete(t.producers, k)
		}
	}
}

// producerKey identifies an exporter by instrumentation scope and resource: OBI's network and
// stats exporters share a resource.
func producerKey(scope pcommon.InstrumentationScope, resource pcommon.Map) string {
	var b strings.Builder
	b.WriteString(scope.Name())
	b.WriteByte('|')
	b.WriteString(scope.Version())
	writeAttrs(&b, resource)
	return b.String()
}

// seriesKey identifies a timeseries by producer, metric name, a suffix for multi-value points,
// and the data point attributes.
func seriesKey(producer, metric, suffix string, attrs pcommon.Map) string {
	var b strings.Builder
	b.WriteString(producer)
	b.WriteByte('|')
	b.WriteString(metric)
	b.WriteByte('|')
	b.WriteString(suffix)
	writeAttrs(&b, attrs)
	return b.String()
}

func writeAttrs(b *strings.Builder, m pcommon.Map) {
	keys := make([]string, 0, m.Len())
	for k := range m.All() {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		v, _ := m.Get(k)
		b.WriteByte('|')
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(v.AsString())
	}
}
