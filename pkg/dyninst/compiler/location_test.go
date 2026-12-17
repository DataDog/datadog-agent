// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && bpf

package compiler

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/dyninst/dwarf/loclist"
	"github.com/DataDog/datadog-agent/pkg/dyninst/ir"
)

func locationVariable(t *testing.T, expr []byte, ptrSize uint8) *ir.Variable {
	t.Helper()
	u64 := &ir.BaseType{TypeCommon: ir.TypeCommon{ByteSize: 8}}
	typ := &ir.StructureType{
		TypeCommon: ir.TypeCommon{Name: "threeWords", ByteSize: 24},
		RawFields:  []ir.Field{{Type: u64, Offset: 0}, {Type: u64, Offset: 8}, {Type: u64, Offset: 16}},
	}
	pieces, err := loclist.ParseInstructions(expr, ptrSize, 24)
	require.NoError(t, err)
	return &ir.Variable{Name: "escaped", Type: typ, Locations: []ir.Location{{Range: ir.PCRange{100, 200}, Pieces: pieces}}}
}

func TestEncodeLocationDeref(t *testing.T) {
	for _, ptrSize := range []uint8{4, 8} {
		for _, tc := range []struct {
			name         string
			expr         []byte
			offset, size uint32
			want         []Op
		}{
			{
				name: "escaped aggregate", expr: []byte{0x91, 0x68, 0x06}, size: 24,
				want: []Op{ExprLocationInitOp{Kind: LocationBaseCfa, Offset: ^uint64(23)}, ExprLocationDerefOp{PointerSize: ptrSize}, ExprLocationReadOp{Len: 24}},
			},
			{
				name: "narrow field after pointer read", expr: []byte{0x91, 0x68, 0x06}, offset: 10, size: 4,
				want: []Op{ExprLocationInitOp{Kind: LocationBaseCfa, Offset: ^uint64(23)}, ExprLocationDerefOp{PointerSize: ptrSize}, ExprLocationReadOp{Offset: 10, Len: 4}},
			},
			{
				name: "pointer chain", expr: []byte{0x9c, 0x06, 0x06}, size: 24,
				want: []Op{ExprLocationInitOp{Kind: LocationBaseCfa}, ExprLocationDerefOp{PointerSize: ptrSize}, ExprLocationDerefOp{PointerSize: ptrSize}, ExprLocationReadOp{Len: 24}},
			},
			{
				name: "register based memory", expr: []byte{0x73, 0x78}, size: 24,
				want: []Op{ExprLocationInitOp{Kind: LocationBaseRegister, Register: 3, Offset: ^uint64(7)}, ExprLocationReadOp{Len: 24}},
			},
			{
				name: "ARM64 SP address", expr: []byte{0x92, 31, 0x78, 0x06}, size: 24,
				want: []Op{ExprLocationInitOp{Kind: LocationBaseRegister, Register: 31, Offset: ^uint64(7)}, ExprLocationDerefOp{PointerSize: ptrSize}, ExprLocationReadOp{Len: 24}},
			},
			{
				name: "mixed pieces with unrelated unavailable field", expr: []byte{0x53, 0x93, 8, 0x73, 0x78, 0x06, 0x93, 8, 0x93, 8}, size: 16,
				want: []Op{ExprReadRegisterOp{Register: 3, Size: 8}, ExprLocationInitOp{Kind: LocationBaseRegister, Register: 3, Offset: ^uint64(7)}, ExprLocationDerefOp{PointerSize: ptrSize}, ExprLocationReadOp{Len: 8, OutputOffset: 8}},
			},
			{
				name: "unavailable field discards reads", expr: []byte{0x53, 0x93, 8, 0x91, 0x68, 0x06, 0x93, 8, 0x93, 8}, size: 24,
				want: []Op{ReturnOp{}},
			},
		} {
			t.Run(fmt.Sprintf("%s/ptr%d", tc.name, ptrSize), func(t *testing.T) {
				v := locationVariable(t, tc.expr, ptrSize)
				g := generator{}
				ops, err := g.EncodeLocationOp(150, &ir.LocationOp{Variable: v, Offset: tc.offset, ByteSize: tc.size}, 0, nil)
				require.NoError(t, err)
				require.Equal(t, tc.want, ops)
				ops, err = g.EncodeLocationOp(200, &ir.LocationOp{Variable: v, ByteSize: tc.size}, exprStatusIdxNone, nil)
				require.NoError(t, err)
				require.Equal(t, []Op{ReturnOp{}}, ops, "PC ranges are half open")
			})
		}
	}
}

