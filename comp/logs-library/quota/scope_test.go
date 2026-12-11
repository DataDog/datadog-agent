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
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseScope(t *testing.T) {
	for in, want := range map[string]string{
		"team:a":                                "team:a",
		"Team:A":                                "Team:A",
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
		"":                                  codeEmpty,
		"   ":                               codeEmpty,
		"team:a" + strings.Repeat(" ", 195): codeTooLong,
		"team:" + strings.Repeat("é", 196):  codeTooLong,
		"team:a\tAND env:prod":              codeInvalidCharacter,
		"!team:a":                           codeInvalidCharacter,
		"team:a,env:prod":                   codeInvalidCharacter,
		`team:"a"`:                          codeInvalidCharacter,
		`team:a\-b`:                         codeInvalidCharacter,
		"team:a env:prod":                   codeSyntax,
		"team:a and env:prod":               codeSyntax,
		"team:a OR":                         codeSyntax,
		"AND team:a":                        codeSyntax,
		"(team:a":                           codeSyntax,
		"team:a)":                           codeSyntax,
		"()":                                codeSyntax,
		"NOT NOT team:a":                    codeSyntax,
		"team:a NOT env:prod":               codeSyntax,
		"team":                              codeNotKeyValue,
		"not":                               codeNotKeyValue,
		"*":                                 codeNotKeyValue,
		":a":                                codeNotKeyValue,
		"team:":                             codeNotKeyValue,
		"-team:a":                           codeInvalidKey,
		"1team:a":                           codeInvalidKey,
		"AND:a":                             codeInvalidKey,
		"te*m:a":                            codeInvalidKey,
		"team:pa?":                          codeUnsupportedWildcard,
		"team:*a":                           codeUnsupportedWildcard,
		"team:**":                           codeUnsupportedWildcard,
		"team:pay*":                         codeUnsupportedWildcard,
		"team:*":                            codeUnsupportedWildcard,
		"image:nginx:1.25":                  codeInvalidValue,
		"team:a:*":                          codeInvalidValue,
		"team:-a":                           codeInvalidValue,
		"team:AND":                          codeInvalidValue,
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
			parts[i] = string(rune('a'+i)) + ":v"
		}
		return strings.Join(parts, " "+op+" ")
	}
	for _, op := range []string{"AND", "OR"} {
		_, err := parseScope(terms(20, op))
		assert.NoError(t, err, op)
		_, err = parseScope(terms(21, op))
		assert.ErrorContains(t, err, codeTooManyTerms, op)
	}
	_, err := parseScope("team:" + strings.Repeat("é", 195))
	assert.NoError(t, err, "the limit counts characters, not bytes")
	_, err = parseScope("team:a OR (env:prod AND (team:b OR (service:web AND NOT env:dev)))")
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
	x, err := compileScope("env:prod AND (team:a OR team:b) AND NOT service:canary")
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

func TestScopeLimitsSpanGroups(t *testing.T) {
	groups := make([]string, 10)
	for i := range groups {
		k := string(rune('a' + i))
		groups[i] = "(" + k + ":1 OR " + k + ":2)"
	}
	scope := strings.Join(groups, " AND ")
	_, err := compileScope(scope)
	require.NoError(t, err)
	_, err = compileScope(scope + " AND z:1")
	assert.ErrorContains(t, err, codeTooManyTerms)
}

func compileScope(s string) (*expr, error) {
	root, err := parseScope(s)
	if err != nil {
		return nil, err
	}
	return newExpr(root), nil
}

func maskOf(x *expr, tags []string) leafMask {
	var m leafMask
	for i, l := range x.leaves {
		if slices.Contains(tags, l) {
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
			c.Error == "reserved_key", c.Error == "repeated_key", c.Error == "not_ua_key",
			// The corpus allows 2,048 bytes and 10 terms; the RFC sets 200 characters and 20 terms.
			c.Error == "too_long", c.Error == "term_too_long", c.Error == "too_many_terms",
			c.Valid && utf8.RuneCountInString(c.Input) > maxScopeChars:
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
