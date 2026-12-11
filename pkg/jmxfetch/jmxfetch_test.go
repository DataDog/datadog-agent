// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build jmx

package jmxfetch

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	ipcmock "github.com/DataDog/datadog-agent/comp/core/ipc/mock"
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

// startCmd runs Start with a missing java binary and returns the command it built.
func startCmd(t *testing.T, javaOptions, javaToolOptions string, settings ...map[string]interface{}) (args []string, javaToolOptionsEnv string) {
	t.Helper()
	ipc := ipcmock.New(t)
	cfg := configmock.New(t)
	cfg.SetInTest("run_path", t.TempDir())
	cfg.SetInTest("jmx_java_tool_options", javaToolOptions)
	for _, kv := range settings {
		for k, v := range kv {
			cfg.SetInTest(k, v)
		}
	}

	j := NewJMXFetch(nil, ipc)
	j.JavaBinPath = filepath.Join(t.TempDir(), "java")
	j.JavaOptions = javaOptions
	j.Reporter = ReporterConsole
	j.Output = func(...interface{}) {}
	require.Error(t, j.Start(false))
	// exec uses the last value of a repeated variable.
	for _, kv := range j.cmd.Env {
		if v, ok := strings.CutPrefix(kv, "JAVA_TOOL_OPTIONS="); ok {
			javaToolOptionsEnv = v
		}
	}
	return j.cmd.Args, javaToolOptionsEnv
}

func TestStartRestrictsDeserializedClasses(t *testing.T) {
	t.Setenv("JAVA_TOOL_OPTIONS", "")

	args, toolOptions := startCmd(t, "-Xmx1g", "")

	require.True(t, strings.HasPrefix(toolOptions, "-Djdk.serialFilter="), toolOptions)
	assert.Contains(t, toolOptions, "javax.management.**")
	assert.True(t, strings.HasSuffix(toolOptions, ";!*"), "unlisted classes must be refused: %s", toolOptions)
	assert.False(t, slices.ContainsFunc(args, func(arg string) bool {
		return strings.HasPrefix(arg, "-Djdk.serialFilter=")
	}), "the command line must stay free for operator values: %v", args)
}

func TestStartPutsSerialFilterBeforeOperatorToolOptions(t *testing.T) {
	tests := []struct {
		name        string
		inherited   string
		toolOptions string
		want        string
	}{
		{name: "jmx_java_tool_options", toolOptions: "-Xss1m -Djdk.serialFilter=*", want: "-Xss1m -Djdk.serialFilter=*"},
		{name: "inherited JAVA_TOOL_OPTIONS", inherited: "-Dpolicy.url.2=file:/opt/x.policy", want: "-Dpolicy.url.2=file:/opt/x.policy"},
		{name: "jmx_java_tool_options replaces inherited", inherited: "-Dfoo=1", toolOptions: "-Dbar=2", want: "-Dbar=2"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("JAVA_TOOL_OPTIONS", tt.inherited)

			_, toolOptions := startCmd(t, "", tt.toolOptions)

			filter, rest, ok := strings.Cut(toolOptions, " ")
			require.True(t, ok, toolOptions)
			assert.True(t, strings.HasPrefix(filter, "-Djdk.serialFilter=") && strings.HasSuffix(filter, ";!*"), filter)
			assert.Equal(t, tt.want, rest)
		})
	}
}

func TestStartWithoutSerialFilterWhenDisabled(t *testing.T) {
	tests := []struct {
		name        string
		inherited   string
		toolOptions string
		want        string
	}{
		{name: "no JAVA_TOOL_OPTIONS"},
		{name: "inherited JAVA_TOOL_OPTIONS", inherited: "-Dfoo=1", want: "-Dfoo=1"},
		{name: "jmx_java_tool_options", inherited: "-Dfoo=1", toolOptions: "-Dbar=2", want: "-Dbar=2"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("JAVA_TOOL_OPTIONS", tt.inherited)

			args, toolOptions := startCmd(t, "", tt.toolOptions, map[string]interface{}{"disable_jmx_serial_filter": true})

			assert.Equal(t, tt.want, toolOptions)
			assert.NotContains(t, strings.Join(args, " "), "jdk.serialFilter")
		})
	}
}
