// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

// Tests for the shell escaping of runPredefinedScript task parameters
// (VULN-21287). They live in a separate file so they can run on all platforms
// (the handler is not available on Windows, but the logic under test has no OS
// dependency).

package com_datadoghq_script

import (
	"testing"

	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/adapters/tmpl"
)

func TestShellQuote(t *testing.T) {
	tests := []struct {
		name  string
		value string
		want  string
	}{
		{"empty", "", "''"},
		{"plain word", "hello", "'hello'"},
		{"spaces", "hello world", "'hello world'"},
		{"unicode", "héllo wörld ✓", "'héllo wörld ✓'"},
		{"metacharacters", `x'; id | rm -rf ~ & $(cmd)`, `'x'\''; id | rm -rf ~ & $(cmd)'`},
		{"embedded single quote", "it's", `'it'\''s'`},
		{"only a single quote", "'", `''\'''`},
		{"double quotes and dollars", `say "hi" $HOME`, `'say "hi" $HOME'`},
		{"backslashes and newlines", `C:\path`, `'C:\path'`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := shellQuote(tc.value); got != tc.want {
				t.Errorf("shellQuote(%q) = %q, want %q", tc.value, got, tc.want)
			}
		})
	}
}

func TestEscapeShellText(t *testing.T) {
	tests := []struct {
		name  string
		value string
		state shellQuoteState
		want  string
	}{
		// Single-quoted context: everything except ' is passed through
		// byte-for-byte, so legitimate values render exactly as before.
		{"single: plain", "hello world", shellStateSingleQuoted, "hello world"},
		{"single: unicode", "héllo wörld", shellStateSingleQuoted, "héllo wörld"},
		{"single: metacharacters are data", "a;b|c&d>e<f`g$(h)", shellStateSingleQuoted, "a;b|c&d>e<f`g$(h)"},
		{"single: embedded quote", "it's", shellStateSingleQuoted, `it'\''s`},
		{"single: injection payload", `x'; id > /marker; echo 'PWNED`, shellStateSingleQuoted, `x'\''; id > /marker; echo '\''PWNED`},
		// Double-quoted context: only ", $, \ and ` are special.
		{"double: plain", "hello world", shellStateDoubleQuoted, "hello world"},
		{"double: special characters", `a"b$c\d` + "`e", shellStateDoubleQuoted, "a\\\"b\\$c\\\\d\\`e"},
		{"double: single quote is literal", "it's", shellStateDoubleQuoted, "it's"},
		// Unquoted context: the value becomes a self-contained single-quoted word.
		{"unquoted: spaces", "hello world", shellStateUnquoted, `'hello world'`},
		{"unquoted: payload", `x'; id`, shellStateUnquoted, `'x'\''; id'`},
		{"unquoted: empty", "", shellStateUnquoted, "''"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := escapeShellText(tc.value, tc.state); got != tc.want {
				t.Errorf("escapeShellText(%q, %d) = %q, want %q", tc.value, tc.state, got, tc.want)
			}
		})
	}
}

func TestShellCommandStringIndex(t *testing.T) {
	tests := []struct {
		name    string
		command []string
		want    int
	}{
		{"sh -c script", []string{"/bin/sh", "-c", "echo hi"}, 2},
		{"bash -c script", []string{"bash", "-c", "echo hi"}, 2},
		{"sh -lc script", []string{"/bin/sh", "-lc", "echo hi"}, 2},
		{"zsh -c script", []string{"/usr/bin/zsh", "-c", "echo hi"}, 2},
		{"bash long option then -c", []string{"bash", "--norc", "-c", "echo hi"}, 3},
		{"script with positional args", []string{"/bin/sh", "-c", "echo $1", "sh", "arg"}, 2},
		{"argv command", []string{"/usr/bin/printf", "%s", "{{ parameters.x }}"}, -1},
		{"python -c is not a known shell", []string{"python", "-c", "print(1)"}, -1},
		{"env wrapper is not a known shell", []string{"/usr/bin/env", "bash", "-c", "echo hi"}, -1},
		{"sh with script file", []string{"/bin/sh", "/opt/scripts/run.sh", "{{ parameters.x }}"}, -1},
		{"sh reading stdin", []string{"/bin/sh", "-s", "arg"}, -1},
		{"sh options without command string", []string{"/bin/sh", "-v", "/opt/scripts/run.sh"}, -1},
		{"too short", []string{"/bin/sh", "-c"}, -1},
		{"empty", nil, -1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := shellCommandStringIndex(tc.command); got != tc.want {
				t.Errorf("shellCommandStringIndex(%v) = %d, want %d", tc.command, got, tc.want)
			}
		})
	}
}

func TestTextValue(t *testing.T) {
	tests := []struct {
		name  string
		value any
		want  string
	}{
		{"nil", nil, ""},
		{"bool", true, "true"},
		{"string", "hello", "hello"},
		{"int", 42, "42"},
		{"float whole", float64(42), "42"},
		{"float fractional", float64(1.5), "1.5"},
		{"object", map[string]any{"message": "hi"}, `{"message":"hi"}`},
		{"array", []any{"a", 1}, `["a",1]`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := textValue(tc.value)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Errorf("textValue(%v) = %q, want %q", tc.value, got, tc.want)
			}
		})
	}
}

