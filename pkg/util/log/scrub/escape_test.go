// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package scrub

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEscapeControlChars(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"plain line", `2026-01-01 00:00:00 UTC | JMX | INFO | App | C:\jmx\conf.yaml`, `2026-01-01 00:00:00 UTC | JMX | INFO | App | C:\jmx\conf.yaml`},
		{"tab and newline kept", "error:\n\tat org.datadog.jmxfetch.App.main(App.java:1)", "error:\n\tat org.datadog.jmxfetch.App.main(App.java:1)"},
		{"non-ASCII kept", "caf\u00e9 \u65e5\u672c \U0001F600", "caf\u00e9 \u65e5\u672c \U0001F600"},
		{"invalid UTF-8 kept", "caf\xe9 \xff", "caf\xe9 \xff"},
		{"escape sequence", "bean \x1b[2Jname\x1b]0;title\x07", `bean \u001b[2Jname\u001b]0;title\u0007`},
		{"carriage return", "first\rsecond", `first\u000dsecond`},
		{"nul and del", "a\x00b\x7fc", `a\u0000b\u007fc`},
		{"C1 encoded", "a\u009b2Jb\u0085c", `a\u009b2Jb\u0085c`},
		{"Windows-1252 text kept", "price \x80 5 \x93quoted\x94 it\x92s", "price \x80 5 \x93quoted\x94 it\x92s"},
		{"only control", "\x1b", `\u001b`},
		{"bidi formatting", "a\u202eb\u2066c\u200fd", `a\u202eb\u2066c\u200fd`},
		{"right-to-left text kept", "\u05e9\u05dc\u05d5\u05dd \u0645\u0631\u062d\u0628\u0627", "\u05e9\u05dc\u05d5\u05dd \u0645\u0631\u062d\u0628\u0627"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, EscapeControlChars(tt.in))
		})
	}
}

func TestEscapeControlCharsKeepsJSONValid(t *testing.T) {
	got := EscapeControlChars(`{"name":"bean` + "\x01" + `","value":"a` + "\x7f" + `b"}`)

	var decoded map[string]string
	require.NoError(t, json.Unmarshal([]byte(got), &decoded))
	assert.Equal(t, "bean\x01", decoded["name"])
	assert.Equal(t, "a\x7fb", decoded["value"])
}
