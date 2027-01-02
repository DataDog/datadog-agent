// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package stream

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"slices"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"

	pb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/dogstatsdhttp"
)

func dict(ss ...string) []byte {
	var b []byte
	for _, s := range ss {
		b = protowire.AppendString(b, s)
	}
	return b
}

func sints(vs ...int64) []byte {
	var b []byte
	for _, v := range vs {
		b = protowire.AppendVarint(b, protowire.EncodeZigZag(v))
	}
	return b
}

func appendColumn(b []byte, field protowire.Number, v []byte) []byte {
	b = protowire.AppendTag(b, field, protowire.BytesType)
	return protowire.AppendBytes(b, v)
}

// encode marshals md, followed by the tagger tagset refs column.
func encode(t testing.TB, md *pb.MetricData, ctags []int64) []byte {
	b, err := md.MarshalVT()
	require.NoError(t, err)
	if len(ctags) > 0 {
		b = appendColumn(b, 101, sints(ctags...))
	}
	return b
}

const (
	count  = pb.MetricType_Count
	gauge  = pb.MetricType_MergeableGauge
	sketch = pb.MetricType_Sketch
)

func types(ty pb.MetricType, vt pb.ValueType, card pb.TagCardinality) uint64 {
	return uint64(ty) | uint64(vt) | uint64(card)
}

func fullMetricData() *pb.MetricData {
	return &pb.MetricData{
		DictNameStr:      dict("a.count", "b.gauge", "c.sketch"),
		DictTagStr:       dict("env:prod", "service:x", "pod:1"),
		DictTagsets:      []int64{2, 1, 1, 1, 3},
		DictResourceStr:  dict("host", "h1", "h2"),
		DictResourceLen:  []int64{1, 1},
		DictResourceType: []int64{1, 1},
		DictResourceName: []int64{2, 3},
		Types: []uint64{
			types(count, pb.ValueType_Sint64, pb.TagCardinality_Low),
			types(gauge, pb.ValueType_Float64, pb.TagCardinality_Orch),
			types(sketch, pb.ValueType_Float64, pb.TagCardinality_High),
			types(count, pb.ValueType_Zero, pb.TagCardinality_Unset),
		},
		NameRefs:      []int64{1, 1, 1, -2},
		TagsetRefs:    []int64{1, 0, 1, -2},
		ResourcesRefs: []int64{1, -1, 2, -2},
		ValsSint64:    []int64{5, 3},
		ValsUint64:    []uint64{250},
		ValsFloat64:   []float64{1.5, 6.5, 1, 4.5},
		SketchNumBins: []uint64{2},
		SketchBinKeys: []int32{10, 5},
		SketchBinCnts: []uint32{1, 2},
	}
}

func fullTaggerTagRefs() []int64 {
	return []int64{2, -2, 0, 0}
}

// minimalMetricData has one count metric.
func minimalMetricData() *pb.MetricData {
	return &pb.MetricData{
		DictNameStr: dict("a"),
		Types:       []uint64{types(count, pb.ValueType_Sint64, pb.TagCardinality_Unset)},
		NameRefs:    []int64{1},
		ValsSint64:  []int64{1},
	}
}

// metric is a snapshot of the accessors of the current metric and its points.
// Empty slices are nil.
type metric struct {
	Type              pb.MetricType
	ValueType         pb.ValueType
	Cardinality       pb.TagCardinality
	NameRef           uint32
	Name              string
	ClientTagsRef     uint32
	ClientTags        []string
	TaggerTagsRef     uint32
	TaggerTags        []string
	ResourcesRef      uint32
	Resources         []Resource
	SourceTypeNameRef uint32
	SourceTypeName    string
	OriginInfoRef     uint32
	OriginInfo        OriginInfo
	Interval          uint64
	NumPoints         uint64
	Points            []point
}

type point struct {
	Ts            int64
	Value         float64
	Offset        uint16
	Sum, Min, Max float64
	Cnt           int64
	NumBins       int
	Keys          []int32
	Cnts          []uint32
	ColsErr       string
}

func nilIfEmpty[T any](s []T) []T {
	if len(s) == 0 {
		return nil
	}
	return s
}

// snapshot reads the current metric and its points.
func snapshot(r *Reader) metric {
	e := metric{
		Type:              r.Type(),
		ValueType:         r.ValueType(),
		Cardinality:       r.Cardinality(),
		NameRef:           r.NameRef(),
		Name:              r.Name(),
		ClientTagsRef:     r.ClientTagsRef(),
		ClientTags:        nilIfEmpty(slices.Clone(r.ClientTags())),
		TaggerTagsRef:     r.TaggerTagsRef(),
		TaggerTags:        nilIfEmpty(slices.Clone(r.TaggerTags())),
		ResourcesRef:      r.ResourcesRef(),
		Resources:         nilIfEmpty(r.Resources()),
		SourceTypeNameRef: r.SourceTypeNameRef(),
		SourceTypeName:    r.SourceTypeName(),
		OriginInfoRef:     r.OriginInfoRef(),
		OriginInfo:        r.OriginInfo(),
		Interval:          r.Interval(),
		NumPoints:         r.NumPoints(),
	}
	for r.NextPoint() {
		p := point{
			Ts:      r.Timestamp(),
			Value:   r.Value(),
			Offset:  r.GaugeOffset(),
			NumBins: r.SketchNumBins(),
		}
		p.Sum, p.Min, p.Max, p.Cnt = r.SketchSummary()
		var err error
		if p.Keys, p.Cnts, err = r.SketchCols(nil, nil); err != nil {
			p.ColsErr = err.Error()
		}
		e.Points = append(e.Points, p)
	}
	return e
}

// load points r at data, a serialized MetricData message.
// unlimited is the largest maxSize.
const unlimited = math.MaxInt

func load(r *Reader, data []byte) error {
	return r.ReadPayload(bufio.NewReader(bytes.NewReader(frame(data))), unlimited)
}

