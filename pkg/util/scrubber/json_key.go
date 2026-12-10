// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package scrubber

import (
	"bytes"
	"unicode/utf8"
)

// jsonKeyNames tells which keys a JSON key replacer masks, like the key pattern of the YAML replacer it comes from.
// One kind is set.
type jsonKeyNames struct {
	// among holds whole keys, which may hold any character
	among []string
	// containing, endingWith, prefix and suffix apply to a key without quote or backslash
	containing []string
	endingWith []string
	prefix     string
	suffix     string
}

func jsonKeysAmong(keys ...string) jsonKeyNames { return jsonKeyNames{among: keys} }

func jsonKeysContaining(words ...string) jsonKeyNames { return jsonKeyNames{containing: words} }

func jsonKeysEndingWith(endings ...string) jsonKeyNames { return jsonKeyNames{endingWith: endings} }

func jsonKeysWithPrefixAndSuffix(prefix, suffix string) jsonKeyNames {
	return jsonKeyNames{prefix: prefix, suffix: suffix}
}

// holds tells if key, which has no quote or backslash, is one of the keys of a kind other than among
func (k jsonKeyNames) holds(key []byte) bool {
	for _, word := range k.containing {
		if bytes.Contains(key, []byte(word)) {
			return true
		}
	}
	for _, ending := range k.endingWith {
		if bytes.HasSuffix(key, []byte(ending)) {
			return true
		}
	}
	return (k.prefix != "" || k.suffix != "") && len(key) >= len(k.prefix)+len(k.suffix) &&
		bytes.HasPrefix(key, []byte(k.prefix)) && bytes.HasSuffix(key, []byte(k.suffix))
}

// jsonKeyMatcher finds the keys of a jsonKeyNames written in JSON text, `"key": value`, or in JSON escaped inside a
// JSON string, `\"key\": value`, with their value: a string, raw or escaped, a number or a boolean. It matches what
// the regexps it replaces matched, in the same places.
type jsonKeyMatcher struct {
	keys jsonKeyNames
}

// ReplaceAllFunc works like regexp.Regexp.ReplaceAllFunc, but returns src itself when nothing matches
func (m *jsonKeyMatcher) ReplaceAllFunc(src []byte, repl func([]byte) []byte) []byte {
	var out []byte
	matched, copied := false, 0
	for from := 0; ; {
		start, end := m.find(src, from)
		if start < 0 {
			break
		}
		out = append(out, src[copied:start]...)
		out = append(out, repl(src[start:end])...)
		matched, copied, from = true, end, end
	}
	if !matched {
		return src
	}
	return append(out, src[copied:]...)
}

// find returns the leftmost match at or after from, or -1, -1
func (m *jsonKeyMatcher) find(src []byte, from int) (start, end int) {
	for quote := from; ; quote++ {
		next := bytes.IndexByte(src[quote:], '"')
		if next < 0 {
			return -1, -1
		}
		quote += next
		// an escaped key starts one byte before a raw one would
		if quote > from && src[quote-1] == '\\' {
			if end := m.matchAt(src, quote-1); end >= 0 {
				return quote - 1, end
			}
		}
		if end := m.matchAt(src, quote); end >= 0 {
			return quote, end
		}
	}
}

