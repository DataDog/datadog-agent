// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && bpf

package irgen

import (
	"reflect"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/dyninst/exprlang"
	"github.com/DataDog/datadog-agent/pkg/dyninst/ir"
)

func stringExpressionCatalog() (*typeCatalog, *ir.Variable) {
	lenType := &ir.BaseType{TypeCommon: ir.TypeCommon{ID: 3, Name: "int", ByteSize: 8}, GoTypeAttributes: ir.GoTypeAttributes{GoKind: reflect.Int}}
	strType := &ir.GoStringHeaderType{StructureType: &ir.StructureType{
		TypeCommon: ir.TypeCommon{ID: 1, Name: "string", ByteSize: 16},
		RawFields:  []ir.Field{{Name: "len", Offset: 8, Type: lenType}},
	}}
	boolType := &ir.BaseType{TypeCommon: ir.TypeCommon{ID: 2, Name: "bool", ByteSize: 1}, GoTypeAttributes: ir.GoTypeAttributes{GoKind: reflect.Bool}}
	tc := &typeCatalog{boolType: 2, typesByID: map[ir.TypeID]ir.Type{1: strType, 2: boolType, 3: lenType}}
	return tc, &ir.Variable{Name: "s", Type: strType, Role: ir.VariableRoleParameter}
}

func TestStringExplorationUsesCanonicalType(t *testing.T) {
	tc, root := stringExpressionCatalog()
	raw := root.Type.(*ir.GoStringHeaderType).StructureType
	for _, source := range []string{
		`{"substring":[{"ref":"s"},0,3]}`,
		`{"eq":[{"ref":"s"},{"ref":"s"}]}`,
	} {
		e, err := exprlang.Parse([]byte(source))
		require.NoError(t, err)
		_, err = exploreExpressionTypes(e, raw, tc, "", nil)
		require.NoError(t, err)
	}
}

func TestStringExpressionResolution(t *testing.T) {
	for _, c := range []struct {
		name, json string
		kind       ir.StringPredicate
	}{
		{"prefix", `{"startsWith":[{"ref":"s"},"he"]}`, ir.StringStartsWith},
		{"suffix", `{"endsWith":[{"ref":"s"},"lo"]}`, ir.StringEndsWith},
		{"contains", `{"contains":[{"ref":"s"},"ell"]}`, ir.StringContains},
		{"regex", `{"matches":[{"ref":"s"},"^h.*o$"]}`, ir.StringMatches},
		{"empty", `{"contains":[{"ref":"s"},""]}`, ir.StringContains},
		{"substring source", `{"startsWith":[{"substring":[{"ref":"s"},1,4]},"el"]}`, ir.StringStartsWith},
	} {
		t.Run(c.name, func(t *testing.T) {
			tc, root := stringExpressionCatalog()
			e, err := exprlang.Parse([]byte(c.json))
			require.NoError(t, err)
			typ, err := exploreExpressionTypes(e, root.Type, tc, "", nil)
			require.NoError(t, err)
			require.Equal(t, tc.boolType, typ.GetID())
			resolved, err := resolveExpression(e, root, tc)
			require.NoError(t, err)
			op, ok := resolved.Operations[len(resolved.Operations)-1].(*ir.ExprStringPredicateOp)
			require.True(t, ok)
			require.Equal(t, c.kind, op.Kind)
			cond, issue := analyzeCondition([]byte(c.json), map[string]*ir.Variable{"s": root}, nil, nil,
				func(*ir.Variable) (ir.EventKind, bool) { return ir.EventKindEntry, true }, func(ir.TypeID, uint32) {}, 1)
			require.True(t, issue.IsNone(), "%v", issue)
			_, err = resolveCondition(cond.expr, cond.leafRoots, tc)
			require.NoError(t, err)
		})
	}
}

func TestSubstringResolution(t *testing.T) {
	tc, root := stringExpressionCatalog()
	for _, input := range []string{`{"substring":[{"ref":"s"},1,4]}`, `{"substring":[{"ref":"s"},0,0]}`} {
		e, err := exprlang.Parse([]byte(input))
		require.NoError(t, err)
		resolved, err := resolveExpression(e, root, tc)
		require.NoError(t, err)
		require.Equal(t, root.Type, resolved.Type)
		require.IsType(t, &ir.ExprSubstringOp{}, resolved.Operations[1])
	}
	e, err := exprlang.Parse([]byte(`{"len":{"substring":[{"ref":"s"},1,4]}}`))
	require.NoError(t, err)
	resolved, err := resolveExpression(e, root, tc)
	require.NoError(t, err)
	require.Equal(t, &ir.ExprLoadLiteralOp{Data: []byte{3, 0, 0, 0, 0, 0, 0, 0}}, resolved.Operations[len(resolved.Operations)-1])
}

