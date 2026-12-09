// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && bpf

package exprlang

import (
	"encoding/binary"
	"fmt"
	"regexp"
	"sort"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/require"
)

func matchRegexTable(t *testing.T, data []byte, input string) bool {
	t.Helper()
	classes := int(binary.LittleEndian.Uint16(data))
	states := int(binary.LittleEndian.Uint16(data[2:]))
	require.Len(t, data, 4+classes*4+states*(classes+1))
	rowBase, state := 4+classes*4, 0
	for len(input) > 0 {
		r, n := utf8.DecodeRuneInString(input)
		input = input[n:]
		class := sort.Search(classes, func(i int) bool {
			return uint32(r) <= binary.LittleEndian.Uint32(data[4+i*4:])
		})
		require.Less(t, class, classes)
		dest := data[rowBase+state*(classes+1)+1+class]
		if dest == RegexAccept {
			return true
		}
		state = int(dest)
		require.Less(t, state, states)
	}
	return data[rowBase+state*(classes+1)] != 0
}

func TestCompileRegex(t *testing.T) {
	inputs := []string{"", "bar", "foo", "hello world", "123", "a\x00b", "éclair", "K", "\xff", "a\xffb", "\xf0\x80\x80\x80"}
	alphabet := []string{"a", "b", "\n", "é", "K", " ", "\x00", "\xff"}
	for _, a := range alphabet {
		inputs = append(inputs, a)
		for _, b := range alphabet {
			inputs = append(inputs, a+b)
			for _, c := range alphabet {
				inputs = append(inputs, a+b+c)
			}
		}
	}
	for _, pattern := range []string{
		"", "a", "ab", "a|b", "(ab|a)*b", "a?", "a+b", "[0-9]+", "^a$", "a$", "^$",
		"(?m)^a$", "(?s).+", ".", "..", "[^a]", "[a-z]*b", `\ba\b`, `\Ba\B`, `a\z`,
		"é", "[éK]", "(?i)k", "(?i)[a-z]", "[[:word:]]+", "a{2,4}", "\\x00", "�", "a.*b",
	} {
		t.Run(pattern, func(t *testing.T) {
			data, err := CompileRegex(pattern)
			require.NoError(t, err)
			reference := regexp.MustCompile(pattern)
			for _, input := range inputs {
				require.Equal(t, reference.MatchString(input), matchRegexTable(t, data, input), "input %q", input)
			}
		})
	}
}

func TestCompileRegexRejectsInvalidAndOversized(t *testing.T) {
	for _, pattern := range []string{"[", "(?=a)", `(a)\1`, "a{1000}", `\pL`} {
		t.Run(pattern, func(t *testing.T) {
			_, err := CompileRegex(pattern)
			require.Error(t, err)
		})
	}
}

func TestStringExpressionArityAndRewrite(t *testing.T) {
	for _, op := range []string{"startsWith", "endsWith", "matches", "substring"} {
		t.Run(op, func(t *testing.T) {
			args := `[{"ref":"s"},"x"]`
			if op == "substring" {
				args = `[{"ref":"s"},0,3]`
			}
			e, err := Parse([]byte(fmt.Sprintf(`{"%s":%s}`, op, args)))
			require.NoError(t, err)
			require.Same(t, e, Rewrite(e, func(Expr) Expr { return nil }))
			rewritten := Rewrite(e, func(e Expr) Expr {
				if ref, ok := e.(*RefExpr); ok && ref.Ref == "s" {
					return &RefExpr{Ref: "replacement"}
				}
				return nil
			})
			require.NotSame(t, e, rewritten)
			var names []string
			for n := range Children(rewritten) {
				if ref, ok := n.(*RefExpr); ok {
					names = append(names, ref.Ref)
				}
			}
			require.Equal(t, []string{"replacement"}, names)
			for _, bad := range []string{`[]`, `[{"ref":"s"}]`, `[{"ref":"s"},0,1,2]`, `null`, `[1, {"ref":5}]`} {
				_, err := Parse([]byte(fmt.Sprintf(`{"%s":%s}`, op, bad)))
				require.Error(t, err, bad)
			}
		})
	}
}
