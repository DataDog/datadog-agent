// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package quota

import (
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseScope(t *testing.T) {
	for in, want := range map[string]string{
		"team:a":                                "team:a",
		"Team:A":                                "team:a",
		"team:a AND env:prod":                   "team:a AND env:prod",
		"team:a OR team:b AND env:prod":         "team:a OR (team:b AND env:prod)",
		"(team:a OR team:b) AND env:prod":       "(team:a OR team:b) AND env:prod",
		"NOT team:a AND env:prod":               "NOT team:a AND env:prod",
		"NOT (team:a OR team:b)":                "NOT (team:a OR team:b)",
		"NOT (NOT team:a)":                      "team:a",
		"NOT(team:a)":                           "NOT team:a",
		"((team:a))":                            "team:a",
		"(team:a)OR(team:b)":                    "team:a OR team:b",
		"  team:a  AND   env:prod  ":            "team:a AND env:prod",
		"(team:a AND env:prod) AND service:web": "team:a AND env:prod AND service:web",
		"team:b OR team:a OR team:a":            "team:b OR team:a",
		"env:or OR env:and OR env:not":          "env:or OR env:and OR env:not",
		"k8s.cluster:eu-1 AND path:a/b":         "k8s.cluster:eu-1 AND path:a/b",
		"équipe:données":                        "équipe:données",
	} {
		n, err := parseScope(in)
		require.NoError(t, err, in)
		assert.Equal(t, want, n.String(), in)
	}
}

func TestParseScopeErrors(t *testing.T) {
	for in, code := range map[string]string{
		"":                                   codeEmpty,
		"   ":                                codeEmpty,
		"team:a" + strings.Repeat(" ", 2048): codeTooLong,
		"team:a\tAND env:prod":               codeInvalidCharacter,
		"!team:a":                            codeInvalidCharacter,
		"team:a,env:prod":                    codeInvalidCharacter,
		`team:"a"`:                           codeInvalidCharacter,
		`team:a\-b`:                          codeInvalidCharacter,
		"team:a env:prod":                    codeSyntax,
		"team:a and env:prod":                codeSyntax,
		"team:a OR":                          codeSyntax,
		"AND team:a":                         codeSyntax,
		"(team:a":                            codeSyntax,
		"team:a)":                            codeSyntax,
		"()":                                 codeSyntax,
		"NOT NOT team:a":                     codeSyntax,
		"team:a NOT env:prod":                codeSyntax,
		"team":                               codeNotKeyValue,
		"not":                                codeNotKeyValue,
		"*":                                  codeNotKeyValue,
		":a":                                 codeNotKeyValue,
		"team:":                              codeNotKeyValue,
		"-team:a":                            codeInvalidKey,
		"1team:a":                            codeInvalidKey,
		"AND:a":                              codeInvalidKey,
		"te*m:a":                             codeInvalidKey,
		"team:pa?":                           codeUnsupportedWildcard,
		"team:*a":                            codeUnsupportedWildcard,
		"team:**":                            codeUnsupportedWildcard,
		"team:pay*":                          codeUnsupportedWildcard,
		"team:*":                             codeUnsupportedWildcard,
		"image:nginx:1.25":                   codeInvalidValue,
		"team:a:*":                           codeInvalidValue,
		"team:-a":                            codeInvalidValue,
		"team:AND":                           codeInvalidValue,
		"team:" + strings.Repeat("é", 100):   codeTermTooLong,
		"team:a AND team:" + strings.Repeat("a", 200): codeTermTooLong,
	} {
		_, err := parseScope(in)
		var se *scopeError
		require.ErrorAs(t, err, &se, in)
		assert.Equal(t, code, se.code, in)
	}
}

func TestParseScopeLimits(t *testing.T) {
	terms := func(n int, op string) string {
		parts := make([]string, n)
		for i := range parts {
			parts[i] = "key" + string(rune('a'+i)) + ":v"
		}
		return strings.Join(parts, " "+op+" ")
	}
	for _, op := range []string{"AND", "OR"} {
		_, err := parseScope(terms(10, op))
		assert.NoError(t, err, op)
		_, err = parseScope(terms(11, op))
		assert.ErrorContains(t, err, codeTooManyTerms, op)
	}
	_, err := parseScope("team:a OR (env:prod AND (team:b OR (service:web AND NOT env:dev)))")
	assert.NoError(t, err)
	_, err = parseScope("service:x AND (team:a OR (env:prod AND (team:b OR (service:web AND NOT env:dev))))")
	assert.ErrorContains(t, err, codeTooDeep)
}

func TestScopeErrorPriority(t *testing.T) {
	_, err := parseScope("team:a:b AND team")
	assert.ErrorContains(t, err, codeNotKeyValue)
	_, err = parseScope("team:a env:prod)")
	assert.ErrorContains(t, err, codeSyntax)
}

func TestExprEval(t *testing.T) {
	x, err := compileExpr([]string{"env:prod", "team:a OR team:b", "NOT service:canary"})
	require.NoError(t, err)
	require.Equal(t, []string{"env:prod", "team:a", "team:b", "service:canary"}, x.leaves)
	for _, c := range []struct {
		tags []string
		want bool
	}{
		{[]string{"env:prod", "team:a"}, true},
		{[]string{"env:prod", "team:b"}, true},
		{[]string{"env:prod", "team:c"}, false},
		{[]string{"team:a"}, false},
		{[]string{"env:prod", "team:a", "service:canary"}, false},
	} {
		assert.Equal(t, c.want, x.eval(maskOf(x, c.tags)), "%v", c.tags)
	}
}

func TestCompileExprLimitsSpanElements(t *testing.T) {
	elems := []string{"a:1 OR a:2", "b:1 OR b:2", "c:1 OR c:2", "d:1 OR d:2", "e:1 OR e:2"}
	_, err := compileExpr(elems)
	require.NoError(t, err)
	_, err = compileExpr(append(elems, "f:1"))
	assert.ErrorContains(t, err, codeTooManyTerms)
	_, err = compileExpr([]string{"team:a OR team:b", strings.Repeat("x", 2048)})
	assert.ErrorContains(t, err, codeTooLong)
}

func TestCompileExprKeepsPlainElementsLiteral(t *testing.T) {
	x, err := compileExpr([]string{"image:nginx:1.25", "bare", "team:a OR team:b"})
	require.NoError(t, err)
	assert.Equal(t, []string{"image:nginx:1.25", "bare", "team:a", "team:b"}, x.leaves)
	assert.True(t, x.eval(maskOf(x, []string{"image:nginx:1.25", "bare", "team:b"})))
}

func maskOf(x *expr, tags []string) uint16 {
	var m uint16
	for i, l := range x.leaves {
		if slices.ContainsFunc(tags, func(t string) bool { return equalFold(t, l) }) {
			m |= 1 << i
		}
	}
	return m
}

// TestScopeCorpus runs the shared tag_scope_query corpus from ddoghq/dd-source. It is internal and is
// not committed here: set QUOTA_SCOPE_CORPUS to a local copy to run it.
func TestScopeCorpus(t *testing.T) {
	path := os.Getenv("QUOTA_SCOPE_CORPUS")
	if path == "" {
		t.Skip("QUOTA_SCOPE_CORPUS not set")
	}
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	var corpus struct {
		TagSets map[string][]string `json:"tag_sets"`
		Cases   []struct {
			ID      string          `json:"id"`
			Input   string          `json:"input"`
			Valid   bool            `json:"valid"`
			Error   string          `json:"error"`
			APIOnly bool            `json:"api_only"`
			Matches map[string]bool `json:"matches"`
		} `json:"cases"`
	}
	require.NoError(t, json.Unmarshal(raw, &corpus))

	ran, skipped := 0, 0
	for _, c := range corpus.Cases {
		switch {
		case strings.ContainsAny(c.Input, "*?") && c.Valid,
			c.APIOnly,
			c.Error == "reserved_key", c.Error == "repeated_key", c.Error == "not_ua_key":
			skipped++
			continue
		}
		ran++
		n, err := parseScope(c.Input)
		if !c.Valid {
			var se *scopeError
			if assert.ErrorAs(t, err, &se, c.ID) {
				assert.Equal(t, c.Error, se.code, c.ID)
			}
			continue
		}
		if !assert.NoError(t, err, c.ID) {
			continue
		}
		x := newExpr(n)
		for name, want := range c.Matches {
			if name == "uppercase" {
				continue
			}
			assert.Equal(t, want, x.eval(maskOf(x, corpus.TagSets[name])), "%s on %s", c.ID, name)
		}
	}
	t.Logf("corpus: %d cases run, %d skipped", ran, skipped)
}

func TestScopeErrorMessage(t *testing.T) {
	_, err := parseScope("team:a OR")
	var se *scopeError
	require.True(t, errors.As(err, &se))
	assert.Contains(t, err.Error(), "syntax")
}
