// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package eval

import (
	"math/rand"
	"regexp"
	"strings"
	"testing"
)

// globRegexp returns the regexp of the values a glob matches:
//   - an element matches one path segment, a `*` in it any characters but `/`
//   - a `**` element alone matches any value
//   - a leading `**` matches anything before the `/` that follows it, a trailing
//     one anything after the `/` before it, and one in the middle zero or more
//     segments between the `/` before it and the elements after it
//   - a glob starting with a `*` element is matched against the value without
//     its leading `/`
func globRegexp(t *testing.T, pattern string) *regexp.Regexp {
	t.Helper()

	elements := strings.Split(pattern, "/")
	var b strings.Builder
	b.WriteString("^")
	for i, el := range elements {
		if el == "**" {
			switch {
			case len(elements) == 1:
				b.WriteString(".+")
			case i == 0, i == len(elements)-1:
				b.WriteString(".*")
			default:
				// the `/` after the `**` is part of the segments it matches
				b.WriteString("(?:.*/)?")
				continue
			}
		} else {
			el = strings.ReplaceAll(el, "**", "*")
			pieces := strings.Split(el, "*")
			for j, piece := range pieces {
				if j > 0 {
					b.WriteString("[^/]*")
				}
				b.WriteString(regexp.QuoteMeta(piece))
			}
		}
		if i < len(elements)-1 {
			b.WriteString("/")
		}
	}
	b.WriteString("$")

	re, err := regexp.Compile(b.String())
	if err != nil {
		t.Fatalf("%s: %v", pattern, err)
	}
	return re
}

func globReference(t *testing.T, pattern string) func(string) bool {
	re := globRegexp(t, pattern)
	relative := strings.HasPrefix(pattern, "*/") || pattern == "*"
	return func(value string) bool {
		if value == "" {
			return false
		}
		if relative {
			value = strings.TrimPrefix(value, "/")
		}
		return re.MatchString(value)
	}
}

func newTestAutomaton(t *testing.T, patterns []string) *globAutomaton {
	t.Helper()

	a := newGlobAutomaton()
	for i, pattern := range patterns {
		glob, err := NewGlob(pattern, false, false)
		if err != nil {
			t.Fatalf("%s: %v", pattern, err)
		}
		if id := a.add(glob); id != i {
			t.Fatalf("%s: index %d, expected %d", pattern, id, i)
		}
	}
	return a
}

func TestGlobAutomaton(t *testing.T) {
	tests := []struct {
		glob     string
		value    string
		expected bool
	}{
		{"/etc/*", "/etc/passwd", true},
		{"/etc/*", "/etc/", true},
		{"/etc/*", "/etc", false},
		{"/etc/*", "/etc/ssh/sshd_config", false},
		{"/etc/*.conf", "/etc/a.conf", true},
		{"/etc/*.conf", "/etc/a.confx", false},
		{"/etc/**", "/etc/ssh/sshd_config", true},
		{"/etc/**", "/etc/", true},
		{"/etc/**", "/etc", false},
		{"/etc/**", "/etcx/a", false},
		{"**/passwd", "/etc/passwd", true},
		{"**/passwd", "/passwd", true},
		{"**/passwd", "passwd", false},
		{"/a/**/b", "/a/b", true},
		{"/a/**/b", "/a/x/y/b", true},
		{"/a/**/b", "/a//b", true},
		{"/a/**/b", "/a/b/c", false},
		{"*/foo", "/a/foo", true},
		{"*/foo", "a/foo", true},
		{"*/foo", "/foo", false},
		{"*", "/a", true},
		{"*", "/a/b", false},
		{"**", "/", true},
		{"**", "", false},
		// Glob.Matches wrongly matches these: the elements before and after
		// `**` share `a`
		{"/a/**/a/b", "/a/b", false},
		{"/a/**/*/b", "/a/b", false},
		{"/a/b/**/b/c", "/a/b/c", false},
		// Glob.Matches wrongly matches these: the `*` element matches the
		// empty last segment and the elements after it are ignored
		{"/etc/*/x", "/etc/", false},
		{"/*/x", "/", false},
	}

	patterns := make([]string, 0, len(tests))
	ids := make(map[string]int)
	for _, test := range tests {
		if _, ok := ids[test.glob]; !ok {
			ids[test.glob] = len(patterns)
			patterns = append(patterns, test.glob)
		}
	}
	a := newTestAutomaton(t, patterns)

	var walk globWalk
	for _, test := range tests {
		a.match(test.value, &walk)
		if got := walk.isMatched(ids[test.glob]); got != test.expected {
			t.Errorf("%q against %q: %v, expected %v", test.glob, test.value, got, test.expected)
		}
		if got := globReference(t, test.glob)(test.value); got != test.expected {
			t.Errorf("reference of %q against %q: %v, expected %v", test.glob, test.value, got, test.expected)
		}
	}
}

