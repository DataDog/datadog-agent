// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build windows && test

package procutil

import (
	"bytes"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/util/log"
)

const commandLineFakeSecret = "e2edummytokenq7m2xk4vbn6zr3tp5wye2hjk7lmn4bv6cx3z"

func commandLineLoggingTestCases() []struct {
	name             string
	input            string
	expected         []string
	unexpectedQuotes bool
} {
	return []struct {
		name             string
		input            string
		expected         []string
		unexpectedQuotes bool
	}{
		{
			name:             "nested cmd quotes",
			input:            `C:\Windows\system32\cmd.exe /c ""C:\agentdir\config.cmd" --auth PAT --token ` + commandLineFakeSecret + `"`,
			expected:         []string{`C:\Windows\system32\cmd.exe`, "/c"},
			unexpectedQuotes: true,
		},
		{
			name:             "unexpected quotes in first chunk",
			input:            `"""C:\tools\x.exe" --token ` + commandLineFakeSecret,
			unexpectedQuotes: true,
		},
		{
			name:  "unterminated quote",
			input: `"C:\Program Files\x\agent.exe --token ` + commandLineFakeSecret,
		},
		{
			name:     "well formed",
			input:    `"C:\agentdir\bin\Listener.exe" configure --token ` + commandLineFakeSecret,
			expected: []string{`"C:\agentdir\bin\Listener.exe"`, "configure", "--token", commandLineFakeSecret},
		},
	}
}

func commandLineLogBuffer(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	l, err := log.LoggerFromWriterWithMinLevelAndLvlMsgFormat(&buf, log.DebugLvl)
	require.NoError(t, err)
	log.SetupLogger(l, "debug")
	t.Cleanup(func() { log.SetupLogger(log.Default(), "info") })

	// Prove the sentinel survives the log scrubber, so its absence below tests
	// the logging call sites rather than a scrubber rule.
	log.Warnf("command line test control --token %s", commandLineFakeSecret)
	log.Flush()
	require.Contains(t, buf.String(), commandLineFakeSecret)
	buf.Reset()
	return &buf
}

func TestParseCmdLineArgsDoesNotLogCommandLine(t *testing.T) {
	for _, tc := range commandLineLoggingTestCases() {
		t.Run(tc.name, func(t *testing.T) {
			buf := commandLineLogBuffer(t)
			assert.Equal(t, tc.expected, ParseCmdLineArgs(tc.input))
			log.Flush()
			out := buf.String()
			assert.NotContains(t, out, commandLineFakeSecret)
			assert.NotContains(t, out, "--token")
			assert.NotContains(t, out, "config.cmd")
			if tc.unexpectedQuotes {
				assert.Contains(t, out, "unexpected quotes")
				assert.Equal(t, 1, strings.Count(out, "[WARN]"))
			} else {
				assert.Empty(t, out)
			}
		})
	}
}

func TestParseProcessCmdLineDoesNotLogCommandLine(t *testing.T) {
	for _, tc := range commandLineLoggingTestCases() {
		t.Run(tc.name, func(t *testing.T) {
			buf := commandLineLogBuffer(t)
			assert.Equal(t, tc.expected, parseProcessCmdLine(4242, "cmd.exe", tc.input))
			log.Flush()
			out := buf.String()
			assert.NotContains(t, out, commandLineFakeSecret)
			assert.NotContains(t, out, "--token")
			assert.NotContains(t, out, "config.cmd")
			if tc.unexpectedQuotes || len(tc.expected) == 0 {
				assert.Contains(t, out, "pid:4242")
				assert.Contains(t, out, "exe:cmd.exe")
				assert.Equal(t, 1, strings.Count(out, "[WARN]"))
				if tc.unexpectedQuotes {
					assert.Contains(t, out, "unexpected quotes")
				} else {
					assert.Contains(t, out, "failed to parse")
				}
			} else {
				assert.Empty(t, out)
			}
		})
	}
}
