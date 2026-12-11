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
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	ipcmock "github.com/DataDog/datadog-agent/comp/core/ipc/mock"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
)

type recordingLogger struct {
	mu          sync.Mutex
	info, error []string
}

func (l *recordingLogger) JMXInfo(v ...interface{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.info = append(l.info, fmt.Sprint(v...))
}

func (l *recordingLogger) JMXError(v ...interface{}) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.error = append(l.error, fmt.Sprint(v...))
	return nil
}

func (l *recordingLogger) Flush() {}

func TestStartLogsJavaToolOptionsNoticeAsInfo(t *testing.T) {
	ipc := ipcmock.New(t)
	cfg := configmock.New(t)
	cfg.SetInTest("run_path", t.TempDir())
	java := filepath.Join(t.TempDir(), "java")
	script := "#!/bin/sh\necho \"Picked up JAVA_TOOL_OPTIONS: $JAVA_TOOL_OPTIONS\" >&2\necho failure >&2\n"
	require.NoError(t, os.WriteFile(java, []byte(script), 0o700))

	logger := &recordingLogger{}
	j := NewJMXFetch(logger, ipc)
	j.JavaBinPath = java
	j.Reporter = ReporterConsole
	var stdout []string
	j.Output = func(v ...interface{}) {
		logger.mu.Lock()
		defer logger.mu.Unlock()
		stdout = append(stdout, fmt.Sprint(v...))
	}
	require.NoError(t, j.Start(false))

	require.Eventually(t, func() bool {
		logger.mu.Lock()
		defer logger.mu.Unlock()
		return len(logger.info) == 1 && len(logger.error) == 1
	}, 10*time.Second, 10*time.Millisecond)
	require.NoError(t, j.Wait())

	assert.Contains(t, logger.info[0], "Picked up JAVA_TOOL_OPTIONS: -Djdk.serialFilter=")
	assert.Equal(t, []string{"failure"}, logger.error)
	assert.Empty(t, stdout)
}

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
