// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && bpf

package decode

import (
	"bytes"
	"encoding/binary"
	"reflect"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/DataDog/datadog-agent/pkg/dyninst/ir"
	"github.com/DataDog/datadog-agent/pkg/dyninst/output"
)

func TestFormatBaseType(t *testing.T) {
	tests := []struct {
		name     string
		typ      *ir.BaseType
		data     []byte
		expected string
	}{
		{
			name: "int64",
			typ: &ir.BaseType{
				TypeCommon:       ir.TypeCommon{Name: "int64", ByteSize: 8},
				GoTypeAttributes: ir.GoTypeAttributes{GoKind: reflect.Int64},
			},
			data:     int64ToBytes(42),
			expected: "42",
		},
		{
			name: "uint32",
			typ: &ir.BaseType{
				TypeCommon:       ir.TypeCommon{Name: "uint32", ByteSize: 4},
				GoTypeAttributes: ir.GoTypeAttributes{GoKind: reflect.Uint32},
			},
			data:     uint32ToBytes(100),
			expected: "100",
		},
		{
			name: "bool true",
			typ: &ir.BaseType{
				TypeCommon:       ir.TypeCommon{Name: "bool", ByteSize: 1},
				GoTypeAttributes: ir.GoTypeAttributes{GoKind: reflect.Bool},
			},
			data:     []byte{1},
			expected: "true",
		},
		{
			name: "bool false",
			typ: &ir.BaseType{
				TypeCommon:       ir.TypeCommon{Name: "bool", ByteSize: 1},
				GoTypeAttributes: ir.GoTypeAttributes{GoKind: reflect.Bool},
			},
			data:     []byte{0},
			expected: "false",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create minimal encodingContext for testing
			ctx := &encodingContext{
				typesByID: map[ir.TypeID]decoderType{
					tt.typ.GetID(): (*baseType)(tt.typ),
				},
				typesByGoRuntimeType: make(map[uint32]ir.TypeID),
				currentlyEncoding:    make(map[typeAndAddr]struct{}),
				dataItems:            make(map[typeAndAddr]output.DataItem),
			}

			var buf bytes.Buffer
			limits := &formatLimits{
				maxBytes:           maxLogLineBytes,
				maxCollectionItems: maxLogCollectionItems,
				maxFields:          maxLogFieldCount,
			}
			err := formatType(ctx, &buf, tt.typ, tt.data, limits)
			assert.NoError(t, err)
			assert.Equal(t, tt.expected, buf.String())
		})
	}
}

func TestFormatPointerCaptureDepth(t *testing.T) {
	pointee := &ir.BaseType{
		TypeCommon:       ir.TypeCommon{ID: 1, Name: "int64", ByteSize: 8},
		GoTypeAttributes: ir.GoTypeAttributes{GoKind: reflect.Int64},
	}
	pointer := &ir.PointerType{
		TypeCommon: ir.TypeCommon{ID: 2, Name: "*int64", ByteSize: 8},
		Pointee:    pointee,
	}
	ctx := &encodingContext{
		typesByID: map[ir.TypeID]decoderType{
			1: (*baseType)(pointee),
			2: (*pointerType)(pointer),
		},
		currentlyEncoding: make(map[typeAndAddr]struct{}),
		dataItems:         make(map[typeAndAddr]output.DataItem),
	}
	var errors []string
	limits := &formatLimits{
		maxBytes: maxLogLineBytes,
		onError:  func(msg string) { errors = append(errors, msg) },
	}
	var buf bytes.Buffer
	// A non-nil pointer without a captured pointee is the normal encoding
	// for reaching the configured capture depth, not an evaluation failure.
	err := formatType(ctx, &buf, pointer, uint64ToBytes(0xdeadbeef), limits)
	assert.NoError(t, err)
	assert.Equal(t, "{pointer: not captured at 0xdeadbeef}", buf.String())
	assert.Empty(t, errors)
}

