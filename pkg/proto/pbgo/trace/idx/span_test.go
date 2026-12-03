// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package idx

import (
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tinylib/msgp/msgp"
)

// TestReconcileSamplingPriorityAfterChunkSpan_preservesChildWhenRootHasNoSamplingMetric documents a
// regression: ReconcileSamplingPriorityAfterChunkSpan treats every parent_id==0 span as authoritative,
// including when the root never set _sampling_priority_v1 (SpanConvertedFields still at initial
// math.MinInt8). A later child that did set the metric must not be forced back to PriorityNone.
//
// This fails until root spans without an explicit sampling decision are not pinned as the chunk owner.
func TestReconcileSamplingPriorityAfterChunkSpan_preservesChildWhenRootHasNoSamplingMetric(t *testing.T) {
	cf := NewSpanConvertedFields()
	assert.Equal(t, int32(math.MinInt8), cf.SamplingPriority, "sanity: NewSpanConvertedFields matches PriorityNone sentinel")

	var st RootSamplingMergeState
	// Root span decoded first: no _sampling_priority_v1 on the span, so promoted priority stays unset.
	st.ReconcileSamplingPriorityAfterChunkSpan(cf, 0)

	// Non-root span carries an explicit decision (e.g. PriorityAutoKeep == 1).
	const childPriority = int32(1)
	cf.SamplingPriority = childPriority
	st.ReconcileSamplingPriorityAfterChunkSpan(cf, 1)

	assert.Equal(t, childPriority, cf.SamplingPriority,
		"child _sampling_priority_v1 must remain when the root never set the metric (v04/v05 converted paths have no chunk-level priority fallback)")
}

func TestUnmarshalStreamingString(t *testing.T) {
	t.Run("new string", func(t *testing.T) {
		strings := NewStringTable()
		bts := []byte{0xAA} // FIXSTR of 10 bytes
		bts = append(bts, []byte("my-service")...)
		index, o, err := UnmarshalStreamingString(bts, strings)
		assert.NoError(t, err)
		assert.Equal(t, uint32(1), index)
		assert.Empty(t, o)
		assert.Equal(t, "my-service", strings.Get(1))
	})
	t.Run("existing string", func(t *testing.T) {
		strings := NewStringTable()
		strings.addUnchecked("existing-string")
		bts := []byte{0x01} // fixint pointed to index 1
		index, o, err := UnmarshalStreamingString(bts, strings)
		assert.NoError(t, err)
		assert.Equal(t, uint32(1), index)
		assert.Empty(t, o)
		assert.Equal(t, "existing-string", strings.Get(1))
	})
	t.Run("duplicate inline string is rejected", func(t *testing.T) {
		strings := NewStringTable()
		bts := msgp.AppendString(nil, "a")
		bts = msgp.AppendString(bts, "a")
		_, bts, err := UnmarshalStreamingString(bts, strings)
		require.NoError(t, err)
		_, _, err = UnmarshalStreamingString(bts, strings)
		assert.ErrorIs(t, err, ErrDuplicateStreamingString)
		assert.EqualError(t, err, "duplicate streaming string at index 2 (first seen at index 1)")
	})
	t.Run("inline empty string is rejected", func(t *testing.T) {
		_, _, err := UnmarshalStreamingString(msgp.AppendString(nil, ""), NewStringTable())
		assert.ErrorIs(t, err, ErrDuplicateStreamingString)
		assert.EqualError(t, err, "duplicate streaming string at index 1 (first seen at index 0)")
	})
}

func TestUnmarshalStreamingStringUTF8(t *testing.T) {
	for _, tc := range []struct {
		name, input, want string
	}{
		{"ascii", "elasticsearch.body", "elasticsearch.body"},
		{"unicode", "café 日本語 🐶 �", "café 日本語 🐶 �"},
		{"truncated two-byte rune", "caf\xc3", "caf�"},
		{"truncated three-byte rune", "body\xe2\x82", "body��"},
		{"truncated four-byte rune", "body\xf0\x9f\x90", "body���"},
		{"invalid bytes between runes", "日\xff\xfe本", "日��本"},
		{"lone continuation byte", "bad\x80value", "bad�value"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			strings := NewStringTable()
			bts := msgp.AppendString(nil, tc.input)
			index, rest, err := UnmarshalStreamingString(bts, strings)
			require.NoError(t, err)
			assert.Empty(t, rest)
			assert.Equal(t, tc.want, strings.Get(index))

			ref, rest, err := UnmarshalStreamingString(msgp.AppendUint32(nil, index), strings)
			require.NoError(t, err)
			assert.Empty(t, rest)
			assert.Equal(t, index, ref)
			assert.Equal(t, tc.want, strings.Get(ref))
		})
	}
}

