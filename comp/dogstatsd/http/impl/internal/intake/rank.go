// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package intake

import (
	"cmp"
	"slices"
	"strings"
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
	client []rankedTagRef           // client maps client tag ref to a rank.
	origin [numCards][]rankedTagRef // sorted, distinct ranks of the origin tags.
}

type tagRef struct {
	tag  string
	slot uint32      // index in tagRemap.client, or 0 for an origin tag
	card cardinality // cardinality of an origin tag
}

// rankTags ranks the client tags and the origin tags of a payload together.
func rankTags(clientTags []string, originTags OriginTags) (rankedTags, tagRemap) {
	numClient := len(clientTags)
	m := tagRemap{
		client: make([]rankedTagRef, numClient),
	}

	refs := make([]tagRef, 0, numClient)
	for i := 1; i < numClient; i++ {
		refs = append(refs, tagRef{tag: clientTags[i], slot: uint32(i)})
	}
	for card := range numCards {
		tags := originTags(card.pb())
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

// appendTagsOf appends to tags the strings that correspond to each rank in
// ranks, and returns the extended slice.
func (t rankedTags) appendTagsOf(tags []string, ranks []rankedTagRef) []string {
	for _, r := range ranks {
		tags = append(tags, t[r])
	}
	return tags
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