func readAll(t *testing.T, r *Reader) []metric {
	var out []metric
	for r.NextMetric() {
		out = append(out, snapshot(r))
	}
	require.NoError(t, r.Err())
	return out
}

func TestReader(t *testing.T) {
	var r Reader
	require.NoError(t, load(&r, encode(t, fullMetricData(), fullTaggerTagRefs())))

	assert.Equal(t, 4, r.NumNames())
	assert.Equal(t, 4, r.NumTags())
	assert.Equal(t, 3, r.DictTagsets().Len())
	assert.Equal(t, 3, r.DictResourceSets().Len())

	assert.Equal(t, []metric{
		{
			Type: count, ValueType: pb.ValueType_Sint64, Cardinality: pb.TagCardinality_Low,
			NameRef: 1, Name: "a.count",
			ClientTagsRef: 1, ClientTags: []string{"env:prod", "service:x"},
			TaggerTagsRef: 2, TaggerTags: []string{"pod:1"},
			ResourcesRef: 1, Resources: []Resource{{"host", "h1"}},
			NumPoints: 1, Points: []point{{Value: 5}},
		},
		{
			Type: gauge, ValueType: pb.ValueType_Float64, Cardinality: pb.TagCardinality_Orch,
			NameRef: 2, Name: "b.gauge",
			ClientTagsRef: 1, ClientTags: []string{"env:prod", "service:x"},
			NumPoints: 1, Points: []point{{Value: 1.5, Offset: 250}},
		},
		{
			Type: sketch, ValueType: pb.ValueType_Float64, Cardinality: pb.TagCardinality_High,
			NameRef: 3, Name: "c.sketch",
			ClientTagsRef: 2, ClientTags: []string{"pod:1"},
			ResourcesRef: 2, Resources: []Resource{{"host", "h2"}},
			NumPoints: 1, Points: []point{{
				Sum: 6.5, Min: 1, Max: 4.5, Cnt: 3, NumBins: 2,
				Keys: []int32{10, 15}, Cnts: []uint32{1, 2},
			}},
		},
		{
			Type: count, ValueType: pb.ValueType_Zero,
			NameRef: 1, Name: "a.count",
			NumPoints: 1, Points: []point{{}},
		},
	}, readAll(t, &r))

	assert.Equal(t, "c.sketch", r.DictName(3))
	assert.Equal(t, []string{"", "a.count", "b.gauge", "c.sketch"}, r.DictNames())
	assert.Equal(t, "pod:1", r.DictTag(3))
	assert.Equal(t, []string{"", "env:prod", "service:x", "pod:1"}, r.DictTags())
	assert.Equal(t, []uint32{1, 2}, r.DictTagset(1))
	assert.Equal(t, []uint32{3}, r.DictTagset(2))
	assert.Empty(t, r.DictTagset(0))
	assert.Equal(t, []string{"pod:1"}, r.DictTagsetTags(2))
	assert.Equal(t, []Resource{{"host", "h2"}}, r.DictResources(2))
}

func TestReaderTagsSlice(t *testing.T) {
	var r Reader
	require.NoError(t, load(&r, encode(t, fullMetricData(), fullTaggerTagRefs())))

	require.True(t, r.NextMetric())
	tags := r.ClientTags()
	assert.Equal(t, len(tags), cap(tags))
	_ = append(tags, "extra")

	require.True(t, r.NextMetric())
	assert.Equal(t, []string{"env:prod", "service:x"}, r.ClientTags())
	require.True(t, r.NextMetric())
	assert.Equal(t, []string{"pod:1"}, r.ClientTags())
	assert.Empty(t, r.TaggerTags())
	assert.Equal(t, []string{"env:prod", "service:x"}, tags)
}

func TestReaderDropsCardinalityTags(t *testing.T) {
	md := minimalMetricData()
	md.DictTagStr = dict("ook", "dd.internal.card:high", "eek", "dd.internal.card:low")
	// tagset 1 is {ook, dd.internal.card:high, eek}, tagset 2 holds nothing but
	// cardinality tags
	md.DictTagsets = []int64{3, 1, 1, 1, 2, 2, 2}
	md.Types = append(md.Types, md.Types[0])
	md.NameRefs = []int64{1, 0}
	md.TagsetRefs = []int64{1, 1}
	md.ValsSint64 = []int64{1, 2}
	var r Reader
	require.NoError(t, load(&r, encode(t, md, []int64{2, -1})))

	assert.Equal(t, []uint32{1, 3}, r.DictTagset(1))
	assert.Empty(t, r.DictTagset(2))
	require.True(t, r.NextMetric())
	assert.Equal(t, []string{"ook", "eek"}, r.ClientTags())
	assert.Empty(t, r.TaggerTags())
	require.True(t, r.NextMetric())
	assert.Empty(t, r.ClientTags())
	assert.Equal(t, []string{"ook", "eek"}, r.TaggerTags())
	require.False(t, r.NextMetric())
	require.NoError(t, r.Err())
}

func TestReaderSintValues(t *testing.T) {
	md := &pb.MetricData{
		DictNameStr: dict("a"),
		Types: []uint64{
			types(gauge, pb.ValueType_Sint64, pb.TagCardinality_None) | 0x0f00,
			types(sketch, pb.ValueType_Sint64, pb.TagCardinality_Unset),
			types(sketch, pb.ValueType_Zero, pb.TagCardinality_Unset),
		},
		NameRefs:      []int64{1, 0, 0},
		ValsSint64:    []int64{-7, 10, 1, 5, 4, 0},
		ValsUint64:    []uint64{100},
		SketchNumBins: []uint64{1, 0},
		SketchBinKeys: []int32{3},
		SketchBinCnts: []uint32{4},
	}
	var r Reader
	require.NoError(t, load(&r, encode(t, md, nil)))
	assert.Equal(t, []metric{
		{
			Type: gauge, ValueType: pb.ValueType_Sint64, Cardinality: pb.TagCardinality_None, NameRef: 1, Name: "a",
			NumPoints: 1, Points: []point{{Value: -7, Offset: 100}},
		},
		{
			Type: sketch, ValueType: pb.ValueType_Sint64, NameRef: 1, Name: "a",
			NumPoints: 1, Points: []point{{
				Sum: 10, Min: 1, Max: 5, Cnt: 4, NumBins: 1,
				Keys: []int32{3}, Cnts: []uint32{4},
			}},
		},
		{Type: sketch, ValueType: pb.ValueType_Zero, NameRef: 1, Name: "a", NumPoints: 1, Points: []point{{}}},
	}, readAll(t, &r))
}

