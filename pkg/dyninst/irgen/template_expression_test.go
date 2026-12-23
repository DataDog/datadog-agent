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
	"github.com/DataDog/datadog-agent/pkg/dyninst/rcjson"
	"github.com/DataDog/datadog-agent/pkg/dyninst/redaction"
)

func TestTemplateFloatRegisterErrors(t *testing.T) {
	for _, event := range []struct {
		name string
		kind ir.EventKind
		role ir.VariableRole
	}{
		{name: "entry", kind: ir.EventKindEntry, role: ir.VariableRoleParameter},
		{name: "line", kind: ir.EventKindLine, role: ir.VariableRoleLocal},
	} {
		for _, tc := range []struct {
			name            string
			kind            reflect.Kind
			register        bool
			wantUnsupported bool
		}{
			{name: "register_float32", kind: reflect.Float32, register: true, wantUnsupported: true},
			{name: "register_float64", kind: reflect.Float64, register: true, wantUnsupported: true},
			{name: "memory_float32", kind: reflect.Float32},
			{name: "memory_float64", kind: reflect.Float64},
			{name: "register_int", kind: reflect.Int, register: true},
		} {
			t.Run(event.name+"/"+tc.name, func(t *testing.T) {
				definition, err := rcjson.UnmarshalProbe([]byte(`{
					"id": "float-template", "type": "LOG_PROBE", "version": 1,
					"where": {"methodName": "main.f"},
					"segments": [
						{"dsl": "x", "json": {"ref": "x"}},
						{"dsl": "x == 1", "json": {"eq": [{"ref": "x"}, 1]}},
						{"dsl": "missing", "json": {"ref": "missing"}}
					]
				}`))
				require.NoError(t, err)
				var op ir.PieceOp = ir.Cfa{}
				if tc.register {
					op = ir.Register{}
				}
				v := &ir.Variable{
					Name: "x",
					Role: event.role,
					Type: &ir.BaseType{
						TypeCommon:       ir.TypeCommon{ID: 1},
						GoTypeAttributes: ir.GoTypeAttributes{GoKind: tc.kind},
					},
					Locations: []ir.Location{{Range: ir.PCRange{1, 3}, Pieces: []ir.Piece{{Size: 8, Op: op}}}},
				}
				probe := &ir.Probe{
					ProbeDefinition: definition,
					Instances: []ir.ProbeInstance{{
						Subprogram: &ir.Subprogram{Variables: []*ir.Variable{v}},
						Events:     []*ir.Event{{Kind: event.kind, InjectionPoints: []ir.InjectionPoint{{PC: 2}}}},
					}},
				}
				analyzed, _ := analyzeAllProbes([]*ir.Probe{probe}, nil, &typeCatalog{}, &redaction.Config{})
				require.Len(t, analyzed, 1)
				segments := analyzed[0].template.Segments
				require.Len(t, segments, 3)
				for i, dsl := range []string{"x", "x == 1"} {
					if tc.wantUnsupported {
						require.Equal(t, ir.InvalidSegment{
							DSL:   dsl,
							Error: `cannot evaluate "x": reading floating-point registers is not supported`,
						}, segments[i])
					} else {
						require.IsType(t, &ir.JSONSegment{}, segments[i])
					}
				}
				if tc.wantUnsupported {
					require.Empty(t, analyzed[0].expressions)
				} else {
					require.Len(t, analyzed[0].expressions, 2)
				}
				require.Equal(t, ir.InvalidSegment{
					DSL: "missing", Error: `failed to resolve reference "missing"`,
				}, segments[2])
			})
		}
	}
}
