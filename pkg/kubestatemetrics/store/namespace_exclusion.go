// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package store

import (
	"cmp"
	"slices"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/fields"
)

const (
	// defaultMaxExcludedNamespaces caps the namespaces a shared watch asks the
	// API server to filter out. The API server checks each term of a field
	// selector one after another for every event and every watcher, so a long
	// list costs it more CPU than it saves by sending fewer events. Beyond the
	// cap, the busiest namespaces are excluded and the rest are still dropped
	// by the fan-out store.
	defaultMaxExcludedNamespaces = 100
	// defaultExclusionRefreshInterval limits how often a change in the set of
	// namespaces to exclude restarts a watch, because each restart relists.
	defaultExclusionRefreshInterval = 5 * time.Minute
)

// NamespaceExclusionFieldSelector returns base with one metadata.namespace!=
// term per excluded namespace. The terms are ANDed, so the API server sends
// no object from an excluded namespace.
func NamespaceExclusionFieldSelector(base string, excluded []string) string {
	if len(excluded) == 0 {
		return base
	}
	terms := make([]string, 0, len(excluded)+1)
	if base != "" {
		terms = append(terms, base)
	}
	for _, namespace := range excluded {
		terms = append(terms, "metadata.namespace!="+fields.EscapeValue(namespace))
	}
	return strings.Join(terms, ",")
}

// namespacesToExclude returns the namespaces of scores that no accept function
// accepts, at most limit of them, preferring the busiest namespaces. The
// namespaces in current, those already excluded, count excludedStickiness
// times their score, so near ties do not swap them and relist. The result is
// sorted by name so equal sets compare equal.
//
// Excluding a namespace only when no local subscriber accepts it keeps the
// watch correct: every namespace a subscriber owns still reaches it.
// Cluster-scoped objects have no namespace and are never excluded.
func namespacesToExclude(scores map[string]float64, accepts []AcceptFunc, limit int, current []string) []string {
	if len(accepts) == 0 || limit <= 0 {
		return nil
	}
	var candidates []string
	for namespace := range scores {
		if namespace == "" || slices.ContainsFunc(accepts, func(accept AcceptFunc) bool { return accept(namespace) }) {
			continue
		}
		candidates = append(candidates, namespace)
	}
	if len(candidates) > limit {
		rank := make(map[string]float64, len(candidates))
		for _, namespace := range candidates {
			rank[namespace] = scores[namespace]
		}
		for _, namespace := range current {
			if score, ok := rank[namespace]; ok {
				rank[namespace] = score * excludedStickiness
			}
		}
		slices.SortFunc(candidates, func(a, b string) int {
			if c := cmp.Compare(rank[b], rank[a]); c != 0 {
				return c
			}
			return strings.Compare(a, b)
		})
		candidates = candidates[:limit]
	}
	slices.Sort(candidates)
	return candidates
}
