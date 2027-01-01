// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package idx

import (
	"bytes"
	"encoding/base64"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tinylib/msgp/msgp"
	"google.golang.org/protobuf/proto"
)

func (s *StringTable) assertEqual(t *testing.T, expected []string) {
	assert.Equal(t, expected, s.strings)
	assert.Len(t, s.lookup, len(expected))
	for i, str := range expected {
		assert.Equal(t, uint32(i), s.lookup[str])
	}
}

func TestUnmarshalTracerPayload(t *testing.T) {
	t.Run("tracer payload no chunks", func(t *testing.T) {
		bts := []byte{0x89, 0x02} // map header 9 elements, 2 key (container ID)
		bts = msgp.AppendString(bts, "cidcid")
		bts = append(bts, []byte{0x03}...) // 3 key (Language Name), string of length 2
		bts = msgp.AppendString(bts, "go")
		bts = append(bts, []byte{0x04}...) // 4 key (Language Version), string of length 4
		bts = msgp.AppendString(bts, "1.24")
		bts = append(bts, []byte{0x05}...) // 5 key (Tracer Version), string of length 6
		bts = msgp.AppendString(bts, "v11.24")
		bts = append(bts, []byte{0x06}...) // 6 key (Runtime ID), string of length 10
		bts = msgp.AppendString(bts, "runtime-id")
		bts = append(bts, []byte{0x07}...) // 7 key (Env), string of length 3
		bts = msgp.AppendString(bts, "env")
		bts = append(bts, []byte{0x08}...) // 8 key (Hostname), string of length 6
		bts = msgp.AppendString(bts, "hostname")
		bts = append(bts, []byte{0x09}...) // 9 key (App Version), string of length 6
		bts = msgp.AppendString(bts, "appver")
		bts = append(bts, []byte{0x0A, 0x93, 0x01, 0x04, 0x02}...) // 10 key (attributes), array header 3 elements, fixint 1 (string index), 4 (int type), int 2

		var tp = &InternalTracerPayload{Strings: NewStringTable()}
		o, err := tp.UnmarshalMsg(bts)
		assert.NoError(t, err)
		assert.Len(t, o, 0)
		expectedStrings := []string{"", "cidcid", "go", "1.24", "v11.24", "runtime-id", "env", "hostname", "appver"}

		expectedTP := &InternalTracerPayload{
			Strings:                  tp.Strings, // We will assert on this separately for improved readability here
			chunkEnvVersionOverrides: true,
			containerIDRef:           1,
			languageNameRef:          2,
			languageVersionRef:       3,
			tracerVersionRef:         4,
			runtimeIDRef:             5,
			envRef:                   6,
			hostnameRef:              7,
			appVersionRef:            8,
			Attributes: map[uint32]*AnyValue{
				1: {Value: &AnyValue_IntValue{IntValue: 2}},
			},
		}
		tp.Strings.assertEqual(t, expectedStrings)
		assert.Equal(t, expectedTP, tp)
	})

	t.Run("strings up front", func(t *testing.T) {
		strings := []string{"", "cidcid", "go", "1.24", "v11.24", "runtime-id", "env", "hostname", "appver"}
		bts := []byte{0x8A, 0x01, 0x99} // map header 9 elements, 1 key (strings), array header 9 elements
		for _, v := range strings {
			bts = msgp.AppendString(bts, v)
		}
		bts = append(bts, []byte{0x02, 0x01}...)                   // 2 key (container ID), string index 1
		bts = append(bts, []byte{0x03, 0x02}...)                   // 3 key (Language Name), string index 2
		bts = append(bts, []byte{0x04, 0x03}...)                   // 4 key (Language Version), string index 3
		bts = append(bts, []byte{0x05, 0x04}...)                   // 5 key (Tracer Version), string index 4
		bts = append(bts, []byte{0x06, 0x05}...)                   // 6 key (Runtime ID), string index 5
		bts = append(bts, []byte{0x07, 0x06}...)                   // 7 key (Env), string index 6
		bts = append(bts, []byte{0x08, 0x07}...)                   // 8 key (Hostname), string index 7
		bts = append(bts, []byte{0x09, 0x08}...)                   // 9 key (App Version), string index 8
		bts = append(bts, []byte{0x0A, 0x93, 0x01, 0x04, 0x02}...) // 10 key (attributes), array header 3 elements, fixint 1 (string index), 4 (int type), int 2

		var tp = &InternalTracerPayload{Strings: NewStringTable()}
		o, err := tp.UnmarshalMsg(bts)
		assert.NoError(t, err)
		assert.Len(t, o, 0)

		expectedTP := &InternalTracerPayload{
			Strings:                  tp.Strings, // We will assert on this separately for improved readability here
			chunkEnvVersionOverrides: true,
			containerIDRef:           1,
			languageNameRef:          2,
			languageVersionRef:       3,
			tracerVersionRef:         4,
			runtimeIDRef:             5,
			envRef:                   6,
			hostnameRef:              7,
			appVersionRef:            8,
			Attributes: map[uint32]*AnyValue{
				1: {Value: &AnyValue_IntValue{IntValue: 2}},
			},
		}
		tp.Strings.assertEqual(t, strings)
		assert.Equal(t, expectedTP, tp)
	})

	t.Run("java example - unexpected streaming string", func(t *testing.T) {
		base64Payload := "gQuRhwEBAgIDkwMDy0A6AAAAAAAABJHeABABBAIFA612dWxuZXJhYmlsaXR5BM9bNBi+OuFgRwUABs8Yk4lX7E0/pQfOADI9AAjCCZOkdGVzdAPLQDoAAAAAAAAKrXZ1bG5lcmFiaWxpdHkLkAyQDQYOpHRvZG8PpHRvZG8QpHRvZG8FwgYHBwA="
		bts, err := base64.StdEncoding.DecodeString(base64Payload)
		assert.NoError(t, err)

		var tp = &InternalTracerPayload{Strings: NewStringTable()}
		_, err = tp.UnmarshalMsg(bts)
		assert.Error(t, err)
		t.Logf("Error: %v", err)
	})

	t.Run("identify nil error wrapping location", func(t *testing.T) {
		base64Payload := "gQuRhwEBAgIDkwMDy0A6AAAAAAAABJHeABABBAIFA612dWxuZXJhYmlsaXR5BM9bNBi+OuFgRwUABs8Yk4lX7E0/pQfOADI9AAjCCZOkdGVzdAPLQDoAAAAAAAAKrXZ1bG5lcmFiaWxpdHkLkAyQDQYOpHRvZG8PpHRvZG8QpHRvZG8FwgYHBwA="
		bts, err := base64.StdEncoding.DecodeString(base64Payload)
		assert.NoError(t, err)

		var tp = &InternalTracerPayload{Strings: NewStringTable()}
		_, err = tp.UnmarshalMsg(bts)
		assert.Error(t, err)

		// Check if the error contains nil pointer by trying to call Error()
		// This will help us identify which code path is causing the issue
		panicked := false
		var panicValue interface{}
		func() {
			defer func() {
				if r := recover(); r != nil {
					panicked = true
					panicValue = r
				}
			}()
			_ = err.Error()
		}()

		if panicked {
			t.Logf("Panic occurred when calling err.Error(): %v", panicValue)
			t.Logf("Error type: %T", err)
			// Try to inspect the error structure
			if wrappedErr, ok := err.(interface{ Unwrap() error }); ok {
				unwrapped := wrappedErr.Unwrap()
				t.Logf("Unwrapped error: %v, type: %T, is nil: %v", unwrapped, unwrapped, unwrapped == nil)
			}
		} else {
			t.Logf("No panic occurred, error message: %s", err.Error())
		}
	})
}