// TestGlobAutomatonReference checks the automaton of random globs, sharing
// their states, against the reference of every glob for random values
func TestGlobAutomatonReference(t *testing.T) {
	rng := rand.New(rand.NewSource(1))

	elements := []string{"", "a", "b", "ab", "*", "a*", "*b", "*a*", "a*b", "a**"}
	segments := []string{"", "a", "b", "ab", "ba", "abb", "aab"}

	randomGlob := func() string {
		n := 1 + rng.Intn(4)
		els := make([]string, n)
		for i := range els {
			els[i] = elements[rng.Intn(len(elements))]
		}
		if rng.Intn(2) == 0 {
			i := rng.Intn(n + 1)
			els = append(els[:i], append([]string{"**"}, els[i:]...)...)
		}
		return strings.Join(els, "/")
	}
	randomValue := func() string {
		n := rng.Intn(6)
		segs := make([]string, n)
		for i := range segs {
			segs[i] = segments[rng.Intn(len(segments))]
		}
		value := strings.Join(segs, "/")
		if rng.Intn(3) != 0 {
			value = "/" + value
		}
		return value
	}

	var patterns []string
	seen := make(map[string]bool)
	for len(patterns) < 500 {
		pattern := randomGlob()
		if !seen[pattern] {
			seen[pattern] = true
			patterns = append(patterns, pattern)
		}
	}
	a := newTestAutomaton(t, patterns)

	references := make([]func(string) bool, len(patterns))
	for i, pattern := range patterns {
		references[i] = globReference(t, pattern)
	}

	var walk globWalk
	matches, failures := 0, 0
	for range 5000 {
		value := randomValue()
		a.match(value, &walk)
		for i, pattern := range patterns {
			expected := references[i](value)
			if expected {
				matches++
			}
			if walk.isMatched(i) != expected {
				failures++
				if failures <= 20 {
					t.Errorf("%q against %q: %v, expected %v", pattern, value, !expected, expected)
				}
			}
		}
	}
	if failures > 0 {
		t.Errorf("%d failures", failures)
	}

	// the values are short enough for the globs to match some of them
	if matches < 10000 {
		t.Errorf("only %d matches, the test doesn't exercise the matching globs", matches)
	}
}

// TestGlobAutomatonAgreesWithGlob checks that the automaton and Glob.Matches
// agree on the globs without `**`, but for the `*` element matching the empty
// last segment that Glob.Matches gets wrong
func TestGlobAutomatonAgreesWithGlob(t *testing.T) {
	patterns := []string{"/etc/*", "/etc/*.conf", "/*/bin/*", "*/foo", "*", "/a*/b*", "/etc/ssh/*"}
	values := []string{"/etc/passwd", "/etc/", "/etc", "/usr/bin/ls", "/usr/bin/", "/a/foo", "a/foo", "/foo", "x", "/ab/bc", "/etc/ssh/sshd_config"}
	a := newTestAutomaton(t, patterns)

	var walk globWalk
	for _, value := range values {
		a.match(value, &walk)
		for i, pattern := range patterns {
			glob, _ := NewGlob(pattern, false, false)
			if expected := glob.Matches(value); walk.isMatched(i) != expected {
				t.Errorf("%q against %q: %v, Glob.Matches %v", pattern, value, !expected, expected)
			}
		}
	}
}
