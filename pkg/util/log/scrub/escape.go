// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package scrub

import (
	"fmt"
	"unicode"
	"unicode/utf8"
)

// EscapeControlChars rewrites control characters other than tab, newline and a carriage return
// that ends a line, and bidirectional formatting characters, as \uXXXX, so displaying the text can
// neither drive a terminal nor reorder it. \uXXXX is a valid JSON escape, so escaped JSON stays
// parseable. Bytes that are not valid UTF-8 are left unchanged: text in a legacy code page such as
// Windows-1252 uses 0x80-0x9f for printable characters.
func EscapeControlChars(s string) string {
	if isPlainASCII(s) {
		return s
	}
	var buf []byte
	last := 0
	for i, r := range s {
		if r < utf8.RuneSelf {
			if (r >= 0x20 && r != 0x7f) || isLineSpace(s, i) {
				continue
			}
		} else if !unicode.IsControl(r) && !unicode.Is(unicode.Bidi_Control, r) {
			continue
		}
		buf = append(buf, s[last:i]...)
		buf = fmt.Appendf(buf, `\u%04x`, r)
		last = i + utf8.RuneLen(r)
	}
	if buf == nil {
		return s
	}
	return string(append(buf, s[last:]...))
}

// isPlainASCII reports whether s holds only printable ASCII, tabs and line endings.
func isPlainASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if c := s[i]; (c < 0x20 || c >= 0x7f) && !isLineSpace(s, i) {
			return false
		}
	}
	return true
}

// isLineSpace reports whether s[i] is a tab, a newline, or a carriage return followed by a newline.
func isLineSpace(s string, i int) bool {
	c := s[i]
	return c == '\t' || c == '\n' || (c == '\r' && i+1 < len(s) && s[i+1] == '\n')
}