func TestReaderFloat32Values(t *testing.T) {
	md := &pb.MetricData{
		DictNameStr: dict("a"),
		Types: []uint64{
			types(count, pb.ValueType_Float32, 0),
			types(gauge, pb.ValueType_Float32, 0),
			types(sketch, pb.ValueType_Float32, 0),
		},
		NameRefs:      []int64{1, 0, 0},
		ValsSint64:    []int64{3},
		ValsFloat32:   []float32{0.5, -2.25, 6.5, 1, 4.5},
		ValsUint64:    []uint64{7},
		SketchNumBins: []uint64{0},
	}
	var r Reader
	require.NoError(t, load(&r, encode(t, md, nil)))
	assert.Equal(t, []metric{
		{Type: count, ValueType: pb.ValueType_Float32, NameRef: 1, Name: "a", NumPoints: 1, Points: []point{{Value: 0.5}}},
		{Type: gauge, ValueType: pb.ValueType_Float32, NameRef: 1, Name: "a", NumPoints: 1, Points: []point{{Value: -2.25, Offset: 7}}},
		{Type: sketch, ValueType: pb.ValueType_Float32, NameRef: 1, Name: "a", NumPoints: 1, Points: []point{{Sum: 6.5, Min: 1, Max: 4.5, Cnt: 3}}},
	}, readAll(t, &r))
}

func seriesMetricData() *pb.MetricData {
	return &pb.MetricData{
		DictNameStr:        dict("a.gauge", "b.rate", "c.sketch"),
		DictSourceTypeName: dict("src1", "src2"),
		Types: []uint64{
			types(pb.MetricType_Gauge, pb.ValueType_Float64, 0),
			types(pb.MetricType_Rate, pb.ValueType_Sint64, 0),
			types(sketch, pb.ValueType_Zero, 0),
			types(count, pb.ValueType_Sint64, 0),
		},
		NameRefs:           []int64{1, 1, 1, -2},
		SourceTypeNameRefs: []int64{1, 1, -2, 0},
		Intervals:          []uint64{0, 10, 10, 0},
		NumPoints:          []uint64{2, 1, 2, 0},
		Timestamps:         []int64{100, 10, -5, 15, 10},
		ValsFloat64:        []float64{1.5, 2.5},
		ValsSint64:         []int64{-3, 4, 6},
		SketchNumBins:      []uint64{2, 1},
		SketchBinKeys:      []int32{-1, 3, 7},
		SketchBinCnts:      []uint32{1, 3, 6},
	}
}

func TestReaderPoints(t *testing.T) {
	var r Reader
	require.NoError(t, load(&r, encode(t, seriesMetricData(), nil)))
	assert.Equal(t, []metric{
		{
			Type: pb.MetricType_Gauge, ValueType: pb.ValueType_Float64, NameRef: 1, Name: "a.gauge",
			SourceTypeNameRef: 1, SourceTypeName: "src1",
			NumPoints: 2, Points: []point{{Ts: 100, Value: 1.5}, {Ts: 110, Value: 2.5}},
		},
		{
			Type: pb.MetricType_Rate, ValueType: pb.ValueType_Sint64, NameRef: 2, Name: "b.rate",
			SourceTypeNameRef: 2, SourceTypeName: "src2", Interval: 10,
			NumPoints: 1, Points: []point{{Ts: 105, Value: -3}},
		},
		{
			Type: sketch, ValueType: pb.ValueType_Zero, NameRef: 3, Name: "c.sketch", Interval: 10,
			NumPoints: 2, Points: []point{
				{Ts: 120, Cnt: 4, NumBins: 2, Keys: []int32{-1, 2}, Cnts: []uint32{1, 3}},
				{Ts: 130, Cnt: 6, NumBins: 1, Keys: []int32{7}, Cnts: []uint32{6}},
			},
		},
		{Type: count, ValueType: pb.ValueType_Sint64, NameRef: 1, Name: "a.gauge"},
	}, readAll(t, &r))
	assert.Equal(t, "src2", r.DictSourceTypeName(2))
}

func TestReaderSkipsUnreadPoints(t *testing.T) {
	var r Reader
	require.NoError(t, load(&r, encode(t, seriesMetricData(), nil)))

	require.True(t, r.NextMetric())
	require.True(t, r.NextMetric())
	require.True(t, r.NextPoint())
	assert.Equal(t, int64(105), r.Timestamp())
	assert.Equal(t, float64(-3), r.Value())
	assert.False(t, r.NextPoint())

	require.True(t, r.NextMetric())
	require.True(t, r.NextPoint())
	assert.Equal(t, int64(120), r.Timestamp())
	require.True(t, r.NextMetric())
	assert.Equal(t, uint64(0), r.NumPoints())
	assert.False(t, r.NextPoint())
	assert.False(t, r.NextMetric())
	require.NoError(t, r.Err())
}

func TestSkipVarints(t *testing.T) {
	maxUint64 := append(bytes.Repeat([]byte{0xff}, 9), 1)
	d := decoder{b: append(append(maxUint64, 0x05), 0x07)}
	assert.Equal(t, 11, d.skipVarints(2))
	assert.False(t, d.bad)
	assert.Equal(t, []byte{0x07}, d.b)

	for name, b := range map[string][]byte{
		"truncated": {0x80},
		"overflow":  append(bytes.Repeat([]byte{0xff}, 9), 2),
		"overlong":  append(bytes.Repeat([]byte{0x80}, 10), 0),
	} {
		d := decoder{b: b}
		d.skipVarints(1)
		assert.True(t, d.bad, name)
	}
}

