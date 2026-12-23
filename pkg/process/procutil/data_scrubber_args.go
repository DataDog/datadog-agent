// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package procutil

import (
	"bytes"
	"cmp"
	"regexp"
	"runtime"
	"slices"
	"strings"
)

const (
	// exactArguments is true where a command line holds the arguments the
	// process received, as /proc/PID/cmdline does on Linux.
	exactArguments = runtime.GOOS == "linux"

	redactedValue = "********"

	// blanks separate the words of one argument.
	blanks = " \t\r\n"

	// argumentDelimiters separate a key from its value inside one argument.
	argumentDelimiters = "=:" + blanks

	// maxFlagLen bounds the words flagValue tests with isSecretKey.
	maxFlagLen = 256

	// quotes holds the bytes flagValue trims from the ends of a flag: the
	// quotes, and the backslash and PowerShell backtick that escape them.
	quotes = "\"'\\`"
)

// span is a run of bytes [start, end) of a text that the scrubber hides.
// An empty span still prints as redactedValue.
type span struct{ start, end int }

// scrubArgs returns a copy of cmdline with each secret's value hidden, and
// whether it found any. It reports one wherever ScrubCommand reports a match,
// even when the copy reads as cmdline does, and hides at least the bytes that
// ScrubCommand hides in the command line joined with spaces.
func (ds *DataScrubber) scrubArgs(cmdline []string) ([]string, bool) {
	prefix := make([]string, len(cmdline)) // a secret's key and delimiter, before its value
	takes := make([]string, len(cmdline))  // the key whose value is the next argument
	script := make([]bool, len(cmdline))
	for i, arg := range cmdline {
		first, last, several := ends(arg)
		// After a flag such as -c, other than the program name or a flag that
		// names a secret, an argument of several words that starts with a
		// word other than a flag is a script, which the patterns scrub.
		script[i] = i > 1 && isCFlag(cmdline[i-1]) && !ds.namesSecret(cmdline[i-1]) && several && !isFlag(first)
		if i > 0 && !script[i] {
			start := len(arg) - len(strings.TrimLeft(arg, blanks))
			key, end := arg[start:], 0
			if j := strings.IndexAny(key, argumentDelimiters); j >= 0 {
				// A key and blanks, as in "--password ", take the next argument.
				if key[j] == '=' || key[j] == ':' || strings.Trim(key[j+1:], blanks) != "" {
					end = start + j + 1
				}
				key = key[:j]
			}
			if ds.namesSecret(key) {
				if end > 0 {
					prefix[i] = arg[:end]
				} else {
					takes[i] = key
				}
			}
		}
		// A key that ends an argument takes the next argument, but only as a
		// flag when it lies in the value after prefix[i], in one that wordSpans
		// replaces in text, or in an argument that an earlier one redacts.
		if several && ds.isSecretKey(last) {
			text, _ := ds.wordSpans(arg, script[i])
			_, end, _ := ends(text)
			hidden := prefix[i] != "" || !ds.isSecretKey(end)
			if !hidden || isFlag(last) {
				takes[i] = last
			}
		}
	}
	spans, found := ds.joinedSpans(cmdline)
	redacted := make([]bool, len(cmdline))
	redact := func(k, from int) {
		spans[k] = append(spans[k], span{from, len(cmdline[k])})
		redacted[k] = true
	}
	// redactQuoted redacts the arguments from next through the first that
	// holds the quote v opens and leaves open, if one does.
	redactQuoted := func(v string, next int) {
		if end := quoteEnd(cmdline, v, next); end >= 0 {
			for k := next; k <= end; k++ {
				redact(k, 0)
			}
		}
	}
	for i := range cmdline {
		switch {
		case redacted[i]:
			// In a redacted argument, only a key written as a flag takes the
			// next one, so in --password --api_key KEY, KEY goes too.
			if !isFlag(takes[i]) {
				continue
			}
		case prefix[i] != "":
			redact(i, len(prefix[i]))
			redactQuoted(cmdline[i][len(prefix[i]):], i+1)
		}
		if takes[i] == "" {
			continue
		}
		if j := i + 1; j < len(cmdline) {
			redact(j, 0)
			// A taken argument is all value, so a quote at its start opens
			// the value, as does a quote after its own key.
			redactQuoted(cmdline[j], j+1)
			if prefix[j] != "" {
				redactQuoted(cmdline[j][len(prefix[j]):], j+1)
			}
		}
	}
	args := make([]string, len(cmdline))
	for i, arg := range cmdline {
		if !redacted[i] {
			_, own := ds.wordSpans(arg, script[i])
			spans[i] = append(spans[i], own...)
		}
		args[i] = hide(arg, spans[i])
		found = found || len(spans[i]) > 0
	}
	return args, found
}

