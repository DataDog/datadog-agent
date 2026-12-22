// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package stream

// ResourceDict is a dictionary of resource sets. Set 0 is empty.
type ResourceDict struct {
	resources []Resource // resources of all sets
	end       []int      // end of set i in resources
}

// NewResourceDict returns the dictionary of sets, after the empty set.
func NewResourceDict(sets ...[]Resource) ResourceDict {
	d := ResourceDict{end: []int{0}}
	for _, s := range sets {
		d.resources = append(d.resources, s...)
		d.end = append(d.end, len(d.resources))
	}
	return d
}

// Len returns the number of sets, including the empty set.
func (d *ResourceDict) Len() int {
	return len(d.end)
}

// Set returns resource set ref. The slice must not be modified.
func (d *ResourceDict) Set(ref uint32) []Resource {
	if ref == 0 {
		return nil
	}
	start, end := d.end[ref-1], d.end[ref]
	return d.resources[start:end:end]
}

// reset empties d, and drops its references to strings.
func (d *ResourceDict) reset() {
	clear(d.resources)
	d.resources, d.end = d.resources[:0], d.end[:0]
}
