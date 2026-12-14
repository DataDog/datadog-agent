// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && bpf

package irgen

import (
	"errors"
	"fmt"

	"github.com/DataDog/datadog-agent/pkg/dyninst/exprlang"
	"github.com/DataDog/datadog-agent/pkg/dyninst/ir"
	"github.com/DataDog/datadog-agent/pkg/dyninst/redaction"
)

// comparisonRight returns the second operand, or nil for a non-comparison.
func comparisonRight(e exprlang.Expr) exprlang.Expr {
	switch e := e.(type) {
	case *exprlang.EqExpr:
		return e.Right
	case *exprlang.NeExpr:
		return e.Right
	case *exprlang.LtExpr:
		return e.Right
	case *exprlang.LeExpr:
		return e.Right
	case *exprlang.GtExpr:
		return e.Right
	case *exprlang.GeExpr:
		return e.Right
	default:
		return nil
	}
}

func rewriteConditionReturnRefs(e exprlang.Expr, vars []*ir.Variable, display map[*ir.Variable]string) (exprlang.Expr, string) {
	if len(vars) <= 1 {
		_, rewritten, message := rewriteReturnRefs(e, vars, display)
		return rewritten, message
	}
	message := ""
	rewritten := exprlang.Rewrite(e, func(e exprlang.Expr) exprlang.Expr {
		member, ok := e.(*exprlang.GetMemberExpr)
		if !ok {
			return nil
		}
		ref, ok := member.Base.(*exprlang.RefExpr)
		if !ok || ref.Ref != "@return" {
			return nil
		}
		for _, v := range vars {
			if display[v] == member.Member {
				return &exprlang.RefExpr{Ref: v.Name}
			}
		}
		message = fmt.Sprintf("@return field %q does not match any return variable", member.Member)
		return nil
	})
	if message != "" {
		return nil, message
	}
	for node := range exprlang.Children(rewritten) {
		if ref, ok := node.(*exprlang.RefExpr); ok && ref.Ref == "@return" {
			return nil, "return value selector (e.g., @return.r0) must be used for multi-value returns"
		}
	}
	return rewritten, ""
}

func bindExpressionVariables(e exprlang.Expr, event ir.EventKind, vars map[string]*ir.Variable, eventKind func(*ir.Variable) (ir.EventKind, bool), tc *typeCatalog, addRoot func(ir.TypeID, uint32), budget uint32) error {
	primary, _ := extractRootVariableName(e)
	var references []*exprlang.RefExpr
	for node := range exprlang.Children(e) {
		if rhs := comparisonRight(node); rhs != nil {
			for child := range exprlang.Children(rhs) {
				if ref, ok := child.(*exprlang.RefExpr); ok {
					references = append(references, ref)
				}
			}
		}
	}
	for _, ref := range references {
		if ref.Ref == primary || ref.Ref == "@it" || ref.Ref == "@key" || ref.Ref == "@value" {
			continue
		}
		v := vars[ref.Ref]
		if v == nil {
			return fmt.Errorf("expression variable %q not found", ref.Ref)
		}
		kind, available := eventKind(v)
		if !available || kind != event {
			return fmt.Errorf("expression variable %q is unavailable at the same event as the other operands", ref.Ref)
		}
		if tc.expressionVariables == nil {
			tc.expressionVariables = make(map[*exprlang.RefExpr]*ir.Variable)
		}
		tc.expressionVariables[ref] = v
		addRoot(v.Type.GetID(), budget)
	}
	return nil
}

func resolveDynamicStringComparison(op ir.CmpOp, left, right exprlang.Expr, root *ir.Variable, tc *typeCatalog) (ir.Expression, error) {
	if err := checkConditionLHS(right); err != nil {
		return ir.Expression{}, err
	}
	lhs, err := resolveExpression(left, root, tc)
	if err != nil {
		return ir.Expression{}, err
	}
	rhs, err := resolveExpression(right, root, tc)
	if err != nil {
		return ir.Expression{}, err
	}
	if _, ok := lhs.Type.(*ir.GoStringHeaderType); !ok {
		return ir.Expression{}, errors.New("non-literal comparison operands must both be strings")
	}
	if _, ok := rhs.Type.(*ir.GoStringHeaderType); !ok {
		return ir.Expression{}, errors.New("non-literal comparison operands must both be strings")
	}
	ops := append(lhs.Operations, &ir.ExprSaveStringLHSOp{})
	ops = append(ops, rhs.Operations...)
	ops = append(ops, &ir.ExprCmpDynamicStringOp{Op: op})
	return ir.Expression{Type: tc.typesByID[tc.boolType], Operations: ops}, nil
}

