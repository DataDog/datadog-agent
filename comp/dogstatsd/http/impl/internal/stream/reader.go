// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package stream

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strings"

	"google.golang.org/protobuf/encoding/protowire"

	"github.com/DataDog/datadog-agent/comp/dogstatsd/constants"
	pb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/dogstatsdhttp"
)

// ErrMalformed is wrapped by all errors reporting an invalid payload.
var ErrMalformed = errors.New("malformed metric data")

// ErrMessageTooLarge reports a metricData message that exceeds the maximum message
// size.
var ErrMessageTooLarge = errors.New("message too large")

func malformed(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrMalformed, fmt.Sprintf(format, args...))
}

func tooLarge(size uint64, limit uint64) error {
	return fmt.Errorf("%w: %w: %d bytes exceed %d", ErrMalformed, ErrMessageTooLarge, size, limit)
}

// Resource is an element of a resource set.
type Resource struct {
	Type, Name string
}

// OriginInfo identifies the product, category and service a metric comes from.
type OriginInfo struct {
	Product, Category, Service uint32
}

// Region of a column, in bytes
type Region struct {
	off, len uint32
}

// Reader decodes the metrics of a Payload message.
//
// ReadPayload reads a message into a buffer owned by the reader, then each
// call to NextMetric advances to the next metric, and each call to NextPoint
// to the next point of the metric. NextMetric skips the points left unread.
// Strings returned by the reader point into the buffer, and, like indices and
// slices owned by the reader, are valid until the next ReadPayload or Clear.
// The zero value is ready to use.
type Reader struct {
	metricData []byte
	cols       [numCols][]byte
	decoders   [numCols]decoder // unread part of each column
	names      []string
	tags       []string
	tagsets    TagsetDict
	resStrs    []string
	resSets    ResourceDict
	srcTypes   []string
	origins    []OriginInfo // origin 0 is all zeros
	err        error

	// refs of the current metric
	name, tagsRef, ctagsRef, resRef, srcTypeRef, originRef int64

	// the current metric
	metricType pb.MetricType
	valueType  pb.ValueType
	card       pb.TagCardinality
	interval   uint64
	numPoints  uint64
	pointsLeft uint64

	// the current point
	ts            int64
	value         float64 // count, rate and gauges
	offset        uint16  // mergeable gauge
	sum, min, max float64 // sketch
	cnt           int64
	numBins       uint32
	keys, cnts    Region
}

// Clear drops the current message, and the references the reader holds to it.
// NextMetric returns false until the next ReadPayload.
func (r *Reader) Clear() {
	r.err = nil
	r.cols = [numCols][]byte{}
	r.decoders = [numCols]decoder{}
	// drop the references to the previous message
	clear(r.names)
	clear(r.tags)
	clear(r.resStrs)
	clear(r.srcTypes)
	r.names, r.tags, r.srcTypes = r.names[:0], r.tags[:0], r.srcTypes[:0]
	r.origins = r.origins[:0]
	r.resStrs = r.resStrs[:0]
	r.resSets.reset()
	r.tagsets.reset()
	r.name, r.tagsRef, r.ctagsRef, r.resRef, r.srcTypeRef, r.originRef = 0, 0, 0, 0, 0, 0
	r.pointsLeft, r.ts = 0, 0
}

// init starts decoding r.metricData.
func (r *Reader) init() error {
	data := r.metricData
	var seen [numCols]bool
	for b := data; len(b) > 0; {
		field, typ, n := protowire.ConsumeTag(b)
		if n < 0 || !field.IsValid() {
			return malformed("bad field tag")
		}
		b = b[n:]
		var col Column
		if int(field) < len(fieldCols) {
			col = fieldCols[field]
		}
		if col == 0 {
			// unknown fields are skipped
			if n = protowire.ConsumeFieldValue(field, typ, b); n < 0 {
				return malformed("bad field %d with wire type %d", field, typ)
			}
			b = b[n:]
			continue
		}
		if typ != protowire.BytesType {
			return malformed("column %v with wire type %d", col, typ)
		}
		if seen[col] {
			return malformed("duplicate column %v", col)
		}
		seen[col] = true
		v, n := protowire.ConsumeBytes(b)
		if n < 0 {
			return malformed("column %v exceeds the message", col)
		}
		r.cols[col] = v
		b = b[n:]
	}
	for i := range r.cols {
		r.decoders[i] = decoder{b: r.cols[i]}
	}

	var err error
	if r.names, err = readDict(r.names, ColDictName, r.cols[ColDictName]); err != nil {
		return err
	}
	if r.tags, err = readDict(r.tags, ColDictTags, r.cols[ColDictTags]); err != nil {
		return err
	}
	if r.srcTypes, err = readDict(r.srcTypes, ColDictSourceTypeName, r.cols[ColDictSourceTypeName]); err != nil {
		return err
	}
	if err := r.readTagsets(); err != nil {
		return err
	}
	if err := r.readOrigins(); err != nil {
		return err
	}
	return r.readResources()
}

