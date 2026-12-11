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
	"weak"

	"github.com/DataDog/datadog-agent/pkg/logs/message"
	"github.com/DataDog/datadog-agent/pkg/logs/sources"
)

// A tag snapshot's plan is split in two so that its size doesn't grow with tailers × quotas:
//
//   - a view classifies every quota as if the snapshot held no tags. It depends only on the compiled quotas, the tag
//     filter and whether logs are local, so every snapshot with the same filter shares it.
//   - a delta classifies, against the snapshot's tags, only the quotas that name one of them. It depends only on
//     which of those tags the snapshot holds, so snapshots that agree on them share it.
//
// Knowing a tag only makes a plain quota easier to match, so the view never matches a plain quota the snapshot
// doesn't, and taking the first match of either gives the snapshot's. Expressions can hold because a tag is absent,
// so the view skips the expressions in the delta.
//
// Views and deltas live in the compiled quotas, in a fixed number of slots, and plans name them by slot. A plan holds
// its compiled quotas weakly, so plans left on idle snapshots don't keep a superseded rule set alive.

const (
	maxViews  = 32
	maxDeltas = 256
)

// index is what match walks per message for a set of quotas classified against one set of known tags.
type index struct {
	// full lists, ascending, the plain quotas the known tags satisfy alone.
	full    []int
	anchors map[string][]cand
	// serviceAnchors, sourceAnchors and hostAnchors hold the anchors on service:, source: and host:<value>
	// keyed by value, for the attributes that can change per message.
	serviceAnchors map[string][]cand
	sourceAnchors  map[string][]cand
	hostAnchors    map[string][]cand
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
	// fixed lists, ascending, the expression quotas the known tags and host satisfy for messages whose tags name no leaf.
	fixed []int
	// exprAttr holds the expressions that such messages can still match through their service, source or hostname.
	exprAttr []exprPlan
	// skip, on a delta, has a bit set for each expression quota it classifies, which the view must skip.
	skip bitset
	// coversPlain and coversExpr, on a delta, report that it classifies every plain or expression quota, so match
	// doesn't walk the view for them.
	coversPlain, coversExpr bool
}

// cand is a plain quota reached through one of its tags, with the tags it still needs besides that one.
type cand struct {
	i    int
	rest []string
}

// slowQuota is a plain quota that needs an attribute the filter drops as a tag.
type slowQuota struct {
	i int
	// tags can come from the message's tags or attributes; attrOnly only from its attributes.
	tags     []string
	attrOnly []string
}

// exprPlan splits an expression quota's leaves into those the known tags or host already supply and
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

type bitset []uint64

func (s bitset) has(i int) bool {
	w := i >> 6
	return w < len(s) && s[w]&(1<<(i&63)) != 0
}

func (s *bitset) set(i, n int) {
	if *s == nil {
		*s = make(bitset, (n+63)/64)
	}
	(*s)[i>>6] |= 1 << (i & 63)
}

// excluded is the quotas a lookup must pass over: expired ones, and for a view the expressions its delta replaces.
type excluded struct {
	dead, skip bitset
}

