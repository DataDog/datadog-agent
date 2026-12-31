// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package sizeguard

import (
	"encoding/json"
	"strings"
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

// chunkMarkerSize is the number of bytes the "_chunk" member adds to chunk index of a payload split
// into count chunks, with its separating comma.
func chunkMarkerSize(index, count int) int {
	m := chunkMarker{ID: strings.Repeat("0", 2*groupIDBytes), Index: index, Count: count}
	n, _ := MemberSize(chunkKey, m)
	return n + 1
}

// chunkMarkerReserve is the largest number of bytes the "_chunk" member can add to a chunk of a
// payload split into at most maxChunks chunks.
func chunkMarkerReserve(maxChunks int) int {
	return chunkMarkerSize(max(maxChunks-1, 0), maxChunks)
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

// appendMember returns a copy of the JSON object body with `"key":value` added as its last member.
// body is left unchanged.
func appendMember(body []byte, key string, value any) ([]byte, error) {
	v, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	return appendRaw(body, key, v)
}

// appendMemberOwned is appendMember for a body the caller owns, such as the output of a
// MarshalJSON call it just made: it appends in place when body has the capacity, which saves a
// copy of the whole body. The caller must not use body afterwards.
func appendMemberOwned(body []byte, key string, value any) ([]byte, error) {
	if len(body) < 2 || body[len(body)-1] != '}' {
		return nil, errNotObject
	}
	k, err := json.Marshal(key)
	if err != nil {
		return nil, err
	}
	v, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	return appendMemberBytes(body[:len(body)-1], isEmptyObject(body), k, v), nil
}

// appendMemberBytes appends `,key:raw}` to out, which holds an object without its closing brace.
// The comma is left out when the object is empty.
func appendMemberBytes(out []byte, empty bool, key, raw []byte) []byte {
	if !empty {
		out = append(out, ',')
	}
	out = append(out, key...)
	out = append(out, ':')
	out = append(out, raw...)
	return append(out, '}')
}

// appendRaw returns a copy of the JSON object body with `"key":raw` added as its last member. It
// always writes into a new buffer: body may be held by a plan or cached by a marshaler, and
// replacing its closing brace in place would corrupt it.
func appendRaw(body []byte, key string, raw []byte) ([]byte, error) {
	if len(body) < 2 || body[len(body)-1] != '}' {
		return nil, errNotObject
	}
	k, err := json.Marshal(key)
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, len(body)+1+len(k)+1+len(raw))
	out = append(out, body[:len(body)-1]...)
	return appendMemberBytes(out, isEmptyObject(body), k, raw), nil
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
