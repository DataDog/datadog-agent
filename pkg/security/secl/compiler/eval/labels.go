// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package eval holds eval related files
package eval

import (
	"os"
	"strings"

	"github.com/DataDog/datadog-agent/pkg/security/secl/compiler/ast"
)

// PROTOTYPE: label tries.
//
// A leaf comparing a string field against static values, `open.file.path in
// [...]` or `open.file.path == "..."`, is given a label. Identical leaves of the
// rules of a rule set share their label. All the values of all the leaves of a
// field are merged in one trie: a glob is inserted under its leading literal
// path segments, the other values are exact strings or are inserted at the
// root.
//
// Evaluating a value against the trie, a walk, is done once per value: it looks
// the value up in the exact strings and descends the trie along the path
// segments of the value, map lookups only. Evaluating a label then runs, with
// their usual matchers, only the values of the label sitting in the nodes the
// walk reached, and stops at the first one that matches. The result of a
// matcher is kept in the walk, a value shared by several labels is matched at
// most once.
//
// The result is the one of StringValues.Matches by construction: the trie only
// skips the globs whose literal prefix is not the one of the value, which can't
// match it.
//
// A walk depends on the value only, it is cached by value: the overrides
// evaluating the same leaves against another value of the field, the overlayfs
// one strips the mount point of the path for example, share the trie and reuse
// the walk when the values are equal.

// forceLabels enables the label tries for every rule set, to run the existing
// tests against them
var forceLabels = os.Getenv("SECL_LABELS") == "1"

// labelWalksPerField is the number of walks cached per field, one per value an
// event evaluates the field leaves against: the path, the two symlink paths of
// the executed file, and the overlayfs path
const labelWalksPerField = 4

// LabelStore holds the label tries of the fields of a rule set
type LabelStore struct {
	fields map[Field]*labelField
}

// NewLabelStore returns a new label store
func NewLabelStore() *LabelStore {
	return &LabelStore{
		fields: make(map[Field]*labelField),
	}
}

// labelField is the trie of the values of all the leaves of a field
type labelField struct {
	id    int
	field Field

	// leaves maps the key of a leaf, its values, to its label
	leaves map[string]int
	// labels holds, for every label, its values that are matched
	labels   [][]labelEntry
	nLabels  int
	matchers []*labelMatcher
	// version is bumped every time a label is added, invalidating the walks
	// cached in the contexts
	version int

	exact map[string][]int
	root  *labelNode

	// PROTOTYPE debugging
	walks, runs int
}

type labelNode struct {
	depth    int
	children map[string]*labelNode
}

type labelMatcher struct {
	id      int
	matcher StringMatcher
	value   ast.Value
}

// labelEntry is a value of a label that is matched: the matcher, and the node
// under which it is inserted
type labelEntry struct {
	node    *labelNode
	matcher *labelMatcher
}

const (
	labelUnknown uint8 = iota
	labelFalse
	labelTrue
)

// labelWalk is the result of a walk, cached in the context
type labelWalk struct {
	valid   bool
	version int
	value   string
	// exact holds the labels whose exact strings hold the value
	exact []uint64
	// path holds the nodes reached, indexed by depth
	path []*labelNode
	// results holds the results of the matchers already run
	results []uint8
	// labels holds the results of the labels already evaluated, and matched
	// the value that matched for the ones that are true
	labels  []uint8
	matched []string
}

func (w *labelWalk) isExact(label int) bool {
	return w.exact[label>>6]&(1<<(label&63)) != 0
}

func (w *labelWalk) reached(node *labelNode) bool {
	return node.depth < len(w.path) && w.path[node.depth] == node
}

func (n *labelNode) child(segment string) *labelNode {
	if n.children == nil {
		n.children = make(map[string]*labelNode)
	}
	child, ok := n.children[segment]
	if !ok {
		child = &labelNode{depth: n.depth + 1}
		n.children[segment] = child
	}
	return child
}

// matcherTypes are the types of the matchers of the kinds of values that are
// not compared for equality
var matcherTypes = map[ast.Kind]FieldValueType{
	ast.Pattern: PatternValueType,
	ast.Glob:    GlobValueType,
	ast.Regexp:  RegexpValueType,
}

// matcher returns the matcher of a value, shared by all the labels holding it
func (f *labelField) matcher(value ast.Value) (*labelMatcher, error) {
	for _, m := range f.matchers {
		if m.value == value {
			return m, nil
		}
	}

	matcher, err := NewStringMatcher(matcherTypes[value.Kind()], ast.StringVal(value), DefaultStringCmpOpts)
	if err != nil {
		return nil, err
	}
	m := &labelMatcher{id: len(f.matchers), matcher: matcher, value: value}
	f.matchers = append(f.matchers, m)
	return m, nil
}