func (e excluded) has(i int) bool {
	return e.dead.has(i) || e.skip.has(i)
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
	c      *compiled
	filter sources.TagFilter
	remote bool
	// have holds the snapshot's tags that some quota names; nil for a view.
	have map[string]struct{}
	// service is the snapshot's service, or "".
	service string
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
		if b.service == "" {
			attr = true
		} else if value == b.service {
			return leafKnown, false
		}
	case "source":
		attr = true
	case "host":
		if b.remote {
			attr = true
		} else if b.c.hostTag != "" && t == b.c.hostTag {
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

// build classifies the quotas in only, ascending, or every quota when only is nil.
func (b *planBuilder) build(only []int) *index {
	c := b.c
	n := len(c.quotas)
	if only != nil {
		n = len(only)
	}
	local := c.local != nil && !b.remote
	ix := &index{}
	var flat []string
	var exprIdx []int
quotas:
	for k := range n {
		i := k
		if only != nil {
			i = only[k]
		}
		q := c.quotas[i]
		if q.expr != nil {
			exprIdx = append(exprIdx, i)
			continue
		}
		tags := q.tags
		if local {
			tags = c.local.residual[i]
		}
		start := len(flat)
		var attrOnly []string
		for _, t := range tags {
			switch kind, _ := b.classify(t); kind {
			case leafAbsent:
				flat = flat[:start]
				continue quotas
			case leafCheck:
				flat = append(flat, t)
			case leafAttrOnly:
				attrOnly = append(attrOnly, t)
			}
		}
		rest := flat[start:len(flat):len(flat)]
		switch {
		case attrOnly != nil:
			ix.slow = append(ix.slow, slowQuota{i: i, tags: rest, attrOnly: attrOnly})
		case len(rest) == 0:
			ix.full = append(ix.full, i)
		default:
			cd := cand{i: i, rest: rest[1:]}
			ix.anchors = addCand(ix.anchors, rest[0], cd)
			switch key, value, _ := strings.Cut(rest[0], ":"); {
			case key == "service":
				ix.serviceAnchors = addCand(ix.serviceAnchors, value, cd)
			case key == "source":
				ix.sourceAnchors = addCand(ix.sourceAnchors, value, cd)
			case key == "host" && b.remote:
				ix.hostAnchors = addCand(ix.hostAnchors, value, cd)
			}
		}
	}
	for _, i := range exprIdx {
		x := c.quotas[i].expr
		ep := exprPlan{i: i}
		var absent uint16
		for bi, l := range x.leaves {
			bit := uint16(1) << bi
			if local && c.local.hostMask[i]&bit != 0 {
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
		ix.exprs = append(ix.exprs, ep)
		switch {
		case ep.need&^ep.attr != 0:
		case ep.attr != 0:
			ix.exprAttr = append(ix.exprAttr, ep)
		case x.eval(ep.known):
			ix.fixed = append(ix.fixed, i)
		}
	}
	ix.indexExprs(c)
	return ix
}

// indexExprs fills exprAnchors, loose and looseLeaves from exprs.
func (ix *index) indexExprs(c *compiled) {
	shared := map[string]int{}
	for _, ep := range ix.exprs {
		x := c.quotas[ep.i].expr
		for m := ep.need &^ ep.attr; m != 0; m &= m - 1 {
			shared[x.leaves[bits.TrailingZeros16(m)]]++
		}
	}
	for k, ep := range ix.exprs {
		x := c.quotas[ep.i].expr
		if must := ep.need &^ ep.attr; must != 0 {
			anchor := ""
			for m := must; m != 0; m &= m - 1 {
				if l := x.leaves[bits.TrailingZeros16(m)]; anchor == "" || shared[l] < shared[anchor] {
					anchor = l
				}
			}
			if ix.exprAnchors == nil {
				ix.exprAnchors = map[string][]int{}
			}
			ix.exprAnchors[anchor] = append(ix.exprAnchors[anchor], k)
			continue
		}
		ix.loose = append(ix.loose, k)
		for m := ep.check &^ ep.only; m != 0; m &= m - 1 {
			if ix.looseLeaves == nil {
				ix.looseLeaves = map[string]bool{}
			}
			ix.looseLeaves[x.leaves[bits.TrailingZeros16(m)]] = true
		}
	}
}

func addCand(m map[string][]cand, key string, cd cand) map[string][]cand {
	if m == nil {
		m = map[string][]cand{}
	}
	m[key] = append(m[key], cd)
	return m
}

func hasKey(m map[string]struct{}, k string) bool {
	_, ok := m[k]
	return ok
}

// firstLive returns the first of ascending that isn't excluded and is before best, or best.
func firstLive(ascending []int, best int, ex excluded) int {
	for _, i := range ascending {
		if i >= best {
			break
		}
		if !ex.has(i) {
			return i
		}
	}
	return best
}

// has reports whether leaf b of x is present on a message with msgTags and attributes a.
func (ep *exprPlan) has(x *expr, b int, msgTags []string, a attrs) bool {
	l := x.leaves[b]
	if ep.only&(1<<b) != 0 {
		return a.has(l)
	}
	return msgHas(msgTags, a, l)
}

// matchExpr returns the first expression quota before best that the known tags plus msgTags and a match, or best.
// named reports whether msgTags name any expression leaf.
func (ix *index) matchExpr(c *compiled, best int, ex excluded, named bool, msgTags []string, a attrs) int {
	if !named {
		return ix.matchAttr(c, best, ex, a)
	}
	if len(ix.exprAnchors) == 0 {
		// Scanning is cheaper than looking each tag up again when there is no index to skip through.
		return ix.firstExpr(c, ix.loose, best, ex, msgTags, a)
	}
	if ix.namesLoose(msgTags) {
		best = ix.firstExpr(c, ix.loose, best, ex, msgTags, a)
	} else {
		best = ix.matchAttr(c, best, ex, a)
	}
	for _, t := range msgTags {
		if candidates := ix.exprAnchors[t]; len(candidates) > 0 {
			best = ix.firstExpr(c, candidates, best, ex, msgTags, a)
		}
	}
	return best
}

func (ix *index) namesLoose(msgTags []string) bool {
	if len(ix.looseLeaves) == 0 {
		return false
	}
	for _, t := range msgTags {
		if ix.looseLeaves[t] {
			return true
		}
	}
	return false
}

// firstExpr returns the quota of the first of ix.exprs[candidates] before best that the message matches, or best.
func (ix *index) firstExpr(c *compiled, candidates []int, best int, ex excluded, msgTags []string, a attrs) int {
next:
	for _, k := range candidates {
		ep := &ix.exprs[k]
		if ep.i >= best {
			break
		}
		if ex.has(ep.i) {
			continue
		}
		x := c.quotas[ep.i].expr
		for m := ep.need; m != 0; m &= m - 1 {
			if !ep.has(x, bits.TrailingZeros16(m), msgTags, a) {
				continue next
			}
		}
		mask := ep.known | ep.need
		for m := ep.check &^ ep.need; m != 0; m &= m - 1 {
			if b := bits.TrailingZeros16(m); ep.has(x, b, msgTags, a) {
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
func (ix *index) matchAttr(c *compiled, best int, ex excluded, a attrs) int {
	best = firstLive(ix.fixed, best, ex)
next:
	for _, ep := range ix.exprAttr {
		if ep.i >= best {
			break
		}
		if ex.has(ep.i) {
			continue
		}
		x := c.quotas[ep.i].expr
		mask := ep.known
		for m := ep.attr; m != 0; m &= m - 1 {
			b := bits.TrailingZeros16(m)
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

// match returns the first plain quota before best matched by the known tags plus msgTags and a, or best.
func (ix *index) match(best int, dead bitset, msgTags []string, a attrs) int {
	ex := excluded{dead: dead}
	best = firstLive(ix.full, best, ex)
	for _, s := range ix.slow {
		if s.i >= best {
			break
		}
		if !dead.has(s.i) && hasAll(msgTags, a, s.tags) && hasAllAttrs(a, s.attrOnly) {
			best = s.i
			break
		}
	}
	if len(ix.anchors) == 0 {
		return best
	}
	for _, t := range msgTags {
		if candidates := ix.anchors[t]; len(candidates) > 0 {
			best = first(candidates, best, dead, msgTags, a)
		}
	}
	if a.service != "" && len(ix.serviceAnchors) > 0 {
		best = first(ix.serviceAnchors[a.service], best, dead, msgTags, a)
	}
	if a.source != "" && len(ix.sourceAnchors) > 0 {
		best = first(ix.sourceAnchors[a.source], best, dead, msgTags, a)
	}
	if a.host != "" && len(ix.hostAnchors) > 0 {
		best = first(ix.hostAnchors[a.host], best, dead, msgTags, a)
	}
	return best
}

// first returns the earliest live candidate before best whose remaining tags the message has, or best.
func first(candidates []cand, best int, dead bitset, msgTags []string, a attrs) int {
	for _, cd := range candidates {
		if cd.i >= best {
			break
		}
		if !dead.has(cd.i) && hasAll(msgTags, a, cd.rest) {
			return cd.i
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
	return slices.Contains(msgTags, t) || a.has(t)
}

func isValue(tag, prefix, value string) bool {
	if value == "" {
		return false
	}
	v, ok := strings.CutPrefix(tag, prefix)
	return ok && v == value
}

// plan is what one tag snapshot matches with under one compiled quota set, tag filter and locality.
type plan struct {
	c      weak.Pointer[compiled]
	filter sources.TagFilter
	// remote plans are for logs whose hostname is not the agent's, so host: is checked per message.
	// other caches the opposite plan for snapshots shared by local and remote logs.
	remote bool
	other  atomic.Pointer[plan]
	// view and delta are slots in c, or -1. ownView and ownDelta hold them instead when c's slots ran out.
	view, delta int
	ownView     *index
	ownDelta    *index
}

func (p *plan) indexes(c *compiled) (view, delta *index) {
	view, delta = p.ownView, p.ownDelta
	if p.view >= 0 {
		view = c.views[p.view].Load()
	}
	if p.delta >= 0 {
		delta = c.deltas[p.delta].Load()
	}
	return view, delta
}

// viewKey identifies a view: views for tag filters with the same cache key behave the same.
type viewKey struct {
	filter any
	remote bool
}

// deltaKey identifies a delta: tags lists, sorted and NUL-separated, the snapshot's tags some quota names.
type deltaKey struct {
	viewKey
	hasService bool
	// service is the snapshot's service when some quota names it.
	service string
	tags    string
}

// cacheKeyer is implemented by tag filters that behave the same as any other filter with an equal key.
type cacheKeyer interface {
	CacheKey() any
}

func filterKey(f sources.TagFilter) any {
	if k, ok := f.(cacheKeyer); ok {
		return k.CacheKey()
	}
	return f
}

// viewFor returns the slot of the view for f and remote, or -1 and the view when the slots ran out.
func (c *compiled) viewFor(f sources.TagFilter, remote bool) (int, *index) {
	k := viewKey{filter: filterKey(f), remote: remote}
	c.mu.Lock()
	defer c.mu.Unlock()
	if s, ok := c.viewSlots[k]; ok {
		return s, nil
	}
	v := (&planBuilder{c: c, filter: f, remote: remote}).build(nil)
	if len(c.viewSlots) >= maxViews {
		return -1, v
	}
	s := len(c.viewSlots)
	if c.viewSlots == nil {
		c.viewSlots = map[viewKey]int{}
	}
	c.viewSlots[k] = s
	c.views[s].Store(v)
	return s, nil
}

// deltaFor returns the slot of the delta for snap under f and remote, or -1 and the delta when the slots ran out,
// or -1 and nil when no quota names any of snap's tags.
func (c *compiled) deltaFor(snap *message.TagSnapshot, f sources.TagFilter, remote bool) (int, *index) {
	var named []string
	for t := range snap.All() {
		if _, ok := c.byTag[t]; ok {
			named = append(named, t)
		}
	}
	if len(named) == 0 {
		return -1, nil
	}
	slices.Sort(named)
	named = slices.Compact(named)
	k := deltaKey{viewKey: viewKey{filter: filterKey(f), remote: remote}, hasService: snap.HasService(), tags: strings.Join(named, "\x00")}
	if _, ok := c.byTag["service:"+snap.Service()]; ok && snap.HasService() {
		k.service = snap.Service()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if s, ok := c.deltaSlots[k]; ok {
		return s, nil
	}
	var affected []int
	b := &planBuilder{c: c, filter: f, remote: remote, have: make(map[string]struct{}, len(named)), service: snap.Service()}
	for _, t := range named {
		b.have[t] = struct{}{}
		affected = append(affected, c.byTag[t]...)
	}
	slices.Sort(affected)
	affected = slices.Compact(affected)
	d := b.build(affected)
	exprs := 0
	for _, i := range affected {
		if c.quotas[i].expr != nil {
			d.skip.set(i, len(c.quotas))
			exprs++
		}
	}
	d.coversExpr = exprs == len(c.exprIdx)
	d.coversPlain = len(affected)-exprs == len(c.quotas)-len(c.exprIdx)
	if len(c.deltaSlots) >= maxDeltas {
		return -1, d
	}
	s := len(c.deltaSlots)
	if c.deltaSlots == nil {
		c.deltaSlots = map[deltaKey]int{}
	}
	c.deltaSlots[k] = s
	c.deltas[s].Store(d)
	return s, nil
}

func (c *compiled) newPlan(snap *message.TagSnapshot, f sources.TagFilter, remote bool) *plan {
	p := &plan{c: c.self, filter: f, remote: remote}
	p.view, p.ownView = c.viewFor(f, remote)
	p.delta, p.ownDelta = c.deltaFor(snap, f, remote)
	return p
}

func (rs *ruleSet) planFor(snap *message.TagSnapshot, f sources.TagFilter, remote bool) *plan {
	c := rs.compiled
	p, _ := snap.Cached().(*plan)
	if p == nil || p.c != c.self || p.filter != f {
		p = c.newPlan(snap, f, remote)
		snap.SetCached(p)
		return p
	}
	if p.remote == remote {
		return p
	}
	if o := p.other.Load(); o != nil {
		return o
	}
	o := c.newPlan(snap, f, remote)
	p.other.Store(o)
	return o
}

// match returns the first live quota that o matches, or nil. A tag counts as present if it survives into o's
// transport tags, comes from the host for local logs, or names the service, source or hostname (the message's own,
// else the agent's) that o is sent with.
func (rs *ruleSet) match(o *message.Origin, hostname string) *quota {
	remote := hostname != "" && hostname != rs.hostname
	var hv *hostView
	if rs.local != nil && !remote {
		hv = rs.local
		if rs.localFirst >= 0 {
			return rs.quotas[rs.localFirst]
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
		if i := rs.matchPlan(p, msgTags, a); i < len(rs.quotas) {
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

// matchPlan returns the index of the first live quota that p's snapshot plus msgTags and a match, or len(rs.quotas).
func (rs *ruleSet) matchPlan(p *plan, msgTags []string, a attrs) int {
	c := rs.compiled
	view, delta := p.indexes(c)
	i := len(rs.quotas)
	if delta == nil || !delta.coversPlain {
		i = view.match(i, rs.dead, msgTags, a)
	}
	if delta != nil {
		i = delta.match(i, rs.dead, msgTags, a)
	}
	if len(rs.exprIdx) == 0 {
		return i
	}
	named := c.namesLeaf(msgTags)
	if delta == nil {
		return view.matchExpr(c, i, excluded{dead: rs.dead}, named, msgTags, a)
	}
	if !delta.coversExpr {
		i = view.matchExpr(c, i, excluded{dead: rs.dead, skip: delta.skip}, named, msgTags, a)
	}
	return delta.matchExpr(c, i, excluded{dead: rs.dead}, named, msgTags, a)
}

// present reports whether t survives into o's transport tags or names one of its attributes a.
func present(o *message.Origin, f sources.TagFilter, a attrs, t string) bool {
	return a.has(t) || (retainedTag(f, t) && o.HasTag(t))
}

func (rs *ruleSet) fallbackPlain(o *message.Origin, hv *hostView, f sources.TagFilter, a attrs) int {
next:
	for i, q := range rs.quotas {
		if q.expr != nil || rs.dead.has(i) {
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
		if rs.dead.has(i) {
			continue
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