func TestUnmarshalStreamingStringUTF8Collisions(t *testing.T) {
	for _, decoder := range []struct {
		name string
		read func([]byte, *StringTable) ([]byte, error)
	}{
		{"streaming", func(bts []byte, strings *StringTable) ([]byte, error) {
			_, rest, err := UnmarshalStreamingString(bts, strings)
			return rest, err
		}},
		{"unknown field", harvestUnknownFieldStrings},
	} {
		t.Run(decoder.name, func(t *testing.T) {
			strings := NewStringTable()
			input := []string{"bad\x80", "bad�", "bad\x81", "tail"}
			want := []string{"bad�", "bad�", "bad�", "tail"}
			for _, s := range input {
				rest, err := decoder.read(msgp.AppendString(nil, s), strings)
				require.NoError(t, err)
				require.Empty(t, rest)
			}
			require.Equal(t, len(input)+1, strings.Len())
			for i, s := range want {
				index, rest, err := UnmarshalStreamingString(msgp.AppendUint32(nil, uint32(i+1)), strings)
				require.NoError(t, err)
				assert.Empty(t, rest)
				assert.Equal(t, s, strings.Get(index))
			}
		})
	}
}

// TestUnmarshalStreamingStringUTF8Duplicates verifies that UTF-8 repair does not hide a re-sent
// string: the same raw bytes sent twice are rejected, while strings that only became equal
// through repair are accepted (see TestUnmarshalStreamingStringUTF8Collisions).
func TestUnmarshalStreamingStringUTF8Duplicates(t *testing.T) {
	for _, decoder := range []struct {
		name string
		read func([]string, *StringTable) error
	}{
		{"streaming", func(input []string, strings *StringTable) error {
			for _, s := range input {
				if _, _, err := UnmarshalStreamingString(msgp.AppendString(nil, s), strings); err != nil {
					return err
				}
			}
			return nil
		}},
		{"unknown field", func(input []string, strings *StringTable) error {
			for _, s := range input {
				if _, err := harvestUnknownFieldStrings(msgp.AppendString(nil, s), strings); err != nil {
					return err
				}
			}
			return nil
		}},
		{"string table", func(input []string, strings *StringTable) error {
			bts := msgp.AppendArrayHeader(nil, uint32(len(input)+1))
			bts = msgp.AppendString(bts, "")
			for _, s := range input {
				bts = msgp.AppendString(bts, s)
			}
			_, err := unmarshalStringTable(bts, strings)
			return err
		}},
	} {
		for _, tc := range []struct {
			name    string
			input   []string
			wantErr string
		}{
			{"invalid string re-sent", []string{"bad\x80", "bad\x80"}, "duplicate streaming string at index 2 (first seen at index 1)"},
			{"invalid string re-sent after a collision", []string{"bad\x80", "bad\x81", "bad\x81"}, "duplicate streaming string at index 3 (first seen at index 2)"},
			{"valid string re-sent after repaired copy", []string{"bad\x80", "bad\uFFFD", "bad\uFFFD"}, "duplicate streaming string at index 3 (first seen at index 2)"},
			{"valid string re-sent around repaired copy", []string{"bad\uFFFD", "bad\x80", "bad\uFFFD"}, "duplicate streaming string at index 3 (first seen at index 1)"},
		} {
			t.Run(decoder.name+"/"+tc.name, func(t *testing.T) {
				err := decoder.read(tc.input, NewStringTable())
				assert.ErrorIs(t, err, ErrDuplicateStreamingString)
				assert.ErrorContains(t, err, tc.wantErr)
			})
		}
	}
}