func TestUnmarshalStringTableUTF8(t *testing.T) {
	// Distinct wire strings can become equal after repair. Their indices must remain distinct.
	input := []string{"", "café 日本語 🐶", "body\xe2\x82", "body\xe2\x83", "tail"}
	want := []string{"", "café 日本語 🐶", "body��", "body��", "tail"}
	bts := msgp.AppendArrayHeader(nil, uint32(len(input)))
	for _, s := range input {
		bts = msgp.AppendString(bts, s)
	}
	tail := msgp.AppendBool(nil, true)
	bts = append(bts, tail...)
	strings := NewStringTable()
	rest, err := unmarshalStringTable(bts, strings)
	require.NoError(t, err)
	assert.Equal(t, tail, rest)
	require.Equal(t, len(want), strings.Len())
	for i, s := range want {
		assert.Equal(t, s, strings.Get(uint32(i)))
	}
}

func TestUnmarshalTracerPayloadUTF8(t *testing.T) {
	const key = "elasticsearch.body"
	const body = "日本語\xf0\x9f\x90"
	for _, encoding := range []string{"inline", "string table", "unknown field"} {
		t.Run(encoding, func(t *testing.T) {
			var bts []byte
			switch encoding {
			case "inline":
				bts = msgp.AppendMapHeader(bts, 1)
			case "string table":
				bts = msgp.AppendMapHeader(bts, 2)
				bts = msgp.AppendUint32(bts, 1) // strings
				bts = msgp.AppendArrayHeader(bts, 3)
				for _, s := range []string{"", key, body} {
					bts = msgp.AppendString(bts, s)
				}
			case "unknown field":
				bts = msgp.AppendMapHeader(bts, 2)
				bts = msgp.AppendUint32(bts, 99)
				bts = msgp.AppendString(bts, body) // harvested at index 1
			}
			bts = msgp.AppendUint32(bts, 11) // chunks
			bts = msgp.AppendArrayHeader(bts, 1)
			bts = msgp.AppendMapHeader(bts, 1)
			bts = msgp.AppendUint32(bts, 4) // spans
			bts = msgp.AppendArrayHeader(bts, 1)
			bts = msgp.AppendMapHeader(bts, 1)
			bts = msgp.AppendUint32(bts, 9) // span attributes
			bts = msgp.AppendArrayHeader(bts, 3)
			if encoding == "string table" {
				bts = msgp.AppendUint32(bts, 1) // key
			} else {
				bts = msgp.AppendString(bts, key)
			}
			bts = msgp.AppendUint32(bts, 1) // string AnyValue
			switch encoding {
			case "inline":
				bts = msgp.AppendString(bts, body)
			case "string table":
				bts = msgp.AppendUint32(bts, 2)
			case "unknown field":
				bts = msgp.AppendUint32(bts, 1)
			}

			tp := &InternalTracerPayload{}
			rest, err := tp.UnmarshalMsg(bts)
			require.NoError(t, err)
			require.Empty(t, rest)
			require.Len(t, tp.Chunks, 1)
			require.Len(t, tp.Chunks[0].Spans, 1)
			value, ok := tp.Chunks[0].Spans[0].GetAttributeAsString(key)
			require.True(t, ok)
			assert.Equal(t, "日本語���", value)
			_, err = proto.Marshal(tp.ToProto())
			require.NoError(t, err, "a malformed span string must not make the protobuf payload invalid")
		})
	}
}

