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

// entryHeader is the part of an entry, a metric of a client payload, that
// sorting compares and moves; entryValue holds the rest. Refs index the
// dictionaries of the reader the payload was decoded from.
type entryHeader struct {
	nameRef      uint32
	resourcesRef uint32
	tagset       uint32 // combined tagset, index in payload.tagsets.combined
	value        uint32 // index in payload.values
}

// entryValue is the part of an entry that sorting does not compare.
type entryValue struct {
	value         float64 // value of a count or mergeable gauge
	tagsetRef     uint32  // client tagset
	originInfoRef uint32
	sketch        uint32 // index in payload.sketches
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

// payload holds every metric of a client payload, as a header and a value.
// Sorting moves only the headers. Sketches are kept apart from the values, as
// they are a minority of them.
//
// The zero value is ready to use, and decode reuses the memory of a payload.
type payload struct {
	headers  []entryHeader
	values   []entryValue
	sketches []sketchValue
	tags     rankedTags
	tagsets  tagsetDict
}

// ingest reads a client payload from r, performs initial processing
// and prepares it to be consumed by the aggregator.
func (p *payload) ingest(r *stream.Reader, originTags OriginTags) error {
	if err := p.decode(r); err != nil {
		return err
	}
	p.buildTagsets(r, originTags)
	p.sort(r)
	return nil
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
		h := entryHeader{
			nameRef:      r.NameRef(),
			resourcesRef: r.ResourcesRef(),
			value:        uint32(len(p.values)),
		}
		v := entryValue{
			tagsetRef:     r.ClientTagsRef(),
			originInfoRef: r.OriginInfoRef(),
			metricType:    r.Type(),
			card:          cardFromPB(r.Cardinality()),
		}
		switch v.metricType {
		case pb.MetricType_Count, pb.MetricType_MergeableGauge, pb.MetricType_Sketch:
		default:
			return malformed("metric type %v is not accepted", v.metricType)
		}
		// without numPoints, every metric has one point
		if !r.NextPoint() {
			return r.Err()
		}

		switch v.metricType {
		case pb.MetricType_Count:
			v.value = r.Value()
		case pb.MetricType_MergeableGauge:
			v.value = r.Value()
			v.offset = r.GaugeOffset()
			if uint64(v.offset) >= windowDuration*1000 {
				return malformed("gauge offset %d ms exceeds the window duration", v.offset)
			}
		case pb.MetricType_Sketch:
			var s sketchValue
			s.sum, s.min, s.max, s.cnt = r.SketchSummary()
			s.numBins = r.SketchNumBins()
			s.keys, s.cnts = r.SketchBins()
			v.sketch = uint32(len(p.sketches))
			p.sketches = append(p.sketches, s)
		}
		p.headers = append(p.headers, h)
		p.values = append(p.values, v)
	}
	return r.Err()
}

func malformed(format string, args ...any) error {
	return fmt.Errorf("%w: %s", stream.ErrMalformed, fmt.Sprintf(format, args...))
}

func (p *payload) buildTagsets(r *stream.Reader, originTags OriginTags) {
	var remap tagRemap
	p.tags, remap = rankTags(r.DictTags(), originTags)
	p.tagsets = buildTagsetDict(r.DictTagsets(), &remap, p.headers, p.values)
}

func (p *payload) sort(r *stream.Reader) {
	sortEntries(p.headers, p.tagsets.order, resourceOrder(r.DictResourceSets()), nameOrder(r.DictNames()))
}
