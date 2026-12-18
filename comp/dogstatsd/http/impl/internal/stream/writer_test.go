// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package stream

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"

	pb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/dogstatsdhttp"
)

// written is a metric with the value of its point, as given to the writer.
type written struct {
	Metric
	Type          pb.MetricType
	Value         float64 // count and gauge
	Offset        uint16  // gauge
	Sum, Min, Max float64
	Cnt           int64
	Keys          []int32
	Cnts          []uint32
}

func (m *written) write(w *Writer) error {
	switch m.Type {
	case pb.MetricType_Count:
		return w.Count(&m.Metric, m.Value)
	case pb.MetricType_MergeableGauge:
		return w.MergeableGauge(&m.Metric, m.Value, m.Offset)
	case pb.MetricType_Sketch:
		return w.Sketch(&m.Metric, m.Sum, m.Min, m.Max, m.Cnt, m.Keys, m.Cnts)
	}
	panic("unsupported type")
}

// cmp is the comparable form of a written metric: floats are compared
// bitwise, and empty slices are nil.
type cmp struct {
	Name                   string
	ClientTags, TaggerTags []string
	Resources              []Resource
	Origin                 OriginInfo
	Type                   pb.MetricType
	Value, Sum, Min, Max   uint64
	Offset                 uint16
	Cnt                    int64
	Keys                   []int32
	Cnts                   []uint32
}

func (m *written) cmp() cmp {
	return cmp{
		Name:       m.Name,
		ClientTags: nilIfEmpty(slices.Clone(m.ClientTags)),
		TaggerTags: nilIfEmpty(slices.Clone(m.TaggerTags)),
		Resources:  nilIfEmpty(slices.Clone(m.Resources)),
		Origin:     m.Origin,
		Type:       m.Type,
		Value:      valueBits(m.Value),
		Sum:        valueBits(m.Sum),
		Min:        valueBits(m.Min),
		Max:        valueBits(m.Max),
		Offset:     m.Offset,
		Cnt:        m.Cnt,
		Keys:       nilIfEmpty(slices.Clone(m.Keys)),
		Cnts:       nilIfEmpty(slices.Clone(m.Cnts)),
	}
}

// valueBits returns the bits of v, with -0 as 0, which the writer encodes as
// zero.
func valueBits(v float64) uint64 {
	if v == 0 {
		return 0
	}
	return math.Float64bits(v)
}

func cmps(ms []written) []cmp {
	var out []cmp
	for i := range ms {
		out = append(out, ms[i].cmp())
	}
	return out
}

// writeAll writes ms with a new writer of chunks of at most maxSize bytes. It
// returns the output and the metrics written, without those that failed with
// ErrMetricTooLarge.
func writeAll(t testing.TB, ms []written, maxSize int) ([]byte, []written) {
	data, ok, _ := writeAllCount(t, ms, maxSize)
	return data, ok
}

// writeAllCount is writeAll, also returning the number of metrics that failed
// with ErrMetricTooLarge.
func writeAllCount(t testing.TB, ms []written, maxSize int) ([]byte, []written, int) {
	var buf bytes.Buffer
	w, err := NewWriter(&buf, maxSize, maxTagsetID(ms))
	require.NoError(t, err)
	var ok []written
	tooLarge := 0
	for i := range ms {
		err := ms[i].write(w)
		if errors.Is(err, ErrMetricTooLarge) {
			tooLarge++
			continue
		}
		require.NoError(t, err)
		ok = append(ok, ms[i])
	}
	require.NoError(t, w.Flush())
	return buf.Bytes(), ok, tooLarge
}

// chunks splits the output of a writer into its metricData messages.
func chunks(t testing.TB, data []byte) [][]byte {
	var out [][]byte
	for len(data) > 0 {
		num, typ, n := protowire.ConsumeTag(data)
		require.Positive(t, n)
		require.Equal(t, protowire.Number(payloadMetricData), num)
		require.Equal(t, protowire.BytesType, typ)
		data = data[n:]
		v, n := protowire.ConsumeBytes(data)
		require.Positive(t, n)
		out = append(out, v)
		data = data[n:]
	}
	return out
}

