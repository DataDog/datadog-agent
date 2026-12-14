// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package transform

import (
	"encoding/hex"
	"math"
	"strconv"
	"strings"

	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"
	semconv "go.opentelemetry.io/otel/semconv/v1.17.0"

	"github.com/DataDog/datadog-agent/pkg/proto/pbgo/trace/idx"
	"github.com/DataDog/datadog-agent/pkg/trace/config"
	"github.com/DataDog/datadog-agent/pkg/trace/log"
	"github.com/DataDog/datadog-agent/pkg/trace/semantics"
)

// IdxSpanSamplingTags holds the tags of a span converted by OtelSpanToIdxSpanWithConvertedFields
// that the trace-agent OTLP receiver reads to make sampling decisions, with the values that
// OtelSpanToDDSpan sets in the span Meta. The idx span may hold a different value for them: when
// a numeric attribute has the same key, the idx span holds the number instead of the tag.
type IdxSpanSamplingTags struct {
	// DecisionMaker is the _dd.p.dm tag.
	DecisionMaker string
	// Tracestate is the w3c.tracestate tag.
	Tracestate string
	// HasSamplingPriority reports whether the span carried a numeric _sampling_priority_v1 metric.
	HasSamplingPriority bool
}

// OtelSpanToIdxSpanWithConvertedFields converts an OTel span to a Datadog idx span whose strings are
// stored in strings. It is meant for the trace-agent OTLP receiver only, and isn't a stable API.
//
// The result is equivalent to converting the output of OtelSpanToDDSpan with the trace API's
// pb-to-idx conversion: env, version, component and span.kind are set as span fields instead of
// attributes, the other string tags are string attributes and the numeric tags are double
// attributes, and span events and links are native idx events and links. The trace ID is not part
// of an idx span; the caller sets the full 128-bit trace ID of otelspan on the trace chunk.
//
// It also records in fields, when not nil, the span values that are promoted to the trace chunk and
// tracer payload, the way the trace API's pb-to-idx conversion does for each span of a chunk: the
// sampling priority of the span replaces fields.SamplingPriority when the span has one, and the
// env, app version, hostname, git commit SHA, sampling mechanism, APM mode and origin are only set
// if fields doesn't have them yet. When fields is non-nil, callers must initialize it with
// idx.NewSpanConvertedFields() (not a zero value, whose SamplingPriority 0 means PriorityAutoDrop)
// and reconcile root sampling priority after each span via idx.RootSamplingMergeState. The trace ID
// fields are also left to the caller. It also returns the sampling tags of the span. traceIDHex is
// the hex-encoded trace ID of otelspan, which callers converting several spans of a trace can
// compute once, or empty to have it computed.
func OtelSpanToIdxSpanWithConvertedFields(
	otelspan ptrace.Span,
	otelres pcommon.Resource,
	lib pcommon.InstrumentationScope,
	conf *config.AgentConfig,
	strings *idx.StringTable,
	fields *idx.SpanConvertedFields,
	traceIDHex string,
) (*idx.InternalSpan, IdxSpanSamplingTags) {
	isTopLevel, topLevelByKind := otelSpanTopLevel(otelspan, conf)
	spanAccessor := semantics.NewOTelSpanAccessor(otelspan.Attributes(), otelres.Attributes())
	numAttrs := otelspan.Attributes().Len() + otelres.Attributes().Len() + lib.Attributes().Len() + extraAttrEstimate(lib)
	sink := idxSpanSink{
		strings: strings,
		span: &idx.Span{
			SpanID:     OTelSpanIDToUint64(otelspan.SpanID()),
			ParentID:   OTelSpanIDToUint64(otelspan.ParentSpanID()),
			Attributes: make(map[uint32]*idx.AnyValue, numAttrs),
		},
		slabSize: numAttrs,
	}
	start, duration := convertOTelSpanMinimal(&sink, otelspan, otelres, lib, isTopLevel, topLevelByKind, conf, spanAccessor, OTelSpanTagKeys{})
	sink.span.Start = uint64(start)
	sink.span.Duration = uint64(duration)
	convertOTelSpanFull(&sink, otelspan, otelres, lib, conf, spanAccessor, traceIDHex, &sink)
	return sink.finish(fields)
}

// Bounds for shared slab chunks in IdxSpanConverter. Keeping chunks small limits memory
// pinned if a single trace from a large ResourceSpans is retained after other traces are dropped.
const (
	maxValueSlabChunk = 128
	maxSpanSlabChunk  = 64
)

// IdxSpanConverter converts the spans of a single OTLP ResourceSpans into idx spans, reusing
// the sink, bounded value/span slabs, and pre-resolved resource/scope attribute metadata across
// spans. It is not safe for concurrent use.
type IdxSpanConverter struct {
	otelres        pcommon.Resource
	lib            pcommon.InstrumentationScope
	conf           *config.AgentConfig
	remainingSpans int
	batchMode      bool
	topLevelByKind bool

	spanSlab []idx.Span
	sink     idxSpanSink
	resCache idxResourceCache
	scCache  idxScopeCache
}

