// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package eval holds eval related files
package eval

import (
	"fmt"

	"github.com/DataDog/datadog-agent/pkg/security/secl/compiler/ast"
)

// OpOverrides describes how the string operators of a field differ from the
// default comparison of its value. The comparison of the field value itself is
// always compiled exactly once: an override either changes how every
// comparison of the field compares (StringCmpOpts, GlobPatterns), adds other
// values of the field compared the same way (ExtraInputs), restricts the
// operators of the field (EqualsOnly), or replaces its comparison with a static
// value altogether (StaticEquals).
//
// A field can have several overrides: their comparison options merge, all
// applying together, and their extra inputs add up.
type OpOverrides struct {
	// StringCmpOpts are comparison options applied to every comparison of the
	// field, the one of its value and the ones of its extra inputs. Options set
	// by any of the overrides of a field apply.
	StringCmpOpts StringCmpOpts

	// GlobPatterns makes the patterns compared with the field globs, a `*` not
	// matching a `/`, for every comparison of the field.
	GlobPatterns bool

	// ExtraInputs returns the other values of the field that are compared the
	// same way as its value, the field matching when any of them matches. It
	// returns nil when the field has no other value. The returned evaluators
	// are fresh: the comparison options of the field are set on them.
	ExtraInputs func(field Field) []*StringEvaluator

	// EqualsOnly restricts the field to `==` and `=~` and their negations `!=`
	// and `!~`, `in` and the array comparisons of it being an error.
	EqualsOnly bool

	// StaticEquals, when set, compiles `==` and `=~` of the field with a static
	// value, used instead of the default comparison and of the options and
	// extra inputs of the other overrides. Comparing the field with anything
	// but a static value is an error.
	StaticEquals func(field Field, value string, state *State) (*BoolEvaluator, error)
}

// checkEqualsOnly returns an error when one of the overrides restricts the
// field to `==`, `=~` and their negations
func checkEqualsOnly(opOverrides []*OpOverrides, field Field) error {
	for _, opOverride := range opOverrides {
		if opOverride.EqualsOnly {
			return fmt.Errorf("field `%s` only supports `==`, `!=`, `=~` and `!~`", field)
		}
	}
	return nil
}

// staticEquals compiles `a == b` with the StaticEquals of an override of field,
// one of the operands being the field and the other its static value
func staticEquals(opOverride *OpOverrides, field Field, a *StringEvaluator, b *StringEvaluator, state *State) (*BoolEvaluator, error) {
	if a.IsStatic() {
		return opOverride.StaticEquals(b.Field, a.Value, state)
	} else if b.IsStatic() {
		return opOverride.StaticEquals(a.Field, b.Value, state)
	}
	return nil, fmt.Errorf("field `%s` only supports matching a single static value", field)
}

// staticEqualsOverride returns the override of either operand compiling its
// comparison with a static value, and the field of that operand, an operand
// comparing with it whatever the overrides of the other one
func staticEqualsOverride(a, b *StringEvaluator) (*OpOverrides, Field) {
	for _, operand := range []*StringEvaluator{a, b} {
		for _, opOverride := range operand.OpOverrides {
			if opOverride.StaticEquals != nil {
				return opOverride, operand.Field
			}
		}
	}
	return nil, ""
}

// fieldOpOverrides returns the overrides of a comparison: the ones of its left
// operand, else the ones of its right operand
func fieldOpOverrides(a, b []*OpOverrides) []*OpOverrides {
	if len(a) > 0 {
		return a
	}
	return b
}

// merge returns the options with the ones of other set as well
func (o StringCmpOpts) merge(other StringCmpOpts) StringCmpOpts {
	if other.CaseInsensitive {
		o.CaseInsensitive = true
	}
	if other.PathSeparatorNormalize {
		o.PathSeparatorNormalize = true
	}
	if other.Sanitize != nil {
		o.Sanitize = other.Sanitize
	}
	return o
}

// overridesCmpOpts returns the comparison options of all the overrides of a
// field merged
func overridesCmpOpts(opOverrides []*OpOverrides) StringCmpOpts {
	var opts StringCmpOpts
	for _, opOverride := range opOverrides {
		opts = opts.merge(opOverride.StringCmpOpts)
	}
	return opts
}

