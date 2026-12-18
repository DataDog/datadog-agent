// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package intake

import (
	"bufio"
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"

	"github.com/DataDog/datadog-agent/comp/dogstatsd/http/impl/internal/stream"
	pb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/dogstatsdhttp"
)

// clientPayload has a count and a gauge with low cardinality, then a count and
// a sketch with high cardinality and different tagsets.
func clientPayload() *pb.MetricData {
	return &pb.MetricData{
		DictNameStr:        []byte("\x03foo\x03bar"),
		DictTagStr:         []byte("\x01a\x01b"),
		DictTagsets:        []int64{1, 1, 2, 1, 1},
		DictResourceStr:    []byte("\x04host\x01h"),
		DictResourceLen:    []int64{1},
		DictResourceType:   []int64{1},
		DictResourceName:   []int64{2},
		DictSourceTypeName: []byte("\x03src"),
		DictOriginInfo:     []int32{10, 11, 12},

		Types:              []uint64{0x2011, 0x2038, 0x4001, 0x4014},
		NameRefs:           []int64{1, 1, -1, 0},
		TagsetRefs:         []int64{1, 0, 0, 1},
		ResourcesRefs:      []int64{1, -1, 0, 0},
		SourceTypeNameRefs: []int64{0, 1, -1, 0},
		OriginInfoRefs:     []int64{1, 0, -1, 0},
		ValsSint64:         []int64{5, 10, 1, 6, 3},
		ValsFloat64:        []float64{1.5},
		ValsUint64:         []uint64{250},
		SketchNumBins:      []uint64{2},
		SketchBinKeys:      []int32{5, 2},
		SketchBinCnts:      []uint32{1, 2},
	}
}

// read returns a reader over md, followed by the encoded extra columns.
func read(t *testing.T, md *pb.MetricData, extra []byte) *stream.Reader {
	t.Helper()
	b, err := md.MarshalVT()
	require.NoError(t, err)
	b = append(b, extra...)
	frame := protowire.AppendBytes(protowire.AppendTag(nil, 3, protowire.BytesType), b)
	var r stream.Reader
	require.NoError(t, r.ReadPayload(bufio.NewReader(bytes.NewReader(frame)), len(frame)))
	return &r
}

// sketchBins returns the bin regions of the first sketch of md.
func sketchBins(t *testing.T, md *pb.MetricData) (keys, cnts stream.Region) {
	t.Helper()
	r := read(t, md, nil)
	for r.NextMetric() {
		if r.Type() == pb.MetricType_Sketch {
			require.True(t, r.NextPoint())
			return r.SketchBins()
		}
	}
	require.NoError(t, r.Err())
	require.FailNow(t, "no sketch")
	return
}

func TestDecode(t *testing.T) {
	r := read(t, clientPayload(), nil)
	var p payload
	require.NoError(t, p.decode(r))

	require.Equal(t, []entryHeader{
		{nameRef: 1, resourcesRef: 1, value: 0},
		{nameRef: 2, value: 1},
		{nameRef: 1, value: 2},
		{nameRef: 1, value: 3},
	}, p.headers)
	require.Equal(t, []entryValue{
		{metricType: pb.MetricType_Count, card: cardLow, tagsetRef: 1, originInfoRef: 1, value: 5},
		{metricType: pb.MetricType_MergeableGauge, card: cardLow, tagsetRef: 1, originInfoRef: 1, value: 1.5, offset: 250},
		{metricType: pb.MetricType_Count, card: cardHigh, tagsetRef: 1},
		{metricType: pb.MetricType_Sketch, card: cardHigh, tagsetRef: 2, sketch: 0},
	}, p.values)

	keys, cnts := sketchBins(t, clientPayload())
	require.Equal(t, []sketchValue{{sum: 10, min: 1, max: 6, cnt: 3, numBins: 2, keys: keys, cnts: cnts}}, p.sketches)
	require.Equal(t, []string{"a", "b"}, r.DictTagsetTags(p.values[3].tagsetRef))
}

func TestDecodeErrors(t *testing.T) {
	cases := map[string]struct {
		edit  func(md *pb.MetricData)
		extra []byte
		err   string
	}{
		"intervals": {
			edit: func(md *pb.MetricData) { md.Intervals = []uint64{10, 10, 10, 10} },
			err:  "unexpected column intervals",
		},
		"numPoints": {
			edit: func(md *pb.MetricData) { md.NumPoints = []uint64{1, 1, 1, 1} },
			err:  "unexpected column numPoints",
		},
		"timestamps": {
			edit: func(md *pb.MetricData) { md.Timestamps = []int64{1, 0, 0, 0} },
			err:  "unexpected column timestamps",
		},
		"tagger tagsets": {
			extra: protowire.AppendBytes(protowire.AppendTag(nil, 101, protowire.BytesType), []byte{0, 0, 0, 0}),
			err:   "unexpected column containerTagsetRefs",
		},
		"gauge": {
			edit: func(md *pb.MetricData) { md.Types[0] = 0x2013 },
			err:  "metric type Gauge is not accepted",
		},
		"rate": {
			edit: func(md *pb.MetricData) { md.Types[0] = 0x2012 },
			err:  "metric type Rate is not accepted",
		},
		"gauge offset at the window end": {
			edit: func(md *pb.MetricData) { md.ValsUint64[0] = 10000 },
			err:  "gauge offset 10000 ms exceeds the window duration",
		},
		"truncated values": {
			edit: func(md *pb.MetricData) { md.ValsSint64 = md.ValsSint64[:2] },
			err:  "truncated valsSint64",
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			md := clientPayload()
			if c.edit != nil {
				c.edit(md)
			}
			var p payload
			err := p.decode(read(t, md, c.extra))
			require.ErrorIs(t, err, stream.ErrMalformed)
			require.ErrorContains(t, err, c.err)
		})
	}
}

func TestIngest(t *testing.T) {
	origin := fakeOrigin{pb.TagCardinality_Low: {"o"}, pb.TagCardinality_High: {"o", "p"}}
	var p payload
	require.NoError(t, p.ingest(read(t, clientPayload(), nil), origin.get))

	var tags [][]string
	for _, h := range p.headers {
		tags = append(tags, tagsOf(p.tags, p.tagsets.combinedTags(int(h.tagset))))
	}
	// the gauge has no resources, so it precedes the count with the same tags
	require.Equal(t, []uint32{1, 0, 2, 3}, values(p.headers))
	require.Equal(t, [][]string{{"a", "o"}, {"a", "o"}, {"a", "o", "p"}, {"a", "b", "o", "p"}}, tags)

	md := clientPayload()
	md.Intervals = []uint64{10, 10, 10, 10}
	require.ErrorIs(t, p.ingest(read(t, md, nil), origin.get), stream.ErrMalformed)
}
