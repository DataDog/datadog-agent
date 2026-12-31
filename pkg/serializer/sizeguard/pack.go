// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package sizeguard

import (
	"encoding/json"
	"maps"
	"slices"
)

// Pack is one chunk built by PackGroups: a partial view of the section, its marshalled JSON, and the
// exact size of the chunk's marshalled JSON.
type Pack[E any] struct {
	Groups map[string][]E
	// Section is Groups marshalled as encoding/json does, built from the entries PackGroups
	// marshalled to size them. A Splitter can add it to the marshalled base with AppendRawMember
	// rather than marshal the chunk again.
	Section []byte
	Size    int
}

// PackGroups packs a section of the shape {group name: [entries]} into chunks that each fit
// target. It is the packing the intake (propjoe) uses to split metadata payloads.
//
// Every chunk is the payload's base plus a partial view of the section. baseSize is the exact
// size of the marshalled payload when the section is an empty object ({}). Groups are visited in
// sorted order and entries in their original order, and each chunk is filled greedily, so the
// output is deterministic for a given input. A group's entries may be spread over several chunks,
// so a Splitter may use PackGroups only for a section whose backend handles each entry on its own.
//
// Sizes are computed exactly from the marshalled size of each entry, assuming the payload marshals
// the section with encoding/json: an object with sorted keys, and an array of entries per group.
// A group with no entries is packed as one unit, marshalled as [] or null like the input.
//
// An entry, or an empty group, that doesn't fit an otherwise empty chunk gets a chunk of its own,
// over target: the framework then trims that chunk if its payload implements Trimmer, and drops
// the payload otherwise.
//
// Each chunk reserves a buffer for its section of the room target leaves after the base, up to
// maxSectionReserve: target is meant to be the policy target of a payload over it. A chunk closed
// because the next value doesn't fit in it, while less than half full and when another chunk can
// follow, is copied to a buffer of its size.
//
// PackGroups stops as soon as the section can't be packed. It returns ErrBaseTooLarge when the
// base alone is over target, and ErrTooManyChunks when more than maxChunks chunks are needed. A
// Splitter returns these errors, wrapped or not, from Split, and the framework drops the payload
// with the matching reason.
func PackGroups[E any](groups map[string][]E, baseSize, target, maxChunks int) ([]Pack[E], error) {
	if baseSize > target {
		return nil, ErrBaseTooLarge
	}
	b := &groupPacker[E]{baseSize: baseSize, target: target, maxChunks: maxChunks}
	b.reset()
	for _, name := range slices.Sorted(maps.Keys(groups)) {
		key, err := json.Marshal(name)
		if err != nil {
			return nil, err
		}
		entries := groups[name]
		if len(entries) == 0 {
			if err := b.checkChunkLeft(); err != nil {
				return nil, err
			}
			value, err := json.Marshal(entries)
			if err != nil {
				return nil, err
			}
			// Keep nil and empty groups apart, without the input's spare capacity: an append to
			// the chunk's group must not write to the input's backing array.
			if err := b.add(name, key, value, entries[:0:0], true); err != nil {
				return nil, err
			}
			continue
		}
		for i := range entries {
			if err := b.checkChunkLeft(); err != nil {
				return nil, err
			}
			// Marshal the element through its address, as encoding/json does for the addressable
			// elements of a slice, so a MarshalJSON method with a pointer receiver applies too.
			value, err := json.Marshal(&entries[i])
			if err != nil {
				return nil, err
			}
			if err := b.add(name, key, value, entries[i:i+1], false); err != nil {
				return nil, err
			}
		}
	}
	if err := b.flush(false); err != nil {
		return nil, err
	}
	if len(b.packs) == 0 {
		// An empty section still gets one chunk, so the payload is sent.
		if maxChunks < 1 {
			return nil, ErrTooManyChunks
		}
		b.packs = append(b.packs, Pack[E]{Groups: map[string][]E{}, Section: []byte("{}"), Size: baseSize})
	}
	return b.packs, nil
}

// maxSectionReserve bounds the buffer reserved for a chunk's section, which is otherwise the
// whole room target leaves after the base. A larger section grows as values are appended.
const maxSectionReserve = 64 << 20

// groupPacker greedily fills one chunk at a time, tracking the exact size the chunk would have.
type groupPacker[E any] struct {
	baseSize  int
	target    int
	maxChunks int

	current map[string][]E
	// section is the marshalled current chunk's section, without its closing brackets: "]" when
	// the last group is an array of entries (open), then "}". It is nil until the chunk gets a
	// value.
	section []byte
	open    bool
	size    int
	packs   []Pack[E]
}

func (b *groupPacker[E]) reset() {
	b.current = map[string][]E{}
	b.section = nil
	b.open = false
	b.size = b.baseSize
}

