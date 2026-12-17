// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

// shell_escape.go contains the logic for rendering {{ parameters.X }} task
// parameters into the shell command string of a predefined script (the command
// element a shell parses as code) without letting them alter that syntax.
// Task parameters are authored by the workflow author, who is less privileged
// than the operator who authors the connection command template, so a
// parameter value must only ever reach the shell as data (VULN-21287).
// Keeping this file free of OS-specific imports allows the functions to be
// unit-tested on all platforms.

package com_datadoghq_script

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/adapters/tmpl"
)

// commandStringShells lists the programs that execute the argument following a
// short option word containing 'c' (e.g. `sh -c 'script'`, `bash -lc 'script'`)
// as POSIX shell code.
var commandStringShells = map[string]bool{
	"ash":  true,
	"bash": true,
	"bsh":  true,
	"dash": true,
	"ksh":  true,
	"mksh": true,
	"posh": true,
	"sh":   true,
	"yash": true,
	"zsh":  true,
}

// shellCommandStringIndex returns the index of the command element that the
// invoked program parses as shell code — the element following a short option
// word that enables a command string (e.g. ["/bin/sh", "-c", "script"] returns
// 2) — or -1 when the command does not invoke a known shell with a command
// string.  The command is inspected before template rendering: the
// interpreter path and its option words are authored by the connection
// operator, never by task parameters.
//
// Elements after the returned index (the script's positional arguments $0,
// $1, …) and every element of a command that does not invoke a shell with a
// command string are plain argv positions where parameter values remain data,
// so they must keep being rendered unescaped.
func shellCommandStringIndex(command []string) int {
	if len(command) < 3 {
		return -1
	}
	if !commandStringShells[filepath.Base(command[0])] {
		return -1
	}
	for i := 1; i < len(command)-1; i++ {
		arg := command[i]
		switch {
		case arg == "-" || !strings.HasPrefix(arg, "-"):
			// First operand: a script file the shell reads from disk (or "-",
			// stdin) — no element of this command is shell code.
			return -1
		case strings.HasPrefix(arg, "--"):
			// Long option (e.g. --norc) or the option terminator; does not
			// enable a command string, keep scanning.
			continue
		case strings.Contains(arg, "c"):
			// Short option word (e.g. -c, -lc) enabling a command string.
			return i + 1
		}
	}
	return -1
}

// shellQuoteState is the shell quoting context at a placeholder position.
type shellQuoteState int

const (
	shellStateUnquoted shellQuoteState = iota
	shellStateSingleQuoted
	shellStateDoubleQuoted
)

// shellQuote returns s wrapped in POSIX single quotes, the form in which the
// shell treats every character of the value (spaces, semicolons, quotes,
// backslashes, dollar signs, newlines, unicode, …) literally.  A single quote
// inside the value is spelled '\” (close quote, escaped quote, reopen
// quote), so the value can never alter the syntax surrounding it.  It is only
// safe to use where the quoting state is currently unquoted: the result is a
// self-contained word.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// escapeShellText escapes plain text for interpolation into the shell command
// string at the given quoting state, so the shell can only ever read the text
// back as data:
//   - unquoted: the text is wrapped in POSIX single quotes (see shellQuote),
//     forming one self-contained word;
//   - single-quoted: only ' is special and is spelled '\” (close quote,
//     escaped quote, reopen quote) — every other character, including spaces
//     and unicode, stays byte-for-byte identical, so legitimate values render
//     exactly as they did before;
//   - double-quoted: ", $, \ and ` are backslash-escaped, every other
//     character stays identical.
//
// In the quoted states the escaping never opens or closes the surrounding
// quotes, so the operator's template keeps its own structure.
func escapeShellText(text string, state shellQuoteState) string {
	switch state {
	case shellStateSingleQuoted:
		return strings.ReplaceAll(text, "'", `'\''`)
	case shellStateDoubleQuoted:
		var sb strings.Builder
		sb.Grow(len(text))
		for i := 0; i < len(text); i++ {
			switch text[i] {
			case '"', '$', '\\', '`':
				sb.WriteByte('\\')
			}
			sb.WriteByte(text[i])
		}
		return sb.String()
	default: // shellStateUnquoted
		return shellQuote(text)
	}
}

// textValue renders a parameter value to plain text the way template rendering
// does — strings as-is, booleans and numbers via strconv, nil (and missing
// values, handled by the caller) as the empty string, and composite values
// (objects, arrays) as JSON — before any shell escaping is applied.
func textValue(val any) (string, error) {
	switch v := val.(type) {
	case nil:
		return "", nil
	case bool:
		return strconv.FormatBool(v), nil
	case string:
		return v, nil
	case int:
		return strconv.FormatInt(int64(v), 10), nil
	case int64:
		return strconv.FormatInt(v, 10), nil
	case float32:
		return strconv.FormatFloat(float64(v), 'f', -1, 64), nil
	case float64:
		// JSON unmarshaling produces float64 for all numbers.
		if v == float64(int64(v)) {
			return strconv.FormatInt(int64(v), 10), nil
		}
		return strconv.FormatFloat(v, 'f', -1, 64), nil
	default:
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(val); err != nil {
			return "", fmt.Errorf("failed to JSON-encode value: %w", err)
		}
		// json.Encoder.Encode appends a trailing newline; strip it.
		return strings.TrimRight(buf.String(), "\n"), nil
	}
}

