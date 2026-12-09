// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package eval holds eval related files
package eval

import (
	"strings"
)

// PROTOTYPE: glob automaton.
//
// A glob is split by Glob in path elements, at most one of them `**`. The glob
// matches a value when the elements before its `**` match the leading path
// segments of the value, each segment followed by a `/`, and the elements after
// it match the trailing segments, each preceded by a `/`. Without `**` the
// elements match all the segments. The two parts don't overlap: `/a/**/a/b`
// doesn't match `/a/b`.
//
// The globs of a field are merged in two automata over path segments: a forward
// one holding the elements before the `**`, or all the elements of a glob
// without it, and a backward one holding the elements after the `**` in
// reverse. Neither has a loop, `**` being where the forward part stops and the
// backward one starts, so both are trees: the globs sharing leading elements
// share states. A state goes to its next states by a literal element, the `*`
// element, or an element holding a `*` matched by PatternMatchesWithSegments
// against the segment.
//
// Matching a value walks the backward automaton from the end of the value,
// recording where the suffix of each glob starts, then the forward one from its
// start, and sets the globs that match, all of them in one pass each over the
// segments of the value.

// globAutomaton matches a value against case-sensitive globs at once
type globAutomaton struct {
	globs []automatonGlob

	// forward is walked from the start of the value, dropped from its second
	// character for the globs starting with a `*` element
	forward *globState
	dropped *globState
	// backward is walked from the end of the value
	backward *globState
	suffixes int
}

type automatonGlob struct {
	glob *Glob
	// suffix is the index of the elements after the `**` of the glob in the
	// backward automaton, -1 without them
	suffix int
}

// globState is a state of an automaton, a position in the elements of the
// globs walked to it
type globState struct {
	literals map[string]*globState
	any      *globState
	patterns []globEdge

	// ends holds the globs matching a value ending at this state, in the
	// forward automaton
	ends []int
	// rest holds the globs matching whatever follows the `/` that led to this
	// state: in the forward automaton the globs whose `**` follows this state,
	// in the backward one the suffixes ending at this state
	rest []int
}

type globEdge struct {
	element patternElement
	state   *globState
}

// globWalk is the result of matching a value against an automaton
type globWalk struct {
	matched []uint64

	// suffixStarts holds, for every suffix, the position in the value of its
	// first segment, -1 when the suffix doesn't match
	suffixStarts []int
	active, next []*globState
}

func newGlobAutomaton() *globAutomaton {
	return &globAutomaton{
		forward:  &globState{},
		backward: &globState{},
	}
}

func (s *globState) child(element patternElement) *globState {
	switch {
	case element.pattern == "*":
		if s.any == nil {
			s.any = &globState{}
		}
		return s.any
	case !strings.Contains(element.pattern, "*"):
		if s.literals == nil {
			s.literals = make(map[string]*globState)
		}
		child, ok := s.literals[element.pattern]
		if !ok {
			child = &globState{}
			s.literals[element.pattern] = child
		}
		return child
	}

	for _, edge := range s.patterns {
		if edge.element.pattern == element.pattern {
			return edge.state
		}
	}
	child := &globState{}
	s.patterns = append(s.patterns, globEdge{element: element, state: child})
	return child
}

// step appends to next the states s goes to by segment
func (s *globState) step(segment string, next []*globState) []*globState {
	if child, ok := s.literals[segment]; ok {
		next = append(next, child)
	}
	if s.any != nil {
		next = append(next, s.any)
	}
	for _, edge := range s.patterns {
		if PatternMatchesWithSegments(edge.element, segment, false) {
			next = append(next, edge.state)
		}
	}
	return next
}