func exploreStringSource(base exprlang.Expr, currentType ir.Type, tc *typeCatalog, path string, red *redaction.Config) (ir.Type, error) {
	t, err := exploreExpressionTypes(base, currentType, tc, path, red)
	if err != nil {
		return nil, err
	}
	// Variables can still point at the raw DWARF StructureType after
	// completeGoTypes has installed its GoStringHeaderType replacement.
	if canonical := tc.typesByID[t.GetID()]; canonical != nil {
		t = canonical
	}
	if _, ok := t.(*ir.GoStringHeaderType); !ok {
		return nil, fmt.Errorf("string operation expects a string, got %s", t.GetName())
	}
	return t, nil
}

func stringPredicateData(operation string, pattern exprlang.Expr) (ir.StringPredicate, []byte, error) {
	lit, ok := pattern.(*exprlang.LiteralExpr)
	if !ok {
		return 0, nil, fmt.Errorf("%s expects a string literal pattern", operation)
	}
	s, ok := lit.Value.(string)
	if !ok {
		return 0, nil, fmt.Errorf("%s expects a string literal pattern, got %T", operation, lit.Value)
	}
	if len(s) > ir.MaxStringLiteralLength {
		return 0, nil, fmt.Errorf("%s: string literal too long (%d bytes, max %d)", operation, len(s), ir.MaxStringLiteralLength)
	}
	var kind ir.StringPredicate
	switch operation {
	case "startsWith":
		kind = ir.StringStartsWith
	case "endsWith":
		kind = ir.StringEndsWith
	case "contains":
		kind = ir.StringContains
	case "matches":
		data, err := exprlang.CompileRegex(s)
		if err != nil {
			return 0, nil, fmt.Errorf("matches: %w", err)
		}
		return ir.StringMatches, data, nil
	default:
		return 0, nil, fmt.Errorf("unknown string predicate %q", operation)
	}
	return kind, []byte(s), nil
}

func resolveStringPredicate(operation string, base, pattern exprlang.Expr, root *ir.Variable, tc *typeCatalog) (ir.Expression, error) {
	kind, data, err := stringPredicateData(operation, pattern)
	if err != nil {
		return ir.Expression{}, err
	}
	source, err := resolveExpression(base, root, tc)
	if err != nil {
		return ir.Expression{}, err
	}
	if _, ok := source.Type.(*ir.GoStringHeaderType); !ok {
		return ir.Expression{}, fmt.Errorf("%s expects a string, got %s", operation, source.Type.GetName())
	}
	return ir.Expression{
		Type:       tc.typesByID[tc.boolType],
		Operations: append(source.Operations, &ir.ExprStringPredicateOp{Kind: kind, Data: data}),
	}, nil
}

func substringBounds(e *exprlang.SubstringExpr) (uint32, uint32, error) {
	bounds := [2]uint32{}
	for i, expr := range []exprlang.Expr{e.Start, e.End} {
		lit, ok := expr.(*exprlang.LiteralExpr)
		if !ok {
			return 0, 0, errors.New("substring bounds must be non-negative integer literals")
		}
		n, ok := lit.Value.(int64)
		if !ok || n < 0 || n > int64(^uint32(0)) {
			return 0, 0, fmt.Errorf("substring bounds must be integers in [0, %d]", uint64(^uint32(0)))
		}
		bounds[i] = uint32(n)
	}
	if bounds[0] > bounds[1] {
		return 0, 0, errors.New("substring start must not exceed end")
	}
	return bounds[0], bounds[1], nil
}

func resolveSubstring(e *exprlang.SubstringExpr, root *ir.Variable, tc *typeCatalog) (ir.Expression, error) {
	start, end, err := substringBounds(e)
	if err != nil {
		return ir.Expression{}, err
	}
	source, err := resolveExpression(e.Base, root, tc)
	if err != nil {
		return ir.Expression{}, err
	}
	if _, ok := source.Type.(*ir.GoStringHeaderType); !ok {
		return ir.Expression{}, fmt.Errorf("substring expects a string, got %s", source.Type.GetName())
	}
	source.Operations = append(source.Operations, &ir.ExprSubstringOp{Start: start, End: end})
	return source, nil
}
