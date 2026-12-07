// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package stream

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"unsafe"

	"google.golang.org/protobuf/encoding/protowire"

	pb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/dogstatsdhttp"
)

// Metric is the key of a metric to write.
type Metric struct {
	Name       string
	ClientTags []string
	TaggerTags []string
	// ClientTagset and TaggerTagset identify the tagsets of ClientTags and
	// TaggerTags when nonzero, in one id space: until Reset, metrics with the
	// same id have the same tags, which the writer then encodes once per
	// chunk. Ids are at most the maxTagsetID given to NewWriter.
	ClientTagset, TaggerTagset uint32
	Resources                  []Resource
	Origin                     OriginInfo
}

// ErrMetricTooLarge reports a metric that does not fit in a chunk on its own.
var ErrMetricTooLarge = errors.New("metric too large")

// Writer encodes metrics into a stream of Payload metricData fields, which
// Reader.ReadPayload reads back one at a time.
//
// The writer encodes counts, mergeable gauges and sketches, with one point
// each and without intervals, numPoints, timestamps, source type names, metric
// flags or tag cardinalities. Metrics are encoded in the order they are
// written, with tags in the order they are given. The values of a metric are
// encoded as Zero when they are all zero, as Sint64 when they are integers
// whose varints take at most 8 bytes each on average, and as Float64
// otherwise, so -0 may read back as 0.
//
// Each metricData, a chunk, is at most the size given to NewWriter and has its
// own deduplicated dictionaries. A metric that does not fit in a chunk on its
// own is not written, and fails with ErrMetricTooLarge.
//
// A chunk is written to the output when the next metric does not fit in it,
// when it reaches the maximum size, and on Flush. Each chunk takes several
// writes, so an unbuffered output should be wrapped in a bufio.Writer. An error
// from the output is returned by every later call, until Reset.
//
// The writer does not retain the metrics, slices or strings it is given. A
// Writer is not safe for concurrent use.
type Writer struct {
	out     io.Writer
	maxSize int
	err     error

	cols    [numCols][]byte
	metrics int
	// lens holds the length of each column before the metric being written.
	lens [numCols]int
	// refs holds the refs of the last metric, the base of the delta encoding.
	refs [numRefs]int64

	names, tags, resStrs strDict
	// tagsets maps the encoded tagsets to their refs. Its keys alias the bytes
	// of ColDictTagsets, as the keys of a strDict alias its column.
	tagsets map[string]int64
	// tagsetIDs holds the refs of the tagsets by the ids of Metric, or 0. Its
	// length is fixed by NewWriter.
	tagsetIDs []int64
	// resSets maps the encoded resource sets to their refs.
	resSets map[string]int64
	origins map[OriginInfo]int64

	// scratch buffers
	ids []int64
	key []byte
	hdr [2 * binary.MaxVarintLen64]byte
}

// ref kinds, in the order of refCols
const (
	refName = iota
	refTagset
	refTaggerTagset
	refResources
	refOriginInfo
	numRefs
)

var refCols = [numRefs]Column{
	refName:         ColNameRefs,
	refTagset:       ColTagsetRefs,
	refTaggerTagset: ColContainerTagsetRefs,
	refResources:    ColResourcesRefs,
	refOriginInfo:   ColOriginInfoRefs,
}

// NewWriter returns a writer of chunks of at most maxSize bytes to out, which
// must not be nil. maxSize is the limit the chunks are read back with, at most
// MaxMetricData. maxTagsetID is the largest tagset id of the metrics, which
// the writer holds a table of.
func NewWriter(out io.Writer, maxSize int, maxTagsetID uint32) (*Writer, error) {
	if maxSize <= 0 || maxSize > MaxMetricData {
		return nil, fmt.Errorf("maximum chunk size %d is not in [1, %d]", maxSize, MaxMetricData)
	}
	w := &Writer{
		out:       out,
		maxSize:   maxSize,
		names:     newStrDict(ColDictName),
		tags:      newStrDict(ColDictTags),
		resStrs:   newStrDict(ColDictResourceStr),
		tagsets:   map[string]int64{},
		tagsetIDs: make([]int64, int(maxTagsetID)+1),
		resSets:   map[string]int64{},
		origins:   map[OriginInfo]int64{},
	}
	return w, nil
}

