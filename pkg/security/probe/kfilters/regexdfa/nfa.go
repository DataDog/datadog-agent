// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package regexdfa

import (
	"math/bits"
	"regexp/syntax"
	"slices"
)

// endMarker is the byte the matcher feeds after the last byte of a name. Filenames can't contain
// NUL, so it never collides with a real byte, and the kernel buffer is already NUL terminated.
const endMarker = 0

// byteSet is a set of bytes, stored as a 256-bit bitmap.
type byteSet [4]uint64

func (s *byteSet) add(b byte) {
	s[b>>6] |= 1 << (b & 63)
}

func (s *byteSet) addRange(lo, hi byte) {
	for b := int(lo); b <= int(hi); b++ {
		s.add(byte(b))
	}
}

func (s *byteSet) isEmpty() bool {
	return s[0]|s[1]|s[2]|s[3] == 0
}

// forEach calls fn for every byte of the set, in increasing order.
func (s *byteSet) forEach(fn func(b byte)) {
	for w, word := range s {
		for word != 0 {
			bit := bits.TrailingZeros64(word)
			fn(byte(w*64 + bit))
			word &= word - 1
		}
	}
}

// epsKind tells when an epsilon edge can be followed.
type epsKind uint8

const (
	// epsAlways can always be followed.
	epsAlways epsKind = iota
	// epsBegin can only be followed at the beginning of the name (`^`, `\A`).
	epsBegin
	// epsEnd can only be followed at the end of the name (`$`, `\z`).
	epsEnd
	// epsBeginEnd can only be followed when the name is empty and both hold.
	epsBeginEnd
)

type epsEdge struct {
	to   int
	kind epsKind
}

type byteEdge struct {
	set byteSet
	to  int
}

// nfa is a byte-level non-deterministic automaton. A node with a non-zero mask is accepting for
// the event types of that mask.
type nfa struct {
	eps   [][]epsEdge
	bytes [][]byteEdge
	mask  []uint64

	// scratch space of closure
	seen  []uint32
	epoch uint32
	stack []int
}

func (n *nfa) newNode() int {
	n.eps = append(n.eps, nil)
	n.bytes = append(n.bytes, nil)
	n.mask = append(n.mask, 0)
	return len(n.mask) - 1
}

func (n *nfa) addEps(from, to int, kind epsKind) {
	n.eps[from] = append(n.eps[from], epsEdge{to: to, kind: kind})
}

func (n *nfa) addBytes(from, to int, set byteSet) {
	n.bytes[from] = append(n.bytes[from], byteEdge{set: set, to: to})
}

// addPattern compiles pattern into the automaton and returns the node to start from. The
// language of the automaton is a superset of what the regexp package matches (see the package
// documentation), never a subset.
func (n *nfa) addPattern(pattern string, mask uint64) (int, error) {
	re, err := syntax.Parse(pattern, syntax.Perl)
	if err != nil {
		return 0, err
	}
	capRepeats(re)
	prog, err := syntax.Compile(re.Simplify())
	if err != nil {
		return 0, err
	}

	base := len(n.mask)
	for range prog.Inst {
		n.newNode()
	}

	for i := range prog.Inst {
		inst := &prog.Inst[i]
		node := base + i
		out := base + int(inst.Out)

		switch inst.Op {
		case syntax.InstAlt, syntax.InstAltMatch:
			n.addEps(node, out, epsAlways)
			n.addEps(node, base+int(inst.Arg), epsAlways)
		case syntax.InstCapture, syntax.InstNop:
			n.addEps(node, out, epsAlways)
		case syntax.InstEmptyWidth:
			n.addEps(node, out, emptyWidthKind(syntax.EmptyOp(inst.Arg)))
		case syntax.InstMatch:
			n.mask[node] |= mask
		case syntax.InstFail:
		case syntax.InstRune, syntax.InstRune1, syntax.InstRuneAny, syntax.InstRuneAnyNotNL:
			n.addRune(node, out, inst)
		}
	}

	return base + prog.Start, nil
}

// maxRepeat is the largest repetition count kept as is. Simplify expands `x{n,m}` into n to m
// copies of x, so large counts blow up the size of the automata.
const maxRepeat = 8