func TestUnmarshalAnyValue(t *testing.T) {
	t.Run("string value", func(t *testing.T) {
		strings := NewStringTable()
		bts := []byte{0x01, 0xA4} // fixint of 1 (String anytype), fixstr of 4 bytes
		bts = append(bts, []byte("test")...)
		value, o, err := UnmarshalAnyValue(bts, strings)
		assert.NoError(t, err)
		assert.Equal(t, uint32(1), value.Value.(*AnyValue_StringValueRef).StringValueRef)
		assert.Empty(t, o)
		assert.Equal(t, "test", strings.Get(1))
	})
	t.Run("bool value", func(t *testing.T) {
		bts := []byte{0x02, 0xc3} // fixint of 2 (Bool anytype), bool true
		value, o, err := UnmarshalAnyValue(bts, nil)
		assert.NoError(t, err)
		assert.Equal(t, true, value.Value.(*AnyValue_BoolValue).BoolValue)
		assert.Empty(t, o)
	})
	t.Run("double value", func(t *testing.T) {
		bts := []byte{0x03, 0xcb, 0x40, 0x09, 0x1e, 0xb8, 0x51, 0xeb, 0x85, 0x1f} // fixint of 3 (Double anytype), double 3.14
		value, o, err := UnmarshalAnyValue(bts, nil)
		assert.NoError(t, err)
		assert.Equal(t, 3.14, value.Value.(*AnyValue_DoubleValue).DoubleValue)
		assert.Empty(t, o)
	})
	t.Run("int value", func(t *testing.T) {
		bts := []byte{0x04, 0x02} // fixint of 4 (Int anytype), int 2
		value, o, err := UnmarshalAnyValue(bts, nil)
		assert.NoError(t, err)
		assert.Equal(t, int64(2), value.Value.(*AnyValue_IntValue).IntValue)
		assert.Empty(t, o)
	})
	t.Run("bytes value", func(t *testing.T) {
		bts := []byte{0x05, 0xc4, 0x01, 0xAF} // fixint of 5 (Bytes anytype), bin header, 1 byte in length, 0xAF
		value, o, err := UnmarshalAnyValue(bts, nil)
		assert.NoError(t, err)
		assert.Equal(t, []byte{0xAF}, value.Value.(*AnyValue_BytesValue).BytesValue)
		assert.Empty(t, o)
	})
	t.Run("array value", func(t *testing.T) {
		bts := []byte{0x06, 0x94, 0x04, 0x02, 0x04, 0x03} // fixint of 6 (Array anytype), array header 4 elements, ints 2 and 3
		value, o, err := UnmarshalAnyValue(bts, nil)
		assert.NoError(t, err)
		assert.Equal(t, int64(2), value.Value.(*AnyValue_ArrayValue).ArrayValue.Values[0].Value.(*AnyValue_IntValue).IntValue)
		assert.Equal(t, int64(3), value.Value.(*AnyValue_ArrayValue).ArrayValue.Values[1].Value.(*AnyValue_IntValue).IntValue)
		assert.Empty(t, o)
	})
	t.Run("keyvalue list", func(t *testing.T) {
		strings := NewStringTable()
		bts := []byte{0x07, 0x96, 0xA4}                // fixint of 7 (KeyValueList anytype), array header 6 elements, fixint of 1 (String anytype), fixstr of 4 bytes
		bts = append(bts, []byte("test")...)           // Append "test" bytes
		bts = append(bts, []byte{0x04, 0x08, 0xA5}...) // Append value, fixint of 4 (int anytype), posint 8, String len 5
		bts = append(bts, []byte("test2")...)          // Append 2nd Key "test2" bytes
		bts = append(bts, []byte{0x04, 0x09}...)       // Append value, fixint of 4 (int anytype), posint 9
		value, o, err := UnmarshalAnyValue(bts, strings)
		assert.NoError(t, err)
		assert.Equal(t, 3, strings.Len())
		assert.Len(t, value.Value.(*AnyValue_KeyValueList).KeyValueList.KeyValues, 2)
		assert.Equal(t, uint32(1), value.Value.(*AnyValue_KeyValueList).KeyValueList.KeyValues[0].Key)
		assert.Equal(t, uint32(2), value.Value.(*AnyValue_KeyValueList).KeyValueList.KeyValues[1].Key)
		assert.Equal(t, int64(8), value.Value.(*AnyValue_KeyValueList).KeyValueList.KeyValues[0].Value.Value.(*AnyValue_IntValue).IntValue)
		assert.Equal(t, int64(9), value.Value.(*AnyValue_KeyValueList).KeyValueList.KeyValues[1].Value.Value.(*AnyValue_IntValue).IntValue)
		assert.Empty(t, o)
	})
}

func TestUnmarshalSpanLinks(t *testing.T) {
	t.Run("valid span links", func(t *testing.T) {
		strings := NewStringTable()
		strings.addUnchecked("potato")
		bts := []byte{0x91, 0x85, 0x01, 0xc4, 0x01, 0xAF}          // array header 1 element, FixMap of 5 elements, 1 key (traceID), bytes header, 1 byte in length, 0xAF (TraceID)
		bts = append(bts, []byte{0x02, 0x12}...)                   // 2nd key (spanID), fixint 12
		bts = append(bts, []byte{0x03, 0x93, 0x01, 0x04, 0x02}...) // 3rd key (attributes), array header 3 elements, fixint 1 (string index), 4 (int type), int 2
		bts = append(bts, []byte{0x04, 0xAA}...)                   // 4th key (tracestate), string of length 10
		bts = append(bts, []byte("test-state")...)                 // test-state bytes
		bts = append(bts, []byte{0x05, 0x03}...)                   // 5th key (flags), fixint 3
		links, o, err := UnmarshalSpanLinks(bts, strings)
		assert.NoError(t, err)
		assert.Equal(t, []byte{0xAF}, links[0].TraceID)
		assert.Equal(t, uint64(0x12), links[0].SpanID)
		assert.Len(t, links[0].Attributes, 1)
		assert.Equal(t, int64(2), links[0].Attributes[1].Value.(*AnyValue_IntValue).IntValue)
		assert.Equal(t, "test-state", strings.Get(2))
		assert.Equal(t, uint32(2), links[0].TracestateRef)
		assert.Equal(t, uint32(3), links[0].Flags)
		assert.Empty(t, o)
	})
}