// Distinct wire strings that repair to the same value must still be one attribute
// key, so lookups and updates by name reach every span that uses it.
func TestUnmarshalTracerPayloadUTF8KeyCollision(t *testing.T) {
	const key = "user�"
	// appendStreaming writes a string inline, or a uint32 as a string table reference.
	appendStreaming := func(bts []byte, v any) []byte {
		if s, ok := v.(string); ok {
			return msgp.AppendString(bts, s)
		}
		return msgp.AppendUint32(bts, v.(uint32))
	}
	type attr struct{ key, value any }
	for _, tc := range []struct {
		name  string
		table []string // explicit string table, sent before the chunks when set
		spans []attr
		want  []string
	}{
		{
			name: "inline",
			spans: []attr{
				{"user\x80", "alice"}, // wire indices 1, 2
				{"user\x81", "bob"},   // wire indices 3, 4
				{uint32(3), "carol"},  // reference to the second repaired key
			},
			want: []string{"alice", "bob", "carol"},
		},
		{
			name:  "string table",
			table: []string{"", "user\x80", "user\x81", "alice", "bob"},
			spans: []attr{
				{uint32(1), uint32(3)},
				{uint32(2), uint32(4)},
			},
			want: []string{"alice", "bob"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var bts []byte
			if tc.table != nil {
				bts = msgp.AppendMapHeader(bts, 2)
				bts = msgp.AppendUint32(bts, 1) // strings
				bts = msgp.AppendArrayHeader(bts, uint32(len(tc.table)))
				for _, s := range tc.table {
					bts = msgp.AppendString(bts, s)
				}
			} else {
				bts = msgp.AppendMapHeader(bts, 1)
			}
			bts = msgp.AppendUint32(bts, 11) // chunks
			bts = msgp.AppendArrayHeader(bts, 1)
			bts = msgp.AppendMapHeader(bts, 1)
			bts = msgp.AppendUint32(bts, 4) // spans
			bts = msgp.AppendArrayHeader(bts, uint32(len(tc.spans)))
			for _, a := range tc.spans {
				bts = msgp.AppendMapHeader(bts, 1)
				bts = msgp.AppendUint32(bts, 9) // span attributes
				bts = msgp.AppendArrayHeader(bts, 3)
				bts = appendStreaming(bts, a.key)
				bts = msgp.AppendUint32(bts, 1) // string AnyValue
				bts = appendStreaming(bts, a.value)
			}

			for _, conv := range []struct {
				name    string
				convert func(*InternalTracerPayload) *InternalTracerPayload
			}{
				{"decoded", func(tp *InternalTracerPayload) *InternalTracerPayload { return tp }},
				// The proto keeps the repeated strings, so rebuilding the table must map
				// the repaired value back to the first index, which the attributes use.
				{"proto round trip", func(tp *InternalTracerPayload) *InternalTracerPayload { return FromProto(tp.ToProto()) }},
			} {
				t.Run(conv.name, func(t *testing.T) {
					tp := &InternalTracerPayload{}
					rest, err := tp.UnmarshalMsg(bts)
					require.NoError(t, err)
					require.Empty(t, rest)
					tp = conv.convert(tp)
					require.Len(t, tp.Chunks, 1)
					spans := tp.Chunks[0].Spans
					require.Len(t, spans, len(tc.want))
					for i, want := range tc.want {
						value, ok := spans[i].GetAttributeAsString(key)
						require.True(t, ok, "span %d", i)
						assert.Equal(t, want, value, "span %d", i)
					}

					// Updating by name must overwrite each span's attribute, not add a second one.
					for i, span := range spans {
						span.SetStringAttribute(key, "redacted")
						assert.Len(t, span.span.Attributes, 1, "span %d", i)
						value, ok := span.GetAttributeAsString(key)
						require.True(t, ok, "span %d", i)
						assert.Equal(t, "redacted", value, "span %d", i)
					}
				})
			}
		})
	}
}