// Count writes a count.
func (w *Writer) Count(m *Metric, value float64) error {
	if w.err != nil {
		return w.err
	}
	var s valueSizes
	s.add(value)
	vt := s.narrowest()
	for {
		w.begin()
		w.writeKey(m, pb.MetricType_Count, vt)
		w.appendValue(vt, value)
		if done, err := w.end(); done {
			return err
		}
	}
}

// MergeableGauge writes a gauge, with the offset of its value from the window
// start in milliseconds.
func (w *Writer) MergeableGauge(m *Metric, value float64, offset uint16) error {
	if w.err != nil {
		return w.err
	}
	var s valueSizes
	s.add(value)
	vt := s.narrowest()
	for {
		w.begin()
		w.writeKey(m, pb.MetricType_MergeableGauge, vt)
		w.appendValue(vt, value)
		w.appendUvarint(ColValsUint64, uint64(offset))
		if done, err := w.end(); done {
			return err
		}
	}
}

// Sketch writes a sketch, with its summary and its bins. Keys are within
// ±math.MaxInt16, and keys and cnts have the same length.
func (w *Writer) Sketch(m *Metric, sum, min, max float64, cnt int64, keys []int32, cnts []uint32) error {
	if w.err != nil {
		return w.err
	}
	if len(keys) != len(cnts) {
		return fmt.Errorf("%d sketch bin keys and %d counts", len(keys), len(cnts))
	}
	for _, k := range keys {
		if k < -maxSketchKey || k > maxSketchKey {
			return fmt.Errorf("sketch bin key %d out of range", k)
		}
	}
	var s valueSizes
	s.add(sum)
	s.add(min)
	s.add(max)
	vt := s.narrowest()
	for {
		w.begin()
		w.writeKey(m, pb.MetricType_Sketch, vt)
		w.appendValue(vt, sum)
		w.appendValue(vt, min)
		w.appendValue(vt, max)
		w.appendVarint(ColValsSint64, cnt)
		w.appendUvarint(ColSketchNumBins, uint64(len(keys)))
		last := int32(0)
		for i, k := range keys {
			w.appendVarint(ColSketchBinKeys, int64(k-last))
			w.appendUvarint(ColSketchBinCnts, uint64(cnts[i]))
			last = k
		}
		if done, err := w.end(); done {
			return err
		}
	}
}

// Flush writes the chunk, unless it is empty.
func (w *Writer) Flush() error {
	if w.err != nil {
		return w.err
	}
	return w.flush()
}

// Reset discards the chunk and the error of the writer, and sets its output,
// which must not be nil.
func (w *Writer) Reset(out io.Writer) {
	w.out = out
	w.err = nil
	w.clear()
}

// begin records the length of the columns before a metric.
func (w *Writer) begin() {
	for c := range w.cols {
		w.lens[c] = len(w.cols[c])
	}
}

// end completes the metric written since begin. It returns false when the
// metric did not fit in the chunk, after writing the chunk without it: the
// metric is then to be written again into the next one. A metric that does not
// fit in an empty chunk is dropped with ErrMetricTooLarge.
func (w *Writer) end() (bool, error) {
	content := 0
	for c := range w.cols {
		content += len(w.cols[c])
	}
	if content+maxOverhead < w.maxSize {
		w.metrics++
		return true, nil
	}
	size := w.size()
	if size > w.maxSize {
		// Truncating undoes the metric in every column, dictionary columns
		// included, but not in the intern maps or the last refs. They disagree
		// with the columns until the chunk is cleared, which both paths below
		// do.
		for c := range w.cols {
			w.cols[c] = w.cols[c][:w.lens[c]]
		}
		if w.metrics == 0 {
			w.clear()
			return true, fmt.Errorf("%w: %d bytes exceed the chunk size %d", ErrMetricTooLarge, size, w.maxSize)
		}
		if err := w.flush(); err != nil {
			return true, err
		}
		return false, nil
	}
	w.metrics++
	if size == w.maxSize {
		return true, w.flush()
	}
	return true, nil
}