func rawSpan() []byte {
	// From RFC example
	bts := []byte{0x85}
	bts = append(bts, []byte{0x1, 0xAA}...) // 1st key (service), fixstr length 10
	bts = append(bts, []byte("my-service")...)
	bts = append(bts, []byte{0x02, 0xA9}...) // 2nd key (name), fixstr length 9
	bts = append(bts, []byte("span-name")...)
	bts = append(bts, []byte{0x03, 0xA8}...) // 3rd key (resource), fixstr length 8
	bts = append(bts, []byte("GET /res")...)
	bts = append(bts, []byte{0x04, 0xCE, 0x00, 0xBC, 0x61, 0x4E}...) // 4th key (spanID), uint32 header, 12345678

	bts = append(bts, []byte{0x09, 0x99}...) // 9th key (Attributes), array header 9 elements
	bts = append(bts, []byte{0xA3}...)       // 1st key (key), fixstr length 3
	bts = append(bts, []byte("foo")...)
	bts = append(bts, []byte{0x1, 0xA3}...) // 1 string value, fixstr length 3
	bts = append(bts, []byte("bar")...)
	bts = append(bts, []byte{0xA4}...) // fixstr length 2
	bts = append(bts, []byte("foo2")...)
	bts = append(bts, []byte{0x01, 0x05}...) // 01 string value, fixint index to 5
	bts = append(bts, []byte{0xA8}...)       // fixstr length 8
	bts = append(bts, []byte("some-num")...)
	bts = append(bts, []byte{0x04, 0x2A}...) // 4 int value, posint 42
	return bts
}

func TestUnmarshalSpan(t *testing.T) {
	t.Run("valid span", func(t *testing.T) {
		strings := NewStringTable()
		bts := rawSpan()
		var span = &InternalSpan{Strings: strings}
		o, err := span.UnmarshalMsg(bts)
		assert.NoError(t, err)
		assert.Empty(t, o)
		assert.Equal(t, "my-service", strings.Get(1))
		assert.Equal(t, "span-name", strings.Get(2))
		assert.Equal(t, "GET /res", strings.Get(3))
		assert.Equal(t, "foo", strings.Get(4))
		assert.Equal(t, "bar", strings.Get(5))
		assert.Equal(t, "foo2", strings.Get(6))
		assert.Equal(t, "some-num", strings.Get(7))
		assert.Equal(t, uint32(1), span.span.ServiceRef)
		assert.Equal(t, uint32(2), span.span.NameRef)
		assert.Equal(t, uint32(3), span.span.ResourceRef)
		assert.Equal(t, uint64(0xBC_61_4E), span.span.SpanID)
		assert.Equal(t, uint32(5), span.span.Attributes[4].Value.(*AnyValue_StringValueRef).StringValueRef)
		assert.Equal(t, uint32(5), span.span.Attributes[6].Value.(*AnyValue_StringValueRef).StringValueRef)
		assert.Equal(t, int64(42), span.span.Attributes[7].Value.(*AnyValue_IntValue).IntValue)
	})
}

func TestUnmarshalSpanEventList(t *testing.T) {
	t.Run("valid span event", func(t *testing.T) {
		strings := NewStringTable()
		bts := []byte{0x91, 0x83, 0x01, 0x02, 0x02, 0xA6} // array header 1 element, map header 3 elements, 1 key (time), 2 (int64), 2 key (name), string of length 6
		bts = append(bts, []byte("name12")...)
		bts = append(bts, []byte{0x03, 0x93, 0x01, 0x04, 0x07}...) // 3rd key (attributes), array header 3 elements, fixint 1 (string index), 4 (int type), int 7
		spanEvents, o, err := UnmarshalSpanEventList(bts, strings)
		assert.NoError(t, err)
		assert.Empty(t, o)
		assert.Len(t, spanEvents, 1)
		assert.Equal(t, uint64(2), spanEvents[0].Time)
		assert.Equal(t, uint32(1), spanEvents[0].NameRef)
		assert.Len(t, spanEvents[0].Attributes, 1)
		assert.Equal(t, int64(7), spanEvents[0].Attributes[1].Value.(*AnyValue_IntValue).IntValue)
	})
}

func TestSafeReadHeaderBytesLimitsSize(t *testing.T) {
	// Test that safeReadHeaderBytes properly rejects payloads claiming to be too large.
	// The limit is 25MB (25*1e6 elements).
	// 0xdd is the msgpack array32 header, followed by 4 bytes for the size.
	// 0xdf is the msgpack map32 header, followed by 4 bytes for the size.

	t.Run("rejects oversized array header in InternalTracerPayload.UnmarshalMsgConverted", func(t *testing.T) {
		// Array header claiming 0xFFFFFFFF elements (over 4 billion)
		oversizedPayload := []byte{0xdd, 0xff, 0xff, 0xff, 0xff}
		tp := &InternalTracerPayload{}
		_, err := tp.UnmarshalMsgConverted(oversizedPayload)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "too long payload")
	})

	t.Run("rejects oversized map header in InternalSpan.UnmarshalMsgConverted", func(t *testing.T) {
		// Map header claiming 0xFFFFFFFF elements (over 4 billion)
		oversizedPayload := []byte{0xdf, 0xff, 0xff, 0xff, 0xff}
		strings := NewStringTable()
		span := NewInternalSpan(strings, &Span{})
		convertedFields := NewSpanConvertedFields()
		_, err := span.UnmarshalMsgConverted(oversizedPayload, convertedFields)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "too long payload")
	})

	t.Run("rejects oversized array header in InternalTraceChunk.UnmarshalMsgConverted", func(t *testing.T) {
		// Array header claiming 0xFFFFFFFF elements (over 4 billion)
		oversizedPayload := []byte{0xdd, 0xff, 0xff, 0xff, 0xff}
		strings := NewStringTable()
		chunk := &InternalTraceChunk{Strings: strings}
		chunkConvertedFields := &ChunkConvertedFields{}
		_, err := chunk.UnmarshalMsgConverted(oversizedPayload, chunkConvertedFields)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "too long payload")
	})
}