func TestReaderSketchCols(t *testing.T) {
	md := &pb.MetricData{
		DictNameStr:   dict("a"),
		Types:         []uint64{types(sketch, pb.ValueType_Zero, 0)},
		NameRefs:      []int64{1},
		ValsSint64:    []int64{2},
		SketchNumBins: []uint64{2},
		SketchBinKeys: []int32{5, 1},
		SketchBinCnts: []uint32{1, 1},
	}
	var r Reader
	require.NoError(t, load(&r, encode(t, md, nil)))
	require.True(t, r.NextMetric())
	require.True(t, r.NextPoint())
	k, n, err := r.SketchCols([]int32{9}, []uint32{9})
	require.NoError(t, err)
	assert.Equal(t, []int32{9, 5, 6}, k)
	assert.Equal(t, []uint32{9, 1, 1}, n)
}

func TestReaderSketchBins(t *testing.T) {
	md := &pb.MetricData{
		DictNameStr:   dict("a"),
		Types:         []uint64{types(sketch, pb.ValueType_Zero, 0), types(sketch, pb.ValueType_Zero, 0)},
		NameRefs:      []int64{1, 0},
		ValsSint64:    []int64{301, 6},
		SketchNumBins: []uint64{2, 1},
		// varints of 1, 2 and 1 bytes
		SketchBinKeys: []int32{-1, 200, 7},
		SketchBinCnts: []uint32{1, 300, 6},
	}
	var r Reader
	require.NoError(t, load(&r, encode(t, md, nil)))
	require.True(t, r.NextMetric())
	require.True(t, r.NextPoint())
	keys, cnts := r.SketchBins()
	assert.Equal(t, Region{0, 3}, keys)
	assert.Equal(t, Region{0, 3}, cnts)
	require.True(t, r.NextMetric())
	require.True(t, r.NextPoint())
	keys, cnts = r.SketchBins()
	assert.Equal(t, Region{3, 1}, keys)
	assert.Equal(t, Region{3, 1}, cnts)

	// SketchColsAt decodes the bins of the first sketch from its regions while
	// the reader is on the second
	k, n, err := r.SketchColsAt(Region{0, 3}, Region{0, 3}, 2, nil, nil)
	require.NoError(t, err)
	assert.Equal(t, []int32{-1, 199}, k)
	assert.Equal(t, []uint32{1, 300}, n)
}

func TestReaderSketchKeyRange(t *testing.T) {
	cases := map[string]struct {
		keys []int64 // delta encoded
		want []int32 // nil if out of range
	}{
		"bounds":                  {[]int64{-math.MaxInt16, 2 * math.MaxInt16}, []int32{-math.MaxInt16, math.MaxInt16}},
		"above range":             {[]int64{math.MaxInt16, 1}, nil},
		"below range":             {[]int64{-math.MaxInt16, -1}, nil},
		"delta overflowing int64": {[]int64{math.MaxInt16, math.MaxInt64}, nil},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			md := minimalMetricData()
			md.Types = []uint64{types(sketch, pb.ValueType_Zero, 0)}
			md.SketchNumBins = []uint64{2}
			md.SketchBinCnts = []uint32{1, 1}
			var r Reader
			require.NoError(t, load(&r, appendColumn(encode(t, md, nil), 21, sints(c.keys...))))
			require.True(t, r.NextMetric())
			require.True(t, r.NextPoint())

			k, n, err := r.SketchCols([]int32{9}, []uint32{9})
			if c.want == nil {
				assert.ErrorIs(t, err, ErrMalformed)
				assert.Equal(t, []int32{9}, k)
				assert.Equal(t, []uint32{9}, n)
			} else {
				require.NoError(t, err)
				assert.Equal(t, append([]int32{9}, c.want...), k)
				assert.Equal(t, []uint32{9, 1, 1}, n)
			}
			assert.False(t, r.NextMetric())
			require.NoError(t, r.Err())
		})
	}
}

func TestReaderSeriesValueTypes(t *testing.T) {
	md := &pb.MetricData{
		DictNameStr:    dict("foo", "bar"),
		DictTagStr:     dict("baz"),
		DictTagsets:    []int64{1, 1},
		DictOriginInfo: []int32{10, 10, 0},
		Types: []uint64{
			types(count, pb.ValueType_Sint64, 0),
			types(pb.MetricType_Rate, pb.ValueType_Float32, 0),
			types(pb.MetricType_Gauge, pb.ValueType_Float64, 0),
		},
		NameRefs:       []int64{1, 0, 1},
		TagsetRefs:     []int64{1, -1, 1},
		Intervals:      []uint64{10, 10, 10},
		OriginInfoRefs: []int64{1, 0, 0},
		NumPoints:      []uint64{1, 1, 1},
		Timestamps:     []int64{10000, 0, 0},
		ValsSint64:     []int64{42},
		ValsFloat32:    []float32{0.5},
		ValsFloat64:    []float64{3.14},
	}
	var r Reader
	require.NoError(t, load(&r, encode(t, md, nil)))
	assert.Equal(t, []metric{
		{
			Type: count, ValueType: pb.ValueType_Sint64, NameRef: 1, Name: "foo",
			ClientTagsRef: 1, ClientTags: []string{"baz"}, Interval: 10,
			OriginInfoRef: 1, OriginInfo: OriginInfo{10, 10, 0},
			NumPoints: 1, Points: []point{{Ts: 10000, Value: 42}},
		},
		{
			Type: pb.MetricType_Rate, ValueType: pb.ValueType_Float32, NameRef: 1, Name: "foo", Interval: 10,
			OriginInfoRef: 1, OriginInfo: OriginInfo{10, 10, 0},
			NumPoints: 1, Points: []point{{Ts: 10000, Value: 0.5}},
		},
		{
			Type: pb.MetricType_Gauge, ValueType: pb.ValueType_Float64, NameRef: 2, Name: "bar",
			ClientTagsRef: 1, ClientTags: []string{"baz"}, Interval: 10,
			OriginInfoRef: 1, OriginInfo: OriginInfo{10, 10, 0},
			NumPoints: 1, Points: []point{{Ts: 10000, Value: 3.14}},
		},
	}, readAll(t, &r))
}