// size returns the encoded size of the chunk.
func (w *Writer) size() int {
	n := 0
	for c, b := range w.cols {
		if len(b) > 0 {
			n += colTagSizes[c] + protowire.SizeBytes(len(b))
		}
	}
	return n
}

// flush writes the chunk, if it has metrics, and starts the next one.
func (w *Writer) flush() error {
	if w.metrics == 0 {
		return nil
	}
	h := protowire.AppendTag(w.hdr[:0], payloadMetricData, protowire.BytesType)
	h = protowire.AppendVarint(h, uint64(w.size()))
	_, err := w.out.Write(h)
	for c, b := range w.cols {
		if err != nil {
			break
		}
		if len(b) > 0 {
			h = protowire.AppendTag(h[:0], protowire.Number(colFields[c]), protowire.BytesType)
			h = protowire.AppendVarint(h, uint64(len(b)))
			if _, err = w.out.Write(h); err == nil {
				_, err = w.out.Write(b)
			}
		}
	}
	w.clear()
	if err != nil {
		w.err = err
	}
	return err
}

// clear empties the chunk and its dictionaries.
func (w *Writer) clear() {
	for c := range w.cols {
		w.cols[c] = w.cols[c][:0]
	}
	w.metrics = 0
	w.refs = [numRefs]int64{}
	w.names.clear()
	w.tags.clear()
	w.resStrs.clear()
	clear(w.tagsets)
	clear(w.tagsetIDs)
	clear(w.resSets)
	clear(w.origins)
}

func (w *Writer) writeKey(m *Metric, mt pb.MetricType, vt pb.ValueType) {
	w.appendUvarint(ColTypes, uint64(mt)|uint64(vt))
	w.writeRef(refName, w.names.intern(w, m.Name))
	w.writeRef(refTagset, w.internTagsetID(m.ClientTagset, m.ClientTags))
	w.writeRef(refTaggerTagset, w.internTagsetID(m.TaggerTagset, m.TaggerTags))
	w.writeRef(refResources, w.internResources(m.Resources))
	w.writeRef(refOriginInfo, w.internOrigin(m.Origin))
}

// writeRef delta encodes ref v of kind k.
func (w *Writer) writeRef(k int, v int64) {
	w.appendVarint(refCols[k], v-w.refs[k])
	w.refs[k] = v
}

func (w *Writer) appendUvarint(c Column, v uint64) {
	w.cols[c] = protowire.AppendVarint(w.cols[c], v)
}

func (w *Writer) appendVarint(c Column, v int64) {
	w.cols[c] = protowire.AppendVarint(w.cols[c], protowire.EncodeZigZag(v))
}

// appendValue appends v to the column of value type vt.
func (w *Writer) appendValue(vt pb.ValueType, v float64) {
	switch vt {
	case pb.ValueType_Sint64:
		w.appendVarint(ColValsSint64, int64(v))
	case pb.ValueType_Float64:
		w.cols[ColValsFloat64] = binary.LittleEndian.AppendUint64(w.cols[ColValsFloat64], math.Float64bits(v))
	}
}

// internTagsetID returns the ref of a tagset of the given id, adding it to the
// dictionary unless a tagset of the id is in it.
func (w *Writer) internTagsetID(id uint32, tags []string) int64 {
	if id == 0 {
		return w.internTagset(tags)
	}
	if ref := w.tagsetIDs[id]; ref != 0 {
		return ref
	}
	ref := w.internTagset(tags)
	w.tagsetIDs[id] = ref
	return ref
}

// internTagset returns the ref of a tagset, adding it to the dictionary.
func (w *Writer) internTagset(tags []string) int64 {
	if len(tags) == 0 {
		return 0
	}
	k := protowire.AppendVarint(w.key[:0], protowire.EncodeZigZag(int64(len(tags))))
	last := int64(0)
	for _, t := range tags {
		id := w.tags.intern(w, t)
		k = protowire.AppendVarint(k, protowire.EncodeZigZag(id-last))
		last = id
	}
	w.key = k
	if id, ok := w.tagsets[string(k)]; ok {
		return id
	}
	id := int64(len(w.tagsets) + 1)
	b := w.cols[ColDictTagsets]
	start := len(b)
	b = append(b, k...)
	w.cols[ColDictTagsets] = b
	w.tagsets[unsafe.String(&b[start], len(k))] = id
	return id
}