// readBack reads the output of a writer with a Reader, chunk by chunk.
func readBack(t testing.TB, data []byte, maxSize int) [][]written {
	var r Reader
	f := bufio.NewReader(bytes.NewReader(data))
	var out [][]written
	for {
		err := r.ReadPayload(f, maxSize)
		if err == io.EOF {
			return out
		}
		require.NoError(t, err)
		var chunk []written
		for r.NextMetric() {
			m := written{
				Metric: Metric{
					Name:       strings.Clone(r.Name()),
					ClientTags: cloneStrings(r.ClientTags()),
					TaggerTags: cloneStrings(r.TaggerTags()),
					Origin:     r.OriginInfo(),
				},
				Type: r.Type(),
			}
			require.Equal(t, pb.TagCardinality_Unset, r.Cardinality())
			require.Empty(t, r.SourceTypeName())
			for _, res := range r.Resources() {
				m.Resources = append(m.Resources, Resource{strings.Clone(res.Type), strings.Clone(res.Name)})
			}
			require.Equal(t, uint64(1), r.NumPoints())
			require.True(t, r.NextPoint())
			m.Value, m.Offset = r.Value(), r.GaugeOffset()
			if m.Type == pb.MetricType_Sketch {
				m.Value = 0
				m.Sum, m.Min, m.Max, m.Cnt = r.SketchSummary()
				m.Keys, m.Cnts, err = r.SketchCols(nil, nil)
				require.NoError(t, err)
			}
			require.False(t, r.NextPoint())
			chunk = append(chunk, m)
		}
		require.NoError(t, r.Err())
		out = append(out, chunk)
	}
}

func cloneStrings(ss []string) []string {
	var out []string
	for _, s := range ss {
		out = append(out, strings.Clone(s))
	}
	return out
}

var interestingValues = []float64{
	0, math.Copysign(0, -1), 1, -1, 1.5, 0.1, 255, 1 << 40, 1<<53 + 2,
	1 << 63, -(1 << 63), math.Inf(1), math.Inf(-1), math.NaN(),
	math.Float64frombits(0x7ff0000000000001), 1e-300, math.MaxFloat64,
}

var (
	namePool   = []string{"", "a", "metric.name", "other.metric", strings.Repeat("n", 200)}
	tagPool    = []string{"", "env:prod", "service:web", "pod:1", "version:2", strings.Repeat("t", 150)}
	resPool    = []Resource{{"host", "h1"}, {"host", "h2"}, {"", ""}, {"device", "d"}, {"", "x"}}
	originPool = []OriginInfo{{}, {10, 11, 12}, {10, 0, 0}, {0, 0, 1}, {math.MaxUint32, math.MaxInt32 + 1, math.MaxInt32}}
)

func randValue(rng *rand.Rand) float64 {
	switch rng.IntN(3) {
	case 0:
		return interestingValues[rng.IntN(len(interestingValues))]
	case 1:
		return float64(rng.IntN(2000) - 1000)
	}
	return rng.NormFloat64() * 1e6
}

func randMetric(rng *rand.Rand) written {
	pick := func(pool []string, n int) []string {
		var out []string
		for range rng.IntN(n + 1) {
			out = append(out, pool[rng.IntN(len(pool))])
		}
		return out
	}
	m := written{Metric: Metric{
		Name:       namePool[rng.IntN(len(namePool))],
		ClientTags: pick(tagPool, 4),
		TaggerTags: pick(tagPool, 3),
		Origin:     originPool[rng.IntN(len(originPool))],
	}}
	for range rng.IntN(3) {
		m.Resources = append(m.Resources, resPool[rng.IntN(len(resPool))])
	}
	switch rng.IntN(3) {
	case 0:
		m.Type = pb.MetricType_Count
		m.Value = randValue(rng)
	case 1:
		m.Type = pb.MetricType_MergeableGauge
		m.Value = randValue(rng)
		m.Offset = uint16(rng.Uint32())
	case 2:
		m.Type = pb.MetricType_Sketch
		m.Sum, m.Min, m.Max = randValue(rng), randValue(rng), randValue(rng)
		m.Cnt = int64(rng.Uint64())
		key := int32(-maxSketchKey) + int32(rng.IntN(100))
		for range rng.IntN(6) {
			if key > maxSketchKey {
				break
			}
			m.Keys = append(m.Keys, key)
			m.Cnts = append(m.Cnts, rng.Uint32())
			key += 1 + int32(rng.IntN(20000))
		}
		if rng.IntN(4) == 0 {
			m.Keys = append(m.Keys, maxSketchKey)
			m.Cnts = append(m.Cnts, 1)
			if len(m.Keys) > 1 && m.Keys[len(m.Keys)-2] >= maxSketchKey {
				m.Keys, m.Cnts = m.Keys[:len(m.Keys)-1], m.Cnts[:len(m.Cnts)-1]
			}
		}
	}
	return m
}