// readOrigins decodes the origin info dictionary. Elements are int32 on the
// wire, and are read back as the uint32 they were written from.
func (r *Reader) readOrigins() error {
	r.origins = append(r.origins, OriginInfo{})
	d := decoder{b: r.cols[ColDictOriginInfo]}
	for !d.empty() {
		var o [3]uint32
		for i := range o {
			o[i] = uint32(d.uvarint())
		}
		if d.bad {
			return malformed("truncated origin info %d in %v", len(r.origins), ColDictOriginInfo)
		}
		r.origins = append(r.origins, OriginInfo{o[0], o[1], o[2]})
	}
	return nil
}

// readDict decodes a string dictionary, with the empty string at index 0.
func readDict(dst []string, col Column, b []byte) ([]string, error) {
	dst = append(dst, "")
	d := decoder{b: b}
	for !d.empty() {
		dst = append(dst, d.string(d.uvarint()))
		if d.bad {
			return nil, malformed("truncated string in %v", col)
		}
	}
	return dst, nil
}

// readTagsets decodes the tagset dictionary, and checks its tag indices.
func (r *Reader) readTagsets() error {
	col := r.cols[ColDictTagsets]
	tagsets, refs := countTagsets(col)
	ts := &r.tagsets
	ts.ids = slices.Grow(ts.ids, refs)
	ts.tags = slices.Grow(ts.tags, refs)
	ts.end = slices.Grow(ts.end, tagsets+1)
	d := decoder{b: col}
	ts.end = append(ts.end, 0)
	for !d.empty() {
		n := d.varint()
		if d.bad || n < 0 || n > int64(len(d.b)) {
			return malformed("bad length of tagset %d", len(ts.end))
		}
		id := int64(0)
		for range n {
			id += d.varint()
			if d.bad || id < 0 || id >= int64(len(r.tags)) {
				return malformed("bad tag index in tagset %d", len(ts.end))
			}
			if tag := r.tags[id]; !strings.HasPrefix(tag, constants.CardinalityTagPrefix) {
				ts.ids = append(ts.ids, uint32(id))
				ts.tags = append(ts.tags, tag)
			}
		}
		ts.end = append(ts.end, len(ts.ids))
	}
	return nil
}

// countTagsets returns the number of tagsets and tag references in a tagset
// dictionary, counting up to the first malformed tagset.
func countTagsets(col []byte) (tagsets, refs int) {
	d := decoder{b: col}
	for !d.empty() {
		n := d.varint()
		if d.bad || n < 0 || n > int64(len(d.b)) {
			break
		}
		d.skipVarints(uint64(n))
		if d.bad {
			break
		}
		tagsets++
		refs += int(n)
	}
	return tagsets, refs
}

func (r *Reader) readResources() error {
	var err error
	if r.resStrs, err = readDict(r.resStrs, ColDictResourceStr, r.cols[ColDictResourceStr]); err != nil {
		return err
	}
	strs := r.resStrs
	lens := decoder{b: r.cols[ColDictResourceLen]}
	types := decoder{b: r.cols[ColDictResourceType]}
	names := decoder{b: r.cols[ColDictResourceName]}
	rs := &r.resSets
	rs.end = append(rs.end, 0)
	for !lens.empty() {
		n := lens.uvarint()
		if lens.bad || n > uint64(len(types.b)) || n > uint64(len(names.b)) {
			return malformed("bad length of resource set %d", len(rs.end))
		}
		typ, name := int64(0), int64(0)
		for range n {
			typ += types.varint()
			name += names.varint()
			if types.bad || names.bad || typ < 0 || typ >= int64(len(strs)) || name < 0 || name >= int64(len(strs)) {
				return malformed("bad resource in resource set %d", len(rs.end))
			}
			rs.resources = append(rs.resources, Resource{strs[typ], strs[name]})
		}
		rs.end = append(rs.end, len(rs.resources))
	}
	if !types.empty() || !names.empty() {
		return malformed("trailing resources")
	}
	return nil
}

