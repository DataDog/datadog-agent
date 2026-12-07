// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package quota

import (
	"math/bits"
	"strings"
	"sync/atomic"

	"github.com/DataDog/datadog-agent/pkg/logs/message"
	"github.com/DataDog/datadog-agent/pkg/logs/sources"
)

// plan is the result of matching one rule set against one tag snapshot under one tag filter.
type plan struct {
	rs     *ruleSet
	filter sources.TagFilter
	// remote plans are for logs whose hostname is not the agent's, so host: is checked per message.
	// other caches the opposite plan for snapshots shared by local and remote logs.
	remote bool
	other  atomic.Pointer[plan]
	// full is the index of the first quota the snapshot satisfies alone, or len(rs.quotas).
	full int
	// rest[i] lists the tags quota i still needs from the message, for i < full, or nil if it can't match or is in slow.
	rest    [][]string
	anchors map[string][]int
	// serviceAnchors, sourceAnchors and hostAnchors hold the anchors on service:, source: and host:<value>
	// keyed by value, for the attributes that can change per message.
	serviceAnchors map[string][]int
	sourceAnchors  map[string][]int
	hostAnchors    map[string][]int
	// slow holds, in order, the plain quotas that need a payload attribute whose tag the filter drops.
	slow  []slowQuota
	exprs []exprPlan
	// exprAnchors indexes the expressions that need a leaf only message tags can supply by one such leaf,
	// the one fewest expressions share, so a message reaches only those whose anchor it carries.
	exprAnchors map[string][]int
	// loose lists the other expressions, and looseLeaves the leaves message tags can supply them. A message naming none
	// of looseLeaves evaluates them as if it had no tags, which matchAttr does without a scan.
	loose       []int
	looseLeaves map[string]bool
	// exprFixed is the first expression quota the snapshot and host satisfy for messages whose tags name no leaf, or len(rs.quotas).
	exprFixed int
	// exprAttr holds the expressions that such messages can still match through their service, source or hostname.
	exprAttr []exprPlan
}

// slowQuota is a plain quota that needs an attribute the filter drops as a tag.
type slowQuota struct {
	i int
	// tags can come from the message's tags or attributes; attrOnly only from its attributes.
	tags     []string
	attrOnly []string
}

// exprPlan splits an expression quota's leaves into those the snapshot or host already supplies and
// those only the message tags or attributes can supply. Leaves that can't be present are in neither.
type exprPlan struct {
	i     int
	known uint16
	check uint16
	// need is the part of check the expression requires; matchExpr tests it first.
	need uint16
	// attr is the part of check the message's service, source or hostname can supply.
	attr uint16
	// only is the part of attr the message's tags can't supply, because the filter drops the tag.
	only uint16
}

// attrs are the payload attributes a log reaches intake with. A field is empty when the plan already resolved it.
type attrs struct {
	service, source, host string
}

func (a attrs) has(t string) bool {
	return isValue(t, "service:", a.service) || isValue(t, "source:", a.source) || isValue(t, "host:", a.host)
}

type leafKind uint8

const (
	leafAbsent leafKind = iota
	leafKnown
	// leafCheck can come from the message's tags or attributes.
	leafCheck
	// leafAttrOnly can only come from the message's attributes.
	leafAttrOnly
)

type planBuilder struct {
	rs     *ruleSet
	snap   *message.TagSnapshot
	filter sources.TagFilter
	remote bool
	have   map[string]struct{}
}

// classify reports how t can be present on logs using this plan, and whether a per-message attribute can supply it.
// A tag counts if it survives into the transport tags, or if it names the service, source or hostname the log is sent with.
func (b *planBuilder) classify(t string) (kind leafKind, attr bool) {
	retained := retainedTag(b.filter, t)
	if retained && hasKey(b.have, t) {
		return leafKnown, false
	}
	switch key, value, _ := strings.Cut(t, ":"); key {
	case "service":
		if !b.snap.HasService() {
			attr = true
		} else if equalFold(value, b.snap.Service()) {
			return leafKnown, false
		}
	case "source":
		attr = true
	case "host":
		if b.remote {
			attr = true
		} else if b.rs.hostTag != "" && equalFold(t, b.rs.hostTag) {
			return leafKnown, false
		}
	}
	switch {
	case retained:
		return leafCheck, attr
	case attr:
		return leafAttrOnly, true
	}
	return leafAbsent, false
}