func randMetrics(rng *rand.Rand, n int) []written {
	ms := make([]written, n)
	for i := range ms {
		ms[i] = randMetric(rng)
	}
	return ms
}

// encodedSize returns the size of a single chunk holding ms.
func encodedSize(t testing.TB, ms []written) int {
	data, ok := writeAll(t, ms, MaxMetricData)
	require.Len(t, ok, len(ms))
	cs := chunks(t, data)
	require.Len(t, cs, 1)
	return len(cs[0])
}

// checkWritten checks the output of a writer of chunks of at most maxSize
// bytes against the metrics it wrote, and that every chunk but the last is
// full.
func checkWritten(t testing.TB, data []byte, ms []written, maxSize int) {
	checkOutput(t, data, ms, maxSize, true)
}

// checkOutput is checkWritten, checking that chunks are full only with full.
// A metric that fails with ErrMetricTooLarge ends the chunk before it.
func checkOutput(t testing.TB, data []byte, ms []written, maxSize int, full bool) {
	want := cmps(ms)
	var got []cmp
	read := readBack(t, data, maxSize)
	cs := chunks(t, data)
	require.Len(t, read, len(cs))
	for i, c := range cs {
		require.LessOrEqual(t, len(c), maxSize)
		require.NotEmpty(t, read[i])
		got = append(got, cmps(read[i])...)
		if full && i+1 < len(cs) {
			next := append(slices.Clone(read[i]), read[i+1][0])
			require.Greater(t, encodedSize(t, next), maxSize, "chunk %d is not full", i)
		}
	}
	require.Equal(t, want, got)
}

func TestWriterRoundTrip(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	for i := range 300 {
		ms := randMetrics(rng, rng.IntN(60))
		maxSize := []int{64, 256, 1024, 1 << 20, 32 + rng.IntN(4096)}[i%5]
		data, ok, tooLarge := writeAllCount(t, ms, maxSize)
		if maxSize >= 1024 {
			require.Zero(t, tooLarge)
		}
		checkOutput(t, data, ok, maxSize, tooLarge == 0)
	}
}

func TestWriterChunkSizes(t *testing.T) {
	rng := rand.New(rand.NewPCG(3, 4))
	ms := randMetrics(rng, 2000)
	for _, maxSize := range []int{1, 16, 100, 1000, 10000, 1 << 20} {
		data, ok, tooLarge := writeAllCount(t, ms, maxSize)
		checkOutput(t, data, ok, maxSize, tooLarge == 0)
	}
}

func TestWriterValueTypes(t *testing.T) {
	tests := []struct {
		name string
		v    float64
		want pb.ValueType
	}{
		{"zero", 0, pb.ValueType_Zero},
		{"negative zero", math.Copysign(0, -1), pb.ValueType_Zero},
		{"small integer", 1, pb.ValueType_Sint64},
		{"negative integer", -300, pb.ValueType_Sint64},
		{"half", 1.5, pb.ValueType_Float64},
		{"tenth", 0.1, pb.ValueType_Float64},
		{"2^40", 1 << 40, pb.ValueType_Sint64},
		{"2^53+2", 1<<53 + 2, pb.ValueType_Sint64},
		{"2^54", 1 << 54, pb.ValueType_Sint64},
		{"2^55", 1 << 55, pb.ValueType_Float64},
		{"2^63", 1 << 63, pb.ValueType_Float64},
		{"-2^63", -(1 << 63), pb.ValueType_Float64},
		{"-2^63+2^11", -(1 << 63) + 1<<11, pb.ValueType_Float64},
		{"infinity", math.Inf(1), pb.ValueType_Float64},
		{"nan", math.NaN(), pb.ValueType_Float64},
		{"max float64", math.MaxFloat64, pb.ValueType_Float64},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, typ := range []pb.MetricType{pb.MetricType_Count, pb.MetricType_MergeableGauge} {
				m := written{Metric: Metric{Name: "m"}, Type: typ, Value: tt.v}
				data, _ := writeAll(t, []written{m}, 1024)
				var r Reader
				require.NoError(t, r.ReadPayload(bufio.NewReader(bytes.NewReader(data)), 1024))
				require.True(t, r.NextMetric())
				assert.Equal(t, tt.want, r.ValueType())
				require.True(t, r.NextPoint())
				assert.Equal(t, valueBits(tt.v), math.Float64bits(r.Value()))
			}
		})
	}
}

