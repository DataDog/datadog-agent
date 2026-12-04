// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package intake

import (
	"cmp"
	"slices"
	"strings"

	pb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/dogstatsdhttp"
)

// rankedTags is a shortlex sorted tags dictionary. Comparing references
// to this dictionary gives the same result as comparing the strings
// themselves.
//
// The dictionary covers union of client and origin tags.
type rankedTags []string

// rankedTagRef is reference into rankedTags dictionary.
type rankedTagRef uint32

// tagRemap indexes rankedTags to quickly access the tags via the client tag ref
// or cardinality.
type tagRemap struct {
	client []rankedTagRef                       // client maps client tag ref to a rank.
	origin map[pb.TagCardinality][]rankedTagRef // sorted, distinct ranks of the origin tags.
}

// cardinalities are the tag cardinalities that add origin tags. None
// adds no tags, and Unset is resolved to one in this list.
var cardinalities = [...]pb.TagCardinality{
	pb.TagCardinality_Low, pb.TagCardinality_Orch, pb.TagCardinality_High,
}

type tagRef struct {
	tag  string
	slot uint32            // index in tagRemap.client, or 0 for an origin tag
	card pb.TagCardinality // cardinality of an origin tag
}

// rankTags ranks the client tags and the origin tags of a payload together.
func rankTags(clientTags []string, originTags OriginTags) (rankedTags, tagRemap) {
	numClient := len(clientTags)
	m := tagRemap{
		client: make([]rankedTagRef, numClient),
		origin: make(map[pb.TagCardinality][]rankedTagRef, len(cardinalities)),
	}

	refs := make([]tagRef, 0, numClient)
	for i := 1; i < numClient; i++ {
		refs = append(refs, tagRef{tag: clientTags[i], slot: uint32(i)})
	}
	for _, card := range cardinalities {
		tags := originTags(card)
		m.origin[card] = make([]rankedTagRef, 0, len(tags))
		for _, tag := range tags {
			refs = append(refs, tagRef{tag: tag, card: card})
		}
	}
	slices.SortFunc(refs, func(a, b tagRef) int { return compareShortlex(a.tag, b.tag) })

	// origin ranks are appended in order, so they come out sorted
	ranked := make(rankedTags, 1, len(refs)+1)
	for _, ref := range refs {
		if ref.tag != last(ranked) {
			ranked = append(ranked, ref.tag)
		}
		rank := rankedTagRef(len(ranked) - 1)
		if ref.slot != 0 {
			m.client[ref.slot] = rank
		} else if ranks := m.origin[ref.card]; len(ranks) == 0 || last(ranks) != rank {
			m.origin[ref.card] = append(ranks, rank)
		}
	}
	return ranked, m
}

func last[T any](s []T) T {
	return s[len(s)-1]
}

func compareShortlex(a, b string) int {
	if c := cmp.Compare(len(a), len(b)); c != 0 {
		return c
	}
	return strings.Compare(a, b)
}
