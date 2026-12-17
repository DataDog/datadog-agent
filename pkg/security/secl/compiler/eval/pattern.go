// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package eval holds eval related files
package eval

import (
	"strings"

	"github.com/charlievieth/strcase"
)

func nextSegment(str string) (bool, string, int) {
	var inSegment bool
	var start, end int

	var star bool
	if str[0] == '*' {
		star = true
	}

	for i, c := range []byte(str) {
		if c != '*' {
			if !inSegment {
				start = i
				inSegment = true
			}
			end = i
		} else if inSegment {
			break
		}
	}

	if star && start == 0 {
		return star, "", 1
	}

	end++

	return star, str[start:end], end
}

func hasSuffix(s, suffix string, caseInsensitive bool) bool {
	if caseInsensitive {
		return strcase.HasSuffix(s, suffix)
	}
	return strings.HasSuffix(s, suffix)
}

func cut(s, sep string, caseInsensitive bool) (string, bool) {
	if caseInsensitive {
		_, after, found := strcase.Cut(s, sep)
		return after, found
	}
	_, after, found := strings.Cut(s, sep)
	return after, found
}

func cutPrefix(s, prefix string, caseInsensitive bool) (string, bool) {
	if caseInsensitive {
		// strcase.CutPrefix (v0.0.6) reports a match when s is shorter than
		// prefix and is itself a prefix of it, e.g. CutPrefix("ab", "abcd")
		// returns ("", true). Check the full prefix with HasPrefix first.
		if !strcase.HasPrefix(s, prefix) {
			return s, false
		}
		return strcase.CutPrefix(s, prefix)
	}
	return strings.CutPrefix(s, prefix)
}

// PatternMatches matches a pattern against a string
func PatternMatches(pattern string, str string, caseInsensitive bool) bool {
	patternElem := newPatternElement(pattern)
	return PatternMatchesWithSegments(patternElem, str, caseInsensitive)
}

// PatternMatchesWithSegments matches a pattern against a string
func PatternMatchesWithSegments(patternElem patternElement, str string, caseInsensitive bool) bool {
	if patternElem.pattern == "*" {
		return true
	}

	if len(patternElem.pattern) == 0 {
		return len(str) == 0
	}

	for i, seg := range patternElem.segments {
		isLast := i == len(patternElem.segments)-1
		if seg.star {
			// there is no pattern to match after the last star
			if len(seg.segment) == 0 {
				return true
			}
			if isLast {
				return hasSuffix(str, seg.segment, caseInsensitive)
			}
			after, found := cut(str, seg.segment, caseInsensitive)
			if !found {
				return false
			}
			str = after
		} else {
			after, found := cutPrefix(str, seg.segment, caseInsensitive)
			if !found {
				return false
			}
			str = after
		}
	}

	// return false if there is still some str to match
	return len(str) == 0
}

type patternElement struct {
	pattern  string
	segments []patternSegment
}

type patternSegment struct {
	star    bool
	segment string
}

func newPatternElement(element string) patternElement {
	el := patternElement{
		pattern: element,
	}

	for len(element) > 0 {
		star, segment, nextIndex := nextSegment(element)
		element = element[nextIndex:]
		el.segments = append(el.segments, patternSegment{star, segment})
	}

	return el
}