// capRepeats rewrites the repetitions with a count above maxRepeat into an open-ended
// repetition: `x{n,m}` becomes `x{min(n, maxRepeat),}`, which matches a superset.
func capRepeats(re *syntax.Regexp) {
	if re.Op == syntax.OpRepeat && (re.Min > maxRepeat || re.Max > maxRepeat) {
		re.Min = min(re.Min, maxRepeat)
		re.Max = -1
	}
	for _, sub := range re.Sub {
		capRepeats(sub)
	}
}

// emptyWidthKind maps a zero-width assertion to the epsilon edge that implements it. Only the
// text anchors are kept: line anchors and word boundaries are dropped, which can only widen
// the language.
func emptyWidthKind(op syntax.EmptyOp) epsKind {
	begin := op&syntax.EmptyBeginText != 0
	end := op&syntax.EmptyEndText != 0
	switch {
	case begin && end:
		return epsBeginEnd
	case begin:
		return epsBegin
	case end:
		return epsEnd
	default:
		return epsAlways
	}
}

// addRune adds the byte transitions for one rune instruction. ASCII runes are matched
// exactly. If the instruction can match a rune outside ASCII, it also accepts any non-empty
// sequence of bytes >= 0x80: this covers every UTF-8 encoding of a non-ASCII rune (2 to 4
// such bytes), and every invalid byte, which the regexp package decodes as one U+FFFD rune.
// Not bounding the length keeps the automata small.
func (n *nfa) addRune(node, out int, inst *syntax.Inst) {
	var ascii byteSet
	// start at 1: byte 0 is the end marker, and a filename never contains it
	for b := 1; b < 0x80; b++ {
		if inst.MatchRune(rune(b)) {
			ascii.add(byte(b))
		}
	}
	if !ascii.isEmpty() {
		n.addBytes(node, out, ascii)
	}

	if !matchesNonASCII(inst) {
		return
	}

	var high byteSet
	high.addRange(0x80, 0xff)

	next := n.newNode()
	n.addBytes(node, next, high)
	n.addBytes(next, next, high)
	n.addEps(next, out, epsAlways)
}

// matchesNonASCII reports whether the rune instruction may match a rune >= 0x80.
func matchesNonASCII(inst *syntax.Inst) bool {
	switch inst.Op {
	case syntax.InstRuneAny, syntax.InstRuneAnyNotNL:
		return true
	}

	if len(inst.Rune) == 1 {
		// a case-folded rune may fold to a non-ASCII one: `k` matches the Kelvin sign
		// U+212A and `s` matches U+017F
		fold := inst.Op == syntax.InstRune && syntax.Flags(inst.Arg)&syntax.FoldCase != 0
		return inst.Rune[0] >= 0x80 || fold
	}

	for i := 1; i < len(inst.Rune); i += 2 {
		if inst.Rune[i] >= 0x80 {
			return true
		}
	}
	return false
}

// closure returns the sorted set of nodes reachable from seeds through epsilon edges allowed
// by begin (the position is the start of the name) and end (it is the end of the name).
func (n *nfa) closure(seeds []int, begin, end bool) []int {
	if len(n.seen) < len(n.mask) {
		n.seen = make([]uint32, len(n.mask))
	}
	n.epoch++
	if n.epoch == 0 {
		clear(n.seen)
		n.epoch = 1
	}

	set := make([]int, 0, len(seeds))
	stack := n.stack[:0]
	for _, s := range seeds {
		if n.seen[s] != n.epoch {
			n.seen[s] = n.epoch
			set = append(set, s)
			stack = append(stack, s)
		}
	}

	for len(stack) > 0 {
		node := stack[len(stack)-1]
		stack = stack[:len(stack)-1]

		for _, e := range n.eps[node] {
			switch e.kind {
			case epsBegin:
				if !begin {
					continue
				}
			case epsEnd:
				if !end {
					continue
				}
			case epsBeginEnd:
				if !begin || !end {
					continue
				}
			}
			if n.seen[e.to] == n.epoch {
				continue
			}
			n.seen[e.to] = n.epoch
			set = append(set, e.to)
			stack = append(stack, e.to)
		}
	}
	n.stack = stack

	slices.Sort(set)
	return set
}

// maskOf returns the union of the accept masks of the nodes.
func (n *nfa) maskOf(nodes []int) uint64 {
	var mask uint64
	for _, node := range nodes {
		mask |= n.mask[node]
	}
	return mask
}
