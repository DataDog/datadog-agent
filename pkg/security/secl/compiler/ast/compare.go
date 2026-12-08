// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package ast

// ComparedLiterals returns the field of a comparison of a field with literals
// and the values it is compared with: the literal of `==` and `!=`, on either
// side, the literal of `=~` and `!~`, on the right, a string being read as a
// pattern, or the members of the array of `in` and `not in`.
func ComparedLiterals(node Node) (*FieldRef, []Value, bool) {
	switch n := node.(type) {
	case *ScalarCompareExpr:
		operand, other := n.Left, n.Right
		switch n.Op {
		case ScalarEqual, ScalarNotEqual:
			if _, ok := other.(*Literal); !ok {
				operand, other = other, operand
			}
		case ScalarMatch, ScalarNotMatch:
		default:
			return nil, nil, false
		}

		field, ok := operand.(*FieldRef)
		if !ok {
			break
		}
		literal, ok := other.(*Literal)
		if !ok {
			break
		}

		value := literal.Value
		if (n.Op == ScalarMatch || n.Op == ScalarNotMatch) && value.Kind() == String {
			value = MakePattern(StringVal(value))
		}
		return field, []Value{value}, true

	case *ArrayCompareExpr:
		if n.Op != ArrayIn && n.Op != ArrayNotIn {
			break
		}
		field, ok := n.Left.(*FieldRef)
		if !ok {
			break
		}
		array, ok := n.Right.(*Array)
		if !ok {
			break
		}

		values := make([]Value, 0, len(array.Members))
		for _, member := range array.Members {
			values = append(values, member.Value)
		}
		return field, values, true
	}
	return nil, nil, false
}