// NewIdxSpanConverter prepares a converter for numSpans spans belonging to otelres.
func NewIdxSpanConverter(
	otelres pcommon.Resource,
	conf *config.AgentConfig,
	strings *idx.StringTable,
	numSpans int,
) *IdxSpanConverter {
	c := &IdxSpanConverter{
		otelres:        otelres,
		conf:           conf,
		remainingSpans: numSpans,
		batchMode:      numSpans > 1,
		topLevelByKind: conf.HasFeature("enable_otlp_compute_top_level_by_span_kind"),
		sink: idxSpanSink{
			strings: strings,
		},
	}
	// Only pre-resolve resource attributes when more than one span will reuse them.
	if c.batchMode && otelres.Attributes().Len() > 0 {
		c.resCache.init(otelres)
		c.sink.resCache = &c.resCache
	}
	return c
}

// SetScope sets the current InstrumentationScope for subsequent ConvertSpan calls.
// scopeSpansLen is the number of spans in this ScopeSpans.
func (c *IdxSpanConverter) SetScope(lib pcommon.InstrumentationScope, scopeSpansLen int) {
	c.lib = lib
	if scopeSpansLen > 1 {
		c.scCache.init(lib, !c.conf.HasFeature("disable_otel_scope_convention"))
		c.sink.scopeCache = &c.scCache
	} else {
		c.sink.scopeCache = nil
	}
}

// ConvertSpan converts otelspan into an idx span and updates fields (if non-nil).
func (c *IdxSpanConverter) ConvertSpan(
	otelspan ptrace.Span,
	fields *idx.SpanConvertedFields,
	traceIDHex string,
) (*idx.InternalSpan, IdxSpanSamplingTags) {
	isTopLevel := false
	if c.topLevelByKind {
		spanKind := otelspan.Kind()
		isTopLevel = otelspan.ParentSpanID() == pcommon.NewSpanIDEmpty() || spanKind == ptrace.SpanKindServer || spanKind == ptrace.SpanKindConsumer
	}
	spanAccessor := semantics.NewOTelSpanAccessor(otelspan.Attributes(), c.otelres.Attributes())
	numAttrs := otelspan.Attributes().Len() + c.otelres.Attributes().Len() + c.lib.Attributes().Len() + extraAttrEstimate(c.lib)

	sp := c.allocSpan()
	sp.SpanID = OTelSpanIDToUint64(otelspan.SpanID())
	sp.ParentID = OTelSpanIDToUint64(otelspan.ParentSpanID())
	sp.Attributes = make(map[uint32]*idx.AnyValue, numAttrs)

	c.sink.resetForSpan(sp, numAttrs, c.batchMode)
	start, duration := convertOTelSpanMinimal(&c.sink, otelspan, c.otelres, c.lib, isTopLevel, c.topLevelByKind, c.conf, spanAccessor, OTelSpanTagKeys{})
	sp.Start = uint64(start)
	sp.Duration = uint64(duration)
	convertOTelSpanFull(&c.sink, otelspan, c.otelres, c.lib, c.conf, spanAccessor, traceIDHex, &c.sink)
	return c.sink.finish(fields)
}

func (c *IdxSpanConverter) allocSpan() *idx.Span {
	if !c.batchMode {
		return &idx.Span{}
	}
	if len(c.spanSlab) == cap(c.spanSlab) {
		chunk := min(max(c.remainingSpans, 1), maxSpanSlabChunk)
		c.spanSlab = make([]idx.Span, 0, chunk)
	}
	c.remainingSpans--
	c.spanSlab = append(c.spanSlab, idx.Span{})
	return &c.spanSlab[len(c.spanSlab)-1]
}

type idxPreResolvedAttr struct {
	key         string
	val         string
	keyRef      uint32
	valRef      uint32
	interned    bool
	promotedIdx int8
	isSpecial   bool
}

type idxResourceCache struct {
	attrs []idxPreResolvedAttr
}

func (rc *idxResourceCache) init(otelres pcommon.Resource) {
	rc.attrs = make([]idxPreResolvedAttr, 0, otelres.Attributes().Len())
	otelres.Attributes().Range(func(k string, v pcommon.Value) bool {
		mappedKey := GetDDKeyForOTLPAttribute(k)
		if mappedKey == "" {
			return true
		}
		var val string
		if v.Type() == pcommon.ValueTypeStr {
			val = v.Str()
		} else {
			val = v.AsString()
		}
		rc.attrs = append(rc.attrs, idxPreResolvedAttr{
			key:         mappedKey,
			val:         val,
			promotedIdx: int8(promotedIndex(mappedKey)),
			isSpecial:   mappedKey == "analytics.event",
		})
		return true
	})
}

type idxScopeCache struct {
	scopeConventionGateEnabled bool
	name                       string
	version                    string
	nameInterned               bool
	nameRef                    uint32
	scopeNameKeyRef            uint32
	libNameKeyRef              uint32
	verInterned                bool
	verRef                     uint32
	scopeVerKeyRef             uint32
	libVerKeyRef               uint32
	attrs                      []idxPreResolvedAttr
}