// NextMetric advances to the next metric, and reports whether there is one. It
// returns false at the end of the message or on an error, which Err reports.
// After an error, NextMetric and NextPoint return false, and nothing else but
// Err may be used until a ReadPayload succeeds.
func (r *Reader) NextMetric() bool {
	for r.pointsLeft > 0 {
		if !r.NextPoint() {
			return false
		}
	}
	if r.err != nil {
		return false
	}
	if r.decoders[ColTypes].empty() {
		for c := ColTypes; c < numCols; c++ {
			if !r.decoders[c].empty() {
				r.err = malformed("trailing data in %v", c)
				return false
			}
		}
		return false
	}
	r.err = r.next()
	return r.err == nil
}

// NextPoint advances to the next point of the current metric, and reports
// whether there is one. It returns false after the last point or on an error,
// which Err reports. After an error, NextMetric and NextPoint return false, and
// nothing else but Err may be used until a ReadPayload succeeds.
func (r *Reader) NextPoint() bool {
	if r.err != nil || r.pointsLeft == 0 {
		return false
	}
	r.err = r.nextPoint()
	return r.err == nil
}

// Err returns the error that stopped NextMetric or NextPoint, or nil at the
// end of a valid message.
func (r *Reader) Err() error {
	return r.err
}

func (r *Reader) next() error {
	t := r.decoders[ColTypes].uvarint()
	if r.decoders[ColTypes].bad {
		return malformed("truncated %v", ColTypes)
	}
	r.metricType = pb.MetricType(t & typeMetricMask)
	r.valueType = pb.ValueType(t & typeValueMask)
	r.card = pb.TagCardinality(t & typeCardMask)
	switch r.metricType {
	case pb.MetricType_Count, pb.MetricType_Rate, pb.MetricType_Gauge, pb.MetricType_MergeableGauge, pb.MetricType_Sketch:
	default:
		return malformed("unsupported metric type %v", r.metricType)
	}
	switch r.card {
	case pb.TagCardinality_Unset, pb.TagCardinality_None, pb.TagCardinality_Low, pb.TagCardinality_Orch, pb.TagCardinality_High:
	default:
		r.card = pb.TagCardinality_Unset
	}
	switch r.valueType {
	case pb.ValueType_Zero, pb.ValueType_Sint64, pb.ValueType_Float32, pb.ValueType_Float64:
	default:
		return malformed("unsupported value type %#x", int32(r.valueType))
	}

	if err := r.ref(ColNameRefs, &r.name, len(r.names)); err != nil {
		return err
	}
	if err := r.ref(ColTagsetRefs, &r.tagsRef, r.tagsets.Len()); err != nil {
		return err
	}
	if err := r.ref(ColContainerTagsetRefs, &r.ctagsRef, r.tagsets.Len()); err != nil {
		return err
	}
	if err := r.ref(ColResourcesRefs, &r.resRef, r.resSets.Len()); err != nil {
		return err
	}
	if err := r.ref(ColSourceTypeNameRefs, &r.srcTypeRef, len(r.srcTypes)); err != nil {
		return err
	}
	if err := r.ref(ColOriginInfoRefs, &r.originRef, len(r.origins)); err != nil {
		return err
	}

	r.interval = 0
	if r.HasColumn(ColIntervals) {
		r.interval = r.decoders[ColIntervals].uvarint()
		if r.decoders[ColIntervals].bad {
			return malformed("truncated %v", ColIntervals)
		}
	}
	r.numPoints = 1
	if r.HasColumn(ColNumPoints) {
		r.numPoints = r.decoders[ColNumPoints].uvarint()
		if r.decoders[ColNumPoints].bad {
			return malformed("truncated %v", ColNumPoints)
		}
	}
	// each point takes at least one byte of timestamps, which keeps the
	// number of points bounded by the size of the message
	maxPoints := uint64(1)
	if r.HasColumn(ColTimestamps) {
		maxPoints = uint64(len(r.decoders[ColTimestamps].b))
	}
	if r.numPoints > maxPoints {
		return malformed("%d points exceed %v", r.numPoints, ColTimestamps)
	}
	r.pointsLeft = r.numPoints
	return nil
}

