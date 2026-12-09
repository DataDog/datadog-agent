// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && bpf

package compiler

import (
	"encoding/binary"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/dyninst/ir"
)

func TestPrepareEventRootInstructionEncoding(t *testing.T) {
	rootType := &ir.EventRootType{
		TypeCommon: ir.TypeCommon{
			ID:       0x12345678,
			ByteSize: 0x90abcdef,
		},
	}

	inst, ok := makeInstruction(nil, PrepareEventRootOp{
		EventRootType: rootType,
	}).(staticInstruction)
	require.True(t, ok)
	require.Equal(t, OpcodePrepareEventRoot, inst.opcode)
	require.Len(t, inst.bytes, 8)
	require.Equal(t, uint32(0x12345678), binary.LittleEndian.Uint32(inst.bytes[0:4]))
	require.Equal(t, uint32(0x90abcdef), binary.LittleEndian.Uint32(inst.bytes[4:8]))
}

func TestStringInstructionEncoding(t *testing.T) {
	save, ok := makeInstruction(nil, ExprSaveStringLHSOp{}).(staticInstruction)
	require.True(t, ok)
	require.Equal(t, OpcodeExprSaveStringLHS, save.opcode)
	require.Empty(t, save.bytes)

	predicate, ok := makeInstruction(nil, ExprStringPredicateOp{
		Kind: ir.StringContains, Data: []byte("needle"), ExprStatusIdx: 7,
	}).(staticInstruction)
	require.True(t, ok)
	require.Equal(t, OpcodeExprStringPredicate, predicate.opcode)
	require.Equal(t, []byte{3, 7, 0, 0, 0, 6, 0, 'n', 'e', 'e', 'd', 'l', 'e'}, predicate.bytes)

	substr, ok := makeInstruction(nil, ExprSubstringOp{Start: 1, End: 4, ExprStatusIdx: 9}).(staticInstruction)
	require.True(t, ok)
	require.Equal(t, OpcodeExprSubstring, substr.opcode)
	require.Equal(t, []byte{1, 0, 0, 0, 4, 0, 0, 0, 9, 0, 0, 0}, substr.bytes)

	cmp, ok := makeInstruction(nil, ExprCmpDynamicStringOp{Op: ir.CmpGe, ExprStatusIdx: exprStatusIdxNone}).(staticInstruction)
	require.True(t, ok)
	require.Equal(t, OpcodeExprCmpDynamicString, cmp.opcode)
	require.Equal(t, []byte{byte(ir.CmpGe), 255, 255, 255, 255}, cmp.bytes)
}

func TestStringOpsLowerInConditionsAndFilters(t *testing.T) {
	irOps := []ir.ExpressionOp{
		&ir.ExprSaveStringLHSOp{},
		&ir.ExprStringPredicateOp{Kind: ir.StringStartsWith, Data: []byte("pre")},
		&ir.ExprSubstringOp{Start: 1, End: 3},
		&ir.ExprCmpDynamicStringOp{Op: ir.CmpEq},
	}
	want := []Op{
		ExprSaveStringLHSOp{},
		ExprStringPredicateOp{Kind: ir.StringStartsWith, Data: []byte("pre"), ExprStatusIdx: exprStatusIdxNone},
		ExprSubstringOp{Start: 1, End: 3, ExprStatusIdx: exprStatusIdxNone},
		ExprCmpDynamicStringOp{Op: ir.CmpEq, ExprStatusIdx: exprStatusIdxNone},
	}
	g := &generator{}
	condition, err := g.appendConditionOps(0, irOps, nil, nil)
	require.NoError(t, err)
	require.Equal(t, want, condition)
	slice, err := lowerExpressionOps(g, irOps, nil, false)
	require.NoError(t, err)
	want = append(want, ReturnOp{})
	require.Equal(t, want, slice)
	mapOps, err := lowerMapFilterEnqueueOps(g, irOps, nil, false, nil, nil, false, nil, 0)
	require.NoError(t, err)
	require.Equal(t, slice, mapOps)
}

func TestGoContextChainInstructionEncoding(t *testing.T) {
	init, ok := makeInstruction(nil, GoContextChainInitOp{ImplTypeID: 0xdeadbeef}).(staticInstruction)
	require.True(t, ok)
	require.Equal(t, OpcodeGoContextChainInit, init.opcode)
	require.Len(t, init.bytes, 4)
	require.Equal(t, uint32(0xdeadbeef), binary.LittleEndian.Uint32(init.bytes[0:4]))

	hop, ok := makeInstruction(nil, GoContextChainHopOp{}).(staticInstruction)
	require.True(t, ok)
	require.Equal(t, OpcodeGoContextChainHop, hop.opcode)
	require.Empty(t, hop.bytes)
}
