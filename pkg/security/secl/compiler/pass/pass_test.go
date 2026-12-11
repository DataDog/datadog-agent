// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package pass

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/security/secl/compiler/ast"
	"github.com/DataDog/datadog-agent/pkg/security/secl/compiler/parser"
)

func TestRunDepthLimit(t *testing.T) {
	// deepen returns a pass adding n levels above the expression of a rule
	deepen := func(n int) Pass {
		return func(node ast.Node) (ast.Node, error) {
			rule := node.(*ast.Rule)
			for range n {
				rule.Root = &ast.UnaryExpr{Op: ast.UnaryNot, Operand: rule.Root}
			}
			return rule, nil
		}
	}
	keep := func(node ast.Node) (ast.Node, error) { return node, nil }

	rule, err := parser.ParseRule(`true`)
	require.NoError(t, err)

	// the rule is 1 level deep
	_, err = Run(rule, deepen(ast.MaxDepth-1), keep)
	require.NoError(t, err)

	for name, passes := range map[string][]Pass{
		"last pass":  {keep, deepen(ast.MaxDepth)},
		"first pass": {deepen(ast.MaxDepth), keep},
		"two passes": {deepen(ast.MaxDepth / 2), deepen(ast.MaxDepth / 2)},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Run(rule, passes...)
			require.ErrorContains(t, err, "expression too deep")
		})
	}
}
