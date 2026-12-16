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

// resolveRule returns the rendering of the tree of a rule once the passes ran
// over it, the parsed tree being left unchanged.
func resolveRule(t *testing.T, expr string, passes ...Pass) string {
	t.Helper()
	rule, err := parser.ParseRule(expr)
	require.NoError(t, err)
	original := ast.Sprint(rule)

	resolved, err := Run(rule, append([]Pass{ResolveFields(nil)}, passes...)...)
	require.NoError(t, err)
	require.Equal(t, original, ast.Sprint(rule), "the parsed tree is left unchanged")
	return ast.Sprint(resolved)
}

// A match with a literal is the equality with the pattern it reads, a match
// with anything else is kept.
func TestResolveMatches(t *testing.T) {
	for expr, expected := range map[string]string{
		`open.file.path =~ "/etc/*"`:          `open.file.path == ~"/etc/*"`,
		`open.file.path !~ "/etc/*"`:          `open.file.path != ~"/etc/*"`,
		`open.file.path =~ ~"/etc/*"`:         `open.file.path == ~"/etc/*"`,
		`open.file.path =~ r"/etc/.*"`:        `open.file.path == r"/etc/.*"`,
		`open.file.path !~ r"/etc/.*"`:        `open.file.path != r"/etc/.*"`,
		`"/etc/passwd" =~ open.file.path`:     `"/etc/passwd" =~ open.file.path`,
		`open.file.path =~ "${my_var}/*"`:     `open.file.path =~ "${my_var}/*"`,
		`open.file.path =~ process.file.path`: `open.file.path =~ process.file.path`,
		`open.file.name == "a" && (open.file.path =~ "/etc/*" || !(open.file.path !~ "/tmp/*"))`: `open.file.name == "a" && (open.file.path == ~"/etc/*" || !(open.file.path != ~"/tmp/*"))`,
	} {
		t.Run(expr, func(t *testing.T) {
			require.Equal(t, resolveRule(t, expected), resolveRule(t, expr, ResolveMatches()))
		})
	}
}