// add adds a case-sensitive glob to the automaton and returns its index
func (a *globAutomaton) add(glob *Glob) int {
	id := len(a.globs)
	prefix, suffix, doubleStar := glob.elements()

	start := a.forward
	if glob.dropsFirstChar() {
		if a.dropped == nil {
			a.dropped = &globState{}
		}
		start = a.dropped
	}

	state := start
	for _, element := range prefix {
		state = state.child(element)
	}
	if doubleStar {
		state.rest = append(state.rest, id)
	} else {
		state.ends = append(state.ends, id)
	}

	index := -1
	if len(suffix) > 0 {
		index = a.suffixes
		a.suffixes++

		state := a.backward
		for i := len(suffix) - 1; i >= 0; i-- {
			state = state.child(suffix[i])
		}
		state.rest = append(state.rest, index)
	}

	a.globs = append(a.globs, automatonGlob{glob: glob, suffix: index})
	return id
}

// match sets in walk the globs matching value
func (a *globAutomaton) match(value string, walk *globWalk) {
	words := (len(a.globs) + 63) / 64
	if cap(walk.matched) < words {
		walk.matched = make([]uint64, words)
	}
	walk.matched = walk.matched[:words]
	clear(walk.matched)

	if value == "" {
		return
	}

	if cap(walk.suffixStarts) < a.suffixes {
		walk.suffixStarts = make([]int, a.suffixes)
	}
	walk.suffixStarts = walk.suffixStarts[:a.suffixes]
	for i := range walk.suffixStarts {
		walk.suffixStarts[i] = -1
	}

	if a.suffixes > 0 {
		a.walkBackward(value, walk)
	}
	a.walkForward(a.forward, value, 0, walk)
	if a.dropped != nil {
		a.walkForward(a.dropped, value[1:], 1, walk)
	}
}

// walkBackward records the start of the suffixes matching the trailing
// segments of value, the first segment, not preceded by a `/`, excluded
func (a *globAutomaton) walkBackward(value string, walk *globWalk) {
	active := append(walk.active[:0], a.backward)
	next := walk.next[:0]

	end := len(value)
	for len(active) > 0 {
		sep := strings.LastIndexByte(value[:end], '/')
		if sep < 0 {
			break
		}

		next = next[:0]
		for _, state := range active {
			next = state.step(value[sep+1:end], next)
		}
		for _, state := range next {
			for _, suffix := range state.rest {
				walk.suffixStarts[suffix] = sep + 1
			}
		}

		active, next = next, active
		end = sep
	}

	walk.active, walk.next = active, next
}

// walkForward sets the globs whose elements before the `**`, or all of them,
// match the leading segments of value, at offset in the value matched
func (a *globAutomaton) walkForward(start *globState, value string, offset int, walk *globWalk) {
	active := append(walk.active[:0], start)
	next := walk.next[:0]
	a.matchRest(start, offset, walk)

	from := 0
	for len(active) > 0 {
		sep := strings.IndexByte(value[from:], '/')
		end := from + sep
		if sep < 0 {
			end = len(value)
		}

		next = next[:0]
		for _, state := range active {
			next = state.step(value[from:end], next)
		}

		if sep < 0 {
			for _, state := range next {
				for _, id := range state.ends {
					walk.set(id)
				}
			}
			break
		}

		from = end + 1
		for _, state := range next {
			a.matchRest(state, offset+from, walk)
		}
		active, next = next, active
	}

	walk.active, walk.next = active, next
}

// matchRest sets the globs whose `**` follows state, reached at pos in the
// value, and whose suffix, if any, starts at or after pos
func (a *globAutomaton) matchRest(state *globState, pos int, walk *globWalk) {
	for _, id := range state.rest {
		suffix := a.globs[id].suffix
		if suffix < 0 || walk.suffixStarts[suffix] >= pos {
			walk.set(id)
		}
	}
}

func (w *globWalk) set(id int) {
	w.matched[id>>6] |= 1 << (id & 63)
}

func (w *globWalk) isMatched(id int) bool {
	return w.matched[id>>6]&(1<<(id&63)) != 0
}

// states returns the number of states of the automaton
func (a *globAutomaton) states() int {
	var count func(s *globState) int
	count = func(s *globState) int {
		if s == nil {
			return 0
		}
		n := 1 + count(s.any)
		for _, child := range s.literals {
			n += count(child)
		}
		for _, edge := range s.patterns {
			n += count(edge.state)
		}
		return n
	}
	return count(a.forward) + count(a.dropped) + count(a.backward)
}
