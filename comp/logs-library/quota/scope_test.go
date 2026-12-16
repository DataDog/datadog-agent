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
		"team:a":                         "team:a",
		"Team:A":                         "Team:A",
		"team:a AND env:prod":            "team:a AND env:prod",
		"  team:a  AND   env:prod  ":     "team:a AND env:prod",
		"team:a AND team:a":              "team:a AND team:a",
		"env:or AND env:and AND env:not": "env:or AND env:and AND env:not",
		"k8s.cluster:eu-1 AND path:a/b":  "k8s.cluster:eu-1 AND path:a/b",
		"équipe:données":                 "équipe:données",
	} {
		filters, err := parseScope(in)
		require.NoError(t, err, in)
		assert.Equal(t, want, strings.Join(filters, " AND "), in)
	}
}

func TestParseScopeErrors(t *testing.T) {
	for in, code := range map[string]string{
		"":                        codeEmpty,
		"   ":                     codeEmpty,
		"team:a\tAND env:prod":    codeInvalidCharacter,
		"!team:a":                 codeInvalidCharacter,
		"team:a,env:prod":         codeInvalidCharacter,
		`team:"a"`:                codeInvalidCharacter,
		`team:a\-b`:               codeInvalidCharacter,
		"team:a OR team:b":        codeUnsupportedOperator,
		"NOT team:a":              codeUnsupportedOperator,
		"team:a AND NOT env:prod": codeUnsupportedOperator,
		"(team:a)":                codeUnsupportedOperator,
		"team:a AND (env:prod)":   codeUnsupportedOperator,
		"team:a OR":               codeUnsupportedOperator,
		"team:a env:prod":         codeSyntax,
		"team:a and env:prod":     codeSyntax,
		"AND team:a":              codeSyntax,
		"team:a AND":              codeSyntax,
		"team:a AND AND env:prod": codeSyntax,
		"AND":                     codeSyntax,
		"team":                    codeNotKeyValue,
		"not":                     codeNotKeyValue,
		"*":                       codeNotKeyValue,
		":a":                      codeNotKeyValue,
		"team:":                   codeNotKeyValue,
		"-team:a":                 codeInvalidKey,
		"1team:a":                 codeInvalidKey,
		"AND:a":                   codeInvalidKey,
		"te*m:a":                  codeInvalidKey,
		"team:pa?":                codeUnsupportedWildcard,
		"team:*a":                 codeUnsupportedWildcard,
		"team:**":                 codeUnsupportedWildcard,
		"team:pay*":               codeUnsupportedWildcard,
		"team:*":                  codeUnsupportedWildcard,
		"image:nginx:1.25":        codeInvalidValue,
		"team:a:*":                codeInvalidValue,
		"team:-a":                 codeInvalidValue,
		"team:AND":                codeInvalidValue,
	} {
		_, err := parseScope(in)
		var se *scopeError
		require.ErrorAs(t, err, &se, in)
		assert.Equal(t, code, se.code, in)
	}
}

func TestParseScopeLimits(t *testing.T) {
	filters := make([]string, maxTerms+1)
	for i := range filters {
		filters[i] = string(rune('a'+i)) + ":v"
	}
	_, err := parseScope(strings.Join(filters[:maxTerms], " AND "))
	assert.NoError(t, err)
	_, err = parseScope(strings.Join(filters, " AND "))
	assert.ErrorContains(t, err, codeTooManyTerms)
	_, err = parseScope(strings.Join(filters[:maxTerms], " AND ") + " AND a:v")
	assert.ErrorContains(t, err, codeTooManyTerms, "a repeated filter counts")
}

// The Agent sets no limit on a scope's length; the producer bounds it.
func TestParseScopeLength(t *testing.T) {
	_, err := parseScope("team:" + strings.Repeat("a", 4096))
	assert.NoError(t, err)
}

func TestScopeErrorPriority(t *testing.T) {
	_, err := parseScope("team:a:b AND team")
	assert.ErrorContains(t, err, codeNotKeyValue)
	_, err = parseScope("team OR team:a")
	assert.ErrorContains(t, err, codeUnsupportedOperator)
	_, err = parseScope("team team:a")
	assert.ErrorContains(t, err, codeSyntax)
}
