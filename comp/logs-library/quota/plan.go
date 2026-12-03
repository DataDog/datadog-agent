// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package quota

import (
	"math/bits"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/DataDog/datadog-agent/pkg/logs/message"
	"github.com/DataDog/datadog-agent/pkg/logs/sources"
)

// plan is the result of matching one rule set against one tag snapshot under one tag filter.
type plan struct {
	rs     *ruleSet
	filter sources.TagFilter
	// local plans match the host view's residual tags. other caches the opposite plan for mixed local and remote streams.
	local bool
	other atomic.Pointer[plan]
	// full is the index of the first quota the snapshot satisfies alone, or len(rs.quotas).
	full int
	// rest[i] lists the tags quota i still needs from the message, for i < full, or nil if the filter drops one.
	rest    [][]string
	anchors map[string][]int
	// serviceAnchors holds the anchors on service:<value> keyed by value, for messages carrying their own service.
	serviceAnchors map[string][]int
	// sourceAnchors holds the anchors on source:<value> keyed by value; the source can change per message.
	sourceAnchors map[string][]int
	exprs         []exprPlan
	// exprFixed is the first expression quota the snapshot and host satisfy for messages whose tags name no leaf, or len(rs.quotas).
	exprFixed int
	// exprAttr holds the expressions that such messages can still match through their service or source.
	exprAttr []exprPlan
}

// exprPlan splits an expression quota's leaves into those the snapshot or host already supplies and
// those only the message tags or service can supply. Leaves the tag filter drops are in neither.
type exprPlan struct {
	i     int
	known uint16
	check uint16
	// need is the part of check the expression requires; matchExpr tests it first.
	need uint16
	// attr is the part of check the message's service or source can supply.
	attr uint16
}

func newPlan(rs *ruleSet, snap *message.TagSnapshot, f sources.TagFilter, local bool) *plan {
	have := map[string]struct{}{}
	for t := range snap.All() {
		have[asciiLower(t)] = struct{}{}
	}
	if rs.hostTag != "" {
		have[rs.hostTag] = struct{}{}
	}
	p := &plan{rs: rs, filter: f, local: local, full: len(rs.quotas), anchors: map[string][]int{}, exprFixed: len(rs.quotas)}
	var flat []string
	for i, q := range rs.quotas {
		if q.expr != nil {
			p.rest = append(p.rest, nil)
			continue
		}
		tags := q.tags
		if local {
			tags = rs.local.residual[i]
		}
		if !retainedBy(f, tags) {
			p.rest = append(p.rest, nil)
			continue
		}
		start := len(flat)
		for _, t := range tags {
			if _, ok := have[t]; !ok {
				flat = append(flat, t)
			}
		}
		rest := flat[start:len(flat):len(flat)]
		if len(rest) == 0 {
			p.full = i
			break
		}
		p.rest = append(p.rest, rest)
		p.anchors[rest[0]] = append(p.anchors[rest[0]], i)
		if service, ok := strings.CutPrefix(rest[0], "service:"); ok {
			if p.serviceAnchors == nil {
				p.serviceAnchors = map[string][]int{}
			}
			p.serviceAnchors[service] = append(p.serviceAnchors[service], i)
		}
		if source, ok := strings.CutPrefix(rest[0], "source:"); ok {
			if p.sourceAnchors == nil {
				p.sourceAnchors = map[string][]int{}
			}
			p.sourceAnchors[source] = append(p.sourceAnchors[source], i)
		}
	}
	for _, i := range rs.exprIdx {
		if i >= p.full {
			break
		}
		x := rs.quotas[i].expr
		ep := exprPlan{i: i}
		var dropped uint16
		for b, l := range x.leaves {
			bit := uint16(1) << b
			switch {
			case local && rs.local.hostMask[i]&bit != 0:
				ep.known |= bit
			case !retainedTag(f, l):
				dropped |= bit
			case hasKey(have, l):
				ep.known |= bit
			default:
				ep.check |= bit
			}
		}
		if dropped&x.required != 0 {
			continue
		}
		ep.need = ep.check & x.required
		for c := ep.check; c != 0; c &= c - 1 {
			b := bits.TrailingZeros16(c)
			if l := x.leaves[b]; strings.HasPrefix(l, "source:") || (!snap.HasService() && strings.HasPrefix(l, "service:")) {
				ep.attr |= 1 << b
			}
		}
		p.exprs = append(p.exprs, ep)
		switch {
		case ep.need&^ep.attr != 0:
		case ep.attr != 0:
			p.exprAttr = append(p.exprAttr, ep)
		case p.exprFixed == len(rs.quotas) && x.eval(ep.known):
			p.exprFixed = i
		}
	}
	return p
}

func hasKey(m map[string]struct{}, k string) bool {
	_, ok := m[k]
	return ok
}

// matchExpr returns the first expression quota before best that the snapshot plus msgTags, service and source match, or best.
func (p *plan) matchExpr(best int, msgTags []string, service, source string) int {
	if !p.rs.namesLeaf(msgTags) {
		return p.matchAttr(best, service, source)
	}
next:
	for _, ep := range p.exprs {
		if ep.i >= best {
			break
		}
		x := p.rs.quotas[ep.i].expr
		for c := ep.need; c != 0; c &= c - 1 {
			if !msgHas(msgTags, service, source, x.leaves[bits.TrailingZeros16(c)]) {
				continue next
			}
		}
		mask := ep.known | ep.need
		for c := ep.check &^ ep.need; c != 0; c &= c - 1 {
			b := bits.TrailingZeros16(c)
			if l := x.leaves[b]; msgHas(msgTags, service, source, l) {
				mask |= 1 << b
			}
		}
		if x.eval(mask) {
			return ep.i
		}
	}
	return best
}

