// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package eslogger

import (
	"io"
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWaitPreservesFinalDiagnostic(t *testing.T) {
	// An earlier diagnostic exceeds bufio.Scanner's default token limit.
	// The final permission error must still be available after Wait returns.
	longLine := strings.Repeat("x", 70*1024)
	const diagnostic = "ES_NEW_CLIENT_RESULT_ERR_NOT_PERMITTED"
	cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c",
		`printf ' %s  \n\n%s\n' "$1" "$2" >&2; exit 17`, "eslogger-fixture", longLine, diagnostic)

	var runner Runner
	stdout, err := runner.start(cmd)
	require.NoError(t, err)
	defer stdout.Close()
	_, err = io.Copy(io.Discard, stdout)
	require.NoError(t, err)

	var exitErr *exec.ExitError
	require.ErrorAs(t, runner.Wait(), &exitErr)
	require.Equal(t, 17, exitErr.ExitCode())
	lines := runner.Stderr()
	require.Len(t, lines, 2)
	require.True(t, lines[0] == longLine, "the preceding diagnostic was truncated")
	require.Equal(t, diagnostic, lines[1])
}
