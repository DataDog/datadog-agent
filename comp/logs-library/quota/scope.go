// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package quota

import (
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Error codes from the tag_scope_query spec, in its order of precedence.
const (
	codeTooLong             = "too_long"
	codeEmpty               = "empty"
	codeInvalidCharacter    = "invalid_character"
	codeSyntax              = "syntax"
	codeNotKeyValue         = "not_key_value"
	codeInvalidKey          = "invalid_key"
	codeUnsupportedWildcard = "unsupported_wildcard"
	codeInvalidValue        = "invalid_value"
	codeTermTooLong         = "term_too_long"
	codeTooManyTerms        = "too_many_terms"
	codeTooDeep             = "too_deep"
)

var codeRank = map[string]int{
	codeTooLong: 0, codeEmpty: 1, codeInvalidCharacter: 2, codeSyntax: 3, codeNotKeyValue: 4, codeInvalidKey: 5,
	codeUnsupportedWildcard: 6, codeInvalidValue: 7, codeTermTooLong: 8, codeTooManyTerms: 9, codeTooDeep: 10,
}

const (
	maxScopeBytes = 2048
	maxTermBytes  = 200
	maxTerms      = 10
	maxDepth      = 4
)

type scopeError struct {
	code   string
	detail string
}

func (e *scopeError) Error() string {
	if e.detail == "" {
		return e.code
	}
	return e.code + ": " + e.detail
}

func errScope(code, detail string) *scopeError {
	return &scopeError{code: code, detail: detail}
}

type scopeOp uint8

const (
	opLeaf scopeOp = iota
	opNot
	opAnd
	opOr
)

type scopeNode struct {
	op   scopeOp
	tag  string
	leaf int // index into expr.leaves
	kids []*scopeNode
}

func (n *scopeNode) String() string {
	var b strings.Builder
	n.write(&b)
	return b.String()
}

func (n *scopeNode) write(b *strings.Builder) {
	switch n.op {
	case opLeaf:
		b.WriteString(n.tag)
	case opNot:
		b.WriteString("NOT ")
		n.kids[0].writeIn(b, opNot)
	default:
		sep := " AND "
		if n.op == opOr {
			sep = " OR "
		}
		for i, k := range n.kids {
			if i > 0 {
				b.WriteString(sep)
			}
			k.writeIn(b, n.op)
		}
	}
}

// writeIn writes n inside a parent, adding parentheses where precedence needs them.
func (n *scopeNode) writeIn(b *strings.Builder, parent scopeOp) {
	if (n.op == opAnd || n.op == opOr) && n.op != parent {
		b.WriteByte('(')
		n.write(b)
		b.WriteByte(')')
		return
	}
	n.write(b)
}

func (n *scopeNode) terms() int {
	if n.op == opLeaf {
		return 1
	}
	c := 0
	for _, k := range n.kids {
		c += k.terms()
	}
	return c
}

func (n *scopeNode) depth() int {
	switch n.op {
	case opLeaf:
		return 0
	case opNot:
		return n.kids[0].depth()
	}
	d := 0
	for _, k := range n.kids {
		d = max(d, k.depth())
	}
	return d + 1
}

// normalize merges nested groups of the same kind, removes double negation and duplicate children,
// and replaces one-child groups by their child, so limits count what the spec's standard form counts.
func normalize(n *scopeNode) *scopeNode {
	switch n.op {
	case opLeaf:
		return n
	case opNot:
		k := normalize(n.kids[0])
		if k.op == opNot {
			return k.kids[0]
		}
		return &scopeNode{op: opNot, kids: []*scopeNode{k}}
	}
	var kids []*scopeNode
	var seen []string
	add := func(k *scopeNode) {
		s := k.String()
		if !slices.Contains(seen, s) {
			seen = append(seen, s)
			kids = append(kids, k)
		}
	}
	for _, k := range n.kids {
		k = normalize(k)
		if k.op == n.op {
			for _, kk := range k.kids {
				add(kk)
			}
		} else {
			add(k)
		}
	}
	if len(kids) == 1 {
		return kids[0]
	}
	return &scopeNode{op: n.op, kids: kids}
}

func checkLimits(n *scopeNode) error {
	if c := n.terms(); c > maxTerms {
		return errScope(codeTooManyTerms, "more than 10 filters")
	}
	if n.depth() > maxDepth {
		return errScope(codeTooDeep, "nested more than 4 levels")
	}
	return nil
}

type tokenKind uint8

const (
	tokFilter tokenKind = iota
	tokLParen
	tokRParen
	tokAnd
	tokOr
	tokNot
)

type token struct {
	kind tokenKind
	text string
}

func tokenize(s string) []token {
	var toks []token
	word := func(w string) {
		switch w {
		case "":
		case "AND":
			toks = append(toks, token{kind: tokAnd})
		case "OR":
			toks = append(toks, token{kind: tokOr})
		case "NOT":
			toks = append(toks, token{kind: tokNot})
		default:
			toks = append(toks, token{kind: tokFilter, text: w})
		}
	}
	start := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case ' ', '(', ')':
			word(s[start:i])
			start = i + 1
			if s[i] == '(' {
				toks = append(toks, token{kind: tokLParen})
			} else if s[i] == ')' {
				toks = append(toks, token{kind: tokRParen})
			}
		}
	}
	word(s[start:])
	return toks
}