func (sc *idxScopeCache) init(lib pcommon.InstrumentationScope, scopeConventionGateEnabled bool) {
	sc.scopeConventionGateEnabled = scopeConventionGateEnabled
	sc.name = lib.Name()
	sc.version = lib.Version()
	sc.nameInterned = false
	sc.verInterned = false
	sc.attrs = sc.attrs[:0]
	if lib.Attributes().Len() > 0 {
		if cap(sc.attrs) < lib.Attributes().Len() {
			sc.attrs = make([]idxPreResolvedAttr, 0, lib.Attributes().Len())
		}
		lib.Attributes().Range(func(k string, v pcommon.Value) bool {
			var val string
			if v.Type() == pcommon.ValueTypeStr {
				val = v.Str()
			} else {
				val = v.AsString()
			}
			sc.attrs = append(sc.attrs, idxPreResolvedAttr{
				key:         k,
				val:         val,
				promotedIdx: int8(promotedIndex(k)),
			})
			return true
		})
	}
}

// Indexes of the promoted tags in idxSpanSink.
const (
	promotedEnv = iota
	promotedVersion
	promotedComponent
	promotedSpanKind
	numPromoted
)

// IsIdxPromotedKey reports whether k is one of the span tags that the conversions to idx spans
// set as span fields (env, version, component and span.kind) instead of attributes.
func IsIdxPromotedKey(k string) bool {
	return promotedIndex(k) >= 0
}

// promotedIndex returns the index of k in idxSpanSink's promoted tags, or -1 if k is not promoted.
// The promoted tags are the ones the pb-to-idx conversion sets as idx span fields.
func promotedIndex(k string) int {
	switch k {
	case "env":
		return promotedEnv
	case "version":
		return promotedVersion
	case "component":
		return promotedComponent
	case "span.kind":
		return promotedSpanKind
	}
	return -1
}

type promotedMeta struct {
	value string
	ok    bool
}

// idxSpanSink is a spanSink that builds an idx span. It stores the pb Meta and Metrics in a single
// idx attribute map, where a Metrics value takes precedence over a Meta value with the same key,
// as in the pb-to-idx conversion. To keep the pb span model visible to the conversion, it keeps
// the Meta values hidden by a Metrics value in shadowMeta, and the promoted Meta values (which
// become span fields) in promoted. Metrics with a promoted key are dropped by the pb-to-idx
// conversion, but their presence is kept in promotedMetrics since the conversion can read it.
// MetaStruct values take precedence over both Meta and Metrics in the idx span, as in the pb-to-idx
// conversion. They are kept in metaStruct and only set as bytes attributes by finish, so that the
// Meta and Metrics reads made during the conversion are not affected by them.
type idxSpanSink struct {
	strings *idx.StringTable
	span    *idx.Span

	svcVal, nameVal, resourceVal, typeVal string
	err                                   int32

	// lastKey and lastRef are the last key looked up and its string ref, 0 if
	// it isn't in the string table: the conversion often reads a key and then
	// sets it, which saves hashing the key twice.
	lastKey string
	lastRef uint32

	// otelTraceIDRef caches the string-table ref of "otel.trace_id" on first use.
	otelTraceIDRef uint32

	promoted        [numPromoted]promotedMeta
	promotedMetrics [numPromoted]bool
	shadowMeta      map[string]string
	metaStruct      map[string][]byte

	resCache   *idxResourceCache
	scopeCache *idxScopeCache

	// The attribute values are allocated from these slabs, rather than one by
	// one, to save two allocations per attribute.
	batchMode   bool
	slabSize    int
	values      []idx.AnyValue
	stringRefs  []idx.AnyValue_StringValueRef
	doubles     []idx.AnyValue_DoubleValue
	bools       []idx.AnyValue_BoolValue
	ints        []idx.AnyValue_IntValue
	arrays      []idx.AnyValue_ArrayValue
	arrayValues []idx.ArrayValue
}

// extraAttrEstimate returns the approximate number of attributes the conversion adds beyond the
// span, resource, and scope attributes (otel.trace_id, otel.status_code, top-level/measured, and
// scope/library name and version).
func extraAttrEstimate(lib pcommon.InstrumentationScope) int {
	extra := 4
	if lib.Name() != "" {
		extra += 2
	}
	if lib.Version() != "" {
		extra += 2
	}
	return extra
}

func (s *idxSpanSink) resetForSpan(sp *idx.Span, numAttrs int, batchMode bool) {
	s.span = sp
	s.batchMode = batchMode
	s.svcVal = ""
	s.nameVal = ""
	s.resourceVal = ""
	s.typeVal = ""
	s.err = 0
	s.promoted = [numPromoted]promotedMeta{}
	s.promotedMetrics = [numPromoted]bool{}
	s.shadowMeta = nil
	s.metaStruct = nil
	if batchMode {
		s.slabSize = min(max(numAttrs, 64), maxValueSlabChunk)
	} else {
		s.slabSize = numAttrs
	}
}

// keyRef adds the key k to the string table and returns its ref.
func (s *idxSpanSink) keyRef(k string) uint32 {
	if s.lastRef != 0 && k == s.lastKey {
		return s.lastRef
	}
	ref := s.strings.Add(k)
	s.lastKey, s.lastRef = k, ref
	return ref
}

// newStringValue returns a new string attribute value of the string ref.
func (s *idxSpanSink) newStringValue(ref uint32) *idx.AnyValue {
	if len(s.stringRefs) == cap(s.stringRefs) {
		s.stringRefs = make([]idx.AnyValue_StringValueRef, 0, s.slabSize)
	}
	s.stringRefs = append(s.stringRefs, idx.AnyValue_StringValueRef{StringValueRef: ref})
	v := s.newValue()
	v.Value = &s.stringRefs[len(s.stringRefs)-1]
	return v
}

