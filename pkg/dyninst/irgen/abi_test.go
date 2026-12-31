// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && bpf

package irgen

import (
	"reflect"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/dyninst/ir"
)

// TestFixSpillSlotParamLocations models the wrapper that the compiler
// generates for a promoted method, func (r *T) M(a I, arr [4]int, n int),
// whose DWARF places r and a in their spill slots for the whole function.
func TestFixSpillSlotParamLocations(t *testing.T) {
	const lowPC, highPC, linePC = 0x1000, 0x1020, 0x1008
	intType := &ir.BaseType{
		TypeCommon:       ir.TypeCommon{Name: "int", ByteSize: 8},
		GoTypeAttributes: ir.GoTypeAttributes{GoKind: reflect.Int},
	}
	whole := ir.PCRange{lowPC, highPC}
	cfa := func(offset int32, size uint32) []ir.Piece {
		return []ir.Piece{{Size: size, Op: ir.Cfa{CfaOffset: offset}}}
	}
	regs := func(regNos ...uint8) []ir.Piece {
		var pieces []ir.Piece
		for _, r := range regNos {
			pieces = append(pieces, ir.Piece{Size: 8, Op: ir.Register{RegNo: r}})
		}
		return pieces
	}
	makeSubprogram := func() *ir.Subprogram {
		param := func(name string, typ ir.Type, locs ...ir.Location) *ir.Variable {
			return &ir.Variable{
				Name: name, Type: typ, Role: ir.VariableRoleParameter,
				Locations: locs, DictIndex: -1,
			}
		}
		return &ir.Subprogram{
			OutOfLinePCRanges: []ir.PCRange{whole},
			Variables: []*ir.Variable{
				param("r", &ir.PointerType{TypeCommon: ir.TypeCommon{ByteSize: 8}},
					ir.Location{Range: whole, Pieces: cfa(40 /* offset */, 8 /* size */)}),
				param("a", &ir.GoInterfaceType{TypeCommon: ir.TypeCommon{ByteSize: 16}},
					ir.Location{Range: whole, Pieces: cfa(48 /* offset */, 16 /* size */)}),
				// A stack-assigned parameter, which the caller writes.
				param("arr", &ir.ArrayType{
					TypeCommon: ir.TypeCommon{ByteSize: 32},
					Count:      4, HasCount: true, Element: intType,
				}, ir.Location{Range: whole, Pieces: cfa(8 /* offset */, 32 /* size */)}),
				// A parameter whose DWARF has it in a register at entry.
				param("n", intType,
					ir.Location{Range: ir.PCRange{lowPC, linePC}, Pieces: regs(3)},
					ir.Location{Range: ir.PCRange{linePC, highPC}, Pieces: cfa(64 /* offset */, 8 /* size */)}),
			},
		}
	}
	instances := func(sp *ir.Subprogram) []*ir.ProbeInstance {
		return []*ir.ProbeInstance{{
			Subprogram: sp,
			Events: []*ir.Event{
				{Kind: ir.EventKindEntry, InjectionPoints: []ir.InjectionPoint{{PC: lowPC}}},
				{Kind: ir.EventKindLine, InjectionPoints: []ir.InjectionPoint{{PC: linePC}}},
			},
		}}
	}
	locations := func(sp *ir.Subprogram) map[string][]ir.Location {
		m := make(map[string][]ir.Location)
		for _, v := range sp.Variables {
			m[v.Name] = v.Locations
		}
		return m
	}
	entry := ir.PCRange{lowPC, lowPC + 1}

	t.Run("registers at entry", func(t *testing.T) {
		sp := makeSubprogram()
		orig := locations(makeSubprogram())
		fixSpillSlotParamLocations("arm64", sp, instances(sp))
		got := locations(sp)
		require.Equal(t, []ir.Location{{Range: entry, Pieces: regs(0)}}, got["r"])
		require.Equal(t, []ir.Location{{Range: entry, Pieces: regs(1, 2)}}, got["a"])
		require.Equal(t, orig["arr"], got["arr"])
		require.Equal(t, orig["n"], got["n"])
	})

	t.Run("unknown registers", func(t *testing.T) {
		sp := makeSubprogram()
		// A variable typed by the generic dictionary means that the
		// dictionary takes a register.
		sp.Variables = append(sp.Variables, &ir.Variable{
			Name: "x", Type: intType, Role: ir.VariableRoleLocal, DictIndex: 0,
		})
		fixSpillSlotParamLocations("arm64", sp, instances(sp))
		got := locations(sp)
		require.Empty(t, got["r"])
		require.Empty(t, got["a"])
	})
}