// globPatterns returns whether the patterns compared with a field are globs
func globPatterns(opOverrides []*OpOverrides) bool {
	for _, opOverride := range opOverrides {
		if opOverride.GlobPatterns {
			return true
		}
	}
	return false
}

// fieldExtraInputs returns the extra inputs an override adds to a field, the
// comparison options of the field set on them
func fieldExtraInputs(opOverride *OpOverrides, field Field, opts StringCmpOpts) []*StringEvaluator {
	if field == "" || opOverride.ExtraInputs == nil {
		return nil
	}

	inputs := opOverride.ExtraInputs(field)
	for _, input := range inputs {
		input.StringCmpOpts = input.StringCmpOpts.merge(opts)
	}
	return inputs
}

// orInputs returns the evaluator true when one of the comparisons is, the
// comparisons evaluated in order. The comparisons are the ones of a field and of
// its extra inputs, they report their own matching values.
func orInputs(evaluators []*BoolEvaluator, state *State) (*BoolEvaluator, error) {
	if len(evaluators) == 1 {
		return evaluators[0], nil
	}

	var weight int
	evalFncs := make([]BoolEvalFnc, 0, len(evaluators))
	for _, evaluator := range evaluators {
		if evaluator.EvalFnc == nil || evaluator.Field != "" {
			// a static comparison or a comparison carrying a field, which the
			// generic `||` handles
			return orFold(evaluators, state)
		}
		evalFncs = append(evalFncs, evaluator.EvalFnc)
		weight += evaluator.Weight
	}

	if len(evalFncs) == 2 {
		ea, eb := evalFncs[0], evalFncs[1]
		return &BoolEvaluator{
			EvalFnc: func(ctx *Context) bool {
				return ea(ctx) || eb(ctx)
			},
			Weight: weight,
		}, nil
	}

	return &BoolEvaluator{
		EvalFnc: func(ctx *Context) bool {
			for _, evalFnc := range evalFncs {
				if evalFnc(ctx) {
					return true
				}
			}
			return false
		},
		Weight: weight,
	}, nil
}

// orFold folds the comparisons with the `||` operator
func orFold(evaluators []*BoolEvaluator, state *State) (*BoolEvaluator, error) {
	evaluator := evaluators[0]
	for _, next := range evaluators[1:] {
		or, err := Or(evaluator, next, state)
		if err != nil {
			return nil, err
		}
		evaluator = or
	}
	return evaluator, nil
}

// compareInputs compiles the comparison of the value of a field, then the ones
// of its extra inputs, the field matching when any of them matches
func compareInputs(a *StringEvaluator, opOverrides []*OpOverrides, opts StringCmpOpts, cmp func(input *StringEvaluator) (*BoolEvaluator, error), state *State) (*BoolEvaluator, error) {
	inputs := []*StringEvaluator{a}
	for _, opOverride := range opOverrides {
		inputs = append(inputs, fieldExtraInputs(opOverride, a.Field, opts)...)
	}

	evaluators := make([]*BoolEvaluator, 0, len(inputs))
	for _, input := range inputs {
		evaluator, err := cmp(input)
		if err != nil {
			return nil, err
		}
		evaluators = append(evaluators, evaluator)
	}
	return orInputs(evaluators, state)
}

// StringEqualsWrapper compiles `a == b` with the operator overrides of a, else
// of b
func StringEqualsWrapper(a *StringEvaluator, b *StringEvaluator, state *State) (*BoolEvaluator, error) {
	return stringEqualsWrapper(a, b, nil, state)
}