// cost is the number of bytes adding a value of valueSize bytes to group name adds to the current
// chunk. keySize is the size of the group name as a JSON string, quotes included. An entry
// (unit false) goes into the group's array; a unit is the group's whole value.
func (b *groupPacker[E]) cost(name string, keySize, valueSize int, unit bool) int {
	if _, ok := b.current[name]; ok && !unit {
		return 1 + valueSize // ",<entry>" inside the existing array
	}
	// "<name>":<value> for a unit, "<name>":[<entry>] for an entry, plus a separating comma
	// when other groups precede it.
	cost := keySize + 1 + valueSize
	if !unit {
		cost += 2
	}
	if len(b.current) > 0 {
		cost++
	}
	return cost
}

// add adds values to group name, flushing the current chunk first when they don't fit in it. key
// and value are the marshalled group name and value: one entry, or the group's whole value for a
// unit.
func (b *groupPacker[E]) add(name string, key, value []byte, values []E, unit bool) error {
	cost := b.cost(name, len(key), len(value), unit)
	if len(b.current) > 0 && b.size+cost > b.target {
		// Clip only when another chunk can follow: closing the last one allowed fails the split.
		if err := b.flush(len(b.packs)+1 < b.maxChunks); err != nil {
			return err
		}
		// The flush may have closed the last chunk allowed: stop before reserving another.
		if err := b.checkChunkLeft(); err != nil {
			return err
		}
		cost = b.cost(name, len(key), len(value), unit)
	}
	// A value that doesn't fit an empty chunk gets a chunk of its own, over target.
	oversized := b.size+cost > b.target
	b.size += cost
	if b.section == nil {
		// Reserve the room target leaves for the section, up to maxSectionReserve, and the braces.
		// A chunk holding a single oversized value exceeds target, and appending grows it.
		b.section = append(make([]byte, 0, min(b.target-b.baseSize, maxSectionReserve)+2), '{')
	}
	if _, ok := b.current[name]; ok && !unit {
		b.section = append(b.section, ',')
	} else {
		b.closeGroup()
		if len(b.current) > 0 {
			b.section = append(b.section, ',')
		}
		b.section = append(b.section, key...)
		b.section = append(b.section, ':')
		if !unit {
			b.section = append(b.section, '[')
			b.open = true
		}
	}
	b.section = append(b.section, value...)
	if unit {
		b.current[name] = values
	} else {
		b.current[name] = append(b.current[name], values...)
	}
	if oversized {
		// The chunk is over target, so not underfilled.
		return b.flush(false)
	}
	return nil
}

// checkChunkLeft returns ErrTooManyChunks when every chunk allowed is closed: whatever is left to
// pack needs one more. PackGroups checks it before marshalling a value, so that it stops early.
// While the last chunk is open, the next value is marshalled to know whether it fits: a value that
// fails to marshal then returns its error, even if it wouldn't have fit.
func (b *groupPacker[E]) checkChunkLeft() error {
	if len(b.packs) >= b.maxChunks {
		return ErrTooManyChunks
	}
	return nil
}

// closeGroup closes the array of the last group of the section, when it is open.
func (b *groupPacker[E]) closeGroup() {
	if b.open {
		b.section = append(b.section, ']')
		b.open = false
	}
}

// flush closes the current chunk. clip copies a chunk less than half full to a buffer of its
// size: add sets it when it closes a chunk because the next value doesn't fit and another chunk
// can follow, so the reserves of chunks closed early don't add up while packing goes on. The last chunk keeps its buffer: it is
// often underfilled, and a single reserve is bounded.
func (b *groupPacker[E]) flush(clip bool) error {
	if len(b.current) == 0 {
		return nil
	}
	if len(b.packs) >= b.maxChunks {
		return ErrTooManyChunks
	}
	b.closeGroup()
	b.section = append(b.section, '}')
	if clip && cap(b.section)-len(b.section) > len(b.section) {
		b.section = slices.Clip(slices.Clone(b.section))
	}
	b.packs = append(b.packs, Pack[E]{Groups: b.current, Section: b.section, Size: b.size})
	b.reset()
	return nil
}

// AppendRawMember returns a copy of the JSON object base with `"key":raw` added as its last member,
// where raw is already marshalled. A Splitter uses it to build a chunk from the marshalled base and
// a Pack's Section, without marshalling the chunk. The chunk's own MarshalJSON must give the same
// bytes, so the section must be the last field the chunk marshals.
//
// base must be a compact JSON object, as json.Marshal returns it, with no whitespace around it,
// and must not hold key: it is the payload marshalled without the section. The baseSize given to
// PackGroups is instead the size of the payload with the section as an empty object.
func AppendRawMember(base []byte, key string, raw []byte) ([]byte, error) {
	return appendRaw(base, key, raw)
}
