// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package processor

import (
	"unicode/utf8"

	"github.com/DataDog/datadog-agent/pkg/logs/message"
)

// jsonEnvelopeLen is the length of jsonPayload's encoding without its values, counting the quotes of its six
// string values.
const jsonEnvelopeLen = len(`{"message":"","status":"","timestamp":,"hostname":"","service":"","ddsource":"","ddtags":""}`)

// jsonASCIILen is how many bytes encoding/json writes for an ASCII byte inside a string, escaping HTML.
var jsonASCIILen = func() (t [utf8.RuneSelf]uint8) {
	for c := range t {
		switch {
		case c == '"' || c == '\\' || c == '\b' || c == '\f' || c == '\n' || c == '\r' || c == '\t':
			t[c] = 2
		case c < 0x20 || c == '<' || c == '>' || c == '&':
			t[c] = 6
		default:
			t[c] = 1
		}
	}
	return t
}()

// encodedLen returns the length Encode would give msg, rendered as rendered, without building it.
func (j *jsonEncoder) encodedLen(msg *message.Message, rendered []byte, hostname string) int {
	return jsonEnvelopeLen +
		jsonContentLen(rendered) +
		jsonStringLen(msg.GetStatus()) +
		int64Len(msg.LogTimestamp(j.useContainerTimestamp).UnixNano()/nanoToMillis) +
		jsonStringLen(hostname) +
		jsonStringLen(msg.Origin.Service()) +
		jsonStringLen(msg.Origin.Source()) +
		msg.Origin.TransportTagsLen(jsonStringLen)
}

// jsonStringLen is the length encoding/json writes for s without its quotes. It writes an invalid UTF-8 byte as �.
func jsonStringLen(s string) int {
	n := 0
	for i := 0; i < len(s); {
		if c := s[i]; c < utf8.RuneSelf {
			n += int(jsonASCIILen[c])
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		n += runeLen(r, size, 6)
		i += size
	}
	return n
}

// jsonContentLen is jsonStringLen for ValidUtf8Bytes, which first replaces an invalid byte with U+FFFD.
func jsonContentLen(s []byte) int {
	n := 0
	for i := 0; i < len(s); {
		if c := s[i]; c < utf8.RuneSelf {
			n += int(jsonASCIILen[c])
			i++
			continue
		}
		r, size := utf8.DecodeRune(s[i:])
		n += runeLen(r, size, len(string(utf8.RuneError)))
		i += size
	}
	return n
}

func runeLen(r rune, size, invalid int) int {
	switch {
	case r == utf8.RuneError && size == 1:
		return invalid
	case r == ' ' || r == ' ':
		return 6
	default:
		return size
	}
}

func int64Len(v int64) int {
	n := 1
	if v < 0 {
		n++
		v = -v
	}
	for v >= 10 {
		v /= 10
		n++
	}
	return n
}