// Missing pointer-chased data is a normal capture limit. A captured item
// explicitly marked as a failed read must still report an evaluation error.
func TestFormatCaptureLimitsAndReadFailures(t *testing.T) {
	const address = 0xdeadbeef
	stringHeader := binary.NativeEndian.AppendUint64(uint64ToBytes(address), 2)
	sliceHeader := binary.NativeEndian.AppendUint64(stringHeader, 2)
	mapHeader := binary.NativeEndian.AppendUint64(uint64ToBytes(1), address)
	smallMapHeader := binary.NativeEndian.AppendUint64(mapHeader, 0)
	largeMapHeader := binary.NativeEndian.AppendUint64(mapHeader, 1)
	mapType := &goSwissMapHeaderType{
		GoSwissMapHeaderType: &ir.GoSwissMapHeaderType{
			StructureType:     &ir.StructureType{TypeCommon: ir.TypeCommon{ID: 2, Name: "swiss map", ByteSize: 24}},
			TablePtrSliceType: &ir.GoSliceDataType{TypeCommon: ir.TypeCommon{ID: 1}},
		},
		usedOffset: 0, usedSize: 8,
		dirPtrOffset: 8, dirPtrSize: 8,
		dirLenOffset: 16, dirLenSize: 8,
		groupTypeID: 1,
	}
	tests := []struct {
		name        string
		typ         decoderType
		data        []byte
		marker      string
		readMarker  string
		readFailure string
	}{
		{
			name: "string",
			typ: &goStringHeaderType{GoStringHeaderType: &ir.GoStringHeaderType{
				StructureType: &ir.StructureType{TypeCommon: ir.TypeCommon{ID: 2, Name: "string", ByteSize: 16}},
				Data:          &ir.GoStringDataType{TypeCommon: ir.TypeCommon{ID: 1}},
			}},
			data:        stringHeader,
			marker:      "{string: failed to capture string data}",
			readMarker:  "{string: failed to capture string data}",
			readFailure: "string: failed to capture string data",
		},
		{
			name: "slice",
			typ: &goSliceHeaderType{
				StructureType: &ir.StructureType{TypeCommon: ir.TypeCommon{ID: 2, Name: "[]int64", ByteSize: 24}},
				Data: &ir.GoSliceDataType{
					TypeCommon: ir.TypeCommon{ID: 1},
					Element:    &ir.BaseType{TypeCommon: ir.TypeCommon{ID: 3, ByteSize: 8}},
				},
			},
			data:        sliceHeader,
			marker:      "{failed to capture slice: 2 elements}",
			readMarker:  "{failed to capture slice data: read failed}",
			readFailure: "failed to capture slice data: read failed",
		},
		{
			name:        "swiss map group",
			typ:         mapType,
			data:        smallMapHeader,
			marker:      "map[{swiss map: failed to capture group}, ...]",
			readMarker:  "map[{swiss map: failed to read group}, ...]",
			readFailure: "swiss map: failed to read group",
		},
		{
			name:        "swiss map tables",
			typ:         mapType,
			data:        largeMapHeader,
			marker:      "map[{swiss map: failed to capture tables}, ...]",
			readMarker:  "map[{swiss map: failed to read tables}, ...]",
			readFailure: "swiss map: failed to read tables",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, state := range []string{"capture limit", "failed read"} {
				t.Run(state, func(t *testing.T) {
					ctx := &encodingContext{
						typesByID:         map[ir.TypeID]decoderType{2: tt.typ},
						currentlyEncoding: make(map[typeAndAddr]struct{}),
						dataItems:         make(map[typeAndAddr]output.DataItem),
					}
					expected := tt.marker
					var expectedErrors []string
					if state == "failed read" {
						input := buildEvent([]eventDataItem{{
							typeID: ir.TypeID(1 | output.DataItemFailedReadMask), address: address,
						}})
						for item, err := range output.Event(input).DataItems() {
							if !assert.NoError(t, err) {
								return
							}
							ctx.dataItems[typeAndAddr{addr: address, irType: 1}] = item
						}
						expected = tt.readMarker
						expectedErrors = []string{tt.readFailure}
					}
					var errors []string
					limits := &formatLimits{
						maxBytes:           maxLogLineBytes,
						maxCollectionItems: maxLogCollectionItems,
						maxFields:          maxLogFieldCount,
						onError:            func(msg string) { errors = append(errors, msg) },
					}
					var buf bytes.Buffer
					err := formatType(ctx, &buf, tt.typ.irType(), tt.data, limits)
					assert.NoError(t, err)
					assert.Equal(t, expected, buf.String())
					assert.Equal(t, expectedErrors, errors)
				})
			}
		})
	}
}

