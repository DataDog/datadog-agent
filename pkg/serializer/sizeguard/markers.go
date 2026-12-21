// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package sizeguard

import (
	"encoding/json"
)

const (
	// chunkKey is the member the framework adds to every chunk of a split payload.
	chunkKey = "_chunk"
	// trimmedKey is the member the framework adds to a trimmed payload.
	trimmedKey = "_trimmed"
)

// chunkMarker is written into every chunk of a split payload as "_chunk". ID is random and shared
// by the chunks of one payload, Index is 0-based and Count is the number of chunks.
type chunkMarker struct {
	ID    string `json:"id"`
	Index int    `json:"index"`
	Count int    `json:"count"`
}

// chunkMarkerReserve is the largest number of bytes the "_chunk" member can add to a chunk of a
// payload split into at most maxChunks chunks.
func chunkMarkerReserve(maxChunks int) int {
	widest := chunkMarker{ID: newGroupID(), Index: maxChunks, Count: maxChunks}
	n, _ := MemberSize(chunkKey, widest)
	return n + 1 // separating comma
}

// trimmedMarkerSize is the number of bytes the "_trimmed" member adds to an object. A separating
// comma is only needed when the object is not empty.
func trimmedMarkerSize(records []TrimRecord, empty bool) (int, error) {
	n, err := MemberSize(trimmedKey, records)
	if !empty {
		n++ // separating comma
	}
	return n, err
}

// MemberSize returns the size of the object member `"key":value` in compact JSON, as produced by
// encoding/json. Removing that member from an object that has other members saves MemberSize + 1
// bytes (the separating comma).
func MemberSize(key string, value any) (int, error) {
	k, err := json.Marshal(key)
	if err != nil {
		return 0, err
	}
	v, err := json.Marshal(value)
	if err != nil {
		return 0, err
	}
	return len(k) + 1 + len(v), nil
}

// appendMember adds `"key":value` as the last member of the JSON object in body. It appends in
// place when body has the capacity, so the caller must own body and not use it afterwards.
func appendMember(body []byte, key string, value any) ([]byte, error) {
	v, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	return appendRaw(body, key, v)
}

// AppendRawMember returns a copy of the JSON object base with `"key":raw` added as its last member,
// where raw is already marshalled. A Splitter uses it to build a chunk from the marshalled base and
// a Pack's Section, without marshalling the chunk. The chunk's own MarshalJSON must give the same
// bytes, so the section must be the last field the chunk marshals.
func AppendRawMember(base []byte, key string, raw []byte) ([]byte, error) {
	out := make([]byte, 0, len(base)+len(key)+len(raw)+8) // room for quotes, colon and comma
	return appendRaw(append(out, base...), key, raw)
}

func appendRaw(body []byte, key string, raw []byte) ([]byte, error) {
	if len(body) < 2 || body[len(body)-1] != '}' {
		return nil, errNotObject
	}
	k, err := json.Marshal(key)
	if err != nil {
		return nil, err
	}
	empty := isEmptyObject(body)
	out := body[:len(body)-1]
	if !empty {
		out = append(out, ',')
	}
	out = append(out, k...)
	out = append(out, ':')
	out = append(out, raw...)
	return append(out, '}'), nil
}

// isEmptyObject reports whether body is a JSON object with no members.
func isEmptyObject(body []byte) bool {
	if len(body) < 2 || body[0] != '{' || body[len(body)-1] != '}' {
		return false
	}
	for _, c := range body[1 : len(body)-1] {
		switch c {
		case ' ', '\t', '\n', '\r':
		default:
			return false
		}
	}
	return true
}
