// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package scrub

import "unicode/utf8"

// EscapeControlChars rewrites C0 controls other than tab and newline, DEL, C1 controls and
// bidirectional formatting characters as \uXXXX, so displaying the text can neither drive a
// terminal nor reorder it. \uXXXX is a valid JSON escape, so escaped JSON stays parseable.
// Bytes that are not valid UTF-8 are left unchanged: text in a legacy code page such as
// Windows-1252 uses 0x80-0x9f for printable characters.
func EscapeControlChars(s string) string {
	start := plainASCIIPrefix(s)
	if start == len(s) {
		return s
	}
	return escapeControlChars(s, start)
}

// plainASCIIPrefix returns the length of the prefix of s holding only printable ASCII, tab and newline.
func plainASCIIPrefix(s string) int {
	for i := 0; i < len(s); i++ {
		if c := s[i]; (c < 0x20 && c != '\t' && c != '\n') || c >= 0x7f {
			return i
		}
	}
	return len(s)
}

// escapeControlChars escapes s from byte offset start, which must begin a character.
func escapeControlChars(s string, start int) string {
	const hex = "0123456789abcdef"
	var buf []byte
	last := 0
	for i := start; i < len(s); {
		r, size := rune(s[i]), 1
		if r >= utf8.RuneSelf {
			r, size = utf8.DecodeRuneInString(s[i:])
		}
		switch {
		case r < 0x20 && r != '\t' && r != '\n', r >= 0x7f && r <= 0x9f,
			r == 0x061c, r == 0x200e, r == 0x200f, r >= 0x202a && r <= 0x202e, r >= 0x2066 && r <= 0x2069:
			if buf == nil {
				buf = make([]byte, 0, len(s)+16)
			}
			buf = append(buf, s[last:i]...)
			buf = append(buf, '\\', 'u', hex[r>>12&0xf], hex[r>>8&0xf], hex[r>>4&0xf], hex[r&0xf])
			last = i + size
		}
		i += size
	}
	if buf == nil {
		return s
	}
	return string(append(buf, s[last:]...))
}