// newDoubleValue returns a new double attribute value of v.
func (s *idxSpanSink) newDoubleValue(v float64) *idx.AnyValue {
	if len(s.doubles) == cap(s.doubles) {
		s.doubles = make([]idx.AnyValue_DoubleValue, 0, max(s.slabSize/4, 4))
	}
	s.doubles = append(s.doubles, idx.AnyValue_DoubleValue{DoubleValue: v})
	value := s.newValue()
	value.Value = &s.doubles[len(s.doubles)-1]
	return value
}

// newBoolValue returns a new bool attribute value of v.
func (s *idxSpanSink) newBoolValue(v bool) *idx.AnyValue {
	if len(s.bools) == cap(s.bools) {
		n := 4
		if s.batchMode {
			n = 16
		}
		s.bools = make([]idx.AnyValue_BoolValue, 0, n)
	}
	s.bools = append(s.bools, idx.AnyValue_BoolValue{BoolValue: v})
	value := s.newValue()
	value.Value = &s.bools[len(s.bools)-1]
	return value
}

// newIntValue returns a new int attribute value of v.
func (s *idxSpanSink) newIntValue(v int64) *idx.AnyValue {
	if len(s.ints) == cap(s.ints) {
		n := 4
		if s.batchMode {
			n = 16
		}
		s.ints = make([]idx.AnyValue_IntValue, 0, n)
	}
	s.ints = append(s.ints, idx.AnyValue_IntValue{IntValue: v})
	value := s.newValue()
	value.Value = &s.ints[len(s.ints)-1]
	return value
}

// newArrayValue returns a new array attribute value of arr.
func (s *idxSpanSink) newArrayValue(arr *idx.ArrayValue) *idx.AnyValue {
	if len(s.arrays) == cap(s.arrays) {
		n := 4
		if s.batchMode {
			n = 8
		}
		s.arrays = make([]idx.AnyValue_ArrayValue, 0, n)
	}
	s.arrays = append(s.arrays, idx.AnyValue_ArrayValue{ArrayValue: arr})
	value := s.newValue()
	value.Value = &s.arrays[len(s.arrays)-1]
	return value
}

// newArrayVal returns a new idx.ArrayValue from the slab.
func (s *idxSpanSink) newArrayVal(values []*idx.AnyValue) *idx.ArrayValue {
	if len(s.arrayValues) == cap(s.arrayValues) {
		n := 4
		if s.batchMode {
			n = 8
		}
		s.arrayValues = make([]idx.ArrayValue, 0, n)
	}
	s.arrayValues = append(s.arrayValues, idx.ArrayValue{Values: values})
	return &s.arrayValues[len(s.arrayValues)-1]
}

// newValue returns a new empty attribute value.
func (s *idxSpanSink) newValue() *idx.AnyValue {
	if len(s.values) == cap(s.values) {
		s.values = make([]idx.AnyValue, 0, s.slabSize)
	}
	s.values = append(s.values, idx.AnyValue{})
	return &s.values[len(s.values)-1]
}

var _ spanSink = (*idxSpanSink)(nil)

func (s *idxSpanSink) service() string      { return s.svcVal }
func (s *idxSpanSink) setService(v string)  { s.svcVal = v }
func (s *idxSpanSink) name() string         { return s.nameVal }
func (s *idxSpanSink) setName(v string)     { s.nameVal = v }
func (s *idxSpanSink) resource() string     { return s.resourceVal }
func (s *idxSpanSink) setResource(v string) { s.resourceVal = v }
func (s *idxSpanSink) spanType() string     { return s.typeVal }
func (s *idxSpanSink) setSpanType(v string) { s.typeVal = v }
func (s *idxSpanSink) setError(v int32)     { s.err = v }

// lookup returns the string-table ref and attribute of k, without adding k to the string table.
func (s *idxSpanSink) lookup(k string) (uint32, *idx.AnyValue, bool) {
	ref := s.strings.Lookup(k)
	s.lastKey, s.lastRef = k, ref
	if ref == 0 && k != "" {
		return 0, nil, false
	}
	v, ok := s.span.Attributes[ref]
	return ref, v, ok
}

func (s *idxSpanSink) meta(k string) (string, bool) {
	if i := promotedIndex(k); i >= 0 {
		return s.promoted[i].value, s.promoted[i].ok
	}
	_, v, ok := s.lookup(k)
	if !ok {
		return "", false
	}
	switch v := v.Value.(type) {
	case *idx.AnyValue_StringValueRef:
		return s.strings.Get(v.StringValueRef), true
	case *idx.AnyValue_DoubleValue:
		if m, ok := s.shadowMeta[k]; ok {
			return m, true
		}
	}
	return "", false
}

func (s *idxSpanSink) setMeta(k, v string) {
	if i := promotedIndex(k); i >= 0 {
		s.promoted[i] = promotedMeta{value: v, ok: true}
		return
	}
	ref := s.keyRef(k)
	if cur, ok := s.span.Attributes[ref]; ok {
		switch cur := cur.Value.(type) {
		case *idx.AnyValue_StringValueRef:
			cur.StringValueRef = s.strings.Add(v)
			return
		case *idx.AnyValue_DoubleValue:
			// The Metrics value takes precedence in the idx span.
			if s.shadowMeta == nil {
				s.shadowMeta = make(map[string]string, 1)
			}
			s.shadowMeta[k] = v
			return
		}
	}
	s.span.Attributes[ref] = s.newStringValue(s.strings.Add(v))
}