func newPlan(rs *ruleSet, snap *message.TagSnapshot, f sources.TagFilter, remote bool) *plan {
	b := &planBuilder{rs: rs, snap: snap, filter: f, remote: remote, have: map[string]struct{}{}}
	for t := range snap.All() {
		b.have[asciiLower(t)] = struct{}{}
	}
	local := rs.local != nil && !remote
	p := &plan{rs: rs, filter: f, remote: remote, full: len(rs.quotas), anchors: map[string][]int{}, exprFixed: len(rs.quotas)}
	var flat []string
quotas:
	for i, q := range rs.quotas {
		if q.expr != nil {
			p.rest = append(p.rest, nil)
			continue
		}
		tags := q.tags
		if local {
			tags = rs.local.residual[i]
		}
		start := len(flat)
		var attrOnly []string
		for _, t := range tags {
			switch kind, _ := b.classify(t); kind {
			case leafAbsent:
				flat = flat[:start]
				p.rest = append(p.rest, nil)
				continue quotas
			case leafCheck:
				flat = append(flat, t)
			case leafAttrOnly:
				attrOnly = append(attrOnly, t)
			}
		}
		rest := flat[start:len(flat):len(flat)]
		if attrOnly != nil {
			p.rest = append(p.rest, nil)
			p.slow = append(p.slow, slowQuota{i: i, tags: rest, attrOnly: attrOnly})
			continue
		}
		if len(rest) == 0 {
			p.full = i
			break
		}
		p.rest = append(p.rest, rest)
		p.anchors[rest[0]] = append(p.anchors[rest[0]], i)
		switch key, value, _ := strings.Cut(rest[0], ":"); {
		case key == "service":
			p.serviceAnchors = addAnchor(p.serviceAnchors, value, i)
		case key == "source":
			p.sourceAnchors = addAnchor(p.sourceAnchors, value, i)
		case key == "host" && remote:
			p.hostAnchors = addAnchor(p.hostAnchors, value, i)
		}
	}
	for _, i := range rs.exprIdx {
		if i >= p.full {
			break
		}
		x := rs.quotas[i].expr
		ep := exprPlan{i: i}
		var absent uint16
		for bi, l := range x.leaves {
			bit := uint16(1) << bi
			if local && rs.local.hostMask[i]&bit != 0 {
				ep.known |= bit
				continue
			}
			kind, attr := b.classify(l)
			switch kind {
			case leafKnown:
				ep.known |= bit
				continue
			case leafAbsent:
				absent |= bit
				continue
			case leafAttrOnly:
				ep.only |= bit
			}
			ep.check |= bit
			if attr {
				ep.attr |= bit
			}
		}
		if absent&x.required != 0 {
			continue
		}
		ep.need = ep.check & x.required
		p.exprs = append(p.exprs, ep)
		switch {
		case ep.need&^ep.attr != 0:
		case ep.attr != 0:
			p.exprAttr = append(p.exprAttr, ep)
		case p.exprFixed == len(rs.quotas) && x.eval(ep.known):
			p.exprFixed = i
		}
	}
	p.indexExprs()
	return p
}

// indexExprs fills exprAnchors, loose and looseLeaves from exprs.
func (p *plan) indexExprs() {
	shared := map[string]int{}
	for _, ep := range p.exprs {
		x := p.rs.quotas[ep.i].expr
		for c := ep.need &^ ep.attr; c != 0; c &= c - 1 {
			shared[x.leaves[bits.TrailingZeros16(c)]]++
		}
	}
	for k, ep := range p.exprs {
		x := p.rs.quotas[ep.i].expr
		if must := ep.need &^ ep.attr; must != 0 {
			anchor := ""
			for c := must; c != 0; c &= c - 1 {
				if l := x.leaves[bits.TrailingZeros16(c)]; anchor == "" || shared[l] < shared[anchor] {
					anchor = l
				}
			}
			if p.exprAnchors == nil {
				p.exprAnchors = map[string][]int{}
			}
			p.exprAnchors[anchor] = append(p.exprAnchors[anchor], k)
			continue
		}
		p.loose = append(p.loose, k)
		for c := ep.check &^ ep.only; c != 0; c &= c - 1 {
			if p.looseLeaves == nil {
				p.looseLeaves = map[string]bool{}
			}
			p.looseLeaves[x.leaves[bits.TrailingZeros16(c)]] = true
		}
	}
}

func addAnchor(m map[string][]int, value string, i int) map[string][]int {
	if m == nil {
		m = map[string][]int{}
	}
	m[value] = append(m[value], i)
	return m
}

func hasKey(m map[string]struct{}, k string) bool {
	_, ok := m[k]
	return ok
}

// has reports whether leaf b of x is present on a message with msgTags and attributes a.
func (ep *exprPlan) has(x *expr, b int, msgTags []string, a attrs) bool {
	l := x.leaves[b]
	if ep.only&(1<<b) != 0 {
		return a.has(l)
	}
	return msgHas(msgTags, a, l)
}