// matchAt returns the end of the match that starts at the quote, or `\"`, at start, or -1
func (m *jsonKeyMatcher) matchAt(src []byte, start int) int {
	keyStart, closing := start+1, []byte(`"`)
	if src[start] == '\\' {
		keyStart, closing = start+2, []byte(`\"`)
	}
	// a key of among may be a prefix of another, so each is tried, in order
	for _, key := range m.keys.among {
		keyEnd := runePrefixEnd(src, keyStart, key)
		if keyEnd >= 0 && bytes.HasPrefix(src[keyEnd:], closing) {
			if end := valueEnd(src, keyEnd+len(closing)); end >= 0 {
				return end
			}
		}
	}
	if len(m.keys.among) > 0 {
		return -1
	}
	keyLength := bytes.IndexAny(src[keyStart:], `"\`)
	if keyLength < 0 {
		return -1
	}
	keyEnd := keyStart + keyLength
	if !bytes.HasPrefix(src[keyEnd:], closing) || !m.keys.holds(src[keyStart:keyEnd]) {
		return -1
	}
	return valueEnd(src, keyEnd+len(closing))
}

// runePrefixEnd returns where src holds key at at ends, or -1. Like regexp, it compares runes, and a byte that is
// not valid UTF-8 reads as U+FFFD.
func runePrefixEnd(src []byte, at int, key string) int {
	for _, r := range key {
		if at >= len(src) {
			return -1
		}
		got, width := utf8.DecodeRune(src[at:])
		if got != r {
			return -1
		}
		at += width
	}
	return at
}

// valueEnd returns the end of the colon and value after a key, with maybe spaces around the colon, or -1
func valueEnd(src []byte, pos int) int {
	pos = skipJSONSpaces(src, pos)
	if pos >= len(src) || src[pos] != ':' {
		return -1
	}
	pos = skipJSONSpaces(src, pos+1)
	if pos >= len(src) {
		return -1
	}
	switch c := src[pos]; {
	case c == '"':
		return jsonStringEnd(src, pos+1)
	case c == '\\':
		if pos+1 < len(src) && src[pos+1] == '"' {
			return jsonEscapedStringEnd(src, pos+2)
		}
		return -1
	case c == '-' || isDigit(c):
		return jsonNumberEnd(src, pos)
	case bytes.HasPrefix(src[pos:], []byte("true")):
		return pos + len("true")
	case bytes.HasPrefix(src[pos:], []byte("false")):
		return pos + len("false")
	}
	return -1
}

// skipJSONSpaces skips the spaces of regexp's \s
func skipJSONSpaces(src []byte, pos int) int {
	for pos < len(src) {
		switch src[pos] {
		case ' ', '\t', '\n', '\f', '\r':
			pos++
		default:
			return pos
		}
	}
	return pos
}

func isDigit(c byte) bool {
	return '0' <= c && c <= '9'
}

// jsonStringEnd returns the end of a JSON string whose opening quote is before pos, or -1. A backslash escapes the
// next character, except a newline.
func jsonStringEnd(src []byte, pos int) int {
	for pos < len(src) {
		switch src[pos] {
		case '"':
			return pos + 1
		case '\\':
			if pos+1 >= len(src) || src[pos+1] == '\n' {
				return -1
			}
			pos += 2
		default:
			pos++
		}
	}
	return -1
}

// jsonEscapedStringEnd returns the end of a JSON string escaped inside a JSON string, whose opening `\"` is before
// pos, or -1. Inside it, `\\\"` is a quote, `\\\\` a backslash and `\\n` another escape of the inner JSON, while `\n`
// or `&` is an escape added by the outer JSON; `\"` closes it.
func jsonEscapedStringEnd(src []byte, pos int) int {
	for pos < len(src) {
		switch src[pos] {
		case '"':
			return -1
		case '\\':
		default:
			pos++
			continue
		}
		if pos+1 >= len(src) {
			return -1
		}
		switch src[pos+1] {
		case '"':
			return pos + 2
		case '\\':
			if pos+2 >= len(src) {
				return -1
			}
			switch src[pos+2] {
			case '\\':
				if pos+3 >= len(src) || (src[pos+3] != '\\' && src[pos+3] != '"') {
					return -1
				}
				pos += 4
			case '"':
				return -1
			default:
				pos += 3
			}
		default:
			pos += 2
		}
	}
	return -1
}

// jsonNumberEnd returns the end of the number at pos, `-?\d+(\.\d+)?([eE][+-]?\d+)?`, or -1
func jsonNumberEnd(src []byte, pos int) int {
	if src[pos] == '-' {
		pos++
	}
	digits := pos
	pos = skipDigits(src, pos)
	if pos == digits {
		return -1
	}
	if pos+1 < len(src) && src[pos] == '.' && isDigit(src[pos+1]) {
		pos = skipDigits(src, pos+1)
	}
	if pos < len(src) && (src[pos] == 'e' || src[pos] == 'E') {
		exponent := pos + 1
		if exponent < len(src) && (src[exponent] == '+' || src[exponent] == '-') {
			exponent++
		}
		if exponent < len(src) && isDigit(src[exponent]) {
			pos = skipDigits(src, exponent)
		}
	}
	return pos
}

func skipDigits(src []byte, pos int) int {
	for pos < len(src) && isDigit(src[pos]) {
		pos++
	}
	return pos
}