// buildNestedArrayAnyValue builds a msgpack AnyValue that is an array nested
// `depth` levels deep, terminating in a bool. Each level is a type tag (6 =
// array) + a 1-element-shaped array header (encoded as 2, since the decoder
// reads 2 wire slots per logical element).
func buildNestedArrayAnyValue(depth int) []byte {
	var b []byte
	for i := 0; i < depth; i++ {
		b = msgp.AppendUint32(b, 6)      // arrayValue type
		b = msgp.AppendArrayHeader(b, 2) // numElements=2 -> one nested AnyValue
	}
	// Innermost terminal value: a bool.
	b = msgp.AppendUint32(b, 2)
	b = msgp.AppendBool(b, true)
	return b
}

// TestUnmarshalAnyValueShallowNestingDecodes is a control: a payload nested
// below the depth limit still decodes without error.
func TestUnmarshalAnyValueShallowNestingDecodes(t *testing.T) {
	payload := buildNestedArrayAnyValue(maxAnyValueDepth - 1)
	_, _, err := UnmarshalAnyValue(payload, NewStringTable())
	assert.NoError(t, err)
}

// TestUnmarshalAnyValueDeepNestingReturnsError verifies that a deeply nested
// array payload is rejected with an error at the depth limit instead of
// recursing unboundedly and crashing the process with a stack overflow.
func TestUnmarshalAnyValueDeepNestingReturnsError(t *testing.T) {
	// Far exceeds the depth limit; without the guard this overflowed the stack.
	payload := buildNestedArrayAnyValue(2_000_000) // ~4 MB on the wire

	var err error
	assert.NotPanics(t, func() {
		_, _, err = UnmarshalAnyValue(payload, NewStringTable())
	})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "depth")
}

// v0StringAnyValue builds a v0.x msgpack AttributeAnyValue holding a string.
func v0StringAnyValue(s string) []byte {
	b := msgp.AppendMapHeader(nil, 2)
	b = msgp.AppendString(b, "type")
	b = msgp.AppendInt32(b, 0) // stringValueType
	b = msgp.AppendString(b, "string_value")
	b = msgp.AppendString(b, s)
	return b
}

// TestSpanEventUnmarshalMsgConvertedDropsNilEntries ensures the v0.x -> idx
// converted unmarshal never stores nil AnyValue entries: a nil array element and
// a nil attribute-map value are dropped rather than kept. Several consumers
// (getAttributeAsString, SpanEvent.Msgsize/MarshalMsg, AnyValue.AsString) iterate
// every entry and would panic on a nil.
func TestSpanEventUnmarshalMsgConvertedDropsNilEntries(t *testing.T) {
	// array_value AttributeAnyValue whose values are [nil, "x", nil].
	arrayAV := msgp.AppendMapHeader(nil, 2)
	arrayAV = msgp.AppendString(arrayAV, "type")
	arrayAV = msgp.AppendInt32(arrayAV, 4) // arrayValueType
	arrayAV = msgp.AppendString(arrayAV, "array_value")
	arrayAV = msgp.AppendMapHeader(arrayAV, 1)
	arrayAV = msgp.AppendString(arrayAV, "values")
	arrayAV = msgp.AppendArrayHeader(arrayAV, 3)
	arrayAV = msgp.AppendNil(arrayAV)
	arrayAV = append(arrayAV, v0StringAnyValue("x")...)
	arrayAV = msgp.AppendNil(arrayAV)

	// Span event map with a single "attributes" map holding three keys:
	// a kept string, a nil value, and the array-with-nil-elements above.
	bts := msgp.AppendMapHeader(nil, 1)
	bts = msgp.AppendString(bts, "attributes")
	bts = msgp.AppendMapHeader(bts, 3)
	bts = msgp.AppendString(bts, "keepStr")
	bts = append(bts, v0StringAnyValue("keep")...)
	bts = msgp.AppendString(bts, "nilAttr")
	bts = msgp.AppendNil(bts)
	bts = msgp.AppendString(bts, "arr")
	bts = append(bts, arrayAV...)

	strings := NewStringTable()
	spanEvent := &SpanEvent{}
	var err error
	assert.NotPanics(t, func() {
		_, err = spanEvent.UnmarshalMsgConverted(strings, bts)
	})
	assert.NoError(t, err)

	// The nil attribute value is dropped; only "keepStr" and "arr" remain.
	assert.Len(t, spanEvent.Attributes, 2)
	nilKey := strings.Lookup("nilAttr")
	if nilKey != 0 {
		_, present := spanEvent.Attributes[nilKey]
		assert.False(t, present, "nil attribute value must not be stored")
	}

	// The array retains only its non-nil element.
	arrAV := spanEvent.Attributes[strings.Lookup("arr")]
	arr, ok := arrAV.Value.(*AnyValue_ArrayValue)
	assert.True(t, ok)
	assert.Len(t, arr.ArrayValue.Values, 1)

	// Consumers that iterate every entry must not panic and must round-trip.
	assert.NotPanics(t, func() {
		_ = spanEvent.Msgsize()
		serStrings := NewSerializedStrings(uint32(strings.Len()))
		_, err = spanEvent.MarshalMsg(nil, strings, serStrings)
		assert.NoError(t, err)
		_ = arrAV.AsString(strings)
	})
}

