// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package regexdfa compiles a set of regular expressions into a single deterministic
// automaton over bytes, laid out so that an eBPF program can walk it.
//
// The automaton is used as a kernel approver: userspace evaluates every event it approves
// again, so it may accept more names than the regular expressions do, but never fewer.
// The following constructs are therefore over-approximated:
//   - line anchors and word boundaries are ignored;
//   - a rune class that may match a non-ASCII rune also matches any 1 to 4 bytes >= 0x80.
//
// Like regexp.MatchString, matching is unanchored: a name is accepted as soon as one of its
// prefixes reaches an accepting state. `$` is implemented by a transition on the end marker,
// the NUL byte that follows the name.
package regexdfa

import (
	"encoding/binary"
	"errors"
	"fmt"
	"strconv"
)

// BasenameBufferSize is the size of the buffer the kernel reads the basename into, NUL
// included. It has to be in sync with BASENAME_FILTER_SIZE on the kernel side.
const BasenameBufferSize = 32

// DeadState is the state from which no name is accepted.
const DeadState = 0

// buildFactor bounds the number of states before minimization, and the number of nodes of the
// non-deterministic automaton, relative to the maximum number of states after minimization.
const buildFactor = 4

// ErrTooManyStates is returned when the automaton needs more states than allowed.
var ErrTooManyStates = errors.New("regular expressions need too many automaton states")

// Entry is a regular expression and the event types it applies to.
type Entry struct {
	Pattern string
	// Mask is the set of event types the pattern approves, one bit per event type.
	Mask uint64
}

// DFA is a deterministic automaton over bytes. State DeadState rejects everything.
type DFA struct {
	// EventMask is the union of the masks of every entry.
	EventMask uint64
	// Start is the initial state.
	Start uint16
	// Accept holds, for each state, the event types for which the state accepts.
	Accept []uint64
	// Next holds the transitions of each state, indexed by byte.
	Next [][256]uint16
}

// NumStates returns the number of states, the dead state included.
func (d *DFA) NumStates() int {
	return len(d.Accept)
}

// Compile builds a minimal automaton accepting, for each entry, at least the names its
// pattern matches. It returns ErrTooManyStates if the automaton needs more than maxStates
// states.
func Compile(entries []Entry, maxStates int) (*DFA, error) {
	if maxStates < 2 || maxStates > 1<<16 {
		return nil, fmt.Errorf("invalid maximum number of states %d", maxStates)
	}

	n := &nfa{}

	// unanchored search: a loop that eats any byte, from which every pattern can start
	loop := n.newNode()
	var anyByte byteSet
	anyByte.addRange(1, 0xff)
	n.addBytes(loop, loop, anyByte)

	var eventMask uint64
	for _, entry := range entries {
		start, err := n.addPattern(entry.Pattern, entry.Mask)
		if err != nil {
			return nil, fmt.Errorf("invalid pattern `%s`: %w", entry.Pattern, err)
		}
		n.addEps(loop, start, epsAlways)
		eventMask |= entry.Mask

		if len(n.mask) > maxStates*buildFactor {
			return nil, ErrTooManyStates
		}
	}

	d, err := determinize(n, loop, maxStates*buildFactor)
	if err != nil {
		return nil, err
	}

	d = minimize(d)
	if d.NumStates() > maxStates {
		return nil, ErrTooManyStates
	}
	d.EventMask = eventMask

	return d, nil
}

// subsetKey identifies a set of NFA nodes, and whether it is the set at the start of the name.
func subsetKey(nodes []int, begin bool) string {
	buf := make([]byte, 1, 1+4*len(nodes))
	if begin {
		buf[0] = 1
	}
	for _, node := range nodes {
		buf = binary.LittleEndian.AppendUint32(buf, uint32(node))
	}
	return string(buf)
}

// determinize runs the subset construction.
func determinize(n *nfa, start int, limit int) (*DFA, error) {
	type subset struct {
		nodes []int
		begin bool
		// end is set for the states reached through the end marker: they have no transition
		end bool
	}

	var (
		subsets []subset
		d       = &DFA{}
		index   = make(map[string]int)
	)

	intern := func(key string, s subset, accept uint64) (int, error) {
		if id, ok := index[key]; ok {
			return id, nil
		}
		if len(subsets) >= limit {
			return 0, ErrTooManyStates
		}
		id := len(subsets)
		index[key] = id
		subsets = append(subsets, s)
		d.Accept = append(d.Accept, accept)
		d.Next = append(d.Next, [256]uint16{})
		return id, nil
	}

	// the dead state, the empty set, is state 0
	if _, err := intern(subsetKey(nil, false), subset{}, 0); err != nil {
		return nil, err
	}

	initial := n.closure([]int{start}, true, false)
	startID, err := intern(subsetKey(initial, true), subset{nodes: initial, begin: true}, n.maskOf(initial))
	if err != nil {
		return nil, err
	}
	d.Start = uint16(startID)

	for id := 1; id < len(subsets); id++ {
		s := subsets[id]
		if s.end || len(s.nodes) == 0 {
			continue
		}

		// end of name: follow the `$` edges and accept for the event types of the matches reached.
		// Every state reached this way only differs by its accept mask.
		// The event types the state already accepts are left out: the matcher stops on them.
		endMask := n.maskOf(n.closure(s.nodes, s.begin, true)) &^ d.Accept[id]
		if endMask != 0 {
			target, err := intern("E"+strconv.FormatUint(endMask, 16), subset{end: true}, endMask)
			if err != nil {
				return nil, err
			}
			d.Next[id][endMarker] = uint16(target)
		}

		// regular bytes: group the bytes leading to the same nodes, to compute each closure once
		var targets [256][]int
		for _, node := range s.nodes {
			for _, e := range n.bytes[node] {
				e.set.forEach(func(b byte) {
					targets[b] = append(targets[b], e.to)
				})
			}
		}

		byTargets := make(map[string]int)
		for b := 1; b < 256; b++ {
			if len(targets[b]) == 0 {
				continue
			}
			targetsKey := subsetKey(targets[b], false)
			target, ok := byTargets[targetsKey]
			if !ok {
				nodes := n.closure(targets[b], false, false)
				if target, err = intern(subsetKey(nodes, false), subset{nodes: nodes}, n.maskOf(nodes)); err != nil {
					return nil, err
				}
				byTargets[targetsKey] = target
			}
			d.Next[id][b] = uint16(target)
		}
	}

	return d, nil
}

