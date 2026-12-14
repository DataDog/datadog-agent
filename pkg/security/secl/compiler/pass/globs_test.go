// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package pass

import (
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/security/secl/compiler/ast"
	"github.com/DataDog/datadog-agent/pkg/security/secl/compiler/parser"
)

// isTestGlob returns whether a test field is a glob field: the paths, and the
// arguments, which an index of doesn't make a glob field.
func isTestGlob(field string) bool {
	return strings.HasSuffix(field, ".path") || field == "process.argv"
}

// literalKinds returns the kinds of the literals of a tree, in order.
func literalKinds(node ast.Node) []string {
	var kinds []string
	ast.Any(node, func(node ast.Node) bool {
		if literal, ok := node.(*ast.Literal); ok {
			kinds = append(kinds, literal.Value.Kind().String())
		}
		return false
	})
	return kinds
}

// The patterns compared with a glob field are globs, the other literals are
// kept, and the pass running again over its tree keeps it.
func TestResolveGlobs(t *testing.T) {
	for expr, expected := range map[string][]string{
		`open.file.path == ~"/etc/*"`:                            {"glob"},
		`~"/etc/*" == open.file.path`:                            {"glob"},
		`open.file.path != ~"/etc/*"`:                            {"glob"},
		`open.file.path =~ "/etc/*"`:                             {"glob"},
		`open.file.path == "/etc/passwd"`:                        {"string"},
		`open.file.path == r"/etc/.*"`:                           {"regexp"},
		`open.file.name == ~"/etc/*"`:                            {"pattern"},
		`open.file.path in [~"/etc/*", "/etc/passwd"]`:           {"glob", "string"},
		`open.file.path not in [~"/etc/*", r"/tmp/.*"]`:          {"glob", "regexp"},
		`process.ancestors[A].file.path == ~"/usr/*"`:            {"glob"},
		`process.ancestors.file.path == ~"/usr/*"`:               {"glob"},
		`~"/usr/*" in process.ancestors.file.path`:               {"glob"},
		`process.argv[0] == ~"/usr/*"`:                           {"int", "pattern"},
		`open.file.path =~ process.file.path`:                    nil,
		`open.file.name == ~"a*" && open.file.path == ~"/etc/*"`: {"pattern", "glob"},
	} {
		t.Run(expr, func(t *testing.T) {
			rule, err := parser.ParseRule(expr)
			require.NoError(t, err)
			original := ast.Sprint(rule)

			var checked []string
			check := func(field string, glob *ast.Literal) error {
				require.Equal(t, ast.Glob, glob.Value.Kind())
				checked = append(checked, field)
				return nil
			}
			globs := ResolveGlobs(isTestGlob, check)
			resolved, err := Run(rule, ResolveFields(nil), ResolveMatches(), globs)
			require.NoError(t, err)
			require.Equal(t, expected, literalKinds(resolved))
			require.Equal(t, original, ast.Sprint(rule), "the parsed tree is left unchanged")
			for _, field := range checked {
				require.True(t, isTestGlob(field), "%s is a glob field", field)
			}

			// a glob is kept, as the tree of a macro inserted in a rule is
			// resolved again
			checked = nil
			again, err := Run(resolved, globs)
			require.NoError(t, err)
			require.Equal(t, expected, literalKinds(again))
			require.Empty(t, checked, "a glob is checked once")
		})
	}
}

// The error of a glob that isn't valid is the one of the tree, the check
// getting the field the glob is compared with and the literal at its position.
func TestResolveGlobsInvalid(t *testing.T) {
	expr := `open.file.name == "a" && process.ancestors.file.path in ["/a", ~"bad*"]`
	rule, err := parser.ParseRule(expr)
	require.NoError(t, err)

	invalid := errors.New("invalid glob")
	check := func(field string, glob *ast.Literal) error {
		if ast.StringVal(glob.Value) != "bad*" {
			return nil
		}
		require.Equal(t, "process.ancestors.file.path", field)
		require.Equal(t, strings.Index(expr, `~"bad*"`)+1, glob.Position().Column)
		return invalid
	}
	_, err = Run(rule, ResolveFields(nil), ResolveGlobs(isTestGlob, check))
	require.ErrorIs(t, err, invalid)
}