// TestUnmarshalSpanUnknownField verifies InternalSpan.UnmarshalMsg skips an
// unknown field interleaved between known fields AND harvests any new inline
// streaming string it carries into the string table, so a later known field
// that references that string by index still resolves correctly (forward
// compatibility). Layout:
//
//	field 1  (service):  inline "my-service" -> string index 1
//	field 99 (unknown):  inline "harvested"  -> string index 2 (must be harvested)
//	field 2  (name):     ref index 2         -> "harvested"
//	field 4  (spanID):   uint64 12345678
func TestUnmarshalSpanUnknownField(t *testing.T) {
	strings := NewStringTable()
	var bts []byte
	bts = msgp.AppendMapHeader(bts, 4)
	bts = msgp.AppendUint32(bts, 1)
	bts = msgp.AppendString(bts, "my-service")
	bts = msgp.AppendUint32(bts, 99)
	bts = msgp.AppendString(bts, "harvested")
	bts = msgp.AppendUint32(bts, 2)
	bts = msgp.AppendUint32(bts, 2) // name: streaming-string ref to index 2
	bts = msgp.AppendUint32(bts, 4)
	bts = msgp.AppendUint64(bts, 12345678)
	span := &InternalSpan{Strings: strings}
	o, err := span.UnmarshalMsg(bts)
	require.NoError(t, err)
	require.Empty(t, o)
	assert.Equal(t, "my-service", strings.Get(span.span.ServiceRef))
	assert.Equal(t, "harvested", strings.Get(2), "unknown field's inline string must be harvested into the table")
	assert.Equal(t, "harvested", strings.Get(span.span.NameRef), "later field's index reference must resolve to the harvested string")
	assert.Equal(t, uint64(12345678), span.span.SpanID)
}

// TestUnmarshalSpanUnknownFieldNestedStrings verifies that string harvesting
// recurses into nested containers within an unknown field. Here the unknown
// field's value is an array of two new inline strings, both of which must be
// added to the table in stream order. Layout:
//
//	field 1  (service): inline "svc"                    -> string index 1
//	field 99 (unknown): array ["nested-a", "nested-b"]  -> string indexes 2, 3
//	field 2  (name):    ref index 3                     -> "nested-b"
func TestUnmarshalSpanUnknownFieldNestedStrings(t *testing.T) {
	strings := NewStringTable()
	var bts []byte
	bts = msgp.AppendMapHeader(bts, 3)
	bts = msgp.AppendUint32(bts, 1)
	bts = msgp.AppendString(bts, "svc")
	bts = msgp.AppendUint32(bts, 99)
	bts = msgp.AppendArrayHeader(bts, 2)
	bts = msgp.AppendString(bts, "nested-a")
	bts = msgp.AppendString(bts, "nested-b")
	bts = msgp.AppendUint32(bts, 2)
	bts = msgp.AppendUint32(bts, 3) // name: streaming-string ref to index 3
	span := &InternalSpan{Strings: strings}
	o, err := span.UnmarshalMsg(bts)
	require.NoError(t, err)
	require.Empty(t, o)
	assert.Equal(t, "svc", strings.Get(span.span.ServiceRef))
	assert.Equal(t, "nested-a", strings.Get(2))
	assert.Equal(t, "nested-b", strings.Get(3))
	assert.Equal(t, "nested-b", strings.Get(span.span.NameRef))
}