type parser struct {
	toks []token
	pos  int
}

func (p *parser) peek() (tokenKind, bool) {
	if p.pos >= len(p.toks) {
		return 0, false
	}
	return p.toks[p.pos].kind, true
}

func (p *parser) parseOr() (*scopeNode, error) {
	return p.parseGroup(opOr, tokOr, p.parseAnd)
}

func (p *parser) parseAnd() (*scopeNode, error) {
	return p.parseGroup(opAnd, tokAnd, p.parseUnary)
}

func (p *parser) parseGroup(op scopeOp, sep tokenKind, next func() (*scopeNode, error)) (*scopeNode, error) {
	n, err := next()
	if err != nil {
		return nil, err
	}
	kids := []*scopeNode{n}
	for k, ok := p.peek(); ok && k == sep; k, ok = p.peek() {
		p.pos++
		if n, err = next(); err != nil {
			return nil, err
		}
		kids = append(kids, n)
	}
	if len(kids) == 1 {
		return kids[0], nil
	}
	return &scopeNode{op: op, kids: kids}, nil
}

func (p *parser) parseUnary() (*scopeNode, error) {
	if k, ok := p.peek(); ok && k == tokNot {
		p.pos++
		if k, ok := p.peek(); ok && k == tokNot {
			return nil, errScope(codeSyntax, "NOT NOT")
		}
		n, err := p.parsePrimary()
		if err != nil {
			return nil, err
		}
		return &scopeNode{op: opNot, kids: []*scopeNode{n}}, nil
	}
	return p.parsePrimary()
}

func (p *parser) parsePrimary() (*scopeNode, error) {
	k, ok := p.peek()
	if !ok {
		return nil, errScope(codeSyntax, "missing filter")
	}
	switch k {
	case tokFilter:
		t := p.toks[p.pos]
		p.pos++
		return &scopeNode{op: opLeaf, tag: t.text}, nil
	case tokLParen:
		p.pos++
		n, err := p.parseOr()
		if err != nil {
			return nil, err
		}
		if k, ok := p.peek(); !ok || k != tokRParen {
			return nil, errScope(codeSyntax, "unbalanced parentheses")
		}
		p.pos++
		return n, nil
	}
	return nil, errScope(codeSyntax, "missing filter")
}

func validChar(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || strings.ContainsRune(" _-./:*?()", r)
}

func validWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || strings.ContainsRune("_-./", r)
}

func isOperator(s string) bool {
	return s == "AND" || s == "OR" || s == "NOT"
}

// checkFilter returns the error code for one key:value filter, or "".
func checkFilter(f string) string {
	key, value, ok := strings.Cut(f, ":")
	if !ok || key == "" || value == "" {
		return codeNotKeyValue
	}
	if first, _ := utf8.DecodeRuneInString(key); !unicode.IsLetter(first) || isOperator(key) ||
		strings.IndexFunc(key, func(r rune) bool { return !validWordRune(r) }) >= 0 {
		return codeInvalidKey
	}
	lit, prefix := strings.CutSuffix(value, "*")
	if strings.ContainsAny(lit, "*?") {
		return codeUnsupportedWildcard
	}
	if lit != "" && (lit[0] == '-' || isOperator(lit) ||
		strings.IndexFunc(lit, func(r rune) bool { return !validWordRune(r) }) >= 0) {
		return codeInvalidValue
	}
	if len(f) > maxTermBytes {
		return codeTermTooLong
	}
	if prefix {
		return codeUnsupportedWildcard
	}
	return ""
}

func checkFilters(n *scopeNode) string {
	if n.op == opLeaf {
		return checkFilter(n.tag)
	}
	worst := ""
	for _, k := range n.kids {
		if c := checkFilters(k); c != "" && (worst == "" || codeRank[c] < codeRank[worst]) {
			worst = c
		}
	}
	return worst
}

func lowerLeaves(n *scopeNode) {
	if n.op == opLeaf {
		n.tag = asciiLower(n.tag)
	}
	for _, k := range n.kids {
		lowerLeaves(k)
	}
}

