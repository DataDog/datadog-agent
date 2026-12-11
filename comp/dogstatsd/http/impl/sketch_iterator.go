// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package httpimpl

import (
	"fmt"

	"github.com/DataDog/datadog-agent/comp/dogstatsd/http/impl/internal/stream"
	"github.com/DataDog/datadog-agent/pkg/metrics"
	"github.com/DataDog/datadog-agent/pkg/metrics/metricname"
	pb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/dogstatsdhttp"
)

// sketchData holds one sketch point's summary and the range of its bins in
// the series' k and n.
type sketchData struct {
	ts                 int64
	lo, hi             int
	cnt                int64
	min, max, sum, avg float64
}

type dogstatsdSketchSeries struct {
	metrics.DistributionMetadata
	Points []sketchData
	k      []int32
	n      []uint32
}

// GetName returns the metric name.
func (s *dogstatsdSketchSeries) GetName() string {
	return s.Name
}

// WriteTo emits the buffered points to the writer's DDSketch flavor. May be
// called multiple times on the same value; iteration always starts over.
func (s *dogstatsdSketchSeries) WriteTo(w metrics.DistributionWriter) error {
	return w.WriteDDSketch(s.DistributionMetadata, len(s.Points), s)
}

// GetDDSketchPoint returns the buffered sketch point at index i.
func (s *dogstatsdSketchSeries) GetDDSketchPoint(i int) (ts, cnt int64, min, max, sum, avg float64, k []int32, n []uint32) {
	p := s.Points[i]
	return p.ts, p.cnt, p.min, p.max, p.sum, p.avg, s.k[p.lo:p.hi:p.hi], s.n[p.lo:p.hi:p.hi]
}

type sketchIterator struct {
	iteratorCommon
	buffer dogstatsdSketchSeries
}

func newSketchIterator(reader *stream.Reader, origin origin, hostname string, filterList metricname.Matcher) *sketchIterator {
	return &sketchIterator{
		iteratorCommon: iteratorCommon{
			reader:     reader,
			origin:     origin,
			hostname:   hostname,
			filterList: filterList,
		},
	}
}

// MoveNext reads one entire sketch metric record from the dogstatsd payload into the internal buffer.
func (it *sketchIterator) MoveNext() bool {
	if !it.nextUnfilteredMetric() {
		return false
	}

	if it.reader.Type() != pb.MetricType_Sketch {
		it.err = fmt.Errorf("unexpected metric type %s in a sketches payload", it.reader.Type())
		return false
	}

	b := &it.buffer
	b.Name = it.reader.Name()
	b.Tags = it.processTags()
	b.Source = metrics.MetricSourceDogstatsd
	b.Interval = int64(it.reader.Interval())

	b.Host = it.hostname
	for _, res := range it.reader.Resources() {
		if res.Type == "host" {
			b.Host = res.Name
			break
		}
	}

	b.Points = b.Points[:0]
	b.k, b.n = b.k[:0], b.n[:0]
	for it.reader.NextPoint() {
		sum, min, max, cnt := it.reader.SketchSummary()
		lo := len(b.k)
		var err error
		b.k, b.n, err = it.reader.SketchCols(b.k, b.n)
		if err != nil {
			it.err = err
			return false
		}
		avg := float64(0)
		if cnt > 0 {
			avg = sum / float64(cnt)
		}
		b.Points = append(b.Points,
			sketchData{
				ts:  it.reader.Timestamp(),
				lo:  lo,
				hi:  len(b.k),
				cnt: cnt,
				min: min,
				max: max,
				sum: sum,
				avg: avg,
			})
	}
	if it.err = it.reader.Err(); it.err != nil {
		return false
	}

	it.stats.metrics++
	it.stats.points += uint64(len(b.Points))

	return true
}

// Current returns the internal sketch series buffer, populated by MoveNext.
func (it *sketchIterator) Current() metrics.Distribution {
	return &it.buffer
}

// Count does nothing and returns zero.
func (it *sketchIterator) Count() uint64 {
	return 0
}

// WaitForValue returns true because all data is already in memory.
func (it *sketchIterator) WaitForValue() bool {
	return true
}