func TestWriterSketchValueType(t *testing.T) {
	tests := []struct {
		name          string
		sum, min, max float64
		want          pb.ValueType
	}{
		{"zeros", 0, 0, 0, pb.ValueType_Zero},
		{"zeros with a negative zero", 0, math.Copysign(0, -1), 0, pb.ValueType_Zero},
		{"integers", 10, 1, 5, pb.ValueType_Sint64},
		{"one fraction", 10.5, 1, 5, pb.ValueType_Float64},
		{"one wide value", 10, 1, 0.1, pb.ValueType_Float64},
		{"one negative zero", 10, math.Copysign(0, -1), 5, pb.ValueType_Sint64},
		{"one long integer", 10, 1, 1 << 55, pb.ValueType_Sint64},
		{"long integers", 1 << 55, 1 << 55, 1 << 56, pb.ValueType_Float64},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := written{Metric: Metric{Name: "m"}, Type: pb.MetricType_Sketch,
				Sum: tt.sum, Min: tt.min, Max: tt.max, Cnt: 3, Keys: []int32{1, 2}, Cnts: []uint32{1, 2}}
			data, _ := writeAll(t, []written{m}, 1024)
			var r Reader
			require.NoError(t, r.ReadPayload(bufio.NewReader(bytes.NewReader(data)), 1024))
			require.True(t, r.NextMetric())
			assert.Equal(t, tt.want, r.ValueType())
			checkWritten(t, data, []written{m}, 1024)
		})
	}
}

func TestWriterTooLarge(t *testing.T) {
	small := written{Metric: Metric{Name: "a"}, Type: pb.MetricType_Count, Value: 1}
	large := written{Metric: Metric{Name: strings.Repeat("x", 100)}, Type: pb.MetricType_Count, Value: 1}
	maxSize := encodedSize(t, []written{small, small, small})

	var buf bytes.Buffer
	w, err := NewWriter(&buf, maxSize, 0)
	require.NoError(t, err)

	require.ErrorIs(t, large.write(w), ErrMetricTooLarge)
	require.NoError(t, w.Flush())
	assert.Zero(t, buf.Len(), "nothing is written for a metric that is too large")

	require.NoError(t, small.write(w))
	require.ErrorIs(t, large.write(w), ErrMetricTooLarge)
	require.NoError(t, small.write(w))
	require.NoError(t, w.Flush())
	checkOutput(t, buf.Bytes(), []written{small, small}, maxSize, false)
}

func TestWriterFlushesFullChunk(t *testing.T) {
	m := written{Metric: Metric{Name: "a"}, Type: pb.MetricType_Count, Value: 1}
	maxSize := encodedSize(t, []written{m, m})
	var buf bytes.Buffer
	w, err := NewWriter(&buf, maxSize, 0)
	require.NoError(t, err)
	require.NoError(t, m.write(w))
	assert.Zero(t, buf.Len())
	require.NoError(t, m.write(w))
	assert.NotZero(t, buf.Len(), "a chunk that reaches the maximum size is written")
	n := buf.Len()
	require.NoError(t, w.Flush())
	assert.Equal(t, n, buf.Len(), "Flush of an empty chunk writes nothing")
}

func TestWriterDictionaries(t *testing.T) {
	key := Metric{
		Name:       "m",
		ClientTags: []string{"a:1", "b:2"},
		TaggerTags: []string{"b:2", "c:3"},
		Resources:  []Resource{{"host", "h"}, {"device", "h"}},
		Origin:     OriginInfo{10, 11, 12},
	}
	ms := []written{
		{Metric: key, Type: pb.MetricType_Count, Value: 1},
		{Metric: key, Type: pb.MetricType_MergeableGauge, Value: 2},
		{Metric: key, Type: pb.MetricType_Count, Value: 3},
	}
	ms[2].ClientTags = []string{"b:2", "a:1"} // another order is another tagset
	ms[2].Origin = OriginInfo{math.MaxUint32, 0, 1}
	data, _ := writeAll(t, ms, 1<<20)
	cs := chunks(t, data)
	require.Len(t, cs, 1)

	var md pb.MetricData
	require.NoError(t, md.UnmarshalVT(cs[0]))
	assert.Equal(t, dict("m"), md.DictNameStr)
	assert.Equal(t, dict("a:1", "b:2", "c:3"), md.DictTagStr)
	assert.Equal(t, []int64{2, 1, 1, 2, 2, 1, 2, 2, -1}, md.DictTagsets)
	assert.Equal(t, dict("host", "h", "device"), md.DictResourceStr)
	assert.Equal(t, []int64{2}, md.DictResourceLen)
	assert.Equal(t, []int32{10, 11, 12, -1, 0, 1}, md.DictOriginInfo)
	assert.Equal(t, []int64{1, 0, 1}, md.OriginInfoRefs)
	assert.Equal(t, []int64{1, 0, 0}, md.NameRefs)
	assert.Equal(t, []int64{1, 0, 2}, md.TagsetRefs)
	checkWritten(t, data, ms, 1<<20)
}