func parseScope(s string) (*scopeNode, error) {
	if len(s) > maxScopeBytes {
		return nil, errScope(codeTooLong, "longer than 2048 bytes")
	}
	if strings.Trim(s, " ") == "" {
		return nil, errScope(codeEmpty, "")
	}
	if !utf8.ValidString(s) || strings.IndexFunc(s, func(r rune) bool { return !validChar(r) }) >= 0 {
		return nil, errScope(codeInvalidCharacter, "")
	}
	p := &parser{toks: tokenize(s)}
	n, err := p.parseOr()
	if err != nil {
		return nil, err
	}
	if p.pos < len(p.toks) {
		return nil, errScope(codeSyntax, "unexpected token")
	}
	if code := checkFilters(n); code != "" {
		return nil, errScope(code, "")
	}
	lowerLeaves(n)
	n = normalize(n)
	if err := checkLimits(n); err != nil {
		return nil, err
	}
	return n, nil
}

func isPlainElement(s string) bool {
	return !strings.ContainsAny(s, " ()") && !isOperator(s)
}

// expr is a compiled quota: the AND of its tags elements, evaluated against a bitmask of present leaves.
type expr struct {
	root   *scopeNode
	leaves []string
	// required has bit i set if the expression cannot hold without leaves[i].
	required uint16
	// table has bit m set if the expression holds when present == m, or is nil past maxTerms leaves.
	table []uint64
}

func compileExpr(elements []string) (*expr, error) {
	total := 0
	kids := make([]*scopeNode, 0, len(elements))
	for _, e := range elements {
		total += len(e)
		if isPlainElement(e) {
			if e == "" {
				return nil, errScope(codeEmpty, "")
			}
			if strings.ContainsAny(e, "*?") {
				return nil, fmt.Errorf("%q: %w", e, errScope(codeUnsupportedWildcard, ""))
			}
			kids = append(kids, &scopeNode{op: opLeaf, tag: asciiLower(e)})
			continue
		}
		n, err := parseScope(e)
		if err != nil {
			return nil, fmt.Errorf("%q: %w", e, err)
		}
		kids = append(kids, n)
	}
	if total > maxScopeBytes {
		return nil, errScope(codeTooLong, "longer than 2048 bytes")
	}
	root := normalize(&scopeNode{op: opAnd, kids: kids})
	if err := checkLimits(root); err != nil {
		return nil, err
	}
	return newExpr(root), nil
}

func newExpr(root *scopeNode) *expr {
	x := &expr{root: root}
	var walk func(*scopeNode)
	walk = func(n *scopeNode) {
		if n.op == opLeaf {
			n.leaf = slices.Index(x.leaves, n.tag)
			if n.leaf < 0 {
				n.leaf = len(x.leaves)
				x.leaves = append(x.leaves, n.tag)
			}
			return
		}
		for _, k := range n.kids {
			walk(k)
		}
	}
	walk(root)
	if len(x.leaves) <= maxTerms {
		x.table = make([]uint64, (1<<len(x.leaves)+63)/64)
		for m := range 1 << len(x.leaves) {
			if root.eval(uint16(m)) {
				x.table[m/64] |= 1 << (m % 64)
			}
		}
	}
	switch root.op {
	case opLeaf:
		x.required = 1 << root.leaf
	case opAnd:
		for _, k := range root.kids {
			if k.op == opLeaf {
				x.required |= 1 << k.leaf
			}
		}
	}
	return x
}

// positiveLeaves returns the leaves not under a NOT.
func (x *expr) positiveLeaves() []string {
	var out []string
	var walk func(*scopeNode)
	walk = func(n *scopeNode) {
		switch n.op {
		case opLeaf:
			if !slices.Contains(out, n.tag) {
				out = append(out, n.tag)
			}
		case opAnd, opOr:
			for _, k := range n.kids {
				walk(k)
			}
		}
	}
	walk(x.root)
	return out
}

// eval reports whether the expression holds when bit i of present is set iff leaves[i] is present.
func (x *expr) eval(present uint16) bool {
	if x.table == nil {
		return x.root.eval(present)
	}
	return x.table[present/64]>>(present%64)&1 != 0
}

func (n *scopeNode) eval(present uint16) bool {
	switch n.op {
	case opLeaf:
		return present&(1<<n.leaf) != 0
	case opNot:
		return !n.kids[0].eval(present)
	case opAnd:
		for _, k := range n.kids {
			if !k.eval(present) {
				return false
			}
		}
		return true
	}
	for _, k := range n.kids {
		if k.eval(present) {
			return true
		}
	}
	return false
}