// joinedSpans returns, for each argument of cmdline, the bytes of it that
// ScrubCommand hides in the command line joined with spaces, and whether a
// pattern matched there.
func (ds *DataScrubber) joinedSpans(cmdline []string) ([][]span, bool) {
	_, spans := ds.valueSpans(strings.Join(cmdline, " "), false)
	starts := make([]int, len(cmdline)+1) // the offset of each argument in the joined line
	for i, arg := range cmdline {
		starts[i+1] = starts[i] + len(arg) + 1
	}
	hidden := make([][]span, len(cmdline))
	for _, s := range spans {
		i, _ := slices.BinarySearch(starts, s.start+1)
		for i--; starts[i] < s.end; i++ {
			if lo, hi := max(s.start, starts[i]), min(s.end, starts[i]+len(cmdline[i])); lo < hi {
				hidden[i] = append(hidden[i], span{lo - starts[i], hi - starts[i]})
			}
		}
	}
	return hidden, len(spans) > 0
}

// hide returns arg with each run of bytes that spans cover as redactedValue.
func hide(arg string, spans []span) string {
	if len(spans) == 0 {
		return arg
	}
	slices.SortFunc(spans, func(a, b span) int { return cmp.Compare(a.start, b.start) })
	var b strings.Builder
	end := 0
	for k := 0; k < len(spans); {
		run := spans[k]
		for k++; k < len(spans) && spans[k].start <= run.end; k++ {
			run.end = max(run.end, spans[k].end)
		}
		b.WriteString(arg[end:run.start])
		b.WriteString(redactedValue)
		end = run.end
	}
	b.WriteString(arg[end:])
	return b.String()
}

// ends returns the first and the last word of arg, and whether it holds
// several words.
func ends(arg string) (first, last string, several bool) {
	arg = strings.Trim(arg, blanks)
	i := strings.IndexAny(arg, blanks)
	if i < 0 {
		return arg, arg, false
	}
	return arg[:i], arg[strings.LastIndexAny(arg, blanks)+1:], true
}

// isFlag reports whether word starts with a dash, after any leading quotes.
func isFlag(word string) bool {
	return strings.HasPrefix(strings.TrimLeft(word, "'\""), "-")
}

// isCFlag reports whether arg is a dash and letters that include c, as the
// shell flags -c, -ec and -lc are.
func isCFlag(arg string) bool {
	if !strings.HasPrefix(arg, "-") || !strings.ContainsRune(arg, 'c') {
		return false
	}
	for _, r := range arg[1:] {
		if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') {
			return false
		}
	}
	return true
}

// quoteEnd returns the index of the first argument of cmdline from next on
// that holds the quote v opens and leaves open, or -1.
func quoteEnd(cmdline []string, v string, next int) int {
	v = strings.TrimLeft(v, blanks)
	if v == "" || (v[0] != '"' && v[0] != '\'') || strings.IndexByte(v[1:], v[0]) >= 0 {
		return -1
	}
	for end := next; end < len(cmdline); end++ {
		if strings.IndexByte(cmdline[end], v[0]) >= 0 {
			return end
		}
	}
	return -1
}