func TestUnmarshalTraceChunk(t *testing.T) {
	t.Run("trace chunk no spans", func(t *testing.T) {
		strings := NewStringTable()
		bts := []byte{0x91, 0x86, 0x01, 0x02, 0x02, 0xA6}          // array header 1 element, map header 2 elements, 1 key (priority), 2 (int32), 2 key (origin), string of length 6
		bts = append(bts, []byte("lambda")...)                     // lambda bytes
		bts = append(bts, []byte{0x03, 0x93, 0x01, 0x04, 0x02}...) // 3rd key (attributes), array header 3 elements, fixint 1 (string index), 4 (int type), int 2
		bts = append(bts, []byte{0x05, mtrue}...)                  // 5th key (droppedTrace), bool true
		bts = append(bts, []byte{0x06, 0xc4, 0x01, 0xAF}...)       // 6th key (TraceID), bin header, 1 byte in length, 0xAF
		bts = append(bts, []byte{0x07, 0x04}...)                   // 7th key (samplingMechanism), uint32 4

		chunks, o, err := UnmarshalTraceChunkList(bts, strings)
		assert.NoError(t, err)
		assert.Len(t, chunks, 1)
		assert.Len(t, o, 0)

		expectedChunk := &InternalTraceChunk{
			Strings:   strings, // We will assert on this separately for improved readability here
			Priority:  2,
			originRef: 1,
			Attributes: map[uint32]*AnyValue{
				1: {Value: &AnyValue_IntValue{IntValue: 2}},
			},
			DroppedTrace:      true,
			TraceID:           []byte{0xAF},
			samplingMechanism: 4,
		}
		assert.Equal(t, expectedChunk, chunks[0])
		strings.assertEqual(t, []string{"", "lambda"})
	})
	t.Run("trace chunk with a span", func(t *testing.T) {
		strings := NewStringTable()
		bts := []byte{0x91, 0x87, 0x01, 0x02, 0x02, 0xA6}          // array header 1 element, map header 4 elements, 1 key (priority), 2 (int32), 2 key (origin), string of length 6
		bts = append(bts, []byte("lambda")...)                     // lambda bytes
		bts = append(bts, []byte{0x03, 0x93, 0x01, 0x04, 0x02}...) // 3rd key (attributes), array header 3 elements, fixint 1 (string index), 4 (int type), int 2
		bts = append(bts, []byte{0x05, mtrue}...)                  // 5th key (droppedTrace), bool true
		bts = append(bts, []byte{0x06, 0xc4, 0x01, 0xAF}...)       // 6th key (TraceID), bin header, 1 byte in length, 0xAF
		bts = append(bts, []byte{0x07, 0x04}...)                   // 7th key (samplingMechanism), uint32 4
		bts = append(bts, []byte{0x04, 0x91}...)                   // 4th key (spans), array header 1 element
		bts = append(bts, rawSpan()...)                            // span bytes

		chunks, o, err := UnmarshalTraceChunkList(bts, strings)
		assert.NoError(t, err)
		assert.Len(t, chunks, 1)
		assert.Len(t, chunks[0].Spans, 1)
		assert.Len(t, o, 0)

		expectedAttributes := map[uint32]*AnyValue{
			1: {Value: &AnyValue_IntValue{IntValue: 2}},
		}
		assert.Equal(t, int32(2), chunks[0].Priority)
		assert.Equal(t, uint32(1), chunks[0].originRef)
		assert.True(t, chunks[0].DroppedTrace)
		assert.Equal(t, []byte{0xAF}, chunks[0].TraceID)
		assert.Equal(t, uint32(4), chunks[0].samplingMechanism)
		assert.Len(t, chunks[0].Spans, 1)
		// Assert on the attributes map
		assert.Equal(t, len(expectedAttributes), len(chunks[0].Attributes))
		for k, v := range expectedAttributes {
			assert.Contains(t, chunks[0].Attributes, k)
			assert.Equal(t, v, chunks[0].Attributes[k])
		}
		strings.assertEqual(t, []string{"", "lambda", "my-service", "span-name", "GET /res", "foo", "bar", "foo2", "some-num"})
	})
}

// TestUnmarshalTracerPayloadUnknownField verifies InternalTracerPayload.UnmarshalMsg
// skips an unknown field interleaved between known fields AND harvests the new
// inline streaming string it carries, so a later known field that references
// that string by index resolves correctly (forward compatibility). Layout:
//
//	field 2  (containerID):  inline "cidcid"    -> string index 1
//	field 99 (unknown):      inline "harvested" -> string index 2 (must be harvested)
//	field 3  (languageName): ref index 2        -> "harvested"
func TestUnmarshalTracerPayloadUnknownField(t *testing.T) {
	var bts []byte
	bts = msgp.AppendMapHeader(bts, 3)
	bts = msgp.AppendUint32(bts, 2)
	bts = msgp.AppendString(bts, "cidcid")
	bts = msgp.AppendUint32(bts, 99)
	bts = msgp.AppendString(bts, "harvested")
	bts = msgp.AppendUint32(bts, 3)
	bts = msgp.AppendUint32(bts, 2) // languageName: streaming-string ref to index 2

	tp := &InternalTracerPayload{Strings: NewStringTable()}
	o, err := tp.UnmarshalMsg(bts)
	require.NoError(t, err)
	require.Empty(t, o)
	assert.Equal(t, "cidcid", tp.Strings.Get(tp.containerIDRef))
	assert.Equal(t, "harvested", tp.Strings.Get(2), "unknown field's inline string must be harvested into the table")
	assert.Equal(t, "harvested", tp.Strings.Get(tp.languageNameRef), "later field's index reference must resolve to the harvested string")
}

