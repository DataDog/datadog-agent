// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package intake

import (
	"cmp"
	"slices"
	"unsafe"

	"github.com/DataDog/datadog-agent/comp/dogstatsd/http/impl/internal/stream"
)

// tagsetDict is a dictionary of combined tagsets, with their aggregation
// order. A combined tagset is the union of an origin tagset and a client
// tagset, which are disjoint.
type tagsetDict struct {
	tagsets  [][]rankedTagRef // each sorted and distinct; tagset 0 is empty
	combined []combinedTagset // by entryHeader.tagset
	order    []uint32         // aggregation order, by entryHeader.tagset
}

// combinedTagset is a combined tagset of a tagsetDict, as tagset ids.
type combinedTagset struct {
	client, origin uint32
}

// client returns the client tagset of combined tagset i.
func (d *tagsetDict) client(i int) []rankedTagRef {
	return d.tagsets[d.combined[i].client]
}

// origin returns the origin tagset of combined tagset i.
func (d *tagsetDict) origin(i int) []rankedTagRef {
	return d.tagsets[d.combined[i].origin]
}

// buildTagsetDict builds the dictionary of the combined tagsets of entries, and
// sets the tagset of each header. client holds the client tagsets the values
// refer to, and remap ranks their tags and holds the origin tags.
func buildTagsetDict(client *stream.TagsetDict, remap *tagRemap, headers []entryHeader, values []entryValue) tagsetDict {
	d := tagsetDict{tagsets: make([][]rankedTagRef, 1, 1+int(numCards)+client.Len())}
	distinct := make(map[string]uint32, int(numCards)+client.Len())
	var cardOrigin [numCards]uint32
	for card := range numCards {
		cardOrigin[card] = d.addDistinctTagset(remap.origin[card], distinct)
	}

	remapped := remapClientTagsets(client, remap)
	ids := make(map[combinedKey]uint32)
	var scratch []rankedTagRef
	for i := range headers {
		h := &headers[i]
		v := &values[h.value]
		key := combinedKey{card: v.card, ref: v.tagsetRef}
		id, ok := ids[key]
		if !ok {
			origin := cardOrigin[v.card]
			scratch = append(scratch[:0], remapped[v.tagsetRef]...)
			scratch = removeOrigin(scratch, d.tagsets[origin])
			id = uint32(len(d.combined))
			d.combined = append(d.combined, combinedTagset{
				client: d.addDistinctTagset(scratch, distinct),
				origin: origin,
			})
			ids[key] = id
		}
		h.tagset = id
	}
	d.order = orderOf(len(d.combined), d.compare)
	return d
}

// remapClientTagsets returns the client tagset dictionary rewritten to hold
// sorted, deduplicated references to the ranked tags dictionary, by client
// tagset ref.
func remapClientTagsets(client *stream.TagsetDict, remap *tagRemap) [][]rankedTagRef {
	tagsets := make([][]rankedTagRef, client.Len())
	for ref := range tagsets {
		ids := client.Tagset(uint32(ref))
		tagset := make([]rankedTagRef, len(ids))
		for i, id := range ids {
			tagset[i] = remap.client[id]
		}
		slices.Sort(tagset)
		tagsets[ref] = slices.Compact(tagset)
	}
	return tagsets
}

// addDistinctTagset adds a copy of ranks as a tagset, unless distinct holds an
// equal tagset, and returns the id of the tagset: 0 when ranks is empty.
// distinct holds the added tagsets by their ranks, as strings that borrow them.
func (d *tagsetDict) addDistinctTagset(ranks []rankedTagRef, distinct map[string]uint32) uint32 {
	if len(ranks) == 0 {
		return 0
	}
	key := func(ranks []rankedTagRef) string {
		return unsafe.String((*byte)(unsafe.Pointer(&ranks[0])), len(ranks)*int(unsafe.Sizeof(ranks[0])))
	}
	if id, ok := distinct[key(ranks)]; ok {
		return id
	}
	tagset := slices.Clone(ranks)
	id := uint32(len(d.tagsets))
	d.tagsets = append(d.tagsets, tagset)
	distinct[key(tagset)] = id
	return id
}

// removeOrigin removes the ranks of origin from sorted client ranks, in place,
// and returns the truncated client slice.
func removeOrigin(client, origin []rankedTagRef) []rankedTagRef {
	if len(client) == 0 || len(origin) == 0 || last(client) < origin[0] || client[0] > last(origin) {
		return client
	}
	// client ranks are sorted, so each search starts where the previous one
	// ended
	return slices.DeleteFunc(client, func(r rankedTagRef) bool {
		i, found := slices.BinarySearch(origin, r)
		origin = origin[i:]
		return found
	})
}

// compare compares combined tagsets a and b like compareTagsets compares their
// tags.
func (d *tagsetDict) compare(a, b int) int {
	// client tagsets with the same origin tagset compare like their combined
	// tagsets
	if d.combined[a].origin == d.combined[b].origin {
		return compareTagsets(d.client(a), d.client(b))
	}
	return compareUnions(d.client(a), d.origin(a), d.client(b), d.origin(b))
}

// orderOf returns an array α of n numbers, such that for all i, j < n:
// - α[i] < α[j] iff compare(i, j) < 0
// - α[i] == α[j] iff compare(i, j) == 0
func orderOf(n int, compare func(i, j int) int) []uint32 {
	items := make([]int, n)
	for i := range items {
		items[i] = i
	}
	slices.SortFunc(items, compare)
	order := make([]uint32, n)
	rank := uint32(0)
	for i, item := range items {
		if i > 0 && compare(items[i-1], item) != 0 {
			rank++
		}
		order[item] = rank
	}
	return order
}

type combinedKey struct {
	card cardinality
	ref  uint32 // client tagset ref
}

// compareUnions compares the unions of a1 and a2 and of b1 and b2 like
// compareTagsets. Each pair is sorted and disjoint.
func compareUnions(a1, a2, b1, b2 []rankedTagRef) int {
	if c := cmp.Compare(len(a1)+len(a2), len(b1)+len(b2)); c != 0 {
		return c
	}
	for len(a1)+len(a2) > 0 {
		var x, y rankedTagRef
		x, a1, a2 = popMin(a1, a2)
		y, b1, b2 = popMin(b1, b2)
		if c := cmp.Compare(x, y); c != 0 {
			return c
		}
	}
	return 0
}

// popMin returns the least rank of a and b, which are sorted and not both
// empty, and a and b without it.
func popMin(a, b []rankedTagRef) (rankedTagRef, []rankedTagRef, []rankedTagRef) {
	if len(b) == 0 || len(a) > 0 && a[0] < b[0] {
		return a[0], a[1:], b
	}
	return b[0], a, b[1:]
}

// compareTagsets compares tagsets in shortlex order. Both tagsets
// must be sorted and refer to the same ranked tags dictionary.
func compareTagsets(a, b []rankedTagRef) int {
	if c := cmp.Compare(len(a), len(b)); c != 0 {
		return c
	}
	return slices.Compare(a, b)
}
