// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build jmx

package jmxfetch

import (
	"os"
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

// startArgs runs Start with a missing java binary and returns the command line it built.
func startArgs(t *testing.T, javaOptions, javaToolOptions string) []string {
	t.Helper()
	ipc := ipcmock.New(t)
	cfg := configmock.New(t)
	cfg.SetInTest("run_path", t.TempDir())
	cfg.SetInTest("jmx_java_tool_options", javaToolOptions)

	j := NewJMXFetch(nil, ipc)
	j.JavaBinPath = filepath.Join(t.TempDir(), "java")
	j.JavaOptions = javaOptions
	j.Reporter = ReporterConsole
	j.Output = func(...interface{}) {}
	require.Error(t, j.Start(false))
	return j.cmd.Args
}

func serialFilterArgs(args []string) []string {
	var filters []string
	for _, arg := range args {
		if strings.HasPrefix(arg, "-Djdk.serialFilter=") {
			filters = append(filters, arg)
		}
	}
	return filters
}

func TestStartRestrictsDeserializedClasses(t *testing.T) {
	t.Setenv("JAVA_TOOL_OPTIONS", "")
	t.Setenv("JDK_JAVA_OPTIONS", "")

	args := startArgs(t, "-Xmx1g", "")

	filters := serialFilterArgs(args)
	require.Len(t, filters, 1)
	assert.Contains(t, filters[0], "javax.management.**")
	assert.True(t, strings.HasSuffix(filters[0], ";!*"), "unlisted classes must be refused: %s", filters[0])
	assert.Less(t, slices.Index(args, filters[0]), slices.Index(args, "-classpath"))
}

func TestStartKeepsOperatorSerialFilter(t *testing.T) {
	tests := []struct {
		name           string
		javaOptions    string
		toolOptions    string
		envToolOptions string
		envJDKOptions  string
		want           []string
	}{
		{name: "java_options", javaOptions: "-Xmx1g -Djdk.serialFilter=*", want: []string{"-Djdk.serialFilter=*"}},
		{name: "jmx_java_tool_options", toolOptions: "-Xss1m -Djdk.serialFilter=*"},
		{name: "inherited JAVA_TOOL_OPTIONS", envToolOptions: "-Djdk.serialFilter=*"},
		{name: "inherited JDK_JAVA_OPTIONS", envJDKOptions: "-Djdk.serialFilter=*"},
		{name: "quoted JDK_JAVA_OPTIONS", envJDKOptions: `-Xss1m "-Djdk.serialFilter=com.example.**;!*"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("JAVA_TOOL_OPTIONS", tt.envToolOptions)
			t.Setenv("JDK_JAVA_OPTIONS", tt.envJDKOptions)

			assert.Equal(t, tt.want, serialFilterArgs(startArgs(t, tt.javaOptions, tt.toolOptions)))
		})
	}
}

func TestStartAddsSerialFilterWhenOperatorSetsNone(t *testing.T) {
	// jmx_java_tool_options replaces the inherited JAVA_TOOL_OPTIONS, and a filter factory is not a filter.
	t.Setenv("JAVA_TOOL_OPTIONS", "-Djdk.serialFilter=*")
	t.Setenv("JDK_JAVA_OPTIONS", "")

	filters := serialFilterArgs(startArgs(t, "-Djdk.serialFilterFactory=Example", "-Xss1m"))

	require.Len(t, filters, 1)
	assert.True(t, strings.HasSuffix(filters[0], ";!*"))
}

func TestStartReadsArgumentFiles(t *testing.T) {
	tests := []struct {
		name       string
		content    string
		inEnv      bool
		quoted     bool
		missing    bool
		wantAgents bool
	}{
		{name: "java_options argument file", content: "-Xss1m\n-Djdk.serialFilter=com.example.**;!*\n"},
		{name: "JDK_JAVA_OPTIONS argument file", content: "-Djdk.serialFilter=*", inEnv: true},
		{name: "quoted JDK_JAVA_OPTIONS argument file", content: "'-Djdk.serialFilter=*'", inEnv: true, quoted: true},
		{name: "commented out", content: "-Xss1m # -Djdk.serialFilter=*\n#-Djdk.serialFilter=*\n", wantAgents: true},
		{name: "missing file", missing: true, wantAgents: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "jvm.args")
			if !tt.missing {
				require.NoError(t, os.WriteFile(path, []byte(tt.content), 0o600))
			}
			t.Setenv("JAVA_TOOL_OPTIONS", "")
			javaOptions := "@" + path
			if tt.quoted {
				path = filepath.Join(t.TempDir(), "jvm args")
				require.NoError(t, os.WriteFile(path, []byte(tt.content), 0o600))
				javaOptions = `-Xss1m "@` + path + `"`
			}
			if tt.inEnv {
				t.Setenv("JDK_JAVA_OPTIONS", javaOptions)
				javaOptions = ""
			} else {
				t.Setenv("JDK_JAVA_OPTIONS", "")
			}

			filters := serialFilterArgs(startArgs(t, javaOptions, ""))

			if tt.wantAgents {
				require.Len(t, filters, 1)
				assert.True(t, strings.HasSuffix(filters[0], ";!*"))
			} else {
				assert.Empty(t, filters)
			}
		})
	}
}