// TestUnmarshalTracerPayloadStringTable verifies that an explicit string table
// (field 1) may start with "", which maps to index 0, and that any other
// duplicate entry is rejected.
func TestUnmarshalTracerPayloadStringTable(t *testing.T) {
	for _, tc := range []struct {
		name    string
		strings []string
		wantErr string
	}{
		{name: "leading empty string", strings: []string{"", "a", "b"}},
		{name: "duplicate", strings: []string{"", "a", "a"}, wantErr: "duplicate streaming string at index 2 (first seen at index 1)"},
		{name: "non-leading empty string", strings: []string{"a", ""}, wantErr: "duplicate streaming string at index 2 (first seen at index 0)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var bts []byte
			bts = msgp.AppendMapHeader(bts, 2)
			bts = msgp.AppendUint32(bts, 1)
			bts = msgp.AppendArrayHeader(bts, uint32(len(tc.strings)))
			for _, s := range tc.strings {
				bts = msgp.AppendString(bts, s)
			}
			bts = msgp.AppendUint32(bts, 2)
			bts = msgp.AppendUint32(bts, 1) // containerID: ref to index 1

			tp := &InternalTracerPayload{Strings: NewStringTable()}
			_, err := tp.UnmarshalMsg(bts)
			if tc.wantErr != "" {
				assert.ErrorIs(t, err, ErrDuplicateStreamingString)
				assert.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			tp.Strings.assertEqual(t, []string{"", "a", "b"})
			assert.Equal(t, "a", tp.Strings.Get(tp.containerIDRef))
		})
	}
}

// TestUnmarshalTracerPayloadDuplicateAcrossSources verifies that the duplicate
// check spans the explicit string table (field 1) and inline strings sent later:
// re-sending a table entry inline is rejected, while a valid string that only
// matches a table entry after UTF-8 repair is accepted and resolves to it.
func TestUnmarshalTracerPayloadDuplicateAcrossSources(t *testing.T) {
	table := []string{"", "a", "b\x80"} // "b\x80" is repaired to "b\uFFFD" at index 2
	for _, tc := range []struct {
		name    string
		inline  string
		wantErr string
	}{
		{name: "valid table entry re-sent inline", inline: "a", wantErr: "duplicate streaming string at index 3 (first seen at index 1)"},
		{name: "invalid table entry re-sent inline", inline: "b\x80", wantErr: "duplicate streaming string at index 3 (first seen at index 2)"},
		{name: "repair collision with a table entry", inline: "b\uFFFD"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var bts []byte
			bts = msgp.AppendMapHeader(bts, 3)
			bts = msgp.AppendUint32(bts, 1) // strings
			bts = msgp.AppendArrayHeader(bts, uint32(len(table)))
			for _, s := range table {
				bts = msgp.AppendString(bts, s)
			}
			bts = msgp.AppendUint32(bts, 2) // containerID: inline string, wire index 3
			bts = msgp.AppendString(bts, tc.inline)
			bts = msgp.AppendUint32(bts, 3) // languageName: ref to wire index 3
			bts = msgp.AppendUint32(bts, 3)

			tp := &InternalTracerPayload{Strings: NewStringTable()}
			_, err := tp.UnmarshalMsg(bts)
			if tc.wantErr != "" {
				assert.ErrorIs(t, err, ErrDuplicateStreamingString)
				assert.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, uint32(2), tp.containerIDRef, "inline collision stores the table entry's index")
			assert.Equal(t, uint32(2), tp.languageNameRef, "reference to the collision resolves to the table entry")
			assert.Equal(t, "b\uFFFD", tp.Strings.Get(tp.containerIDRef))
		})
	}
}

// TestUnmarshalTraceChunkUnknownField verifies InternalTraceChunk.UnmarshalMsg
// skips an unknown field and harvests its inline string so a later known
// field's index reference resolves. Layout:
//
//	field 1  (priority):     int32 2
//	field 99 (unknown):      inline "harvested" -> string index 1 (must be harvested)
//	field 2  (origin):       ref index 1        -> "harvested"
//	field 5  (droppedTrace): bool true
func TestUnmarshalTraceChunkUnknownField(t *testing.T) {
	strings := NewStringTable()
	var bts []byte
	bts = msgp.AppendMapHeader(bts, 4)
	bts = msgp.AppendUint32(bts, 1)
	bts = msgp.AppendInt32(bts, 2)
	bts = msgp.AppendUint32(bts, 99)
	bts = msgp.AppendString(bts, "harvested")
	bts = msgp.AppendUint32(bts, 2)
	bts = msgp.AppendUint32(bts, 1) // origin: streaming-string ref to index 1
	bts = msgp.AppendUint32(bts, 5)
	bts = msgp.AppendBool(bts, true)

	tc := &InternalTraceChunk{Strings: strings}
	o, err := tc.UnmarshalMsg(bts)
	require.NoError(t, err)
	require.Empty(t, o)
	assert.Equal(t, int32(2), tc.Priority)
	assert.Equal(t, "harvested", strings.Get(1))
	assert.Equal(t, "harvested", strings.Get(tc.originRef))
	assert.True(t, tc.DroppedTrace)
}

// FuzzUnmarshalTracerPayloadErrorHandling verifies that any error returned from
// UnmarshalMsg does not panic when Error() is called on it. This makes sure we don't ever return a wrapped error with an internal nil error.
func FuzzUnmarshalTracerPayloadErrorHandling(f *testing.F) {
	// Add the known problematic payload as a seed
	base64Payload := "gQuRhwEBAgIDkwMDy0A6AAAAAAAABJHeABABBAIFA612dWxuZXJhYmlsaXR5BM9bNBi+OuFgRwUABs8Yk4lX7E0/pQfOADI9AAjCCZOkdGVzdAPLQDoAAAAAAAAKrXZ1bG5lcmFiaWxpdHkLkAyQDQYOpHRvZG8PpHRvZG8QpHRvZG8FwgYHBwA="
	bts, err := base64.StdEncoding.DecodeString(base64Payload)
	if err == nil {
		f.Add(bts)
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		var tp = &InternalTracerPayload{Strings: NewStringTable()}
		_, err := tp.UnmarshalMsg(data)

		// If an error occurred, verify that calling Error() on it doesn't panic
		if err != nil {
			func() {
				defer func() {
					if r := recover(); r != nil {
						t.Fatalf("panic when calling err.Error(): %v, error type: %T", r, err)
					}
				}()
				_ = err.Error()
			}()
		}
	})
}