// renderScriptElement is a test helper that renders one shell command string
// element for the given parameters.
func renderScriptElement(t *testing.T, element string, parameters map[string]any) (string, error) {
	t.Helper()
	template, err := tmpl.Parse(element)
	if err != nil {
		t.Fatalf("failed to parse template %q: %v", element, err)
	}
	return renderShellScriptElement(template, map[string]any{"parameters": parameters}, parameters)
}

func TestRenderShellScriptElement_SingleQuotedPlaceholder(t *testing.T) {
	// The platform-documented connection pattern: the parameter is
	// interpolated inside the operator's single quotes. Legitimate values
	// must render exactly as before the fix.
	tests := []struct {
		name    string
		message string
		want    string
	}{
		{"spaces keep working", "hello world", "echo 'hello world'"},
		{"unicode keeps working", "héllo wörld", "echo 'héllo wörld'"},
		{"dollar stays data", "$HOME", "echo '$HOME'"},
		{"apostrophe keeps working", "it's", `echo 'it'\''s'`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := renderScriptElement(t, "echo '{{ parameters.message }}'", map[string]any{"message": tc.message})
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Errorf("rendered %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRenderShellScriptElement_InjectionPayloadStaysData(t *testing.T) {
	// The VULN-21287 triage payload shape: the single quote is escaped so the
	// rest of the payload can only ever reach the shell as data.
	payload := `x'; id > /marker/VULN21287; echo 'PWNED`
	got, err := renderScriptElement(t, "echo '{{ parameters.message }}'", map[string]any{"message": payload})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := `echo 'x'\''; id > /marker/VULN21287; echo '\''PWNED'`
	if got != want {
		t.Errorf("rendered %q, want %q", got, want)
	}
}

func TestRenderShellScriptElement_UnquotedAndDoubleQuotedPlaceholders(t *testing.T) {
	tests := []struct {
		name    string
		element string
		params  map[string]any
		want    string
	}{
		{"unquoted placeholder becomes one word", "printf %s {{ parameters.message }}", map[string]any{"message": "a b"}, "printf %s 'a b'"},
		{"unquoted number stays plain", "echo {{ parameters.n }}", map[string]any{"n": 42}, "echo 42"},
		{"double-quoted placeholder", `echo "{{ parameters.message }}"`, map[string]any{"message": `a"b$c`}, `echo "a\"b\$c"`},
		{"double-quoted spaces unchanged", `echo "{{ parameters.message }}"`, map[string]any{"message": "a b"}, `echo "a b"`},
		{"missing parameter renders empty", "echo 'x{{ parameters.missing }}y'", map[string]any{}, "echo 'xy'"},
		{"whole parameters object as JSON", "echo '{{ parameters }}'", map[string]any{"message": "hi"}, `echo '{"message":"hi"}'`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := renderScriptElement(t, tc.element, tc.params)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Errorf("rendered %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRenderShellScriptElement_BracketPathBypassIsEscaped(t *testing.T) {
	// {{ [parameters].message }} resolves to the same task parameter through
	// the template context; it must not bypass the escaping.
	payload := `x'; id`
	got, err := renderScriptElement(t, "echo '{{ [parameters].message }}'", map[string]any{"message": payload})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := `echo 'x'\''; id'`
	if got != want {
		t.Errorf("rendered %q, want %q", got, want)
	}
}

func TestRenderShellScriptElement_AmbiguousConstructsFailClosed(t *testing.T) {
	elements := []string{
		// command substitution
		"echo $(date) '{{ parameters.message }}'",
		"echo `date` '{{ parameters.message }}'",
		"echo $((1 + 1)) '{{ parameters.message }}'",
		// ${…} parameter expansion
		"echo ${MESSAGE} '{{ parameters.message }}'",
		// here-document
		"cat <<EOF\n{{ parameters.message }}\nEOF",
		// process substitution
		"diff <(echo a) '{{ parameters.message }}'",
	}
	for _, element := range elements {
		if _, err := renderScriptElement(t, element, map[string]any{"message": "hello"}); err == nil {
			t.Errorf("expected an error for ambiguous shell template %q, got none", element)
		}
	}
}

func TestRenderShellScriptElement_UnbalancedQuotesFailClosed(t *testing.T) {
	if _, err := renderScriptElement(t, "echo '{{ parameters.message }}", map[string]any{"message": "hello"}); err == nil {
		t.Error("expected an error for a template that never closes the quote around the placeholder, got none")
	}
}

func TestRenderShellScriptElement_NonParameterExpressions(t *testing.T) {
	// Non-parameters expressions render as before: evaluated against the
	// template context, missing paths as the empty string. The parameter
	// itself is safely quoted because the placeholder is unquoted.
	got, err := renderScriptElement(t, "echo {{ something.else }}{{ parameters.message }}", map[string]any{"message": "hi"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != "echo 'hi'" {
		t.Errorf("rendered %q, want %q", got, "echo 'hi'")
	}
}