func TestReaderResourceSets(t *testing.T) {
	md := &pb.MetricData{
		DictResourceStr:  dict("a", "b", "c", "d", "e"),
		DictResourceLen:  []int64{1, 2, 2},
		DictResourceType: []int64{1, 1, 2, 1, 2},
		DictResourceName: []int64{2, 2, 2, 2, 3},
	}
	var r Reader
	require.NoError(t, load(&r, encode(t, md, nil)))
	assert.Empty(t, r.DictResources(0))
	assert.Equal(t, []Resource{{"a", "b"}}, r.DictResources(1))
	assert.Equal(t, []Resource{{"a", "b"}, {"c", "d"}}, r.DictResources(2))
	assert.Equal(t, []Resource{{"a", "b"}, {"c", "e"}}, r.DictResources(3))
}

func TestReaderOriginInfo(t *testing.T) {
	md := &pb.MetricData{
		DictNameStr:    dict("a"),
		DictOriginInfo: []int32{10, 11, 12, 1, 2, 3, -1, math.MinInt32, 0},
		Types: []uint64{
			types(count, pb.ValueType_Sint64, 0),
			types(count, pb.ValueType_Sint64, 0),
			types(count, pb.ValueType_Sint64, 0),
			types(count, pb.ValueType_Sint64, 0),
		},
		NameRefs:       []int64{1, 0, 0, 0},
		OriginInfoRefs: []int64{2, -1, -1, 3},
		ValsSint64:     []int64{1, 2, 3, 4},
	}
	var r Reader
	require.NoError(t, load(&r, encode(t, md, nil)))
	assert.Equal(t, OriginInfo{}, r.DictOriginInfo(0))
	assert.Equal(t, OriginInfo{10, 11, 12}, r.DictOriginInfo(1))
	assert.Equal(t, OriginInfo{math.MaxUint32, math.MaxInt32 + 1, 0}, r.DictOriginInfo(3))
	var refs []uint32
	var origins []OriginInfo
	for r.NextMetric() {
		refs = append(refs, r.OriginInfoRef())
		origins = append(origins, r.OriginInfo())
	}
	require.NoError(t, r.Err())
	assert.Equal(t, []uint32{2, 1, 0, 3}, refs)
	assert.Equal(t, []OriginInfo{{1, 2, 3}, {10, 11, 12}, {}, {math.MaxUint32, math.MaxInt32 + 1, 0}}, origins)
}

func TestReaderIgnoresHighTypeBits(t *testing.T) {
	md := minimalMetricData()
	md.Types = []uint64{types(count, pb.ValueType_Sint64, pb.TagCardinality_Low) | 0xffff0000}
	var r Reader
	require.NoError(t, load(&r, encode(t, md, nil)))
	require.True(t, r.NextMetric())
	assert.Equal(t, count, r.Type())
	assert.Equal(t, pb.ValueType_Sint64, r.ValueType())
	assert.Equal(t, pb.TagCardinality_Low, r.Cardinality())
}

func TestReaderReservedCardinality(t *testing.T) {
	md := minimalMetricData()
	md.Types = []uint64{types(count, pb.ValueType_Sint64, 0x5000), types(count, pb.ValueType_Sint64, 0xf000)}
	md.NameRefs = []int64{1, 0}
	md.ValsSint64 = []int64{1, 2}
	var r Reader
	require.NoError(t, load(&r, encode(t, md, nil)))
	for range 2 {
		require.True(t, r.NextMetric())
		assert.Equal(t, pb.TagCardinality_Unset, r.Cardinality())
	}
	assert.False(t, r.NextMetric())
	require.NoError(t, r.Err())
}

func TestReaderReuse(t *testing.T) {
	var r Reader
	require.NoError(t, load(&r, encode(t, fullMetricData(), fullTaggerTagRefs())))
	readAll(t, &r)

	require.NoError(t, load(&r, encode(t, minimalMetricData(), nil)))
	assert.Equal(t, 2, r.NumNames())
	assert.Equal(t, []metric{
		{Type: count, ValueType: pb.ValueType_Sint64, NameRef: 1, Name: "a", NumPoints: 1, Points: []point{{Value: 1}}},
	}, readAll(t, &r))

	require.NoError(t, load(&r, nil))
	assert.Empty(t, readAll(t, &r))

	require.ErrorIs(t, load(&r, []byte{0x80}), ErrMalformed)
	require.NoError(t, load(&r, encode(t, minimalMetricData(), nil)))
	assert.Len(t, readAll(t, &r), 1)
}

func TestReaderSkipsUnknownFields(t *testing.T) {
	b := encode(t, minimalMetricData(), nil)
	b = protowire.AppendVarint(protowire.AppendTag(b, 50, protowire.VarintType), 1)
	b = protowire.AppendFixed32(protowire.AppendTag(b, 51, protowire.Fixed32Type), 1)
	b = protowire.AppendFixed64(protowire.AppendTag(b, 52, protowire.Fixed64Type), 1)
	b = appendColumn(b, 100, []byte("container"))
	b = appendColumn(b, 1000, []byte{1})
	b = protowire.AppendTag(b, 53, protowire.StartGroupType)
	b = protowire.AppendVarint(protowire.AppendTag(b, 1, protowire.VarintType), 1)
	b = protowire.AppendTag(b, 53, protowire.EndGroupType)

	var r Reader
	require.NoError(t, load(&r, b))
	assert.Equal(t, []metric{
		{Type: count, ValueType: pb.ValueType_Sint64, NameRef: 1, Name: "a", NumPoints: 1, Points: []point{{Value: 1}}},
	}, readAll(t, &r))
}

