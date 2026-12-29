// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build (linux && bpf) || darwin

package ebpfless

import "sort"

const (
	// DefaultPrefixLimit is the number of bytes a PrefixAssembler keeps when its limit is not set
	DefaultPrefixLimit = 8192
	// prefixSegmentLimit is the number of segments a PrefixAssembler keeps
	prefixSegmentLimit = 32
)

type prefixSegment struct {
	seq  uint32
	data []byte
}

// PrefixAssembler reassembles the first bytes of a TCP stream from segments that may arrive out of order, overlap or
// repeat. It keeps at most Limit bytes in at most 32 segments, and is truncated once it drops data.
type PrefixAssembler struct {
	// Limit is the number of bytes to keep, or DefaultPrefixLimit if 0
	Limit     int
	segments  []prefixSegment
	truncated bool
}

func (a *PrefixAssembler) limit() int {
	if a.Limit > 0 {
		return a.Limit
	}
	return DefaultPrefixLimit
}

// Truncated returns whether the assembler dropped data because it reached its limit
func (a *PrefixAssembler) Truncated() bool {
	return a.truncated
}

// Stored returns the number of bytes the assembler holds
func (a *PrefixAssembler) Stored() int {
	stored := 0
	for _, segment := range a.segments {
		stored += len(segment.data)
	}
	return stored
}

// Add stores payload, the data of the segment that starts at seq. It returns whether the assembler changed.
func (a *PrefixAssembler) Add(seq uint32, payload []byte) bool {
	if len(payload) == 0 || a.truncated {
		return false
	}
	limit := a.limit()
	stored := a.Stored()
	for index := range a.segments {
		if a.segments[index].seq == seq {
			existing := len(a.segments[index].data)
			if len(payload) <= existing {
				return false
			}
			if remaining := limit - (stored - existing); len(payload) > remaining {
				a.truncated = true
				if remaining <= existing {
					return false
				}
				payload = payload[:remaining]
			}
			a.segments[index].data = append(a.segments[index].data[:0], payload...)
			return true
		}
	}
	if len(a.segments) >= prefixSegmentLimit {
		a.truncated = true
		return false
	}
	total := stored + len(payload)
	if total > limit {
		remaining := limit - (total - len(payload))
		if remaining <= 0 {
			a.truncated = true
			return false
		}
		payload = payload[:remaining]
		a.truncated = true
	}
	a.segments = append(a.segments, prefixSegment{
		seq:  seq,
		data: append([]byte(nil), payload...),
	})
	return true
}

// Bytes returns the contiguous bytes that start at the earliest segment
// DropBefore forgets the segments that end at or before seq, so the bytes kept from seq on aren't cut off by a gap
// before it
func (a *PrefixAssembler) DropBefore(seq uint32) {
	kept := a.segments[:0]
	for _, segment := range a.segments {
		if IsSeqBefore(seq, segment.seq+uint32(len(segment.data))) {
			kept = append(kept, segment)
		}
	}
	clear(a.segments[len(kept):])
	a.segments = kept
}

// SegmentAt returns the segment stored at seq, if any
func (a *PrefixAssembler) SegmentAt(seq uint32) ([]byte, bool) {
	for _, segment := range a.segments {
		if segment.seq == seq {
			return segment.data, true
		}
	}
	return nil, false
}

func (a *PrefixAssembler) Bytes() []byte {
	_, data := a.contiguous()
	return data
}

// BytesFrom returns the contiguous bytes that start at seq, or nil if no segment starts at or covers seq
func (a *PrefixAssembler) BytesFrom(seq uint32) []byte {
	first, data := a.contiguous()
	if data == nil || IsSeqBefore(seq, first) {
		return nil
	}
	skip := seq - first
	if skip >= uint32(len(data)) {
		return nil
	}
	return data[skip:]
}

func (a *PrefixAssembler) contiguous() (uint32, []byte) {
	if len(a.segments) == 0 {
		return 0, nil
	}
	segments := append([]prefixSegment(nil), a.segments...)
	sort.Slice(segments, func(i, j int) bool {
		return IsSeqBefore(segments[i].seq, segments[j].seq)
	})
	result := append([]byte(nil), segments[0].data...)
	next := segments[0].seq + uint32(len(segments[0].data))
	for _, segment := range segments[1:] {
		if IsSeqBefore(next, segment.seq) {
			break
		}
		overlap := uint32(0)
		if IsSeqBefore(segment.seq, next) {
			overlap = next - segment.seq
		}
		if overlap < uint32(len(segment.data)) {
			result = append(result, segment.data[overlap:]...)
			next = segment.seq + uint32(len(segment.data))
		}
	}
	return segments[0].seq, result
}
