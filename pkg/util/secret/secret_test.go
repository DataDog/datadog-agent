// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package secret

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestParseEnc(t *testing.T) {
	for _, tc := range []struct {
		value  string
		isEnc  bool
		handle string
	}{
		{"", false, ""},
		{"test", false, ""},
		{"ENC[", false, ""},
		{"prefix ENC[test]", false, ""},
		{"ENC[test] suffix", false, ""},
		{"ENC[test]\n", false, ""},
		{"ENC[]", true, ""},
		{"ENC[test]", true, "test"},
		{"  ENC[test]\t", true, "test"},
		// the handle can hold any character, including ']'
		{"ENC[]]]]", true, "]]]"},
		{"ENC[key_with_]_brackets]", true, "key_with_]_brackets"},
		{"ENC[backend;secret;key]", true, "backend;secret;key"},
	} {
		isEnc, handle := ParseEnc(tc.value)
		assert.Equal(t, tc.isEnc, isEnc, tc.value)
		assert.Equal(t, tc.handle, handle, tc.value)
		assert.Equal(t, tc.isEnc, IsEnc(tc.value), tc.value)
	}
}