// TestShortTraceIDSurvivesWireDecode confirms a short TraceID decoded from the
// wire (InternalTraceChunk.UnmarshalMsg) flows into the sampler's LegacyTraceID
// call without panicking.
func TestShortTraceIDSurvivesWireDecode(t *testing.T) {
	// Craft a minimal trace chunk msgpack: a 1-field map { field 6: TraceID }
	// where TraceID is only 4 bytes long.
	var b []byte
	b = msgp.AppendMapHeader(b, 1)
	b = msgp.AppendUint32(b, 6)                 // field 6 = TraceID
	b = msgp.AppendBytes(b, []byte{1, 2, 3, 4}) // 4-byte (short) TraceID

	c := &InternalTraceChunk{Strings: NewStringTable()}
	_, err := c.UnmarshalMsg(b)
	assert.NoError(t, err)

	// The sampler calls LegacyTraceID() on this chunk; it must not panic.
	assert.NotPanics(t, func() {
		assert.Equal(t, uint64(0x01020304), c.LegacyTraceID())
	})
}

// allocatedBytes returns the bytes allocated on the heap while running f.
func allocatedBytes(f func()) uint64 {
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	f()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// TestDecodersBoundAllocationsByInput checks that a few bytes of input declaring huge array/map counts
// can't make the decoders allocate memory sized from those counts before failing.
// See https://github.com/DataDog/datadog-agent/issues/59778
func TestDecodersBoundAllocationsByInput(t *testing.T) {
	const (
		huge     = 25_000_000 // the previous per-header limit
		maxAlloc = 1 << 20    // generous ceiling; each case allocated hundreds of MB before the fix
	)
	v1 := func(b []byte) error {
		tp := &InternalTracerPayload{}
		_, err := tp.UnmarshalMsg(b)
		return err
	}
	v04 := func(b []byte) error {
		tp := &InternalTracerPayload{}
		_, err := tp.UnmarshalMsgConverted(b)
		return err
	}
	v05 := func(b []byte) error {
		tp := &InternalTracerPayload{}
		return tp.UnmarshalMsgDictionary(b)
	}

	// v1: {11: chunks[{4: spans[{11: links[{3: attributes[key, type, value, ...]}]}]}]}
	// Nested cases declare one element at every parent level and an oversized count only at the
	// container under test, so decoding reaches that container's guard. Counts of maxCollectionSize
	// pass the per-header limit, so they are rejected only by the remaining-input check.
	v1Field := func(prefix []byte, field uint32) []byte {
		return msgp.AppendUint32(msgp.AppendMapHeader(bytes.Clone(prefix), 1), field)
	}
	v1Chunk := msgp.AppendArrayHeader(v1Field(nil, 11), 1)
	v1Span := msgp.AppendArrayHeader(v1Field(v1Chunk, 4), 1)
	v1Link := msgp.AppendArrayHeader(v1Field(v1Span, 11), 1)
	v1Chunks := msgp.AppendArrayHeader(v1Field(nil, 11), huge)
	v1ChunksAtLimit := msgp.AppendArrayHeader(v1Field(nil, 11), maxCollectionSize)
	v1Spans := msgp.AppendArrayHeader(v1Field(v1Chunk, 4), maxCollectionSize)
	v1Links := msgp.AppendArrayHeader(v1Field(v1Span, 11), maxCollectionSize)
	v1LinkAttrs := msgp.AppendArrayHeader(v1Field(v1Link, 3), maxCollectionSize-2) // a multiple of 3
	// One attribute (key 0, type 6 = array) whose array value declares maxCollectionSize elements.
	v1ArrayValue := msgp.AppendArrayHeader(msgp.AppendUint32(msgp.AppendUint32(msgp.AppendArrayHeader(v1Field(v1Link, 3), 3), 0), 6), maxCollectionSize)
	v1StringTable := msgp.AppendArrayHeader(v1Field(nil, 1), huge)

	// v0.4: [[span, ...], ...]
	v04Traces := msgp.AppendArrayHeader(nil, huge)
	v04TracesAtLimit := msgp.AppendArrayHeader(nil, maxCollectionSize)
	v04Spans := msgp.AppendArrayHeader(msgp.AppendArrayHeader(nil, 1), maxCollectionSize)
	v04Meta := msgp.AppendMapHeader(msgp.AppendString(msgp.AppendMapHeader(msgp.AppendArrayHeader(msgp.AppendArrayHeader(nil, 1), 1), 1), "meta"), maxCollectionSize)
	// One byte per declared entry passes the header check but fails checkSlabCount (two bytes per entry);
	// the attribute map must not be sized before that check runs.
	halfBacking := bytes.Repeat([]byte{0xc0}, maxCollectionSize)
	v04MetaHalfBacked := append(bytes.Clone(v04Meta), halfBacking...)
	v04SpanField := func(field string) []byte {
		return msgp.AppendString(msgp.AppendMapHeader(msgp.AppendArrayHeader(msgp.AppendArrayHeader(nil, 1), 1), 1), field)
	}
	// [[{"span_events" / "span_links": [{"attributes": {...}}]}]]
	v04EventAttrsHalfBacked := msgp.AppendMapHeader(msgp.AppendString(msgp.AppendMapHeader(msgp.AppendArrayHeader(v04SpanField("span_events"), 1), 1), "attributes"), maxCollectionSize)
	v04EventAttrsHalfBacked = append(v04EventAttrsHalfBacked, halfBacking...)
	v04LinkAttrsHalfBacked := msgp.AppendMapHeader(msgp.AppendString(msgp.AppendMapHeader(msgp.AppendArrayHeader(v04SpanField("span_links"), 1), 1), "attributes"), maxCollectionSize)
	v04LinkAttrsHalfBacked = append(v04LinkAttrsHalfBacked, halfBacking...)
	v04Links := msgp.AppendArrayHeader(msgp.AppendString(msgp.AppendMapHeader(msgp.AppendArrayHeader(msgp.AppendArrayHeader(nil, 1), 1), 1), "span_links"), maxCollectionSize)

	// v0.5: [dictionary, traces]
	v05Dict := msgp.AppendArrayHeader(msgp.AppendArrayHeader(nil, 2), huge)
	v05Traces := msgp.AppendArrayHeader(msgp.AppendArrayHeader(msgp.AppendArrayHeader(nil, 2), 0), maxCollectionSize)

	for _, tc := range []struct {
		name   string
		decode func([]byte) error
		body   []byte
	}{
		{"v1 chunks", v1, v1Chunks},
		{"v1 chunks at limit", v1, v1ChunksAtLimit},
		{"v1 spans", v1, v1Spans},
		{"v1 span links", v1, v1Links},
		{"v1 link attributes", v1, v1LinkAttrs},
		{"v1 array value", v1, v1ArrayValue},
		{"v1 string table", v1, v1StringTable},
		{"v0.4 traces", v04, v04Traces},
		{"v0.4 traces at limit", v04, v04TracesAtLimit},
		{"v0.4 spans", v04, v04Spans},
		{"v0.4 meta", v04, v04Meta},
		{"v0.4 meta half backed", v04, v04MetaHalfBacked},
		{"v0.4 span event attributes half backed", v04, v04EventAttrsHalfBacked},
		{"v0.4 span link attributes half backed", v04, v04LinkAttrsHalfBacked},
		{"v0.4 span links", v04, v04Links},
		{"v0.5 dictionary", v05, v05Dict},
		{"v0.5 traces", v05, v05Traces},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var err error
			allocated := allocatedBytes(func() { err = tc.decode(tc.body) })
			assert.Error(t, err)
			assert.Less(t, allocated, uint64(maxAlloc), "decoding %d bytes allocated %d bytes", len(tc.body), allocated)
		})
	}
}