// namesSecret reports whether a pattern, past its fast check, reads key as
// the key of a value. The patterns need a space, or a space and dashes,
// before the key.
func (ds *DataScrubber) namesSecret(key string) bool {
	probe := " " + key + "=x"
	lower := strings.ToLower(probe)
	for _, pattern := range ds.SensitivePatterns {
		if strings.Contains(lower, pattern.FastCheck) && pattern.Re.MatchString(probe) {
			return true
		}
	}
	return false
}

// isSecretKey reports whether all of word is a key that names a secret.
func (ds *DataScrubber) isSecretKey(word string) bool {
	return !strings.ContainsAny(word, "=:") && ds.namesSecret(word)
}

// wordSpans returns the text and the spans valueSpans returns for arg with
// blanksAsSpaces. In a script, the patterns read the first word as a key too.
func (ds *DataScrubber) wordSpans(arg string, script bool) (string, []span) {
	if !script {
		return ds.valueSpans(arg, true)
	}
	text, spans := ds.valueSpans(" "+arg, true)
	for k := range spans {
		spans[k] = span{spans[k].start - 1, spans[k].end - 1}
	}
	return text[1:], spans
}

// valueSpans runs the patterns over text one at a time, each reading text with
// the values found before it replaced by '*'. It returns text with every value
// so replaced, and the spans of text the values held. The spans also hold what
// flagValue finds after a value, which stays in the text except where a pattern
// finds a value. With blanksAsSpaces, the patterns read every blank as a space.
func (ds *DataScrubber) valueSpans(text string, blanksAsSpaces bool) (string, []span) {
	lower := strings.ToLower(text) // the fast checks read the original text
	var cur, match []byte
	var spans []span
	for _, pattern := range ds.SensitivePatterns {
		if !strings.Contains(lower, pattern.FastCheck) {
			continue
		}
		if cur == nil {
			cur = []byte(text)
			match = cur
			if blanksAsSpaces {
				match = []byte(text)
				for k, c := range match {
					if strings.IndexByte(blanks, c) >= 0 {
						match[k] = ' '
					}
				}
			}
		}
		value := 2 * pattern.Re.SubexpIndex("value")
		// One match at a time, as FindAll would find them: no pattern
		// matches the empty string.
		for pos := 0; ; {
			m := pattern.Re.FindSubmatchIndex(match[pos:])
			if m == nil {
				break
			}
			s := span{pos + m[value], pos + m[value+1]}
			spans = append(spans, s)
			if v, ok := ds.flagValue(match, s); ok {
				spans = append(spans, v)
			}
			for k := s.start; k < s.end; k++ {
				cur[k], match[k] = '*', '*'
			}
			pos += m[1]
		}
	}
	if cur == nil {
		return text, nil
	}
	return string(cur), spans
}

// flagValuePattern reads the value after a flag: past any bytes up to
// whitespace, = or :, then past that delimiter. Windows splits arguments at
// tabs too.
var flagValuePattern = regexp.MustCompile(`^[^\s=:]*(?:\s+|=|:)` + valuePattern)

// flagValue returns the span of the value after v, a value in text, when v
// follows a space and is a flag that names a secret, bare or in quotes, of at
// most maxFlagLen bytes with its quotes.
func (ds *DataScrubber) flagValue(text []byte, v span) (span, bool) {
	word := text[v.start:v.end]
	flag := bytes.TrimLeft(word, quotes)
	if text[v.start-1] != ' ' || len(flag) == 0 || (flag[0] != '-' && flag[0] != '/') {
		return span{}, false
	}
	if len(word) > maxFlagLen || bytes.ContainsAny(word, blanks) || !ds.isSecretKey(string(bytes.Trim(word, quotes))) {
		return span{}, false
	}
	m := flagValuePattern.FindSubmatchIndex(text[v.end:])
	if m == nil {
		return span{}, false
	}
	value := 2 * flagValuePattern.SubexpIndex("value")
	return span{v.end + m[value], v.end + m[value+1]}, true
}
