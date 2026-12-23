// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package idx is used to unmarshal v1.0 Trace payloads
package idx

import (
	"runtime"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	vmsgp "github.com/vmihailenco/msgpack/v5"
)

var data = [2]interface{}{
	0: []string{
		0:  "baggage",
		1:  "item",
		2:  "elasticsearch.version",
		3:  "7.0",
		4:  "my-name",
		5:  "X",
		6:  "my-service",
		7:  "my-resource",
		8:  "_dd.sampling_rate_whatever",
		9:  "value whatever",
		10: "sql",
		11: "env",
		12: "some-env",
	},
	1: [][][12]interface{}{
		{
			{
				6,
				4,
				7,
				uint64(1),
				uint64(2),
				uint64(3),
				int64(123),
				int64(456),
				1,
				map[interface{}]interface{}{
					8:  9,
					0:  1,
					2:  3,
					11: 12,
				},
				map[interface{}]float64{
					5: 1.2,
				},
				10,
			},
		},
	},
}

func TestUnmarshalMsgDictionary(t *testing.T) {
	b, err := vmsgp.Marshal(&data)
	assert.NoError(t, err)

	var tp InternalTracerPayload
	if err := tp.UnmarshalMsgDictionary(b); err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, 1, len(tp.Chunks))
	assert.Equal(t, 1, len(tp.Chunks[0].Spans))
	sp := tp.Chunks[0].Spans[0]
	assert.Equal(t, "my-service", sp.Service())
	assert.Equal(t, "my-name", sp.Name())
	assert.Equal(t, "my-resource", sp.Resource())
	assert.Equal(t, uint64(2), sp.SpanID())
	assert.Equal(t, uint64(3), sp.ParentID())
	assert.Equal(t, uint64(123), sp.Start())
	assert.Equal(t, uint64(456), sp.Duration())
	assert.Equal(t, true, sp.Error())
	assert.Equal(t, "sql", sp.Type())
	baggageMeta, ok := sp.GetAttributeAsString("baggage")
	assert.True(t, ok)
	assert.Equal(t, "item", baggageMeta)
	elasticsearchVersionMeta, ok := sp.GetAttributeAsString("elasticsearch.version")
	assert.True(t, ok)
	assert.Equal(t, "7.0", elasticsearchVersionMeta)
	samplingRateMeta, ok := sp.GetAttributeAsString("_dd.sampling_rate_whatever")
	assert.True(t, ok)
	assert.Equal(t, "value whatever", samplingRateMeta)
	metricX, ok := sp.GetAttributeAsFloat64("X")
	assert.True(t, ok)
	assert.Equal(t, 1.2, metricX)

	assert.Equal(t, []byte{0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x1}, tp.Chunks[0].TraceID)
	assert.Equal(t, "some-env", tp.Env())
}

func TestUnmarshalMsgDictionaryLimitsSize(t *testing.T) {
	ps := [][]byte{
		// [dictionary of 0xffffffff strings] — the outer array declares 2 elements so it passes the
		// remaining-bytes check and the dictionary limit is what rejects the payload.
		[]byte("\x92\xdd\xff\xff\xff\xff"),
		[]byte("\x96\x97\xa40000\xa6000000\xa6000000\xa6000000\xa6000000\xa6000000\xa6000000\x96\x94\x9c\x00\x00\x0000\xd100000\xdf0000"),
		[]byte("\x90\x90\xddJ\xdc\x00A"),
		[]byte("\x9b\x91\xa20c\xdd\xe12]\b\xf60\x9a\x9a\x9a"),
	}
	for _, p := range ps {
		t.Run("", func(t *testing.T) {
			var tp InternalTracerPayload
			err := tp.UnmarshalMsgDictionary(p)
			assert.EqualError(t, err, "too long payload")
		})
	}
}

func TestUnmarshalMsgDictionaryRejectsInvalidStringRef(t *testing.T) {
	var tp InternalTracerPayload
	err := tp.UnmarshalMsgDictionary([]byte("\x91\x90\x91\x91\x9c\x0000000000\x80\x800"))
	assert.EqualError(t, err, "dictionary index 0 out of range")
}