// TestDecodersRejectCountsAboveLimit checks the per-header count limit, which applies even when the
// input is long enough to hold that many elements.
func TestDecodersRejectCountsAboveLimit(t *testing.T) {
	nils := bytes.Repeat([]byte{0xc0}, maxCollectionSize+1) // msgpack nil
	t.Run("v1", func(t *testing.T) {
		b := msgp.AppendArrayHeader(msgp.AppendUint32(msgp.AppendMapHeader(nil, 1), 11), maxCollectionSize+1)
		tp := &InternalTracerPayload{}
		_, err := tp.UnmarshalMsg(append(b, nils...))
		assert.ErrorContains(t, err, "Array too large")
	})
	t.Run("v1 payload fields", func(t *testing.T) {
		b := msgp.AppendMapHeader(nil, maxCollectionSize+1)
		tp := &InternalTracerPayload{}
		_, err := tp.UnmarshalMsg(append(b, bytes.Repeat(nils, 2)...))
		assert.ErrorContains(t, err, "Map too large")
	})
	t.Run("v1 chunk fields", func(t *testing.T) {
		b := msgp.AppendMapHeader(nil, maxCollectionSize+1)
		tc := &InternalTraceChunk{Strings: NewStringTable()}
		_, err := tc.UnmarshalMsg(append(b, bytes.Repeat(nils, 2)...))
		assert.ErrorContains(t, err, "Map too large")
	})
	t.Run("v0.4", func(t *testing.T) {
		b := msgp.AppendArrayHeader(nil, maxCollectionSize+1)
		tp := &InternalTracerPayload{}
		_, err := tp.UnmarshalMsgConverted(append(b, nils...))
		assert.ErrorContains(t, err, "too long payload")
	})
}