func TestReaderMalformed(t *testing.T) {
	withMd := func(f func(md *pb.MetricData)) func(t testing.TB) []byte {
		return func(t testing.TB) []byte {
			md := minimalMetricData()
			f(md)
			return encode(t, md, nil)
		}
	}
	withBytes := func(f func(b []byte) []byte) func(t testing.TB) []byte {
		return func(t testing.TB) []byte {
			return f(encode(t, minimalMetricData(), nil))
		}
	}

	resetCases := map[string]func(t testing.TB) []byte{
		"wire type": withBytes(func(b []byte) []byte {
			b = protowire.AppendTag(b, 10, protowire.VarintType)
			return protowire.AppendVarint(b, 1)
		}),
		"bad tag": withBytes(func(b []byte) []byte { return append(b, 0x80) }),
		"field number too large": withBytes(func(b []byte) []byte {
			b = protowire.AppendVarint(b, uint64(protowire.MaxValidNumber+1)<<3|uint64(protowire.BytesType))
			return protowire.AppendBytes(b, nil)
		}),
		"truncated unknown":     withBytes(func(b []byte) []byte { return append(protowire.AppendTag(b, 50, protowire.BytesType), 5, 1) }),
		"duplicate column":      withBytes(func(b []byte) []byte { return appendColumn(b, 1, dict("b")) }),
		"truncated header":      withBytes(func(b []byte) []byte { return protowire.AppendTag(b, 2, protowire.BytesType) }),
		"oversize column":       withBytes(func(b []byte) []byte { return append(protowire.AppendTag(b, 2, protowire.BytesType), 100, 'a') }),
		"truncated name":        withMd(func(md *pb.MetricData) { md.DictNameStr = []byte{5, 'a'} }),
		"truncated tag":         withMd(func(md *pb.MetricData) { md.DictTagStr = []byte{5, 'a'} }),
		"truncated source type": withMd(func(md *pb.MetricData) { md.DictSourceTypeName = []byte{5, 'a'} }),
		"truncated resource string": withMd(func(md *pb.MetricData) {
			md.DictResourceStr = []byte{5, 'a'}
		}),
		"truncated tag reference": withBytes(func(b []byte) []byte {
			// one tag, whose index is a truncated varint
			return appendColumn(b, 3, []byte{2, 0x80})
		}),
		"negative tagset":  withMd(func(md *pb.MetricData) { md.DictTagsets = []int64{-1} }),
		"long tagset":      withMd(func(md *pb.MetricData) { md.DictTagsets = []int64{5, 1} }),
		"tag out of range": withMd(func(md *pb.MetricData) { md.DictTagStr = dict("t"); md.DictTagsets = []int64{1, 2} }),
		"negative tag":     withMd(func(md *pb.MetricData) { md.DictTagStr = dict("t"); md.DictTagsets = []int64{2, 1, -2} }),
		"long resource set": withMd(func(md *pb.MetricData) {
			md.DictResourceStr = dict("h")
			md.DictResourceLen = []int64{3}
			md.DictResourceType = []int64{1}
			md.DictResourceName = []int64{1}
		}),
		"resource string": withMd(func(md *pb.MetricData) {
			md.DictResourceStr = dict("h")
			md.DictResourceLen = []int64{1}
			md.DictResourceType = []int64{1}
			md.DictResourceName = []int64{2}
		}),
		"truncated origin info": withMd(func(md *pb.MetricData) { md.DictOriginInfo = []int32{1, 2, 3, 4} }),
		"truncated origin element": withBytes(func(b []byte) []byte {
			return appendColumn(b, 9, []byte{1, 2, 0x80})
		}),
		"trailing resources": withMd(func(md *pb.MetricData) {
			md.DictResourceStr = dict("h")
			md.DictResourceLen = []int64{1}
			md.DictResourceType = []int64{1, 0}
			md.DictResourceName = []int64{1, 0}
		}),
	}
	for name, data := range resetCases {
		t.Run(name, func(t *testing.T) {
			var r Reader
			err := load(&r, data(t))
			require.ErrorIs(t, err, ErrMalformed)
			assert.False(t, r.NextMetric())
			assert.Equal(t, err, r.Err())
		})
	}

	nextCases := map[string]func(t testing.TB) []byte{
		"name out of range":        withMd(func(md *pb.MetricData) { md.NameRefs = []int64{2} }),
		"negative name":            withMd(func(md *pb.MetricData) { md.NameRefs = []int64{-1} }),
		"tagset out of range":      withMd(func(md *pb.MetricData) { md.TagsetRefs = []int64{1} }),
		"resource out of range":    withMd(func(md *pb.MetricData) { md.ResourcesRefs = []int64{1} }),
		"tagger tagset":            func(t testing.TB) []byte { return encode(t, minimalMetricData(), []int64{1}) },
		"source type out of range": withMd(func(md *pb.MetricData) { md.SourceTypeNameRefs = []int64{1} }),
		"origin info out of range": withMd(func(md *pb.MetricData) { md.OriginInfoRefs = []int64{1} }),
		"negative origin info":     withMd(func(md *pb.MetricData) { md.OriginInfoRefs = []int64{-1} }),
		"truncated interval": withMd(func(md *pb.MetricData) {
			md.Types = append(md.Types, md.Types[0])
			md.NameRefs = []int64{1, 0}
			md.ValsSint64 = []int64{1, 1}
			md.Intervals = []uint64{10}
		}),
		"truncated numPoints": withMd(func(md *pb.MetricData) {
			md.Types = append(md.Types, md.Types[0])
			md.NameRefs = []int64{1, 0}
			md.ValsSint64 = []int64{1, 1}
			md.NumPoints = []uint64{1}
		}),
		"truncated types": func(t testing.TB) []byte {
			md := minimalMetricData()
			md.Types = nil
			return appendColumn(encode(t, md, nil), 10, []byte{0x81})
		},
		"unsupported value type": withMd(func(md *pb.MetricData) { md.Types = []uint64{types(count, 0x40, 0)} }),
		"too many sketch bins": withMd(func(md *pb.MetricData) {
			md.Types = []uint64{types(sketch, pb.ValueType_Zero, 0)}
			md.SketchNumBins = []uint64{1 << 32}
		}),
		"points without timestamps": withMd(func(md *pb.MetricData) {
			md.NumPoints = []uint64{2}
			md.ValsSint64 = []int64{1, 2}
		}),
		"points exceed timestamps": withMd(func(md *pb.MetricData) {
			md.NumPoints = []uint64{3}
			md.Timestamps = []int64{1, 1}
			md.ValsSint64 = []int64{1, 2, 3}
		}),
		"missing timestamp": withMd(func(md *pb.MetricData) {
			md.Types = append(md.Types, md.Types[0])
			md.NumPoints = []uint64{1, 1}
			md.Timestamps = []int64{1}
			md.ValsSint64 = []int64{1, 2}
		}),
		"missing point value": withMd(func(md *pb.MetricData) {
			md.NumPoints = []uint64{2}
			md.Timestamps = []int64{1, 1}
		}),
		"trailing timestamps": withMd(func(md *pb.MetricData) { md.Timestamps = []int64{1, 1} }),
		"trailing intervals":  withMd(func(md *pb.MetricData) { md.Intervals = []uint64{10, 10} }),
		"histogram type":      withMd(func(md *pb.MetricData) { md.Types = []uint64{types(pb.MetricType_Histogram, pb.ValueType_Sint64, 0)} }),
		"missing value":       withMd(func(md *pb.MetricData) { md.ValsSint64 = nil }),
		"missing float value": withMd(func(md *pb.MetricData) { md.Types = []uint64{types(count, pb.ValueType_Float64, 0)} }),
		"missing float32":     withMd(func(md *pb.MetricData) { md.Types = []uint64{types(count, pb.ValueType_Float32, 0)} }),
		"short float32": withMd(func(md *pb.MetricData) {
			md.Types = []uint64{types(sketch, pb.ValueType_Float32, 0)}
			md.ValsFloat32 = []float32{1, 2}
			md.SketchNumBins = []uint64{0}
		}),
		"short ref column": withMd(func(md *pb.MetricData) {
			md.Types = append(md.Types, md.Types[0])
			md.ValsSint64 = []int64{1, 1}
		}),
		"gauge offset": withMd(func(md *pb.MetricData) {
			md.Types = []uint64{types(gauge, pb.ValueType_Sint64, 0)}
			md.ValsUint64 = []uint64{1 << 16}
		}),
		"missing gauge offset": withMd(func(md *pb.MetricData) {
			md.Types = []uint64{types(gauge, pb.ValueType_Sint64, 0)}
		}),
		"missing bins": withMd(func(md *pb.MetricData) {
			md.Types = []uint64{types(sketch, pb.ValueType_Zero, 0)}
			md.SketchNumBins = []uint64{2}
			md.SketchBinKeys = []int32{1}
			md.SketchBinCnts = []uint32{1, 1}
		}),
		"overlong bin key": func(t testing.TB) []byte {
			md := minimalMetricData()
			md.Types = []uint64{types(sketch, pb.ValueType_Zero, 0)}
			md.SketchNumBins = []uint64{2}
			md.SketchBinCnts = []uint32{1, 1}
			key := append(bytes.Repeat([]byte{0x80}, 10), 0)
			return appendColumn(encode(t, md, nil), 21, append(key, sints(2)...))
		},
		"overflowing bin count": func(t testing.TB) []byte {
			md := minimalMetricData()
			md.Types = []uint64{types(sketch, pb.ValueType_Zero, 0)}
			md.SketchNumBins = []uint64{1}
			md.SketchBinKeys = []int32{1}
			cnt := append(bytes.Repeat([]byte{0xff}, 9), 2)
			return appendColumn(encode(t, md, nil), 22, cnt)
		},
		"missing sketchNumBins": withMd(func(md *pb.MetricData) {
			md.Types = []uint64{types(sketch, pb.ValueType_Zero, 0)}
			md.SketchNumBins = nil
		}),
		"trailing values": withMd(func(md *pb.MetricData) { md.ValsSint64 = []int64{1, 2} }),
		"trailing refs":   withMd(func(md *pb.MetricData) { md.NameRefs = []int64{1, 0} }),
	}
	for name, data := range nextCases {
		t.Run(name, func(t *testing.T) {
			var r Reader
			require.NoError(t, load(&r, data(t)))
			for range 3 {
				if !r.NextMetric() {
					break
				}
			}
			err := r.Err()
			require.ErrorIs(t, err, ErrMalformed)
			assert.False(t, r.NextMetric())
			assert.Equal(t, err, r.Err())
		})
	}
}

