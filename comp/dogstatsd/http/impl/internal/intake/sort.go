// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package intake

import (
	"cmp"
	"slices"

	"github.com/DataDog/datadog-agent/comp/dogstatsd/http/impl/internal/stream"
)

// sortEntries sorts the headers of entries in aggregation order: by tagset,
// resources and name. tagsets, resources and names are the order of each
// tagset, resource set and name, by index. Equal entries are in no particular
// order.
func sortEntries(headers []entryHeader, tagsets, resources, names []uint32) {
	slices.SortFunc(headers, func(a, b entryHeader) int {
		if c := cmp.Compare(tagsets[a.tagset], tagsets[b.tagset]); c != 0 {
			return c
		}
		if c := cmp.Compare(resources[a.resourcesRef], resources[b.resourcesRef]); c != 0 {
			return c
		}
		return cmp.Compare(names[a.nameRef], names[b.nameRef])
	})
}

// nameOrder returns the shortlex order of names, by index.
func nameOrder(names []string) []uint32 {
	return orderOf(len(names), func(a, b int) int {
		return compareShortlex(names[a], names[b])
	})
}

// resourceOrder returns the compareResources order of the sets of d, by ref.
func resourceOrder(d *stream.ResourceDict) []uint32 {
	return orderOf(d.Len(), func(a, b int) int {
		return compareResources(d.Set(uint32(a)), d.Set(uint32(b)))
	})
}

// compareResources orders resource sets by length, then element by element,
// by type and then name.
func compareResources(a, b []stream.Resource) int {
	if c := cmp.Compare(len(a), len(b)); c != 0 {
		return c
	}
	for i := range a {
		if c := compareShortlex(a[i].Type, b[i].Type); c != 0 {
			return c
		}
		if c := compareShortlex(a[i].Name, b[i].Name); c != 0 {
			return c
		}
	}
	return 0
}