// matchAttr is matchExpr for messages whose tags name no expression leaf, so only their service and source vary.
func (p *plan) matchAttr(best int, service, source string) int {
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
			if l := x.leaves[b]; isValue(l, "service:", service) || isValue(l, "source:", source) {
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

// match returns the index of the first quota matched by the snapshot plus msgTags and service, or len(rs.quotas).
func (p *plan) match(msgTags []string, service string) int {
	best := p.full
	if len(p.anchors) == 0 {
		return best
	}
	for _, t := range msgTags {
		if candidates := lookupLower(p.anchors, t); len(candidates) > 0 {
			best = p.first(candidates, best, msgTags, service)
		}
	}
	if service != "" && len(p.serviceAnchors) > 0 {
		best = p.first(lookupLower(p.serviceAnchors, service), best, msgTags, service)
	}
	return best
}

// first returns the earliest candidate before best whose remaining tags the message has, or best.
func (p *plan) first(candidates []int, best int, msgTags []string, service string) int {
	for _, i := range candidates {
		if i >= best {
			break
		}
		if hasAll(msgTags, service, p.rest[i][1:]) {
			return i
		}
	}
	return best
}

func hasAll(msgTags []string, service string, want []string) bool {
	for _, t := range want {
		if !containsFold(msgTags, t) && !isValue(t, "service:", service) {
			return false
		}
	}
	return true
}

// matchSource is match for rule sets that name source:, which can change per message.
func (p *plan) matchSource(msgTags []string, service, source string) int {
	best := p.full
	if len(p.anchors) == 0 {
		return best
	}
	first := func(candidates []int) {
		for _, i := range candidates {
			if i >= best {
				return
			}
			if !slices.ContainsFunc(p.rest[i][1:], func(t string) bool { return !msgHas(msgTags, service, source, t) }) {
				best = i
				return
			}
		}
	}
	for _, t := range msgTags {
		first(lookupLower(p.anchors, t))
	}
	if service != "" {
		first(lookupLower(p.serviceAnchors, service))
	}
	if source != "" {
		first(lookupLower(p.sourceAnchors, source))
	}
	return best
}

func msgHas(msgTags []string, service, source, t string) bool {
	return containsFold(msgTags, t) || isValue(t, "service:", service) || isValue(t, "source:", source)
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

func (rs *ruleSet) planFor(snap *message.TagSnapshot, f sources.TagFilter, local bool) *plan {
	p, _ := snap.Cached().(*plan)
	if p == nil || p.rs != rs || p.filter != f {
		p = newPlan(rs, snap, f, local)
		snap.SetCached(p)
		return p
	}
	if p.local == local {
		return p
	}
	if o := p.other.Load(); o != nil {
		return o
	}
	o := newPlan(rs, snap, f, local)
	p.other.Store(o)
	return o
}

// match returns the first quota that o matches, counting a tag as present if it survives into o's transport tags or, for local logs, comes from the host, or nil.
func (rs *ruleSet) match(o *message.Origin, hostname string) *quota {
	var hv *hostView
	if rs.local != nil {
		if hv = rs.localView(hostname); hv != nil && hv.full == 0 {
			return rs.quotas[0]
		}
	}
	var f sources.TagFilter
	if o != nil && o.LogSource != nil {
		f, _ = o.LogSource.TagFilter()
	}
	if snap, msgTags, service, ok := o.TagSnapshot(); ok {
		p := rs.planFor(snap, f, hv != nil)
		var i int
		var source string
		if rs.usesSource {
			source = o.Source()
			i = p.matchSource(msgTags, service, source)
		} else {
			i = p.match(msgTags, service)
		}
		if len(rs.exprIdx) > 0 {
			i = p.matchExpr(i, msgTags, service, source)
		}
		if i < len(rs.quotas) {
			return rs.quotas[i]
		}
		return nil
	}
	if len(rs.exprIdx) > 0 || rs.usesPayload {
		if i := rs.fallbackExpr(o, hv, f, rs.fallbackPlain(o, hv, f)); i < len(rs.quotas) {
			return rs.quotas[i]
		}
		return nil
	}
	if hv != nil {
		for i, tags := range hv.residual {
			if hasTags(o, tags) && retainedBy(f, tags) {
				return rs.quotas[i]
			}
		}
		return nil
	}
	for _, q := range rs.quotas {
		if hasTags(o, q.tags) && retainedBy(f, q.tags) {
			return q
		}
	}
	return nil
}

func hasTags(o *message.Origin, tags []string) bool {
	for _, t := range tags {
		if !o.HasTag(t) {
			return false
		}
	}
	return true
}

func (rs *ruleSet) fallbackPlain(o *message.Origin, hv *hostView, f sources.TagFilter) int {
	for i, q := range rs.quotas {
		tags := q.tags
		if hv != nil {
			tags = hv.residual[i]
		}
		if q.expr == nil && rs.hasTags(o, tags) && retainedBy(f, tags) {
			return i
		}
	}
	return len(rs.quotas)
}

func (rs *ruleSet) fallbackExpr(o *message.Origin, hv *hostView, f sources.TagFilter, best int) int {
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
			if bit := uint16(1) << b; mask&bit == 0 && retainedTag(f, l) && rs.hasTag(o, l) {
				mask |= bit
			}
		}
		if x.eval(mask) {
			return i
		}
	}
	return best
}
