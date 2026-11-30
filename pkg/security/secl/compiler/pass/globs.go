// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package pass holds the compilation passes of the SECL compiler.
package pass

import (
	"github.com/DataDog/datadog-agent/pkg/security/secl/compiler/ast"
)

// ResolveGlobs returns the pass turning the patterns compared with a glob field
// into globs, a `*` of a glob not matching a `/`, once the names and the
// matches are resolved (see ResolveFields and ResolveMatches). isGlob returns
// whether a field is a glob field, and check the error of a glob that isn't
// valid, positioned at its literal.
//
// A comparison of a glob field, on either side of it, compares globs:
//   - `open.file.path == ~"/etc/*"`, and `!=`, compare the glob `/etc/*`;
//   - `open.file.path in [~"/etc/*", "/etc/passwd"]`, and `not in`, have the
//     glob member `/etc/*`, its other members are kept.
//
// A field iterated over, `process.ancestors[A].file.path`, and an array field,
// `process.ancestors.file.path`, are glob fields as their elements are. An
// index or a key of a field, `process.argv[0]`, isn't a glob field.
//
// A glob is kept: the pass can run over a tree it already ran over, the tree of
// a macro being inserted in the trees of the rules referring to it.
func ResolveGlobs(isGlob func(field string) bool, check func(glob *ast.Literal) error) Pass {
	return func(node ast.Node) (ast.Node, error) {
		// one resolver per tree, its error is the one of the tree
		r := &globResolver{isGlob: isGlob, check: check}
		node = r.edit(node)
		return node, r.err
	}
}

// globResolver turns the patterns compared with a glob field into globs.
type globResolver struct {
	isGlob func(field string) bool
	check  func(glob *ast.Literal) error
	// err is the first error met, the rest of the tree is left unchanged
	err error
}

// edit returns the node, the patterns compared with a glob field turned into
// globs.
func (r *globResolver) edit(node ast.Node) ast.Node {
	if r.err != nil {
		return node
	}

	switch n := node.(type) {
	case *ast.ScalarCompareExpr:
		r.editScalarCompare(n)
	case *ast.ArrayCompareExpr:
		r.editArrayCompare(n)
	}

	ast.EditChildren(node, r.edit)
	return node
}

// editScalarCompare turns the pattern of a comparison of a glob field into a
// glob.
func (r *globResolver) editScalarCompare(node *ast.ScalarCompareExpr) {
	if node.Op != ast.ScalarEqual && node.Op != ast.ScalarNotEqual {
		return
	}
	if r.isGlobRef(node.Left) {
		r.globPattern(node.Right)
	} else if r.isGlobRef(node.Right) {
		r.globPattern(node.Left)
	}
}

// editArrayCompare turns the patterns of a membership test of a glob field into
// globs: the members of an array compared with a glob field, or a pattern
// compared with the elements of a glob array field.
func (r *globResolver) editArrayCompare(node *ast.ArrayCompareExpr) {
	if r.isGlobRef(node.Left) {
		r.globMembers(node.Right)
	} else if r.isGlobRef(node.Right) {
		r.globMembers(node.Left)
		r.globPattern(node.Left)
	}
}

// isGlobRef returns whether a node is a reference to a glob field.
func (r *globResolver) isGlobRef(node ast.Node) bool {
	ref, ok := node.(*ast.FieldRef)
	return ok && r.isGlob(ref.Name)
}

// globPattern turns a pattern literal into a glob.
func (r *globResolver) globPattern(node ast.Node) {
	if literal, ok := node.(*ast.Literal); ok && literal.Value.Kind() == ast.Pattern {
		r.glob(literal)
	}
}

// globMembers turns the pattern members of an array into globs.
func (r *globResolver) globMembers(node ast.Node) {
	array, ok := node.(*ast.Array)
	if !ok {
		return
	}
	for _, member := range array.Members {
		r.globPattern(member)
	}
}

// glob turns a pattern literal into a glob of the same text, the error of a
// glob that isn't valid being recorded.
func (r *globResolver) glob(literal *ast.Literal) {
	if r.err != nil {
		return
	}
	glob := &ast.Literal{Meta: literal.Meta, Value: ast.MakeGlob(ast.StringVal(literal.Value))}
	if err := r.check(glob); err != nil {
		r.err = err
		return
	}
	literal.Value = glob.Value
}
