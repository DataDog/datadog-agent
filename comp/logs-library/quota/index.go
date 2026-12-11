// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package quota

import (
	"slices"
	"strings"

	"github.com/DataDog/datadog-agent/pkg/logs/message"
	"github.com/DataDog/datadog-agent/pkg/logs/sources"
)

// tagID numbers the distinct tags a rule set's quotas name.
type tagID = int32

// index files each quota under tags a log must carry one of to match it, so a log tests only the quotas filed
// under its own tags.
type index struct {
	ids map[string]tagID
	// service, source, host and category map a value to the id of service:, source:, host: or sourcecategory:<value>.
	service, source, host, category map[string]tagID
	// hostIDs are the named host tags, which every local log carries.
	hostIDs []tagID
	// anchors[id] lists, ascending, the quotas filed under tag id.
	anchors [][]int
	// always lists, ascending, the quotas a log carrying no named tag can match.
	always []int
	// need[i] is the ids of plain quota i's tags, or of expression quota i's leaves in order.
	need [][]tagID
}

func newIndex(quotas []*quota, hostname string, hostTags []string) *index {
	ix := &index{ids: map[string]tagID{}, need: make([][]tagID, len(quotas))}
	var shared []int
	for i, q := range quotas {
		tags := q.tags
		if q.expr != nil {
			tags = q.expr.leaves
		}
		ids := make([]tagID, len(tags))
		for k, t := range tags {
			id, ok := ix.ids[t]
			if !ok {
				id = tagID(len(ix.ids))
				ix.ids[t] = id
				ix.addValue(t, id)
				shared = append(shared, 0)
			}
			ids[k] = id
			shared[id]++
		}
		ix.need[i] = ids
	}
	onHost := make([]bool, len(ix.ids))
	for _, t := range hostTags {
		if id, ok := ix.ids[t]; ok {
			ix.hostIDs = append(ix.hostIDs, id)
			onHost[id] = true
		}
	}
	if id, ok := ix.host[hostname]; ok && hostname != "" {
		onHost[id] = true
	}
	// Every local log carries the host's tags, so a quota is filed under one only if it has no other.
	cost := func(id tagID) int {
		if onHost[id] {
			return shared[id] + len(quotas)
		}
		return shared[id]
	}
	ix.anchors = make([][]int, len(ix.ids))
	for i, q := range quotas {
		ids := ix.need[i]
		var under []tagID
		switch {
		case q.expr == nil && len(ids) > 0:
			under = []tagID{slices.MinFunc(ids, func(a, b tagID) int { return cost(a) - cost(b) })}
		case q.expr != nil && !q.expr.eval(0):
			var ok bool
			if under, _, ok = cover(q.expr.root, ids, cost); !ok {
				under = slices.Clone(ids)
			}
		}
		if under == nil {
			ix.always = append(ix.always, i)
			continue
		}
		slices.Sort(under)
		for _, id := range slices.Compact(under) {
			ix.anchors[id] = append(ix.anchors[id], i)
		}
	}
	return ix
}

// cover returns leaves of n, one of which a log must carry for n to hold, and their total cost.
func cover(n *scopeNode, ids []tagID, cost func(tagID) int) ([]tagID, int, bool) {
	if n.eval(0) {
		return nil, 0, false
	}
	switch n.op {
	case opLeaf:
		return []tagID{ids[n.leaf]}, cost(ids[n.leaf]), true
	case opOr:
		var out []tagID
		total := 0
		for _, k := range n.kids {
			c, w, ok := cover(k, ids, cost)
			if !ok {
				return nil, 0, false
			}
			out, total = append(out, c...), total+w
		}
		return out, total, true
	case opAnd:
		var best []tagID
		bestW := 0
		for _, k := range n.kids {
			if c, w, ok := cover(k, ids, cost); ok && (best == nil || w < bestW) {
				best, bestW = c, w
			}
		}
		return best, bestW, best != nil
	}
	return nil, 0, false
}

