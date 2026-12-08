// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package daemon

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

var quotingCases = []string{
	"datadog-agent",
	"7.82.0-devel.git.147.abc.pipeline.120173372-1",
	`{"deployment_id":"123-0","file_operations":[{"file_op":"merge-patch","file_path":"/datadog.yaml","patch":{"extra_tags":["debug:step-0"]}}]}`,
	`{"packages":[{"package":"datadog-agent","version":"7.80.2-1","url":"oci://install.datadoghq.com/agent-package:7.80"}]}`,
	`{"deployment_id":"jq-replace-tag","file_operations":[{"file_op":"jq","file_path":"/datadog.yaml","transform":".tags |= map(if . == \"env:staging\" then $new_env else . end)","arguments":{"new_env":"env:prod"}}]}`,
	`{"log_level": "debug"}`,
	`value with spaces`,
	`  leading and trailing spaces  `,
	`$HOME and ${PATH} and $(whoami) and $env:TEMP`,
	`it's a 'single quoted' value`,
	`''`,
	`value with "double quotes"`,
	`mixed 'single' and "double" quotes`,
	`back\slash and \"escaped\" quote`,
	`C:\Program Files\Datadog\`,
	`trailing-backslash\`,
	`\\double-leading`,
	`\"`,
	``,
}

// posixDecode splits a command line into its arguments, following only the POSIX shell rules
// quotePOSIX relies on: literal single-quoted spans, backslash escapes and blank separators.
func posixDecode(cmdline string) []string {
	var args []string
	var cur strings.Builder
	hasArg := false
	for i := 0; i < len(cmdline); i++ {
		c := cmdline[i]
		switch {
		case c == '\'':
			end := strings.IndexByte(cmdline[i+1:], '\'')
			cur.WriteString(cmdline[i+1 : i+1+end])
			hasArg = true
			i += end + 1
		case c == '\\' && i+1 < len(cmdline):
			cur.WriteByte(cmdline[i+1])
			hasArg = true
			i++
		case c == ' ' || c == '\t':
			if hasArg {
				args = append(args, cur.String())
				cur.Reset()
				hasArg = false
			}
		default:
			cur.WriteByte(c)
			hasArg = true
		}
	}
	if hasArg {
		args = append(args, cur.String())
	}
	return args
}

// powerShellSingleQuoteDecode returns the content of a PowerShell single-quoted string literal,
// which is what PowerShell hands to a native executable's command line.
func powerShellSingleQuoteDecode(t *testing.T, literal string) string {
	require.True(t, len(literal) >= 2 && literal[0] == '\'' && literal[len(literal)-1] == '\'', "not a single-quoted literal: %s", literal)
	inner := literal[1 : len(literal)-1]
	require.NotContains(t, strings.ReplaceAll(inner, `''`, ""), `'`, "unescaped single quote in %s", literal)
	return strings.ReplaceAll(inner, `''`, `'`)
}

// crtDecode reimplements the Microsoft C runtime command-line parser
// (the rules CommandLineToArgvW implements) and splits a command line into its
// arguments. It is the inverse of windowsCRTEscape and is used to verify that an
// escaped argument round-trips back to its original bytes. It implements the
// backslash/quote toggle rules; the "" -> " in-quotes rule is intentionally not
// implemented because windowsCRTEscape never emits a bare "" sequence.
func crtDecode(cmdline string) []string {
	var args []string
	var cur strings.Builder
	inQuotes := false
	hasArg := false
	for i := 0; i < len(cmdline); {
		c := cmdline[i]
		switch {
		case c == '\\':
			j := i
			for j < len(cmdline) && cmdline[j] == '\\' {
				j++
			}
			nb := j - i
			if j < len(cmdline) && cmdline[j] == '"' {
				cur.WriteString(strings.Repeat(`\`, nb/2))
				hasArg = true
				if nb%2 == 1 {
					cur.WriteByte('"')
				} else {
					inQuotes = !inQuotes
				}
				i = j + 1
			} else {
				cur.WriteString(strings.Repeat(`\`, nb))
				hasArg = true
				i = j
			}
		case c == '"':
			inQuotes = !inQuotes
			hasArg = true
			i++
		case (c == ' ' || c == '\t') && !inQuotes:
			if hasArg {
				args = append(args, cur.String())
				cur.Reset()
				hasArg = false
			}
			i++
		default:
			cur.WriteByte(c)
			hasArg = true
			i++
		}
	}
	if hasArg {
		args = append(args, cur.String())
	}
	return args
}

func TestQuotePOSIXRoundTrip(t *testing.T) {
	for _, arg := range quotingCases {
		require.Equal(t, []string{"daemon", arg, "next"}, posixDecode("daemon "+quotePOSIX(arg)+" next"),
			"argument should round-trip through a POSIX shell for %q", arg)
	}
}

func TestWindowsCRTEscapeRoundTrip(t *testing.T) {
	for _, arg := range quotingCases {
		// windowsCRTEscape emits a fully-quoted argument that PowerShell passes
		// through to the native command line verbatim (it does not re-quote an
		// argument that already contains double quotes). The C runtime must decode
		// it back to exactly the original argument.
		require.Equal(t, []string{arg}, crtDecode(windowsCRTEscape(arg)),
			"argument should round-trip through the C runtime for %q", arg)
	}
}

func TestQuotePowerShellNativeRoundTrip(t *testing.T) {
	for _, arg := range quotingCases {
		nativeCommandLine := powerShellSingleQuoteDecode(t, quotePowerShellNative(arg))
		require.Equal(t, []string{arg}, crtDecode(nativeCommandLine),
			"argument should round-trip through PowerShell + C runtime for %q", arg)
	}
}