func (f *labelField) add(values []ast.Value, label int) error {
	var entries []labelEntry

	for _, value := range values {
		str := ast.StringVal(value)

		node := f.root
		switch value.Kind() {
		case ast.String:
			f.exact[str] = append(f.exact[str], label)
			continue
		case ast.Glob:
			// a glob without wildcard is compared for equality, the empty one
			// matches nothing
			if !strings.Contains(str, "*") {
				if str != "" {
					f.exact[str] = append(f.exact[str], label)
				}
				continue
			}
		}

		m, err := f.matcher(value)
		if err != nil {
			return err
		}

		// a glob is inserted under its literal prefix, patterns and regexps are
		// not path aware and stay at the root
		if glob, ok := m.matcher.(*GlobStringMatcher); ok {
			for _, segment := range glob.glob.literalPrefix() {
				node = node.child(segment)
			}
		}
		entries = append(entries, labelEntry{node: node, matcher: m})
	}

	f.labels = append(f.labels, entries)
	return nil
}

// walk looks value up in the exact strings and descends the trie along it
func (f *labelField) walk(value string, walk *labelWalk) {
	f.walks++

	words := (f.nLabels + 63) / 64
	if cap(walk.exact) < words {
		walk.exact = make([]uint64, words)
	}
	walk.exact = walk.exact[:words]
	clear(walk.exact)

	if cap(walk.results) < len(f.matchers) {
		walk.results = make([]uint8, len(f.matchers))
	}
	walk.results = walk.results[:len(f.matchers)]
	clear(walk.results)

	if cap(walk.labels) < f.nLabels {
		walk.labels = make([]uint8, f.nLabels)
		walk.matched = make([]string, f.nLabels)
	}
	walk.labels = walk.labels[:f.nLabels]
	walk.matched = walk.matched[:f.nLabels]
	clear(walk.labels)

	walk.valid = true
	walk.version = f.version
	walk.value = value

	for _, label := range f.exact[value] {
		walk.exact[label>>6] |= 1 << (label & 63)
	}

	node := f.root
	walk.path = append(walk.path[:0], node)

	start := 0
	for end := 0; end < len(value); end++ {
		if value[end] != '/' {
			continue
		}
		child := node.children[value[start:end]]
		if child == nil {
			return
		}
		node = child
		walk.path = append(walk.path, node)
		start = end + 1
	}
}

// eval returns whether label matches the value of walk, and the value that
// matched
func (f *labelField) eval(label int, walk *labelWalk) (bool, string) {
	switch walk.labels[label] {
	case labelTrue:
		return true, walk.matched[label]
	case labelFalse:
		return false, ""
	}

	res, matched := f.evalLabel(label, walk)
	if res {
		walk.labels[label] = labelTrue
		walk.matched[label] = matched
	} else {
		walk.labels[label] = labelFalse
	}
	return res, matched
}

func (f *labelField) evalLabel(label int, walk *labelWalk) (bool, string) {
	if walk.isExact(label) {
		return true, walk.value
	}

	for _, entry := range f.labels[label] {
		if !walk.reached(entry.node) {
			continue
		}

		result := walk.results[entry.matcher.id]
		if result == labelUnknown {
			f.runs++
			result = labelFalse
			if entry.matcher.matcher.Matches(walk.value) {
				result = labelTrue
			}
			walk.results[entry.matcher.id] = result
		}
		if result == labelTrue {
			return true, entry.matcher.matcher.String()
		}
	}

	return false, ""
}

// labelKey returns the key of a leaf, identical leaves have the same key
func labelKey(values []ast.Value) string {
	var b strings.Builder
	for _, value := range values {
		b.WriteByte(byte(value.Kind()))
		b.WriteString(ast.StringVal(value))
		b.WriteByte(0)
	}
	return b.String()
}

// labelValues returns the literals a comparison compares a field with, when
// it can be labelled: the field is read as a whole, not through an iterator,
// and compared with strings, patterns, globs or regexps.
func labelValues(node ast.Node) []ast.Value {
	field, values, ok := ast.ComparedLiterals(node)
	if !ok || field.Iter != nil || len(values) == 0 {
		return nil
	}
	for _, value := range values {
		if value.Kind().Family() != ast.StringFamily {
			return nil
		}
	}
	return values
}

// labelComparison returns the evaluator of the comparison of field with values,
// compiled as evaluator: the leaf reading the label of the comparison when it
// can be labelled, else evaluator. offset is the position of the values.
func labelComparison(evaluator *BoolEvaluator, field *StringEvaluator, values []ast.Value, offset int, state *State) (*BoolEvaluator, error) {
	if values == nil || evaluator.EvalFnc == nil || !labelEligible(field, state) {
		return evaluator, nil
	}
	return labelLeaf(field, values, offset, evaluator.Weight, state)
}