// withTagsetIDs returns ms with ids for their tagsets, the same for equal tags,
// whether client or tagger.
func withTagsetIDs(ms []written) []written {
	ids := map[string]uint32{}
	id := func(tags []string) uint32 {
		k := fmt.Sprintf("%q", tags)
		if _, ok := ids[k]; !ok {
			ids[k] = uint32(len(ids) + 1)
		}
		return ids[k]
	}
	out := slices.Clone(ms)
	for i := range out {
		out[i].ClientTagset = id(out[i].ClientTags)
		out[i].TaggerTagset = id(out[i].TaggerTags)
	}
	return out
}

// maxTagsetID returns the largest tagset id of ms.
func maxTagsetID(ms []written) uint32 {
	var id uint32
	for i := range ms {
		id = max(id, ms[i].ClientTagset, ms[i].TaggerTagset)
	}
	return id
}

func TestWriterTagsetIDs(t *testing.T) {
	rng := rand.New(rand.NewPCG(7, 8))
	ms := randMetrics(rng, 2000)
	for _, maxSize := range []int{100, 1000, 10000, 1 << 20} {
		want, _ := writeAll(t, ms, maxSize)
		got, _ := writeAll(t, withTagsetIDs(ms), maxSize)
		require.Equal(t, want, got, "chunk size %d", maxSize)
	}
}

func TestWriterTagsetIDsTrusted(t *testing.T) {
	a := written{Metric: Metric{Name: "m", ClientTags: []string{"a"}, ClientTagset: 1}, Type: pb.MetricType_Count, Value: 1}
	b := a
	b.ClientTags = []string{"b"}
	b.TaggerTags, b.TaggerTagset = []string{"c"}, 1
	maxSize := encodedSize(t, []written{a, a})

	var buf bytes.Buffer
	w, err := NewWriter(&buf, maxSize, 1)
	require.NoError(t, err)
	require.NoError(t, a.write(w))
	// the tags of id 1 are those of a in this chunk
	require.NoError(t, b.write(w))
	// and those of b in the next one
	require.NoError(t, b.write(w))
	require.NoError(t, w.Flush())
	want := []written{a, a, b}
	want[1].TaggerTags = []string{"a"}
	want[2].TaggerTags = []string{"b"}
	checkWritten(t, buf.Bytes(), want, maxSize)

	// and those of b after Reset
	buf.Reset()
	w.Reset(&buf)
	require.NoError(t, a.write(w))
	w.Reset(&buf)
	require.NoError(t, b.write(w))
	require.NoError(t, w.Flush())
	checkWritten(t, buf.Bytes(), want[2:], 1<<20)
}