// TestUnmarshalSpanUnknownFieldMapStrings verifies that string harvesting
// recurses into a msgpack map used as an unknown field value, adding both keys
// and values (and strings inside further-nested containers) in exact stream
// order while skipping non-string scalars. A later known field references the
// last harvested string by index, so any reordering or omission in the map
// branch would break this test. Stream order:
//
//	field 1 (service): "svc"                         -> string index 1
//	field 99 (unknown map, 3 entries):
//	  "mk1" -> index 2, "mv1"                         -> index 3
//	  "mk2" -> index 4, ["av1"]                       -> index 5
//	  "mk3" -> index 6, bin{0x01,0x02}                -> skipped (not a string)
//	field 2 (name): ref index 5                       -> "av1"
func TestUnmarshalSpanUnknownFieldMapStrings(t *testing.T) {
	strings := NewStringTable()
	var bts []byte
	bts = msgp.AppendMapHeader(bts, 3) // span struct: 3 fields
	bts = msgp.AppendUint32(bts, 1)
	bts = msgp.AppendString(bts, "svc")
	bts = msgp.AppendUint32(bts, 99)
	bts = msgp.AppendMapHeader(bts, 3) // unknown value is itself a map
	bts = msgp.AppendString(bts, "mk1")
	bts = msgp.AppendString(bts, "mv1")
	bts = msgp.AppendString(bts, "mk2")
	bts = msgp.AppendArrayHeader(bts, 1) // nested container inside a map value
	bts = msgp.AppendString(bts, "av1")
	bts = msgp.AppendString(bts, "mk3")
	bts = msgp.AppendBytes(bts, []byte{0x01, 0x02}) // non-string scalar: skipped
	bts = msgp.AppendUint32(bts, 2)
	bts = msgp.AppendUint32(bts, 5) // name: streaming-string ref to index 5
	span := &InternalSpan{Strings: strings}
	o, err := span.UnmarshalMsg(bts)
	require.NoError(t, err)
	require.Empty(t, o)
	assert.Equal(t, "svc", strings.Get(span.span.ServiceRef))
	assert.Equal(t, "mk1", strings.Get(2))
	assert.Equal(t, "mv1", strings.Get(3))
	assert.Equal(t, "mk2", strings.Get(4))
	assert.Equal(t, "av1", strings.Get(5))
	assert.Equal(t, "mk3", strings.Get(6))
	assert.Equal(t, 7, strings.Len(), "table holds \"\", svc and the 5 harvested strings; the bin scalar is not added")
	assert.Equal(t, "av1", strings.Get(span.span.NameRef))
}

// TestUnmarshalSpanUnknownFieldDuplicateString verifies that a string already in
// the table is rejected when it is re-sent inline inside an unknown field. This
// includes "", which the table holds at index 0.
func TestUnmarshalSpanUnknownFieldDuplicateString(t *testing.T) {
	for _, tc := range []struct {
		name, resent, wantErr string
	}{
		{"re-sent string", "svc", "duplicate streaming string at index 2 (first seen at index 1)"},
		{"empty string", "", "duplicate streaming string at index 2 (first seen at index 0)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var bts []byte
			bts = msgp.AppendMapHeader(bts, 2)
			bts = msgp.AppendUint32(bts, 1)
			bts = msgp.AppendString(bts, "svc") // service -> string index 1
			bts = msgp.AppendUint32(bts, 99)
			bts = msgp.AppendArrayHeader(bts, 1)
			bts = msgp.AppendString(bts, tc.resent) // unknown field sends tc.resent inline
			span := &InternalSpan{Strings: NewStringTable()}
			_, err := span.UnmarshalMsg(bts)
			assert.ErrorIs(t, err, ErrDuplicateStreamingString)
			assert.ErrorContains(t, err, tc.wantErr)
		})
	}
}

// TestUnmarshalSpanListUnknownFieldSharedTable verifies harvesting keeps the
// string table synchronized across objects that share it: the first span
// introduces a new string only inside an unknown field, and the second span
// references it by index.
//
//	span[0] field 99 (unknown): "cross"       -> string index 1
//	span[1] field 1 (service):  ref index 1   -> "cross"
func TestUnmarshalSpanListUnknownFieldSharedTable(t *testing.T) {
	strings := NewStringTable()
	var bts []byte
	bts = msgp.AppendArrayHeader(bts, 2)
	bts = msgp.AppendMapHeader(bts, 1) // span[0]: single unknown field
	bts = msgp.AppendUint32(bts, 99)
	bts = msgp.AppendString(bts, "cross")
	bts = msgp.AppendMapHeader(bts, 1) // span[1]: service references the harvested string
	bts = msgp.AppendUint32(bts, 1)
	bts = msgp.AppendUint32(bts, 1)
	spans, o, err := UnmarshalSpanList(bts, strings)
	require.NoError(t, err)
	require.Empty(t, o)
	require.Len(t, spans, 2)
	assert.Equal(t, "cross", strings.Get(1))
	assert.Equal(t, "cross", strings.Get(spans[1].span.ServiceRef))
}

// TestUnmarshalSpanEventUnknownField verifies SpanEvent.UnmarshalMsg skips an
// unknown field and harvests its inline string so a later known field's index
// reference resolves. Layout:
//
//	field 1  (time):    uint64 5
//	field 99 (unknown): inline "harvested" -> string index 1 (must be harvested)
//	field 2  (name):    ref index 1        -> "harvested"
func TestUnmarshalSpanEventUnknownField(t *testing.T) {
	strings := NewStringTable()
	var bts []byte
	bts = msgp.AppendMapHeader(bts, 3)
	bts = msgp.AppendUint32(bts, 1)
	bts = msgp.AppendUint64(bts, 5)
	bts = msgp.AppendUint32(bts, 99)
	bts = msgp.AppendString(bts, "harvested")
	bts = msgp.AppendUint32(bts, 2)
	bts = msgp.AppendUint32(bts, 1) // name: streaming-string ref to index 1
	spanEvent := &SpanEvent{}
	o, err := spanEvent.UnmarshalMsg(bts, strings)
	require.NoError(t, err)
	require.Empty(t, o)
	assert.Equal(t, uint64(5), spanEvent.Time)
	assert.Equal(t, "harvested", strings.Get(1))
	assert.Equal(t, "harvested", strings.Get(spanEvent.NameRef))
}