// v05Span returns a v05 span whose service, name, resource and type use the given dictionary indices.
func v05Span(service, name, resource, typ int) [12]interface{} {
	return [12]interface{}{service, name, resource, uint64(1), uint64(2), uint64(0), int64(0), int64(0), 0,
		map[interface{}]interface{}{}, map[interface{}]float64{}, typ}
}

func TestUnmarshalMsgDictionaryStringRefs(t *testing.T) {
	for _, tc := range []struct {
		name     string
		dict     []string
		distinct int
	}{
		{"empty string at index 0", []string{"", "service", "name", "resource"}, 4},
		{"empty string at index 2", []string{"service", "name", "", "resource"}, 4},
		{"empty string at last index", []string{"service", "name", "resource", ""}, 4},
		{"no empty string", []string{"service", "name", "resource", "web"}, 5},
		{"repeated strings", []string{"service", "service", "", "service"}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, err := vmsgp.Marshal([2]interface{}{tc.dict, [][][12]interface{}{{v05Span(0, 1, 2, 3)}}})
			require.NoError(t, err)
			var tp InternalTracerPayload
			require.NoError(t, tp.UnmarshalMsgDictionary(b))

			sp := tp.Chunks[0].Spans[0]
			assert.Equal(t, tc.dict[0], sp.Service())
			assert.Equal(t, tc.dict[1], sp.Name())
			assert.Equal(t, tc.dict[2], sp.Resource())
			assert.Equal(t, tc.dict[3], sp.Type())
			assert.Equal(t, "", tp.Strings.Get(0))
			// Each distinct string is stored once; the span tag adds "_dd.convertedv1" and "v05".
			assert.Equal(t, tc.distinct+2, tp.Strings.Len())
			for i, str := range tc.dict {
				assert.Equal(t, str, tp.Strings.Get(tp.Strings.Lookup(str)), "dictionary entry %d", i)
			}
		})
	}

	t.Run("repeated strings share one index", func(t *testing.T) {
		b, err := vmsgp.Marshal([2]interface{}{[]string{"a", "b", "a", "b"}, [][][12]interface{}{{v05Span(0, 2, 1, 3)}}})
		require.NoError(t, err)
		var tp InternalTracerPayload
		require.NoError(t, tp.UnmarshalMsgDictionary(b))
		sp := tp.Chunks[0].Spans[0]
		assert.Equal(t, sp.span.ServiceRef, sp.span.NameRef)
		assert.Equal(t, sp.span.ResourceRef, sp.span.TypeRef)
		assert.NotEqual(t, sp.span.ServiceRef, sp.span.ResourceRef)
	})
}

// dictionaryDecodeAllocs returns the bytes allocated decoding a v05 payload whose dictionary holds n copies of str.
func dictionaryDecodeAllocs(t *testing.T, n int, str string) uint64 {
	dict := make([]string, n)
	for i := range dict {
		dict[i] = str
	}
	b, err := vmsgp.Marshal([2]interface{}{dict, [][][12]interface{}{{v05Span(n-1, 0, 0, 0)}}})
	require.NoError(t, err)

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	var tp InternalTracerPayload
	require.NoError(t, tp.UnmarshalMsgDictionary(b))
	runtime.ReadMemStats(&after)
	require.Equal(t, str, tp.Chunks[0].Spans[0].Service())
	return after.TotalAlloc - before.TotalAlloc
}

func TestUnmarshalMsgDictionaryAllocationsFollowDistinctStrings(t *testing.T) {
	// Both sizes are above maxCollectionSize, so the difference is the cost of the extra entries alone.
	const small, large = 1 << 20, 2 << 20
	for _, str := range []string{"", "a", "a-repeated-multi-byte-dictionary-string"} {
		t.Run("repeated "+strconv.Quote(str), func(t *testing.T) {
			perEntry := float64(dictionaryDecodeAllocs(t, large, str)-dictionaryDecodeAllocs(t, small, str)) / (large - small)
			// One uint32 index per entry; a string slice or map sized by the entry count takes 16+ bytes.
			assert.Less(t, perEntry, 8.0)
		})
	}
}