// matchExpr returns the first expression quota before best that the snapshot plus msgTags and a match, or best.
func (p *plan) matchExpr(best int, msgTags []string, a attrs) int {
	if !p.rs.namesLeaf(msgTags) {
		return p.matchAttr(best, a)
	}
	if len(p.exprAnchors) == 0 {
		// Scanning is cheaper than looking each tag up again when there is no index to skip through.
		return p.firstExpr(p.loose, best, msgTags, a)
	}
	if p.namesLoose(msgTags) {
		best = p.firstExpr(p.loose, best, msgTags, a)
	} else {
		best = p.matchAttr(best, a)
	}
	for _, t := range msgTags {
		if candidates := lookupLower(p.exprAnchors, t); len(candidates) > 0 {
			best = p.firstExpr(candidates, best, msgTags, a)
		}
	}
	return best
}

func (p *plan) namesLoose(msgTags []string) bool {
	if len(p.looseLeaves) == 0 {
		return false
	}
	for _, t := range msgTags {
		if lookupLower(p.looseLeaves, t) {
			return true
		}
	}
	return false
}

// firstExpr returns the quota of the first of p.exprs[candidates] before best that the message matches, or best.
func (p *plan) firstExpr(candidates []int, best int, msgTags []string, a attrs) int {
next:
	for _, k := range candidates {
		ep := &p.exprs[k]
		if ep.i >= best {
			break
		}
		x := p.rs.quotas[ep.i].expr
		for c := ep.need; c != 0; c &= c - 1 {
			if !ep.has(x, bits.TrailingZeros16(c), msgTags, a) {
				continue next
			}
		}
		mask := ep.known | ep.need
		for c := ep.check &^ ep.need; c != 0; c &= c - 1 {
			if b := bits.TrailingZeros16(c); ep.has(x, b, msgTags, a) {
				mask |= 1 << b
			}
		}
		if x.eval(mask) {
			return ep.i
		}
	}
	return best
}

// matchAttr is matchExpr for messages whose tags name no expression leaf, so only their attributes vary.
func (p *plan) matchAttr(best int, a attrs) int {
	best = min(best, p.exprFixed)
next:
	for _, ep := range p.exprAttr {
		if ep.i >= best {
			break
		}
		x := p.rs.quotas[ep.i].expr
		mask := ep.known
		for c := ep.attr; c != 0; c &= c - 1 {
			b := bits.TrailingZeros16(c)
			if a.has(x.leaves[b]) {
				mask |= 1 << b
			} else if ep.need&(1<<b) != 0 {
				continue next
			}
		}
		if x.eval(mask) {
			return ep.i
		}
	}
	return best
}

// match returns the index of the first plain quota matched by the snapshot plus msgTags and a, or len(rs.quotas).
func (p *plan) match(msgTags []string, a attrs) int {
	best := p.full
	for _, s := range p.slow {
		if s.i >= best {
			break
		}
		if hasAll(msgTags, a, s.tags) && hasAllAttrs(a, s.attrOnly) {
			best = s.i
			break
		}
	}
	if len(p.anchors) == 0 {
		return best
	}
	for _, t := range msgTags {
		if candidates := lookupLower(p.anchors, t); len(candidates) > 0 {
			best = p.first(candidates, best, msgTags, a)
		}
	}
	if a.service != "" && len(p.serviceAnchors) > 0 {
		best = p.first(lookupLower(p.serviceAnchors, a.service), best, msgTags, a)
	}
	if a.source != "" && len(p.sourceAnchors) > 0 {
		best = p.first(lookupLower(p.sourceAnchors, a.source), best, msgTags, a)
	}
	if a.host != "" && len(p.hostAnchors) > 0 {
		best = p.first(lookupLower(p.hostAnchors, a.host), best, msgTags, a)
	}
	return best
}

// first returns the earliest candidate before best whose remaining tags the message has, or best.
func (p *plan) first(candidates []int, best int, msgTags []string, a attrs) int {
	for _, i := range candidates {
		if i >= best {
			break
		}
		if hasAll(msgTags, a, p.rest[i][1:]) {
			return i
		}
	}
	return best
}

func hasAll(msgTags []string, a attrs, want []string) bool {
	for _, t := range want {
		if !msgHas(msgTags, a, t) {
			return false
		}
	}
	return true
}

func hasAllAttrs(a attrs, want []string) bool {
	for _, t := range want {
		if !a.has(t) {
			return false
		}
	}
	return true
}

func msgHas(msgTags []string, a attrs, t string) bool {
	return containsFold(msgTags, t) || a.has(t)
}

func containsFold(tags []string, tag string) bool {
	for _, t := range tags {
		if equalFold(t, tag) {
			return true
		}
	}
	return false
}