// TestUnmarshalSpanLinkUnknownField verifies SpanLink.UnmarshalMsg skips an
// unknown field and harvests its inline string so a later known field's index
// reference resolves. Layout:
//
//	field 1  (traceID):    bin {0xAF}
//	field 99 (unknown):    inline "harvested" -> string index 1 (must be harvested)
//	field 4  (tracestate): ref index 1        -> "harvested"
//	field 5  (flags):      uint32 3
func TestUnmarshalSpanLinkUnknownField(t *testing.T) {
	strings := NewStringTable()
	var bts []byte
	bts = msgp.AppendMapHeader(bts, 4)
	bts = msgp.AppendUint32(bts, 1)
	bts = msgp.AppendBytes(bts, []byte{0xAF})
	bts = msgp.AppendUint32(bts, 99)
	bts = msgp.AppendString(bts, "harvested")
	bts = msgp.AppendUint32(bts, 4)
	bts = msgp.AppendUint32(bts, 1) // tracestate: streaming-string ref to index 1
	bts = msgp.AppendUint32(bts, 5)
	bts = msgp.AppendUint32(bts, 3)
	sl := &SpanLink{}
	o, err := sl.UnmarshalMsg(bts, strings)
	require.NoError(t, err)
	require.Empty(t, o)
	assert.Equal(t, []byte{0xAF}, sl.TraceID)
	assert.Equal(t, "harvested", strings.Get(1))
	assert.Equal(t, "harvested", strings.Get(sl.TracestateRef))
	assert.Equal(t, uint32(3), sl.Flags)
}

// TestSpanUnmarshalMsgConvertedDropsNilLinksAndEvents ensures the v0.x -> idx
// converted unmarshal never stores nil span-link or span-event entries: a nil
// element in either array is dropped rather than kept. Every downstream V1 path
// (normalization, replacement, InternalSpan.Msgsize, InternalSpan.MarshalMsg)
// iterates each entry and would panic on a nil.
func TestSpanUnmarshalMsgConvertedDropsNilLinksAndEvents(t *testing.T) {
	// A span map carrying span_links: [nil, {}] and span_events: [nil, {}].
	bts := msgp.AppendMapHeader(nil, 2)
	bts = msgp.AppendString(bts, "span_links")
	bts = msgp.AppendArrayHeader(bts, 2)
	bts = msgp.AppendNil(bts)
	bts = msgp.AppendMapHeader(bts, 0)
	bts = msgp.AppendString(bts, "span_events")
	bts = msgp.AppendArrayHeader(bts, 2)
	bts = msgp.AppendNil(bts)
	bts = msgp.AppendMapHeader(bts, 0)

	strings := NewStringTable()
	span := NewInternalSpan(strings, &Span{})
	convertedFields := NewSpanConvertedFields()
	var err error
	assert.NotPanics(t, func() {
		_, err = span.UnmarshalMsgConverted(bts, convertedFields)
	})
	assert.NoError(t, err)

	// The nil link and event entries are dropped; only the non-nil ones remain,
	// and no surviving entry is nil.
	assert.Len(t, span.span.Links, 1)
	assert.Len(t, span.span.Events, 1)
	assert.NotNil(t, span.span.Links[0])
	assert.NotNil(t, span.span.Events[0])

	// Downstream V1 paths iterate every entry and must not panic / must round-trip.
	assert.NotPanics(t, func() {
		_ = span.Msgsize()
		serStrings := NewSerializedStrings(uint32(strings.Len()))
		_, err = span.MarshalMsg(nil, serStrings)
		assert.NoError(t, err)
	})
}

// TestChunkUnmarshalMsgConvertedDropsNilSpans ensures the v0.x -> idx converted
// unmarshal of a trace chunk never stores nil span entries. A nil element in the
// span array is dropped rather than kept; every downstream V1 path
// (normalizeTraceChunkV1, GetRootV1, ProcessV1) dereferences each span and would
// panic on a nil, and ProcessV1 has no recover.
func TestChunkUnmarshalMsgConvertedDropsNilSpans(t *testing.T) {
	// A span array carrying [nil, {}, nil] (one valid empty span between nils).
	bts := msgp.AppendArrayHeader(nil, 3)
	bts = msgp.AppendNil(bts)
	bts = msgp.AppendMapHeader(bts, 0)
	bts = msgp.AppendNil(bts)

	chunk := &InternalTraceChunk{Strings: NewStringTable()}
	var err error
	assert.NotPanics(t, func() {
		_, err = chunk.UnmarshalMsgConverted(bts, &ChunkConvertedFields{})
	})
	assert.NoError(t, err)

	// The nil spans are dropped; only the single valid span remains, non-nil.
	assert.Len(t, chunk.Spans, 1)
	assert.NotNil(t, chunk.Spans[0])
}