func TestWriterDoesNotRetain(t *testing.T) {
	// strings borrowed from a buffer that is overwritten, as Reader's are
	buf := []byte("aaaa:1bbbb:2")
	borrow := func(lo, hi int) string { return unsafe.String(&buf[lo], hi-lo) }
	tags := []string{borrow(0, 6), borrow(6, 12)}
	res := []Resource{{borrow(0, 4), borrow(6, 10)}}
	m := Metric{Name: borrow(0, 4), ClientTags: tags, TaggerTags: tags, Resources: res}

	var out bytes.Buffer
	w, err := NewWriter(&out, 1<<20, 0)
	require.NoError(t, err)
	require.NoError(t, w.Count(&m, 1))
	want := []written{{Metric: Metric{
		Name: "aaaa", ClientTags: []string{"aaaa:1", "bbbb:2"}, TaggerTags: []string{"aaaa:1", "bbbb:2"},
		Resources: []Resource{{"aaaa", "bbbb"}},
	}, Type: pb.MetricType_Count, Value: 1}}

	copy(buf, "ccccc:3dddd:")
	tags[0], tags[1] = "x", "y"
	res[0] = Resource{"z", "z"}
	m2 := Metric{Name: borrow(0, 4), ClientTags: []string{borrow(0, 6)}}
	require.NoError(t, w.Count(&m2, 2))
	want = append(want, written{Metric: Metric{Name: "cccc", ClientTags: []string{"ccccc:"}},
		Type: pb.MetricType_Count, Value: 2})

	// the strings of the first metric are still found in the dictionaries
	want = append(want, want[0])
	want[2].Value = 3
	require.NoError(t, w.Count(&want[2].Metric, 3))

	require.NoError(t, w.Flush())
	checkWritten(t, out.Bytes(), want, 1<<20)
	cs := chunks(t, out.Bytes())
	require.Len(t, cs, 1)
	var md pb.MetricData
	require.NoError(t, md.UnmarshalVT(cs[0]))
	assert.Equal(t, dict("aaaa", "cccc"), md.DictNameStr)
	assert.Equal(t, dict("aaaa:1", "bbbb:2", "ccccc:"), md.DictTagStr)
	assert.Equal(t, dict("aaaa", "bbbb"), md.DictResourceStr)
	assert.Equal(t, []int64{1, 1, -1}, md.TagsetRefs)
}

type failingWriter struct {
	err   error
	calls int
}

func (f *failingWriter) Write([]byte) (int, error) {
	f.calls++
	return 0, f.err
}

func TestWriterErrors(t *testing.T) {
	for _, size := range []int{0, -1, MaxMetricData + 1} {
		_, err := NewWriter(io.Discard, size, 0)
		assert.Error(t, err, "size %d", size)
	}

	var buf bytes.Buffer
	w, err := NewWriter(&buf, 1<<20, 0)
	require.NoError(t, err)
	m := Metric{Name: "m"}
	assert.Error(t, w.Sketch(&m, 0, 0, 0, 1, []int32{1}, nil))
	assert.Error(t, w.Sketch(&m, 0, 0, 0, 1, []int32{maxSketchKey + 1}, []uint32{1}))
	assert.Error(t, w.Sketch(&m, 0, 0, 0, 1, []int32{-maxSketchKey - 1}, []uint32{1}))
	require.NoError(t, w.Flush())
	assert.Zero(t, buf.Len(), "rejected metrics are not written")

	fail := &failingWriter{err: errors.New("disk full")}
	w.Reset(fail)
	require.NoError(t, w.Count(&m, 1))
	require.ErrorIs(t, w.Flush(), fail.err)
	calls := fail.calls
	require.ErrorIs(t, w.Count(&m, 1), fail.err, "the output error is sticky")
	require.ErrorIs(t, w.Flush(), fail.err)
	assert.Equal(t, calls, fail.calls)

	w.Reset(&buf)
	require.NoError(t, w.Count(&m, 1))
	require.NoError(t, w.Flush())
	checkWritten(t, buf.Bytes(), []written{{Metric: m, Type: pb.MetricType_Count, Value: 1}}, 1<<20)
}

func TestWriterResetDiscardsChunk(t *testing.T) {
	var a, b bytes.Buffer
	w, err := NewWriter(&a, 1<<20, 0)
	require.NoError(t, err)
	m1 := written{Metric: Metric{Name: "one", ClientTags: []string{"t"}}, Type: pb.MetricType_Count, Value: 1}
	m2 := written{Metric: Metric{Name: "two"}, Type: pb.MetricType_Count, Value: 2}
	require.NoError(t, m1.write(w))
	w.Reset(&b)
	require.NoError(t, m2.write(w))
	require.NoError(t, w.Flush())
	assert.Zero(t, a.Len())
	checkWritten(t, b.Bytes(), []written{m2}, 1<<20)
}

func TestWriterAllocs(t *testing.T) {
	rng := rand.New(rand.NewPCG(5, 6))
	ms := randMetrics(rng, 1000)
	// each new resource set of a chunk allocates its key
	for i := range ms {
		ms[i].Resources = nil
	}
	w, err := NewWriter(io.Discard, 4096, 0)
	require.NoError(t, err)
	writeMetrics := func() {
		for i := range ms {
			if err := ms[i].write(w); err != nil && !errors.Is(err, ErrMetricTooLarge) {
				t.Fatal(err)
			}
		}
		if err := w.Flush(); err != nil {
			t.Fatal(err)
		}
	}
	writeMetrics()
	assert.Zero(t, testing.AllocsPerRun(10, writeMetrics))
}