// minimize merges the equivalent states with Moore's algorithm. The states that can never
// accept are merged into the dead state, so that the matcher stops on them.
func minimize(d *DFA) *DFA {
	numStates := d.NumStates()

	class := make([]int, numStates)
	numClasses := 0
	{
		byMask := make(map[uint64]int)
		for s := range numStates {
			c, ok := byMask[d.Accept[s]]
			if !ok {
				c = len(byMask)
				byMask[d.Accept[s]] = c
			}
			class[s] = c
		}
		numClasses = len(byMask)
	}

	sig := make([]byte, 4*257)
	for {
		next := make([]int, numStates)
		bySig := make(map[string]int)
		for s := range numStates {
			binary.LittleEndian.PutUint32(sig, uint32(class[s]))
			for b := range 256 {
				binary.LittleEndian.PutUint32(sig[4*(b+1):], uint32(class[d.Next[s][b]]))
			}
			c, ok := bySig[string(sig)]
			if !ok {
				c = len(bySig)
				bySig[string(sig)] = c
			}
			next[s] = c
		}
		class = next
		if len(bySig) == numClasses {
			break
		}
		numClasses = len(bySig)
	}

	// renumber the classes from the start state, in breadth-first order, the dead class first
	newID := map[int]uint16{class[DeadState]: DeadState}
	repr := []int{DeadState}
	queue := []int{int(d.Start)}
	if _, ok := newID[class[d.Start]]; !ok {
		newID[class[d.Start]] = uint16(len(repr))
		repr = append(repr, int(d.Start))
	}
	for len(queue) > 0 {
		s := queue[0]
		queue = queue[1:]
		for b := range 256 {
			t := int(d.Next[s][b])
			if _, ok := newID[class[t]]; ok {
				continue
			}
			newID[class[t]] = uint16(len(repr))
			repr = append(repr, t)
			queue = append(queue, t)
		}
	}

	m := &DFA{
		EventMask: d.EventMask,
		Start:     newID[class[d.Start]],
		Accept:    make([]uint64, len(repr)),
		Next:      make([][256]uint16, len(repr)),
	}
	for id, s := range repr {
		m.Accept[id] = d.Accept[s]
		for b := range 256 {
			m.Next[id][b] = newID[class[d.Next[s][b]]]
		}
	}
	// the dead class may contain states that never accept but are not the original dead state
	m.Accept[DeadState] = 0
	m.Next[DeadState] = [256]uint16{}

	return m
}

// Matches reports whether the kernel matcher approves name for the event types of mask. It
// mirrors the eBPF implementation, including the truncation of long names: the kernel only
// sees the first BasenameBufferSize-1 bytes, and approves a longer name unless its prefix
// already leads to the dead state.
func (d *DFA) Matches(name string, mask uint64) bool {
	if d.EventMask&mask == 0 || len(d.Accept) == 0 {
		return false
	}

	s := d.Start
	if d.Accept[s]&mask != 0 {
		return true
	}

	step := func(c byte) (done bool, approved bool) {
		s = d.Next[s][c]
		if s == DeadState {
			return true, false
		}
		if d.Accept[s]&mask != 0 {
			return true, true
		}
		return false, false
	}

	maxLen := BasenameBufferSize - 1
	for i := 0; i < len(name) && i < maxLen; i++ {
		if done, approved := step(name[i]); done {
			return approved
		}
	}

	if len(name) > maxLen {
		// truncated name: the rest may still match
		return true
	}

	_, approved := step(endMarker)
	return approved
}

// BinarySize returns the size of the kernel representation of an automaton with maxStates
// states: struct regex_dfa_t.
func BinarySize(maxStates int) int {
	return 8 + 4 + 4 + 8*maxStates + 2*256*maxStates
}

// MarshalBinary returns the kernel representation of the automaton, struct regex_dfa_t, with
// room for maxStates states:
//
//	struct regex_dfa_t {
//	    u64 event_mask;
//	    u32 start;
//	    u32 padding;
//	    u64 accept[maxStates];
//	    u16 next[maxStates][256];
//	};
func (d *DFA) MarshalBinary(maxStates int) ([]byte, error) {
	if d.NumStates() > maxStates {
		return nil, ErrTooManyStates
	}

	buf := make([]byte, BinarySize(maxStates))
	binary.NativeEndian.PutUint64(buf[0:], d.EventMask)
	binary.NativeEndian.PutUint32(buf[8:], uint32(d.Start))

	off := 16
	for s := range maxStates {
		if s < d.NumStates() {
			binary.NativeEndian.PutUint64(buf[off+8*s:], d.Accept[s])
		}
	}

	off += 8 * maxStates
	for s := range d.NumStates() {
		for b := range 256 {
			binary.NativeEndian.PutUint16(buf[off+2*(256*s+b):], d.Next[s][b])
		}
	}

	return buf, nil
}
