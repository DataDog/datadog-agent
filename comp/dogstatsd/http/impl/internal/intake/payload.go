// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package intake decodes client payloads of the DogStatsD HTTP aggregation
// endpoint.
package intake

import (
	"fmt"

	"github.com/DataDog/datadog-agent/comp/dogstatsd/http/impl/internal/stream"
	pb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/dogstatsdhttp"
)

// windowDuration is the duration of the aggregation window of a client
// payload, in seconds.
const windowDuration = 10

// OriginTags returns the tagger tags of the origin of a request, for a tag
// cardinality: none for None, and those of the default cardinality for Unset.
type OriginTags func(card pb.TagCardinality) []string

// entry is a metric of a client payload. Refs index the dictionaries of the
// reader the payload was decoded from.
type entry struct {
	value         float64 // value of a count or mergeable gauge
	nameRef       uint32
	tagsetRef     uint32 // client tagset
	resourcesRef  uint32
	originInfoRef uint32
	sketch        uint32 // index in payload.sketches.
	offset        uint16 // offset of a mergeable gauge
	metricType    pb.MetricType
	card          cardinality
}

// sketchValue is the value of a sketch entry. Its bins are encoded in the
// regions of the reader the payload was decoded from.
type sketchValue struct {
	sum, min, max float64
	cnt           int64
	numBins       int
	keys, cnts    stream.Region
}

// payload holds every metric of a client payload. Sketches are kept apart from
// the entries, as they are a minority of them.
//
// The zero value is ready to use, and decode reuses the memory of a payload.
type payload struct {
	entries  []entry
	sketches []sketchValue
	tags     rankedTags
}

func (p *payload) decode(r *stream.Reader) error {
	// Every entry has one point, for the window of the payload. The tagger
	// tagset column belongs to the spool format.
	for _, c := range []stream.Column{stream.ColIntervals, stream.ColNumPoints, stream.ColTimestamps, stream.ColContainerTagsetRefs} {
		if r.HasColumn(c) {
			return malformed("unexpected column %v", c)
		}
	}
	for r.NextMetric() {
		e := entry{
			nameRef:       r.NameRef(),
			tagsetRef:     r.ClientTagsRef(),
			resourcesRef:  r.ResourcesRef(),
			originInfoRef: r.OriginInfoRef(),
			metricType:    r.Type(),
			card:          cardFromPB(r.Cardinality()),
		}
		switch e.metricType {
		case pb.MetricType_Count, pb.MetricType_MergeableGauge, pb.MetricType_Sketch:
		default:
			return malformed("metric type %v is not accepted", e.metricType)
		}
		// without numPoints, every metric has one point
		if !r.NextPoint() {
			return r.Err()
		}

		switch e.metricType {
		case pb.MetricType_Count:
			e.value = r.Value()
		case pb.MetricType_MergeableGauge:
			e.value = r.Value()
			e.offset = r.GaugeOffset()
			if uint64(e.offset) >= windowDuration*1000 {
				return malformed("gauge offset %d ms exceeds the window duration", e.offset)
			}
		case pb.MetricType_Sketch:
			var s sketchValue
			s.sum, s.min, s.max, s.cnt = r.SketchSummary()
			s.numBins = r.SketchNumBins()
			s.keys, s.cnts = r.SketchBins()
			e.sketch = uint32(len(p.sketches))
			p.sketches = append(p.sketches, s)
		}
		p.entries = append(p.entries, e)
	}
	return r.Err()
}

func malformed(format string, args ...any) error {
	return fmt.Errorf("%w: %s", stream.ErrMalformed, fmt.Sprintf(format, args...))
}

func (p *payload) rankTags(r *stream.Reader, originTags OriginTags) {
	p.tags, _ = rankTags(r.DictTags(), originTags)
}