func frame(data []byte) []byte {
	return appendColumn(nil, payloadMetricData, data)
}

// unknownFields holds a field of each non-group wire type, none of them
// metricData.
func unknownFields() []byte {
	b := protowire.AppendVarint(protowire.AppendTag(nil, 1, protowire.VarintType), 300)
	b = appendColumn(b, 2, []byte("metadata"))
	b = protowire.AppendFixed32(protowire.AppendTag(b, 4, protowire.Fixed32Type), 1)
	b = protowire.AppendFixed64(protowire.AppendTag(b, 5, protowire.Fixed64Type), 1)
	return appendColumn(b, 6, make([]byte, 100))
}

func TestReadPayload(t *testing.T) {
	a, b := encode(t, minimalMetricData(), nil), encode(t, seriesMetricData(), nil)
	var payload []byte
	for _, part := range [][]byte{unknownFields(), frame(a), frame(nil), unknownFields(), frame(b), unknownFields()} {
		payload = append(payload, part...)
	}
	decode := func(data []byte) []metric {
		var r Reader
		require.NoError(t, load(&r, data))
		return readAll(t, &r)
	}
	in := bufio.NewReader(bytes.NewReader(payload))

	var r Reader
	require.NoError(t, r.ReadPayload(in, unlimited))
	assert.Equal(t, decode(a), readAll(t, &r))
	require.NoError(t, r.ReadPayload(in, unlimited))
	assert.Empty(t, readAll(t, &r))
	require.NoError(t, r.ReadPayload(in, unlimited))
	assert.Equal(t, decode(b), readAll(t, &r))
	assert.Equal(t, io.EOF, r.ReadPayload(in, unlimited))
	assert.False(t, r.NextMetric())
	assert.NoError(t, r.Err())
}

