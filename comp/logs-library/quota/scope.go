// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package quota

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Error codes from the tag_scope_query spec, plus unsupported_operator for the Boolean operators the Agent doesn't
// evaluate, in order of precedence.
const (
	codeEmpty               = "empty"
	codeInvalidCharacter    = "invalid_character"
	codeUnsupportedOperator = "unsupported_operator"
	codeSyntax              = "syntax"
	codeNotKeyValue         = "not_key_value"
	codeInvalidKey          = "invalid_key"
	codeUnsupportedWildcard = "unsupported_wildcard"
	codeInvalidValue        = "invalid_value"
	codeTooManyTerms        = "too_many_terms"
)

var filterCodeRank = map[string]int{
	codeNotKeyValue: 0, codeInvalidKey: 1, codeUnsupportedWildcard: 2, codeInvalidValue: 3,
}

const maxTerms = 20

type scopeError struct {
	code   string
	detail string
}

func (e *scopeError) Error() string {
	if e.detail == "" {
		return e.code
	}
	return e.code + ": " + e.detail
}

func errScope(code, detail string) *scopeError {
	return &scopeError{code: code, detail: detail}
}

func validChar(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || strings.ContainsRune(" _-./:*?()", r)
}

func validWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || strings.ContainsRune("_-./", r)
}

func isOperator(s string) bool {
	return s == "AND" || s == "OR" || s == "NOT"
}

// checkFilter returns the error code for one key:value filter, or "".
func checkFilter(f string) string {
	key, value, ok := strings.Cut(f, ":")
	if !ok || key == "" || value == "" {
		return codeNotKeyValue
	}
	if first, _ := utf8.DecodeRuneInString(key); !unicode.IsLetter(first) || isOperator(key) ||
		strings.IndexFunc(key, func(r rune) bool { return !validWordRune(r) }) >= 0 {
		return codeInvalidKey
	}
	lit, prefix := strings.CutSuffix(value, "*")
	if strings.ContainsAny(lit, "*?") {
		return codeUnsupportedWildcard
	}
	if lit != "" && (lit[0] == '-' || isOperator(lit) ||
		strings.IndexFunc(lit, func(r rune) bool { return !validWordRune(r) }) >= 0) {
		return codeInvalidValue
	}
	if prefix {
		return codeUnsupportedWildcard
	}
	return ""
}

// parseScope returns the filters of s, which must be key:value filters joined by AND.
func parseScope(s string) ([]string, error) {
	if strings.Trim(s, " ") == "" {
		return nil, errScope(codeEmpty, "")
	}
	if !utf8.ValidString(s) || strings.IndexFunc(s, func(r rune) bool { return !validChar(r) }) >= 0 {
		return nil, errScope(codeInvalidCharacter, "")
	}
	words := strings.Fields(s)
	if strings.ContainsAny(s, "()") || slices.ContainsFunc(words, func(w string) bool { return w == "OR" || w == "NOT" }) {
		return nil, errScope(codeUnsupportedOperator, "only AND is supported")
	}
	if len(words)%2 == 0 {
		return nil, errScope(codeSyntax, "missing filter")
	}
	filters := make([]string, 0, len(words)/2+1)
	for i, w := range words {
		if (i%2 == 1) != (w == "AND") {
			return nil, errScope(codeSyntax, "filters must be joined by AND")
		}
		if i%2 == 0 {
			filters = append(filters, w)
		}
	}
	worst := ""
	for _, f := range filters {
		if c := checkFilter(f); c != "" && (worst == "" || filterCodeRank[c] < filterCodeRank[worst]) {
			worst = c
		}
	}
	if worst != "" {
		return nil, errScope(worst, "")
	}
	if len(filters) > maxTerms {
		return nil, errScope(codeTooManyTerms, "more than 20 filters")
	}
	return filters, nil
}

// expr is a compiled quota scope: the distinct filters a log must all carry.
type expr struct {
	leaves []string
}

func newExpr(filters []string) *expr {
	x := &expr{}
	for _, f := range filters {
		if !slices.Contains(x.leaves, f) {
			x.leaves = append(x.leaves, f)
		}
	}
	return x
}
