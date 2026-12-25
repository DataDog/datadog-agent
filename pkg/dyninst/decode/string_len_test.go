// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && bpf

package decode

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/go-json-experiment/json/jsontext"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/dyninst/ir"
	"github.com/DataDog/datadog-agent/pkg/dyninst/output"
)

// A string header read from the program's memory can hold any length, such
// as a variable that a line probe reads before it is set. The decoder shows
// the bytes that were captured, whatever the length says.
func TestStringHeaderWithHugeLength(t *testing.T) {
	const address = 0x1000
	typ := &goStringHeaderType{
		GoStringHeaderType: &ir.GoStringHeaderType{
			StructureType: &ir.StructureType{TypeCommon: ir.TypeCommon{ID: 2, Name: "string", ByteSize: 16}},
			Data:          &ir.GoStringDataType{TypeCommon: ir.TypeCommon{ID: 1}},
		},
		strFieldOffset: 0,
		strFieldSize:   8,
		lenFieldOffset: 8,
		lenFieldSize:   8,
	}
	header := make([]byte, 16)
	binary.NativeEndian.PutUint64(header[0:8], address)
	binary.NativeEndian.PutUint64(header[8:16], 1<<63|5)

	c := &encodingContext{
		typesByID:         map[ir.TypeID]decoderType{2: typ},
		currentlyEncoding: make(map[typeAndAddr]struct{}),
		dataItems:         make(map[typeAndAddr]output.DataItem),
	}
	input := buildEvent([]eventDataItem{{typeID: 1, address: address, data: []byte("hello")}})
	for item, err := range output.Event(input).DataItems() {
		require.NoError(t, err)
		c.dataItems[typeAndAddr{addr: address, irType: 1}] = item
	}

	var buf bytes.Buffer
	enc := jsontext.NewEncoder(&buf)
	require.NoError(t, enc.WriteToken(jsontext.BeginObject))
	require.NoError(t, typ.encodeValueFields(c, enc, header))
	require.NoError(t, enc.WriteToken(jsontext.EndObject))
	require.Equal(t,
		`{"size":"9223372036854775813","truncated":true,"value":"hello"}`+"\n",
		buf.String())

	buf.Reset()
	limits := &formatLimits{
		maxBytes:           maxLogLineBytes,
		maxCollectionItems: maxLogCollectionItems,
		maxFields:          maxLogFieldCount,
	}
	require.NoError(t, typ.formatValueFields(c, &buf, header, limits))
	require.Equal(t, "hello"+formatEllipsis, buf.String())

	s, ok := typ.stringValue(c, header)
	require.True(t, ok)
	require.Equal(t, "hello", s)
}
