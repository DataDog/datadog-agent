// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build jmx && !windows

package jmxfetch

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	ipc "github.com/DataDog/datadog-agent/comp/core/ipc/def"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
)

func TestGetPreferredDSDEndpointNix(t *testing.T) {
	cfg := configmock.New(t)

	// Helper to create a unixgram socket at a short path under /tmp
	// (macOS has a 108-char limit on Unix socket paths).
	createSocket := func(t *testing.T) string {
		t.Helper()
		dir, err := os.MkdirTemp("/tmp", "dsd-test-*")
		require.NoError(t, err)
		t.Cleanup(func() { os.RemoveAll(dir) })
		sockPath := filepath.Join(dir, "s")
		conn, err := net.ListenPacket("unixgram", sockPath)
		require.NoError(t, err)
		t.Cleanup(func() { conn.Close() })
		return sockPath
	}

	t.Run("UDS available", func(t *testing.T) {
		sockPath := createSocket(t)
		cfg.SetInTest("dogstatsd_socket", sockPath)
		cfg.SetInTest("use_dogstatsd", true)

		j := NewJMXFetch(nil, nil)
		assert.Equal(t, "statsd:unix://"+sockPath, j.getPreferredDSDEndpoint())
	})

	t.Run("DSD disabled falls back to UDP", func(t *testing.T) {
		sockPath := createSocket(t)
		cfg.SetInTest("dogstatsd_socket", sockPath)
		cfg.SetInTest("dogstatsd_port", 8125)
		cfg.SetInTest("use_dogstatsd", false)

		j := NewJMXFetch(nil, nil)
		assert.Equal(t, "statsd:localhost:8125", j.getPreferredDSDEndpoint())
	})
}

type captureLogger struct{ errors chan string }

func (l captureLogger) JMXInfo(...interface{})          {}
func (l captureLogger) JMXError(v ...interface{}) error { l.errors <- fmt.Sprint(v...); return nil }
func (l captureLogger) Flush()                          {}

type tokenIPC struct{ ipc.Component }

func (tokenIPC) GetAuthToken() string { return "token" }

func TestStartEscapesProcessOutput(t *testing.T) {
	cfg := configmock.New(t)
	cfg.SetInTest("run_path", t.TempDir())

	java := filepath.Join(t.TempDir(), "java")
	script := "#!/bin/sh\nprintf 'out \\033[2Jtext\\rmore\\n'\nprintf 'err \\033[2Jtext\\rmore\\n' >&2\n"
	require.NoError(t, os.WriteFile(java, []byte(script), 0o755))

	logger := captureLogger{errors: make(chan string, 1)}
	stdout := make(chan string, 1)
	j := NewJMXFetch(logger, tokenIPC{})
	j.JavaBinPath = java
	j.Reporter = ReporterConsole
	j.Output = func(v ...interface{}) { stdout <- fmt.Sprint(v...) }
	require.NoError(t, j.Start(false))

	for name, lines := range map[string]chan string{"stdout": stdout, "stderr": logger.errors} {
		select {
		case line := <-lines:
			assert.Contains(t, line, `text\u000dmore`, name)
			assert.Contains(t, line, `\u001b[2J`, name)
		case <-time.After(30 * time.Second):
			t.Fatalf("no %s line received", name)
		}
	}
	require.NoError(t, j.Wait())
}
