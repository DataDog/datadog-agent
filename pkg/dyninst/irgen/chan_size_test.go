// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && bpf

package irgen

import (
	"reflect"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/dyninst/ir"
	"github.com/DataDog/datadog-agent/pkg/dyninst/object"
	"github.com/DataDog/datadog-agent/pkg/dyninst/testprogs"
)

// TestChannelReturnPieces checks that a channel field of a register-assigned
// result takes up a pointer-sized register piece. The compiler lays the pieces
// out by their sizes, so a smaller piece would shift the fields that follow
// the channel.
func TestChannelReturnPieces(t *testing.T) {
	for _, cfg := range testprogs.MustGetCommonConfigs(t) {
		t.Run(cfg.String(), func(t *testing.T) {
			testChannelReturnPieces(t, cfg)
		})
	}
}

func testChannelReturnPieces(t *testing.T, cfg testprogs.Config) {
	obj, err := object.OpenElfFileWithDwarf(
		testprogs.MustGetBinary(t, "sample", cfg),
	)
	require.NoError(t, err)
	defer func() { require.NoError(t, obj.Close()) }()
	probes := slices.DeleteFunc(
		testprogs.MustGetProbeDefinitions(t, "sample"),
		func(p ir.ProbeDefinition) bool { return p.GetID() != "testChannel" },
	)
	require.Len(t, probes, 1)
	program, err := GenerateIR(1, obj, probes)
	require.NoError(t, err)
	require.Empty(t, program.Issues)

	var chanType *ir.GoChannelType
	for _, typ := range program.Types {
		if ct, ok := typ.(*ir.GoChannelType); ok && ct.GetName() == "chan bool" {
			chanType = ct
		}
	}
	require.NotNil(t, chanType)
	arch := object.Architecture(cfg.GOARCH)
	ptrSize := uint32(arch.PointerSize())

	// The result of a func() struct{ c chan bool; x int }.
	intType := &ir.BaseType{
		TypeCommon:       ir.TypeCommon{ID: 1 << 30, Name: "int", ByteSize: 8},
		GoTypeAttributes: ir.GoTypeAttributes{GoKind: reflect.Int},
	}
	structType := &ir.StructureType{
		TypeCommon: ir.TypeCommon{
			ID: 1<<30 + 1, Name: "main.withChan", ByteSize: ptrSize + 8,
		},
		GoTypeAttributes: ir.GoTypeAttributes{GoKind: reflect.Struct},
		RawFields: []ir.Field{
			{Name: "c", Offset: 0, Type: chanType},
			{Name: "x", Offset: ptrSize, Type: intType},
		},
	}
	result := &ir.Variable{
		Name: "~r0", Type: structType, Role: ir.VariableRoleReturn,
	}
	const returnPC = 0x1000
	subprogram := &ir.Subprogram{Variables: []*ir.Variable{result}}
	instances := []*ir.ProbeInstance{{
		Subprogram: subprogram,
		Events: []*ir.Event{{
			Kind:            ir.EventKindReturn,
			InjectionPoints: []ir.InjectionPoint{{PC: returnPC}},
		}},
	}}
	require.NoError(t, augmentReturnLocationsFromABI(arch, subprogram, instances))

	abi := abiForArch(arch)
	require.Equal(t, []ir.Location{{
		Range: ir.PCRange{returnPC, returnPC + 1},
		Pieces: []ir.Piece{
			{Size: ptrSize, Op: ir.Register{RegNo: abi.intRegs[0]}},
			{Size: 8, Op: ir.Register{RegNo: abi.intRegs[1]}},
		},
	}}, result.Locations)
}
