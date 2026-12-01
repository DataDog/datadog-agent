// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build jmx

package jmxfetch

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
)

func TestInitConfigJavaOptions(t *testing.T) {
	j := NewJMXFetch(nil, nil)

	var initConfig integration.Data = []byte(`java_options: -Xmx200m`)

	j.ConfigureFromInitConfig(initConfig)

	require.Contains(t, j.JavaOptions, "Xmx200m")
}

func TestConflictingInitConfigJavaOptions(t *testing.T) {
	j := NewJMXFetch(nil, nil)

	var configOne integration.Data = []byte(`java_options: -Xmx200m`)
	var configTwo integration.Data = []byte(`java_options: -Xmx444m`)

	j.ConfigureFromInitConfig(configOne)
	j.ConfigureFromInitConfig(configTwo)

	// First config wins
	require.Contains(t, j.JavaOptions, "Xmx200m")
	require.NotContains(t, j.JavaOptions, "Xmx444m")
}

func TestConflictingInstanceJavaOptions(t *testing.T) {
	j := NewJMXFetch(nil, nil)

	var configOne integration.Data = []byte(`java_options: -Xmx200m`)
	var configTwo integration.Data = []byte(`java_options: -Xmx444m`)

	j.ConfigureFromInstance(configOne)
	j.ConfigureFromInstance(configTwo)

	// First config wins
	require.Contains(t, j.JavaOptions, "Xmx200m")
	require.NotContains(t, j.JavaOptions, "Xmx444m")
}

func TestConflictingInstanceInitJavaOptions(t *testing.T) {
	j := NewJMXFetch(nil, nil)

	var configOne integration.Data = []byte(`java_options: -Xmx200m`)
	var configTwo integration.Data = []byte(`java_options: -Xmx444m`)

	j.ConfigureFromInitConfig(configOne)
	j.ConfigureFromInstance(configTwo)

	// First config wins
	require.Contains(t, j.JavaOptions, "Xmx200m")
	require.NotContains(t, j.JavaOptions, "Xmx444m")
}

func TestGetPreferredDSDEndpoint(t *testing.T) {
	cfg := configmock.New(t)

	t.Run("UDS configured but not available", func(t *testing.T) {
		cfg.SetInTest("dogstatsd_socket", "/tmp/nonexistent-dsd-test.sock")
		cfg.SetInTest("dogstatsd_port", 8125)
		cfg.SetInTest("use_dogstatsd", true)

		j := NewJMXFetch(nil, nil)
		assert.Equal(t, "statsd:localhost:8125", j.getPreferredDSDEndpoint())
	})

	t.Run("UDS not configured", func(t *testing.T) {
		cfg.SetInTest("dogstatsd_socket", "")
		cfg.SetInTest("dogstatsd_port", 8125)
		cfg.SetInTest("use_dogstatsd", true)

		j := NewJMXFetch(nil, nil)
		assert.Equal(t, "statsd:localhost:8125", j.getPreferredDSDEndpoint())
	})

	t.Run("bind host 0.0.0.0 normalized to localhost", func(t *testing.T) {
		cfg.SetInTest("dogstatsd_socket", "")
		cfg.SetInTest("dogstatsd_port", 8125)
		cfg.SetInTest("use_dogstatsd", true)
		cfg.SetInTest("bind_host", "0.0.0.0")

		j := NewJMXFetch(nil, nil)
		assert.Equal(t, "statsd:localhost:8125", j.getPreferredDSDEndpoint())
	})

	t.Run("custom bind host and port", func(t *testing.T) {
		cfg.SetInTest("dogstatsd_socket", "")
		cfg.SetInTest("dogstatsd_port", 9125)
		cfg.SetInTest("use_dogstatsd", true)
		cfg.SetInTest("bind_host", "127.0.0.2")

		j := NewJMXFetch(nil, nil)
		assert.Equal(t, "statsd:127.0.0.2:9125", j.getPreferredDSDEndpoint())
	})
}

func TestEscapeControlChars(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"plain line", `2026-01-01 00:00:00 UTC | JMX | INFO | App | C:\jmx\conf.yaml`, `2026-01-01 00:00:00 UTC | JMX | INFO | App | C:\jmx\conf.yaml`},
		{"tab kept", "\tat org.datadog.jmxfetch.App.main(App.java:1)", "\tat org.datadog.jmxfetch.App.main(App.java:1)"},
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
			assert.Equal(t, tt.want, escapeControlChars(tt.in))
		})
	}
}

func TestForwardOutput(t *testing.T) {
	long := strings.Repeat("x", 70*1024)
	input := "INFO | first \x1b[31mred\x1b[0m\r\n" +
		"\tat Foo.bar(Foo.java:1)\n" +
		`{"name":"bean\u0001","value":"a` + "\x7f" + `b"}` + "\n" +
		long + "\n" +
		"after long line\n"

	var got []string
	forwardOutput(strings.NewReader(input), func(v ...interface{}) {
		got = append(got, fmt.Sprint(v...))
	})

	require.GreaterOrEqual(t, len(got), 4)
	assert.Equal(t, `INFO | first \u001b[31mred\u001b[0m`, got[0])
	assert.Equal(t, "\tat Foo.bar(Foo.java:1)", got[1])
	assert.Equal(t, `{"name":"bean\u0001","value":"a\u007fb"}`, got[2])
	var decoded map[string]string
	require.NoError(t, json.Unmarshal([]byte(got[2]), &decoded))
	assert.Equal(t, "a\x7fb", decoded["value"])
	assert.Equal(t, "after long line", got[len(got)-1])
	for _, line := range got {
		assert.NotContains(t, line, "\x1b")
		assert.NotContains(t, line, "\r")
	}
}