// internResources returns the ref of a resource set, adding it to the
// dictionary.
func (w *Writer) internResources(rs []Resource) int64 {
	if len(rs) == 0 {
		return 0
	}
	w.ids = w.ids[:0]
	k := w.key[:0]
	for _, r := range rs {
		t, n := w.resStrs.intern(w, r.Type), w.resStrs.intern(w, r.Name)
		w.ids = append(w.ids, t, n)
		k = protowire.AppendVarint(protowire.AppendVarint(k, uint64(t)), uint64(n))
	}
	w.key = k
	if id, ok := w.resSets[string(k)]; ok {
		return id
	}
	id := int64(len(w.resSets) + 1)
	w.resSets[string(k)] = id
	w.appendUvarint(ColDictResourceLen, uint64(len(rs)))
	var lt, ln int64
	for i := 0; i < len(w.ids); i += 2 {
		t, n := w.ids[i], w.ids[i+1]
		w.appendVarint(ColDictResourceType, t-lt)
		w.appendVarint(ColDictResourceName, n-ln)
		lt, ln = t, n
	}
	return id
}

// internOrigin returns the ref of an origin info, adding it to the dictionary.
// Elements are int32 on the wire, so those above math.MaxInt32 are encoded as
// negative numbers, as protobuf encodes them.
func (w *Writer) internOrigin(o OriginInfo) int64 {
	if o == (OriginInfo{}) {
		return 0
	}
	if id, ok := w.origins[o]; ok {
		return id
	}
	id := int64(len(w.origins) + 1)
	w.origins[o] = id
	for _, v := range [3]uint32{o.Product, o.Category, o.Service} {
		w.appendUvarint(ColDictOriginInfo, uint64(int64(int32(v))))
	}
	return id
}

// strDict interns strings into a string dictionary column, with the empty
// string at index 0. The keys of idx alias the bytes of the column, which are
// not modified until the dictionary is cleared.
type strDict struct {
	col Column
	idx map[string]int64
}

func newStrDict(c Column) strDict {
	return strDict{col: c, idx: map[string]int64{}}
}

// intern returns the index of s in the dictionary, adding it.
func (d *strDict) intern(w *Writer, s string) int64 {
	if s == "" {
		return 0
	}
	if id, ok := d.idx[s]; ok {
		return id
	}
	id := int64(len(d.idx) + 1)
	b := protowire.AppendVarint(w.cols[d.col], uint64(len(s)))
	start := len(b)
	b = append(b, s...)
	w.cols[d.col] = b
	d.idx[unsafe.String(&b[start], len(s))] = id
	return id
}

func (d *strDict) clear() {
	clear(d.idx)
}

// valueSizes accumulates the encoded size of values in Sint64, to pick the
// value type of a metric.
type valueSizes struct {
	n       int
	sint    int
	nonZero bool
	noSint  bool
}

func (s *valueSizes) add(v float64) {
	s.n++
	if v != 0 {
		s.nonZero = true
	}
	// int64 conversion is exact only in [-2^63, 2^63)
	if v == math.Trunc(v) && v >= -(1<<63) && v < 1<<63 {
		s.sint += protowire.SizeVarint(protowire.EncodeZigZag(int64(v)))
	} else {
		s.noSint = true
	}
}

// narrowest returns Zero when the values are all zero, Sint64 when they are
// integers that take no more bytes than in Float64, and Float64 otherwise.
func (s *valueSizes) narrowest() pb.ValueType {
	switch {
	case !s.nonZero:
		return pb.ValueType_Zero
	case !s.noSint && s.sint <= 8*s.n:
		return pb.ValueType_Sint64
	}
	return pb.ValueType_Float64
}

// colTagSizes holds the size of the tag of each column, and maxOverhead bounds
// the size of the column tags and lengths of any chunk.
var colTagSizes, maxOverhead = func() ([numCols]int, int) {
	var sizes [numCols]int
	overhead := 0
	for c := Column(1); c < numCols; c++ {
		sizes[c] = protowire.SizeTag(protowire.Number(colFields[c]))
		overhead += sizes[c] + protowire.SizeVarint(MaxMetricData)
	}
	return sizes, overhead
}()
