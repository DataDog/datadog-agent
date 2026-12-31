// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && bpf

package decode

import (
	"encoding/binary"
	"reflect"
	"testing"

	"github.com/go-json-experiment/json/jsontext"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/dyninst/ir"
	"github.com/DataDog/datadog-agent/pkg/dyninst/output"
)

// diamondChain returns an encoding context holding n captured nodes of the
// type `struct { L, R *node; V int64 }`, where both pointers of a node point
// at the next one: 2^(n-1) paths lead from the first node to the last. It
// also returns the first node's type and data.
func diamondChain(t *testing.T, n int) (*encodingContext, ir.TypeID, []byte) {
	intType := &ir.BaseType{
		TypeCommon:       ir.TypeCommon{ID: 3, Name: "int64", ByteSize: 8},
		GoTypeAttributes: ir.GoTypeAttributes{GoKind: reflect.Int64},
	}
	nodeType := &ir.StructureType{
		TypeCommon:       ir.TypeCommon{ID: 1, Name: "node", ByteSize: 24},
		GoTypeAttributes: ir.GoTypeAttributes{GoKind: reflect.Struct},
	}
	ptrType := &ir.PointerType{
		TypeCommon:       ir.TypeCommon{ID: 2, Name: "*node", ByteSize: 8},
		GoTypeAttributes: ir.GoTypeAttributes{GoKind: reflect.Pointer},
		Pointee:          nodeType,
	}
	nodeType.RawFields = []ir.Field{
		{Name: "L", Offset: 0, Type: ptrType},
		{Name: "R", Offset: 8, Type: ptrType},
		{Name: "V", Offset: 16, Type: intType},
	}
	addr := func(i int) uint64 { return 0x1000 + uint64(i)*0x100 }
	nodeData := func(i int) []byte {
		data := make([]byte, 24)
		if i+1 < n {
			binary.NativeEndian.PutUint64(data[0:], addr(i+1))
			binary.NativeEndian.PutUint64(data[8:], addr(i+1))
		}
		binary.NativeEndian.PutUint64(data[16:], uint64(i))
		return data
	}
	var items []eventDataItem
	for i := 1; i < n; i++ {
		items = append(items, eventDataItem{
			typeID: nodeType.GetID(), address: addr(i), data: nodeData(i),
		})
	}
	c := &encodingContext{
		typesByID: map[ir.TypeID]decoderType{
			nodeType.GetID(): (*structureType)(nodeType),
			ptrType.GetID():  (*pointerType)(ptrType),
			intType.GetID():  (*baseType)(intType),
		},
		typesByGoRuntimeType: map[uint32]ir.TypeID{},
		currentlyEncoding:    map[typeAndAddr]struct{}{},
		dataItems:            map[typeAndAddr]output.DataItem{},
	}
	for item, err := range output.Event(buildEvent(items)).DataItems() {
		require.NoError(t, err)
		c.dataItems[typeAndAddr{addr: item.Header().Address, irType: item.Type()}] = item
	}
	return c, nodeType.GetID(), nodeData(0)
}

// TestEncodedSizeBound checks that the encoding of values that share the
// objects they point at stays bounded in size, however many paths lead
// through them.
func TestEncodedSizeBound(t *testing.T) {
	c, id, data := diamondChain(t, 16)
	var buf []byte
	enc := jsontext.NewEncoder(&jsonBuf{buf: &buf})
	require.NoError(t, encodeValue(c, enc, id, data, "node"))
	out := string(buf)
	require.Less(t, len(out), maxEncodedBytes+64<<10)
	require.Contains(t, out, `"notCapturedReason":"pruned"`)
}
