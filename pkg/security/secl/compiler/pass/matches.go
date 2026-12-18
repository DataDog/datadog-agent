// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package pass holds the compilation passes of the SECL compiler.
package pass

import (
	"github.com/DataDog/datadog-agent/pkg/security/secl/compiler/ast"
)

// ResolveMatches returns the pass turning the matches with a literal into the
// equalities with the pattern they read:
//   - `open.file.path =~ "/etc/*"` is `open.file.path == ~"/etc/*"`, and `!~`
//     is `!=`;
//   - `open.file.path =~ ~"/etc/*"`, and `=~ r"/etc/.*"`, are the equalities
//     with the pattern and with the regexp.
//
// A match with anything but a literal, `"/etc/passwd" =~ open.file.path` or
// `open.file.path =~ "${my_var}/*"`, is kept: its pattern isn't static.
func ResolveMatches() Pass {
	return func(node ast.Node) (ast.Node, error) {
		return resolveMatches(node), nil
	}
}

// resolveMatches returns the node, its matches with a literal turned into
// equalities.
func resolveMatches(node ast.Node) ast.Node {
	if n, ok := node.(*ast.ScalarCompareExpr); ok {
		resolveMatch(n)
	}
	ast.EditChildren(node, resolveMatches)
	return node
}

// resolveMatch turns a match with a literal into the equality with the pattern
// it reads.
func resolveMatch(node *ast.ScalarCompareExpr) {
	var op ast.ScalarOp
	switch node.Op {
	case ast.ScalarMatch:
		op = ast.ScalarEqual
	case ast.ScalarNotMatch:
		op = ast.ScalarNotEqual
	default:
		return
	}

	// the pattern of a match is its right operand
	literal, ok := node.Right.(*ast.Literal)
	if !ok {
		return
	}
	switch literal.Value.Kind() {
	case ast.String:
		literal.Value = ast.MakePattern(ast.StringVal(literal.Value))
	case ast.Pattern, ast.Regexp:
	default:
		return
	}
	node.Op = op
}