func (s *idxSpanSink) setMetaIfEmpty(k, v string) {
	if i := promotedIndex(k); i >= 0 {
		if s.metaStruct != nil {
			if _, ok := s.metaStruct[k]; ok {
				return
			}
		}
		if s.promoted[i].value == "" {
			s.promoted[i] = promotedMeta{value: v, ok: true}
		}
		return
	}
	if s.metaStruct != nil {
		if _, ok := s.metaStruct[k]; ok {
			return
		}
	}
	ref := s.keyRef(k)
	if cur, ok := s.span.Attributes[ref]; ok {
		switch cur := cur.Value.(type) {
		case *idx.AnyValue_StringValueRef:
			if cur.StringValueRef == 0 {
				cur.StringValueRef = s.strings.Add(v)
			}
			return
		case *idx.AnyValue_DoubleValue:
			if s.shadowMeta == nil {
				s.shadowMeta = make(map[string]string, 1)
				s.shadowMeta[k] = v
			} else if s.shadowMeta[k] == "" {
				s.shadowMeta[k] = v
			}
			return
		}
	}
	s.span.Attributes[ref] = s.newStringValue(s.strings.Add(v))
}

func (s *idxSpanSink) setMetaRef(k string, keyRef, valRef uint32) {
	if cur, ok := s.span.Attributes[keyRef]; ok {
		switch cur := cur.Value.(type) {
		case *idx.AnyValue_StringValueRef:
			cur.StringValueRef = valRef
			return
		case *idx.AnyValue_DoubleValue:
			if s.shadowMeta == nil {
				s.shadowMeta = make(map[string]string, 1)
			}
			s.shadowMeta[k] = s.strings.Get(valRef)
			return
		}
	}
	s.span.Attributes[keyRef] = s.newStringValue(valRef)
}

func (s *idxSpanSink) setTraceIDAttr(traceID pcommon.TraceID) {
	if s.otelTraceIDRef == 0 {
		s.otelTraceIDRef = s.strings.Add("otel.trace_id")
	}
	var buf [32]byte
	hex.Encode(buf[:], traceID[:])
	valRef := s.strings.AddBytes(buf[:])
	s.setMetaRef("otel.trace_id", s.otelTraceIDRef, valRef)
}

func (s *idxSpanSink) applyScopeMeta() {
	sc := s.scopeCache
	if sc.name != "" {
		if !sc.nameInterned {
			sc.nameRef = s.strings.Add(sc.name)
			if sc.scopeConventionGateEnabled {
				sc.scopeNameKeyRef = s.strings.Add(string(semconv.OtelScopeNameKey))
			}
			sc.libNameKeyRef = s.strings.Add(string(semconv.OtelLibraryNameKey))
			sc.nameInterned = true
		}
		if sc.scopeConventionGateEnabled {
			s.setMetaRef(string(semconv.OtelScopeNameKey), sc.scopeNameKeyRef, sc.nameRef)
		}
		s.setMetaRef(string(semconv.OtelLibraryNameKey), sc.libNameKeyRef, sc.nameRef)
	}
	if sc.version != "" {
		if !sc.verInterned {
			sc.verRef = s.strings.Add(sc.version)
			if sc.scopeConventionGateEnabled {
				sc.scopeVerKeyRef = s.strings.Add(string(semconv.OtelScopeVersionKey))
			}
			sc.libVerKeyRef = s.strings.Add(string(semconv.OtelLibraryVersionKey))
			sc.verInterned = true
		}
		if sc.scopeConventionGateEnabled {
			s.setMetaRef(string(semconv.OtelScopeVersionKey), sc.scopeVerKeyRef, sc.verRef)
		}
		s.setMetaRef(string(semconv.OtelLibraryVersionKey), sc.libVerKeyRef, sc.verRef)
	}
}

func (s *idxSpanSink) applyScopeAttrs() {
	attrs := s.scopeCache.attrs
	for i := range attrs {
		sa := &attrs[i]
		if sa.promotedIdx >= 0 {
			s.promoted[sa.promotedIdx] = promotedMeta{value: sa.val, ok: true}
			continue
		}
		if !sa.interned {
			sa.keyRef = s.strings.Add(sa.key)
			sa.valRef = s.strings.Add(sa.val)
			sa.interned = true
		}
		s.setMetaRef(sa.key, sa.keyRef, sa.valRef)
	}
}

