// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && bpf

package decode

import (
	"encoding/binary"
	"reflect"
	"strings"
	"testing"

	"github.com/go-json-experiment/json/jsontext"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/dyninst/ir"
	"github.com/DataDog/datadog-agent/pkg/dyninst/output"
)

// sliceContext returns an encoding context with the types of a []struct{}, of
// a [n]struct{} and of a []int, and their IDs. The []int's data is captured
// at 0x2000, with ints elements.
func sliceContext(
	t *testing.T, n uint32, ints int,
) (c *encodingContext, sliceID, arrayID, intSliceID ir.TypeID) {
	intType := &ir.BaseType{
		TypeCommon:       ir.TypeCommon{ID: 1, Name: "int", ByteSize: 8},
		GoTypeAttributes: ir.GoTypeAttributes{GoKind: reflect.Int},
	}
	emptyType := &ir.StructureType{
		TypeCommon:       ir.TypeCommon{ID: 2, Name: "struct {}", ByteSize: 0},
		GoTypeAttributes: ir.GoTypeAttributes{GoKind: reflect.Struct},
	}
	ptrType := &ir.PointerType{
		TypeCommon:       ir.TypeCommon{ID: 3, Name: "*struct {}", ByteSize: 8},
		GoTypeAttributes: ir.GoTypeAttributes{GoKind: reflect.Pointer},
		Pointee:          emptyType,
	}
	dataType := &ir.GoSliceDataType{
		TypeCommon: ir.TypeCommon{ID: 4, Name: "[]struct {}.array"},
		Element:    emptyType,
	}
	sliceType := &ir.GoSliceHeaderType{
		StructureType: &ir.StructureType{
			TypeCommon:       ir.TypeCommon{ID: 5, Name: "[]struct {}", ByteSize: 24},
			GoTypeAttributes: ir.GoTypeAttributes{GoKind: reflect.Slice},
			RawFields: []ir.Field{
				{Name: "array", Offset: 0, Type: ptrType},
				{Name: "len", Offset: 8, Type: intType},
				{Name: "cap", Offset: 16, Type: intType},
			},
		},
		Data: dataType,
	}
	arrType := &ir.ArrayType{
		TypeCommon:       ir.TypeCommon{ID: 6, Name: "[n]struct {}", ByteSize: 0},
		GoTypeAttributes: ir.GoTypeAttributes{GoKind: reflect.Array},
		Count:            n,
		Element:          emptyType,
	}
	intPtrType := &ir.PointerType{
		TypeCommon:       ir.TypeCommon{ID: 7, Name: "*int", ByteSize: 8},
		GoTypeAttributes: ir.GoTypeAttributes{GoKind: reflect.Pointer},
		Pointee:          intType,
	}
	intDataType := &ir.GoSliceDataType{
		TypeCommon: ir.TypeCommon{ID: 8, Name: "[]int.array"},
		Element:    intType,
	}
	intSliceType := &ir.GoSliceHeaderType{
		StructureType: &ir.StructureType{
			TypeCommon:       ir.TypeCommon{ID: 9, Name: "[]int", ByteSize: 24},
			GoTypeAttributes: ir.GoTypeAttributes{GoKind: reflect.Slice},
			RawFields: []ir.Field{
				{Name: "array", Offset: 0, Type: intPtrType},
				{Name: "len", Offset: 8, Type: intType},
				{Name: "cap", Offset: 16, Type: intType},
			},
		},
		Data: intDataType,
	}
	c = &encodingContext{
		typesByID: map[ir.TypeID]decoderType{
			intType.GetID():      (*baseType)(intType),
			emptyType.GetID():    (*structureType)(emptyType),
			ptrType.GetID():      (*pointerType)(ptrType),
			dataType.GetID():     (*goSliceDataType)(dataType),
			sliceType.GetID():    (*goSliceHeaderType)(sliceType),
			arrType.GetID():      (*arrayType)(arrType),
			intPtrType.GetID():   (*pointerType)(intPtrType),
			intDataType.GetID():  (*goSliceDataType)(intDataType),
			intSliceType.GetID(): (*goSliceHeaderType)(intSliceType),
		},
		typesByGoRuntimeType: map[uint32]ir.TypeID{},
		currentlyEncoding:    map[typeAndAddr]struct{}{},
		dataItems:            map[typeAndAddr]output.DataItem{},
	}
	items := []eventDataItem{{
		typeID: intDataType.GetID(), address: 0x2000, data: make([]byte, 8*ints),
	}}
	for item, err := range output.Event(buildEvent(items)).DataItems() {
		require.NoError(t, err)
		key := typeAndAddr{addr: item.Header().Address, irType: item.Type()}
		c.dataItems[key] = item
	}
	return c, sliceType.GetID(), arrType.GetID(), intSliceType.GetID()
}

func sliceHeader(addr, length uint64) []byte {
	data := make([]byte, 24)
	binary.NativeEndian.PutUint64(data[0:], addr)
	binary.NativeEndian.PutUint64(data[8:], length)
	binary.NativeEndian.PutUint64(data[16:], length)
	return data
}

// TestSliceLengthBounded checks that the encoding of a collection lists a
// bounded number of its elements, however long the collection is: as many as
// the capture holds, and a bounded number of a zero-sized type, which the
// capture holds no data for.
func TestSliceLengthBounded(t *testing.T) {
	const long = 1 << 20
	encode := func(c *encodingContext, id ir.TypeID, data []byte) string {
		var buf []byte
		enc := jsontext.NewEncoder(&jsonBuf{buf: &buf})
		require.NoError(t, encodeValue(c, enc, id, data, "v"))
		return string(buf)
	}
	elements := func(out string) int {
		return strings.Count(out, `"type":"struct {}"`)
	}

	c, sliceID, arrayID, intSliceID := sliceContext(t, long, 3 /* ints */)
	t.Run("long slice", func(t *testing.T) {
		out := encode(c, sliceID, sliceHeader(0x1000, long))
		require.Less(t, len(out), 64<<10)
		require.Equal(t, maxZeroSizedElements, elements(out))
		require.Contains(t, out, `"size":"1048576"`)
		require.Contains(t, out, `"notCapturedReason":"collectionSize"`)
	})
	t.Run("short slice", func(t *testing.T) {
		out := encode(c, sliceID, sliceHeader(0x1000, 3))
		require.Equal(t, 3, elements(out))
		require.NotContains(t, out, "notCapturedReason")
	})
	t.Run("long array", func(t *testing.T) {
		out := encode(c, arrayID, nil)
		require.Less(t, len(out), 64<<10)
		require.Equal(t, maxZeroSizedElements, elements(out))
		require.Contains(t, out, `"notCapturedReason":"collectionSize"`)
	})
	t.Run("captured slice of garbage length", func(t *testing.T) {
		out := encode(c, intSliceID, sliceHeader(0x2000, 1<<63+5))
		require.Equal(t, 3, strings.Count(out, `"type":"int"`))
		require.Contains(t, out, `"size":"9223372036854775813"`)
		require.Contains(t, out, `"notCapturedReason":"collectionSize"`)
	})
}