func (r *Reader) nextPoint() error {
	r.pointsLeft--
	if r.HasColumn(ColTimestamps) {
		r.ts += r.decoders[ColTimestamps].varint()
	}

	r.value, r.offset = 0, 0
	r.sum, r.min, r.max, r.cnt, r.numBins = 0, 0, 0, 0, 0
	r.keys, r.cnts = Region{}, Region{}
	switch r.metricType {
	case pb.MetricType_MergeableGauge:
		r.value = r.readValue()
		off := r.decoders[ColValsUint64].uvarint()
		if off > math.MaxUint16 {
			return malformed("bad gauge offset %d", off)
		}
		r.offset = uint16(off)
	case pb.MetricType_Count, pb.MetricType_Rate, pb.MetricType_Gauge:
		r.value = r.readValue()
	case pb.MetricType_Sketch:
		r.sum = r.readValue()
		r.min = r.readValue()
		r.max = r.readValue()
		r.cnt = r.decoders[ColValsSint64].varint()
		n := r.decoders[ColSketchNumBins].uvarint()
		if n > math.MaxUint32 {
			return malformed("bad number of sketch bins %d", n)
		}
		r.numBins = uint32(n)
		r.keys = r.skip(ColSketchBinKeys, r.numBins)
		r.cnts = r.skip(ColSketchBinCnts, r.numBins)
	}

	for c := ColTimestamps; c < numCols; c++ {
		if r.decoders[c].bad {
			return malformed("truncated %v", c)
		}
	}
	return nil
}

// ref reads the next reference of column c into last, and checks that it is
// below limit. Absent columns are all zeros.
func (r *Reader) ref(c Column, last *int64, limit int) error {
	if r.HasColumn(c) {
		*last += r.decoders[c].varint()
		if r.decoders[c].bad {
			return malformed("truncated %v", c)
		}
	}
	if *last < 0 || *last >= int64(limit) {
		return malformed("%v reference %d out of range", c, *last)
	}
	return nil
}

func (r *Reader) readValue() float64 {
	switch r.valueType {
	case pb.ValueType_Sint64:
		return float64(r.decoders[ColValsSint64].varint())
	case pb.ValueType_Float32:
		return float64(r.decoders[ColValsFloat32].float32())
	case pb.ValueType_Float64:
		return r.decoders[ColValsFloat64].float64()
	}
	return 0
}

// skip skips n varints of a column, returning the region they occupy.
func (r *Reader) skip(c Column, n uint32) Region {
	d := &r.decoders[c]
	off := len(r.cols[c]) - len(d.b)
	return Region{uint32(off), uint32(d.skipVarints(uint64(n)))}
}

// maxSketchKey bounds the keys of the agent's DDSketch, which are symmetric
// around zero, with the outermost keys standing for infinities.
const maxSketchKey = math.MaxInt16

// The metric accessors return the fields of the current metric, and are valid
// after NextMetric returns true. The point accessors return the fields of the
// current point, and are valid after NextPoint returns true.

// Type returns the type of the current metric.
func (r *Reader) Type() pb.MetricType {
	return r.metricType
}

// ValueType returns the value type of the current metric. Values are returned
// as float64 whatever their value type.
func (r *Reader) ValueType() pb.ValueType {
	return r.valueType
}

// Cardinality returns the tagger cardinality of the current metric. Reserved
// cardinalities read as Unset.
func (r *Reader) Cardinality() pb.TagCardinality {
	return r.card
}

// NameRef returns the name index of the current metric.
func (r *Reader) NameRef() uint32 {
	return uint32(r.name)
}

// Name returns the name of the current metric.
func (r *Reader) Name() string {
	return r.names[r.name]
}

// ClientTagsRef returns the tagset reference of the client tags of the
// current metric.
func (r *Reader) ClientTagsRef() uint32 {
	return uint32(r.tagsRef)
}

// TaggerTagsRef returns the tagset reference of the tagger tags of the
// current metric.
func (r *Reader) TaggerTagsRef() uint32 {
	return uint32(r.ctagsRef)
}

// ClientTags returns the client tags of the current metric. The slice
// is valid until the next ReadPayload or Clear, and strings are
// borrowed from the internal buffer. Slice must not be modified, and
// strings must to be cloned if retained.
func (r *Reader) ClientTags() []string {
	return r.DictTagsetTags(uint32(r.tagsRef))
}

// TaggerTags returns the tagger tags of the current metric, like ClientTags.
func (r *Reader) TaggerTags() []string {
	return r.DictTagsetTags(uint32(r.ctagsRef))
}