func (s *idxSpanSink) applyResourceAttrs() {
	attrs := s.span.Attributes
	resAttrs := s.resCache.attrs
	for i := range resAttrs {
		ra := &resAttrs[i]
		if ra.isSpecial {
			if _, ok := s.metric(ra.key); ok {
				continue
			}
			if s.hasMetaStruct(ra.key) {
				continue
			}
			if cur, _ := s.meta(ra.key); cur != "" {
				continue
			}
			setMetaOTLPIfEmpty(s, ra.key, ra.val)
			continue
		}
		if ra.promotedIdx >= 0 {
			if s.promotedMetrics[ra.promotedIdx] {
				continue
			}
			if s.metaStruct != nil {
				if _, ok := s.metaStruct[ra.key]; ok {
					continue
				}
			}
			if s.promoted[ra.promotedIdx].value == "" {
				s.promoted[ra.promotedIdx] = promotedMeta{value: ra.val, ok: true}
			}
			continue
		}
		if s.metaStruct != nil {
			if _, ok := s.metaStruct[ra.key]; ok {
				continue
			}
		}
		if !ra.interned {
			ra.keyRef = s.strings.Add(ra.key)
			if cur, ok := attrs[ra.keyRef]; ok {
				if sv, isStr := cur.Value.(*idx.AnyValue_StringValueRef); isStr && sv.StringValueRef == 0 {
					ra.valRef = s.strings.Add(ra.val)
					ra.interned = true
					sv.StringValueRef = ra.valRef
				}
				continue
			}
			ra.valRef = s.strings.Add(ra.val)
			ra.interned = true
			attrs[ra.keyRef] = s.newStringValue(ra.valRef)
			continue
		}
		if cur, ok := attrs[ra.keyRef]; ok {
			if sv, isStr := cur.Value.(*idx.AnyValue_StringValueRef); isStr && sv.StringValueRef == 0 {
				sv.StringValueRef = ra.valRef
			}
			continue
		}
		attrs[ra.keyRef] = s.newStringValue(ra.valRef)
	}
}

func (s *idxSpanSink) metric(k string) (float64, bool) {
	if i := promotedIndex(k); i >= 0 {
		return 0, s.promotedMetrics[i]
	}
	_, v, ok := s.lookup(k)
	if !ok {
		return 0, false
	}
	if d, ok := v.Value.(*idx.AnyValue_DoubleValue); ok {
		return d.DoubleValue, true
	}
	return 0, false
}

func (s *idxSpanSink) setMetric(k string, v float64) {
	if i := promotedIndex(k); i >= 0 {
		s.promotedMetrics[i] = true
		return
	}
	ref := s.keyRef(k)
	if cur, ok := s.span.Attributes[ref]; ok {
		switch cur := cur.Value.(type) {
		case *idx.AnyValue_DoubleValue:
			cur.DoubleValue = v
			return
		case *idx.AnyValue_StringValueRef:
			// Keep the Meta value visible to the conversion, behind the Metrics value.
			if s.shadowMeta == nil {
				s.shadowMeta = make(map[string]string, 1)
			}
			s.shadowMeta[k] = s.strings.Get(cur.StringValueRef)
		}
	}
	s.span.Attributes[ref] = s.newDoubleValue(v)
}

func (s *idxSpanSink) hasMetaStruct(k string) bool {
	if s.metaStruct == nil {
		return false
	}
	_, ok := s.metaStruct[k]
	return ok
}

func (s *idxSpanSink) setMetaStruct(k string, v []byte) {
	if s.metaStruct == nil {
		s.metaStruct = make(map[string][]byte, 1)
	}
	s.metaStruct[k] = v
	// Remove k from Meta. A Metrics value of k is kept.
	if i := promotedIndex(k); i >= 0 {
		s.promoted[i] = promotedMeta{}
		return
	}
	if ref, cur, ok := s.lookup(k); ok {
		switch cur.Value.(type) {
		case *idx.AnyValue_StringValueRef:
			delete(s.span.Attributes, ref)
		case *idx.AnyValue_DoubleValue:
			delete(s.shadowMeta, k)
		}
	}
}

func (s *idxSpanSink) setEvents(events ptrace.SpanEventSlice) {
	s.span.Events = s.otelSpanEventsToIdx(events)
}

func (s *idxSpanSink) setLinks(links ptrace.SpanLinkSlice) {
	s.span.Links = s.otelSpanLinksToIdx(links)
}

// idxMetaAccessor adapts the Meta of an idxSpanSink to a semantics.Accessor without interface dispatch.
type idxMetaAccessor struct{ s *idxSpanSink }

func (a idxMetaAccessor) GetString(key string) string {
	v, _ := a.s.meta(key)
	return v
}
func (a idxMetaAccessor) GetInt64(string) (int64, bool)     { return 0, false }
func (a idxMetaAccessor) GetFloat64(string) (float64, bool) { return 0, false }

// idxMetricsAccessor adapts the Metrics of an idxSpanSink to a semantics.Accessor without interface dispatch.
type idxMetricsAccessor struct{ s *idxSpanSink }

func (a idxMetricsAccessor) GetString(string) string               { return "" }
func (a idxMetricsAccessor) GetFloat64(key string) (float64, bool) { return a.s.metric(key) }
func (a idxMetricsAccessor) GetInt64(key string) (int64, bool) {
	v, ok := a.s.metric(key)
	if !ok {
		return 0, false
	}
	i := int64(v)
	if float64(i) != v || math.IsInf(v, 0) || math.IsNaN(v) {
		return 0, false
	}
	return i, true
}