func TestFormatStruct(t *testing.T) {
	// Create a simple struct type: User { ID: int64, Age: int32 }
	userType := &ir.StructureType{
		TypeCommon: ir.TypeCommon{
			ID:       1,
			Name:     "User",
			ByteSize: 12,
		},
		RawFields: []ir.Field{
			{
				Name:   "ID",
				Offset: 0,
				Type: &ir.BaseType{
					TypeCommon:       ir.TypeCommon{Name: "int64", ByteSize: 8},
					GoTypeAttributes: ir.GoTypeAttributes{GoKind: reflect.Int64},
				},
			},
			{
				Name:   "Age",
				Offset: 8,
				Type: &ir.BaseType{
					TypeCommon:       ir.TypeCommon{Name: "int32", ByteSize: 4},
					GoTypeAttributes: ir.GoTypeAttributes{GoKind: reflect.Int32},
				},
			},
		},
	}

	// Create data: ID=42, Age=30
	data := make([]byte, 12)
	binary.NativeEndian.PutUint64(data[0:8], 42)
	binary.NativeEndian.PutUint32(data[8:12], 30)

	// Create minimal encodingContext for testing
	ctx := &encodingContext{
		typesByID: map[ir.TypeID]decoderType{
			userType.GetID():                   (*structureType)(userType),
			userType.RawFields[0].Type.GetID(): (*baseType)(userType.RawFields[0].Type.(*ir.BaseType)),
			userType.RawFields[1].Type.GetID(): (*baseType)(userType.RawFields[1].Type.(*ir.BaseType)),
		},
		typesByGoRuntimeType: make(map[uint32]ir.TypeID),
		currentlyEncoding:    make(map[typeAndAddr]struct{}),
		dataItems:            make(map[typeAndAddr]output.DataItem),
	}

	var buf bytes.Buffer
	limits := &formatLimits{
		maxBytes:           maxLogLineBytes,
		maxCollectionItems: maxLogCollectionItems,
		maxFields:          maxLogFieldCount,
	}
	err := formatType(ctx, &buf, userType, data, limits)
	assert.NoError(t, err)
	assert.Equal(t, "{ID: 42, Age: 30}", buf.String())
}

func TestReadInt(t *testing.T) {
	tests := []struct {
		name     string
		data     []byte
		size     uint32
		expected int64
	}{
		{
			name:     "int8",
			data:     []byte{0xFF}, // -1
			size:     1,
			expected: -1,
		},
		{
			name:     "int16",
			data:     int16ToBytes(-1000),
			size:     2,
			expected: -1000,
		},
		{
			name:     "int32",
			data:     int32ToBytes(-100000),
			size:     4,
			expected: -100000,
		},
		{
			name:     "int64",
			data:     int64ToBytes(-9876543210),
			size:     8,
			expected: -9876543210,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := readInt(tt.data, tt.size)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestReadUint(t *testing.T) {
	tests := []struct {
		name     string
		data     []byte
		size     uint32
		expected uint64
	}{
		{
			name:     "uint8",
			data:     []byte{255},
			size:     1,
			expected: 255,
		},
		{
			name:     "uint16",
			data:     uint16ToBytes(65000),
			size:     2,
			expected: 65000,
		},
		{
			name:     "uint32",
			data:     uint32ToBytes(4000000000),
			size:     4,
			expected: 4000000000,
		},
		{
			name:     "uint64",
			data:     uint64ToBytes(18446744073709551615),
			size:     8,
			expected: 18446744073709551615,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := readUint(tt.data, tt.size)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestFormatUnresolvedPointeeType(t *testing.T) {
	typ := &ir.UnresolvedPointeeType{
		TypeCommon: ir.TypeCommon{ID: 1, Name: "unresolved"},
	}

	ctx := &encodingContext{
		typesByID: map[ir.TypeID]decoderType{
			typ.GetID(): (*unresolvedPointeeType)(typ),
		},
		typesByGoRuntimeType: make(map[uint32]ir.TypeID),
		currentlyEncoding:    make(map[typeAndAddr]struct{}),
		dataItems:            make(map[typeAndAddr]output.DataItem),
	}

	var buf bytes.Buffer
	limits := &formatLimits{
		maxBytes:           maxLogLineBytes,
		maxCollectionItems: maxLogCollectionItems,
		maxFields:          maxLogFieldCount,
	}
	err := formatType(ctx, &buf, typ, nil, limits)
	assert.NoError(t, err)
	assert.Equal(t, "{...}", buf.String())
}

// Helper functions - use NativeEndian for consistency with code

func int64ToBytes(v int64) []byte {
	b := make([]byte, 8)
	binary.NativeEndian.PutUint64(b, uint64(v))
	return b
}

func int32ToBytes(v int32) []byte {
	b := make([]byte, 4)
	binary.NativeEndian.PutUint32(b, uint32(v))
	return b
}

func int16ToBytes(v int16) []byte {
	b := make([]byte, 2)
	binary.NativeEndian.PutUint16(b, uint16(v))
	return b
}

func uint64ToBytes(v uint64) []byte {
	b := make([]byte, 8)
	binary.NativeEndian.PutUint64(b, v)
	return b
}

func uint32ToBytes(v uint32) []byte {
	b := make([]byte, 4)
	binary.NativeEndian.PutUint32(b, v)
	return b
}

func uint16ToBytes(v uint16) []byte {
	b := make([]byte, 2)
	binary.NativeEndian.PutUint16(b, v)
	return b
}