// DW_OP_addr is a link-time address. Until location lowering can relocate it
// with the process's load bias, neither captures nor address-taking may use it.
func TestAbsoluteLocationRejected(t *testing.T) {
	for _, ptrSize := range []uint8{4, 8} {
		for _, derefs := range []int{0, 1, 2} {
			for _, exprStatusIdx := range []uint32{0, exprStatusIdxNone} {
				t.Run(fmt.Sprintf("ptr%d/derefs%d/status%d", ptrSize, derefs, exprStatusIdx), func(t *testing.T) {
					expr := append([]byte{0x03, 0x10}, make([]byte, ptrSize-1)...)
					for range derefs {
						expr = append(expr, 0x06)
					}
					v := locationVariable(t, expr, ptrSize)
					g := generator{}
					ops, err := g.EncodeLocationOp(150, &ir.LocationOp{Variable: v, ByteSize: 24}, exprStatusIdx, nil)
					require.ErrorIs(t, err, errUnsupportedAddrLocationOp)
					require.Empty(t, ops, "must not emit reads from an unrelocated address")

					prefix := []Op{ExprReadRegisterOp{Register: 1, Size: 8}}
					require.Equal(t, append(prefix, ReturnOp{}), appendExprLoadAddress(
						prefix, 150, &ir.ExprLoadAddressOp{Variable: v, Offset: 8, PointerBias: 3}, exprStatusIdx,
					), "address-taking must leave the expression absent without emitting address operations")
				})
			}
		}
	}
}

func TestLoadAddressDeref(t *testing.T) {
	v := locationVariable(t, []byte{0x91, 0x68, 0x06}, 8)
	ops := appendExprLoadAddress(nil, 150, &ir.ExprLoadAddressOp{Variable: v, Offset: 8, PointerBias: 3}, 0)
	require.Equal(t, []Op{
		ExprLocationInitOp{Kind: LocationBaseCfa, Offset: ^uint64(23)},
		ExprLocationDerefOp{PointerSize: 8},
		ExprLoadAddressOp{LocationKind: ExprAddressFromLocation, Offset: 8, PointerBias: 3},
	}, ops, "taking an address must not perform the implicit final read")
}

// Every failing memory-location operation must distinguish a capture (including
// status slot zero) from a condition. This also covers taking an address, which
// evaluates the pointer chain without a final variable-value read.
func TestMemoryLocationErrorChannel(t *testing.T) {
	for _, tc := range []struct {
		name          string
		exprStatusIdx uint32
	}{
		{"first capture", 0},
		{"later capture", 7},
		{"condition", exprStatusIdxNone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := locationVariable(t, []byte{0x91, 0x68, 0x06}, 8)
			g := generator{}
			ops, err := g.EncodeLocationOp(150, &ir.LocationOp{Variable: v, ByteSize: 24}, tc.exprStatusIdx, nil)
			require.NoError(t, err)
			init := ExprLocationInitOp{Kind: LocationBaseCfa, Offset: ^uint64(23), ExprStatusIdx: tc.exprStatusIdx}
			deref := ExprLocationDerefOp{PointerSize: 8, ExprStatusIdx: tc.exprStatusIdx}
			require.Equal(t, []Op{
				init,
				deref,
				ExprLocationReadOp{Len: 24, ExprStatusIdx: tc.exprStatusIdx},
			}, ops)
			require.Equal(t, []Op{
				init,
				deref,
				ExprLoadAddressOp{LocationKind: ExprAddressFromLocation},
			}, appendExprLoadAddress(nil, 150, &ir.ExprLoadAddressOp{Variable: v}, tc.exprStatusIdx))
		})
	}
}

func TestLocationInstructionEncoding(t *testing.T) {
	for _, tc := range []struct {
		op     Op
		opcode Opcode
		bytes  []byte
	}{
		{ExprLocationInitOp{Kind: LocationBaseRegister, Register: 3, Offset: ^uint64(7)}, OpcodeExprLocationInit, []byte{1, 3, 0xf8, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0, 0, 0, 0}},
		{ExprLocationInitOp{ExprStatusIdx: exprStatusIdxNone}, OpcodeExprLocationInit, []byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0xff, 0xff, 0xff, 0xff}},
		{ExprLocationDerefOp{PointerSize: 8}, OpcodeExprLocationDeref, []byte{8, 0, 0, 0, 0}},
		{ExprLocationDerefOp{PointerSize: 4}, OpcodeExprLocationDeref, []byte{4, 0, 0, 0, 0}},
		{ExprLocationDerefOp{PointerSize: 8, ExprStatusIdx: exprStatusIdxNone}, OpcodeExprLocationDeref, []byte{8, 0xff, 0xff, 0xff, 0xff}},
		{ExprLoadAddressOp{LocationKind: ExprAddressFromLocation, Offset: 8, PointerBias: 3}, OpcodeExprLoadAddress, []byte{3, 8, 0, 0, 0, 3, 0, 0, 0}},
		{ExprLocationReadOp{Offset: 0x102, Len: 24, OutputOffset: 8}, OpcodeExprLocationRead, []byte{2, 1, 0, 0, 24, 0, 0, 0, 8, 0, 0, 0, 0, 0, 0, 0}},
		{ExprLocationReadOp{Len: 8, ExprStatusIdx: exprStatusIdxNone}, OpcodeExprLocationRead, []byte{0, 0, 0, 0, 8, 0, 0, 0, 0, 0, 0, 0, 0xff, 0xff, 0xff, 0xff}},
		{ExprLocationReadOp{Len: 8, ExprStatusIdx: 0x01020304}, OpcodeExprLocationRead, []byte{0, 0, 0, 0, 8, 0, 0, 0, 0, 0, 0, 0, 4, 3, 2, 1}},
	} {
		inst, ok := makeInstruction(nil, tc.op).(staticInstruction)
		require.True(t, ok)
		require.Equal(t, tc.opcode, inst.opcode)
		require.Equal(t, tc.bytes, inst.bytes)
	}
}