func TestStringExpressionValidation(t *testing.T) {
	for _, input := range []string{
		`{"startsWith":[{"ref":"s"},42]}`,
		`{"endsWith":[{"ref":"s"},{"ref":"s"}]}`,
		`{"matches":[{"ref":"s"},"["]}`,
		`{"matches":[{"ref":"s"},"a{1000}"]}`,
		`{"substring":[{"ref":"s"},-1,2]}`,
		`{"substring":[{"ref":"s"},3,2]}`,
		`{"substring":[{"ref":"s"},0,1.5]}`,
		`{"substring":[{"ref":"s"},0,4294967296]}`,
		`{"substring":[{"ref":"s"},0,{"ref":"s"}]}`,
		`{"contains":[{"ref":"s"},null]}`,
		`{"startsWith":[{"ref":"s"},"` + strings.Repeat("a", 256) + `"]}`,
	} {
		t.Run(input, func(t *testing.T) {
			tc, root := stringExpressionCatalog()
			e, err := exprlang.Parse([]byte(input))
			require.NoError(t, err)
			_, err = resolveExpression(e, root, tc)
			require.Error(t, err)
		})
	}
	tc, root := stringExpressionCatalog()
	root.Type = tc.typesByID[3]
	e, err := exprlang.Parse([]byte(`{"startsWith":[{"ref":"s"},"x"]}`))
	require.NoError(t, err)
	_, err = resolveExpression(e, root, tc)
	require.ErrorContains(t, err, "expects a string")
}

func TestStringComparisonBindsBothOperands(t *testing.T) {
	for _, op := range []string{"eq", "ne", "lt", "le", "gt", "ge"} {
		t.Run(op, func(t *testing.T) {
			tc, left := stringExpressionCatalog()
			right := &ir.Variable{Name: "t", Type: left.Type, Role: ir.VariableRoleParameter}
			input := `{"` + op + `":[{"ref":"s"},{"ref":"t"}]}`
			kind := func(*ir.Variable) (ir.EventKind, bool) { return ir.EventKindEntry, true }
			addRoot := func(ir.TypeID, uint32) {}
			cond, issue := analyzeCondition([]byte(input), map[string]*ir.Variable{"s": left, "t": right}, nil, nil, kind, addRoot, 1)
			require.True(t, issue.IsNone(), "%v", issue)
			err := bindExpressionVariables(cond.expr, ir.EventKindEntry, map[string]*ir.Variable{"s": left, "t": right}, kind, tc, addRoot, 1)
			require.NoError(t, err)
			resolved, err := resolveCondition(cond.expr, cond.leafRoots, tc)
			require.NoError(t, err)
			// A fault in the RHS must not strand an ordinary data-stack push.
			require.IsType(t, &ir.ExprSaveStringLHSOp{}, resolved.Operations[1])
			var locations []*ir.Variable
			var dynamic *ir.ExprCmpDynamicStringOp
			for _, operation := range resolved.Operations {
				switch o := operation.(type) {
				case *ir.LocationOp:
					locations = append(locations, o.Variable)
				case *ir.ExprCmpDynamicStringOp:
					dynamic = o
				}
			}
			require.Equal(t, []*ir.Variable{left, right}, locations)
			require.NotNil(t, dynamic)
		})
	}
}

func TestStringComparisonReturnOperands(t *testing.T) {
	left := &ir.Variable{Name: "~r0"}
	right := &ir.Variable{Name: "~r1"}
	returns := []*ir.Variable{left, right}
	display := map[*ir.Variable]string{left: "r0", right: "r1"}
	e, err := exprlang.Parse([]byte(`{"eq":[{"getmember":[{"ref":"@return"},"r0"]},{"getmember":[{"ref":"@return"},"r1"]}]}`))
	require.NoError(t, err)
	rewritten, message := rewriteConditionReturnRefs(e, returns, display)
	require.Empty(t, message)
	cmp := rewritten.(*exprlang.EqExpr)
	require.Equal(t, "~r0", cmp.Left.(*exprlang.RefExpr).Ref)
	require.Equal(t, "~r1", cmp.Right.(*exprlang.RefExpr).Ref)

	for _, source := range []string{
		`{"eq":[{"getmember":[{"ref":"@return"},"r0"]},{"ref":"@return"}]}`,
		`{"eq":[{"getmember":[{"ref":"@return"},"r0"]},{"getmember":[{"ref":"@return"},"missing"]}]}`,
	} {
		e, err := exprlang.Parse([]byte(source))
		require.NoError(t, err)
		_, message := rewriteConditionReturnRefs(e, returns, display)
		require.NotEmpty(t, message)
	}
}

func TestStringComparisonRejectsUnavailableOperand(t *testing.T) {
	tc, root := stringExpressionCatalog()
	other := &ir.Variable{Name: "other", Type: root.Type, Role: ir.VariableRoleReturn}
	e, err := exprlang.Parse([]byte(`{"eq":[{"ref":"s"},{"ref":"other"}]}`))
	require.NoError(t, err)
	err = bindExpressionVariables(e, ir.EventKindEntry, map[string]*ir.Variable{"s": root, "other": other}, func(v *ir.Variable) (ir.EventKind, bool) {
		if v == root {
			return ir.EventKindEntry, true
		}
		return ir.EventKindReturn, true
	}, tc, func(ir.TypeID, uint32) {}, 1)
	require.ErrorContains(t, err, "unavailable at the same event")
	_, err = resolveExpression(e, root, tc)
	require.ErrorContains(t, err, "unresolved expression variable")
}