// stringEqualsWrapper compiles `a == b` as StringEqualsWrapper, the comparison
// of the field and the ones of its extra inputs being labelled with values,
// the literals they are compared with, when they can be
func stringEqualsWrapper(a *StringEvaluator, b *StringEvaluator, values []ast.Value, state *State) (*BoolEvaluator, error) {
	if opOverride, field := staticEqualsOverride(a, b); opOverride != nil {
		return staticEquals(opOverride, field, a, b, state)
	}

	opOverrides := fieldOpOverrides(a.OpOverrides, b.OpOverrides)
	if len(opOverrides) == 0 {
		return labelEquals(a, b, values, state)
	}

	// the options apply to the field, the left one when both operands are fields
	opts := overridesCmpOpts(opOverrides)
	if a.Field != "" {
		a.StringCmpOpts = a.StringCmpOpts.merge(opts)
	} else if b.Field != "" {
		b.StringCmpOpts = b.StringCmpOpts.merge(opts)
	}

	// each override adds the extra inputs of the left field, else the ones of
	// the right field, an extra input being the left operand of its comparison
	evaluator, err := labelEquals(a, b, values, state)
	if err != nil {
		return nil, err
	}
	evaluators := []*BoolEvaluator{evaluator}
	for _, opOverride := range opOverrides {
		inputs, other := fieldExtraInputs(opOverride, a.Field, opts), b
		if len(inputs) == 0 {
			inputs, other = fieldExtraInputs(opOverride, b.Field, opts), a
		}
		for _, input := range inputs {
			evaluator, err := labelEquals(input, other, values, state)
			if err != nil {
				return nil, err
			}
			evaluators = append(evaluators, evaluator)
		}
	}
	return orInputs(evaluators, state)
}

// StringArrayContainsWrapper compiles `a in b`, b an array, with the operator
// overrides of a, else of b
func StringArrayContainsWrapper(a *StringEvaluator, b *StringArrayEvaluator, state *State) (*BoolEvaluator, error) {
	// either operand restricted to `==` is an error, whatever the overrides of
	// the other one
	if err := checkEqualsOnly(a.OpOverrides, a.Field); err != nil {
		return nil, err
	}
	if err := checkEqualsOnly(b.OpOverrides, b.Field); err != nil {
		return nil, err
	}

	opOverrides := fieldOpOverrides(a.OpOverrides, b.OpOverrides)
	if len(opOverrides) == 0 {
		return StringArrayContains(a, b, state)
	}

	opts := overridesCmpOpts(opOverrides)
	if a.Field != "" {
		a.StringCmpOpts = a.StringCmpOpts.merge(opts)
	} else if b.Field != "" {
		b.StringCmpOpts = b.StringCmpOpts.merge(opts)
	}

	// the extra inputs are the ones of the scalar, an array having none
	cmp := func(input *StringEvaluator) (*BoolEvaluator, error) {
		return StringArrayContains(input, b, state)
	}
	return compareInputs(a, opOverrides, opts, cmp, state)
}

// stringValuesContainsWrapper compiles `a in b`, b literal values, with the
// operator overrides of a, the comparison of the field and the ones of its
// extra inputs being labelled with values, the members of the array b is
// compiled from, when they can be
func stringValuesContainsWrapper(a *StringEvaluator, b *StringValuesEvaluator, values []ast.Value, state *State) (*BoolEvaluator, error) {
	opOverrides := a.OpOverrides
	if len(opOverrides) == 0 {
		evaluator, err := StringValuesContains(a, b, state)
		if err != nil {
			return nil, err
		}
		return labelComparison(evaluator, a, values, b.Offset, state)
	}

	if err := checkEqualsOnly(opOverrides, a.Field); err != nil {
		return nil, err
	}

	opts := overridesCmpOpts(opOverrides)
	if a.Field != "" {
		a.StringCmpOpts = a.StringCmpOpts.merge(opts)
	}

	// the values are compiled once, by the first comparison, with the options
	// of the field, and shared by the comparisons of the field and of its extra
	// inputs
	compiled := false
	cmp := func(input *StringEvaluator) (*BoolEvaluator, error) {
		evaluator, err := stringValuesContains(input, b, state, compiled)
		compiled = true
		if err != nil {
			return nil, err
		}
		return labelComparison(evaluator, input, values, b.Offset, state)
	}
	return compareInputs(a, opOverrides, opts, cmp, state)
}

// stringArrayMatchesWrapper compiles `a in b`, a an array and b literal values,
// with the operator overrides of a
func stringArrayMatchesWrapper(a *StringArrayEvaluator, b *StringValuesEvaluator, state *State) (*BoolEvaluator, error) {
	opOverrides := a.OpOverrides
	if len(opOverrides) == 0 {
		return StringArrayMatches(a, b, state)
	}

	if err := checkEqualsOnly(opOverrides, a.Field); err != nil {
		return nil, err
	}

	opts := overridesCmpOpts(opOverrides)
	if a.Field != "" {
		a.StringCmpOpts = a.StringCmpOpts.merge(opts)
	}

	// an array has no extra inputs
	return StringArrayMatches(a, b, state)
}