// finish sets the remaining idx span fields, updates fields (when non-nil) with the promoted
// chunk/payload values, and returns the idx span and its sampling tags.
func (s *idxSpanSink) finish(fields *idx.SpanConvertedFields) (*idx.InternalSpan, IdxSpanSamplingTags) {
	sp := s.span
	sp.ServiceRef = s.strings.Add(s.svcVal)
	sp.NameRef = s.strings.Add(s.nameVal)
	sp.ResourceRef = s.strings.Add(s.resourceVal)
	sp.TypeRef = s.strings.Add(s.typeVal)
	sp.Error = s.err > 0

	reg := semantics.DefaultRegistry()
	meta := idxMetaAccessor{s}

	// The promoted fields are looked up like the pb-to-idx conversion does.
	sp.EnvRef = s.strings.Add(semantics.LookupString(reg, meta, semantics.ConceptDDEnv))
	sp.VersionRef = s.strings.Add(semantics.LookupString(reg, meta, semantics.ConceptDDVersion))
	sp.ComponentRef = s.strings.Add(semantics.LookupString(reg, meta, semantics.ConceptComponent))
	sp.Kind = IdxSpanKind(semantics.LookupString(reg, meta, semantics.ConceptSpanKind))

	var tags IdxSpanSamplingTags
	if p, ok := semantics.LookupFloat64(reg, idxMetricsAccessor{s}, semantics.ConceptSamplingPriority); ok {
		tags.HasSamplingPriority = true
		if fields != nil {
			fields.SamplingPriority = int32(p)
		}
	}
	dm := semantics.LookupString(reg, meta, semantics.ConceptDDDecisionMaker)
	tags.DecisionMaker = dm
	tags.Tracestate, _ = s.meta("w3c.tracestate")

	if fields != nil {
		if fields.EnvRef == 0 && sp.EnvRef != 0 {
			fields.EnvRef = sp.EnvRef
		}
		if fields.AppVersionRef == 0 && sp.VersionRef != 0 {
			fields.AppVersionRef = sp.VersionRef
		}
		if fields.HostnameRef == 0 {
			if v := semantics.LookupString(reg, meta, semantics.ConceptDDHostname); v != "" {
				fields.HostnameRef = s.strings.Add(v)
			}
		}
		if fields.GitCommitShaRef == 0 {
			if v := semantics.LookupString(reg, meta, semantics.ConceptDDGitCommitSHA); v != "" {
				fields.GitCommitShaRef = s.strings.Add(v)
			}
		}
		// The first non-zero decision maker of the chunk wins. Mechanism 0 ("-0") is the tracer's
		// startup fallback and is indistinguishable from unset, so a later real decision replaces it.
		if dm != "" && fields.SamplingMechanism == 0 {
			dmCut, _ := strings.CutPrefix(dm, "-")
			if samplingMechanism, err := strconv.ParseUint(dmCut, 10, 32); err != nil {
				log.Debugf("Found invalid sampling mechanism %s: %v, Decision maker will be ignored", dmCut, err)
			} else {
				fields.SamplingMechanism = uint32(samplingMechanism)
			}
		}
		if fields.APMModeRef == 0 {
			if v := semantics.LookupString(reg, meta, semantics.ConceptDDAPMMode); v != "" {
				fields.APMModeRef = s.strings.Add(v)
			}
		}
		if fields.OriginRef == 0 {
			if v := semantics.LookupString(reg, meta, semantics.ConceptDDOrigin); v != "" {
				fields.OriginRef = s.strings.Add(v)
			}
		}
	}

	for k, v := range s.metaStruct {
		if promotedIndex(k) >= 0 {
			// Promoted tags are dropped from the attributes by the pb-to-idx conversion.
			continue
		}
		sp.Attributes[s.strings.Add(k)] = &idx.AnyValue{Value: &idx.AnyValue_BytesValue{BytesValue: v}}
	}
	return idx.NewInternalSpan(s.strings, sp), tags
}

// IdxSpanKind returns the idx span kind of the Datadog span.kind tag value k. A missing or unknown
// kind is internal, as the OTel specification says. The pb-to-idx conversion uses it too.
func IdxSpanKind(k string) idx.SpanKind {
	switch k {
	case "server":
		return idx.SpanKind_SPAN_KIND_SERVER
	case "client":
		return idx.SpanKind_SPAN_KIND_CLIENT
	case "producer":
		return idx.SpanKind_SPAN_KIND_PRODUCER
	case "consumer":
		return idx.SpanKind_SPAN_KIND_CONSUMER
	default:
		return idx.SpanKind_SPAN_KIND_INTERNAL
	}
}

// otelSpanEventsToIdx converts OTel span events into idx span events, like OTelSpanEventsToDD.
func (s *idxSpanSink) otelSpanEventsToIdx(events ptrace.SpanEventSlice) []*idx.SpanEvent {
	n := events.Len()
	backing := make([]idx.SpanEvent, n)
	idxEvents := make([]*idx.SpanEvent, n)
	for i := 0; i < n; i++ {
		e := events.At(i)
		ev := &backing[i]
		ev.Time = uint64(e.Timestamp())
		ev.NameRef = s.strings.Add(e.Name())
		if attrLen := e.Attributes().Len(); attrLen > 0 {
			ev.Attributes = make(map[uint32]*idx.AnyValue, attrLen)
			e.Attributes().Range(func(k string, v pcommon.Value) bool {
				s.setIdxEventAttribute(ev.Attributes, k, v)
				return true
			})
		}
		idxEvents[i] = ev
	}
	return idxEvents
}