func isValue(tag, prefix, value string) bool {
	if value == "" {
		return false
	}
	v, ok := strings.CutPrefix(tag, prefix)
	return ok && equalFold(v, value)
}

// lookupLower returns m[asciiLower(k)], folding short keys on the stack instead of allocating.
func lookupLower[V any](m map[string]V, k string) V {
	var buf [128]byte
	if len(k) > len(buf) {
		return m[asciiLower(k)]
	}
	for i := 0; i < len(k); i++ {
		buf[i] = lowerASCII(k[i])
	}
	return m[string(buf[:len(k)])]
}

// equalFold is strings.EqualFold restricted to ASCII, matching how tag filters fold.
func equalFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		if a[i] != b[i] && lowerASCII(a[i]) != lowerASCII(b[i]) {
			return false
		}
	}
	return true
}

func asciiLower(s string) string {
	for i := 0; i < len(s); i++ {
		if 'A' <= s[i] && s[i] <= 'Z' {
			b := []byte(s)
			for j := i; j < len(b); j++ {
				b[j] = lowerASCII(b[j])
			}
			return string(b)
		}
	}
	return s
}

func lowerASCII(c byte) byte {
	if 'A' <= c && c <= 'Z' {
		return c + 'a' - 'A'
	}
	return c
}

func (rs *ruleSet) planFor(snap *message.TagSnapshot, f sources.TagFilter, remote bool) *plan {
	p, _ := snap.Cached().(*plan)
	if p == nil || p.rs != rs || p.filter != f {
		p = newPlan(rs, snap, f, remote)
		snap.SetCached(p)
		return p
	}
	if p.remote == remote {
		return p
	}
	if o := p.other.Load(); o != nil {
		return o
	}
	o := newPlan(rs, snap, f, remote)
	p.other.Store(o)
	return o
}

// match returns the first quota that o matches, or nil. A tag counts as present if it survives into o's transport
// tags, comes from the host for local logs, or names the service, source or hostname (the message's own, else the
// agent's) that o is sent with.
func (rs *ruleSet) match(o *message.Origin, hostname string) *quota {
	remote := hostname != "" && !equalFold(hostname, rs.hostname)
	var hv *hostView
	if rs.local != nil && !remote {
		if hv = rs.local; hv.full == 0 {
			return rs.quotas[0]
		}
	}
	var f sources.TagFilter
	if o != nil && o.LogSource != nil {
		f, _ = o.LogSource.TagFilter()
	}
	if snap, msgTags, service, ok := o.TagSnapshot(); ok {
		// Without host leaves or host tags, remote and local logs share a plan.
		remote = remote && (rs.usesHost || rs.local != nil)
		p := rs.planFor(snap, f, remote)
		a := attrs{service: service}
		if rs.usesSource {
			a.source = o.Source()
		}
		if remote {
			a.host = hostname
		}
		i := p.match(msgTags, a)
		if len(rs.exprIdx) > 0 {
			i = p.matchExpr(i, msgTags, a)
		}
		if i < len(rs.quotas) {
			return rs.quotas[i]
		}
		return nil
	}
	a := attrs{service: o.Service(), source: o.Source(), host: hostname}
	if !remote {
		a.host = rs.hostname
	}
	if i := rs.fallbackExpr(o, hv, f, a, rs.fallbackPlain(o, hv, f, a)); i < len(rs.quotas) {
		return rs.quotas[i]
	}
	return nil
}

// present reports whether t survives into o's transport tags or names one of its attributes a.
func present(o *message.Origin, f sources.TagFilter, a attrs, t string) bool {
	return a.has(t) || (retainedTag(f, t) && o.HasTag(t))
}

func (rs *ruleSet) fallbackPlain(o *message.Origin, hv *hostView, f sources.TagFilter, a attrs) int {
next:
	for i, q := range rs.quotas {
		if q.expr != nil {
			continue
		}
		tags := q.tags
		if hv != nil {
			tags = hv.residual[i]
		}
		for _, t := range tags {
			if !present(o, f, a, t) {
				continue next
			}
		}
		return i
	}
	return len(rs.quotas)
}

func (rs *ruleSet) fallbackExpr(o *message.Origin, hv *hostView, f sources.TagFilter, a attrs, best int) int {
	for _, i := range rs.exprIdx {
		if i >= best {
			break
		}
		x := rs.quotas[i].expr
		var mask uint16
		if hv != nil {
			mask = hv.hostMask[i]
		}
		for b, l := range x.leaves {
			if bit := uint16(1) << b; mask&bit == 0 && present(o, f, a, l) {
				mask |= bit
			}
		}
		if x.eval(mask) {
			return i
		}
	}
	return best
}
