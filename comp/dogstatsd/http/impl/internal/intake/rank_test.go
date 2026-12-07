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

	pb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/dogstatsdhttp"
)

// dict returns a tag dictionary of tags, after the empty tag.
func dict(tags ...string) []string {
	return append([]string{""}, tags...)
}

// fakeOrigin holds the origin tags of each cardinality.
type fakeOrigin map[pb.TagCardinality][]string

func (f fakeOrigin) get(card pb.TagCardinality) []string {
	return f[card]
}

func TestRankTags(t *testing.T) {
	origin := fakeOrigin{
		pb.TagCardinality_Low:  {"zz", "a"},
		pb.TagCardinality_Orch: {"d", "a", "zz"},
		pb.TagCardinality_High: {"a", "zz", "d", "a"},
	}
	ranked, remap := rankTags(dict("bb", "a", "c", "a"), origin.get)

	require.Equal(t, rankedTags{"", "a", "c", "d", "bb", "zz"}, ranked)
	require.Equal(t, []rankedTagRef{0, 4, 1, 2, 1}, remap.client)
	require.Equal(t, []rankedTagRef{1, 5}, remap.origin[cardLow])
	require.Equal(t, []rankedTagRef{1, 3, 5}, remap.origin[cardOrch])
	require.Equal(t, []rankedTagRef{1, 3, 5}, remap.origin[cardHigh])
}

func TestRankTagsCardinalities(t *testing.T) {
	origin := fakeOrigin{
		pb.TagCardinality_Unset: {"u"},
		pb.TagCardinality_None:  {"n"},
		pb.TagCardinality_Low:   {"l"},
		pb.TagCardinality_Orch:  {"o"},
		pb.TagCardinality_High:  {"h"},
	}
	ranked, remap := rankTags(dict(), origin.get)
	require.Equal(t, rankedTags{"", "h", "l", "n", "o", "u"}, ranked)
	for card, tag := range map[cardinality]string{cardUnset: "u", cardNone: "n", cardLow: "l", cardOrch: "o", cardHigh: "h"} {
		require.Equal(t, []string{tag}, tagsOf(ranked, remap.origin[card]), card)
	}
}

func TestRankTagsRandom(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	randTag := func() string {
		b := make([]byte, rng.IntN(4))
		for i := range b {
			b[i] = "abc"[rng.IntN(3)]
		}
		return string(b)
	}
	randTags := func(n int) []string {
		tags := make([]string, rng.IntN(n))
		for i := range tags {
			tags[i] = randTag()
		}
		return tags
	}

	for range 500 {
		client := dict(randTags(20)...)
		origin := fakeOrigin{}
		all := [][]string{client}
		for card := range numCards {
			origin[card.pb()] = randTags(10)
			all = append(all, origin[card.pb()])
		}
		ranked, remap := rankTags(client, origin.get)

		// ranks compare like their tags, and no tag comes from elsewhere
		require.Equal(t, shortlexSet(all...), []string(ranked))
		require.Equal(t, client, tagsOf(ranked, remap.client))
		for card := range numCards {
			require.Equal(t, shortlexSet(origin[card.pb()]), tagsOf(ranked, remap.origin[card]), card)
		}
	}
}

// shortlexSet returns the distinct tags of lists, in shortlex order.
func shortlexSet(lists ...[]string) []string {
	return slices.Compact(slices.SortedFunc(slices.Values(slices.Concat(lists...)), compareShortlex))
}

// tagsOf returns the tags with ranks rs.
func tagsOf(ranked rankedTags, rs []rankedTagRef) []string {
	var tags []string
	for _, r := range rs {
		tags = append(tags, ranked[r])
	}
	return tags
}

func BenchmarkRankTags(b *testing.B) {
	client := dict("env:prod", "service:web", "version:1.2.3")
	origin := []string{"container_name:web", "image_name:web", "kube_namespace:default", "pod_name:web-1"}
	originTags := func(pb.TagCardinality) []string { return origin }

	b.ReportAllocs()
	for b.Loop() {
		rankTags(client, originTags)
	}
}