// setIdxEventAttribute sets the OTel attribute k=v in the idx span event attributes, with the same
// rules as setEventAttribute.
func (s *idxSpanSink) setIdxEventAttribute(attrs map[uint32]*idx.AnyValue, k string, v pcommon.Value) {
	switch v.Type() {
	case pcommon.ValueTypeStr, pcommon.ValueTypeBool, pcommon.ValueTypeInt, pcommon.ValueTypeDouble:
		attrs[s.strings.Add(k)] = s.idxScalar(v)
	case pcommon.ValueTypeBytes:
		attrs[s.strings.Add(k)] = s.newStringValue(s.strings.Add(v.AsString()))
	case pcommon.ValueTypeSlice:
		sl := v.Slice()
		if arr, ok := s.idxEventAttributeArray(sl); ok {
			attrs[s.strings.Add(k)] = s.newArrayValue(arr)
			return
		}
		for i := 0; i < sl.Len(); i++ {
			s.setIdxEventAttribute(attrs, k+"."+strconv.Itoa(i), sl.At(i))
		}
	case pcommon.ValueTypeMap:
		v.Map().Range(func(mk string, mv pcommon.Value) bool {
			s.setIdxEventAttribute(attrs, k+"."+mk, mv)
			return true
		})
	}
}

// idxScalar converts the string, bool, int or double v into an idx value.
func (s *idxSpanSink) idxScalar(v pcommon.Value) *idx.AnyValue {
	switch v.Type() {
	case pcommon.ValueTypeStr:
		return s.newStringValue(s.strings.Add(v.Str()))
	case pcommon.ValueTypeBool:
		return s.newBoolValue(v.Bool())
	case pcommon.ValueTypeInt:
		return s.newIntValue(v.Int())
	case pcommon.ValueTypeDouble:
		return s.newDoubleValue(v.Double())
	}
	return nil
}

// idxEventAttributeArray converts sl into an idx array, with the same rules as eventAttributeArray.
func (s *idxSpanSink) idxEventAttributeArray(sl pcommon.Slice) (*idx.ArrayValue, bool) {
	if sl.Len() == 0 {
		return s.newArrayVal([]*idx.AnyValue{}), true
	}
	typ := sl.At(0).Type()
	switch typ {
	case pcommon.ValueTypeStr, pcommon.ValueTypeBool, pcommon.ValueTypeInt, pcommon.ValueTypeDouble:
	default:
		return nil, false
	}
	for i := 1; i < sl.Len(); i++ {
		if sl.At(i).Type() != typ {
			return nil, false
		}
	}
	values := make([]*idx.AnyValue, sl.Len())
	for i := 0; i < sl.Len(); i++ {
		values[i] = s.idxScalar(sl.At(i))
	}
	return s.newArrayVal(values), true
}

// otelSpanLinksToIdx converts OTel span links into idx span links, like OTelSpanLinksToDD.
func (s *idxSpanSink) otelSpanLinksToIdx(links ptrace.SpanLinkSlice) []*idx.SpanLink {
	n := links.Len()
	backing := make([]idx.SpanLink, n)
	idxLinks := make([]*idx.SpanLink, n)
	traceIDs := make([]byte, 16*n)
	for i := 0; i < n; i++ {
		l := links.At(i)
		traceID := l.TraceID()
		off := 16 * i
		copy(traceIDs[off:off+16], traceID[:])
		lk := &backing[i]
		lk.TraceID = traceIDs[off : off+16 : off+16]
		lk.SpanID = OTelSpanIDToUint64(l.SpanID())
		lk.TracestateRef = s.strings.Add(l.TraceState().AsRaw())
		if flags := l.Flags(); flags != 0 {
			// Only the low 8 bits are W3C trace flags; OTLP uses bits 8 and 9 for is_remote. The
			// high bit marks the flags as set, telling "not sampled" apart from "unknown".
			lk.Flags = flags&0xff | 1<<31
		}
		if attrLen := l.Attributes().Len(); attrLen > 0 {
			lk.Attributes = make(map[uint32]*idx.AnyValue, attrLen)
			l.Attributes().Range(func(k string, v pcommon.Value) bool {
				s.flattenIdxLinkAttribute(lk.Attributes, k, v)
				return true
			})
		}
		idxLinks[i] = lk
	}
	return idxLinks
}

// flattenIdxLinkAttribute sets the OTel attribute k=v in the string-valued idx span link
// attributes, with the same rules as flattenLinkAttribute.
func (s *idxSpanSink) flattenIdxLinkAttribute(attrs map[uint32]*idx.AnyValue, k string, v pcommon.Value) {
	switch v.Type() {
	case pcommon.ValueTypeStr:
		attrs[s.strings.Add(k)] = s.newStringValue(s.strings.Add(v.Str()))
	case pcommon.ValueTypeSlice:
		sl := v.Slice()
		for i := 0; i < sl.Len(); i++ {
			s.flattenIdxLinkAttribute(attrs, k+"."+strconv.Itoa(i), sl.At(i))
		}
	case pcommon.ValueTypeMap:
		v.Map().Range(func(mk string, mv pcommon.Value) bool {
			s.flattenIdxLinkAttribute(attrs, k+"."+mk, mv)
			return true
		})
	default:
		attrs[s.strings.Add(k)] = s.newStringValue(s.strings.Add(v.AsString()))
	}
}
