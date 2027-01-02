// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package stream

// TagsetDict is a dictionary of tagsets, as indices in a tag dictionary and the
// tags at those indices. Tagset 0 is empty.
type TagsetDict struct {
	ids  []uint32 // tag indices of all tagsets
	tags []string // tags of all tagsets
	end  []int    // end of tagset i in ids and tags
}

// NewTagsetDict returns the dictionary of tagsets, after the empty tagset, with
// the tags of the tag dictionary tags.
func NewTagsetDict(tags []string, tagsets ...[]uint32) TagsetDict {
	d := TagsetDict{end: []int{0}}
	for _, ts := range tagsets {
		for _, id := range ts {
			d.ids = append(d.ids, id)
			d.tags = append(d.tags, tags[id])
		}
		d.end = append(d.end, len(d.ids))
	}
	return d
}

// Len returns the number of tagsets, including the empty tagset.
func (d *TagsetDict) Len() int {
	return len(d.end)
}

// Tagset returns the tag indices of tagset ref. The slice must not be modified.
func (d *TagsetDict) Tagset(ref uint32) []uint32 {
	start, end := d.bounds(ref)
	return d.ids[start:end:end]
}

// Tags returns the tags of tagset ref, like Tagset.
func (d *TagsetDict) Tags(ref uint32) []string {
	start, end := d.bounds(ref)
	return d.tags[start:end:end]
}

func (d *TagsetDict) bounds(ref uint32) (start, end int) {
	if ref == 0 {
		return 0, 0
	}
	return d.end[ref-1], d.end[ref]
}

// reset empties d, and drops its references to tags.
func (d *TagsetDict) reset() {
	clear(d.tags)
	d.ids, d.tags, d.end = d.ids[:0], d.tags[:0], d.end[:0]
}
