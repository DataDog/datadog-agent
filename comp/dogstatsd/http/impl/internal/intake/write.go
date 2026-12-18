// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package intake

import (
	"bufio"
	"io"

	"github.com/DataDog/datadog-agent/comp/dogstatsd/http/impl/internal/stream"
	pb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/dogstatsdhttp"
)

// spoolChunkSize is the maximum size of the chunks of a spool file.
const spoolChunkSize = 1 << 20

// writeTo writes the entries of p to out in the spool format. r is the reader p
// was decoded from.
func (p *payload) writeTo(out io.Writer, r *stream.Reader) error {
	buf := bufio.NewWriter(out)
	w, err := stream.NewWriter(buf, spoolChunkSize, uint32(len(p.tagsets.tagsets)-1))
	if err != nil {
		return err
	}
	if err := p.write(r, w); err != nil {
		return err
	}
	return buf.Flush()
}

// write writes the entries of p to w in the order of its headers, with the
// tags of their client and origin tagsets. r is the reader p was decoded from.
func (p *payload) write(r *stream.Reader, w *stream.Writer) error {
	var m stream.Metric
	var keys []int32
	var cnts []uint32
	for _, h := range p.headers {
		v := &p.values[h.value]
		c := p.tagsets.combined[h.tagset]
		m.Name = r.DictName(h.nameRef)
		m.ClientTags = p.tags.appendTagsOf(m.ClientTags[:0], p.tagsets.tagsets[c.client])
		m.TaggerTags = p.tags.appendTagsOf(m.TaggerTags[:0], p.tagsets.tagsets[c.origin])
		m.ClientTagset, m.TaggerTagset = c.client, c.origin
		m.Resources = r.DictResources(h.resourcesRef)
		m.Origin = r.DictOriginInfo(v.originInfoRef)
		var err error
		switch v.metricType {
		case pb.MetricType_Count:
			err = w.Count(&m, v.value)
		case pb.MetricType_MergeableGauge:
			err = w.MergeableGauge(&m, v.value, v.offset)
		case pb.MetricType_Sketch:
			s := &p.sketches[v.sketch]
			keys, cnts, err = r.SketchColsAt(s.keys, s.cnts, s.numBins, keys[:0], cnts[:0])
			if err == nil {
				err = w.Sketch(&m, s.sum, s.min, s.max, s.cnt, keys, cnts)
			}
		}
		if err != nil {
			return err
		}
	}
	return w.Flush()
}