// renderShellScriptElement renders the shell command string element of a
// predefined script, escaping every {{ parameters.X }} value for the shell
// quoting context at its position in the template.  The literal parts of the
// template are operator-authored shell code; they are emitted verbatim and
// scanned only to track the quoting state.
//
// Constructs whose quoting cannot be modeled by the scan — command
// substitution (backquotes, $(…)), ${…} parameter expansion, here-documents
// (<<) and process substitution (<(, >() — make the quoting context of a
// placeholder ambiguous, so the whole task fails with a clear error instead of
// interpolating values into it (fail closed).
func renderShellScriptElement(template *tmpl.Template, templateContext map[string]any, parameters any) (string, error) {
	var sb strings.Builder
	state := shellStateUnquoted
	for _, frag := range template.Fragments() {
		if !frag.IsExpression {
			if err := scanShellLiteral(&sb, frag.Text, &state); err != nil {
				return "", err
			}
			continue
		}
		text, inert, err := parameterText(frag.Path, templateContext, parameters)
		if err != nil {
			return "", err
		}
		if inert {
			sb.WriteString(text)
		} else {
			sb.WriteString(escapeShellText(text, state))
		}
	}
	if state != shellStateUnquoted {
		return "", errors.New("shell command string has unbalanced quotes around parameter placeholders")
	}
	return sb.String(), nil
}

// parameterText resolves an expression against the task parameters — or, for
// roots other than the literal "parameters" (e.g. bracket expressions such as
// {{ [parameters].message }} that resolve through the template context) —
// against the full context, and renders it to plain text. Missing paths render
// as the empty string, matching plain template rendering.
//
// The second return value reports whether the text is inert shell text:
// booleans and numbers (whose strconv formatting cannot contain shell
// metacharacters), and empty or missing values. Inert text is emitted
// verbatim, exactly like plain template rendering, so numeric interpolations
// such as $(( {{ parameters.n }} + 1 )) keep working.
func parameterText(path []string, templateContext map[string]any, parameters any) (string, bool, error) {
	if len(path) == 0 {
		return "", true, nil
	}
	var val any
	var err error
	if path[0] == "parameters" {
		if len(path) == 1 {
			// The whole parameters object.
			val = parameters
		} else {
			val, err = tmpl.EvaluatePathParts(parameters, path[1:])
		}
	} else {
		val, err = tmpl.EvaluatePathParts(templateContext, path)
	}
	if err != nil {
		var notFound tmpl.ErrPathNotFound
		if errors.As(err, &notFound) {
			// Missing paths render as the empty string, exactly like plain
			// template rendering.
			return "", true, nil
		}
		return "", false, err
	}
	switch v := val.(type) {
	case nil:
		return "", true, nil
	case bool, int, int64, float32, float64:
		text, err := textValue(val)
		return text, true, err
	case string:
		return v, v == "", nil
	default:
		text, err := textValue(val)
		return text, false, err
	}
}

// scanShellLiteral emits a literal template fragment verbatim while tracking
// the shell quoting state for the placeholders that may follow it.
func scanShellLiteral(sb *strings.Builder, text string, state *shellQuoteState) error {
	for i := 0; i < len(text); i++ {
		c := text[i]
		switch *state {
		case shellStateSingleQuoted:
			// Everything is literal until the closing quote; in particular
			// backslashes and comments have no special meaning.
			sb.WriteByte(c)
			if c == '\'' {
				*state = shellStateUnquoted
			}
			continue
		case shellStateDoubleQuoted:
			switch {
			case c == '\\':
				// Escaped character (\", \$, \\, \`): emit verbatim, skip
				// interpretation of the next byte.
				sb.WriteByte(c)
				if i+1 < len(text) {
					i++
					sb.WriteByte(text[i])
				}
				continue
			case c == '"':
				*state = shellStateUnquoted
			case isAmbiguousShellConstruct(c, text, i):
				return ambiguousShellConstructError(c)
			default:
				sb.WriteByte(c)
				continue
			}
		default: // shellStateUnquoted
			switch {
			case c == '\\':
				// Escaped character: emit verbatim, skip the next byte.
				sb.WriteByte(c)
				if i+1 < len(text) {
					i++
					sb.WriteByte(text[i])
				}
				continue
			case c == '\'':
				*state = shellStateSingleQuoted
			case c == '"':
				*state = shellStateDoubleQuoted
			case c == '#':
				// Comment until end of line: emit verbatim, it cannot open
				// quotes.  If the shell would have read this '#' literally
				// (mid-word), the comment reading still cannot turn a later
				// parameter into code: it leaves the state unchanged.
				if j := strings.IndexByte(text[i:], '\n'); j < 0 {
					sb.WriteString(text[i:])
					return nil
				} else {
					sb.WriteString(text[i : i+j+1])
					i += j
					continue
				}
			case isAmbiguousShellConstruct(c, text, i):
				return ambiguousShellConstructError(c)
			default:
				sb.WriteByte(c)
				continue
			}
		}
		sb.WriteByte(c)
	}
	return nil
}

// isAmbiguousShellConstruct reports whether the byte at position i starts a
// construct whose contents the quoting scan cannot model: command substitution
// (backquotes, $(…), $((…)) arithmetic), ${…} parameter expansion,
// here-documents (<<) or process substitution (<(, >().
func isAmbiguousShellConstruct(c byte, text string, i int) bool {
	switch c {
	case '`':
		return true
	case '$':
		return i+1 < len(text) && (text[i+1] == '(' || text[i+1] == '{')
	case '<':
		return i+1 < len(text) && (text[i+1] == '<' || text[i+1] == '(')
	case '>':
		return i+1 < len(text) && text[i+1] == '('
	}
	return false
}

func ambiguousShellConstructError(c byte) error {
	return fmt.Errorf(
		"shell command string uses shell construct %q (command substitution, "+
			"${…} expansion, here-document or process substitution) that makes the "+
			"quoting context of a parameter ambiguous; task parameters can only be "+
			"interpolated into shell command strings without these constructs",
		string(c),
	)
}
