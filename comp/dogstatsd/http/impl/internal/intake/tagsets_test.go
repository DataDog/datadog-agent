// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package intake

import (
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/comp/dogstatsd/http/impl/internal/stream"
)

func TestBuildTagsetDict(t *testing.T) {
	low, high := cardLow, cardHigh
	tags := dict("a", "b", "o1")
	ranked, remap := rankTags(tags, fakeOrigin{low.pb(): {"o1"}, high.pb(): {"o1", "o2"}}.get)
	client := stream.NewTagsetDict(tags,
		[]uint32{2, 1},    // b a
		[]uint32{3, 1, 2}, // o1 a b
		[]uint32{1, 1},    // a a
	)
	values := []entryValue{
		{card: low, tagsetRef: 1},
		{card: low, tagsetRef: 1},
		// same tagset, another cardinality
		{card: high, tagsetRef: 1},
		// another tagset, with the same tags once the origin tags are added
		{card: low, tagsetRef: 2},
		// a repeated tag, and no tags
		{card: low, tagsetRef: 3},
		{card: high},
	}
	headers := make([]entryHeader, len(values))
	for i := range headers {
		headers[i].value = uint32(i)
	}
	d := buildTagsetDict(&client, &remap, headers, values)

	var tagsets []uint32
	var got [][]string
	for _, h := range headers {
		tagsets = append(tagsets, h.tagset)
		got = append(got, tagsOf(ranked, d.combinedTags(int(h.tagset))))
	}
	require.Equal(t, []uint32{0, 0, 1, 2, 3, 4}, tagsets)
	require.Equal(t, [][]string{
		{"a", "b", "o1"},
		{"a", "b", "o1"},
		{"a", "b", "o1", "o2"},
		{"a", "b", "o1"},
		{"a", "o1"},
		{"o1", "o2"},
	}, got)
	// tagsets 0 and 2 are equal; then by length, then rank by rank
	require.Equal(t, []uint32{2, 3, 2, 0, 1}, d.order)
	// the origin tagsets {o1} and {o1 o2}, and the client tagsets {a b} and
	// {a}; {a b} serves both cardinalities of the first, and the second
	// without o1
	require.Equal(t, [][]rankedTagRef{nil, {3}, {3, 4}, {1, 2}, {1}}, d.tagsets)
}

// combinedTags returns the tags of combined tagset i, sorted.
func (d *tagsetDict) combinedTags(i int) []rankedTagRef {
	return slices.Sorted(slices.Values(slices.Concat(d.client(i), d.origin(i))))
}

func TestTagsetDictAcrossOrigins(t *testing.T) {
	tags := dict("a", "o1")
	_, remap := rankTags(tags, fakeOrigin{cardLow.pb(): {"o1"}}.get)
	client := stream.NewTagsetDict(tags, []uint32{1, 2}, []uint32{1})
	values := []entryValue{
		{card: cardNone, tagsetRef: 1}, // a o1
		{card: cardLow, tagsetRef: 2},  // a, and o1 from the origin
		{card: cardLow, tagsetRef: 1},  // a o1, with o1 from both
		{card: cardNone, tagsetRef: 2}, // a
	}
	headers := make([]entryHeader, len(values))
	for i := range headers {
		headers[i].value = uint32(i)
	}
	d := buildTagsetDict(&client, &remap, headers, values)
	require.Equal(t, []uint32{1, 1, 1, 0}, d.order)
}

func TestTagsetDictSharedOrigin(t *testing.T) {
	tags := dict("a", "o")
	_, remap := rankTags(tags, fakeOrigin{cardUnset.pb(): {"o"}, cardOrch.pb(): {"o"}}.get)
	client := stream.NewTagsetDict(tags, []uint32{1})
	values := []entryValue{
		{card: cardUnset, tagsetRef: 1},
		{card: cardOrch, tagsetRef: 1},
	}
	headers := []entryHeader{{value: 0}, {value: 1}}
	d := buildTagsetDict(&client, &remap, headers, values)
	require.Equal(t, d.combined[0], d.combined[1], "equal origin tagsets have one id")
	require.Equal(t, []uint32{0, 0}, d.order)
}

