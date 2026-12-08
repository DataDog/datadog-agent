// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package daemon

import "strings"

// The JSON payloads sent to the daemon contain characters that are significant to the remote
// shell: double quotes (both bare, from json.Marshal's structure, and backslash-escaped, from
// quoted string values such as a jq transform), spaces, and jq variables like $new_env.

// quotePOSIX quotes arg for a POSIX shell. Everything inside single quotes is literal, so the
// argument reaches the daemon unchanged; an embedded single quote
// closes the quoting, is emitted backslash-escaped, then reopens it.
func quotePOSIX(arg string) string {
	return `'` + strings.ReplaceAll(arg, `'`, `'\''`) + `'`
}

// quotePowerShellNative quotes arg for a native executable started from PowerShell. The command
// passes through two parsers: PowerShell, then the Microsoft C runtime that installer.exe uses to
// split its command line. windowsCRTEscape produces a fully-quoted argument for the C runtime,
// which is then wrapped in a PowerShell single-quoted string so PowerShell performs no
// interpolation (leaving jq's $variables intact) and passes the C-runtime-quoted content through
// verbatim. An embedded single quote in a PowerShell literal is escaped by doubling it.
func quotePowerShellNative(arg string) string {
	return quotePowerShellLiteral(windowsCRTEscape(arg))
}

// quotePowerShellLiteral returns s as a PowerShell single-quoted string, which PowerShell never
// interpolates. An embedded single quote is escaped by doubling it.
func quotePowerShellLiteral(s string) string {
	return `'` + strings.ReplaceAll(s, `'`, `''`) + `'`
}

// windowsCRTEscape escapes a string into a fully-quoted argument for the
// Microsoft C runtime command-line parser (the rules CommandLineToArgvW
// implements), so it can be embedded in a command line handed to a native
// executable and decoded back to its original bytes. This mirrors Go's
// syscall.EscapeArg (which is only built on Windows, hence the reimplementation
// here): the argument is wrapped in double quotes, each inner double quote is
// escaped as \", and runs of backslashes that precede a quote — or the closing
// quote — are doubled. Backslashes elsewhere (e.g. json.Marshal's \n or \uXXXX
// escapes) are passed through as-is.
//
// We always add the surrounding quotes ourselves rather than letting PowerShell
// add them: PowerShell does not quote an argument that already contains double
// quotes (which our JSON payloads always do), so any spaces in the payload would
// otherwise split it into multiple arguments. PowerShell passes our quoted form
// through verbatim, and the C runtime then decodes it into a single argument.
func windowsCRTEscape(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	backslashes := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			backslashes++
		case '"':
			// Double the preceding backslashes, then add one more to escape the quote.
			b.WriteString(strings.Repeat(`\`, backslashes*2+1))
			b.WriteByte('"')
			backslashes = 0
		default:
			b.WriteString(strings.Repeat(`\`, backslashes))
			b.WriteByte(s[i])
			backslashes = 0
		}
	}
	// Double trailing backslashes so they don't escape the closing quote.
	b.WriteString(strings.Repeat(`\`, backslashes*2))
	b.WriteByte('"')
	return b.String()
}
