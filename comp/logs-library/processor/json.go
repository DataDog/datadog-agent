// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package processor

import (
	"errors"
	"strconv"
	"unicode/utf8"

	"github.com/DataDog/datadog-agent/pkg/logs/message"
)

const nanoToMillis = 1000000

// JSONEncoder is a shared json encoder.
var JSONEncoder Encoder = &jsonEncoder{}

// JSONPayload is a shared JSON representation of a message
var JSONPayload = jsonPayload{}

// jsonEncoder transforms a message into a JSON byte array.
type jsonEncoder struct {
	useContainerTimestamp bool
}

// NewJSONEncoder returns a JSON encoder configured to optionally use container-provided timestamps.
func NewJSONEncoder(useContainerTimestamp bool) Encoder {
	return &jsonEncoder{useContainerTimestamp: useContainerTimestamp}
}

// JSON representation of a message.
type jsonPayload struct {
	Message   ValidUtf8Bytes `json:"message"`
	Status    string         `json:"status"`
	Timestamp int64          `json:"timestamp"`
	Hostname  string         `json:"hostname"`
	Service   string         `json:"service"`
	Source    string         `json:"ddsource"`
	Tags      string         `json:"ddtags"`
}

// Encode encodes a message into a JSON byte array. It writes the bytes json.Marshal would for a jsonPayload, without
// its reflection and intermediate copies.
func (j *jsonEncoder) Encode(msg *message.Message, hostname string) error {
	if msg.State != message.StateRendered {
		return errors.New("message passed to encoder isn't rendered")
	}

	content := msg.GetContent()
	status := msg.GetStatus()
	timestamp := msg.LogTimestamp(j.useContainerTimestamp).UnixNano() / nanoToMillis
	service := msg.Origin.Service()
	source := msg.Origin.Source()
	tags := msg.Origin.TransportTags()

	size := jsonEnvelopeLen + jsonContentLen(content) + jsonStringLen(status) + int64Len(timestamp) +
		jsonStringLen(hostname) + jsonStringLen(service) + jsonStringLen(source)
	for _, tag := range tags {
		size += jsonStringLen(tag) + 1
	}

	b := make([]byte, 0, size)
	b = append(b, `{"message":"`...)
	b = appendJSONEscaped(b, content)
	b = append(b, `","status":"`...)
	b = appendJSONEscaped(b, status)
	b = append(b, `","timestamp":`...)
	b = strconv.AppendInt(b, timestamp, 10)
	b = append(b, `,"hostname":"`...)
	b = appendJSONEscaped(b, hostname)
	b = append(b, `","service":"`...)
	b = appendJSONEscaped(b, service)
	b = append(b, `","ddsource":"`...)
	b = appendJSONEscaped(b, source)
	b = append(b, `","ddtags":"`...)
	for i, tag := range tags {
		if i > 0 {
			b = append(b, ',')
		}
		b = appendJSONEscaped(b, tag)
	}
	b = append(b, `"}`...)

	msg.SetEncoded(b)
	return nil
}

// appendJSONEscaped appends s as encoding/json writes it inside a string: HTML characters, U+2028 and U+2029 are
// escaped, and an invalid UTF-8 byte becomes U+FFFD.
func appendJSONEscaped[T []byte | string](dst []byte, s T) []byte {
	const hex = "0123456789abcdef"
	start := 0 // s[start:i] needs no escaping and is not appended yet
	for i := 0; i < len(s); {
		if c := s[i]; c < utf8.RuneSelf {
			if jsonASCIILen[c] > 1 {
				dst = append(dst, s[start:i]...)
				switch c {
				case '"', '\\':
					dst = append(dst, '\\', c)
				case '\b':
					dst = append(dst, '\\', 'b')
				case '\f':
					dst = append(dst, '\\', 'f')
				case '\n':
					dst = append(dst, '\\', 'n')
				case '\r':
					dst = append(dst, '\\', 'r')
				case '\t':
					dst = append(dst, '\\', 't')
				default:
					dst = append(dst, '\\', 'u', '0', '0', hex[c>>4], hex[c&0xf])
				}
				start = i + 1
			}
			i++
			continue
		}
		// The conversion of at most one rune does not allocate.
		r, size := utf8.DecodeRuneInString(string(s[i:min(i+utf8.UTFMax, len(s))]))
		switch {
		case r == utf8.RuneError && size == 1:
			dst = append(dst, s[start:i]...)
			dst = append(dst, "\ufffd"...)
			start = i + size
		case r == '\u2028' || r == '\u2029':
			dst = append(dst, s[start:i]...)
			dst = append(dst, `\u202`...)
			dst = append(dst, hex[r&0xf])
			start = i + size
		}
		i += size
	}
	return append(dst, s[start:]...)
}