func TestTagsetDictOrderRandom(t *testing.T) {
	rng := rand.New(rand.NewPCG(3, 4))
	names := []string{"a", "b", "c", "dd", "ee", "fff"}
	pick := func(n int) []string {
		var tags []string
		for range rng.IntN(n) {
			tags = append(tags, names[rng.IntN(len(names))])
		}
		return tags
	}
	for range 200 {
		tags := dict(names...)
		origin := fakeOrigin{}
		for card := range numCards {
			origin[card.pb()] = pick(4)
		}
		_, remap := rankTags(tags, origin.get)
		var tagsets [][]uint32
		for range 1 + rng.IntN(8) {
			var ids []uint32
			for range rng.IntN(5) {
				ids = append(ids, 1+rng.Uint32N(uint32(len(names))))
			}
			tagsets = append(tagsets, ids)
		}
		client := stream.NewTagsetDict(tags, tagsets...)
		var values []entryValue
		for range 20 {
			values = append(values, entryValue{
				card:      cardinality(rng.IntN(int(numCards))),
				tagsetRef: rng.Uint32N(uint32(client.Len())),
			})
		}
		headers := make([]entryHeader, len(values))
		for i := range headers {
			headers[i].value = uint32(i)
		}
		d := buildTagsetDict(&client, &remap, headers, values)

		for _, h := range headers {
			v := values[h.value]
			want := slices.Clone(remap.origin[v.card])
			for _, id := range client.Tagset(v.tagsetRef) {
				want = append(want, remap.client[id])
			}
			slices.Sort(want)
			require.True(t, slices.Equal(slices.Compact(want), d.combinedTags(int(h.tagset))))
		}
		for i := range d.combined {
			client, origin := d.client(i), d.origin(i)
			require.True(t, slices.IsSorted(client))
			for _, r := range client {
				_, found := slices.BinarySearch(origin, r)
				require.False(t, found, "client and origin are disjoint")
			}
		}
		want := orderOf(len(d.combined), func(a, b int) int { return compareTagsets(d.combinedTags(a), d.combinedTags(b)) })
		require.Equal(t, want, d.order)
	}
}

func TestAddDistinctTagset(t *testing.T) {
	d := tagsetDict{tagsets: [][]rankedTagRef{nil}}
	distinct := make(map[string]uint32)
	var buf []rankedTagRef
	add := func(ranks ...rankedTagRef) uint32 {
		// added tagsets are copies, so buf can be reused
		buf = append(buf[:0], ranks...)
		return d.addDistinctTagset(buf, distinct)
	}
	require.Zero(t, add())
	require.EqualValues(t, 1, add(1, 2))
	require.EqualValues(t, 1, add(1, 2), "equal")
	require.EqualValues(t, 2, add(1, 3))
	require.EqualValues(t, 3, add(1), "a prefix is distinct")
	require.EqualValues(t, 2, add(1, 3))
	require.Equal(t, [][]rankedTagRef{nil, {1, 2}, {1, 3}, {1}}, d.tagsets)
}

func TestCompareUnions(t *testing.T) {
	r := func(rs ...rankedTagRef) []rankedTagRef { return rs }
	require.Zero(t, compareUnions(nil, nil, nil, nil))
	require.Zero(t, compareUnions(r(1, 4), r(2), r(2), r(1, 4)))
	require.Negative(t, compareUnions(r(9), nil, r(1), r(2)), "by length first")
	require.Negative(t, compareUnions(r(1, 4), r(2), r(3), r(1, 5)))
	require.Positive(t, compareUnions(r(5), r(1, 3), r(4), r(1, 2)))
}

func TestOrderOf(t *testing.T) {
	items := []string{"b", "aa", "b", "", "c"}
	order := orderOf(len(items), func(a, b int) int { return compareShortlex(items[a], items[b]) })
	require.Equal(t, []uint32{1, 3, 1, 0, 2}, order)
	require.Empty(t, orderOf(0, nil))
}

func TestCompareTagsets(t *testing.T) {
	require.Zero(t, compareTagsets(nil, nil))
	require.Zero(t, compareTagsets([]rankedTagRef{1, 2}, []rankedTagRef{1, 2}))
	require.Negative(t, compareTagsets([]rankedTagRef{5}, []rankedTagRef{1, 2}))
	require.Negative(t, compareTagsets([]rankedTagRef{1, 2}, []rankedTagRef{1, 3}))
	require.Positive(t, compareTagsets([]rankedTagRef{2, 3}, []rankedTagRef{1, 3}))
}
