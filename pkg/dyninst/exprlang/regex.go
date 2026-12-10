// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && bpf

package exprlang

import (
	"encoding/binary"
	"errors"
	"fmt"
	"regexp/syntax"
	"slices"
	"unicode"
	"unicode/utf8"
)

// RegexMaxStates and RegexMaxClasses bound the memory and compilation cost of
// an expression regex. The kernel executes one DFA transition per input rune,
// never backtracks, and searches the class table in at most nine comparisons.
const (
	RegexMaxStates  = 128
	RegexMaxClasses = 256
	RegexAccept     = 255
)

// CompileRegex compiles an unanchored RE2-syntax search to a bounded DFA.
// The wire layout is little-endian u16 class count, u16 state count, inclusive
// u32 upper bounds of the rune classes, then one row per state. Each row holds
// an EOF acceptance byte followed by one u8 destination per class. Destination
// RegexAccept means the regex has already matched. State zero is the start.
// Empty-width assertions are resolved during compilation using the previous
// rune's word/newline category and the next rune's class, including EOF.
func CompileRegex(pattern string) ([]byte, error) {
	re, err := syntax.Parse(pattern, syntax.Perl)
	if err != nil {
		return nil, err
	}
	prog, err := syntax.Compile(re.Simplify())
	if err != nil {
		return nil, err
	}
	// Limit the NFA too: a small DFA must not conceal unbounded compilation.
	if len(prog.Inst) > 1024 {
		return nil, errors.New("regex exceeds 1024 NFA instructions")
	}
	bounds := []rune{0, utf8.MaxRune + 1, '\n', '\n' + 1, '0', '9' + 1, 'A', 'Z' + 1, '_', '_' + 1, 'a', 'z' + 1}
	for _, inst := range prog.Inst {
		if inst.Op != syntax.InstRune && inst.Op != syntax.InstRune1 {
			continue
		}
		if len(inst.Rune) == 1 {
			r := inst.Rune[0]
			bounds = append(bounds, r, r+1)
			if syntax.Flags(inst.Arg)&syntax.FoldCase != 0 {
				for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
					bounds = append(bounds, f, f+1)
				}
			}
		} else {
			for i := 0; i < len(inst.Rune); i += 2 {
				bounds = append(bounds, inst.Rune[i], inst.Rune[i+1]+1)
			}
		}
	}
	slices.Sort(bounds)
	bounds = slices.Compact(bounds)
	classes := len(bounds) - 1
	if classes > RegexMaxClasses {
		return nil, fmt.Errorf("regex exceeds %d rune classes", RegexMaxClasses)
	}
	type state struct {
		pcs  []uint32
		prev rune
	}
	key := func(s state) string {
		b := binary.LittleEndian.AppendUint32(nil, uint32(s.prev))
		for _, pc := range s.pcs {
			b = binary.LittleEndian.AppendUint32(b, pc)
		}
		return string(b)
	}
	closure := func(s state, next rune) ([]uint32, bool) {
		seen := make([]bool, len(prog.Inst))
		stack := append(slices.Clone(s.pcs), uint32(prog.Start))
		var consuming []uint32
		context := syntax.EmptyOpContext(s.prev, next)
		for len(stack) > 0 {
			pc := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if seen[pc] {
				continue
			}
			seen[pc] = true
			inst := &prog.Inst[pc]
			switch inst.Op {
			case syntax.InstMatch:
				return nil, true
			case syntax.InstAlt, syntax.InstAltMatch:
				stack = append(stack, inst.Out, inst.Arg)
			case syntax.InstCapture, syntax.InstNop:
				stack = append(stack, inst.Out)
			case syntax.InstEmptyWidth:
				if syntax.EmptyOp(inst.Arg)&context == syntax.EmptyOp(inst.Arg) {
					stack = append(stack, inst.Out)
				}
			case syntax.InstRune, syntax.InstRune1, syntax.InstRuneAny, syntax.InstRuneAnyNotNL:
				consuming = append(consuming, pc)
			}
		}
		return consuming, false
	}
	category := func(r rune) rune {
		if r == '\n' {
			return '\n'
		}
		if syntax.IsWordChar(r) {
			return 'a'
		}
		return ' '
	}
	states := []state{{prev: -1}}
	indices := map[string]byte{key(states[0]): 0}
	var rows []byte
	for i := 0; i < len(states); i++ {
		s := states[i]
		_, eof := closure(s, -1)
		if eof {
			rows = append(rows, 1)
		} else {
			rows = append(rows, 0)
		}
		for _, r := range bounds[:classes] {
			pcs, match := closure(s, r)
			if match {
				rows = append(rows, RegexAccept)
				continue
			}
			next := state{prev: category(r)}
			for _, pc := range pcs {
				inst := &prog.Inst[pc]
				if inst.MatchRune(r) {
					next.pcs = append(next.pcs, inst.Out)
				}
			}
			slices.Sort(next.pcs)
			next.pcs = slices.Compact(next.pcs)
			k := key(next)
			idx, exists := indices[k]
			if !exists {
				if len(states) == RegexMaxStates {
					return nil, fmt.Errorf("regex exceeds %d DFA states", RegexMaxStates)
				}
				idx = byte(len(states))
				indices[k] = idx
				states = append(states, next)
			}
			rows = append(rows, idx)
		}
	}
	out := binary.LittleEndian.AppendUint16(nil, uint16(classes))
	out = binary.LittleEndian.AppendUint16(out, uint16(len(states)))
	for _, r := range bounds[1:] {
		out = binary.LittleEndian.AppendUint32(out, uint32(r-1))
	}
	return append(out, rows...), nil
}
