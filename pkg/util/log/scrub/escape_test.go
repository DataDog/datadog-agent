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
		{"CRLF kept", "first\r\nsecond\r\n", "first\r\nsecond\r\n"},
		{"CR at end", "first\r", `first\u000d`},
		{"CR before CRLF", "a\r\r\nb", `a\u000d` + "\r\nb"},
		{"invalid UTF-8 at end", "a\x1b\xff", `a\u001b` + "\xff"},
		{"non-ASCII spaces and joiners kept", "a\u00a0b\u200dc\u3000d", "a\u00a0b\u200dc\u3000d"},
		{"nul and del", "a\x00b\x7fc", `a\u0000b\u007fc`},
		{"C1 encoded", "a\u009b2Jb\u0085c", `a\u009b2Jb\u0085c`},
		{"Windows-1252 text kept", "price \x80 5 \x93quoted\x94 it\x92s", "price \x80 5 \x93quoted\x94 it\x92s"},
		{"only control", "\x1b", `\u001b`},
		{"control after non-ASCII", "caf\u00e9 \x1b[2J", "caf\u00e9 \\u001b[2J"},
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

var benchSink string

func BenchmarkEscapeControlChars(b *testing.B) {
	for name, s := range map[string]string{
		"ascii":    "2026-12-09 14:00:00 UTC | CORE | INFO | (pkg/collector/runner.go:123 in work) | check:cpu | Done running check, next run in 15s",
		"nonascii": "open /var/lib/datadog/caf\u00e9/\u65e5\u672c.yaml: no such file or directory",
	} {
		b.Run(name, func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				benchSink = EscapeControlChars(s)
			}
		})
	}
}