func TestReadPayloadErrors(t *testing.T) {
	full := frame([]byte("message"))
	tag := func(field protowire.Number, typ protowire.Type) []byte { return protowire.AppendTag(nil, field, typ) }
	maxUint64 := append(bytes.Repeat([]byte{0xff}, 9), 1)
	_, errOverflow := binary.ReadUvarint(bytes.NewReader(bytes.Repeat([]byte{0xff}, 10)))
	cases := map[string]struct {
		in  []byte
		err error
	}{
		"empty":          {nil, io.EOF},
		"truncated tag":  {[]byte{0x80}, io.ErrUnexpectedEOF},
		"truncated size": {full[:1], io.ErrUnexpectedEOF},
		"truncated body": {full[:len(full)-1], io.ErrUnexpectedEOF},
		"no body":        {full[:2], io.ErrUnexpectedEOF},
		"oversize": {
			protowire.AppendVarint(tag(payloadMetricData, protowire.BytesType), MaxMetricData+1),
			ErrMessageTooLarge,
		},
		"overflowing tag": {append(bytes.Repeat([]byte{0xff}, 9), 2), errOverflow},
		"overflowing size": {
			append(tag(payloadMetricData, protowire.BytesType), append(bytes.Repeat([]byte{0xff}, 9), 2)...),
			errOverflow,
		},
		"metricData as varint": {append(tag(payloadMetricData, protowire.VarintType), 1), ErrMalformed},
		"field zero":           {[]byte{0x02, 0}, ErrMalformed},
		"field number too large": {
			protowire.AppendVarint(nil, uint64(protowire.MaxValidNumber+1)<<3|uint64(protowire.BytesType)),
			ErrMalformed,
		},
		"start group":             {tag(2, protowire.StartGroupType), ErrMalformed},
		"end group":               {tag(2, protowire.EndGroupType), ErrMalformed},
		"wire type 6":             {protowire.AppendVarint(nil, 2<<3|6), ErrMalformed},
		"wire type 7":             {protowire.AppendVarint(nil, 2<<3|7), ErrMalformed},
		"unknown field too long":  {append(tag(2, protowire.BytesType), maxUint64...), ErrMalformed},
		"unknown field no value":  {tag(2, protowire.BytesType), io.ErrUnexpectedEOF},
		"truncated unknown bytes": {append(tag(2, protowire.BytesType), 5, 'a'), io.ErrUnexpectedEOF},
		"truncated unknown varint": {
			append(tag(1, protowire.VarintType), 0x80),
			io.ErrUnexpectedEOF,
		},
		"truncated unknown fixed32": {append(tag(4, protowire.Fixed32Type), 1, 2), io.ErrUnexpectedEOF},
		"truncated unknown fixed64": {append(tag(5, protowire.Fixed64Type), 1, 2), io.ErrUnexpectedEOF},
	}
	minimal := encode(t, minimalMetricData(), nil)
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			var r Reader
			require.NoError(t, load(&r, minimal))
			err := r.ReadPayload(bufio.NewReader(bytes.NewReader(c.in)), unlimited)
			assert.ErrorIs(t, err, c.err)
			assert.False(t, r.NextMetric())
			assert.NoError(t, r.Err())

			require.NoError(t, load(&r, minimal))
			assert.Len(t, readAll(t, &r), 1)
		})
	}

	t.Run("read error", func(t *testing.T) {
		readErr := errors.New("read error")
		for _, prefix := range [][]byte{nil, {0x9a}, full[:1], {0x1a, 0x80}, tag(2, protowire.BytesType)} {
			var r Reader
			in := io.MultiReader(bytes.NewReader(prefix), iotest.ErrReader(readErr))
			err := r.ReadPayload(bufio.NewReader(in), unlimited)
			assert.ErrorIs(t, err, readErr, "after %x", prefix)
			assert.NotErrorIs(t, err, ErrMalformed, "after %x", prefix)
		}
	})
}

func TestReadPayloadLimit(t *testing.T) {
	data := encode(t, minimalMetricData(), nil)
	size := len(data)
	for _, limit := range []int{size, unlimited} {
		var r Reader
		require.NoError(t, r.ReadPayload(bufio.NewReader(bytes.NewReader(frame(data))), limit), "limit %d", limit)
		assert.Len(t, readAll(t, &r), 1, "limit %d", limit)
	}
	for _, limit := range []int{size - 1, 0, -1} {
		var r Reader
		err := r.ReadPayload(bufio.NewReader(bytes.NewReader(frame(data))), limit)
		assert.ErrorIs(t, err, ErrMessageTooLarge, "limit %d", limit)
		assert.ErrorIs(t, err, ErrMalformed, "limit %d", limit)
	}
}

func TestResourceDict(t *testing.T) {
	ab, cd := Resource{"a", "b"}, Resource{"c", "d"}
	d := NewResourceDict([]Resource{ab, cd}, nil, []Resource{cd})
	assert.Equal(t, 4, d.Len())
	assert.Empty(t, d.Set(0))
	assert.Equal(t, []Resource{ab, cd}, d.Set(1))
	assert.Empty(t, d.Set(2))
	assert.Equal(t, []Resource{cd}, d.Set(3))
}

func TestTagsetDict(t *testing.T) {
	d := NewTagsetDict([]string{"", "a", "b"}, []uint32{2, 1}, nil, []uint32{1})
	assert.Equal(t, 4, d.Len())
	assert.Empty(t, d.Tagset(0))
	assert.Equal(t, []uint32{2, 1}, d.Tagset(1))
	assert.Equal(t, []string{"b", "a"}, d.Tags(1))
	assert.Empty(t, d.Tags(2))
	assert.Equal(t, []string{"a"}, d.Tags(3))
}
