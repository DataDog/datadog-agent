// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package quota

import (
	"strings"
	"testing"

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
		"":                                   codeEmpty,
		"   ":                                codeEmpty,
		"team:a" + strings.Repeat(" ", 2043): codeTooLong,
		"team:" + strings.Repeat("é", 1022):  codeTooLong,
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
	_, err := parseScope("team:a OR (env:prod AND (team:b OR (service:web AND NOT env:dev)))")
	assert.NoError(t, err)
	_, err = parseScope("service:x AND (team:a OR (env:prod AND (team:b OR (service:web AND NOT env:dev))))")
	assert.ErrorContains(t, err, codeTooDeep)

	groups := make([]string, 10)
	for i := range groups {
		k := string(rune('a' + i))
		groups[i] = "(" + k + ":1 OR " + k + ":2)"
	}
	_, err = parseScope(strings.Join(groups, " AND "))
	assert.NoError(t, err, "20 filters across groups")
	_, err = parseScope(strings.Join(groups, " AND ") + " AND z:1")
	assert.ErrorContains(t, err, codeTooManyTerms)
}

// The AGENT_QUOTAS_LOGS producer permits queries up to 2048 UTF-8 bytes.
func TestParseScopeLength(t *testing.T) {
	ascii := "team:" + strings.Repeat("a", 2043)
	unicode := "team:" + strings.Repeat("é", 1021) + "a"
	for _, tc := range []struct {
		name, scope string
		bytes       int
		tooLong     bool
	}{
		{"query above old limit", "team:" + strings.Repeat("a", 96) + " OR team:" + strings.Repeat("b", 96), 206, false},
		{"ASCII at limit", ascii, 2048, false},
		{"ASCII over limit", ascii + "a", 2049, true},
		{"UTF-8 at limit", unicode, 2048, false},
		{"UTF-8 over limit", unicode + "a", 2049, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Len(t, tc.scope, tc.bytes)
			_, err := parseScope(tc.scope)
			if tc.tooLong {
				var se *scopeError
				require.ErrorAs(t, err, &se)
				assert.Equal(t, codeTooLong, se.code)
				assert.Contains(t, err.Error(), "2048 bytes")
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestScopeErrorPriority(t *testing.T) {
	_, err := parseScope("team:a:b AND team")
	assert.ErrorContains(t, err, codeNotKeyValue)
	_, err = parseScope("team:a env:prod)")
	assert.ErrorContains(t, err, codeSyntax)
}

func compileScope(s string) (*expr, error) {
	root, err := parseScope(s)
	if err != nil {
		return nil, err
	}
	return newExpr(root), nil
}
