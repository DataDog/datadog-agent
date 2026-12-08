// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package eval holds eval related files
package eval

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// opOverridesCmp compiles the string operators with an operator override set on
// the field operands
type opOverridesCmp struct {
	opOverrides []*OpOverrides
}

func overridesCmp(opOverride *OpOverrides) opOverridesCmp {
	return opOverridesCmp{opOverrides: []*OpOverrides{opOverride}}
}

func (c opOverridesCmp) StringEquals(a *StringEvaluator, b *StringEvaluator, state *State) (*BoolEvaluator, error) {
	if a.Field != "" {
		a.OpOverrides = c.opOverrides
	}
	if b.Field != "" {
		b.OpOverrides = c.opOverrides
	}
	return StringEqualsWrapper(a, b, state)
}

func (c opOverridesCmp) StringValuesContains(a *StringEvaluator, b *StringValuesEvaluator, state *State) (*BoolEvaluator, error) {
	a.OpOverrides = c.opOverrides
	return stringValuesContainsWrapper(a, b, nil, state)
}

func (c opOverridesCmp) StringArrayContains(a *StringEvaluator, b *StringArrayEvaluator, state *State) (*BoolEvaluator, error) {
	if a.Field != "" {
		a.OpOverrides = c.opOverrides
	}
	if b.Field != "" {
		b.OpOverrides = c.opOverrides
	}
	return StringArrayContainsWrapper(a, b, state)
}

func (c opOverridesCmp) StringArrayMatches(a *StringArrayEvaluator, b *StringValuesEvaluator, state *State) (*BoolEvaluator, error) {
	a.OpOverrides = c.opOverrides
	return stringArrayMatchesWrapper(a, b, state)
}

// The value of a field is compared once whatever the number of overrides of the
// field, and with the options of all of them.
func TestOpOverridesFieldComparedOnce(t *testing.T) {
	var fieldEvals, extraEvals int
	extraInputs := &OpOverrides{
		GlobPatterns: true,
		ExtraInputs: func(field Field) []*StringEvaluator {
			return []*StringEvaluator{{
				Field: field,
				EvalFnc: func(*Context) string {
					extraEvals++
					return "/extra/abc"
				},
			}}
		},
	}
	newField := func() *StringEvaluator {
		return &StringEvaluator{
			Field: "field",
			EvalFnc: func(*Context) string {
				fieldEvals++
				return "/field/abc"
			},
			OpOverrides: []*OpOverrides{GlobCmp, extraInputs},
		}
	}

	for _, test := range []struct {
		value    string
		expected bool
	}{
		{value: "/nope/*", expected: false},
		{value: "/field/*", expected: true},
		{value: "/extra/*", expected: true},
		// glob semantics for the field and for its extra input alike
		{value: "/*", expected: false},
	} {
		fieldEvals, extraEvals = 0, 0

		state := NewState(&testModel{})
		e, err := StringEqualsWrapper(newField(), &StringEvaluator{Value: test.value, ValueType: GlobValueType}, state)
		assert.NoError(t, err)
		assert.Equal(t, test.expected, e.Eval(NewContext(nil)), test.value)
		assert.Equal(t, 1, fieldEvals, test.value)
		assert.LessOrEqual(t, extraEvals, 1, test.value)
		assert.Equal(t, []FieldValue{{Value: test.value, Type: GlobValueType}}, state.fieldValues["field"], test.value)

		var values StringValues
		values.AppendFieldValue(FieldValue{Value: test.value, Type: GlobValueType})
		fieldEvals, extraEvals = 0, 0
		e, err = stringValuesContainsWrapper(newField(), &StringValuesEvaluator{Values: values}, nil, NewState(&testModel{}))
		assert.NoError(t, err)
		assert.Equal(t, test.expected, e.Eval(NewContext(nil)), test.value)
		assert.Equal(t, 1, fieldEvals, test.value)
		assert.LessOrEqual(t, extraEvals, 1, test.value)
	}
}

// windowsPathModel is the test model with a Windows path, `open.filename`
type windowsPathModel struct {
	testModel
}

func (m *windowsPathModel) GetEvaluator(field Field, regID RegisterID, offset int) (Evaluator, error) {
	if field == "open.filename" {
		return &StringEvaluator{
			EvalFnc:     func(ctx *Context) string { return ctx.Event.(*testEvent).open.filename },
			Field:       field,
			OpOverrides: []*OpOverrides{WindowsPathCmp},
			Offset:      offset,
		}, nil
	}
	return m.testModel.GetEvaluator(field, regID, offset)
}

// A glob is checked with the options of its field: the backslashes of a
// Windows path separate its elements.
func TestOpOverridesInvalidWindowsGlob(t *testing.T) {
	expr := `open.filename in ["C:\foo", ~"C:\**\Temp\**"]`
	_, err := parseRule(expr, &windowsPathModel{}, newOptsWithParams(nil, nil))
	assert.ErrorContains(t, err, "invalid glob")
	assert.ErrorContains(t, err, fmt.Sprintf("1:%d:", strings.Index(expr, `~"`)+1), "the error is at the glob")
}