func (ix *index) addValue(t string, id tagID) {
	key, value, ok := strings.Cut(t, ":")
	if !ok {
		return
	}
	var m *map[string]tagID
	switch key {
	case "service":
		m = &ix.service
	case "source":
		m = &ix.source
	case "host":
		m = &ix.host
	case "sourcecategory":
		m = &ix.category
	default:
		return
	}
	if *m == nil {
		*m = map[string]tagID{}
	}
	(*m)[value] = id
}

// snapshotIDs is a tag snapshot's named tags that its tag filter keeps, under one rule set.
type snapshotIDs struct {
	gen    uint64
	filter sources.TagFilter
	ids    []tagID
}

func (ix *index) snapshotIDs(snap *message.TagSnapshot, f sources.TagFilter, gen uint64) []tagID {
	if c, _ := snap.Cached().(*snapshotIDs); c != nil && c.gen == gen && c.filter == f {
		return c.ids
	}
	c := &snapshotIDs{gen: gen, filter: f}
	for t := range snap.All() {
		if id, ok := ix.ids[t]; ok && retainedTag(f, t) {
			c.ids = append(c.ids, id)
		}
	}
	snap.SetCached(c)
	return c.ids
}

func (ix *index) appendTags(have []tagID, f sources.TagFilter, tags []string) []tagID {
	for _, t := range tags {
		if id, ok := ix.ids[t]; ok && retainedTag(f, t) {
			have = append(have, id)
		}
	}
	return have
}

func appendValue(have []tagID, m map[string]tagID, value string) []tagID {
	if id, ok := m[value]; ok && value != "" {
		have = append(have, id)
	}
	return have
}

// match returns the first quota that o, sent with hostname, matches, or nil. A tag is present if it survives into
// o's transport tags, comes from the host for local logs, or names the service, source or hostname (the message's
// own, else the agent's) that o is sent with.
func (rs *ruleSet) match(o *message.Origin, hostname string) *quota {
	ix := rs.index
	var buf [32]tagID
	have := buf[:0]
	if o != nil && o.LogSource != nil {
		f, _ := o.LogSource.TagFilter()
		if snap, msgTags, _, ok := o.TagSnapshot(); ok {
			have = append(have, ix.snapshotIDs(snap, f, rs.gen)...)
			have = ix.appendTags(have, f, msgTags)
		} else {
			have = ix.appendTags(have, f, o.OwnTags())
			have = ix.appendTags(have, f, o.LogSource.Config.Tags)
			if c := o.LogSource.Config.SourceCategory; c != "" && (f == nil || f.RetainsTag("sourcecategory", c)) {
				have = appendValue(have, ix.category, c)
			}
		}
		have = appendValue(have, ix.service, o.Service())
		have = appendValue(have, ix.source, o.Source())
	}
	if hostname == "" || hostname == rs.hostname {
		have = append(have, ix.hostIDs...)
		hostname = rs.hostname
	}
	have = appendValue(have, ix.host, hostname)

	best := firstMatch(rs, ix.always, len(rs.quotas), have)
	for _, id := range have {
		best = firstMatch(rs, ix.anchors[id], best, have)
	}
	if best < len(rs.quotas) {
		return rs.quotas[best]
	}
	return nil
}

// firstMatch returns the first of ascending before best whose quota have matches, or best.
func firstMatch(rs *ruleSet, ascending []int, best int, have []tagID) int {
	for _, i := range ascending {
		if i >= best {
			break
		}
		if rs.matches(i, have) {
			return i
		}
	}
	return best
}

func (rs *ruleSet) matches(i int, have []tagID) bool {
	need := rs.index.need[i]
	x := rs.quotas[i].expr
	if x == nil {
		for _, id := range need {
			if !slices.Contains(have, id) {
				return false
			}
		}
		return true
	}
	var mask leafMask
	for b, id := range need {
		if slices.Contains(have, id) {
			mask |= 1 << b
		}
	}
	return x.eval(mask)
}
