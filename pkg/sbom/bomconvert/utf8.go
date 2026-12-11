// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build trivy || windows

package bomconvert

import (
	"strings"
	"unicode/utf8"

	"google.golang.org/protobuf/reflect/protoreflect"
)

// toValidUTF8 replaces the invalid UTF-8 of the string fields of m and of its
// messages with U+FFFD, as JSON encoding does: proto3 refuses to marshal it.
// The CycloneDX messages declare no map fields.
func toValidUTF8(m protoreflect.Message) {
	m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		switch {
		case fd.IsList() && fd.Kind() == protoreflect.StringKind:
			// The converter shares the string slices of its input, so a list to
			// fix gets a new one.
			if l := v.List(); !validStrings(l) {
				fixed := m.NewField(fd).List()
				for i := 0; i < l.Len(); i++ {
					fixed.Append(protoreflect.ValueOfString(strings.ToValidUTF8(l.Get(i).String(), "\uFFFD")))
				}
				m.Set(fd, protoreflect.ValueOfList(fixed))
			}
		case fd.IsList():
			if fd.Message() != nil {
				l := v.List()
				for i := 0; i < l.Len(); i++ {
					toValidUTF8(l.Get(i).Message())
				}
			}
		case fd.Kind() == protoreflect.StringKind:
			if s := v.String(); !utf8.ValidString(s) {
				m.Set(fd, protoreflect.ValueOfString(strings.ToValidUTF8(s, "\uFFFD")))
			}
		case fd.Message() != nil:
			toValidUTF8(v.Message())
		}
		return true
	})
}

// validStrings reports whether the strings of l are valid UTF-8.
func validStrings(l protoreflect.List) bool {
	for i := 0; i < l.Len(); i++ {
		if !utf8.ValidString(l.Get(i).String()) {
			return false
		}
	}
	return true
}