// labelEquals compiles `a == b`, one of them a field and the other the literal
// of values, labelled when it can be
func labelEquals(a *StringEvaluator, b *StringEvaluator, values []ast.Value, state *State) (*BoolEvaluator, error) {
	evaluator, err := StringEquals(a, b, state)
	if err != nil {
		return nil, err
	}
	switch {
	case a.EvalFnc != nil && b.EvalFnc == nil:
		return labelComparison(evaluator, a, values, b.Offset, state)
	case b.EvalFnc != nil && a.EvalFnc == nil:
		return labelComparison(evaluator, b, values, a.Offset, state)
	}
	return evaluator, nil
}

// labelEligible returns whether the comparison of the field a with literals
// can be labelled
func labelEligible(a *StringEvaluator, state *State) bool {
	return state.labels != nil && a.Field != "" && a.EvalFnc != nil && a.StringCmpOpts.IsDefault()
}

// label returns the trie of the field of a and the label of the leaf comparing
// it against values, adding them to the store if needed
func (s *LabelStore) label(a *StringEvaluator, values []ast.Value) (*labelField, int, error) {
	f, ok := s.fields[a.Field]
	if !ok {
		f = &labelField{
			id:     len(s.fields),
			field:  a.Field,
			leaves: make(map[string]int),
			exact:  make(map[string][]int),
			root:   &labelNode{},
		}
		s.fields[a.Field] = f
	}

	leafKey := labelKey(values)
	if label, ok := f.leaves[leafKey]; ok {
		return f, label, nil
	}

	label := f.nLabels
	if err := f.add(values, label); err != nil {
		return nil, 0, err
	}
	f.leaves[leafKey] = label
	f.nLabels++
	f.version++

	return f, label, nil
}

// labelWalks holds the walks of a field cached in a context
type labelWalks struct {
	walks [labelWalksPerField]labelWalk
	next  int
}

// labelWalk returns the walk of value for the field f, walking its trie unless
// a walk of the same value is cached
func (c *Context) labelWalk(f *labelField, value string) *labelWalk {
	if len(c.labelWalks) <= f.id {
		c.labelWalks = append(c.labelWalks, make([]labelWalks, f.id+1-len(c.labelWalks))...)
	}
	cache := &c.labelWalks[f.id]
	for i := range cache.walks {
		walk := &cache.walks[i]
		if walk.valid && walk.version == f.version && walk.value == value {
			return walk
		}
	}

	walk := &cache.walks[cache.next]
	cache.next = (cache.next + 1) % labelWalksPerField
	f.walk(value, walk)
	return walk
}

// labelLeaf returns the evaluator of a leaf comparing a against static values,
// reading the label of the leaf
func labelLeaf(a *StringEvaluator, values []ast.Value, offset int, weight int, state *State) (*BoolEvaluator, error) {
	f, label, err := state.labels.label(a, values)
	if err != nil {
		return nil, err
	}

	ea := a.EvalFnc
	evalFnc := func(ctx *Context) bool {
		va := ea(ctx)
		res, vm := f.eval(label, ctx.labelWalk(f, va))
		if res {
			ctx.AddMatchingSubExpr(MatchingValue{Field: a.Field, Value: va, Offset: a.Offset}, MatchingValue{Value: vm, Offset: offset})
		}
		return res
	}

	return &BoolEvaluator{
		EvalFnc: evalFnc,
		Weight:  weight,
	}, nil
}

// LabelFieldStats describes the trie of a field, PROTOTYPE debugging
type LabelFieldStats struct {
	Field    Field
	Labels   int
	Exact    int
	Root     int
	Matchers int
	Nodes    int
	Walks    int
	Runs     int
}

// Stats returns the statistics of the tries, PROTOTYPE debugging
func (s *LabelStore) Stats() []LabelFieldStats {
	var stats []LabelFieldStats
	for _, f := range s.fields {
		st := LabelFieldStats{Field: f.field, Labels: f.nLabels, Exact: len(f.exact), Matchers: len(f.matchers), Walks: f.walks, Runs: f.runs}
		for _, entries := range f.labels {
			for _, entry := range entries {
				if entry.node == f.root {
					st.Root++
				}
			}
		}
		var visit func(n *labelNode)
		visit = func(n *labelNode) {
			st.Nodes++
			for _, c := range n.children {
				visit(c)
			}
		}
		visit(f.root)
		stats = append(stats, st)
	}
	return stats
}