func TestTraceChunkEnvAppVersionAttributes(t *testing.T) {
	t.Run("read and set string chunk attributes", func(t *testing.T) {
		strs := NewStringTable()
		c := NewInternalTraceChunk(strs, 1, "", nil, nil, false, nil, 0)
		assert.Empty(t, c.Env())
		assert.Empty(t, c.AppVersion())
		c.SetEnv("staging")
		c.SetAppVersion("v2")
		assert.Equal(t, "staging", c.Env())
		assert.Equal(t, "v2", c.AppVersion())
		c.SetEnv("prod")
		assert.Equal(t, "prod", c.Env())
		assert.Len(t, c.Attributes, 2, "SetEnv replaces the existing env attribute")
		back := fromProtoChunk(strs, c.ToProto())
		assert.Equal(t, "prod", back.Env())
		assert.Equal(t, "v2", back.AppVersion())
	})

	t.Run("non-string attributes mean no override", func(t *testing.T) {
		strs := NewStringTable()
		c := &InternalTraceChunk{Strings: strs, Attributes: map[uint32]*AnyValue{
			strs.Add("env"): {Value: &AnyValue_IntValue{IntValue: 3}},
		}}
		assert.Empty(t, c.Env())
	})

	t.Run("canonicalize normalizes env and drops empty or non-string overrides", func(t *testing.T) {
		strs := NewStringTable()
		c := NewInternalTraceChunk(strs, 1, "", nil, nil, false, nil, 0)
		c.SetEnv("PROD")
		c.Attributes[strs.Add("version")] = &AnyValue{Value: &AnyValue_IntValue{IntValue: 2}}
		c.SetStringAttribute("other", "kept")
		c.CanonicalizeEnvVersion(func(s string) string { return string(bytes.ToLower([]byte(s))) })
		assert.Equal(t, "prod", c.Env())
		assert.Len(t, c.Attributes, 2, "the non-string version attribute is removed")

		c.SetEnv("")
		c.CanonicalizeEnvVersion(nil)
		assert.Len(t, c.Attributes, 1, "the empty env attribute is removed")
		assert.Equal(t, "kept", strs.Get(c.Attributes[strs.Lookup("other")].GetStringValueRef()))
	})

	t.Run("canonicalize drops an env that normalizes to empty", func(t *testing.T) {
		strs := NewStringTable()
		c := NewInternalTraceChunk(strs, 1, "", nil, nil, false, nil, 0)
		c.SetEnv("!!!")
		c.SetAppVersion("v2")
		c.CanonicalizeEnvVersion(func(string) string { return "" })
		assert.Empty(t, c.Env())
		_, hasEnv := c.Attributes[strs.Lookup("env")]
		assert.False(t, hasEnv, "the env attribute is removed")
		assert.Equal(t, "v2", c.AppVersion())
	})

	t.Run("only native msgpack decode enables overrides", func(t *testing.T) {
		assert.False(t, (&InternalTracerPayload{}).ChunkEnvVersionOverridesEnabled())
		tp := &InternalTracerPayload{}
		_, err := tp.UnmarshalMsg(msgp.AppendMapHeader(nil, 0))
		require.NoError(t, err)
		assert.True(t, tp.ChunkEnvVersionOverridesEnabled())
	})

	t.Run("msgpack round trip", func(t *testing.T) {
		strs := NewStringTable()
		c := NewInternalTraceChunk(strs, 1, "", nil, nil, false, nil, 0)
		c.SetEnv("prod")
		c.SetAppVersion("1.2.3")
		bts, err := c.MarshalMsg(nil, NewSerializedStrings(uint32(strs.Len())))
		require.NoError(t, err)
		got := &InternalTraceChunk{Strings: NewStringTable()}
		_, err = got.UnmarshalMsg(bts)
		require.NoError(t, err)
		assert.Equal(t, "prod", got.Env())
		assert.Equal(t, "1.2.3", got.AppVersion())
	})
}

// TestDecodersBoundNestedAllocations checks that nested AnyValue arrays and key-value lists can't
// multiply allocations across nesting levels. Each level's count is bounded by the remaining input,
// but a payload that keeps enough trailing bytes to satisfy every level's check still forces one
// oversized make per level, up to maxAnyValueDepth, unless the slices are grown with append instead
// of sized from the declared count. See the allocation follow-ups noted on
// https://github.com/DataDog/datadog-agent/pull/59836
func TestDecodersBoundNestedAllocations(t *testing.T) {
	const maxAlloc = 1 << 20 // 1 MiB; the array-value case allocated ~128 MB before the fix
	// Trailing bytes so that a declared count of maxCollectionSize passes the remaining-input check
	// at every nesting level. The bytes are never decoded as elements; decoding fails once it reaches
	// them, by which point every level's make has already run.
	filler := bytes.Repeat([]byte{0xc0}, maxCollectionSize+1024)

	t.Run("array value", func(t *testing.T) {
		var b []byte
		for i := 0; i < maxAnyValueDepth; i++ {
			b = msgp.AppendArrayHeader(msgp.AppendUint32(b, 6), maxCollectionSize) // type 6 = arrayValue
		}
		b = append(b, filler...)
		var err error
		allocated := allocatedBytes(func() { _, _, err = UnmarshalAnyValue(b, NewStringTable()) })
		assert.Error(t, err)
		assert.Less(t, allocated, uint64(maxAlloc), "decoding %d bytes allocated %d bytes", len(b), allocated)
	})

	t.Run("key value list", func(t *testing.T) {
		// One triple (key, type 7 = keyValueList, nested list) at each level.
		var b []byte
		for i := 0; i < maxAnyValueDepth; i++ {
			b = msgp.AppendUint32(msgp.AppendUint32(msgp.AppendArrayHeader(b, maxCollectionSize-2), 0), 7)
		}
		b = msgp.AppendArrayHeader(b, maxCollectionSize-2)
		b = append(b, filler...)
		var err error
		allocated := allocatedBytes(func() { _, _, err = UnmarshalKeyValueList(b, NewStringTable()) })
		assert.Error(t, err)
		assert.Less(t, allocated, uint64(maxAlloc), "decoding %d bytes allocated %d bytes", len(b), allocated)
	})
}