// ResourcesRef returns the resource set reference of the current metric.
func (r *Reader) ResourcesRef() uint32 {
	return uint32(r.resRef)
}

// Resources returns the resource set of the current metric. It must not be
// modified.
func (r *Reader) Resources() []Resource {
	return r.DictResources(uint32(r.resRef))
}

// SourceTypeNameRef returns the source type name index of the current metric.
func (r *Reader) SourceTypeNameRef() uint32 {
	return uint32(r.srcTypeRef)
}

// SourceTypeName returns the source type name of the current metric.
func (r *Reader) SourceTypeName() string {
	return r.srcTypes[r.srcTypeRef]
}

// OriginInfoRef returns the origin info index of the current metric.
func (r *Reader) OriginInfoRef() uint32 {
	return uint32(r.originRef)
}

// OriginInfo returns the origin info of the current metric.
func (r *Reader) OriginInfo() OriginInfo {
	return r.origins[r.originRef]
}

// Interval returns the interval of the current metric.
func (r *Reader) Interval() uint64 {
	return r.interval
}

// NumPoints returns the number of points of the current metric.
func (r *Reader) NumPoints() uint64 {
	return r.numPoints
}

// Timestamp returns the timestamp of the current point.
func (r *Reader) Timestamp() int64 {
	return r.ts
}

// Value returns the value of a count, rate or gauge point.
func (r *Reader) Value() float64 {
	return r.value
}

// GaugeOffset returns the offset of a mergeable gauge point from the window
// start, in milliseconds.
func (r *Reader) GaugeOffset() uint16 {
	return r.offset
}

// SketchSummary returns the summary of a sketch point.
func (r *Reader) SketchSummary() (sum, min, max float64, cnt int64) {
	return r.sum, r.min, r.max, r.cnt
}

// SketchNumBins returns the number of bins of a sketch point.
func (r *Reader) SketchNumBins() int {
	return int(r.numBins)
}

// SketchBins returns the regions of the bin keys and bin counts of a sketch
// point, in ColSketchBinKeys and ColSketchBinCnts. The keys are not checked
// against the range of the agent's sketch keys.
func (r *Reader) SketchBins() (keys, cnts Region) {
	return r.keys, r.cnts
}

// SketchCols appends the bin keys and bin counts of a sketch point to k and n.
// A key outside ±math.MaxInt16, the range of the agent's sketch keys, fails
// with ErrMalformed and leaves k and n unchanged. Counts are truncated to 32
// bits, like protobuf decodes uint32.
func (r *Reader) SketchCols(k []int32, n []uint32) ([]int32, []uint32, error) {
	return r.SketchColsAt(r.keys, r.cnts, int(r.numBins), k, n)
}

// SketchColsAt appends numBins bin keys and bin counts to k and n, like
// SketchCols, from the regions SketchBins returned for any sketch point of the
// message.
func (r *Reader) SketchColsAt(keys, cnts Region, numBins int, k []int32, n []uint32) ([]int32, []uint32, error) {
	kd := decoder{b: r.cols[ColSketchBinKeys][keys.off:][:keys.len]}
	nd := decoder{b: r.cols[ColSketchBinCnts][cnts.off:][:cnts.len]}
	lk, ln := len(k), len(n)
	key := int64(0)
	for range numBins {
		// an in-range key plus a delta that overflows int64 wraps to near
		// math.MinInt64 or math.MaxInt64, far outside the range
		key += kd.varint()
		if key < -maxSketchKey || key > maxSketchKey {
			return k[:lk], n[:ln], malformed("sketch bin key %d out of range", key)
		}
		k = append(k, int32(key))
		n = append(n, uint32(nd.uvarint()))
	}
	return k, n, nil
}

// The dictionary accessors look up references of any metric of the message.

// DictName returns the name with index ref.
func (r *Reader) DictName(ref uint32) string {
	return r.names[ref]
}

// DictTag returns the tag with index id.
func (r *Reader) DictTag(id uint32) string {
	return r.tags[id]
}

// DictNames returns the name dictionary, by index, including the empty name at
// index 0. The slice is valid until the next ReadPayload or Clear, and must not
// be modified.
func (r *Reader) DictNames() []string {
	return r.names
}

// DictTags returns the tag dictionary, by index, including the empty tag at
// index 0. The slice is valid until the next ReadPayload or Clear, and must not
// be modified.
func (r *Reader) DictTags() []string {
	return r.tags
}

// DictTagset returns the tag indices of the tagset with reference ref. The
// slice is valid until the next ReadPayload or Clear, and must not be modified.
func (r *Reader) DictTagset(ref uint32) []uint32 {
	return r.tagsets.Tagset(ref)
}

// DictTagsetTags returns the tags of the tagset with reference ref, like
// DictTagset.
func (r *Reader) DictTagsetTags(ref uint32) []string {
	return r.tagsets.Tags(ref)
}

// DictTagsets returns the tagset dictionary. It is valid until the next
// ReadPayload or Clear, and must not be modified.
func (r *Reader) DictTagsets() *TagsetDict {
	return &r.tagsets
}

// DictResources returns the resource set with reference ref. It must not be
// modified.
func (r *Reader) DictResources(ref uint32) []Resource {
	return r.resSets.Set(ref)
}

// DictResourceSets returns the resource set dictionary. It is valid until the
// next ReadPayload or Clear, and must not be modified.
func (r *Reader) DictResourceSets() *ResourceDict {
	return &r.resSets
}

// DictSourceTypeName returns the source type name with index ref.
func (r *Reader) DictSourceTypeName(ref uint32) string {
	return r.srcTypes[ref]
}

// DictOriginInfo returns the origin info with index ref.
func (r *Reader) DictOriginInfo(ref uint32) OriginInfo {
	return r.origins[ref]
}

// NumNames returns the size of the name dictionary, including the empty name.
func (r *Reader) NumNames() int {
	return len(r.names)
}

// NumTags returns the size of the tag dictionary, including the empty tag.
func (r *Reader) NumTags() int {
	return len(r.tags)
}

// HasColumn reports whether column c is present and not empty.
func (r *Reader) HasColumn(c Column) bool {
	return len(r.cols[c]) > 0
}

// MaxMetricData is the largest metricData the reader decodes.
const MaxMetricData = math.MaxInt32

// ReadPayload reads the next metricData field of a serialized Payload
// from f. Can be called multiple times to read multiple payloads from
// the same source.
//
// A metricData larger than maxSize bytes fails with ErrMessageTooLarge. maxSize is
// capped at MaxMetricData, and a negative maxSize reads as zero.
//
// Returns io.EOF when the stream ends on a payload boundary, and
// io.ErrUnexpectedEOF when it ends inside one.
func (r *Reader) ReadPayload(f *bufio.Reader, maxSize int) error {
	r.Clear()
	maxSize = max(0, min(maxSize, MaxMetricData))

	for {
		tag, err := binary.ReadUvarint(f)
		if err != nil {
			return err
		}
		field, typ := protowire.DecodeTag(tag)
		if !field.IsValid() {
			return malformed("bad payload field number %d", field)
		}

		switch field {
		case payloadMetricData:
			if typ != protowire.BytesType {
				return malformed("metricData with wire type %d", typ)
			}
			r.metricData, err = readBytes(f, r.metricData, maxSize)
			if err != nil {
				return err
			}
			// Stop after reading first MetricData, allows reading
			// multiple payloads from the same file.
			r.err = r.init()
			return r.err

		default:
			var discard uint64
			switch typ {
			case protowire.VarintType:
				if _, err := binary.ReadUvarint(f); err != nil {
					return noEOF(err)
				}
			case protowire.Fixed32Type:
				discard = 4
			case protowire.Fixed64Type:
				discard = 8
			case protowire.BytesType:
				if discard, err = binary.ReadUvarint(f); err != nil {
					return noEOF(err)
				}
			default:
				return malformed("payload field %d with wire type %d", field, typ)
			}
			if discard > math.MaxInt {
				return malformed("payload field %d of %d bytes", field, discard)
			}
			if _, err := f.Discard(int(discard)); err != nil {
				return noEOF(err)
			}
		}
	}
}

// readBytes reads a length-prefixed value of at most maxSize bytes into buf.
func readBytes(f *bufio.Reader, buf []byte, maxSize int) ([]byte, error) {
	size, err := binary.ReadUvarint(f)
	if err != nil {
		return buf[:0], noEOF(err)
	}
	if size > uint64(maxSize) {
		return buf[:0], tooLarge(size, uint64(maxSize))
	}
	buf = slices.Grow(buf[:0], int(size))[:size]
	if _, err := io.ReadFull(f, buf); err != nil {
		return buf[:0], noEOF(err)
	}
	return buf, nil
}

func noEOF(err error) error {
	if err == io.EOF {
		return io.ErrUnexpectedEOF
	}
	return err
}
